package web

import (
	"fmt"
	"html"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestReport_PortfolioRiskMap_Day1Day8_NoInlineStyle_AndEscaping(t *testing.T) {
	t.Run("empty DB hides portfolio risk map and has zero inline styles", func(t *testing.T) {
		cfg := defaultTestConfig()
		srv := newTestServer(t, cfg)
		cookie, _, _ := loginViaHTTP(t, srv, "Оператор", cfg.AdminPassword)

		rec := getPage(t, srv, cookie, "/report", false, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /report = %d, want 200", rec.Code)
		}
		body := rec.Body.String()
		if strings.Contains(body, `data-testid="portfolio-risk-map"`) {
			t.Errorf("empty DB /report must not render portfolio-risk-map")
		}
		if strings.Contains(strings.ToLower(body), "style=") {
			t.Errorf("GET /report contains inline style= attribute")
		}
	})

	t.Run("demo dataset Day 1 and Day 8 render portfolio map with strict CSP and no inline style", func(t *testing.T) {
		cfg := defaultTestConfig()
		cfg.DemoMode = true
		srv := newTestServer(t, cfg)
		cookie, csrf, _ := loginViaHTTP(t, srv, "Оператор", cfg.AdminPassword)

		// Load Demo Day 1.
		loadRec := postForm(t, srv, cookie, csrf, "/demo/load", url.Values{"step": {"1"}}, true, "import-result")
		if loadRec.Code != http.StatusOK {
			t.Fatalf("POST /demo/load step=1 = %d, want 200; body=%s", loadRec.Code, loadRec.Body.String())
		}

		// Day 1 /report (full page and HTMX #report-body).
		for _, htmx := range []bool{false, true} {
			target := ""
			if htmx {
				target = "report-body"
			}
			rec := getPage(t, srv, cookie, "/report", htmx, target)
			if rec.Code != http.StatusOK {
				t.Fatalf("Day 1 GET /report (htmx=%v) = %d", htmx, rec.Code)
			}
			body := rec.Body.String()
			for _, want := range []string{
				`data-testid="portfolio-risk-map"`,
				`Карта риска портфеля по тарифам`,
				`Площадь — месячная выручка тарифа, цвет — доля выручки под высоким риском (≥ 70)`,
				`viewBox="0 0 960 360"`,
				`data-testid="portfolio-mobile-list"`,
				`data-plan="Прочие тарифы"`,
				`/queue?tab=work&amp;plan=`,
			} {
				if !strings.Contains(body, want) {
					t.Errorf("Day 1 /report (htmx=%v) missing %q", htmx, want)
				}
			}
			if strings.Contains(strings.ToLower(body), "style=") {
				t.Errorf("Day 1 /report (htmx=%v) contains inline style= attribute", htmx)
			}
			// "Прочие тарифы" must be rendered as <g ...> (not <a>) and have no link to /queue.
			if strings.Contains(body, `href="/queue?tab=work&amp;plan=%D0%9F%D1%80%D0%BE%D1%87%D0%B8%D0%B5`) {
				t.Errorf("Day 1 /report must not wrap Прочие тарифы in an <a> link")
			}
		}

		// Advance to Day 8 and verify portfolio map remains intact.
		advRec := postForm(t, srv, cookie, csrf, "/demo/advance", url.Values{}, false, "")
		if advRec.Code != http.StatusSeeOther {
			t.Fatalf("POST /demo/advance = %d, want 303", advRec.Code)
		}
		rec8 := getPage(t, srv, cookie, "/report", false, "")
		if rec8.Code != http.StatusOK {
			t.Fatalf("Day 8 GET /report = %d", rec8.Code)
		}
		body8 := rec8.Body.String()
		if !strings.Contains(body8, `data-testid="portfolio-risk-map"`) || !strings.Contains(body8, `viewBox="0 0 960 360"`) {
			t.Errorf("Day 8 /report missing portfolio risk map")
		}
		if strings.Contains(strings.ToLower(body8), "style=") {
			t.Errorf("Day 8 /report contains inline style= attribute")
		}
	})

	t.Run("special characters in plan name (SSL + DNS Pro) are escaped in SVG href", func(t *testing.T) {
		cfg := defaultTestConfig()
		cfg.ControlPercent = 0
		srv := newTestServer(t, cfg)
		cookie, csrf, _ := loginViaHTTP(t, srv, "Оператор", cfg.AdminPassword)

		csvBody := strings.Join([]string{
			"account_id,service_id,display_name,email,balance,plan_name,price,payment_term,status,created_at,expires_at,auto_prolong",
			"acc_ssl,srv_ssl,SSL Client,ssl@test.invalid,-200,SSL + DNS Pro,5000.00,month,active,2026-11-15,2026-12-03,0",
		}, "\n")
		if rec := postMultipartCSV(t, srv, cookie, csrf, "ssl.csv", []byte(csvBody), map[string]string{"as_of": "2026-12-01"}, true); rec.Code != http.StatusOK {
			t.Fatalf("POST /import = %d", rec.Code)
		}

		rec := getPage(t, srv, cookie, "/report", false, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /report = %d", rec.Code)
		}
		body := rec.Body.String()
		unescaped := html.UnescapeString(body)
		const wantHref = `/queue?tab=work&plan=SSL+%2B+DNS+Pro`
		if !strings.Contains(unescaped, `href="`+wantHref+`"`) {
			t.Errorf("expected escaped SSL+DNS+Pro link in /report SVG, got body snippet:\n%s", body)
		}
		// Follow the exact href rendered in SVG and verify /queue filters cleanly.
		qRec := getPage(t, srv, cookie, wantHref, false, "")
		if qRec.Code != http.StatusOK || !strings.Contains(qRec.Body.String(), "SSL Client") {
			t.Errorf("following SVG href %q failed: status=%d", wantHref, qRec.Code)
		}
		if strings.Contains(strings.ToLower(body), "style=") {
			t.Errorf("/report contains inline style=")
		}
	})
}

func TestQueue_PlanFilter_HTTP_Pagination_Pipeline_CSV_AndControlProtection(t *testing.T) {
	cfg := defaultTestConfig()
	cfg.ControlPercent = 30
	cfg.MinLossRub = 0
	srv := newTestServer(t, cfg)
	cookie, csrf, _ := loginViaHTTP(t, srv, "Оператор", cfg.AdminPassword)

	// Build 55 accounts on "SSL + DNS Pro" (so page=2 exists) + 2 accounts on "VPS Start".
	var b strings.Builder
	b.WriteString("account_id,service_id,display_name,email,balance,plan_name,price,payment_term,status,created_at,expires_at,auto_prolong\n")
	for i := 1; i <= 55; i++ {
		price := 1000 + (56-i)*50
		fmt.Fprintf(&b, "acc_ssl_%02d,srv_ssl_%02d,SSL Клиент %02d,ssl%02d@test.invalid,-200,SSL + DNS Pro,%d.00,month,active,2026-11-15,2026-12-03,0\n",
			i, i, i, i, price)
	}
	b.WriteString("acc_other_1,srv_other_1,Чужой Клиент 1,o1@test.invalid,-200,VPS Start,9000.00,month,active,2026-11-15,2026-12-03,0\n")
	b.WriteString("acc_other_2,srv_other_2,Чужой Клиент 2,o2@test.invalid,-200,VPS Start,8500.00,month,active,2026-11-15,2026-12-03,0\n")

	if rec := postMultipartCSV(t, srv, cookie, csrf, "plans.csv", []byte(b.String()), map[string]string{"as_of": "2026-12-01"}, true); rec.Code != http.StatusOK {
		t.Fatalf("POST /import = %d: %s", rec.Code, rec.Body.String())
	}

	// Ensure deterministic work & control split: acc_ssl_01..52 work, acc_ssl_53..55 control.
	for i := 1; i <= 55; i++ {
		ext := fmt.Sprintf("acc_ssl_%02d", i)
		cohortName := "work"
		if i >= 53 {
			cohortName = "control"
		}
		id := lookupAccountID(t, srv.db, ext)
		if _, err := srv.db.Exec(`UPDATE work_assignments SET cohort = ? WHERE account_id = ? AND is_active = 1`, cohortName, id); err != nil {
			t.Fatalf("set cohort %s: %v", ext, err)
		}
	}
	// Make acc_other_1 work and acc_other_2 control so global work count is deterministically 53.
	other1ID := lookupAccountID(t, srv.db, "acc_other_1")
	if _, err := srv.db.Exec(`UPDATE work_assignments SET cohort = 'work' WHERE account_id = ? AND is_active = 1`, other1ID); err != nil {
		t.Fatalf("set cohort acc_other_1: %v", err)
	}
	other2ID := lookupAccountID(t, srv.db, "acc_other_2")
	if _, err := srv.db.Exec(`UPDATE work_assignments SET cohort = 'control' WHERE account_id = ? AND is_active = 1`, other2ID); err != nil {
		t.Fatalf("set cohort acc_other_2: %v", err)
	}

	// 1. GET /queue?tab=work&plan=SSL+%2B+DNS+Pro -> filters out Чужой Клиент, shows chip, preserves hidden inputs and links,
	// while keeping global sidebar counters and queue badge unfiltered (53 total, not 52).
	rec1 := getPage(t, srv, cookie, "/queue?tab=work&plan=SSL+%2B+DNS+Pro", false, "")
	if rec1.Code != http.StatusOK {
		t.Fatalf("GET /queue with plan = %d", rec1.Code)
	}
	body1 := html.UnescapeString(rec1.Body.String())
	if strings.Contains(body1, "Чужой Клиент 1") {
		t.Errorf("filtered queue must not contain Чужой Клиент 1")
	}
	for _, want := range []string{
		`data-testid="queue-plan-filter"`,
		`data-testid="queue-plan-reset"`,
		`Тариф: <strong>SSL + DNS Pro</strong>`,
		`<input type="hidden" name="plan" value="SSL + DNS Pro">`,
		`/queue/export.csv?`,
		`plan=SSL+%2B+DNS+Pro`,
		`sort=risk_desc`,
		`href="/queue?min_loss=0&status=all&tab=work"`,
		`page=2`,
		`из 52 в работе`,
		`<span id="sidebar-queue-badge" class="sidebar-badge-slot"><span class="ant-menu-badge tabular" aria-hidden="true">53</span></span>`,
		`<strong class="tabular">0 / 53</strong>`,
	} {
		if !strings.Contains(body1, want) {
			t.Errorf("filtered queue missing %q", want)
		}
	}

	// 2. Pagination page=2 keeps plan filter and shows remaining 2 work items (52 total -> 50 on p1, 2 on p2).
	recP2 := getPage(t, srv, cookie, "/queue?tab=work&min_loss=0&plan=SSL+%2B+DNS+Pro&page=2", true, "queue-table")
	if recP2.Code != http.StatusOK {
		t.Fatalf("HTMX GET /queue page=2 with plan = %d", recP2.Code)
	}
	bodyP2 := recP2.Body.String()
	if strings.Contains(bodyP2, "Чужой Клиент") || !strings.Contains(bodyP2, "acc_ssl_51") || !strings.Contains(bodyP2, "acc_ssl_52") {
		t.Errorf("page=2 with plan unexpected content")
	}

	// 3. Export CSV with plan filter exports only SSL + DNS Pro work accounts (52 rows + header).
	csvRec := getPage(t, srv, cookie, "/queue/export.csv?tab=work&min_loss=0&plan=SSL+%2B+DNS+Pro", false, "")
	if csvRec.Code != http.StatusOK {
		t.Fatalf("GET /queue/export.csv with plan = %d", csvRec.Code)
	}
	csvBody := csvRec.Body.String()
	if strings.Contains(csvBody, "acc_other_1") || !strings.Contains(csvBody, "acc_ssl_01") || !strings.Contains(csvBody, "acc_ssl_52") {
		t.Errorf("exported CSV with plan filter contains wrong rows")
	}

	// 4. Customer card & next=1 pipeline preserve plan filter (skips Чужой Клиент 1 even though its loss 9000 > SSL losses).
	ssl01ID := lookupAccountID(t, srv.db, "acc_ssl_01")
	ssl02ID := lookupAccountID(t, srv.db, "acc_ssl_02")
	cardRec := getPage(t, srv, cookie, fmt.Sprintf("/customers/%d?min_loss=0&plan=SSL+%%2B+DNS+Pro&return_to=%s",
		ssl01ID, url.QueryEscape("/queue?tab=work&min_loss=0&plan=SSL+%2B+DNS+Pro")), false, "")
	if cardRec.Code != http.StatusOK {
		t.Fatalf("GET customer card = %d", cardRec.Code)
	}
	cardBody := html.UnescapeString(cardRec.Body.String())
	if !strings.Contains(cardBody, fmt.Sprintf(`/customers/%d?`, ssl02ID)) || !strings.Contains(cardBody, `plan=SSL+%2B+DNS+Pro`) {
		t.Errorf("customer card next link must point to ssl02 (%d) preserving plan", ssl02ID)
	}
	if !strings.Contains(cardBody, `<input type="hidden" name="plan" value="SSL + DNS Pro">`) {
		t.Errorf("customer card forms must preserve hidden plan input")
	}

	// POST action with next=1 -> HX-Redirect to ssl02 with plan preserved.
	nextAct := postForm(t, srv, cookie, csrf, fmt.Sprintf("/customers/%d/actions?next=1", ssl01ID), url.Values{
		"status":    {"contacted"},
		"min_loss":  {"0"},
		"plan":      {"SSL + DNS Pro"},
		"return_to": {"/queue?tab=work&min_loss=0&plan=SSL+%2B+DNS+Pro"},
	}, true, "action-panel")
	if nextAct.Code != http.StatusOK {
		t.Fatalf("POST action next=1 = %d", nextAct.Code)
	}
	hxRedir := nextAct.Header().Get("HX-Redirect")
	if !strings.HasPrefix(hxRedir, fmt.Sprintf("/customers/%d?", ssl02ID)) || !strings.Contains(hxRedir, "plan=SSL+%2B+DNS+Pro") {
		t.Errorf("HX-Redirect = %q, want /customers/%d?...&plan=SSL+%%2B+DNS+Pro...", hxRedir, ssl02ID)
	}

	// 5. Quick skip from queue row keeps plan filter in OOB response.
	quickSkip := postForm(t, srv, cookie, csrf, fmt.Sprintf("/customers/%d/actions", ssl02ID), url.Values{
		"status":        {"skipped"},
		"source":        {"queue"},
		"tab":           {"work"},
		"min_loss":      {"0"},
		"filter_status": {"pending"},
		"plan":          {"SSL + DNS Pro"},
	}, true, fmt.Sprintf("queue-row-%d", ssl02ID))
	if quickSkip.Code != http.StatusOK {
		t.Fatalf("quick skip with plan = %d", quickSkip.Code)
	}
	// FirstPendingAccountID in #queue-header-cta must skip acc_other_1 and point to acc_ssl_03,
	// while OOB #sidebar-status and #sidebar-queue-badge keep global counters (2 / 53, badge 51).
	ssl03ID := lookupAccountID(t, srv.db, "acc_ssl_03")
	skipBody := quickSkip.Body.String()
	if !strings.Contains(skipBody, fmt.Sprintf(`/customers/%d?`, ssl03ID)) {
		t.Errorf("quick skip OOB CTA must point to acc_ssl_03 (%d), not acc_other_1", ssl03ID)
	}
	for _, want := range []string{
		`из 52 в работе · отработано 2`,
		`<strong class="tabular">2 / 53</strong>`,
		`<span id="sidebar-queue-badge" class="sidebar-badge-slot" hx-swap-oob="outerHTML"><span class="ant-menu-badge tabular" aria-hidden="true">51</span></span>`,
	} {
		if !strings.Contains(skipBody, want) {
			t.Errorf("quick skip OOB missing %q; body=%s", want, skipBody)
		}
	}

	// 6. Control cohort protection remains enforced when filtering by plan.
	ctrlRec := getPage(t, srv, cookie, "/queue?tab=control&plan=SSL+%2B+DNS+Pro", false, "")
	if ctrlRec.Code != http.StatusOK || !strings.Contains(ctrlRec.Body.String(), "acc_ssl_53") {
		t.Fatalf("control tab with plan failed: status=%d", ctrlRec.Code)
	}
	ctrlID := lookupAccountID(t, srv.db, "acc_ssl_53")
	ctrlPost := postForm(t, srv, cookie, csrf, fmt.Sprintf("/customers/%d/actions", ctrlID), url.Values{
		"status": {"contacted"},
		"plan":   {"SSL + DNS Pro"},
	}, false, "")
	if ctrlPost.Code != http.StatusConflict {
		t.Errorf("POST action on control customer with plan = %d, want 409", ctrlPost.Code)
	}

	// 7. Empty ?plan= does not filter and hides chip.
	emptyPlanRec := getPage(t, srv, cookie, "/queue?tab=work&plan=", false, "")
	if emptyPlanRec.Code != http.StatusOK {
		t.Fatalf("GET /queue?tab=work&plan= = %d", emptyPlanRec.Code)
	}
	if strings.Contains(emptyPlanRec.Body.String(), `data-testid="queue-plan-filter"`) || !strings.Contains(emptyPlanRec.Body.String(), "Чужой Клиент 1") {
		t.Errorf("empty ?plan= must not filter or show plan chip")
	}

	// 8. Unknown ?plan=NonExistent renders empty state with reset link.
	unknownPlanRec := getPage(t, srv, cookie, "/queue?tab=work&plan=NonExistent", false, "")
	if unknownPlanRec.Code != http.StatusOK {
		t.Fatalf("GET /queue?tab=work&plan=NonExistent = %d", unknownPlanRec.Code)
	}
	unknownBody := unknownPlanRec.Body.String()
	if !strings.Contains(unknownBody, `data-testid="queue-empty"`) || !strings.Contains(unknownBody, `Сбросить фильтры`) || !strings.Contains(unknownBody, `data-testid="queue-plan-reset"`) {
		t.Errorf("unknown ?plan= must render queue-empty with reset button and plan chip")
	}

	// 9. Smoke check: reset link removes plan param and restores unfiltered rows.
	resetRec := getPage(t, srv, cookie, "/queue?tab=work&min_loss=0", true, "queue-table")
	if resetRec.Code != http.StatusOK {
		t.Fatalf("reset queue = %d", resetRec.Code)
	}
	if !strings.Contains(resetRec.Body.String(), "Чужой Клиент 1") || strings.Contains(resetRec.Body.String(), `data-testid="queue-plan-filter"`) {
		t.Errorf("reset queue must restore unfiltered rows and hide plan chip")
	}
}

func TestQueue_PlanFilter_GlobalNoControlMode(t *testing.T) {
	cfg := defaultTestConfig()
	cfg.ControlPercent = 0
	cfg.MinLossRub = 0
	srv := newTestServer(t, cfg)
	cookie, csrf, _ := loginViaHTTP(t, srv, "Оператор", cfg.AdminPassword)

	csvBody := strings.Join([]string{
		"account_id,service_id,display_name,email,balance,plan_name,price,payment_term,status,created_at,expires_at,auto_prolong",
		"acc_ctrl_a,srv_ctrl_a,Ctrl A,a@test.invalid,-200,Plan A,5000.00,month,active,2026-11-15,2026-12-03,0",
		"acc_work_b,srv_work_b,Work B,b@test.invalid,-200,Plan B,4000.00,month,active,2026-11-15,2026-12-03,0",
	}, "\n")
	if rec := postMultipartCSV(t, srv, cookie, csrf, "nocontrol.csv", []byte(csvBody), map[string]string{"as_of": "2026-12-01"}, true); rec.Code != http.StatusOK {
		t.Fatalf("POST /import = %d: %s", rec.Code, rec.Body.String())
	}

	ctrlID := lookupAccountID(t, srv.db, "acc_ctrl_a")
	if _, err := srv.db.Exec(`UPDATE work_assignments SET cohort = 'control' WHERE account_id = ? AND is_active = 1`, ctrlID); err != nil {
		t.Fatalf("set cohort control: %v", err)
	}

	// Filtering tab=control by Plan B (which has 0 control customers) must NOT switch to noControlMode
	// or silently redirect to tab=work because global ControlCount == 1.
	rec := getPage(t, srv, cookie, "/queue?tab=control&plan=Plan+B", false, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /queue?tab=control&plan=Plan+B = %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `В контрольной группе нет клиентов по выбранным фильтрам`) {
		t.Errorf("expected control tab empty state, got body:\n%s", body)
	}
	if strings.Contains(body, "Work B") {
		t.Errorf("tab=control with plan=Plan B must not fall back to work queue containing Work B")
	}
}
