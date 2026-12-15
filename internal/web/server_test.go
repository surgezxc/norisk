package web

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"norisk/internal/config"
	"norisk/internal/storage"
)

var csrfInputRe = regexp.MustCompile(`name="_csrf"\s+value="([0-9a-f]+)"`)

func newTestServer(t *testing.T, cfg config.Config) *Server {
	t.Helper()
	db, err := storage.OpenInMemory(context.Background())
	if err != nil {
		t.Fatalf("OpenInMemory: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv, err := NewServer(cfg, db, logger)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	srv.loginFailDelay = 0
	t.Cleanup(srv.Close)
	return srv
}

func defaultTestConfig() config.Config {
	return config.Config{
		Addr:           ":8080",
		DBPath:         ":memory:",
		AdminPassword:  "top-secret-pass",
		DemoMode:       false,
		ControlPercent: 30,
		MinLossRub:     0,
		VIPLossRub:     0,
		WindowDays:     30,
	}
}

func extractCookie(t *testing.T, res *http.Response, name string) *http.Cookie {
	t.Helper()
	for _, c := range res.Cookies() {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("cookie %q not found in response", name)
	return nil
}

func extractCSRFFromHTML(t *testing.T, body string) string {
	t.Helper()
	m := csrfInputRe.FindStringSubmatch(body)
	if len(m) != 2 {
		t.Fatalf("CSRF input not found in HTML body: %s", body)
	}
	return m[1]
}

func loginViaHTTP(t *testing.T, srv *Server, operatorName, password string) (sessionCookie *http.Cookie, csrfToken string, preAuthID string) {
	t.Helper()

	scheme := "http"
	if srv.cfg.CookieSecure {
		scheme = "https"
	}
	baseOrigin := scheme + "://example.local"

	// Step 1: GET /login to acquire pre-auth session cookie + CSRF token.
	getReq := httptest.NewRequest(http.MethodGet, baseOrigin+"/login", nil)
	getRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(getRec, getReq)
	getRes := getRec.Result()
	if getRes.StatusCode != http.StatusOK {
		t.Fatalf("GET /login status = %d, want 200", getRes.StatusCode)
	}
	preCookie := extractCookie(t, getRes, SessionCookieName)
	preCSRF := extractCSRFFromHTML(t, getRec.Body.String())

	// Step 2: POST /login with pre-auth CSRF token.
	form := url.Values{}
	form.Set("_csrf", preCSRF)
	form.Set("operator_name", operatorName)
	if password != "" {
		form.Set("password", password)
	}
	postReq := httptest.NewRequest(http.MethodPost, baseOrigin+"/login", strings.NewReader(form.Encode()))
	postReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	postReq.Header.Set("Origin", baseOrigin)
	postReq.AddCookie(preCookie)
	postRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(postRec, postReq)
	postRes := postRec.Result()
	if postRes.StatusCode != http.StatusSeeOther {
		t.Fatalf("POST /login status = %d, want 303; body=%s", postRes.StatusCode, postRec.Body.String())
	}

	authCookie := extractCookie(t, postRes, SessionCookieName)
	sess, ok := srv.sessions.Get(authCookie.Value)
	if !ok || !sess.Authenticated {
		t.Fatalf("expected authenticated session after POST /login")
	}
	return authCookie, sess.CSRFToken, preCookie.Value
}

func TestHealthzAndSecurityHeaders(t *testing.T) {
	srv := newTestServer(t, defaultTestConfig())

	req := httptest.NewRequest(http.MethodGet, "http://example.local/healthz", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("GET /healthz status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/plain; charset=utf-8" {
		t.Fatalf("GET /healthz Content-Type = %q, want text/plain; charset=utf-8", ct)
	}
	if body := rec.Body.String(); body != "ok" {
		t.Fatalf("GET /healthz body = %q, want ok", body)
	}

	// Verify baseline security headers (including Cache-Control: no-store).
	if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
	}
	if got := rec.Header().Get("X-Frame-Options"); got != "DENY" {
		t.Errorf("X-Frame-Options = %q, want DENY", got)
	}
	if got := rec.Header().Get("Referrer-Policy"); got != "same-origin" {
		t.Errorf("Referrer-Policy = %q, want same-origin", got)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
	csp := rec.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "default-src 'self'") || !strings.Contains(csp, "script-src 'self'") {
		t.Errorf("unexpected Content-Security-Policy: %q", csp)
	}

	// Verify 503 text/plain "unavailable" when DB is closed.
	_ = srv.db.Close()
	recDown := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recDown, httptest.NewRequest(http.MethodGet, "http://example.local/healthz", nil))
	if recDown.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET /healthz with closed DB status = %d, want 503", recDown.Code)
	}
	if ct := recDown.Header().Get("Content-Type"); ct != "text/plain; charset=utf-8" {
		t.Fatalf("GET /healthz down Content-Type = %q, want text/plain; charset=utf-8", ct)
	}
	if body := recDown.Body.String(); body != "unavailable" {
		t.Fatalf("GET /healthz down body = %q, want unavailable", body)
	}
}

func TestStaticVendoredHTMX(t *testing.T) {
	srv := newTestServer(t, defaultTestConfig())

	req := httptest.NewRequest(http.MethodGet, "http://example.local/static/htmx.min.js", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("GET /static/htmx.min.js status = %d, want 200", rec.Code)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "public, max-age=3600" {
		t.Errorf("GET /static/htmx.min.js Cache-Control = %q, want public, max-age=3600", cc)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "htmx") || !strings.Contains(body, "responseHandling") {
		t.Fatal("vendored htmx.min.js does not appear to be valid HTMX 2.0 JS")
	}
	if strings.HasPrefix(strings.TrimSpace(body), "<") {
		t.Fatal("vendored htmx.min.js looks like HTML instead of JS")
	}

	// Directory listing must be disabled.
	dirRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(dirRec, httptest.NewRequest(http.MethodGet, "http://example.local/static/", nil))
	if dirRec.Code != http.StatusNotFound {
		t.Fatalf("GET /static/ status = %d, want 404", dirRec.Code)
	}
}

func TestAuthMiddlewareUnauthenticatedBehavior(t *testing.T) {
	srv := newTestServer(t, defaultTestConfig())

	// Protected GET without session -> 303 /login (per docs/routes-and-ui.md).
	for _, path := range []string{"/", "/import", "/queue", "/report"} {
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://example.local"+path, nil))
		if rec.Code != http.StatusSeeOther {
			t.Errorf("GET %s without session: status = %d, want 303", path, rec.Code)
		}
		if loc := rec.Header().Get("Location"); loc != "/login" {
			t.Errorf("GET %s without session: Location = %q, want /login", path, loc)
		}
	}

	// Protected HTMX GET without session -> 401.
	hxReq := httptest.NewRequest(http.MethodGet, "http://example.local/queue", nil)
	hxReq.Header.Set("HX-Request", "true")
	hxRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(hxRec, hxReq)
	if hxRec.Code != http.StatusUnauthorized {
		t.Errorf("HX GET /queue without session: status = %d, want 401", hxRec.Code)
	}

	// Protected POST without session -> 401.
	for _, path := range []string{"/import", "/logout"} {
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "http://example.local"+path, nil))
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("POST %s without session: status = %d, want 401", path, rec.Code)
		}
	}
}

