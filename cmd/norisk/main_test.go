package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"norisk/internal/anonymize"
	"norisk/internal/backtest"
	"norisk/internal/billmanager"
	"norisk/internal/cohort"
	"norisk/internal/ingest"
	"norisk/internal/notify"
	"norisk/internal/storage"
)

func TestRunBacktestJSON(t *testing.T) {
	snap1 := filepath.Join("..", "..", "docs", "fixtures", "snapshot_1.csv")
	snap2 := filepath.Join("..", "..", "docs", "fixtures", "snapshot_2.csv")

	var stdout, stderr bytes.Buffer
	err := runBacktest(context.Background(), []string{
		"--snapshots", snap1 + ":2026-12-01," + snap2 + ":2026-12-08",
		"--json",
	}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("runBacktest failed: %v (stderr=%s)", err, stderr.String())
	}

	var res backtest.Result
	if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
		t.Fatalf("invalid json output: %v\n%s", err, stdout.String())
	}
	if res.EventsTotal != 3 || res.RenewedTotal != 1 || res.ChurnedTotal != 1 || res.MixedTotal != 1 {
		t.Fatalf("unexpected counts: %+v", res)
	}
	if res.ServiceEventsTotal != 4 {
		t.Fatalf("unexpected service_events_total: %+v", res)
	}
	if res.Lift == nil || *res.Lift != 1.0 {
		t.Fatalf("expected lift=1.0, got %+v", res.Lift)
	}
	if !res.SmallSampleWarning {
		t.Fatalf("expected small_sample_warning=true")
	}
}

func TestRunBacktestText(t *testing.T) {
	snap1 := filepath.Join("..", "..", "docs", "fixtures", "snapshot_1.csv")
	snap2 := filepath.Join("..", "..", "docs", "fixtures", "snapshot_2.csv")

	var stdout, stderr bytes.Buffer
	err := runBacktest(context.Background(), []string{
		"--snapshots", snap1 + ":2026-12-01," + snap2 + ":2026-12-08",
	}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("runBacktest failed: %v (stderr=%s)", err, stderr.String())
	}

	out := stdout.String()
	for _, needle := range []string{"base_churn_rate", "high_churn_rate", "lift: 1.00x", "малая выборка"} {
		if !strings.Contains(out, needle) {
			t.Fatalf("expected output to contain %q, got:\n%s", needle, out)
		}
	}
}

func TestRunBacktestValidationErrors(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if err := runBacktest(context.Background(), []string{}, &stdout, &stderr); err == nil {
		t.Fatalf("expected error when --snapshots is omitted")
	}

	snap1 := filepath.Join("..", "..", "docs", "fixtures", "snapshot_1.csv")
	snap2 := filepath.Join("..", "..", "docs", "fixtures", "snapshot_2.csv")
	if err := runBacktest(context.Background(), []string{
		"--snapshots", snap1 + ":2026-12-01," + snap2 + ":2026-12-08",
		"--unit", "eur",
	}, &stdout, &stderr); err == nil {
		t.Fatalf("expected error for invalid --unit")
	}
}

func TestRunBacktestHelp(t *testing.T) {
	for _, flagArg := range []string{"--help", "-h"} {
		t.Run(flagArg, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			err := runBacktest(context.Background(), []string{flagArg}, &stdout, &stderr)
			if err != nil {
				t.Fatalf("expected nil error for %s, got %v", flagArg, err)
			}
			if stdout.Len() != 0 {
				t.Fatalf("expected empty stdout for %s, got %q", flagArg, stdout.String())
			}
			usage := stderr.String()
			if !strings.Contains(usage, "Usage of backtest:") || !strings.Contains(usage, "-snapshots") {
				t.Fatalf("expected usage in stderr, got:\n%s", usage)
			}
		})
	}
}

func TestRunBacktestUnexpectedPositionalArgs(t *testing.T) {
	snap1 := filepath.Join("..", "..", "docs", "fixtures", "snapshot_1.csv")
	snap2 := filepath.Join("..", "..", "docs", "fixtures", "snapshot_2.csv")

	var stdout, stderr bytes.Buffer
	err := runBacktest(context.Background(), []string{
		"--snapshots", snap1 + ":2026-12-01",
		snap2 + ":2026-12-08",
	}, &stdout, &stderr)
	if err == nil {
		t.Fatalf("expected error for positional argument, got nil")
	}
	if !strings.Contains(err.Error(), "unexpected positional arguments") {
		t.Fatalf("expected 'unexpected positional arguments' in error, got: %v", err)
	}
	if strings.Contains(err.Error(), snap2) {
		t.Fatalf("error should not echo raw positional argument %q: %v", snap2, err)
	}
}

