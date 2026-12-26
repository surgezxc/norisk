package report_test

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"norisk/internal/cohort"
	"norisk/internal/domain"
	"norisk/internal/ingest"
	"norisk/internal/report"
)

func TestPortfolioRisk_MRRConversion_Filtering_AndBuckets(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)

	// Insert via real importer + verify SQL filtering for deleted/cancelled/zero price/erased.
	imp := ingest.NewImporter(db, ingest.Options{
		ControlPercent: 30,
		MinLossMinor:   0,
		VIPLossMinor:   1_000_000,
		WindowDays:     30,
	}, nil)
	t.Cleanup(imp.Close)

	// Snapshot with multiple payment terms, statuses, zero price, empty plan_name, and high/low scores.
	// as_of = 2026-12-01
	csvData := strings.Join([]string{
		"account_id,service_id,display_name,email,balance,plan_name,price,payment_term,status,created_at,expires_at,auto_prolong",
		// Plan A (month, high risk >= 70): balance=-100, expires in 2d, auto=0 -> score >= 70
		"acc_a1,srv_a1,Client A1,a1@test.invalid,-100,Plan-Month-High,1000.00,month,active,2026-11-15,2026-12-03,0",
		// Plan B (quarter 3000/3 = 1000 MRR, half_year 6000/6 = 1000 MRR, year 12000/12 = 1000 MRR, week 700/7*30 = 3000 MRR)
		"acc_b1,srv_b1,Client B1,b1@test.invalid,5000,Plan-Terms,3000.00,quarter,active,2025-01-01,2027-02-01,1",
		"acc_b2,srv_b2,Client B2,b2@test.invalid,5000,Plan-Terms,6000.00,half_year,active,2025-01-01,2027-02-01,1",
		"acc_b3,srv_b3,Client B3,b3@test.invalid,5000,Plan-Terms,12000.00,year,active,2025-01-01,2027-02-01,1",
		"acc_b4,srv_b4,Client B4,b4@test.invalid,5000,Plan-Terms,700.00,week,active,2025-01-01,2027-02-01,1",
		// Plan C: 1000 MRR suspended high-risk + 1000 MRR active low-risk -> 50% share ("high")
		"acc_c1,srv_c1,Client C1,c1@test.invalid,-200,Plan-Mixed,1000.00,month,suspended,2026-11-15,2026-12-02,0",
		"acc_c2,srv_c2,Client C2,c2@test.invalid,5000,Plan-Mixed,1000.00,month,active,2025-01-01,2027-02-01,1",
		// Cancelled and deleted services must be excluded
		"acc_del,srv_del,Client Del,del@test.invalid,0,Plan-Cancelled,9999.00,month,cancelled,2025-01-01,2026-12-10,0",
		"acc_del2,srv_del2,Client Del2,del2@test.invalid,0,Plan-Deleted,9999.00,month,deleted,2025-01-01,2026-12-10,0",
		// Zero-price service must be excluded
		"acc_free,srv_free,Client Free,free@test.invalid,0,Shared S,0.00,month,active,2025-01-01,2027-01-01,1",
		// Empty / whitespace plan_name -> "Без тарифа" (non-clickable)
		"acc_empty,srv_empty,Client Empty,e@test.invalid,5000,   ,1500.00,month,active,2025-01-01,2027-01-01,1",
		// Account to be erased -> must be excluded after EraseAccount
		"acc_erased,srv_erased,Client Erased,er@test.invalid,-100,Plan-Erased,8000.00,month,active,2026-11-15,2026-12-03,0",
		// Account with missing optional fields -> no_score on service (service_score IS NULL)
		"acc_ns,srv_ns,Client NS,ns@test.invalid,,Plan-NoScore,2500.00,month,active,,2026-12-10,",
	}, "\n")

	if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader: strings.NewReader(csvData),
		AsOf:   time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("ImportCSV: %v", err)
	}

	// Force srv_ns into explicit no_score state (service_score IS NULL, expected_loss_minor IS NULL)
	// and assert the DB precondition before calling BuildReport.
	resNS, err := db.ExecContext(ctx, `UPDATE services SET service_score = NULL, expected_loss_minor = NULL WHERE external_id = 'srv_ns'`)
	if err != nil {
		t.Fatalf("clear srv_ns score: %v", err)
	}
	if affected, _ := resNS.RowsAffected(); affected != 1 {
		t.Fatalf("expected 1 row updated for srv_ns, got %d", affected)
	}
	var nsScore, nsLoss sql.NullInt64
	if err := db.QueryRowContext(ctx, `SELECT service_score, expected_loss_minor FROM services WHERE external_id = 'srv_ns'`).Scan(&nsScore, &nsLoss); err != nil {
		t.Fatalf("verify srv_ns precondition: %v", err)
	}
	if nsScore.Valid || nsLoss.Valid {
		t.Fatalf("precondition failed: srv_ns must have NULL score and loss, got score=%+v loss=%+v", nsScore, nsLoss)
	}

	// Erase acc_erased under 152-FZ.
	var erasedID int64
	if err := db.QueryRow(`SELECT id FROM accounts WHERE external_id = 'acc_erased'`).Scan(&erasedID); err != nil {
		t.Fatalf("lookup acc_erased: %v", err)
	}
	cohortSvc := cohort.NewService(db)
	if err := cohortSvc.EraseAccount(ctx, erasedID); err != nil {
		t.Fatalf("EraseAccount: %v", err)
	}

	rep, err := report.NewService(db).BuildReport(ctx, report.Filter{WindowDays: 30})
	if err != nil {
		t.Fatalf("BuildReport: %v", err)
	}
	if !rep.PortfolioRisk.HasData {
		t.Fatalf("expected PortfolioRisk.HasData=true")
	}

	byName := make(map[string]report.PortfolioPlanTile, len(rep.PortfolioRisk.Items))
	for _, it := range rep.PortfolioRisk.Items {
		byName[it.PlanName] = it
	}

	for _, excluded := range []string{"Plan-Cancelled", "Plan-Deleted", "Shared S", "Plan-Erased"} {
		if _, ok := byName[excluded]; ok {
			t.Errorf("plan %q must be excluded from portfolio risk map", excluded)
		}
	}

	// Plan-Terms: 1000 + 1000 + 1000 + 3000 = 6000 RUB = 600_000 minor
	terms, ok := byName["Plan-Terms"]
	if !ok {
		t.Fatalf("missing Plan-Terms")
	}
	if terms.TotalMRRMinor != 600_000 {
		t.Errorf("Plan-Terms TotalMRRMinor = %d, want 600000", terms.TotalMRRMinor)
	}
	if terms.HighRiskMRRMinor != 0 || terms.HighRiskSharePct != 0 || terms.RiskLevel != report.RiskLevelLow {
		t.Errorf("Plan-Terms unexpected risk: %+v", terms)
	}
	if terms.TotalCustomers != 4 || terms.AtRiskCustomers != 0 {
		t.Errorf("Plan-Terms customers = %d/%d, want 0/4", terms.AtRiskCustomers, terms.TotalCustomers)
	}

	// Plan-Mixed: 1000 high risk + 1000 low risk = 200_000 MRR, 50% -> RiskLevelHigh
	mixed, ok := byName["Plan-Mixed"]
	if !ok {
		t.Fatalf("missing Plan-Mixed")
	}
	if mixed.TotalMRRMinor != 200_000 || mixed.HighRiskMRRMinor != 100_000 || mixed.HighRiskSharePct != 50 || mixed.RiskLevel != report.RiskLevelHigh {
		t.Errorf("Plan-Mixed unexpected stats: %+v", mixed)
	}
	if mixed.AtRiskCustomers != 1 || mixed.TotalCustomers != 2 {
		t.Errorf("Plan-Mixed customers = %d/%d, want 1/2", mixed.AtRiskCustomers, mixed.TotalCustomers)
	}

	// Plan-Month-High: 100% high risk -> RiskLevelCritical
	high, ok := byName["Plan-Month-High"]
	if !ok {
		t.Fatalf("missing Plan-Month-High")
	}
	if high.HighRiskSharePct != 100 || high.RiskLevel != report.RiskLevelCritical {
		t.Errorf("Plan-Month-High unexpected risk: %+v", high)
	}

	// Empty plan_name -> "Без тарифа", non-clickable
	unnamed, ok := byName[report.PortfolioUnnamedPlanName]
	if !ok {
		t.Fatalf("missing unnamed plan group %q", report.PortfolioUnnamedPlanName)
	}
	if !unnamed.IsUnnamed || unnamed.Clickable || unnamed.QueueURL != "" || unnamed.TotalMRRMinor != 150_000 {
		t.Errorf("unnamed plan unexpected: %+v", unnamed)
	}

	// no_score service: included in TotalMRRMinor and TotalCustomers, NOT in HighRiskMRRMinor or AtRiskCustomers
	ns, ok := byName["Plan-NoScore"]
	if !ok {
		t.Fatalf("missing Plan-NoScore")
	}
	if ns.TotalMRRMinor != 250_000 || ns.TotalCustomers != 1 || ns.HighRiskMRRMinor != 0 || ns.AtRiskCustomers != 0 || ns.HighRiskSharePct != 0 || ns.ExpectedLossMinor != 0 {
		t.Errorf("Plan-NoScore unexpected stats: %+v", ns)
	}
}

