package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"norisk/internal/backtest"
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
		INSERT INTO feedback_entries (role_or_contact, message, source_page) VALUES
			('CTO @host', 'Нужен отчёт по просрочкам', 'landing');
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
	for _, needle := range []string{"landing_view: всего=2, за 7 дней=1", "demo_start: всего=1, за 7 дней=1", "habr.com: 1", "habr: 2", "CTO @host: Нужен отчёт по просрочкам"} {
		if !strings.Contains(textOut, needle) {
			t.Fatalf("expected text output to contain %q, got:\n%s", needle, textOut)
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
	if len(rep.Feedback) != 1 || rep.Feedback[0].RoleOrContact != "CTO @host" || rep.Feedback[0].Message != "Нужен отчёт по просрочкам" {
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
