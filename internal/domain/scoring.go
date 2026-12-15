package domain

import (
	"fmt"
	"math"
	"math/big"
	"sort"
	"strings"
	"time"
)

const (
	lossBucketMidMin  int64 = 100_000   // 1 000,00 ₽
	lossBucketHighMin int64 = 500_000   // 5 000,00 ₽
	lossBucketVIPMin  int64 = 2_000_000 // 20 000,00 ₽

	tenureShortDays = 60
)

// ScoreService calculates v0 risk score, expected loss, and factors for a single service.
func ScoreService(svc ParsedService, balanceMinor *int64, asOf time.Time) ServiceScore {
	res := ServiceScore{Service: svc}
	if !IsScorableServiceStatus(svc.Status) {
		return res
	}
	res.Scorable = true
	asOfUTC := asOf.UTC()
	expUTC := svc.ExpiresAt.UTC()

	sum := 0

	// 1. days_to_expiry (max +40)
	days := floorDays(expUTC.Sub(asOfUTC))
	var expPts int
	switch {
	case days <= 3:
		expPts = 40
	case days <= 7:
		expPts = 28
	case days <= 14:
		expPts = 16
	default:
		expPts = 0
	}
	if expPts > 0 {
		sum += expPts
		var msg string
		switch {
		case days < 0:
			msg = fmt.Sprintf("услуга просрочена на %d дн.", -days)
		case days == 0:
			msg = "услуга истекает сегодня"
		default:
			msg = fmt.Sprintf("до окончания услуги %d дн.", days)
		}
		res.Factors = append(res.Factors, RiskFactor{
			Code:    "days_to_expiry",
			Points:  expPts,
			Message: msg,
		})
	}

	// 2. status (max +25, suspended floor = 70)
	floor := 0
	if svc.Status == ServiceStatusSuspended {
		sum += 25
		floor = SuspendedScoreFloor
		res.Factors = append(res.Factors, RiskFactor{
			Code:    "status",
			Points:  25,
			Message: "услуга приостановлена",
		})
	}

	// 3. balance_coverage (max +20, exact integer arithmetic via big.Int)
	if balanceMinor == nil {
		res.Notes = append(res.Notes, "баланс неизвестен")
	} else if svc.PriceMinor > 0 {
		balPts := computeBalancePoints(svc.PriceMinor, balanceMinor)
		if balPts > 0 {
			sum += balPts
			msg := "баланс покрывает платёж частично"
			if *balanceMinor <= 0 {
				msg = "недостаточно средств на балансе"
			}
			res.Factors = append(res.Factors, RiskFactor{
				Code:    "balance_coverage",
				Points:  balPts,
				Message: msg,
			})
		}
	}

	// 4. auto_prolong (max +10)
	if svc.AutoProlong == nil {
		res.Notes = append(res.Notes, "автопродление неизвестно")
	} else if !*svc.AutoProlong {
		sum += 10
		res.Factors = append(res.Factors, RiskFactor{
			Code:    "auto_prolong",
			Points:  10,
			Message: "автопродление отключено",
		})
	}

	// 5. service_tenure (max +5)
	if svc.CreatedAt != nil && asOfUTC.Sub(svc.CreatedAt.UTC()) < tenureShortDays*24*time.Hour {
		sum += 5
		res.Factors = append(res.Factors, RiskFactor{
			Code:    "service_tenure",
			Points:  5,
			Message: "новая услуга (< 60 дн.)",
		})
	}

	score := sum
	if score < floor {
		score = floor
	}
	if score > 100 {
		score = 100
	}
	res.Score = score

	mitigation := 0.0
	if balanceMinor != nil && svc.PriceMinor > 0 {
		clampedBal := clampInt64(*balanceMinor, 0, svc.PriceMinor)
		mitigation = float64(clampedBal) / (2.0 * float64(svc.PriceMinor))
	}
	res.Mitigation = mitigation

	res.ExpectedLossMinor = computeExpectedLossMinor(svc.PriceMinor, score, balanceMinor)

	sortRiskFactors(res.Factors)
	return res
}

// ScoreAccount aggregates service scores into the account-level score, expected loss, loss bucket, and top factors.
func ScoreAccount(acc ParsedAccount, services []ParsedService, asOf time.Time) AccountScore {
	out := AccountScore{
		AccountExternalID: acc.ExternalID,
		Services:          make([]ServiceScore, 0, len(services)),
	}

	scorableCount := 0
	maxServiceScore := 0
	atRiskCount := 0
	var totalLoss int64

	for _, svc := range services {
		ss := ScoreService(svc, acc.BalanceMinor, asOf)
		out.Services = append(out.Services, ss)
		if !ss.Scorable {
			continue
		}
		scorableCount++
		if ss.Score > maxServiceScore {
			maxServiceScore = ss.Score
		}
		if ss.Score >= AtRiskServiceThreshold {
			atRiskCount++
		}
		if ss.ExpectedLossMinor > math.MaxInt64-totalLoss {
			totalLoss = math.MaxInt64
		} else {
			totalLoss += ss.ExpectedLossMinor
		}
	}

	if scorableCount == 0 {
		out.ScoreStatus = ScoreStatusNoScore
		out.RiskScore = nil
		out.ExpectedLossMinor = nil
		out.LossBucket = LossBucketNone
		out.RiskReason = "Нет активных или приостановленных услуг"
		return out
	}

	bonus := 0
	if atRiskCount > 1 {
		bonus = 4 * (atRiskCount - 1)
	}
	riskScore := maxServiceScore + bonus
	if riskScore > 100 {
		riskScore = 100
	}

	out.ScoreStatus = ScoreStatusScored
	out.RiskScore = &riskScore
	out.ExpectedLossMinor = &totalLoss
	out.LossBucket = LossBucketForAccount(out.RiskScore, out.ExpectedLossMinor)
	out.TopFactors, out.RiskReason = buildAccountRiskSummary(out.Services, atRiskCount)
	return out
}

