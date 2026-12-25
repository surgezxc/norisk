package web

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"norisk/internal/config"
	"norisk/internal/report"
	"norisk/internal/storage"
)

func TestQueueModeSelection_StandardImportAndFreezeInvariant(t *testing.T) {
	cfg := defaultTestConfig()
	cfg.ControlPercent = 30
	srv, _ := newTestServerWithLogs(t, cfg)
	cookie, csrf, _ := loginViaHTTP(t, srv, "Оператор", "top-secret-pass")

	snap1 := readFixtureBytes(t, "snapshot_1.csv")
	snap2 := readFixtureBytes(t, "snapshot_2.csv")

	// 1. Before any import, /import exposes selectable queue_mode radio group defaulting to ab_70_30.
	impGet := getPage(t, srv, cookie, "/import", false, "")
	if impGet.Code != http.StatusOK {
		t.Fatalf("GET /import status = %d, want 200", impGet.Code)
	}
	if !strings.Contains(impGet.Body.String(), `data-testid="import-mode-ab"`) ||
		!strings.Contains(impGet.Body.String(), `data-testid="import-mode-all-work"`) {
		t.Fatalf("expected queue_mode radio selector on /import before first snapshot")
	}

	// 2. First import with queue_mode=all_work (100/0) -> all 3 high-risk accounts go to work, control=0.
	rec1 := postMultipartCSV(t, srv, cookie, csrf, "s1.csv", snap1, map[string]string{
		"as_of":      "2026-12-01",
		"queue_mode": "all_work",
	}, true)
	if rec1.Code != http.StatusOK {
		t.Fatalf("POST /import (all_work) status = %d, want 200; body=%s", rec1.Code, rec1.Body.String())
	}
	if !strings.Contains(rec1.Body.String(), "рабочая группа — 3") || strings.Contains(rec1.Body.String(), "контрольная группа") {
		t.Fatalf("unexpected all_work import summary: %s", rec1.Body.String())
	}
	if !strings.Contains(rec1.Body.String(), `id="import-mode-block"`) ||
		!strings.Contains(rec1.Body.String(), `hx-swap-oob="outerHTML"`) ||
		!strings.Contains(rec1.Body.String(), `data-testid="import-mode-locked"`) {
		t.Fatalf("expected OOB locked import-mode-block in first HTMX import response: %s", rec1.Body.String())
	}

	pct, err := storage.GetControlPercent(context.Background(), srv.db, -1)
	if err != nil || pct != 0 {
		t.Fatalf("persisted control_percent = %d (err=%v), want 0", pct, err)
	}

	var ctrlCount int
	if err := srv.db.QueryRow(`SELECT COUNT(1) FROM work_assignments WHERE cohort = 'control' AND is_active = 1`).Scan(&ctrlCount); err != nil {
		t.Fatalf("count control assignments: %v", err)
	}
	if ctrlCount != 0 {
		t.Fatalf("expected 0 control assignments in all_work mode, got %d", ctrlCount)
	}

	// 3. /queue hides control tab & control KPI card and uses kpi-grid-3.
	qRec := getPage(t, srv, cookie, "/queue", false, "")
	qHTML := qRec.Body.String()
	if !strings.Contains(qHTML, "все в работу (без контроля)") || !strings.Contains(qHTML, "kpi-grid-3") {
		t.Fatalf("expected no-control header and kpi-grid-3 on /queue")
	}
	if strings.Contains(qHTML, `data-testid="tab-control"`) {
		t.Fatalf("expected tab-control to be hidden when control is empty in all_work mode")
	}

	// 4. Subsequent GET /import shows locked active window mode and uploading snapshot_2 with queue_mode=ab_70_30 MUST NOT overwrite active assignments.
	impAfter := getPage(t, srv, cookie, "/import", false, "")
	if !strings.Contains(impAfter.Body.String(), `data-testid="import-mode-locked"`) {
		t.Fatalf("expected import-mode-locked when active assignments exist")
	}

	rec2 := postMultipartCSV(t, srv, cookie, csrf, "s2.csv", snap2, map[string]string{
		"as_of":      "2026-12-08",
		"queue_mode": "ab_70_30",
	}, true)
	if rec2.Code != http.StatusOK {
		t.Fatalf("POST /import snap2 status = %d, want 200; body=%s", rec2.Code, rec2.Body.String())
	}

	pctAfterSnap2, _ := storage.GetControlPercent(context.Background(), srv.db, -1)
	if pctAfterSnap2 != 0 {
		t.Fatalf("control_percent overwritten while active assignments exist: got %d, want 0", pctAfterSnap2)
	}
	var ctrlCountAfter int
	_ = srv.db.QueryRow(`SELECT COUNT(1) FROM work_assignments WHERE cohort = 'control' AND is_active = 1`).Scan(&ctrlCountAfter)
	if ctrlCountAfter != 0 {
		t.Fatalf("existing active assignments mutated on snap2: control=%d, want 0", ctrlCountAfter)
	}

	// 5. /report renders NoControlMode cleanly without control row or yellow A/B warning.
	repRec := getPage(t, srv, cookie, "/report?window=30", false, "")
	repHTML := repRec.Body.String()
	for _, want := range []string{
		"Отчёт по продлениям и удержанию",
		`data-testid="no-control-notice"`,
		"Доля продлений по исходам",
		`data-testid="row-work-itt"`,
	} {
		if !strings.Contains(repHTML, want) {
			t.Errorf("GET /report (all_work) missing %q", want)
		}
	}
	for _, forbid := range []string{`data-testid="row-control"`, `data-testid="low-sample-warning"`} {
		if strings.Contains(repHTML, forbid) {
			t.Errorf("GET /report (all_work) must not contain %q", forbid)
		}
	}
}

