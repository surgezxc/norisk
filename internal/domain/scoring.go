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

	probMidpoint        = 85.0
	probSteepness       = 16.0
	probFloor           = 0.01
	probCeiling         = 0.70
	autoProlongDiscount = 0.40

	limitedDataExpiryWeight = 0.78
	limitedDataTenureWeight = 0.05

	histAutoProlongOffDelta = 12
	histPriceDropDelta      = 8
	histRecentChurnDelta    = 10
	histLoyalRenewDelta     = -10

	dueHorizonDays = 14.0
)

var builtinPresets = map[ScoringPreset]ScoringWeights{
	PresetBalanced: {
		ExpiryPressure: 0.42,
		FundsGap:       0.23,
		StatusPressure: 0.15,
		AutorenewOff:   0.10,
		ServiceTenure:  0.05,
		AutoOffShare:   0.05,
	},
	PresetMoney: {
		ExpiryPressure: 0.30,
		FundsGap:       0.43,
		StatusPressure: 0.12,
		AutorenewOff:   0.08,
		ServiceTenure:  0.02,
		AutoOffShare:   0.05,
	},
	PresetUrgency: {
		ExpiryPressure: 0.56,
		FundsGap:       0.17,
		StatusPressure: 0.10,
		AutorenewOff:   0.09,
		ServiceTenure:  0.03,
		AutoOffShare:   0.05,
	},
	PresetStatus: {
		ExpiryPressure: 0.28,
		FundsGap:       0.17,
		StatusPressure: 0.33,
		AutorenewOff:   0.12,
		ServiceTenure:  0.05,
		AutoOffShare:   0.05,
	},
}

// ParseScoringPreset validates and normalizes a scoring preset name.
func ParseScoringPreset(raw string) (ScoringPreset, error) {
	p := ScoringPreset(strings.ToLower(strings.TrimSpace(raw)))
	if p == "" {
		return PresetBalanced, nil
	}
	if _, ok := builtinPresets[p]; !ok {
		return "", fmt.Errorf("unknown scoring preset %q (allowed: balanced, money, urgency, status)", raw)
	}
	return p, nil
}

// WeightsForPreset returns the scoring weights for a built-in preset (defaults to balanced).
func WeightsForPreset(preset ScoringPreset) ScoringWeights {
	if w, ok := builtinPresets[preset]; ok {
		return w
	}
	return builtinPresets[PresetBalanced]
}

// DefaultScoringWeights returns the balanced v2 weights.
func DefaultScoringWeights() ScoringWeights {
	return builtinPresets[PresetBalanced]
}

// ChurnProbability maps a 0..100 risk score to a calibrated sigmoid probability in [0.01, 0.70].
func ChurnProbability(score int) float64 {
	z := (float64(score) - probMidpoint) / probSteepness
	var raw float64
	if z >= 0 {
		raw = 1.0 / (1.0 + math.Exp(-z))
	} else {
		expZ := math.Exp(z)
		raw = expZ / (1.0 + expZ)
	}
	if raw < probFloor {
		return probFloor
	}
	if raw > probCeiling {
		return probCeiling
	}
	return raw
}

// MonthlyPriceMinor converts a service payment in minor units to its monthly equivalent (MRR)
// using exact integer math with half-away-from-zero rounding and overflow protection.
func MonthlyPriceMinor(priceMinor int64, paymentTerm string) int64 {
	if priceMinor <= 0 {
		return 0
	}
	switch paymentTerm {
	case PaymentTermQuarter:
		return mulDivRoundHalfAway(priceMinor, 1, 3)
	case PaymentTermHalfYear:
		return mulDivRoundHalfAway(priceMinor, 1, 6)
	case PaymentTermYear:
		return mulDivRoundHalfAway(priceMinor, 1, 12)
	case PaymentTermWeek:
		return mulDivRoundHalfAway(priceMinor, 30, 7)
	case PaymentTermDay:
		return safeMulInt64(priceMinor, 30)
	case PaymentTermHour:
		return safeMulInt64(priceMinor, 720)
	default: // month, other, ""
		return priceMinor
	}
}

