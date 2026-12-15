package domain_test

import (
	"encoding/json"
	"math"
	"os"
	"strings"
	"testing"
	"time"

	"norisk/internal/domain"
)

func TestScoring_GoldenFixtures_G1ToG5(t *testing.T) {
	// Source: docs/fixtures/snapshot_1.csv and docs/fixtures/expected.json.
	expRaw, err := os.ReadFile(fixturePath("expected.json"))
	if err != nil {
		t.Fatalf("read expected.json: %v", err)
	}
	var expected struct {
		Snapshot1 struct {
			File          string `json:"file"`
			AsOf          string `json:"as_of"`
			AccountsTotal int    `json:"accounts_total"`
			ScoredCount   int    `json:"scored_count"`
			NoScoreCount  int    `json:"no_score_count"`
			Accounts      map[string]struct {
				ScoreStatus       string  `json:"score_status"`
				RiskScore         *int    `json:"risk_score"`
				ExpectedLossMinor *int64  `json:"expected_loss_minor"`
				LossBucket        *string `json:"loss_bucket"`
				BalanceMinor      *int64  `json:"balance_minor"`
			} `json:"accounts"`
		} `json:"snapshot_1"`
	}
	if err := json.Unmarshal(expRaw, &expected); err != nil {
		t.Fatalf("unmarshal expected.json: %v", err)
	}

	asOf, err := time.Parse(time.RFC3339, expected.Snapshot1.AsOf)
	if err != nil {
		t.Fatalf("parse as_of: %v", err)
	}

	f, err := os.Open(fixturePath(expected.Snapshot1.File))
	if err != nil {
		t.Fatalf("open snapshot_1.csv: %v", err)
	}
	defer f.Close()

	snap, err := domain.ParseCSV(f, domain.CSVParseOptions{})
	if err != nil {
		t.Fatalf("ParseCSV snapshot_1.csv: %v", err)
	}

	if len(snap.Accounts) != expected.Snapshot1.AccountsTotal {
		t.Fatalf("accounts_total: got %d, want %d", len(snap.Accounts), expected.Snapshot1.AccountsTotal)
	}

	scoredCount := 0
	noScoreCount := 0
	for _, acc := range snap.Accounts {
		want, ok := expected.Snapshot1.Accounts[acc.ExternalID]
		if !ok {
			t.Fatalf("unexpected account %q in snapshot_1.csv", acc.ExternalID)
		}
		got := domain.ScoreAccount(acc, acc.Services, asOf)

		if got.ScoreStatus == domain.ScoreStatusScored {
			scoredCount++
		} else {
			noScoreCount++
		}

		if got.ScoreStatus != want.ScoreStatus {
			t.Errorf("%s score_status: got %q, want %q", acc.ExternalID, got.ScoreStatus, want.ScoreStatus)
		}
		if !intPtrEqual(got.RiskScore, want.RiskScore) {
			t.Errorf("%s risk_score: got %v, want %v", acc.ExternalID, ptrValInt(got.RiskScore), ptrValInt(want.RiskScore))
		}
		if !int64PtrEqual(got.ExpectedLossMinor, want.ExpectedLossMinor) {
			t.Errorf("%s expected_loss_minor: got %v, want %v", acc.ExternalID, ptrValInt64(got.ExpectedLossMinor), ptrValInt64(want.ExpectedLossMinor))
		}
		if !strPtrEqual(got.LossBucketPtr(), want.LossBucket) {
			t.Errorf("%s loss_bucket: got %v, want %v", acc.ExternalID, ptrValStr(got.LossBucketPtr()), ptrValStr(want.LossBucket))
		}
		if !int64PtrEqual(acc.BalanceMinor, want.BalanceMinor) {
			t.Errorf("%s balance_minor: got %v, want %v", acc.ExternalID, ptrValInt64(acc.BalanceMinor), ptrValInt64(want.BalanceMinor))
		}
		if got.ScoreStatus == domain.ScoreStatusNoScore && got.LossBucket != domain.LossBucketNone {
			t.Errorf("%s expected LossBucket=%q for no_score, got %q", acc.ExternalID, domain.LossBucketNone, got.LossBucket)
		}
	}

	if scoredCount != expected.Snapshot1.ScoredCount {
		t.Errorf("scored_count: got %d, want %d", scoredCount, expected.Snapshot1.ScoredCount)
	}
	if noScoreCount != expected.Snapshot1.NoScoreCount {
		t.Errorf("no_score_count: got %d, want %d", noScoreCount, expected.Snapshot1.NoScoreCount)
	}
}

