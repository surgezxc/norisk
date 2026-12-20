package backtest

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"norisk/internal/domain"
	"norisk/internal/ingest"
	"norisk/internal/storage"
)

const (
	// SmallSampleThreshold is the minimum number of transition events required
	// before omitting the small_sample_warning flag (FR-006).
	SmallSampleThreshold = 50
)

// ErrDropConfirmationRequired is returned when a snapshot trips the >20% active
// service disappearance guardrail and ConfirmDrop is false.
var ErrDropConfirmationRequired = errors.New("backtest snapshot tripped active service drop guardrail; pass --confirm-drop to proceed")

// SnapshotSpec describes one CSV snapshot file and its explicit as_of timestamp.
type SnapshotSpec struct {
	Path string
	AsOf time.Time
}

// Options configures an offline backtest run.
type Options struct {
	Snapshots   []SnapshotSpec
	PriceUnit   domain.PriceUnit
	ConfirmDrop bool
	Currency    string
}

// SnapshotStep reports ingestion and transition counts for one snapshot in the sequence.
type SnapshotStep struct {
	Index         int    `json:"index"`
	AsOf          string `json:"as_of"`
	AccountsTotal int    `json:"accounts_total"`
	ScoredCount   int    `json:"scored_count"`
	NoScoreCount  int    `json:"no_score_count"`
	EventsTotal   int    `json:"events_total"`
	RenewedEvents int    `json:"renewed_events"`
	ChurnedEvents int    `json:"churned_events"`
}

// Result summarizes the offline backtest across all snapshot transitions (FR-006).
type Result struct {
	SnapshotsCount     int            `json:"snapshots_count"`
	EventsTotal        int            `json:"events_total"`
	RenewedTotal       int            `json:"renewed_total"`
	ChurnedTotal       int            `json:"churned_total"`
	HighEventsTotal    int            `json:"high_events_total"`
	HighChurnedTotal   int            `json:"high_churned_total"`
	BaseChurnRate      float64        `json:"base_churn_rate"`
	HighChurnRate      float64        `json:"high_churn_rate"`
	Lift               *float64       `json:"lift"`
	SmallSampleWarning bool           `json:"small_sample_warning"`
	Steps              []SnapshotStep `json:"steps"`
}

// ParseSnapshotsFlag parses a comma-separated list of "<path>:<date>" specs where
// <date> is either YYYY-MM-DD (interpreted as 00:00:00Z) or RFC3339.
// Colons inside RFC3339 timestamps (and Windows-style prefixes if any) are handled
// by testing split positions rather than naive strings.Split on ":".
func ParseSnapshotsFlag(raw string) ([]SnapshotSpec, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, errors.New("snapshots flag must not be empty")
	}

	parts := strings.Split(trimmed, ",")
	specs := make([]SnapshotSpec, 0, len(parts))
	for i, part := range parts {
		entry := strings.TrimSpace(part)
		if entry == "" {
			return nil, fmt.Errorf("snapshot #%d is empty", i+1)
		}

		path, asOf, err := parseSnapshotEntry(entry)
		if err != nil {
			return nil, fmt.Errorf("snapshot #%d: %w", i+1, err)
		}

		if i > 0 && !asOf.UTC().Truncate(time.Second).After(specs[i-1].AsOf.UTC().Truncate(time.Second)) {
			return nil, fmt.Errorf("snapshot #%d as_of (%s) must be strictly after snapshot #%d (%s)",
				i+1, domain.FormatUTC(asOf), i, domain.FormatUTC(specs[i-1].AsOf))
		}

		specs = append(specs, SnapshotSpec{
			Path: path,
			AsOf: asOf,
		})
	}

	if len(specs) < 2 {
		return nil, errors.New("at least 2 snapshots are required for backtest")
	}
	return specs, nil
}

func parseSnapshotEntry(entry string) (string, time.Time, error) {
	for idx := 0; idx < len(entry); idx++ {
		if entry[idx] != ':' {
			continue
		}
		path := strings.TrimSpace(entry[:idx])
		dateStr := strings.TrimSpace(entry[idx+1:])
		if path == "" || dateStr == "" {
			continue
		}
		if t, ok := parseAsOfDate(dateStr); ok {
			return path, t, nil
		}
	}
	return "", time.Time{}, errors.New("expected <path>:<YYYY-MM-DD|RFC3339>")
}

func parseAsOfDate(s string) (time.Time, bool) {
	if t, err := time.Parse("2006-01-02", s); err == nil {
		return t.UTC(), true
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC().Truncate(time.Second), true
	}
	return time.Time{}, false
}

