package cohort

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"norisk/internal/domain"
	"norisk/internal/storage"
)

const (
	TabWork    = "work"
	TabControl = "control"
	TabLowRisk = "low_risk"
	TabNoScore = "no_score"

	StatusFilterAll       = "all"
	StatusFilterPending   = "pending"
	StatusFilterContacted = "contacted"
	StatusFilterSkipped   = "skipped"

	SortDefault    = ""
	SortLossDesc   = "loss_desc"
	SortLossAsc    = "loss_asc"
	SortRiskDesc   = "risk_desc"
	SortRiskAsc    = "risk_asc"
	SortClientAsc  = "client_asc"
	SortClientDesc = "client_desc"
	SortStatusAsc  = "status_asc"
	SortStatusDesc = "status_desc"

	DefaultPageSize    = 50
	MaxPageSize        = 200
	MaxNoteRunes       = 1000
	maxActionLogsLimit = 200
)

var (
	ErrAccountNotFound        = errors.New("account not found or erased")
	ErrAccountErased          = errors.New("account has been erased")
	ErrControlCohortForbidden = errors.New("actions are forbidden for control cohort")
	ErrNoActiveAssignment     = errors.New("account has no active work assignment")
	ErrInvalidActionStatus    = errors.New("invalid action status")
	ErrInvalidOperator        = errors.New("operator_id is required and must be <= 64 chars")
	ErrNoteTooLong            = errors.New("action note must be <= 1000 characters")
	ErrInvalidReasonTag       = errors.New("invalid reason tag")
)

// QueueFilter defines parameters for querying the operator priority queue.
type QueueFilter struct {
	Tab          string
	MinLossMinor int64
	Status       string
	Sort         string
	Page         int
	PageSize     int
}

// NormalizeQueueSort validates raw against the queue sort whitelist and returns "" for unknown/empty values.
func NormalizeQueueSort(raw string) string {
	switch strings.TrimSpace(raw) {
	case SortLossDesc:
		return SortLossDesc
	case SortLossAsc:
		return SortLossAsc
	case SortRiskDesc:
		return SortRiskDesc
	case SortRiskAsc:
		return SortRiskAsc
	case SortClientAsc:
		return SortClientAsc
	case SortClientDesc:
		return SortClientDesc
	case SortStatusAsc:
		return SortStatusAsc
	case SortStatusDesc:
		return SortStatusDesc
	default:
		return SortDefault
	}
}

// EffectiveQueueSort resolves the effective SQL sort key for the given tab and requested sort.
func EffectiveQueueSort(tab, sort string) string {
	s := NormalizeQueueSort(sort)
	switch tab {
	case TabNoScore:
		if s == SortClientAsc || s == SortClientDesc {
			return s
		}
		return SortDefault
	case TabLowRisk:
		if s != "" && s != SortStatusAsc && s != SortStatusDesc {
			return s
		}
		return SortRiskDesc
	case TabControl:
		if s != "" && s != SortStatusAsc && s != SortStatusDesc {
			return s
		}
		return SortLossDesc
	case TabWork:
		if s != "" {
			return s
		}
		return SortLossDesc
	default:
		if s != "" {
			return s
		}
		return SortLossDesc
	}
}

// QueueTabCounts summarizes account counts across tabs for the active min_loss filter.
type QueueTabCounts struct {
	Work    int
	Control int
	LowRisk int
	NoScore int
}

// QueueSummary provides compact operator progress and exposure metrics for the queue screen.
type QueueSummary struct {
	WorkTotal             int
	WorkPending           int
	WorkHandled           int
	WorkExpectedLossMinor int64
	FirstPendingAccountID *int64
}

// QueueItem represents one row in the work/control/no_score queue.
type QueueItem struct {
	AccountID           int64
	ExternalID          string
	DisplayName         *string
	Email               *string
	Currency            string
	Cohort              string
	LossBucket          string
	ScoreStatus         string
	RiskScore           *int
	ExpectedLossMinor   *int64
	NearestPaymentMinor *int64
	AssignmentLossMinor int64
	RiskReason          string
	ActionStatus        string // none | contacted | skipped
	ResolvedRenewed     bool   // true when renewed inside active window and current risk_score < 70
	WindowEndAt         *time.Time
	UpdatedAt           time.Time
}

// QueueResult contains paginated queue rows and metadata.
type QueueResult struct {
	Tab        string
	Items      []QueueItem
	TotalCount int
	TabCounts  QueueTabCounts
	Summary    QueueSummary
	Page       int
	PageSize   int
	TotalPages int
}

// AssignmentInfo describes an active frozen work_assignment for a customer.
type AssignmentInfo struct {
	ID                int64
	Cohort            string
	LossBucket        string
	WindowStartAt     time.Time
	WindowEndAt       time.Time
	InitialScore      int
	ExpectedLossMinor int64
	IsActive          bool
}

// ServiceDetail represents a customer's service with its calculated score breakdown.
type ServiceDetail struct {
	ID                int64
	ExternalID        string
	PlanName          string
	PriceMinor        int64
	PaymentTerm       string
	Status            string
	CreatedAt         *time.Time
	ExpiresAt         time.Time
	AutoProlong       *bool
	Scorable          bool
	ServiceScore      int
	ExpectedLossMinor int64
	Factors           []domain.RiskFactor
}

// ActionLogItem represents one recorded operator action.
type ActionLogItem struct {
	ID            int64
	AccountID     int64
	AssignmentID  int64
	OperatorID    string
	Status        string
	ScoreAtAction int
	Note          *string
	ReasonTag     *string
	CreatedAt     time.Time
}