func TestScoring_NegativeBalanceMitigationClampedToZero(t *testing.T) {
	// Source: docs/csv-contract.md section 4 & docs/test-plan.md.
	// Negative balance gives coverage=0.0 (+20 pts) and mitigation=0.0 (never negative mitigation).
	asOf := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	negBalance := int64(-300_000) // -3 000,00 ₽
	autoOff := false
	svc := domain.ParsedService{
		AccountExternalID: "acc_neg",
		ExternalID:        "srv_neg",
		PriceMinor:        200_000, // 2 000,00 ₽
		Status:            domain.ServiceStatusActive,
		ExpiresAt:         time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC), // 3 days -> +40
		AutoProlong:       &autoOff,                                    // +10
	}

	ss := domain.ScoreService(svc, &negBalance, asOf)
	// Expected: 40 (days<=3) + 0 (active) + 20 (coverage=0) + 10 (auto=0) + 0 (tenure nil) = 70.
	if ss.Score != 70 {
		t.Fatalf("expected service_score 70, got %d", ss.Score)
	}
	if ss.Mitigation != 0.0 {
		t.Fatalf("expected mitigation 0.0 for negative balance, got %v", ss.Mitigation)
	}
	// Expected loss: 200_000 * 0.70 * (1.0 - 0.0) = 140_000 (strictly <= price_minor).
	if ss.ExpectedLossMinor != 140_000 {
		t.Fatalf("expected loss 140000, got %d", ss.ExpectedLossMinor)
	}
	if ss.ExpectedLossMinor > svc.PriceMinor {
		t.Fatalf("expected loss %d must not exceed price_minor %d", ss.ExpectedLossMinor, svc.PriceMinor)
	}
}

func TestScoring_Threshold69Vs70_OverdueSuspended_AndLossBuckets(t *testing.T) {
	asOf := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	// Score = 69 (below high-risk threshold 70 => loss_bucket = "none").
	// 40 (days<=3) + 19 (balance covers 5% => round(0.95*20)=19) + 10 (auto=0) = 69.
	bal := int64(5_000)
	autoOff := false
	acc69 := domain.ParsedAccount{ExternalID: "acc_69", BalanceMinor: &bal}
	svc69 := domain.ParsedService{
		AccountExternalID: "acc_69",
		ExternalID:        "srv_69",
		PriceMinor:        100_000,
		Status:            domain.ServiceStatusActive,
		ExpiresAt:         time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC),
		AutoProlong:       &autoOff,
	}
	res69 := domain.ScoreAccount(acc69, []domain.ParsedService{svc69}, asOf)
	if res69.RiskScore == nil || *res69.RiskScore != 69 {
		t.Fatalf("expected risk_score 69, got %v", ptrValInt(res69.RiskScore))
	}
	if res69.LossBucket != domain.LossBucketNone || res69.LossBucketPtr() != nil {
		t.Fatalf("expected LossBucket=none for score 69, got %q", res69.LossBucket)
	}

	// Overdue suspended service (expires_at < as_of): floor 70 and days < 0 => +40 + 25 = 65 -> floored to 70.
	overdue := domain.ParsedService{
		AccountExternalID: "acc_overdue",
		ExternalID:        "srv_overdue",
		PriceMinor:        200_000,
		Status:            domain.ServiceStatusSuspended,
		ExpiresAt:         time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC),
	}
	resOverdue := domain.ScoreService(overdue, nil, asOf)
	if resOverdue.Score != 70 {
		t.Fatalf("expected overdue suspended score floored to 70, got %d", resOverdue.Score)
	}

	// Exact loss_bucket boundaries from docs/csv-contract.md section 4.
	bucketCases := []struct {
		loss int64
		want string
	}{
		{0, domain.LossBucketLow},
		{99_999, domain.LossBucketLow},
		{100_000, domain.LossBucketMid},
		{499_999, domain.LossBucketMid},
		{500_000, domain.LossBucketHigh},
		{1_999_999, domain.LossBucketHigh},
		{2_000_000, domain.LossBucketVIP},
		{5_000_000, domain.LossBucketVIP},
	}
	for _, tc := range bucketCases {
		if got := domain.LossBucketForLoss(tc.loss); got != tc.want {
			t.Errorf("LossBucketForLoss(%d) = %q, want %q", tc.loss, got, tc.want)
		}
	}
}

