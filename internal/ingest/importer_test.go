package ingest_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"norisk/internal/cohort"
	"norisk/internal/domain"
	"norisk/internal/ingest"
	"norisk/internal/report"
	"norisk/internal/storage"
)

func fixturePath(name string) string {
	return filepath.Join("..", "..", "docs", "fixtures", name)
}

func openTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := storage.OpenInMemory(context.Background())
	if err != nil {
		t.Fatalf("open in-memory db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func lookupAccountID(t *testing.T, db *sql.DB, extID string) int64 {
	t.Helper()
	var id int64
	if err := db.QueryRow(`SELECT id FROM accounts WHERE external_id = ?`, extID).Scan(&id); err != nil {
		t.Fatalf("lookup account %s: %v", extID, err)
	}
	return id
}

func TestGolden_Snapshot1_Snapshot2_AndReport30d(t *testing.T) {
	// Source: docs/fixtures/snapshot_1.csv, snapshot_2.csv, expected.json (G1-G5 + report_30d).
	expRaw, err := os.ReadFile(fixturePath("expected.json"))
	if err != nil {
		t.Fatalf("read expected.json: %v", err)
	}

	type expectedMetric struct {
		CustomersResolved   int   `json:"customers_resolved"`
		Renewed             int   `json:"renewed"`
		Churned             int   `json:"churned"`
		Mixed               int   `json:"mixed"`
		RenewedRevenueMinor int64 `json:"renewed_revenue_minor"`
	}
	var expected struct {
		Snapshot1 struct {
			File          string `json:"file"`
			AsOf          string `json:"as_of"`
			AccountsTotal int    `json:"accounts_total"`
			ScoredCount   int    `json:"scored_count"`
			NoScoreCount  int    `json:"no_score_count"`
			Accounts      map[string]struct {
				ScoreStatus       string  `json:"score_status"`
				RiskScore         *int    `json:"risk_score"`
				ExpectedLossMinor *int64  `json:"expected_loss_minor"`
				LossBucket        *string `json:"loss_bucket"`
				BalanceMinor      *int64  `json:"balance_minor"`
			} `json:"accounts"`
		} `json:"snapshot_1"`
		Snapshot2 struct {
			File                    string `json:"file"`
			AsOf                    string `json:"as_of"`
			AssignmentsBeforeImport map[string]struct {
				Cohort        string `json:"cohort"`
				ContactStatus string `json:"contact_status"`
			} `json:"assignments_before_import"`
			ExpectedEvents []struct {
				ServiceID     string `json:"service_id"`
				AccountID     string `json:"account_id"`
				EventType     string `json:"event_type"`
				Cohort        string `json:"cohort"`
				ContactStatus string `json:"contact_status"`
				AmountMinor   int64  `json:"amount_minor"`
			} `json:"expected_events"`
			Report30d struct {
				SmallSampleWarning bool           `json:"small_sample_warning"`
				WorkITT            expectedMetric `json:"work_itt"`
				WorkBreakdown      struct {
					Contacted expectedMetric `json:"contacted"`
					Skipped   expectedMetric `json:"skipped"`
					None      expectedMetric `json:"none"`
				} `json:"work_breakdown"`
				Control expectedMetric `json:"control"`
			} `json:"report_30d"`
		} `json:"snapshot_2"`
	}
	if err := json.Unmarshal(expRaw, &expected); err != nil {
		t.Fatalf("unmarshal expected.json: %v", err)
	}

	ctx := context.Background()
	db := openTestDB(t)
	imp := ingest.NewImporter(db, ingest.Options{
		ControlPercent: 30,
		MinLossMinor:   0,
		VIPLossMinor:   0,
		WindowDays:     30,
		Currency:       "RUB",
	}, nil)
	t.Cleanup(imp.Close)
	cohortSvc := cohort.NewService(db)
	reportSvc := report.NewService(db)

	asOf1, _ := time.Parse(time.RFC3339, expected.Snapshot1.AsOf)
	f1, err := os.Open(fixturePath(expected.Snapshot1.File))
	if err != nil {
		t.Fatalf("open snapshot_1: %v", err)
	}
	defer f1.Close()

	res1, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader:    f1,
		Source:    domain.RunSourceCSV,
		AsOf:      asOf1,
		SessionID: "sess-1",
	})
	if err != nil {
		t.Fatalf("import snapshot_1: %v", err)
	}
	if res1.Status != domain.RunStatusCompleted {
		t.Fatalf("snapshot_1 status: got %q, want completed", res1.Status)
	}
	if res1.AccountsTotal != expected.Snapshot1.AccountsTotal ||
		res1.ScoredCount != expected.Snapshot1.ScoredCount ||
		res1.NoScoreCount != expected.Snapshot1.NoScoreCount {
		t.Fatalf("snapshot_1 counts mismatch: got (%d,%d,%d), want (%d,%d,%d)",
			res1.AccountsTotal, res1.ScoredCount, res1.NoScoreCount,
			expected.Snapshot1.AccountsTotal, expected.Snapshot1.ScoredCount, expected.Snapshot1.NoScoreCount)
	}

	// Verify DB accounts match expected.json (including NULL semantics).
	for extID, want := range expected.Snapshot1.Accounts {
		var (
			status  string
			score   sql.NullInt64
			expLoss sql.NullInt64
			bal     sql.NullInt64
		)
		if err := db.QueryRow(`
			SELECT score_status, risk_score, expected_loss_minor, balance_minor
			FROM accounts WHERE external_id = ?
		`, extID).Scan(&status, &score, &expLoss, &bal); err != nil {
			t.Fatalf("select account %s: %v", extID, err)
		}
		if status != want.ScoreStatus {
			t.Errorf("%s score_status = %q, want %q", extID, status, want.ScoreStatus)
		}
		if (want.RiskScore == nil) != !score.Valid || (want.RiskScore != nil && int(score.Int64) != *want.RiskScore) {
			t.Errorf("%s risk_score = %+v, want %v", extID, score, want.RiskScore)
		}
		if (want.ExpectedLossMinor == nil) != !expLoss.Valid || (want.ExpectedLossMinor != nil && expLoss.Int64 != *want.ExpectedLossMinor) {
			t.Errorf("%s expected_loss_minor = %+v, want %v", extID, expLoss, want.ExpectedLossMinor)
		}
		if (want.BalanceMinor == nil) != !bal.Valid || (want.BalanceMinor != nil && bal.Int64 != *want.BalanceMinor) {
			t.Errorf("%s balance_minor = %+v, want %v", extID, bal, want.BalanceMinor)
		}
	}

	// Verify deterministic cohort assignments match expected.json without manual overrides.
	for extID, wantAsgn := range expected.Snapshot2.AssignmentsBeforeImport {
		var gotCohort string
		if err := db.QueryRow(`
			SELECT wa.cohort
			FROM work_assignments wa
			JOIN accounts a ON a.id = wa.account_id
			WHERE a.external_id = ? AND wa.is_active = 1
		`, extID).Scan(&gotCohort); err != nil {
			t.Fatalf("select assignment for %s: %v", extID, err)
		}
		if gotCohort != wantAsgn.Cohort {
			t.Fatalf("%s cohort = %q, want %q", extID, gotCohort, wantAsgn.Cohort)
		}
	}

	// Verify re-importing snapshot_1 inside the 30-day window keeps cohorts frozen.
	f1Again, err := os.Open(fixturePath(expected.Snapshot1.File))
	if err != nil {
		t.Fatalf("reopen snapshot_1: %v", err)
	}
	defer f1Again.Close()
	if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader: f1Again,
		Source: domain.RunSourceCSV,
		AsOf:   asOf1.Add(24 * time.Hour),
	}); err != nil {
		t.Fatalf("reimport snapshot_1: %v", err)
	}
	var activeAsgnCount int
	if err := db.QueryRow(`SELECT COUNT(1) FROM work_assignments WHERE is_active = 1`).Scan(&activeAsgnCount); err != nil {
		t.Fatalf("count active assignments: %v", err)
	}
	if activeAsgnCount != 3 {
		t.Fatalf("expected still 3 frozen active assignments after reimport, got %d", activeAsgnCount)
	}

	// Record operator actions per expected.json: acc_101 -> contacted, acc_102 -> skipped.
	acc101ID := lookupAccountID(t, db, "acc_101")
	acc102ID := lookupAccountID(t, db, "acc_102")
	if _, err := cohortSvc.RecordAction(ctx, cohort.ActionRequest{
		AccountID:  acc101ID,
		OperatorID: "Иван",
		Status:     domain.ActionStatusContacted,
		Note:       "Позвонили клиенту",
	}); err != nil {
		t.Fatalf("record contacted on acc_101: %v", err)
	}
	if _, err := cohortSvc.RecordAction(ctx, cohort.ActionRequest{
		AccountID:  acc102ID,
		OperatorID: "Иван",
		Status:     domain.ActionStatusSkipped,
	}); err != nil {
		t.Fatalf("record skipped on acc_102: %v", err)
	}

	// Import snapshot_2.csv.
	asOf2, _ := time.Parse(time.RFC3339, expected.Snapshot2.AsOf)
	f2, err := os.Open(fixturePath(expected.Snapshot2.File))
	if err != nil {
		t.Fatalf("open snapshot_2: %v", err)
	}
	defer f2.Close()

	res2, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader:    f2,
		Source:    domain.RunSourceCSV,
		AsOf:      asOf2,
		SessionID: "sess-1",
	})
	if err != nil {
		t.Fatalf("import snapshot_2: %v", err)
	}
	if res2.RenewedEvents != 2 || res2.ChurnedEvents != 2 {
		t.Fatalf("expected 2 renewed + 2 churned events, got %d renewed + %d churned", res2.RenewedEvents, res2.ChurnedEvents)
	}

	// Verify every service_event matches expected.json and detected_at == as_of.
	rows, err := db.Query(`
		SELECT s.external_id, a.external_id, se.event_type, se.cohort, se.contact_status, se.amount_minor, se.detected_at
		FROM service_events se
		JOIN services s ON s.id = se.service_id
		JOIN accounts a ON a.id = se.account_id
		ORDER BY s.external_id ASC
	`)
	if err != nil {
		t.Fatalf("query service_events: %v", err)
	}
	defer rows.Close()

	type gotEvent struct {
		ServiceID     string
		AccountID     string
		EventType     string
		Cohort        string
		ContactStatus string
		AmountMinor   int64
		DetectedAt    string
	}
	var gotEvents []gotEvent
	for rows.Next() {
		var e gotEvent
		if err := rows.Scan(&e.ServiceID, &e.AccountID, &e.EventType, &e.Cohort, &e.ContactStatus, &e.AmountMinor, &e.DetectedAt); err != nil {
			t.Fatalf("scan event: %v", err)
		}
		gotEvents = append(gotEvents, e)
	}
	if len(gotEvents) != len(expected.Snapshot2.ExpectedEvents) {
		t.Fatalf("events count: got %d, want %d: %+v", len(gotEvents), len(expected.Snapshot2.ExpectedEvents), gotEvents)
	}
	for i, wantEv := range expected.Snapshot2.ExpectedEvents {
		ge := gotEvents[i]
		if ge.ServiceID != wantEv.ServiceID || ge.AccountID != wantEv.AccountID ||
			ge.EventType != wantEv.EventType || ge.Cohort != wantEv.Cohort ||
			ge.ContactStatus != wantEv.ContactStatus || ge.AmountMinor != wantEv.AmountMinor {
			t.Errorf("event[%d] mismatch:\ngot:  %+v\nwant: %+v", i, ge, wantEv)
		}
		if ge.DetectedAt != expected.Snapshot2.AsOf {
			t.Errorf("event[%d] detected_at = %q, want %q", i, ge.DetectedAt, expected.Snapshot2.AsOf)
		}
	}

	// Verify report_30d matches expected.json.
	rep, err := reportSvc.BuildReport(ctx, report.Filter{
		WindowDays:   30,
		MinLossMinor: 0,
	})
	if err != nil {
		t.Fatalf("BuildReport: %v", err)
	}

	assertMetric := func(name string, got report.CohortMetrics, want expectedMetric) {
		t.Helper()
		if got.CustomersResolved != want.CustomersResolved ||
			got.Renewed != want.Renewed ||
			got.Churned != want.Churned ||
			got.Mixed != want.Mixed ||
			got.RenewedRevenueMinor != want.RenewedRevenueMinor {
			t.Errorf("%s mismatch: got %+v, want %+v", name, got, want)
		}
	}

	if rep.LowSampleWarning != expected.Snapshot2.Report30d.SmallSampleWarning {
		t.Errorf("small_sample_warning = %v, want %v", rep.LowSampleWarning, expected.Snapshot2.Report30d.SmallSampleWarning)
	}
	assertMetric("work_itt", rep.Work, expected.Snapshot2.Report30d.WorkITT)
	assertMetric("work_breakdown.contacted", rep.WorkBreakdown.Contacted, expected.Snapshot2.Report30d.WorkBreakdown.Contacted)
	assertMetric("work_breakdown.skipped", rep.WorkBreakdown.Skipped, expected.Snapshot2.Report30d.WorkBreakdown.Skipped)
	assertMetric("work_breakdown.none", rep.WorkBreakdown.NoAction, expected.Snapshot2.Report30d.WorkBreakdown.None)
	assertMetric("control", rep.Control, expected.Snapshot2.Report30d.Control)
}

