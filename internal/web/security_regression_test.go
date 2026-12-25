package web

import (
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"norisk/internal/storage"
)

type failOnReadReader struct {
	t *testing.T
}

func (f failOnReadReader) Read(p []byte) (int, error) {
	f.t.Helper()
	f.t.Fatal("request body must NOT be read or buffered before DemoMode/media-type guard")
	return 0, errors.New("unexpected read")
}

func TestSessionStore_PreAuthLimitNeverEvictsAuthenticated(t *testing.T) {
	if preAuthSessionTTL != 15*time.Minute {
		t.Fatalf("preAuthSessionTTL = %v, want 15m", preAuthSessionTTL)
	}

	store := NewSessionStore(DefaultSessionTTL)
	defer store.Close()

	// Create authenticated sessions that must NEVER be evicted by a pre-auth flood.
	auth1, err := store.CreateAuthenticated("Оператор 1")
	if err != nil {
		t.Fatalf("CreateAuthenticated 1: %v", err)
	}
	auth2, err := store.CreateAuthenticated("Оператор 2")
	if err != nil {
		t.Fatalf("CreateAuthenticated 2: %v", err)
	}

	// Flood pre-auth pool well beyond maxPreAuthSessions (2048).
	var firstPreID, lastPreID string
	for i := 0; i < maxPreAuthSessions+300; i++ {
		ps, err := store.CreatePreAuth()
		if err != nil {
			t.Fatalf("CreatePreAuth %d: %v", i, err)
		}
		if i == 0 {
			firstPreID = ps.ID
		}
		lastPreID = ps.ID
	}

	preCount, authCount := store.Counts()
	if preCount != maxPreAuthSessions {
		t.Fatalf("preAuth count = %d, want %d", preCount, maxPreAuthSessions)
	}
	if authCount != 2 {
		t.Fatalf("auth count = %d, want 2", authCount)
	}

	// Oldest pre-auth session was evicted; newest remains.
	if _, ok := store.Get(firstPreID); ok {
		t.Fatal("oldest pre-auth session should have been evicted")
	}
	if _, ok := store.Get(lastPreID); !ok {
		t.Fatal("newest pre-auth session should still be present")
	}

	// Authenticated sessions are completely unaffected.
	if got, ok := store.Get(auth1.ID); !ok || !got.Authenticated || got.OperatorName != "Оператор 1" {
		t.Fatalf("auth1 session was evicted or corrupted: ok=%v sess=%+v", ok, got)
	}
	if got, ok := store.Get(auth2.ID); !ok || !got.Authenticated || got.OperatorName != "Оператор 2" {
		t.Fatalf("auth2 session was evicted or corrupted: ok=%v sess=%+v", ok, got)
	}

	// Authenticated pool is capped at maxAuthSessions (256) and evicts oldest auth without touching pre-auth.
	var lastAuthID string
	for i := 0; i < maxAuthSessions+20; i++ {
		as, err := store.CreateAuthenticated(fmt.Sprintf("Op-%d", i))
		if err != nil {
			t.Fatalf("CreateAuthenticated %d: %v", i, err)
		}
		lastAuthID = as.ID
	}
	preCount, authCount = store.Counts()
	if authCount != maxAuthSessions {
		t.Fatalf("auth count = %d, want %d", authCount, maxAuthSessions)
	}
	if preCount != maxPreAuthSessions {
		t.Fatalf("preAuth count changed during auth eviction: got %d, want %d", preCount, maxPreAuthSessions)
	}
	if _, ok := store.Get(auth1.ID); ok {
		t.Fatal("oldest auth session should have been evicted when exceeding maxAuthSessions")
	}
	if _, ok := store.Get(lastAuthID); !ok {
		t.Fatal("newest auth session should be present")
	}
}

