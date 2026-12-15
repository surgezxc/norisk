package report_test

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"norisk/internal/cohort"
	"norisk/internal/ingest"
	"norisk/internal/report"
	"norisk/internal/storage"
)

func openTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := storage.OpenInMemory(context.Background())
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestReport_MinLoss_ExcludesUnassigned_AndSeparatesVIP(t *testing.T) {
	// Source: docs/test-plan.md & docs/adr/003.
	// Setup:
	// - acc_01: loss=375000 (work, renewed)
	// - acc_02: loss=225000 (control, churned)
	// - acc_03: loss=150000 (work, renewed) -> filtered out when min_loss=200000
	// - acc_04: low risk (score=28, unassigned, renewed) -> MUST be excluded from work/control
	// - acc_05: VIP (loss=2250000 >= 2000000 => vip_work, renewed) -> separate VIP row, NOT in work/control
	ctx := context.Background()
	db := openTestDB(t)
	imp := ingest.NewImporter(db, ingest.Options{
		ControlPercent: 30,
		MinLossMinor:   100_000,
		VIPLossMinor:   2_000_000,
		WindowDays:     30,
	}, nil)
	t.Cleanup(imp.Close)
	cohortSvc := cohort.NewService(db)
	reportSvc := report.NewService(db)

	snap1 := strings.Join([]string{
		"account_id,service_id,balance,price,status,created_at,expires_at,auto_prolong",
		"acc_01,srv_01,0,5000,active,2026-11-10,2026-12-03,0",      // score=75, loss=375000 -> mid -> work
		"acc_02,srv_02,0,3000,active,2026-11-10,2026-12-03,0",      // score=75, loss=225000 -> mid -> control
		"acc_03,srv_03,0,2000,active,2026-11-10,2026-12-03,0",      // score=75, loss=150000 -> mid -> work
		"acc_04,srv_04,,3000,active,,2026-12-06,",                  // score=28, unassigned
		"acc_05,srv_05,0,30000,active,2026-11-10,2026-12-03,0",     // score=75, loss=2250000 -> vip_work
	}, "\n")
	if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader: strings.NewReader(snap1),
		AsOf:   time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("import snap1: %v", err)
	}

	// Before snap2 (while acc_02 is still active/scored), queue work tab has acc_01 + acc_05 = 2, control has acc_02 = 1.
	qHighBefore, err := cohortSvc.ListQueue(ctx, cohort.QueueFilter{Tab: cohort.TabWork, MinLossMinor: 200_000})
	if err != nil {
		t.Fatalf("ListQueue 200000 before snap2: %v", err)
	}
	if qHighBefore.TabCounts.Work != 2 || qHighBefore.TabCounts.Control != 1 || qHighBefore.TabCounts.NoScore != 0 {
		t.Errorf("queue tab counts mismatch before snap2 at min_loss=200000: %+v", qHighBefore.TabCounts)
	}

	snap2 := strings.Join([]string{
		"account_id,service_id,balance,price,status,created_at,expires_at,auto_prolong",
		"acc_01,srv_01,0,5000,active,2026-11-10,2027-01-03,0",      // renewed
		"acc_02,srv_02,0,3000,cancelled,2026-11-10,2026-12-03,0",   // churned
		"acc_03,srv_03,0,2000,active,2026-11-10,2027-01-03,0",      // renewed
		"acc_04,srv_04,,3000,active,,2027-01-06,",                  // unassigned renewed
		"acc_05,srv_05,0,30000,active,2026-11-10,2027-01-03,0",     // vip_work renewed
	}, "\n")
	if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader: strings.NewReader(snap2),
		AsOf:   time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("import snap2: %v", err)
	}

	// Verify unassigned event exists in service_events but is excluded from report.
	var unassignedCnt int
	if err := db.QueryRow(`SELECT COUNT(1) FROM service_events WHERE cohort = 'unassigned'`).Scan(&unassignedCnt); err != nil {
		t.Fatalf("count unassigned service_events: %v", err)
	}
	if unassignedCnt != 1 {
		t.Fatalf("expected 1 unassigned service_event, got %d", unassignedCnt)
	}

	// Report at min_loss=100000: work has 2 (acc_01, acc_03), control has 1 (acc_02), vip_work has 1 (acc_05).
	repAll, err := reportSvc.BuildReport(ctx, report.Filter{WindowDays: 30, MinLossMinor: 100_000})
	if err != nil {
		t.Fatalf("BuildReport 100000: %v", err)
	}
	if repAll.Work.CustomersResolved != 2 || repAll.Work.Renewed != 2 || repAll.Work.RenewedRevenueMinor != 700_000 {
		t.Errorf("work mismatch at min_loss=100000: %+v", repAll.Work)
	}
	if repAll.Control.CustomersResolved != 1 || repAll.Control.Churned != 1 {
		t.Errorf("control mismatch at min_loss=100000: %+v", repAll.Control)
	}
	if repAll.VIPWork.CustomersResolved != 1 || repAll.VIPWork.Renewed != 1 || repAll.VIPWork.RenewedRevenueMinor != 3_000_000 {
		t.Errorf("vip_work mismatch at min_loss=100000: %+v", repAll.VIPWork)
	}

	// Unified min_loss=200000: queue and report exclude acc_03 (150000) consistently.
	repHigh, err := reportSvc.BuildReport(ctx, report.Filter{WindowDays: 30, MinLossMinor: 200_000})
	if err != nil {
		t.Fatalf("BuildReport 200000: %v", err)
	}
	qHigh, err := cohortSvc.ListQueue(ctx, cohort.QueueFilter{Tab: cohort.TabWork, MinLossMinor: 200_000})
	if err != nil {
		t.Fatalf("ListQueue 200000: %v", err)
	}
	// After snap2, acc_02 is cancelled (score_status='no_score'), so it moves exclusively to no_score
	// and is NOT duplicated in control: work (acc_01 + acc_05) = 2, control = 0, no_score (acc_02) = 1.
	if qHigh.TabCounts.Work != 2 || qHigh.TabCounts.Control != 0 || qHigh.TabCounts.NoScore != 1 {
		t.Errorf("queue tab counts mismatch after snap2 at min_loss=200000: %+v", qHigh.TabCounts)
	}
	if repHigh.Work.AssignedTotal != 1 || repHigh.Work.Renewed != 1 || repHigh.Control.AssignedTotal != 1 || repHigh.VIPWork.AssignedTotal != 1 {
		t.Errorf("report mismatch at min_loss=200000: work=%+v control=%+v vip=%+v", repHigh.Work, repHigh.Control, repHigh.VIPWork)
	}
}

