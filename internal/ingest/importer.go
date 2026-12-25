package ingest

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"time"

	"norisk/internal/domain"
	"norisk/internal/storage"
)

var (
	// ErrOutOfOrderSnapshot is returned when a snapshot's as_of is earlier than the latest completed score_run.
	ErrOutOfOrderSnapshot = errors.New("snapshot as_of is earlier than latest completed import")
)

const (
	defaultWindowDays        = 30
	dropGuardrailMinActive   = 5
	dropGuardrailMaxDropPct  = 20
)

// Options configures snapshot ingestion, cohort split, and observation window.
type Options struct {
	ControlPercent       int
	MinLossMinor         int64
	VIPLossMinor         int64
	WindowDays           int
	Currency             string
	ScoringPreset        domain.ScoringPreset
	SkipCohortAssignment bool
}

// ImportRequest describes an incoming CSV snapshot import.
type ImportRequest struct {
	Reader         io.Reader
	ClientsReader  io.Reader // optional separate clients.csv for BILLmanager 6 two-file exports
	Source         string
	AsOf           time.Time
	PriceUnit      domain.PriceUnit
	SessionID      string
	ConfirmDrop    bool
	ControlPercent *int
}

// ConfirmRequest confirms a previously paused (>20% drop) snapshot via one-time token.
type ConfirmRequest struct {
	PendingToken string
	SessionID    string
}

// ImportSnapshotRequest describes a pre-parsed snapshot import (e.g. from BILLmanager connector).
type ImportSnapshotRequest struct {
	Source         string
	AsOf           time.Time
	SessionID      string
	ConfirmDrop    bool
	ControlPercent *int
}

// ImportResult summarizes the outcome of a snapshot import run.
type ImportResult struct {
	RunID              int64
	Status             string
	AsOf               time.Time
	AccountsTotal      int
	ScoredCount        int
	NoScoreCount       int
	RenewedEvents      int
	ChurnedEvents      int
	AssignedWork       int
	AssignedControl    int
	AssignedVIP        int
	PendingToken       string
	PrevActiveCount    int
	MissingActiveCount int
	MissingRatio       float64
	SkippedOrderRows   int
	LimitedDataMode    bool
	ValidationErrors   []domain.FieldError
}

// Importer executes atomic snapshot validation, guardrail checks, diffing, scoring, and cohort assignment.
type Importer struct {
	db          *sql.DB
	opts        Options
	pending     *PendingStore
	ownsPending bool
	now         func() time.Time
}

// NewImporter creates a snapshot Importer backed by db and pending store.
func NewImporter(db *sql.DB, opts Options, pending *PendingStore) *Importer {
	if opts.WindowDays <= 0 {
		opts.WindowDays = defaultWindowDays
	}
	if opts.Currency == "" {
		opts.Currency = domain.DefaultCurrency
	}
	ownsPending := false
	if pending == nil {
		pending = NewPendingStore(DefaultPendingTTL)
		ownsPending = true
	}
	return &Importer{
		db:          db,
		opts:        opts,
		pending:     pending,
		ownsPending: ownsPending,
		now:         func() time.Time { return time.Now().UTC() },
	}
}

// Close releases resources owned by Importer (such as an internally created PendingStore).
func (imp *Importer) Close() {
	if imp != nil && imp.ownsPending && imp.pending != nil {
		imp.pending.Close()
	}
}

// WithClock overrides system clock for created_at/updated_at timestamps (for tests).
func (imp *Importer) WithClock(now func() time.Time) *Importer {
	if now != nil {
		imp.now = now
	}
	return imp
}

// PendingStore returns the in-memory store for awaiting_confirm snapshots.
func (imp *Importer) PendingStore() *PendingStore {
	return imp.pending
}

// ImportCSV parses, validates, and atomically ingests a CSV snapshot.
func (imp *Importer) ImportCSV(ctx context.Context, req ImportRequest) (ImportResult, error) {
	source := req.Source
	if source == "" {
		source = domain.RunSourceCSV
	}
	asOf := req.AsOf
	if asOf.IsZero() {
		asOf = imp.now().UTC()
	} else {
		asOf = asOf.UTC()
	}
	priceUnit := req.PriceUnit
	if priceUnit == "" {
		priceUnit = domain.PriceUnitRub
	}
	if req.ControlPercent != nil && (*req.ControlPercent < 0 || *req.ControlPercent > 50) {
		return ImportResult{}, fmt.Errorf("invalid control_percent %d: must be between 0 and 50", *req.ControlPercent)
	}
	controlPercentOverride := cloneIntPtr(req.ControlPercent)

	var snap *domain.ParsedSnapshot
	var err error
	parseOpts := domain.CSVParseOptions{
		PriceUnit: priceUnit,
		Currency:  imp.opts.Currency,
	}
	if req.ClientsReader != nil {
		snap, err = domain.ParseSplitCSV(req.Reader, req.ClientsReader, parseOpts)
	} else {
		snap, err = domain.ParseCSV(req.Reader, parseOpts)
	}
	if err != nil {
		var valErr *domain.ValidationError
		if errors.As(err, &valErr) {
			runID, recErr := imp.recordRejectedRun(ctx, source, asOf, len(valErr.Errors))
			if recErr != nil {
				return ImportResult{}, fmt.Errorf("record rejected run: %w", recErr)
			}
			return ImportResult{
				RunID:            runID,
				Status:           domain.RunStatusRejected,
				AsOf:             asOf,
				ValidationErrors: valErr.Errors,
			}, valErr
		}
		return ImportResult{}, err
	}

	return imp.importSnapshot(ctx, snap, source, asOf, req.SessionID, req.ConfirmDrop, nil, controlPercentOverride)
}