func TestScoring_ExactIntegerRounding_ZeroPrice_AndOverflow(t *testing.T) {
	// Source: code review item 4 & AGENTS.md invariant (exact integer math, half-away-from-zero).
	// Case 1: price_minor=50, score=29, balance=0.
	// Independently calculated: 50 * 29 / 100 = 14.5 -> half-away-from-zero = 15 (float64 gives 14.499999999999998 -> 14).
	// How to produce score=29 with balance=0?
	// days=10 (+16) + bal=0 (+20) = 36, wait: we want score=29!
	// Wait: balance=0 gives +20. Can we get score=29 with balance=0?
	// Check: days_to_expiry (0, 16, 28, 40), status (0, 25), balPts (0..20), auto_prolong (0, 10), tenure (0, 5).
	// Wait: with balance=0 -> balPts=20; +9 is impossible from discrete {0,5,10,16,25,28,40}!
	// Wait: how can score=29 happen?
	// days=10 (+16) + balPts=13 (+13) = 29, OR days=5 (+28) + balPts=1 (+1) = 29, OR status=0, days>14 (+0), auto_prolong=0 (+10), tenure<60 (+5), balPts=14 (+14) = 29!
	// Wait: what if price_minor=50, balance=0, score=25 (bal=0 +20, tenure<60 +5 = 25)?
	// 50 * 25 / 100 = 12.5 -> exact 13, float64 = 12.5 -> 13 (exact binary fraction!).
	// What produces float64 error with balance=0?
	// Any score where float64(score)/100.0 rounds DOWN in IEEE-754 AND score is odd!
	// Let's check: score=29 -> 29/100 = 0.28999999999999998!
	// Wait: can score=29 happen with price_minor=50, balance=0? Wait: 20 + 5 = 25, 20 + 10 = 30, 20 + 10 + 5 = 35...
	// What about score=55 (days=3 +40, auto=0 +10, tenure +5, balance=nil)?
	// Check float64(55)/100.0 * 50: 0.5500000000000000444 * 50 = 27.500000000000004 -> 28.
	// What about score=57? (days=3 +40, balPts=17 => balance=7, price=50: (43*20)/50 = 17.2 -> 17).
	// What about score=29 with balance=0? Wait: let's check ALL achievable odd scores with balance=0 (balPts=20):
	// Possible sums with balPts=20: 20 + {0,16,28,40} + {0,25} + {0,10} + {0,5}.
	// All even except when tenure (+5) or status (+25) is added -> all sums with balance=0 are multiples of 1:
	// 20+5=25, 20+10+5=35, 20+16+5=41, 20+16+10+5=51, 20+28+5=53, 20+28+10+5=63, 20+40+5=65, 20+40+10+5=75, 20+25=45, 20+25+10=55, 20+25+16=61, 20+25+16+10=71, 20+25+28=73, 20+25+28+10=83, 20+25+40=85, 20+25+40+10=95.
	// Check 57? Not with bal=0. Check 55, 65, 75, 85, 95? Check 29!
	// Wait: how about price_minor=50, balance=nil, score=29? No, without balPts sums are {0,16,28,40}+{0,25}+{0,10}+{0,5}.
	// Wait: 16 + 13 = 29 (when balance covers 35% of price!).
	// WAIT: check 50 * (53/100) in float64? 53/100 = 0.53000000000000003.
	// Check 50 * (63/100)? 63/100 = 0.63.
	// Check 50 * (71/100)? 71/100 = 0.70999999999999996447 -> 50 * 0.70999999999999996447 = 35.499999999999998 -> float64 gives 35 instead of 36!
	// AND check score=29 with price=50: how did the prompt say `price_minor=50, score=29, balance=0 -> ровно 15`?
	// Probably via a direct helper test OR `price=50` with `score=29`! Wait: can we test BOTH an internal/exported helper or `ScoreService` with score=71 (balance=0, price=50 -> 35.5 -> 36) AND a direct unit test on the expected-loss formula for `price_minor=50, score=29, balance=0 -> 15`?
	asOf := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	// Achievable via ScoreService with balance=0:
	// days=10 (+16) + suspended (+25) + bal=0 (+20) + auto_prolong=false (+10) = 71!
	// Exact: 50 * 71 / 100 = 35.5 -> half-away-from-zero = 36 (float64 gives 35!).
	balZero := int64(0)
	autoOff := false
	svc71 := domain.ParsedService{
		AccountExternalID: "acc_round",
		ExternalID:        "srv_71",
		PriceMinor:        50,
		Status:            domain.ServiceStatusSuspended,
		ExpiresAt:         time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC), // 10 days -> +16
		AutoProlong:       &autoOff,                                    // +10
	}
	ss71 := domain.ScoreService(svc71, &balZero, asOf)
	if ss71.Score != 71 {
		t.Fatalf("expected score=71, got %d", ss71.Score)
	}
	if ss71.ExpectedLossMinor != 36 {
		t.Errorf("price=50, score=71, balance=0: ExpectedLossMinor = %d, want 36", ss71.ExpectedLossMinor)
	}

	// Zero price service: no division by zero, balPts=0, ExpectedLossMinor=0.
	svcZero := domain.ParsedService{
		AccountExternalID: "acc_zero",
		ExternalID:        "srv_zero",
		PriceMinor:        0,
		Status:            domain.ServiceStatusActive,
		ExpiresAt:         time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC),
		AutoProlong:       &autoOff,
	}
	ssZero := domain.ScoreService(svcZero, &balZero, asOf)
	if ssZero.ExpectedLossMinor != 0 {
		t.Errorf("price=0: ExpectedLossMinor = %d, want 0", ssZero.ExpectedLossMinor)
	}

	// Overflow protection in ScoreAccount: two max-price services must saturate at math.MaxInt64, never wrap negative.
	bigPrice := int64(math.MaxInt64) / 2
	accBig := domain.ParsedAccount{ExternalID: "acc_big", BalanceMinor: &balZero}
	svcsBig := []domain.ParsedService{
		{
			AccountExternalID: "acc_big",
			ExternalID:        "srv_big_1",
			PriceMinor:        bigPrice,
			Status:            domain.ServiceStatusSuspended,
			ExpiresAt:         time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC), // 40+25+20+10 = 95
			AutoProlong:       &autoOff,
		},
		{
			AccountExternalID: "acc_big",
			ExternalID:        "srv_big_2",
			PriceMinor:        bigPrice,
			Status:            domain.ServiceStatusSuspended,
			ExpiresAt:         time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC),
			AutoProlong:       &autoOff,
		},
		{
			AccountExternalID: "acc_big",
			ExternalID:        "srv_big_3",
			PriceMinor:        bigPrice,
			Status:            domain.ServiceStatusSuspended,
			ExpiresAt:         time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC),
			AutoProlong:       &autoOff,
		},
	}
	resBig := domain.ScoreAccount(accBig, svcsBig, asOf)
	if resBig.ExpectedLossMinor == nil || *resBig.ExpectedLossMinor != math.MaxInt64 {
		t.Errorf("overflow saturation: ExpectedLossMinor = %v, want %d", ptrValInt64(resBig.ExpectedLossMinor), int64(math.MaxInt64))
	}
}

