package domain

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultCurrency = "RUB"

	HighRiskThreshold      = 70
	AtRiskServiceThreshold = 40
	SuspendedScoreFloor    = 70

	MaxCSVSizeBytes     = 20 * 1024 * 1024
	MaxCSVRows          = 100_000
	MaxValidationErrors = 100
)

const (
	ServiceStatusActive    = "active"
	ServiceStatusSuspended = "suspended"
	ServiceStatusCancelled = "cancelled"
	ServiceStatusDeleted   = "deleted"
)

const (
	PaymentTermHour     = "hour"
	PaymentTermDay      = "day"
	PaymentTermWeek     = "week"
	PaymentTermMonth    = "month"
	PaymentTermQuarter  = "quarter"
	PaymentTermHalfYear = "half_year"
	PaymentTermYear     = "year"
	PaymentTermOther    = "other"
)

const (
	ScoreStatusScored  = "scored"
	ScoreStatusNoScore = "no_score"
)

const (
	CohortWork       = "work"
	CohortControl    = "control"
	CohortVIPWork    = "vip_work"
	CohortUnassigned = "unassigned"
)

const (
	LossBucketNone = "none"
	LossBucketLow  = "low"
	LossBucketMid  = "mid"
	LossBucketHigh = "high"
	LossBucketVIP  = "vip"
)

const (
	RunSourceCSV         = "csv"
	RunSourceDemo        = "demo"
	RunSourceBillmanager = "billmanager"
)

const (
	RunStatusCompleted       = "completed"
	RunStatusRejected        = "rejected"
	RunStatusAwaitingConfirm = "awaiting_confirm"
)

const (
	ActionStatusContacted = "contacted"
	ActionStatusSkipped   = "skipped"
	ActionStatusUndone    = "undone"
)

const (
	ContactStatusContacted = "contacted"
	ContactStatusSkipped   = "skipped"
	ContactStatusNone      = "none"
)

const (
	EventTypeRenewed = "renewed"
	EventTypeChurned = "churned"
)

// PriceUnit defines the currency unit used for price and balance columns in CSV.
type PriceUnit string

const (
	PriceUnitRub   PriceUnit = "rub"
	PriceUnitMinor PriceUnit = "minor"
)

// ParsedAccount holds normalized account fields parsed from a CSV snapshot.
type ParsedAccount struct {
	ExternalID   string
	DisplayName  *string
	Email        *string
	BalanceMinor *int64
	Currency     string
	Services     []ParsedService
}

// ParsedService holds normalized service fields parsed from a CSV snapshot.
type ParsedService struct {
	AccountExternalID string
	ExternalID        string
	PlanName          string
	PriceMinor        int64
	PaymentTerm       string
	Status            string
	CreatedAt         *time.Time
	ExpiresAt         time.Time
	AutoProlong       *bool
}

// ParsedSnapshot is the validated output of CSV parsing.
type ParsedSnapshot struct {
	Accounts       []ParsedAccount
	ServicesByID   map[string]ParsedService
	RowCount       int
	Delimiter      rune
	DetectedCP1251 bool
}

// FieldError describes a single CSV validation error without leaking raw cell values (152-FZ).
type FieldError struct {
	Row     int    `json:"row"`
	Field   string `json:"field"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// ValidationError collects structured CSV validation errors without PII.
type ValidationError struct {
	Errors    []FieldError
	Truncated bool
}

func (e *ValidationError) Error() string {
	if e == nil || len(e.Errors) == 0 {
		return "csv validation failed"
	}
	first := e.Errors[0]
	if len(e.Errors) == 1 {
		return fmt.Sprintf("csv validation failed at row %d (%s, %s): %s", first.Row, first.Field, first.Code, first.Message)
	}
	return fmt.Sprintf("csv validation failed with %d errors (first at row %d, %s, %s: %s)", len(e.Errors), first.Row, first.Field, first.Code, first.Message)
}

// RiskFactor explains one scoring signal contribution in Russian.
type RiskFactor struct {
	Code    string
	Points  int
	Message string
}

// ServiceScore holds the scoring breakdown for one service.
type ServiceScore struct {
	Service           ParsedService
	Scorable          bool
	Score             int
	ExpectedLossMinor int64
	Mitigation        float64
	Factors           []RiskFactor
	Notes             []string
}

// AccountScore holds the aggregated risk score and expected loss for an account.
type AccountScore struct {
	AccountExternalID string
	ScoreStatus       string
	RiskScore         *int
	ExpectedLossMinor *int64
	LossBucket        string
	RiskReason        string
	TopFactors        []RiskFactor
	Services          []ServiceScore
}

// ExpectedLossValue returns ExpectedLossMinor or 0 when nil (no_score).
func (a AccountScore) ExpectedLossValue() int64 {
	if a.ExpectedLossMinor == nil {
		return 0
	}
	return *a.ExpectedLossMinor
}

// LossBucketPtr returns nil for LossBucketNone/empty, or pointer to the bucket name.
func (a AccountScore) LossBucketPtr() *string {
	if a.LossBucket == "" || a.LossBucket == LossBucketNone {
		return nil
	}
	v := a.LossBucket
	return &v
}

// IsScorableServiceStatus reports whether a service status participates in risk scoring.
func IsScorableServiceStatus(status string) bool {
	return status == ServiceStatusActive || status == ServiceStatusSuspended
}

// FormatUTC formats a timestamp in canonical lexicographically sortable UTC RFC3339 format.
func FormatUTC(t time.Time) string {
	return t.UTC().Truncate(time.Second).Format(time.RFC3339)
}

// ParseUTC parses a canonical UTC RFC3339 timestamp stored in SQLite.
func ParseUTC(s string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}, err
	}
	return t.UTC(), nil
}

// FormatMoneyMinor formats minor currency units using integer math only (e.g., 500000 -> "5 000,00 ₽").
func FormatMoneyMinor(minor int64, currency string) string {
	neg := minor < 0
	var abs uint64
	if neg {
		// Handle math.MinInt64 safely.
		abs = uint64(-(minor + 1)) + 1
	} else {
		abs = uint64(minor)
	}

	whole := abs / 100
	frac := abs % 100

	wholeStr := strconv.FormatUint(whole, 10)
	var b strings.Builder
	if neg {
		b.WriteByte('-')
	}
	rem := len(wholeStr) % 3
	if rem > 0 {
		b.WriteString(wholeStr[:rem])
		if rem < len(wholeStr) {
			b.WriteByte(' ')
		}
	}
	for i := rem; i < len(wholeStr); i += 3 {
		if i > rem {
			b.WriteByte(' ')
		}
		b.WriteString(wholeStr[i : i+3])
	}

	b.WriteByte(',')
	if frac < 10 {
		b.WriteByte('0')
	}
	b.WriteString(strconv.FormatUint(frac, 10))

	symbol := "₽"
	if currency != "" && strings.ToUpper(currency) != DefaultCurrency {
		symbol = strings.ToUpper(currency)
	}
	b.WriteByte(' ')
	b.WriteString(symbol)
	return b.String()
}
