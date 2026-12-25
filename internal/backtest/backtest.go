package backtest

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strings"
	"time"

	"norisk/internal/domain"
	"norisk/internal/ingest"
	"norisk/internal/storage"
)

const (
	// SmallSampleThreshold is the minimum number of unique customer outcomes required
	// before omitting the small_sample_warning flag (FR-006).
	SmallSampleThreshold = 50
	// LargeGapDaysThreshold warns when consecutive snapshots are too far apart for
	// a 1-7 day urgency horizon.
	LargeGapDaysThreshold = 14
)

// ErrDropConfirmationRequired is returned when a snapshot trips the >20% active
// service disappearance guardrail and ConfirmDrop is false.
var ErrDropConfirmationRequired = errors.New("backtest snapshot tripped active service drop guardrail; pass --confirm-drop to proceed")

// SnapshotSpec describes one CSV snapshot (or BILLmanager two-file services+clients pair) and its explicit as_of timestamp.
type SnapshotSpec struct {
	Path        string
	ClientsPath string
	AsOf        time.Time
}

// Options configures an offline backtest run.
type Options struct {
	Snapshots     []SnapshotSpec
	PriceUnit     domain.PriceUnit
	ConfirmDrop   bool
	Currency      string
	ScoringPreset domain.ScoringPreset
	MinLossMinor  int64
}

// ScoreBin reports empirical churn vs average predicted sigmoid probability in one score range.
type ScoreBin struct {
	Label            string  `json:"label"`
	MinScore         int     `json:"min_score"`
	MaxScore         int     `json:"max_score"`
	Count            int     `json:"count"`
	Churned          int     `json:"churned"`
	ActualChurnRate  float64 `json:"actual_churn_rate"`
	AvgPredictedProb float64 `json:"avg_predicted_prob"`
}

// LiftMetrics summarizes unique-customer churn rates and lift for a slice (all or active_only).
type LiftMetrics struct {
	AccountsResolved int      `json:"accounts_resolved"`
	AccountsRenewed  int      `json:"accounts_renewed"`
	AccountsChurned  int      `json:"accounts_churned"`
	AccountsMixed    int      `json:"accounts_mixed"`
	HighAccounts     int      `json:"high_accounts"`
	HighChurned      int      `json:"high_churned"`
	BaseChurnRate    float64  `json:"base_churn_rate"`
	HighChurnRate    float64  `json:"high_churn_rate"`
	QueueShare       float64  `json:"queue_share"`
	ChurnRecall      float64  `json:"churn_recall"`
	Lift             *float64 `json:"lift"`
}

// SnapshotStep reports ingestion and transition counts for one snapshot in the sequence.
type SnapshotStep struct {
	Index         int    `json:"index"`
	AsOf          string `json:"as_of"`
	GapDays       int    `json:"gap_days"`
	AccountsTotal int    `json:"accounts_total"`
	ScoredCount   int    `json:"scored_count"`
	NoScoreCount  int    `json:"no_score_count"`
	EventsTotal   int    `json:"events_total"`
	RenewedEvents int    `json:"renewed_events"`
	ChurnedEvents int    `json:"churned_events"`
}

// Result summarizes the offline backtest across all snapshot transitions (FR-006).
type Result struct {
	Preset              string         `json:"preset"`
	SnapshotsCount      int            `json:"snapshots_count"`
	EventsTotal         int            `json:"events_total"` // unique customer outcomes (FR-006 v2)
	RenewedTotal        int            `json:"renewed_total"`
	ChurnedTotal        int            `json:"churned_total"`
	MixedTotal          int            `json:"mixed_total"`
	ServiceEventsTotal  int            `json:"service_events_total"`
	HighEventsTotal     int            `json:"high_events_total"`
	HighChurnedTotal    int            `json:"high_churned_total"`
	BaseChurnRate       float64        `json:"base_churn_rate"`
	HighChurnRate       float64        `json:"high_churn_rate"`
	Lift                *float64       `json:"lift"`
	All                 LiftMetrics    `json:"all"`
	ActiveOnly          LiftMetrics    `json:"active_only"`
	TotalChurnedMRR     int64          `json:"total_churned_mrr_minor"`
	HighChurnedMRR      int64          `json:"high_churned_mrr_minor"`
	HighChurnedMRRShare float64        `json:"high_churned_mrr_share"`
	TotalMRR            int64          `json:"total_mrr_minor"`
	HighMRR             int64          `json:"high_mrr_minor"`
	RevenueLift         *float64       `json:"revenue_lift"`
	ScoreBins           []ScoreBin     `json:"score_bins"`
	MaxSnapshotGapDays  int            `json:"max_snapshot_gap_days"`
	LargeGapWarning     bool           `json:"large_gap_warning"`
	SmallSampleWarning  bool           `json:"small_sample_warning"`
	Steps               []SnapshotStep `json:"steps"`
}