func TestReport_OverdueSuspendedAndBothRenewalRates(t *testing.T) {
	// Source: docs/test-plan.md line 50 & FR-005.
	// In work: 2 assigned customers:
	//   - w1 renewed
	//   - w2 suspended with expires_at < as_of and NO event
	// => work: assigned_total=2, resolved=1, renewed=1, renewed/resolved=1.0, renewed/assigned=0.5, overdue_suspended=1.
	// In control: 1 assigned customer (c1 suspended overdue, NO event)
	// => control: assigned_total=1, resolved=0, overdue_suspended=1.
	ctx := context.Background()
	db := openTestDB(t)
	imp := ingest.NewImporter(db, ingest.Options{ControlPercent: 30, WindowDays: 30}, nil)
	t.Cleanup(imp.Close)
	reportSvc := report.NewService(db)

	snap1 := strings.Join([]string{
		"account_id,service_id,balance,price,status,created_at,expires_at,auto_prolong",
		"acc_01,srv_01,0,3000,active,2026-11-10,2026-12-03,0",    // score=75, loss=225000 (mid) -> work
		"acc_02,srv_02,0,3000,suspended,2025-01-01,2026-12-04,0", // score=95, loss=285000 (mid) -> control
		"acc_03,srv_03,0,3000,suspended,2025-01-01,2026-12-05,0", // score=83, loss=249000 (mid) -> work
	}, "\n")
	if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader: strings.NewReader(snap1),
		AsOf:   time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("import snap1: %v", err)
	}

	// Snapshot 2 on 2026-12-08: acc_01 renewed; acc_02 and acc_03 stay suspended past expires_at (no event).
	snap2 := strings.Join([]string{
		"account_id,service_id,balance,price,status,created_at,expires_at,auto_prolong",
		"acc_01,srv_01,0,3000,active,2026-11-10,2027-01-03,0",
		"acc_02,srv_02,0,3000,suspended,2025-01-01,2026-12-04,0",
		"acc_03,srv_03,0,3000,suspended,2025-01-01,2026-12-05,0",
	}, "\n")
	if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader: strings.NewReader(snap2),
		AsOf:   time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("import snap2: %v", err)
	}

	rep, err := reportSvc.BuildReport(ctx, report.Filter{WindowDays: 30})
	if err != nil {
		t.Fatalf("BuildReport: %v", err)
	}

	if rep.Work.AssignedTotal != 2 || rep.Work.CustomersResolved != 1 || rep.Work.Renewed != 1 {
		t.Fatalf("unexpected work counts: %+v", rep.Work)
	}
	if math.Abs(rep.Work.RenewedOfResolvedRate-1.0) > 1e-9 {
		t.Errorf("work renewed/resolved = %v, want 1.0", rep.Work.RenewedOfResolvedRate)
	}
	if math.Abs(rep.Work.RenewedOfAssignedRate-0.5) > 1e-9 {
		t.Errorf("work renewed/assigned = %v, want 0.5", rep.Work.RenewedOfAssignedRate)
	}
	if rep.Work.OverdueSuspendedCustomers != 1 || rep.Work.OverdueSuspendedServices != 1 {
		t.Errorf("work overdue suspended = (%d cust, %d svc), want (1, 1)", rep.Work.OverdueSuspendedCustomers, rep.Work.OverdueSuspendedServices)
	}
	if rep.Control.AssignedTotal != 1 || rep.Control.CustomersResolved != 0 ||
		rep.Control.OverdueSuspendedCustomers != 1 || rep.Control.OverdueSuspendedServices != 1 {
		t.Errorf("control overdue suspended mismatch: %+v", rep.Control)
	}
}

