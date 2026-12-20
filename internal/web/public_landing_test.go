package web

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"norisk/internal/config"
	"norisk/internal/storage"
)

func TestPublicLandingDisabledDefaults(t *testing.T) {
	cfg := defaultTestConfig()
	cfg.PublicLanding = false
	cfg.DemoMode = false
	srv := newTestServer(t, cfg)

	// GET / unauthenticated -> 303 /login
	req := httptest.NewRequest(http.MethodGet, "http://example.local/", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login" {
		t.Fatalf("GET / = %d loc=%q, want 303 /login", rec.Code, rec.Header().Get("Location"))
	}

	// GET /landing -> 404
	req = httptest.NewRequest(http.MethodGet, "http://example.local/landing", nil)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET /landing = %d, want 404", rec.Code)
	}

	// POST /feedback -> 404
	req = httptest.NewRequest(http.MethodPost, "http://example.local/feedback", strings.NewReader("message=hello"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("POST /feedback = %d, want 404", rec.Code)
	}

	// POST /demo/start when DemoMode=false -> 403
	req = httptest.NewRequest(http.MethodPost, "http://example.local/demo/start", nil)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("POST /demo/start when DemoMode=false = %d, want 403", rec.Code)
	}
}

func TestPublicLandingFlowDemoStartFeedbackResetAndReferrer(t *testing.T) {
	db, err := storage.OpenInMemory(context.Background())
	if err != nil {
		t.Fatalf("OpenInMemory: %v", err)
	}
	defer func() { _ = db.Close() }()

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))

	cfg := config.Config{
		Addr:           ":8080",
		DBPath:         ":memory:",
		DemoMode:       true,
		PublicLanding:  true,
		DemoAutoSeed:   true,
		FeedbackURL:    "https://feedback.example.com/norisk",
		ControlPercent: 30,
		WindowDays:     30,
	}
	srv, err := NewServer(cfg, db, logger)
	if err != nil {
		t.Fatalf("NewServer with DemoAutoSeed: %v", err)
	}
	srv.loginFailDelay = 0
	defer srv.Close()

	// AutoSeed populated Snapshot 1 on startup.
	var completedRuns int
	if err := db.QueryRow(`SELECT COUNT(1) FROM score_runs WHERE status = 'completed'`).Scan(&completedRuns); err != nil {
		t.Fatalf("query score_runs: %v", err)
	}
	if completedRuns != 1 {
		t.Fatalf("expected 1 auto-seeded completed score_run, got %d", completedRuns)
	}

	// 1. GET / unauthenticated -> 200 landing page + landing_view event + external lowercase referrer_host + utm_source.
	req := httptest.NewRequest(http.MethodGet, "http://example.local/?utm_source=habr_post", nil)
	req.Host = "example.local:8080"
	req.Header.Set("Referer", "https://Habr.COM:8443/ru/articles/123/")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "Открыть живое демо в 1 клик") {
		t.Fatalf("expected landing demo CTA in body")
	}
	if !strings.Contains(body, "https://feedback.example.com/norisk") {
		t.Fatalf("expected FeedbackURL link in landing body")
	}

	preCookie := extractCookie(t, rec.Result(), SessionCookieName)
	csrfToken := extractCSRFFromHTML(t, body)

	var refHost, utm string
	if err := db.QueryRow(`SELECT referrer_host, utm_source FROM product_events WHERE event_name = 'landing_view' ORDER BY id DESC LIMIT 1`).Scan(&refHost, &utm); err != nil {
		t.Fatalf("query landing_view event: %v", err)
	}
	if refHost != "habr.com" {
		t.Fatalf("referrer_host = %q, want habr.com", refHost)
	}
	if utm != "habr_post" {
		t.Fatalf("utm_source = %q, want habr_post", utm)
	}

	// Same-host Referer must be ignored (stored as "").
	reqSame := httptest.NewRequest(http.MethodGet, "http://example.local/landing", nil)
	reqSame.Host = "example.local:8080"
	reqSame.Header.Set("Referer", "http://EXAMPLE.local/queue")
	reqSame.AddCookie(preCookie)
	recSame := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recSame, reqSame)
	if recSame.Code != http.StatusOK {
		t.Fatalf("GET /landing = %d, want 200", recSame.Code)
	}
	var sameHostRef string
	if err := db.QueryRow(`SELECT referrer_host FROM product_events WHERE event_name = 'landing_view' ORDER BY id DESC LIMIT 1`).Scan(&sameHostRef); err != nil {
		t.Fatalf("query same-host landing_view: %v", err)
	}
	if sameHostRef != "" {
		t.Fatalf("expected empty referrer_host for same-host Referer, got %q", sameHostRef)
	}

	// 2. POST /demo/start without CSRF -> 403.
	reqBadStart := httptest.NewRequest(http.MethodPost, "http://example.local/demo/start", strings.NewReader(""))
	reqBadStart.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqBadStart.Header.Set("Origin", "http://example.local")
	reqBadStart.AddCookie(preCookie)
	recBadStart := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recBadStart, reqBadStart)
	if recBadStart.Code != http.StatusForbidden {
		t.Fatalf("POST /demo/start without CSRF = %d, want 403", recBadStart.Code)
	}

	// POST /demo/start with CSRF -> 303 /queue + rotated authenticated session + demo_start event.
	formStart := url.Values{"_csrf": {csrfToken}}
	reqStart := httptest.NewRequest(http.MethodPost, "http://example.local/demo/start", strings.NewReader(formStart.Encode()))
	reqStart.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqStart.Header.Set("Origin", "http://example.local")
	reqStart.AddCookie(preCookie)
	recStart := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recStart, reqStart)
	if recStart.Code != http.StatusSeeOther || recStart.Header().Get("Location") != "/queue" {
		t.Fatalf("POST /demo/start = %d loc=%q, want 303 /queue", recStart.Code, recStart.Header().Get("Location"))
	}
	authCookie := extractCookie(t, recStart.Result(), SessionCookieName)
	if authCookie.Value == preCookie.Value {
		t.Fatal("expected session ID rotation on POST /demo/start")
	}
	authSess, ok := srv.sessions.Get(authCookie.Value)
	if !ok || !authSess.Authenticated {
		t.Fatal("expected authenticated session after POST /demo/start")
	}

	var demoStartEvents int
	if err := db.QueryRow(`SELECT COUNT(1) FROM product_events WHERE event_name = 'demo_start'`).Scan(&demoStartEvents); err != nil {
		t.Fatalf("query demo_start events: %v", err)
	}
	if demoStartEvents != 1 {
		t.Fatalf("demo_start events = %d, want 1", demoStartEvents)
	}

	// 3. POST /feedback validations, honeypot, valid submission (zero PII in logs), rate limit.
	const clientIP = "198.51.100.42:54321"
	postFeedback := func(vals url.Values, htmx bool) *httptest.ResponseRecorder {
		vals.Set("_csrf", authSess.CSRFToken)
		reqFB := httptest.NewRequest(http.MethodPost, "http://example.local/feedback", strings.NewReader(vals.Encode()))
		reqFB.RemoteAddr = clientIP
		reqFB.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		reqFB.Header.Set("Origin", "http://example.local")
		if htmx {
			reqFB.Header.Set("HX-Request", "true")
		}
		reqFB.AddCookie(authCookie)
		recFB := httptest.NewRecorder()
		srv.Handler().ServeHTTP(recFB, reqFB)
		return recFB
	}

	// Honeypot -> 200 OK without DB insert.
	recHP := postFeedback(url.Values{
		"website": {"https://spam.invalid"},
		"message": {"Spam payload that must not be saved"},
	}, true)
	if recHP.Code != http.StatusOK {
		t.Fatalf("honeypot POST /feedback = %d, want 200", recHP.Code)
	}
	var fbCount int
	if err := db.QueryRow(`SELECT COUNT(1) FROM feedback_entries`).Scan(&fbCount); err != nil {
		t.Fatalf("count feedback_entries: %v", err)
	}
	if fbCount != 0 {
		t.Fatalf("expected 0 feedback_entries after honeypot, got %d", fbCount)
	}

	// Short message -> 422.
	recShort := postFeedback(url.Values{
		"message": {"ab"},
	}, true)
	if recShort.Code != http.StatusUnprocessableEntity {
		t.Fatalf("short message POST /feedback = %d, want 422", recShort.Code)
	}

	// Valid feedback submission -> 200 + DB row + feedback_submit event + zero PII in logs.
	const secretContact = "CTO @hoster-secret"
	const secretMsg = "Очень полезная когортная аналитика для BILLmanager"
	recOK := postFeedback(url.Values{
		"role_or_contact": {secretContact},
		"message":         {secretMsg},
		"source_page":     {"landing"},
	}, true)
	if recOK.Code != http.StatusOK {
		t.Fatalf("valid POST /feedback = %d, want 200; body=%s", recOK.Code, recOK.Body.String())
	}
	if !strings.Contains(recOK.Body.String(), `id="feedback-result"`) {
		t.Fatalf("expected feedback-result partial, got %s", recOK.Body.String())
	}

	var storedContact, storedMsg, storedSource string
	if err := db.QueryRow(`SELECT role_or_contact, message, source_page FROM feedback_entries ORDER BY id DESC LIMIT 1`).Scan(&storedContact, &storedMsg, &storedSource); err != nil {
		t.Fatalf("query feedback_entries: %v", err)
	}
	if storedContact != secretContact || storedMsg != secretMsg || storedSource != "landing" {
		t.Fatalf("unexpected feedback row: contact=%q msg=%q source=%q", storedContact, storedMsg, storedSource)
	}

	var fbSubmitEvents int
	if err := db.QueryRow(`SELECT COUNT(1) FROM product_events WHERE event_name = 'feedback_submit'`).Scan(&fbSubmitEvents); err != nil {
		t.Fatalf("count feedback_submit events: %v", err)
	}
	if fbSubmitEvents != 1 {
		t.Fatalf("feedback_submit events = %d, want 1", fbSubmitEvents)
	}

	// Ensure zero PII leaked to logs (no contact, no message, no IP, no session ID).
	logs := logBuf.String()
	for _, pii := range []string{secretContact, secretMsg, "198.51.100.42", authSess.ID, preCookie.Value} {
		if strings.Contains(logs, pii) {
			t.Fatalf("152-FZ violation: logs contain PII %q:\n%s", pii, logs)
		}
	}
	if !strings.Contains(logs, "feedback submitted") {
		t.Fatalf("expected sanitized 'feedback submitted' log entry, got:\n%s", logs)
	}

	// 4 more valid submissions reach limit of 5; the 6th must return 429.
	for i := 0; i < 4; i++ {
		r := postFeedback(url.Values{"message": {"Повторный валидный отзыв"}}, true)
		if r.Code != http.StatusOK {
			t.Fatalf("submission #%d = %d, want 200", i+2, r.Code)
		}
	}
	recLimited := postFeedback(url.Values{"message": {"Шестая отправка за окно"}}, true)
	if recLimited.Code != http.StatusTooManyRequests {
		t.Fatalf("6th POST /feedback = %d, want 429", recLimited.Code)
	}
	if recLimited.Header().Get("Retry-After") == "" {
		t.Fatal("expected Retry-After header on 429 feedback response")
	}

	// 4. POST /demo/reset with DemoAutoSeed=true restores Snapshot 1 AND preserves product_events & feedback_entries.
	var eventsBeforeReset, feedbackBeforeReset int
	_ = db.QueryRow(`SELECT COUNT(1) FROM product_events`).Scan(&eventsBeforeReset)
	_ = db.QueryRow(`SELECT COUNT(1) FROM feedback_entries`).Scan(&feedbackBeforeReset)

	resetForm := url.Values{"_csrf": {authSess.CSRFToken}}
	reqReset := httptest.NewRequest(http.MethodPost, "http://example.local/demo/reset", strings.NewReader(resetForm.Encode()))
	reqReset.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqReset.Header.Set("Origin", "http://example.local")
	reqReset.AddCookie(authCookie)
	recReset := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recReset, reqReset)
	if recReset.Code != http.StatusSeeOther {
		t.Fatalf("POST /demo/reset = %d, want 303", recReset.Code)
	}

	var runsAfterReset, eventsAfterReset, feedbackAfterReset int
	_ = db.QueryRow(`SELECT COUNT(1) FROM score_runs WHERE status = 'completed'`).Scan(&runsAfterReset)
	_ = db.QueryRow(`SELECT COUNT(1) FROM product_events`).Scan(&eventsAfterReset)
	_ = db.QueryRow(`SELECT COUNT(1) FROM feedback_entries`).Scan(&feedbackAfterReset)

	if runsAfterReset != 1 {
		t.Fatalf("expected Snapshot 1 auto-restored after reset (runs=%d, want 1)", runsAfterReset)
	}
	if eventsAfterReset != eventsBeforeReset {
		t.Fatalf("product_events lost on demo reset: before=%d after=%d", eventsBeforeReset, eventsAfterReset)
	}
	if feedbackAfterReset != feedbackBeforeReset {
		t.Fatalf("feedback_entries lost on demo reset: before=%d after=%d", feedbackBeforeReset, feedbackAfterReset)
	}
}