func TestGolden_DropGuardrail_G6_AndConfirmPending(t *testing.T) {
	// Source: docs/fixtures/snapshot_drop_base.csv, snapshot_drop_30pct.csv, expected.json (drop_guardrail_g6).
	expRaw, err := os.ReadFile(fixturePath("expected.json"))
	if err != nil {
		t.Fatalf("read expected.json: %v", err)
	}
	var expected struct {
		G6 struct {
			BaseFile             string  `json:"base_file"`
			NextFile             string  `json:"next_file"`
			MissingActiveCount   int     `json:"missing_active_count"`
			MissingActiveRatio   float64 `json:"missing_active_ratio"`
			ExpectedStatus       string  `json:"expected_run_status_without_confirm"`
			ExpectedChurnedCount int     `json:"expected_churned_written_without_confirm"`
		} `json:"drop_guardrail_g6"`
	}
	if err := json.Unmarshal(expRaw, &expected); err != nil {
		t.Fatalf("unmarshal expected.json: %v", err)
	}

	ctx := context.Background()
	db := openTestDB(t)

	var clockMu sync.Mutex
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	pending := ingest.NewPendingStore(10 * time.Minute).WithClock(func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	})
	t.Cleanup(pending.Close)
	imp := ingest.NewImporter(db, ingest.Options{ControlPercent: 30, WindowDays: 30}, pending)

	fBase, err := os.Open(fixturePath(expected.G6.BaseFile))
	if err != nil {
		t.Fatalf("open base fixture: %v", err)
	}
	defer fBase.Close()
	if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader:    fBase,
		AsOf:      time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		SessionID: "sess-owner",
	}); err != nil {
		t.Fatalf("import base: %v", err)
	}

	// Import 30% drop without confirm_drop.
	fDrop, err := os.Open(fixturePath(expected.G6.NextFile))
	if err != nil {
		t.Fatalf("open drop fixture: %v", err)
	}
	defer fDrop.Close()
	res, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader:      fDrop,
		AsOf:        time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC),
		SessionID:   "sess-owner",
		ConfirmDrop: false,
	})
	if err != nil {
		t.Fatalf("import drop without confirm returned unexpected error: %v", err)
	}
	if res.Status != expected.G6.ExpectedStatus {
		t.Fatalf("status = %q, want %q", res.Status, expected.G6.ExpectedStatus)
	}
	if res.MissingActiveCount != expected.G6.MissingActiveCount {
		t.Fatalf("missing_active_count = %d, want %d", res.MissingActiveCount, expected.G6.MissingActiveCount)
	}
	if math.Abs(res.MissingRatio-expected.G6.MissingActiveRatio) > 1e-9 {
		t.Fatalf("missing_active_ratio = %v, want %v", res.MissingRatio, expected.G6.MissingActiveRatio)
	}
	if res.PendingToken == "" {
		t.Fatalf("expected non-empty pending_token")
	}

	// Verify 0 churned written and all 10 services still active.
	var churnedCnt, activeCnt int
	if err := db.QueryRow(`SELECT COUNT(1) FROM service_events WHERE event_type = 'churned'`).Scan(&churnedCnt); err != nil {
		t.Fatalf("count churned events: %v", err)
	}
	if err := db.QueryRow(`SELECT COUNT(1) FROM services WHERE status = 'active'`).Scan(&activeCnt); err != nil {
		t.Fatalf("count active services: %v", err)
	}
	if churnedCnt != expected.G6.ExpectedChurnedCount {
		t.Fatalf("churned count without confirm = %d, want %d", churnedCnt, expected.G6.ExpectedChurnedCount)
	}
	if activeCnt != 10 {
		t.Fatalf("services were mutated on awaiting_confirm: active=%d, want 10", activeCnt)
	}

	// Reject wrong sessionID without consuming the token.
	if _, err := imp.ConfirmPending(ctx, ingest.ConfirmRequest{
		PendingToken: res.PendingToken,
		SessionID:    "sess-attacker",
	}); !errors.Is(err, ingest.ErrPendingSessionMismatch) {
		t.Fatalf("expected ErrPendingSessionMismatch, got %v", err)
	}

	// Confirm with valid sessionID.
	confirmed, err := imp.ConfirmPending(ctx, ingest.ConfirmRequest{
		PendingToken: res.PendingToken,
		SessionID:    "sess-owner",
	})
	if err != nil {
		t.Fatalf("ConfirmPending failed: %v", err)
	}
	if confirmed.Status != domain.RunStatusCompleted || confirmed.ChurnedEvents != 3 {
		t.Fatalf("unexpected confirmed result: %+v", confirmed)
	}

	// Verify 3 churned events with NULL new_expires_at and 3 services marked deleted.
	var nullNewExpCnt, deletedSvcCnt int
	if err := db.QueryRow(`SELECT COUNT(1) FROM service_events WHERE event_type = 'churned' AND new_expires_at IS NULL`).Scan(&nullNewExpCnt); err != nil {
		t.Fatalf("count null-expires churned events: %v", err)
	}
	if err := db.QueryRow(`SELECT COUNT(1) FROM services WHERE status = 'deleted'`).Scan(&deletedSvcCnt); err != nil {
		t.Fatalf("count deleted services: %v", err)
	}
	if nullNewExpCnt != 3 || deletedSvcCnt != 3 {
		t.Fatalf("expected 3 null-expires churned & 3 deleted services, got (%d, %d)", nullNewExpCnt, deletedSvcCnt)
	}

	// Reusing one-time token must fail.
	if _, err := imp.ConfirmPending(ctx, ingest.ConfirmRequest{
		PendingToken: res.PendingToken,
		SessionID:    "sess-owner",
	}); !errors.Is(err, ingest.ErrPendingNotFound) {
		t.Fatalf("expected ErrPendingNotFound on replay, got %v", err)
	}

	// Expired token test.
	clockMu.Lock()
	curNow := now
	clockMu.Unlock()
	tokenExp, err := pending.Put("sess-exp", ingest.PendingImport{Source: domain.RunSourceCSV, AsOf: curNow})
	if err != nil {
		t.Fatalf("put pending: %v", err)
	}
	clockMu.Lock()
	now = now.Add(11 * time.Minute)
	clockMu.Unlock()
	if _, err := imp.ConfirmPending(ctx, ingest.ConfirmRequest{
		PendingToken: tokenExp,
		SessionID:    "sess-exp",
	}); !errors.Is(err, ingest.ErrPendingExpired) {
		t.Fatalf("expected ErrPendingExpired after TTL, got %v", err)
	}
}