func mulDivRoundHalfAway(v, mul, div int64) int64 {
	num := new(big.Int).Mul(big.NewInt(v), big.NewInt(mul))
	den := big.NewInt(div)
	twoNum := new(big.Int).Lsh(num, 1)
	twoNum.Add(twoNum, den)
	twoDen := new(big.Int).Lsh(den, 1)
	res := new(big.Int).Quo(twoNum, twoDen)
	if !res.IsInt64() {
		return math.MaxInt64
	}
	return res.Int64()
}

func safeMulInt64(a, b int64) int64 {
	if a <= 0 || b <= 0 {
		return 0
	}
	if a > math.MaxInt64/b {
		return math.MaxInt64
	}
	return a * b
}

// ScoreService calculates v2 risk score, MRR expected loss, and factors for a single service.
func ScoreService(svc ParsedService, balanceMinor *int64, asOf time.Time) ServiceScore {
	return ScoreServiceWithWeights(svc, balanceMinor, asOf, DefaultScoringWeights(), nil)
}

// ScoreServiceWithWeights calculates v2 risk score using explicit weights and optional account-level autoOffShare.
func ScoreServiceWithWeights(svc ParsedService, balanceMinor *int64, asOf time.Time, weights ScoringWeights, autoOffShare *float64) ServiceScore {
	res := scoreServiceCore(svc, balanceMinor, nil, asOf, weights, autoOffShare, nil)
	if !res.Scorable {
		return res
	}
	res.MonthlyPriceMinor = MonthlyPriceMinor(svc.PriceMinor, svc.PaymentTerm)
	res.ExpectedLossMinor = computeExpectedLossMinor(res.MonthlyPriceMinor, res.Score)
	return res
}

type factorSample struct {
	code    string
	weight  float64
	value   float64
	message string
}

func totalModelWeight(weights ScoringWeights, includeAutoOffShare bool) float64 {
	total := 0.0
	for _, w := range []float64{
		weights.ExpiryPressure,
		weights.FundsGap,
		weights.StatusPressure,
		weights.AutorenewOff,
		weights.ServiceTenure,
	} {
		if w > 0 {
			total += w
		}
	}
	if includeAutoOffShare && weights.AutoOffShare > 0 {
		total += weights.AutoOffShare
	}
	return total
}