func TestStaticAssetCacheBustingURLs(t *testing.T) {
	cfg := defaultTestConfig()
	cfg.PublicLanding = true
	cfg.DemoMode = true
	srv := newTestServer(t, cfg)

	req := httptest.NewRequest(http.MethodGet, "http://example.local/", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / = %d, want 200", rec.Code)
	}
	body := rec.Body.String()

	var cssURL string
	for _, name := range []string{"app.css", "app.js", "htmx.min.js"} {
		re := regexp.MustCompile(`/static/` + regexp.QuoteMeta(name) + `\?v=[0-9a-f]{8}`)
		match := re.FindString(body)
		if match == "" {
			t.Fatalf("expected versioned asset URL for %s in HTML", name)
		}
		if name == "app.css" {
			cssURL = match
		}
	}

	cssRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(cssRec, httptest.NewRequest(http.MethodGet, "http://example.local"+cssURL, nil))
	if cssRec.Code != http.StatusOK {
		t.Fatalf("GET %s = %d, want 200", cssURL, cssRec.Code)
	}
	if cc := cssRec.Header().Get("Cache-Control"); cc != "public, max-age=3600" {
		t.Fatalf("GET %s Cache-Control = %q, want public, max-age=3600", cssURL, cc)
	}
}

func TestAuthenticatedLandingRendersStandaloneWithoutAppShell(t *testing.T) {
	cfg := defaultTestConfig()
	cfg.PublicLanding = true
	cfg.DemoMode = true
	cfg.DemoAutoSeed = true
	srv := newTestServer(t, cfg)

	// Start demo to obtain an authenticated session.
	landReq := getPage(t, srv, nil, "/landing", false, "")
	if landReq.Code != http.StatusOK {
		t.Fatalf("unauth GET /landing = %d, want 200", landReq.Code)
	}
	preCookie := extractCookie(t, landReq.Result(), SessionCookieName)
	preCSRF := extractCSRFFromHTML(t, landReq.Body.String())

	startRec := postForm(t, srv, preCookie, preCSRF, "/demo/start", nil, false, "")
	if startRec.Code != http.StatusSeeOther {
		t.Fatalf("POST /demo/start = %d, want 303", startRec.Code)
	}
	authCookie := extractCookie(t, startRec.Result(), SessionCookieName)

	// Authenticated GET /landing must render standalone landing without app shell/sider/header.
	authLand := getPage(t, srv, authCookie, "/landing", false, "")
	if authLand.Code != http.StatusOK {
		t.Fatalf("authenticated GET /landing = %d, want 200", authLand.Code)
	}
	body := authLand.Body.String()
	for _, want := range []string{`class="landing-topbar"`, "В очередь"} {
		if !strings.Contains(body, want) {
			t.Errorf("authenticated GET /landing missing %q", want)
		}
	}
	for _, forbid := range []string{"ant-app-shell", "ant-sider", "ant-header"} {
		if strings.Contains(body, forbid) {
			t.Errorf("authenticated GET /landing must not contain %q", forbid)
		}
	}
}
