package web

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"norisk/internal/cohort"
	"norisk/internal/storage"
	webassets "norisk/web"
)

func TestImportHTMXSidebarOOBSync(t *testing.T) {
	t.Run("non-demo HTMX import 200, 422, 409 emit OOB sidebar_status and sidebar_queue_badge", func(t *testing.T) {
		cfg := defaultTestConfig()
		cfg.ControlPercent = 30
		srv := newTestServer(t, cfg)
		cookie, csrf, _ := loginViaHTTP(t, srv, "Оператор", cfg.AdminPassword)

		// 1. Successful CSV import -> OOB sidebar reflects 5 accounts, 0/2 handled, badge 2.
		snap1 := readFixtureBytes(t, "snapshot_1.csv")
		recOK := postMultipartCSV(t, srv, cookie, csrf, "s1.csv", snap1, map[string]string{
			"as_of": "2026-12-01",
		}, true)
		if recOK.Code != http.StatusOK {
			t.Fatalf("POST /import snap1 = %d, want 200; body=%s", recOK.Code, recOK.Body.String())
		}
		bodyOK := recOK.Body.String()
		if strings.Contains(bodyOK, "<!DOCTYPE html>") {
			t.Fatal("HTMX import response must not contain full HTML layout")
		}
		for _, want := range []string{
			`id="import-result"`,
			`data-testid="import-success"`,
			`id="sidebar-status"`,
			`hx-swap-oob="outerHTML"`,
			`01.12.2026`,
			`0 / 2`,
			`id="sidebar-queue-badge"`,
			`class="ant-menu-badge tabular"`,
		} {
			if !strings.Contains(bodyOK, want) {
				t.Errorf("HTMX 200 import missing %q\nbody=%s", want, bodyOK)
			}
		}

		// 2. Invalid CSV (422) -> keeps #import-result swap + OOB sidebar with current DB state.
		rec422 := postMultipartCSV(t, srv, cookie, csrf, "bad.csv", []byte("wrong,headers\n1,2\n"), map[string]string{
			"as_of": "2026-12-05",
		}, true)
		if rec422.Code != http.StatusUnprocessableEntity {
			t.Fatalf("POST /import invalid csv = %d, want 422", rec422.Code)
		}
		body422 := rec422.Body.String()
		for _, want := range []string{
			`id="import-result"`,
			`data-testid="validation-errors"`,
			`id="sidebar-status"`,
			`id="sidebar-queue-badge"`,
			`0 / 2`,
		} {
			if !strings.Contains(body422, want) {
				t.Errorf("HTMX 422 import missing %q\nbody=%s", want, body422)
			}
		}

		// 3. Out-of-order CSV (409) -> keeps #import-result swap + OOB sidebar.
		rec409 := postMultipartCSV(t, srv, cookie, csrf, "ooo.csv", snap1, map[string]string{
			"as_of": "2026-11-30",
		}, true)
		if rec409.Code != http.StatusConflict {
			t.Fatalf("POST /import out-of-order = %d, want 409", rec409.Code)
		}
		body409 := rec409.Body.String()
		for _, want := range []string{
			`id="import-result"`,
			`data-testid="import-error"`,
			`id="sidebar-status"`,
			`id="sidebar-queue-badge"`,
			`0 / 2`,
		} {
			if !strings.Contains(body409, want) {
				t.Errorf("HTMX 409 import missing %q\nbody=%s", want, body409)
			}
		}
	})

	t.Run("demo HTMX load and reset emit updated OOB sidebar", func(t *testing.T) {
		cfg := defaultTestConfig()
		cfg.DemoMode = true
		cfg.AdminPassword = ""
		cfg.DemoAutoSeed = false
		cfg.ControlPercent = 30
		srv := newTestServer(t, cfg)
		cookie, csrf, _ := loginViaHTTP(t, srv, "Демо", "")

		loadRec := postForm(t, srv, cookie, csrf, "/demo/load", url.Values{"step": {"1"}}, true, "import-result")
		if loadRec.Code != http.StatusOK {
			t.Fatalf("HTMX POST /demo/load step=1 = %d, want 200; body=%s", loadRec.Code, loadRec.Body.String())
		}
		loadBody := loadRec.Body.String()
		for _, want := range []string{
			`id="import-result"`,
			`id="sidebar-status"`,
			`id="sidebar-queue-badge"`,
			`Текущий срез`,
			`class="ant-menu-badge tabular"`,
		} {
			if !strings.Contains(loadBody, want) {
				t.Errorf("HTMX /demo/load missing %q", want)
			}
		}

		resetRec := postForm(t, srv, cookie, csrf, "/demo/reset", nil, true, "import-result")
		if resetRec.Code != http.StatusOK {
			t.Fatalf("HTMX POST /demo/reset = %d, want 200; body=%s", resetRec.Code, resetRec.Body.String())
		}
		resetBody := resetRec.Body.String()
		for _, want := range []string{
			`id="import-result"`,
			`id="sidebar-status"`,
			`Снимок не загружен`,
			`<span id="sidebar-queue-badge" class="sidebar-badge-slot" hx-swap-oob="outerHTML"></span>`,
		} {
			if !strings.Contains(resetBody, want) {
				t.Errorf("HTMX /demo/reset missing %q\nbody=%s", want, resetBody)
			}
		}
	})
}