// ConfirmPending consumes a one-time pending_token bound to sessionID and commits the paused snapshot.
func (imp *Importer) ConfirmPending(ctx context.Context, req ConfirmRequest) (ImportResult, error) {
	entry, err := imp.pending.Consume(req.PendingToken, req.SessionID)
	if err != nil {
		return ImportResult{}, err
	}
	baseRunID := entry.BaseScoreRunID
	return imp.importSnapshot(ctx, entry.Snapshot, entry.Source, entry.AsOf, req.SessionID, true, &baseRunID, cloneIntPtr(entry.ControlPercent))
}

// ImportSnapshot atomically ingests a pre-parsed snapshot using the full diff/scoring/guardrail pipeline.
func (imp *Importer) ImportSnapshot(ctx context.Context, snap *domain.ParsedSnapshot, req ImportSnapshotRequest) (*ImportResult, error) {
	if snap == nil {
		return nil, errors.New("snapshot must not be nil")
	}
	source := req.Source
	if source == "" {
		source = domain.RunSourceCSV
	}
	asOf := req.AsOf
	if asOf.IsZero() {
		asOf = imp.now().UTC()
	} else {
		asOf = asOf.UTC()
	}
	if req.ControlPercent != nil && (*req.ControlPercent < 0 || *req.ControlPercent > 50) {
		return nil, fmt.Errorf("invalid control_percent %d: must be between 0 and 50", *req.ControlPercent)
	}
	res, err := imp.importSnapshot(ctx, snap, source, asOf, req.SessionID, req.ConfirmDrop, nil, cloneIntPtr(req.ControlPercent))
	if err != nil {
		return nil, err
	}
	return &res, nil
}

type existingServiceRow struct {
	ID          int64
	AccountID   int64
	ExternalID  string
	PriceMinor  int64
	PaymentTerm string
	Status      string
	ExpiresAt   time.Time
	AutoProlong *bool
}

type activeAssignmentRow struct {
	ID            int64
	AccountID     int64
	Cohort        string
	WindowStartAt time.Time
	WindowEndAt   time.Time
}