func TestLoginRotationLogoutAndLayoutHTMXConfig(t *testing.T) {
	srv := newTestServer(t, defaultTestConfig())

	// Wrong password -> 401 without leaking expected password.
	getRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, "http://example.local/login", nil))
	preCookie := extractCookie(t, getRec.Result(), SessionCookieName)
	preCSRF := extractCSRFFromHTML(t, getRec.Body.String())

	badForm := url.Values{
		"_csrf":         {preCSRF},
		"operator_name": {"Анна"},
		"password":      {"wrong-pass"},
	}
	badReq := httptest.NewRequest(http.MethodPost, "http://example.local/login", strings.NewReader(badForm.Encode()))
	badReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	badReq.AddCookie(preCookie)
	badRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusUnauthorized {
		t.Fatalf("POST /login wrong password: status = %d, want 401", badRec.Code)
	}
	if strings.Contains(badRec.Body.String(), "top-secret-pass") {
		t.Fatal("login error leaked admin password")
	}

	// Empty operator_name -> 401.
	emptyNameForm := url.Values{
		"_csrf":         {preCSRF},
		"operator_name": {"   "},
		"password":      {"top-secret-pass"},
	}
	emptyNameReq := httptest.NewRequest(http.MethodPost, "http://example.local/login", strings.NewReader(emptyNameForm.Encode()))
	emptyNameReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	emptyNameReq.AddCookie(preCookie)
	emptyNameRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(emptyNameRec, emptyNameReq)
	if emptyNameRec.Code != http.StatusUnauthorized {
		t.Fatalf("POST /login empty operator_name: status = %d, want 401", emptyNameRec.Code)
	}

	// POST /login without CSRF -> 403.
	noCSRFReq := httptest.NewRequest(http.MethodPost, "http://example.local/login", strings.NewReader(url.Values{
		"operator_name": {"Анна"},
		"password":      {"top-secret-pass"},
	}.Encode()))
	noCSRFReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	noCSRFReq.AddCookie(preCookie)
	noCSRFRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(noCSRFRec, noCSRFReq)
	if noCSRFRec.Code != http.StatusForbidden {
		t.Fatalf("POST /login without CSRF: status = %d, want 403", noCSRFRec.Code)
	}

	// Valid login -> rotates session_id and preserves trimmed operator_name.
	authCookie, csrfToken, preID := loginViaHTTP(t, srv, "  Иван Петров  ", "top-secret-pass")
	if authCookie.Value == preID {
		t.Fatal("session_id was not rotated after login (session fixation vulnerability)")
	}
	if _, stillExists := srv.sessions.Get(preID); stillExists {
		t.Fatal("old pre-auth session_id was not deleted after login")
	}
	if !authCookie.HttpOnly || authCookie.SameSite != http.SameSiteLaxMode {
		t.Errorf("cookie flags invalid: HttpOnly=%v SameSite=%v", authCookie.HttpOnly, authCookie.SameSite)
	}

	// GET / redirects to /import when no completed score_runs exist.
	idxReq := httptest.NewRequest(http.MethodGet, "http://example.local/", nil)
	idxReq.AddCookie(authCookie)
	idxRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(idxRec, idxReq)
	if idxRec.Code != http.StatusSeeOther || idxRec.Header().Get("Location") != "/import" {
		t.Fatalf("GET / with empty DB: status=%d location=%q, want 303 /import", idxRec.Code, idxRec.Header().Get("Location"))
	}

	// GET /import renders operator name, local htmx.min.js, htmx-config (409+422 swap), and hx-headers.
	impReq := httptest.NewRequest(http.MethodGet, "http://example.local/import", nil)
	impReq.AddCookie(authCookie)
	impRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(impRec, impReq)
	if impRec.Code != http.StatusOK {
		t.Fatalf("GET /import status = %d, want 200", impRec.Code)
	}
	html := impRec.Body.String()
	for _, want := range []string{
		"Иван Петров",
		`/static/htmx.min.js`,
		`<meta name="htmx-config"`,
		`"code":"409","swap":true`,
		`"code":"422","swap":true`,
		`hx-headers='{"X-CSRF-Token": "` + csrfToken + `"}'`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("GET /import HTML missing %q", want)
		}
	}

	// POST /logout invalidates session.
	logoutReq := httptest.NewRequest(http.MethodPost, "http://example.local/logout", strings.NewReader(url.Values{"_csrf": {csrfToken}}.Encode()))
	logoutReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	logoutReq.AddCookie(authCookie)
	logoutRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(logoutRec, logoutReq)
	if logoutRec.Code != http.StatusSeeOther || logoutRec.Header().Get("Location") != "/login" {
		t.Fatalf("POST /logout: status=%d location=%q, want 303 /login", logoutRec.Code, logoutRec.Header().Get("Location"))
	}

	// Reusing old cookie after logout must fail.
	afterLogoutGet := httptest.NewRequest(http.MethodGet, "http://example.local/import", nil)
	afterLogoutGet.AddCookie(authCookie)
	afterLogoutGetRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(afterLogoutGetRec, afterLogoutGet)
	if afterLogoutGetRec.Code != http.StatusSeeOther {
		t.Fatalf("GET /import after logout: status = %d, want 303", afterLogoutGetRec.Code)
	}

	afterLogoutPost := httptest.NewRequest(http.MethodPost, "http://example.local/import", nil)
	afterLogoutPost.Header.Set("X-CSRF-Token", csrfToken)
	afterLogoutPost.AddCookie(authCookie)
	afterLogoutPostRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(afterLogoutPostRec, afterLogoutPost)
	if afterLogoutPostRec.Code != http.StatusUnauthorized {
		t.Fatalf("POST /import after logout: status = %d, want 401", afterLogoutPostRec.Code)
	}
}