func TestDropGuardrail_NotTriggeredWhenPrevActiveLessThan5(t *testing.T) {
	// Source: docs/test-plan.md & docs/csv-contract.md (guardrail requires prev_active >= 5).
	ctx := context.Background()
	db := openTestDB(t)
	imp := ingest.NewImporter(db, ingest.Options{ControlPercent: 30, WindowDays: 30}, nil)
	t.Cleanup(imp.Close)

	baseCSV := strings.Join([]string{
		"account_id,service_id,price,expires_at,status",
		"a1,s1,1000,2026-12-20,active",
		"a2,s2,1000,2026-12-20,active",
		"a3,s3,1000,2026-12-20,active",
		"a4,s4,1000,2026-12-20,active",
	}, "\n")
	if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader: strings.NewReader(baseCSV),
		AsOf:   time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("import 4-service base: %v", err)
	}

	drop50CSV := strings.Join([]string{
		"account_id,service_id,price,expires_at,status",
		"a1,s1,1000,2026-12-20,active",
		"a2,s2,1000,2026-12-20,active",
	}, "\n")
	res, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader: strings.NewReader(drop50CSV),
		AsOf:   time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("import 50pct drop with <5 prev services: %v", err)
	}
	if res.Status != domain.RunStatusCompleted || res.ChurnedEvents != 2 {
		t.Fatalf("expected completed with 2 churned, got %+v", res)
	}
}

