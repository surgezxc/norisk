package domain

import (
	"math"
	"strings"
	"testing"
	"time"
)

func TestScoringV2_SigmoidProbabilityAndNoDoubleCounting(t *testing.T) {
	if p := ChurnProbability(0); p != 0.01 {
		t.Fatalf("ChurnProbability(0) = %v, want 0.01 (floor)", p)
	}
	if p := ChurnProbability(85); math.Abs(p-0.5) > 0.0001 {
		t.Fatalf("ChurnProbability(85) = %v, want 0.5", p)
	}
	if p := ChurnProbability(100); math.Abs(p-0.70) > 0.0001 {
		t.Fatalf("ChurnProbability(100) = %v, want 0.70 (ceiling)", p)
	}

	// Zero price: returns 0 without division by zero.
	if got := computeExpectedLossMinor(0, 75); got != 0 {
		t.Fatalf("computeExpectedLossMinor(0, 75) = %d, want 0", got)
	}

	// MaxInt64 price with score=100: bounded below MaxInt64.
	gotMax := computeExpectedLossMinor(math.MaxInt64, 100)
	if gotMax <= 0 || gotMax >= math.MaxInt64 {
		t.Fatalf("computeExpectedLossMinor(MaxInt64, 100) = %d, want in (0, MaxInt64)", gotMax)
	}
}

func TestScoringV2_LimitedDataMode_5RequiredColumns(t *testing.T) {
	asOf := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	makeSvc := func(days int) ParsedService {
		return ParsedService{
			AccountExternalID: "acc_null",
			ExternalID:        "srv_null",
			PriceMinor:        100_000,
			PaymentTerm:       PaymentTermMonth,
			Status:            ServiceStatusActive,
			ExpiresAt:         asOf.Add(time.Duration(days) * 24 * time.Hour),
		}
	}

	ss1 := ScoreService(makeSvc(1), nil, asOf)
	if !ss1.LimitedDataMode || ss1.Score != 78 {
		t.Fatalf("1 day limited mode: limited=%v score=%d, want true / 78", ss1.LimitedDataMode, ss1.Score)
	}
	ss3 := ScoreService(makeSvc(3), nil, asOf)
	if !ss3.LimitedDataMode || ss3.Score != 70 {
		t.Fatalf("3 days limited mode: limited=%v score=%d, want true / 70", ss3.LimitedDataMode, ss3.Score)
	}
	ss5 := ScoreService(makeSvc(5), nil, asOf)
	if !ss5.LimitedDataMode || ss5.Score != 63 {
		t.Fatalf("5 days limited mode: limited=%v score=%d, want true / 63", ss5.LimitedDataMode, ss5.Score)
	}
}

func TestScoringV2_PaymentTermMRRAndDayTariff(t *testing.T) {
	if got := MonthlyPriceMinor(1_200_000, PaymentTermYear); got != 100_000 {
		t.Fatalf("yearly 12000 RUB MRR = %d, want 100000", got)
	}
	if got := MonthlyPriceMinor(800_000, PaymentTermMonth); got != 800_000 {
		t.Fatalf("monthly 8000 RUB MRR = %d, want 800000", got)
	}
	if got := MonthlyPriceMinor(300_000, PaymentTermQuarter); got != 100_000 {
		t.Fatalf("quarterly 3000 RUB MRR = %d, want 100000", got)
	}
	if got := MonthlyPriceMinor(600_000, PaymentTermHalfYear); got != 100_000 {
		t.Fatalf("half-year 6000 RUB MRR = %d, want 100000", got)
	}
	if got := MonthlyPriceMinor(70_000, PaymentTermWeek); got != 300_000 {
		t.Fatalf("weekly 700 RUB MRR = %d, want 300000", got)
	}

	// Daily tariff expiring in 1 day must NOT get expiry_pressure = 1.0.
	asOf := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	daySvc := ParsedService{
		AccountExternalID: "acc_day",
		ExternalID:        "srv_day",
		PriceMinor:        10_000,
		PaymentTerm:       PaymentTermDay,
		Status:            ServiceStatusActive,
		ExpiresAt:         asOf.Add(24 * time.Hour),
	}
	bal := int64(0)
	autoOff := false
	daySvc.AutoProlong = &autoOff
	ssDay := ScoreService(daySvc, &bal, asOf)
	if ssDay.Score >= HighRiskThreshold {
		t.Fatalf("daily service expiring in 1 day must not be high risk, got %d", ssDay.Score)
	}
}