// CustomerDetail holds all information needed for the customer card screen.
type CustomerDetail struct {
	AccountID           int64
	ExternalID          string
	DisplayName         *string
	Email               *string
	Phone               *string
	BalanceMinor        *int64
	Currency            string
	ScoreStatus         string
	RiskScore           *int
	ExpectedLossMinor   *int64
	NearestPaymentMinor *int64
	RiskReason          string
	UpdatedAt           time.Time
	AsOf                time.Time
	Assignment          *AssignmentInfo
	ActionStatus        string // none | contacted | skipped
	CanAct              bool
	TopFactors          []domain.RiskFactor
	Services            []ServiceDetail
	DraftText           string
	ActionLogs          []ActionLogItem
	NextAccountID       *int64
}

// ActionRequest describes an operator action to log on a customer.
type ActionRequest struct {
	AccountID  int64
	OperatorID string
	Status     string // contacted | skipped | undone
	Note       string
	ReasonTag  string
}

// Service provides queue queries, customer detail inspection, action logging, and 152-FZ erasure.
type Service struct {
	db            *sql.DB
	now           func() time.Time
	logger        *slog.Logger
	scoringPreset domain.ScoringPreset
}

// NewService creates a cohort Service backed by db.
func NewService(db *sql.DB) *Service {
	return &Service{
		db:            db,
		now:           func() time.Time { return time.Now().UTC() },
		logger:        slog.Default(),
		scoringPreset: domain.PresetBalanced,
	}
}

// WithScoringPreset configures the scoring weight preset used for customer detail explanations.
func (s *Service) WithScoringPreset(preset domain.ScoringPreset) *Service {
	if preset != "" {
		s.scoringPreset = preset
	}
	return s
}

// WithLogger configures structured logging for non-fatal maintenance events (never logs PII).
func (s *Service) WithLogger(logger *slog.Logger) *Service {
	if logger != nil {
		s.logger = logger
	}
	return s
}

// WithClock overrides system clock for timestamps (for tests).
func (s *Service) WithClock(now func() time.Time) *Service {
	if now != nil {
		s.now = now
	}
	return s
}