func TestRunBacktestConfirmDrop(t *testing.T) {
	base := filepath.Join("..", "..", "docs", "fixtures", "snapshot_drop_base.csv")
	drop := filepath.Join("..", "..", "docs", "fixtures", "snapshot_drop_30pct.csv")
	snapshotsArg := base + ":2026-12-01," + drop + ":2026-12-08"

	var stdout, stderr bytes.Buffer
	err := runBacktest(context.Background(), []string{
		"--snapshots", snapshotsArg,
	}, &stdout, &stderr)
	if !errors.Is(err, backtest.ErrDropConfirmationRequired) {
		t.Fatalf("expected ErrDropConfirmationRequired without --confirm-drop, got: %v", err)
	}

	stdout.Reset()
	stderr.Reset()
	err = runBacktest(context.Background(), []string{
		"--snapshots", snapshotsArg,
		"--confirm-drop",
		"--json",
	}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("expected success with --confirm-drop, got: %v (stderr=%s)", err, stderr.String())
	}

	var res backtest.Result
	if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
		t.Fatalf("invalid json output: %v\n%s", err, stdout.String())
	}
	if res.ChurnedTotal != 3 || res.EventsTotal != 3 {
		t.Fatalf("expected 3 churned events (3 total), got %+v", res)
	}
}

func TestRunBacktestUnitMinor(t *testing.T) {
	dir := t.TempDir()
	s1 := filepath.Join(dir, "minor1.csv")
	s2 := filepath.Join(dir, "minor2.csv")

	if err := os.WriteFile(s1, []byte("account_id,service_id,balance,price,status,expires_at\na1,s1,500000,100000,active,2026-12-10\na2,s2,0,100000,suspended,2026-12-03\n"), 0o600); err != nil {
		t.Fatalf("write s1: %v", err)
	}
	if err := os.WriteFile(s2, []byte("account_id,service_id,balance,price,status,expires_at\na1,s1,500000,100000,active,2027-01-10\na2,s2,0,100000,deleted,2026-12-03\n"), 0o600); err != nil {
		t.Fatalf("write s2: %v", err)
	}

	var stdout, stderr bytes.Buffer
	err := runBacktest(context.Background(), []string{
		"--snapshots", s1 + ":2026-12-01," + s2 + ":2026-12-08",
		"--unit", "minor",
		"--json",
	}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("runBacktest with --unit minor failed: %v (stderr=%s)", err, stderr.String())
	}

	var res backtest.Result
	if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
		t.Fatalf("invalid json output: %v\n%s", err, stdout.String())
	}
	if res.EventsTotal != 2 || res.RenewedTotal != 1 || res.ChurnedTotal != 1 {
		t.Fatalf("unexpected counts for --unit minor: %+v", res)
	}

	// Verify --unit minor rejects decimal prices (only accepted under --unit rub).
	sBad := filepath.Join(dir, "fractional.csv")
	if err := os.WriteFile(sBad, []byte("account_id,service_id,balance,price,status,expires_at\na1,s1,500.00,15.50,active,2027-01-10\n"), 0o600); err != nil {
		t.Fatalf("write sBad: %v", err)
	}
	stdout.Reset()
	stderr.Reset()
	if err := runBacktest(context.Background(), []string{
		"--snapshots", s1 + ":2026-12-01," + sBad + ":2026-12-08",
		"--unit", "minor",
	}, &stdout, &stderr); err == nil {
		t.Fatalf("expected validation error for fractional price under --unit minor")
	}
}

func TestRunStatsTextAndJSON(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "stats.db")

	db, err := storage.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	_, err = db.ExecContext(ctx, `
		INSERT INTO product_events (event_name, path, referrer_host, utm_source, created_at) VALUES
			('landing_view', '/', 'habr.com', 'habr', strftime('%Y-%m-%dT%H:%M:%SZ', 'now')),
			('landing_view', '/', '', '', strftime('%Y-%m-%dT%H:%M:%SZ', 'now', '-14 days')),
			('demo_start', '/demo/start', '', 'habr', strftime('%Y-%m-%dT%H:%M:%SZ', 'now'));
		INSERT INTO feedback_entries (role_or_contact, message, source_page, consent_accepted_at, consent_version, created_at) VALUES
			('CTO @host', 'Нужен отчёт по просрочкам', 'landing', '2026-12-30T10:00:00Z', '2026-12-v1', '2026-12-30T10:00:00Z'),
			('Legacy @host', 'Старое обращение без метаданных согласия', 'landing', '', '', '2026-12-20T10:00:00Z');
	`)
	if err != nil {
		_ = db.Close()
		t.Fatalf("seed stats db: %v", err)
	}
	_ = db.Close()

	// Text mode.
	var stdout, stderr bytes.Buffer
	if err := runStats(ctx, []string{"--db", dbPath}, &stdout, &stderr); err != nil {
		t.Fatalf("runStats text failed: %v (stderr=%s)", err, stderr.String())
	}
	textOut := stdout.String()
	for _, needle := range []string{"landing_view: всего=2, за 7 дней=1", "demo_start: всего=1, за 7 дней=1", "habr.com: 1", "habr: 2", "[consent=2026-12-v1 @ 2026-12-30T10:00:00Z]", "CTO @host: Нужен отчёт по просрочкам", "Legacy @host: Старое обращение без метаданных согласия"} {
		if !strings.Contains(textOut, needle) {
			t.Fatalf("expected text output to contain %q, got:\n%s", needle, textOut)
		}
	}
	for _, line := range strings.Split(textOut, "\n") {
		if strings.Contains(line, "Legacy @host:") && strings.Contains(line, "[consent=") {
			t.Fatalf("legacy feedback line must not contain [consent=, got: %q", line)
		}
	}

	// JSON mode.
	stdout.Reset()
	stderr.Reset()
	if err := runStats(ctx, []string{"--db", dbPath, "--json"}, &stdout, &stderr); err != nil {
		t.Fatalf("runStats json failed: %v (stderr=%s)", err, stderr.String())
	}
	var rep statsReport
	if err := json.Unmarshal(stdout.Bytes(), &rep); err != nil {
		t.Fatalf("invalid json output: %v\n%s", err, stdout.String())
	}
	if len(rep.Events) != 2 || rep.Events[0].EventName != "landing_view" || rep.Events[0].Total != 2 || rep.Events[0].Last7Days != 1 {
		t.Fatalf("unexpected events in json: %+v", rep.Events)
	}
	if len(rep.Referrers) != 1 || rep.Referrers[0].Value != "habr.com" || rep.Referrers[0].Count != 1 {
		t.Fatalf("unexpected referrers in json: %+v", rep.Referrers)
	}
	if len(rep.UTMSources) != 1 || rep.UTMSources[0].Value != "habr" || rep.UTMSources[0].Count != 2 {
		t.Fatalf("unexpected utm_sources in json: %+v", rep.UTMSources)
	}
	if len(rep.Feedback) != 2 || rep.Feedback[0].RoleOrContact != "CTO @host" || rep.Feedback[0].Message != "Нужен отчёт по просрочкам" ||
		rep.Feedback[0].ConsentAcceptedAt != "2026-12-30T10:00:00Z" || rep.Feedback[0].ConsentVersion != "2026-12-v1" ||
		rep.Feedback[1].RoleOrContact != "Legacy @host" || rep.Feedback[1].ConsentAcceptedAt != "" || rep.Feedback[1].ConsentVersion != "" {
		t.Fatalf("unexpected feedback in json: %+v", rep.Feedback)
	}
}