func TestScoringV2_DueHorizonBalance_DoesNotPenalizeNearService(t *testing.T) {
	asOf := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	bal := int64(2_000_000) // 20 000 ₽
	autoOn := true
	createdOld := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)

	acc := ParsedAccount{ExternalID: "acc_due", BalanceMinor: &bal}
	svcs := []ParsedService{
		{
			AccountExternalID: "acc_due",
			ExternalID:        "srv_ssl",
			PlanName:          "SSL",
			PriceMinor:        50_000, // 500 ₽ due tomorrow
			PaymentTerm:       PaymentTermMonth,
			Status:            ServiceStatusActive,
			CreatedAt:         &createdOld,
			ExpiresAt:         asOf.Add(24 * time.Hour),
			AutoProlong:       &autoOn,
		},
		{
			AccountExternalID: "acc_due",
			ExternalID:        "srv_ded",
			PlanName:          "Dedicated",
			PriceMinor:        5_000_000, // 50 000 ₽ due in 25 days
			PaymentTerm:       PaymentTermMonth,
			Status:            ServiceStatusActive,
			CreatedAt:         &createdOld,
			ExpiresAt:         asOf.Add(25 * 24 * time.Hour),
			AutoProlong:       &autoOn,
		},
	}
	res := ScoreAccount(acc, svcs, asOf)
	// SSL due pool is 500 ₽ <= 20 000 ₽ balance => gets 0.4x auto_prolong discount and stays low risk.
	ssl := res.Services[0]
	if ssl.Score >= AtRiskServiceThreshold {
		t.Fatalf("SSL covered by balance in 14d horizon should stay low risk, got %d (factors=%+v)", ssl.Score, ssl.Factors)
	}
	foundAutoMsg := false
	for _, f := range ssl.Factors {
		if strings.Contains(f.Message, "автопродление включено") {
			foundAutoMsg = true
		}
	}
	if !foundAutoMsg {
		t.Fatalf("expected auto_prolong discount message for SSL, got %+v", ssl.Factors)
	}
}

func TestScoringV2_FreeServiceDoesNotTriggerHighRisk(t *testing.T) {
	asOf := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	bal := int64(0)
	autoOff := false
	acc := ParsedAccount{ExternalID: "acc_free", BalanceMinor: &bal}
	svc := ParsedService{
		AccountExternalID: "acc_free",
		ExternalID:        "srv_free",
		PriceMinor:        0,
		PaymentTerm:       PaymentTermMonth,
		Status:            ServiceStatusSuspended,
		ExpiresAt:         asOf.Add(-48 * time.Hour),
		AutoProlong:       &autoOff,
	}
	res := ScoreAccount(acc, []ParsedService{svc}, asOf)
	if res.ScoreStatus != ScoreStatusScored || res.RiskScore == nil || *res.RiskScore != 0 {
		t.Fatalf("free-only account score = %v (%s), want 0 (scored)", res.RiskScore, res.ScoreStatus)
	}
	if res.ExpectedLossMinor == nil || *res.ExpectedLossMinor != 0 {
		t.Fatalf("free-only account expected loss = %v, want 0", res.ExpectedLossMinor)
	}
}

