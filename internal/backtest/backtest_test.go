package backtest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"norisk/internal/domain"
)

func TestParseSnapshotsFlag(t *testing.T) {
	t.Run("valid YYYY-MM-DD and RFC3339", func(t *testing.T) {
		specs, err := ParseSnapshotsFlag("snap1.csv:2026-10-01, snap2.csv:2026-11-01T12:30:00Z")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(specs) != 2 {
			t.Fatalf("expected 2 specs, got %d", len(specs))
		}
		if specs[0].Path != "snap1.csv" || specs[0].AsOf.Format(time.RFC3339) != "2026-10-01T00:00:00Z" {
			t.Fatalf("unexpected spec[0]: %+v", specs[0])
		}
		if specs[1].Path != "snap2.csv" || specs[1].AsOf.Format(time.RFC3339) != "2026-11-01T12:30:00Z" {
			t.Fatalf("unexpected spec[1]: %+v", specs[1])
		}
	})

	t.Run("colons in path", func(t *testing.T) {
		specs, err := ParseSnapshotsFlag(`C:\exports\snap1.csv:2026-10-01,dir:v1/snap2.csv:2026-11-01T12:00:00+03:00`)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(specs) != 2 {
			t.Fatalf("expected 2 specs, got %d", len(specs))
		}
		if specs[0].Path != `C:\exports\snap1.csv` || specs[0].AsOf.Format(time.RFC3339) != "2026-10-01T00:00:00Z" {
			t.Fatalf("unexpected spec[0]: %+v", specs[0])
		}
		if specs[1].Path != "dir:v1/snap2.csv" || specs[1].AsOf.Format(time.RFC3339) != "2026-11-01T09:00:00Z" {
			t.Fatalf("unexpected spec[1]: %+v", specs[1])
		}
	})

	cases := []struct {
		name string
		raw  string
	}{
		{"empty", ""},
		{"single snapshot", "snap1.csv:2026-10-01"},
		{"empty entry", "snap1.csv:2026-10-01,"},
		{"missing date", "snap1.csv,snap2.csv:2026-10-02"},
		{"empty path", ":2026-10-01,snap2.csv:2026-10-02"},
		{"bad date", "snap1.csv:not-a-date,snap2.csv:2026-10-02"},
		{"descending dates", "snap1.csv:2026-11-01,snap2.csv:2026-10-01"},
		{"equal dates", "snap1.csv:2026-10-01,snap2.csv:2026-10-01"},
		{"equal instants different timezones", "snap1.csv:2026-10-01T00:00:00Z,snap2.csv:2026-10-01T03:00:00+03:00"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseSnapshotsFlag(tc.raw); err == nil {
				t.Fatalf("expected error for %q, got nil", tc.raw)
			}
		})
	}
}