// ParseSnapshotsFlag parses a comma-separated list of "<path>:<date>" specs where
// <date> is either YYYY-MM-DD (interpreted as 00:00:00Z) or RFC3339.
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

		spec, err := parseSnapshotEntry(entry)
		if err != nil {
			return nil, fmt.Errorf("snapshot #%d: %w", i+1, err)
		}

		if i > 0 && !spec.AsOf.UTC().Truncate(time.Second).After(specs[i-1].AsOf.UTC().Truncate(time.Second)) {
			return nil, fmt.Errorf("snapshot #%d as_of (%s) must be strictly after snapshot #%d (%s)",
				i+1, domain.FormatUTC(spec.AsOf), i, domain.FormatUTC(specs[i-1].AsOf))
		}

		specs = append(specs, spec)
	}

	if len(specs) < 2 {
		return nil, errors.New("at least 2 snapshots are required for backtest")
	}
	return specs, nil
}

func parseSnapshotEntry(entry string) (SnapshotSpec, error) {
	for idx := 0; idx < len(entry); idx++ {
		if entry[idx] != ':' {
			continue
		}
		pathPart := strings.TrimSpace(entry[:idx])
		dateStr := strings.TrimSpace(entry[idx+1:])
		if pathPart == "" || dateStr == "" {
			continue
		}
		t, ok := parseAsOfDate(dateStr)
		if !ok {
			continue
		}
		if plusIdx := strings.IndexByte(pathPart, '+'); plusIdx >= 0 {
			rest := pathPart[plusIdx+1:]
			if strings.ContainsRune(rest, '+') {
				return SnapshotSpec{}, errors.New("expected <services.csv>+<clients.csv>:<YYYY-MM-DD|RFC3339>")
			}
			srvPath := strings.TrimSpace(pathPart[:plusIdx])
			cliPath := strings.TrimSpace(rest)
			if srvPath == "" || cliPath == "" {
				return SnapshotSpec{}, errors.New("expected <services.csv>+<clients.csv>:<YYYY-MM-DD|RFC3339>")
			}
			return SnapshotSpec{Path: srvPath, ClientsPath: cliPath, AsOf: t}, nil
		}
		return SnapshotSpec{Path: pathPart, AsOf: t}, nil
	}
	return SnapshotSpec{}, errors.New("expected <path>:<YYYY-MM-DD|RFC3339>")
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

type priorAccountState struct {
	score     int
	mrrMinor  int64
	hasNonAct bool // true if account had any paid suspended or stale active service at prior snapshot
}

type priorSnapshotState struct {
	accounts     map[int64]priorAccountState
	serviceTerms map[int64]string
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

	preset := opts.ScoringPreset
	if preset == "" {
		preset = domain.PresetBalanced
	}

	db, err := storage.OpenInMemory(ctx)
	if err != nil {
		return Result{}, fmt.Errorf("open in-memory sqlite: %w", err)
	}
	defer func() {
		_ = db.Close()
	}()

	minLoss := opts.MinLossMinor
	if minLoss < 0 {
		minLoss = 0
	}

	imp := ingest.NewImporter(db, ingest.Options{
		ControlPercent:       0,
		Currency:             currency,
		ScoringPreset:        preset,
		SkipCohortAssignment: true,
	}, nil)
	defer imp.Close()

	bins := []ScoreBin{
		{Label: "0-39", MinScore: 0, MaxScore: 39},
		{Label: "40-54", MinScore: 40, MaxScore: 54},
		{Label: "55-69", MinScore: 55, MaxScore: 69},
		{Label: "70-84", MinScore: 70, MaxScore: 84},
		{Label: "85-100", MinScore: 85, MaxScore: 100},
	}
	binProbSum := make([]float64, len(bins))

	res := Result{
		Preset:         string(preset),
		SnapshotsCount: len(opts.Snapshots),
		Steps:          make([]SnapshotStep, 0, len(opts.Snapshots)),
		ScoreBins:      bins,
	}

	for i, spec := range opts.Snapshots {
		if strings.TrimSpace(spec.Path) == "" {
			return Result{}, fmt.Errorf("snapshot #%d path must not be empty", i+1)
		}
		if spec.AsOf.IsZero() {
			return Result{}, fmt.Errorf("snapshot #%d as_of must not be zero", i+1)
		}

		// Read pre-transition scores and active-only flags BEFORE importing snapshot i
		// so churned/deleted services are attributed without future leakage.
		var prevState priorSnapshotState
		gapDays := 0
		if i > 0 {
			gapDays = int(math.Round(spec.AsOf.UTC().Sub(opts.Snapshots[i-1].AsOf.UTC()).Hours() / 24.0))
			if gapDays > res.MaxSnapshotGapDays {
				res.MaxSnapshotGapDays = gapDays
			}
			prevState, err = loadPriorAccountStates(ctx, db, opts.Snapshots[i-1].AsOf.UTC(), minLoss)
			if err != nil {
				return Result{}, fmt.Errorf("snapshot #%d: load prior account states: %w", i+1, err)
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
			GapDays:       gapDays,
			AccountsTotal: impRes.AccountsTotal,
			ScoredCount:   impRes.ScoredCount,
			NoScoreCount:  impRes.NoScoreCount,
		}

		if i > 0 {
			stepAgg, evErr := aggregateRunEvents(ctx, db, impRes.RunID, prevState)
			if evErr != nil {
				return Result{}, fmt.Errorf("snapshot #%d: aggregate events: %w", i+1, evErr)
			}
			step.RenewedEvents = stepAgg.renewedServices
			step.ChurnedEvents = stepAgg.churnedServices
			step.EventsTotal = stepAgg.renewedServices + stepAgg.churnedServices
			res.ServiceEventsTotal += step.EventsTotal

			res.All.AccountsResolved += stepAgg.all.AccountsResolved
			res.All.AccountsRenewed += stepAgg.all.AccountsRenewed
			res.All.AccountsChurned += stepAgg.all.AccountsChurned
			res.All.AccountsMixed += stepAgg.all.AccountsMixed
			res.All.HighAccounts += stepAgg.all.HighAccounts
			res.All.HighChurned += stepAgg.all.HighChurned

			res.ActiveOnly.AccountsResolved += stepAgg.activeOnly.AccountsResolved
			res.ActiveOnly.AccountsRenewed += stepAgg.activeOnly.AccountsRenewed
			res.ActiveOnly.AccountsChurned += stepAgg.activeOnly.AccountsChurned
			res.ActiveOnly.AccountsMixed += stepAgg.activeOnly.AccountsMixed
			res.ActiveOnly.HighAccounts += stepAgg.activeOnly.HighAccounts
			res.ActiveOnly.HighChurned += stepAgg.activeOnly.HighChurned

			res.TotalMRR += stepAgg.totalMRR
			res.HighMRR += stepAgg.highMRR
			res.TotalChurnedMRR += stepAgg.totalChurnedMRR
			res.HighChurnedMRR += stepAgg.highChurnedMRR

			for _, obs := range stepAgg.observations {
				for bIdx := range res.ScoreBins {
					if obs.score >= res.ScoreBins[bIdx].MinScore && obs.score <= res.ScoreBins[bIdx].MaxScore {
						res.ScoreBins[bIdx].Count++
						if obs.churned {
							res.ScoreBins[bIdx].Churned++
						}
						binProbSum[bIdx] += domain.ChurnProbability(obs.score)
						break
					}
				}
			}
		}

		res.Steps = append(res.Steps, step)
	}

	finalizeLiftMetrics(&res.All)
	finalizeLiftMetrics(&res.ActiveOnly)

	// Populate top-level fields from unique-customer All metrics for compatibility.
	res.EventsTotal = res.All.AccountsResolved
	res.RenewedTotal = res.All.AccountsRenewed
	res.ChurnedTotal = res.All.AccountsChurned
	res.MixedTotal = res.All.AccountsMixed
	res.HighEventsTotal = res.All.HighAccounts
	res.HighChurnedTotal = res.All.HighChurned
	res.BaseChurnRate = res.All.BaseChurnRate
	res.HighChurnRate = res.All.HighChurnRate
	res.Lift = res.All.Lift

	if res.TotalChurnedMRR > 0 {
		res.HighChurnedMRRShare = float64(res.HighChurnedMRR) / float64(res.TotalChurnedMRR)
	}
	if res.TotalMRR > 0 && res.HighMRR > 0 && res.TotalChurnedMRR > 0 {
		baseRevRate := float64(res.TotalChurnedMRR) / float64(res.TotalMRR)
		highRevRate := float64(res.HighChurnedMRR) / float64(res.HighMRR)
		if baseRevRate > 0 {
			rl := highRevRate / baseRevRate
			res.RevenueLift = &rl
		}
	}

	for bIdx := range res.ScoreBins {
		if res.ScoreBins[bIdx].Count > 0 {
			res.ScoreBins[bIdx].ActualChurnRate = float64(res.ScoreBins[bIdx].Churned) / float64(res.ScoreBins[bIdx].Count)
			res.ScoreBins[bIdx].AvgPredictedProb = binProbSum[bIdx] / float64(res.ScoreBins[bIdx].Count)
		}
	}

	res.LargeGapWarning = res.MaxSnapshotGapDays > LargeGapDaysThreshold
	res.SmallSampleWarning = res.All.AccountsResolved < SmallSampleThreshold

	return res, nil
}

func finalizeLiftMetrics(m *LiftMetrics) {
	if m.AccountsResolved > 0 {
		m.BaseChurnRate = float64(m.AccountsChurned) / float64(m.AccountsResolved)
		m.QueueShare = float64(m.HighAccounts) / float64(m.AccountsResolved)
	}
	if m.AccountsChurned > 0 {
		m.ChurnRecall = float64(m.HighChurned) / float64(m.AccountsChurned)
	}
	if m.HighAccounts > 0 {
		m.HighChurnRate = float64(m.HighChurned) / float64(m.HighAccounts)
	}
	if m.BaseChurnRate > 0 && m.HighAccounts > 0 {
		lift := m.HighChurnRate / m.BaseChurnRate
		m.Lift = &lift
	}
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

	var clientsReader io.Reader
	if strings.TrimSpace(spec.ClientsPath) != "" {
		cf, cErr := os.Open(spec.ClientsPath)
		if cErr != nil {
			return ingest.ImportResult{}, fmt.Errorf("open clients file: %w", cErr)
		}
		defer func() {
			_ = cf.Close()
		}()
		clientsReader = cf
	}

	return imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader:        f,
		ClientsReader: clientsReader,
		Source:        domain.RunSourceCSV,
		AsOf:          spec.AsOf,
		PriceUnit:     priceUnit,
		ConfirmDrop:   confirmDrop,
	})
}