func TestLoginRateLimit429_AuditLogNoSecret_AndFailDelay(t *testing.T) {
	// Verify NewServer defaults loginFailDelay to 250ms.
	db, err := storage.OpenInMemory(context.Background())
	if err != nil {
		t.Fatalf("OpenInMemory: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	logBuf := &lockedBuffer{}
	logger := slog.New(slog.NewTextHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	srv, err := NewServer(defaultTestConfig(), db, logger)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	t.Cleanup(srv.Close)

	if srv.loginFailDelay != 250*time.Millisecond {
		t.Fatalf("default loginFailDelay = %v, want 250ms", srv.loginFailDelay)
	}

	// Use a short non-zero delay for the first failed attempt to verify delay executes, then 0 for speed.
	srv.loginFailDelay = 20 * time.Millisecond

	getRec := httptest.NewRecorder()
	getReq := httptest.NewRequest(http.MethodGet, "http://example.local/login", nil)
	getReq.RemoteAddr = "198.51.100.10:55555"
	srv.Handler().ServeHTTP(getRec, getReq)
	preCookie := extractCookie(t, getRec.Result(), SessionCookieName)
	preCSRF := extractCSRFFromHTML(t, getRec.Body.String())

	const wrongSecret = "SuperSecretWrongPassword!999"
	const operatorPII = "Иван Секретный"

	postBadLogin := func(remoteAddr string) *httptest.ResponseRecorder {
		form := url.Values{
			"_csrf":         {preCSRF},
			"operator_name": {operatorPII},
			"password":      {wrongSecret},
		}
		req := httptest.NewRequest(http.MethodPost, "http://example.local/login", strings.NewReader(form.Encode()))
		req.RemoteAddr = remoteAddr
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", "http://example.local")
		req.AddCookie(preCookie)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	start := time.Now()
	rec1 := postBadLogin("198.51.100.10:55555")
	elapsed := time.Since(start)
	if rec1.Code != http.StatusUnauthorized {
		t.Fatalf("attempt 1 status = %d, want 401", rec1.Code)
	}
	if elapsed < 15*time.Millisecond {
		t.Errorf("failed login elapsed = %v, expected at least configured delay", elapsed)
	}

	srv.loginFailDelay = 0
	for i := 2; i <= defaultLoginMaxFailures; i++ {
		rec := postBadLogin(fmt.Sprintf("198.51.100.10:%d", 55555+i))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d status = %d, want 401", i, rec.Code)
		}
	}

	// 11th attempt from same IP (different port) -> 429 Too Many Requests + Retry-After + friendly login message.
	blocked := postBadLogin("198.51.100.10:60000")
	if blocked.Code != http.StatusTooManyRequests {
		t.Fatalf("11th attempt status = %d, want 429; body=%s", blocked.Code, blocked.Body.String())
	}
	retryAfter := blocked.Header().Get("Retry-After")
	secs, convErr := strconv.Atoi(retryAfter)
	if convErr != nil || secs < 1 {
		t.Fatalf("Retry-After = %q, want positive integer seconds", retryAfter)
	}
	if !strings.Contains(blocked.Body.String(), "Слишком много неудачных попыток входа") {
		t.Errorf("429 login page missing Russian rate-limit message: %s", blocked.Body.String())
	}

	// Another IP must NOT be blocked by the first IP's rate limit.
	otherIP := postBadLogin("198.51.100.99:44444")
	if otherIP.Code != http.StatusUnauthorized {
		t.Fatalf("other IP status = %d, want 401 (not 429)", otherIP.Code)
	}

	// Audit log must contain anonymized warning and NEVER contain passwords or operator PII.
	logs := logBuf.String()
	if !strings.Contains(logs, "login failed") {
		t.Errorf("expected 'login failed' warning in logs: %s", logs)
	}
	if !strings.Contains(logs, "login rate limited") {
		t.Errorf("expected 'login rate limited' warning in logs: %s", logs)
	}
	for _, secret := range []string{wrongSecret, defaultTestConfig().AdminPassword, operatorPII} {
		if strings.Contains(logs, secret) {
			t.Errorf("logs leaked sensitive value %q: %s", secret, logs)
		}
	}

	// Verify rate limiter itself has a hard memory cap (cannot OOM).
	bounded := newLoginRateLimiter(10, 5*time.Minute, 32)
	defer bounded.Close()
	for i := 0; i < 100; i++ {
		bounded.RecordFailure(fmt.Sprintf("203.0.113.%d", i))
	}
	if got := bounded.Len(); got != 32 {
		t.Fatalf("bounded rate limiter Len = %d, want 32", got)
	}
}

func TestMultipartGuards_415OnNonImport_403DemoNoRead_And422Over21MiB(t *testing.T) {
	t.Run("POST /login with multipart/form-data returns 415", func(t *testing.T) {
		srv := newTestServer(t, defaultTestConfig())

		getRec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, "http://example.local/login", nil))
		preCookie := extractCookie(t, getRec.Result(), SessionCookieName)

		req := httptest.NewRequest(http.MethodPost, "http://example.local/login", failOnReadReader{t: t})
		req.Header.Set("Content-Type", "multipart/form-data; boundary=----norisk")
		req.Header.Set("Origin", "http://example.local")
		req.AddCookie(preCookie)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusUnsupportedMediaType {
			t.Fatalf("POST /login multipart status = %d, want 415", rec.Code)
		}

		// Also reject unauthenticated multipart POST /login with 415 without reading body.
		unauthReq := httptest.NewRequest(http.MethodPost, "http://example.local/login", failOnReadReader{t: t})
		unauthReq.Header.Set("Content-Type", "multipart/form-data; boundary=----norisk")
		unauthRec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(unauthRec, unauthReq)
		if unauthRec.Code != http.StatusUnsupportedMediaType {
			t.Fatalf("unauthenticated POST /login multipart status = %d, want 415", unauthRec.Code)
		}
	})

	t.Run("non-import protected POST routes reject multipart with 415 and enforce 64KiB body cap", func(t *testing.T) {
		srv := newTestServer(t, defaultTestConfig())
		cookie, csrf, _ := loginViaHTTP(t, srv, "Оператор", "top-secret-pass")

		for _, path := range []string{"/logout", "/customers/1/actions", "/customers/1/erase"} {
			req := httptest.NewRequest(http.MethodPost, "http://example.local"+path, failOnReadReader{t: t})
			req.Header.Set("Content-Type", "multipart/form-data; boundary=----norisk")
			req.Header.Set("X-CSRF-Token", csrf)
			req.Header.Set("Origin", "http://example.local")
			req.AddCookie(cookie)
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)
			if rec.Code != http.StatusUnsupportedMediaType {
				t.Errorf("POST %s multipart status = %d, want 415", path, rec.Code)
			}
		}

		// > 64 KiB form body on POST /customers/1/actions -> 413 Request Entity Too Large.
		hugeBody := "status=contacted&note=" + strings.Repeat("a", maxFormBodyBytes+1024)
		bigReq := httptest.NewRequest(http.MethodPost, "http://example.local/customers/1/actions", strings.NewReader(hugeBody))
		bigReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		bigReq.Header.Set("X-CSRF-Token", csrf)
		bigReq.Header.Set("Origin", "http://example.local")
		bigReq.AddCookie(cookie)
		bigRec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(bigRec, bigReq)
		if bigRec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("POST /customers/1/actions >64KiB status = %d, want 413", bigRec.Code)
		}

		// In normal mode (DemoMode=false), /demo/load, /demo/advance and /demo/reset return 403 WITHOUT reading body.
		for _, path := range []string{"/demo/load", "/demo/advance", "/demo/reset"} {
			req := httptest.NewRequest(http.MethodPost, "http://example.local"+path, failOnReadReader{t: t})
			req.Header.Set("Content-Type", "multipart/form-data; boundary=----norisk")
			req.Header.Set("Origin", "http://example.local")
			req.AddCookie(cookie)
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Errorf("POST %s in normal mode status = %d, want 403", path, rec.Code)
			}
		}
	})

	t.Run("POST /import in DemoMode returns 403 WITHOUT parsing multipart body", func(t *testing.T) {
		cfg := defaultTestConfig()
		cfg.DemoMode = true
		srv := newTestServer(t, cfg)
		cookie, csrf, _ := loginViaHTTP(t, srv, "", "")

		// Case 1: With X-CSRF-Token header (HTMX path) -> 403 #import-result, body never read.
		reqWithHdr := httptest.NewRequest(http.MethodPost, "http://example.local/import", failOnReadReader{t: t})
		reqWithHdr.Header.Set("Content-Type", "multipart/form-data; boundary=----norisk")
		reqWithHdr.Header.Set("X-CSRF-Token", csrf)
		reqWithHdr.Header.Set("HX-Request", "true")
		reqWithHdr.Header.Set("Origin", "http://example.local")
		reqWithHdr.AddCookie(cookie)
		recWithHdr := httptest.NewRecorder()
		srv.Handler().ServeHTTP(recWithHdr, reqWithHdr)
		if recWithHdr.Code != http.StatusForbidden {
			t.Fatalf("POST /import demo (with header) status = %d, want 403", recWithHdr.Code)
		}
		if !strings.Contains(recWithHdr.Body.String(), `id="import-result"`) {
			t.Errorf("expected #import-result in demo 403 response")
		}

		// Case 2: Without X-CSRF-Token header (plain multipart form) -> 403, body never read.
		reqNoHdr := httptest.NewRequest(http.MethodPost, "http://example.local/import", failOnReadReader{t: t})
		reqNoHdr.Header.Set("Content-Type", "multipart/form-data; boundary=----norisk")
		reqNoHdr.Header.Set("Origin", "http://example.local")
		reqNoHdr.AddCookie(cookie)
		recNoHdr := httptest.NewRecorder()
		srv.Handler().ServeHTTP(recNoHdr, reqNoHdr)
		if recNoHdr.Code != http.StatusForbidden {
			t.Fatalf("POST /import demo (without header) status = %d, want 403", recNoHdr.Code)
		}
	})

	t.Run("POST /import > 41 MiB in normal mode returns 422 (not 403)", func(t *testing.T) {
		srv := newTestServer(t, defaultTestConfig())
		cookie, csrf, _ := loginViaHTTP(t, srv, "Оператор", "top-secret-pass")

		buildOversizedMultipart := func(includeCSRFCookiedField bool, megabytes int) (*bytes.Buffer, string) {
			var buf bytes.Buffer
			mw := multipart.NewWriter(&buf)
			if includeCSRFCookiedField {
				if err := mw.WriteField("_csrf", csrf); err != nil {
					t.Fatalf("WriteField: %v", err)
				}
			}
			fw, err := mw.CreateFormFile("file", "huge.csv")
			if err != nil {
				t.Fatalf("CreateFormFile: %v", err)
			}
			chunk := bytes.Repeat([]byte("a"), 1<<20) // 1 MiB chunk
			for i := 0; i < megabytes; i++ {
				if _, err := fw.Write(chunk); err != nil {
					t.Fatalf("Write chunk %d: %v", i, err)
				}
			}
			if err := mw.Close(); err != nil {
				t.Fatalf("Close mw: %v", err)
			}
			return &buf, mw.FormDataContentType()
		}

		// Sub-case A: 22 MiB single CSV hits parser 20 MiB limit -> 422.
		body22, ct22 := buildOversizedMultipart(false, 22)
		req22 := httptest.NewRequest(http.MethodPost, "http://example.local/import", body22)
		req22.Header.Set("Content-Type", ct22)
		req22.Header.Set("X-CSRF-Token", csrf)
		req22.Header.Set("HX-Request", "true")
		req22.Header.Set("Origin", "http://example.local")
		req22.AddCookie(cookie)
		rec22 := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec22, req22)
		if rec22.Code != http.StatusUnprocessableEntity {
			t.Fatalf("POST /import 22MiB single CSV status = %d, want 422; body=%s", rec22.Code, rec22.Body.String())
		}
		if !strings.Contains(rec22.Body.String(), "превышает лимит 20 МБ") {
			t.Errorf("422 response missing 20MB limit message: %s", rec22.Body.String())
		}

		// Sub-case B: X-CSRF-Token header > 41 MiB (triggers MaxBytesError in handleImportPost).
		bodyA, ctA := buildOversizedMultipart(false, 42)
		reqA := httptest.NewRequest(http.MethodPost, "http://example.local/import", bodyA)
		reqA.Header.Set("Content-Type", ctA)
		reqA.Header.Set("X-CSRF-Token", csrf)
		reqA.Header.Set("HX-Request", "true")
		reqA.Header.Set("Origin", "http://example.local")
		reqA.AddCookie(cookie)
		recA := httptest.NewRecorder()
		srv.Handler().ServeHTTP(recA, reqA)
		if recA.Code != http.StatusUnprocessableEntity {
			t.Fatalf("POST /import >41MiB (header CSRF) status = %d, want 422; body=%s", recA.Code, recA.Body.String())
		}
		if !strings.Contains(recA.Body.String(), "превышает максимально допустимый размер") {
			t.Errorf("422 response missing file_too_large message: %s", recA.Body.String())
		}

		// Sub-case C: _csrf inside multipart body > 41 MiB (triggers MaxBytesError inside extractCSRFToken).
		bodyB, ctB := buildOversizedMultipart(true, 42)
		reqB := httptest.NewRequest(http.MethodPost, "http://example.local/import", bodyB)
		reqB.Header.Set("Content-Type", ctB)
		reqB.Header.Set("Origin", "http://example.local")
		reqB.AddCookie(cookie)
		recB := httptest.NewRecorder()
		srv.Handler().ServeHTTP(recB, reqB)
		if recB.Code != http.StatusUnprocessableEntity {
			t.Fatalf("POST /import >41MiB (form CSRF) status = %d, want 422 (not 403); body=%s", recB.Code, recB.Body.String())
		}
		if !strings.Contains(recB.Body.String(), "превышает максимально допустимый размер") {
			t.Errorf("422 response (form CSRF) missing file_too_large message: %s", recB.Body.String())
		}
	})
}

