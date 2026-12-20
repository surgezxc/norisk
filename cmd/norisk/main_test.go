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
	if res.EventsTotal != 4 || res.RenewedTotal != 2 || res.ChurnedTotal != 2 {
		t.Fatalf("unexpected counts: %+v", res)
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