func TestScoringV2_AccountHistoryDynamics(t *testing.T) {
	asOf := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	bal := int64(0)
	autoOff := false
	createdOld := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)

	acc := ParsedAccount{ExternalID: "acc_hist", BalanceMinor: &bal}
	svc := ParsedService{
		AccountExternalID: "acc_hist",
		ExternalID:        "srv_h1",
		PriceMinor:        400_000,
		PaymentTerm:       PaymentTermMonth,
		Status:            ServiceStatusActive,
		CreatedAt:         &createdOld,
		ExpiresAt:         asOf.Add(10 * 24 * time.Hour),
		AutoProlong:       &autoOff,
	}

	base := ScoreAccountWithHistory(acc, []ParsedService{svc}, asOf, PresetBalanced, nil)

	// auto_prolong turned off (1->0) (+12), price downgrade (+8), recent partial churn (+10) => +30 total.
	histRisky := &AccountHistory{
		PrevAutoProlong:          map[string]bool{"srv_h1": true},
		PrevPriceMinor:           map[string]int64{"srv_h1": 600_000},
		RecentChurnedServices60d: 1,
	}
	risky := ScoreAccountWithHistory(acc, []ParsedService{svc}, asOf, PresetBalanced, histRisky)
	if *risky.RiskScore != *base.RiskScore+30 {
		t.Fatalf("risky history score = %d, want base(%d)+30", *risky.RiskScore, *base.RiskScore)
	}

	// Loyal payer (>= 3 renewed in 120d, 0 churned in 60d) => -10.
	histLoyal := &AccountHistory{
		RecentRenewedServices120d: 3,
	}
	loyal := ScoreAccountWithHistory(acc, []ParsedService{svc}, asOf, PresetBalanced, histLoyal)
	if *loyal.RiskScore != *base.RiskScore-10 {
		t.Fatalf("loyal history score = %d, want base(%d)-10", *loyal.RiskScore, *base.RiskScore)
	}

	// 2 renewals in 120d is NOT yet loyal discount.
	histTwo := &AccountHistory{
		RecentRenewedServices120d: 2,
	}
	two := ScoreAccountWithHistory(acc, []ParsedService{svc}, asOf, PresetBalanced, histTwo)
	if *two.RiskScore != *base.RiskScore {
		t.Fatalf("2 renewals should not trigger loyal discount: got %d, want %d", *two.RiskScore, *base.RiskScore)
	}
}

func TestScoringV2_StaleStatusGraceWindow24Hours(t *testing.T) {
	asOfMidDay := time.Date(2026, 12, 1, 14, 0, 0, 0, time.UTC)
	autoOn := true
	bal := int64(200_000)
	svcToday := ParsedService{
		AccountExternalID: "acc_today",
		ExternalID:        "srv_today",
		PriceMinor:        100_000,
		PaymentTerm:       PaymentTermMonth,
		Status:            ServiceStatusActive,
		ExpiresAt:         time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		AutoProlong:       &autoOn,
	}
	ssToday := ScoreService(svcToday, &bal, asOfMidDay)
	if ssToday.Score >= HighRiskThreshold {
		t.Fatalf("same-day active service with auto_prolong & balance must not be stale/high-risk: got %d", ssToday.Score)
	}
	if len(ssToday.Factors) == 0 || !strings.Contains(ssToday.Factors[0].Message, "услуга истекает сегодня") {
		t.Fatalf("expected 'услуга истекает сегодня' message, got %+v", ssToday.Factors)
	}

	svcOverdue := svcToday
	svcOverdue.ExpiresAt = time.Date(2026, 11, 29, 23, 59, 59, 0, time.UTC)
	ssOverdue := ScoreService(svcOverdue, &bal, asOfMidDay)
	if ssOverdue.Score < HighRiskThreshold {
		t.Fatalf("overdue (>24h) active service must hit stale_status floor >= 70, got %d", ssOverdue.Score)
	}
}

func TestScoringV2_MultiServiceBalanceNotDoubleCounted(t *testing.T) {
	asOf := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	bal := int64(100_000)
	autoOn := true
	createdOld := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)

	acc := ParsedAccount{ExternalID: "acc_multi5", BalanceMinor: &bal}
	svcs := make([]ParsedService, 0, 5)
	for i := 0; i < 5; i++ {
		svcs = append(svcs, ParsedService{
			AccountExternalID: "acc_multi5",
			ExternalID:        "srv_" + string(rune('a'+i)),
			PriceMinor:        100_000,
			PaymentTerm:       PaymentTermMonth,
			Status:            ServiceStatusActive,
			CreatedAt:         &createdOld,
			ExpiresAt:         time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC),
			AutoProlong:       &autoOn,
		})
	}
	res := ScoreAccount(acc, svcs, asOf)
	if res.RiskScore == nil || *res.RiskScore < 65 {
		t.Fatalf("expected elevated/high risk when balance covers only 20%% of 5 services due tomorrow, got %v", res.RiskScore)
	}
}