func TestRunFixtures(t *testing.T) {
	ctx := context.Background()
	snap1 := filepath.Join("..", "..", "docs", "fixtures", "snapshot_1.csv")
	snap2 := filepath.Join("..", "..", "docs", "fixtures", "snapshot_2.csv")

	res, err := Run(ctx, Options{
		Snapshots: []SnapshotSpec{
			{Path: snap1, AsOf: mustDate(t, "2026-12-01")},
			{Path: snap2, AsOf: mustDate(t, "2026-12-08")},
		},
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}

	if res.SnapshotsCount != 2 {
		t.Fatalf("expected 2 snapshots, got %d", res.SnapshotsCount)
	}
	// Unique customer outcomes: acc_101 (renewed), acc_102 (churned), acc_105 (mixed).
	// Total service events = 4. All three accounts have prior risk_score >= 70.
	if res.EventsTotal != 3 || res.RenewedTotal != 1 || res.ChurnedTotal != 1 || res.MixedTotal != 1 {
		t.Fatalf("unexpected totals: events=%d renewed=%d churned=%d mixed=%d", res.EventsTotal, res.RenewedTotal, res.ChurnedTotal, res.MixedTotal)
	}
	if res.ServiceEventsTotal != 4 {
		t.Fatalf("unexpected service_events_total: %d", res.ServiceEventsTotal)
	}
	if res.HighEventsTotal != 3 || res.HighChurnedTotal != 1 {
		t.Fatalf("unexpected high totals: high_events=%d high_churned=%d", res.HighEventsTotal, res.HighChurnedTotal)
	}
	assertApprox(t, res.BaseChurnRate, 1.0/3.0, "base_churn_rate")
	assertApprox(t, res.HighChurnRate, 1.0/3.0, "high_churn_rate")
	if res.Lift == nil {
		t.Fatalf("expected non-nil lift")
	}
	assertApprox(t, *res.Lift, 1.0, "lift")
	if !res.SmallSampleWarning {
		t.Fatalf("expected small_sample_warning=true for 3 customers")
	}
}

func TestRunSyntheticLiftAndNoFutureLeakage(t *testing.T) {
	dir := t.TempDir()
	// Build 3 snapshots:
	// Transition 1 (Oct -> Nov): 15 high-risk (9 churned, 6 renewed) + 15 low-risk (1 churned, 14 renewed) = 30 events
	// Transition 2 (Nov -> Dec): 15 high-risk (9 churned, 6 renewed) + 15 low-risk (2 churned, 13 renewed) = 30 events
	// Total: 60 events, 21 churned (base=0.35), 30 high events, 18 high churned (high=0.60), lift = 0.60/0.35 = 12/7.
	s1 := filepath.Join(dir, "s1.csv")
	s2 := filepath.Join(dir, "s2.csv")
	s3 := filepath.Join(dir, "s3.csv")

	var b1, b2, b3 strings.Builder
	const header = "account_id,service_id,balance,price,status,created_at,expires_at,auto_prolong\n"
	b1.WriteString(header)
	b2.WriteString(header)
	b3.WriteString(header)

	// Wave 1 (evaluated Oct 1 -> Nov 1)
	for i := 1; i <= 15; i++ {
		// High-risk: suspended (floor 70), expires soon, balance 0, auto_prolong 0 -> score >= 70.
		b1.WriteString(fmt.Sprintf("w1_hi_%02d,w1_sh_%02d,0,1000,suspended,2026-09-15,2026-10-03,0\n", i, i))
		if i <= 9 {
			// Becomes deleted in s2 (would be no_score after import, must still count as prior high-risk).
			b2.WriteString(fmt.Sprintf("w1_hi_%02d,w1_sh_%02d,0,1000,deleted,2026-09-15,2026-10-03,0\n", i, i))
			b3.WriteString(fmt.Sprintf("w1_hi_%02d,w1_sh_%02d,0,1000,deleted,2026-09-15,2026-10-03,0\n", i, i))
		} else {
			// Renewed in s2 and kept far in the future so it does not trigger another event in s3.
			b2.WriteString(fmt.Sprintf("w1_hi_%02d,w1_sh_%02d,5000,1000,active,2025-01-01,2027-02-01,1\n", i, i))
			b3.WriteString(fmt.Sprintf("w1_hi_%02d,w1_sh_%02d,5000,1000,active,2025-01-01,2027-02-01,1\n", i, i))
		}

		// Low-risk: active, expires far ahead, balance covers price, auto_prolong 1 -> score 0.
		b1.WriteString(fmt.Sprintf("w1_lo_%02d,w1_sl_%02d,5000,1000,active,2025-01-01,2026-12-15,1\n", i, i))
		if i <= 1 {
			b2.WriteString(fmt.Sprintf("w1_lo_%02d,w1_sl_%02d,5000,1000,cancelled,2025-01-01,2026-12-15,1\n", i, i))
			b3.WriteString(fmt.Sprintf("w1_lo_%02d,w1_sl_%02d,5000,1000,cancelled,2025-01-01,2026-12-15,1\n", i, i))
		} else {
			b2.WriteString(fmt.Sprintf("w1_lo_%02d,w1_sl_%02d,5000,1000,active,2025-01-01,2027-02-15,1\n", i, i))
			b3.WriteString(fmt.Sprintf("w1_lo_%02d,w1_sl_%02d,5000,1000,active,2025-01-01,2027-02-15,1\n", i, i))
		}
	}

	// Wave 2 (introduced in s2, evaluated Nov 1 -> Dec 1)
	for i := 1; i <= 15; i++ {
		b2.WriteString(fmt.Sprintf("w2_hi_%02d,w2_sh_%02d,0,1000,suspended,2026-10-15,2026-11-03,0\n", i, i))
		if i <= 9 {
			b3.WriteString(fmt.Sprintf("w2_hi_%02d,w2_sh_%02d,0,1000,deleted,2026-10-15,2026-11-03,0\n", i, i))
		} else {
			b3.WriteString(fmt.Sprintf("w2_hi_%02d,w2_sh_%02d,5000,1000,active,2025-01-01,2027-03-01,1\n", i, i))
		}

		b2.WriteString(fmt.Sprintf("w2_lo_%02d,w2_sl_%02d,5000,1000,active,2025-01-01,2027-01-15,1\n", i, i))
		if i <= 2 {
			b3.WriteString(fmt.Sprintf("w2_lo_%02d,w2_sl_%02d,5000,1000,cancelled,2025-01-01,2027-01-15,1\n", i, i))
		} else {
			b3.WriteString(fmt.Sprintf("w2_lo_%02d,w2_sl_%02d,5000,1000,active,2025-01-01,2027-03-15,1\n", i, i))
		}
	}

	writeTestFile(t, s1, b1.String())
	writeTestFile(t, s2, b2.String())
	writeTestFile(t, s3, b3.String())

	res, err := Run(context.Background(), Options{
		Snapshots: []SnapshotSpec{
			{Path: s1, AsOf: mustDate(t, "2026-10-01")},
			{Path: s2, AsOf: mustDate(t, "2026-11-01")},
			{Path: s3, AsOf: mustDate(t, "2026-12-01")},
		},
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}

	if res.EventsTotal != 60 || res.ChurnedTotal != 21 || res.RenewedTotal != 39 {
		t.Fatalf("unexpected totals: %+v", res)
	}
	if res.HighEventsTotal != 30 || res.HighChurnedTotal != 18 {
		t.Fatalf("unexpected high totals: high_events=%d high_churned=%d", res.HighEventsTotal, res.HighChurnedTotal)
	}
	assertApprox(t, res.BaseChurnRate, 0.35, "base_churn_rate")
	assertApprox(t, res.HighChurnRate, 0.60, "high_churn_rate")
	if res.Lift == nil {
		t.Fatalf("expected non-nil lift")
	}
	assertApprox(t, *res.Lift, 12.0/7.0, "lift")
	if res.SmallSampleWarning {
		t.Fatalf("expected small_sample_warning=false for 60 events")
	}
	if len(res.Steps) != 3 {
		t.Fatalf("expected 3 steps, got %d", len(res.Steps))
	}
	if res.Steps[1].EventsTotal != 30 || res.Steps[2].EventsTotal != 30 {
		t.Fatalf("unexpected per-step counts: %+v", res.Steps)
	}
}

func TestRunSmallSampleBoundary(t *testing.T) {
	runWithCount := func(n int) Result {
		t.Helper()
		dir := t.TempDir()
		s1 := filepath.Join(dir, "s1.csv")
		s2 := filepath.Join(dir, "s2.csv")
		var b1, b2 strings.Builder
		b1.WriteString("account_id,service_id,price,status,expires_at\n")
		b2.WriteString("account_id,service_id,price,status,expires_at\n")
		for i := 1; i <= n; i++ {
			b1.WriteString(fmt.Sprintf("a_%02d,s_%02d,1000,active,2026-10-10\n", i, i))
			b2.WriteString(fmt.Sprintf("a_%02d,s_%02d,1000,active,2026-11-10\n", i, i))
		}
		writeTestFile(t, s1, b1.String())
		writeTestFile(t, s2, b2.String())

		res, err := Run(context.Background(), Options{
			Snapshots: []SnapshotSpec{
				{Path: s1, AsOf: mustDate(t, "2026-10-01")},
				{Path: s2, AsOf: mustDate(t, "2026-10-20")},
			},
		})
		if err != nil {
			t.Fatalf("Run(%d) failed: %v", n, err)
		}
		return res
	}

	r49 := runWithCount(49)
	if r49.EventsTotal != 49 || !r49.SmallSampleWarning {
		t.Fatalf("expected events=49 warning=true, got %+v", r49)
	}
	if r49.Lift != nil {
		t.Fatalf("expected lift=nil when base_churn_rate==0, got %v", *r49.Lift)
	}

	var buf bytes.Buffer
	if err := FormatJSON(&buf, r49); err != nil {
		t.Fatalf("FormatJSON failed: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(buf.Bytes(), &parsed); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
	if val, ok := parsed["lift"]; !ok || val != nil {
		t.Fatalf("expected json lift=null, got %#v (present=%v)", val, ok)
	}

	r50 := runWithCount(50)
	if r50.EventsTotal != 50 || r50.SmallSampleWarning {
		t.Fatalf("expected events=50 warning=false, got %+v", r50)
	}
}

func TestRunDropGuardrail(t *testing.T) {
	base := filepath.Join("..", "..", "docs", "fixtures", "snapshot_drop_base.csv")
	drop := filepath.Join("..", "..", "docs", "fixtures", "snapshot_drop_30pct.csv")

	_, err := Run(context.Background(), Options{
		Snapshots: []SnapshotSpec{
			{Path: base, AsOf: mustDate(t, "2026-12-01")},
			{Path: drop, AsOf: mustDate(t, "2026-12-08")},
		},
		ConfirmDrop: false,
	})
	if !errors.Is(err, ErrDropConfirmationRequired) {
		t.Fatalf("expected ErrDropConfirmationRequired, got %v", err)
	}

	res, err := Run(context.Background(), Options{
		Snapshots: []SnapshotSpec{
			{Path: base, AsOf: mustDate(t, "2026-12-01")},
			{Path: drop, AsOf: mustDate(t, "2026-12-08")},
		},
		ConfirmDrop: true,
	})
	if err != nil {
		t.Fatalf("expected success with ConfirmDrop=true, got %v", err)
	}
	// docs/fixtures/expected.json (drop_guardrail_g6): missing_active_count = 3.
	if res.ChurnedTotal != 3 || res.RenewedTotal != 0 || res.EventsTotal != 3 {
		t.Fatalf("expected 3 churned events (0 renewed, 3 total) after confirming drop, got %+v", res)
	}
}

func TestRunInvalidCSVDoesNotLeakPII(t *testing.T) {
	dir := t.TempDir()
	bad := filepath.Join(dir, "bad.csv")
	valid := filepath.Join("..", "..", "docs", "fixtures", "snapshot_1.csv")
	writeTestFile(t, bad, "account_id,service_id,email,price,status,expires_at\na1,s1,secret-pii@example.test,-10,active,2026-12-10\n")

	_, err := Run(context.Background(), Options{
		Snapshots: []SnapshotSpec{
			{Path: valid, AsOf: mustDate(t, "2026-12-01")},
			{Path: bad, AsOf: mustDate(t, "2026-12-08")},
		},
		PriceUnit: domain.PriceUnitRub,
	})
	if err == nil {
		t.Fatalf("expected validation error, got nil")
	}
	if strings.Contains(err.Error(), "secret-pii@example.test") {
		t.Fatalf("error leaked raw PII: %s", err.Error())
	}
}

func TestRunRejectsNonStrictlyIncreasingAsOf(t *testing.T) {
	snap1 := filepath.Join("..", "..", "docs", "fixtures", "snapshot_1.csv")
	snap2 := filepath.Join("..", "..", "docs", "fixtures", "snapshot_2.csv")

	t1UTC := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	plus3 := time.FixedZone("MSK", 3*3600)
	t1Plus3 := time.Date(2026, 10, 1, 3, 0, 0, 0, plus3)

	cases := []struct {
		name string
		a, b time.Time
	}{
		{"equal UTC dates", t1UTC, t1UTC},
		{"equal instant different timezones", t1UTC, t1Plus3},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Run(context.Background(), Options{
				Snapshots: []SnapshotSpec{
					{Path: snap1, AsOf: tc.a},
					{Path: snap2, AsOf: tc.b},
				},
			})
			if err == nil {
				t.Fatalf("expected error for non-strictly increasing as_of, got nil")
			}
			if !strings.Contains(err.Error(), "must be strictly after") {
				t.Fatalf("expected 'must be strictly after' in error, got: %v", err)
			}
		})
	}
}

func TestRunBaseChurnPositiveWithoutHighRiskEventsLiftNil(t *testing.T) {
	dir := t.TempDir()
	s1 := filepath.Join(dir, "s1.csv")
	s2 := filepath.Join(dir, "s2.csv")

	// Low-risk service (active, far expiry, balance >= price, auto_prolong=1 -> score 0 < 70)
	// that cancels in s2: BaseChurnRate = 1.0 > 0, HighEventsTotal = 0 -> Lift must be nil.
	writeTestFile(t, s1, "account_id,service_id,balance,price,status,created_at,expires_at,auto_prolong\na1,srv1,5000,1000,active,2025-01-01,2027-01-01,1\n")
	writeTestFile(t, s2, "account_id,service_id,balance,price,status,created_at,expires_at,auto_prolong\na1,srv1,5000,1000,cancelled,2025-01-01,2027-01-01,1\n")

	res, err := Run(context.Background(), Options{
		Snapshots: []SnapshotSpec{
			{Path: s1, AsOf: mustDate(t, "2026-10-01")},
			{Path: s2, AsOf: mustDate(t, "2026-11-01")},
		},
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if res.EventsTotal != 1 || res.ChurnedTotal != 1 || res.HighEventsTotal != 0 {
		t.Fatalf("unexpected totals: %+v", res)
	}
	if res.BaseChurnRate <= 0 {
		t.Fatalf("expected BaseChurnRate > 0, got %v", res.BaseChurnRate)
	}
	if res.Lift != nil {
		t.Fatalf("expected Lift == nil when HighEventsTotal == 0, got %v", *res.Lift)
	}

	var jsonBuf bytes.Buffer
	if err := FormatJSON(&jsonBuf, res); err != nil {
		t.Fatalf("FormatJSON failed: %v", err)
	}
	if !strings.Contains(jsonBuf.String(), `"lift": null`) {
		t.Fatalf("expected JSON to contain %q, got:\n%s", `"lift": null`, jsonBuf.String())
	}

	var textBuf bytes.Buffer
	if err := FormatText(&textBuf, res); err != nil {
		t.Fatalf("FormatText failed: %v", err)
	}
	if !strings.Contains(textBuf.String(), "lift: n/a") {
		t.Fatalf("expected text output to contain %q, got:\n%s", "lift: n/a", textBuf.String())
	}
}

func TestFormatValidationErrorsTruncated(t *testing.T) {
	valErr := &domain.ValidationError{
		Errors: []domain.FieldError{
			{Row: 2, Field: "price", Code: "invalid_number", Message: "bad value"},
		},
		Truncated: true,
	}
	got := formatValidationErrors(valErr)
	wantSuffix := "; ... (truncated)"
	if !strings.HasSuffix(got, wantSuffix) {
		t.Fatalf("expected suffix %q, got %q", wantSuffix, got)
	}
}

func mustDate(t *testing.T, s string) time.Time {
	t.Helper()
	parsed, err := time.Parse("2006-01-02", s)
	if err != nil {
		t.Fatalf("parse date %q: %v", s, err)
	}
	return parsed.UTC()
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func assertApprox(t *testing.T, got, want float64, label string) {
	t.Helper()
	if math.Abs(got-want) > 1e-9 {
		t.Fatalf("%s: got %.10f, want %.10f", label, got, want)
	}
}

func TestRun_UniqueCustomerAggregation_AndLargeGapWarning(t *testing.T) {
	dir := t.TempDir()
	s1 := filepath.Join(dir, "s1.csv")
	s2 := filepath.Join(dir, "s2.csv")

	var b1, b2 strings.Builder
	b1.WriteString("account_id,service_id,balance,price,status,expires_at,auto_prolong\n")
	b2.WriteString("account_id,service_id,balance,price,status,expires_at,auto_prolong\n")
	// 1 customer with 60 services: must count as EventsTotal = 1 customer (SmallSampleWarning = true).
	for i := 1; i <= 60; i++ {
		fmt.Fprintf(&b1, "acc_whale,srv_%02d,0,1000,active,2026-12-03,0\n", i)
		fmt.Fprintf(&b2, "acc_whale,srv_%02d,0,1000,deleted,2026-12-03,0\n", i)
	}
	if err := os.WriteFile(s1, []byte(b1.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s2, []byte(b2.String()), 0o600); err != nil {
		t.Fatal(err)
	}

	res, err := Run(context.Background(), Options{
		Snapshots: []SnapshotSpec{
			{Path: s1, AsOf: mustDate(t, "2026-12-01")},
			{Path: s2, AsOf: mustDate(t, "2026-12-20")}, // 19-day gap -> LargeGapWarning = true
		},
		ConfirmDrop: true,
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if res.EventsTotal != 1 || res.ServiceEventsTotal != 60 {
		t.Fatalf("expected 1 unique customer and 60 service events, got events=%d svc=%d", res.EventsTotal, res.ServiceEventsTotal)
	}
	if !res.SmallSampleWarning {
		t.Fatalf("expected SmallSampleWarning=true for 1 unique customer")
	}
	if !res.LargeGapWarning || res.MaxSnapshotGapDays != 19 {
		t.Fatalf("expected LargeGapWarning=true (19d), got %v (%d)", res.LargeGapWarning, res.MaxSnapshotGapDays)
	}
	if res.ActiveOnly.AccountsResolved != 1 || res.ActiveOnly.AccountsChurned != 1 {
		t.Fatalf("unexpected ActiveOnly metrics: %+v", res.ActiveOnly)
	}
}

func TestBacktest_Wave1_TwoFile_MinLoss_Metrics_FreeService_AndPriorPaymentTerm(t *testing.T) {
	t.Run("ParseSnapshotsFlag two-file syntax", func(t *testing.T) {
		specs, err := ParseSnapshotsFlag("s1.csv+c1.csv:2026-10-01,s2.csv+c2.csv:2026-11-01")
		if err != nil {
			t.Fatalf("ParseSnapshotsFlag split failed: %v", err)
		}
		if specs[0].Path != "s1.csv" || specs[0].ClientsPath != "c1.csv" {
			t.Fatalf("unexpected spec[0]: %+v", specs[0])
		}
		for _, bad := range []string{
			"s1.csv+:2026-10-01,s2.csv:2026-11-01",
			"+c1.csv:2026-10-01,s2.csv:2026-11-01",
			"a+b+c:2026-10-01,s2.csv:2026-11-01",
		} {
			if _, err := ParseSnapshotsFlag(bad); err == nil {
				t.Fatalf("expected error for %q", bad)
			}
		}
	})

	dir := t.TempDir()
	s1 := filepath.Join(dir, "s1.csv")
	c1 := filepath.Join(dir, "c1.csv")
	s2 := filepath.Join(dir, "s2.csv")
	c2 := filepath.Join(dir, "c2.csv")

	// acc_hi: monthly 5000 (high risk, churns in s2, payment_term illegally changes to year in s2 -> must still count 5000/mo churned MRR!).
	//         Also has a FREE suspended service (price=0) -> must NOT mark acc_hi as non-active in ActiveOnly!
	// acc_lo: monthly 1000 (low risk, churns in s2; excluded when MinLossMinor=100_000).
	writeTestFile(t, s1, strings.Join([]string{
		"account_id,service_id,price,payment_term,status,expires_at,auto_prolong",
		"acc_hi,srv_hi,5000,month,active,2026-12-03,0",
		"acc_hi,srv_free,0,month,suspended,2026-12-01,0",
		"acc_lo,srv_lo,1000,month,active,2026-12-25,1",
	}, "\n"))
	writeTestFile(t, c1, strings.Join([]string{
		"account_id,display_name,balance",
		"acc_hi,ООО Хай,0",
		"acc_lo,ИП Лоу,5000",
	}, "\n"))
	writeTestFile(t, s2, strings.Join([]string{
		"account_id,service_id,price,payment_term,status,expires_at,auto_prolong",
		"acc_hi,srv_hi,5000,year,cancelled,2026-12-03,0",
		"acc_hi,srv_free,0,month,suspended,2026-12-01,0",
		"acc_lo,srv_lo,1000,month,cancelled,2026-12-25,1",
	}, "\n"))
	writeTestFile(t, c2, strings.Join([]string{
		"account_id,display_name,balance",
		"acc_hi,ООО Хай,0",
		"acc_lo,ИП Лоу,5000",
	}, "\n"))

	resAll, err := Run(context.Background(), Options{
		Snapshots: []SnapshotSpec{
			{Path: s1, ClientsPath: c1, AsOf: mustDate(t, "2026-12-01")},
			{Path: s2, ClientsPath: c2, AsOf: mustDate(t, "2026-12-08")},
		},
	})
	if err != nil {
		t.Fatalf("Run two-file failed: %v", err)
	}
	if resAll.All.AccountsResolved != 2 || resAll.All.AccountsChurned != 2 {
		t.Fatalf("expected 2 resolved/churned, got %+v", resAll.All)
	}
	if resAll.ActiveOnly.AccountsResolved != 2 {
		t.Fatalf("free suspended service must NOT exclude acc_hi from ActiveOnly, got %+v", resAll.ActiveOnly)
	}
	// Churned MRR = 5000 + 1000 = 6000 RUB = 600_000 minor (NOT 5000/12 + 1000).
	if resAll.TotalChurnedMRR != 600_000 || resAll.HighChurnedMRR != 500_000 {
		t.Fatalf("expected TotalChurnedMRR=600000, HighChurnedMRR=500000 (using prior payment_term), got total=%d high=%d", resAll.TotalChurnedMRR, resAll.HighChurnedMRR)
	}
	assertApprox(t, resAll.All.QueueShare, 0.5, "queue_share")
	assertApprox(t, resAll.All.ChurnRecall, 0.5, "churn_recall")

	var textBuf bytes.Buffer
	if err := FormatText(&textBuf, resAll); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(textBuf.String(), "queue_share: 50.0%") || !strings.Contains(textBuf.String(), "churn_recall: 50.0%") {
		t.Fatalf("FormatText missing queue_share/churn_recall:\n%s", textBuf.String())
	}

	var cmpBuf bytes.Buffer
	if err := FormatComparisonText(&cmpBuf, []Result{resAll}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(cmpBuf.String(), "Queue%") || !strings.Contains(cmpBuf.String(), "Recall%") {
		t.Fatalf("FormatComparisonText missing Queue%%/Recall%%:\n%s", cmpBuf.String())
	}

	// MinLossMinor filters out acc_lo (expected_loss < 100_000).
	resMinLoss, err := Run(context.Background(), Options{
		Snapshots: []SnapshotSpec{
			{Path: s1, ClientsPath: c1, AsOf: mustDate(t, "2026-12-01")},
			{Path: s2, ClientsPath: c2, AsOf: mustDate(t, "2026-12-08")},
		},
		MinLossMinor: 100_000,
	})
	if err != nil {
		t.Fatalf("Run with MinLossMinor failed: %v", err)
	}
	if resMinLoss.All.AccountsResolved != 1 || resMinLoss.HighChurnedMRR != 500_000 {
		t.Fatalf("MinLossMinor expected only 1 account (acc_hi), got %+v", resMinLoss.All)
	}
}
