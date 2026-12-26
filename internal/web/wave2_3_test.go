package web

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"norisk/internal/config"
	"norisk/internal/domain"
	"norisk/internal/ingest"
	"norisk/internal/storage"
)

type spyReader struct {
	called bool
}

func (s *spyReader) Read([]byte) (int, error) {
	s.called = true
	return 0, io.EOF
}

func TestLoginGetAndDemoLoginRateLimits(t *testing.T) {
	t.Run("GET /login without valid session cookie limits at 60 per 5m and avoids session creation", func(t *testing.T) {
		cfg := defaultTestConfig()
		srv := newTestServer(t, cfg)

		for i := 0; i < loginGetIPLimit; i++ {
			req := httptest.NewRequest(http.MethodGet, "http://example.local/login", nil)
			req.RemoteAddr = "198.51.100.10:1234"
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("GET /login #%d = %d, want 200", i+1, rec.Code)
			}
			if i == 0 {
				cookie := extractCookie(t, rec.Result(), SessionCookieName)
				// Request WITH valid pre-auth cookie must bypass loginGetIPLimiter.
				reqWithCookie := httptest.NewRequest(http.MethodGet, "http://example.local/login", nil)
				reqWithCookie.RemoteAddr = "198.51.100.10:1234"
				reqWithCookie.AddCookie(cookie)
				recWithCookie := httptest.NewRecorder()
				srv.Handler().ServeHTTP(recWithCookie, reqWithCookie)
				if recWithCookie.Code != http.StatusOK {
					t.Fatalf("GET /login with valid cookie = %d, want 200", recWithCookie.Code)
				}
			}
		}

		// 61st cookie-less GET /login from same IP -> 429 + Retry-After, no cookie issued.
		reqOver := httptest.NewRequest(http.MethodGet, "http://example.local/login", nil)
		reqOver.RemoteAddr = "198.51.100.10:9999"
		recOver := httptest.NewRecorder()
		srv.Handler().ServeHTTP(recOver, reqOver)
		if recOver.Code != http.StatusTooManyRequests {
			t.Fatalf("61st GET /login = %d, want 429", recOver.Code)
		}
		if recOver.Header().Get("Retry-After") == "" {
			t.Fatal("expected Retry-After header on 429 GET /login")
		}
		if len(recOver.Result().Cookies()) != 0 {
			t.Fatalf("expected no session cookie on 429 GET /login, got %v", recOver.Result().Cookies())
		}
	})

	t.Run("POST /login in DemoMode limits at 20 per 5m before RotateToAuthenticated", func(t *testing.T) {
		cfg := defaultTestConfig()
		cfg.DemoMode = true
		cfg.AdminPassword = ""
		srv := newTestServer(t, cfg)

		for i := 0; i < demoLoginIPLimit; i++ {
			getReq := httptest.NewRequest(http.MethodGet, "http://example.local/login", nil)
			getReq.RemoteAddr = "198.51.100.20:1000"
			getRec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(getRec, getReq)
			preCookie := extractCookie(t, getRec.Result(), SessionCookieName)
			csrf := extractCSRFFromHTML(t, getRec.Body.String())

			postReq := httptest.NewRequest(http.MethodPost, "http://example.local/login", strings.NewReader(url.Values{
				"_csrf":         {csrf},
				"operator_name": {"Демо-оператор"},
			}.Encode()))
			postReq.RemoteAddr = "198.51.100.20:1001"
			postReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			postReq.Header.Set("Origin", "http://example.local")
			postReq.AddCookie(preCookie)
			postRec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(postRec, postReq)
			if postRec.Code != http.StatusSeeOther {
				t.Fatalf("demo POST /login #%d = %d, want 303", i+1, postRec.Code)
			}
		}

		// 21st POST /login in demo mode -> 429 + Retry-After, session remains unauthenticated.
		getReq := httptest.NewRequest(http.MethodGet, "http://example.local/login", nil)
		getReq.RemoteAddr = "198.51.100.20:1000"
		getRec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(getRec, getReq)
		preCookie := extractCookie(t, getRec.Result(), SessionCookieName)
		csrf := extractCSRFFromHTML(t, getRec.Body.String())

		overReq := httptest.NewRequest(http.MethodPost, "http://example.local/login", strings.NewReader(url.Values{
			"_csrf":         {csrf},
			"operator_name": {"Демо-оператор"},
		}.Encode()))
		overReq.RemoteAddr = "198.51.100.20:1002"
		overReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		overReq.Header.Set("Origin", "http://example.local")
		overReq.AddCookie(preCookie)
		overRec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(overRec, overReq)
		if overRec.Code != http.StatusTooManyRequests || overRec.Header().Get("Retry-After") == "" {
			t.Fatalf("21st demo POST /login = %d Retry-After=%q, want 429 + Retry-After", overRec.Code, overRec.Header().Get("Retry-After"))
		}
		if sess, ok := srv.sessions.Get(preCookie.Value); !ok || sess.Authenticated {
			t.Fatalf("pre-auth session must NOT rotate on 429 demo login: ok=%v auth=%v", ok, sess.Authenticated)
		}
	})
}

func TestDemoPublicActionRateLimits(t *testing.T) {
	cfg := defaultTestConfig()
	cfg.DemoMode = true
	cfg.PublicLanding = true
	cfg.DemoAutoSeed = true
	cfg.AdminPassword = ""
	srv := newTestServer(t, cfg)

	cookie, csrf, _ := loginViaHTTP(t, srv, "", "")
	accID := lookupSandboxAccountID(t, srv, cookie, "demo_001")

	for i := 0; i < demoActionIPLimit; i++ {
		rec := postForm(t, srv, cookie, csrf, fmt.Sprintf("/customers/%d/actions", accID), url.Values{
			"status": {"contacted"},
		}, true, "action-panel")
		if rec.Code != http.StatusOK {
			t.Fatalf("demo action #%d = %d, want 200; body=%s", i+1, rec.Code, rec.Body.String())
		}
	}

	// 61st action -> 429 + Retry-After + HTML error fragment.
	overRec := postForm(t, srv, cookie, csrf, fmt.Sprintf("/customers/%d/actions", accID), url.Values{
		"status": {"contacted"},
	}, true, "action-panel")
	if overRec.Code != http.StatusTooManyRequests || overRec.Header().Get("Retry-After") == "" {
		t.Fatalf("61st demo action = %d Retry-After=%q, want 429 + Retry-After", overRec.Code, overRec.Header().Get("Retry-After"))
	}
	if !strings.Contains(overRec.Body.String(), `data-testid="action-error"`) {
		t.Errorf("429 demo action response missing HTML action-error fragment: %s", overRec.Body.String())
	}
}