func scoreServiceCore(
	svc ParsedService,
	balanceMinor *int64,
	duePriceMinor *int64,
	asOf time.Time,
	weights ScoringWeights,
	autoOffShare *float64,
	hist *AccountHistory,
) ServiceScore {
	res := ServiceScore{Service: svc}
	if !IsScorableServiceStatus(svc.Status) {
		return res
	}
	res.Scorable = true

	asOfUTC := asOf.UTC()
	expUTC := svc.ExpiresAt.UTC()
	daysExact := expUTC.Sub(asOfUTC).Hours() / 24.0
	daysFloored := floorDays(expUTC.Sub(asOfUTC))
	sameUTCDate := expUTC.Format("2006-01-02") == asOfUTC.Format("2006-01-02")

	effectiveDue := svc.PriceMinor
	if duePriceMinor != nil {
		effectiveDue = *duePriceMinor
	}

	// 2. status_pressure + stale_status detector (24h grace window for date-only exports)
	stale := expUTC.Add(24 * time.Hour).Before(asOfUTC)
	floor := 0
	statusVal := 0.0
	statusMsg := ""
	switch {
	case stale:
		statusVal = 1.0
		floor = SuspendedScoreFloor
		statusMsg = "срок истёк, статус не обновлён"
	case svc.Status == ServiceStatusSuspended:
		statusVal = 0.70
		floor = SuspendedScoreFloor
		statusMsg = "услуга приостановлена"
	}

	// Expiry pressure adapted for payment_term.
	expVal := expiryPressureValueForTerm(daysExact, svc.PaymentTerm)
	expMsg := formatExpiryMessage(daysFloored, sameUTCDate)

	// Limited-data mode ("Только сроки и статусы"): both balance and auto_prolong are NULL.
	limitedMode := balanceMinor == nil && svc.AutoProlong == nil
	res.LimitedDataMode = limitedMode

	var rawScore float64
	if limitedMode {
		res.Notes = append(res.Notes, "баланс неизвестен", "автопродление неизвестно")
		contrib := limitedDataExpiryWeight * expVal
		rawScore += contrib
		pts := int(math.Round(contrib * 100.0))
		if pts > 0 && expMsg != "" {
			res.Factors = append(res.Factors, RiskFactor{
				Code:    "days_to_expiry",
				Points:  pts,
				Message: expMsg,
			})
		}
		if statusVal > 0 && statusMsg != "" {
			stPts := int(math.Round(weights.StatusPressure * statusVal * 100.0))
			if stPts > 0 {
				res.Factors = append(res.Factors, RiskFactor{
					Code:    "status",
					Points:  stPts,
					Message: statusMsg,
				})
			}
		}
		if svc.CreatedAt != nil {
			ageDays := asOfUTC.Sub(svc.CreatedAt.UTC()).Hours() / 24.0
			tenVal := tenurePressureValue(ageDays)
			if tenVal > 0 {
				tenContrib := limitedDataTenureWeight * tenVal
				rawScore += tenContrib
				tenPts := int(math.Round(tenContrib * 100.0))
				if tenPts > 0 {
					res.Factors = append(res.Factors, RiskFactor{
						Code:    "service_tenure",
						Points:  tenPts,
						Message: fmt.Sprintf("новая услуга (%d дн.)", maxInt(0, floorDays(asOfUTC.Sub(svc.CreatedAt.UTC())))),
					})
				}
			}
		}
		rawScore *= 100.0
	} else {
		samples := make([]factorSample, 0, 6)

		if svc.AutoProlong != nil && *svc.AutoProlong && balanceMinor != nil && *balanceMinor >= effectiveDue {
			expVal *= autoProlongDiscount
			expMsg += ", автопродление включено"
		}
		samples = append(samples, factorSample{
			code:    "days_to_expiry",
			weight:  weights.ExpiryPressure,
			value:   expVal,
			message: expMsg,
		})

		samples = append(samples, factorSample{
			code:    "status",
			weight:  weights.StatusPressure,
			value:   statusVal,
			message: statusMsg,
		})

		if balanceMinor == nil {
			res.Notes = append(res.Notes, "баланс неизвестен")
		} else if effectiveDue > 0 {
			fgVal, fgMsg := fundsGapValue(effectiveDue, *balanceMinor)
			samples = append(samples, factorSample{
				code:    "balance_coverage",
				weight:  weights.FundsGap,
				value:   fgVal,
				message: fgMsg,
			})
		}

		if svc.AutoProlong == nil {
			res.Notes = append(res.Notes, "автопродление неизвестно")
		} else {
			autoVal := 0.0
			autoMsg := ""
			if !*svc.AutoProlong {
				autoVal = 1.0
				autoMsg = "автопродление отключено"
			}
			samples = append(samples, factorSample{
				code:    "auto_prolong",
				weight:  weights.AutorenewOff,
				value:   autoVal,
				message: autoMsg,
			})
		}

		if svc.CreatedAt != nil {
			ageDays := asOfUTC.Sub(svc.CreatedAt.UTC()).Hours() / 24.0
			tenVal := tenurePressureValue(ageDays)
			tenMsg := ""
			if tenVal > 0 {
				tenMsg = fmt.Sprintf("новая услуга (%d дн.)", maxInt(0, floorDays(asOfUTC.Sub(svc.CreatedAt.UTC()))))
			}
			samples = append(samples, factorSample{
				code:    "service_tenure",
				weight:  weights.ServiceTenure,
				value:   tenVal,
				message: tenMsg,
			})
		}

		includeAutoOff := autoOffShare != nil && weights.AutoOffShare > 0
		if includeAutoOff {
			samples = append(samples, factorSample{
				code:    "auto_off_share",
				weight:  weights.AutoOffShare,
				value:   clampFloat(*autoOffShare, 0, 1),
				message: fmt.Sprintf("без автопродления %d%% услуг", int(math.Round(*autoOffShare*100))),
			})
		}

		// When auto_off_share is absent (single-service account), exclude its weight from the denominator
		// so single-service customers are not penalized compared to multi-service ones.
		totalWeight := totalModelWeight(weights, includeAutoOff)
		if totalWeight > 0 {
			for _, s := range samples {
				if s.weight <= 0 || s.value <= 0 {
					continue
				}
				contrib := (s.weight / totalWeight) * s.value
				rawScore += contrib
				pts := int(math.Round(contrib * 100.0))
				if pts > 0 && s.message != "" {
					res.Factors = append(res.Factors, RiskFactor{
						Code:    s.code,
						Points:  pts,
						Message: s.message,
					})
				}
			}
			rawScore *= 100.0
		}
	}

	// Cross-snapshot dynamic signals (v2).
	histDelta := 0
	if hist != nil {
		if svc.AutoProlong != nil && !*svc.AutoProlong && hist.PrevAutoProlong != nil {
			if prevAuto, ok := hist.PrevAutoProlong[svc.ExternalID]; ok && prevAuto {
				histDelta += histAutoProlongOffDelta
				res.Factors = append(res.Factors, RiskFactor{
					Code:    "auto_prolong_turned_off",
					Points:  histAutoProlongOffDelta,
					Message: "автопродление недавно отключено",
				})
			}
		}
		if hist.PrevPriceMinor != nil {
			if prevPrice, ok := hist.PrevPriceMinor[svc.ExternalID]; ok && prevPrice > 0 && svc.PriceMinor < prevPrice {
				histDelta += histPriceDropDelta
				res.Factors = append(res.Factors, RiskFactor{
					Code:    "price_downgrade",
					Points:  histPriceDropDelta,
					Message: "снижена стоимость тарифа",
				})
			}
		}
		if hist.RecentChurnedServices60d > 0 {
			histDelta += histRecentChurnDelta
			res.Factors = append(res.Factors, RiskFactor{
				Code:    "recent_partial_churn",
				Points:  histRecentChurnDelta,
				Message: "недавно отключил другую услугу",
			})
		} else if hist.RecentRenewedServices120d >= 3 {
			histDelta += histLoyalRenewDelta
			res.Factors = append(res.Factors, RiskFactor{
				Code:    "loyal_renewal_history",
				Points:  histLoyalRenewDelta,
				Message: "регулярно продлевает услуги",
			})
		}
	}

	score := int(math.Round(rawScore)) + histDelta
	if score < floor {
		score = floor
	}
	if score > 100 {
		score = 100
	}
	res.Score = score

	sortRiskFactors(res.Factors)
	return res
}

