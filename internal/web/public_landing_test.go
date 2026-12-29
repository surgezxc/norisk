package web

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"norisk/internal/config"
	"norisk/internal/report"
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

	// AutoSeed populated clean Day 1 (Snapshot 1) reference template on startup.
	var completedRuns int
	withDemoTemplateDB(t, srv, sandboxTplAB7030, func(tplDB *sql.DB) {
		if err := tplDB.QueryRow(`SELECT COUNT(1) FROM score_runs WHERE status = 'completed'`).Scan(&completedRuns); err != nil {
			t.Fatalf("query score_runs: %v", err)
		}
	})
	if completedRuns != 1 {
		t.Fatalf("expected 1 auto-seeded completed score_run (Day 1), got %d", completedRuns)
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

	// Re-checking demo_start must NOT duplicate runs when Day 1 is already seeded in same mode.
	var runsAfterStart int
	withSessionSandboxDB(t, srv, authCookie, func(sbDB *sql.DB) {
		if err := sbDB.QueryRow(`SELECT COUNT(1) FROM score_runs WHERE status = 'completed'`).Scan(&runsAfterStart); err != nil {
			t.Fatalf("query runs after start: %v", err)
		}
	})
	if runsAfterStart != 1 {
		t.Fatalf("completed runs after /demo/start = %d, want 1", runsAfterStart)
	}

	// Day 1 /queue has 51 hot customers (all >= 70, 0 "Снижен" badges) and interactive card action works.
	qRec := getPage(t, srv, authCookie, "/queue", false, "")
	if qRec.Code != http.StatusOK || !strings.Contains(qRec.Body.String(), "ООО «СеверЛогистик»") || !strings.Contains(qRec.Body.String(), "13 823,49 ₽") {
		t.Fatalf("GET /queue after /demo/start missing expected Day 1 customer/loss; status=%d", qRec.Code)
	}
	if strings.Contains(qRec.Body.String(), "Снижен") {
		t.Fatalf("Day 1 /queue must not contain 'Снижен' badges")
	}
	var coldWorkCount int
	withSessionSandboxDB(t, srv, authCookie, func(sbDB *sql.DB) {
		if err := sbDB.QueryRow(`
			SELECT COUNT(1) FROM accounts a
			JOIN work_assignments wa ON wa.account_id = a.id AND wa.is_active = 1
			WHERE wa.cohort IN ('work', 'vip_work') AND COALESCE(a.risk_score, 0) < 70
		`).Scan(&coldWorkCount); err != nil {
			t.Fatalf("count cold work accounts on Day 1: %v", err)
		}
	})
	if coldWorkCount != 0 {
		t.Fatalf("Day 1 cold work accounts = %d, want 0", coldWorkCount)
	}

	acc001ID := lookupSandboxAccountID(t, srv, authCookie, "demo_001")
	const userNote = "Личный контакт пользователя с демо"
	actRec := postForm(t, srv, authCookie, authSess.CSRFToken, "/customers/"+strconv.FormatInt(acc001ID, 10)+"/actions", url.Values{
		"status": {"contacted"},
		"note":   {userNote},
	}, true, "action-panel")
	if actRec.Code != http.StatusOK || !strings.Contains(actRec.Body.String(), "Связались") {
		t.Fatalf("action on demo_001 on Day 1 failed: status=%d body=%s", actRec.Code, actRec.Body.String())
	}

	// Before advancing, /report shows the Day 1 -> Day 8 advance action button.
	repBeforeRec := getPage(t, srv, authCookie, "/report?window=30&min_loss=0", false, "")
	if repBeforeRec.Code != http.StatusOK {
		t.Fatalf("GET /report on Day 1 = %d, want 200", repBeforeRec.Code)
	}
	if !strings.Contains(repBeforeRec.Body.String(), `data-testid="demo-advance-btn"`) {
		t.Fatalf("GET /report on Day 1 missing demo-advance-btn")
	}

	// POST /demo/advance preserves user click on demo_001, seeds team actions for untouched work accounts,
	// imports Snapshot 2, and redirects 303 -> /report.
	advRec := postForm(t, srv, authCookie, authSess.CSRFToken, "/demo/advance", nil, false, "")
	if advRec.Code != http.StatusSeeOther || advRec.Header().Get("Location") != "/report" {
		t.Fatalf("POST /demo/advance = %d loc=%q, want 303 /report", advRec.Code, advRec.Header().Get("Location"))
	}

	// Duplicate POST /demo/advance is idempotent and does not create a 3rd run.
	advDupRec := postForm(t, srv, authCookie, authSess.CSRFToken, "/demo/advance", nil, false, "")
	if advDupRec.Code != http.StatusSeeOther || advDupRec.Header().Get("Location") != "/report" {
		t.Fatalf("duplicate POST /demo/advance = %d loc=%q, want 303 /report", advDupRec.Code, advDupRec.Header().Get("Location"))
	}
	var runsAfterAdvance int
	var demo001Logs int
	var demo001LastNote string
	var controlLogs int
	var repStruct report.Report
	withSessionSandboxDB(t, srv, authCookie, func(sbDB *sql.DB) {
		if err := sbDB.QueryRow(`SELECT COUNT(1) FROM score_runs WHERE status = 'completed'`).Scan(&runsAfterAdvance); err != nil {
			t.Fatalf("query runs after advance: %v", err)
		}
		if err := sbDB.QueryRow(`SELECT COUNT(1), COALESCE(MAX(note), '') FROM action_logs WHERE account_id = ?`, acc001ID).Scan(&demo001Logs, &demo001LastNote); err != nil {
			t.Fatalf("query demo_001 action_logs: %v", err)
		}
		if err := sbDB.QueryRow(`
			SELECT COUNT(1) FROM action_logs al
			JOIN work_assignments wa ON wa.id = al.assignment_id
			WHERE wa.cohort = 'control'
		`).Scan(&controlLogs); err != nil {
			t.Fatalf("query control action_logs: %v", err)
		}
	})
	if runsAfterAdvance != 2 {
		t.Fatalf("completed runs after /demo/advance = %d, want 2", runsAfterAdvance)
	}

	// User's click/note on demo_001 was preserved (1 action_log row, not overwritten).
	if demo001Logs != 1 || demo001LastNote != userNote {
		t.Fatalf("demo_001 action_logs overwritten: count=%d note=%q, want 1 / %q", demo001Logs, demo001LastNote, userNote)
	}

	// Control cohort MUST have strictly 0 action_logs entries.
	if controlLogs != 0 {
		t.Fatalf("control cohort action_logs = %d, want 0", controlLogs)
	}

	// /report now shows 70/30 demo outcomes and realistic work breakdown.
	repRec := getPage(t, srv, authCookie, "/report?window=30&min_loss=0", false, "")
	if repRec.Code != http.StatusOK {
		t.Fatalf("GET /report = %d, want 200", repRec.Code)
	}
	repHTML := repRec.Body.String()
	for _, want := range []string{"70.8%", "47.6%", "+23.2 п.п.", "252 930,00 ₽", "139 680,00 ₽"} {
		if !strings.Contains(repHTML, want) {
			t.Errorf("GET /report after /demo/advance missing %q", want)
		}
	}
	if strings.Contains(repHTML, `data-testid="low-sample-warning"`) {
		t.Errorf("GET /report must not show low-sample-warning on 70/30 demo dataset")
	}

	withSessionSandboxDB(t, srv, authCookie, func(sbDB *sql.DB) {
		repStruct, err = srv.reportForDB(sbDB).BuildReport(context.Background(), report.Filter{WindowDays: 30, MinLossMinor: 0})
	})
	if err != nil {
		t.Fatalf("BuildReport: %v", err)
	}
	if repStruct.WorkBreakdown.Contacted.CustomersResolved == 0 || repStruct.WorkBreakdown.Contacted.Renewed == 0 {
		t.Fatalf("expected non-zero contacted breakdown, got %+v", repStruct.WorkBreakdown.Contacted)
	}
	if repStruct.WorkBreakdown.Skipped.CustomersResolved == 0 {
		t.Fatalf("expected non-zero skipped breakdown, got %+v", repStruct.WorkBreakdown.Skipped)
	}
	if repStruct.WorkBreakdown.NoAction.CustomersResolved == 0 {
		t.Fatalf("expected non-zero no_action breakdown, got %+v", repStruct.WorkBreakdown.NoAction)
	}
	if repStruct.WorkBreakdown.Contacted.RenewedOfResolvedRate <= repStruct.WorkBreakdown.NoAction.RenewedOfResolvedRate {
		t.Fatalf("expected contacted renewal rate (%.3f) > no_action renewal rate (%.3f)",
			repStruct.WorkBreakdown.Contacted.RenewedOfResolvedRate, repStruct.WorkBreakdown.NoAction.RenewedOfResolvedRate)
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
		"privacy_consent": {"1"},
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
		r := postFeedback(url.Values{
			"message":         {"Повторный валидный отзыв"},
			"privacy_consent": {"1"},
		}, true)
		if r.Code != http.StatusOK {
			t.Fatalf("submission #%d = %d, want 200", i+2, r.Code)
		}
	}
	recLimited := postFeedback(url.Values{
		"message":         {"Шестая отправка за окно"},
		"privacy_consent": {"1"},
	}, true)
	if recLimited.Code != http.StatusTooManyRequests {
		t.Fatalf("6th POST /feedback = %d, want 429", recLimited.Code)
	}
	if recLimited.Header().Get("Retry-After") == "" {
		t.Fatal("expected Retry-After header on 429 feedback response")
	}

	// 4. POST /demo/reset with DemoAutoSeed=true restores clean Day 1 (Snapshot 1), clears action_logs, AND preserves product_events & feedback_entries.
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

	var runsAfterReset, actionsAfterReset, eventsAfterReset, feedbackAfterReset int
	withSessionSandboxDB(t, srv, authCookie, func(sbDB *sql.DB) {
		_ = sbDB.QueryRow(`SELECT COUNT(1) FROM score_runs WHERE status = 'completed'`).Scan(&runsAfterReset)
		_ = sbDB.QueryRow(`SELECT COUNT(1) FROM action_logs`).Scan(&actionsAfterReset)
	})
	_ = db.QueryRow(`SELECT COUNT(1) FROM product_events`).Scan(&eventsAfterReset)
	_ = db.QueryRow(`SELECT COUNT(1) FROM feedback_entries`).Scan(&feedbackAfterReset)

	if runsAfterReset != 1 {
		t.Fatalf("expected Day 1 auto-restored after reset (runs=%d, want 1)", runsAfterReset)
	}
	if actionsAfterReset != 0 {
		t.Fatalf("expected action_logs cleared on demo reset to Day 1, got %d", actionsAfterReset)
	}
	if eventsAfterReset != eventsBeforeReset {
		t.Fatalf("product_events lost on demo reset: before=%d after=%d", eventsBeforeReset, eventsAfterReset)
	}
	if feedbackAfterReset != feedbackBeforeReset {
		t.Fatalf("feedback_entries lost on demo reset: before=%d after=%d", feedbackBeforeReset, feedbackAfterReset)
	}

	// Edge case: if DB has 0 completed runs, ensureDemoSeeded cleanly seeds Day 1.
	var runsAfterReseed int
	withSessionSandboxDB(t, srv, authCookie, func(sbDB *sql.DB) {
		if err := srv.resetDemoTablesWithControlTxDB(context.Background(), sbDB, nil); err != nil {
			t.Fatalf("reset demo tables for empty DB simulation: %v", err)
		}
		if err := srv.ensureDemoSeededDB(context.Background(), sbDB, "reseed-test"); err != nil {
			t.Fatalf("ensureDemoSeeded on empty DB: %v", err)
		}
		_ = sbDB.QueryRow(`SELECT COUNT(1) FROM score_runs WHERE status = 'completed'`).Scan(&runsAfterReseed)
	})
	if runsAfterReseed != 1 {
		t.Fatalf("expected 1 run after empty DB reseed, got %d", runsAfterReseed)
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

func TestPublicLegalPagesAndFeedbackConsent(t *testing.T) {
	cfg := defaultTestConfig()
	cfg.PublicLanding = true
	cfg.DemoMode = true
	cfg.DemoAutoSeed = true
	cfg.OperatorName = "Иванов Иван Иванович"
	cfg.OperatorStatus = "Самозанятый (плательщик НПД)"
	cfg.OperatorINN = "123456789012"
	cfg.OperatorEmail = "operator@example.test"
	srv := newTestServer(t, cfg)

	// 1. Public legal pages return 200 and expected operator/152-FZ content.
	pages := []struct {
		path string
		want []string
	}{
		{
			path: "/privacy",
			want: []string{
				"Политика обработки персональных данных",
				"Самозанятый (плательщик НПД)",
				"Иванов Иван Иванович",
				"123456789012",
				`href="mailto:operator@example.test"`,
				"role_or_contact",
				"norisk_session",
				"синтетических данных",
			},
		},
		{
			path: "/terms",
			want: []string{
				"Пользовательское соглашение",
				"Самозанятый (плательщик НПД)",
				"Иванов Иван Иванович",
				"123456789012",
				`href="mailto:operator@example.test"`,
				"синтетических данных",
			},
		},
		{
			path: "/contacts-requisites",
			want: []string{
				"Контакты и реквизиты",
				"Самозанятый (плательщик НПД)",
				"Иванов Иван Иванович",
				"123456789012",
				`href="mailto:operator@example.test"`,
			},
		},
	}

	for _, tc := range pages {
		rec := getPage(t, srv, nil, tc.path, false, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", tc.path, rec.Code)
		}
		body := rec.Body.String()
		for _, w := range tc.want {
			if !strings.Contains(body, w) {
				t.Errorf("GET %s missing %q", tc.path, w)
			}
		}
	}

	// 2. Landing footer and form consent links are present.
	landRec := getPage(t, srv, nil, "/landing", false, "")
	if landRec.Code != http.StatusOK {
		t.Fatalf("GET /landing = %d, want 200", landRec.Code)
	}
	landBody := landRec.Body.String()
	for _, href := range []string{`href="/privacy"`, `href="/terms"`, `href="/contacts-requisites"`, `name="privacy_consent"`} {
		if !strings.Contains(landBody, href) {
			t.Errorf("GET /landing missing %s", href)
		}
	}

	preCookie := extractCookie(t, landRec.Result(), SessionCookieName)
	preCSRF := extractCSRFFromHTML(t, landBody)

	// 3. POST /feedback without privacy_consent -> 422, nothing saved.
	recNoConsent := postForm(t, srv, preCookie, preCSRF, "/feedback", url.Values{
		"role_or_contact": {"CTO @no-consent"},
		"message":         {"Валидное по длине сообщение без согласия"},
		"source_page":     {"landing"},
	}, true, "feedback-result")
	if recNoConsent.Code != http.StatusUnprocessableEntity {
		t.Fatalf("POST /feedback without consent = %d, want 422; body=%s", recNoConsent.Code, recNoConsent.Body.String())
	}
	if !strings.Contains(recNoConsent.Body.String(), "соглас") {
		t.Errorf("expected consent error message, got %s", recNoConsent.Body.String())
	}

	// Check DB has 0 feedback_entries and 0 feedback_submit events.
	var fbCnt, evCnt int
	if err := srv.db.QueryRow(`SELECT COUNT(1) FROM feedback_entries`).Scan(&fbCnt); err != nil {
		t.Fatalf("count feedback_entries: %v", err)
	}
	if err := srv.db.QueryRow(`SELECT COUNT(1) FROM product_events WHERE event_name = 'feedback_submit'`).Scan(&evCnt); err != nil {
		t.Fatalf("count feedback_submit: %v", err)
	}
	if fbCnt != 0 || evCnt != 0 {
		t.Fatalf("expected 0 feedback_entries and 0 feedback_submit events without consent, got fb=%d ev=%d", fbCnt, evCnt)
	}

	// 4. POST /feedback with privacy_consent -> 200 and persisted.
	recWithConsent := postForm(t, srv, preCookie, preCSRF, "/feedback", url.Values{
		"role_or_contact": {"CTO @with-consent"},
		"message":         {"Сообщение с подтверждённым согласием"},
		"source_page":     {"landing"},
		"privacy_consent": {"1"},
	}, true, "feedback-result")
	if recWithConsent.Code != http.StatusOK {
		t.Fatalf("POST /feedback with consent = %d, want 200; body=%s", recWithConsent.Code, recWithConsent.Body.String())
	}
	if err := srv.db.QueryRow(`SELECT COUNT(1) FROM feedback_entries`).Scan(&fbCnt); err != nil {
		t.Fatalf("count feedback_entries after consent: %v", err)
	}
	if fbCnt != 1 {
		t.Fatalf("expected 1 feedback_entry after consent, got %d", fbCnt)
	}

	// 4.1. Non-HTMX POST /feedback without consent -> 422 full page with preserved inputs, nothing saved.
	recNonHTMXErr := postForm(t, srv, preCookie, preCSRF, "/feedback", url.Values{
		"role_or_contact": {"CTO @non-htmx"},
		"message":         {"Сообщение без согласия non-HTMX"},
		"source_page":     {"landing"},
	}, false, "")
	if recNonHTMXErr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("non-HTMX POST /feedback without consent = %d, want 422", recNonHTMXErr.Code)
	}
	if !strings.Contains(recNonHTMXErr.Body.String(), "Подтвердите согласие") ||
		!strings.Contains(recNonHTMXErr.Body.String(), "CTO @non-htmx") ||
		!strings.Contains(recNonHTMXErr.Body.String(), "Сообщение без согласия non-HTMX") {
		t.Errorf("non-HTMX 422 response missing error or preserved inputs")
	}
	if err := srv.db.QueryRow(`SELECT COUNT(1) FROM feedback_entries`).Scan(&fbCnt); err != nil {
		t.Fatalf("count feedback_entries after non-HTMX error: %v", err)
	}
	if fbCnt != 1 {
		t.Fatalf("expected feedback_entries count to remain 1, got %d", fbCnt)
	}

	// 4.2. Non-HTMX POST /feedback with consent -> 303 redirect to /landing?feedback=ok#feedback.
	recNonHTMXOK := postForm(t, srv, preCookie, preCSRF, "/feedback", url.Values{
		"role_or_contact": {"CTO @non-htmx-ok"},
		"message":         {"Сообщение с согласием non-HTMX"},
		"source_page":     {"landing"},
		"privacy_consent": {"1"},
	}, false, "")
	if recNonHTMXOK.Code != http.StatusSeeOther || recNonHTMXOK.Header().Get("Location") != "/landing?feedback=ok#feedback" {
		t.Fatalf("non-HTMX POST /feedback with consent = %d loc=%q, want 303 /landing?feedback=ok#feedback",
			recNonHTMXOK.Code, recNonHTMXOK.Header().Get("Location"))
	}

	// 5. Demo authenticated UI (/queue) includes legal footer links.
	startRec := postForm(t, srv, preCookie, preCSRF, "/demo/start", nil, false, "")
	if startRec.Code != http.StatusSeeOther {
		t.Fatalf("POST /demo/start = %d, want 303", startRec.Code)
	}
	authCookie := extractCookie(t, startRec.Result(), SessionCookieName)
	queueRec := getPage(t, srv, authCookie, "/queue", false, "")
	if queueRec.Code != http.StatusOK {
		t.Fatalf("GET /queue = %d, want 200", queueRec.Code)
	}
	queueBody := queueRec.Body.String()
	for _, href := range []string{`href="/privacy"`, `href="/terms"`, `href="/contacts-requisites"`} {
		if !strings.Contains(queueBody, href) {
			t.Errorf("GET /queue missing legal link %s", href)
		}
	}
}

func TestPublicLegalPagesUpdatedPrivacyAndRequisites(t *testing.T) {
	cfg := defaultTestConfig()
	cfg.PublicLanding = true
	cfg.DemoMode = true
	cfg.OperatorName = "Иванов Иван Иванович"
	cfg.OperatorStatus = "Самозанятый (плательщик НПД)"
	cfg.OperatorINN = "123456789012"
	cfg.OperatorEmail = "operator@example.test"
	srv := newTestServer(t, cfg)

	privRec := getPage(t, srv, nil, "/privacy", false, "")
	if privRec.Code != http.StatusOK {
		t.Fatalf("GET /privacy = %d, want 200", privRec.Code)
	}
	privBody := privRec.Body.String()
	for _, want := range []string{
		"90 дней",
		"кроме хостинг-провайдера, обеспечивающего работу сервера",
		"исключительно в оперативной памяти сервера для ограничения частоты запросов",
		"территории Российской Федерации (российская облачная площадка Amvera Cloud)",
		"Самозанятый (плательщик НПД)",
		"Иванов Иван Иванович",
		"123456789012",
		`href="mailto:operator@example.test"`,
	} {
		if !strings.Contains(privBody, want) {
			t.Errorf("GET /privacy missing %q", want)
		}
	}

	reqRec := getPage(t, srv, nil, "/contacts-requisites", false, "")
	if reqRec.Code != http.StatusOK {
		t.Fatalf("GET /contacts-requisites = %d, want 200", reqRec.Code)
	}
	reqBody := reqRec.Body.String()
	for _, want := range []string{
		"Самозанятый (плательщик НПД)",
		"Иванов Иван Иванович",
		"123456789012",
		`href="mailto:operator@example.test"`,
	} {
		if !strings.Contains(reqBody, want) {
			t.Errorf("GET /contacts-requisites missing %q", want)
		}
	}
	for _, forbid := range []string{"является шаблоном", "legal-template-note"} {
		if strings.Contains(reqBody, forbid) {
			t.Errorf("GET /contacts-requisites must not contain %q", forbid)
		}
	}
}

func TestPublicLegalPagesEmptyAndInvalidOperatorDetails(t *testing.T) {
	t.Run("empty operator details return 200 with safe placeholders and emit startup WARN", func(t *testing.T) {
		ctx := context.Background()
		db, err := storage.OpenInMemory(ctx)
		if err != nil {
			t.Fatalf("OpenInMemory: %v", err)
		}
		defer func() { _ = db.Close() }()

		var logBuf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))

		cfg := defaultTestConfig()
		cfg.DemoMode = true
		cfg.PublicLanding = true
		cfg.CookieSecure = true
		srv, err := NewServer(cfg, db, logger)
		if err != nil {
			t.Fatalf("NewServer: %v", err)
		}
		defer srv.Close()

		logs := logBuf.String()
		for _, wantLog := range []string{"WARN", "NORISK_OPERATOR_NAME", "NORISK_OPERATOR_INN", "NORISK_OPERATOR_EMAIL"} {
			if !strings.Contains(logs, wantLog) {
				t.Errorf("expected startup WARN containing %q, got:\n%s", wantLog, logs)
			}
		}

		for _, path := range []string{"/privacy", "/terms", "/contacts-requisites"} {
			rec := getPage(t, srv, nil, path, false, "")
			if rec.Code != http.StatusOK {
				t.Fatalf("GET %s = %d, want 200", path, rec.Code)
			}
			body := rec.Body.String()
			for _, forbid := range []string{`href="mailto:`, "ИНН <code></code>", "ИНН: "} {
				if strings.Contains(body, forbid) {
					t.Errorf("GET %s with empty operator details must not contain %q", path, forbid)
				}
			}
		}
	})

	t.Run("complete details with valid email emit no operator WARN and render mailto link", func(t *testing.T) {
		ctx := context.Background()
		db, err := storage.OpenInMemory(ctx)
		if err != nil {
			t.Fatalf("OpenInMemory: %v", err)
		}
		defer func() { _ = db.Close() }()

		var logBuf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))

		cfg := defaultTestConfig()
		cfg.DemoMode = true
		cfg.PublicLanding = true
		cfg.CookieSecure = true
		cfg.OperatorName = "Иванов Иван Иванович"
		cfg.OperatorStatus = "Самозанятый"
		cfg.OperatorINN = "123456789012"
		cfg.OperatorEmail = "operator@example.test"
		srv, err := NewServer(cfg, db, logger)
		if err != nil {
			t.Fatalf("NewServer: %v", err)
		}
		defer srv.Close()

		if strings.Contains(logBuf.String(), "NORISK_OPERATOR_") {
			t.Errorf("unexpected operator WARN when complete valid details are set:\n%s", logBuf.String())
		}

		for _, path := range []string{"/privacy", "/terms", "/contacts-requisites"} {
			rec := getPage(t, srv, nil, path, false, "")
			if rec.Code != http.StatusOK {
				t.Fatalf("GET %s = %d, want 200", path, rec.Code)
			}
			body := rec.Body.String()
			if !strings.Contains(body, `href="mailto:operator@example.test"`) {
				t.Errorf("GET %s missing expected mailto link", path)
			}
		}
	})

	t.Run("invalid email does not render mailto link and emits startup WARN", func(t *testing.T) {
		for _, badEmail := range []string{
			"not a valid email",
			"user?subject=x@example.test",
			"user&b=1@example.test",
			"user#frag@example.test",
			"user/path@example.test",
			"user%20@example.test",
		} {
			t.Run(badEmail, func(t *testing.T) {
				ctx := context.Background()
				db, err := storage.OpenInMemory(ctx)
				if err != nil {
					t.Fatalf("OpenInMemory: %v", err)
				}
				defer func() { _ = db.Close() }()

				var logBuf bytes.Buffer
				logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))

				cfg := defaultTestConfig()
				cfg.DemoMode = true
				cfg.PublicLanding = true
				cfg.CookieSecure = true
				cfg.OperatorName = "Иванов Иван Иванович"
				cfg.OperatorStatus = "Самозанятый"
				cfg.OperatorINN = "123456789012"
				cfg.OperatorEmail = badEmail
				srv, err := NewServer(cfg, db, logger)
				if err != nil {
					t.Fatalf("NewServer: %v", err)
				}
				defer srv.Close()

				logs := logBuf.String()
				if !strings.Contains(logs, "WARN") || !strings.Contains(logs, "NORISK_OPERATOR_EMAIL") {
					t.Errorf("expected startup WARN mentioning NORISK_OPERATOR_EMAIL for %q, got:\n%s", badEmail, logs)
				}

				for _, path := range []string{"/privacy", "/terms", "/contacts-requisites"} {
					rec := getPage(t, srv, nil, path, false, "")
					if rec.Code != http.StatusOK {
						t.Fatalf("GET %s = %d, want 200", path, rec.Code)
					}
					body := rec.Body.String()
					if strings.Contains(body, `href="mailto:`) {
						t.Errorf("GET %s with invalid email %q must not contain mailto link", path, badEmail)
					}
					if !strings.Contains(body, "Иванов Иван Иванович") || !strings.Contains(body, "123456789012") {
						t.Errorf("GET %s missing configured operator name or INN", path)
					}
				}
			})
		}
	})
}

