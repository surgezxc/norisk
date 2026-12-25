package web

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"norisk/internal/backtest"
	"norisk/internal/cohort"
	"norisk/internal/config"
	"norisk/internal/domain"
	"norisk/internal/ingest"
	"norisk/internal/report"
	"norisk/internal/storage"
	webassets "norisk/web"
)

func TestEmbeddedDemoDatasetProfiles(t *testing.T) {
	ctx := context.Background()
	raw1, err := webassets.FS.ReadFile("demo/snapshot_1.csv")
	if err != nil {
		t.Fatalf("read demo/snapshot_1.csv: %v", err)
	}
	raw2, err := webassets.FS.ReadFile("demo/snapshot_2.csv")
	if err != nil {
		t.Fatalf("read demo/snapshot_2.csv: %v", err)
	}

	t.Run("70/30 mode meets volume and >=20 control outcomes without low-sample warning", func(t *testing.T) {
		db, err := storage.OpenInMemory(ctx)
		if err != nil {
			t.Fatalf("OpenInMemory: %v", err)
		}
		defer func() { _ = db.Close() }()

		imp := ingest.NewImporter(db, ingest.Options{
			ControlPercent: 30,
			WindowDays:     30,
			Currency:       domain.DefaultCurrency,
		}, nil)
		defer imp.Close()

		res1, err := imp.ImportCSV(ctx, ingest.ImportRequest{
			Reader:    bytes.NewReader(raw1),
			Source:    domain.RunSourceDemo,
			AsOf:      time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
			PriceUnit: domain.PriceUnitRub,
		})
		if err != nil {
			t.Fatalf("ImportCSV snap1: %v", err)
		}

		cohortSvc := cohort.NewService(db)
		qWork, err := cohortSvc.ListQueue(ctx, cohort.QueueFilter{Tab: cohort.TabWork, Page: 1, PageSize: cohort.DefaultPageSize})
		if err != nil {
			t.Fatalf("ListQueue work: %v", err)
		}
		t.Logf("70/30 snap1: total=%d scored=%d no_score=%d work=%d control=%d low_risk=%d pages=%d",
			res1.AccountsTotal, res1.ScoredCount, res1.NoScoreCount,
			qWork.TabCounts.Work, qWork.TabCounts.Control, qWork.TabCounts.LowRisk, qWork.TotalPages)

		if res1.AccountsTotal < 165 || res1.AccountsTotal > 175 {
			t.Errorf("AccountsTotal = %d, want in [165..175]", res1.AccountsTotal)
		}
		if res1.NoScoreCount < 4 || res1.NoScoreCount > 6 {
			t.Errorf("NoScoreCount = %d, want in [4..6]", res1.NoScoreCount)
		}
		if qWork.TabCounts.Work < 50 {
			t.Errorf("Work count = %d, want >= 50 (so pagination works)", qWork.TabCounts.Work)
		}
		if qWork.TotalPages < 2 {
			t.Errorf("TotalPages = %d, want >= 2", qWork.TotalPages)
		}
		if qWork.TabCounts.Control < 21 || qWork.TabCounts.Control > 25 {
			t.Errorf("Control count = %d, want in [21..25]", qWork.TabCounts.Control)
		}
		if len(qWork.Items) < 2 || qWork.Items[0].ExternalID != "demo_001" || qWork.Items[1].ExternalID != "demo_002" {
			t.Errorf("expected demo_001 and demo_002 at top of work queue, got %v / %v",
				qWork.Items[0].ExternalID, qWork.Items[1].ExternalID)
		}

		res2, err := imp.ImportCSV(ctx, ingest.ImportRequest{
			Reader:    bytes.NewReader(raw2),
			Source:    domain.RunSourceDemo,
			AsOf:      time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC),
			PriceUnit: domain.PriceUnitRub,
		})
		if err != nil {
			t.Fatalf("ImportCSV snap2: %v", err)
		}
		if res2.Status != domain.RunStatusCompleted {
			t.Fatalf("snap2 status = %q, want completed (missing=%d)", res2.Status, res2.MissingActiveCount)
		}

		qWork2, err := cohortSvc.ListQueue(ctx, cohort.QueueFilter{Tab: cohort.TabWork, Page: 1, PageSize: cohort.DefaultPageSize})
		if err != nil {
			t.Fatalf("ListQueue work after snap2: %v", err)
		}
		if qWork2.TabCounts.NoScore != 28 || qWork2.TabCounts.LowRisk != 88 || qWork2.TabCounts.Work+qWork2.TabCounts.Control != 54 {
			t.Errorf("70/30 snap2 queue counts = %+v, want work+control=54 low_risk=88 no_score=28", qWork2.TabCounts)
		}
		if len(qWork2.Items) == 0 {
			t.Fatalf("expected non-empty 70/30 work queue after snap2")
		}
		detail, err := cohortSvc.GetCustomerDetail(ctx, qWork2.Items[0].AccountID, 0)
		if err != nil || !detail.CanAct {
			t.Fatalf("GetCustomerDetail after snap2 failed: err=%v detail=%+v", err, detail)
		}
		if _, err := cohortSvc.RecordAction(ctx, cohort.ActionRequest{
			AccountID:  qWork2.Items[0].AccountID,
			OperatorID: "Оператор",
			Status:     domain.ContactStatusContacted,
		}); err != nil {
			t.Fatalf("RecordAction after snap2 failed: %v", err)
		}

		repSvc := report.NewService(db)
		rep, err := repSvc.BuildReport(ctx, report.Filter{WindowDays: 30, NoControlMode: false})
		if err != nil {
			t.Fatalf("BuildReport: %v", err)
		}
		t.Logf("70/30 report: work=(assigned=%d resolved=%d renewed=%d churned=%d mixed=%d rate=%.1f%% rev=%d) control=(assigned=%d resolved=%d renewed=%d churned=%d mixed=%d rate=%.1f%% rev=%d) lowSample=%v",
			rep.Work.AssignedTotal, rep.Work.CustomersResolved, rep.Work.Renewed, rep.Work.Churned, rep.Work.Mixed, rep.Work.RenewedOfResolvedRate*100, rep.Work.RenewedRevenueMinor,
			rep.Control.AssignedTotal, rep.Control.CustomersResolved, rep.Control.Renewed, rep.Control.Churned, rep.Control.Mixed, rep.Control.RenewedOfResolvedRate*100, rep.Control.RenewedRevenueMinor,
			rep.LowSampleWarning)

		if rep.Control.CustomersResolved < 20 {
			t.Errorf("Control resolved = %d, want >= 20", rep.Control.CustomersResolved)
		}
		if rep.Work.CustomersResolved < 45 {
			t.Errorf("Work resolved = %d, want >= 45", rep.Work.CustomersResolved)
		}
		if rep.LowSampleWarning {
			t.Errorf("expected LowSampleWarning=false, got true (%q)", rep.LowSampleReason)
		}
		if rep.Work.RenewedOfResolvedRate-rep.Control.RenewedOfResolvedRate < 0.06 {
			t.Errorf("expected work lift >= +6pp: work=%.3f control=%.3f", rep.Work.RenewedOfResolvedRate, rep.Control.RenewedOfResolvedRate)
		}
	})

	t.Run("100/0 mode puts all high-risk accounts into work", func(t *testing.T) {
		db, err := storage.OpenInMemory(ctx)
		if err != nil {
			t.Fatalf("OpenInMemory: %v", err)
		}
		defer func() { _ = db.Close() }()

		imp := ingest.NewImporter(db, ingest.Options{
			ControlPercent: 0,
			WindowDays:     30,
			Currency:       domain.DefaultCurrency,
		}, nil)
		defer imp.Close()

		zero := 0
		if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
			Reader:         bytes.NewReader(raw1),
			Source:         domain.RunSourceDemo,
			AsOf:           time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
			PriceUnit:      domain.PriceUnitRub,
			ControlPercent: &zero,
		}); err != nil {
			t.Fatalf("ImportCSV snap1: %v", err)
		}

		cohortSvc := cohort.NewService(db)
		qWork, err := cohortSvc.ListQueue(ctx, cohort.QueueFilter{Tab: cohort.TabWork, Page: 1, PageSize: cohort.DefaultPageSize})
		if err != nil {
			t.Fatalf("ListQueue work: %v", err)
		}
		if qWork.TabCounts.Control != 0 {
			t.Errorf("Control count = %d, want 0 in 100/0 mode", qWork.TabCounts.Control)
		}
		if qWork.TabCounts.Work < 72 || qWork.TabCounts.Work > 76 {
			t.Errorf("Work count = %d, want in [72..76]", qWork.TabCounts.Work)
		}

		if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
			Reader:    bytes.NewReader(raw2),
			Source:    domain.RunSourceDemo,
			AsOf:      time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC),
			PriceUnit: domain.PriceUnitRub,
		}); err != nil {
			t.Fatalf("ImportCSV snap2: %v", err)
		}

		qWork2All, err := cohortSvc.ListQueue(ctx, cohort.QueueFilter{Tab: cohort.TabWork, Page: 1, PageSize: cohort.DefaultPageSize})
		if err != nil {
			t.Fatalf("ListQueue work after snap2 (100/0): %v", err)
		}
		if qWork2All.TabCounts.Work != 54 || qWork2All.TabCounts.Control != 0 || qWork2All.TabCounts.LowRisk != 88 || qWork2All.TabCounts.NoScore != 28 {
			t.Errorf("100/0 snap2 queue counts = %+v, want work=54 control=0 low_risk=88 no_score=28", qWork2All.TabCounts)
		}
		if qWork2All.TotalPages != 2 || len(qWork2All.Items) != 50 {
			t.Errorf("100/0 snap2 pagination: pages=%d items=%d, want 2 and 50", qWork2All.TotalPages, len(qWork2All.Items))
		}

		repSvc := report.NewService(db)
		rep, err := repSvc.BuildReport(ctx, report.Filter{WindowDays: 30, NoControlMode: true})
		if err != nil {
			t.Fatalf("BuildReport: %v", err)
		}
		t.Logf("100/0 report: work=(assigned=%d resolved=%d renewed=%d churned=%d mixed=%d rate=%.1f%% rev=%d)",
			rep.Work.AssignedTotal, rep.Work.CustomersResolved, rep.Work.Renewed, rep.Work.Churned, rep.Work.Mixed, rep.Work.RenewedOfResolvedRate*100, rep.Work.RenewedRevenueMinor)
		if rep.Control.AssignedTotal != 0 || rep.Work.CustomersResolved < 65 {
			t.Errorf("unexpected 100/0 report: work=%+v control=%+v", rep.Work, rep.Control)
		}
	})
}