func TestInvalidCSV_RejectedAtomicallyWithoutMutatingDBOrLeakingPII(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	imp := ingest.NewImporter(db, ingest.Options{ControlPercent: 30, WindowDays: 30}, nil)
	t.Cleanup(imp.Close)

	f1, err := os.Open(fixturePath("snapshot_1.csv"))
	if err != nil {
		t.Fatalf("open snapshot_1: %v", err)
	}
	defer f1.Close()
	if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader: f1,
		AsOf:   time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("import snapshot_1: %v", err)
	}

	fBad, err := os.Open(fixturePath("snapshot_invalid.csv"))
	if err != nil {
		t.Fatalf("open snapshot_invalid: %v", err)
	}
	defer fBad.Close()
	res, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader: fBad,
		AsOf:   time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC),
	})
	var valErr *domain.ValidationError
	if !errors.As(err, &valErr) {
		t.Fatalf("expected *domain.ValidationError, got %v", err)
	}
	if res.Status != domain.RunStatusRejected {
		t.Fatalf("expected status=rejected, got %q", res.Status)
	}

	// Verify DB state untouched and score_runs note contains no PII.
	var accCnt, svcCnt, evCnt int
	if err := db.QueryRow(`SELECT COUNT(1) FROM accounts`).Scan(&accCnt); err != nil {
		t.Fatalf("count accounts: %v", err)
	}
	if err := db.QueryRow(`SELECT COUNT(1) FROM services`).Scan(&svcCnt); err != nil {
		t.Fatalf("count services: %v", err)
	}
	if err := db.QueryRow(`SELECT COUNT(1) FROM service_events`).Scan(&evCnt); err != nil {
		t.Fatalf("count service_events: %v", err)
	}
	if accCnt != 5 || svcCnt != 6 || evCnt != 0 {
		t.Fatalf("DB mutated on invalid CSV: accounts=%d services=%d events=%d", accCnt, svcCnt, evCnt)
	}

	var runStatus, runNote string
	if err := db.QueryRow(`SELECT status, note FROM score_runs WHERE id = ?`, res.RunID).Scan(&runStatus, &runNote); err != nil {
		t.Fatalf("query rejected run: %v", err)
	}
	if runStatus != domain.RunStatusRejected {
		t.Fatalf("expected rejected run status, got %q", runStatus)
	}
	if strings.Contains(runNote, "secret-pii@example.test") || strings.Contains(runNote, "other-pii@example.test") {
		t.Fatalf("PII leaked into score_runs.note: %q", runNote)
	}
}

func TestAcceptanceScenario_SpecP1_TwoClients(t *testing.T) {
	// Source: docs/spec.md "Сценарий приёмки (шаг 4: фиксация исходов и сравнение групп)".
	// Client A (work, contacted) and Client B (control, no contact), both high risk (>=70), expiring in 5 days.
	// Note: with 5 days to expiry (+28), suspended or active? For active expiring in 5 days:
	// 28 (days=5) + 20 (bal=0) + 10 (auto=0) + 5 (new) = 63, or suspended -> floor 70;
	// OR 2 services expiring in 5 days -> still 67; let's use 2 active services with 1 expiring in 3 days or suspended,
	// OR check exact wording: "активными услугами, истекающими через 5 дней" -> wait: can an active client with 5-day expiry reach >=70?
	// Let's compute independently from docs/csv-contract.md:
	// 1 service expiring in 5d: 28 + 20 (bal=0) + 10 (auto=0) + 5 (tenure<60d) = 63.
	// With 3 active services each expiring in 5d (each score=63 >= 40): max(63) + 4*(3-1) = 71 >= 70!
	// Even better: each client has 3 active services (or 1 active expiring in 3d + 1 in 5d -> 75, or 3 active in 5d -> 71).
	// Using 3 active services expiring in 5 days satisfies BOTH "active services expiring in 5 days" AND "score >= 70"!
	// Wait: let's verify! Client A has 3 active services expiring in 5 days; 1 week later all 3 renewed (+1 month).
	// Client B has 3 active services expiring in 5 days; 1 week later all 3 cancelled (0% missing -> below 20% drop threshold).
	ctx := context.Background()
	db := openTestDB(t)
	imp := ingest.NewImporter(db, ingest.Options{ControlPercent: 30, MinLossMinor: 100_000, WindowDays: 30}, nil)
	t.Cleanup(imp.Close)
	cohortSvc := cohort.NewService(db)
	reportSvc := report.NewService(db)

	asOf1 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	snap1 := strings.Join([]string{
		"account_id,service_id,display_name,balance,plan_name,price,status,created_at,expires_at,auto_prolong",
		"client_A,srv_A1,Клиент А,0,VPS 1,2000,active,2026-11-15,2026-12-06,0",
		"client_A,srv_A2,Клиент А,0,VPS 2,2000,active,2026-11-15,2026-12-06,0",
		"client_A,srv_A3,Клиент А,0,VPS 3,2000,active,2026-11-15,2026-12-06,0",
		"client_B,srv_B1,Клиент Б,0,VPS 1,2000,active,2026-11-15,2026-12-06,0",
		"client_B,srv_B2,Клиент Б,0,VPS 2,2000,active,2026-11-15,2026-12-06,0",
		"client_B,srv_B3,Клиент Б,0,VPS 3,2000,active,2026-11-15,2026-12-06,0",
	}, "\n")

	if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{Reader: strings.NewReader(snap1), AsOf: asOf1}); err != nil {
		t.Fatalf("import snap1: %v", err)
	}

	// Deterministic 70/30 split in order client_A, client_B: client_A -> work, client_B -> control.
	idA := lookupAccountID(t, db, "client_A")
	idB := lookupAccountID(t, db, "client_B")

	if _, err := cohortSvc.RecordAction(ctx, cohort.ActionRequest{
		AccountID:  idA,
		OperatorID: "Оператор",
		Status:     domain.ActionStatusContacted,
	}); err != nil {
		t.Fatalf("contact client_A: %v", err)
	}
	if _, err := cohortSvc.RecordAction(ctx, cohort.ActionRequest{
		AccountID:  idB,
		OperatorID: "Оператор",
		Status:     domain.ActionStatusContacted,
	}); !errors.Is(err, cohort.ErrControlCohortForbidden) {
		t.Fatalf("expected ErrControlCohortForbidden for client_B, got %v", err)
	}

	asOf2 := asOf1.Add(7 * 24 * time.Hour)
	snap2 := strings.Join([]string{
		"account_id,service_id,display_name,balance,plan_name,price,status,created_at,expires_at,auto_prolong",
		"client_A,srv_A1,Клиент А,0,VPS 1,2000,active,2026-11-15,2027-01-06,0",
		"client_A,srv_A2,Клиент А,0,VPS 2,2000,active,2026-11-15,2027-01-06,0",
		"client_A,srv_A3,Клиент А,0,VPS 3,2000,active,2026-11-15,2027-01-06,0",
		"client_B,srv_B1,Клиент Б,0,VPS 1,2000,cancelled,2026-11-15,2026-12-06,0",
		"client_B,srv_B2,Клиент Б,0,VPS 2,2000,cancelled,2026-11-15,2026-12-06,0",
		"client_B,srv_B3,Клиент Б,0,VPS 3,2000,cancelled,2026-11-15,2026-12-06,0",
	}, "\n")

	if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{Reader: strings.NewReader(snap2), AsOf: asOf2}); err != nil {
		t.Fatalf("import snap2: %v", err)
	}

	rep, err := reportSvc.BuildReport(ctx, report.Filter{WindowDays: 30, MinLossMinor: 100_000})
	if err != nil {
		t.Fatalf("BuildReport: %v", err)
	}

	// Unique customer counts: A = 1 renewed in work (contacted), B = 1 churned in control.
	if rep.Work.CustomersResolved != 1 || rep.Work.Renewed != 1 || rep.Work.Churned != 0 {
		t.Errorf("unexpected work metrics: %+v", rep.Work)
	}
	if rep.WorkBreakdown.Contacted.Renewed != 1 {
		t.Errorf("unexpected work contacted breakdown: %+v", rep.WorkBreakdown.Contacted)
	}
	if rep.Control.CustomersResolved != 1 || rep.Control.Renewed != 0 || rep.Control.Churned != 1 {
		t.Errorf("unexpected control metrics: %+v", rep.Control)
	}
	if !rep.LowSampleWarning {
		t.Errorf("expected LowSampleWarning=true (<20 customers per group)")
	}
}