// ListQueue queries paginated queue items for tabs work (work+vip_work), control, low_risk, or no_score.
func (s *Service) ListQueue(ctx context.Context, filter QueueFilter) (QueueResult, error) {
	tab := filter.Tab
	if tab != TabWork && tab != TabControl && tab != TabLowRisk && tab != TabNoScore {
		tab = TabWork
	}
	status := filter.Status
	if status != StatusFilterAll && status != StatusFilterPending && status != StatusFilterContacted && status != StatusFilterSkipped {
		status = StatusFilterAll
	}
	minLoss := filter.MinLossMinor
	if minLoss < 0 {
		minLoss = 0
	}
	page := filter.Page
	if page < 1 {
		page = 1
	}
	pageSize := filter.PageSize
	if pageSize <= 0 {
		pageSize = DefaultPageSize
	}
	if pageSize > MaxPageSize {
		pageSize = MaxPageSize
	}

	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return QueueResult{}, fmt.Errorf("begin queue read tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	tabCounts, err := countTabsTx(ctx, tx, minLoss)
	if err != nil {
		return QueueResult{}, err
	}

	summary, err := queryQueueSummaryTx(ctx, tx, minLoss)
	if err != nil {
		return QueueResult{}, err
	}

	var totalCount int
	var items []QueueItem
	effectiveSort := EffectiveQueueSort(tab, filter.Sort)

	switch tab {
	case TabNoScore:
		totalCount = tabCounts.NoScore
		items, err = queryNoScoreQueueTx(ctx, tx, effectiveSort, page, pageSize)
	case TabLowRisk:
		totalCount = tabCounts.LowRisk
		items, err = queryLowRiskQueueTx(ctx, tx, effectiveSort, page, pageSize)
	case TabControl:
		totalCount = tabCounts.Control
		items, err = queryAssignedQueueTx(ctx, tx, TabControl, minLoss, StatusFilterAll, effectiveSort, page, pageSize)
	default:
		totalCount, err = countWorkQueueTx(ctx, tx, minLoss, status)
		if err == nil {
			items, err = queryAssignedQueueTx(ctx, tx, TabWork, minLoss, status, effectiveSort, page, pageSize)
		}
	}
	if err != nil {
		return QueueResult{}, err
	}

	totalPages := 1
	if totalCount > 0 {
		totalPages = (totalCount + pageSize - 1) / pageSize
	}

	return QueueResult{
		Tab:        tab,
		Items:      items,
		TotalCount: totalCount,
		TabCounts:  tabCounts,
		Summary:    summary,
		Page:       page,
		PageSize:   pageSize,
		TotalPages: totalPages,
	}, nil
}

// FindNextPendingAccountID returns the next unprocessed account in work/vip_work matching minLossMinor,
// excluding customers who already renewed inside the active window and dropped below high risk.
func (s *Service) FindNextPendingAccountID(ctx context.Context, excludeAccountID int64, minLossMinor int64) (*int64, error) {
	if minLossMinor < 0 {
		minLossMinor = 0
	}
	var nextID int64
	err := s.db.QueryRowContext(ctx, `
		SELECT a.id
		FROM accounts a
		JOIN work_assignments wa ON wa.account_id = a.id AND wa.is_active = 1
		WHERE a.erased_at IS NULL
		  AND a.score_status = 'scored'
		  AND a.id != ?
		  AND wa.cohort IN ('work', 'vip_work')
		  AND wa.expected_loss_minor >= ?
		  AND COALESCE(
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
		  ) = 'none'
		  AND NOT (
		      a.risk_score < 70 AND EXISTS (
		          SELECT 1 FROM service_events se
		          WHERE se.assignment_id = wa.id AND se.event_type = 'renewed'
		      )
		  )
		ORDER BY a.expected_loss_minor DESC,
		         a.risk_score DESC,
		         a.external_id ASC
		LIMIT 1
	`, excludeAccountID, minLossMinor).Scan(&nextID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("query next pending account: %w", err)
	}
	return &nextID, nil
}

// GetCustomerDetail loads the customer card, scored services, top risk factors, draft, and action history.
func (s *Service) GetCustomerDetail(ctx context.Context, accountID int64, minLossMinor int64) (*CustomerDetail, error) {
	var (
		extID       string
		displayName sql.NullString
		email       sql.NullString
		phone       sql.NullString
		balance     sql.NullInt64
		currency    string
		scoreStatus string
		riskScore   sql.NullInt64
		expLoss     sql.NullInt64
		nearestPay  sql.NullInt64
		riskReason  string
		lastRunID   int64
		updatedStr  string
		erasedAt    sql.NullString
		asOfStr     string
	)
	err := s.db.QueryRowContext(ctx, `
		SELECT a.external_id, a.display_name, a.email, a.phone, a.balance_minor, a.currency,
		       a.score_status, a.risk_score, a.expected_loss_minor, a.nearest_payment_minor, a.risk_reason,
		       a.last_run_id, a.updated_at, a.erased_at, sr.as_of
		FROM accounts a
		JOIN score_runs sr ON sr.id = a.last_run_id
		WHERE a.id = ?
	`, accountID).Scan(
		&extID, &displayName, &email, &phone, &balance, &currency,
		&scoreStatus, &riskScore, &expLoss, &nearestPay, &riskReason,
		&lastRunID, &updatedStr, &erasedAt, &asOfStr,
	)
	if errors.Is(err, sql.ErrNoRows) || erasedAt.Valid {
		return nil, ErrAccountNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("query account detail: %w", err)
	}

	updatedAt, err := domain.ParseUTC(updatedStr)
	if err != nil {
		return nil, err
	}
	asOf, err := domain.ParseUTC(asOfStr)
	if err != nil {
		return nil, err
	}

	detail := &CustomerDetail{
		AccountID:           accountID,
		ExternalID:          extID,
		DisplayName:         nullStringPtr(displayName),
		Email:               nullStringPtr(email),
		Phone:               nullStringPtr(phone),
		BalanceMinor:        nullInt64Ptr(balance),
		Currency:            currency,
		ScoreStatus:         scoreStatus,
		RiskScore:           nullIntPtr(riskScore),
		ExpectedLossMinor:   nullInt64Ptr(expLoss),
		NearestPaymentMinor: nullInt64Ptr(nearestPay),
		RiskReason:          riskReason,
		UpdatedAt:           updatedAt,
		AsOf:                asOf,
		ActionStatus:        domain.ContactStatusNone,
	}

	// Load active work assignment if present.
	var (
		waID           int64
		waCohort       string
		waBucket       string
		waStartStr     string
		waEndStr       string
		waInitialScore int
		waExpLoss      int64
	)
	asgnErr := s.db.QueryRowContext(ctx, `
		SELECT id, cohort, loss_bucket, window_start_at, window_end_at, initial_score, expected_loss_minor
		FROM work_assignments
		WHERE account_id = ? AND is_active = 1
	`, accountID).Scan(&waID, &waCohort, &waBucket, &waStartStr, &waEndStr, &waInitialScore, &waExpLoss)
	if asgnErr != nil && !errors.Is(asgnErr, sql.ErrNoRows) {
		return nil, fmt.Errorf("query active assignment: %w", asgnErr)
	}
	if asgnErr == nil {
		ws, err := domain.ParseUTC(waStartStr)
		if err != nil {
			return nil, err
		}
		we, err := domain.ParseUTC(waEndStr)
		if err != nil {
			return nil, err
		}
		detail.Assignment = &AssignmentInfo{
			ID:                waID,
			Cohort:            waCohort,
			LossBucket:        waBucket,
			WindowStartAt:     ws,
			WindowEndAt:       we,
			InitialScore:      waInitialScore,
			ExpectedLossMinor: waExpLoss,
			IsActive:          true,
		}
		if waCohort == domain.CohortWork || waCohort == domain.CohortVIPWork {
			detail.CanAct = true
		}
	}

	// Load services and compute factor breakdown at as_of.
	svcRows, err := s.db.QueryContext(ctx, `
		SELECT id, external_id, plan_name, price_minor, payment_term, status, created_at, expires_at, auto_prolong
		FROM services
		WHERE account_id = ?
		ORDER BY external_id ASC
	`, accountID)
	if err != nil {
		return nil, fmt.Errorf("query customer services: %w", err)
	}
	defer svcRows.Close()

	parsedServices := make([]domain.ParsedService, 0)
	serviceIDByExt := make(map[string]int64)
	for svcRows.Next() {
		var (
			sid         int64
			sExtID      string
			planName    string
			priceMinor  int64
			paymentTerm string
			status      string
			createdStr  sql.NullString
			expiresStr  string
			autoProlong sql.NullInt64
		)
		if err := svcRows.Scan(&sid, &sExtID, &planName, &priceMinor, &paymentTerm, &status, &createdStr, &expiresStr, &autoProlong); err != nil {
			return nil, fmt.Errorf("scan customer service: %w", err)
		}
		expTime, err := domain.ParseUTC(expiresStr)
		if err != nil {
			return nil, err
		}
		var createdPtr *time.Time
		if createdStr.Valid {
			ct, err := domain.ParseUTC(createdStr.String)
			if err != nil {
				return nil, err
			}
			createdPtr = &ct
		}
		var autoPtr *bool
		if autoProlong.Valid {
			b := autoProlong.Int64 == 1
			autoPtr = &b
		}
		serviceIDByExt[sExtID] = sid
		parsedServices = append(parsedServices, domain.ParsedService{
			AccountExternalID: extID,
			ExternalID:        sExtID,
			PlanName:          planName,
			PriceMinor:        priceMinor,
			PaymentTerm:       paymentTerm,
			Status:            status,
			CreatedAt:         createdPtr,
			ExpiresAt:         expTime,
			AutoProlong:       autoPtr,
		})
	}
	if err := svcRows.Err(); err != nil {
		return nil, err
	}

	parsedAcc := domain.ParsedAccount{
		ExternalID:   extID,
		DisplayName:  detail.DisplayName,
		Email:        detail.Email,
		BalanceMinor: detail.BalanceMinor,
		Currency:     currency,
		Services:     parsedServices,
	}
	scored := domain.ScoreAccountWithPreset(parsedAcc, parsedServices, asOf, s.scoringPreset)
	detail.TopFactors = scored.TopFactors

	serviceDetails := make([]ServiceDetail, 0, len(scored.Services))
	for _, ss := range scored.Services {
		serviceDetails = append(serviceDetails, ServiceDetail{
			ID:                serviceIDByExt[ss.Service.ExternalID],
			ExternalID:        ss.Service.ExternalID,
			PlanName:          ss.Service.PlanName,
			PriceMinor:        ss.Service.PriceMinor,
			PaymentTerm:       ss.Service.PaymentTerm,
			Status:            ss.Service.Status,
			CreatedAt:         ss.Service.CreatedAt,
			ExpiresAt:         ss.Service.ExpiresAt,
			AutoProlong:       ss.Service.AutoProlong,
			Scorable:          ss.Scorable,
			ServiceScore:      ss.Score,
			ExpectedLossMinor: ss.ExpectedLossMinor,
			Factors:           ss.Factors,
		})
	}
	sort.Slice(serviceDetails, func(i, j int) bool {
		if serviceDetails[i].Scorable != serviceDetails[j].Scorable {
			return serviceDetails[i].Scorable
		}
		if serviceDetails[i].ServiceScore != serviceDetails[j].ServiceScore {
			return serviceDetails[i].ServiceScore > serviceDetails[j].ServiceScore
		}
		if serviceDetails[i].ExpectedLossMinor != serviceDetails[j].ExpectedLossMinor {
			return serviceDetails[i].ExpectedLossMinor > serviceDetails[j].ExpectedLossMinor
		}
		return serviceDetails[i].ExternalID < serviceDetails[j].ExternalID
	})
	detail.Services = serviceDetails

	// Draft is generated only when the customer is not in the read-only control cohort.
	if detail.CanAct {
		detail.DraftText = domain.BuildDraft(parsedAcc, scored)
	}

	// Load action history (most recent first).
	logs, err := s.loadActionLogs(ctx, accountID)
	if err != nil {
		return nil, err
	}
	detail.ActionLogs = logs

	if detail.Assignment != nil {
		for _, logItem := range logs {
			if logItem.AssignmentID != detail.Assignment.ID {
				continue
			}
			switch logItem.Status {
			case domain.ActionStatusContacted:
				detail.ActionStatus = domain.ContactStatusContacted
			case domain.ActionStatusSkipped:
				detail.ActionStatus = domain.ContactStatusSkipped
			default:
				detail.ActionStatus = domain.ContactStatusNone
			}
			break
		}
	}

	nextID, err := s.FindNextPendingAccountID(ctx, accountID, minLossMinor)
	if err != nil {
		return nil, err
	}
	detail.NextAccountID = nextID

	return detail, nil
}

// RecordAction logs contacted/skipped/undone for an account in work or vip_work.
// Actions on control cohort accounts are rejected with ErrControlCohortForbidden.
func (s *Service) RecordAction(ctx context.Context, req ActionRequest) (*ActionLogItem, error) {
	operatorID := strings.TrimSpace(req.OperatorID)
	if operatorID == "" || utf8.RuneCountInString(operatorID) > 64 {
		return nil, ErrInvalidOperator
	}
	if req.Status != domain.ActionStatusContacted &&
		req.Status != domain.ActionStatusSkipped &&
		req.Status != domain.ActionStatusUndone {
		return nil, ErrInvalidActionStatus
	}

	noteTrimmed := strings.TrimSpace(req.Note)
	if utf8.RuneCountInString(noteTrimmed) > MaxNoteRunes {
		return nil, ErrNoteTooLong
	}

	reasonTag, ok := domain.ValidateReasonTag(req.ReasonTag)
	if !ok {
		return nil, ErrInvalidReasonTag
	}

	tx, err := storage.BeginImmediate(ctx, s.db)
	if err != nil {
		return nil, fmt.Errorf("begin action tx: %w", err)
	}
	defer func() {
		if tx != nil {
			_ = tx.Rollback()
		}
	}()

	var riskScore sql.NullInt64
	var erasedAt sql.NullString
	err = tx.QueryRowContext(ctx, `
		SELECT risk_score, erased_at FROM accounts WHERE id = ?
	`, req.AccountID).Scan(&riskScore, &erasedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrAccountNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("query account for action: %w", err)
	}
	if erasedAt.Valid {
		return nil, ErrAccountErased
	}

	var assignmentID int64
	var cohort string
	var initialScore int
	err = tx.QueryRowContext(ctx, `
		SELECT id, cohort, initial_score
		FROM work_assignments
		WHERE account_id = ? AND is_active = 1
	`, req.AccountID).Scan(&assignmentID, &cohort, &initialScore)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNoActiveAssignment
	}
	if err != nil {
		return nil, fmt.Errorf("query active assignment for action: %w", err)
	}
	if cohort == domain.CohortControl {
		return nil, ErrControlCohortForbidden
	}

	scoreAtAction := initialScore
	if riskScore.Valid {
		scoreAtAction = int(riskScore.Int64)
	}

	var noteVal sql.NullString
	if noteTrimmed != "" {
		noteVal = sql.NullString{String: noteTrimmed, Valid: true}
	}
	var reasonTagVal sql.NullString
	if reasonTag != "" {
		reasonTagVal = sql.NullString{String: reasonTag, Valid: true}
	}

	nowUTC := s.now().UTC().Truncate(time.Second)
	nowStr := domain.FormatUTC(nowUTC)

	res, err := tx.ExecContext(ctx, `
		INSERT INTO action_logs (account_id, assignment_id, operator_id, status, score_at_action, note, reason_tag, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	`, req.AccountID, assignmentID, operatorID, req.Status, scoreAtAction, noteVal, reasonTagVal, nowStr)
	if err != nil {
		return nil, fmt.Errorf("insert action_log: %w", err)
	}
	logID, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit action tx: %w", err)
	}
	tx = nil

	return &ActionLogItem{
		ID:            logID,
		AccountID:     req.AccountID,
		AssignmentID:  assignmentID,
		OperatorID:    operatorID,
		Status:        req.Status,
		ScoreAtAction: scoreAtAction,
		Note:          nullStringPtr(noteVal),
		ReasonTag:     nullStringPtr(reasonTagVal),
		CreatedAt:     nowUTC,
	}, nil
}