// ScoreAccount aggregates service scores into the account-level score, MRR expected loss, loss bucket, and top factors.
func ScoreAccount(acc ParsedAccount, services []ParsedService, asOf time.Time) AccountScore {
	return ScoreAccountWithPreset(acc, services, asOf, PresetBalanced)
}

// ScoreAccountWithPreset aggregates service scores using the specified weight preset (without history).
func ScoreAccountWithPreset(acc ParsedAccount, services []ParsedService, asOf time.Time, preset ScoringPreset) AccountScore {
	return ScoreAccountWithHistory(acc, services, asOf, preset, nil)
}

// ScoreAccountWithHistory aggregates service scores with optional cross-snapshot AccountHistory signals.
func ScoreAccountWithHistory(acc ParsedAccount, services []ParsedService, asOf time.Time, preset ScoringPreset, hist *AccountHistory) AccountScore {
	return scoreAccountCore(acc, services, asOf, WeightsForPreset(preset), hist)
}

// ScoreAccountWithWeights aggregates service scores using explicit weights.
func ScoreAccountWithWeights(acc ParsedAccount, services []ParsedService, asOf time.Time, weights ScoringWeights) AccountScore {
	return scoreAccountCore(acc, services, asOf, weights, nil)
}

func scoreAccountCore(acc ParsedAccount, services []ParsedService, asOf time.Time, weights ScoringWeights, hist *AccountHistory) AccountScore {
	out := AccountScore{
		AccountExternalID: acc.ExternalID,
		Services:          make([]ServiceScore, 0, len(services)),
	}

	asOfUTC := asOf.UTC()
	knownAutoCount := 0
	autoOffCount := 0
	type svcDueInfo struct {
		days  float64
		price int64
	}
	dueInfos := make([]svcDueInfo, 0, len(services))

	for _, svc := range services {
		if !IsScorableServiceStatus(svc.Status) {
			continue
		}
		days := svc.ExpiresAt.UTC().Sub(asOfUTC).Hours() / 24.0
		dueInfos = append(dueInfos, svcDueInfo{days: days, price: svc.PriceMinor})
		if svc.AutoProlong != nil {
			knownAutoCount++
			if !*svc.AutoProlong {
				autoOffCount++
			}
		}
	}

	var autoOffShare *float64
	if knownAutoCount > 0 {
		v := float64(autoOffCount) / float64(knownAutoCount)
		autoOffShare = &v
	}

	scorableCount := 0
	paidScorableCount := 0
	limitedCount := 0
	maxPaidScore := 0
	atRiskPaidCount := 0
	var totalLoss int64
	var nearestPayment int64

	for _, svc := range services {
		var otherAutoOffShare *float64
		if weights.AutoOffShare > 0 && knownAutoCount > 1 {
			otherKnown := knownAutoCount
			otherOff := autoOffCount
			if svc.AutoProlong != nil {
				otherKnown--
				if !*svc.AutoProlong {
					otherOff--
				}
			}
			if otherKnown > 0 {
				v := float64(otherOff) / float64(otherKnown)
				otherAutoOffShare = &v
			}
		} else if weights.AutoOffShare > 0 && svc.AutoProlong == nil && autoOffShare != nil {
			otherAutoOffShare = autoOffShare
		}

		// Compute due pool only for services expiring within max(14 days, days_of_this_service).
		daysS := svc.ExpiresAt.UTC().Sub(asOfUTC).Hours() / 24.0
		horizon := math.Max(dueHorizonDays, daysS)
		var duePrice int64
		for _, di := range dueInfos {
			if di.days <= horizon {
				duePrice += di.price
			}
		}

		ss := scoreServiceCore(svc, acc.BalanceMinor, &duePrice, asOfUTC, weights, otherAutoOffShare, hist)
		if ss.Scorable {
			ss.MonthlyPriceMinor = MonthlyPriceMinor(svc.PriceMinor, svc.PaymentTerm)
			ss.ExpectedLossMinor = computeExpectedLossMinor(ss.MonthlyPriceMinor, ss.Score)
			scorableCount++
			if ss.LimitedDataMode {
				limitedCount++
			}
			nearestPayment = safeAddInt64(nearestPayment, svc.PriceMinor)
			totalLoss = safeAddInt64(totalLoss, ss.ExpectedLossMinor)

			// Free services (price_minor == 0) must not inflate risk_score or trigger HighRiskThreshold.
			if svc.PriceMinor > 0 {
				paidScorableCount++
				if ss.Score > maxPaidScore {
					maxPaidScore = ss.Score
				}
				if ss.Score >= AtRiskServiceThreshold {
					atRiskPaidCount++
				}
			}
		}
		out.Services = append(out.Services, ss)
	}

	if scorableCount == 0 {
		out.ScoreStatus = ScoreStatusNoScore
		out.RiskScore = nil
		out.ExpectedLossMinor = nil
		out.NearestPaymentMinor = nil
		out.LossBucket = LossBucketNone
		out.RiskReason = "Нет активных или приостановленных услуг"
		return out
	}

	out.LimitedDataMode = limitedCount == scorableCount

	if paidScorableCount == 0 {
		zero := 0
		zeroLoss := int64(0)
		out.ScoreStatus = ScoreStatusScored
		out.RiskScore = &zero
		out.ExpectedLossMinor = &zeroLoss
		out.NearestPaymentMinor = &nearestPayment
		out.LossBucket = LossBucketNone
		out.RiskReason = "Только бесплатные услуги"
		return out
	}

	bonus := 0
	if atRiskPaidCount > 1 {
		bonus = 4 * (atRiskPaidCount - 1)
	}
	riskScore := maxPaidScore + bonus
	if riskScore > 100 {
		riskScore = 100
	}

	out.ScoreStatus = ScoreStatusScored
	out.RiskScore = &riskScore
	out.ExpectedLossMinor = &totalLoss
	out.NearestPaymentMinor = &nearestPayment
	out.LossBucket = LossBucketForAccount(out.RiskScore, out.ExpectedLossMinor)
	out.TopFactors, out.RiskReason = buildAccountRiskSummary(out.Services, atRiskPaidCount)
	return out
}

