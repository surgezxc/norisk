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

	"norisk/internal/backtest"
	"norisk/internal/config"
	"norisk/internal/domain"
	"norisk/internal/storage"
	"norisk/internal/web"
)

func main() {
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

func runBacktest(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("backtest", flag.ContinueOnError)
	fs.SetOutput(stderr)

	snapshotsRaw := fs.String("snapshots", "", "comma-separated list of <path>:<YYYY-MM-DD|RFC3339>")
	asJSON := fs.Bool("json", false, "output result as JSON")
	unitRaw := fs.String("unit", string(domain.PriceUnitRub), "price unit in CSV: rub or minor")
	confirmDrop := fs.Bool("confirm-drop", false, "allow >20% active service disappearance between snapshots")
	presetRaw := fs.String("preset", string(domain.PresetBalanced), "scoring preset: balanced, money, urgency, status, or all")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected positional arguments (%d): separate snapshots with a comma inside --snapshots", fs.NArg())
	}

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
	Events     []eventCountStat    `json:"events"`
	Referrers  []sourceCountStat   `json:"referrers"`
	UTMSources []sourceCountStat   `json:"utm_sources"`
	Feedback   []feedbackEntryStat `json:"feedback"`
}

type eventCountStat struct {
	EventName string `json:"event_name"`
	Total     int    `json:"total"`
	Last7Days int    `json:"last_7_days"`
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

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected positional arguments (%d)", fs.NArg())
	}

	db, err := storage.Open(ctx, *dbPath)
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer func() { _ = db.Close() }()

	rep, err := collectStats(ctx, db, time.Now().UTC().Add(-7*24*time.Hour))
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

func collectStats(ctx context.Context, db *sql.DB, since7d time.Time) (statsReport, error) {
	rep := statsReport{
		Events:     []eventCountStat{},
		Referrers:  []sourceCountStat{},
		UTMSources: []sourceCountStat{},
		Feedback:   []feedbackEntryStat{},
	}

	cutoff := since7d.UTC().Format(time.RFC3339)
	eventRows, err := db.QueryContext(ctx, `
		SELECT event_name,
		       COUNT(1) AS total,
		       COALESCE(SUM(CASE WHEN created_at >= ? THEN 1 ELSE 0 END), 0) AS last_7_days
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
		if err := eventRows.Scan(&row.EventName, &row.Total, &row.Last7Days); err != nil {
			return rep, fmt.Errorf("scan product_events: %w", err)
		}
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
			if _, err := fmt.Fprintf(w, "- %s: всего=%d, за 7 дней=%d\n", e.EventName, e.Total, e.Last7Days); err != nil {
				return err
			}
		}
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
		ReadTimeout:       30 * time.Second,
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