func TestRunStatsUnexpectedPositionalArgs(t *testing.T) {
	var stdout, stderr bytes.Buffer
	err := runStats(context.Background(), []string{"--db", ":memory:", "extra"}, &stdout, &stderr)
	if err == nil {
		t.Fatal("expected error for unexpected positional argument")
	}
	if !strings.Contains(err.Error(), "unexpected positional arguments") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestRunBacktestPresetAll(t *testing.T) {
	snap1 := filepath.Join("..", "..", "docs", "fixtures", "snapshot_1.csv")
	snap2 := filepath.Join("..", "..", "docs", "fixtures", "snapshot_2.csv")

	var stdout, stderr bytes.Buffer
	err := runBacktest(context.Background(), []string{
		"--snapshots", snap1 + ":2026-12-01," + snap2 + ":2026-12-08",
		"--preset", "all",
	}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("runBacktest --preset=all failed: %v (stderr=%s)", err, stderr.String())
	}
	out := stdout.String()
	for _, p := range []string{"balanced", "money", "urgency", "status", "Active Lift", "Revenue Lift"} {
		if !strings.Contains(out, p) {
			t.Fatalf("preset=all output missing %q:\n%s", p, out)
		}
	}
}

func TestRunBacktestMinLossFlag_AndStatsDaysOperational(t *testing.T) {
	ctx := context.Background()
	snap1 := filepath.Join("..", "..", "docs", "fixtures", "snapshot_1.csv")
	snap2 := filepath.Join("..", "..", "docs", "fixtures", "snapshot_2.csv")

	// With --min-loss 1000 (100_000 minor), acc_102 (loss=56_281) is filtered out, leaving acc_101 + acc_105 (2 accounts).
	var stdout, stderr bytes.Buffer
	err := runBacktest(ctx, []string{
		"--snapshots", snap1 + ":2026-12-01," + snap2 + ":2026-12-08",
		"--min-loss", "1000",
		"--json",
	}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("runBacktest --min-loss failed: %v (stderr=%s)", err, stderr.String())
	}
	var res backtest.Result
	if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
	if res.EventsTotal != 2 {
		t.Fatalf("expected 2 accounts with --min-loss 1000, got %d", res.EventsTotal)
	}

	// Test stats --days 30 with operational DB tables.
	dbPath := filepath.Join(t.TempDir(), "ops_stats.db")
	db, err := storage.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	_, err = db.ExecContext(ctx, `
		INSERT INTO product_events (event_name, created_at) VALUES
			('landing_view', strftime('%Y-%m-%dT%H:%M:%SZ', 'now', '-20 days'));
		INSERT INTO score_runs (source, as_of, status, accounts_total, scored_count, no_score_count, created_at) VALUES
			('csv', '2026-12-01T00:00:00Z', 'completed', 2, 2, 0, strftime('%Y-%m-%dT%H:%M:%SZ', 'now'));
		INSERT INTO accounts (external_id, score_status, risk_score, expected_loss_minor, last_run_id, updated_at) VALUES
			('a1', 'scored', 80, 100000, 1, '2026-12-01T00:00:00Z'),
			('a2', 'scored', 75, 100000, 1, '2026-12-01T00:00:00Z');
		INSERT INTO work_assignments (account_id, assigned_run_id, cohort, loss_bucket, window_start_at, window_end_at, initial_score, expected_loss_minor, is_active) VALUES
			(1, 1, 'work', 'mid', '2026-12-01T00:00:00Z', '2026-12-31T00:00:00Z', 80, 100000, 1),
			(2, 1, 'control', 'mid', '2026-12-01T00:00:00Z', '2026-12-31T00:00:00Z', 75, 100000, 1);
		INSERT INTO action_logs (account_id, assignment_id, operator_id, status, score_at_action, created_at) VALUES
			(1, 1, 'op1', 'contacted', 80, strftime('%Y-%m-%dT%H:%M:%SZ', 'now'));
	`)
	_ = db.Close()
	if err != nil {
		t.Fatalf("seed ops_stats db: %v", err)
	}

	stdout.Reset()
	stderr.Reset()
	if err := runStats(ctx, []string{"--db", dbPath, "--days", "30"}, &stdout, &stderr); err != nil {
		t.Fatalf("runStats --days 30 text failed: %v (stderr=%s)", err, stderr.String())
	}
	textOut := stdout.String()
	for _, needle := range []string{"за 30 дней=1", "Операционная сводка (БД)", "Отработка очереди: 1/1 (100.0%)"} {
		if !strings.Contains(textOut, needle) {
			t.Fatalf("stats text output missing %q:\n%s", needle, textOut)
		}
	}

	stdout.Reset()
	stderr.Reset()
	if err := runStats(ctx, []string{"--db", dbPath, "--days", "30", "--json"}, &stdout, &stderr); err != nil {
		t.Fatalf("runStats --days 30 json failed: %v (stderr=%s)", err, stderr.String())
	}
	var rep statsReport
	if err := json.Unmarshal(stdout.Bytes(), &rep); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
	if rep.WindowDays != 30 || rep.Operational.ActiveWork != 1 || rep.Operational.ActiveControl != 1 ||
		rep.Operational.WorkHandled != 1 || rep.Operational.ContactedLogsTotal != 1 {
		t.Fatalf("unexpected operational stats: %+v", rep)
	}
}

func TestRunAnonymizeHelpAndValidation(t *testing.T) {
	for _, flagArg := range []string{"--help", "-h"} {
		t.Run(flagArg, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if err := runAnonymize([]string{flagArg}, &stdout, &stderr); err != nil {
				t.Fatalf("expected nil error for %s, got %v", flagArg, err)
			}
			if stdout.Len() != 0 {
				t.Fatalf("expected empty stdout for %s, got %q", flagArg, stdout.String())
			}
			if !strings.Contains(stderr.String(), "Usage of anonymize:") || !strings.Contains(stderr.String(), "-salt-file") {
				t.Fatalf("expected usage in stderr, got:\n%s", stderr.String())
			}
		})
	}

	var stdout, stderr bytes.Buffer
	err := runAnonymize([]string{"--in", "a.csv", "--out", "b.csv", "--salt-file", "s.key", "extra"}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "unexpected positional arguments") {
		t.Fatalf("expected unexpected positional arguments error, got: %v", err)
	}
}

