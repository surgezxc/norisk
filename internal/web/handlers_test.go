package web

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"norisk/internal/cohort"
	"norisk/internal/config"
	"norisk/internal/domain"
	"norisk/internal/ingest"
	"norisk/internal/storage"
)

var pendingTokenRe = regexp.MustCompile(`name="pending_token"\s+value="([^"]+)"`)

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func newTestServerWithLogs(t *testing.T, cfg config.Config) (*Server, *lockedBuffer) {
	t.Helper()
	db, err := storage.OpenInMemory(context.Background())
	if err != nil {
		t.Fatalf("OpenInMemory: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	logBuf := &lockedBuffer{}
	logger := slog.New(slog.NewTextHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	srv, err := NewServer(cfg, db, logger)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	srv.loginFailDelay = 0
	t.Cleanup(srv.Close)
	return srv, logBuf
}

func readFixtureBytes(t *testing.T, name string) []byte {
	t.Helper()
	p := filepath.Join("..", "..", "docs", "fixtures", name)
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read fixture %s: %v", p, err)
	}
	return b
}

func postMultipartCSV(
	t *testing.T,
	srv *Server,
	cookie *http.Cookie,
	csrfToken string,
	filename string,
	csvBytes []byte,
	fields map[string]string,
	htmx bool,
) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for k, v := range fields {
		if err := mw.WriteField(k, v); err != nil {
			t.Fatalf("WriteField(%s): %v", k, err)
		}
	}
	fw, err := mw.CreateFormFile("file", filename)
	if err != nil {
		t.Fatalf("CreateFormFile: %v", err)
	}
	if _, err := fw.Write(csvBytes); err != nil {
		t.Fatalf("Write CSV: %v", err)
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("Close multipart writer: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "http://example.local/import", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("X-CSRF-Token", csrfToken)
	req.Header.Set("Origin", "http://example.local")
	if htmx {
		req.Header.Set("HX-Request", "true")
	}
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func postForm(
	t *testing.T,
	srv *Server,
	cookie *http.Cookie,
	csrfToken string,
	path string,
	values url.Values,
	htmx bool,
	hxTarget string,
) *httptest.ResponseRecorder {
	t.Helper()
	if values == nil {
		values = url.Values{}
	}
	req := httptest.NewRequest(http.MethodPost, "http://example.local"+path, strings.NewReader(values.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("X-CSRF-Token", csrfToken)
	req.Header.Set("Origin", "http://example.local")
	if htmx {
		req.Header.Set("HX-Request", "true")
	}
	if hxTarget != "" {
		req.Header.Set("HX-Target", hxTarget)
	}
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func getPage(
	t *testing.T,
	srv *Server,
	cookie *http.Cookie,
	path string,
	htmx bool,
	hxTarget string,
) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "http://example.local"+path, nil)
	if htmx {
		req.Header.Set("HX-Request", "true")
	}
	if hxTarget != "" {
		req.Header.Set("HX-Target", hxTarget)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func lookupAccountID(t *testing.T, db *sql.DB, externalID string) int64 {
	t.Helper()
	var id int64
	if err := db.QueryRow(`SELECT id FROM accounts WHERE external_id = ?`, externalID).Scan(&id); err != nil {
		t.Fatalf("lookup account %s: %v", externalID, err)
	}
	return id
}

func withSessionSandboxDB(t *testing.T, srv *Server, cookie *http.Cookie, fn func(db *sql.DB)) {
	t.Helper()
	if srv == nil || srv.sandboxes == nil || cookie == nil {
		fn(srv.db)
		return
	}
	sess, ok := srv.sessions.Get(cookie.Value)
	if !ok {
		t.Fatalf("session not found for cookie")
	}
	db, release, err := srv.requestDB(context.Background(), sess)
	if err != nil {
		t.Fatalf("requestDB: %v", err)
	}
	defer release()
	fn(db)
}

func lookupSandboxAccountID(t *testing.T, srv *Server, cookie *http.Cookie, externalID string) int64 {
	t.Helper()
	var id int64
	withSessionSandboxDB(t, srv, cookie, func(db *sql.DB) {
		id = lookupAccountID(t, db, externalID)
	})
	return id
}

func withDemoTemplateDB(t *testing.T, srv *Server, tplName string, fn func(db *sql.DB)) {
	t.Helper()
	if srv == nil || srv.sandboxes == nil {
		fn(srv.db)
		return
	}
	db, err := srv.sandboxes.ReadOnlyDB(context.Background(), tplName)
	if err != nil {
		t.Fatalf("ReadOnlyDB(%s): %v", tplName, err)
	}
	fn(db)
}

func TestDemoFullLifecycle(t *testing.T) {
	cfg := config.Config{
		Addr:           ":8080",
		DBPath:         ":memory:",
		DemoMode:       true,
		ControlPercent: 30,
		MinLossRub:     0,
		VIPLossRub:     0,
		WindowDays:     30,
	}
	srv, logBuf := newTestServerWithLogs(t, cfg)
	cookie, csrf, _ := loginViaHTTP(t, srv, "", "")

	// 1. Static app.js and template.csv checks.
	jsRec := getPage(t, srv, nil, "/static/app.js", false, "")
	if jsRec.Code != http.StatusOK || !strings.Contains(jsRec.Body.String(), "navigator.clipboard") || !strings.Contains(jsRec.Body.String(), "execCommand") {
		t.Fatalf("GET /static/app.js failed: status=%d", jsRec.Code)
	}

	tplRec := getPage(t, srv, cookie, "/demo/template.csv", false, "")
	if tplRec.Code != http.StatusOK {
		t.Fatalf("GET /demo/template.csv status = %d, want 200", tplRec.Code)
	}
	if ct := tplRec.Header().Get("Content-Type"); ct != "text/csv; charset=utf-8" {
		t.Errorf("template Content-Type = %q, want text/csv; charset=utf-8", ct)
	}
	if cd := tplRec.Header().Get("Content-Disposition"); !strings.Contains(cd, `norisk-template.csv`) {
		t.Errorf("template Content-Disposition = %q", cd)
	}
	rawTpl := tplRec.Body.Bytes()
	if !bytes.HasPrefix(rawTpl, []byte{0xEF, 0xBB, 0xBF}) {
		t.Errorf("template.csv missing UTF-8 BOM")
	}
	if snap, err := domain.ParseCSV(bytes.NewReader(rawTpl), domain.CSVParseOptions{}); err != nil || snap.RowCount != 2 {
		t.Fatalf("template.csv failed domain.ParseCSV: rows=%v err=%v", snap, err)
	}

	// 2. GET /import in demo mode (DemoAutoSeed=false) shows sandbox policy & single load button (no file input, no 2-step buttons).
	impGet := getPage(t, srv, cookie, "/import", false, "")
	if impGet.Code != http.StatusOK {
		t.Fatalf("GET /import status = %d, want 200", impGet.Code)
	}
	impHTML := impGet.Body.String()
	for _, want := range []string{
		"Загрузка реальных CSV из BILLmanager или другого биллинга отключена в публичной песочнице ради 152-ФЗ",
		"Загрузить День 1",
		`data-testid="demo-load-all"`,
		`/demo/template.csv`,
		`/static/app.js`,
	} {
		if !strings.Contains(impHTML, want) {
			t.Errorf("GET /import missing %q", want)
		}
	}
	for _, forbid := range []string{`type="file"`, `data-testid="demo-load-step-1"`, `data-testid="demo-load-step-2"`} {
		if strings.Contains(impHTML, forbid) {
			t.Errorf("GET /import in demo mode must not render %s", forbid)
		}
	}

	// 3. Invalid demo step -> 400.
	badStep := postForm(t, srv, cookie, csrf, "/demo/load", url.Values{"step": {"99"}}, true, "import-result")
	if badStep.Code != http.StatusBadRequest {
		t.Fatalf("POST /demo/load?step=99 status = %d, want 400", badStep.Code)
	}

	// 4. Load Demo Snapshot 1 (as_of=2026-12-01T00:00:00Z) via HTMX.
	step1Rec := postForm(t, srv, cookie, csrf, "/demo/load", url.Values{"step": {"1"}}, true, "import-result")
	if step1Rec.Code != http.StatusOK {
		t.Fatalf("POST /demo/load step=1 status = %d, want 200; body=%s", step1Rec.Code, step1Rec.Body.String())
	}
	step1Body := step1Rec.Body.String()
	for _, want := range []string{
		`id="import-result"`,
		"01.12.2026",
		"рабочая группа — 51, контрольная группа — 23",
		"Шаг 1 выполнен",
		`href="/queue"`,
		`hx-swap-oob="outerHTML"`,
	} {
		if !strings.Contains(step1Body, want) {
			t.Errorf("demo step=1 response missing %q", want)
		}
	}

	// GET / now redirects to /queue because a completed run exists.
	idxRec := getPage(t, srv, cookie, "/", false, "")
	if idxRec.Code != http.StatusSeeOther || idxRec.Header().Get("Location") != "/queue" {
		t.Fatalf("GET / after import: status=%d location=%q, want 303 /queue", idxRec.Code, idxRec.Header().Get("Location"))
	}

	// 5. Queue tabs: work, control (strictly read-only), low_risk (read-only), no_score.
	qWork := getPage(t, srv, cookie, "/queue", false, "")
	if qWork.Code != http.StatusOK {
		t.Fatalf("GET /queue status = %d, want 200", qWork.Code)
	}
	qWorkHTML := qWork.Body.String()
	for _, want := range []string{"ООО «СеверЛогистик»", "13 823,49 ₽", "АО «ТехноПромСнаб»", "10 594,56 ₽", "Пропустить"} {
		if !strings.Contains(qWorkHTML, want) {
			t.Errorf("GET /queue (work) missing %q", want)
		}
	}

	// HTMX fragment for control tab must NOT include <!DOCTYPE html> or action buttons.
	qCtrl := getPage(t, srv, cookie, "/queue?tab=control", true, "queue-table")
	if qCtrl.Code != http.StatusOK {
		t.Fatalf("HTMX GET /queue?tab=control status = %d, want 200", qCtrl.Code)
	}
	qCtrlHTML := qCtrl.Body.String()
	if strings.Contains(qCtrlHTML, "<!DOCTYPE html>") {
		t.Error("HTMX queue-table partial must not wrap full HTML layout")
	}
	if !strings.Contains(qCtrlHTML, "Контрольная группа") {
		t.Error("control tab missing expected header")
	}
	if strings.Contains(qCtrlHTML, "/actions") || strings.Contains(qCtrlHTML, "Пропустить") {
		t.Error("control tab must be strictly read-only without action buttons")
	}

	// Low-risk tab shows scored accounts below high-risk threshold (read-only).
	qLow := getPage(t, srv, cookie, "/queue?tab=low_risk", true, "queue-table")
	if qLow.Code != http.StatusOK || !strings.Contains(qLow.Body.String(), "ООО «СибСтрой»") {
		t.Fatalf("low_risk tab missing demo_011; status=%d", qLow.Code)
	}
	if strings.Contains(qLow.Body.String(), "/actions") || strings.Contains(qLow.Body.String(), "Пропустить") {
		t.Error("low_risk tab must be read-only without action buttons")
	}

	qNoScore := getPage(t, srv, cookie, "/queue?tab=no_score", true, "queue-table")
	if qNoScore.Code != http.StatusOK || !strings.Contains(qNoScore.Body.String(), "ООО «АрхивПроект»") {
		t.Fatalf("no_score tab missing demo_039; status=%d", qNoScore.Code)
	}

	// 6. Customer card + actions: contacted -> undone -> contacted on demo_001, quick skipped on demo_002.
	acc001ID := lookupSandboxAccountID(t, srv, cookie, "demo_001")
	acc002ID := lookupSandboxAccountID(t, srv, cookie, "demo_002")

	cardRec := getPage(t, srv, cookie, fmt.Sprintf("/customers/%d", acc001ID), false, "")
	if cardRec.Code != http.StatusOK {
		t.Fatalf("GET /customers/%d status = %d, want 200", acc001ID, cardRec.Code)
	}
	cardHTML := cardRec.Body.String()
	for _, want := range []string{
		"ООО «СеверЛогистик»",
		"13 823,49 ₽",
		"Dedicated Xeon E",
		"Здравствуйте! Пишем по аккаунту ООО «СеверЛогистик».",
		`data-copy-target="draft-text"`,
		fmt.Sprintf(`/customers/%d?min_loss=0`, acc002ID),
		`name="confirm"`,
	} {
		if !strings.Contains(cardHTML, want) {
			t.Errorf("customer card demo_001 missing %q", want)
		}
	}

	// Mark contacted with note (verify note is NOT leaked to server logs).
	const secretNote = "Личная заметка оператора: перезвонить Ивану"
	act1 := postForm(t, srv, cookie, csrf, fmt.Sprintf("/customers/%d/actions", acc001ID), url.Values{
		"status": {"contacted"},
		"note":   {secretNote},
	}, true, "action-panel")
	if act1.Code != http.StatusOK || !strings.Contains(act1.Body.String(), "Связались") || !strings.Contains(act1.Body.String(), defaultDemoOperatorName) {
		t.Fatalf("action contacted failed: status=%d body=%s", act1.Code, act1.Body.String())
	}

	// Mark undone -> returns to pending.
	act2 := postForm(t, srv, cookie, csrf, fmt.Sprintf("/customers/%d/actions", acc001ID), url.Values{
		"status": {"undone"},
	}, true, "action-panel")
	if act2.Code != http.StatusOK || !strings.Contains(act2.Body.String(), "Не отработан") {
		t.Fatalf("action undone failed: status=%d body=%s", act2.Code, act2.Body.String())
	}

	// Mark contacted again so snapshot_2 attributes demo_001 as contacted.
	act3 := postForm(t, srv, cookie, csrf, fmt.Sprintf("/customers/%d/actions", acc001ID), url.Values{
		"status": {"contacted"},
	}, true, "action-panel")
	if act3.Code != http.StatusOK || !strings.Contains(act3.Body.String(), "Связались") {
		t.Fatalf("second action contacted failed: status=%d", act3.Code)
	}

	// Quick skip on demo_002 from queue returns updated queue-row fragment.
	skipRec := postForm(t, srv, cookie, csrf, fmt.Sprintf("/customers/%d/actions", acc002ID), url.Values{
		"status": {"skipped"},
		"source": {"queue"},
		"tab":    {"work"},
	}, true, fmt.Sprintf("queue-row-%d", acc002ID))
	if skipRec.Code != http.StatusOK {
		t.Fatalf("quick skip status = %d, want 200; body=%s", skipRec.Code, skipRec.Body.String())
	}
	if !strings.Contains(skipRec.Body.String(), fmt.Sprintf(`id="queue-row-%d"`, acc002ID)) || !strings.Contains(skipRec.Body.String(), "Пропущен") {
		t.Errorf("quick skip response did not return updated queue row: %s", skipRec.Body.String())
	}

	// Verify server logs never captured customer PII or action note.
	logs := logBuf.String()
	for _, pii := range []string{"it@severlog.example.test", "ООО «СеверЛогистик»", secretNote} {
		if strings.Contains(logs, pii) {
			t.Errorf("server logs leaked PII %q", pii)
		}
	}

	// 7. Load Demo Snapshot 2 (as_of=2026-12-08T00:00:00Z).
	step2Rec := postForm(t, srv, cookie, csrf, "/demo/load", url.Values{"step": {"2"}}, true, "import-result")
	if step2Rec.Code != http.StatusOK {
		t.Fatalf("POST /demo/load step=2 status = %d, want 200; body=%s", step2Rec.Code, step2Rec.Body.String())
	}
	if !strings.Contains(step2Rec.Body.String(), "08.12.2026") || !strings.Contains(step2Rec.Body.String(), "Новые назначения: рабочая группа — 0, контрольная группа — 0") {
		t.Errorf("step=2 summary mismatch: %s", step2Rec.Body.String())
	}

	// Duplicate POST /demo/load step=2 must NOT create an extra empty 0/0 run.
	dupStep2 := postForm(t, srv, cookie, csrf, "/demo/load", url.Values{"step": {"2"}}, true, "import-result")
	if dupStep2.Code != http.StatusOK || !strings.Contains(dupStep2.Body.String(), "уже загружен") {
		t.Fatalf("duplicate step=2 response = %d body=%s", dupStep2.Code, dupStep2.Body.String())
	}
	var runsCount int
	withSessionSandboxDB(t, srv, cookie, func(sbDB *sql.DB) {
		if err := sbDB.QueryRow(`SELECT COUNT(1) FROM score_runs`).Scan(&runsCount); err != nil {
			t.Fatalf("count score_runs: %v", err)
		}
	})
	if runsCount != 2 {
		t.Fatalf("score_runs count after duplicate step=2 = %d, want 2", runsCount)
	}

	// 8. Report matches enriched demo expectations (work vs control + work breakdown, NO low sample warning because control >= 20).
	repRec := getPage(t, srv, cookie, "/report?window=30&min_loss=0", false, "")
	if repRec.Code != http.StatusOK {
		t.Fatalf("GET /report status = %d, want 200", repRec.Code)
	}
	repHTML := repRec.Body.String()
	if strings.Contains(repHTML, `data-testid="low-sample-warning"`) {
		t.Errorf("GET /report must NOT show low-sample-warning on 170-account demo dataset (>=20 resolved in control)")
	}
	for _, want := range []string{
		"252 930,00 ₽", // work renewed revenue
		"37 000,00 ₽",  // contacted renewed revenue (demo_001)
		"14 500,00 ₽",  // skipped renewed revenue (demo_002 mixed)
		"70.8%",        // work renewed/resolved (34/48)
		"47.6%",        // control renewed/resolved (10/21)
		"+23.2 п.п.",   // delta work (70.8%) - control (47.6%)
	} {
		if !strings.Contains(repHTML, want) {
			t.Errorf("GET /report missing %q", want)
		}
	}

	// 9. Reset demo clears all domain & tombstone tables atomically while keeping app_meta salt.
	resetRec := postForm(t, srv, cookie, csrf, "/demo/reset", nil, true, "import-result")
	if resetRec.Code != http.StatusOK || !strings.Contains(resetRec.Body.String(), "Данные песочницы очищены") {
		t.Fatalf("POST /demo/reset failed: status=%d body=%s", resetRec.Code, resetRec.Body.String())
	}
	withSessionSandboxDB(t, srv, cookie, func(sbDB *sql.DB) {
		for _, tbl := range []string{"service_events", "action_logs", "work_assignments", "services", "accounts", "score_runs", "erased_external_ids"} {
			var cnt int
			if err := sbDB.QueryRow("SELECT COUNT(1) FROM " + tbl).Scan(&cnt); err != nil {
				t.Fatalf("count %s: %v", tbl, err)
			}
			if cnt != 0 {
				t.Errorf("table %s has %d rows after demo reset, want 0", tbl, cnt)
			}
		}
		var saltLen int
		if err := sbDB.QueryRow(`SELECT LENGTH(value) FROM app_meta WHERE key = ?`, storage.MetaKeyPIIHashSalt).Scan(&saltLen); err != nil {
			t.Fatalf("query app_meta salt after demo reset: %v", err)
		}
		if saltLen != 64 {
			t.Errorf("app_meta pii_hash_salt length = %d after demo reset, want 64", saltLen)
		}
	})
}

func TestImportValidation422AndZeroPIILeak(t *testing.T) {
	srv, logBuf := newTestServerWithLogs(t, defaultTestConfig())
	cookie, csrf, _ := loginViaHTTP(t, srv, "Анна", "top-secret-pass")

	invalidCSV := readFixtureBytes(t, "snapshot_invalid.csv")
	rec := postMultipartCSV(t, srv, cookie, csrf, "snapshot_invalid.csv", invalidCSV, map[string]string{
		"as_of": "2026-12-01",
	}, true)

	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("POST /import invalid CSV status = %d, want 422; body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, `id="import-result"`) || !strings.Contains(body, `data-testid="validation-errors"`) {
		t.Fatalf("422 response missing validation errors fragment: %s", body)
	}

	// Zero PII leaks in HTTP body and server logs (docs/fixtures/expected.json).
	for _, pii := range []string{"secret-pii@example.test", "other-pii@example.test"} {
		if strings.Contains(body, pii) {
			t.Errorf("422 response body leaked PII %q", pii)
		}
		if strings.Contains(logBuf.String(), pii) {
			t.Errorf("server logs leaked PII %q", pii)
		}
	}

	var rejectedRuns, accounts int
	if err := srv.db.QueryRow(`SELECT COUNT(1) FROM score_runs WHERE status = 'rejected'`).Scan(&rejectedRuns); err != nil {
		t.Fatalf("count rejected runs: %v", err)
	}
	if err := srv.db.QueryRow(`SELECT COUNT(1) FROM accounts`).Scan(&accounts); err != nil {
		t.Fatalf("count accounts: %v", err)
	}
	if rejectedRuns != 1 || accounts != 0 {
		t.Fatalf("DB state after invalid CSV: rejectedRuns=%d accounts=%d, want 1 and 0", rejectedRuns, accounts)
	}
}

func TestImportDropGuardrail409ConfirmAndSessionIsolation(t *testing.T) {
	srv, _ := newTestServerWithLogs(t, defaultTestConfig())
	cookieA, csrfA, _ := loginViaHTTP(t, srv, "Оператор А", "top-secret-pass")
	cookieB, csrfB, _ := loginViaHTTP(t, srv, "Оператор Б", "top-secret-pass")

	baseCSV := readFixtureBytes(t, "snapshot_drop_base.csv")
	dropCSV := readFixtureBytes(t, "snapshot_drop_30pct.csv")

	// Base import: 10 active services.
	rec1 := postMultipartCSV(t, srv, cookieA, csrfA, "base.csv", baseCSV, map[string]string{"as_of": "2026-12-01"}, true)
	if rec1.Code != http.StatusOK {
		t.Fatalf("base import status = %d, want 200; body=%s", rec1.Code, rec1.Body.String())
	}

	// Drop 30% (3/10 missing) -> 409 Conflict with pending_token, 0 churned events written.
	rec2 := postMultipartCSV(t, srv, cookieA, csrfA, "drop.csv", dropCSV, map[string]string{"as_of": "2026-12-08"}, true)
	if rec2.Code != http.StatusConflict {
		t.Fatalf("drop import status = %d, want 409; body=%s", rec2.Code, rec2.Body.String())
	}
	dropHTML := rec2.Body.String()
	if !strings.Contains(dropHTML, `data-testid="drop-guardrail-banner"`) || !strings.Contains(dropHTML, "30.0%") {
		t.Fatalf("409 response missing drop guardrail details: %s", dropHTML)
	}
	m := pendingTokenRe.FindStringSubmatch(dropHTML)
	if len(m) != 2 || m[1] == "" {
		t.Fatalf("409 response missing pending_token input: %s", dropHTML)
	}
	pendingToken := m[1]

	var eventsBefore int
	if err := srv.db.QueryRow(`SELECT COUNT(1) FROM service_events`).Scan(&eventsBefore); err != nil {
		t.Fatalf("count service_events before confirm: %v", err)
	}
	if eventsBefore != 0 {
		t.Fatalf("service_events before confirm = %d, want 0", eventsBefore)
	}

	// Another session (Operator B) MUST NOT be able to confirm Operator A's pending_token.
	hijackRec := postForm(t, srv, cookieB, csrfB, "/import", url.Values{
		"confirm_drop":  {"true"},
		"pending_token": {pendingToken},
	}, true, "import-result")
	if hijackRec.Code != http.StatusForbidden {
		t.Fatalf("foreign session confirm status = %d, want 403; body=%s", hijackRec.Code, hijackRec.Body.String())
	}
	if err := srv.db.QueryRow(`SELECT COUNT(1) FROM service_events`).Scan(&eventsBefore); err != nil {
		t.Fatalf("count service_events after rejected foreign confirm: %v", err)
	}
	if eventsBefore != 0 {
		t.Fatalf("service_events after rejected foreign confirm = %d, want 0", eventsBefore)
	}

	// Original owner (Operator A) confirms -> 200 OK and 3 churned events recorded.
	confirmRec := postForm(t, srv, cookieA, csrfA, "/import", url.Values{
		"confirm_drop":  {"true"},
		"pending_token": {pendingToken},
	}, true, "import-result")
	if confirmRec.Code != http.StatusOK {
		t.Fatalf("owner confirm status = %d, want 200; body=%s", confirmRec.Code, confirmRec.Body.String())
	}
	var churnedAfter int
	if err := srv.db.QueryRow(`SELECT COUNT(1) FROM service_events WHERE event_type = 'churned'`).Scan(&churnedAfter); err != nil {
		t.Fatalf("count churned events after confirm: %v", err)
	}
	if churnedAfter != 3 {
		t.Fatalf("churned events after confirm = %d, want 3", churnedAfter)
	}

	// Reusing a one-time token returns 409 Conflict.
	reuseRec := postForm(t, srv, cookieA, csrfA, "/import", url.Values{
		"confirm_drop":  {"true"},
		"pending_token": {pendingToken},
	}, true, "import-result")
	if reuseRec.Code != http.StatusConflict {
		t.Fatalf("reused pending_token status = %d, want 409", reuseRec.Code)
	}

	// Verify POST /logout purges session's pending tokens from PendingStore.
	// Reload 10 active services and trigger another 409 for Operator A.
	rec3 := postMultipartCSV(t, srv, cookieA, csrfA, "base2.csv", baseCSV, map[string]string{"as_of": "2026-12-09"}, true)
	if rec3.Code != http.StatusOK {
		t.Fatalf("reload base status = %d, want 200", rec3.Code)
	}
	rec4 := postMultipartCSV(t, srv, cookieA, csrfA, "drop2.csv", dropCSV, map[string]string{"as_of": "2026-12-10"}, true)
	if rec4.Code != http.StatusConflict {
		t.Fatalf("second drop status = %d, want 409", rec4.Code)
	}
	m2 := pendingTokenRe.FindStringSubmatch(rec4.Body.String())
	if len(m2) != 2 {
		t.Fatalf("missing second pending_token")
	}
	tokenBeforeLogout := m2[1]

	logoutRec := postForm(t, srv, cookieA, csrfA, "/logout", nil, false, "")
	if logoutRec.Code != http.StatusSeeOther {
		t.Fatalf("logout status = %d, want 303", logoutRec.Code)
	}
	if _, err := srv.pendingStore.Consume(tokenBeforeLogout, cookieA.Value); !errors.Is(err, ingest.ErrPendingNotFound) {
		t.Fatalf("pending token survived logout: err = %v, want ErrPendingNotFound", err)
	}
}

func TestDemoAndProdRouteGuards(t *testing.T) {
	t.Run("demo mode forbids POST /import with valid CSV", func(t *testing.T) {
		cfg := defaultTestConfig()
		cfg.DemoMode = true
		srv, _ := newTestServerWithLogs(t, cfg)
		cookie, csrf, _ := loginViaHTTP(t, srv, "", "")

		snap1 := readFixtureBytes(t, "snapshot_1.csv")
		rec := postMultipartCSV(t, srv, cookie, csrf, "snapshot_1.csv", snap1, map[string]string{"as_of": "2026-12-01"}, true)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("POST /import in demo mode status = %d, want 403", rec.Code)
		}
		if !strings.Contains(rec.Body.String(), `id="import-result"`) {
			t.Errorf("expected #import-result fragment on 403 in demo mode: %s", rec.Body.String())
		}
	})

	t.Run("normal mode forbids /demo/load and /demo/reset but serves /demo/template.csv", func(t *testing.T) {
		srv, _ := newTestServerWithLogs(t, defaultTestConfig())
		cookie, csrf, _ := loginViaHTTP(t, srv, "Админ", "top-secret-pass")

		loadRec := postForm(t, srv, cookie, csrf, "/demo/load", url.Values{"step": {"1"}}, false, "")
		if loadRec.Code != http.StatusForbidden {
			t.Fatalf("POST /demo/load in normal mode status = %d, want 403", loadRec.Code)
		}
		advRec := postForm(t, srv, cookie, csrf, "/demo/advance", nil, false, "")
		if advRec.Code != http.StatusForbidden {
			t.Fatalf("POST /demo/advance in normal mode status = %d, want 403", advRec.Code)
		}
		resetRec := postForm(t, srv, cookie, csrf, "/demo/reset", nil, false, "")
		if resetRec.Code != http.StatusForbidden {
			t.Fatalf("POST /demo/reset in normal mode status = %d, want 403", resetRec.Code)
		}
		tplRec := getPage(t, srv, cookie, "/demo/template.csv", false, "")
		if tplRec.Code != http.StatusOK {
			t.Fatalf("GET /demo/template.csv in normal mode status = %d, want 200", tplRec.Code)
		}
	})
}

func TestControlCohortIsolation409AndUnauth401(t *testing.T) {
	srv, _ := newTestServerWithLogs(t, defaultTestConfig())
	cookie, csrf, _ := loginViaHTTP(t, srv, "Оператор", "top-secret-pass")

	snap1 := readFixtureBytes(t, "snapshot_1.csv")
	impRec := postMultipartCSV(t, srv, cookie, csrf, "snapshot_1.csv", snap1, map[string]string{"as_of": "2026-12-01"}, true)
	if impRec.Code != http.StatusOK {
		t.Fatalf("import snapshot_1 status = %d, want 200", impRec.Code)
	}

	acc105ID := lookupAccountID(t, srv.db, "acc_105")

	// Customer card for control cohort: read-only notice, no draft or action buttons, but /erase IS available.
	cardRec := getPage(t, srv, cookie, fmt.Sprintf("/customers/%d", acc105ID), false, "")
	if cardRec.Code != http.StatusOK {
		t.Fatalf("GET /customers/%d status = %d, want 200", acc105ID, cardRec.Code)
	}
	cardHTML := cardRec.Body.String()
	if !strings.Contains(cardHTML, `data-testid="control-readonly-notice"`) {
		t.Error("control customer card missing read-only notice")
	}
	if strings.Contains(cardHTML, `id="draft-text"`) || strings.Contains(cardHTML, `/actions`) {
		t.Error("control customer card must not render draft or action forms")
	}
	if !strings.Contains(cardHTML, fmt.Sprintf(`/customers/%d/erase`, acc105ID)) {
		t.Error("control customer card must still provide 152-FZ /erase section")
	}

	// POST /customers/{id}/actions for control cohort -> 409 Conflict and 0 rows in action_logs.
	actRec := postForm(t, srv, cookie, csrf, fmt.Sprintf("/customers/%d/actions", acc105ID), url.Values{
		"status": {"contacted"},
	}, true, "action-panel")
	if actRec.Code != http.StatusConflict {
		t.Fatalf("POST action on control customer status = %d, want 409; body=%s", actRec.Code, actRec.Body.String())
	}
	if !strings.Contains(actRec.Body.String(), `data-testid="action-error"`) {
		t.Errorf("409 response missing error fragment: %s", actRec.Body.String())
	}

	var logCount int
	if err := srv.db.QueryRow(`SELECT COUNT(1) FROM action_logs WHERE account_id = ?`, acc105ID).Scan(&logCount); err != nil {
		t.Fatalf("count action_logs for control customer: %v", err)
	}
	if logCount != 0 {
		t.Fatalf("action_logs count for control customer = %d, want 0", logCount)
	}

	// Unauthenticated POST to /actions and /erase -> 401 Unauthorized.
	for _, p := range []string{
		fmt.Sprintf("/customers/%d/actions", acc105ID),
		fmt.Sprintf("/customers/%d/erase", acc105ID),
	} {
		req := httptest.NewRequest(http.MethodPost, "http://example.local"+p, nil)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("unauthenticated POST %s status = %d, want 401", p, rec.Code)
		}
	}
}

func TestErase152FZFlowAndReportPreservation(t *testing.T) {
	srv, logBuf := newTestServerWithLogs(t, defaultTestConfig())
	cookie, csrf, _ := loginViaHTTP(t, srv, "Оператор", "top-secret-pass")

	// Import snapshot 1, record contacted with note on acc_101, then import snapshot 2.
	snap1 := readFixtureBytes(t, "snapshot_1.csv")
	snap2 := readFixtureBytes(t, "snapshot_2.csv")
	if rec := postMultipartCSV(t, srv, cookie, csrf, "s1.csv", snap1, map[string]string{"as_of": "2026-12-01"}, true); rec.Code != http.StatusOK {
		t.Fatalf("import s1 failed: %d", rec.Code)
	}
	acc101ID := lookupAccountID(t, srv.db, "acc_101")
	acc102ID := lookupAccountID(t, srv.db, "acc_102")

	const piiNote = "Контактный номер +7-999-111-22-33"
	if rec := postForm(t, srv, cookie, csrf, fmt.Sprintf("/customers/%d/actions", acc101ID), url.Values{
		"status": {"contacted"},
		"note":   {piiNote},
	}, true, "action-panel"); rec.Code != http.StatusOK {
		t.Fatalf("record action failed: %d", rec.Code)
	}
	if rec := postMultipartCSV(t, srv, cookie, csrf, "s2.csv", snap2, map[string]string{"as_of": "2026-12-08"}, true); rec.Code != http.StatusOK {
		t.Fatalf("import s2 failed: %d", rec.Code)
	}

	// Missing/wrong confirm -> 400 Bad Request, customer untouched.
	for _, badConfirm := range []string{"delete", "DELETE", "удалить", " УДАЛИТЬ "} {
		badErase := postForm(t, srv, cookie, csrf, fmt.Sprintf("/customers/%d/erase", acc101ID), url.Values{
			"confirm": {badConfirm},
		}, true, "erase-result")
		if badErase.Code != http.StatusBadRequest {
			t.Fatalf("POST /erase with confirm=%q status = %d, want 400", badConfirm, badErase.Code)
		}
		if !strings.Contains(badErase.Body.String(), "mt-md") {
			t.Errorf("POST /erase 400 HTMX response for confirm=%q missing mt-md class: %s", badConfirm, badErase.Body.String())
		}
	}

	// Valid confirm=УДАЛИТЬ via HTMX -> 200 with HX-Redirect: /queue?erased=1.
	eraseHTMX := postForm(t, srv, cookie, csrf, fmt.Sprintf("/customers/%d/erase", acc101ID), url.Values{
		"confirm": {"УДАЛИТЬ"},
	}, true, "erase-result")
	if eraseHTMX.Code != http.StatusOK || eraseHTMX.Header().Get("HX-Redirect") != "/queue?erased=1" {
		t.Fatalf("HTMX POST /erase: status=%d HX-Redirect=%q, want 200 /queue?erased=1", eraseHTMX.Code, eraseHTMX.Header().Get("HX-Redirect"))
	}

	// Valid confirm=УДАЛИТЬ via non-HTMX on control account acc_102 -> 303 /queue?erased=1.
	erasePlain := postForm(t, srv, cookie, csrf, fmt.Sprintf("/customers/%d/erase", acc102ID), url.Values{
		"confirm": {"УДАЛИТЬ"},
	}, false, "")
	if erasePlain.Code != http.StatusSeeOther || erasePlain.Header().Get("Location") != "/queue?erased=1" {
		t.Fatalf("plain POST /erase: status=%d Location=%q, want 303 /queue?erased=1", erasePlain.Code, erasePlain.Header().Get("Location"))
	}

	// Subsequent GET /customers/{id} -> 404 without PII.
	afterCard := getPage(t, srv, cookie, fmt.Sprintf("/customers/%d", acc101ID), false, "")
	if afterCard.Code != http.StatusNotFound {
		t.Fatalf("GET erased customer status = %d, want 404", afterCard.Code)
	}
	for _, pii := range []string{"ООО Альфа", "alpha@example.test", "acc_101", piiNote} {
		if strings.Contains(afterCard.Body.String(), pii) {
			t.Errorf("404 erased page leaked PII %q", pii)
		}
	}

	// Queue contains 0 PII of erased accounts and shows erased flash on ?erased=1.
	qAfter := getPage(t, srv, cookie, "/queue?erased=1", false, "")
	if qAfter.Code != http.StatusOK || !strings.Contains(qAfter.Body.String(), `data-testid="erased-flash"`) {
		t.Fatalf("GET /queue?erased=1 failed: status=%d", qAfter.Code)
	}
	for _, pii := range []string{"ООО Альфа", "alpha@example.test", "acc_101", "ИП Бета", "beta@example.test", "acc_102", piiNote} {
		if strings.Contains(qAfter.Body.String(), pii) {
			t.Errorf("GET /queue leaked erased PII %q", pii)
		}
	}

	// Verify DB row anonymization and cleared notes/assignments.
	var extID string
	var dispName, email, erasedAt sql.NullString
	if err := srv.db.QueryRow(`SELECT external_id, display_name, email, erased_at FROM accounts WHERE id = ?`, acc101ID).Scan(&extID, &dispName, &email, &erasedAt); err != nil {
		t.Fatalf("query erased account: %v", err)
	}
	if !strings.HasPrefix(extID, "erased:") || dispName.Valid || email.Valid || !erasedAt.Valid {
		t.Fatalf("account not properly anonymized: extID=%q disp=%v email=%v erased=%v", extID, dispName, email, erasedAt)
	}
	var nonNullNotes, activeWa int
	if err := srv.db.QueryRow(`SELECT COUNT(1) FROM action_logs WHERE account_id = ? AND note IS NOT NULL`, acc101ID).Scan(&nonNullNotes); err != nil {
		t.Fatalf("count non-null notes: %v", err)
	}
	if err := srv.db.QueryRow(`SELECT COUNT(1) FROM work_assignments WHERE account_id = ? AND is_active = 1`, acc101ID).Scan(&activeWa); err != nil {
		t.Fatalf("count active work_assignments: %v", err)
	}
	if nonNullNotes != 0 || activeWa != 0 {
		t.Fatalf("post-erase invariants broken: nonNullNotes=%d activeWa=%d", nonNullNotes, activeWa)
	}

	// Verify logs never leaked erased customer PII.
	logs := logBuf.String()
	for _, pii := range []string{"ООО Альфа", "alpha@example.test", "acc_101", "ИП Бета", piiNote} {
		if strings.Contains(logs, pii) {
			t.Errorf("server logs leaked PII %q", pii)
		}
	}

	// Verify /report STILL preserves anonymized aggregates for acc_101 (work renewed 5000) and acc_102 (control churned).
	repAfter := getPage(t, srv, cookie, "/report?window=30", false, "")
	if repAfter.Code != http.StatusOK {
		t.Fatalf("GET /report after erase status = %d, want 200", repAfter.Code)
	}
	repHTML := repAfter.Body.String()
	for _, want := range []string{"4 000,00 ₽", "5 000,00 ₽", "50.0%"} {
		if !strings.Contains(repHTML, want) {
			t.Errorf("GET /report lost anonymized aggregate %q after erase", want)
		}
	}
}

func TestReportWindowsMinLossVIPAndNoControlMode(t *testing.T) {
	cfg := defaultTestConfig()
	cfg.VIPLossRub = 3500 // acc_101 (3750.00 RUB) -> vip_work; acc_102 (1050.00) -> work; acc_105 (3380.00) -> control (or work)
	srv, _ := newTestServerWithLogs(t, cfg)
	cookie, csrf, _ := loginViaHTTP(t, srv, "Оператор", "top-secret-pass")

	snap1 := readFixtureBytes(t, "snapshot_1.csv")
	snap2 := readFixtureBytes(t, "snapshot_2.csv")
	if rec := postMultipartCSV(t, srv, cookie, csrf, "s1.csv", snap1, map[string]string{"as_of": "2026-12-01"}, true); rec.Code != http.StatusOK {
		t.Fatalf("import s1 status=%d", rec.Code)
	}
	if rec := postMultipartCSV(t, srv, cookie, csrf, "s2.csv", snap2, map[string]string{"as_of": "2026-12-08"}, true); rec.Code != http.StatusOK {
		t.Fatalf("import s2 status=%d", rec.Code)
	}

	// Queue displays VIP badge for acc_101.
	qRec := getPage(t, srv, cookie, "/queue", false, "")
	if qRec.Code != http.StatusOK || !strings.Contains(qRec.Body.String(), "VIP-клиенты") {
		t.Fatalf("queue missing VIP badge: status=%d", qRec.Code)
	}

	// Test window=30, 60, 90 and days=60 fallback + HTMX fragment #report-body.
	for _, tc := range []struct {
		query string
		want  string
	}{
		{"window=30", "(30 дн.)"},
		{"window=60", "(60 дн.)"},
		{"window=90", "(90 дн.)"},
		{"days=60", "(60 дн.)"},
	} {
		rec := getPage(t, srv, cookie, "/report?"+tc.query, true, "report-body")
		if rec.Code != http.StatusOK {
			t.Fatalf("HTMX GET /report?%s status = %d, want 200", tc.query, rec.Code)
		}
		html := rec.Body.String()
		if strings.Contains(html, "<!DOCTYPE html>") {
			t.Errorf("HTMX report-body for %s must not include full layout", tc.query)
		}
		if !strings.Contains(html, tc.want) {
			t.Errorf("GET /report?%s missing %q", tc.query, tc.want)
		}
	}

	filtRec := getPage(t, srv, cookie, "/report?window=30&min_loss=1000", true, "report-body")
	if filtRec.Code != http.StatusOK {
		t.Fatalf("filtered report status = %d, want 200", filtRec.Code)
	}
	filtHTML := filtRec.Body.String()
	if !strings.Contains(filtHTML, "Порог потерь: <strong>1000 ₽</strong>") {
		t.Errorf("filtered report min_loss=1000 unexpected body: %s", filtHTML)
	}

	// NoControlMode (ControlPercent == 0) triggers explicit 100/0 warning.
	noCtrlCfg := defaultTestConfig()
	noCtrlCfg.ControlPercent = 0
	noCtrlSrv, _ := newTestServerWithLogs(t, noCtrlCfg)
	ncCookie, ncCSRF, _ := loginViaHTTP(t, noCtrlSrv, "Оператор", "top-secret-pass")
	if rec := postMultipartCSV(t, noCtrlSrv, ncCookie, ncCSRF, "s1.csv", snap1, map[string]string{"as_of": "2026-12-01"}, true); rec.Code != http.StatusOK {
		t.Fatalf("100/0 import s1 status=%d", rec.Code)
	}
	ncRep := getPage(t, noCtrlSrv, ncCookie, "/report?window=30", false, "")
	ncHTML := ncRep.Body.String()
	if ncRep.Code != http.StatusOK || !strings.Contains(ncHTML, `data-testid="no-control-notice"`) || !strings.Contains(ncHTML, "Включён режим без контрольной группы") {
		t.Fatalf("expected calm no-control-notice on report in NoControlMode: status=%d", ncRep.Code)
	}
	if strings.Contains(ncHTML, `data-testid="low-sample-warning"`) || strings.Contains(ncHTML, `data-testid="row-control"`) {
		t.Fatalf("NoControlMode report must hide low-sample-warning and control row")
	}
}

func TestImportHTTP_StalePending409_OutOfOrder409_AndNoteTooLong400(t *testing.T) {
	srv, _ := newTestServerWithLogs(t, defaultTestConfig())
	cookieA, csrfA, _ := loginViaHTTP(t, srv, "Оператор А", "top-secret-pass")
	cookieB, csrfB, _ := loginViaHTTP(t, srv, "Оператор Б", "top-secret-pass")

	baseCSV := readFixtureBytes(t, "snapshot_drop_base.csv")
	dropCSV := readFixtureBytes(t, "snapshot_drop_30pct.csv")

	// 1. Import base at 2026-12-05.
	if rec := postMultipartCSV(t, srv, cookieA, csrfA, "base.csv", baseCSV, map[string]string{"as_of": "2026-12-05"}, true); rec.Code != http.StatusOK {
		t.Fatalf("base import status = %d, want 200", rec.Code)
	}

	// 2. Out-of-order upload (2026-12-01 < 2026-12-05) -> 409 Conflict with message in #import-result.
	oooRec := postMultipartCSV(t, srv, cookieA, csrfA, "older.csv", baseCSV, map[string]string{"as_of": "2026-12-01"}, true)
	if oooRec.Code != http.StatusConflict {
		t.Fatalf("out-of-order import status = %d, want 409; body=%s", oooRec.Code, oooRec.Body.String())
	}
	if !strings.Contains(oooRec.Body.String(), `id="import-result"`) || !strings.Contains(oooRec.Body.String(), `data-testid="import-error"`) {
		t.Errorf("out-of-order 409 missing #import-result error banner: %s", oooRec.Body.String())
	}

	// 3. Stale pending token: Operator A pauses 30% drop at 2026-12-08; Operator B completes another import at 2026-12-06;
	// Operator A confirms -> 409 Conflict asking to re-upload.
	dropRec := postMultipartCSV(t, srv, cookieA, csrfA, "drop.csv", dropCSV, map[string]string{"as_of": "2026-12-08"}, true)
	if dropRec.Code != http.StatusConflict {
		t.Fatalf("drop import status = %d, want 409", dropRec.Code)
	}
	m := pendingTokenRe.FindStringSubmatch(dropRec.Body.String())
	if len(m) != 2 {
		t.Fatalf("missing pending_token in 409 response")
	}
	staleToken := m[1]

	if rec := postMultipartCSV(t, srv, cookieB, csrfB, "base2.csv", baseCSV, map[string]string{"as_of": "2026-12-06"}, true); rec.Code != http.StatusOK {
		t.Fatalf("intervening import status = %d, want 200", rec.Code)
	}

	staleRec := postForm(t, srv, cookieA, csrfA, "/import", url.Values{
		"confirm_drop":  {"true"},
		"pending_token": {staleToken},
	}, true, "import-result")
	if staleRec.Code != http.StatusConflict {
		t.Fatalf("stale confirm status = %d, want 409; body=%s", staleRec.Code, staleRec.Body.String())
	}
	if !strings.Contains(staleRec.Body.String(), `data-testid="import-error"`) {
		t.Errorf("stale 409 missing error message: %s", staleRec.Body.String())
	}

	// 4. Note > 1000 runes on POST /customers/{id}/actions -> 400 Bad Request.
	snap1 := readFixtureBytes(t, "snapshot_1.csv")
	if rec := postMultipartCSV(t, srv, cookieA, csrfA, "s1.csv", snap1, map[string]string{"as_of": "2026-12-09"}, true); rec.Code != http.StatusOK {
		// Note: snap1 vs baseCSV has 10 missing active services (100% drop), so confirm it cleanly or test on fresh server!
		m3 := pendingTokenRe.FindStringSubmatch(rec.Body.String())
		if rec.Code != http.StatusConflict || len(m3) != 2 {
			t.Fatalf("import s1 unexpected: status=%d body=%s", rec.Code, rec.Body.String())
		}
		if cRec := postForm(t, srv, cookieA, csrfA, "/import", url.Values{
			"confirm_drop":  {"true"},
			"pending_token": {m3[1]},
		}, true, "import-result"); cRec.Code != http.StatusOK {
			t.Fatalf("confirm s1 failed: status=%d", cRec.Code)
		}
	}
	acc101ID := lookupAccountID(t, srv.db, "acc_101")
	noteRec := postForm(t, srv, cookieA, csrfA, fmt.Sprintf("/customers/%d/actions", acc101ID), url.Values{
		"status": {"contacted"},
		"note":   {strings.Repeat("Б", 1001)},
	}, true, "action-panel")
	if noteRec.Code != http.StatusBadRequest {
		t.Fatalf("overlong note status = %d, want 400; body=%s", noteRec.Code, noteRec.Body.String())
	}
}

func extractQueueRowOrder(body string) []string {
	re := regexp.MustCompile(`data-testid="queue-row-([^"]+)"`)
	matches := re.FindAllStringSubmatch(body, -1)
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		if len(m) == 2 {
			out = append(out, m[1])
		}
	}
	return out
}

func TestQueueSortingHTTPAndActionRedirect(t *testing.T) {
	// Source: docs/adr/003-rules-snapshot-diff-and-cohort-freeze.md & docs/routes-and-ui.md.
	cfg := defaultTestConfig()
	cfg.ControlPercent = 50
	srv, _ := newTestServerWithLogs(t, cfg)
	cookie, csrf, _ := loginViaHTTP(t, srv, "Оператор", "top-secret-pass")

	csvData := strings.Join([]string{
		"account_id,service_id,display_name,email,balance,plan_name,price,payment_term,status,created_at,expires_at,auto_prolong",
		// 50/50 split in mid bucket: acc_01 -> work (score=70, loss=280000), acc_02 -> control, acc_03 -> work (score=95, loss=190000), acc_04 -> control, acc_05 -> work (score=75, loss=225000).
		"acc_01,srv_01,Gamma,c1@example.test,0,VPS,4000,month,active,2025-01-01,2026-12-03,0",
		"acc_02,srv_02,alpha,c2@example.test,0,VPS,2000,month,active,2026-11-15,2026-12-03,0",
		"acc_03,srv_03,Delta,c3@example.test,0,VPS,2000,month,suspended,2025-01-01,2026-12-03,0",
		"acc_04,srv_04,Zulu,c4@example.test,0,VPS,4000,month,suspended,2026-11-15,2026-12-03,0",
		"acc_05,srv_05,beta,c5@example.test,0,VPS,3000,month,active,2026-11-15,2026-12-03,0",
		// Low-risk (<70): acc_07 (score=48), acc_08 (score=36).
		"acc_07,srv_07,charlie,c7@example.test,0,VPS,1000,month,active,2025-01-01,2026-12-06,1",
		"acc_08,srv_08,Bravo,c8@example.test,0,VPS,5000,month,active,2025-01-01,2026-12-10,1",
		// No-score: acc_10 ("Zebra"), acc_11 ("alpha_ns").
		"acc_10,srv_10,Zebra,c10@example.test,0,VPS,1000,month,deleted,2025-01-01,2026-12-03,0",
		"acc_11,srv_11,alpha_ns,c11@example.test,0,VPS,1000,month,deleted,2025-01-01,2026-12-03,0",
	}, "\n")

	impRec := postMultipartCSV(t, srv, cookie, csrf, "snap.csv", []byte(csvData), map[string]string{"as_of": "2026-12-01"}, true)
	if impRec.Code != http.StatusOK {
		t.Fatalf("POST /import status = %d, want 200; body=%s", impRec.Code, impRec.Body.String())
	}

	cases := []struct {
		name string
		path string
		want []string
	}{
		{"default work (loss_desc)", "/queue", []string{"acc_04", "acc_01", "acc_02"}},
		{"work risk_asc", "/queue?sort=risk_asc", []string{"acc_01", "acc_02", "acc_04"}},
		{"work risk_desc", "/queue?sort=risk_desc", []string{"acc_04", "acc_02", "acc_01"}},
		{"work loss_asc", "/queue?sort=loss_asc", []string{"acc_02", "acc_01", "acc_04"}},
		{"low_risk risk_asc", "/queue?tab=low_risk&sort=risk_asc", []string{"acc_08", "acc_07"}},
		{"no_score client_desc", "/queue?tab=no_score&sort=client_desc", []string{"acc_10", "acc_11"}},
		{"invalid sql injection ignored", "/queue?sort=bad;sql", []string{"acc_04", "acc_01", "acc_02"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := getPage(t, srv, cookie, tc.path, false, "")
			if rec.Code != http.StatusOK {
				t.Fatalf("GET %s status = %d, want 200", tc.path, rec.Code)
			}
			body := rec.Body.String()
			got := extractQueueRowOrder(body)
			if len(got) != len(tc.want) {
				t.Fatalf("GET %s rows = %v, want %v", tc.path, got, tc.want)
			}
			for i := range tc.want {
				if got[i] != tc.want[i] {
					t.Fatalf("GET %s rows = %v, want %v", tc.path, got, tc.want)
				}
			}
		})
	}

	t.Run("work rows have data-href and status_desc selects option", func(t *testing.T) {
		rec := getPage(t, srv, cookie, "/queue?tab=work&sort=status_desc", false, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /queue?tab=work&sort=status_desc status = %d, want 200", rec.Code)
		}
		body := rec.Body.String()
		if !strings.Contains(body, `<option value="status_desc" selected>`) {
			t.Fatalf("expected <option value=\"status_desc\" selected> in #queue-sort HTML")
		}
		acc01ID := lookupAccountID(t, srv.db, "acc_01")
		wantHref := fmt.Sprintf(`data-href="/customers/%d?min_loss=`, acc01ID)
		if !strings.Contains(body, wantHref) {
			t.Fatalf("expected row data-href containing %q in queue table", wantHref)
		}
	})

	t.Run("no_score hides risk and loss sort links", func(t *testing.T) {
		rec := getPage(t, srv, cookie, "/queue?tab=no_score", false, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /queue?tab=no_score status = %d, want 200", rec.Code)
		}
		body := rec.Body.String()
		for _, forbidden := range []string{"sort=risk_", "sort=loss_", `data-testid="sort-col-risk"`, `data-testid="sort-col-loss"`} {
			if strings.Contains(body, forbidden) {
				t.Fatalf("unexpected %q in tab=no_score HTML", forbidden)
			}
		}
		acc10ID := lookupAccountID(t, srv.db, "acc_10")
		wantHref := fmt.Sprintf(`data-href="/customers/%d?min_loss=`, acc10ID)
		if !strings.Contains(body, wantHref) {
			t.Fatalf("expected row data-href containing %q in no_score queue table", wantHref)
		}
	})

	// Non-HTMX POST /customers/{id}/actions preserves valid sort in redirect Location.
	acc01ID := lookupAccountID(t, srv.db, "acc_01")
	actRec := postForm(t, srv, cookie, csrf, fmt.Sprintf("/customers/%d/actions", acc01ID), url.Values{
		"status":        {"skipped"},
		"source":        {"queue"},
		"tab":           {"work"},
		"min_loss":      {"0"},
		"filter_status": {"all"},
		"sort":          {"risk_desc"},
	}, false, "")
	if actRec.Code != http.StatusSeeOther {
		t.Fatalf("POST /actions status = %d, want 303", actRec.Code)
	}
	loc := actRec.Header().Get("Location")
	parsedLoc, err := url.Parse(loc)
	if err != nil {
		t.Fatalf("parse redirect Location %q: %v", loc, err)
	}
	if parsedLoc.Path != "/queue" || parsedLoc.Query().Get("sort") != "risk_desc" || parsedLoc.Query().Get("tab") != "work" {
		t.Fatalf("redirect Location = %q, want /queue with sort=risk_desc and tab=work", loc)
	}

	// Invalid sort in form is stripped from redirect Location.
	actBadSort := postForm(t, srv, cookie, csrf, fmt.Sprintf("/customers/%d/actions", acc01ID), url.Values{
		"status": {"undone"},
		"source": {"queue"},
		"tab":    {"work"},
		"sort":   {"risk_desc; DROP TABLE accounts"},
	}, false, "")
	if actBadSort.Code != http.StatusSeeOther {
		t.Fatalf("POST /actions (bad sort) status = %d, want 303", actBadSort.Code)
	}
	if strings.Contains(actBadSort.Header().Get("Location"), "sort=") {
		t.Fatalf("invalid sort leaked into redirect Location: %q", actBadSort.Header().Get("Location"))
	}
}

func TestQueueViewModelSortHelpers(t *testing.T) {
	dWorkDefault := queuePageData{
		Tab:           cohort.TabWork,
		MinLossRub:    500,
		Status:        cohort.StatusFilterPending,
		Sort:          "",
		EffectiveSort: cohort.EffectiveQueueSort(cohort.TabWork, ""),
	}

	// ColumnAriaSort & ColumnSortDir on work default (loss_desc).
	if got := dWorkDefault.ColumnSortDir("loss"); got != "desc" {
		t.Errorf("ColumnSortDir(loss) = %q, want desc", got)
	}
	if got := dWorkDefault.ColumnAriaSort("loss"); got != "descending" {
		t.Errorf("ColumnAriaSort(loss) = %q, want descending", got)
	}
	if got := dWorkDefault.ColumnSortDir("risk"); got != "" {
		t.Errorf("ColumnSortDir(risk) = %q, want empty", got)
	}
	if got := dWorkDefault.ColumnAriaSort("risk"); got != "none" {
		t.Errorf("ColumnAriaSort(risk) = %q, want none", got)
	}

	// ColumnSortURL toggles active loss_desc -> loss_asc, starts risk -> risk_desc, client -> client_asc, status -> status_asc, resets page=1.
	assertURLQuery := func(rawURL string, want map[string]string, absent ...string) {
		t.Helper()
		u, err := url.Parse(rawURL)
		if err != nil {
			t.Fatalf("url.Parse(%q): %v", rawURL, err)
		}
		if u.Path != "/queue" {
			t.Fatalf("path = %q, want /queue", u.Path)
		}
		q := u.Query()
		for k, v := range want {
			if q.Get(k) != v {
				t.Errorf("%s: query[%q] = %q, want %q", rawURL, k, q.Get(k), v)
			}
		}
		for _, k := range absent {
			if q.Has(k) {
				t.Errorf("%s: expected query[%q] to be absent, got %q", rawURL, k, q.Get(k))
			}
		}
	}

	assertURLQuery(dWorkDefault.ColumnSortURL("loss"), map[string]string{
		"tab": "work", "min_loss": "500", "status": "pending", "sort": "loss_asc",
	}, "page")
	assertURLQuery(dWorkDefault.ColumnSortURL("risk"), map[string]string{
		"tab": "work", "min_loss": "500", "status": "pending", "sort": "risk_desc",
	}, "page")
	assertURLQuery(dWorkDefault.ColumnSortURL("client"), map[string]string{
		"tab": "work", "min_loss": "500", "status": "pending", "sort": "client_asc",
	}, "page")
	assertURLQuery(dWorkDefault.ColumnSortURL("status"), map[string]string{
		"tab": "work", "min_loss": "500", "status": "pending", "sort": "status_asc",
	}, "page")

	// QueueURL: omits page when <= 1, includes page when > 1, drops status on non-work tabs, drops invalid sort on target tab.
	assertURLQuery(dWorkDefault.QueueURL(cohort.TabWork, cohort.StatusFilterPending, cohort.SortStatusAsc, 1), map[string]string{
		"tab": "work", "min_loss": "500", "status": "pending", "sort": "status_asc",
	}, "page")
	assertURLQuery(dWorkDefault.QueueURL(cohort.TabWork, cohort.StatusFilterPending, cohort.SortRiskAsc, 3), map[string]string{
		"tab": "work", "min_loss": "500", "status": "pending", "sort": "risk_asc", "page": "3",
	})
	assertURLQuery(dWorkDefault.QueueURL(cohort.TabControl, cohort.StatusFilterPending, cohort.SortStatusAsc, 2), map[string]string{
		"tab": "control", "min_loss": "500", "page": "2",
	}, "status", "sort")
	assertURLQuery(dWorkDefault.QueueURL(cohort.TabNoScore, cohort.StatusFilterPending, cohort.SortRiskDesc, 1), map[string]string{
		"tab": "no_score", "min_loss": "500",
	}, "status", "sort", "page")
	assertURLQuery(dWorkDefault.QueueURL(cohort.TabNoScore, "", cohort.SortClientDesc, 2), map[string]string{
		"tab": "no_score", "min_loss": "500", "sort": "client_desc", "page": "2",
	}, "status")

	// Toggling asc -> desc for client and status.
	dClientAsc := queuePageData{Tab: cohort.TabNoScore, Sort: cohort.SortClientAsc, EffectiveSort: cohort.SortClientAsc}
	if dClientAsc.ColumnAriaSort("client") != "ascending" || dClientAsc.ColumnSortDir("client") != "asc" {
		t.Errorf("unexpected client_asc state: dir=%q aria=%q", dClientAsc.ColumnSortDir("client"), dClientAsc.ColumnAriaSort("client"))
	}
	assertURLQuery(dClientAsc.ColumnSortURL("client"), map[string]string{"tab": "no_score", "sort": "client_desc"})

	// SortOptions per tab.
	workOpts := buildQueueSortOptions(cohort.TabWork, cohort.SortLossDesc)
	if len(workOpts) != 8 || !workOpts[0].Selected || workOpts[0].Value != cohort.SortLossDesc {
		t.Errorf("unexpected work SortOptions: %+v", workOpts)
	}
	workStatusDescOpts := buildQueueSortOptions(cohort.TabWork, cohort.SortStatusDesc)
	foundStatusDesc := false
	for _, opt := range workStatusDescOpts {
		if opt.Value == cohort.SortStatusDesc {
			foundStatusDesc = opt.Selected
		} else if opt.Selected {
			t.Errorf("expected only status_desc selected, but %+v is also selected", opt)
		}
	}
	if !foundStatusDesc {
		t.Errorf("expected status_desc option selected in work SortOptions: %+v", workStatusDescOpts)
	}
	ctrlOpts := buildQueueSortOptions(cohort.TabControl, cohort.SortLossDesc)
	if len(ctrlOpts) != 6 {
		t.Errorf("control SortOptions len = %d, want 6", len(ctrlOpts))
	}
	lowOpts := buildQueueSortOptions(cohort.TabLowRisk, cohort.SortRiskDesc)
	if len(lowOpts) != 6 || lowOpts[0].Value != cohort.SortRiskDesc || !lowOpts[0].Selected {
		t.Errorf("unexpected low_risk SortOptions: %+v", lowOpts)
	}
	nsOpts := buildQueueSortOptions(cohort.TabNoScore, cohort.SortDefault)
	if len(nsOpts) != 3 || nsOpts[0].Value != cohort.SortDefault || !nsOpts[0].Selected {
		t.Errorf("unexpected no_score SortOptions: %+v", nsOpts)
	}
}