func TestRetentionCleanupStartupAndTicker(t *testing.T) {
	ctx := context.Background()
	db, err := storage.OpenInMemory(ctx)
	if err != nil {
		t.Fatalf("OpenInMemory: %v", err)
	}
	defer func() { _ = db.Close() }()

	now := time.Now().UTC()
	oldFeedbackAt := now.AddDate(-1, 0, -2).Format(time.RFC3339)
	keepFeedbackAt := now.AddDate(0, -11, 0).Format(time.RFC3339)
	oldEventAt := now.AddDate(0, 0, -91).Format(time.RFC3339)
	keepEventAt := now.AddDate(0, 0, -89).Format(time.RFC3339)

	if _, err := db.ExecContext(ctx, `
		INSERT INTO feedback_entries (role_or_contact, message, source_page, created_at) VALUES
		('old', 'Старый отзыв старше года', 'landing', ?),
		('keep', 'Актуальный отзыв моложе года', 'landing', ?)
	`, oldFeedbackAt, keepFeedbackAt); err != nil {
		t.Fatalf("seed feedback_entries: %v", err)
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO product_events (event_name, path, referrer_host, utm_source, created_at) VALUES
		('landing_view', '/landing', '', '', ?),
		('landing_view', '/landing', '', '', ?)
	`, oldEventAt, keepEventAt); err != nil {
		t.Fatalf("seed product_events: %v", err)
	}

	// Startup cleanup inside NewServer must remove only expired rows.
	cfg := defaultTestConfig()
	cfg.DemoMode = true
	cfg.PublicLanding = true
	srv, err := NewServer(cfg, db, nil)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer srv.Close()

	var fbCount, evCount int
	var fbRemaining, evRemaining string
	if err := db.QueryRowContext(ctx, `SELECT COUNT(1), COALESCE(MAX(role_or_contact), '') FROM feedback_entries`).Scan(&fbCount, &fbRemaining); err != nil {
		t.Fatalf("query feedback_entries after startup: %v", err)
	}
	if fbCount != 1 || fbRemaining != "keep" {
		t.Fatalf("feedback_entries after startup cleanup: count=%d remaining=%q, want 1 / keep", fbCount, fbRemaining)
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(1), COALESCE(MAX(created_at), '') FROM product_events`).Scan(&evCount, &evRemaining); err != nil {
		t.Fatalf("query product_events after startup: %v", err)
	}
	if evCount != 1 || evRemaining != keepEventAt {
		t.Fatalf("product_events after startup cleanup: count=%d remaining=%q, want 1 / %q", evCount, evRemaining, keepEventAt)
	}

	// Ticker cleanup: stop default 24h worker, insert expired row, and run short ticker.
	srv.retentionCloseOnce.Do(func() {
		close(srv.retentionStopCh)
		<-srv.retentionDoneCh
	})
	if _, err := db.ExecContext(ctx, `
		INSERT INTO feedback_entries (role_or_contact, message, source_page, created_at)
		VALUES ('ticker-old', 'Устаревшая запись для тикера', 'landing', ?)
	`, oldFeedbackAt); err != nil {
		t.Fatalf("insert ticker test feedback: %v", err)
	}
	srv.retentionStopCh = make(chan struct{})
	srv.retentionDoneCh = make(chan struct{})
	srv.retentionCloseOnce = sync.Once{}
	srv.startRetentionCleanup(10 * time.Millisecond)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		var cnt int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(1) FROM feedback_entries WHERE role_or_contact = 'ticker-old'`).Scan(&cnt); err == nil && cnt == 0 {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatal("scheduled retention ticker did not delete expired feedback entry in time")
}

func TestClientIPFromRequestTrustedProxies(t *testing.T) {
	trusted := []netip.Prefix{
		netip.MustParsePrefix("127.0.0.1/32"),
		netip.MustParsePrefix("10.0.0.0/8"),
	}

	t.Run("empty trusted proxies ignores forwarding headers", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "http://example.local/landing", nil)
		req.RemoteAddr = "127.0.0.1:43210"
		req.Header.Set("X-Forwarded-For", "198.51.100.99")
		req.Header.Set("X-Real-IP", "198.51.100.88")
		if got := clientIPFromRequest(req, nil); got != "127.0.0.1" {
			t.Fatalf("got %q, want 127.0.0.1", got)
		}
	})

	t.Run("untrusted remote addr ignores forwarding headers", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "http://example.local/landing", nil)
		req.RemoteAddr = "203.0.113.5:5555"
		req.Header.Set("X-Forwarded-For", "198.51.100.99")
		req.Header.Set("X-Real-IP", "198.51.100.88")
		if got := clientIPFromRequest(req, trusted); got != "203.0.113.5" {
			t.Fatalf("got %q, want 203.0.113.5", got)
		}
	})

	t.Run("trusted remote addr uses rightmost untrusted XFF", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "http://example.local/landing", nil)
		req.RemoteAddr = "127.0.0.1:5555"
		req.Header.Set("X-Forwarded-For", "203.0.113.1, 198.51.100.42, 10.10.1.2")
		req.Header.Set("X-Real-IP", "198.51.100.99")
		if got := clientIPFromRequest(req, trusted); got != "198.51.100.42" {
			t.Fatalf("got %q, want 198.51.100.42", got)
		}
	})

	t.Run("trusted remote addr falls back to X-Real-IP when XFF missing or malformed", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "http://example.local/landing", nil)
		req.RemoteAddr = "127.0.0.1:5555"
		req.Header.Set("X-Real-IP", "198.51.100.77")
		if got := clientIPFromRequest(req, trusted); got != "198.51.100.77" {
			t.Fatalf("got %q, want 198.51.100.77", got)
		}

		reqBadXFF := httptest.NewRequest(http.MethodGet, "http://example.local/landing", nil)
		reqBadXFF.RemoteAddr = "127.0.0.1:5555"
		reqBadXFF.Header.Set("X-Forwarded-For", "spoofed-not-ip, 10.1.2.3")
		reqBadXFF.Header.Set("X-Real-IP", "198.51.100.78")
		if got := clientIPFromRequest(reqBadXFF, trusted); got != "198.51.100.78" {
			t.Fatalf("got %q, want 198.51.100.78", got)
		}
	})
}

func TestPublicLandingRateLimitStopsSessionAndEventCreation(t *testing.T) {
	cfg := defaultTestConfig()
	cfg.DemoMode = true
	cfg.PublicLanding = true
	srv := newTestServer(t, cfg)

	for i := 0; i < landingIPLimit; i++ {
		req := httptest.NewRequest(http.MethodGet, "http://example.local/landing", nil)
		req.RemoteAddr = "198.51.100.77:1234"
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /landing #%d = %d, want 200", i+1, rec.Code)
		}
	}

	preBefore, _ := srv.sessions.Counts()
	var eventsBefore int
	if err := srv.db.QueryRow(`SELECT COUNT(1) FROM product_events WHERE event_name = 'landing_view'`).Scan(&eventsBefore); err != nil {
		t.Fatalf("count landing_view before limit: %v", err)
	}
	if eventsBefore != landingIPLimit {
		t.Fatalf("eventsBefore = %d, want %d", eventsBefore, landingIPLimit)
	}

	// Next cookie-less GET /landing from same IP -> 429, no new session, no landing_view row.
	reqOver := httptest.NewRequest(http.MethodGet, "http://example.local/landing", nil)
	reqOver.RemoteAddr = "198.51.100.77:1234"
	recOver := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recOver, reqOver)
	if recOver.Code != http.StatusTooManyRequests {
		t.Fatalf("over-limit GET /landing = %d, want 429", recOver.Code)
	}
	if recOver.Header().Get("Retry-After") == "" {
		t.Fatal("expected Retry-After header on 429 GET /landing")
	}
	if len(recOver.Result().Cookies()) != 0 {
		t.Fatalf("expected no session cookie on 429 GET /landing, got %v", recOver.Result().Cookies())
	}

	preAfter, _ := srv.sessions.Counts()
	if preAfter != preBefore {
		t.Fatalf("session count increased on 429 GET /landing: before=%d after=%d", preBefore, preAfter)
	}
	var eventsAfter int
	if err := srv.db.QueryRow(`SELECT COUNT(1) FROM product_events WHERE event_name = 'landing_view'`).Scan(&eventsAfter); err != nil {
		t.Fatalf("count landing_view after limit: %v", err)
	}
	if eventsAfter != eventsBefore {
		t.Fatalf("landing_view count increased on 429 GET /landing: before=%d after=%d", eventsBefore, eventsAfter)
	}

	// Different IP is still allowed.
	reqOther := httptest.NewRequest(http.MethodGet, "http://example.local/landing", nil)
	reqOther.RemoteAddr = "198.51.100.78:1234"
	recOther := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recOther, reqOther)
	if recOther.Code != http.StatusOK {
		t.Fatalf("GET /landing from different IP = %d, want 200", recOther.Code)
	}
}

func TestDemoStartIPRateLimitAndTrustedProxy(t *testing.T) {
	cfg := defaultTestConfig()
	cfg.DemoMode = true
	cfg.PublicLanding = true
	cfg.DemoAutoSeed = true
	cfg.TrustedProxies = []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}
	srv := newTestServer(t, cfg)

	// Obtain pre-auth cookie + CSRF via trusted proxy.
	landReq := httptest.NewRequest(http.MethodGet, "http://example.local/landing", nil)
	landReq.RemoteAddr = "127.0.0.1:1000"
	landReq.Header.Set("X-Forwarded-For", "198.51.100.20")
	landRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(landRec, landReq)
	if landRec.Code != http.StatusOK {
		t.Fatalf("GET /landing = %d, want 200", landRec.Code)
	}
	cookie := extractCookie(t, landRec.Result(), SessionCookieName)
	csrf := extractCSRFFromHTML(t, landRec.Body.String())

	startFrom := func(xff string) (*httptest.ResponseRecorder, *http.Cookie, string) {
		form := url.Values{"_csrf": {csrf}}
		req := httptest.NewRequest(http.MethodPost, "http://example.local/demo/start", strings.NewReader(form.Encode()))
		req.RemoteAddr = "127.0.0.1:1000"
		req.Header.Set("X-Forwarded-For", xff)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", "http://example.local")
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code == http.StatusSeeOther {
			for _, c := range rec.Result().Cookies() {
				if c.Name == SessionCookieName && c.Value != "" {
					if s, ok := srv.sessions.Get(c.Value); ok {
						return rec, c, s.CSRFToken
					}
				}
			}
		}
		return rec, cookie, csrf
	}

	for i := 0; i < demoStartIPLimit; i++ {
		var rec *httptest.ResponseRecorder
		rec, cookie, csrf = startFrom("198.51.100.20")
		if rec.Code != http.StatusSeeOther {
			t.Fatalf("POST /demo/start #%d = %d, want 303", i+1, rec.Code)
		}
	}

	recOver, _, _ := startFrom("198.51.100.20")
	if recOver.Code != http.StatusTooManyRequests {
		t.Fatalf("over-limit POST /demo/start = %d, want 429", recOver.Code)
	}
	if recOver.Header().Get("Retry-After") == "" {
		t.Fatal("expected Retry-After header on 429 POST /demo/start")
	}

	// Another client IP behind the same trusted proxy is allowed.
	recOther, _, _ := startFrom("198.51.100.21")
	if recOther.Code != http.StatusSeeOther {
		t.Fatalf("POST /demo/start from different client IP = %d, want 303", recOther.Code)
	}
}

func TestFeedbackIPAndGlobalRateLimits(t *testing.T) {
	t.Run("per-IP limit blocks cookie rotation from same IP", func(t *testing.T) {
		cfg := defaultTestConfig()
		cfg.DemoMode = true
		cfg.PublicLanding = true
		srv := newTestServer(t, cfg)

		sendWithFreshCookie := func(ip string) int {
			landReq := httptest.NewRequest(http.MethodGet, "http://example.local/landing", nil)
			landReq.RemoteAddr = ip + ":1111"
			landRec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(landRec, landReq)
			if landRec.Code != http.StatusOK {
				t.Fatalf("GET /landing = %d", landRec.Code)
			}
			c := extractCookie(t, landRec.Result(), SessionCookieName)
			csrf := extractCSRFFromHTML(t, landRec.Body.String())

			form := url.Values{
				"_csrf":           {csrf},
				"message":         {"Проверка IP-лимита с новой сессией"},
				"privacy_consent": {"1"},
			}
			req := httptest.NewRequest(http.MethodPost, "http://example.local/feedback", strings.NewReader(form.Encode()))
			req.RemoteAddr = ip + ":2222"
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.Header.Set("Origin", "http://example.local")
			req.Header.Set("HX-Request", "true")
			req.AddCookie(c)
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)
			return rec.Code
		}

		for i := 0; i < feedbackIPLimit; i++ {
			if code := sendWithFreshCookie("198.51.100.33"); code != http.StatusOK {
				t.Fatalf("POST /feedback #%d = %d, want 200", i+1, code)
			}
		}
		if code := sendWithFreshCookie("198.51.100.33"); code != http.StatusTooManyRequests {
			t.Fatalf("over-IP-limit POST /feedback = %d, want 429", code)
		}
	})

	t.Run("global ceiling blocks 101st feedback across distinct IPs", func(t *testing.T) {
		cfg := defaultTestConfig()
		cfg.DemoMode = true
		cfg.PublicLanding = true
		cfg.TrustedProxies = []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}
		srv := newTestServer(t, cfg)

		sendFromClient := func(clientIP string) *httptest.ResponseRecorder {
			landReq := httptest.NewRequest(http.MethodGet, "http://example.local/landing", nil)
			landReq.RemoteAddr = "127.0.0.1:1111"
			landReq.Header.Set("X-Forwarded-For", clientIP)
			landRec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(landRec, landReq)
			if landRec.Code != http.StatusOK {
				t.Fatalf("GET /landing (%s) = %d", clientIP, landRec.Code)
			}
			c := extractCookie(t, landRec.Result(), SessionCookieName)
			csrf := extractCSRFFromHTML(t, landRec.Body.String())

			form := url.Values{
				"_csrf":           {csrf},
				"message":         {"Проверка глобального потолка отзывов"},
				"privacy_consent": {"1"},
			}
			req := httptest.NewRequest(http.MethodPost, "http://example.local/feedback", strings.NewReader(form.Encode()))
			req.RemoteAddr = "127.0.0.1:2222"
			req.Header.Set("X-Forwarded-For", clientIP)
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.Header.Set("Origin", "http://example.local")
			req.Header.Set("HX-Request", "true")
			req.AddCookie(c)
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)
			return rec
		}

		for i := 1; i <= feedbackGlobalLimit; i++ {
			ip := fmt.Sprintf("198.51.%d.%d", i/250+1, i%250+1)
			rec := sendFromClient(ip)
			if rec.Code != http.StatusOK {
				t.Fatalf("POST /feedback #%d (%s) = %d, want 200", i, ip, rec.Code)
			}
		}

		recOver := sendFromClient("203.0.113.200")
		if recOver.Code != http.StatusTooManyRequests {
			t.Fatalf("101st POST /feedback = %d, want 429", recOver.Code)
		}
		if recOver.Header().Get("Retry-After") == "" {
			t.Fatal("expected Retry-After header on global 429")
		}

		var fbCount int
		if err := srv.db.QueryRow(`SELECT COUNT(1) FROM feedback_entries`).Scan(&fbCount); err != nil {
			t.Fatalf("count feedback_entries: %v", err)
		}
		if fbCount != feedbackGlobalLimit {
			t.Fatalf("feedback_entries count = %d, want %d", fbCount, feedbackGlobalLimit)
		}
	})
}

func TestDemoDestructiveCooldownAndInsecureCookieWarning(t *testing.T) {
	t.Run("cooldown enabled blocks cross-IP destructive ops with 429 and Retry-After", func(t *testing.T) {
		ctx := context.Background()
		db, err := storage.OpenInMemory(ctx)
		if err != nil {
			t.Fatalf("OpenInMemory: %v", err)
		}
		defer func() { _ = db.Close() }()

		var logBuf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))

		cfg := config.Config{
			Addr:                    ":8080",
			DBPath:                  ":memory:",
			DemoMode:                true,
			PublicLanding:           true,
			DemoAutoSeed:            true,
			CookieSecure:            false,
			ControlPercent:          30,
			WindowDays:              30,
			TrustedProxies:          []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")},
			DemoDestructiveCooldown: 60 * time.Second,
		}
		srv, err := NewServer(cfg, db, logger)
		if err != nil {
			t.Fatalf("NewServer: %v", err)
		}
		srv.loginFailDelay = 0
		defer srv.Close()

		// Startup logs WARN when DemoMode && PublicLanding && !CookieSecure.
		if !strings.Contains(logBuf.String(), "NORISK_COOKIE_SECURE") {
			t.Fatalf("expected startup WARN about NORISK_COOKIE_SECURE, got %q", logBuf.String())
		}

		// Helper to acquire session+CSRF via trusted proxy for a given client IP.
		getSession := func(clientIP string) (*http.Cookie, string) {
			req := httptest.NewRequest(http.MethodGet, "http://example.local/landing", nil)
			req.RemoteAddr = "127.0.0.1:1000"
			req.Header.Set("X-Forwarded-For", clientIP)
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("GET /landing (%s) = %d", clientIP, rec.Code)
			}
			return extractCookie(t, rec.Result(), SessionCookieName), extractCSRFFromHTML(t, rec.Body.String())
		}

		// 1. /demo/start WITHOUT queue_mode change (ab_70_30 == current 30) succeeds and does NOT consume cooldown.
		c1, csrf1 := getSession("198.51.100.10")
		startSameReq := httptest.NewRequest(http.MethodPost, "http://example.local/demo/start", strings.NewReader(url.Values{
			"_csrf":      {csrf1},
			"queue_mode": {"ab_70_30"},
		}.Encode()))
		startSameReq.RemoteAddr = "127.0.0.1:1001"
		startSameReq.Header.Set("X-Forwarded-For", "198.51.100.10")
		startSameReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		startSameReq.Header.Set("Origin", "http://example.local")
		startSameReq.AddCookie(c1)
		startSameRec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(startSameRec, startSameReq)
		if startSameRec.Code != http.StatusSeeOther {
			t.Fatalf("POST /demo/start (same mode) = %d, want 303", startSameRec.Code)
		}

		// 2. /demo/start WITH queue_mode change (ab_70_30 -> all_work) succeeds and activates 60s cooldown.
		c2, csrf2 := getSession("198.51.100.11")
		startSwitchReq := httptest.NewRequest(http.MethodPost, "http://example.local/demo/start", strings.NewReader(url.Values{
			"_csrf":      {csrf2},
			"queue_mode": {"all_work"},
		}.Encode()))
		startSwitchReq.RemoteAddr = "127.0.0.1:1002"
		startSwitchReq.Header.Set("X-Forwarded-For", "198.51.100.11")
		startSwitchReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		startSwitchReq.Header.Set("Origin", "http://example.local")
		startSwitchReq.AddCookie(c2)
		startSwitchRec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(startSwitchRec, startSwitchReq)
		if startSwitchRec.Code != http.StatusSeeOther {
			t.Fatalf("POST /demo/start (mode switch) = %d, want 303", startSwitchRec.Code)
		}
		authCookie := extractCookie(t, startSwitchRec.Result(), SessionCookieName)
		authSess, ok := srv.sessions.Get(authCookie.Value)
		if !ok {
			t.Fatal("expected rotated authenticated session")
		}

		// 3. Another IP trying POST /demo/start with mode switch during cooldown -> soft 303 redirect to /queue?cooldown=1, mode remains 0.
		c3, csrf3 := getSession("198.51.100.99")
		startBlockedReq := httptest.NewRequest(http.MethodPost, "http://example.local/demo/start", strings.NewReader(url.Values{
			"_csrf":      {csrf3},
			"queue_mode": {"ab_70_30"},
		}.Encode()))
		startBlockedReq.RemoteAddr = "127.0.0.1:1003"
		startBlockedReq.Header.Set("X-Forwarded-For", "198.51.100.99")
		startBlockedReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		startBlockedReq.Header.Set("Origin", "http://example.local")
		startBlockedReq.AddCookie(c3)
		startBlockedRec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(startBlockedRec, startBlockedReq)
		if startBlockedRec.Code != http.StatusSeeOther || startBlockedRec.Header().Get("Location") != "/queue?cooldown=1" {
			t.Fatalf("soft-cooldown /demo/start = %d loc=%q, want 303 /queue?cooldown=1", startBlockedRec.Code, startBlockedRec.Header().Get("Location"))
		}
		blockedCookie := extractCookie(t, startBlockedRec.Result(), SessionCookieName)
		withSessionSandboxDB(t, srv, blockedCookie, func(sbDB *sql.DB) {
			if gotPct := srv.activeControlPercentDB(ctx, sbDB); gotPct != 0 {
				t.Fatalf("activeControlPercent after cooldown /demo/start = %d, want 0", gotPct)
			}
		})

		// 4. POST /demo/reset from another IP during cooldown -> 429 + Retry-After.
		resetReq := httptest.NewRequest(http.MethodPost, "http://example.local/demo/reset", strings.NewReader(url.Values{
			"_csrf": {authSess.CSRFToken},
		}.Encode()))
		resetReq.RemoteAddr = "127.0.0.1:1004"
		resetReq.Header.Set("X-Forwarded-For", "198.51.100.50")
		resetReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resetReq.Header.Set("Origin", "http://example.local")
		resetReq.Header.Set("HX-Request", "true")
		resetReq.AddCookie(authCookie)
		resetRec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(resetRec, resetReq)
		if resetRec.Code != http.StatusTooManyRequests || resetRec.Header().Get("Retry-After") == "" {
			t.Fatalf("blocked /demo/reset = %d Retry-After=%q, want 429 + Retry-After", resetRec.Code, resetRec.Header().Get("Retry-After"))
		}

		// 5. POST /customers/{id}/erase during cooldown -> 429 + Retry-After, and account is NOT erased.
		accID := lookupSandboxAccountID(t, srv, authCookie, "demo_001")
		eraseReq := httptest.NewRequest(http.MethodPost, fmt.Sprintf("http://example.local/customers/%d/erase", accID), strings.NewReader(url.Values{
			"_csrf":   {authSess.CSRFToken},
			"confirm": {"УДАЛИТЬ"},
		}.Encode()))
		eraseReq.RemoteAddr = "127.0.0.1:1005"
		eraseReq.Header.Set("X-Forwarded-For", "198.51.100.51")
		eraseReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		eraseReq.Header.Set("Origin", "http://example.local")
		eraseReq.Header.Set("HX-Request", "true")
		eraseReq.AddCookie(authCookie)
		eraseRec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(eraseRec, eraseReq)
		if eraseRec.Code != http.StatusTooManyRequests || eraseRec.Header().Get("Retry-After") == "" {
			t.Fatalf("blocked /erase = %d Retry-After=%q, want 429 + Retry-After", eraseRec.Code, eraseRec.Header().Get("Retry-After"))
		}
		var erasedAt sql.NullString
		withSessionSandboxDB(t, srv, authCookie, func(sbDB *sql.DB) {
			if err := sbDB.QueryRowContext(ctx, `SELECT erased_at FROM accounts WHERE id = ?`, accID).Scan(&erasedAt); err != nil {
				t.Fatalf("query erased_at: %v", err)
			}
		})
		if erasedAt.Valid {
			t.Fatal("account was erased despite active cooldown")
		}

		// 6. POST /demo/load (step=1 and step=all) during cooldown -> 429 + Retry-After, DB is NOT reset.
		var runsBefore int
		withSessionSandboxDB(t, srv, authCookie, func(sbDB *sql.DB) {
			if err := sbDB.QueryRowContext(ctx, `SELECT COUNT(1) FROM score_runs`).Scan(&runsBefore); err != nil {
				t.Fatalf("count score_runs before blocked /demo/load: %v", err)
			}
		})
		for _, step := range []string{"1", "all"} {
			loadReq := httptest.NewRequest(http.MethodPost, "http://example.local/demo/load", strings.NewReader(url.Values{
				"_csrf":      {authSess.CSRFToken},
				"step":       {step},
				"queue_mode": {"ab_70_30"},
			}.Encode()))
			loadReq.RemoteAddr = "127.0.0.1:1006"
			loadReq.Header.Set("X-Forwarded-For", "198.51.100.52")
			loadReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			loadReq.Header.Set("Origin", "http://example.local")
			loadReq.Header.Set("HX-Request", "true")
			loadReq.AddCookie(authCookie)
			loadRec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(loadRec, loadReq)
			if loadRec.Code != http.StatusTooManyRequests || loadRec.Header().Get("Retry-After") == "" {
				t.Fatalf("blocked /demo/load step=%s = %d Retry-After=%q, want 429 + Retry-After", step, loadRec.Code, loadRec.Header().Get("Retry-After"))
			}
			withSessionSandboxDB(t, srv, authCookie, func(sbDB *sql.DB) {
				if gotPct := srv.activeControlPercentDB(ctx, sbDB); gotPct != 0 {
					t.Fatalf("activeControlPercent after blocked /demo/load step=%s = %d, want 0", step, gotPct)
				}
				var runsAfter int
				if err := sbDB.QueryRowContext(ctx, `SELECT COUNT(1) FROM score_runs`).Scan(&runsAfter); err != nil {
					t.Fatalf("count score_runs after blocked /demo/load step=%s: %v", step, err)
				}
				if runsAfter != runsBefore {
					t.Fatalf("score_runs count changed after blocked /demo/load step=%s: %d -> %d", step, runsBefore, runsAfter)
				}
			})
			if stillID := lookupSandboxAccountID(t, srv, authCookie, "demo_001"); stillID != accID {
				t.Fatalf("account id changed after blocked /demo/load step=%s: %d -> %d", step, accID, stillID)
			}
		}
	})

	t.Run("erase 404 on nonexistent account does not consume cooldown", func(t *testing.T) {
		ctx := context.Background()
		db, err := storage.OpenInMemory(ctx)
		if err != nil {
			t.Fatalf("OpenInMemory: %v", err)
		}
		defer func() { _ = db.Close() }()

		srv, err := NewServer(config.Config{
			Addr:                    ":8080",
			DBPath:                  ":memory:",
			DemoMode:                true,
			PublicLanding:           true,
			DemoAutoSeed:            true,
			CookieSecure:            false,
			ControlPercent:          30,
			WindowDays:              30,
			DemoDestructiveCooldown: 60 * time.Second,
		}, db, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatalf("NewServer: %v", err)
		}
		defer srv.Close()

		cookie, csrf, _ := loginViaHTTP(t, srv, "", "")

		// Nonexistent account returns 404 and must NOT burn global cooldown.
		missingErase := postForm(t, srv, cookie, csrf, "/customers/999999/erase", url.Values{
			"confirm": {"УДАЛИТЬ"},
		}, true, "erase-result")
		if missingErase.Code != http.StatusNotFound {
			t.Fatalf("nonexistent /erase = %d, want 404", missingErase.Code)
		}

		// Immediately following destructive op (/demo/reset) succeeds because 404 did not trigger cooldown.
		resetRec := postForm(t, srv, cookie, csrf, "/demo/reset", nil, true, "import-result")
		if resetRec.Code != http.StatusOK {
			t.Fatalf("/demo/reset after 404 /erase = %d, want 200; body=%s", resetRec.Code, resetRec.Body.String())
		}

		// While cooldown is now active, nonexistent /erase still returns 404 (not 429).
		missingDuringCooldown := postForm(t, srv, cookie, csrf, "/customers/999999/erase", url.Values{
			"confirm": {"УДАЛИТЬ"},
		}, true, "erase-result")
		if missingDuringCooldown.Code != http.StatusNotFound {
			t.Fatalf("nonexistent /erase during active cooldown = %d, want 404", missingDuringCooldown.Code)
		}
	})

	t.Run("demo load on existing runs triggers cooldown and blocks subsequent reload", func(t *testing.T) {
		for _, step := range []string{"1", "all"} {
			t.Run("step="+step, func(t *testing.T) {
				ctx := context.Background()
				db, err := storage.OpenInMemory(ctx)
				if err != nil {
					t.Fatalf("OpenInMemory: %v", err)
				}
				defer func() { _ = db.Close() }()

				srv, err := NewServer(config.Config{
					Addr:                    ":8080",
					DBPath:                  ":memory:",
					DemoMode:                true,
					PublicLanding:           true,
					DemoAutoSeed:            true,
					CookieSecure:            false,
					ControlPercent:          30,
					WindowDays:              30,
					DemoDestructiveCooldown: 60 * time.Second,
				}, db, slog.New(slog.NewTextHandler(io.Discard, nil)))
				if err != nil {
					t.Fatalf("NewServer: %v", err)
				}
				defer srv.Close()

				cookie, csrf, _ := loginViaHTTP(t, srv, "", "")
				origID := lookupSandboxAccountID(t, srv, cookie, "demo_001")

				// First reload on existing autoseeded DB succeeds and consumes cooldown.
				firstLoad := postForm(t, srv, cookie, csrf, "/demo/load", url.Values{
					"step":       {step},
					"queue_mode": {"all_work"},
				}, true, "import-result")
				if firstLoad.Code != http.StatusOK {
					t.Fatalf("first /demo/load step=%s = %d, want 200; body=%s", step, firstLoad.Code, firstLoad.Body.String())
				}
				reloadedID := lookupSandboxAccountID(t, srv, cookie, "demo_001")
				if reloadedID == origID {
					t.Fatalf("expected /demo/load step=%s to reset and reseed accounts", step)
				}

				// Second reload during cooldown returns 429 + Retry-After and preserves DB state.
				secondLoad := postForm(t, srv, cookie, csrf, "/demo/load", url.Values{
					"step":       {step},
					"queue_mode": {"ab_70_30"},
				}, true, "import-result")
				if secondLoad.Code != http.StatusTooManyRequests || secondLoad.Header().Get("Retry-After") == "" {
					t.Fatalf("second /demo/load step=%s = %d Retry-After=%q, want 429 + Retry-After", step, secondLoad.Code, secondLoad.Header().Get("Retry-After"))
				}
				withSessionSandboxDB(t, srv, cookie, func(sbDB *sql.DB) {
					if gotPct := srv.activeControlPercentDB(ctx, sbDB); gotPct != 0 {
						t.Fatalf("activeControlPercent after blocked /demo/load step=%s = %d, want 0", step, gotPct)
					}
				})
				if afterID := lookupSandboxAccountID(t, srv, cookie, "demo_001"); afterID != reloadedID {
					t.Fatalf("account id changed after blocked /demo/load step=%s: %d -> %d", step, reloadedID, afterID)
				}
			})
		}
	})

	t.Run("erase triggers cooldown after success while bad confirm does not", func(t *testing.T) {
		ctx := context.Background()
		db, err := storage.OpenInMemory(ctx)
		if err != nil {
			t.Fatalf("OpenInMemory: %v", err)
		}
		defer func() { _ = db.Close() }()

		srv, err := NewServer(config.Config{
			Addr:                    ":8080",
			DBPath:                  ":memory:",
			DemoMode:                true,
			PublicLanding:           true,
			DemoAutoSeed:            true,
			CookieSecure:            false,
			ControlPercent:          30,
			WindowDays:              30,
			DemoDestructiveCooldown: 60 * time.Second,
		}, db, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatalf("NewServer: %v", err)
		}
		defer srv.Close()

		cookie, csrf, _ := loginViaHTTP(t, srv, "", "")
		accID := lookupSandboxAccountID(t, srv, cookie, "demo_001")

		// Invalid confirm returns 400 and does NOT consume cooldown.
		badErase := postForm(t, srv, cookie, csrf, fmt.Sprintf("/customers/%d/erase", accID), url.Values{
			"confirm": {"WRONG"},
		}, true, "erase-result")
		if badErase.Code != http.StatusBadRequest {
			t.Fatalf("bad confirm /erase = %d, want 400", badErase.Code)
		}

		// Valid confirm succeeds (200 HX-Redirect) and activates cooldown.
		okErase := postForm(t, srv, cookie, csrf, fmt.Sprintf("/customers/%d/erase", accID), url.Values{
			"confirm": {"УДАЛИТЬ"},
		}, true, "erase-result")
		if okErase.Code != http.StatusOK {
			t.Fatalf("valid /erase = %d, want 200; body=%s", okErase.Code, okErase.Body.String())
		}

		// Subsequent /demo/reset hits 429 from cooldown.
		resetRec := postForm(t, srv, cookie, csrf, "/demo/reset", nil, true, "import-result")
		if resetRec.Code != http.StatusTooManyRequests || resetRec.Header().Get("Retry-After") == "" {
			t.Fatalf("/demo/reset after /erase = %d Retry-After=%q, want 429 + Retry-After", resetRec.Code, resetRec.Header().Get("Retry-After"))
		}
	})

	t.Run("concurrent demo start to same new mode avoids TOCTOU 429", func(t *testing.T) {
		ctx := context.Background()
		db, err := storage.OpenInMemory(ctx)
		if err != nil {
			t.Fatalf("OpenInMemory: %v", err)
		}
		defer func() { _ = db.Close() }()

		srv, err := NewServer(config.Config{
			Addr:                    ":8080",
			DBPath:                  ":memory:",
			DemoMode:                true,
			PublicLanding:           true,
			DemoAutoSeed:            true,
			CookieSecure:            false,
			ControlPercent:          30,
			WindowDays:              30,
			TrustedProxies:          []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")},
			DemoDestructiveCooldown: 60 * time.Second,
		}, db, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatalf("NewServer: %v", err)
		}
		defer srv.Close()

		getSession := func(clientIP string) (*http.Cookie, string) {
			req := httptest.NewRequest(http.MethodGet, "http://example.local/landing", nil)
			req.RemoteAddr = "127.0.0.1:2000"
			req.Header.Set("X-Forwarded-For", clientIP)
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("GET /landing (%s) = %d", clientIP, rec.Code)
			}
			return extractCookie(t, rec.Result(), SessionCookieName), extractCSRFFromHTML(t, rec.Body.String())
		}

		c1, csrf1 := getSession("198.51.100.71")
		c2, csrf2 := getSession("198.51.100.72")

		start := make(chan struct{})
		codes := make([]int, 2)
		respCookies := make([]*http.Cookie, 2)
		var wg sync.WaitGroup
		sendStart := func(idx int, clientIP string, cookie *http.Cookie, csrf string) {
			defer wg.Done()
			<-start
			req := httptest.NewRequest(http.MethodPost, "http://example.local/demo/start", strings.NewReader(url.Values{
				"_csrf":      {csrf},
				"queue_mode": {"all_work"},
			}.Encode()))
			req.RemoteAddr = "127.0.0.1:2001"
			req.Header.Set("X-Forwarded-For", clientIP)
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.Header.Set("Origin", "http://example.local")
			req.AddCookie(cookie)
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)
			codes[idx] = rec.Code
			if rec.Code == http.StatusSeeOther {
				respCookies[idx] = extractCookie(t, rec.Result(), SessionCookieName)
			}
		}
		wg.Add(2)
		go sendStart(0, "198.51.100.71", c1, csrf1)
		go sendStart(1, "198.51.100.72", c2, csrf2)
		close(start)
		wg.Wait()

		for i, code := range codes {
			if code != http.StatusSeeOther {
				t.Fatalf("concurrent POST /demo/start[%d] = %d, want 303 (codes=%v)", i, code, codes)
			}
			withSessionSandboxDB(t, srv, respCookies[i], func(sbDB *sql.DB) {
				if gotPct := srv.activeControlPercentDB(ctx, sbDB); gotPct != 0 {
					t.Fatalf("session[%d] activeControlPercent = %d, want 0", i, gotPct)
				}
			})
		}
	})
}

func TestPublicLandingFaviconOGTagsFitFAQAndSeparateConsent(t *testing.T) {
	t.Run("favicon.svg returns 200 OK with image/svg+xml and is linked in layout", func(t *testing.T) {
		cfg := defaultTestConfig()
		cfg.PublicLanding = true
		cfg.DemoMode = true
		srv := newTestServer(t, cfg)

		favRec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(favRec, httptest.NewRequest(http.MethodGet, "http://example.local/static/favicon.svg", nil))
		if favRec.Code != http.StatusOK {
			t.Fatalf("GET /static/favicon.svg = %d, want 200", favRec.Code)
		}
		if ct := favRec.Header().Get("Content-Type"); !strings.Contains(ct, "image/svg+xml") {
			t.Fatalf("GET /static/favicon.svg Content-Type = %q, want image/svg+xml", ct)
		}
		svgBody := favRec.Body.String()
		if !strings.Contains(svgBody, "<svg") || !strings.Contains(svgBody, "#0e63e6") {
			t.Fatalf("unexpected favicon.svg content: %s", svgBody)
		}
		if strings.Contains(svgBody, "xlink:href=") || strings.Contains(svgBody, "url(http") {
			t.Fatalf("favicon.svg must not reference external resources")
		}

		landRec := getPage(t, srv, nil, "/landing", false, "")
		if landRec.Code != http.StatusOK {
			t.Fatalf("GET /landing = %d, want 200", landRec.Code)
		}
		if !strings.Contains(landRec.Body.String(), `<link rel="icon" type="image/svg+xml" href="/static/favicon.svg">`) {
			t.Fatalf("GET /landing missing SVG favicon link")
		}
	})

	t.Run("og-cover.png returns 200 OK with image/png and valid PNG signature", func(t *testing.T) {
		cfg := defaultTestConfig()
		cfg.PublicLanding = true
		cfg.DemoMode = true
		srv := newTestServer(t, cfg)

		ogRec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(ogRec, httptest.NewRequest(http.MethodGet, "http://example.local/static/og-cover.png", nil))
		if ogRec.Code != http.StatusOK {
			t.Fatalf("GET /static/og-cover.png = %d, want 200", ogRec.Code)
		}
		if ct := ogRec.Header().Get("Content-Type"); !strings.Contains(ct, "image/png") {
			t.Fatalf("GET /static/og-cover.png Content-Type = %q, want image/png", ct)
		}
		pngBytes := ogRec.Body.Bytes()
		pngSig := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}
		if len(pngBytes) <= len(pngSig) || !bytes.HasPrefix(pngBytes, pngSig) {
			t.Fatalf("GET /static/og-cover.png body is empty or missing PNG signature (len=%d)", len(pngBytes))
		}
	})

	t.Run("OG tags use absolute TrustedOrigins URL and clean Russian copy", func(t *testing.T) {
		cfg := defaultTestConfig()
		cfg.PublicLanding = true
		cfg.DemoMode = true
		cfg.TrustedOrigins = []string{"https://noriskapp.ru"}
		srv := newTestServer(t, cfg)

		req := httptest.NewRequest(http.MethodGet, "http://internal-container:8080/", nil)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET / = %d, want 200", rec.Code)
		}
		body := rec.Body.String()

		for _, want := range []string{
			`<meta name="description" content="`,
			`<meta property="og:type" content="website">`,
			`<meta property="og:title" content="` + landingOGTitle + `">`,
			`<meta property="og:description" content="` + landingMetaDescription + `">`,
			`<meta property="og:url" content="https://noriskapp.ru/">`,
			`<meta property="og:image" content="https://noriskapp.ru/static/og-cover.png">`,
			`<meta property="og:image:width" content="1200">`,
			`<meta property="og:image:height" content="630">`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("GET / missing OG/meta tag %q", want)
			}
		}

		for _, forbid := range []string{"B2B", "b2b", "умный", "революционный", "экосистема", " ИИ "} {
			if strings.Contains(landingOGTitle, forbid) || strings.Contains(landingMetaDescription, forbid) {
				t.Errorf("OG copy must not contain %q", forbid)
			}
		}

		_, _, _, normURL, normImg := srv.publicPageMeta("//landing", "t", "d")
		if normURL != "https://noriskapp.ru/landing" || normImg != "https://noriskapp.ru/static/og-cover.png" {
			t.Errorf("publicPageMeta('//landing') = (%q, %q), want https://noriskapp.ru/landing and https://noriskapp.ru/static/og-cover.png", normURL, normImg)
		}
	})

	t.Run("Host Header Injection blocked when TrustedOrigins is empty", func(t *testing.T) {
		cfg := defaultTestConfig()
		cfg.PublicLanding = true
		cfg.DemoMode = true
		cfg.CookieSecure = false
		srv := newTestServer(t, cfg)

		for _, evilHost := range []string{"evil.example", "evil.example/phish?x=1"} {
			req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/landing", nil)
			req.Host = evilHost
			req.Header.Set("X-Forwarded-Proto", "https")
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("GET /landing with Host=%q = %d, want 200", evilHost, rec.Code)
			}
			body := rec.Body.String()
			if strings.Contains(body, "evil.example") {
				t.Errorf("Host Header Injection leaked %q into landing HTML", evilHost)
			}
			if strings.Contains(body, `<meta property="og:url"`) {
				t.Errorf("GET /landing must omit og:url when TrustedOrigins is empty (Host=%q)", evilHost)
			}
			if !strings.Contains(body, `<meta property="og:image" content="/static/og-cover.png">`) {
				t.Errorf("GET /landing must use relative og:image when TrustedOrigins is empty (Host=%q)", evilHost)
			}
		}
	})

	t.Run("landing renders fit block, 6-item native FAQ, and separate privacy consent", func(t *testing.T) {
		cfg := defaultTestConfig()
		cfg.PublicLanding = true
		cfg.DemoMode = true
		srv := newTestServer(t, cfg)

		rec := getPage(t, srv, nil, "/landing", false, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /landing = %d, want 200", rec.Code)
		}
		body := rec.Body.String()

		for _, want := range []string{
			`id="fit"`,
			"Кому подойдёт, а кому нет",
			"Подойдёт",
			"Не подойдёт",
			`id="faq"`,
			"Частые вопросы",
		} {
			if !strings.Contains(body, want) {
				t.Errorf("GET /landing missing %q", want)
			}
		}

		if got := strings.Count(body, `<details class="landing-faq-item">`); got != 6 {
			t.Errorf("FAQ <details> count = %d, want 6", got)
		}
		if got := strings.Count(body, `<summary class="landing-faq-summary">`); got != 6 {
			t.Errorf("FAQ <summary> count = %d, want 6", got)
		}

		consentLabelRe := regexp.MustCompile(`(?s)<label class="checkbox-label" for="privacy_consent">(.*?)</label>`)
		match := consentLabelRe.FindStringSubmatch(body)
		if len(match) < 2 {
			t.Fatalf("privacy_consent label not found in landing HTML")
		}
		consentLabelHTML := match[1]
		if !strings.Contains(consentLabelHTML, `href="/privacy"`) || !strings.Contains(consentLabelHTML, "обработку персональных данных") {
			t.Errorf("privacy_consent label must reference personal data policy: %s", consentLabelHTML)
		}
		if strings.Contains(consentLabelHTML, "/terms") || strings.Contains(consentLabelHTML, "Пользовательским соглашением") {
			t.Errorf("privacy_consent label must NOT bundle /terms: %s", consentLabelHTML)
		}
		if !strings.Contains(body, `Отправляя сообщение, вы принимаете <a href="/terms"`) {
			t.Errorf("expected separate /terms acceptance note under submit button")
		}
	})
}