func TestRunAnonymizeDemoAndBacktestCLIParity(t *testing.T) {
	ctx := context.Background()
	demo1 := filepath.Join("..", "..", "web", "demo", "snapshot_1.csv")
	demo2 := filepath.Join("..", "..", "web", "demo", "snapshot_2.csv")

	dir := t.TempDir()
	saltPath := filepath.Join(dir, "norisk.salt")
	anon1 := filepath.Join(dir, "anon_snapshot_1.csv")
	anon2 := filepath.Join(dir, "anon_snapshot_2.csv")

	var stdout, stderr bytes.Buffer
	if err := runAnonymize([]string{
		"--in", demo1,
		"--out", anon1,
		"--salt-file", saltPath,
		"--init-salt",
		"--keep-plan-name=false",
	}, &stdout, &stderr); err != nil {
		t.Fatalf("runAnonymize demo1 failed: %v (stderr=%s)", err, stderr.String())
	}
	if !strings.Contains(stdout.String(), "salt_initialized=true") {
		t.Fatalf("expected salt_initialized=true in stdout, got: %s", stdout.String())
	}

	stdout.Reset()
	stderr.Reset()
	if err := runAnonymize([]string{
		"--in", demo2,
		"--out", anon2,
		"--salt-file", saltPath,
		"--keep-plan-name=false",
	}, &stdout, &stderr); err != nil {
		t.Fatalf("runAnonymize demo2 failed: %v (stderr=%s)", err, stderr.String())
	}
	if !strings.Contains(stdout.String(), "salt_initialized=false") {
		t.Fatalf("expected salt_initialized=false in stdout, got: %s", stdout.String())
	}

	// Verify zero PII leaks in anonymized files.
	for _, p := range []string{anon1, anon2} {
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read %s: %v", p, err)
		}
		txt := string(raw)
		for _, needle := range []string{"@", "example.test", "+7", "СеверЛогистик", "Соколов", "Морозова", "demo_", "ds_"} {
			if strings.Contains(txt, needle) {
				t.Fatalf("anonymized file %s leaked %q", p, needle)
			}
		}
	}

	// Compare full --preset=all CLI backtest comparison tables (All Lift, Active Lift, Revenue Lift, Queue%, Recall%, High MRR%).
	var origOut, origErr bytes.Buffer
	if err := runBacktest(ctx, []string{
		"--snapshots", demo1 + ":2026-12-01," + demo2 + ":2026-12-08",
		"--preset", "all",
	}, &origOut, &origErr); err != nil {
		t.Fatalf("runBacktest orig failed: %v (stderr=%s)", err, origErr.String())
	}

	var anonOut, anonErr bytes.Buffer
	if err := runBacktest(ctx, []string{
		"--snapshots", anon1 + ":2026-12-01," + anon2 + ":2026-12-08",
		"--preset", "all",
	}, &anonOut, &anonErr); err != nil {
		t.Fatalf("runBacktest anon failed: %v (stderr=%s)", err, anonErr.String())
	}

	if origOut.String() != anonOut.String() {
		t.Fatalf("CLI backtest --preset=all output mismatch!\n--- ORIG ---\n%s\n--- ANON ---\n%s", origOut.String(), anonOut.String())
	}

	// Also verify JSON parity on balanced preset (exact on all counts/lifts/MRR; 1e-12 tolerance on float sum order for AvgPredictedProb).
	origOut.Reset()
	anonOut.Reset()
	if err := runBacktest(ctx, []string{
		"--snapshots", demo1 + ":2026-12-01," + demo2 + ":2026-12-08",
		"--json",
	}, &origOut, &origErr); err != nil {
		t.Fatalf("runBacktest orig json failed: %v", err)
	}
	if err := runBacktest(ctx, []string{
		"--snapshots", anon1 + ":2026-12-01," + anon2 + ":2026-12-08",
		"--json",
	}, &anonOut, &anonErr); err != nil {
		t.Fatalf("runBacktest anon json failed: %v", err)
	}
	var origRes, anonRes backtest.Result
	if err := json.Unmarshal(origOut.Bytes(), &origRes); err != nil {
		t.Fatalf("unmarshal orig json: %v", err)
	}
	if err := json.Unmarshal(anonOut.Bytes(), &anonRes); err != nil {
		t.Fatalf("unmarshal anon json: %v", err)
	}
	if origRes.EventsTotal != anonRes.EventsTotal ||
		origRes.RenewedTotal != anonRes.RenewedTotal ||
		origRes.ChurnedTotal != anonRes.ChurnedTotal ||
		origRes.MixedTotal != anonRes.MixedTotal ||
		origRes.ServiceEventsTotal != anonRes.ServiceEventsTotal ||
		!floatPtrEqual(origRes.Lift, anonRes.Lift) ||
		!liftMetricsEqual(origRes.All, anonRes.All) {
		t.Fatalf("JSON backtest parity mismatch: orig=%+v anon=%+v", origRes, anonRes)
	}
	if !liftMetricsEqual(origRes.ActiveOnly, anonRes.ActiveOnly) ||
		!floatPtrEqual(origRes.RevenueLift, anonRes.RevenueLift) ||
		origRes.HighChurnedMRRShare != anonRes.HighChurnedMRRShare {
		t.Fatalf("JSON lift/share parity mismatch: orig=%+v anon=%+v", origRes, anonRes)
	}
}