func TestProductEventsBotFilterBurstCapAndWALCheckpoint(t *testing.T) {
	dbPath := t.TempDir() + "/events-wal.db"
	ctx := context.Background()
	db, err := storage.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	cfg := defaultTestConfig()
	cfg.DemoMode = true
	cfg.PublicLanding = true
	cfg.DemoAutoSeed = false
	cfg.AdminPassword = ""
	srv, err := NewServer(cfg, db, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer srv.Close()

	// 1. Bots/crawlers are skipped without changing HTML.
	for _, ua := range []string{
		"Mozilla/5.0 (compatible; Googlebot/2.1; +http://www.google.com/bot.html)",
		"Mozilla/5.0 (compatible; YandexBot/3.0; +http://yandex.com/bots)",
		"GPTBot/1.0",
		"curl/8.4.0",
	} {
		req := httptest.NewRequest(http.MethodGet, "http://example.local/", nil)
		req.Header.Set("User-Agent", ua)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "NoRisk") {
			t.Fatalf("GET / with UA=%q = %d", ua, rec.Code)
		}
	}
	var evCount int
	if err := db.QueryRow(`SELECT COUNT(1) FROM product_events`).Scan(&evCount); err != nil {
		t.Fatalf("count product_events: %v", err)
	}
	if evCount != 0 {
		t.Fatalf("expected 0 product_events for bot User-Agents, got %d", evCount)
	}

	// 2. Global burst limiter caps product_events at 1000/1h.
	for i := 0; i < productEventGlobalLimit+5; i++ {
		req := httptest.NewRequest(http.MethodGet, "http://example.local/", nil)
		req.Header.Set("User-Agent", "Mozilla/5.0")
		srv.recordProductEvent(req, "landing_view")
	}
	if err := db.QueryRow(`SELECT COUNT(1) FROM product_events`).Scan(&evCount); err != nil {
		t.Fatalf("count product_events after burst: %v", err)
	}
	if evCount != productEventGlobalLimit {
		t.Fatalf("product_events after burst = %d, want %d", evCount, productEventGlobalLimit)
	}

	// 3. cleanupRetention caps product_events at maxProductEventsCap (100,000) and checkpoints WAL when fbDeleted > 0.
	tx, err := storage.BeginImmediate(ctx, db)
	if err != nil {
		t.Fatalf("BeginImmediate: %v", err)
	}
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO product_events (event_name, path, created_at) VALUES ('landing_view', '/', '2026-12-20T00:00:00Z')`)
	if err != nil {
		t.Fatalf("PrepareContext: %v", err)
	}
	for i := 0; i < maxProductEventsCap-productEventGlobalLimit+15; i++ {
		if _, err := stmt.ExecContext(ctx); err != nil {
			t.Fatalf("insert product_event #%d: %v", i, err)
		}
	}
	_ = stmt.Close()
	if _, err := tx.ExecContext(ctx, `INSERT INTO feedback_entries (role_or_contact, message, source_page, created_at) VALUES ('old', 'expired message', 'landing', '2020-01-01T00:00:00Z')`); err != nil {
		t.Fatalf("insert old feedback: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	if err := srv.cleanupRetention(ctx); err != nil {
		t.Fatalf("cleanupRetention: %v", err)
	}
	if err := db.QueryRow(`SELECT COUNT(1) FROM product_events`).Scan(&evCount); err != nil {
		t.Fatalf("count product_events after cap: %v", err)
	}
	if evCount != maxProductEventsCap {
		t.Fatalf("product_events after retention cap = %d, want %d", evCount, maxProductEventsCap)
	}
	var fbCount int
	if err := db.QueryRow(`SELECT COUNT(1) FROM feedback_entries`).Scan(&fbCount); err != nil {
		t.Fatalf("count feedback_entries: %v", err)
	}
	if fbCount != 0 {
		t.Fatalf("expected expired feedback deleted, got %d", fbCount)
	}
}

func TestImportSemaphoreAndPendingStorePurgeOnErase(t *testing.T) {
	srv := newTestServer(t, defaultTestConfig())
	cookie, csrf, _ := loginViaHTTP(t, srv, "Оператор", "top-secret-pass")

	// Fill importSem (cap=2) -> 3rd concurrent POST /import returns 429 + Retry-After.
	srv.importSem <- struct{}{}
	srv.importSem <- struct{}{}
	snap1 := readFixtureBytes(t, "snapshot_1.csv")
	rec429 := postMultipartCSV(t, srv, cookie, csrf, "s1.csv", snap1, map[string]string{"as_of": "2026-12-01"}, true)
	if rec429.Code != http.StatusTooManyRequests || rec429.Header().Get("Retry-After") != "5" {
		<-srv.importSem
		<-srv.importSem
		t.Fatalf("concurrent POST /import beyond semaphore = %d Retry-After=%q, want 429 + Retry-After=5", rec429.Code, rec429.Header().Get("Retry-After"))
	}

	// Verify 429 happens in requireCSRF BEFORE reading/parsing multipart body (e.g. 41 MiB buffer avoidance).
	spy := &spyReader{}
	reqEarly429 := httptest.NewRequest(http.MethodPost, "http://example.local/import", spy)
	reqEarly429.Header.Set("Content-Type", "multipart/form-data; boundary=testboundary")
	reqEarly429.Header.Set("Origin", "http://example.local")
	reqEarly429.Header.Set("HX-Request", "true")
	reqEarly429.AddCookie(cookie)
	recEarly429 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recEarly429, reqEarly429)
	<-srv.importSem
	<-srv.importSem
	if recEarly429.Code != http.StatusTooManyRequests || recEarly429.Header().Get("Retry-After") != "5" {
		t.Fatalf("early multipart 429 = %d Retry-After=%q, want 429 + Retry-After=5", recEarly429.Code, recEarly429.Header().Get("Retry-After"))
	}
	if spy.called {
		t.Fatal("multipart body was read despite importSem being full; expected 429 before ParseMultipartForm")
	}

	// Import snapshot 1, store pending snapshot containing acc_101, erase acc_101, verify PendingStore purged.
	if rec := postMultipartCSV(t, srv, cookie, csrf, "s1.csv", snap1, map[string]string{"as_of": "2026-12-01"}, true); rec.Code != http.StatusOK {
		t.Fatalf("import snap1 = %d", rec.Code)
	}
	acc101ID := lookupAccountID(t, srv.db, "acc_101")
	tok, err := srv.pendingStore.Put("sess-x", ingest.PendingImport{
		SessionID: "sess-x",
		AsOf:      time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC),
		Snapshot: &domain.ParsedSnapshot{
			Accounts: []domain.ParsedAccount{{ExternalID: "acc_101"}},
		},
	})
	if err != nil {
		t.Fatalf("PendingStore.Put: %v", err)
	}
	eraseRec := postForm(t, srv, cookie, csrf, fmt.Sprintf("/customers/%d/erase", acc101ID), url.Values{
		"confirm": {"УДАЛИТЬ"},
	}, true, "erase-result")
	if eraseRec.Code != http.StatusOK {
		t.Fatalf("erase acc_101 = %d; body=%s", eraseRec.Code, eraseRec.Body.String())
	}
	if _, confirmErr := srv.importer.ConfirmPending(context.Background(), ingest.ConfirmRequest{
		PendingToken: tok,
		SessionID:    "sess-x",
	}); confirmErr != ingest.ErrPendingNotFound {
		t.Fatalf("ConfirmPending after erase = %v, want ErrPendingNotFound", confirmErr)
	}
}

func TestBillingAccountURLEscaping(t *testing.T) {
	srvPath := newTestServer(t, config.Config{
		Addr:              ":8080",
		DBPath:            ":memory:",
		DemoMode:          true,
		BillingAccountURL: "https://bill.example.ru/clients/{account_id}/card?ref={account_id}",
	})
	if got := srvPath.buildBillingAccountURL(".."); got != "https://bill.example.ru/clients/%2E%2E/card?ref=.." {
		t.Errorf("buildBillingAccountURL('..') = %q", got)
	}
	if got := srvPath.buildBillingAccountURL("."); got != "https://bill.example.ru/clients/%2E/card?ref=." {
		t.Errorf("buildBillingAccountURL('.') = %q", got)
	}
	if got := srvPath.buildBillingAccountURL("a/b&c=1"); got != "https://bill.example.ru/clients/a%2Fb&c=1/card?ref=a%2Fb%26c%3D1" {
		t.Errorf("buildBillingAccountURL('a/b&c=1') = %q", got)
	}
}

func TestTimezoneFormattingMSKAndUTC(t *testing.T) {
	ts := time.Date(2026, 12, 1, 10, 15, 0, 0, time.UTC)

	cfgMSK, err := config.Load(func(k string) (string, bool) {
		if k == "NORISK_ADMIN_PASSWORD" {
			return "secret", true
		}
		return "", false
	})
	if err != nil {
		t.Fatalf("config.Load MSK: %v", err)
	}
	fnMSK := templateFuncs(cfgMSK.ResolvedLocation())["formatDateTimeRU"].(func(time.Time) string)
	if got := fnMSK(ts); got != "01.12.2026 13:15 МСК" {
		t.Fatalf("formatDateTimeRU MSK = %q, want 01.12.2026 13:15 МСК", got)
	}

	cfgUTC, err := config.Load(func(k string) (string, bool) {
		switch k {
		case "NORISK_ADMIN_PASSWORD":
			return "secret", true
		case "NORISK_TIMEZONE":
			return "UTC", true
		default:
			return "", false
		}
	})
	if err != nil {
		t.Fatalf("config.Load UTC: %v", err)
	}
	fnUTC := templateFuncs(cfgUTC.ResolvedLocation())["formatDateTimeRU"].(func(time.Time) string)
	if got := fnUTC(ts); got != "01.12.2026 10:15 UTC" {
		t.Fatalf("formatDateTimeRU UTC = %q, want 01.12.2026 10:15 UTC", got)
	}
}

func TestQueueExportCSV_BOMFiltersAndFormulaInjection(t *testing.T) {
	// Unit check of sanitizeCSVFormulaCell.
	for _, tc := range []struct{ in, want string }{
		{"", ""},
		{"=CMD|'/C calc'!A0", "'=CMD|'/C calc'!A0"},
		{"+SUM(1,2)", "'+SUM(1,2)"},
		{"-2+3", "'-2+3"},
		{"@evil_macro", "'@evil_macro"},
		{"\t=1", "'\t=1"},
		{"\r=1", "'\r=1"},
		{"  =1", "'  =1"},
		{"ООО «Безопасный»", "ООО «Безопасный»"},
	} {
		if got := sanitizeCSVFormulaCell(tc.in); got != tc.want {
			t.Errorf("sanitizeCSVFormulaCell(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	cfg := defaultTestConfig()
	cfg.ControlPercent = 0
	srv := newTestServer(t, cfg)
	cookie, csrf, _ := loginViaHTTP(t, srv, "Оператор", "top-secret-pass")

	// Unauthenticated GET /queue/export.csv redirects to /login.
	unauthRec := getPage(t, srv, nil, "/queue/export.csv", false, "")
	if unauthRec.Code != http.StatusSeeOther || unauthRec.Header().Get("Location") != "/login" {
		t.Fatalf("unauthenticated /queue/export.csv = %d loc=%q, want 303 /login", unauthRec.Code, unauthRec.Header().Get("Location"))
	}

	csvBody := strings.Join([]string{
		"account_id,service_id,display_name,email,balance,plan_name,price,payment_term,status,created_at,expires_at,auto_prolong",
		`acc_inj1,s1,"=CMD|'/C calc'!A0",inj1@example.test,0,VPS,5000.00,month,active,2026-01-01,2026-12-02,0`,
		`acc_inj2,s2,"@evil_macro",inj2@example.test,0,VPS,4500.00,month,active,2026-01-01,2026-12-03,0`,
		`acc_norm,s3,"ООО «Безопасный»",norm@example.test,0,VPS,4000.00,month,active,2026-01-01,2026-12-03,0`,
	}, "\n")
	if rec := postMultipartCSV(t, srv, cookie, csrf, "inj.csv", []byte(csvBody), map[string]string{"as_of": "2026-12-01"}, true); rec.Code != http.StatusOK {
		t.Fatalf("import inj.csv = %d; body=%s", rec.Code, rec.Body.String())
	}
	normID := lookupAccountID(t, srv.db, "acc_norm")
	if er := postForm(t, srv, cookie, csrf, fmt.Sprintf("/customers/%d/erase", normID), url.Values{"confirm": {"УДАЛИТЬ"}}, true, "erase-result"); er.Code != http.StatusOK {
		t.Fatalf("erase acc_norm = %d", er.Code)
	}

	expRec := getPage(t, srv, cookie, "/queue/export.csv?tab=work", false, "")
	if expRec.Code != http.StatusOK {
		t.Fatalf("GET /queue/export.csv = %d, want 200", expRec.Code)
	}
	if ct := expRec.Header().Get("Content-Type"); ct != "text/csv; charset=utf-8" {
		t.Errorf("Content-Type = %q", ct)
	}
	if cd := expRec.Header().Get("Content-Disposition"); !strings.Contains(cd, `norisk-queue.csv`) {
		t.Errorf("Content-Disposition = %q", cd)
	}
	if cc := expRec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", cc)
	}
	raw := expRec.Body.Bytes()
	if !bytes.HasPrefix(raw, []byte{0xEF, 0xBB, 0xBF}) {
		t.Fatal("export CSV missing UTF-8 BOM")
	}
	rows, err := csv.NewReader(bytes.NewReader(bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF}))).ReadAll()
	if err != nil {
		t.Fatalf("parse exported CSV: %v", err)
	}
	if len(rows) != 3 { // header + 2 non-erased rows
		t.Fatalf("exported CSV rows = %d, want 3 (erased acc_norm excluded): %v", len(rows), rows)
	}
	if rows[1][1] != "'=CMD|'/C calc'!A0" || rows[2][1] != "'@evil_macro" {
		t.Errorf("formula injection cells not escaped: %v", rows)
	}

	// Filtered export ?q=evil_macro returns only acc_inj2.
	filtRec := getPage(t, srv, cookie, "/queue/export.csv?tab=work&q=evil_macro", false, "")
	filtRows, err := csv.NewReader(bytes.NewReader(bytes.TrimPrefix(filtRec.Body.Bytes(), []byte{0xEF, 0xBB, 0xBF}))).ReadAll()
	if err != nil || len(filtRows) != 2 || filtRows[1][0] != "acc_inj2" {
		t.Fatalf("filtered export mismatch: err=%v rows=%v", err, filtRows)
	}
}

func TestQueueSearchSignalsOOBAndCustomerNextPipeline(t *testing.T) {
	cfg := defaultTestConfig()
	cfg.ControlPercent = 0
	cfg.VIPLossRub = 2000
	srv := newTestServer(t, cfg)
	cookie, csrf, _ := loginViaHTTP(t, srv, "Оператор", "top-secret-pass")

	csvBody := strings.Join([]string{
		"account_id,service_id,display_name,email,phone,balance,plan_name,price,payment_term,status,created_at,expires_at,auto_prolong",
		`acc_vip,s1,"ООО «Артём-Хост»",artem@example.test,+7 911 555-01-01,0,Dedicated,10000.00,month,active,2026-01-01,2026-12-03,0`,
		`acc_susp,s2,"ЗАО Облако",oblako@example.test,+7 933 888-03-03,0,VPS,2000.00,month,suspended,2026-01-01,2026-12-12,0`,
	}, "\n")
	if rec := postMultipartCSV(t, srv, cookie, csrf, "q.csv", []byte(csvBody), map[string]string{"as_of": "2026-12-01"}, true); rec.Code != http.StatusOK {
		t.Fatalf("import q.csv = %d", rec.Code)
	}

	// Search Cyrillic ё/е.
	recYo := getPage(t, srv, cookie, "/queue?tab=work&q=%D0%B0%D1%80%D1%82%D0%B5%D0%BC", true, "queue-table")
	if !strings.Contains(recYo.Body.String(), "ООО «Артём-Хост»") || strings.Contains(recYo.Body.String(), "ЗАО Облако") {
		t.Errorf("Cyrillic ё/е search failed: %s", recYo.Body.String())
	}

	// Signal filters.
	recSusp := getPage(t, srv, cookie, "/queue?tab=work&signal=suspended", true, "queue-table")
	if !strings.Contains(recSusp.Body.String(), "ЗАО Облако") || strings.Contains(recSusp.Body.String(), "ООО «Артём-Хост»") {
		t.Errorf("signal=suspended failed")
	}
	recExp := getPage(t, srv, cookie, "/queue?tab=work&signal=expiring_3d", true, "queue-table")
	if !strings.Contains(recExp.Body.String(), "ООО «Артём-Хост»") || strings.Contains(recExp.Body.String(), "ЗАО Облако") {
		t.Errorf("signal=expiring_3d failed")
	}
	recVIP := getPage(t, srv, cookie, "/queue?tab=work&signal=vip", true, "queue-table")
	if !strings.Contains(recVIP.Body.String(), "ООО «Артём-Хост»") || strings.Contains(recVIP.Body.String(), "ЗАО Облако") {
		t.Errorf("signal=vip failed")
	}

	// Quick skip in status=pending returns OOB #queue-header-cta, #queue-kpi-strip, #sidebar-status, #sidebar-queue-badge and omits row.
	vipID := lookupAccountID(t, srv.db, "acc_vip")
	suspID := lookupAccountID(t, srv.db, "acc_susp")
	skip1 := postForm(t, srv, cookie, csrf, fmt.Sprintf("/customers/%d/actions", vipID), url.Values{
		"status":        {"skipped"},
		"source":        {"queue"},
		"tab":           {"work"},
		"filter_status": {"pending"},
	}, true, fmt.Sprintf("queue-row-%d", vipID))
	if skip1.Code != http.StatusOK {
		t.Fatalf("quick skip1 = %d", skip1.Code)
	}
	b1 := skip1.Body.String()
	if strings.Contains(b1, fmt.Sprintf(`id="queue-row-%d"`, vipID)) {
		t.Errorf("pending quick skip must omit skipped row")
	}
	for _, want := range []string{`id="queue-header-cta"`, `id="queue-kpi-strip"`, `id="sidebar-status"`, `id="sidebar-queue-badge"`, `hx-swap-oob="outerHTML"`} {
		if !strings.Contains(b1, want) {
			t.Errorf("quick skip OOB missing %q", want)
		}
	}

	// Undo vipID, then test next=1 pipeline from customer card -> HX-Redirect to suspID, then to return_to.
	_ = postForm(t, srv, cookie, csrf, fmt.Sprintf("/customers/%d/actions", vipID), url.Values{"status": {"undone"}}, true, "action-panel")
	// Open customer card with open-redirect return_to check.
	cardBadRet := getPage(t, srv, cookie, fmt.Sprintf("/customers/%d?min_loss=0&return_to=//evil.example/phish", vipID), false, "")
	if strings.Contains(cardBadRet.Body.String(), "evil.example") {
		t.Fatal("open redirect leaked into customer card ReturnURL")
	}
	next1 := postForm(t, srv, cookie, csrf, fmt.Sprintf("/customers/%d/actions?next=1", vipID), url.Values{
		"status":    {"contacted"},
		"return_to": {"/queue?tab=work&status=pending"},
	}, true, "action-panel")
	if next1.Code != http.StatusOK || !strings.HasPrefix(next1.Header().Get("HX-Redirect"), fmt.Sprintf("/customers/%d?", suspID)) {
		t.Fatalf("next=1 first action = %d HX-Redirect=%q, want /customers/%d?...", next1.Code, next1.Header().Get("HX-Redirect"), suspID)
	}
	next2 := postForm(t, srv, cookie, csrf, fmt.Sprintf("/customers/%d/actions?next=1", suspID), url.Values{
		"status":    {"contacted"},
		"return_to": {"/queue?tab=work&status=pending"},
	}, true, "action-panel")
	if next2.Code != http.StatusOK || next2.Header().Get("HX-Redirect") != "/queue?tab=work&status=pending" {
		t.Fatalf("next=1 last action = %d HX-Redirect=%q, want /queue?tab=work&status=pending", next2.Code, next2.Header().Get("HX-Redirect"))
	}
}

func TestSEOGEOEndpointsJSONLDAndRobotsHeaders(t *testing.T) {
	t.Run("public landing with TrustedOrigins renders canonical, JSON-LD, llms.txt, favicon.ico, clean robots & sitemap, noindex on login", func(t *testing.T) {
		cfg := defaultTestConfig()
		cfg.PublicLanding = true
		cfg.DemoMode = true
		cfg.AdminPassword = ""
		cfg.TrustedOrigins = []string{"https://noriskapp.ru"}
		cfg.OperatorEmail = "support@noriskapp.ru"
		srv := newTestServer(t, cfg)

		for _, path := range []string{"/", "/landing"} {
			rec := getPage(t, srv, nil, path, false, "")
			if rec.Code != http.StatusOK {
				t.Fatalf("GET %s = %d", path, rec.Code)
			}
			body := rec.Body.String()
			for _, want := range []string{
				`<meta name="robots" content="index, follow">`,
				`<link rel="canonical" href="https://noriskapp.ru/">`,
				`<meta property="og:site_name" content="NoRisk">`,
				`<meta property="og:locale" content="ru_RU">`,
				`<meta property="og:image:alt" content="`,
				`<meta name="twitter:card" content="summary_large_image">`,
				`<link rel="icon" type="image/png" sizes="120x120" href="/static/favicon-120.png">`,
				`<link rel="apple-touch-icon" sizes="180x180" href="/static/apple-touch-icon.png">`,
			} {
				if !strings.Contains(body, want) {
					t.Errorf("GET %s missing %q", path, want)
				}
			}

			re := regexp.MustCompile(`(?s)<script type="application/ld\+json">(.*?)</script>`)
			m := re.FindStringSubmatch(body)
			if len(m) < 2 {
				t.Fatalf("GET %s missing JSON-LD script", path)
			}
			var parsed struct {
				Graph []struct {
					Type string `json:"@type"`
				} `json:"@graph"`
			}
			if err := json.Unmarshal([]byte(m[1]), &parsed); err != nil {
				t.Fatalf("GET %s invalid JSON-LD: %v", path, err)
			}
			types := map[string]bool{}
			for _, item := range parsed.Graph {
				types[item.Type] = true
			}
			for _, need := range []string{"Organization", "WebSite", "SoftwareApplication", "FAQPage"} {
				if !types[need] {
					t.Errorf("GET %s JSON-LD missing @type %q", path, need)
				}
			}
		}

		// Unique legal meta descriptions without forbidden buzzwords + JSON-LD.
		descs := map[string]bool{}
		for _, p := range []string{"/privacy", "/terms", "/contacts-requisites"} {
			rec := getPage(t, srv, nil, p, false, "")
			if rec.Code != http.StatusOK {
				t.Fatalf("GET %s = %d", p, rec.Code)
			}
			b := rec.Body.String()
			for _, forbid := range []string{"B2B", "b2b", "умный", "революционный", "экосистема", " ИИ "} {
				if strings.Contains(b, forbid) {
					t.Errorf("legal page %s contains forbidden word %q", p, forbid)
				}
			}
			mDesc := regexp.MustCompile(`<meta name="description" content="([^"]+)"`).FindStringSubmatch(b)
			if len(mDesc) < 2 || descs[mDesc[1]] {
				t.Errorf("legal page %s missing unique meta description: %v", p, mDesc)
			} else {
				descs[mDesc[1]] = true
			}
			if !strings.Contains(b, `"BreadcrumbList"`) {
				t.Errorf("legal page %s missing BreadcrumbList JSON-LD", p)
			}
		}

		// GET /llms.txt
		llmsRec := getPage(t, srv, nil, "/llms.txt", false, "")
		if llmsRec.Code != http.StatusOK {
			t.Fatalf("GET /llms.txt = %d, want 200", llmsRec.Code)
		}
		if ct := llmsRec.Header().Get("Content-Type"); !strings.Contains(ct, "text/plain; charset=utf-8") {
			t.Errorf("/llms.txt Content-Type = %q", ct)
		}
		if cc := llmsRec.Header().Get("Cache-Control"); cc != "public, max-age=3600" {
			t.Errorf("/llms.txt Cache-Control = %q", cc)
		}
		llmsBody := llmsRec.Body.String()
		if !strings.Contains(llmsBody, "BILLmanager 6") || !strings.Contains(llmsBody, "support@noriskapp.ru") {
			t.Errorf("/llms.txt missing expected sections: %s", llmsBody)
		}
		if strings.Contains(strings.ToLower(llmsBody), "github") {
			t.Errorf("/llms.txt must not link to github")
		}

		// GET /favicon.ico
		favRec := getPage(t, srv, nil, "/favicon.ico", false, "")
		if favRec.Code != http.StatusOK || favRec.Header().Get("Content-Type") != "image/png" || favRec.Header().Get("Cache-Control") != "public, max-age=86400" {
			t.Fatalf("GET /favicon.ico = %d ct=%q cc=%q", favRec.Code, favRec.Header().Get("Content-Type"), favRec.Header().Get("Cache-Control"))
		}

		// GET /robots.txt
		robRec := getPage(t, srv, nil, "/robots.txt", false, "")
		robBody := robRec.Body.String()
		for _, want := range []string{"User-agent: GPTBot", "Allow: /llms.txt", "Disallow: /login", "Clean-param: utm_source&utm_medium&utm_campaign&utm_content&utm_term&feedback /"} {
			if !strings.Contains(robBody, want) {
				t.Errorf("/robots.txt missing %q", want)
			}
		}
		if cnt := strings.Count(robBody, "User-agent: Yandex"); cnt != 1 {
			t.Errorf("/robots.txt User-agent: Yandex count = %d, want 1:\n%s", cnt, robBody)
		} else {
			var yandexBlock string
			for _, block := range strings.Split(robBody, "\n\n") {
				if strings.HasPrefix(block, "User-agent: Yandex\n") {
					yandexBlock = block
					break
				}
			}
			if yandexBlock == "" {
				t.Errorf("/robots.txt missing dedicated User-agent: Yandex block:\n%s", robBody)
			} else {
				for _, want := range []string{
					"Allow: /$\n",
					"Allow: /landing\n",
					"Allow: /llms.txt\n",
					"Allow: /privacy\n",
					"Allow: /terms\n",
					"Allow: /contacts-requisites\n",
					"Allow: /static/\n",
					"Disallow: /queue\n",
					"Disallow: /import\n",
					"Disallow: /customers/\n",
					"Disallow: /report\n",
					"Disallow: /login\n",
					"Disallow: /logout\n",
					"Disallow: /demo/\n",
					"Disallow: /feedback\n",
					"Clean-param: utm_source&utm_medium&utm_campaign&utm_content&utm_term&feedback /",
				} {
					if !strings.Contains(yandexBlock, want) {
						t.Errorf("User-agent: Yandex block missing %q:\n%s", want, yandexBlock)
					}
				}
			}
		}
		if robRec.Header().Get("Cache-Control") != "public, max-age=3600" {
			t.Errorf("/robots.txt Cache-Control = %q", robRec.Header().Get("Cache-Control"))
		}

		// GET /login has X-Robots-Tag: noindex, nofollow
		loginRec := getPage(t, srv, nil, "/login", false, "")
		if loginRec.Header().Get("X-Robots-Tag") != "noindex, nofollow" || !strings.Contains(loginRec.Body.String(), `<meta name="robots" content="noindex, nofollow">`) {
			t.Errorf("GET /login missing noindex header/meta: hdr=%q", loginRec.Header().Get("X-Robots-Tag"))
		}

		// Protected pages have X-Robots-Tag: noindex, nofollow
		cookie, _, _ := loginViaHTTP(t, srv, "", "")
		qRec := getPage(t, srv, cookie, "/queue", false, "")
		if qRec.Header().Get("X-Robots-Tag") != "noindex, nofollow" {
			t.Errorf("GET /queue missing X-Robots-Tag: noindex, nofollow; got %q", qRec.Header().Get("X-Robots-Tag"))
		}
	})

	t.Run("private mode sets X-Robots-Tag noindex and returns 404 for /llms.txt", func(t *testing.T) {
		cfg := defaultTestConfig()
		cfg.PublicLanding = false
		srv := newTestServer(t, cfg)

		llmsRec := getPage(t, srv, nil, "/llms.txt", false, "")
		if llmsRec.Code != http.StatusNotFound {
			t.Fatalf("private /llms.txt = %d, want 404", llmsRec.Code)
		}
		loginRec := getPage(t, srv, nil, "/login", false, "")
		if loginRec.Header().Get("X-Robots-Tag") != "noindex, nofollow" {
			t.Fatalf("private /login X-Robots-Tag = %q, want noindex, nofollow", loginRec.Header().Get("X-Robots-Tag"))
		}
	})
}