func TestCustomerActionHTMXSidebarOOBSync(t *testing.T) {
	cfg := defaultTestConfig()
	cfg.ControlPercent = 30
	srv := newTestServer(t, cfg)
	cookie, csrf, _ := loginViaHTTP(t, srv, "Оператор", cfg.AdminPassword)

	snap1 := readFixtureBytes(t, "snapshot_1.csv")
	if rec := postMultipartCSV(t, srv, cookie, csrf, "s1.csv", snap1, map[string]string{
		"as_of": "2026-12-01",
	}, true); rec.Code != http.StatusOK {
		t.Fatalf("POST /import snap1 = %d", rec.Code)
	}

	accWorkID := lookupAccountID(t, srv.db, "acc_101")
	accCtrlID := lookupAccountID(t, srv.db, "acc_105")

	// 1. Mark contacted -> #action-panel + OOB sidebar shows 1 / 2 and badge 1.
	actRec := postForm(t, srv, cookie, csrf, fmt.Sprintf("/customers/%d/actions", accWorkID), url.Values{
		"status": {"contacted"},
		"note":   {"Отправили счёт"},
	}, true, "action-panel")
	if actRec.Code != http.StatusOK {
		t.Fatalf("HTMX POST /actions contacted = %d; body=%s", actRec.Code, actRec.Body.String())
	}
	actHTML := actRec.Body.String()
	if strings.Contains(actHTML, "<!DOCTYPE html>") {
		t.Fatal("HTMX customer action response must not contain full HTML layout")
	}
	for _, want := range []string{
		`id="action-panel"`,
		`Связались`,
		`id="sidebar-status"`,
		`1 / 2`,
		`id="sidebar-queue-badge"`,
		`<span class="ant-menu-badge tabular" aria-hidden="true">1</span>`,
	} {
		if !strings.Contains(actHTML, want) {
			t.Errorf("HTMX contacted action missing %q\nbody=%s", want, actHTML)
		}
	}

	// 2. Undo action -> OOB sidebar returns to 0 / 2 and badge 2.
	undoRec := postForm(t, srv, cookie, csrf, fmt.Sprintf("/customers/%d/actions", accWorkID), url.Values{
		"status": {"undone"},
	}, true, "action-panel")
	if undoRec.Code != http.StatusOK {
		t.Fatalf("HTMX POST /actions undone = %d", undoRec.Code)
	}
	undoHTML := undoRec.Body.String()
	for _, want := range []string{
		`id="action-panel"`,
		`0 / 2`,
		`<span class="ant-menu-badge tabular" aria-hidden="true">2</span>`,
	} {
		if !strings.Contains(undoHTML, want) {
			t.Errorf("HTMX undone action missing %q\nbody=%s", want, undoHTML)
		}
	}

	// 3. Validation error (400) keeps #action-panel error AND OOB sidebar with 0 / 2.
	err400Rec := postForm(t, srv, cookie, csrf, fmt.Sprintf("/customers/%d/actions", accWorkID), url.Values{
		"status": {"contacted"},
		"note":   {strings.Repeat("А", 1001)},
	}, true, "action-panel")
	if err400Rec.Code != http.StatusBadRequest {
		t.Fatalf("HTMX POST /actions 400 = %d, want 400", err400Rec.Code)
	}
	for _, want := range []string{
		`id="action-panel"`,
		`data-testid="action-error"`,
		`id="sidebar-status"`,
		`id="sidebar-queue-badge"`,
		`0 / 2`,
	} {
		if !strings.Contains(err400Rec.Body.String(), want) {
			t.Errorf("HTMX 400 action missing %q", want)
		}
	}

	// 4. Control cohort rejection (409) keeps #action-panel error AND OOB sidebar.
	err409Rec := postForm(t, srv, cookie, csrf, fmt.Sprintf("/customers/%d/actions", accCtrlID), url.Values{
		"status": {"contacted"},
	}, true, "action-panel")
	if err409Rec.Code != http.StatusConflict {
		t.Fatalf("HTMX POST /actions on control = %d, want 409", err409Rec.Code)
	}
	for _, want := range []string{
		`id="action-panel"`,
		`data-testid="action-error"`,
		`id="sidebar-status"`,
		`id="sidebar-queue-badge"`,
	} {
		if !strings.Contains(err409Rec.Body.String(), want) {
			t.Errorf("HTMX 409 action missing %q", want)
		}
	}
}

