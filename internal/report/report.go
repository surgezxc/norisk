package report

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"time"

	"norisk/internal/domain"
)

const (
	DefaultWindowDays    = 30
	SmallSampleThreshold = 20
)

// Filter defines parameters for building an ITT A/B retention report.
type Filter struct {
	WindowDays    int        // 30 | 60 | 90 (defaults to 30)
	MinLossMinor  int64      // >= 0, applied uniformly to work, control, and vip_work via work_assignments.expected_loss_minor
	NoControlMode bool       // true when NORISK_CONTROL_PERCENT == 0 (100/0 mode triggers LowSampleWarning)
	AsOf          *time.Time // optional override; defaults to MAX(as_of) among completed score_runs
}

// CohortMetrics holds customer-level outcome metrics for one cohort or work subgroup.
type CohortMetrics struct {
	AssignedTotal             int
	CustomersResolved         int
	Renewed                   int
	Churned                   int
	Mixed                     int
	RenewedRevenueMinor       int64
	RenewedOfResolvedRate     float64 // Renewed / CustomersResolved (0 when CustomersResolved == 0)
	RenewedOfAssignedRate     float64 // Renewed / AssignedTotal (0 when AssignedTotal == 0)
	OverdueSuspendedCustomers int     // unresolved assigned customers with >= 1 service suspended & expires_at < as_of
	OverdueSuspendedServices  int     // count of overdue suspended services among those unresolved customers
}

// WorkBreakdown splits the work cohort by operator contact status.
type WorkBreakdown struct {
	Contacted CohortMetrics
	Skipped   CohortMetrics
	NoAction  CohortMetrics // contact_status == 'none' (no action or undone)
}

// ReasonStat summarizes anonymized contact/churn reason tags inside the report window.
type ReasonStat struct {
	Tag            string
	Label          string
	CustomersCount int
	ChurnedCount   int
	LostMRRMinor   int64
}

// Report contains the complete ITT comparison, work breakdown, VIP row, reason stats, and sample-size diagnostics.
type Report struct {
	HasData          bool
	HasOutcomes      bool
	WindowDays       int
	MinLossMinor     int64
	WindowStartAt    time.Time
	AsOf             time.Time
	Work             CohortMetrics
	Control          CohortMetrics
	VIPWork          CohortMetrics
	WorkBreakdown    WorkBreakdown
	ReasonBreakdown  []ReasonStat
	PortfolioRisk    PortfolioRiskMap
	InfoNotice       string
	LowSampleWarning bool
	LowSampleReason  string
}

// Service computes ITT cohort comparison reports from SQLite.
type Service struct {
	db *sql.DB
}

// NewService creates a report Service backed by db.
func NewService(db *sql.DB) *Service {
	return &Service{db: db}
}

// ReportWorkAssignmentsQuery is the SQL query used to load qualifying assignments for a report window.
const ReportWorkAssignmentsQuery = `
	SELECT id, account_id, cohort
	FROM work_assignments
	WHERE cohort IN ('work', 'control', 'vip_work')
	  AND expected_loss_minor >= ?
	  AND window_start_at >= ?
	  AND window_start_at <= ?
	ORDER BY window_start_at DESC, id DESC
`

// ReportServiceEventsQuery is the SQL query used to load service outcomes for a report window.
const ReportServiceEventsQuery = `
	SELECT se.account_id, se.assignment_id, se.event_type, se.cohort, se.contact_status, se.amount_minor
	FROM service_events se
	JOIN work_assignments wa ON wa.id = se.assignment_id
	WHERE se.cohort IN ('work', 'control', 'vip_work')
	  AND wa.cohort IN ('work', 'control', 'vip_work')
	  AND wa.expected_loss_minor >= ?
	  AND wa.window_start_at >= ?
	  AND wa.window_start_at <= ?
	  AND se.detected_at <= ?
	ORDER BY se.detected_at ASC, se.id ASC
`

// ReportActionLogsQuery is the SQL query used to load action_logs contact status for work breakdown.
const ReportActionLogsQuery = `
	SELECT al.assignment_id, al.status
	FROM action_logs al
	JOIN work_assignments wa ON wa.id = al.assignment_id
	WHERE wa.cohort = 'work'
	  AND wa.expected_loss_minor >= ?
	  AND wa.window_start_at >= ?
	  AND wa.window_start_at <= ?
	ORDER BY al.assignment_id ASC, al.created_at DESC, al.id DESC
`