func (imp *Importer) recordRejectedRun(ctx context.Context, source string, asOf time.Time, errCount int) (int64, error) {
	nowStr := domain.FormatUTC(imp.now())
	asOfStr := domain.FormatUTC(asOf)
	note := fmt.Sprintf("Ошибки проверки файла: %d", errCount)

	res, err := imp.db.ExecContext(ctx, `
		INSERT INTO score_runs (source, as_of, status, accounts_total, scored_count, no_score_count, note, created_at)
		VALUES (?, ?, ?, 0, 0, 0, ?, ?)
	`, source, asOfStr, domain.RunStatusRejected, note, nowStr)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (imp *Importer) importSnapshot(
	ctx context.Context,
	snap *domain.ParsedSnapshot,
	source string,
	asOf time.Time,
	sessionID string,
	confirmDrop bool,
	expectedBaseRunID *int64,
	controlPercentOverride *int,
) (ImportResult, error) {
	tx, err := storage.BeginImmediate(ctx, imp.db)
	if err != nil {
		return ImportResult{}, fmt.Errorf("begin import tx: %w", err)
	}
	defer func() {
		if tx != nil {
			_ = tx.Rollback()
		}
	}()

	asOfUTC := asOf.UTC().Truncate(time.Second)
	asOfStr := domain.FormatUTC(asOfUTC)
	nowStr := domain.FormatUTC(imp.now())

	// 0. Check database freshness (for ConfirmPending) and monotonic snapshot ordering (as_of >= latest completed as_of).
	var latestCompletedRunID int64
	var maxAsOf sql.NullString
	if err := tx.QueryRowContext(ctx, `
		SELECT COALESCE(MAX(id), 0), MAX(as_of)
		FROM score_runs
		WHERE status = 'completed'
	`).Scan(&latestCompletedRunID, &maxAsOf); err != nil {
		return ImportResult{}, fmt.Errorf("query latest completed score_run: %w", err)
	}
	if expectedBaseRunID != nil && *expectedBaseRunID != latestCompletedRunID {
		return ImportResult{}, ErrPendingStale
	}
	if maxAsOf.Valid && maxAsOf.String != "" {
		latestAsOf, parseErr := domain.ParseUTC(maxAsOf.String)
		if parseErr != nil {
			return ImportResult{}, fmt.Errorf("parse latest completed as_of: %w", parseErr)
		}
		if asOfUTC.Before(latestAsOf.UTC().Truncate(time.Second)) {
			return ImportResult{}, ErrOutOfOrderSnapshot
		}
	}

	// 0.5. Filter out accounts previously erased under 152-FZ (salted SHA-256 tombstone check) BEFORE diff and UPSERT.
	salt, err := storage.GetPIIHashSaltTx(ctx, tx)
	if err != nil {
		return ImportResult{}, err
	}
	extraSalts, err := storage.GetPIIHashExtraSaltsTx(ctx, tx)
	if err != nil {
		return ImportResult{}, err
	}
	salts := make([]string, 0, 1+len(extraSalts))
	if salt != "" {
		salts = append(salts, salt)
	}
	for _, es := range extraSalts {
		if es != "" && es != salt {
			salts = append(salts, es)
		}
	}
	erasedHashes, err := loadErasedExternalIDHashesTx(ctx, tx)
	if err != nil {
		return ImportResult{}, err
	}
	filteredAccounts := make([]domain.ParsedAccount, 0, len(snap.Accounts))
	filteredServicesByID := make(map[string]domain.ParsedService, len(snap.ServicesByID))
	for _, acc := range snap.Accounts {
		if len(erasedHashes) > 0 {
			erased := false
			for _, s := range salts {
				if _, ok := erasedHashes[storage.HashExternalID(s, acc.ExternalID)]; ok {
					erased = true
					break
				}
			}
			if erased {
				continue
			}
		}
		filteredAccounts = append(filteredAccounts, acc)
		for _, svc := range acc.Services {
			filteredServicesByID[svc.ExternalID] = svc
		}
	}

	// 1. Load existing services (for non-erased accounts) to check the >20% drop guardrail and perform diff.
	prevServices, err := loadExistingServicesTx(ctx, tx)
	if err != nil {
		return ImportResult{}, err
	}

	prevActiveCount := 0
	missingActiveCount := 0
	for _, ps := range prevServices {
		if !domain.IsScorableServiceStatus(ps.Status) {
			continue
		}
		prevActiveCount++
		if _, found := filteredServicesByID[ps.ExternalID]; !found {
			missingActiveCount++
		}
	}

	// 2. Drop guardrail (FR-004): >20% missing active/suspended services when prev_active >= 5.
	if !confirmDrop && prevActiveCount >= dropGuardrailMinActive && missingActiveCount*100 > prevActiveCount*dropGuardrailMaxDropPct {
		note := fmt.Sprintf("Пропало активных услуг: %d из %d", missingActiveCount, prevActiveCount)
		runRes, insErr := tx.ExecContext(ctx, `
			INSERT INTO score_runs (source, as_of, status, accounts_total, scored_count, no_score_count, note, created_at)
			VALUES (?, ?, ?, 0, 0, 0, ?, ?)
		`, source, asOfStr, domain.RunStatusAwaitingConfirm, note, nowStr)
		if insErr != nil {
			return ImportResult{}, fmt.Errorf("insert awaiting_confirm run: %w", insErr)
		}
		runID, idErr := runRes.LastInsertId()
		if idErr != nil {
			return ImportResult{}, idErr
		}

		if commitErr := tx.Commit(); commitErr != nil {
			return ImportResult{}, fmt.Errorf("commit awaiting_confirm tx: %w", commitErr)
		}
		tx = nil

		// Buffer pending snapshot in RAM strictly AFTER DB commit succeeds.
		token, putErr := imp.pending.Put(sessionID, PendingImport{
			Snapshot:           snap,
			Source:             source,
			AsOf:               asOfUTC,
			BaseScoreRunID:     latestCompletedRunID,
			PrevActiveCount:    prevActiveCount,
			MissingActiveCount: missingActiveCount,
			ControlPercent:     cloneIntPtr(controlPercentOverride),
		})
		if putErr != nil {
			return ImportResult{}, fmt.Errorf("store pending snapshot: %w", putErr)
		}

		return ImportResult{
			RunID:              runID,
			Status:             domain.RunStatusAwaitingConfirm,
			AsOf:               asOfUTC,
			PendingToken:       token,
			PrevActiveCount:    prevActiveCount,
			MissingActiveCount: missingActiveCount,
			MissingRatio:       float64(missingActiveCount) / float64(prevActiveCount),
		}, nil
	}

	// 3. Create score_runs record inside the same transaction so FK references stay valid.
	runNote := ""
	if confirmDrop && missingActiveCount > 0 {
		runNote = fmt.Sprintf("Подтверждено пропавших услуг: %d из %d", missingActiveCount, prevActiveCount)
	}
	runRes, err := tx.ExecContext(ctx, `
		INSERT INTO score_runs (source, as_of, status, accounts_total, scored_count, no_score_count, note, created_at)
		VALUES (?, ?, ?, 0, 0, 0, ?, ?)
	`, source, asOfStr, domain.RunStatusCompleted, runNote, nowStr)
	if err != nil {
		return ImportResult{}, fmt.Errorf("insert score_run: %w", err)
	}
	runID, err := runRes.LastInsertId()
	if err != nil {
		return ImportResult{}, err
	}

	// 4. Close expired observation windows BEFORE diff.
	if _, err := tx.ExecContext(ctx, `
		UPDATE work_assignments
		SET is_active = 0
		WHERE is_active = 1 AND window_end_at < ?
	`, asOfStr); err != nil {
		return ImportResult{}, fmt.Errorf("close expired work_assignments: %w", err)
	}

	// 5. Load remaining active assignments and latest contact status per assignment.
	activeAssignments, err := loadActiveAssignmentsTx(ctx, tx)
	if err != nil {
		return ImportResult{}, err
	}
	contactStatusByAssignment, err := loadLatestContactStatusTx(ctx, tx)
	if err != nil {
		return ImportResult{}, err
	}

	// 6. Diff existing active/suspended services against incoming snapshot BEFORE UPSERT.
	// Build per-account 1-to-1 pools of brand-new active service MRRs to avoid false churned on plan replacement/upgrade.
	prevByExtID := make(map[string]existingServiceRow, len(prevServices))
	for _, ps := range prevServices {
		prevByExtID[ps.ExternalID] = ps
	}
	newActiveMRRsByExtAcc := make(map[string][]int64)
	for _, acc := range filteredAccounts {
		for _, svc := range acc.Services {
			if svc.Status != domain.ServiceStatusActive {
				continue
			}
			if _, existed := prevByExtID[svc.ExternalID]; !existed {
				mrr := domain.MonthlyPriceMinor(svc.PriceMinor, svc.PaymentTerm)
				newActiveMRRsByExtAcc[acc.ExternalID] = append(newActiveMRRsByExtAcc[acc.ExternalID], mrr)
			}
		}
	}
	for extAcc, pool := range newActiveMRRsByExtAcc {
		sort.Slice(pool, func(i, j int) bool { return pool[i] < pool[j] })
		newActiveMRRsByExtAcc[extAcc] = pool
	}
	accExtIDByDBID := make(map[int64]string)
	if len(prevServices) > 0 {
		accExtIDByDBID, err = loadAccountExternalIDsTx(ctx, tx)
		if err != nil {
			return ImportResult{}, err
		}
	}

	// Build previous service snapshots per account for cross-snapshot dynamic scoring.
	prevAutoByAcc := make(map[int64]map[string]bool)
	prevPriceByAcc := make(map[int64]map[string]int64)
	for _, ps := range prevServices {
		if ps.AutoProlong != nil {
			if prevAutoByAcc[ps.AccountID] == nil {
				prevAutoByAcc[ps.AccountID] = make(map[string]bool)
			}
			prevAutoByAcc[ps.AccountID][ps.ExternalID] = *ps.AutoProlong
		}
		if prevPriceByAcc[ps.AccountID] == nil {
			prevPriceByAcc[ps.AccountID] = make(map[string]int64)
		}
		prevPriceByAcc[ps.AccountID][ps.ExternalID] = ps.PriceMinor
	}

	renewedEvents := 0
	churnedEvents := 0
	missingAccounts := make(map[int64]struct{})

	for _, prev := range prevServices {
		if !domain.IsScorableServiceStatus(prev.Status) {
			continue
		}

		inc, found := filteredServicesByID[prev.ExternalID]

		var eventType string
		var amountMinor int64
		var newExpiresAt sql.NullString

		if !found {
			prevMRR := domain.MonthlyPriceMinor(prev.PriceMinor, prev.PaymentTerm)
			if extAcc, ok := accExtIDByDBID[prev.AccountID]; ok && consumeReplacementMRR(newActiveMRRsByExtAcc, extAcc, prevMRR) {
				// Replaced/upgraded service ID in same snapshot (1-to-1): mark deleted in services but skip false churned event.
				if _, err := tx.ExecContext(ctx, `
					UPDATE services
					SET status = ?, service_score = NULL, expected_loss_minor = NULL, factors_json = '', last_run_id = ?
					WHERE id = ?
				`, domain.ServiceStatusDeleted, runID, prev.ID); err != nil {
					return ImportResult{}, fmt.Errorf("mark replaced service deleted: %w", err)
				}
				continue
			}
			eventType = domain.EventTypeChurned
			amountMinor = prev.PriceMinor
			newExpiresAt = sql.NullString{Valid: false}
			if _, err := tx.ExecContext(ctx, `
				UPDATE services
				SET status = ?, service_score = NULL, expected_loss_minor = NULL, factors_json = '', last_run_id = ?
				WHERE id = ?
			`, domain.ServiceStatusDeleted, runID, prev.ID); err != nil {
				return ImportResult{}, fmt.Errorf("mark missing service deleted: %w", err)
			}
			missingAccounts[prev.AccountID] = struct{}{}
		} else if inc.Status == domain.ServiceStatusCancelled || inc.Status == domain.ServiceStatusDeleted {
			prevMRR := domain.MonthlyPriceMinor(prev.PriceMinor, prev.PaymentTerm)
			if extAcc, ok := accExtIDByDBID[prev.AccountID]; ok && consumeReplacementMRR(newActiveMRRsByExtAcc, extAcc, prevMRR) {
				continue
			}
			eventType = domain.EventTypeChurned
			amountMinor = prev.PriceMinor
			newExpiresAt = sql.NullString{String: domain.FormatUTC(inc.ExpiresAt), Valid: true}
		} else if inc.Status == domain.ServiceStatusActive && isValidRenewalShift(prev.ExpiresAt, inc.ExpiresAt, prev.PaymentTerm) {
			eventType = domain.EventTypeRenewed
			amountMinor = inc.PriceMinor
			newExpiresAt = sql.NullString{String: domain.FormatUTC(inc.ExpiresAt), Valid: true}
		} else {
			continue
		}

		var assignmentID sql.NullInt64
		cohort := domain.CohortUnassigned
		contactStatus := domain.ContactStatusNone

		if asgn, ok := activeAssignments[prev.AccountID]; ok && !asOfUTC.Before(asgn.WindowStartAt) && !asOfUTC.After(asgn.WindowEndAt) {
			assignmentID = sql.NullInt64{Int64: asgn.ID, Valid: true}
			cohort = asgn.Cohort
			if cohort != domain.CohortControl {
				if cs, exists := contactStatusByAssignment[asgn.ID]; exists {
					contactStatus = cs
				}
			}
		}

		if _, err := tx.ExecContext(ctx, `
			INSERT INTO service_events (
				service_id, account_id, score_run_id, assignment_id,
				event_type, cohort, contact_status, amount_minor,
				prev_expires_at, new_expires_at, detected_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`,
			prev.ID,
			prev.AccountID,
			runID,
			assignmentID,
			eventType,
			cohort,
			contactStatus,
			amountMinor,
			domain.FormatUTC(prev.ExpiresAt),
			newExpiresAt,
			asOfStr,
		); err != nil {
			return ImportResult{}, fmt.Errorf("insert service_event: %w", err)
		}

		if eventType == domain.EventTypeRenewed {
			renewedEvents++
		} else {
			churnedEvents++
		}
	}

	// 6.5. Load recent churn/renewal history and sticky cohorts before scoring & assignment.
	recentChurned60d, recentRenewed120d, err := loadRecentEventCountsTx(ctx, tx, asOfUTC)
	if err != nil {
		return ImportResult{}, err
	}
	existingAccIDByExt := make(map[string]int64, len(accExtIDByDBID))
	for dbID, extID := range accExtIDByDBID {
		existingAccIDByExt[extID] = dbID
	}
	stickyCohorts, err := loadStickyCohortsTx(ctx, tx)
	if err != nil {
		return ImportResult{}, err
	}

	// 7. Score accounts and UPSERT non-erased accounts & services.
	accountsTotal := len(filteredAccounts)
	scoredCount := 0
	noScoreCount := 0
	limitedScoredCount := 0

	candidates := make([]domain.SplitCandidate, 0, len(filteredAccounts))
	incomingAccountDBIDs := make(map[int64]struct{}, len(filteredAccounts))

	upsertAccStmt, err := tx.PrepareContext(ctx, `
		INSERT INTO accounts (
			external_id, display_name, email, phone, balance_minor, currency,
			score_status, risk_score, expected_loss_minor, nearest_payment_minor, risk_reason, top_factors_json,
			last_run_id, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(external_id) DO UPDATE SET
			display_name          = excluded.display_name,
			email                 = excluded.email,
			phone                 = excluded.phone,
			balance_minor         = excluded.balance_minor,
			currency              = excluded.currency,
			score_status          = excluded.score_status,
			risk_score            = excluded.risk_score,
			expected_loss_minor   = excluded.expected_loss_minor,
			nearest_payment_minor = excluded.nearest_payment_minor,
			risk_reason           = excluded.risk_reason,
			top_factors_json      = excluded.top_factors_json,
			last_run_id           = excluded.last_run_id,
			updated_at            = excluded.updated_at
		WHERE accounts.erased_at IS NULL
		RETURNING id
	`)
	if err != nil {
		return ImportResult{}, fmt.Errorf("prepare account upsert: %w", err)
	}
	defer func() {
		if upsertAccStmt != nil {
			_ = upsertAccStmt.Close()
		}
	}()

	upsertSvcStmt, err := tx.PrepareContext(ctx, `
		INSERT INTO services (
			account_id, external_id, plan_name, price_minor, payment_term,
			status, created_at, expires_at, auto_prolong,
			service_score, expected_loss_minor, factors_json, last_run_id
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(external_id) DO UPDATE SET
			account_id          = excluded.account_id,
			plan_name           = excluded.plan_name,
			price_minor         = excluded.price_minor,
			payment_term        = excluded.payment_term,
			status              = excluded.status,
			created_at          = excluded.created_at,
			expires_at          = excluded.expires_at,
			auto_prolong        = excluded.auto_prolong,
			service_score       = excluded.service_score,
			expected_loss_minor = excluded.expected_loss_minor,
			factors_json        = excluded.factors_json,
			last_run_id         = excluded.last_run_id
	`)
	if err != nil {
		return ImportResult{}, fmt.Errorf("prepare service upsert: %w", err)
	}
	defer func() {
		if upsertSvcStmt != nil {
			_ = upsertSvcStmt.Close()
		}
	}()

	for _, acc := range filteredAccounts {
		var hist *domain.AccountHistory
		if existingID, ok := existingAccIDByExt[acc.ExternalID]; ok {
			hist = &domain.AccountHistory{
				PrevAutoProlong:          prevAutoByAcc[existingID],
				PrevPriceMinor:           prevPriceByAcc[existingID],
				RecentChurnedServices60d:  recentChurned60d[existingID],
				RecentRenewedServices120d: recentRenewed120d[existingID],
			}
		}
		scored := domain.ScoreAccountWithHistory(acc, acc.Services, asOfUTC, imp.opts.ScoringPreset, hist)
		if scored.ScoreStatus == domain.ScoreStatusScored {
			scoredCount++
			if scored.LimitedDataMode {
				limitedScoredCount++
			}
		} else {
			noScoreCount++
		}

		currency := acc.Currency
		if currency == "" {
			currency = imp.opts.Currency
		}

		var displayName sql.NullString
		if acc.DisplayName != nil {
			displayName = sql.NullString{String: *acc.DisplayName, Valid: true}
		}
		var email sql.NullString
		if acc.Email != nil {
			email = sql.NullString{String: *acc.Email, Valid: true}
		}
		var phone sql.NullString
		if acc.Phone != nil {
			phone = sql.NullString{String: *acc.Phone, Valid: true}
		}
		var balance sql.NullInt64
		if acc.BalanceMinor != nil {
			balance = sql.NullInt64{Int64: *acc.BalanceMinor, Valid: true}
		}
		var riskScore sql.NullInt64
		if scored.RiskScore != nil {
			riskScore = sql.NullInt64{Int64: int64(*scored.RiskScore), Valid: true}
		}
		var expectedLoss sql.NullInt64
		if scored.ExpectedLossMinor != nil {
			expectedLoss = sql.NullInt64{Int64: *scored.ExpectedLossMinor, Valid: true}
		}
		var nearestPayment sql.NullInt64
		if scored.NearestPaymentMinor != nil {
			nearestPayment = sql.NullInt64{Int64: *scored.NearestPaymentMinor, Valid: true}
		}
		topFactorsJSON, jsonErr := marshalRiskFactorsJSON(scored.TopFactors)
		if jsonErr != nil {
			return ImportResult{}, fmt.Errorf("marshal account top_factors_json: %w", jsonErr)
		}

		var accountID int64
		if err := upsertAccStmt.QueryRowContext(ctx,
			acc.ExternalID,
			displayName,
			email,
			phone,
			balance,
			currency,
			scored.ScoreStatus,
			riskScore,
			expectedLoss,
			nearestPayment,
			scored.RiskReason,
			topFactorsJSON,
			runID,
			nowStr,
		).Scan(&accountID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				// Account is marked erased_at IS NOT NULL; skip without resurrecting PII.
				continue
			}
			return ImportResult{}, fmt.Errorf("upsert account: %w", err)
		}
		incomingAccountDBIDs[accountID] = struct{}{}

		scoredByExt := make(map[string]domain.ServiceScore, len(scored.Services))
		for _, ss := range scored.Services {
			scoredByExt[ss.Service.ExternalID] = ss
		}

		for _, svc := range acc.Services {
			var createdAt sql.NullString
			if svc.CreatedAt != nil {
				createdAt = sql.NullString{String: domain.FormatUTC(*svc.CreatedAt), Valid: true}
			}
			var autoProlong sql.NullInt64
			if svc.AutoProlong != nil {
				v := int64(0)
				if *svc.AutoProlong {
					v = 1
				}
				autoProlong = sql.NullInt64{Int64: v, Valid: true}
			}

			var svcScore sql.NullInt64
			var svcExpLoss sql.NullInt64
			var factorsJSON string
			if ss, ok := scoredByExt[svc.ExternalID]; ok && ss.Scorable {
				svcScore = sql.NullInt64{Int64: int64(ss.Score), Valid: true}
				svcExpLoss = sql.NullInt64{Int64: ss.ExpectedLossMinor, Valid: true}
				factorsJSON, jsonErr = marshalRiskFactorsJSON(ss.Factors)
				if jsonErr != nil {
					return ImportResult{}, fmt.Errorf("marshal service factors_json: %w", jsonErr)
				}
			}

			if _, err := upsertSvcStmt.ExecContext(ctx,
				accountID,
				svc.ExternalID,
				svc.PlanName,
				svc.PriceMinor,
				svc.PaymentTerm,
				svc.Status,
				createdAt,
				domain.FormatUTC(svc.ExpiresAt),
				autoProlong,
				svcScore,
				svcExpLoss,
				factorsJSON,
				runID,
			); err != nil {
				return ImportResult{}, fmt.Errorf("upsert service: %w", err)
			}
		}

		_, hasActive := activeAssignments[accountID]
		candidates = append(candidates, domain.SplitCandidate{
			AccountID:           accountID,
			ExternalID:          acc.ExternalID,
			RiskScore:           scored.RiskScore,
			ExpectedLossMinor:   scored.ExpectedLossValue(),
			LossBucket:          scored.LossBucket,
			StickyCohort:        stickyCohorts[accountID],
			HasActiveAssignment: hasActive,
			Erased:              false,
		})
	}
	_ = upsertSvcStmt.Close()
	upsertSvcStmt = nil
	_ = upsertAccStmt.Close()
	upsertAccStmt = nil

	// Update accounts that disappeared completely from the snapshot and have no active/suspended services left.
	for accID := range missingAccounts {
		if _, present := incomingAccountDBIDs[accID]; present {
			continue
		}
		var remainingActive int
		if err := tx.QueryRowContext(ctx, `
			SELECT COUNT(1) FROM services WHERE account_id = ? AND status IN ('active', 'suspended')
		`, accID).Scan(&remainingActive); err != nil {
			return ImportResult{}, fmt.Errorf("check remaining active services: %w", err)
		}
		if remainingActive == 0 {
			if _, err := tx.ExecContext(ctx, `
				UPDATE accounts
				SET score_status = ?, risk_score = NULL, expected_loss_minor = NULL,
				    nearest_payment_minor = NULL, top_factors_json = '',
				    risk_reason = ?, last_run_id = ?, updated_at = ?
				WHERE id = ? AND erased_at IS NULL
			`, domain.ScoreStatusNoScore, "Нет активных или приостановленных услуг", runID, nowStr, accID); err != nil {
				return ImportResult{}, fmt.Errorf("mark disappeared account no_score: %w", err)
			}
		}
	}

	// 8. Deterministic stratified cohort assignment for eligible candidates without an active window.
	assignedWork := 0
	assignedControl := 0
	assignedVIP := 0

	if !imp.opts.SkipCohortAssignment {
		controlPercent, err := storage.GetControlPercentTx(ctx, tx, imp.opts.ControlPercent)
		if err != nil {
			return ImportResult{}, err
		}
		if len(activeAssignments) == 0 && controlPercentOverride != nil {
			if *controlPercentOverride < 0 || *controlPercentOverride > 50 {
				return ImportResult{}, fmt.Errorf("invalid control_percent %d: must be between 0 and 50", *controlPercentOverride)
			}
			controlPercent = *controlPercentOverride
			if err := storage.SetControlPercentTx(ctx, tx, controlPercent); err != nil {
				return ImportResult{}, err
			}
		}

		existingBucketCounts, err := loadActiveBucketCountsTx(ctx, tx)
		if err != nil {
			return ImportResult{}, err
		}

		assignments := domain.AssignCohorts(candidates, existingBucketCounts, domain.SplitOptions{
			ControlPercent: controlPercent,
			MinLossMinor:   imp.opts.MinLossMinor,
			VIPLossMinor:   imp.opts.VIPLossMinor,
			SplitSalt:      domain.DefaultSplitSalt,
		})

		windowEndStr := domain.FormatUTC(asOfUTC.Add(time.Duration(imp.opts.WindowDays) * 24 * time.Hour))
		for _, a := range assignments {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO work_assignments (
					account_id, assigned_run_id, cohort, loss_bucket,
					window_start_at, window_end_at, initial_score, expected_loss_minor, is_active
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 1)
			`,
				a.AccountID,
				runID,
				a.Cohort,
				a.LossBucket,
				asOfStr,
				windowEndStr,
				a.InitialScore,
				a.ExpectedLossMinor,
			); err != nil {
				return ImportResult{}, fmt.Errorf("insert work_assignment: %w", err)
			}

			if a.Cohort == domain.CohortWork || a.Cohort == domain.CohortControl {
				if _, err := tx.ExecContext(ctx, `
					INSERT OR IGNORE INTO account_cohorts (account_id, cohort, assigned_at)
					VALUES (?, ?, ?)
				`, a.AccountID, a.Cohort, asOfStr); err != nil {
					return ImportResult{}, fmt.Errorf("insert account_cohort: %w", err)
				}
			}

			switch a.Cohort {
			case domain.CohortWork:
				assignedWork++
			case domain.CohortControl:
				assignedControl++
			case domain.CohortVIPWork:
				assignedVIP++
			}
		}
	}

	// 9. Finalize score_runs counters.
	limitedDataMode := scoredCount > 0 && limitedScoredCount*2 > scoredCount
	limitedModeInt := 0
	if limitedDataMode {
		limitedModeInt = 1
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE score_runs
		SET accounts_total = ?, scored_count = ?, no_score_count = ?, limited_data_mode = ?
		WHERE id = ?
	`, accountsTotal, scoredCount, noScoreCount, limitedModeInt, runID); err != nil {
		return ImportResult{}, fmt.Errorf("finalize score_run: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return ImportResult{}, fmt.Errorf("commit import tx: %w", err)
	}
	tx = nil

	return ImportResult{
		RunID:            runID,
		Status:           domain.RunStatusCompleted,
		AsOf:             asOfUTC,
		AccountsTotal:    accountsTotal,
		ScoredCount:      scoredCount,
		NoScoreCount:     noScoreCount,
		RenewedEvents:    renewedEvents,
		ChurnedEvents:    churnedEvents,
		AssignedWork:     assignedWork,
		AssignedControl:  assignedControl,
		AssignedVIP:      assignedVIP,
		SkippedOrderRows: snap.SkippedOrderRows,
		LimitedDataMode:  limitedDataMode,
	}, nil
}

func loadErasedExternalIDHashesTx(ctx context.Context, tx *sql.Tx) (map[string]struct{}, error) {
	rows, err := tx.QueryContext(ctx, `SELECT external_id_hash FROM erased_external_ids`)
	if err != nil {
		return nil, fmt.Errorf("query erased_external_ids: %w", err)
	}
	defer rows.Close()

	out := make(map[string]struct{})
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			return nil, fmt.Errorf("scan erased_external_id_hash: %w", err)
		}
		out[h] = struct{}{}
	}
	return out, rows.Err()
}