// EraseAccount anonymizes all PII of an account and its services in a single transaction (152-FZ),
// records an irreversible salted SHA-256 tombstone in erased_external_ids to block PII resurrection
// on future CSV imports, removes the account from active queues, and preserves anonymized
// service_events aggregates for A/B reports.
func (s *Service) EraseAccount(ctx context.Context, accountID int64) error {
	erasedExternalID, err := randomErasedExternalID()
	if err != nil {
		return fmt.Errorf("generate erased external_id: %w", err)
	}

	tx, err := storage.BeginImmediate(ctx, s.db)
	if err != nil {
		return fmt.Errorf("begin erase tx: %w", err)
	}
	defer func() {
		if tx != nil {
			_ = tx.Rollback()
		}
	}()

	var origExternalID string
	var erasedAt sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT external_id, erased_at FROM accounts WHERE id = ?`, accountID).Scan(&origExternalID, &erasedAt)
	if errors.Is(err, sql.ErrNoRows) || erasedAt.Valid {
		return ErrAccountNotFound
	}
	if err != nil {
		return fmt.Errorf("query account for erase: %w", err)
	}

	salt, err := storage.GetPIIHashSaltTx(ctx, tx)
	if err != nil {
		return fmt.Errorf("load pii hash salt: %w", err)
	}
	extHash := storage.HashExternalID(salt, origExternalID)
	nowStr := domain.FormatUTC(s.now())

	if _, err := tx.ExecContext(ctx, `
		INSERT OR REPLACE INTO erased_external_ids (external_id_hash, erased_at)
		VALUES (?, ?)
	`, extHash, nowStr); err != nil {
		return fmt.Errorf("insert erased_external_id tombstone: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE accounts
		SET external_id = ?, display_name = NULL, email = NULL, phone = NULL, erased_at = ?, updated_at = ?
		WHERE id = ?
	`, erasedExternalID, nowStr, nowStr, accountID); err != nil {
		return fmt.Errorf("anonymize account: %w", err)
	}

	// Collect service IDs first before running UPDATEs on single-connection SQLite.
	svcRows, err := tx.QueryContext(ctx, `SELECT id FROM services WHERE account_id = ? ORDER BY id ASC`, accountID)
	if err != nil {
		return fmt.Errorf("query services for erase: %w", err)
	}
	var serviceIDs []int64
	for svcRows.Next() {
		var sid int64
		if err := svcRows.Scan(&sid); err != nil {
			_ = svcRows.Close()
			return fmt.Errorf("scan service id for erase: %w", err)
		}
		serviceIDs = append(serviceIDs, sid)
	}
	if err := svcRows.Err(); err != nil {
		_ = svcRows.Close()
		return fmt.Errorf("iterate services for erase: %w", err)
	}
	if err := svcRows.Close(); err != nil {
		return fmt.Errorf("close services rows for erase: %w", err)
	}

	for _, sid := range serviceIDs {
		erasedSvcExtID, genErr := randomErasedExternalID()
		if genErr != nil {
			return fmt.Errorf("generate erased service external_id: %w", genErr)
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE services
			SET external_id = ?, plan_name = ''
			WHERE id = ?
		`, erasedSvcExtID, sid); err != nil {
			return fmt.Errorf("anonymize service %d: %w", sid, err)
		}
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE action_logs
		SET note = NULL
		WHERE account_id = ?
	`, accountID); err != nil {
		return fmt.Errorf("clear action_logs notes: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE work_assignments
		SET is_active = 0
		WHERE account_id = ?
	`, accountID); err != nil {
		return fmt.Errorf("deactivate work_assignments: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit erase tx: %w", err)
	}
	tx = nil

	// Flush and truncate WAL so overwritten PII pages do not linger in the -wal file (152-FZ).
	var busy, logFrames, checkpointed int
	if cpErr := s.db.QueryRowContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE);`).Scan(&busy, &logFrames, &checkpointed); cpErr != nil {
		s.logger.Warn("wal_checkpoint(TRUNCATE) after erase failed", "account_id", accountID, "err", cpErr)
	} else if busy != 0 {
		s.logger.Warn("wal_checkpoint(TRUNCATE) busy after erase", "account_id", accountID, "busy", busy)
	}

	return nil
}

func randomErasedExternalID() (string, error) {
	randBytes := make([]byte, 16)
	if _, err := rand.Read(randBytes); err != nil {
		return "", err
	}
	return "erased:" + hex.EncodeToString(randBytes), nil
}

func countTabsTx(ctx context.Context, tx *sql.Tx, minLossMinor int64) (QueueTabCounts, error) {
	var counts QueueTabCounts
	if err := tx.QueryRowContext(ctx, `
		SELECT
			COALESCE(SUM(CASE WHEN wa.cohort IN ('work', 'vip_work') THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN wa.cohort = 'control' THEN 1 ELSE 0 END), 0)
		FROM accounts a
		JOIN work_assignments wa ON wa.account_id = a.id AND wa.is_active = 1
		WHERE a.erased_at IS NULL
		  AND a.score_status = 'scored'
		  AND wa.expected_loss_minor >= ?
	`, minLossMinor).Scan(&counts.Work, &counts.Control); err != nil {
		return QueueTabCounts{}, fmt.Errorf("count work/control tabs: %w", err)
	}

	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(1)
		FROM accounts a
		WHERE a.erased_at IS NULL
		  AND a.score_status = 'scored'
		  AND NOT EXISTS (
		      SELECT 1 FROM work_assignments wa
		      WHERE wa.account_id = a.id AND wa.is_active = 1
		  )
	`).Scan(&counts.LowRisk); err != nil {
		return QueueTabCounts{}, fmt.Errorf("count low_risk tab: %w", err)
	}

	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(1)
		FROM accounts
		WHERE erased_at IS NULL AND score_status = 'no_score'
	`).Scan(&counts.NoScore); err != nil {
		return QueueTabCounts{}, fmt.Errorf("count no_score tab: %w", err)
	}
	return counts, nil
}