func TestQueueModeSelection_DemoStartLoadAndReset(t *testing.T) {
	db, err := storage.OpenInMemory(context.Background())
	if err != nil {
		t.Fatalf("OpenInMemory: %v", err)
	}
	defer func() { _ = db.Close() }()

	cfg := config.Config{
		Addr:           ":8080",
		DBPath:         ":memory:",
		DemoMode:       true,
		PublicLanding:  true,
		DemoAutoSeed:   true,
		ControlPercent: 30,
		WindowDays:     30,
	}
	srv, err := NewServer(cfg, db, nil)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	srv.loginFailDelay = 0
	defer srv.Close()

	// AutoSeed initialized 70/30 Day 1 (51 work, 23 control assignments, 1 completed run).
	var ctrlInitial, runsInitial int
	withDemoTemplateDB(t, srv, sandboxTplAB7030, func(tplDB *sql.DB) {
		_ = tplDB.QueryRow(`SELECT COUNT(1) FROM work_assignments WHERE cohort = 'control' AND is_active = 1`).Scan(&ctrlInitial)
		_ = tplDB.QueryRow(`SELECT COUNT(1) FROM score_runs WHERE status = 'completed'`).Scan(&runsInitial)
	})
	if ctrlInitial != 23 || runsInitial != 1 {
		t.Fatalf("expected 23 initial control assignments and 1 run (Day 1), got ctrl=%d runs=%d", ctrlInitial, runsInitial)
	}

	// 1. GET /landing -> obtain pre-auth session + CSRF, then POST /demo/start with queue_mode=all_work.
	landReq := getPage(t, srv, nil, "/landing", false, "")
	if landReq.Code != http.StatusOK {
		t.Fatalf("GET /landing = %d", landReq.Code)
	}
	preCookie := extractCookie(t, landReq.Result(), SessionCookieName)
	preCSRF := extractCSRFFromHTML(t, landReq.Body.String())

	startRec := postForm(t, srv, preCookie, preCSRF, "/demo/start", url.Values{"queue_mode": {"all_work"}}, false, "")
	if startRec.Code != http.StatusSeeOther || startRec.Header().Get("Location") != "/queue" {
		t.Fatalf("POST /demo/start (all_work) = %d loc=%q, want 303 /queue", startRec.Code, startRec.Header().Get("Location"))
	}
	authCookie := extractCookie(t, startRec.Result(), SessionCookieName)
	authSess, ok := srv.sessions.Get(authCookie.Value)
	if !ok || !authSess.Authenticated {
		t.Fatal("expected authenticated session")
	}

	var workAll, ctrlAll, runsAll int
	withSessionSandboxDB(t, srv, authCookie, func(sbDB *sql.DB) {
		_ = sbDB.QueryRow(`SELECT COUNT(1) FROM work_assignments WHERE cohort IN ('work', 'vip_work') AND is_active = 1`).Scan(&workAll)
		_ = sbDB.QueryRow(`SELECT COUNT(1) FROM work_assignments WHERE cohort = 'control' AND is_active = 1`).Scan(&ctrlAll)
		_ = sbDB.QueryRow(`SELECT COUNT(1) FROM score_runs WHERE status = 'completed'`).Scan(&runsAll)
	})
	if workAll != 74 || ctrlAll != 0 || runsAll != 1 {
		t.Fatalf("after /demo/start all_work: work=%d control=%d runs=%d, want 74/0/1", workAll, ctrlAll, runsAll)
	}

	// 2. /report shows Day 1 advance button, then POST /demo/advance computes 100/0 report with breakdown.
	repDay1 := getPage(t, srv, authCookie, "/report?window=30", false, "")
	if !strings.Contains(repDay1.Body.String(), `data-testid="demo-advance-btn"`) {
		t.Fatalf("100/0 Day 1 /report missing demo-advance-btn")
	}
	advAll := postForm(t, srv, authCookie, authSess.CSRFToken, "/demo/advance", nil, false, "")
	if advAll.Code != http.StatusSeeOther || advAll.Header().Get("Location") != "/report" {
		t.Fatalf("POST /demo/advance (all_work) = %d loc=%q, want 303 /report", advAll.Code, advAll.Header().Get("Location"))
	}

	repAll := getPage(t, srv, authCookie, "/report?window=30", false, "")
	repAllHTML := repAll.Body.String()
	for _, want := range []string{`data-testid="no-control-notice"`, "63.8%", "392 610,00 ₽"} {
		if !strings.Contains(repAllHTML, want) {
			t.Fatalf("unexpected 100/0 demo report: missing %q", want)
		}
	}
	if strings.Contains(repAllHTML, `data-testid="row-control"`) {
		t.Fatalf("100/0 demo report must not contain row-control")
	}
	var rep100 report.Report
	withSessionSandboxDB(t, srv, authCookie, func(sbDB *sql.DB) {
		rep100, err = srv.reportForDB(sbDB).BuildReport(context.Background(), report.Filter{WindowDays: 30, NoControlMode: true})
	})
	if err != nil {
		t.Fatalf("BuildReport 100/0: %v", err)
	}
	if rep100.WorkBreakdown.Contacted.CustomersResolved == 0 ||
		rep100.WorkBreakdown.Skipped.CustomersResolved == 0 ||
		rep100.WorkBreakdown.NoAction.CustomersResolved == 0 {
		t.Fatalf("100/0 breakdown missing populated buckets: %+v", rep100.WorkBreakdown)
	}
	if rep100.WorkBreakdown.Contacted.RenewedOfResolvedRate <= rep100.WorkBreakdown.NoAction.RenewedOfResolvedRate {
		t.Fatalf("100/0 contacted rate (%.3f) should exceed no_action (%.3f)",
			rep100.WorkBreakdown.Contacted.RenewedOfResolvedRate, rep100.WorkBreakdown.NoAction.RenewedOfResolvedRate)
	}

	// 3. Switch back to ab_70_30 via POST /demo/load step=all -> cleanly re-seeds both snapshots (with seeded actions) in 70/30.
	loadAllAB := postForm(t, srv, authCookie, authSess.CSRFToken, "/demo/load", url.Values{
		"step":       {"all"},
		"queue_mode": {"ab_70_30"},
	}, true, "import-result")
	if loadAllAB.Code != http.StatusOK {
		t.Fatalf("POST /demo/load step=all (ab_70_30) = %d; body=%s", loadAllAB.Code, loadAllAB.Body.String())
	}
	var workAB, ctrlAB, runsAB int
	withSessionSandboxDB(t, srv, authCookie, func(sbDB *sql.DB) {
		_ = sbDB.QueryRow(`SELECT COUNT(1) FROM work_assignments WHERE cohort IN ('work', 'vip_work') AND is_active = 1`).Scan(&workAB)
		_ = sbDB.QueryRow(`SELECT COUNT(1) FROM work_assignments WHERE cohort = 'control' AND is_active = 1`).Scan(&ctrlAB)
		_ = sbDB.QueryRow(`SELECT COUNT(1) FROM score_runs WHERE status = 'completed'`).Scan(&runsAB)
	})
	if workAB != 51 || ctrlAB != 23 || runsAB != 2 {
		t.Fatalf("after switching back to ab_70_30: work=%d control=%d runs=%d, want 51/23/2", workAB, ctrlAB, runsAB)
	}
	repAB := getPage(t, srv, authCookie, "/report?window=30", false, "")
	for _, want := range []string{"row-work-itt", "row-control", "252 930,00 ₽", "139 680,00 ₽"} {
		if !strings.Contains(repAB.Body.String(), want) {
			t.Fatalf("70/30 demo report missing %q", want)
		}
	}

	// 4. POST /demo/reset with queue_mode=all_work resets and auto-seeds clean Day 1 in 100/0 mode.
	resetRec := postForm(t, srv, authCookie, authSess.CSRFToken, "/demo/reset", url.Values{"queue_mode": {"all_work"}}, true, "import-result")
	if resetRec.Code != http.StatusOK {
		t.Fatalf("POST /demo/reset (all_work) = %d", resetRec.Code)
	}
	if !strings.Contains(resetRec.Body.String(), "Песочница сброшена к исходным данным (День 1)") {
		t.Fatalf("unexpected reset message: %s", resetRec.Body.String())
	}
	var workReset, ctrlReset, runsReset, actionsReset int
	withSessionSandboxDB(t, srv, authCookie, func(sbDB *sql.DB) {
		_ = sbDB.QueryRow(`SELECT COUNT(1) FROM work_assignments WHERE cohort IN ('work', 'vip_work') AND is_active = 1`).Scan(&workReset)
		_ = sbDB.QueryRow(`SELECT COUNT(1) FROM work_assignments WHERE cohort = 'control' AND is_active = 1`).Scan(&ctrlReset)
		_ = sbDB.QueryRow(`SELECT COUNT(1) FROM score_runs WHERE status = 'completed'`).Scan(&runsReset)
		_ = sbDB.QueryRow(`SELECT COUNT(1) FROM action_logs`).Scan(&actionsReset)
	})
	if workReset != 74 || ctrlReset != 0 || runsReset != 1 || actionsReset != 0 {
		t.Fatalf("after /demo/reset all_work: work=%d control=%d runs=%d actions=%d, want 74/0/1/0", workReset, ctrlReset, runsReset, actionsReset)
	}
}