func TestPortfolioRisk_SharePctRoundingAndBoundaryLevels(t *testing.T) {
	// Independent calculation: half-away-from-zero and exact bucket thresholds.
	cases := []struct {
		high      int64
		total     int64
		wantPct   int
		wantLevel string
	}{
		{0, 1000, 0, report.RiskLevelLow},
		{94, 1000, 9, report.RiskLevelLow},     // 9.4% -> 9%
		{95, 1000, 10, report.RiskLevelMedium}, // 9.5% -> 10% (half-away-from-zero)
		{294, 1000, 29, report.RiskLevelMedium},
		{295, 1000, 30, report.RiskLevelHigh}, // 29.5% -> 30%
		{594, 1000, 59, report.RiskLevelHigh},
		{595, 1000, 60, report.RiskLevelCritical}, // 59.5% -> 60%
		{1000, 1000, 100, report.RiskLevelCritical},
	}

	for _, tc := range cases {
		gotPct := report.CalcHighRiskSharePct(tc.high, tc.total)
		gotLevel := report.RiskLevelForSharePct(gotPct)
		if gotPct != tc.wantPct || gotLevel != tc.wantLevel {
			t.Errorf("(%d/%d): got pct=%d level=%q, want pct=%d level=%q",
				tc.high, tc.total, gotPct, gotLevel, tc.wantPct, tc.wantLevel)
		}
	}
}