func TestReport_LowSampleThreshold20_And100ZeroMode(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	// 50/50 split with 40 customers => 20 work + 20 control resolved => LowSampleWarning must become false!
	imp := ingest.NewImporter(db, ingest.Options{ControlPercent: 50, WindowDays: 30}, nil)
	t.Cleanup(imp.Close)
	reportSvc := report.NewService(db)

	var b1, b2 strings.Builder
	b1.WriteString("account_id,service_id,balance,price,status,created_at,expires_at,auto_prolong\n")
	b2.WriteString("account_id,service_id,balance,price,status,created_at,expires_at,auto_prolong\n")
	for i := 1; i <= 40; i++ {
		fmt.Fprintf(&b1, "acc_%03d,srv_%03d,0,3000,active,2026-11-10,2026-12-03,0\n", i, i)
		fmt.Fprintf(&b2, "acc_%03d,srv_%03d,0,3000,active,2026-11-10,2027-01-03,0\n", i, i)
	}

	if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader: strings.NewReader(b1.String()),
		AsOf:   time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("import snap1: %v", err)
	}
	if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader: strings.NewReader(b2.String()),
		AsOf:   time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("import snap2: %v", err)
	}

	rep, err := reportSvc.BuildReport(ctx, report.Filter{WindowDays: 30})
	if err != nil {
		t.Fatalf("BuildReport: %v", err)
	}
	if rep.Work.CustomersResolved != 20 || rep.Control.CustomersResolved != 20 {
		t.Fatalf("expected 20/20 resolved, got %d/%d", rep.Work.CustomersResolved, rep.Control.CustomersResolved)
	}
	if rep.LowSampleWarning {
		t.Fatalf("expected LowSampleWarning=false at 20/20 resolved, got true (%q)", rep.LowSampleReason)
	}

	// In 100/0 mode (NoControlMode=true), LowSampleWarning must remain true.
	rep100, err := reportSvc.BuildReport(ctx, report.Filter{WindowDays: 30, NoControlMode: true})
	if err != nil {
		t.Fatalf("BuildReport 100/0: %v", err)
	}
	if !rep100.LowSampleWarning {
		t.Fatalf("expected LowSampleWarning=true when NoControlMode=true")
	}
}