func queryQueueSummaryTx(ctx context.Context, tx *sql.Tx, minLossMinor int64) (QueueSummary, error) {
	var s QueueSummary
	if err := tx.QueryRowContext(ctx, `
		WITH work_base AS MATERIALIZED (
			SELECT a.id,
			       COALESCE(a.expected_loss_minor, wa.expected_loss_minor, 0) AS loss_minor,
			       COALESCE(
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
			       ) AS action_status,
			       CASE WHEN a.risk_score < 70 AND EXISTS (
			           SELECT 1 FROM service_events se
			           WHERE se.assignment_id = wa.id AND se.event_type = 'renewed'
			       ) THEN 1 ELSE 0 END AS resolved_renewed
			FROM accounts a
			JOIN work_assignments wa ON wa.account_id = a.id AND wa.is_active = 1
			WHERE a.erased_at IS NULL
			  AND a.score_status = 'scored'
			  AND wa.cohort IN ('work', 'vip_work')
			  AND wa.expected_loss_minor >= ?
		)
		SELECT
			COUNT(1),
			COALESCE(SUM(CASE WHEN action_status = 'none' AND resolved_renewed = 0 THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN action_status IN ('contacted', 'skipped') OR resolved_renewed = 1 THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(loss_minor), 0)
		FROM work_base
	`, minLossMinor).Scan(&s.WorkTotal, &s.WorkPending, &s.WorkHandled, &s.WorkExpectedLossMinor); err != nil {
		return QueueSummary{}, fmt.Errorf("query queue summary: %w", err)
	}

	var firstID int64
	err := tx.QueryRowContext(ctx, `
		SELECT a.id
		FROM accounts a
		JOIN work_assignments wa ON wa.account_id = a.id AND wa.is_active = 1
		WHERE a.erased_at IS NULL
		  AND a.score_status = 'scored'
		  AND wa.cohort IN ('work', 'vip_work')
		  AND wa.expected_loss_minor >= ?
		  AND COALESCE(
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
		  ) = 'none'
		  AND NOT (
		      a.risk_score < 70 AND EXISTS (
		          SELECT 1 FROM service_events se
		          WHERE se.assignment_id = wa.id AND se.event_type = 'renewed'
		      )
		  )
		ORDER BY a.expected_loss_minor DESC,
		         a.risk_score DESC,
		         a.external_id ASC
		LIMIT 1
	`, minLossMinor).Scan(&firstID)
	if err == nil {
		s.FirstPendingAccountID = &firstID
	} else if !errors.Is(err, sql.ErrNoRows) {
		return QueueSummary{}, fmt.Errorf("query first pending account: %w", err)
	}

	return s, nil
}

