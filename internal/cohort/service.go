package cohort

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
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

	SignalAll        = "all"
	SignalSuspended  = "suspended"
	SignalExpiring3D = "expiring_3d"
	SignalVIP        = "vip"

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
	MaxExportRows      = 10_000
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
	Signal       string
	Plan         string
	Search       string
	Sort         string
	Page         int
	PageSize     int
}

// NormalizeQueueSignal validates raw against the queue signal whitelist and returns SignalAll for unknown/empty values.
func NormalizeQueueSignal(raw string) string {
	switch strings.TrimSpace(raw) {
	case SignalSuspended:
		return SignalSuspended
	case SignalExpiring3D:
		return SignalExpiring3D
	case SignalVIP:
		return SignalVIP
	default:
		return SignalAll
	}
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

// SidebarSummary holds lightweight counts for the persistent navigation sidebar.
type SidebarSummary struct {
	HasRuns       bool
	LatestAsOf    time.Time
	AccountsTotal int
	WorkTotal     int
	WorkPending   int
	WorkHandled   int
	ControlCount  int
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
	NearestExpiresAt    *time.Time
	HasSuspended        bool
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
	tab := normalizeQueueTab(filter.Tab)
	status := normalizeQueueStatus(filter.Status)
	signal := NormalizeQueueSignal(filter.Signal)
	plan := strings.TrimSpace(filter.Plan)
	search := strings.TrimSpace(filter.Search)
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

	expiringCutoffStr, err := loadExpiring3DCutoffTx(ctx, tx, signal)
	if err != nil {
		return QueueResult{}, err
	}

	tabCounts, err := countTabsTx(ctx, tx, minLoss, search, signal, expiringCutoffStr, plan)
	if err != nil {
		return QueueResult{}, err
	}

	summary, err := queryQueueSummaryTx(ctx, tx, minLoss, plan)
	if err != nil {
		return QueueResult{}, err
	}

	var totalCount int
	switch tab {
	case TabNoScore:
		totalCount = tabCounts.NoScore
	case TabLowRisk:
		totalCount = tabCounts.LowRisk
	case TabControl:
		totalCount = tabCounts.Control
	default:
		totalCount, err = countWorkQueueTx(ctx, tx, minLoss, status, search, signal, expiringCutoffStr, plan)
		if err != nil {
			return QueueResult{}, err
		}
	}

	totalPages := 1
	if totalCount > 0 {
		totalPages = (totalCount + pageSize - 1) / pageSize
	}
	if page > totalPages {
		page = totalPages
	}

	var items []QueueItem
	effectiveSort := EffectiveQueueSort(tab, filter.Sort)

	switch tab {
	case TabNoScore:
		items, err = queryNoScoreQueueTx(ctx, tx, search, signal, expiringCutoffStr, plan, effectiveSort, page, pageSize)
	case TabLowRisk:
		items, err = queryLowRiskQueueTx(ctx, tx, search, signal, expiringCutoffStr, plan, effectiveSort, page, pageSize)
	case TabControl:
		items, err = queryAssignedQueueTx(ctx, tx, TabControl, minLoss, StatusFilterAll, search, signal, expiringCutoffStr, plan, effectiveSort, page, pageSize)
	default:
		items, err = queryAssignedQueueTx(ctx, tx, TabWork, minLoss, status, search, signal, expiringCutoffStr, plan, effectiveSort, page, pageSize)
	}
	if err != nil {
		return QueueResult{}, err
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

// ListQueueAllForExport returns up to MaxExportRows (10,000) filtered queue items without pagination.
func (s *Service) ListQueueAllForExport(ctx context.Context, filter QueueFilter) ([]QueueItem, error) {
	tab := normalizeQueueTab(filter.Tab)
	status := normalizeQueueStatus(filter.Status)
	signal := NormalizeQueueSignal(filter.Signal)
	plan := strings.TrimSpace(filter.Plan)
	search := strings.TrimSpace(filter.Search)
	minLoss := filter.MinLossMinor
	if minLoss < 0 {
		minLoss = 0
	}

	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("begin export read tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	expiringCutoffStr, err := loadExpiring3DCutoffTx(ctx, tx, signal)
	if err != nil {
		return nil, err
	}

	effectiveSort := EffectiveQueueSort(tab, filter.Sort)
	switch tab {
	case TabNoScore:
		return queryNoScoreQueueTx(ctx, tx, search, signal, expiringCutoffStr, plan, effectiveSort, 1, MaxExportRows)
	case TabLowRisk:
		return queryLowRiskQueueTx(ctx, tx, search, signal, expiringCutoffStr, plan, effectiveSort, 1, MaxExportRows)
	case TabControl:
		return queryAssignedQueueTx(ctx, tx, TabControl, minLoss, StatusFilterAll, search, signal, expiringCutoffStr, plan, effectiveSort, 1, MaxExportRows)
	default:
		return queryAssignedQueueTx(ctx, tx, TabWork, minLoss, status, search, signal, expiringCutoffStr, plan, effectiveSort, 1, MaxExportRows)
	}
}

// SidebarSummaryQuery is the SQL query used by LoadSidebarSummary.
const SidebarSummaryQuery = `
	WITH latest_run AS (
		SELECT as_of, accounts_total
		FROM score_runs
		WHERE status = 'completed'
		ORDER BY id DESC
		LIMIT 1
	),
	wa_stats AS (
		SELECT
			COALESCE(SUM(CASE WHEN wa.cohort IN ('work', 'vip_work') THEN 1 ELSE 0 END), 0) AS work_total,
			COALESCE(SUM(CASE WHEN wa.cohort = 'control' THEN 1 ELSE 0 END), 0) AS control_count,
			COALESCE(SUM(CASE WHEN wa.cohort IN ('work', 'vip_work') AND (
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
				) != 'none'
				OR (a.risk_score < 70 AND EXISTS (
					SELECT 1 FROM service_events se
					WHERE se.assignment_id = wa.id AND se.event_type = 'renewed'
				))
			) THEN 1 ELSE 0 END), 0) AS work_handled
		FROM accounts a
		JOIN work_assignments wa ON wa.account_id = a.id AND wa.is_active = 1
		WHERE a.erased_at IS NULL
		  AND a.score_status = 'scored'
		  AND wa.expected_loss_minor >= ?
	)
	SELECT lr.as_of, lr.accounts_total, ws.work_total, ws.work_handled, ws.control_count
	FROM latest_run lr
	CROSS JOIN wa_stats ws
`

// BuildSidebarSummaryQuery returns the SQL query and bound arguments used by LoadSidebarSummary.
func BuildSidebarSummaryQuery(minLossMinor int64) (string, []any) {
	if minLossMinor < 0 {
		minLossMinor = 0
	}
	return SidebarSummaryQuery, []any{minLossMinor}
}

// LoadSidebarSummary fetches sidebar progress counts in one lightweight SQL query.
func (s *Service) LoadSidebarSummary(ctx context.Context, minLossMinor int64) (SidebarSummary, error) {
	var (
		sum      SidebarSummary
		asOfStr  string
	)
	query, args := BuildSidebarSummaryQuery(minLossMinor)
	err := s.db.QueryRowContext(ctx, query, args...).Scan(&asOfStr, &sum.AccountsTotal, &sum.WorkTotal, &sum.WorkHandled, &sum.ControlCount)
	if errors.Is(err, sql.ErrNoRows) {
		return SidebarSummary{}, nil
	}
	if err != nil {
		return SidebarSummary{}, fmt.Errorf("query sidebar summary: %w", err)
	}
	sum.HasRuns = true
	sum.WorkPending = sum.WorkTotal - sum.WorkHandled
	if t, pErr := domain.ParseUTC(asOfStr); pErr == nil {
		sum.LatestAsOf = t
	}
	return sum, nil
}

// FindNextPendingAccountID returns the next unprocessed account in work/vip_work matching minLossMinor,
// excluding customers who already renewed inside the active window and dropped below high risk.
func (s *Service) FindNextPendingAccountID(ctx context.Context, excludeAccountID int64, minLossMinor int64) (*int64, error) {
	return s.FindNextPendingAccountIDWithSort(ctx, excludeAccountID, minLossMinor, SortDefault)
}

// FindNextPendingAccountIDWithSort returns the next unprocessed account in work/vip_work respecting sortKey.
func (s *Service) FindNextPendingAccountIDWithSort(ctx context.Context, excludeAccountID int64, minLossMinor int64, sortKey string) (*int64, error) {
	return s.FindNextPendingAccountIDWithPlan(ctx, excludeAccountID, minLossMinor, sortKey, "")
}

// FindNextPendingAccountIDWithPlan returns the next unprocessed account in work/vip_work respecting sortKey and plan filter.
func (s *Service) FindNextPendingAccountIDWithPlan(ctx context.Context, excludeAccountID int64, minLossMinor int64, sortKey string, plan string) (*int64, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("begin next pending read tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	return findNextPendingAccountIDTx(ctx, tx, excludeAccountID, minLossMinor, sortKey, plan)
}

func findNextPendingAccountIDTx(ctx context.Context, tx *sql.Tx, excludeAccountID int64, minLossMinor int64, sortKey string, plan string) (*int64, error) {
	if minLossMinor < 0 {
		minLossMinor = 0
	}
	orderBy := `a.expected_loss_minor DESC, a.risk_score DESC, a.external_id ASC`
	switch NormalizeQueueSort(sortKey) {
	case SortLossAsc:
		orderBy = `a.expected_loss_minor ASC, a.risk_score ASC, a.external_id ASC`
	case SortRiskDesc:
		orderBy = `a.risk_score DESC, a.expected_loss_minor DESC, a.external_id ASC`
	case SortRiskAsc:
		orderBy = `a.risk_score ASC, a.expected_loss_minor DESC, a.external_id ASC`
	case SortClientAsc:
		orderBy = `COALESCE(NULLIF(TRIM(a.display_name), ''), a.external_id) COLLATE ` + storage.CollationRuNocase + ` ASC, a.external_id ASC`
	case SortClientDesc:
		orderBy = `COALESCE(NULLIF(TRIM(a.display_name), ''), a.external_id) COLLATE ` + storage.CollationRuNocase + ` DESC, a.external_id DESC`
	}

	var q strings.Builder
	args := []any{excludeAccountID, minLossMinor}
	q.WriteString(`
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
	`)
	appendPlanFilter(&q, &args, plan)
	q.WriteString(`
		ORDER BY ` + orderBy + `
		LIMIT 1
	`)

	var nextID int64
	err := tx.QueryRowContext(ctx, q.String(), args...).Scan(&nextID)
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
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("begin customer detail read tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var (
		extID          string
		displayName    sql.NullString
		email          sql.NullString
		phone          sql.NullString
		balance        sql.NullInt64
		currency       string
		scoreStatus    string
		riskScore      sql.NullInt64
		expLoss        sql.NullInt64
		nearestPay     sql.NullInt64
		riskReason     string
		topFactorsJSON string
		lastRunID      int64
		updatedStr     string
		erasedAt       sql.NullString
		asOfStr        string
	)
	err = tx.QueryRowContext(ctx, `
		SELECT a.external_id, a.display_name, a.email, a.phone, a.balance_minor, a.currency,
		       a.score_status, a.risk_score, a.expected_loss_minor, a.nearest_payment_minor,
		       a.risk_reason, a.top_factors_json, a.last_run_id, a.updated_at, a.erased_at, sr.as_of
		FROM accounts a
		JOIN score_runs sr ON sr.id = a.last_run_id
		WHERE a.id = ?
	`, accountID).Scan(
		&extID, &displayName, &email, &phone, &balance, &currency,
		&scoreStatus, &riskScore, &expLoss, &nearestPay,
		&riskReason, &topFactorsJSON, &lastRunID, &updatedStr, &erasedAt, &asOfStr,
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
	asgnErr := tx.QueryRowContext(ctx, `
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

	// Load services and persisted score breakdown; close svcRows explicitly before subsequent tx queries.
	svcRows, err := tx.QueryContext(ctx, `
		SELECT id, external_id, plan_name, price_minor, payment_term, status,
		       created_at, expires_at, auto_prolong,
		       service_score, expected_loss_minor, factors_json
		FROM services
		WHERE account_id = ?
		ORDER BY external_id ASC
	`, accountID)
	if err != nil {
		return nil, fmt.Errorf("query customer services: %w", err)
	}

	type rawServiceRow struct {
		sid         int64
		parsed      domain.ParsedService
		score       sql.NullInt64
		expLoss     sql.NullInt64
		factorsJSON string
	}
	rawServices := make([]rawServiceRow, 0)
	parsedServices := make([]domain.ParsedService, 0)
	serviceIDByExt := make(map[string]int64)
	missingPersistedScorable := false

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
			svcScore    sql.NullInt64
			svcExpLoss  sql.NullInt64
			factorsJSON string
		)
		if err := svcRows.Scan(
			&sid, &sExtID, &planName, &priceMinor, &paymentTerm, &status,
			&createdStr, &expiresStr, &autoProlong,
			&svcScore, &svcExpLoss, &factorsJSON,
		); err != nil {
			_ = svcRows.Close()
			return nil, fmt.Errorf("scan customer service: %w", err)
		}
		expTime, err := domain.ParseUTC(expiresStr)
		if err != nil {
			_ = svcRows.Close()
			return nil, err
		}
		var createdPtr *time.Time
		if createdStr.Valid {
			ct, err := domain.ParseUTC(createdStr.String)
			if err != nil {
				_ = svcRows.Close()
				return nil, err
			}
			createdPtr = &ct
		}
		var autoPtr *bool
		if autoProlong.Valid {
			b := autoProlong.Int64 == 1
			autoPtr = &b
		}
		ps := domain.ParsedService{
			AccountExternalID: extID,
			ExternalID:        sExtID,
			PlanName:          planName,
			PriceMinor:        priceMinor,
			PaymentTerm:       paymentTerm,
			Status:            status,
			CreatedAt:         createdPtr,
			ExpiresAt:         expTime,
			AutoProlong:       autoPtr,
		}
		if domain.IsScorableServiceStatus(status) && !svcScore.Valid {
			missingPersistedScorable = true
		}
		serviceIDByExt[sExtID] = sid
		parsedServices = append(parsedServices, ps)
		rawServices = append(rawServices, rawServiceRow{
			sid:         sid,
			parsed:      ps,
			score:       svcScore,
			expLoss:     svcExpLoss,
			factorsJSON: factorsJSON,
		})
	}
	if err := svcRows.Err(); err != nil {
		_ = svcRows.Close()
		return nil, err
	}
	if err := svcRows.Close(); err != nil {
		return nil, err
	}

	parsedAcc := domain.ParsedAccount{
		ExternalID:   extID,
		DisplayName:  detail.DisplayName,
		Email:        detail.Email,
		Phone:        detail.Phone,
		BalanceMinor: detail.BalanceMinor,
		Currency:     currency,
		Services:     parsedServices,
	}

	var scored domain.AccountScore
	if missingPersistedScorable {
		scored = domain.ScoreAccountWithPreset(parsedAcc, parsedServices, asOf, s.scoringPreset)
	} else {
		topFactors, parseErr := unmarshalRiskFactorsJSON(topFactorsJSON)
		if parseErr != nil {
			s.logger.Warn("invalid persisted top_factors_json, falling back to recompute", "account_id", accountID, "err", parseErr)
			scored = domain.ScoreAccountWithPreset(parsedAcc, parsedServices, asOf, s.scoringPreset)
		} else {
			hydratedServices := make([]domain.ServiceScore, 0, len(rawServices))
			fallbackRecompute := false
			for _, rs := range rawServices {
				scorable := domain.IsScorableServiceStatus(rs.parsed.Status)
				var factors []domain.RiskFactor
				if rs.factorsJSON != "" {
					var fErr error
					factors, fErr = unmarshalRiskFactorsJSON(rs.factorsJSON)
					if fErr != nil {
						s.logger.Warn("invalid persisted factors_json, falling back to recompute", "service_id", rs.sid, "err", fErr)
						fallbackRecompute = true
						break
					}
				}
				var expLossVal int64
				if rs.expLoss.Valid {
					expLossVal = rs.expLoss.Int64
				}
				var scoreVal int
				if rs.score.Valid {
					scoreVal = int(rs.score.Int64)
				}
				hydratedServices = append(hydratedServices, domain.ServiceScore{
					Service:           rs.parsed,
					Scorable:          scorable,
					Score:             scoreVal,
					MonthlyPriceMinor: domain.MonthlyPriceMinor(rs.parsed.PriceMinor, rs.parsed.PaymentTerm),
					ExpectedLossMinor: expLossVal,
					Factors:           factors,
				})
			}
			if fallbackRecompute {
				scored = domain.ScoreAccountWithPreset(parsedAcc, parsedServices, asOf, s.scoringPreset)
			} else {
				scored = domain.AccountScore{
					AccountExternalID:   extID,
					ScoreStatus:         scoreStatus,
					RiskScore:           detail.RiskScore,
					ExpectedLossMinor:   detail.ExpectedLossMinor,
					NearestPaymentMinor: detail.NearestPaymentMinor,
					RiskReason:          riskReason,
					TopFactors:          topFactors,
					Services:            hydratedServices,
				}
			}
		}
	}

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

	// Load action history (most recent first) inside the same ReadOnly transaction.
	logs, err := loadActionLogsTx(ctx, tx, accountID)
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

	nextID, err := findNextPendingAccountIDTx(ctx, tx, accountID, minLossMinor, SortDefault, "")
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
	_, err := s.EraseAccountWithExternalID(ctx, accountID)
	return err
}

// EraseAccountWithExternalID anonymizes an account under 152-FZ and returns its original external_id
// so callers can also purge any in-memory pending snapshots containing that customer.
func (s *Service) EraseAccountWithExternalID(ctx context.Context, accountID int64) (string, error) {
	erasedExternalID, err := randomErasedExternalID()
	if err != nil {
		return "", fmt.Errorf("generate erased external_id: %w", err)
	}

	tx, err := storage.BeginImmediate(ctx, s.db)
	if err != nil {
		return "", fmt.Errorf("begin erase tx: %w", err)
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
		return "", ErrAccountNotFound
	}
	if err != nil {
		return "", fmt.Errorf("query account for erase: %w", err)
	}

	salt, err := storage.GetPIIHashSaltTx(ctx, tx)
	if err != nil {
		return "", fmt.Errorf("load pii hash salt: %w", err)
	}
	extHash := storage.HashExternalID(salt, origExternalID)
	nowStr := domain.FormatUTC(s.now())

	if _, err := tx.ExecContext(ctx, `
		INSERT OR REPLACE INTO erased_external_ids (external_id_hash, erased_at)
		VALUES (?, ?)
	`, extHash, nowStr); err != nil {
		return "", fmt.Errorf("insert erased_external_id tombstone: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE accounts
		SET external_id = ?, display_name = NULL, email = NULL, phone = NULL, erased_at = ?, updated_at = ?
		WHERE id = ?
	`, erasedExternalID, nowStr, nowStr, accountID); err != nil {
		return "", fmt.Errorf("anonymize account: %w", err)
	}

	// Collect service IDs first before running UPDATEs on single-connection SQLite.
	svcRows, err := tx.QueryContext(ctx, `SELECT id FROM services WHERE account_id = ? ORDER BY id ASC`, accountID)
	if err != nil {
		return "", fmt.Errorf("query services for erase: %w", err)
	}
	var serviceIDs []int64
	for svcRows.Next() {
		var sid int64
		if err := svcRows.Scan(&sid); err != nil {
			_ = svcRows.Close()
			return "", fmt.Errorf("scan service id for erase: %w", err)
		}
		serviceIDs = append(serviceIDs, sid)
	}
	if err := svcRows.Err(); err != nil {
		_ = svcRows.Close()
		return "", fmt.Errorf("iterate services for erase: %w", err)
	}
	if err := svcRows.Close(); err != nil {
		return "", fmt.Errorf("close services rows for erase: %w", err)
	}

	for _, sid := range serviceIDs {
		erasedSvcExtID, genErr := randomErasedExternalID()
		if genErr != nil {
			return "", fmt.Errorf("generate erased service external_id: %w", genErr)
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE services
			SET external_id = ?, plan_name = ''
			WHERE id = ?
		`, erasedSvcExtID, sid); err != nil {
			return "", fmt.Errorf("anonymize service %d: %w", sid, err)
		}
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE action_logs
		SET note = NULL
		WHERE account_id = ?
	`, accountID); err != nil {
		return "", fmt.Errorf("clear action_logs notes: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE work_assignments
		SET is_active = 0
		WHERE account_id = ?
	`, accountID); err != nil {
		return "", fmt.Errorf("deactivate work_assignments: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
		DELETE FROM account_cohorts
		WHERE account_id = ?
	`, accountID); err != nil {
		return "", fmt.Errorf("delete account_cohorts: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("commit erase tx: %w", err)
	}
	tx = nil

	// Flush and truncate WAL so overwritten PII pages do not linger in the -wal file (152-FZ).
	var busy, logFrames, checkpointed int
	if cpErr := s.db.QueryRowContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE);`).Scan(&busy, &logFrames, &checkpointed); cpErr != nil {
		s.logger.Warn("wal_checkpoint(TRUNCATE) after erase failed", "account_id", accountID, "err", cpErr)
	} else if busy != 0 {
		s.logger.Warn("wal_checkpoint(TRUNCATE) busy after erase", "account_id", accountID, "busy", busy)
	}

	return origExternalID, nil
}

func randomErasedExternalID() (string, error) {
	randBytes := make([]byte, 16)
	if _, err := rand.Read(randBytes); err != nil {
		return "", err
	}
	return "erased:" + hex.EncodeToString(randBytes), nil
}

func normalizeQueueTab(raw string) string {
	switch raw {
	case TabWork, TabControl, TabLowRisk, TabNoScore:
		return raw
	default:
		return TabWork
	}
}

func normalizeQueueStatus(raw string) string {
	switch raw {
	case StatusFilterAll, StatusFilterPending, StatusFilterContacted, StatusFilterSkipped:
		return raw
	default:
		return StatusFilterAll
	}
}

func loadExpiring3DCutoffTx(ctx context.Context, tx *sql.Tx, signal string) (string, error) {
	if signal != SignalExpiring3D {
		return "", nil
	}
	var asOfStr sql.NullString
	err := tx.QueryRowContext(ctx, `
		SELECT as_of
		FROM score_runs
		WHERE status = 'completed'
		ORDER BY id DESC
		LIMIT 1
	`).Scan(&asOfStr)
	if errors.Is(err, sql.ErrNoRows) || !asOfStr.Valid || asOfStr.String == "" {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("query latest as_of for expiring_3d filter: %w", err)
	}
	asOf, err := domain.ParseUTC(asOfStr.String)
	if err != nil {
		return "", err
	}
	return domain.FormatUTC(asOf.Add(3 * 24 * time.Hour)), nil
}

func escapeLikePattern(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

func appendSearchAndSignalFilters(
	whereSQL *strings.Builder,
	args *[]any,
	search, signal, expiringCutoffStr string,
	hasWorkAssignment bool,
) {
	if search != "" {
		folded := strings.ReplaceAll(strings.ToLower(search), "ё", "е")
		pat := "%" + escapeLikePattern(folded) + "%"
		whereSQL.WriteString(`
		  AND (
		      ` + storage.FuncRuFold + `(COALESCE(a.display_name, '')) LIKE ? ESCAPE '\'
		      OR ` + storage.FuncRuFold + `(a.external_id) LIKE ? ESCAPE '\'
		      OR ` + storage.FuncRuFold + `(COALESCE(a.email, '')) LIKE ? ESCAPE '\'
		      OR ` + storage.FuncRuFold + `(COALESCE(a.phone, '')) LIKE ? ESCAPE '\'
		  )`)
		*args = append(*args, pat, pat, pat, pat)
	}

	switch signal {
	case SignalSuspended:
		whereSQL.WriteString(`
		  AND EXISTS (
		      SELECT 1 FROM services s
		      WHERE s.account_id = a.id AND s.status = 'suspended'
		  )`)
	case SignalExpiring3D:
		if expiringCutoffStr == "" {
			whereSQL.WriteString(` AND 1 = 0`)
		} else {
			whereSQL.WriteString(`
			  AND EXISTS (
			      SELECT 1 FROM services s
			      WHERE s.account_id = a.id
			        AND s.status IN ('active', 'suspended')
			        AND s.expires_at <= ?
			  )`)
			*args = append(*args, expiringCutoffStr)
		}
	case SignalVIP:
		if hasWorkAssignment {
			whereSQL.WriteString(` AND (wa.cohort = 'vip_work' OR wa.loss_bucket = 'vip')`)
		} else {
			whereSQL.WriteString(` AND 1 = 0`)
		}
	}
}

func appendPlanFilter(whereSQL *strings.Builder, args *[]any, plan string) {
	if trimmed := strings.TrimSpace(plan); trimmed != "" {
		whereSQL.WriteString(`
		  AND EXISTS (
		      SELECT 1 FROM services s
		      WHERE s.account_id = a.id
		        AND s.status IN ('active', 'suspended')
		        AND TRIM(s.plan_name) = ?
		  )`)
		*args = append(*args, trimmed)
	}
}

func countTabsTx(ctx context.Context, tx *sql.Tx, minLossMinor int64, search, signal, expiringCutoffStr, plan string) (QueueTabCounts, error) {
	var counts QueueTabCounts

	var wcWhere strings.Builder
	wcArgs := []any{minLossMinor}
	wcWhere.WriteString(`
		SELECT
			COALESCE(SUM(CASE WHEN wa.cohort IN ('work', 'vip_work') THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN wa.cohort = 'control' THEN 1 ELSE 0 END), 0)
		FROM accounts a
		JOIN work_assignments wa ON wa.account_id = a.id AND wa.is_active = 1
		WHERE a.erased_at IS NULL
		  AND a.score_status = 'scored'
		  AND wa.expected_loss_minor >= ?
	`)
	appendSearchAndSignalFilters(&wcWhere, &wcArgs, search, signal, expiringCutoffStr, true)
	appendPlanFilter(&wcWhere, &wcArgs, plan)
	if err := tx.QueryRowContext(ctx, wcWhere.String(), wcArgs...).Scan(&counts.Work, &counts.Control); err != nil {
		return QueueTabCounts{}, fmt.Errorf("count work/control tabs: %w", err)
	}

	var lrWhere strings.Builder
	lrArgs := make([]any, 0, 6)
	lrWhere.WriteString(`
		SELECT COUNT(1)
		FROM accounts a
		WHERE a.erased_at IS NULL
		  AND a.score_status = 'scored'
		  AND NOT EXISTS (
		      SELECT 1 FROM work_assignments wa
		      WHERE wa.account_id = a.id AND wa.is_active = 1
		  )
	`)
	appendSearchAndSignalFilters(&lrWhere, &lrArgs, search, signal, expiringCutoffStr, false)
	appendPlanFilter(&lrWhere, &lrArgs, plan)
	if err := tx.QueryRowContext(ctx, lrWhere.String(), lrArgs...).Scan(&counts.LowRisk); err != nil {
		return QueueTabCounts{}, fmt.Errorf("count low_risk tab: %w", err)
	}

	var nsWhere strings.Builder
	nsArgs := make([]any, 0, 6)
	nsWhere.WriteString(`
		SELECT COUNT(1)
		FROM accounts a
		WHERE a.erased_at IS NULL AND a.score_status = 'no_score'
	`)
	appendSearchAndSignalFilters(&nsWhere, &nsArgs, search, signal, expiringCutoffStr, false)
	appendPlanFilter(&nsWhere, &nsArgs, plan)
	if err := tx.QueryRowContext(ctx, nsWhere.String(), nsArgs...).Scan(&counts.NoScore); err != nil {
		return QueueTabCounts{}, fmt.Errorf("count no_score tab: %w", err)
	}
	return counts, nil
}

func queryQueueSummaryTx(ctx context.Context, tx *sql.Tx, minLossMinor int64, plan string) (QueueSummary, error) {
	var s QueueSummary
	var sumQ strings.Builder
	sumArgs := []any{minLossMinor}
	sumQ.WriteString(`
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
	`)
	appendPlanFilter(&sumQ, &sumArgs, plan)
	sumQ.WriteString(`
		)
		SELECT
			COUNT(1),
			COALESCE(SUM(CASE WHEN action_status = 'none' AND resolved_renewed = 0 THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN action_status IN ('contacted', 'skipped') OR resolved_renewed = 1 THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(loss_minor), 0)
		FROM work_base
	`)
	if err := tx.QueryRowContext(ctx, sumQ.String(), sumArgs...).Scan(&s.WorkTotal, &s.WorkPending, &s.WorkHandled, &s.WorkExpectedLossMinor); err != nil {
		return QueueSummary{}, fmt.Errorf("query queue summary: %w", err)
	}

	var firstQ strings.Builder
	firstArgs := []any{minLossMinor}
	firstQ.WriteString(`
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
	`)
	appendPlanFilter(&firstQ, &firstArgs, plan)
	firstQ.WriteString(`
		ORDER BY a.expected_loss_minor DESC,
		         a.risk_score DESC,
		         a.external_id ASC
		LIMIT 1
	`)

	var firstID int64
	err := tx.QueryRowContext(ctx, firstQ.String(), firstArgs...).Scan(&firstID)
	if err == nil {
		s.FirstPendingAccountID = &firstID
	} else if !errors.Is(err, sql.ErrNoRows) {
		return QueueSummary{}, fmt.Errorf("query first pending account: %w", err)
	}

	return s, nil
}

// BuildUnassignedQueueQuery builds the SQL query and bound arguments for unassigned queue tabs (low_risk / no_score).
func BuildUnassignedQueueQuery(tab, search, signal, expiringCutoffStr, plan, effectiveSort string, page, pageSize int) (string, []any) {
	if page < 1 {
		page = 1
	}
	if pageSize <= 0 {
		pageSize = DefaultPageSize
	}

	var q strings.Builder
	args := make([]any, 0, 8)
	if tab == TabNoScore {
		var orderBy string
		switch effectiveSort {
		case SortClientAsc:
			orderBy = `COALESCE(NULLIF(TRIM(a.display_name), ''), a.external_id) COLLATE ` + storage.CollationRuNocase + ` ASC, a.external_id ASC`
		case SortClientDesc:
			orderBy = `COALESCE(NULLIF(TRIM(a.display_name), ''), a.external_id) COLLATE ` + storage.CollationRuNocase + ` DESC, a.external_id DESC`
		default:
			orderBy = `a.external_id ASC`
		}
		q.WriteString(`
			SELECT a.id, a.external_id, a.display_name, a.email, a.currency, a.score_status, a.risk_reason,
			       (SELECT MIN(s.expires_at) FROM services s WHERE s.account_id = a.id AND s.status IN ('active', 'suspended')) AS nearest_expires_at,
			       EXISTS (SELECT 1 FROM services s WHERE s.account_id = a.id AND s.status = 'suspended') AS has_suspended,
			       a.updated_at
			FROM accounts a
			WHERE a.erased_at IS NULL AND a.score_status = 'no_score'
		`)
		appendSearchAndSignalFilters(&q, &args, search, signal, expiringCutoffStr, false)
		appendPlanFilter(&q, &args, plan)
		q.WriteString(`
			ORDER BY ` + orderBy + `
			LIMIT ? OFFSET ?
		`)
		args = append(args, pageSize, (page-1)*pageSize)
		return q.String(), args
	}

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

	q.WriteString(`
		SELECT a.id, a.external_id, a.display_name, a.email, a.currency,
		       a.score_status, a.risk_score, a.expected_loss_minor, a.nearest_payment_minor, a.risk_reason,
		       (SELECT MIN(s.expires_at) FROM services s WHERE s.account_id = a.id AND s.status IN ('active', 'suspended')) AS nearest_expires_at,
		       EXISTS (SELECT 1 FROM services s WHERE s.account_id = a.id AND s.status = 'suspended') AS has_suspended,
		       a.updated_at
		FROM accounts a
		WHERE a.erased_at IS NULL
		  AND a.score_status = 'scored'
		  AND NOT EXISTS (
		      SELECT 1 FROM work_assignments wa
		      WHERE wa.account_id = a.id AND wa.is_active = 1
		  )
	`)
	appendSearchAndSignalFilters(&q, &args, search, signal, expiringCutoffStr, false)
	appendPlanFilter(&q, &args, plan)
	q.WriteString(`
		ORDER BY ` + orderBy + `
		LIMIT ? OFFSET ?
	`)
	args = append(args, pageSize, (page-1)*pageSize)
	return q.String(), args
}

func queryLowRiskQueueTx(ctx context.Context, tx *sql.Tx, search, signal, expiringCutoffStr, plan, effectiveSort string, page, pageSize int) ([]QueueItem, error) {
	query, args := BuildUnassignedQueueQuery(TabLowRisk, search, signal, expiringCutoffStr, plan, effectiveSort, page, pageSize)

	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("query low_risk queue: %w", err)
	}
	defer rows.Close()

	items := make([]QueueItem, 0)
	for rows.Next() {
		var (
			item          QueueItem
			displayName   sql.NullString
			email         sql.NullString
			riskScore     sql.NullInt64
			expLoss       sql.NullInt64
			nearestPay    sql.NullInt64
			nearestExpStr sql.NullString
			hasSuspInt    int
			updatedStr    string
		)
		if err := rows.Scan(
			&item.AccountID, &item.ExternalID, &displayName, &email, &item.Currency,
			&item.ScoreStatus, &riskScore, &expLoss, &nearestPay, &item.RiskReason,
			&nearestExpStr, &hasSuspInt, &updatedStr,
		); err != nil {
			return nil, fmt.Errorf("scan low_risk row: %w", err)
		}
		item.DisplayName = nullStringPtr(displayName)
		item.Email = nullStringPtr(email)
		item.RiskScore = nullIntPtr(riskScore)
		item.ExpectedLossMinor = nullInt64Ptr(expLoss)
		item.NearestPaymentMinor = nullInt64Ptr(nearestPay)
		item.NearestExpiresAt, err = parseOptionalUTC(nearestExpStr)
		if err != nil {
			return nil, err
		}
		item.HasSuspended = hasSuspInt == 1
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

func countWorkQueueTx(ctx context.Context, tx *sql.Tx, minLossMinor int64, statusFilter, search, signal, expiringCutoffStr, plan string) (int, error) {
	var base strings.Builder
	args := []any{minLossMinor}
	base.WriteString(`
		SELECT COUNT(1)
		FROM accounts a
		JOIN work_assignments wa ON wa.account_id = a.id AND wa.is_active = 1
		WHERE a.erased_at IS NULL
		  AND a.score_status = 'scored'
		  AND wa.cohort IN ('work', 'vip_work')
		  AND wa.expected_loss_minor >= ?
	`)
	appendSearchAndSignalFilters(&base, &args, search, signal, expiringCutoffStr, true)
	appendPlanFilter(&base, &args, plan)
	if statusFilter != StatusFilterAll {
		targetStatus := domain.ContactStatusNone
		if statusFilter == StatusFilterContacted {
			targetStatus = domain.ContactStatusContacted
		} else if statusFilter == StatusFilterSkipped {
			targetStatus = domain.ContactStatusSkipped
		}
		base.WriteString(`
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
		`)
		args = append(args, targetStatus)
		if statusFilter == StatusFilterPending {
			base.WriteString(`
			  AND NOT (
			      a.risk_score < 70 AND EXISTS (
			          SELECT 1 FROM service_events se
			          WHERE se.assignment_id = wa.id AND se.event_type = 'renewed'
			      )
			  )
			`)
		}
	}

	var count int
	if err := tx.QueryRowContext(ctx, base.String(), args...).Scan(&count); err != nil {
		return 0, fmt.Errorf("count work queue: %w", err)
	}
	return count, nil
}

// BuildAssignedQueueQuery builds the SQL query and bound arguments for paginated assigned queue tabs (work / control).
func BuildAssignedQueueQuery(tab string, minLossMinor int64, statusFilter, search, signal, expiringCutoffStr, effectiveSort string, page, pageSize int) (string, []any) {
	return BuildAssignedQueueQueryWithPlan(tab, minLossMinor, statusFilter, search, signal, expiringCutoffStr, "", effectiveSort, page, pageSize)
}

// BuildAssignedQueueQueryWithPlan builds the SQL query and bound arguments for paginated assigned queue tabs (work / control) with optional plan filter.
func BuildAssignedQueueQueryWithPlan(tab string, minLossMinor int64, statusFilter, search, signal, expiringCutoffStr, plan, effectiveSort string, page, pageSize int) (string, []any) {
	if minLossMinor < 0 {
		minLossMinor = 0
	}
	if page < 1 {
		page = 1
	}
	if pageSize <= 0 {
		pageSize = DefaultPageSize
	}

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
	var q strings.Builder
	args := []any{minLossMinor}
	q.WriteString(`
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
			       (SELECT MIN(s.expires_at) FROM services s WHERE s.account_id = a.id AND s.status IN ('active', 'suspended')) AS nearest_expires_at,
			       EXISTS (SELECT 1 FROM services s WHERE s.account_id = a.id AND s.status = 'suspended') AS has_suspended,
			       wa.window_end_at, a.updated_at
			FROM accounts a
			JOIN work_assignments wa ON wa.account_id = a.id AND wa.is_active = 1
			WHERE a.erased_at IS NULL
			  AND a.score_status = 'scored'
			  AND ` + cohortClause + `
			  AND wa.expected_loss_minor >= ?
	`)
	appendSearchAndSignalFilters(&q, &args, search, signal, expiringCutoffStr, true)
	appendPlanFilter(&q, &args, plan)
	q.WriteString(`
		)
		SELECT id, external_id, display_name, email, currency,
		       cohort, loss_bucket, score_status, risk_score,
		       expected_loss_minor, nearest_payment_minor, assignment_loss_minor, risk_reason,
		       action_status, resolved_renewed, nearest_expires_at, has_suspended, window_end_at, updated_at
		FROM base
	`)

	if tab == TabWork && statusFilter != StatusFilterAll {
		targetStatus := domain.ContactStatusNone
		if statusFilter == StatusFilterContacted {
			targetStatus = domain.ContactStatusContacted
		} else if statusFilter == StatusFilterSkipped {
			targetStatus = domain.ContactStatusSkipped
		}
		if statusFilter == StatusFilterPending {
			q.WriteString(` WHERE action_status = ? AND resolved_renewed = 0 `)
		} else {
			q.WriteString(` WHERE action_status = ? `)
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

	q.WriteString(`
		ORDER BY ` + orderBy + `
		LIMIT ? OFFSET ?
	`)
	args = append(args, pageSize, (page-1)*pageSize)
	return q.String(), args
}

func queryAssignedQueueTx(ctx context.Context, tx *sql.Tx, tab string, minLossMinor int64, statusFilter, search, signal, expiringCutoffStr, plan, effectiveSort string, page, pageSize int) ([]QueueItem, error) {
	query, args := BuildAssignedQueueQueryWithPlan(tab, minLossMinor, statusFilter, search, signal, expiringCutoffStr, plan, effectiveSort, page, pageSize)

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
			nearestExpStr   sql.NullString
			hasSuspInt      int
			winEndStr       string
			updatedStr      string
		)
		if err := rows.Scan(
			&item.AccountID, &item.ExternalID, &displayName, &email, &item.Currency,
			&item.Cohort, &item.LossBucket, &item.ScoreStatus, &riskScore,
			&expLoss, &nearestPay, &item.AssignmentLossMinor, &item.RiskReason,
			&item.ActionStatus, &resolvedRenewed, &nearestExpStr, &hasSuspInt, &winEndStr, &updatedStr,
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
		item.NearestExpiresAt, err = parseOptionalUTC(nearestExpStr)
		if err != nil {
			return nil, err
		}
		item.HasSuspended = hasSuspInt == 1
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

func queryNoScoreQueueTx(ctx context.Context, tx *sql.Tx, search, signal, expiringCutoffStr, plan, effectiveSort string, page, pageSize int) ([]QueueItem, error) {
	query, args := BuildUnassignedQueueQuery(TabNoScore, search, signal, expiringCutoffStr, plan, effectiveSort, page, pageSize)

	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("query no_score queue: %w", err)
	}
	defer rows.Close()

	items := make([]QueueItem, 0)
	for rows.Next() {
		var (
			item          QueueItem
			displayName   sql.NullString
			email         sql.NullString
			nearestExpStr sql.NullString
			hasSuspInt    int
			updatedStr    string
		)
		if err := rows.Scan(
			&item.AccountID, &item.ExternalID, &displayName, &email, &item.Currency,
			&item.ScoreStatus, &item.RiskReason, &nearestExpStr, &hasSuspInt, &updatedStr,
		); err != nil {
			return nil, fmt.Errorf("scan no_score row: %w", err)
		}
		item.DisplayName = nullStringPtr(displayName)
		item.Email = nullStringPtr(email)
		item.ActionStatus = domain.ContactStatusNone
		item.NearestExpiresAt, err = parseOptionalUTC(nearestExpStr)
		if err != nil {
			return nil, err
		}
		item.HasSuspended = hasSuspInt == 1
		ut, err := domain.ParseUTC(updatedStr)
		if err != nil {
			return nil, err
		}
		item.UpdatedAt = ut
		items = append(items, item)
	}
	return items, rows.Err()
}

func loadActionLogsTx(ctx context.Context, tx *sql.Tx, accountID int64) ([]ActionLogItem, error) {
	rows, err := tx.QueryContext(ctx, `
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

func unmarshalRiskFactorsJSON(raw string) ([]domain.RiskFactor, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var out []domain.RiskFactor
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, err
	}
	return out, nil
}

func parseOptionalUTC(ns sql.NullString) (*time.Time, error) {
	if !ns.Valid || strings.TrimSpace(ns.String) == "" {
		return nil, nil
	}
	t, err := domain.ParseUTC(ns.String)
	if err != nil {
		return nil, err
	}
	return &t, nil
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