func TestScoringV2_AutoProlongDiscount_Presets_AndAutoOffShare(t *testing.T) {
	asOf := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	balEnough := int64(100_000)
	autoOn := true
	createdOld := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)

	healthy := ParsedService{
		AccountExternalID: "acc_healthy",
		ExternalID:        "srv_healthy",
		PriceMinor:        100_000,
		PaymentTerm:       PaymentTermMonth,
		Status:            ServiceStatusActive,
		CreatedAt:         &createdOld,
		ExpiresAt:         time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC),
		AutoProlong:       &autoOn,
	}
	ssHealthy := ScoreService(healthy, &balEnough, asOf)
	if ssHealthy.Score >= AtRiskServiceThreshold {
		t.Fatalf("expected healthy auto-prolong service score < %d, got %d", AtRiskServiceThreshold, ssHealthy.Score)
	}

	autoOff := false
	acc := ParsedAccount{ExternalID: "acc_p", BalanceMinor: &balEnough}
	svc := ParsedService{
		AccountExternalID: "acc_p",
		ExternalID:        "srv_p1",
		PriceMinor:        200_000,
		PaymentTerm:       PaymentTermMonth,
		Status:            ServiceStatusSuspended,
		ExpiresAt:         time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC),
		AutoProlong:       &autoOff,
	}
	resMoney := ScoreAccountWithPreset(acc, []ParsedService{svc}, asOf, PresetMoney)
	resUrgency := ScoreAccountWithPreset(acc, []ParsedService{svc}, asOf, PresetUrgency)
	resStatus := ScoreAccountWithPreset(acc, []ParsedService{svc}, asOf, PresetStatus)
	if resMoney.RiskScore == nil || resUrgency.RiskScore == nil || resStatus.RiskScore == nil {
		t.Fatal("expected non-nil scores for presets")
	}
	if *resMoney.RiskScore == *resUrgency.RiskScore && *resUrgency.RiskScore == *resStatus.RiskScore {
		t.Fatalf("expected presets to produce distinct scores, got all %d", *resMoney.RiskScore)
	}

	customW := DefaultScoringWeights()
	customW.AutoOffShare = 0.20
	resSingle := ScoreAccountWithWeights(acc, []ParsedService{svc}, asOf, customW)
	for _, f := range resSingle.Services[0].Factors {
		if f.Code == "auto_off_share" {
			t.Fatalf("single-service account must not double-count auto_off_share: %+v", f)
		}
	}
}

func TestScoringV2_PartialNullMonotonicity_LimitedSuspended_AndPresetStatus(t *testing.T) {
	asOf := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	for _, days := range []int{1, 3} {
		svcNoAuto := ParsedService{
			AccountExternalID: "acc_m",
			ExternalID:        "srv_m",
			PriceMinor:        100_000,
			PaymentTerm:       PaymentTermMonth,
			Status:            ServiceStatusActive,
			ExpiresAt:         asOf.Add(time.Duration(days) * 24 * time.Hour),
		}
		ssLimited := ScoreService(svcNoAuto, nil, asOf)

		autoOff := false
		svcAutoOff := svcNoAuto
		svcAutoOff.AutoProlong = &autoOff
		ssNullBalAutoOff := ScoreService(svcAutoOff, nil, asOf)
		if ssNullBalAutoOff.Score < ssLimited.Score || ssNullBalAutoOff.Score < HighRiskThreshold {
			t.Fatalf("%dd balance=NULL,auto_prolong=false score=%d < limited=%d or <70", days, ssNullBalAutoOff.Score, ssLimited.Score)
		}

		balZero := int64(0)
		ssZeroBalNullAuto := ScoreService(svcNoAuto, &balZero, asOf)
		if ssZeroBalNullAuto.Score < ssLimited.Score || ssZeroBalNullAuto.Score < HighRiskThreshold {
			t.Fatalf("%dd balance=0,auto_prolong=NULL score=%d < limited=%d or <70", days, ssZeroBalNullAuto.Score, ssLimited.Score)
		}
	}

	// limitedMode suspended and stale must be strictly higher than active at 1 day.
	svcActive1d := ParsedService{
		AccountExternalID: "acc_lim",
		ExternalID:        "srv_act",
		PriceMinor:        100_000,
		PaymentTerm:       PaymentTermMonth,
		Status:            ServiceStatusActive,
		ExpiresAt:         asOf.Add(24 * time.Hour),
	}
	svcSusp1d := svcActive1d
	svcSusp1d.Status = ServiceStatusSuspended
	svcStale := svcActive1d
	svcStale.ExpiresAt = asOf.Add(-48 * time.Hour)

	ssAct := ScoreService(svcActive1d, nil, asOf)
	ssSusp := ScoreService(svcSusp1d, nil, asOf)
	ssStale := ScoreService(svcStale, nil, asOf)
	if ssSusp.Score <= ssAct.Score {
		t.Fatalf("limitedMode suspended (%d) must be strictly > active (%d)", ssSusp.Score, ssAct.Score)
	}
	if ssStale.Score <= ssAct.Score {
		t.Fatalf("limitedMode stale (%d) must be strictly > active (%d)", ssStale.Score, ssAct.Score)
	}

	// PresetStatus must score urgent active services without balance/auto_prolong >= 70.
	accUrgent := ParsedAccount{ExternalID: "acc_st"}
	resStatus := ScoreAccountWithPreset(accUrgent, []ParsedService{svcActive1d}, asOf, PresetStatus)
	if resStatus.RiskScore == nil || *resStatus.RiskScore < HighRiskThreshold {
		t.Fatalf("PresetStatus urgent active without balance/auto_prolong = %v, want >= 70", resStatus.RiskScore)
	}
	// PresetStatus weights sum to 1.00.
	ws := WeightsForPreset(PresetStatus)
	sum := ws.ExpiryPressure + ws.FundsGap + ws.StatusPressure + ws.AutorenewOff + ws.ServiceTenure + ws.AutoOffShare
	if math.Abs(sum-1.0) > 1e-9 {
		t.Fatalf("PresetStatus weights sum = %v, want 1.0", sum)
	}
}