func TestPortfolioRisk_Top10CollapseAndCustomerDeduplication(t *testing.T) {
	// 0 services -> HasData=false
	empty := report.BuildPortfolioRiskFromServices(nil)
	if empty.HasData {
		t.Fatalf("expected HasData=false for empty services")
	}

	// Exactly 10 plans -> no "Прочие тарифы"
	var ten []report.PortfolioServiceRow
	for i := 1; i <= 10; i++ {
		ten = append(ten, report.PortfolioServiceRow{
			AccountID:   int64(i),
			PlanName:    "Plan-" + string(rune('A'+i-1)),
			PriceMinor:  int64((11 - i) * 10000),
			PaymentTerm: domain.PaymentTermMonth,
		})
	}
	res10 := report.BuildPortfolioRiskFromServices(ten)
	if !res10.HasData || len(res10.Items) != 10 {
		t.Fatalf("expected 10 items, got HasData=%v len=%d", res10.HasData, len(res10.Items))
	}
	for _, it := range res10.Items {
		if it.IsOther {
			t.Fatalf("unexpected Other group when plans <= 10")
		}
	}

	// 12 plans where account 999 holds BOTH plan 11 and plan 12 (one high risk, one low risk):
	// "Прочие тарифы" must deduplicate account 999 -> TotalCustomers=1 (or exact unique count), AtRiskCustomers=1.
	twelve := append([]report.PortfolioServiceRow{}, ten...)
	twelve = append(twelve,
		report.PortfolioServiceRow{
			AccountID:         999,
			PlanName:          "Small-11",
			PriceMinor:        5000,
			PaymentTerm:       domain.PaymentTermMonth,
			ServiceScore:      sql.NullInt64{Int64: 80, Valid: true},
			ExpectedLossMinor: sql.NullInt64{Int64: 2500, Valid: true},
		},
		report.PortfolioServiceRow{
			AccountID:         999,
			PlanName:          "Small-12",
			PriceMinor:        3000,
			PaymentTerm:       domain.PaymentTermMonth,
			ServiceScore:      sql.NullInt64{Int64: 20, Valid: true},
			ExpectedLossMinor: sql.NullInt64{Int64: 300, Valid: true},
		},
	)
	res12 := report.BuildPortfolioRiskFromServices(twelve)
	if len(res12.Items) != 11 {
		t.Fatalf("expected 10 top + 1 Other = 11 items, got %d", len(res12.Items))
	}
	other := res12.Items[10]
	if !other.IsOther || other.PlanName != report.PortfolioOtherPlansName || other.Clickable || other.QueueURL != "" {
		t.Fatalf("expected non-clickable Прочие тарифы at index 10, got %+v", other)
	}
	if other.PlansCount != 2 {
		t.Errorf("other.PlansCount = %d, want 2", other.PlansCount)
	}
	if other.TotalCustomers != 1 || other.AtRiskCustomers != 1 {
		t.Errorf("other customer deduplication failed: total=%d at_risk=%d, want 1/1", other.TotalCustomers, other.AtRiskCustomers)
	}
	if other.TotalMRRMinor != 8000 || other.HighRiskMRRMinor != 5000 || other.ExpectedLossMinor != 2800 {
		t.Errorf("other sums mismatch: %+v", other)
	}
}