func loadExistingServicesTx(ctx context.Context, tx *sql.Tx) ([]existingServiceRow, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT s.id, s.account_id, s.external_id, s.price_minor, s.payment_term, s.status, s.expires_at, s.auto_prolong
		FROM services s
		JOIN accounts a ON a.id = s.account_id
		WHERE a.erased_at IS NULL
		ORDER BY s.id ASC
	`)
	if err != nil {
		return nil, fmt.Errorf("query existing services: %w", err)
	}
	defer rows.Close()

	var out []existingServiceRow
	for rows.Next() {
		var r existingServiceRow
		var expStr string
		var autoProlong sql.NullInt64
		if err := rows.Scan(&r.ID, &r.AccountID, &r.ExternalID, &r.PriceMinor, &r.PaymentTerm, &r.Status, &expStr, &autoProlong); err != nil {
			return nil, fmt.Errorf("scan existing service: %w", err)
		}
		expTime, err := domain.ParseUTC(expStr)
		if err != nil {
			return nil, fmt.Errorf("parse existing service expires_at: %w", err)
		}
		r.ExpiresAt = expTime
		if autoProlong.Valid {
			v := autoProlong.Int64 == 1
			r.AutoProlong = &v
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func isValidRenewalShift(prevExpires, newExpires time.Time, paymentTerm string) bool {
	shift := newExpires.UTC().Truncate(time.Second).Sub(prevExpires.UTC().Truncate(time.Second))
	if shift <= 0 {
		return false
	}
	switch paymentTerm {
	case domain.PaymentTermQuarter, domain.PaymentTermHalfYear, domain.PaymentTermYear:
		return shift >= 14*24*time.Hour
	case domain.PaymentTermWeek:
		return shift >= 3*24*time.Hour
	case domain.PaymentTermDay, domain.PaymentTermHour:
		return true
	default: // month, other, ""
		return shift >= 7*24*time.Hour
	}
}

func loadAccountExternalIDsTx(ctx context.Context, tx *sql.Tx) (map[int64]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, external_id FROM accounts WHERE erased_at IS NULL`)
	if err != nil {
		return nil, fmt.Errorf("query account external_ids: %w", err)
	}
	defer rows.Close()

	out := make(map[int64]string)
	for rows.Next() {
		var id int64
		var ext string
		if err := rows.Scan(&id, &ext); err != nil {
			return nil, fmt.Errorf("scan account external_id: %w", err)
		}
		out[id] = ext
	}
	return out, rows.Err()
}