func TestDraft_PaidPriority_DueHorizonBalance_AndMultiService(t *testing.T) {
	asOf := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	bal := int64(300_000) // 3 000 RUB: covers svc1 (2 000 RUB) alone, but NOT total due pool (7 000 RUB)
	autoOn := true
	autoOff := false
	acc := ParsedAccount{
		ExternalID:   "acc_multi_draft",
		BalanceMinor: &bal,
		Currency:     "RUB",
	}

	svcs := []ParsedService{
		{
			AccountExternalID: "acc_multi_draft",
			ExternalID:        "srv_free",
			PlanName:          "Free DNS",
			PriceMinor:        0,
			Status:            ServiceStatusSuspended,
			ExpiresAt:         asOf.Add(-48 * time.Hour),
			AutoProlong:       &autoOff,
		},
		{
			AccountExternalID: "acc_multi_draft",
			ExternalID:        "srv_paid_1",
			PlanName:          "VPS Alpha",
			PriceMinor:        200_000,
			Status:            ServiceStatusActive,
			ExpiresAt:         asOf.Add(24 * time.Hour),
			AutoProlong:       &autoOn,
		},
		{
			AccountExternalID: "acc_multi_draft",
			ExternalID:        "srv_paid_2",
			PlanName:          "VPS Beta",
			PriceMinor:        500_000,
			Status:            ServiceStatusActive,
			ExpiresAt:         asOf.Add(48 * time.Hour),
			AutoProlong:       &autoOn,
		},
	}

	scored := ScoreAccount(acc, svcs, asOf)
	primary, ok := SelectPrimaryService(scored)
	if !ok || primary.Service.PriceMinor == 0 {
		t.Fatalf("SelectPrimaryService must prefer paid service over free suspended one, got %+v (ok=%v)", primary.Service, ok)
	}

	variants := BuildDraftVariants(acc, scored)
	if !strings.Contains(variants.Email, "недостаточно для списания") {
		t.Fatalf("expected insufficient balance branch aligned with duePriceMinor/balance_coverage, got:\n%s", variants.Email)
	}
	if !strings.Contains(variants.Email, "Услуги в зоне внимания:") ||
		!strings.Contains(variants.Email, "VPS Alpha") ||
		!strings.Contains(variants.Email, "VPS Beta") {
		t.Fatalf("expected >=2 at-risk paid services listed in Email draft, got:\n%s", variants.Email)
	}
	if !strings.Contains(variants.Short, "Всего в зоне внимания услуг: 2") {
		t.Fatalf("expected Short draft to mention count of at-risk services, got:\n%s", variants.Short)
	}
}