func TestPortfolioRisk_TreemapInvariantsAndURLEscaping(t *testing.T) {
	// Include 1-plan case, extreme skew (1_000_000_000 vs 1), and special characters ("SSL + DNS Pro").
	single := report.BuildPortfolioRiskFromServices([]report.PortfolioServiceRow{
		{
			AccountID:    1,
			PlanName:     "SSL + DNS Pro",
			PriceMinor:   50000,
			PaymentTerm:  domain.PaymentTermMonth,
			ServiceScore: sql.NullInt64{Int64: 75, Valid: true},
		},
	})
	if len(single.Tiles) != 1 {
		t.Fatalf("expected 1 tile, got %d", len(single.Tiles))
	}
	t0 := single.Tiles[0]
	if t0.X != 0 || t0.Y != 0 || t0.Width != 960 || t0.Height != 360 {
		t.Errorf("single tile bounds = (%d,%d,%d,%d), want (0,0,960,360)", t0.X, t0.Y, t0.Width, t0.Height)
	}
	if t0.QueueURL != "/queue?tab=work&plan=SSL+%2B+DNS+Pro" {
		t.Errorf("QueueURL = %q, want /queue?tab=work&plan=SSL+%%2B+DNS+Pro", t0.QueueURL)
	}
	if !t0.ShowLabel || !t0.ShowMetric {
		t.Errorf("single full-size tile must show label and metric")
	}

	// Skewed 11-tile layout invariants
	rows := []report.PortfolioServiceRow{
		{AccountID: 1, PlanName: "Giant", PriceMinor: 1_000_000_000, PaymentTerm: domain.PaymentTermMonth},
	}
	for i := 2; i <= 11; i++ {
		rows = append(rows, report.PortfolioServiceRow{
			AccountID:   int64(i),
			PlanName:    "Tiny-" + string(rune('A'+i)),
			PriceMinor:  int64(100 - i),
			PaymentTerm: domain.PaymentTermMonth,
		})
	}
	skewed := report.BuildPortfolioRiskFromServices(rows)
	assertTreemapInvariants(t, skewed.Tiles, report.PortfolioTreemapWidth, report.PortfolioTreemapHeight)
}