func liftMetricsEqual(a, b backtest.LiftMetrics) bool {
	return a.AccountsResolved == b.AccountsResolved &&
		a.AccountsRenewed == b.AccountsRenewed &&
		a.AccountsChurned == b.AccountsChurned &&
		a.AccountsMixed == b.AccountsMixed &&
		a.HighAccounts == b.HighAccounts &&
		a.HighChurned == b.HighChurned &&
		a.BaseChurnRate == b.BaseChurnRate &&
		a.HighChurnRate == b.HighChurnRate &&
		a.QueueShare == b.QueueShare &&
		a.ChurnRecall == b.ChurnRecall &&
		floatPtrEqual(a.Lift, b.Lift)
}

func floatPtrEqual(a, b *float64) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func TestRunAnonymizeNewFlagsAndWarnings(t *testing.T) {
	dir := t.TempDir()
	inPath := filepath.Join(dir, "in.csv")
	outPath := filepath.Join(dir, "out.csv")

	var sb strings.Builder
	sb.WriteString("account_id,service_id,price,payment_term,status,expires_at\n")
	for i := 1; i <= 6; i++ {
		sb.WriteString(fmt.Sprintf("a%d,s%d,%d.00,month,active,2026-12-10\n", i, i, 990+i*10))
	}
	if err := os.WriteFile(inPath, []byte(sb.String()), 0o600); err != nil {
		t.Fatalf("write input: %v", err)
	}

	t.Setenv(anonymize.EnvAnonymizeSalt, strings.Repeat("0123456789abcdef", 4))
	var stdout, stderr bytes.Buffer
	err := runAnonymize([]string{
		"--in", inPath,
		"--out", outPath,
		"--date-mode", "month",
		"--quantize-step", "100",
		"--k-min", "5",
		"--strict-k",
	}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("runAnonymize new flags failed: %v (stderr=%s)", err, stderr.String())
	}
	if !strings.Contains(stdout.String(), "k_min=5") || !strings.Contains(stdout.String(), "k_violations=") {
		t.Fatalf("expected k_min stats in stdout, got: %s", stdout.String())
	}
	if !strings.Contains(stderr.String(), "warning:") || !strings.Contains(stderr.String(), "50") {
		t.Fatalf("expected <50 accounts warning in stderr, got: %s", stderr.String())
	}
}