func TestQueueHasActiveFilters(t *testing.T) {
	t.Run("computeHasActiveFilters cases", func(t *testing.T) {
		cases := []struct {
			name    string
			tab     string
			minLoss int64
			status  string
			search  string
			signal  string
			want    bool
		}{
			{name: "default work", tab: cohort.TabWork, minLoss: 0, status: cohort.StatusFilterAll, search: "", signal: cohort.SignalAll, want: false},
			{name: "search query", tab: cohort.TabWork, minLoss: 0, status: cohort.StatusFilterAll, search: "альфа", signal: cohort.SignalAll, want: true},
			{name: "whitespace search", tab: cohort.TabWork, minLoss: 0, status: cohort.StatusFilterAll, search: "   ", signal: cohort.SignalAll, want: false},
			{name: "work status pending", tab: cohort.TabWork, minLoss: 0, status: cohort.StatusFilterPending, search: "", signal: cohort.SignalAll, want: true},
			{name: "control ignores status", tab: cohort.TabControl, minLoss: 0, status: cohort.StatusFilterPending, search: "", signal: cohort.SignalAll, want: false},
			{name: "signal vip", tab: cohort.TabWork, minLoss: 0, status: cohort.StatusFilterAll, search: "", signal: cohort.SignalVIP, want: true},
			{name: "signal on low_risk", tab: cohort.TabLowRisk, minLoss: 0, status: cohort.StatusFilterAll, search: "", signal: cohort.SignalExpiring3D, want: true},
			{name: "min_loss > 0 on work", tab: cohort.TabWork, minLoss: 500, status: cohort.StatusFilterAll, search: "", signal: cohort.SignalAll, want: true},
			{name: "min_loss > 0 on control", tab: cohort.TabControl, minLoss: 100, status: cohort.StatusFilterAll, search: "", signal: cohort.SignalAll, want: true},
			{name: "min_loss ignored on low_risk", tab: cohort.TabLowRisk, minLoss: 500, status: cohort.StatusFilterAll, search: "", signal: cohort.SignalAll, want: false},
			{name: "min_loss ignored on no_score", tab: cohort.TabNoScore, minLoss: 500, status: cohort.StatusFilterAll, search: "", signal: cohort.SignalAll, want: false},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got := computeHasActiveFilters(tc.tab, tc.minLoss, tc.status, tc.search, tc.signal)
				if got != tc.want {
					t.Errorf("computeHasActiveFilters(%q, %d, %q, %q, %q) = %v, want %v",
						tc.tab, tc.minLoss, tc.status, tc.search, tc.signal, got, tc.want)
				}
			})
		}
	})

	t.Run("handleQueueGet renders real queue.html empty states for active and inactive filters on full page and HTMX redraw", func(t *testing.T) {
		cfg := defaultTestConfig()
		cfg.ControlPercent = 0
		srv := newTestServer(t, cfg)

		cookie, csrf, _ := loginViaHTTP(t, srv, "Оператор", cfg.AdminPassword)
		// Snapshot with only one scored work account (no no_score / low_risk accounts).
		singleWorkCSV := []byte("account_id,service_id,display_name,email,balance,plan_name,price,payment_term,status,created_at,expires_at,auto_prolong\n" +
			"acc_101,srv_1001,ООО Альфа,alpha@example.test,0.00,VPS Pro,5000.00,month,active,2026-11-01,2026-12-04,0\n")
		if rec := postMultipartCSV(t, srv, cookie, csrf, "single.csv", singleWorkCSV, map[string]string{
			"as_of": "2026-12-01",
		}, true); rec.Code != http.StatusOK {
			t.Fatalf("POST /import single.csv = %d; body=%s", rec.Code, rec.Body.String())
		}

		assertEmptyWithoutActiveFilters := func(t *testing.T, path string, htmx bool) {
			t.Helper()
			target := ""
			if htmx {
				target = "queue-table"
			}
			rec := getPage(t, srv, cookie, path, htmx, target)
			if rec.Code != http.StatusOK {
				t.Fatalf("GET %s (htmx=%t) = %d, want 200", path, htmx, rec.Code)
			}
			body := rec.Body.String()
			if htmx && strings.Contains(body, "<!DOCTYPE html>") {
				t.Fatalf("HTMX %s must not render full HTML layout", path)
			}
			if !htmx && !strings.Contains(body, "<!DOCTYPE html>") {
				t.Fatalf("full %s must render full HTML layout", path)
			}
			for _, want := range []string{
				`id="queue-table"`,
				`data-testid="queue-empty"`,
				`Клиентов без оценки нет`,
				`href="/queue?tab=work"`,
				`Перейти в рабочую очередь`,
				`aria-disabled="true"`,
				`data-testid="queue-export-csv"`,
			} {
				if !strings.Contains(body, want) {
					t.Errorf("GET %s (htmx=%t) missing %q\nbody=%s", path, htmx, want, body)
				}
			}
			for _, forbid := range []string{
				`Нет клиентов по текущему фильтру`,
				`Сбросить фильтры`,
			} {
				if strings.Contains(body, forbid) {
					t.Errorf("GET %s (htmx=%t) unexpectedly contains %q", path, htmx, forbid)
				}
			}
		}

		assertEmptyWithActiveFilters := func(t *testing.T, path string, htmx bool) {
			t.Helper()
			target := ""
			if htmx {
				target = "queue-table"
			}
			rec := getPage(t, srv, cookie, path, htmx, target)
			if rec.Code != http.StatusOK {
				t.Fatalf("GET %s (htmx=%t) = %d, want 200", path, htmx, rec.Code)
			}
			body := rec.Body.String()
			if htmx && strings.Contains(body, "<!DOCTYPE html>") {
				t.Fatalf("HTMX %s must not render full HTML layout", path)
			}
			if !htmx && !strings.Contains(body, "<!DOCTYPE html>") {
				t.Fatalf("full %s must render full HTML layout", path)
			}
			for _, want := range []string{
				`id="queue-table"`,
				`data-testid="queue-empty"`,
				`Нет клиентов по текущему фильтру`,
				`Сбросить фильтры`,
				`aria-disabled="true"`,
				`data-testid="queue-export-csv"`,
			} {
				if !strings.Contains(body, want) {
					t.Errorf("GET %s (htmx=%t) missing %q\nbody=%s", path, htmx, want, body)
				}
			}
			if strings.Contains(body, `В рабочей очереди сейчас нет клиентов`) || strings.Contains(body, `Клиентов без оценки нет`) {
				t.Errorf("GET %s (htmx=%t) rendered non-filter empty state instead of filtered empty state", path, htmx)
			}
		}

		// Empty without active filters: full page and HTMX (including ignored min_loss on no_score).
		assertEmptyWithoutActiveFilters(t, "/queue?tab=no_score", false)
		assertEmptyWithoutActiveFilters(t, "/queue?tab=no_score", true)
		assertEmptyWithoutActiveFilters(t, "/queue?tab=no_score&min_loss=500", true)

		// Default non-empty work queue renders row and enabled export link without empty-state.
		workDefault := getPage(t, srv, cookie, "/queue?tab=work", false, "")
		if workDefault.Code != http.StatusOK {
			t.Fatalf("GET /queue?tab=work = %d, want 200", workDefault.Code)
		}
		if !strings.Contains(workDefault.Body.String(), `data-testid="queue-row-acc_101"`) {
			t.Errorf("expected acc_101 row on default /queue?tab=work")
		}
		if strings.Contains(workDefault.Body.String(), `data-testid="queue-empty"`) {
			t.Errorf("unexpected queue-empty on non-empty /queue?tab=work")
		}

		// Empty with active filters: full page and HTMX across min_loss, q, status, signal.
		assertEmptyWithActiveFilters(t, "/queue?tab=work&min_loss=999999", false)
		for _, qPath := range []string{
			"/queue?tab=work&min_loss=999999",
			"/queue?tab=work&q=zzzzzz",
			"/queue?tab=work&status=contacted",
			"/queue?tab=work&signal=vip",
			"/queue?tab=no_score&q=zzzzzz",
		} {
			assertEmptyWithActiveFilters(t, qPath, true)
		}
	})
}