func TestLegalComplianceAuditFixes(t *testing.T) {
	t.Run("GET /consent renders 200 with version, date, requisites, BreadcrumbList, unique meta description, and discovery links", func(t *testing.T) {
		cfg := defaultTestConfig()
		cfg.PublicLanding = true
		cfg.DemoMode = true
		cfg.TrustedOrigins = []string{"https://noriskapp.ru"}
		cfg.OperatorName = "ООО «ТестХост»"
		cfg.OperatorStatus = "Общество с ограниченной ответственностью"
		cfg.OperatorINN = "7701234567"
		cfg.OperatorOGRN = "1027700132195"
		cfg.OperatorAddress = "г. Москва, ул. Тестовая, д. 1"
		cfg.OperatorEmail = "legal@example.test"
		srv := newTestServer(t, cfg)

		consentRec := getPage(t, srv, nil, "/consent", false, "")
		if consentRec.Code != http.StatusOK {
			t.Fatalf("GET /consent = %d, want 200", consentRec.Code)
		}
		body := consentRec.Body.String()
		for _, want := range []string{
			"Согласие на обработку персональных данных",
			consentDocumentVersion,
			consentDocumentDateRU,
			"ООО «ТестХост»",
			"7701234567",
			"1027700132195",
			"г. Москва, ул. Тестовая, д. 1",
			`href="mailto:legal@example.test"`,
			`"BreadcrumbList"`,
			"Amvera Cloud",
		} {
			if !strings.Contains(body, want) {
				t.Errorf("GET /consent missing %q", want)
			}
		}

		// Unique meta descriptions across all 4 legal pages.
		descs := make(map[string]string)
		for _, p := range []string{"/privacy", "/terms", "/consent", "/contacts-requisites"} {
			rec := getPage(t, srv, nil, p, false, "")
			if rec.Code != http.StatusOK {
				t.Fatalf("GET %s = %d, want 200", p, rec.Code)
			}
			mDesc := regexp.MustCompile(`<meta name="description" content="([^"]+)"`).FindStringSubmatch(rec.Body.String())
			if len(mDesc) < 2 {
				t.Fatalf("GET %s missing meta description", p)
			}
			if prev, dup := descs[mDesc[1]]; dup {
				t.Errorf("duplicate meta description on %s and %s: %q", prev, p, mDesc[1])
			}
			descs[mDesc[1]] = p
		}

		robotsRec := getPage(t, srv, nil, "/robots.txt", false, "")
		if !strings.Contains(robotsRec.Body.String(), "Allow: /consent\n") {
			t.Errorf("robots.txt missing Allow: /consent:\n%s", robotsRec.Body.String())
		}
		sitemapRec := getPage(t, srv, nil, "/sitemap.xml", false, "")
		if !strings.Contains(sitemapRec.Body.String(), "<loc>https://noriskapp.ru/consent</loc>") {
			t.Errorf("sitemap.xml missing /consent:\n%s", sitemapRec.Body.String())
		}
		llmsRec := getPage(t, srv, nil, "/llms.txt", false, "")
		if !strings.Contains(llmsRec.Body.String(), "(https://noriskapp.ru/consent)") {
			t.Errorf("llms.txt missing /consent link:\n%s", llmsRec.Body.String())
		}
	})

	t.Run("legal pages return 404 when PublicLanding=false and DemoMode=false", func(t *testing.T) {
		cfg := defaultTestConfig()
		cfg.PublicLanding = false
		cfg.DemoMode = false
		cfg.AdminPassword = "strong-test-password-123"
		srv := newTestServer(t, cfg)

		for _, p := range []string{"/privacy", "/terms", "/contacts-requisites", "/consent"} {
			rec := getPage(t, srv, nil, p, false, "")
			if rec.Code != http.StatusNotFound {
				t.Errorf("private GET %s = %d, want 404", p, rec.Code)
			}
		}
	})

	t.Run("POST /feedback persists valid RFC3339 consent_accepted_at and consent_version", func(t *testing.T) {
		cfg := defaultTestConfig()
		cfg.PublicLanding = true
		cfg.DemoMode = true
		srv := newTestServer(t, cfg)

		landRec := getPage(t, srv, nil, "/landing", false, "")
		if landRec.Code != http.StatusOK {
			t.Fatalf("GET /landing = %d, want 200", landRec.Code)
		}
		preCookie := extractCookie(t, landRec.Result(), SessionCookieName)
		preCSRF := extractCSRFFromHTML(t, landRec.Body.String())

		rec := postForm(t, srv, preCookie, preCSRF, "/feedback", url.Values{
			"role_or_contact": {"Директор, director@example.test"},
			"message":         {"Прошу подготовить расчёт на обезличенных данных."},
			"source_page":     {"landing"},
			"privacy_consent": {"1"},
		}, true, "feedback-result")
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /feedback = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}

		var acceptedAt, version string
		if err := srv.db.QueryRow(`SELECT consent_accepted_at, consent_version FROM feedback_entries ORDER BY id DESC LIMIT 1`).Scan(&acceptedAt, &version); err != nil {
			t.Fatalf("query feedback_entries consent: %v", err)
		}
		if acceptedAt == "" {
			t.Fatal("expected non-empty consent_accepted_at")
		}
		if _, err := time.Parse(time.RFC3339, acceptedAt); err != nil {
			t.Fatalf("consent_accepted_at %q is not valid RFC3339: %v", acceptedAt, err)
		}
		if version != consentDocumentVersion {
			t.Fatalf("consent_version = %q, want %q", version, consentDocumentVersion)
		}
	})

	t.Run("privacy, terms, and landing forbid legal-template-note and Telegram/@telegram", func(t *testing.T) {
		cfg := defaultTestConfig()
		cfg.PublicLanding = true
		cfg.DemoMode = true
		srv := newTestServer(t, cfg)

		for _, p := range []string{"/privacy", "/terms"} {
			rec := getPage(t, srv, nil, p, false, "")
			if rec.Code != http.StatusOK {
				t.Fatalf("GET %s = %d, want 200", p, rec.Code)
			}
			body := rec.Body.String()
			for _, forbid := range []string{"legal-template-note", "Telegram", "@telegram"} {
				if strings.Contains(body, forbid) {
					t.Errorf("GET %s must not contain %q", p, forbid)
				}
			}
		}

		landRec := getPage(t, srv, nil, "/landing", false, "")
		if landRec.Code != http.StatusOK {
			t.Fatalf("GET /landing = %d, want 200", landRec.Code)
		}
		if strings.Contains(landRec.Body.String(), "@telegram") {
			t.Error("GET /landing must not contain @telegram")
		}
	})

	t.Run("landing JSON-LD omits price 0 on SoftwareApplication while /tools/csv-check keeps it", func(t *testing.T) {
		cfg := defaultTestConfig()
		cfg.PublicLanding = true
		cfg.DemoMode = true
		cfg.TrustedOrigins = []string{"https://noriskapp.ru"}
		srv := newTestServer(t, cfg)

		re := regexp.MustCompile(`(?s)<script type="application/ld\+json">(.*?)</script>`)

		landRec := getPage(t, srv, nil, "/", false, "")
		if landRec.Code != http.StatusOK {
			t.Fatalf("GET / = %d, want 200", landRec.Code)
		}
		mLand := re.FindStringSubmatch(landRec.Body.String())
		if len(mLand) < 2 {
			t.Fatal("GET / missing JSON-LD")
		}
		if strings.Contains(mLand[1], `"price":"0"`) || strings.Contains(mLand[1], `"offers"`) {
			t.Errorf("GET / JSON-LD SoftwareApplication must not contain offers/price 0: %s", mLand[1])
		}

		toolRec := getPage(t, srv, nil, "/tools/csv-check", false, "")
		if toolRec.Code != http.StatusOK {
			t.Fatalf("GET /tools/csv-check = %d, want 200", toolRec.Code)
		}
		mTool := re.FindStringSubmatch(toolRec.Body.String())
		if len(mTool) < 2 {
			t.Fatal("GET /tools/csv-check missing JSON-LD")
		}
		if !strings.Contains(mTool[1], `"price":"0"`) {
			t.Errorf("GET /tools/csv-check JSON-LD must keep price 0: %s", mTool[1])
		}
	})

	t.Run("contacts-requisites hides optional OGRN and Address when unset and shows when set", func(t *testing.T) {
		cfgEmpty := defaultTestConfig()
		cfgEmpty.PublicLanding = true
		cfgEmpty.DemoMode = true
		cfgEmpty.OperatorName = "Иванов Иван Иванович"
		cfgEmpty.OperatorINN = "123456789012"
		srvEmpty := newTestServer(t, cfgEmpty)

		recEmpty := getPage(t, srvEmpty, nil, "/contacts-requisites", false, "")
		if recEmpty.Code != http.StatusOK {
			t.Fatalf("GET /contacts-requisites (unset) = %d, want 200", recEmpty.Code)
		}
		bodyEmpty := recEmpty.Body.String()
		if strings.Contains(bodyEmpty, "ОГРН / ОГРНИП") || strings.Contains(bodyEmpty, "<dt>Адрес</dt>") {
			t.Errorf("/contacts-requisites must hide optional OGRN/Address when empty")
		}

		cfgSet := defaultTestConfig()
		cfgSet.PublicLanding = true
		cfgSet.DemoMode = true
		cfgSet.OperatorName = "ООО «ТестХост»"
		cfgSet.OperatorINN = "7701234567"
		cfgSet.OperatorOGRN = "1027700132195"
		cfgSet.OperatorAddress = "г. Москва, ул. Тестовая, д. 1"
		srvSet := newTestServer(t, cfgSet)

		recSet := getPage(t, srvSet, nil, "/contacts-requisites", false, "")
		if recSet.Code != http.StatusOK {
			t.Fatalf("GET /contacts-requisites (set) = %d, want 200", recSet.Code)
		}
		bodySet := recSet.Body.String()
		for _, want := range []string{"ОГРН / ОГРНИП", "1027700132195", "<dt>Адрес</dt>", "г. Москва, ул. Тестовая, д. 1"} {
			if !strings.Contains(bodySet, want) {
				t.Errorf("/contacts-requisites missing %q when set", want)
			}
		}
	})
}