func TestDemoSeedManagerActionsBreakdown(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name           string
		controlPercent int
		wantWorkDay1   int
	}{
		{name: "70/30", controlPercent: 30, wantWorkDay1: 51},
		{name: "100/0", controlPercent: 0, wantWorkDay1: 74},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := storage.OpenInMemory(ctx)
			if err != nil {
				t.Fatalf("OpenInMemory: %v", err)
			}
			defer func() { _ = db.Close() }()

			srv, err := NewServer(config.Config{
				Addr:           ":8080",
				DBPath:         ":memory:",
				DemoMode:       true,
				PublicLanding:  true,
				DemoAutoSeed:   true,
				ControlPercent: tc.controlPercent,
				WindowDays:     30,
			}, db, nil)
			if err != nil {
				t.Fatalf("NewServer: %v", err)
			}
			defer srv.Close()

			sbID, err := srv.sandboxes.CreateSandbox(templateNameForDemo(true, tc.controlPercent))
			if err != nil {
				t.Fatalf("CreateSandbox: %v", err)
			}
			sbDB, release, err := srv.sandboxes.AcquireDB(ctx, sbID)
			if err != nil {
				t.Fatalf("AcquireDB: %v", err)
			}
			defer release()

			qDay1, err := srv.cohortForDB(sbDB).ListQueue(ctx, cohort.QueueFilter{Tab: cohort.TabWork, Page: 1, PageSize: cohort.MaxPageSize})
			if err != nil {
				t.Fatalf("ListQueue Day 1: %v", err)
			}
			if qDay1.TabCounts.Work != tc.wantWorkDay1 {
				t.Fatalf("Day 1 work count = %d, want %d", qDay1.TabCounts.Work, tc.wantWorkDay1)
			}
			reducedDay1 := 0
			for _, it := range qDay1.Items {
				if it.RiskScore != nil && *it.RiskScore < 40 {
					reducedDay1++
				}
			}
			if reducedDay1 != 0 {
				t.Fatalf("Day 1 reduced (<40) count = %d, want 0", reducedDay1)
			}

			srv.demoSeedMu.Lock()
			adv, _, err := srv.advanceDemoToDay8DB(ctx, sbDB, "test-advance")
			srv.demoSeedMu.Unlock()
			if err != nil || !adv {
				t.Fatalf("advanceDemoToDay8: adv=%v err=%v", adv, err)
			}

			var ctrlActions int
			if err := sbDB.QueryRow(`
				SELECT COUNT(1) FROM action_logs al
				JOIN work_assignments wa ON wa.id = al.assignment_id
				WHERE wa.cohort = 'control'
			`).Scan(&ctrlActions); err != nil {
				t.Fatalf("query control action_logs: %v", err)
			}
			if ctrlActions != 0 {
				t.Fatalf("control action_logs = %d, want 0", ctrlActions)
			}

			rep, err := srv.reportForDB(sbDB).BuildReport(ctx, report.Filter{WindowDays: 30, NoControlMode: tc.controlPercent == 0})
			if err != nil {
				t.Fatalf("BuildReport: %v", err)
			}
			wb := rep.WorkBreakdown
			t.Logf("%s breakdown: Contacted(assigned=%d resolved=%d renewed=%d churned=%d mixed=%d rate=%.1f%% rev=%d) Skipped(assigned=%d resolved=%d renewed=%d churned=%d mixed=%d rate=%.1f%% rev=%d) NoAction(assigned=%d resolved=%d renewed=%d churned=%d mixed=%d rate=%.1f%% rev=%d)",
				tc.name,
				wb.Contacted.AssignedTotal, wb.Contacted.CustomersResolved, wb.Contacted.Renewed, wb.Contacted.Churned, wb.Contacted.Mixed, wb.Contacted.RenewedOfResolvedRate*100, wb.Contacted.RenewedRevenueMinor,
				wb.Skipped.AssignedTotal, wb.Skipped.CustomersResolved, wb.Skipped.Renewed, wb.Skipped.Churned, wb.Skipped.Mixed, wb.Skipped.RenewedOfResolvedRate*100, wb.Skipped.RenewedRevenueMinor,
				wb.NoAction.AssignedTotal, wb.NoAction.CustomersResolved, wb.NoAction.Renewed, wb.NoAction.Churned, wb.NoAction.Mixed, wb.NoAction.RenewedOfResolvedRate*100, wb.NoAction.RenewedRevenueMinor,
			)
			if wb.Contacted.CustomersResolved == 0 || wb.Skipped.CustomersResolved == 0 || wb.NoAction.CustomersResolved == 0 {
				t.Fatalf("expected all 3 breakdown buckets populated: %+v", wb)
			}
			if wb.Contacted.RenewedOfResolvedRate <= wb.NoAction.RenewedOfResolvedRate {
				t.Fatalf("expected Contacted rate (%.3f) > NoAction rate (%.3f)",
					wb.Contacted.RenewedOfResolvedRate, wb.NoAction.RenewedOfResolvedRate)
			}
			if len(rep.ReasonBreakdown) < 3 {
				t.Fatalf("expected >= 3 ReasonBreakdown rows in demo Day 8 report, got %d: %+v", len(rep.ReasonBreakdown), rep.ReasonBreakdown)
			}
		})
	}
}