func TestReport_Window30_60_90_Days(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	imp := ingest.NewImporter(db, ingest.Options{ControlPercent: 30, WindowDays: 30}, nil)
	t.Cleanup(imp.Close)
	reportSvc := report.NewService(db)

	// Event 1 happens on 2026-10-20 (49 days before latest snapshot 2026-12-08).
	snapOct1 := strings.Join([]string{
		"account_id,service_id,balance,price,status,created_at,expires_at,auto_prolong",
		"acc_old,srv_old,0,4000,active,2026-09-20,2026-10-18,0",
	}, "\n")
	snapOct2 := strings.Join([]string{
		"account_id,service_id,balance,price,status,created_at,expires_at,auto_prolong",
		"acc_old,srv_old,0,4000,active,2026-09-20,2026-11-18,0",
	}, "\n")
	// Snapshot on 2026-12-08 advances latest as_of without new events on acc_old.
	snapDec := strings.Join([]string{
		"account_id,service_id,balance,price,status,created_at,expires_at,auto_prolong",
		"acc_old,srv_old,0,4000,active,2026-09-20,2026-11-18,0",
	}, "\n")

	if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader: strings.NewReader(snapOct1),
		AsOf:   time.Date(2026, 10, 15, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("import oct1: %v", err)
	}
	if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader: strings.NewReader(snapOct2),
		AsOf:   time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("import oct2: %v", err)
	}
	if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader: strings.NewReader(snapDec),
		AsOf:   time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("import dec: %v", err)
	}

	rep30, err := reportSvc.BuildReport(ctx, report.Filter{WindowDays: 30})
	if err != nil {
		t.Fatalf("BuildReport 30: %v", err)
	}
	if rep30.Work.CustomersResolved != 0 {
		t.Errorf("30d window should not include 49-day-old event, got %+v", rep30.Work)
	}

	rep60, err := reportSvc.BuildReport(ctx, report.Filter{WindowDays: 60})
	if err != nil {
		t.Fatalf("BuildReport 60: %v", err)
	}
	if rep60.Work.CustomersResolved != 1 || rep60.Work.Renewed != 1 {
		t.Errorf("60d window should include 49-day-old event, got %+v", rep60.Work)
	}

	rep90, err := reportSvc.BuildReport(ctx, report.Filter{WindowDays: 90})
	if err != nil {
		t.Fatalf("BuildReport 90: %v", err)
	}
	if rep90.Work.CustomersResolved != 1 || rep90.Work.Renewed != 1 {
		t.Errorf("90d window should include 49-day-old event, got %+v", rep90.Work)
	}
}