func TestConfigValidationForBillingURLAndTimezone(t *testing.T) {
	if _, err := config.Load(func(k string) (string, bool) {
		if k == "NORISK_ADMIN_PASSWORD" {
			return "secret", true
		}
		if k == "NORISK_BILLING_ACCOUNT_URL" {
			return "https://user:pass@bill.example.ru/{account_id}", true
		}
		return "", false
	}); err == nil {
		t.Fatal("expected error for userinfo in NORISK_BILLING_ACCOUNT_URL")
	}

	if _, err := config.Load(func(k string) (string, bool) {
		if k == "NORISK_ADMIN_PASSWORD" {
			return "secret", true
		}
		if k == "NORISK_TIMEZONE" {
			return "Bad/Zone", true
		}
		return "", false
	}); err == nil {
		t.Fatal("expected error for invalid NORISK_TIMEZONE")
	}
}

func TestHSTSAndWWWCanonicalRedirect(t *testing.T) {
	const wantHSTS = "max-age=31536000; includeSubDomains"

	t.Run("HSTS set when CookieSecure=true or trusted X-Forwarded-Proto=https, omitted on untrusted HTTP", func(t *testing.T) {
		cfgSecure := defaultTestConfig()
		cfgSecure.CookieSecure = true
		srvSecure := newTestServer(t, cfgSecure)

		reqSecure := httptest.NewRequest(http.MethodGet, "http://noriskapp.ru/login", nil)
		recSecure := httptest.NewRecorder()
		srvSecure.Handler().ServeHTTP(recSecure, reqSecure)
		if got := recSecure.Header().Get("Strict-Transport-Security"); got != wantHSTS {
			t.Fatalf("CookieSecure=true HSTS = %q, want %q", got, wantHSTS)
		}

		cfgProxy := defaultTestConfig()
		cfgProxy.CookieSecure = false
		cfgProxy.TrustedProxies = []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}
		srvProxy := newTestServer(t, cfgProxy)

		reqTrusted := httptest.NewRequest(http.MethodGet, "http://noriskapp.ru/login", nil)
		reqTrusted.RemoteAddr = "10.1.2.3:4567"
		reqTrusted.Header.Set("X-Forwarded-Proto", "https")
		recTrusted := httptest.NewRecorder()
		srvProxy.Handler().ServeHTTP(recTrusted, reqTrusted)
		if got := recTrusted.Header().Get("Strict-Transport-Security"); got != wantHSTS {
			t.Fatalf("trusted proxy HTTPS HSTS = %q, want %q", got, wantHSTS)
		}

		reqUntrusted := httptest.NewRequest(http.MethodGet, "http://noriskapp.ru/login", nil)
		reqUntrusted.RemoteAddr = "198.51.100.10:4567"
		reqUntrusted.Header.Set("X-Forwarded-Proto", "https")
		recUntrusted := httptest.NewRecorder()
		srvProxy.Handler().ServeHTTP(recUntrusted, reqUntrusted)
		if got := recUntrusted.Header().Get("Strict-Transport-Security"); got != "" {
			t.Fatalf("untrusted proxy HTTP HSTS = %q, want empty", got)
		}

		cfgEmpty := defaultTestConfig()
		cfgEmpty.CookieSecure = false
		srvEmpty := newTestServer(t, cfgEmpty)

		reqEmpty := httptest.NewRequest(http.MethodGet, "http://noriskapp.ru/login", nil)
		reqEmpty.RemoteAddr = "127.0.0.1:4567"
		reqEmpty.Header.Set("X-Forwarded-Proto", "https")
		recEmpty := httptest.NewRecorder()
		srvEmpty.Handler().ServeHTTP(recEmpty, reqEmpty)
		if got := recEmpty.Header().Get("Strict-Transport-Security"); got != "" {
			t.Fatalf("empty TrustedProxies HTTP HSTS = %q, want empty", got)
		}
	})

	t.Run("GET www.<apex> redirects 301 to canonical origin with query and HSTS, blocks //evil.com, skips POST", func(t *testing.T) {
		cfg := defaultTestConfig()
		cfg.PublicLanding = true
		cfg.CookieSecure = true
		cfg.TrustedOrigins = []string{"https://noriskapp.ru"}
		srv := newTestServer(t, cfg)

		req := httptest.NewRequest(http.MethodGet, "https://www.noriskapp.ru/landing?utm_source=test", nil)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusMovedPermanently {
			t.Fatalf("GET www.noriskapp.ru status = %d, want 301", rec.Code)
		}
		if loc := rec.Header().Get("Location"); loc != "https://noriskapp.ru/landing?utm_source=test" {
			t.Fatalf("GET www.noriskapp.ru Location = %q, want https://noriskapp.ru/landing?utm_source=test", loc)
		}
		if got := rec.Header().Get("Strict-Transport-Security"); got != wantHSTS {
			t.Fatalf("301 response HSTS = %q, want %q", got, wantHSTS)
		}

		evilReq := httptest.NewRequest(http.MethodGet, "https://www.noriskapp.ru//evil.com", nil)
		evilRec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(evilRec, evilReq)
		if evilRec.Code != http.StatusMovedPermanently {
			t.Fatalf("GET //evil.com status = %d, want 301", evilRec.Code)
		}
		evilLoc := evilRec.Header().Get("Location")
		if evilLoc != "https://noriskapp.ru/evil.com" {
			t.Fatalf("GET //evil.com Location = %q, want https://noriskapp.ru/evil.com", evilLoc)
		}
		parsed, err := url.Parse(evilLoc)
		if err != nil || parsed.Scheme != "https" || parsed.Host != "noriskapp.ru" {
			t.Fatalf("GET //evil.com produced unsafe redirect target %q (err=%v)", evilLoc, err)
		}

		postReq := httptest.NewRequest(http.MethodPost, "https://www.noriskapp.ru/demo/start", nil)
		postRec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(postRec, postReq)
		if postRec.Code == http.StatusMovedPermanently {
			t.Fatalf("POST www.noriskapp.ru must not return 301, got %d (Location=%q)", postRec.Code, postRec.Header().Get("Location"))
		}

		// Edge case 1: path /\evil.com must stay pinned to canonical origin (no open redirect).
		backslashReq := httptest.NewRequest(http.MethodGet, "https://www.noriskapp.ru/", nil)
		backslashReq.URL.Path = "/\\evil.com"
		backslashRec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(backslashRec, backslashReq)
		if backslashRec.Code != http.StatusMovedPermanently {
			t.Fatalf("GET /\\evil.com status = %d, want 301", backslashRec.Code)
		}
		backslashLoc := backslashRec.Header().Get("Location")
		if strings.HasPrefix(backslashLoc, "//") || strings.HasPrefix(backslashLoc, "/\\") {
			t.Fatalf("GET /\\evil.com returned relative open-redirect Location %q", backslashLoc)
		}
		backslashParsed, err := url.Parse(backslashLoc)
		if err != nil || backslashParsed.Scheme != "https" || backslashParsed.Host != "noriskapp.ru" {
			t.Fatalf("GET /\\evil.com produced unsafe redirect target %q (err=%v)", backslashLoc, err)
		}

		// Edge case 2: HEAD www.<apex> also redirects 301 to canonical origin with query and HSTS.
		headReq := httptest.NewRequest(http.MethodHead, "https://www.noriskapp.ru/landing?utm_source=head", nil)
		headRec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(headRec, headReq)
		if headRec.Code != http.StatusMovedPermanently {
			t.Fatalf("HEAD www.noriskapp.ru status = %d, want 301", headRec.Code)
		}
		if loc := headRec.Header().Get("Location"); loc != "https://noriskapp.ru/landing?utm_source=head" {
			t.Fatalf("HEAD www.noriskapp.ru Location = %q, want https://noriskapp.ru/landing?utm_source=head", loc)
		}
		if got := headRec.Header().Get("Strict-Transport-Security"); got != wantHSTS {
			t.Fatalf("HEAD 301 response HSTS = %q, want %q", got, wantHSTS)
		}
	})

	t.Run("www canonical redirect disabled when TrustedOrigins is nil or PublicLanding is false", func(t *testing.T) {
		cfgNoOrigin := defaultTestConfig()
		cfgNoOrigin.PublicLanding = true
		cfgNoOrigin.CookieSecure = true
		cfgNoOrigin.TrustedOrigins = nil
		srvNoOrigin := newTestServer(t, cfgNoOrigin)

		reqNoOrigin := httptest.NewRequest(http.MethodGet, "https://www.noriskapp.ru/login", nil)
		recNoOrigin := httptest.NewRecorder()
		srvNoOrigin.Handler().ServeHTTP(recNoOrigin, reqNoOrigin)
		if recNoOrigin.Code == http.StatusMovedPermanently {
			t.Fatalf("TrustedOrigins=nil must not redirect www, got 301 (Location=%q)", recNoOrigin.Header().Get("Location"))
		}
		if got := recNoOrigin.Header().Get("Strict-Transport-Security"); got != wantHSTS {
			t.Fatalf("TrustedOrigins=nil HSTS = %q, want %q", got, wantHSTS)
		}

		cfgNoLanding := defaultTestConfig()
		cfgNoLanding.PublicLanding = false
		cfgNoLanding.CookieSecure = true
		cfgNoLanding.TrustedOrigins = []string{"https://noriskapp.ru"}
		srvNoLanding := newTestServer(t, cfgNoLanding)

		reqNoLanding := httptest.NewRequest(http.MethodGet, "https://www.noriskapp.ru/login", nil)
		recNoLanding := httptest.NewRecorder()
		srvNoLanding.Handler().ServeHTTP(recNoLanding, reqNoLanding)
		if recNoLanding.Code == http.StatusMovedPermanently {
			t.Fatalf("PublicLanding=false must not redirect www, got 301 (Location=%q)", recNoLanding.Header().Get("Location"))
		}
		if got := recNoLanding.Header().Get("Strict-Transport-Security"); got != wantHSTS {
			t.Fatalf("PublicLanding=false HSTS = %q, want %q", got, wantHSTS)
		}
	})
}