// Run executes an offline backtest using the same domain scoring and ingest diff
// pipeline in an isolated in-memory SQLite database.
func Run(ctx context.Context, opts Options) (Result, error) {
	if len(opts.Snapshots) < 2 {
		return Result{}, errors.New("at least 2 snapshots are required for backtest")
	}

	for i := 1; i < len(opts.Snapshots); i++ {
		if !opts.Snapshots[i].AsOf.UTC().Truncate(time.Second).After(opts.Snapshots[i-1].AsOf.UTC().Truncate(time.Second)) {
			return Result{}, fmt.Errorf("snapshot #%d as_of (%s) must be strictly after snapshot #%d (%s)",
				i+1, domain.FormatUTC(opts.Snapshots[i].AsOf), i, domain.FormatUTC(opts.Snapshots[i-1].AsOf))
		}
	}

	priceUnit := opts.PriceUnit
	if priceUnit == "" {
		priceUnit = domain.PriceUnitRub
	}
	if priceUnit != domain.PriceUnitRub && priceUnit != domain.PriceUnitMinor {
		return Result{}, fmt.Errorf("unsupported price unit %q (expected rub or minor)", priceUnit)
	}

	currency := strings.TrimSpace(opts.Currency)
	if currency == "" {
		currency = domain.DefaultCurrency
	}

	db, err := storage.OpenInMemory(ctx)
	if err != nil {
		return Result{}, fmt.Errorf("open in-memory sqlite: %w", err)
	}
	defer func() {
		_ = db.Close()
	}()

	imp := ingest.NewImporter(db, ingest.Options{
		ControlPercent: 0,
		Currency:       currency,
	}, nil)
	defer imp.Close()

	res := Result{
		SnapshotsCount: len(opts.Snapshots),
		Steps:          make([]SnapshotStep, 0, len(opts.Snapshots)),
	}

	for i, spec := range opts.Snapshots {
		if strings.TrimSpace(spec.Path) == "" {
			return Result{}, fmt.Errorf("snapshot #%d path must not be empty", i+1)
		}
		if spec.AsOf.IsZero() {
			return Result{}, fmt.Errorf("snapshot #%d as_of must not be zero", i+1)
		}

		// Read pre-transition scores BEFORE importing snapshot i so churned/deleted
		// services are attributed to their prior risk score without future leakage.
		var prevScores map[int64]int
		if i > 0 {
			prevScores, err = loadCurrentAccountScores(ctx, db)
			if err != nil {
				return Result{}, fmt.Errorf("snapshot #%d: load prior account scores: %w", i+1, err)
			}
		}

		impRes, err := importFile(ctx, imp, spec, priceUnit, opts.ConfirmDrop)
		if err != nil {
			var valErr *domain.ValidationError
			if errors.As(err, &valErr) {
				return Result{}, fmt.Errorf("snapshot #%d (%s) validation failed: %s",
					i+1, domain.FormatUTC(spec.AsOf), formatValidationErrors(valErr))
			}
			return Result{}, fmt.Errorf("snapshot #%d (%s): %w", i+1, domain.FormatUTC(spec.AsOf), err)
		}

		if impRes.Status == domain.RunStatusAwaitingConfirm {
			return Result{}, fmt.Errorf("snapshot #%d (%s): %d/%d active services disappeared: %w",
				i+1, domain.FormatUTC(spec.AsOf), impRes.MissingActiveCount, impRes.PrevActiveCount, ErrDropConfirmationRequired)
		}

		step := SnapshotStep{
			Index:         i + 1,
			AsOf:          domain.FormatUTC(impRes.AsOf),
			AccountsTotal: impRes.AccountsTotal,
			ScoredCount:   impRes.ScoredCount,
			NoScoreCount:  impRes.NoScoreCount,
		}

		if i > 0 {
			evRenewed, evChurned, highEv, highChurn, evErr := aggregateRunEvents(ctx, db, impRes.RunID, prevScores)
			if evErr != nil {
				return Result{}, fmt.Errorf("snapshot #%d: aggregate events: %w", i+1, evErr)
			}
			step.RenewedEvents = evRenewed
			step.ChurnedEvents = evChurned
			step.EventsTotal = evRenewed + evChurned

			res.RenewedTotal += evRenewed
			res.ChurnedTotal += evChurned
			res.EventsTotal += step.EventsTotal
			res.HighEventsTotal += highEv
			res.HighChurnedTotal += highChurn
		}

		res.Steps = append(res.Steps, step)
	}

	if res.EventsTotal > 0 {
		res.BaseChurnRate = float64(res.ChurnedTotal) / float64(res.EventsTotal)
	}
	if res.HighEventsTotal > 0 {
		res.HighChurnRate = float64(res.HighChurnedTotal) / float64(res.HighEventsTotal)
	}
	if res.BaseChurnRate > 0 && res.HighEventsTotal > 0 {
		lift := res.HighChurnRate / res.BaseChurnRate
		res.Lift = &lift
	}
	res.SmallSampleWarning = res.EventsTotal < SmallSampleThreshold

	return res, nil
}