func loadPriorAccountStates(ctx context.Context, db *sql.DB, prevAsOf time.Time, minLossMinor int64) (priorSnapshotState, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT id, risk_score
		FROM accounts
		WHERE erased_at IS NULL
		  AND score_status = 'scored'
		  AND risk_score IS NOT NULL
		  AND COALESCE(expected_loss_minor, 0) >= ?
	`, minLossMinor)
	if err != nil {
		return priorSnapshotState{}, err
	}
	defer rows.Close()

	states := make(map[int64]priorAccountState)
	for rows.Next() {
		var id int64
		var score int
		if err := rows.Scan(&id, &score); err != nil {
			return priorSnapshotState{}, err
		}
		states[id] = priorAccountState{score: score}
	}
	if err := rows.Err(); err != nil {
		return priorSnapshotState{}, err
	}
	_ = rows.Close()

	// Load scorable services to calculate MRR, snapshot prior payment_term, and detect paid suspended/stale accounts.
	svcRows, err := db.QueryContext(ctx, `
		SELECT id, account_id, status, price_minor, payment_term, expires_at
		FROM services
		WHERE status IN ('active', 'suspended')
	`)
	if err != nil {
		return priorSnapshotState{}, err
	}
	defer svcRows.Close()

	serviceTerms := make(map[int64]string)
	staleCutoff := prevAsOf.UTC().Add(-24 * time.Hour)
	for svcRows.Next() {
		var (
			svcID  int64
			accID  int64
			status string
			price  int64
			term   string
			expStr string
		)
		if err := svcRows.Scan(&svcID, &accID, &status, &price, &term, &expStr); err != nil {
			return priorSnapshotState{}, err
		}
		serviceTerms[svcID] = term
		st, ok := states[accID]
		if !ok {
			continue
		}
		st.mrrMinor += domain.MonthlyPriceMinor(price, term)
		if price > 0 {
			if status == domain.ServiceStatusSuspended {
				st.hasNonAct = true
			} else if expTime, pErr := domain.ParseUTC(expStr); pErr == nil && expTime.Before(staleCutoff) {
				st.hasNonAct = true
			}
		}
		states[accID] = st
	}
	if err := svcRows.Err(); err != nil {
		return priorSnapshotState{}, err
	}
	return priorSnapshotState{
		accounts:     states,
		serviceTerms: serviceTerms,
	}, nil
}

type accountObs struct {
	score   int
	churned bool
}

type stepAggregate struct {
	renewedServices int
	churnedServices int
	all             LiftMetrics
	activeOnly      LiftMetrics
	totalMRR        int64
	highMRR         int64
	totalChurnedMRR int64
	highChurnedMRR  int64
	observations    []accountObs
}

func aggregateRunEvents(
	ctx context.Context,
	db *sql.DB,
	runID int64,
	prev priorSnapshotState,
) (stepAggregate, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT se.service_id, se.account_id, se.event_type, se.amount_minor, s.payment_term
		FROM service_events se
		JOIN services s ON s.id = se.service_id
		WHERE se.score_run_id = ?
	`, runID)
	if err != nil {
		return stepAggregate{}, err
	}
	defer rows.Close()

	type accOutcome struct {
		hasRenewed bool
		hasChurned bool
		churnedMRR int64
	}
	perAcc := make(map[int64]*accOutcome)
	var agg stepAggregate

	for rows.Next() {
		var (
			serviceID   int64
			accountID   int64
			eventType   string
			amountMinor int64
			postTerm    string
		)
		if err := rows.Scan(&serviceID, &accountID, &eventType, &amountMinor, &postTerm); err != nil {
			return stepAggregate{}, err
		}
		if _, ok := prev.accounts[accountID]; !ok {
			// Skip accounts without a prior score (no_score or filtered out by MinLossMinor).
			continue
		}
		ao, exists := perAcc[accountID]
		if !exists {
			ao = &accOutcome{}
			perAcc[accountID] = ao
		}
		switch eventType {
		case domain.EventTypeRenewed:
			agg.renewedServices++
			ao.hasRenewed = true
		case domain.EventTypeChurned:
			agg.churnedServices++
			ao.hasChurned = true
			term := postTerm
			if priorTerm, ok := prev.serviceTerms[serviceID]; ok && priorTerm != "" {
				term = priorTerm
			}
			ao.churnedMRR += domain.MonthlyPriceMinor(amountMinor, term)
		}
	}
	if err := rows.Err(); err != nil {
		return stepAggregate{}, err
	}

	for accID, ao := range perAcc {
		ps := prev.accounts[accID]
		isHigh := ps.score >= domain.HighRiskThreshold
		pureChurn := ao.hasChurned && !ao.hasRenewed
		pureRenew := ao.hasRenewed && !ao.hasChurned
		isMixed := ao.hasRenewed && ao.hasChurned

		apply := func(m *LiftMetrics) {
			m.AccountsResolved++
			switch {
			case isMixed:
				m.AccountsMixed++
			case pureRenew:
				m.AccountsRenewed++
			case pureChurn:
				m.AccountsChurned++
			}
			if isHigh {
				m.HighAccounts++
				if pureChurn {
					m.HighChurned++
				}
			}
		}

		apply(&agg.all)
		if !ps.hasNonAct {
			apply(&agg.activeOnly)
		}

		agg.totalMRR += ps.mrrMinor
		agg.totalChurnedMRR += ao.churnedMRR
		if isHigh {
			agg.highMRR += ps.mrrMinor
			agg.highChurnedMRR += ao.churnedMRR
		}

		agg.observations = append(agg.observations, accountObs{
			score:   ps.score,
			churned: pureChurn,
		})
	}

	return agg, nil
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