func queryLowRiskQueueTx(ctx context.Context, tx *sql.Tx, effectiveSort string, page, pageSize int) ([]QueueItem, error) {
	var orderBy string
	switch effectiveSort {
	case SortRiskAsc:
		orderBy = `COALESCE(a.risk_score, 999999) ASC, COALESCE(a.expected_loss_minor, 0) DESC, a.external_id ASC`
	case SortLossDesc:
		orderBy = `COALESCE(a.expected_loss_minor, 0) DESC, COALESCE(a.risk_score, -1) DESC, a.external_id ASC`
	case SortLossAsc:
		orderBy = `COALESCE(a.expected_loss_minor, 0) ASC, COALESCE(a.risk_score, -1) DESC, a.external_id ASC`
	case SortClientAsc:
		orderBy = `COALESCE(NULLIF(TRIM(a.display_name), ''), a.external_id) COLLATE ` + storage.CollationRuNocase + ` ASC, a.external_id ASC`
	case SortClientDesc:
		orderBy = `COALESCE(NULLIF(TRIM(a.display_name), ''), a.external_id) COLLATE ` + storage.CollationRuNocase + ` DESC, a.external_id DESC`
	default:
		orderBy = `COALESCE(a.risk_score, -1) DESC, COALESCE(a.expected_loss_minor, 0) DESC, a.external_id ASC`
	}

	rows, err := tx.QueryContext(ctx, `
		SELECT a.id, a.external_id, a.display_name, a.email, a.currency,
		       a.score_status, a.risk_score, a.expected_loss_minor, a.risk_reason, a.updated_at
		FROM accounts a
		WHERE a.erased_at IS NULL
		  AND a.score_status = 'scored'
		  AND NOT EXISTS (
		      SELECT 1 FROM work_assignments wa
		      WHERE wa.account_id = a.id AND wa.is_active = 1
		  )
		ORDER BY `+orderBy+`
		LIMIT ? OFFSET ?
	`, pageSize, (page-1)*pageSize)
	if err != nil {
		return nil, fmt.Errorf("query low_risk queue: %w", err)
	}
	defer rows.Close()

	items := make([]QueueItem, 0)
	for rows.Next() {
		var (
			item        QueueItem
			displayName sql.NullString
			email       sql.NullString
			riskScore   sql.NullInt64
			expLoss     sql.NullInt64
			updatedStr  string
		)
		if err := rows.Scan(
			&item.AccountID, &item.ExternalID, &displayName, &email, &item.Currency,
			&item.ScoreStatus, &riskScore, &expLoss, &item.RiskReason, &updatedStr,
		); err != nil {
			return nil, fmt.Errorf("scan low_risk row: %w", err)
		}
		item.DisplayName = nullStringPtr(displayName)
		item.Email = nullStringPtr(email)
		item.RiskScore = nullIntPtr(riskScore)
		item.ExpectedLossMinor = nullInt64Ptr(expLoss)
		item.Cohort = "low_risk"
		item.ActionStatus = domain.ContactStatusNone
		ut, err := domain.ParseUTC(updatedStr)
		if err != nil {
			return nil, err
		}
		item.UpdatedAt = ut
		items = append(items, item)
	}
	return items, rows.Err()
}

