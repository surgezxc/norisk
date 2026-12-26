package cohort_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"norisk/internal/cohort"
	"norisk/internal/domain"
	"norisk/internal/ingest"
)

func TestQueue_PlanFilter_AllTabsExportNextAndExclusions(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)

	// Use ControlPercent=0 first or 50 to get both work and control, or force cohort via 30% + check.
	// Let's import with ControlPercent=30 and enough high-risk accounts, or check where each account lands.
	imp := ingest.NewImporter(db, ingest.Options{
		ControlPercent: 30,
		MinLossMinor:   0,
		VIPLossMinor:   1_000_000,
		WindowDays:     30,
	}, nil)
	t.Cleanup(imp.Close)

	csvBody := strings.Join([]string{
		"account_id,service_id,display_name,email,balance,plan_name,price,payment_term,status,created_at,expires_at,auto_prolong",
		// High-risk work candidates on "SSL + DNS Pro"
		"acc_ssl_1,srv_ssl_1,SSL Client 1,ssl1@test.invalid,-200,SSL + DNS Pro,5000.00,month,active,2026-11-15,2026-12-03,0",
		"acc_ssl_2,srv_ssl_2,SSL Client 2,ssl2@test.invalid,-200,SSL + DNS Pro,4000.00,month,active,2026-11-15,2026-12-03,0",
		"acc_ssl_3,srv_ssl_3,SSL Client 3,ssl3@test.invalid,-200,SSL + DNS Pro,3000.00,month,active,2026-11-15,2026-12-03,0",
		// High-risk on Cyrillic "1С-облако Про" and partial-prefix "VPS" vs "VPS Pro"
		"acc_1c,srv_1c,1C Client,1c@test.invalid,-200,1С-облако Про,4500.00,month,active,2026-11-15,2026-12-03,0",
		"acc_vps,srv_vps,VPS Only,vps@test.invalid,-200,VPS,2000.00,month,active,2026-11-15,2026-12-03,0",
		"acc_vps_pro,srv_vps_pro,VPS Pro Client,vp@test.invalid,-200,VPS Pro,2500.00,month,active,2026-11-15,2026-12-03,0",
		// Account with cancelled "SSL + DNS Pro" and active "VPS" -> must NOT match plan="SSL + DNS Pro"
		"acc_cancelled_ssl,srv_c_ssl,Cancelled SSL,cssl@test.invalid,-200,SSL + DNS Pro,1000.00,month,cancelled,2026-11-15,2026-12-03,0",
		"acc_cancelled_ssl,srv_a_vps,Cancelled SSL,cssl@test.invalid,-200,VPS,2200.00,month,active,2026-11-15,2026-12-03,0",
		// Account with deleted "SSL + DNS Pro" and active "VPS" -> must NOT match plan="SSL + DNS Pro"
		"acc_deleted_ssl,srv_d_ssl,Deleted SSL,dssl@test.invalid,-200,SSL + DNS Pro,1000.00,month,deleted,2026-11-15,2026-12-03,0",
		"acc_deleted_ssl,srv_a2_vps,Deleted SSL,dssl@test.invalid,-200,VPS,2100.00,month,active,2026-11-15,2026-12-03,0",
		// Low-risk account on "SSL + DNS Pro"
		"acc_low_ssl,srv_low_ssl,Low SSL,lssl@test.invalid,5000,SSL + DNS Pro,1500.00,month,active,2025-01-01,2027-02-01,1",
		// No-score account on "1С-облако Про" (missing expires_at? no, missing balance+created_at+auto_prolong -> actually no_score needs missing required or limited? Let's check: cancelled-only is no_score, or empty balance with active? Let's use cancelled-only for no_score, wait: cancelled-only won't match active/suspended! How does an account get no_score with active service? Invalid/empty balance? No, balance is optional. In domain/scoring, let's check!)
		// Let's also include an account that will be erased.
		"acc_erase_ssl,srv_er_ssl,Erase SSL,erssl@test.invalid,-200,SSL + DNS Pro,6000.00,month,active,2026-11-15,2026-12-03,0",
	}, "\n")

	if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader: strings.NewReader(csvBody),
		AsOf:   time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("ImportCSV: %v", err)
	}

	// Ensure deterministic work assignments for SSL accounts and control for one of them, plus one no_score account with active service if applicable.
	// Move acc_ssl_1, acc_ssl_2 to work, acc_ssl_3 to control, acc_1c to work, acc_vps to work, acc_vps_pro to work.
	for _, tc := range []struct {
		ext    string
		cohort string
	}{
		{"acc_ssl_1", domain.CohortWork},
		{"acc_ssl_2", domain.CohortWork},
		{"acc_ssl_3", domain.CohortControl},
		{"acc_1c", domain.CohortWork},
		{"acc_vps", domain.CohortWork},
		{"acc_vps_pro", domain.CohortWork},
	} {
		id := lookupAccountID(t, db, tc.ext)
		if _, err := db.ExecContext(ctx, `UPDATE work_assignments SET cohort = ? WHERE account_id = ? AND is_active = 1`, tc.cohort, id); err != nil {
			t.Fatalf("update cohort for %s: %v", tc.ext, err)
		}
	}

	svc := cohort.NewService(db)

	// Erase acc_erase_ssl under 152-FZ.
	eraseID := lookupAccountID(t, db, "acc_erase_ssl")
	if err := svc.EraseAccount(ctx, eraseID); err != nil {
		t.Fatalf("EraseAccount: %v", err)
	}

	// 1. Empty / whitespace Plan does not filter.
	unfiltered, err := svc.ListQueue(ctx, cohort.QueueFilter{Tab: cohort.TabWork, Plan: "   "})
	if err != nil {
		t.Fatalf("ListQueue whitespace plan: %v", err)
	}
	if unfiltered.TabCounts.Work < 6 {
		t.Fatalf("expected >= 6 work items without plan filter, got %d", unfiltered.TabCounts.Work)
	}

	// 2. Filter by "SSL + DNS Pro" (special '+' and spaces).
	sslWork, err := svc.ListQueue(ctx, cohort.QueueFilter{Tab: cohort.TabWork, Plan: "SSL + DNS Pro"})
	if err != nil {
		t.Fatalf("ListQueue SSL+DNS+Pro: %v", err)
	}
	if sslWork.TotalCount != 2 || len(sslWork.Items) != 2 {
		t.Fatalf("sslWork count=%d items=%d, want 2 (acc_ssl_1, acc_ssl_2 only)", sslWork.TotalCount, len(sslWork.Items))
	}
	if sslWork.Items[0].ExternalID != "acc_ssl_1" || sslWork.Items[1].ExternalID != "acc_ssl_2" {
		t.Errorf("sslWork items = [%s, %s], want [acc_ssl_1, acc_ssl_2]", sslWork.Items[0].ExternalID, sslWork.Items[1].ExternalID)
	}
	if sslWork.TabCounts.Work != 2 || sslWork.TabCounts.Control != 1 || sslWork.TabCounts.LowRisk != 1 {
		t.Errorf("sslWork TabCounts = %+v, want work=2 control=1 low_risk=1", sslWork.TabCounts)
	}
	if sslWork.Summary.WorkTotal != 2 || sslWork.Summary.WorkPending != 2 {
		t.Errorf("sslWork Summary = %+v, want WorkTotal=2 WorkPending=2", sslWork.Summary)
	}
	if sslWork.Summary.FirstPendingAccountID == nil || *sslWork.Summary.FirstPendingAccountID != lookupAccountID(t, db, "acc_ssl_1") {
		t.Errorf("FirstPendingAccountID = %v, want acc_ssl_1", sslWork.Summary.FirstPendingAccountID)
	}

	// 3. Control tab with Plan filter returns only acc_ssl_3.
	sslCtrl, err := svc.ListQueue(ctx, cohort.QueueFilter{Tab: cohort.TabControl, Plan: "SSL + DNS Pro"})
	if err != nil {
		t.Fatalf("ListQueue control SSL: %v", err)
	}
	if len(sslCtrl.Items) != 1 || sslCtrl.Items[0].ExternalID != "acc_ssl_3" {
		t.Errorf("sslCtrl items = %+v, want [acc_ssl_3]", sslCtrl.Items)
	}

	// 4. LowRisk tab with Plan filter returns acc_low_ssl.
	sslLow, err := svc.ListQueue(ctx, cohort.QueueFilter{Tab: cohort.TabLowRisk, Plan: "SSL + DNS Pro"})
	if err != nil {
		t.Fatalf("ListQueue low_risk SSL: %v", err)
	}
	if len(sslLow.Items) != 1 || sslLow.Items[0].ExternalID != "acc_low_ssl" {
		t.Errorf("sslLow items = %+v, want [acc_low_ssl]", sslLow.Items)
	}

	// 5. Export CSV with Plan filter returns exactly acc_ssl_1, acc_ssl_2.
	exported, err := svc.ListQueueAllForExport(ctx, cohort.QueueFilter{Tab: cohort.TabWork, Plan: "SSL + DNS Pro"})
	if err != nil {
		t.Fatalf("ListQueueAllForExport: %v", err)
	}
	if len(exported) != 2 || exported[0].ExternalID != "acc_ssl_1" || exported[1].ExternalID != "acc_ssl_2" {
		t.Errorf("exported = %+v, want [acc_ssl_1, acc_ssl_2]", exported)
	}

	// 6. Exact match: "VPS" must NOT match "VPS Pro", and Cyrillic "1С-облако Про" matches exactly.
	vpsRes, err := svc.ListQueue(ctx, cohort.QueueFilter{Tab: cohort.TabWork, Plan: "VPS"})
	if err != nil {
		t.Fatalf("ListQueue VPS: %v", err)
	}
	for _, it := range vpsRes.Items {
		if it.ExternalID == "acc_vps_pro" {
			t.Errorf("Plan=VPS must not match acc_vps_pro (VPS Pro)")
		}
	}
	oneCRes, err := svc.ListQueue(ctx, cohort.QueueFilter{Tab: cohort.TabWork, Plan: "1С-облако Про"})
	if err != nil {
		t.Fatalf("ListQueue Cyrillic: %v", err)
	}
	if len(oneCRes.Items) != 1 || oneCRes.Items[0].ExternalID != "acc_1c" {
		t.Errorf("Cyrillic plan filter got %+v, want [acc_1c]", oneCRes.Items)
	}

	// 7. FindNextPendingAccountIDWithPlan stays strictly within the chosen plan.
	ssl1ID := lookupAccountID(t, db, "acc_ssl_1")
	ssl2ID := lookupAccountID(t, db, "acc_ssl_2")
	nextID, err := svc.FindNextPendingAccountIDWithPlan(ctx, ssl1ID, 0, cohort.SortDefault, "SSL + DNS Pro")
	if err != nil {
		t.Fatalf("FindNextPendingAccountIDWithPlan: %v", err)
	}
	if nextID == nil || *nextID != ssl2ID {
		t.Fatalf("nextID after acc_ssl_1 in SSL+DNS+Pro = %v, want %d (acc_ssl_2)", nextID, ssl2ID)
	}
	// After marking acc_ssl_2 contacted, no pending SSL+DNS+Pro account remains after acc_ssl_1.
	if _, err := svc.RecordAction(ctx, cohort.ActionRequest{
		AccountID:  ssl2ID,
		OperatorID: "op1",
		Status:     domain.ActionStatusContacted,
	}); err != nil {
		t.Fatalf("RecordAction: %v", err)
	}
	nextAfter, err := svc.FindNextPendingAccountIDWithPlan(ctx, ssl1ID, 0, cohort.SortDefault, "SSL + DNS Pro")
	if err != nil {
		t.Fatalf("FindNextPendingAccountIDWithPlan after action: %v", err)
	}
	if nextAfter != nil {
		t.Fatalf("expected nil next account in SSL+DNS+Pro when only acc_ssl_1 is pending, got %d", *nextAfter)
	}

	// 8. NoScore tab filtering: create 2 no_score accounts with active services on different plans
	// ("1С-облако Про" vs "VPS") and verify positive match + TabCounts.NoScore under Plan filter.
	var lastRunID int64
	if err := db.QueryRowContext(ctx, `SELECT MAX(id) FROM score_runs WHERE status = 'completed'`).Scan(&lastRunID); err != nil {
		t.Fatalf("lookup lastRunID: %v", err)
	}
	nowUTC := "2026-12-01T00:00:00Z"
	for _, ns := range []struct {
		accExt string
		name   string
		srvExt string
		plan   string
	}{
		{"acc_ns_1c", "NoScore 1C", "srv_ns_1c", "1С-облако Про"},
		{"acc_ns_vps", "NoScore VPS", "srv_ns_vps", "VPS"},
	} {
		resAcc, err := db.ExecContext(ctx, `
			INSERT INTO accounts (external_id, display_name, email, currency, score_status, risk_score, expected_loss_minor, risk_reason, last_run_id, updated_at)
			VALUES (?, ?, ?, 'RUB', 'no_score', NULL, NULL, 'missing_data', ?, ?)
		`, ns.accExt, ns.name, ns.accExt+"@test.invalid", lastRunID, nowUTC)
		if err != nil {
			t.Fatalf("insert no_score account %s: %v", ns.accExt, err)
		}
		accID, _ := resAcc.LastInsertId()
		if _, err := db.ExecContext(ctx, `
			INSERT INTO services (account_id, external_id, plan_name, price_minor, payment_term, status, expires_at, last_run_id)
			VALUES (?, ?, ?, 150000, 'month', 'active', '2026-12-10T00:00:00Z', ?)
		`, accID, ns.srvExt, ns.plan, lastRunID); err != nil {
			t.Fatalf("insert no_score service %s: %v", ns.srvExt, err)
		}
	}

	ns1C, err := svc.ListQueue(ctx, cohort.QueueFilter{Tab: cohort.TabNoScore, Plan: "1С-облако Про"})
	if err != nil {
		t.Fatalf("ListQueue no_score 1C: %v", err)
	}
	if ns1C.TotalCount != 1 || len(ns1C.Items) != 1 || ns1C.Items[0].ExternalID != "acc_ns_1c" {
		t.Errorf("no_score with Plan=1С-облако Про got total=%d items=%+v, want [acc_ns_1c]", ns1C.TotalCount, ns1C.Items)
	}
	if ns1C.TabCounts.NoScore != 1 {
		t.Errorf("no_score TabCounts.NoScore = %d, want 1", ns1C.TabCounts.NoScore)
	}

	// Verify symmetric TRIM(s.plan_name) = ? matching when DB plan_name has surrounding spaces.
	if _, err := db.ExecContext(ctx, `UPDATE services SET plan_name = '  1С-облако Про  ' WHERE external_id = 'srv_ns_1c'`); err != nil {
		t.Fatalf("update padded plan_name: %v", err)
	}
	ns1CPadded, err := svc.ListQueue(ctx, cohort.QueueFilter{Tab: cohort.TabNoScore, Plan: "1С-облако Про"})
	if err != nil {
		t.Fatalf("ListQueue no_score padded 1C: %v", err)
	}
	if len(ns1CPadded.Items) != 1 || ns1CPadded.Items[0].ExternalID != "acc_ns_1c" {
		t.Errorf("TRIM(plan_name) filter failed on padded DB plan_name: got %+v", ns1CPadded.Items)
	}
}