func TestActionPanelPreservedOn400_ProgressiveEnhancement_AndErased409(t *testing.T) {
	srv, _ := newTestServerWithLogs(t, defaultTestConfig())
	cookie, csrf, _ := loginViaHTTP(t, srv, "Оператор", "top-secret-pass")

	snap1 := readFixtureBytes(t, "snapshot_1.csv")
	if rec := postMultipartCSV(t, srv, cookie, csrf, "snapshot_1.csv", snap1, map[string]string{"as_of": "2026-12-01"}, true); rec.Code != http.StatusOK {
		t.Fatalf("import snapshot_1 status = %d, want 200", rec.Code)
	}
	acc101ID := lookupAccountID(t, srv.db, "acc_101")

	// 1. HTMX POST /customers/{id}/actions with >1000-rune note -> 400, #action-panel keeps controls + error.
	overlongRec := postForm(t, srv, cookie, csrf, fmt.Sprintf("/customers/%d/actions", acc101ID), url.Values{
		"status": {"contacted"},
		"note":   {strings.Repeat("Ж", 1001)},
	}, true, "action-panel")
	if overlongRec.Code != http.StatusBadRequest {
		t.Fatalf("HTMX overlong note status = %d, want 400", overlongRec.Code)
	}
	panelHTML := overlongRec.Body.String()
	for _, want := range []string{
		`id="action-panel"`,
		`data-testid="action-error"`,
		`Заметка слишком длинная`,
		`data-testid="mark-contacted-btn"`,
		`data-testid="mark-skipped-btn"`,
		`data-testid="contacted-with-note-form"`,
		`id="action-note"`,
		`data-testid="action-history"`,
	} {
		if !strings.Contains(panelHTML, want) {
			t.Errorf("HTMX 400 #action-panel missing %q; body=%s", want, panelHTML)
		}
	}
	if strings.Contains(panelHTML, "<!DOCTYPE html>") {
		t.Error("HTMX #action-panel response must not wrap full HTML layout")
	}

	// 2. Non-HTMX POST /customers/{id}/actions with >1000-rune note -> 400, full customer.html page with error & controls.
	plainOverlongRec := postForm(t, srv, cookie, csrf, fmt.Sprintf("/customers/%d/actions", acc101ID), url.Values{
		"status": {"contacted"},
		"note":   {strings.Repeat("Ж", 1001)},
	}, false, "")
	if plainOverlongRec.Code != http.StatusBadRequest {
		t.Fatalf("non-HTMX overlong note status = %d, want 400", plainOverlongRec.Code)
	}
	plainHTML := plainOverlongRec.Body.String()
	for _, want := range []string{
		"<!DOCTYPE html>",
		`data-testid="action-error"`,
		`data-testid="mark-contacted-btn"`,
		`data-testid="contacted-with-note-form"`,
	} {
		if !strings.Contains(plainHTML, want) {
			t.Errorf("non-HTMX 400 customer page missing %q", want)
		}
	}

	// 3. Non-HTMX POST /customers/{id}/erase with wrong confirm -> 400, full customer.html with EraseError (not bare <div>).
	badErasePlain := postForm(t, srv, cookie, csrf, fmt.Sprintf("/customers/%d/erase", acc101ID), url.Values{
		"confirm": {"wrong"},
	}, false, "")
	if badErasePlain.Code != http.StatusBadRequest {
		t.Fatalf("non-HTMX bad erase confirm status = %d, want 400", badErasePlain.Code)
	}
	eraseHTML := badErasePlain.Body.String()
	for _, want := range []string{
		"<!DOCTYPE html>",
		`data-testid="erase-error"`,
		"Для подтверждения обезличивания введите ровно УДАЛИТЬ.",
		`data-testid="erase-form"`,
	} {
		if !strings.Contains(eraseHTML, want) {
			t.Errorf("non-HTMX 400 erase page missing %q", want)
		}
	}

	// 4. EraseAccount -> POST /customers/{id}/actions returns 409 Conflict (not 404).
	if err := srv.cohortSvc.EraseAccount(context.Background(), acc101ID); err != nil {
		t.Fatalf("EraseAccount: %v", err)
	}
	erasedActHTMX := postForm(t, srv, cookie, csrf, fmt.Sprintf("/customers/%d/actions", acc101ID), url.Values{
		"status": {"contacted"},
	}, true, "action-panel")
	if erasedActHTMX.Code != http.StatusConflict {
		t.Fatalf("POST /actions on erased account (HTMX) status = %d, want 409; body=%s", erasedActHTMX.Code, erasedActHTMX.Body.String())
	}
	if !strings.Contains(erasedActHTMX.Body.String(), `data-testid="action-error"`) {
		t.Errorf("409 erased action missing action-error: %s", erasedActHTMX.Body.String())
	}

	erasedActPlain := postForm(t, srv, cookie, csrf, fmt.Sprintf("/customers/%d/actions", acc101ID), url.Values{
		"status": {"contacted"},
	}, false, "")
	if erasedActPlain.Code != http.StatusConflict {
		t.Fatalf("POST /actions on erased account (non-HTMX) status = %d, want 409", erasedActPlain.Code)
	}
	if !strings.Contains(erasedActPlain.Body.String(), "<!DOCTYPE html>") || !strings.Contains(erasedActPlain.Body.String(), `data-testid="error-page"`) {
		t.Errorf("non-HTMX 409 erased action should render full error.html")
	}

	// Non-existent account still returns 404 Not Found.
	missingAct := postForm(t, srv, cookie, csrf, "/customers/999999/actions", url.Values{
		"status": {"contacted"},
	}, true, "action-panel")
	if missingAct.Code != http.StatusNotFound {
		t.Fatalf("POST /actions on non-existent account status = %d, want 404", missingAct.Code)
	}
}