func TestActionChain_Contacted_Undone_Renewed_MapsToNone(t *testing.T) {
	// Source: docs/test-plan.md & docs/csv-contract.md ("contacted -> undone -> renewed => contact_status = 'none'").
	ctx := context.Background()
	db := openTestDB(t)
	now := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

	imp := ingest.NewImporter(db, ingest.Options{ControlPercent: 30, WindowDays: 30}, nil)
	t.Cleanup(imp.Close)
	cohortSvc := cohort.NewService(db).WithClock(func() time.Time { return now })
	reportSvc := report.NewService(db)

	snap1 := strings.Join([]string{
		"account_id,service_id,balance,price,status,created_at,expires_at,auto_prolong",
		"acc_1,srv_1,0,5000,active,2026-11-10,2026-12-03,0",
	}, "\n")
	if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader: strings.NewReader(snap1),
		AsOf:   time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("import snap1: %v", err)
	}

	acc1ID := lookupAccountID(t, db, "acc_1")
	if _, err := cohortSvc.RecordAction(ctx, cohort.ActionRequest{
		AccountID:  acc1ID,
		OperatorID: "Оператор",
		Status:     domain.ActionStatusContacted,
	}); err != nil {
		t.Fatalf("contacted: %v", err)
	}
	now = now.Add(5 * time.Minute)
	if _, err := cohortSvc.RecordAction(ctx, cohort.ActionRequest{
		AccountID:  acc1ID,
		OperatorID: "Оператор",
		Status:     domain.ActionStatusUndone,
	}); err != nil {
		t.Fatalf("undone: %v", err)
	}

	snap2 := strings.Join([]string{
		"account_id,service_id,balance,price,status,created_at,expires_at,auto_prolong",
		"acc_1,srv_1,0,5000,active,2026-11-10,2027-01-03,0",
	}, "\n")
	if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader: strings.NewReader(snap2),
		AsOf:   time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("import snap2: %v", err)
	}

	var contactStatus string
	if err := db.QueryRow(`SELECT contact_status FROM service_events WHERE event_type = 'renewed'`).Scan(&contactStatus); err != nil {
		t.Fatalf("query event: %v", err)
	}
	if contactStatus != domain.ContactStatusNone {
		t.Fatalf("expected contact_status='none' after undone, got %q", contactStatus)
	}

	rep, err := reportSvc.BuildReport(ctx, report.Filter{WindowDays: 30})
	if err != nil {
		t.Fatalf("BuildReport: %v", err)
	}
	if rep.WorkBreakdown.NoAction.Renewed != 1 || rep.WorkBreakdown.Contacted.Renewed != 0 {
		t.Fatalf("expected renewed in WorkBreakdown.NoAction, got breakdown=%+v", rep.WorkBreakdown)
	}
}

func TestWindowClosure_ClosesExpiredAndPreservesActive(t *testing.T) {
	// Source: docs/test-plan.md & docs/csv-contract.md (window_end_at < as_of -> is_active = 0).
	ctx := context.Background()
	db := openTestDB(t)
	imp := ingest.NewImporter(db, ingest.Options{ControlPercent: 30, WindowDays: 30}, nil)
	t.Cleanup(imp.Close)

	snapAt := func(expDate string) string {
		return strings.Join([]string{
			"account_id,service_id,balance,price,status,created_at,expires_at,auto_prolong",
			"acc_w,srv_w,0,5000,active,2026-11-15," + expDate + ",0",
		}, "\n")
	}

	// Run 1: 2026-12-01 => window [2026-12-01, 2026-12-31].
	if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader: strings.NewReader(snapAt("2026-12-03")),
		AsOf:   time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("run 1: %v", err)
	}

	var firstAsgnID int64
	if err := db.QueryRow(`SELECT id FROM work_assignments WHERE is_active = 1`).Scan(&firstAsgnID); err != nil {
		t.Fatalf("get first assignment: %v", err)
	}

	// Run 2 inside window (2026-12-20): assignment must stay active and unchanged.
	if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader: strings.NewReader(snapAt("2026-12-22")),
		AsOf:   time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("run 2: %v", err)
	}
	var stillID int64
	if err := db.QueryRow(`SELECT id FROM work_assignments WHERE is_active = 1`).Scan(&stillID); err != nil {
		t.Fatalf("get assignment after run 2: %v", err)
	}
	if stillID != firstAsgnID {
		t.Fatalf("active assignment changed inside window: got %d, want %d", stillID, firstAsgnID)
	}

	// Run 3 after window expiry (2027-01-05 > 2026-12-31): old assignment closes, new one created.
	if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader: strings.NewReader(snapAt("2027-01-07")),
		AsOf:   time.Date(2027, 1, 5, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("run 3: %v", err)
	}

	var oldActive int
	if err := db.QueryRow(`SELECT is_active FROM work_assignments WHERE id = ?`, firstAsgnID).Scan(&oldActive); err != nil {
		t.Fatalf("query old assignment: %v", err)
	}
	if oldActive != 0 {
		t.Fatalf("expected expired assignment is_active=0, got %d", oldActive)
	}

	var newAsgnID int64
	if err := db.QueryRow(`SELECT id FROM work_assignments WHERE is_active = 1`).Scan(&newAsgnID); err != nil {
		t.Fatalf("query new active assignment: %v", err)
	}
	if newAsgnID == firstAsgnID {
		t.Fatalf("expected new active assignment after old window closed")
	}
}

func TestPendingStore_ConcurrencyAndDeleteBySession(t *testing.T) {
	store := ingest.NewPendingStore(10 * time.Minute)
	t.Cleanup(store.Close)

	tok, err := store.Put("sess-logout", ingest.PendingImport{Source: domain.RunSourceCSV})
	if err != nil {
		t.Fatalf("put: %v", err)
	}
	store.DeleteBySession("sess-logout")
	if _, err := store.Consume(tok, "sess-logout"); !errors.Is(err, ingest.ErrPendingNotFound) {
		t.Fatalf("expected ErrPendingNotFound after DeleteBySession, got %v", err)
	}

	// Verify one-time consumption under concurrent goroutines with -race.
	raceTok, err := store.Put("sess-race", ingest.PendingImport{Source: domain.RunSourceCSV})
	if err != nil {
		t.Fatalf("put race: %v", err)
	}
	const workers = 8
	var wg sync.WaitGroup
	successes := make(chan bool, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, cErr := store.Consume(raceTok, "sess-race")
			successes <- (cErr == nil)
		}()
	}
	wg.Wait()
	close(successes)

	okCount := 0
	for ok := range successes {
		if ok {
			okCount++
		}
	}
	if okCount != 1 {
		t.Fatalf("expected exactly 1 successful one-time consume, got %d", okCount)
	}
}

func TestSubsecondExpiresAt_NoFalseRenewed(t *testing.T) {
	// Source: code review Critical #3 — re-importing identical CSV with subsecond RFC3339Nano expires_at must create 0 renewed events.
	ctx := context.Background()
	db := openTestDB(t)
	imp := ingest.NewImporter(db, ingest.Options{ControlPercent: 30, WindowDays: 30}, nil)
	t.Cleanup(imp.Close)

	csvData := strings.Join([]string{
		"account_id,service_id,price,expires_at,status",
		"acc_sub,srv_sub,1000,2026-12-04T00:00:00.500Z,active",
	}, "\n")

	if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader: strings.NewReader(csvData),
		AsOf:   time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("first import: %v", err)
	}

	res2, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader: strings.NewReader(csvData),
		AsOf:   time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("second import: %v", err)
	}
	if res2.RenewedEvents != 0 || res2.ChurnedEvents != 0 {
		t.Fatalf("expected 0 renewed and 0 churned on identical subsecond CSV, got renewed=%d churned=%d", res2.RenewedEvents, res2.ChurnedEvents)
	}
}