func TestCSRFProtectionAndOriginChecks(t *testing.T) {
	cfg := defaultTestConfig()
	cfg.TrustedOrigins = []string{"https://trusted.norisk.ru"}
	srv := newTestServer(t, cfg)
	authCookie, csrfToken, _ := loginViaHTTP(t, srv, "Оператор", "top-secret-pass")

	t.Run("missing CSRF token returns 403", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "http://example.local/import", nil)
		req.AddCookie(authCookie)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", rec.Code)
		}
	})

	t.Run("wrong CSRF token returns 403", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "http://example.local/import", nil)
		req.Header.Set("X-CSRF-Token", "deadbeef")
		req.AddCookie(authCookie)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", rec.Code)
		}
	})

	t.Run("cross-site Origin returns 403 even with valid CSRF", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "http://example.local/import", nil)
		req.Header.Set("X-CSRF-Token", csrfToken)
		req.Header.Set("Origin", "https://evil.example.com")
		req.AddCookie(authCookie)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", rec.Code)
		}
	})

	t.Run("null Origin returns 403", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "http://example.local/import", nil)
		req.Header.Set("X-CSRF-Token", csrfToken)
		req.Header.Set("Origin", "null")
		req.AddCookie(authCookie)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", rec.Code)
		}
	})

	t.Run("trusted origin passes", func(t *testing.T) {
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		fw, err := mw.CreateFormFile("file", "snapshot.csv")
		if err != nil {
			t.Fatalf("CreateFormFile: %v", err)
		}
		if _, err := fw.Write([]byte("account_id,service_id,price,expires_at,status\nacc_1,srv_1,100,2026-12-10,active\n")); err != nil {
			t.Fatalf("Write CSV: %v", err)
		}
		if err := mw.Close(); err != nil {
			t.Fatalf("Close multipart writer: %v", err)
		}

		req := httptest.NewRequest(http.MethodPost, "http://example.local/import", &body)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		req.Header.Set("X-CSRF-Token", csrfToken)
		req.Header.Set("Origin", "https://trusted.norisk.ru")
		req.AddCookie(authCookie)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
	})
}