func TestAdminAuditDetailsFormatting(t *testing.T) {
	t.Run("formatAuditDetails helper", func(t *testing.T) {
		cases := []struct {
			in   string
			want string
		}{
			{in: "", want: "—"},
			{in: "{}", want: "—"},
			{in: "  {}  ", want: "—"},
			{in: `{"run_id":1,"target_user_id":2}`, want: "run_id: 1, target_user_id: 2"},
			{in: `{"action":"web_disable","is_active":false,"target_user_id":3}`, want: "action: web_disable, is_active: false, target_user_id: 3"},
			{in: `{"reason_tag":"","status":"contacted"}`, want: `reason_tag: "", status: contacted`},
			{in: `not-json`, want: `not-json`},
		}
		for _, tc := range cases {
			if got := formatAuditDetails(tc.in); got != tc.want {
				t.Errorf("formatAuditDetails(%q) = %q, want %q", tc.in, got, tc.want)
			}
		}
	})

	t.Run("GET /admin/audit renders formatted details", func(t *testing.T) {
		cfg := defaultTestConfig()
		cfg.AdminPassword = ""
		srv := newTestServer(t, cfg)
		ctx := t.Context()

		const ownerPass = "OwnerAuditPass!1234"
		_, err := storage.CreateUser(ctx, srv.db, storage.CreateUserParams{
			Username:    "owner_audit",
			DisplayName: "Владелец",
			Role:        storage.RoleOwner,
			Password:    ownerPass,
		})
		if err != nil {
			t.Fatalf("CreateUser owner: %v", err)
		}

		cookie, csrf, _ := loginViaHTTP(t, srv, "owner_audit", ownerPass)
		createRec := postForm(t, srv, cookie, csrf, "/admin/users", url.Values{
			"username":     {"op_audit"},
			"display_name": {"Оператор"},
			"role":         {"operator"},
			"password":     {"OperatorAudit!1234"},
		}, false, "")
		if createRec.Code != http.StatusSeeOther {
			t.Fatalf("POST /admin/users = %d, want 303", createRec.Code)
		}

		auditRec := getPage(t, srv, cookie, "/admin/audit", false, "")
		if auditRec.Code != http.StatusOK {
			t.Fatalf("GET /admin/audit = %d, want 200", auditRec.Code)
		}
		body := auditRec.Body.String()
		if !strings.Contains(body, "action: web_create, role: operator, target_user_id: ") {
			t.Errorf("expected readable formatted user_created details in /admin/audit; body=%s", body)
		}
		if !strings.Contains(body, "auth_mode: db") {
			t.Errorf("expected readable formatted login_success details in /admin/audit")
		}
		if strings.Contains(body, `{"action":"web_create"`) {
			t.Errorf("/admin/audit should not render raw compact JSON")
		}
	})
}