func TestReport_Month2_OldAssignmentsExcludedFromAssignedTotalAndOverdueSuspended(t *testing.T) {
	// Source: code review Critical #2 — assignments started before [latestAsOf - windowDays, latestAsOf]
	// must NOT pollute AssignedTotal or OverdueSuspended in the 2nd month 30-day report even when
	// their window_end_at overlapped the 30-day window start.
	t.Run("resolved month-1 assignment excluded from 30d AssignedTotal", func(t *testing.T) {
		ctx := context.Background()
		db := openTestDB(t)
		imp := ingest.NewImporter(db, ingest.Options{ControlPercent: 0, WindowDays: 30}, nil)
		t.Cleanup(imp.Close)
		reportSvc := report.NewService(db)

		// Oct 15: acc_old assigned work (window [2026-10-15, 2026-11-14]).
		snapOct1 := strings.Join([]string{
			"account_id,service_id,balance,price,status,created_at,expires_at,auto_prolong",
			"acc_old,srv_old,0,4000,active,2026-09-20,2026-10-18,0",
		}, "\n")
		// Oct 20: acc_old renews to 2027-01-18 and tops up balance (low risk in Dec, no Dec re-assignment).
		snapOct2 := strings.Join([]string{
			"account_id,service_id,balance,price,status,created_at,expires_at,auto_prolong",
			"acc_old,srv_old,4000,4000,active,2026-09-20,2027-01-18,1",
		}, "\n")
		// Dec 8: advances latest as_of to 2026-12-08 (30d window = [2026-11-08, 2026-12-08]).
		// Note: Oct 15 assignment's window_end_at (2026-11-14) >= 2026-11-08, yet window_start_at < 2026-11-08!
		snapDec := snapOct2

		if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
			Reader: strings.NewReader(snapOct1),
			AsOf:   time.Date(2026, 10, 15, 0, 0, 0, 0, time.UTC),
		}); err != nil {
			t.Fatalf("import oct1: %v", err)
		}
		if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
			Reader: strings.NewReader(snapOct2),
			AsOf:   time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC),
		}); err != nil {
			t.Fatalf("import oct2: %v", err)
		}
		if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
			Reader: strings.NewReader(snapDec),
			AsOf:   time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC),
		}); err != nil {
			t.Fatalf("import dec: %v", err)
		}

		rep30, err := reportSvc.BuildReport(ctx, report.Filter{WindowDays: 30})
		if err != nil {
			t.Fatalf("BuildReport 30: %v", err)
		}
		if rep30.Work.AssignedTotal != 0 || rep30.Work.CustomersResolved != 0 || rep30.Work.OverdueSuspendedCustomers != 0 {
			t.Fatalf("30d report polluted by month-1 assignment: %+v", rep30.Work)
		}

		rep60, err := reportSvc.BuildReport(ctx, report.Filter{WindowDays: 60})
		if err != nil {
			t.Fatalf("BuildReport 60: %v", err)
		}
		if rep60.Work.AssignedTotal != 1 || rep60.Work.CustomersResolved != 1 || rep60.Work.Renewed != 1 {
			t.Fatalf("60d report should contain month-1 assignment and renewal: %+v", rep60.Work)
		}
	})

	t.Run("overdue suspended month-1 assignment excluded from month-2 30d OverdueSuspended and AssignedTotal", func(t *testing.T) {
		ctx := context.Background()
		db := openTestDB(t)
		// MinLossMinor=100_000 (1000 RUB) so downgraded suspended service on Nov 20 doesn't create a new assignment.
		imp := ingest.NewImporter(db, ingest.Options{ControlPercent: 0, MinLossMinor: 100_000, WindowDays: 30}, nil)
		t.Cleanup(imp.Close)
		reportSvc := report.NewService(db)

		// Oct 15: acc_m1_susp enters work (loss=380_000 >= 100_000, window [2026-10-15, 2026-11-14]) and stays suspended overdue.
		snapOct := strings.Join([]string{
			"account_id,service_id,balance,price,status,created_at,expires_at,auto_prolong",
			"acc_m1_susp,srv_m1,0,4000,suspended,2025-01-01,2026-10-18,0",
		}, "\n")
		// Nov 20: month-2 customer acc_m2 enters work; acc_m1_susp remains suspended overdue (price=500 -> loss < 100_000, no new assignment).
		snapNov1 := strings.Join([]string{
			"account_id,service_id,balance,price,status,created_at,expires_at,auto_prolong",
			"acc_m1_susp,srv_m1,0,500,suspended,2025-01-01,2026-10-18,0",
			"acc_m2,srv_m2,0,4000,active,2026-11-01,2026-11-22,0",
		}, "\n")
		// Nov 27: acc_m2 renews; 30d window = [2026-10-28, 2026-11-27] (overlaps Oct 15..Nov 14 end date!).
		snapNov2 := strings.Join([]string{
			"account_id,service_id,balance,price,status,created_at,expires_at,auto_prolong",
			"acc_m1_susp,srv_m1,0,500,suspended,2025-01-01,2026-10-18,0",
			"acc_m2,srv_m2,0,4000,active,2026-11-01,2026-12-22,0",
		}, "\n")

		if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
			Reader: strings.NewReader(snapOct),
			AsOf:   time.Date(2026, 10, 15, 0, 0, 0, 0, time.UTC),
		}); err != nil {
			t.Fatalf("import oct: %v", err)
		}
		if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
			Reader: strings.NewReader(snapNov1),
			AsOf:   time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC),
		}); err != nil {
			t.Fatalf("import nov1: %v", err)
		}
		if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
			Reader: strings.NewReader(snapNov2),
			AsOf:   time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC),
		}); err != nil {
			t.Fatalf("import nov2: %v", err)
		}

		rep30, err := reportSvc.BuildReport(ctx, report.Filter{WindowDays: 30, MinLossMinor: 100_000})
		if err != nil {
			t.Fatalf("BuildReport 30: %v", err)
		}
		if rep30.Work.AssignedTotal != 1 || rep30.Work.Renewed != 1 ||
			rep30.Work.OverdueSuspendedCustomers != 0 || rep30.Work.OverdueSuspendedServices != 0 {
			t.Fatalf("month-2 30d report polluted by month-1 overdue suspended assignment: %+v", rep30.Work)
		}
		if math.Abs(rep30.Work.RenewedOfAssignedRate-1.0) > 1e-9 {
			t.Errorf("month-2 30d renewed/assigned = %v, want 1.0", rep30.Work.RenewedOfAssignedRate)
		}

		rep60, err := reportSvc.BuildReport(ctx, report.Filter{WindowDays: 60, MinLossMinor: 100_000})
		if err != nil {
			t.Fatalf("BuildReport 60: %v", err)
		}
		if rep60.Work.AssignedTotal != 2 || rep60.Work.Renewed != 1 ||
			rep60.Work.OverdueSuspendedCustomers != 1 || rep60.Work.OverdueSuspendedServices != 1 {
			t.Fatalf("60d report should include both month-1 overdue suspended and month-2 renewed: %+v", rep60.Work)
		}
	})
}