func TestCustomControlPercentPreservedOnImportForm(t *testing.T) {
	cfg := defaultTestConfig()
	cfg.ControlPercent = 20
	srv, _ := newTestServerWithLogs(t, cfg)
	cookie, csrf, _ := loginViaHTTP(t, srv, "Оператор", "top-secret-pass")

	impGet := getPage(t, srv, cookie, "/import", false, "")
	if impGet.Code != http.StatusOK {
		t.Fatalf("GET /import status = %d, want 200", impGet.Code)
	}
	impHTML := impGet.Body.String()
	if !strings.Contains(impHTML, "С контрольной группой (80/20)") {
		t.Fatalf("GET /import missing custom 80/20 label for ControlPercent=20")
	}
	if strings.Contains(impHTML, "70/30") {
		t.Fatalf("GET /import must not hardcode 70/30 when ControlPercent=20")
	}

	snap1 := readFixtureBytes(t, "snapshot_1.csv")
	rec := postMultipartCSV(t, srv, cookie, csrf, "s1.csv", snap1, map[string]string{
		"as_of":      "2026-12-01",
		"queue_mode": "ab_70_30",
	}, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /import status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}

	pct, err := storage.GetControlPercent(context.Background(), srv.db, -1)
	if err != nil || pct != 20 {
		t.Fatalf("persisted control_percent = %d (err=%v), want 20", pct, err)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `id="import-mode-block"`) ||
		!strings.Contains(body, `hx-swap-oob="outerHTML"`) ||
		!strings.Contains(body, `data-testid="import-mode-locked"`) ||
		!strings.Contains(body, "80/20") {
		t.Fatalf("expected OOB locked 80/20 import-mode-block in HTMX response: %s", body)
	}
}