func TestPortfolioRisk_TreemapSkewedAndZeroWeights(t *testing.T) {
	// Case 1: 11 tiles [10^9, 10^6, 1, 1, 1, 1, 1, 1, 1, 1, 1] (extreme multi-tier skew).
	skew11 := []report.PortfolioServiceRow{
		{AccountID: 1, PlanName: "Tier-1", PriceMinor: 1_000_000_000, PaymentTerm: domain.PaymentTermMonth},
		{AccountID: 2, PlanName: "Tier-2", PriceMinor: 1_000_000, PaymentTerm: domain.PaymentTermMonth},
	}
	for i := 3; i <= 11; i++ {
		skew11 = append(skew11, report.PortfolioServiceRow{
			AccountID:   int64(i),
			PlanName:    fmt.Sprintf("Tiny-%02d", i),
			PriceMinor:  1,
			PaymentTerm: domain.PaymentTermMonth,
		})
	}
	res11 := report.BuildPortfolioRiskFromServices(skew11)
	if len(res11.Tiles) != 11 {
		t.Fatalf("expected 11 tiles, got %d", len(res11.Tiles))
	}
	assertTreemapInvariants(t, res11.Tiles, report.PortfolioTreemapWidth, report.PortfolioTreemapHeight)

	// Case 2: [10^9, 10^6, 10^4, 100, 1] multi-decade cascade.
	cascade := []report.PortfolioServiceRow{
		{AccountID: 1, PlanName: "D1", PriceMinor: 1_000_000_000, PaymentTerm: domain.PaymentTermMonth},
		{AccountID: 2, PlanName: "D2", PriceMinor: 1_000_000, PaymentTerm: domain.PaymentTermMonth},
		{AccountID: 3, PlanName: "D3", PriceMinor: 10_000, PaymentTerm: domain.PaymentTermMonth},
		{AccountID: 4, PlanName: "D4", PriceMinor: 100, PaymentTerm: domain.PaymentTermMonth},
		{AccountID: 5, PlanName: "D5", PriceMinor: 1, PaymentTerm: domain.PaymentTermMonth},
	}
	resCascade := report.BuildPortfolioRiskFromServices(cascade)
	if len(resCascade.Tiles) != 5 {
		t.Fatalf("expected 5 tiles, got %d", len(resCascade.Tiles))
	}
	assertTreemapInvariants(t, resCascade.Tiles, report.PortfolioTreemapWidth, report.PortfolioTreemapHeight)

	// Case 3: direct LayoutSquarifiedTreemap calls with zero/non-positive weights [100, 0, 0] and [0, 0, 0].
	for _, weights := range [][]int64{{100, 0, 0}, {0, 0, 0}} {
		var in []report.PortfolioPlanTile
		for i, w := range weights {
			in = append(in, report.PortfolioPlanTile{
				PlanName:      fmt.Sprintf("Zero-%d", i),
				TotalMRRMinor: w,
			})
		}
		out := report.LayoutSquarifiedTreemap(in, report.PortfolioTreemapWidth, report.PortfolioTreemapHeight)
		if len(out) != len(weights) {
			t.Fatalf("weights %v: got %d tiles, want %d", weights, len(out), len(weights))
		}
		assertTreemapInvariants(t, out, report.PortfolioTreemapWidth, report.PortfolioTreemapHeight)
	}

	// Case 4: tight 2x12 container with 24 equal tiles (ensures strip length never exceeds strip axis).
	tight := make([]report.PortfolioPlanTile, 24)
	for i := range tight {
		tight[i] = report.PortfolioPlanTile{PlanName: fmt.Sprintf("P%d", i), TotalMRRMinor: 1}
	}
	tightOut := report.LayoutSquarifiedTreemap(tight, 2, 12)
	if len(tightOut) != 24 {
		t.Fatalf("tight container: got %d tiles, want 24", len(tightOut))
	}
	assertTreemapInvariants(t, tightOut, 2, 12)
}

