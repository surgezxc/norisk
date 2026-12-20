package main

import (
	"context"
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

	res, err := backtest.Run(ctx, backtest.Options{
		Snapshots:   specs,
		PriceUnit:   unit,
		ConfirmDrop: *confirmDrop,
	})
	if err != nil {
		return err
	}

	if *asJSON {
		return backtest.FormatJSON(stdout, res)
	}
	return backtest.FormatText(stdout, res)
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