func TestAssetURLCacheBustingForCalculatorAndValidator(t *testing.T) {
	cfg := defaultTestConfig()
	cfg.PublicLanding = true
	srv := newTestServer(t, cfg)

	cases := []struct {
		pagePath  string
		assetName string
	}{
		{pagePath: "/", assetName: "churn-calc.js"},
		{pagePath: "/tools/csv-check", assetName: "csv-validator.js"},
	}

	for _, tc := range cases {
		t.Run(tc.pagePath, func(t *testing.T) {
			pageRec := getPage(t, srv, nil, tc.pagePath, false, "")
			if pageRec.Code != http.StatusOK {
				t.Fatalf("GET %s = %d, want 200", tc.pagePath, pageRec.Code)
			}
			body := pageRec.Body.String()

			re := regexp.MustCompile(`<script src="(/static/` + regexp.QuoteMeta(tc.assetName) + `\?v=([0-9a-f]{8}))" defer></script>`)
			m := re.FindStringSubmatch(body)
			if len(m) != 3 {
				t.Fatalf("GET %s missing <script src=\"/static/%s?v=<8-hex>\" defer></script>", tc.pagePath, tc.assetName)
			}
			assetURL := m[1]
			gotHash := m[2]

			raw, err := webassets.FS.ReadFile("static/" + tc.assetName)
			if err != nil {
				t.Fatalf("read static/%s: %v", tc.assetName, err)
			}
			sum := sha256.Sum256(raw)
			wantHash := hex.EncodeToString(sum[:4])
			if gotHash != wantHash {
				t.Errorf("%s hash = %q, want %q", assetURL, gotHash, wantHash)
			}

			assetRec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(assetRec, httptest.NewRequest(http.MethodGet, "http://example.local"+assetURL, nil))
			if assetRec.Code != http.StatusOK {
				t.Fatalf("GET %s = %d, want 200", assetURL, assetRec.Code)
			}
			if assetRec.Body.Len() == 0 {
				t.Fatalf("GET %s returned empty body", assetURL)
			}
			if cc := assetRec.Header().Get("Cache-Control"); cc != "public, max-age=3600" {
				t.Errorf("GET %s Cache-Control = %q, want %q", assetURL, cc, "public, max-age=3600")
			}
		})
	}
}