func TestMultipartFormDataCSRFMiddlewarePreservesUploadedFile(t *testing.T) {
	srv := newTestServer(t, defaultTestConfig())
	authCookie, csrfToken, _ := loginViaHTTP(t, srv, "Оператор", "top-secret-pass")

	// Wrap a handler that reads r.FormFile("file") after protected() middleware to prove
	// multipart CSRF validation does not consume or corrupt the uploaded CSV payload.
	var capturedFileContent string
	uploadHandler := srv.protected(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		file, _, err := r.FormFile("file")
		if err != nil {
			http.Error(w, "missing file: "+err.Error(), http.StatusBadRequest)
			return
		}
		defer func() { _ = file.Close() }()
		b, err := io.ReadAll(file)
		if err != nil {
			http.Error(w, "read failed", http.StatusInternalServerError)
			return
		}
		capturedFileContent = string(b)
		w.WriteHeader(http.StatusOK)
	}))

	buildMultipart := func(t *testing.T, fields map[string]string, fileContent string) (*bytes.Buffer, string) {
		t.Helper()
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		for k, v := range fields {
			if err := mw.WriteField(k, v); err != nil {
				t.Fatalf("WriteField(%s): %v", k, err)
			}
		}
		fw, err := mw.CreateFormFile("file", "snapshot.csv")
		if err != nil {
			t.Fatalf("CreateFormFile: %v", err)
		}
		if _, err := fw.Write([]byte(fileContent)); err != nil {
			t.Fatalf("Write file: %v", err)
		}
		if err := mw.Close(); err != nil {
			t.Fatalf("Close multipart writer: %v", err)
		}
		return &buf, mw.FormDataContentType()
	}

	const sampleCSV = "account_id,service_id,price,expires_at,status\nacc_1,srv_1,100,2026-12-10,active\n"

	t.Run("valid CSRF in X-CSRF-Token header", func(t *testing.T) {
		capturedFileContent = ""
		body, ct := buildMultipart(t, nil, sampleCSV)
		req := httptest.NewRequest(http.MethodPost, "http://example.local/import", body)
		req.Header.Set("Content-Type", ct)
		req.Header.Set("X-CSRF-Token", csrfToken)
		req.AddCookie(authCookie)
		rec := httptest.NewRecorder()
		uploadHandler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
		if capturedFileContent != sampleCSV {
			t.Fatalf("captured file = %q, want %q", capturedFileContent, sampleCSV)
		}
	})

	t.Run("valid CSRF in multipart field csrf_token", func(t *testing.T) {
		capturedFileContent = ""
		body, ct := buildMultipart(t, map[string]string{"csrf_token": csrfToken}, sampleCSV)
		req := httptest.NewRequest(http.MethodPost, "http://example.local/import", body)
		req.Header.Set("Content-Type", ct)
		req.AddCookie(authCookie)
		rec := httptest.NewRecorder()
		uploadHandler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
		if capturedFileContent != sampleCSV {
			t.Fatalf("captured file = %q, want %q", capturedFileContent, sampleCSV)
		}
	})

	t.Run("valid CSRF in multipart field _csrf", func(t *testing.T) {
		capturedFileContent = ""
		body, ct := buildMultipart(t, map[string]string{"_csrf": csrfToken}, sampleCSV)
		req := httptest.NewRequest(http.MethodPost, "http://example.local/import", body)
		req.Header.Set("Content-Type", ct)
		req.AddCookie(authCookie)
		rec := httptest.NewRecorder()
		uploadHandler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
		if capturedFileContent != sampleCSV {
			t.Fatalf("captured file = %q, want %q", capturedFileContent, sampleCSV)
		}
	})

	t.Run("invalid CSRF in multipart field returns 403", func(t *testing.T) {
		body, ct := buildMultipart(t, map[string]string{"csrf_token": "wrong"}, sampleCSV)
		req := httptest.NewRequest(http.MethodPost, "http://example.local/import", body)
		req.Header.Set("Content-Type", ct)
		req.AddCookie(authCookie)
		rec := httptest.NewRecorder()
		uploadHandler.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", rec.Code)
		}
	})
}