// BuildWorkAssignmentsQuery returns the SQL query and bound arguments for loading report work_assignments.
func BuildWorkAssignmentsQuery(minLossMinor int64, startStr, latestStr string) (string, []any) {
	if minLossMinor < 0 {
		minLossMinor = 0
	}
	return ReportWorkAssignmentsQuery, []any{minLossMinor, startStr, latestStr}
}

// BuildServiceEventsQuery returns the SQL query and bound arguments for loading report service_events.
func BuildServiceEventsQuery(minLossMinor int64, startStr, latestStr string) (string, []any) {
	if minLossMinor < 0 {
		minLossMinor = 0
	}
	return ReportServiceEventsQuery, []any{minLossMinor, startStr, latestStr, latestStr}
}

// BuildActionLogsQuery returns the SQL query and bound arguments for loading report action_logs.
func BuildActionLogsQuery(minLossMinor int64, startStr, latestStr string) (string, []any) {
	if minLossMinor < 0 {
		minLossMinor = 0
	}
	return ReportActionLogsQuery, []any{minLossMinor, startStr, latestStr}
}

// BuildReport builds the customer-level Intention-to-Treat report for the requested window and min_loss.
func (s *Service) BuildReport(ctx context.Context, filter Filter) (Report, error) {
	windowDays := normalizeWindowDays(filter.WindowDays)
	minLoss := filter.MinLossMinor
	if minLoss < 0 {
		minLoss = 0
	}

	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Report{}, fmt.Errorf("begin report read tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	latestAsOf, hasData, err := resolveAsOfTx(ctx, tx, filter.AsOf)
	if err != nil {
		return Report{}, err
	}
	if !hasData {
		return Report{
			HasData:          false,
			WindowDays:       windowDays,
			MinLossMinor:     minLoss,
			LowSampleWarning: true,
			LowSampleReason:  "Нет завершённых снимков для расчёта отчёта",
		}, nil
	}

	windowStart := latestAsOf.Add(-time.Duration(windowDays) * 24 * time.Hour)
	latestStr := domain.FormatUTC(latestAsOf)
	startStr := domain.FormatUTC(windowStart)

	rep := Report{
		HasData:       true,
		WindowDays:    windowDays,
		MinLossMinor:  minLoss,
		WindowStartAt: windowStart,
		AsOf:          latestAsOf,
	}

	// 1. Load qualifying assignments on a unified cohort base: window_start_at IN [windowStart, latestAsOf].
	type assignedKey struct {
		cohort    string
		accountID int64
	}
	assignedByCohort := map[string]map[int64]int64{
		domain.CohortWork:    make(map[int64]int64), // accountID -> latest assignmentID in window
		domain.CohortControl: make(map[int64]int64),
		domain.CohortVIPWork: make(map[int64]int64),
	}

	asgnSQL, asgnArgs := BuildWorkAssignmentsQuery(minLoss, startStr, latestStr)
	asgnRows, err := tx.QueryContext(ctx, asgnSQL, asgnArgs...)
	if err != nil {
		return Report{}, fmt.Errorf("query report assignments: %w", err)
	}
	defer asgnRows.Close()

	for asgnRows.Next() {
		var waID, accID int64
		var cohort string
		if err := asgnRows.Scan(&waID, &accID, &cohort); err != nil {
			return Report{}, fmt.Errorf("scan report assignment: %w", err)
		}
		if _, exists := assignedByCohort[cohort][accID]; !exists {
			assignedByCohort[cohort][accID] = waID
		}
	}
	if err := asgnRows.Err(); err != nil {
		return Report{}, err
	}

	// 2. Load service_events for the exact same cohort base (wa.window_start_at IN [startStr, latestStr] AND se.detected_at <= latestStr).
	type customerOutcome struct {
		hasRenewed          bool
		hasChurned          bool
		renewedRevenueMinor int64
		contactStatus       string // priority: contacted > skipped > none
	}
	outcomes := make(map[assignedKey]*customerOutcome)

	evSQL, evArgs := BuildServiceEventsQuery(minLoss, startStr, latestStr)
	evRows, err := tx.QueryContext(ctx, evSQL, evArgs...)
	if err != nil {
		return Report{}, fmt.Errorf("query report service_events: %w", err)
	}
	defer evRows.Close()

	for evRows.Next() {
		var (
			accID         int64
			assignmentID  int64
			eventType     string
			cohort        string
			contactStatus string
			amountMinor   int64
		)
		if err := evRows.Scan(&accID, &assignmentID, &eventType, &cohort, &contactStatus, &amountMinor); err != nil {
			return Report{}, fmt.Errorf("scan report event: %w", err)
		}

		// Ensure every resolved customer is also counted in assigned_total for the cohort.
		if _, exists := assignedByCohort[cohort][accID]; !exists {
			assignedByCohort[cohort][accID] = assignmentID
		}

		key := assignedKey{cohort: cohort, accountID: accID}
		co, exists := outcomes[key]
		if !exists {
			co = &customerOutcome{contactStatus: domain.ContactStatusNone}
			outcomes[key] = co
		}
		if eventType == domain.EventTypeRenewed {
			co.hasRenewed = true
			co.renewedRevenueMinor += amountMinor
		} else if eventType == domain.EventTypeChurned {
			co.hasChurned = true
		}
		co.contactStatus = mergeContactStatus(co.contactStatus, contactStatus)
	}
	if err := evRows.Err(); err != nil {
		return Report{}, err
	}

	// 3. Load latest action_logs contact status for qualifying work assignments (SQL-filtered via JOIN).
	workAssignmentStatus, err := loadAssignmentContactStatusesTx(ctx, tx, minLoss, startStr, latestStr, assignedByCohort[domain.CohortWork])
	if err != nil {
		return Report{}, err
	}

	// 4. Load overdue suspended services (status = 'suspended' AND expires_at < latestAsOf).
	overdueSuspendedByAccount, err := loadOverdueSuspendedServicesTx(ctx, tx, latestStr)
	if err != nil {
		return Report{}, err
	}

	// 4.5. Load anonymized reason_tag breakdown across qualifying work/vip_work assignments.
	reasonStats, err := loadReasonBreakdownTx(ctx, tx, minLoss, startStr, latestStr)
	if err != nil {
		return Report{}, err
	}
	rep.ReasonBreakdown = reasonStats

	// 4.6. Build current portfolio risk treemap by plan (read-only snapshot across active/suspended services).
	portfolioRisk, err := buildPortfolioRiskTx(ctx, tx)
	if err != nil {
		return Report{}, err
	}
	rep.PortfolioRisk = portfolioRisk

	// 5. Aggregate cohort metrics (customer-level ITT).
	aggregateCohort := func(cohort string, m *CohortMetrics, trackWorkBreakdown bool) {
		assignedMap := assignedByCohort[cohort]
		m.AssignedTotal = len(assignedMap)

		for accID, waID := range assignedMap {
			key := assignedKey{cohort: cohort, accountID: accID}
			co, resolved := outcomes[key]

			var workSub *CohortMetrics
			if trackWorkBreakdown {
				status := domain.ContactStatusNone
				if resolved {
					status = co.contactStatus
				} else if s, ok := workAssignmentStatus[waID]; ok {
					status = s
				}
				switch status {
				case domain.ContactStatusContacted:
					workSub = &rep.WorkBreakdown.Contacted
				case domain.ContactStatusSkipped:
					workSub = &rep.WorkBreakdown.Skipped
				default:
					workSub = &rep.WorkBreakdown.NoAction
				}
				workSub.AssignedTotal++
			}

			if !resolved {
				if svcCnt := overdueSuspendedByAccount[accID]; svcCnt > 0 {
					m.OverdueSuspendedCustomers++
					m.OverdueSuspendedServices += svcCnt
					if workSub != nil {
						workSub.OverdueSuspendedCustomers++
						workSub.OverdueSuspendedServices += svcCnt
					}
				}
				continue
			}

			applyCustomerOutcome(m, co.hasRenewed, co.hasChurned, co.renewedRevenueMinor)
			if workSub != nil {
				applyCustomerOutcome(workSub, co.hasRenewed, co.hasChurned, co.renewedRevenueMinor)
			}
		}

		finalizeRates(m)
	}

	aggregateCohort(domain.CohortWork, &rep.Work, true)
	aggregateCohort(domain.CohortControl, &rep.Control, false)
	aggregateCohort(domain.CohortVIPWork, &rep.VIPWork, false)

	finalizeRates(&rep.WorkBreakdown.Contacted)
	finalizeRates(&rep.WorkBreakdown.Skipped)
	finalizeRates(&rep.WorkBreakdown.NoAction)

	rep.HasOutcomes = rep.Work.CustomersResolved > 0 || rep.Control.CustomersResolved > 0 || rep.VIPWork.CustomersResolved > 0

	if filter.NoControlMode {
		rep.LowSampleWarning = false
		rep.LowSampleReason = ""
		rep.InfoNotice = "Включён режим без контрольной группы — все клиенты с высоким риском попадают в работу, сравнение с контролем отключено."
	} else if rep.Work.CustomersResolved < SmallSampleThreshold || rep.Control.CustomersResolved < SmallSampleThreshold {
		rep.LowSampleWarning = true
		rep.LowSampleReason = fmt.Sprintf("Недостаточно данных для статистического вывода: менее %d клиентов с исходами в рабочей или контрольной группе", SmallSampleThreshold)
	}

	return rep, nil
}

func resolveAsOfTx(ctx context.Context, tx *sql.Tx, override *time.Time) (time.Time, bool, error) {
	if override != nil && !override.IsZero() {
		return override.UTC().Truncate(time.Second), true, nil
	}
	var maxAsOf sql.NullString
	if err := tx.QueryRowContext(ctx, `
		SELECT MAX(as_of) FROM score_runs WHERE status = 'completed'
	`).Scan(&maxAsOf); err != nil {
		return time.Time{}, false, fmt.Errorf("query latest completed run as_of: %w", err)
	}
	if !maxAsOf.Valid || maxAsOf.String == "" {
		return time.Time{}, false, nil
	}
	t, err := domain.ParseUTC(maxAsOf.String)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("parse latest as_of: %w", err)
	}
	return t, true, nil
}