func TestXForwardedProtoUsesLastValueAndCacheControlHeaders(t *testing.T) {
	cfg := defaultTestConfig()
	cfg.TrustedProxies = []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}
	srv := newTestServer(t, cfg)

	cases := []struct {
		name  string
		proto string
		want  bool
	}{
		{"spoofed leading https, proxy http", "https, http", false},
		{"client http, proxy https", "http, https", true},
		{"single https", "https", true},
		{"single http", "http", false},
		{"empty header", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "http://example.local/login", nil)
			req.RemoteAddr = "127.0.0.1:4321"
			if tc.proto != "" {
				req.Header.Set("X-Forwarded-Proto", tc.proto)
			}
			if got := srv.isSecureRequest(req); got != tc.want {
				t.Fatalf("isSecureRequest(%q) = %v, want %v", tc.proto, got, tc.want)
			}

			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)
			cookie := extractCookie(t, rec.Result(), SessionCookieName)
			if cookie.Secure != tc.want {
				t.Fatalf("Set-Cookie Secure for X-Forwarded-Proto=%q = %v, want %v", tc.proto, cookie.Secure, tc.want)
			}
			if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
				t.Errorf("GET /login Cache-Control = %q, want no-store", cc)
			}
		})
	}

	t.Run("untrusted remote ignores X-Forwarded-Proto https", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "http://example.local/login", nil)
		req.RemoteAddr = "198.51.100.77:4321"
		req.Header.Set("X-Forwarded-Proto", "https")
		if srv.isSecureRequest(req) {
			t.Fatal("expected isSecureRequest=false for untrusted RemoteAddr")
		}
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		cookie := extractCookie(t, rec.Result(), SessionCookieName)
		if cookie.Secure {
			t.Fatal("expected Set-Cookie Secure=false for untrusted RemoteAddr")
		}
	})

	multiHeaderCases := []struct {
		name    string
		headers []string
		want    bool
	}{
		{"two headers http then https", []string{"http", "https"}, true},
		{"two headers https then http", []string{"https", "http"}, false},
		{"two headers https then blank", []string{"https", "   "}, true},
		{"two headers http then comma-separated https", []string{"http", "http, https"}, true},
	}
	for _, tc := range multiHeaderCases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "http://example.local/login", nil)
			req.RemoteAddr = "127.0.0.1:4321"
			for _, h := range tc.headers {
				req.Header.Add("X-Forwarded-Proto", h)
			}
			if got := srv.isSecureRequest(req); got != tc.want {
				t.Fatalf("isSecureRequest(%q) = %v, want %v", tc.headers, got, tc.want)
			}

			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)
			cookie := extractCookie(t, rec.Result(), SessionCookieName)
			if cookie.Secure != tc.want {
				t.Fatalf("Set-Cookie Secure for X-Forwarded-Proto=%q = %v, want %v", tc.headers, cookie.Secure, tc.want)
			}
		})
	}

	// Static files override Cache-Control to public, max-age=3600.
	staticRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(staticRec, httptest.NewRequest(http.MethodGet, "http://example.local/static/app.js", nil))
	if staticRec.Code != http.StatusOK {
		t.Fatalf("GET /static/app.js status = %d, want 200", staticRec.Code)
	}
	if cc := staticRec.Header().Get("Cache-Control"); cc != "public, max-age=3600" {
		t.Errorf("GET /static/app.js Cache-Control = %q, want public, max-age=3600", cc)
	}

	// Verify app.js handles 404 and unexpected 4xx in htmx:responseError.
	jsBody, err := io.ReadAll(staticRec.Body)
	if err != nil {
		t.Fatalf("read app.js: %v", err)
	}
	if !strings.Contains(string(jsBody), "status === 404") || !strings.Contains(string(jsBody), "status >= 400 && status < 500") {
		t.Errorf("app.js missing 404 / generic 4xx handling in htmx:responseError")
	}
}