func TestCalculatorCSVCheckLLMsAndStaticTools(t *testing.T) {
	t.Run("public tools, calculator, llms.txt, sitemap.xml, robots.txt, and static assets", func(t *testing.T) {
		cfg := defaultTestConfig()
		cfg.PublicLanding = true
		cfg.DemoMode = true
		cfg.AdminPassword = ""
		cfg.TrustedOrigins = []string{"https://noriskapp.ru"}
		cfg.OperatorEmail = "support@noriskapp.ru"
		srv := newTestServer(t, cfg)

		// 1. GET /tools/csv-check -> 200, canonical, WebApplication + BreadcrumbList JSON-LD, 0 inline script/style, strict CSP.
		toolRec := getPage(t, srv, nil, "/tools/csv-check", false, "")
		if toolRec.Code != http.StatusOK {
			t.Fatalf("GET /tools/csv-check = %d, want 200", toolRec.Code)
		}
		csp := toolRec.Header().Get("Content-Security-Policy")
		if !strings.Contains(csp, "script-src 'self'") || strings.Contains(csp, "'unsafe-inline'") {
			t.Errorf("GET /tools/csv-check unexpected CSP: %q", csp)
		}
		toolBody := toolRec.Body.String()
		for _, want := range []string{
			`<link rel="canonical" href="https://noriskapp.ru/tools/csv-check">`,
			`<meta name="description" content="`,
			`data-testid="csv-file-input"`,
			`data-testid="csv-validation-status"`,
			`data-testid="csv-summary"`,
			`data-testid="csv-errors-table"`,
			`data-testid="download-services-template"`,
			`data-testid="download-clients-template"`,
		} {
			if !strings.Contains(toolBody, want) {
				t.Errorf("GET /tools/csv-check missing %q", want)
			}
		}
		csvValidatorScriptRe := regexp.MustCompile(`<script src="/static/csv-validator\.js\?v=[0-9a-f]{8}" defer></script>`)
		if !csvValidatorScriptRe.MatchString(toolBody) {
			t.Errorf("GET /tools/csv-check missing versioned csv-validator.js script tag with defer")
		}
		if strings.Contains(toolBody, "<form ") || strings.Contains(toolBody, "style=") {
			t.Errorf("GET /tools/csv-check must not contain <form or inline style=")
		}
		// Ensure zero inline executable <script> tags (only application/ld+json and external src= allowed).
		scriptTagRe := regexp.MustCompile(`(?is)<script\b([^>]*)>(.*?)</script>`)
		for _, m := range scriptTagRe.FindAllStringSubmatch(toolBody, -1) {
			attrs, inner := m[1], strings.TrimSpace(m[2])
			if strings.Contains(attrs, `type="application/ld+json"`) {
				continue
			}
			if !strings.Contains(attrs, "src=") || inner != "" {
				t.Errorf("GET /tools/csv-check contains inline script: attrs=%q inner=%q", attrs, inner)
			}
		}

		jsonLDRe := regexp.MustCompile(`(?s)<script type="application/ld\+json">(.*?)</script>`)
		jsonLDMatch := jsonLDRe.FindStringSubmatch(toolBody)
		if len(jsonLDMatch) < 2 {
			t.Fatalf("GET /tools/csv-check missing JSON-LD script")
		}
		var parsedToolLD struct {
			Graph []struct {
				Type string `json:"@type"`
			} `json:"@graph"`
		}
		if err := json.Unmarshal([]byte(jsonLDMatch[1]), &parsedToolLD); err != nil {
			t.Fatalf("GET /tools/csv-check invalid JSON-LD: %v", err)
		}
		toolTypes := map[string]bool{}
		for _, item := range parsedToolLD.Graph {
			toolTypes[item.Type] = true
		}
		for _, need := range []string{"WebApplication", "BreadcrumbList"} {
			if !toolTypes[need] {
				t.Errorf("GET /tools/csv-check JSON-LD missing @type %q", need)
			}
		}

		// 2. Landing contains #calculator, 4 calculator fields, churn-calc.js, link to /tools/csv-check, and no inline script/style.
		landRec := getPage(t, srv, nil, "/", false, "")
		if landRec.Code != http.StatusOK {
			t.Fatalf("GET / = %d, want 200", landRec.Code)
		}
		landBody := landRec.Body.String()
		for _, want := range []string{
			`id="calculator"`,
			`data-testid="churn-calculator"`,
			`data-testid="calc-clients"`,
			`data-testid="calc-avg-mrr"`,
			`data-testid="calc-churn-pct"`,
			`data-testid="calc-silent-share-pct"`,
			`data-testid="calc-monthly-loss"`,
			`data-testid="calc-annual-loss"`,
			`data-testid="calc-addressable-risk"`,
			`data-testid="calc-retention-range"`,
			`data-testid="calc-disclaimer"`,
			`data-testid="calc-cta-feedback"`,
			`href="/tools/csv-check"`,
		} {
			if !strings.Contains(landBody, want) {
				t.Errorf("GET / missing %q", want)
			}
		}
		churnCalcScriptRe := regexp.MustCompile(`<script src="/static/churn-calc\.js\?v=[0-9a-f]{8}" defer></script>`)
		if !churnCalcScriptRe.MatchString(landBody) {
			t.Errorf("GET / missing versioned churn-calc.js script tag with defer")
		}
		if strings.Contains(landBody, "style=") {
			t.Errorf("GET / must not contain inline style=")
		}
		for _, m := range scriptTagRe.FindAllStringSubmatch(landBody, -1) {
			attrs, inner := m[1], strings.TrimSpace(m[2])
			if strings.Contains(attrs, `type="application/ld+json"`) {
				continue
			}
			if !strings.Contains(attrs, "src=") || inner != "" {
				t.Errorf("GET / contains inline script: attrs=%q inner=%q", attrs, inner)
			}
		}

		// 3. /sitemap.xml contains /tools/csv-check.
		mapRec := getPage(t, srv, nil, "/sitemap.xml", false, "")
		if mapRec.Code != http.StatusOK {
			t.Fatalf("GET /sitemap.xml = %d, want 200", mapRec.Code)
		}
		if !strings.Contains(mapRec.Body.String(), "<loc>https://noriskapp.ru/tools/csv-check</loc>") {
			t.Errorf("/sitemap.xml missing /tools/csv-check:\n%s", mapRec.Body.String())
		}

		// 4. /robots.txt contains Allow: /tools/ in both general & single User-agent: Yandex block.
		robRec := getPage(t, srv, nil, "/robots.txt", false, "")
		if robRec.Code != http.StatusOK {
			t.Fatalf("GET /robots.txt = %d, want 200", robRec.Code)
		}
		robBody := robRec.Body.String()
		if cnt := strings.Count(robBody, "User-agent: Yandex"); cnt != 1 {
			t.Errorf("/robots.txt User-agent: Yandex count = %d, want 1:\n%s", cnt, robBody)
		}
		if cnt := strings.Count(robBody, "Allow: /tools/\n"); cnt != 2 {
			t.Errorf("/robots.txt Allow: /tools/ count = %d, want 2 (general + Yandex):\n%s", cnt, robBody)
		}

		// 5. /llms.txt contains ## Ключевые факты, markdown links to /tools/csv-check and /#calculator.
		llmsRec := getPage(t, srv, nil, "/llms.txt", false, "")
		if llmsRec.Code != http.StatusOK {
			t.Fatalf("GET /llms.txt = %d, want 200", llmsRec.Code)
		}
		llmsBody := llmsRec.Body.String()
		for _, want := range []string{
			"## Ключевые факты",
			"](https://noriskapp.ru/tools/csv-check)",
			"](https://noriskapp.ru/#calculator)",
		} {
			if !strings.Contains(llmsBody, want) {
				t.Errorf("/llms.txt missing %q:\n%s", want, llmsBody)
			}
		}

		// 6. Static templates and JS scripts are served cleanly (200 OK) and safe.
		for _, assetPath := range []string{
			"/static/templates/billmanager-services-template.csv",
			"/static/templates/billmanager-clients-template.csv",
			"/static/churn-calc.js",
			"/static/csv-validator.js",
		} {
			rec := getPage(t, srv, nil, assetPath, false, "")
			if rec.Code != http.StatusOK || rec.Body.Len() == 0 {
				t.Fatalf("GET %s = %d len=%d, want 200 non-empty", assetPath, rec.Code, rec.Body.Len())
			}
			if strings.HasSuffix(assetPath, ".js") {
				jsBody := rec.Body.String()
				for _, forbid := range []string{"innerHTML", "fetch(", "XMLHttpRequest", "localStorage", "sessionStorage", "document.cookie"} {
					if strings.Contains(jsBody, forbid) {
						t.Errorf("%s must not contain %q", assetPath, forbid)
					}
				}
			}
		}

		// Verify synthetic templates parse cleanly with domain.ParseSplitCSV (5 accounts, 5 services).
		svcRec := getPage(t, srv, nil, "/static/templates/billmanager-services-template.csv", false, "")
		cliRec := getPage(t, srv, nil, "/static/templates/billmanager-clients-template.csv", false, "")
		snap, err := domain.ParseSplitCSV(bytes.NewReader(svcRec.Body.Bytes()), bytes.NewReader(cliRec.Body.Bytes()), domain.CSVParseOptions{
			PriceUnit: domain.PriceUnitRub,
			Currency:  domain.DefaultCurrency,
		})
		if err != nil {
			t.Fatalf("ParseSplitCSV on static templates failed: %v", err)
		}
		if len(snap.Accounts) != 5 || len(snap.ServicesByID) != 5 {
			t.Fatalf("static templates parsed accounts=%d services=%d, want 5/5", len(snap.Accounts), len(snap.ServicesByID))
		}
	})

	t.Run("GET /tools/csv-check returns 404 when PublicLanding is false", func(t *testing.T) {
		cfg := defaultTestConfig()
		cfg.PublicLanding = false
		srv := newTestServer(t, cfg)

		rec := getPage(t, srv, nil, "/tools/csv-check", false, "")
		if rec.Code != http.StatusNotFound {
			t.Fatalf("private GET /tools/csv-check = %d, want 404", rec.Code)
		}
	})
}