func loadAssignmentContactStatusesTx(
	ctx context.Context,
	tx *sql.Tx,
	minLoss int64,
	startStr, latestStr string,
	workAssignments map[int64]int64,
) (map[int64]string, error) {
	out := make(map[int64]string, len(workAssignments))
	if len(workAssignments) == 0 {
		return out, nil
	}

	wanted := make(map[int64]struct{}, len(workAssignments))
	for _, waID := range workAssignments {
		wanted[waID] = struct{}{}
	}

	alSQL, alArgs := BuildActionLogsQuery(minLoss, startStr, latestStr)
	rows, err := tx.QueryContext(ctx, alSQL, alArgs...)
	if err != nil {
		return nil, fmt.Errorf("query action_logs for report breakdown: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var waID int64
		var status string
		if err := rows.Scan(&waID, &status); err != nil {
			return nil, fmt.Errorf("scan report action_log: %w", err)
		}
		if _, ok := wanted[waID]; !ok {
			continue
		}
		if _, seen := out[waID]; seen {
			continue
		}
		switch status {
		case domain.ActionStatusContacted:
			out[waID] = domain.ContactStatusContacted
		case domain.ActionStatusSkipped:
			out[waID] = domain.ContactStatusSkipped
		default:
			out[waID] = domain.ContactStatusNone
		}
	}
	return out, rows.Err()
}

func loadOverdueSuspendedServicesTx(ctx context.Context, tx *sql.Tx, latestAsOfStr string) (map[int64]int, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT account_id, COUNT(1)
		FROM services
		WHERE status = 'suspended' AND expires_at < ?
		GROUP BY account_id
	`, latestAsOfStr)
	if err != nil {
		return nil, fmt.Errorf("query overdue suspended services: %w", err)
	}
	defer rows.Close()

	out := make(map[int64]int)
	for rows.Next() {
		var accID int64
		var cnt int
		if err := rows.Scan(&accID, &cnt); err != nil {
			return nil, fmt.Errorf("scan overdue suspended count: %w", err)
		}
		out[accID] = cnt
	}
	return out, rows.Err()
}

func loadReasonBreakdownTx(ctx context.Context, tx *sql.Tx, minLoss int64, startStr, latestStr string) ([]ReasonStat, error) {
	rows, err := tx.QueryContext(ctx, `
		WITH latest_action AS (
			SELECT al.account_id,
			       al.assignment_id,
			       al.status,
			       al.reason_tag,
			       ROW_NUMBER() OVER (
			           PARTITION BY al.account_id, al.assignment_id
			           ORDER BY al.created_at DESC, al.id DESC
			       ) AS rn
			FROM action_logs al
			JOIN work_assignments wa ON wa.id = al.assignment_id
			WHERE wa.cohort IN ('work', 'vip_work')
			  AND wa.expected_loss_minor >= ?
			  AND wa.window_start_at >= ?
			  AND wa.window_start_at <= ?
		)
		SELECT lt.account_id,
		       lt.assignment_id,
		       lt.reason_tag,
		       se.amount_minor,
		       s.payment_term
		FROM latest_action lt
		LEFT JOIN service_events se
		       ON se.assignment_id = lt.assignment_id
		      AND se.event_type = 'churned'
		      AND se.detected_at <= ?
		LEFT JOIN services s ON s.id = se.service_id
		WHERE lt.rn = 1
		  AND lt.status IN ('contacted', 'skipped')
		  AND lt.reason_tag IS NOT NULL
	`, minLoss, startStr, latestStr, latestStr)
	if err != nil {
		return nil, fmt.Errorf("query reason_tag breakdown: %w", err)
	}
	defer rows.Close()

	type assignmentAgg struct {
		accountID int64
		tag       string
		churned   bool
		lostMRR   int64
	}
	byAssignment := make(map[int64]*assignmentAgg)

	for rows.Next() {
		var (
			accID       int64
			asgnID      int64
			tag         string
			amountMinor sql.NullInt64
			paymentTerm sql.NullString
		)
		if err := rows.Scan(&accID, &asgnID, &tag, &amountMinor, &paymentTerm); err != nil {
			return nil, fmt.Errorf("scan reason_tag stat: %w", err)
		}
		ag, ok := byAssignment[asgnID]
		if !ok {
			ag = &assignmentAgg{accountID: accID, tag: tag}
			byAssignment[asgnID] = ag
		}
		if amountMinor.Valid {
			ag.churned = true
			term := domain.PaymentTermMonth
			if paymentTerm.Valid && paymentTerm.String != "" {
				term = paymentTerm.String
			}
			ag.lostMRR += domain.MonthlyPriceMinor(amountMinor.Int64, term)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	byTag := make(map[string]*ReasonStat)
	for _, ag := range byAssignment {
		rs, ok := byTag[ag.tag]
		if !ok {
			rs = &ReasonStat{
				Tag:   ag.tag,
				Label: domain.ReasonTagLabelRU(ag.tag),
			}
			byTag[ag.tag] = rs
		}
		rs.CustomersCount++
		if ag.churned {
			rs.ChurnedCount++
			rs.LostMRRMinor += ag.lostMRR
		}
	}

	out := make([]ReasonStat, 0, len(byTag))
	for _, rs := range byTag {
		out = append(out, *rs)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].LostMRRMinor != out[j].LostMRRMinor {
			return out[i].LostMRRMinor > out[j].LostMRRMinor
		}
		if out[i].CustomersCount != out[j].CustomersCount {
			return out[i].CustomersCount > out[j].CustomersCount
		}
		return out[i].Tag < out[j].Tag
	})
	return out, nil
}

func applyCustomerOutcome(m *CohortMetrics, hasRenewed, hasChurned bool, renewedRevenueMinor int64) {
	m.CustomersResolved++
	switch {
	case hasRenewed && hasChurned:
		m.Mixed++
		m.RenewedRevenueMinor += renewedRevenueMinor
	case hasRenewed:
		m.Renewed++
		m.RenewedRevenueMinor += renewedRevenueMinor
	case hasChurned:
		m.Churned++
	}
}

func finalizeRates(m *CohortMetrics) {
	if m.CustomersResolved > 0 {
		m.RenewedOfResolvedRate = float64(m.Renewed) / float64(m.CustomersResolved)
	}
	if m.AssignedTotal > 0 {
		m.RenewedOfAssignedRate = float64(m.Renewed) / float64(m.AssignedTotal)
	}
}

func mergeContactStatus(cur, next string) string {
	rank := func(s string) int {
		switch s {
		case domain.ContactStatusContacted:
			return 2
		case domain.ContactStatusSkipped:
			return 1
		default:
			return 0
		}
	}
	if rank(next) > rank(cur) {
		return next
	}
	return cur
}

func normalizeWindowDays(days int) int {
	switch days {
	case 30, 60, 90:
		return days
	default:
		return DefaultWindowDays
	}
}