func TestEraseAccount_ReimportDoesNotResurrectPIIOrHijackServices(t *testing.T) {
	// Source: code review Critical #1 (152-FZ) — erased account must never be resurrected on re-import,
	// its services must never be hijacked/rebound, historical service_events must remain intact,
	// and RecordAction on the erased account must fail.
	ctx := context.Background()
	db := openTestDB(t)
	imp := ingest.NewImporter(db, ingest.Options{ControlPercent: 30, WindowDays: 30}, nil)
	t.Cleanup(imp.Close)
	cohortSvc := cohort.NewService(db)

	snap1 := strings.Join([]string{
		"account_id,service_id,display_name,email,balance,plan_name,price,status,created_at,expires_at,auto_prolong",
		"acc_pii,srv_pii_1,Иван Иванов,ivan@secret.test,0,VIP Сервер Иван,5000,active,2026-11-10,2026-12-03,0",
		"acc_pii,srv_pii_2,Иван Иванов,ivan@secret.test,0,Домен ivan.ru,1000,active,2026-11-10,2026-12-03,0",
		"acc_keep,srv_keep,ООО Остаёмся,keep@example.test,0,VPS Base,3000,active,2026-11-10,2026-12-03,0",
	}, "\n")
	if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader: strings.NewReader(snap1),
		AsOf:   time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("import snap1: %v", err)
	}

	// Produce a historical service_event before erasure.
	snap2 := strings.Join([]string{
		"account_id,service_id,display_name,email,balance,plan_name,price,status,created_at,expires_at,auto_prolong",
		"acc_pii,srv_pii_1,Иван Иванов,ivan@secret.test,0,VIP Сервер Иван,5000,active,2026-11-10,2027-01-03,0",
		"acc_pii,srv_pii_2,Иван Иванов,ivan@secret.test,0,Домен ivan.ru,1000,active,2026-11-10,2026-12-03,0",
		"acc_keep,srv_keep,ООО Остаёмся,keep@example.test,0,VPS Base,3000,active,2026-11-10,2027-01-03,0",
	}, "\n")
	if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader: strings.NewReader(snap2),
		AsOf:   time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("import snap2: %v", err)
	}

	erasedAccID := lookupAccountID(t, db, "acc_pii")
	if err := cohortSvc.EraseAccount(ctx, erasedAccID); err != nil {
		t.Fatalf("EraseAccount: %v", err)
	}

	// RecordAction on erased account must fail with ErrAccountErased (mapped to 409 Conflict).
	if _, err := cohortSvc.RecordAction(ctx, cohort.ActionRequest{
		AccountID:  erasedAccID,
		OperatorID: "Оператор",
		Status:     domain.ActionStatusContacted,
	}); !errors.Is(err, cohort.ErrAccountErased) {
		t.Fatalf("RecordAction on erased account: got %v, want ErrAccountErased", err)
	}

	// Re-import CSV containing the same erased external_id and service_external_ids.
	snap3 := strings.Join([]string{
		"account_id,service_id,display_name,email,balance,plan_name,price,status,created_at,expires_at,auto_prolong",
		"acc_pii,srv_pii_1,Иван Иванов,ivan@secret.test,0,VIP Сервер Иван,5000,active,2026-11-10,2027-02-03,0",
		"acc_pii,srv_pii_2,Иван Иванов,ivan@secret.test,0,Домен ivan.ru,1000,active,2026-11-10,2027-02-03,0",
		"acc_keep,srv_keep,ООО Остаёмся,keep@example.test,0,VPS Base,3000,active,2026-11-10,2027-02-03,0",
	}, "\n")
	if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader: strings.NewReader(snap3),
		AsOf:   time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("import snap3: %v", err)
	}

	// Verify 0 accounts with original external_id or PII, total accounts still 2 (erased + acc_keep).
	var totalAccs, piiAccs int
	if err := db.QueryRow(`SELECT COUNT(1) FROM accounts`).Scan(&totalAccs); err != nil {
		t.Fatalf("count accounts: %v", err)
	}
	if totalAccs != 2 {
		t.Fatalf("expected 2 accounts total (no resurrection), got %d", totalAccs)
	}
	if err := db.QueryRow(`
		SELECT COUNT(1) FROM accounts
		WHERE external_id = 'acc_pii' OR display_name = 'Иван Иванов' OR email = 'ivan@secret.test'
	`).Scan(&piiAccs); err != nil {
		t.Fatalf("count pii accounts: %v", err)
	}
	if piiAccs != 0 {
		t.Fatalf("found %d resurrected PII account rows", piiAccs)
	}

	// Verify erased client's services were anonymized and NOT rebound or resurrected.
	var piiSvcs, erasedSvcs int
	if err := db.QueryRow(`
		SELECT COUNT(1) FROM services
		WHERE external_id IN ('srv_pii_1', 'srv_pii_2') OR plan_name LIKE '%Иван%' OR plan_name LIKE '%ivan.ru%'
	`).Scan(&piiSvcs); err != nil {
		t.Fatalf("count pii services: %v", err)
	}
	if piiSvcs != 0 {
		t.Fatalf("found %d un-anonymized/resurrected service rows", piiSvcs)
	}
	if err := db.QueryRow(`
		SELECT COUNT(1) FROM services
		WHERE account_id = ? AND external_id LIKE 'erased:%' AND plan_name = ''
	`, erasedAccID).Scan(&erasedSvcs); err != nil {
		t.Fatalf("count erased services: %v", err)
	}
	if erasedSvcs != 2 {
		t.Fatalf("expected 2 anonymized services still owned by erased account, got %d", erasedSvcs)
	}

	// Verify historical service_events for the erased account are intact (1 renewed from snap2, none from snap3).
	var histEvents int
	if err := db.QueryRow(`SELECT COUNT(1) FROM service_events WHERE account_id = ?`, erasedAccID).Scan(&histEvents); err != nil {
		t.Fatalf("count historical events: %v", err)
	}
	if histEvents != 1 {
		t.Fatalf("expected 1 preserved historical service_event for erased account, got %d", histEvents)
	}
}

func TestDropGuardrail_Exact20PercentDoesNotTrigger(t *testing.T) {
	// Source: code review Minor #7 & docs/adr/003 (guardrail triggers only on STRICTLY > 20% missing).
	// 2 of 10 active services missing == exact 20% => must NOT pause, must complete with 2 churned events.
	ctx := context.Background()
	db := openTestDB(t)
	imp := ingest.NewImporter(db, ingest.Options{ControlPercent: 30, WindowDays: 30}, nil)
	t.Cleanup(imp.Close)

	var baseBuilder, nextBuilder strings.Builder
	baseBuilder.WriteString("account_id,service_id,price,expires_at,status\n")
	nextBuilder.WriteString("account_id,service_id,price,expires_at,status\n")
	for i := 1; i <= 10; i++ {
		line := fmt.Sprintf("a%02d,s%02d,1000,2026-12-20,active\n", i, i)
		baseBuilder.WriteString(line)
		if i <= 8 {
			nextBuilder.WriteString(line)
		}
	}

	if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader: strings.NewReader(baseBuilder.String()),
		AsOf:   time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("import base: %v", err)
	}

	res, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader: strings.NewReader(nextBuilder.String()),
		AsOf:   time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("import exact 20%% missing: %v", err)
	}
	if res.Status != domain.RunStatusCompleted {
		t.Fatalf("exact 20%% drop status = %q, want completed", res.Status)
	}
	if res.PendingToken != "" {
		t.Fatalf("expected empty pending token at exact 20%% drop, got %q", res.PendingToken)
	}
	if res.ChurnedEvents != 2 {
		t.Fatalf("expected 2 churned events at exact 20%% drop, got %d", res.ChurnedEvents)
	}
}