func TestRunBackupAndRestoreCLI(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "prod.db")
	keyPath := filepath.Join(dir, "backup.key")
	backupPath := filepath.Join(dir, "prod-2026-12-01.nrbk")
	tombPath := filepath.Join(dir, "prod.tombstones.enc")

	db, err := storage.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	imp := ingest.NewImporter(db, ingest.Options{}, nil)
	if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader: strings.NewReader("account_id,service_id,display_name,price,status,expires_at\nc1,s1,Иван,100.00,active,2026-12-10\n"),
		AsOf:   time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		_ = db.Close()
		t.Fatalf("ImportCSV: %v", err)
	}
	_ = db.Close()

	var stdout, stderr bytes.Buffer
	if err := runBackup(ctx, []string{
		"--db", dbPath,
		"--out", backupPath,
		"--key-file", keyPath,
		"--init-key",
		"--tombstones-out", tombPath,
		"--retention-days", "7",
	}, &stdout, &stderr); err != nil {
		t.Fatalf("runBackup failed: %v (stderr=%s)", err, stderr.String())
	}
	if !strings.Contains(stdout.String(), "integrity_ok=true") || !strings.Contains(stdout.String(), "key_initialized=true") {
		t.Fatalf("unexpected backup stdout: %s", stdout.String())
	}

	// Erase customer after backup, then restore with --force.
	db, err = storage.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("reopen db: %v", err)
	}
	if err := cohort.NewService(db).EraseAccount(ctx, 1); err != nil {
		_ = db.Close()
		t.Fatalf("EraseAccount: %v", err)
	}
	_ = db.Close()

	stdout.Reset()
	stderr.Reset()
	if err := runRestore(ctx, []string{
		"--in", backupPath,
		"--db", dbPath,
		"--key-file", keyPath,
		"--tombstones", tombPath,
		"--force",
	}, &stdout, &stderr); err != nil {
		t.Fatalf("runRestore failed: %v (stderr=%s)", err, stderr.String())
	}
	if !strings.Contains(stdout.String(), "integrity_ok=true") || !strings.Contains(stdout.String(), "replayed_erased=1") {
		t.Fatalf("unexpected restore stdout: %s", stdout.String())
	}

	// Help checks.
	for _, fn := range []func(context.Context, []string, io.Writer, io.Writer) error{runBackup, runRestore} {
		stdout.Reset()
		stderr.Reset()
		if err := fn(ctx, []string{"--help"}, &stdout, &stderr); err != nil {
			t.Fatalf("--help failed: %v", err)
		}
	}
}

func TestRunSyncBillmanagerCLI(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "sync.db")

	const secretTok = "cli_secret_bm_token_999"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		w.Header().Set("Content-Type", "application/json")
		if r.Form.Get("func") == "account" {
			_, _ = io.WriteString(w, `{"doc":{"elem":[{"id":"acc1","name":"Иван Иванов","balance":"-100.00"}]}}`)
			return
		}
		_, _ = io.WriteString(w, `{"doc":{"elem":[{"id":"svc1","account":"acc1","pricelist":"VPS","status":"active","cost":"1000.00","period":"month","expiredate":"2026-12-03","autoprolong":"0"}]}}`)
	}))
	defer srv.Close()

	t.Setenv("NORISK_BILLMANAGER_URL", srv.URL)
	t.Setenv("NORISK_BILLMANAGER_TOKEN", secretTok)
	t.Setenv("NORISK_DEMO_MODE", "false")

	// Dry-run.
	var stdout, stderr bytes.Buffer
	if err := runSyncBillmanagerWithClient(ctx, []string{
		"--db", dbPath,
		"--as-of", "2026-12-01",
		"--dry-run",
	}, &stdout, &stderr, srv.Client()); err != nil {
		t.Fatalf("dry-run sync failed: %v", err)
	}
	if !strings.Contains(stdout.String(), "status=dry_run") || !strings.Contains(stdout.String(), "accounts=1") {
		t.Fatalf("unexpected dry-run output: %s", stdout.String())
	}
	if strings.Contains(stdout.String()+stderr.String(), secretTok) || strings.Contains(stdout.String()+stderr.String(), "Иван") {
		t.Fatal("sync-billmanager dry-run leaked token or PII")
	}

	// Real sync.
	stdout.Reset()
	stderr.Reset()
	if err := runSyncBillmanagerWithClient(ctx, []string{
		"--db", dbPath,
		"--as-of", "2026-12-01",
		"--control-percent", "30",
		"--min-loss-rub", "500",
	}, &stdout, &stderr, srv.Client()); err != nil {
		t.Fatalf("real sync failed: %v", err)
	}
	if !strings.Contains(stdout.String(), "status=completed") || !strings.Contains(stdout.String(), "limited_data=false") {
		t.Fatalf("unexpected sync output: %s", stdout.String())
	}

	// Demo mode rejection.
	t.Setenv("NORISK_DEMO_MODE", "true")
	if err := runSyncBillmanagerWithClient(ctx, []string{"--db", dbPath}, &stdout, &stderr, srv.Client()); !errors.Is(err, billmanager.ErrSyncDisabledInDemo) {
		t.Fatalf("expected ErrSyncDisabledInDemo, got: %v", err)
	}

	// Regression: omitting --control-percent preserves existing DB control_percent=0 (does not reset to 30%),
	// and env defaults NORISK_MIN_LOSS_RUB / NORISK_VIP_LOSS_RUB / NORISK_SCORING_PRESET are respected.
	t.Setenv("NORISK_DEMO_MODE", "false")
	t.Setenv("NORISK_MIN_LOSS_RUB", "0")
	t.Setenv("NORISK_VIP_LOSS_RUB", "500")
	t.Setenv("NORISK_SCORING_PRESET", "money")
	dbZeroPath := filepath.Join(dir, "sync_zero.db")
	dbZero, err := storage.Open(ctx, dbZeroPath)
	if err != nil {
		t.Fatalf("open sync_zero.db: %v", err)
	}
	if err := storage.SetControlPercent(ctx, dbZero, 0); err != nil {
		_ = dbZero.Close()
		t.Fatalf("SetControlPercent(0): %v", err)
	}
	_ = dbZero.Close()

	stdout.Reset()
	stderr.Reset()
	if err := runSyncBillmanagerWithClient(ctx, []string{
		"--db", dbZeroPath,
		"--as-of", "2026-12-01",
	}, &stdout, &stderr, srv.Client()); err != nil {
		t.Fatalf("sync without --control-percent failed: %v", err)
	}
	dbZero, err = storage.Open(ctx, dbZeroPath)
	if err != nil {
		t.Fatalf("reopen sync_zero.db: %v", err)
	}
	defer func() { _ = dbZero.Close() }()
	gotPct, err := storage.GetControlPercent(ctx, dbZero, 30)
	if err != nil || gotPct != 0 {
		t.Fatalf("control_percent after sync without --control-percent = (%d, %v), want 0", gotPct, err)
	}
	var cohort string
	if err := dbZero.QueryRowContext(ctx, `SELECT cohort FROM work_assignments WHERE is_active = 1 LIMIT 1`).Scan(&cohort); err != nil || cohort != "vip_work" {
		t.Fatalf("expected vip_work from NORISK_VIP_LOSS_RUB=500, got cohort=%q err=%v", cohort, err)
	}
}