func loadRecentEventCountsTx(ctx context.Context, tx *sql.Tx, asOf time.Time) (churned60d, renewed120d map[int64]int, err error) {
	churned60d = make(map[int64]int)
	renewed120d = make(map[int64]int)

	cutoff60 := domain.FormatUTC(asOf.Add(-60 * 24 * time.Hour))
	cutoff120 := domain.FormatUTC(asOf.Add(-120 * 24 * time.Hour))
	asOfStr := domain.FormatUTC(asOf)

	rows, qErr := tx.QueryContext(ctx, `
		SELECT account_id, event_type, COUNT(1)
		FROM service_events
		WHERE detected_at <= ?
		  AND (
		      (event_type = 'churned' AND detected_at >= ?)
		      OR (event_type = 'renewed' AND detected_at >= ?)
		  )
		GROUP BY account_id, event_type
	`, asOfStr, cutoff60, cutoff120)
	if qErr != nil {
		return nil, nil, fmt.Errorf("query recent event counts: %w", qErr)
	}
	defer rows.Close()

	for rows.Next() {
		var accID int64
		var evType string
		var cnt int
		if err := rows.Scan(&accID, &evType, &cnt); err != nil {
			return nil, nil, fmt.Errorf("scan recent event count: %w", err)
		}
		if evType == domain.EventTypeChurned {
			churned60d[accID] = cnt
		} else if evType == domain.EventTypeRenewed {
			renewed120d[accID] = cnt
		}
	}
	return churned60d, renewed120d, rows.Err()
}