func TestConfirmPending_StaleReturnsErrPendingStale(t *testing.T) {
	// Source: code review Major #5 — if another import completes while a snapshot is awaiting_confirm,
	// ConfirmPending must return ErrPendingStale without mutating the database.
	ctx := context.Background()
	db := openTestDB(t)
	pending := ingest.NewPendingStore(10 * time.Minute)
	t.Cleanup(pending.Close)
	imp := ingest.NewImporter(db, ingest.Options{ControlPercent: 30, WindowDays: 30}, pending)

	fBase, err := os.Open(fixturePath("snapshot_drop_base.csv"))
	if err != nil {
		t.Fatalf("open base: %v", err)
	}
	defer fBase.Close()
	if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader:    fBase,
		AsOf:      time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		SessionID: "sess-1",
	}); err != nil {
		t.Fatalf("import base: %v", err)
	}

	// Pause a 30% drop snapshot (BaseScoreRunID = run #1).
	fDrop, err := os.Open(fixturePath("snapshot_drop_30pct.csv"))
	if err != nil {
		t.Fatalf("open drop: %v", err)
	}
	defer fDrop.Close()
	paused, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader:    fDrop,
		AsOf:      time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC),
		SessionID: "sess-1",
	})
	if err != nil || paused.Status != domain.RunStatusAwaitingConfirm {
		t.Fatalf("expected awaiting_confirm, got res=%+v err=%v", paused, err)
	}

	// Meanwhile another import completes and advances latest completed score_run_id.
	fIntervening, err := os.Open(fixturePath("snapshot_drop_base.csv"))
	if err != nil {
		t.Fatalf("reopen base: %v", err)
	}
	defer fIntervening.Close()
	if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader:    fIntervening,
		AsOf:      time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC),
		SessionID: "sess-2",
	}); err != nil {
		t.Fatalf("intervening import: %v", err)
	}

	// Confirming the stale pending token must fail with ErrPendingStale and write 0 churned events.
	if _, err := imp.ConfirmPending(ctx, ingest.ConfirmRequest{
		PendingToken: paused.PendingToken,
		SessionID:    "sess-1",
	}); !errors.Is(err, ingest.ErrPendingStale) {
		t.Fatalf("ConfirmPending stale: got %v, want ErrPendingStale", err)
	}

	var churnedCnt int
	if err := db.QueryRow(`SELECT COUNT(1) FROM service_events WHERE event_type = 'churned'`).Scan(&churnedCnt); err != nil {
		t.Fatalf("count churned: %v", err)
	}
	if churnedCnt != 0 {
		t.Fatalf("stale ConfirmPending mutated DB: churned=%d, want 0", churnedCnt)
	}
}

func TestImportCSV_OutOfOrderAsOf_ReturnsErrOutOfOrderSnapshot(t *testing.T) {
	// Source: code review Major #6 — importing a snapshot with as_of < latest completed as_of must fail
	// with ErrOutOfOrderSnapshot and leave DB completely untouched.
	ctx := context.Background()
	db := openTestDB(t)
	imp := ingest.NewImporter(db, ingest.Options{ControlPercent: 30, WindowDays: 30}, nil)
	t.Cleanup(imp.Close)

	f2, err := os.Open(fixturePath("snapshot_2.csv"))
	if err != nil {
		t.Fatalf("open snapshot_2: %v", err)
	}
	defer f2.Close()
	if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader: f2,
		AsOf:   time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("import 2026-12-08: %v", err)
	}

	var runsBefore, eventsBefore int
	if err := db.QueryRow(`SELECT COUNT(1) FROM score_runs`).Scan(&runsBefore); err != nil {
		t.Fatalf("count runs before: %v", err)
	}
	if err := db.QueryRow(`SELECT COUNT(1) FROM service_events`).Scan(&eventsBefore); err != nil {
		t.Fatalf("count events before: %v", err)
	}

	// Attempt to import an older snapshot (2026-12-01 < 2026-12-08).
	f1, err := os.Open(fixturePath("snapshot_1.csv"))
	if err != nil {
		t.Fatalf("open snapshot_1: %v", err)
	}
	defer f1.Close()
	if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader: f1,
		AsOf:   time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	}); !errors.Is(err, ingest.ErrOutOfOrderSnapshot) {
		t.Fatalf("expected ErrOutOfOrderSnapshot, got %v", err)
	}

	var runsAfter, eventsAfter int
	if err := db.QueryRow(`SELECT COUNT(1) FROM score_runs`).Scan(&runsAfter); err != nil {
		t.Fatalf("count runs after: %v", err)
	}
	if err := db.QueryRow(`SELECT COUNT(1) FROM service_events`).Scan(&eventsAfter); err != nil {
		t.Fatalf("count events after: %v", err)
	}
	if runsAfter != runsBefore || eventsAfter != eventsBefore {
		t.Fatalf("out-of-order import mutated DB: runs %d->%d, events %d->%d", runsBefore, runsAfter, eventsBefore, eventsAfter)
	}
}

func TestPendingStore_LimitsAndBackgroundCleanup(t *testing.T) {
	// Source: code review Major #5 — max 1 entry per session, max 16 globally, background TTL cleanup + clean Close().
	store := ingest.NewPendingStore(40 * time.Millisecond)
	t.Cleanup(store.Close)

	// Per-session limit = 1: second Put for same session evicts the first.
	tok1, err := store.Put("sess-same", ingest.PendingImport{Source: domain.RunSourceCSV})
	if err != nil {
		t.Fatalf("put tok1: %v", err)
	}
	tok2, err := store.Put("sess-same", ingest.PendingImport{Source: domain.RunSourceCSV})
	if err != nil {
		t.Fatalf("put tok2: %v", err)
	}
	if store.Len() != 1 {
		t.Fatalf("expected 1 entry for same session, got %d", store.Len())
	}
	if _, err := store.Consume(tok1, "sess-same"); !errors.Is(err, ingest.ErrPendingNotFound) {
		t.Fatalf("expected evicted tok1 to return ErrPendingNotFound, got %v", err)
	}
	if _, err := store.Consume(tok2, "sess-same"); err != nil {
		t.Fatalf("expected newest tok2 to succeed, got %v", err)
	}

	// Global cap = 16 across distinct sessions.
	for i := 0; i < 25; i++ {
		if _, err := store.Put(fmt.Sprintf("sess-%02d", i), ingest.PendingImport{Source: domain.RunSourceCSV}); err != nil {
			t.Fatalf("put %d: %v", i, err)
		}
	}
	if got := store.Len(); got > 16 {
		t.Fatalf("PendingStore exceeded global cap 16: got %d", got)
	}

	// Background cleanup removes expired entries without calling Consume/Put.
	deadline := time.Now().Add(1 * time.Second)
	for time.Now().Before(deadline) {
		if store.Len() == 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if got := store.Len(); got != 0 {
		t.Fatalf("background cleanup did not prune expired entries: remaining=%d", got)
	}

	// Close is idempotent and stops background goroutine cleanly.
	store.Close()
	store.Close()
}

func TestImportDiff_PromisedPaymentAndUpgradeReplacement(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	imp := ingest.NewImporter(db, ingest.Options{ControlPercent: 0, WindowDays: 30}, nil)
	t.Cleanup(imp.Close)

	snap1 := strings.Join([]string{
		"account_id,service_id,balance,price,payment_term,status,expires_at,auto_prolong",
		"acc_p,srv_p,0,5000,month,active,2026-12-03,0",
		"acc_u,srv_old,0,3000,month,active,2026-12-03,0",
	}, "\n")
	if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader: strings.NewReader(snap1),
		AsOf:   time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("import snap1: %v", err)
	}

	// +2 day shift (promised payment) must NOT record renewed; replaced srv_old -> srv_new (higher price) must NOT record churned.
	snap2 := strings.Join([]string{
		"account_id,service_id,balance,price,payment_term,status,expires_at,auto_prolong",
		"acc_p,srv_p,0,5000,month,active,2026-12-05,0",
		"acc_u,srv_new,0,5000,month,active,2027-01-03,0",
	}, "\n")
	res2, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader: strings.NewReader(snap2),
		AsOf:   time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("import snap2: %v", err)
	}
	if res2.RenewedEvents != 0 || res2.ChurnedEvents != 0 {
		t.Fatalf("expected 0 renewed / 0 churned for +2d shift and upgrade replacement, got renewed=%d churned=%d", res2.RenewedEvents, res2.ChurnedEvents)
	}
}