func TestPortfolioRisk_DemoDataset_Day1AndDay8(t *testing.T) {
	ctx := context.Background()
	raw1, err := os.ReadFile("../../web/demo/snapshot_1.csv")
	if err != nil {
		t.Fatalf("read demo snapshot_1.csv: %v", err)
	}
	raw2, err := os.ReadFile("../../web/demo/snapshot_2.csv")
	if err != nil {
		t.Fatalf("read demo snapshot_2.csv: %v", err)
	}

	db := openTestDB(t)
	imp := ingest.NewImporter(db, ingest.Options{
		ControlPercent: 30,
		WindowDays:     30,
		Currency:       domain.DefaultCurrency,
	}, nil)
	t.Cleanup(imp.Close)

	if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader:    strings.NewReader(string(raw1)),
		Source:    domain.RunSourceDemo,
		AsOf:      time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		PriceUnit: domain.PriceUnitRub,
	}); err != nil {
		t.Fatalf("import demo snap1: %v", err)
	}

	repSvc := report.NewService(db)
	rep1, err := repSvc.BuildReport(ctx, report.Filter{WindowDays: 30})
	if err != nil {
		t.Fatalf("BuildReport day 1: %v", err)
	}
	if !rep1.PortfolioRisk.HasData {
		t.Fatalf("Day 1 PortfolioRisk.HasData must be true")
	}
	if len(rep1.PortfolioRisk.Tiles) != 11 {
		t.Fatalf("Day 1 expected 11 tiles (top-10 + Прочие тарифы across 23 demo plans), got %d", len(rep1.PortfolioRisk.Tiles))
	}
	assertTreemapInvariants(t, rep1.PortfolioRisk.Tiles, report.PortfolioTreemapWidth, report.PortfolioTreemapHeight)
	assertTileLabelsInBounds(t, rep1.PortfolioRisk.Tiles)
	for _, tile := range rep1.PortfolioRisk.Tiles {
		t.Logf("Day1 tile: %q %dx%d ShowLabel=%v ShortName=%q ShowMetric=%v MetricText=%q MRRLabel=%q",
			tile.PlanName, tile.Width, tile.Height, tile.ShowLabel, tile.ShortName, tile.ShowMetric, tile.MetricText, tile.MRRLabel)
	}

	// Verify area proportionality for the largest tile.
	var maxMRR int64
	var maxTile report.PortfolioPlanTile
	for _, tile := range rep1.PortfolioRisk.Tiles {
		if tile.TotalMRRMinor > maxMRR {
			maxMRR = tile.TotalMRRMinor
			maxTile = tile
		}
	}
	expectedFrac := float64(maxMRR) / float64(rep1.PortfolioRisk.TotalMRRMinor)
	actualFrac := float64(maxTile.Width*maxTile.Height) / float64(report.PortfolioTreemapWidth*report.PortfolioTreemapHeight)
	if diff := actualFrac - expectedFrac; diff < -0.02 || diff > 0.02 {
		t.Errorf("largest tile %q area fraction = %.4f, expected %.4f (diff=%.4f)", maxTile.PlanName, actualFrac, expectedFrac, diff)
	}

	// Import Day 8 and check portfolio map updates cleanly.
	if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader:    strings.NewReader(string(raw2)),
		Source:    domain.RunSourceDemo,
		AsOf:      time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC),
		PriceUnit: domain.PriceUnitRub,
	}); err != nil {
		t.Fatalf("import demo snap2: %v", err)
	}

	rep2, err := repSvc.BuildReport(ctx, report.Filter{WindowDays: 30})
	if err != nil {
		t.Fatalf("BuildReport day 8: %v", err)
	}
	if !rep2.PortfolioRisk.HasData || len(rep2.PortfolioRisk.Tiles) == 0 {
		t.Fatalf("Day 8 PortfolioRisk must remain populated")
	}
	assertTreemapInvariants(t, rep2.PortfolioRisk.Tiles, report.PortfolioTreemapWidth, report.PortfolioTreemapHeight)
	assertTileLabelsInBounds(t, rep2.PortfolioRisk.Tiles)
	for _, tile := range rep2.PortfolioRisk.Tiles {
		t.Logf("Day8 tile: %q %dx%d ShowLabel=%v ShortName=%q ShowMetric=%v MetricText=%q MRRLabel=%q",
			tile.PlanName, tile.Width, tile.Height, tile.ShowLabel, tile.ShortName, tile.ShowMetric, tile.MetricText, tile.MRRLabel)
	}
}