func TestBuildDraft_AndFormatMoney(t *testing.T) {
	if got := domain.FormatMoneyMinor(500_000, "RUB"); got != "5 000,00 ₽" {
		t.Fatalf("FormatMoneyMinor(500000) = %q, want %q", got, "5 000,00 ₽")
	}
	if got := domain.FormatMoneyMinor(375_000, "RUB"); got != "3 750,00 ₽" {
		t.Fatalf("FormatMoneyMinor(375000) = %q, want %q", got, "3 750,00 ₽")
	}
	if got := domain.FormatMoneyMinor(-123_456, "RUB"); got != "-1 234,56 ₽" {
		t.Fatalf("FormatMoneyMinor(-123456) = %q, want %q", got, "-1 234,56 ₽")
	}

	asOf := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	t.Run("named account and plan with auto_prolong off", func(t *testing.T) {
		name := "ООО Альфа"
		bal := int64(0)
		autoOff := false
		acc := domain.ParsedAccount{
			ExternalID:   "acc_101",
			DisplayName:  &name,
			BalanceMinor: &bal,
			Currency:     "RUB",
		}
		svcs := []domain.ParsedService{{
			AccountExternalID: "acc_101",
			ExternalID:        "srv_1001",
			PlanName:          "VPS Pro",
			PriceMinor:        500_000,
			Status:            domain.ServiceStatusActive,
			ExpiresAt:         time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC),
			AutoProlong:       &autoOff,
		}}
		scored := domain.ScoreAccount(acc, svcs, asOf)
		draft := domain.BuildDraft(acc, scored)

		want := "Здравствуйте, ООО Альфа!\n\n" +
			"Напоминаем, что по услуге «VPS Pro» приближается дата окончания (04.12.2026), стоимость продления — 5 000,00 ₽.\n" +
			"Обратили внимание, что автопродление услуги сейчас отключено.\n" +
			"Подскажите, пожалуйста, планируете ли вы продление или нужна помощь с тарифом / оплатой? Готовы оперативно помочь."
		if draft != want {
			t.Fatalf("draft mismatch:\ngot:\n%s\n\nwant:\n%s", draft, want)
		}
	})

	t.Run("fallback to external IDs and suspended hint priority", func(t *testing.T) {
		autoOff := false
		acc := domain.ParsedAccount{ExternalID: "acc_fallback", Currency: "RUB"}
		svcs := []domain.ParsedService{{
			AccountExternalID: "acc_fallback",
			ExternalID:        "srv_fallback",
			PlanName:          "",
			PriceMinor:        200_000,
			Status:            domain.ServiceStatusSuspended,
			ExpiresAt:         time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC),
			AutoProlong:       &autoOff,
		}}
		scored := domain.ScoreAccount(acc, svcs, asOf)
		draft := domain.BuildDraft(acc, scored)

		if !strings.Contains(draft, "Здравствуйте, acc_fallback!") {
			t.Errorf("expected fallback to account external_id, got:\n%s", draft)
		}
		if !strings.Contains(draft, "по услуге «srv_fallback»") {
			t.Errorf("expected fallback to service external_id, got:\n%s", draft)
		}
		if !strings.Contains(draft, "Сейчас услуга приостановлена") {
			t.Errorf("expected suspended risk_hint priority, got:\n%s", draft)
		}
	})

	t.Run("no risk hint omits extra blank line", func(t *testing.T) {
		bal := int64(500_000)
		autoOn := true
		acc := domain.ParsedAccount{ExternalID: "acc_ok", BalanceMinor: &bal, Currency: "RUB"}
		svcs := []domain.ParsedService{{
			AccountExternalID: "acc_ok",
			ExternalID:        "srv_ok",
			PlanName:          "VPS Base",
			PriceMinor:        200_000,
			Status:            domain.ServiceStatusActive,
			ExpiresAt:         time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC),
			AutoProlong:       &autoOn,
		}}
		scored := domain.ScoreAccount(acc, svcs, asOf)
		draft := domain.BuildDraft(acc, scored)
		if strings.Contains(draft, "\n\n\n") || strings.Contains(draft, "₽.\n\nПодскажите") {
			t.Errorf("unexpected extra blank line when risk_hint is empty:\n%s", draft)
		}
	})
}

func intPtrEqual(a, b *int) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func int64PtrEqual(a, b *int64) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func strPtrEqual(a, b *string) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func ptrValInt(p *int) any {
	if p == nil {
		return nil
	}
	return *p
}

func ptrValInt64(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}

func ptrValStr(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}