func TestImportDiff_Wave1_SmartDiff_OneToOne_MRR_SuspendedAndPersistence(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	imp := ingest.NewImporter(db, ingest.Options{ControlPercent: 0, WindowDays: 30}, nil)
	t.Cleanup(imp.Close)

	// Snap 1:
	// - acc_1to1: 3 active services (1000, 2000, 3000) -> in snap2 only 1 new active (2500) => covers at most 1 (1000 or 2000), other 2 churn!
	// - acc_susp_new: 1 active service (2000) -> replaced by 1 new SUSPENDED service (5000) => must churn!
	// - acc_mrr: 1 monthly service (3000/mo) -> replaced by 1 yearly service (12000/yr = 1000/mo MRR < 3000) => must churn!
	// - acc_susp_shift: 1 suspended service -> date shifts +30d while still suspended => must NOT write renewed!
	// - acc_disappear: 1 active service -> disappears completely in snap2 => nearest_payment_minor=NULL, top_factors_json=''!
	snap1 := strings.Join([]string{
		"account_id,service_id,balance,price,payment_term,status,expires_at,auto_prolong",
		"acc_1to1,s1_a,0,1000,month,active,2026-12-03,0",
		"acc_1to1,s1_b,0,2000,month,active,2026-12-03,0",
		"acc_1to1,s1_c,0,3000,month,active,2026-12-03,0",
		"acc_susp_new,s2_old,0,2000,month,active,2026-12-03,0",
		"acc_mrr,s3_old,0,3000,month,active,2026-12-03,0",
		"acc_susp_shift,s4_s,0,2000,month,suspended,2026-12-03,0",
		"acc_disappear,s5_d,0,2000,month,active,2026-12-03,0",
	}, "\n")
	if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader: strings.NewReader(snap1),
		AsOf:   time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("import snap1: %v", err)
	}

	// Verify persisted service_score, expected_loss_minor, factors_json, top_factors_json.
	var svcScore, svcLoss sql.NullInt64
	var factorsJSON, topFactorsJSON string
	if err := db.QueryRow(`SELECT service_score, expected_loss_minor, factors_json FROM services WHERE external_id = 's1_a'`).Scan(&svcScore, &svcLoss, &factorsJSON); err != nil {
		t.Fatalf("query persisted service scoring: %v", err)
	}
	if !svcScore.Valid || svcScore.Int64 <= 0 || !svcLoss.Valid || svcLoss.Int64 <= 0 || factorsJSON == "" {
		t.Fatalf("expected persisted service_score/loss/factors_json, got score=%+v loss=%+v json=%q", svcScore, svcLoss, factorsJSON)
	}
	if err := db.QueryRow(`SELECT top_factors_json FROM accounts WHERE external_id = 'acc_1to1'`).Scan(&topFactorsJSON); err != nil {
		t.Fatalf("query persisted account top_factors_json: %v", err)
	}
	if topFactorsJSON == "" {
		t.Fatal("expected non-empty accounts.top_factors_json")
	}

	snap2 := strings.Join([]string{
		"account_id,service_id,balance,price,payment_term,status,expires_at,auto_prolong",
		"acc_1to1,s1_new,0,2500,month,active,2027-01-03,0",
		"acc_susp_new,s2_new,0,5000,month,suspended,2027-01-03,0",
		"acc_mrr,s3_new,0,12000,year,active,2027-12-03,0",
		"acc_susp_shift,s4_s,0,2000,month,suspended,2027-01-03,0",
	}, "\n")
	res2, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader:      strings.NewReader(snap2),
		AsOf:        time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC),
		ConfirmDrop: true,
	})
	if err != nil {
		t.Fatalf("import snap2: %v", err)
	}
	// Renewed: 0 (acc_susp_shift stays suspended -> no renewed!).
	// Churned: acc_1to1 (2 of 3 churn), acc_susp_new (1), acc_mrr (1), acc_disappear (1) = 5 total.
	if res2.RenewedEvents != 0 || res2.ChurnedEvents != 5 {
		t.Fatalf("expected renewed=0, churned=5, got renewed=%d churned=%d", res2.RenewedEvents, res2.ChurnedEvents)
	}

	// Verify disappeared account wiped nearest_payment_minor and top_factors_json.
	var np sql.NullInt64
	var tf string
	if err := db.QueryRow(`SELECT nearest_payment_minor, top_factors_json FROM accounts WHERE external_id = 'acc_disappear'`).Scan(&np, &tf); err != nil {
		t.Fatalf("query disappeared account: %v", err)
	}
	if np.Valid || tf != "" {
		t.Fatalf("expected disappeared account nearest_payment_minor=NULL and top_factors_json='', got np=%+v tf=%q", np, tf)
	}

	// Verify both replaced and missing deleted services wiped stale service_score, expected_loss_minor, factors_json.
	for _, extID := range []string{"s1_a", "s1_b", "s1_c", "s5_d"} {
		var st string
		var sc, sl sql.NullInt64
		var fj string
		if err := db.QueryRow(`SELECT status, service_score, expected_loss_minor, factors_json FROM services WHERE external_id = ?`, extID).
			Scan(&st, &sc, &sl, &fj); err != nil {
			t.Fatalf("query deleted service %s: %v", extID, err)
		}
		if st != domain.ServiceStatusDeleted || sc.Valid || sl.Valid || fj != "" {
			t.Fatalf("service %s after deletion = status=%q score=%+v loss=%+v factors=%q, want deleted + NULL/NULL/''", extID, st, sc, sl, fj)
		}
	}
}

func TestImporter_SkipCohortAssignment(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	imp := ingest.NewImporter(db, ingest.Options{
		ControlPercent:       30,
		WindowDays:           30,
		SkipCohortAssignment: true,
	}, nil)
	t.Cleanup(imp.Close)

	csvData := "account_id,service_id,balance,price,status,expires_at,auto_prolong\nacc_1,srv_1,0,5000,active,2026-12-03,0\n"
	res, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader: strings.NewReader(csvData),
		AsOf:   time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("ImportCSV: %v", err)
	}
	if res.AssignedWork != 0 || res.AssignedControl != 0 || res.AssignedVIP != 0 {
		t.Fatalf("expected 0 cohort assignments when SkipCohortAssignment=true, got %+v", res)
	}
	var cnt int
	if err := db.QueryRow(`SELECT COUNT(1) FROM work_assignments`).Scan(&cnt); err != nil || cnt != 0 {
		t.Fatalf("expected 0 work_assignments in DB, got %d (err=%v)", cnt, err)
	}
}
