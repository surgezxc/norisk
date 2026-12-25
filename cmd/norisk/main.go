package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"norisk/internal/anonymize"
	"norisk/internal/backtest"
	"norisk/internal/config"
	"norisk/internal/domain"
	"norisk/internal/storage"
	"norisk/internal/web"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "anonymize" {
		if err := runAnonymize(os.Args[2:], os.Stdout, os.Stderr); err != nil {
			fmt.Fprintf(os.Stderr, "anonymize failed: %v\n", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "backtest" {
		if err := runBacktest(context.Background(), os.Args[2:], os.Stdout, os.Stderr); err != nil {
			fmt.Fprintf(os.Stderr, "backtest failed: %v\n", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "stats" {
		if err := runStats(context.Background(), os.Args[2:], os.Stdout, os.Stderr); err != nil {
			fmt.Fprintf(os.Stderr, "stats failed: %v\n", err)
			os.Exit(1)
		}
		return
	}

	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	if err := run(logger); err != nil {
		logger.Error("norisk exited with error", "err", err)
		os.Exit(1)
	}
}

func runAnonymize(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("anonymize", flag.ContinueOnError)
	fs.SetOutput(stderr)

	inPath := fs.String("in", "", "path to input billing CSV file")
	outPath := fs.String("out", "", "path to anonymized output CSV file")
	saltFile := fs.String("salt-file", "", "path to HMAC-SHA256 salt file (>= 16 bytes)")
	initSalt := fs.Bool("init-salt", false, "create salt file with 32 random bytes (0600) if missing")
	clientsPath := fs.String("clients", "", "optional path to clients.csv (BILLmanager two-file export)")
	keepPlanName := fs.Bool("keep-plan-name", false, "keep sanitized plan_name instead of replacing with plan_<hash8>")
	unitRaw := fs.String("unit", string(domain.PriceUnitRub), "price unit in CSV: rub or minor")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected positional arguments (%d)", fs.NArg())
	}

	unit := domain.PriceUnit(strings.ToLower(strings.TrimSpace(*unitRaw)))
	if unit != domain.PriceUnitRub && unit != domain.PriceUnitMinor {
		return fmt.Errorf("invalid --unit %q: expected rub or minor", *unitRaw)
	}

	res, err := anonymize.Run(anonymize.Options{
		InPath:       *inPath,
		OutPath:      *outPath,
		SaltFile:     *saltFile,
		InitSalt:     *initSalt,
		ClientsPath:  *clientsPath,
		KeepPlanName: *keepPlanName,
		PriceUnit:    unit,
	})
	if err != nil {
		return err
	}

	_, err = fmt.Fprintf(stdout, "anonymized: accounts=%d services=%d skipped_orders=%d cp1251=%t salt_initialized=%t out=%s\n",
		res.AccountsCount, res.ServicesCount, res.SkippedOrderRows, res.DetectedCP1251, res.SaltInitialized, res.OutPath)
	return err
}

func runBacktest(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("backtest", flag.ContinueOnError)
	fs.SetOutput(stderr)

	snapshotsRaw := fs.String("snapshots", "", "comma-separated list of <path>:<YYYY-MM-DD|RFC3339> or <services.csv>+<clients.csv>:<date>")
	asJSON := fs.Bool("json", false, "output result as JSON")
	unitRaw := fs.String("unit", string(domain.PriceUnitRub), "price unit in CSV: rub or minor")
	confirmDrop := fs.Bool("confirm-drop", false, "allow >20% active service disappearance between snapshots")
	presetRaw := fs.String("preset", string(domain.PresetBalanced), "scoring preset: balanced, money, urgency, status, or all")
	minLossRub := fs.Int64("min-loss", 0, "minimum expected loss in RUB to include accounts")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected positional arguments (%d): separate snapshots with a comma inside --snapshots", fs.NArg())
	}
	if *minLossRub < 0 {
		return fmt.Errorf("invalid --min-loss %d: must be >= 0", *minLossRub)
	}
	minLossMinor := *minLossRub * 100

	specs, err := backtest.ParseSnapshotsFlag(*snapshotsRaw)
	if err != nil {
		return err
	}

	unit := domain.PriceUnit(strings.ToLower(strings.TrimSpace(*unitRaw)))
	if unit != domain.PriceUnitRub && unit != domain.PriceUnitMinor {
		return fmt.Errorf("invalid --unit %q: expected rub or minor", *unitRaw)
	}

	presetNorm := strings.ToLower(strings.TrimSpace(*presetRaw))
	if presetNorm == "all" {
		presets := []domain.ScoringPreset{
			domain.PresetBalanced,
			domain.PresetMoney,
			domain.PresetUrgency,
			domain.PresetStatus,
		}
		results := make([]backtest.Result, 0, len(presets))
		for _, p := range presets {
			res, err := backtest.Run(ctx, backtest.Options{
				Snapshots:     specs,
				PriceUnit:     unit,
				ConfirmDrop:   *confirmDrop,
				ScoringPreset: p,
				MinLossMinor:  minLossMinor,
			})
			if err != nil {
				return err
			}
			results = append(results, res)
		}
		if *asJSON {
			enc := json.NewEncoder(stdout)
			enc.SetIndent("", "  ")
			return enc.Encode(results)
		}
		return backtest.FormatComparisonText(stdout, results)
	}

	preset, err := domain.ParseScoringPreset(*presetRaw)
	if err != nil {
		return fmt.Errorf("invalid --preset: %w", err)
	}

	res, err := backtest.Run(ctx, backtest.Options{
		Snapshots:     specs,
		PriceUnit:     unit,
		ConfirmDrop:   *confirmDrop,
		ScoringPreset: preset,
		MinLossMinor:  minLossMinor,
	})
	if err != nil {
		return err
	}

	if *asJSON {
		return backtest.FormatJSON(stdout, res)
	}
	return backtest.FormatText(stdout, res)
}

type statsReport struct {
	WindowDays  int               `json:"window_days"`
	Events      []eventCountStat  `json:"events"`
	Referrers   []sourceCountStat `json:"referrers"`
	UTMSources  []sourceCountStat `json:"utm_sources"`
	Feedback    []feedbackEntryStat `json:"feedback"`
	Operational operationalStats  `json:"operational"`
}

type operationalStats struct {
	ScoreRunsTotal       int     `json:"score_runs_total"`
	ScoreRunsCompleted   int     `json:"score_runs_completed"`
	ScoreRunsInWindow    int     `json:"score_runs_in_window"`
	LatestAsOf           string  `json:"latest_as_of,omitempty"`
	ActiveAssignments    int     `json:"active_assignments"`
	ActiveWork           int     `json:"active_work"`
	ActiveControl        int     `json:"active_control"`
	WorkHandled          int     `json:"work_handled"`
	WorkHandledRate      float64 `json:"work_handled_rate"`
	ActionLogsTotal      int     `json:"action_logs_total"`
	ActionLogsInWindow   int     `json:"action_logs_in_window"`
	ContactedLogsTotal   int     `json:"contacted_logs_total"`
	ContactedLogsWindow  int     `json:"contacted_logs_in_window"`
}

type eventCountStat struct {
	EventName string `json:"event_name"`
	Total     int    `json:"total"`
	Last7Days int    `json:"last_7_days"`
	InWindow  int    `json:"in_window"`
}

type sourceCountStat struct {
	Value string `json:"value"`
	Count int    `json:"count"`
}

type feedbackEntryStat struct {
	ID            int64  `json:"id"`
	CreatedAt     string `json:"created_at"`
	SourcePage    string `json:"source_page"`
	RoleOrContact string `json:"role_or_contact"`
	Message       string `json:"message"`
}

func runStats(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("stats", flag.ContinueOnError)
	fs.SetOutput(stderr)

	defaultDB := strings.TrimSpace(os.Getenv("NORISK_DB_PATH"))
	if defaultDB == "" {
		defaultDB = config.DefaultDBPath
	}
	dbPath := fs.String("db", defaultDB, "path to SQLite database")
	asJSON := fs.Bool("json", false, "output result as JSON")
	days := fs.Int("days", 7, "lookback window in days")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected positional arguments (%d)", fs.NArg())
	}
	if *days <= 0 {
		return fmt.Errorf("invalid --days %d: must be >= 1", *days)
	}

	db, err := storage.Open(ctx, *dbPath)
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer func() { _ = db.Close() }()

	since := time.Now().UTC().Add(-time.Duration(*days) * 24 * time.Hour)
	rep, err := collectStats(ctx, db, since, *days)
	if err != nil {
		return err
	}

	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(rep)
	}
	return formatStatsText(stdout, rep)
}

func collectStats(ctx context.Context, db *sql.DB, since time.Time, windowDays int) (statsReport, error) {
	rep := statsReport{
		WindowDays: windowDays,
		Events:     []eventCountStat{},
		Referrers:  []sourceCountStat{},
		UTMSources: []sourceCountStat{},
		Feedback:   []feedbackEntryStat{},
	}

	cutoff := since.UTC().Format(time.RFC3339)
	eventRows, err := db.QueryContext(ctx, `
		SELECT event_name,
		       COUNT(1) AS total,
		       COALESCE(SUM(CASE WHEN created_at >= ? THEN 1 ELSE 0 END), 0) AS in_window
		FROM product_events
		GROUP BY event_name
		ORDER BY total DESC, event_name ASC
	`, cutoff)
	if err != nil {
		return rep, fmt.Errorf("query product_events: %w", err)
	}
	defer func() { _ = eventRows.Close() }()
	for eventRows.Next() {
		var row eventCountStat
		if err := eventRows.Scan(&row.EventName, &row.Total, &row.InWindow); err != nil {
			return rep, fmt.Errorf("scan product_events: %w", err)
		}
		row.Last7Days = row.InWindow
		rep.Events = append(rep.Events, row)
	}
	if err := eventRows.Err(); err != nil {
		return rep, err
	}

	refRows, err := db.QueryContext(ctx, `
		SELECT referrer_host, COUNT(1) AS cnt
		FROM product_events
		WHERE referrer_host != ''
		GROUP BY referrer_host
		ORDER BY cnt DESC, referrer_host ASC
		LIMIT 20
	`)
	if err != nil {
		return rep, fmt.Errorf("query referrers: %w", err)
	}
	defer func() { _ = refRows.Close() }()
	for refRows.Next() {
		var row sourceCountStat
		if err := refRows.Scan(&row.Value, &row.Count); err != nil {
			return rep, fmt.Errorf("scan referrers: %w", err)
		}
		rep.Referrers = append(rep.Referrers, row)
	}
	if err := refRows.Err(); err != nil {
		return rep, err
	}

	utmRows, err := db.QueryContext(ctx, `
		SELECT utm_source, COUNT(1) AS cnt
		FROM product_events
		WHERE utm_source != ''
		GROUP BY utm_source
		ORDER BY cnt DESC, utm_source ASC
		LIMIT 20
	`)
	if err != nil {
		return rep, fmt.Errorf("query utm_sources: %w", err)
	}
	defer func() { _ = utmRows.Close() }()
	for utmRows.Next() {
		var row sourceCountStat
		if err := utmRows.Scan(&row.Value, &row.Count); err != nil {
			return rep, fmt.Errorf("scan utm_sources: %w", err)
		}
		rep.UTMSources = append(rep.UTMSources, row)
	}
	if err := utmRows.Err(); err != nil {
		return rep, err
	}

	fbRows, err := db.QueryContext(ctx, `
		SELECT id, created_at, source_page, role_or_contact, message
		FROM feedback_entries
		ORDER BY created_at DESC, id DESC
	`)
	if err != nil {
		return rep, fmt.Errorf("query feedback_entries: %w", err)
	}
	defer func() { _ = fbRows.Close() }()
	for fbRows.Next() {
		var row feedbackEntryStat
		if err := fbRows.Scan(&row.ID, &row.CreatedAt, &row.SourcePage, &row.RoleOrContact, &row.Message); err != nil {
			return rep, fmt.Errorf("scan feedback_entries: %w", err)
		}
		rep.Feedback = append(rep.Feedback, row)
	}
	if err := fbRows.Err(); err != nil {
		return rep, err
	}

	// Operational DB summary: score_runs, active work_assignments, action_logs contacts & handled share.
	var latestAsOf sql.NullString
	if err := db.QueryRowContext(ctx, `
		SELECT
			COUNT(1),
			COALESCE(SUM(CASE WHEN status = 'completed' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN created_at >= ? THEN 1 ELSE 0 END), 0),
			MAX(CASE WHEN status = 'completed' THEN as_of ELSE NULL END)
		FROM score_runs
	`, cutoff).Scan(
		&rep.Operational.ScoreRunsTotal,
		&rep.Operational.ScoreRunsCompleted,
		&rep.Operational.ScoreRunsInWindow,
		&latestAsOf,
	); err != nil {
		return rep, fmt.Errorf("query operational score_runs: %w", err)
	}
	if latestAsOf.Valid {
		rep.Operational.LatestAsOf = latestAsOf.String
	}

	if err := db.QueryRowContext(ctx, `
		SELECT
			COUNT(1),
			COALESCE(SUM(CASE WHEN wa.cohort IN ('work', 'vip_work') THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN wa.cohort = 'control' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN wa.cohort IN ('work', 'vip_work') AND COALESCE(
				(SELECT CASE al.status
							WHEN 'contacted' THEN 'contacted'
							WHEN 'skipped' THEN 'skipped'
							ELSE 'none'
						END
				 FROM action_logs al
				 WHERE al.assignment_id = wa.id
				 ORDER BY al.created_at DESC, al.id DESC
				 LIMIT 1),
				'none'
			) != 'none' THEN 1 ELSE 0 END), 0)
		FROM work_assignments wa
		JOIN accounts a ON a.id = wa.account_id
		WHERE wa.is_active = 1 AND a.erased_at IS NULL
	`).Scan(
		&rep.Operational.ActiveAssignments,
		&rep.Operational.ActiveWork,
		&rep.Operational.ActiveControl,
		&rep.Operational.WorkHandled,
	); err != nil {
		return rep, fmt.Errorf("query operational work_assignments: %w", err)
	}
	if rep.Operational.ActiveWork > 0 {
		rep.Operational.WorkHandledRate = float64(rep.Operational.WorkHandled) / float64(rep.Operational.ActiveWork)
	}

	if err := db.QueryRowContext(ctx, `
		SELECT
			COUNT(1),
			COALESCE(SUM(CASE WHEN created_at >= ? THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN status = 'contacted' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN status = 'contacted' AND created_at >= ? THEN 1 ELSE 0 END), 0)
		FROM action_logs
	`, cutoff, cutoff).Scan(
		&rep.Operational.ActionLogsTotal,
		&rep.Operational.ActionLogsInWindow,
		&rep.Operational.ContactedLogsTotal,
		&rep.Operational.ContactedLogsWindow,
	); err != nil {
		return rep, fmt.Errorf("query operational action_logs: %w", err)
	}

	return rep, nil
}

func formatStatsText(w io.Writer, rep statsReport) error {
	if _, err := fmt.Fprintln(w, "=== Воронка событий (Product Radar) ==="); err != nil {
		return err
	}
	if len(rep.Events) == 0 {
		if _, err := fmt.Fprintln(w, "(событий пока нет)"); err != nil {
			return err
		}
	} else {
		for _, e := range rep.Events {
			if _, err := fmt.Fprintf(w, "- %s: всего=%d, за %d дней=%d\n", e.EventName, e.Total, rep.WindowDays, e.InWindow); err != nil {
				return err
			}
		}
	}

	if _, err := fmt.Fprintln(w, "\n=== Операционная сводка (БД) ==="); err != nil {
		return err
	}
	latest := rep.Operational.LatestAsOf
	if latest == "" {
		latest = "—"
	}
	if _, err := fmt.Fprintf(w, "- Прогоны (score_runs): всего=%d, завершённых=%d, за %d дней=%d, последний снимок=%s\n",
		rep.Operational.ScoreRunsTotal, rep.Operational.ScoreRunsCompleted, rep.WindowDays, rep.Operational.ScoreRunsInWindow, latest); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "- Активные назначения (work_assignments): всего=%d (work=%d, control=%d)\n",
		rep.Operational.ActiveAssignments, rep.Operational.ActiveWork, rep.Operational.ActiveControl); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "- Отработка очереди: %d/%d (%.1f%%) | контакты в action_logs: всего=%d, за %d дней=%d (записей всего=%d)\n",
		rep.Operational.WorkHandled, rep.Operational.ActiveWork, rep.Operational.WorkHandledRate*100,
		rep.Operational.ContactedLogsTotal, rep.WindowDays, rep.Operational.ContactedLogsWindow, rep.Operational.ActionLogsTotal); err != nil {
		return err
	}

	if _, err := fmt.Fprintln(w, "\n=== Внешние источники (referrer_host) ==="); err != nil {
		return err
	}
	if len(rep.Referrers) == 0 {
		if _, err := fmt.Fprintln(w, "(нет данных)"); err != nil {
			return err
		}
	} else {
		for _, r := range rep.Referrers {
			if _, err := fmt.Fprintf(w, "- %s: %d\n", r.Value, r.Count); err != nil {
				return err
			}
		}
	}

	if _, err := fmt.Fprintln(w, "\n=== UTM-метки (utm_source) ==="); err != nil {
		return err
	}
	if len(rep.UTMSources) == 0 {
		if _, err := fmt.Fprintln(w, "(нет данных)"); err != nil {
			return err
		}
	} else {
		for _, u := range rep.UTMSources {
			if _, err := fmt.Fprintf(w, "- %s: %d\n", u.Value, u.Count); err != nil {
				return err
			}
		}
	}

	if _, err := fmt.Fprintln(w, "\n=== Отзывы (feedback_entries) ==="); err != nil {
		return err
	}
	if len(rep.Feedback) == 0 {
		if _, err := fmt.Fprintln(w, "(отзывов пока нет)"); err != nil {
			return err
		}
	} else {
		for _, fb := range rep.Feedback {
			contact := fb.RoleOrContact
			if contact == "" {
				contact = "—"
			}
			if _, err := fmt.Fprintf(w, "#%d [%s] (%s) %s: %s\n", fb.ID, fb.CreatedAt, fb.SourcePage, contact, fb.Message); err != nil {
				return err
			}
		}
	}
	return nil
}

func run(logger *slog.Logger) error {
	cfg, err := config.LoadFromEnv()
	if err != nil {
		return fmt.Errorf("invalid configuration: %w", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	db, err := storage.Open(ctx, cfg.DBPath)
	if err != nil {
		return fmt.Errorf("failed to open sqlite database: %w", err)
	}
	defer func() {
		if closeErr := db.Close(); closeErr != nil {
			logger.Error("failed to close database", "err", closeErr)
		}
	}()

	srv, err := web.NewServer(cfg, db, logger)
	if err != nil {
		return fmt.Errorf("failed to initialize web server: %w", err)
	}
	defer srv.Close()

	httpServer := &http.Server{
		Addr:              cfg.Addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       120 * time.Second,
		WriteTimeout:      90 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("norisk server listening", "addr", cfg.Addr, "demo_mode", cfg.DemoMode)
		if serveErr := httpServer.ListenAndServe(); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			errCh <- serveErr
		}
		close(errCh)
	}()

	select {
	case <-ctx.Done():
		logger.Info("shutting down norisk server")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := httpServer.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("graceful shutdown failed: %w", err)
		}
		return nil
	case err := <-errCh:
		if err != nil {
			return fmt.Errorf("http server error: %w", err)
		}
		return nil
	}
}
