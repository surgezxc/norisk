package web

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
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

		// In normal mode (DemoMode=false), /demo/load and /demo/reset return 403 WITHOUT reading body.
		for _, path := range []string{"/demo/load", "/demo/reset"} {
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

	t.Run("POST /import > 21 MiB in normal mode returns 422 (not 403)", func(t *testing.T) {
		srv := newTestServer(t, defaultTestConfig())
		cookie, csrf, _ := loginViaHTTP(t, srv, "Оператор", "top-secret-pass")

		buildOversizedMultipart := func(includeCSRFCookiedField bool) (*bytes.Buffer, string) {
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
			for i := 0; i < 22; i++ {
				if _, err := fw.Write(chunk); err != nil {
					t.Fatalf("Write chunk %d: %v", i, err)
				}
			}
			if err := mw.Close(); err != nil {
				t.Fatalf("Close mw: %v", err)
			}
			return &buf, mw.FormDataContentType()
		}

		// Sub-case A: X-CSRF-Token header (triggers MaxBytesError in handleImportPost).
		bodyA, ctA := buildOversizedMultipart(false)
		reqA := httptest.NewRequest(http.MethodPost, "http://example.local/import", bodyA)
		reqA.Header.Set("Content-Type", ctA)
		reqA.Header.Set("X-CSRF-Token", csrf)
		reqA.Header.Set("HX-Request", "true")
		reqA.Header.Set("Origin", "http://example.local")
		reqA.AddCookie(cookie)
		recA := httptest.NewRecorder()
		srv.Handler().ServeHTTP(recA, reqA)
		if recA.Code != http.StatusUnprocessableEntity {
			t.Fatalf("POST /import >21MiB (header CSRF) status = %d, want 422; body=%s", recA.Code, recA.Body.String())
		}
		if !strings.Contains(recA.Body.String(), "превышает максимально допустимый размер") {
			t.Errorf("422 response missing file_too_large message: %s", recA.Body.String())
		}

		// Sub-case B: _csrf inside multipart body (triggers MaxBytesError inside extractCSRFToken).
		bodyB, ctB := buildOversizedMultipart(true)
		reqB := httptest.NewRequest(http.MethodPost, "http://example.local/import", bodyB)
		reqB.Header.Set("Content-Type", ctB)
		reqB.Header.Set("Origin", "http://example.local")
		reqB.AddCookie(cookie)
		recB := httptest.NewRecorder()
		srv.Handler().ServeHTTP(recB, reqB)
		if recB.Code != http.StatusUnprocessableEntity {
			t.Fatalf("POST /import >21MiB (form CSRF) status = %d, want 422 (not 403); body=%s", recB.Code, recB.Body.String())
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
		`data-testid="copy-and-contacted-btn"`,
		`data-testid="mark-skipped-btn"`,
		`data-testid="mark-undone-btn"`,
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
		`data-testid="copy-and-contacted-btn"`,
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
		"Для подтверждения обезличивания введите ровно DELETE.",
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
	srv := newTestServer(t, defaultTestConfig())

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