func loadStickyCohortsTx(ctx context.Context, tx *sql.Tx) (map[int64]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT account_id, cohort FROM account_cohorts`)
	if err != nil {
		return nil, fmt.Errorf("query sticky cohorts: %w", err)
	}
	defer rows.Close()

	out := make(map[int64]string)
	for rows.Next() {
		var accID int64
		var cohort string
		if err := rows.Scan(&accID, &cohort); err != nil {
			return nil, fmt.Errorf("scan sticky cohort: %w", err)
		}
		out[accID] = cohort
	}
	return out, rows.Err()
}

func loadActiveAssignmentsTx(ctx context.Context, tx *sql.Tx) (map[int64]activeAssignmentRow, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT wa.id, wa.account_id, wa.cohort, wa.window_start_at, wa.window_end_at
		FROM work_assignments wa
		JOIN accounts a ON a.id = wa.account_id
		WHERE wa.is_active = 1 AND a.erased_at IS NULL
	`)
	if err != nil {
		return nil, fmt.Errorf("query active assignments: %w", err)
	}
	defer rows.Close()

	out := make(map[int64]activeAssignmentRow)
	for rows.Next() {
		var r activeAssignmentRow
		var startStr, endStr string
		if err := rows.Scan(&r.ID, &r.AccountID, &r.Cohort, &startStr, &endStr); err != nil {
			return nil, fmt.Errorf("scan active assignment: %w", err)
		}
		startTime, err := domain.ParseUTC(startStr)
		if err != nil {
			return nil, fmt.Errorf("parse window_start_at: %w", err)
		}
		endTime, err := domain.ParseUTC(endStr)
		if err != nil {
			return nil, fmt.Errorf("parse window_end_at: %w", err)
		}
		r.WindowStartAt = startTime
		r.WindowEndAt = endTime
		out[r.AccountID] = r
	}
	return out, rows.Err()
}