func TestXSSRegression_EscapedAcrossLoginActionsAndCSV(t *testing.T) {
	const (
		p1 = `<script>alert(1)</script>`
		p2 = `"><img src=x onerror=alert(1)>`
		p3 = `</textarea><script>alert(1)</script>`
	)

	assertStrictCSP := func(t *testing.T, label string, res *http.Response) {
		t.Helper()
		csp := res.Header.Get("Content-Security-Policy")
		if !strings.Contains(csp, "script-src 'self'") {
			t.Errorf("%s CSP = %q, want script-src 'self'", label, csp)
		}
		if strings.Contains(csp, "'unsafe-inline'") || strings.Contains(csp, "'unsafe-eval'") {
			t.Errorf("%s CSP = %q must not allow unsafe-inline or unsafe-eval", label, csp)
		}
	}

	assertNoRawPayloads := func(t *testing.T, label, body string) {
		t.Helper()
		for _, bad := range []string{p1, p2, p3, "<script>", "<img src=x onerror="} {
			if strings.Contains(body, bad) {
				t.Errorf("%s contains unescaped payload %q", label, bad)
			}
		}
	}

	cfg := defaultTestConfig()
	cfg.ControlPercent = 0 // single high-risk customer deterministically lands in work cohort
	srv := newTestServer(t, cfg)

	// Case 1: Login error reflection (POST /login with wrong password and p2 in operator_name).
	loginPageReq := httptest.NewRequest(http.MethodGet, "http://example.local/login", nil)
	loginPageRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(loginPageRec, loginPageReq)
	if loginPageRec.Code != http.StatusOK {
		t.Fatalf("GET /login = %d, want 200", loginPageRec.Code)
	}
	assertStrictCSP(t, "GET /login", loginPageRec.Result())
	preCookie := extractCookie(t, loginPageRec.Result(), SessionCookieName)
	preCSRF := extractCSRFFromHTML(t, loginPageRec.Body.String())

	badLoginRes := postForm(t, srv, preCookie, preCSRF, "/login", url.Values{
		"_csrf":         {preCSRF},
		"operator_name": {p2},
		"password":      {"wrong-password"},
	}, false, "")
	if badLoginRes.Code != http.StatusUnauthorized {
		t.Fatalf("POST /login wrong password = %d, want 401", badLoginRes.Code)
	}
	badLoginBody := badLoginRes.Body.String()
	assertNoRawPayloads(t, "POST /login 401", badLoginBody)
	if !strings.Contains(badLoginBody, "&#34;&gt;&lt;img") {
		t.Errorf("POST /login 401 should contain escaped operator_name entity")
	}

	// Case 2: Authenticated header (POST /login with p1 in operator_name -> GET /queue).
	sessionCookie, csrfToken, _ := loginViaHTTP(t, srv, p1, cfg.AdminPassword)
	queueRes := getPage(t, srv, sessionCookie, "/queue", false, "")
	if queueRes.Code != http.StatusOK {
		t.Fatalf("GET /queue = %d, want 200", queueRes.Code)
	}
	assertStrictCSP(t, "GET /queue", queueRes.Result())
	queueBody := queueRes.Body.String()
	assertNoRawPayloads(t, "GET /queue header", queueBody)
	if !strings.Contains(queueBody, "&lt;script&gt;alert(1)&lt;/script&gt;") {
		t.Errorf("GET /queue header should contain escaped operator_name")
	}

	// Case 3: CSV import with display_name=p1, plan_name=p3, email=p2.
	var csvBuf bytes.Buffer
	cw := csv.NewWriter(&csvBuf)
	_ = cw.Write([]string{
		"account_id", "service_id", "display_name", "email", "balance",
		"plan_name", "price", "payment_term", "status", "created_at", "expires_at", "auto_prolong",
	})
	_ = cw.Write([]string{
		"acc_xss_1", "srv_xss_1", p1, p2, "0.00",
		p3, "5000.00", "month", "active", "2026-11-01", "2026-12-03", "0",
	})
	cw.Flush()
	if err := cw.Error(); err != nil {
		t.Fatalf("csv flush: %v", err)
	}

	importRes := postMultipartCSV(t, srv, sessionCookie, csrfToken, "xss.csv", csvBuf.Bytes(), map[string]string{
		"as_of": "2026-12-01",
	}, false)
	if importRes.Code != http.StatusOK {
		t.Fatalf("POST /import xss.csv = %d, want 200; body=%s", importRes.Code, importRes.Body.String())
	}
	assertNoRawPayloads(t, "POST /import response", importRes.Body.String())

	queueAfterRes := getPage(t, srv, sessionCookie, "/queue", false, "")
	if queueAfterRes.Code != http.StatusOK {
		t.Fatalf("GET /queue after import = %d, want 200", queueAfterRes.Code)
	}
	assertNoRawPayloads(t, "GET /queue after import", queueAfterRes.Body.String())
	if !strings.Contains(queueAfterRes.Body.String(), "&lt;script&gt;alert(1)&lt;/script&gt;") {
		t.Errorf("GET /queue after import should display escaped display_name")
	}

	queueHTMXRes := getPage(t, srv, sessionCookie, "/queue", true, "queue-table")
	if queueHTMXRes.Code != http.StatusOK {
		t.Fatalf("GET /queue HTMX = %d, want 200", queueHTMXRes.Code)
	}
	assertNoRawPayloads(t, "GET /queue HTMX", queueHTMXRes.Body.String())

	accID := lookupAccountID(t, srv.db, "acc_xss_1")
	customerURL := fmt.Sprintf("/customers/%d", accID)
	customerRes := getPage(t, srv, sessionCookie, customerURL, false, "")
	if customerRes.Code != http.StatusOK {
		t.Fatalf("GET %s = %d, want 200", customerURL, customerRes.Code)
	}
	assertStrictCSP(t, "GET /customers/{id}", customerRes.Result())
	customerBody := customerRes.Body.String()
	assertNoRawPayloads(t, "GET /customers/{id}", customerBody)
	if !strings.Contains(customerBody, "&lt;/textarea&gt;&lt;script&gt;alert(1)&lt;/script&gt;") {
		t.Errorf("GET /customers/{id} should escape plan_name inside table and textarea draft")
	}
	if !strings.Contains(customerBody, "&#34;&gt;&lt;img src=x onerror=alert(1)&gt;") {
		t.Errorf("GET /customers/{id} should escape email payload")
	}

	// Case 4: Action note with p1 + p2 (HTMX action-panel + full reload).
	combinedNote := p1 + " " + p2
	actionURL := fmt.Sprintf("/customers/%d/actions", accID)
	actionRes := postForm(t, srv, sessionCookie, csrfToken, actionURL, url.Values{
		"_csrf":  {csrfToken},
		"status": {"contacted"},
		"note":   {combinedNote},
		"source": {"customer"},
		"tab":    {p1},
	}, true, "action-panel")
	if actionRes.Code != http.StatusOK {
		t.Fatalf("POST %s = %d, want 200; body=%s", actionURL, actionRes.Code, actionRes.Body.String())
	}
	actionBody := actionRes.Body.String()
	assertNoRawPayloads(t, "POST /customers/{id}/actions HTMX", actionBody)
	if !strings.Contains(actionBody, "&lt;script&gt;alert(1)&lt;/script&gt;") || !strings.Contains(actionBody, "&#34;&gt;&lt;img") {
		t.Errorf("POST /customers/{id}/actions HTMX should contain escaped note and operator_id")
	}

	customerReloadRes := getPage(t, srv, sessionCookie, customerURL, false, "")
	if customerReloadRes.Code != http.StatusOK {
		t.Fatalf("GET %s reload = %d, want 200", customerURL, customerReloadRes.Code)
	}
	assertNoRawPayloads(t, "GET /customers/{id} reload", customerReloadRes.Body.String())

	// Case 5: URL parameters on /queue and /report are allowlisted / parsed as integers.
	qBad := url.Values{
		"tab":      {p1},
		"status":   {p2},
		"min_loss": {p1},
	}
	queueBadRes := getPage(t, srv, sessionCookie, "/queue?"+qBad.Encode(), false, "")
	if queueBadRes.Code != http.StatusOK {
		t.Fatalf("GET /queue bad query = %d, want 200", queueBadRes.Code)
	}
	// Note: queueBadRes still contains the escaped operator_name in header, but never raw payloads.
	assertNoRawPayloads(t, "GET /queue bad query", queueBadRes.Body.String())

	rBad := url.Values{
		"window":   {p1},
		"min_loss": {p2},
	}
	reportBadRes := getPage(t, srv, sessionCookie, "/report?"+rBad.Encode(), false, "")
	if reportBadRes.Code != http.StatusOK {
		t.Fatalf("GET /report bad query = %d, want 200", reportBadRes.Code)
	}
	assertNoRawPayloads(t, "GET /report bad query", reportBadRes.Body.String())
}