func importFile(
	ctx context.Context,
	imp *ingest.Importer,
	spec SnapshotSpec,
	priceUnit domain.PriceUnit,
	confirmDrop bool,
) (ingest.ImportResult, error) {
	f, err := os.Open(spec.Path)
	if err != nil {
		return ingest.ImportResult{}, fmt.Errorf("open file: %w", err)
	}
	defer func() {
		_ = f.Close()
	}()

	return imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader:      f,
		Source:      domain.RunSourceCSV,
		AsOf:        spec.AsOf,
		PriceUnit:   priceUnit,
		ConfirmDrop: confirmDrop,
	})
}

func loadCurrentAccountScores(ctx context.Context, db *sql.DB) (map[int64]int, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT id, risk_score
		FROM accounts
		WHERE erased_at IS NULL AND score_status = 'scored' AND risk_score IS NOT NULL
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	scores := make(map[int64]int)
	for rows.Next() {
		var id int64
		var score int
		if err := rows.Scan(&id, &score); err != nil {
			return nil, err
		}
		scores[id] = score
	}
	return scores, rows.Err()
}

func aggregateRunEvents(
	ctx context.Context,
	db *sql.DB,
	runID int64,
	prevScores map[int64]int,
) (renewed, churned, highEvents, highChurned int, err error) {
	rows, err := db.QueryContext(ctx, `
		SELECT account_id, event_type
		FROM service_events
		WHERE score_run_id = ?
	`, runID)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	defer rows.Close()

	for rows.Next() {
		var accountID int64
		var eventType string
		if err := rows.Scan(&accountID, &eventType); err != nil {
			return 0, 0, 0, 0, err
		}

		prevScore, ok := prevScores[accountID]
		if !ok {
			// Do not treat accounts without a prior score (no_score) as score 0.
			continue
		}

		switch eventType {
		case domain.EventTypeRenewed:
			renewed++
			if prevScore >= domain.HighRiskThreshold {
				highEvents++
			}
		case domain.EventTypeChurned:
			churned++
			if prevScore >= domain.HighRiskThreshold {
				highEvents++
				highChurned++
			}
		}
	}
	if err := rows.Err(); err != nil {
		return 0, 0, 0, 0, err
	}
	return renewed, churned, highEvents, highChurned, nil
}

// formatValidationErrors serializes structured validation errors without raw PII values.
func formatValidationErrors(valErr *domain.ValidationError) string {
	if valErr == nil || len(valErr.Errors) == 0 {
		if valErr != nil && valErr.Truncated {
			return "... (truncated)"
		}
		return ""
	}
	parts := make([]string, 0, len(valErr.Errors))
	for _, fe := range valErr.Errors {
		parts = append(parts, fmt.Sprintf("{row:%d field:%s code:%s message:%s}", fe.Row, fe.Field, fe.Code, fe.Message))
	}
	out := strings.Join(parts, "; ")
	if valErr.Truncated {
		out += "; ... (truncated)"
	}
	return out
}

// FormatJSON writes Result as indented JSON.
func FormatJSON(w io.Writer, res Result) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(res)
}

// FormatText writes a compact Russian summary of Result for CLI usage.
func FormatText(w io.Writer, res Result) error {
	liftStr := "n/a"
	if res.Lift != nil {
		liftStr = fmt.Sprintf("%.2fx", *res.Lift)
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Снимков обработано: %d\n", res.SnapshotsCount)
	fmt.Fprintf(&b, "Исходов (events_total): %d (продлено: %d, ушло: %d)\n",
		res.EventsTotal, res.RenewedTotal, res.ChurnedTotal)
	fmt.Fprintf(&b, "base_churn_rate: %.2f%% (%d/%d)\n",
		res.BaseChurnRate*100, res.ChurnedTotal, res.EventsTotal)
	fmt.Fprintf(&b, "high_churn_rate (score >= %d): %.2f%% (%d/%d)\n",
		domain.HighRiskThreshold, res.HighChurnRate*100, res.HighChurnedTotal, res.HighEventsTotal)
	fmt.Fprintf(&b, "lift: %s\n", liftStr)
	if res.SmallSampleWarning {
		fmt.Fprintf(&b, "ВНИМАНИЕ: малая выборка (< %d исходов), оценка lift ненадёжна.\n", SmallSampleThreshold)
	}

	_, err := io.WriteString(w, b.String())
	return err
}