func loadLatestContactStatusTx(ctx context.Context, tx *sql.Tx) (map[int64]string, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT al.assignment_id, al.status
		FROM action_logs al
		JOIN work_assignments wa ON wa.id = al.assignment_id
		WHERE wa.is_active = 1
		ORDER BY al.assignment_id ASC, al.created_at DESC, al.id DESC
	`)
	if err != nil {
		return nil, fmt.Errorf("query latest action_logs: %w", err)
	}
	defer rows.Close()

	out := make(map[int64]string)
	for rows.Next() {
		var assignmentID int64
		var status string
		if err := rows.Scan(&assignmentID, &status); err != nil {
			return nil, fmt.Errorf("scan action_log: %w", err)
		}
		if _, seen := out[assignmentID]; seen {
			continue
		}
		switch status {
		case domain.ActionStatusContacted:
			out[assignmentID] = domain.ContactStatusContacted
		case domain.ActionStatusSkipped:
			out[assignmentID] = domain.ContactStatusSkipped
		default:
			// ActionStatusUndone maps to ContactStatusNone.
			out[assignmentID] = domain.ContactStatusNone
		}
	}
	return out, rows.Err()
}

func loadActiveBucketCountsTx(ctx context.Context, tx *sql.Tx) (map[string]domain.BucketCounts, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT loss_bucket,
		       SUM(CASE WHEN cohort = 'work' THEN 1 ELSE 0 END) AS work_cnt,
		       SUM(CASE WHEN cohort = 'control' THEN 1 ELSE 0 END) AS control_cnt
		FROM work_assignments
		WHERE is_active = 1 AND cohort IN ('work', 'control')
		GROUP BY loss_bucket
	`)
	if err != nil {
		return nil, fmt.Errorf("query active bucket counts: %w", err)
	}
	defer rows.Close()

	out := make(map[string]domain.BucketCounts)
	for rows.Next() {
		var bucket string
		var workCnt, controlCnt int
		if err := rows.Scan(&bucket, &workCnt, &controlCnt); err != nil {
			return nil, fmt.Errorf("scan bucket count: %w", err)
		}
		out[bucket] = domain.BucketCounts{Work: workCnt, Control: controlCnt}
	}
	return out, rows.Err()
}

func cloneIntPtr(p *int) *int {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func consumeReplacementMRR(poolByAcc map[string][]int64, extAcc string, prevMRR int64) bool {
	pool := poolByAcc[extAcc]
	for i, newMRR := range pool {
		if newMRR >= prevMRR {
			poolByAcc[extAcc] = append(pool[:i], pool[i+1:]...)
			return true
		}
	}
	return false
}

func marshalRiskFactorsJSON(factors []domain.RiskFactor) (string, error) {
	if len(factors) == 0 {
		return "", nil
	}
	b, err := json.Marshal(factors)
	if err != nil {
		return "", err
	}
	return string(b), nil
}