func TestQueueModeInvalidValuesRejected(t *testing.T) {
	t.Run("normal mode POST /import with queue_mode=invalid -> 422", func(t *testing.T) {
		srv, _ := newTestServerWithLogs(t, defaultTestConfig())
		cookie, csrf, _ := loginViaHTTP(t, srv, "Оператор", "top-secret-pass")

		snap1 := readFixtureBytes(t, "snapshot_1.csv")
		rec := postMultipartCSV(t, srv, cookie, csrf, "s1.csv", snap1, map[string]string{
			"as_of":      "2026-12-01",
			"queue_mode": "invalid",
		}, true)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("POST /import queue_mode=invalid = %d, want 422; body=%s", rec.Code, rec.Body.String())
		}
	})

	t.Run("demo mode invalid queue_mode rejected with 400 on /demo/start, /demo/load, /demo/reset", func(t *testing.T) {
		cfg := defaultTestConfig()
		cfg.DemoMode = true
		cfg.PublicLanding = true
		srv, _ := newTestServerWithLogs(t, cfg)

		landReq := getPage(t, srv, nil, "/landing", false, "")
		if landReq.Code != http.StatusOK {
			t.Fatalf("GET /landing = %d", landReq.Code)
		}
		preCookie := extractCookie(t, landReq.Result(), SessionCookieName)
		preCSRF := extractCSRFFromHTML(t, landReq.Body.String())

		badStart := postForm(t, srv, preCookie, preCSRF, "/demo/start", url.Values{"queue_mode": {"invalid"}}, false, "")
		if badStart.Code != http.StatusBadRequest {
			t.Fatalf("POST /demo/start queue_mode=invalid = %d, want 400", badStart.Code)
		}

		cookie, csrf, _ := loginViaHTTP(t, srv, "", "")
		badLoad := postForm(t, srv, cookie, csrf, "/demo/load", url.Values{
			"step":       {"1"},
			"queue_mode": {"invalid"},
		}, true, "import-result")
		if badLoad.Code != http.StatusBadRequest {
			t.Fatalf("POST /demo/load queue_mode=invalid = %d, want 400", badLoad.Code)
		}

		badReset := postForm(t, srv, cookie, csrf, "/demo/reset", url.Values{"queue_mode": {"invalid"}}, true, "import-result")
		if badReset.Code != http.StatusBadRequest {
			t.Fatalf("POST /demo/reset queue_mode=invalid = %d, want 400", badReset.Code)
		}
	})
}

