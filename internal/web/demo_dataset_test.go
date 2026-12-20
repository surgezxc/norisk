package web

import (
	"bytes"
	"context"
	"testing"
	"time"

	"norisk/internal/cohort"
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
		if rep.Work.RenewedOfResolvedRate <= rep.Control.RenewedOfResolvedRate {
			t.Errorf("expected positive work lift: work=%.3f control=%.3f", rep.Work.RenewedOfResolvedRate, rep.Control.RenewedOfResolvedRate)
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