func safeAddInt64(a, b int64) int64 {
	if b > 0 && a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}

func expiryPressureValueForTerm(days float64, paymentTerm string) float64 {
	switch paymentTerm {
	case PaymentTermQuarter:
		switch {
		case days <= 2.0:
			return 1.00
		case days <= 7.0:
			return 1.00 - (days-2.0)*(0.15/5.0)
		case days <= 14.0:
			return 0.85 - (days-7.0)*(0.20/7.0)
		case days <= 30.0:
			return 0.65 - (days-14.0)*(0.27/16.0)
		case days <= 60.0:
			return 0.38 - (days-30.0)*(0.23/30.0)
		case days <= 90.0:
			return 0.15 - (days-60.0)*(0.10/30.0)
		default:
			return 0.05
		}
	case PaymentTermHalfYear, PaymentTermYear:
		switch {
		case days <= 3.0:
			return 1.00
		case days <= 14.0:
			return 1.00 - (days-3.0)*(0.18/11.0)
		case days <= 30.0:
			return 0.82 - (days-14.0)*(0.22/16.0)
		case days <= 60.0:
			return 0.60 - (days-30.0)*(0.28/30.0)
		case days <= 90.0:
			return 0.32 - (days-60.0)*(0.20/30.0)
		default:
			return 0.05
		}
	case PaymentTermWeek:
		switch {
		case days <= 0.5:
			return 1.00
		case days <= 1.5:
			return 1.00 - (days-0.5)*0.25
		case days <= 3.0:
			return 0.75 - (days-1.5)*(0.35/1.5)
		case days <= 7.0:
			return 0.40 - (days-3.0)*(0.30/4.0)
		default:
			return 0.05
		}
	case PaymentTermDay, PaymentTermHour:
		switch {
		case days <= 0.0:
			return 0.90
		case days <= 0.5:
			return 0.55
		case days <= 1.5:
			return 0.25
		default:
			return 0.05
		}
	default: // month, other, ""
		return expiryPressureValue(days)
	}
}