func TestDemoLoadConcurrentMalformedFormAndConfirmDropOOB(t *testing.T) {
	t.Run("concurrent POST /demo/load step=1 and step=2 under race detector", func(t *testing.T) {
		cfg := defaultTestConfig()
		cfg.DemoMode = true
		srv, _ := newTestServerWithLogs(t, cfg)
		cookie, csrf, _ := loginViaHTTP(t, srv, "", "")

		var wg sync.WaitGroup
		codes := make([]int, 2)
		for i, step := range []string{"1", "2"} {
			wg.Add(1)
			go func(idx int, st string) {
				defer wg.Done()
				rec := postForm(t, srv, cookie, csrf, "/demo/load", url.Values{
					"step":       {st},
					"queue_mode": {"ab_70_30"},
				}, true, "import-result")
				codes[idx] = rec.Code
			}(i, step)
		}
		wg.Wait()
		for i, code := range codes {
			if code != http.StatusOK && code != http.StatusConflict {
				t.Fatalf("concurrent demo load[%d] unexpected status = %d", i, code)
			}
		}
	})

	t.Run("POST /demo/load and /demo/reset reject malformed form body with 400 and fail 500 on query error", func(t *testing.T) {
		cfg := defaultTestConfig()
		cfg.DemoMode = true
		srv, _ := newTestServerWithLogs(t, cfg)
		cookie, csrf, _ := loginViaHTTP(t, srv, "", "")

		for _, path := range []string{"/demo/load", "/demo/reset"} {
			req := httptest.NewRequest(http.MethodPost, "http://example.local"+path, strings.NewReader("step=%ZZ"))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.Header.Set("X-CSRF-Token", csrf)
			req.Header.Set("Origin", "http://example.local")
			req.AddCookie(cookie)
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("POST %s malformed form = %d, want 400", path, rec.Code)
			}
		}

		// Simulate DB query error on SELECT COUNT(1) FROM score_runs -> 500 (not silent continue).
		withSessionSandboxDB(t, srv, cookie, func(sbDB *sql.DB) {
			if _, err := sbDB.Exec(`DROP TABLE score_runs`); err != nil {
				t.Fatalf("drop score_runs: %v", err)
			}
		})
		errRec := postForm(t, srv, cookie, csrf, "/demo/load", url.Values{"step": {"1"}}, true, "import-result")
		if errRec.Code != http.StatusInternalServerError {
			t.Fatalf("POST /demo/load with broken score_runs = %d, want 500", errRec.Code)
		}
	})

	t.Run("POST /import confirm_drop HTMX response includes OOB import-mode-block", func(t *testing.T) {
		srv, _ := newTestServerWithLogs(t, defaultTestConfig())
		cookie, csrf, _ := loginViaHTTP(t, srv, "Оператор", "top-secret-pass")

		baseCSV := readFixtureBytes(t, "snapshot_drop_base.csv")
		dropCSV := readFixtureBytes(t, "snapshot_drop_30pct.csv")

		if rec := postMultipartCSV(t, srv, cookie, csrf, "base.csv", baseCSV, map[string]string{"as_of": "2026-12-01"}, true); rec.Code != http.StatusOK {
			t.Fatalf("base import = %d", rec.Code)
		}
		dropRec := postMultipartCSV(t, srv, cookie, csrf, "drop.csv", dropCSV, map[string]string{"as_of": "2026-12-08"}, true)
		if dropRec.Code != http.StatusConflict {
			t.Fatalf("drop import = %d, want 409", dropRec.Code)
		}
		m := pendingTokenRe.FindStringSubmatch(dropRec.Body.String())
		if len(m) != 2 {
			t.Fatalf("missing pending_token")
		}
		confirmRec := postForm(t, srv, cookie, csrf, "/import", url.Values{
			"confirm_drop":  {"true"},
			"pending_token": {m[1]},
		}, true, "import-result")
		if confirmRec.Code != http.StatusOK {
			t.Fatalf("confirm_drop = %d, want 200", confirmRec.Code)
		}
		body := confirmRec.Body.String()
		if !strings.Contains(body, `id="import-mode-block"`) || !strings.Contains(body, `hx-swap-oob="outerHTML"`) {
			t.Fatalf("confirm_drop HTMX response missing OOB import-mode-block: %s", body)
		}
	})
}