func TestPortfolioRisk_TileLabelThresholds_Synthetic(t *testing.T) {
	cases := []struct {
		name           string
		width          int
		height         int
		planName       string
		mrrLabel       string
		sharePct       int
		wantShowLabel  bool
		wantShowMetric bool
		wantLabelX     int
		wantLabelY     int
		wantMetricY    int
		wantMetricText string
		wantMaxRunes   int
	}{
		{
			name:          "too narrow 67x100 hides both",
			width:         67,
			height:        100,
			planName:      "VPS HighLoad",
			mrrLabel:      "15 000 ₽",
			sharePct:      100,
			wantShowLabel: false,
		},
		{
			name:          "too short 100x33 hides both",
			width:         100,
			height:        33,
			planName:      "VPS HighLoad",
			mrrLabel:      "15 000 ₽",
			sharePct:      50,
			wantShowLabel: false,
		},
		{
			name:          "min one-line 68x34 uses 8px pad and compact Y",
			width:         68,
			height:        34,
			planName:      "VPS HighLoad",
			mrrLabel:      "15 000 ₽",
			sharePct:      80,
			wantShowLabel: true,
			wantLabelX:    8,
			wantLabelY:    20,
			wantMaxRunes:  6, // (68 - 16) / 8 = 6
		},
		{
			name:          "73x140 one-line only below 74px width",
			width:         73,
			height:        140,
			planName:      "Почтовый кластер",
			mrrLabel:      "12 000 ₽",
			sharePct:      100,
			wantShowLabel: true,
			wantLabelX:    8,
			wantLabelY:    22,
			wantMaxRunes:  7, // (73 - 16) / 8 = 7
		},
		{
			name:          "150x45 one-line only below 46px height",
			width:         150,
			height:        45,
			planName:      "Почтовый сервер",
			mrrLabel:      "42 000 ₽",
			sharePct:      25,
			wantShowLabel: true,
			wantLabelX:    10,
			wantLabelY:    20,
			wantMaxRunes:  16,
		},
		{
			name:           "min compact two-line 74x46 shows compact pct and tight Y",
			width:          74,
			height:         46,
			planName:       "VPS HighLoad",
			mrrLabel:       "15 000 ₽",
			sharePct:       47,
			wantShowLabel:  true,
			wantShowMetric: true,
			wantLabelX:     8,
			wantLabelY:     20,
			wantMetricY:    37,
			wantMetricText: "47%",
			wantMaxRunes:   7, // (74 - 16) / 8 = 7
		},
		{
			name:           "day8 narrow tall tile 77x140 shows label and compact pct",
			width:          77,
			height:         140,
			planName:       "Почтовый кластер",
			mrrLabel:       "12 000 ₽",
			sharePct:       100,
			wantShowLabel:  true,
			wantShowMetric: true,
			wantLabelX:     8,
			wantLabelY:     22,
			wantMetricY:    40,
			wantMetricText: "100%",
			wantMaxRunes:   7, // (77 - 16) / 8 = 7
		},
		{
			name:           "narrow tall tile 121x174 shows compact pct",
			width:          121,
			height:         174,
			planName:       "VPS Business",
			mrrLabel:       "90 000 ₽",
			sharePct:       47,
			wantShowLabel:  true,
			wantShowMetric: true,
			wantLabelX:     8,
			wantLabelY:     22,
			wantMetricY:    40,
			wantMetricText: "47%",
			wantMaxRunes:   13,
		},
		{
			name:           "wide compact-height 156x46 keeps full metric and tight Y",
			width:          156,
			height:         46,
			planName:       "Почтовый сервер",
			mrrLabel:       "42 000 ₽",
			sharePct:       25,
			wantShowLabel:  true,
			wantShowMetric: true,
			wantLabelX:     10,
			wantLabelY:     20,
			wantMetricY:    37,
			wantMetricText: "42 000 ₽ · 25%",
			wantMaxRunes:   17,
		},
		{
			name:           "wide 130x58 falls back to compact pct when full metric exceeds availW",
			width:          130,
			height:         58,
			planName:       "VPS Pro",
			mrrLabel:       "123 456 789 ₽",
			sharePct:       85,
			wantShowLabel:  true,
			wantShowMetric: true,
			wantLabelX:     10,
			wantLabelY:     22,
			wantMetricY:    40,
			wantMetricText: "85%",
			wantMaxRunes:   13,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tiles := report.LayoutSquarifiedTreemap([]report.PortfolioPlanTile{
				{
					PlanName:         tc.planName,
					TotalMRRMinor:    100_000,
					MRRLabel:         tc.mrrLabel,
					HighRiskSharePct: tc.sharePct,
				},
			}, tc.width, tc.height)
			if len(tiles) != 1 {
				t.Fatalf("expected 1 tile, got %d", len(tiles))
			}
			got := tiles[0]
			assertTileLabelsInBounds(t, tiles)

			if got.ShowLabel != tc.wantShowLabel {
				t.Fatalf("ShowLabel = %v, want %v", got.ShowLabel, tc.wantShowLabel)
			}
			if got.ShowMetric != tc.wantShowMetric {
				t.Fatalf("ShowMetric = %v, want %v", got.ShowMetric, tc.wantShowMetric)
			}
			if !tc.wantShowLabel {
				if got.ShortName != "" || got.MetricText != "" {
					t.Errorf("hidden tile must clear text: ShortName=%q MetricText=%q", got.ShortName, got.MetricText)
				}
				return
			}
			if got.LabelX != tc.wantLabelX || got.LabelY != tc.wantLabelY {
				t.Errorf("label pos = (%d,%d), want (%d,%d)", got.LabelX, got.LabelY, tc.wantLabelX, tc.wantLabelY)
			}
			if gotRunes := utf8.RuneCountInString(got.ShortName); gotRunes < 4 || gotRunes > tc.wantMaxRunes {
				t.Errorf("ShortName %q rune count = %d, want [4..%d]", got.ShortName, gotRunes, tc.wantMaxRunes)
			}
			if tc.wantShowMetric {
				if got.MetricY != tc.wantMetricY {
					t.Errorf("MetricY = %d, want %d", got.MetricY, tc.wantMetricY)
				}
				if got.MetricText != tc.wantMetricText {
					t.Errorf("MetricText = %q, want %q", got.MetricText, tc.wantMetricText)
				}
			} else if got.MetricText != "" {
				t.Errorf("expected empty MetricText when ShowMetric=false, got %q", got.MetricText)
			}
		})
	}
}