func expiryPressureValue(days float64) float64 {
	switch {
	case days <= 1.0:
		return 1.00
	case days <= 3.0:
		return 1.00 - (days-1.0)*(0.10/2.0)
	case days <= 7.0:
		return 0.90 - (days-3.0)*(0.18/4.0)
	case days <= 14.0:
		return 0.72 - (days-7.0)*(0.24/7.0)
	case days <= 30.0:
		return 0.48 - (days-14.0)*(0.26/16.0)
	case days <= 60.0:
		return 0.22 - (days-30.0)*(0.17/30.0)
	default:
		return 0.05
	}
}

func formatExpiryMessage(days int, sameUTCDate bool) string {
	switch {
	case sameUTCDate || days == 0:
		return "услуга истекает сегодня"
	case days < 0:
		return fmt.Sprintf("услуга просрочена на %d дн.", -days)
	default:
		return fmt.Sprintf("до окончания услуги %d дн.", days)
	}
}

func fundsGapValue(priceMinor, balanceMinor int64) (float64, string) {
	if balanceMinor < 0 {
		return 1.0, "отрицательный баланс"
	}
	if balanceMinor == 0 {
		return 1.0, "недостаточно средств на балансе"
	}
	if balanceMinor < priceMinor {
		ratio := float64(balanceMinor) / float64(priceMinor)
		return 0.70 + 0.30*(1.0-ratio), "баланс покрывает платёж частично"
	}
	reserve := 0.30 * (1.0 - float64(balanceMinor)/(3.0*float64(priceMinor)))
	if reserve <= 0 {
		return 0.0, ""
	}
	return reserve, "небольшой запас баланса"
}

func tenurePressureValue(ageDays float64) float64 {
	if ageDays < 7.0 {
		return 1.0
	}
	if ageDays < 90.0 {
		return 1.0 - (ageDays-7.0)/83.0
	}
	return 0.0
}

// LossBucketForLoss returns the stratification bucket for an expected loss (MRR) in minor units.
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
	byCode := make(map[string]RiskFactor)
	notesSet := make(map[string]struct{})
	var notes []string

	for _, ss := range scoredServices {
		if !ss.Scorable || ss.Service.PriceMinor == 0 {
			continue
		}
		for _, f := range ss.Factors {
			prev, exists := byCode[f.Code]
			if !exists || absInt(f.Points) > absInt(prev.Points) {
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

func clampFloat(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

func computeExpectedLossMinor(monthlyPriceMinor int64, score int) int64 {
	if monthlyPriceMinor <= 0 {
		return 0
	}
	p := ChurnProbability(score)
	loss := float64(monthlyPriceMinor) * p
	if loss <= 0 {
		return 0
	}
	if loss >= float64(math.MaxInt64) {
		return math.MaxInt64
	}
	return int64(math.Round(loss))
}