func countWorkQueueTx(ctx context.Context, tx *sql.Tx, minLossMinor int64, statusFilter string) (int, error) {
	base := `
		SELECT COUNT(1)
		FROM accounts a
		JOIN work_assignments wa ON wa.account_id = a.id AND wa.is_active = 1
		WHERE a.erased_at IS NULL
		  AND a.score_status = 'scored'
		  AND wa.cohort IN ('work', 'vip_work')
		  AND wa.expected_loss_minor >= ?
	`
	args := []any{minLossMinor}
	if statusFilter != StatusFilterAll {
		targetStatus := domain.ContactStatusNone
		if statusFilter == StatusFilterContacted {
			targetStatus = domain.ContactStatusContacted
		} else if statusFilter == StatusFilterSkipped {
			targetStatus = domain.ContactStatusSkipped
		}
		base += `
		  AND COALESCE(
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
		  ) = ?
		`
		args = append(args, targetStatus)
		if statusFilter == StatusFilterPending {
			base += `
			  AND NOT (
			      a.risk_score < 70 AND EXISTS (
			          SELECT 1 FROM service_events se
			          WHERE se.assignment_id = wa.id AND se.event_type = 'renewed'
			      )
			  )
			`
		}
	}

	var count int
	if err := tx.QueryRowContext(ctx, base, args...).Scan(&count); err != nil {
		return 0, fmt.Errorf("count work queue: %w", err)
	}
	return count, nil
}

func queryAssignedQueueTx(ctx context.Context, tx *sql.Tx, tab string, minLossMinor int64, statusFilter, effectiveSort string, page, pageSize int) ([]QueueItem, error) {
	cohortClause := "wa.cohort IN ('work', 'vip_work')"
	actionStatusExpr := `COALESCE(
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
		       )`
	if tab == TabControl {
		cohortClause = "wa.cohort = 'control'"
		actionStatusExpr = "'none'"
	}

	// Materialize the base set so action_status is evaluated once per row (no double correlated subquery).
	query := `
		WITH base AS MATERIALIZED (
			SELECT a.id, a.external_id, a.display_name, a.email, a.currency,
			       wa.cohort, wa.loss_bucket, a.score_status, a.risk_score,
			       a.expected_loss_minor, a.nearest_payment_minor, wa.expected_loss_minor AS assignment_loss_minor,
			       a.risk_reason,
			       ` + actionStatusExpr + ` AS action_status,
			       CASE WHEN a.risk_score < 70 AND EXISTS (
			           SELECT 1 FROM service_events se
			           WHERE se.assignment_id = wa.id AND se.event_type = 'renewed'
			       ) THEN 1 ELSE 0 END AS resolved_renewed,
			       wa.window_end_at, a.updated_at
			FROM accounts a
			JOIN work_assignments wa ON wa.account_id = a.id AND wa.is_active = 1
			WHERE a.erased_at IS NULL
			  AND a.score_status = 'scored'
			  AND ` + cohortClause + `
			  AND wa.expected_loss_minor >= ?
		)
		SELECT id, external_id, display_name, email, currency,
		       cohort, loss_bucket, score_status, risk_score,
		       expected_loss_minor, nearest_payment_minor, assignment_loss_minor, risk_reason,
		       action_status, resolved_renewed, window_end_at, updated_at
		FROM base
	`
	args := []any{minLossMinor}

	if tab == TabWork && statusFilter != StatusFilterAll {
		targetStatus := domain.ContactStatusNone
		if statusFilter == StatusFilterContacted {
			targetStatus = domain.ContactStatusContacted
		} else if statusFilter == StatusFilterSkipped {
			targetStatus = domain.ContactStatusSkipped
		}
		if statusFilter == StatusFilterPending {
			query += ` WHERE action_status = ? AND resolved_renewed = 0 `
		} else {
			query += ` WHERE action_status = ? `
		}
		args = append(args, targetStatus)
	}

	var orderBy string
	switch effectiveSort {
	case SortLossAsc:
		orderBy = `expected_loss_minor ASC, risk_score ASC, external_id ASC`
	case SortRiskDesc:
		orderBy = `risk_score DESC, expected_loss_minor DESC, external_id ASC`
	case SortRiskAsc:
		orderBy = `risk_score ASC, expected_loss_minor DESC, external_id ASC`
	case SortClientAsc:
		orderBy = `COALESCE(NULLIF(TRIM(display_name), ''), external_id) COLLATE ` + storage.CollationRuNocase + ` ASC, external_id ASC`
	case SortClientDesc:
		orderBy = `COALESCE(NULLIF(TRIM(display_name), ''), external_id) COLLATE ` + storage.CollationRuNocase + ` DESC, external_id DESC`
	case SortStatusAsc:
		if tab == TabWork {
			orderBy = `CASE action_status WHEN 'none' THEN 0 WHEN 'contacted' THEN 1 ELSE 2 END ASC, expected_loss_minor DESC, risk_score DESC, external_id ASC`
		} else {
			orderBy = `expected_loss_minor DESC, risk_score DESC, external_id ASC`
		}
	case SortStatusDesc:
		if tab == TabWork {
			orderBy = `CASE action_status WHEN 'none' THEN 0 WHEN 'contacted' THEN 1 ELSE 2 END DESC, expected_loss_minor DESC, risk_score DESC, external_id ASC`
		} else {
			orderBy = `expected_loss_minor DESC, risk_score DESC, external_id ASC`
		}
	default:
		orderBy = `expected_loss_minor DESC, risk_score DESC, external_id ASC`
	}

	query += `
		ORDER BY ` + orderBy + `
		LIMIT ? OFFSET ?
	`
	args = append(args, pageSize, (page-1)*pageSize)

	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("query assigned queue: %w", err)
	}
	defer rows.Close()

	items := make([]QueueItem, 0)
	for rows.Next() {
		var (
			item            QueueItem
			displayName     sql.NullString
			email           sql.NullString
			riskScore       sql.NullInt64
			expLoss         sql.NullInt64
			nearestPay      sql.NullInt64
			resolvedRenewed int
			winEndStr       string
			updatedStr      string
		)
		if err := rows.Scan(
			&item.AccountID, &item.ExternalID, &displayName, &email, &item.Currency,
			&item.Cohort, &item.LossBucket, &item.ScoreStatus, &riskScore,
			&expLoss, &nearestPay, &item.AssignmentLossMinor, &item.RiskReason,
			&item.ActionStatus, &resolvedRenewed, &winEndStr, &updatedStr,
		); err != nil {
			return nil, fmt.Errorf("scan queue row: %w", err)
		}
		item.DisplayName = nullStringPtr(displayName)
		item.Email = nullStringPtr(email)
		item.RiskScore = nullIntPtr(riskScore)
		item.ExpectedLossMinor = nullInt64Ptr(expLoss)
		item.NearestPaymentMinor = nullInt64Ptr(nearestPay)
		item.ResolvedRenewed = resolvedRenewed == 1 && tab == TabWork
		if tab == TabControl {
			item.ActionStatus = domain.ContactStatusNone
		}
		we, err := domain.ParseUTC(winEndStr)
		if err != nil {
			return nil, err
		}
		item.WindowEndAt = &we
		ut, err := domain.ParseUTC(updatedStr)
		if err != nil {
			return nil, err
		}
		item.UpdatedAt = ut
		items = append(items, item)
	}
	return items, rows.Err()
}