func assertTileLabelsInBounds(t *testing.T, tiles []report.PortfolioPlanTile) {
	t.Helper()
	for i, tile := range tiles {
		if tile.Width >= 68 && tile.Height >= 34 {
			if !tile.ShowLabel || tile.ShortName == "" {
				t.Errorf("tile %d (%s, %dx%d): expected non-empty label at >=68x34", i, tile.PlanName, tile.Width, tile.Height)
			}
		}
		if tile.Width >= 74 && tile.Height >= 46 {
			if !tile.ShowMetric || tile.MetricText == "" {
				t.Errorf("tile %d (%s, %dx%d): expected non-empty metric at >=74x46", i, tile.PlanName, tile.Width, tile.Height)
			}
		}
		if tile.ShowLabel {
			padX := tile.LabelX - tile.X
			if padX <= 0 || padX*2 >= tile.Width {
				t.Errorf("tile %d (%s): invalid LabelX=%d for X=%d Width=%d", i, tile.PlanName, tile.LabelX, tile.X, tile.Width)
			}
			if tile.LabelY <= tile.Y || tile.LabelY >= tile.Y+tile.Height {
				t.Errorf("tile %d (%s): LabelY=%d out of [%d..%d]", i, tile.PlanName, tile.LabelY, tile.Y, tile.Y+tile.Height)
			}
			availW := tile.Width - padX*2
			if runes := utf8.RuneCountInString(tile.ShortName); runes*8 > availW {
				t.Errorf("tile %d (%s): ShortName %q (%d runes) overflows availW=%d", i, tile.PlanName, tile.ShortName, runes, availW)
			}
		}
		if tile.ShowMetric {
			if !tile.ShowLabel {
				t.Errorf("tile %d (%s): ShowMetric=true while ShowLabel=false", i, tile.PlanName)
			}
			if tile.MetricY <= tile.LabelY || tile.MetricY >= tile.Y+tile.Height {
				t.Errorf("tile %d (%s): MetricY=%d out of (%d..%d)", i, tile.PlanName, tile.MetricY, tile.LabelY, tile.Y+tile.Height)
			}
			padX := tile.LabelX - tile.X
			availW := tile.Width - padX*2
			if runes := utf8.RuneCountInString(tile.MetricText); runes*7 > availW {
				t.Errorf("tile %d (%s): MetricText %q (%d runes) overflows availW=%d", i, tile.PlanName, tile.MetricText, runes, availW)
			}
			if tile.Width < 130 {
				wantCompact := fmt.Sprintf("%d%%", tile.HighRiskSharePct)
				if tile.MetricText != wantCompact {
					t.Errorf("tile %d (%s, w=%d): MetricText=%q, want compact %q", i, tile.PlanName, tile.Width, tile.MetricText, wantCompact)
				}
			}
		}
	}
}

func assertTreemapInvariants(t *testing.T, tiles []report.PortfolioPlanTile, w, h int) {
	t.Helper()
	if len(tiles) == 0 {
		t.Fatalf("empty tiles")
	}
	totalArea := 0
	for i, a := range tiles {
		if a.Width <= 0 || a.Height <= 0 {
			t.Errorf("tile %d (%s) non-positive size %dx%d", i, a.PlanName, a.Width, a.Height)
		}
		if a.X < 0 || a.Y < 0 || a.X+a.Width > w || a.Y+a.Height > h {
			t.Errorf("tile %d (%s) out of bounds [%d..%d, %d..%d] inside %dx%d",
				i, a.PlanName, a.X, a.X+a.Width, a.Y, a.Y+a.Height, w, h)
		}
		totalArea += a.Width * a.Height
		for j := i + 1; j < len(tiles); j++ {
			b := tiles[j]
			overlapX := a.X < b.X+b.Width && b.X < a.X+a.Width
			overlapY := a.Y < b.Y+b.Height && b.Y < a.Y+a.Height
			if overlapX && overlapY {
				t.Errorf("tiles %d (%s) and %d (%s) overlap: %+v vs %+v", i, a.PlanName, j, b.PlanName, a, b)
			}
		}
	}
	if totalArea != w*h {
		t.Errorf("sum of tile areas = %d, want %d", totalArea, w*h)
	}
}