func formatLiftPtr(p *float64) string {
	if p == nil {
		return "n/a"
	}
	return fmt.Sprintf("%.2fx", *p)
}

// FormatText writes a compact Russian summary of Result for CLI usage.
func FormatText(w io.Writer, res Result) error {
	var b strings.Builder
	if res.Preset != "" {
		fmt.Fprintf(&b, "Пресет: %s\n", res.Preset)
	}
	fmt.Fprintf(&b, "Снимков обработано: %d (макс. шаг: %d дн.)\n", res.SnapshotsCount, res.MaxSnapshotGapDays)
	fmt.Fprintf(&b, "Исходов клиентов (events_total): %d (продлено: %d, ушло: %d, смешанных: %d; событий услуг: %d)\n",
		res.All.AccountsResolved, res.All.AccountsRenewed, res.All.AccountsChurned, res.All.AccountsMixed, res.ServiceEventsTotal)
	fmt.Fprintf(&b, "[Все клиенты] base_churn_rate: %.2f%% (%d/%d) | high_churn_rate (score >= %d): %.2f%% (%d/%d) | queue_share: %.1f%% | churn_recall: %.1f%% | lift: %s\n",
		res.All.BaseChurnRate*100, res.All.AccountsChurned, res.All.AccountsResolved,
		domain.HighRiskThreshold, res.All.HighChurnRate*100, res.All.HighChurned, res.All.HighAccounts,
		res.All.QueueShare*100, res.All.ChurnRecall*100, formatLiftPtr(res.All.Lift))
	fmt.Fprintf(&b, "[Только active] base_churn_rate: %.2f%% (%d/%d) | high_churn_rate (score >= %d): %.2f%% (%d/%d) | queue_share: %.1f%% | churn_recall: %.1f%% | lift: %s\n",
		res.ActiveOnly.BaseChurnRate*100, res.ActiveOnly.AccountsChurned, res.ActiveOnly.AccountsResolved,
		domain.HighRiskThreshold, res.ActiveOnly.HighChurnRate*100, res.ActiveOnly.HighChurned, res.ActiveOnly.HighAccounts,
		res.ActiveOnly.QueueShare*100, res.ActiveOnly.ChurnRecall*100, formatLiftPtr(res.ActiveOnly.Lift))
	fmt.Fprintf(&b, "MRR под риском: ушло %s (в high: %s, доля %.1f%%) | revenue_lift: %s\n",
		domain.FormatMoneyMinor(res.TotalChurnedMRR, domain.DefaultCurrency),
		domain.FormatMoneyMinor(res.HighChurnedMRR, domain.DefaultCurrency),
		res.HighChurnedMRRShare*100,
		formatLiftPtr(res.RevenueLift))

	b.WriteString("Корзины калибровки:\n")
	for _, bin := range res.ScoreBins {
		if bin.Count == 0 {
			continue
		}
		fmt.Fprintf(&b, "  %6s: клиентов=%d, ушло=%d, факт=%.1f%%, прогноз=%.1f%%\n",
			bin.Label, bin.Count, bin.Churned, bin.ActualChurnRate*100, bin.AvgPredictedProb*100)
	}

	if res.LargeGapWarning {
		fmt.Fprintf(&b, "ВНИМАНИЕ: шаг между снимками (%d дн.) > %d дн. — часть активных услуг истекает вне горизонта срочности.\n",
			res.MaxSnapshotGapDays, LargeGapDaysThreshold)
	}
	if res.SmallSampleWarning {
		fmt.Fprintf(&b, "ВНИМАНИЕ: малая выборка (< %d уникальных клиентов с исходами), оценка lift ненадёжна.\n", SmallSampleThreshold)
	}

	_, err := io.WriteString(w, b.String())
	return err
}

// FormatComparisonText writes a compact table comparing multiple preset backtest results.
func FormatComparisonText(w io.Writer, results []Result) error {
	var b strings.Builder
	b.WriteString("Пресет    | Клиентов | All Lift | Active Lift | Revenue Lift | Queue% | Recall% | High MRR%\n")
	b.WriteString("----------+----------+----------+-------------+--------------+--------+---------+----------\n")
	for _, r := range results {
		fmt.Fprintf(&b, "%-9s | %8d | %8s | %11s | %12s | %5.1f%% | %6.1f%% | %8.1f%%\n",
			r.Preset, r.All.AccountsResolved, formatLiftPtr(r.All.Lift), formatLiftPtr(r.ActiveOnly.Lift),
			formatLiftPtr(r.RevenueLift), r.All.QueueShare*100, r.All.ChurnRecall*100, r.HighChurnedMRRShare*100)
	}
	_, err := io.WriteString(w, b.String())
	return err
}