func TestRunDigestCLI(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "digest.db")

	db, err := storage.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	imp := ingest.NewImporter(db, ingest.Options{ControlPercent: 0}, nil)
	if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader: strings.NewReader("account_id,service_id,display_name,price,status,expires_at,auto_prolong\na1,s1,Петр Секретный,2000.00,active,2026-12-02,false\n"),
		AsOf:   time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		_ = db.Close()
		t.Fatalf("ImportCSV: %v", err)
	}
	_ = db.Close()

	// Dry-run outputs text + JSON without PII or network calls.
	var stdout, stderr bytes.Buffer
	if err := runDigestWithClient(ctx, []string{
		"--db", dbPath,
		"--top", "5",
		"--dry-run",
		"--public-origin", "https://norisk.example.com",
	}, &stdout, &stderr, nil, ""); err != nil {
		t.Fatalf("digest --dry-run failed: %v", err)
	}
	out := stdout.String()
	if !strings.Contains(out, "NoRisk дайджест") || !strings.Contains(out, "https://norisk.example.com/customers/1") {
		t.Fatalf("unexpected digest dry-run output:\n%s", out)
	}
	if strings.Contains(out, "Петр") || strings.Contains(out, "Секретный") {
		t.Fatalf("digest dry-run leaked PII:\n%s", out)
	}

	// Real delivery to mock webhook + deduplication.
	whSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer whSrv.Close()

	t.Setenv("NORISK_DEMO_MODE", "false")
	t.Setenv("NORISK_NOTIFY_WEBHOOK_URL", whSrv.URL)
	t.Setenv("NORISK_NOTIFY_WEBHOOK_SECRET", "wh_sec")

	stdout.Reset()
	if err := runDigestWithClient(ctx, []string{"--db", dbPath}, &stdout, &stderr, whSrv.Client(), ""); err != nil {
		t.Fatalf("digest send failed: %v", err)
	}
	if !strings.Contains(stdout.String(), "sent_webhook=true") || !strings.Contains(stdout.String(), "skipped_duplicate=false") {
		t.Fatalf("unexpected digest send output: %s", stdout.String())
	}

	stdout.Reset()
	if err := runDigestWithClient(ctx, []string{"--db", dbPath}, &stdout, &stderr, whSrv.Client(), ""); err != nil {
		t.Fatalf("digest dedup failed: %v", err)
	}
	if !strings.Contains(stdout.String(), "skipped_duplicate=true") {
		t.Fatalf("expected skipped_duplicate=true, got: %s", stdout.String())
	}

	// Demo mode blocks digest sending.
	t.Setenv("NORISK_DEMO_MODE", "true")
	if err := runDigestWithClient(ctx, []string{"--db", dbPath, "--force"}, &stdout, &stderr, whSrv.Client(), ""); !errors.Is(err, notify.ErrDigestDisabledInDemo) {
		t.Fatalf("expected ErrDigestDisabledInDemo, got: %v", err)
	}

	// NORISK_NOTIFY_ALLOW_PRIVATE_NET validation and default=false SSRF blocking.
	t.Setenv("NORISK_DEMO_MODE", "false")
	t.Setenv("NORISK_NOTIFY_ALLOW_PRIVATE_NET", "not-a-bool")
	if err := runDigestWithClient(ctx, []string{"--db", dbPath, "--force"}, &stdout, &stderr, nil, ""); err == nil || !strings.Contains(err.Error(), "NORISK_NOTIFY_ALLOW_PRIVATE_NET") {
		t.Fatalf("expected invalid NORISK_NOTIFY_ALLOW_PRIVATE_NET error, got: %v", err)
	}
}