// LossBucketForLoss returns the stratification bucket for an expected loss in minor units.
func LossBucketForLoss(expectedLossMinor int64) string {
	switch {
	case expectedLossMinor < lossBucketMidMin:
		return LossBucketLow
	case expectedLossMinor < lossBucketHighMin:
		return LossBucketMid
	case expectedLossMinor < lossBucketVIPMin:
		return LossBucketHigh
	default:
		return LossBucketVIP
	}
}

// LossBucketForAccount returns the stratification bucket if score >= 70, otherwise LossBucketNone.
func LossBucketForAccount(riskScore *int, expectedLossMinor *int64) string {
	if riskScore == nil || expectedLossMinor == nil || *riskScore < HighRiskThreshold {
		return LossBucketNone
	}
	return LossBucketForLoss(*expectedLossMinor)
}

func buildAccountRiskSummary(scoredServices []ServiceScore, atRiskCount int) ([]RiskFactor, string) {
	// Aggregate strongest occurrence per factor code across scorable services.
	byCode := make(map[string]RiskFactor)
	notesSet := make(map[string]struct{})
	var notes []string

	for _, ss := range scoredServices {
		if !ss.Scorable {
			continue
		}
		for _, f := range ss.Factors {
			prev, exists := byCode[f.Code]
			if !exists || f.Points > prev.Points {
				byCode[f.Code] = f
			}
		}
		for _, n := range ss.Notes {
			if _, ok := notesSet[n]; !ok {
				notesSet[n] = struct{}{}
				notes = append(notes, n)
			}
		}
	}

	if atRiskCount > 1 {
		byCode["multi_service"] = RiskFactor{
			Code:    "multi_service",
			Points:  4 * (atRiskCount - 1),
			Message: fmt.Sprintf("под риском %d услуг", atRiskCount),
		}
	}

	factors := make([]RiskFactor, 0, len(byCode))
	for _, f := range byCode {
		factors = append(factors, f)
	}
	sortRiskFactors(factors)
	if len(factors) > 3 {
		factors = factors[:3]
	}

	parts := make([]string, 0, len(factors)+len(notes))
	for _, f := range factors {
		parts = append(parts, f.Message)
	}
	if len(parts) == 0 {
		parts = append(parts, "низкий риск оттока")
	}
	sort.Strings(notes)
	parts = append(parts, notes...)

	return factors, strings.Join(parts, "; ")
}

func sortRiskFactors(factors []RiskFactor) {
	sort.Slice(factors, func(i, j int) bool {
		if factors[i].Points != factors[j].Points {
			return factors[i].Points > factors[j].Points
		}
		return factors[i].Code < factors[j].Code
	})
}

func floorDays(d time.Duration) int {
	const day = 24 * time.Hour
	q := d / day
	r := d % day
	if r < 0 {
		q--
	}
	return int(q)
}

func clampInt64(v, lo, hi int64) int64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// roundHalfAwayFromZeroBig computes exact half-away-from-zero rounding of num/den for num >= 0, den > 0:
// floor((2*num + den) / (2*den)).
func roundHalfAwayFromZeroBig(num, den *big.Int) *big.Int {
	twoNum := new(big.Int).Lsh(num, 1)
	twoNum.Add(twoNum, den)
	twoDen := new(big.Int).Lsh(den, 1)
	return twoNum.Quo(twoNum, twoDen)
}

func computeBalancePoints(priceMinor int64, balanceMinor *int64) int {
	if balanceMinor == nil || priceMinor <= 0 {
		return 0
	}
	clamped := clampInt64(*balanceMinor, 0, priceMinor)
	deficit := priceMinor - clamped
	if deficit <= 0 {
		return 0
	}
	num := new(big.Int).Mul(big.NewInt(deficit), big.NewInt(20))
	den := big.NewInt(priceMinor)
	return int(roundHalfAwayFromZeroBig(num, den).Int64())
}

func computeExpectedLossMinor(priceMinor int64, score int, balanceMinor *int64) int64 {
	if priceMinor <= 0 || score <= 0 {
		return 0
	}
	var clamped int64
	if balanceMinor != nil {
		clamped = clampInt64(*balanceMinor, 0, priceMinor)
	}
	// Exact identity: price * (score/100) * (1 - clamped/(2*price)) = score * (2*price - clamped) / 200.
	twoPrice := new(big.Int).Lsh(big.NewInt(priceMinor), 1)
	twoPrice.Sub(twoPrice, big.NewInt(clamped))
	num := twoPrice.Mul(twoPrice, big.NewInt(int64(score)))
	den := big.NewInt(200)
	res := roundHalfAwayFromZeroBig(num, den)
	if res.Sign() <= 0 {
		return 0
	}
	if !res.IsInt64() {
		return math.MaxInt64
	}
	return res.Int64()
}