func TestErrorPageContextAuthAndPublicLanding(t *testing.T) {
	t.Run("unauthenticated error page renders real error.html CTA for PublicLanding", func(t *testing.T) {
		for _, tc := range []struct {
			name          string
			publicLanding bool
			wantLink      string
			forbidLink    string
		}{
			{
				name:          "PublicLanding=true links to landing",
				publicLanding: true,
				wantLink:      `<a class="btn btn-primary" href="/">На главную</a>`,
				forbidLink:    `href="/login"`,
			},
			{
				name:          "PublicLanding=false links to login",
				publicLanding: false,
				wantLink:      `<a class="btn btn-primary" href="/login">Войти в панель</a>`,
				forbidLink:    `href="/"`,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cfg := defaultTestConfig()
				cfg.PublicLanding = tc.publicLanding
				srv := newTestServer(t, cfg)

				req := httptest.NewRequest(http.MethodGet, "http://example.local/missing", nil)
				rec := httptest.NewRecorder()
				srv.renderErrorPage(rec, req, http.StatusNotFound, "Не найдено", "Страница не найдена")
				if rec.Code != http.StatusNotFound {
					t.Fatalf("renderErrorPage status = %d, want 404", rec.Code)
				}
				body := rec.Body.String()
				for _, want := range []string{
					`data-testid="error-page"`,
					`<h1>Не найдено</h1>`,
					`<p class="muted">Страница не найдена</p>`,
					tc.wantLink,
				} {
					if !strings.Contains(body, want) {
						t.Errorf("PublicLanding=%t: missing %q in %s", tc.publicLanding, want, body)
					}
				}
				for _, forbid := range []string{
					`class="ant-app-shell"`,
					`href="/queue"`,
					`href="/import"`,
					tc.forbidLink,
				} {
					if strings.Contains(body, forbid) {
						t.Errorf("PublicLanding=%t: unauthenticated error.html unexpectedly contains %q", tc.publicLanding, forbid)
					}
				}
			})
		}
	})

	t.Run("authenticated error page renders real error.html queue and import links", func(t *testing.T) {
		cfg := defaultTestConfig()
		cfg.DemoMode = true
		cfg.AdminPassword = ""
		cfg.PublicLanding = true
		srv := newTestServer(t, cfg)

		cookie, _, _ := loginViaHTTP(t, srv, "Демо", "")
		rec := getPage(t, srv, cookie, "/customers/999999", false, "")
		if rec.Code != http.StatusNotFound {
			t.Fatalf("GET /customers/999999 = %d, want 404", rec.Code)
		}
		body := rec.Body.String()
		for _, want := range []string{
			`data-testid="error-page"`,
			`class="ant-app-shell"`,
			`id="sidebar-status"`,
			`<a class="btn btn-primary" href="/queue">Вернуться в очередь</a>`,
			`<a class="btn" href="/import">Перейти к импорту</a>`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("authenticated error.html missing %q\nbody=%s", want, body)
			}
		}
		for _, forbid := range []string{
			`>На главную<`,
			`>Войти в панель<`,
		} {
			if strings.Contains(body, forbid) {
				t.Errorf("authenticated error.html unexpectedly contains %q", forbid)
			}
		}
	})
}
