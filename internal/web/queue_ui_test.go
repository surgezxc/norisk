package web

import (
	"net/http"
	"strings"
	"testing"
)

func TestQueueViewDropdownHeaderCTAAndSidebar(t *testing.T) {
	cfg := defaultTestConfig()
	cfg.ControlPercent = 30
	srv, _ := newTestServerWithLogs(t, cfg)
	cookie, csrf, _ := loginViaHTTP(t, srv, "Оператор", "top-secret-pass")

	snap1 := readFixtureBytes(t, "snapshot_1.csv")
	if rec := postMultipartCSV(t, srv, cookie, csrf, "s1.csv", snap1, map[string]string{
		"as_of": "2026-12-01",
	}, true); rec.Code != http.StatusOK {
		t.Fatalf("POST /import snap1 = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}

	// 1. Full GET /queue?tab=work: dropdown replaces tab bar, CTA sits in page header, sidebar has real status + badge.
	workRec := getPage(t, srv, cookie, "/queue?tab=work", false, "")
	if workRec.Code != http.StatusOK {
		t.Fatalf("GET /queue = %d, want 200", workRec.Code)
	}
	html := workRec.Body.String()

	if strings.Contains(html, `aria-label="Вкладки очереди"`) {
		t.Fatalf("expected horizontal queue tab bar to be removed")
	}
	for _, want := range []string{
		`data-testid="queue-view-select"`,
		`data-testid="tab-work"`,
		`Рабочая очередь (2)`,
		`data-testid="tab-control"`,
		`Контрольная группа (1)`,
		`data-testid="tab-low-risk"`,
		`data-testid="tab-no-score"`,
		`id="queue-header-cta"`,
		`data-testid="start-work-btn"`,
		`class="ant-sider-status"`,
		`class="ant-menu-badge tabular"`,
		`01.12.2026`,
		`0 / 2`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("GET /queue missing %q", want)
		}
	}

	// Ensure start-work-btn is rendered before #queue-table (i.e. inside page header, not inside table card).
	ctaIdx := strings.Index(html, `data-testid="start-work-btn"`)
	tableIdx := strings.Index(html, `id="queue-table"`)
	if ctaIdx == -1 || tableIdx == -1 || ctaIdx >= tableIdx {
		t.Fatalf("expected start-work-btn (%d) to appear inside page header before #queue-table (%d)", ctaIdx, tableIdx)
	}

	// 2. HTMX GET /queue?tab=control includes OOB #queue-header-cta without start-work-btn.
	ctrlRec := getPage(t, srv, cookie, "/queue?tab=control", true, "queue-table")
	if ctrlRec.Code != http.StatusOK {
		t.Fatalf("HTMX GET /queue?tab=control = %d, want 200", ctrlRec.Code)
	}
	ctrlHTML := ctrlRec.Body.String()
	if !strings.Contains(ctrlHTML, `id="queue-header-cta"`) || !strings.Contains(ctrlHTML, `hx-swap-oob="outerHTML"`) {
		t.Fatalf("HTMX queue response missing OOB queue-header-cta: %s", ctrlHTML)
	}
	if strings.Contains(ctrlHTML, `data-testid="start-work-btn"`) {
		t.Fatalf("control view must hide start-work-btn")
	}
	if !strings.Contains(ctrlHTML, `Только чтение`) {
		t.Fatalf("control view should show readonly chip")
	}

	// 3. HTMX GET /queue?tab=work restores start-work-btn via OOB #queue-header-cta.
	workHTMX := getPage(t, srv, cookie, "/queue?tab=work", true, "queue-table")
	if workHTMX.Code != http.StatusOK {
		t.Fatalf("HTMX GET /queue?tab=work = %d, want 200", workHTMX.Code)
	}
	if !strings.Contains(workHTMX.Body.String(), `data-testid="start-work-btn"`) ||
		!strings.Contains(workHTMX.Body.String(), `hx-swap-oob="outerHTML"`) {
		t.Fatalf("HTMX work response missing OOB start-work-btn")
	}
}