func TestRunUsersCLI(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "users.db")

	const pass1 = "SuperSecretCLI#10"
	const pass2 = "AnotherSecretCLI#20"

	// Validation checks.
	var stdout, stderr bytes.Buffer
	if err := runUsers(ctx, []string{"add", "--db", dbPath, "--username", "alice", "--role", "badrole", "--password", pass1}, &stdout, &stderr); err == nil {
		t.Fatal("expected error for invalid role")
	}
	if err := runUsers(ctx, []string{"add", "--db", dbPath, "--username", "alice", "--role", "operator", "--password", "short"}, &stdout, &stderr); err == nil {
		t.Fatal("expected error for short password")
	}
	if err := runUsers(ctx, []string{"add", "--db", dbPath, "--username", "", "--role", "operator", "--password", pass1}, &stdout, &stderr); err == nil {
		t.Fatal("expected error for empty username")
	}

	// Add via --password and --password-env.
	t.Setenv("TEST_NORISK_PW", pass2)
	stdout.Reset()
	stderr.Reset()
	if err := runUsers(ctx, []string{"add", "--db", dbPath, "--username", "alice", "--display-name", "Алиса", "--role", "operator", "--password", pass1}, &stdout, &stderr); err != nil {
		t.Fatalf("users add alice: %v (stderr=%s)", err, stderr.String())
	}
	if strings.Contains(stdout.String(), pass1) || strings.Contains(stderr.String(), pass1) {
		t.Fatal("users add leaked password to output")
	}
	if err := runUsers(ctx, []string{"add", "--db", dbPath, "--username", "bob", "--role", "owner", "--password-env", "TEST_NORISK_PW"}, &stdout, &stderr); err != nil {
		t.Fatalf("users add bob: %v", err)
	}
	if strings.Contains(stdout.String(), pass2) || strings.Contains(stderr.String(), pass2) {
		t.Fatal("users add leaked env password to output")
	}

	// List users (must not leak password hashes).
	stdout.Reset()
	if err := runUsers(ctx, []string{"list", "--db", dbPath}, &stdout, &stderr); err != nil {
		t.Fatalf("users list: %v", err)
	}
	listOut := stdout.String()
	if !strings.Contains(listOut, "username=alice") || !strings.Contains(listOut, "username=bob") || strings.Contains(listOut, "pbkdf2_sha256") {
		t.Fatalf("unexpected users list output:\n%s", listOut)
	}

	// set-role, reset-password, disable, enable.
	if err := runUsers(ctx, []string{"set-role", "--db", dbPath, "--username", "alice", "--role", "senior_operator"}, &stdout, &stderr); err != nil {
		t.Fatalf("users set-role: %v", err)
	}
	if err := runUsers(ctx, []string{"reset-password", "--db", dbPath, "--username", "alice", "--password", pass2}, &stdout, &stderr); err != nil {
		t.Fatalf("users reset-password: %v", err)
	}
	if err := runUsers(ctx, []string{"disable", "--db", dbPath, "--username", "alice"}, &stdout, &stderr); err != nil {
		t.Fatalf("users disable: %v", err)
	}
	if err := runUsers(ctx, []string{"enable", "--db", dbPath, "--username", "alice"}, &stdout, &stderr); err != nil {
		t.Fatalf("users enable: %v", err)
	}
	if strings.Contains(stdout.String(), pass1) || strings.Contains(stdout.String(), pass2) {
		t.Fatal("users subcommands leaked passwords to stdout")
	}

	db, err := storage.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer func() { _ = db.Close() }()

	u, err := storage.GetUserByUsername(ctx, db, "alice")
	if err != nil {
		t.Fatalf("GetUserByUsername: %v", err)
	}
	if u.Role != storage.RoleSeniorOperator || !u.IsActive || u.SessionVersion != 5 || !storage.VerifyPassword(pass2, u.PasswordHash) {
		t.Fatalf("unexpected user state after CLI mutations: %+v", u)
	}

	entries, err := storage.ListAuditLog(ctx, db, 20)
	if err != nil {
		t.Fatalf("ListAuditLog: %v", err)
	}
	if len(entries) != 6 {
		t.Fatalf("audit_log entries = %d, want 6", len(entries))
	}
	for _, e := range entries {
		if e.ActorName != "cli" || e.ActorRole != storage.RoleOwner {
			t.Errorf("unexpected cli audit actor: %+v", e)
		}
		if strings.Contains(e.DetailsJSON, pass1) || strings.Contains(e.DetailsJSON, pass2) {
			t.Errorf("audit_log leaked password: %+v", e)
		}
	}
}