func queryNoScoreQueueTx(ctx context.Context, tx *sql.Tx, effectiveSort string, page, pageSize int) ([]QueueItem, error) {
	var orderBy string
	switch effectiveSort {
	case SortClientAsc:
		orderBy = `COALESCE(NULLIF(TRIM(display_name), ''), external_id) COLLATE ` + storage.CollationRuNocase + ` ASC, external_id ASC`
	case SortClientDesc:
		orderBy = `COALESCE(NULLIF(TRIM(display_name), ''), external_id) COLLATE ` + storage.CollationRuNocase + ` DESC, external_id DESC`
	default:
		orderBy = `external_id ASC`
	}

	rows, err := tx.QueryContext(ctx, `
		SELECT id, external_id, display_name, email, currency, score_status, risk_reason, updated_at
		FROM accounts
		WHERE erased_at IS NULL AND score_status = 'no_score'
		ORDER BY `+orderBy+`
		LIMIT ? OFFSET ?
	`, pageSize, (page-1)*pageSize)
	if err != nil {
		return nil, fmt.Errorf("query no_score queue: %w", err)
	}
	defer rows.Close()

	items := make([]QueueItem, 0)
	for rows.Next() {
		var (
			item        QueueItem
			displayName sql.NullString
			email       sql.NullString
			updatedStr  string
		)
		if err := rows.Scan(
			&item.AccountID, &item.ExternalID, &displayName, &email, &item.Currency,
			&item.ScoreStatus, &item.RiskReason, &updatedStr,
		); err != nil {
			return nil, fmt.Errorf("scan no_score row: %w", err)
		}
		item.DisplayName = nullStringPtr(displayName)
		item.Email = nullStringPtr(email)
		item.ActionStatus = domain.ContactStatusNone
		ut, err := domain.ParseUTC(updatedStr)
		if err != nil {
			return nil, err
		}
		item.UpdatedAt = ut
		items = append(items, item)
	}
	return items, rows.Err()
}

func (s *Service) loadActionLogs(ctx context.Context, accountID int64) ([]ActionLogItem, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, account_id, assignment_id, operator_id, status, score_at_action, note, reason_tag, created_at
		FROM action_logs
		WHERE account_id = ?
		ORDER BY created_at DESC, id DESC
		LIMIT ?
	`, accountID, maxActionLogsLimit)
	if err != nil {
		return nil, fmt.Errorf("query action_logs: %w", err)
	}
	defer rows.Close()

	out := make([]ActionLogItem, 0)
	for rows.Next() {
		var (
			item       ActionLogItem
			note       sql.NullString
			reasonTag  sql.NullString
			createdStr string
		)
		if err := rows.Scan(
			&item.ID, &item.AccountID, &item.AssignmentID, &item.OperatorID,
			&item.Status, &item.ScoreAtAction, &note, &reasonTag, &createdStr,
		); err != nil {
			return nil, fmt.Errorf("scan action_log: %w", err)
		}
		item.Note = nullStringPtr(note)
		item.ReasonTag = nullStringPtr(reasonTag)
		ct, err := domain.ParseUTC(createdStr)
		if err != nil {
			return nil, err
		}
		item.CreatedAt = ct
		out = append(out, item)
	}
	return out, rows.Err()
}

func nullStringPtr(ns sql.NullString) *string {
	if !ns.Valid {
		return nil
	}
	v := ns.String
	return &v
}

func nullInt64Ptr(ni sql.NullInt64) *int64 {
	if !ni.Valid {
		return nil
	}
	v := ni.Int64
	return &v
}

func nullIntPtr(ni sql.NullInt64) *int {
	if !ni.Valid {
		return nil
	}
	v := int(ni.Int64)
	return &v
}