func TestDemoModeLoginAndImportGuard(t *testing.T) {
	cfg := config.Config{
		Addr:           ":8080",
		DBPath:         ":memory:",
		DemoMode:       true,
		ControlPercent: 30,
		WindowDays:     30,
		CookieSecure:   true,
	}
	srv := newTestServer(t, cfg)

	// GET /login renders explicit demo banner and 1-click demo form without password input.
	getRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, "https://demo.norisk.ru/login", nil))
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET /login in demo mode: status = %d, want 200", getRec.Code)
	}
	loginHTML := getRec.Body.String()
	if !strings.Contains(loginHTML, "демо-режим") {
		t.Fatal("expected demo mode banner on GET /login")
	}
	if strings.Contains(loginHTML, `type="password"`) {
		t.Fatal("demo login should not require password field")
	}
	preCookie := extractCookie(t, getRec.Result(), SessionCookieName)
	if !preCookie.Secure {
		t.Fatal("expected Secure cookie when NORISK_COOKIE_SECURE=true")
	}

	// Demo login with empty operator_name assigns default "Демо-оператор".
	authCookie, csrfToken, _ := loginViaHTTP(t, srv, "", "")
	sess, ok := srv.sessions.Get(authCookie.Value)
	if !ok || sess.OperatorName != defaultDemoOperatorName {
		t.Fatalf("demo OperatorName = %q, want %q", sess.OperatorName, defaultDemoOperatorName)
	}

	// Demo login with custom operator_name keeps provided name.
	customCookie, _, _ := loginViaHTTP(t, srv, "Тест-демо", "")
	customSess, ok := srv.sessions.Get(customCookie.Value)
	if !ok || customSess.OperatorName != "Тест-демо" {
		t.Fatalf("custom demo OperatorName = %q, want Тест-демо", customSess.OperatorName)
	}

	// HTTP downgrade Origin is rejected when CookieSecure=true.
	downgradeReq := httptest.NewRequest(http.MethodPost, "https://example.local/logout", nil)
	downgradeReq.Header.Set("X-CSRF-Token", csrfToken)
	downgradeReq.Header.Set("Origin", "http://example.local")
	downgradeReq.AddCookie(authCookie)
	downgradeRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(downgradeRec, downgradeReq)
	if downgradeRec.Code != http.StatusForbidden {
		t.Fatalf("POST /logout with http Origin when CookieSecure=true: status = %d, want 403", downgradeRec.Code)
	}

	// Custom CSV upload via POST /import must be forbidden (403) in demo mode (152-FZ PII guard).
	impReq := httptest.NewRequest(http.MethodPost, "https://example.local/import", nil)
	impReq.Header.Set("X-CSRF-Token", csrfToken)
	impReq.Header.Set("Origin", "https://example.local")
	impReq.AddCookie(authCookie)
	impRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(impRec, impReq)
	if impRec.Code != http.StatusForbidden {
		t.Fatalf("POST /import in demo mode: status = %d, want 403", impRec.Code)
	}
}