func TestImport_TwoCSV_SkippedOrderRows_AndLimitedDataBanner(t *testing.T) {
	cfg := defaultTestConfig()
	srv, _ := newTestServerWithLogs(t, cfg)
	cookie, csrf, _ := loginViaHTTP(t, srv, "Оператор", "top-secret-pass")

	servicesCSV := strings.Join([]string{
		"account_id;service_id;price;status;expires_at",
		"acc_m1;srv_m1;5 000,00 RUB;active;2026-12-03",
		"acc_m1;srv_m2;1 200 ₽;обрабатывается;2026-12-04",
	}, "\n")
	clientsCSV := strings.Join([]string{
		"account_id;display_name;phone",
		"acc_m1;ООО Два Файла;+79991112233",
	}, "\n")

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("_csrf", csrf)
	_ = mw.WriteField("as_of", "2026-12-01")
	fw1, err := mw.CreateFormFile("file", "services.csv")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fw1.Write([]byte(servicesCSV))
	fw2, err := mw.CreateFormFile("clients_file", "clients.csv")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fw2.Write([]byte(clientsCSV))
	_ = mw.Close()

	req := httptest.NewRequest(http.MethodPost, "/import", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("HX-Request", "true")
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("POST /import (2 CSV) status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	html := rec.Body.String()
	for _, want := range []string{"Пропущено промежуточных строк", "Только сроки и статусы"} {
		if !strings.Contains(html, want) {
			t.Errorf("POST /import (2 CSV) missing %q in %s", want, html)
		}
	}

	qRec := getPage(t, srv, cookie, "/queue", false, "")
	if qRec.Code != http.StatusOK || !strings.Contains(qRec.Body.String(), "queue-limited-mode-banner") {
		t.Fatalf("GET /queue missing limited-data-mode banner: status=%d", qRec.Code)
	}
	if !strings.Contains(qRec.Body.String(), "ООО Два Файла") {
		t.Fatalf("GET /queue missing merged client display_name from clients.csv")
	}
}