func TestRecordProductEventBoundedTimeoutDoesNotBlockLanding(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "slow-analytics.db")

	db, err := storage.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	cfg := defaultTestConfig()
	cfg.DemoMode = true
	cfg.PublicLanding = true
	cfg.DemoAutoSeed = false

	var logBuf bytes.Buffer
	srv, err := NewServer(cfg, db, slog.New(slog.NewTextHandler(&logBuf, nil)))
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer srv.Close()
	srv.eventWriteTimeout = 120 * time.Millisecond

	// Hold an exclusive write lock from a second connection so INSERT into product_events
	// would otherwise stall for the full 5s busy_timeout (or longer on slow cloud storage).
	locker, err := sql.Open("sqlite", dbPath+"?_pragma=busy_timeout(0)&_txlock=immediate")
	if err != nil {
		t.Fatalf("open locker conn: %v", err)
	}
	defer func() { _ = locker.Close() }()

	lockTx, err := storage.BeginImmediate(ctx, locker)
	if err != nil {
		t.Fatalf("locker BeginImmediate: %v", err)
	}
	defer func() { _ = lockTx.Rollback() }()

	start := time.Now()
	req := httptest.NewRequest(http.MethodGet, "http://example.local/", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	elapsed := time.Since(start)

	if rec.Code != http.StatusOK {
		t.Fatalf("GET / under write lock = %d, want 200", rec.Code)
	}
	if elapsed < 100*time.Millisecond || elapsed >= 1*time.Second {
		t.Fatalf("GET / took %s under DB write lock, want within [100ms, 1s)", elapsed)
	}
	logOut := logBuf.String()
	if !strings.Contains(logOut, "record product event failed") || !strings.Contains(logOut, "context deadline exceeded") {
		t.Fatalf("expected timeout warning for product_events write, got logs: %s", logOut)
	}
	var evCount int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(1) FROM product_events`).Scan(&evCount); err != nil {
		t.Fatalf("count product_events: %v", err)
	}
	if evCount != 0 {
		t.Fatalf("product_events count = %d, want 0 after write timeout", evCount)
	}
}

func TestLandingTitleAndSEOEndpoints(t *testing.T) {
	t.Run("landing title has no duplicated brand suffix", func(t *testing.T) {
		cfg := defaultTestConfig()
		cfg.PublicLanding = true
		cfg.DemoMode = true
		cfg.TrustedOrigins = []string{"https://noriskapp.ru"}
		srv := newTestServer(t, cfg)

		req := httptest.NewRequest(http.MethodGet, "https://noriskapp.ru/", nil)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("GET / = %d, want 200", rec.Code)
		}
		wantTitle := "<title>Анализ рисков оттока для хостинг-провайдеров — NoRisk</title>"
		if !strings.Contains(rec.Body.String(), wantTitle) {
			t.Fatalf("GET / missing expected title %q", wantTitle)
		}
		if strings.Contains(rec.Body.String(), "NoRisk — Анализ рисков оттока") {
			t.Fatalf("GET / still contains duplicated NoRisk prefix in title")
		}
	})

	t.Run("robots.txt and sitemap.xml when public landing enabled with trusted origin", func(t *testing.T) {
		cfg := defaultTestConfig()
		cfg.PublicLanding = true
		cfg.DemoMode = true
		cfg.TrustedOrigins = []string{"https://noriskapp.ru"}
		srv := newTestServer(t, cfg)

		reqRobots := httptest.NewRequest(http.MethodGet, "http://evil.example/robots.txt", nil)
		recRobots := httptest.NewRecorder()
		srv.Handler().ServeHTTP(recRobots, reqRobots)
		if recRobots.Code != http.StatusOK {
			t.Fatalf("GET /robots.txt = %d, want 200", recRobots.Code)
		}
		robotsBody := recRobots.Body.String()
		for _, want := range []string{
			"User-agent: *",
			"Allow: /$",
			"Allow: /landing",
			"Disallow: /queue",
			"Disallow: /import",
			"Disallow: /customers/",
			"Disallow: /report",
			"Sitemap: https://noriskapp.ru/sitemap.xml",
		} {
			if !strings.Contains(robotsBody, want) {
				t.Errorf("robots.txt missing %q:\n%s", want, robotsBody)
			}
		}
		if strings.Contains(robotsBody, "evil.example") {
			t.Errorf("robots.txt leaked request Host:\n%s", robotsBody)
		}

		reqMap := httptest.NewRequest(http.MethodGet, "http://evil.example/sitemap.xml", nil)
		recMap := httptest.NewRecorder()
		srv.Handler().ServeHTTP(recMap, reqMap)
		if recMap.Code != http.StatusOK {
			t.Fatalf("GET /sitemap.xml = %d, want 200", recMap.Code)
		}
		if ct := recMap.Header().Get("Content-Type"); !strings.Contains(ct, "application/xml") {
			t.Errorf("sitemap.xml Content-Type = %q, want application/xml", ct)
		}
		mapBody := recMap.Body.String()
		for _, want := range []string{
			"http://www.sitemaps.org/schemas/sitemap/0.9",
			"<loc>https://noriskapp.ru/</loc>",
			"<loc>https://noriskapp.ru/privacy</loc>",
			"<loc>https://noriskapp.ru/terms</loc>",
			"<loc>https://noriskapp.ru/contacts-requisites</loc>",
		} {
			if !strings.Contains(mapBody, want) {
				t.Errorf("sitemap.xml missing %q:\n%s", want, mapBody)
			}
		}
		if strings.Contains(mapBody, "/landing") {
			t.Errorf("sitemap.xml must not contain /landing:\n%s", mapBody)
		}
		if strings.Contains(mapBody, "evil.example") {
			t.Errorf("sitemap.xml leaked request Host:\n%s", mapBody)
		}
	})

	t.Run("public landing without TrustedOrigins omits sitemap", func(t *testing.T) {
		cfg := defaultTestConfig()
		cfg.PublicLanding = true
		cfg.DemoMode = true
		cfg.CookieSecure = false
		srv := newTestServer(t, cfg)

		recRobots := httptest.NewRecorder()
		srv.Handler().ServeHTTP(recRobots, httptest.NewRequest(http.MethodGet, "http://evil.example/robots.txt", nil))
		if recRobots.Code != http.StatusOK {
			t.Fatalf("GET /robots.txt = %d, want 200", recRobots.Code)
		}
		if strings.Contains(recRobots.Body.String(), "Sitemap:") {
			t.Errorf("robots.txt must omit Sitemap when TrustedOrigins is empty:\n%s", recRobots.Body.String())
		}

		recMap := httptest.NewRecorder()
		srv.Handler().ServeHTTP(recMap, httptest.NewRequest(http.MethodGet, "http://evil.example/sitemap.xml", nil))
		if recMap.Code != http.StatusNotFound {
			t.Fatalf("GET /sitemap.xml = %d, want 404 when TrustedOrigins is empty", recMap.Code)
		}
	})

	t.Run("private mode disallows crawling and returns 404 for sitemap", func(t *testing.T) {
		cfg := defaultTestConfig()
		cfg.PublicLanding = false
		cfg.DemoMode = false
		cfg.AdminPassword = "strong-test-password-123"
		srv := newTestServer(t, cfg)

		recRobots := httptest.NewRecorder()
		srv.Handler().ServeHTTP(recRobots, httptest.NewRequest(http.MethodGet, "http://example.local/robots.txt", nil))
		if recRobots.Code != http.StatusOK {
			t.Fatalf("GET /robots.txt = %d, want 200", recRobots.Code)
		}
		if got := recRobots.Body.String(); got != "User-agent: *\nDisallow: /\n" {
			t.Fatalf("private robots.txt = %q, want Disallow: /", got)
		}

		recMap := httptest.NewRecorder()
		srv.Handler().ServeHTTP(recMap, httptest.NewRequest(http.MethodGet, "http://example.local/sitemap.xml", nil))
		if recMap.Code != http.StatusNotFound {
			t.Fatalf("private GET /sitemap.xml = %d, want 404", recMap.Code)
		}
	})
}