func TestDemoDatasetBacktestPassesSpecLift(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	raw1, err := webassets.FS.ReadFile("demo/snapshot_1.csv")
	if err != nil {
		t.Fatalf("read demo/snapshot_1.csv: %v", err)
	}
	raw2, err := webassets.FS.ReadFile("demo/snapshot_2.csv")
	if err != nil {
		t.Fatalf("read demo/snapshot_2.csv: %v", err)
	}
	p1 := filepath.Join(tmpDir, "snapshot_1.csv")
	p2 := filepath.Join(tmpDir, "snapshot_2.csv")
	if err := os.WriteFile(p1, raw1, 0o600); err != nil {
		t.Fatalf("write p1: %v", err)
	}
	if err := os.WriteFile(p2, raw2, 0o600); err != nil {
		t.Fatalf("write p2: %v", err)
	}

	specs := []backtest.SnapshotSpec{
		{Path: p1, AsOf: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)},
		{Path: p2, AsOf: time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)},
	}

	balRes, err := backtest.Run(ctx, backtest.Options{
		Snapshots:     specs,
		PriceUnit:     domain.PriceUnitRub,
		ScoringPreset: domain.PresetBalanced,
	})
	if err != nil {
		t.Fatalf("backtest balanced: %v", err)
	}
	if balRes.All.Lift == nil || *balRes.All.Lift < 1.50 {
		t.Fatalf("balanced All Lift = %v, want >= 1.50", balRes.All.Lift)
	}
	if balRes.ActiveOnly.Lift == nil || *balRes.ActiveOnly.Lift < 1.50 {
		t.Fatalf("balanced Active Lift = %v, want >= 1.50", balRes.ActiveOnly.Lift)
	}
	bins := make(map[string]backtest.ScoreBin, len(balRes.ScoreBins))
	for _, b := range balRes.ScoreBins {
		bins[b.Label] = b
	}
	b0 := bins["0-39"].ActualChurnRate
	b55 := bins["55-69"].ActualChurnRate
	b70 := bins["70-84"].ActualChurnRate
	b85 := bins["85-100"].ActualChurnRate
	if !(b0 < b55 && b55 < b70 && b70 <= b85) {
		t.Fatalf("non-monotonic calibration: 0-39=%.4f 55-69=%.4f 70-84=%.4f 85-100=%.4f", b0, b55, b70, b85)
	}

	stRes, err := backtest.Run(ctx, backtest.Options{
		Snapshots:     specs,
		PriceUnit:     domain.PriceUnitRub,
		ScoringPreset: domain.PresetStatus,
	})
	if err != nil {
		t.Fatalf("backtest status: %v", err)
	}
	if stRes.ActiveOnly.Lift == nil || *stRes.ActiveOnly.Lift <= 0 {
		t.Fatalf("status Active Lift = %v, want non-nil > 0", stRes.ActiveOnly.Lift)
	}
}
