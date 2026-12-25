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
	createdOld := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	svc := domain.ParsedService{
		AccountExternalID: "acc_neg",
		ExternalID:        "srv_neg",
		PriceMinor:        200_000, // 2 000,00 ₽
		Status:            domain.ServiceStatusActive,
		ExpiresAt:         time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC), // 3 days -> 0.90
		AutoProlong:       &autoOff,                                    // 1.0
	}

	ss := domain.ScoreService(svc, &negBalance, asOf)
	// Expected v2 (single service, CreatedAt=nil, auto_off_share excluded => availableWeight = 0.42+0.15+0.23+0.10 = 0.90):
	// (0.42*0.90 + 0.15*0 + 0.23*1.0 + 0.10*1.0) / 0.90 = 0.708 / 0.90 = 0.78667 -> 79.
	if ss.Score != 79 {
		t.Fatalf("expected service_score 79, got %d", ss.Score)
	}
	if ss.Mitigation != 0.0 {
		t.Fatalf("expected mitigation 0.0 for negative balance, got %v", ss.Mitigation)
	}
	// Independent calculation: 200_000 / (1 + exp(-(79-85)/16)) = 200_000 * 0.4073334 = 81_467.
	const wantLoss int64 = 81_467
	if ss.ExpectedLossMinor != wantLoss {
		t.Fatalf("expected loss %d, got %d", wantLoss, ss.ExpectedLossMinor)
	}
	if ss.ExpectedLossMinor > svc.PriceMinor {
		t.Fatalf("expected loss %d must not exceed price_minor %d", ss.ExpectedLossMinor, svc.PriceMinor)
	}
	_ = createdOld
}

func TestScoring_Threshold69Vs70_OverdueSuspended_AndLossBuckets(t *testing.T) {
	asOf := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	// Score = 69 (below high-risk threshold 70 => loss_bucket = "none").
	// CreatedAt >= 90d ago (tenure=0, availableWeight=0.95):
	// 6 days -> expiry 0.765 (0.42*0.765=0.3213), bal=0 -> 0.23, auto=false -> 0.10 => 0.6513/0.95 = 68.56 -> 69.
	balZero := int64(0)
	autoOff := false
	createdOld := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	acc69 := domain.ParsedAccount{ExternalID: "acc_69", BalanceMinor: &balZero}
	svc69 := domain.ParsedService{
		AccountExternalID: "acc_69",
		ExternalID:        "srv_69",
		PriceMinor:        100_000,
		Status:            domain.ServiceStatusActive,
		CreatedAt:         &createdOld,
		ExpiresAt:         time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC),
		AutoProlong:       &autoOff,
	}
	res69 := domain.ScoreAccount(acc69, []domain.ParsedService{svc69}, asOf)
	if res69.RiskScore == nil || *res69.RiskScore != 69 {
		t.Fatalf("expected risk_score 69, got %v", ptrValInt(res69.RiskScore))
	}
	if res69.LossBucket != domain.LossBucketNone || res69.LossBucketPtr() != nil {
		t.Fatalf("expected LossBucket=none for score 69, got %q", res69.LossBucket)
	}

	// Overdue active service (>24h past expires_at): stale_status=1.0 -> floor 70 even without suspended status.
	overdueActive := domain.ParsedService{
		AccountExternalID: "acc_overdue",
		ExternalID:        "srv_overdue",
		PriceMinor:        200_000,
		Status:            domain.ServiceStatusActive,
		ExpiresAt:         time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC),
	}
	resOverdue := domain.ScoreService(overdueActive, nil, asOf)
	// In limited-data mode (balance=NULL, auto_prolong=NULL), stale_status floors at 70 and expiry_pressure(<=1d) gives 78.
	if resOverdue.Score < 70 {
		t.Fatalf("expected overdue active score >= 70 via stale_status, got %d", resOverdue.Score)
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

func TestScoring_ZeroPrice_AndOverflow(t *testing.T) {
	asOf := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	balZero := int64(0)
	autoOff := false

	// Zero price service: no division by zero, ExpectedLossMinor=0.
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
	// Each service has bigPrice * P(score), and sum across 3 services with score~95 is > MaxInt64/2 and bounded safely.
	if resBig.ExpectedLossMinor == nil || *resBig.ExpectedLossMinor <= 0 || *resBig.ExpectedLossMinor > math.MaxInt64 {
		t.Errorf("overflow saturation: ExpectedLossMinor = %v, want in (0, MaxInt64]", ptrValInt64(resBig.ExpectedLossMinor))
	}
	if resBig.NearestPaymentMinor == nil || *resBig.NearestPaymentMinor != math.MaxInt64 {
		t.Errorf("nearest_payment saturation: got %v, want %d", ptrValInt64(resBig.NearestPaymentMinor), int64(math.MaxInt64))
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

		want := "Здравствуйте! Пишем по аккаунту ООО Альфа.\n\n" +
			"По услуге «VPS Pro» (5 000,00 ₽ до 04.12.2026) отключено автопродление.\n" +
			"Подскажите, всё ли вас устраивает по ресурсам и стабильности работы? Если нужно — поможем пересмотреть тариф или подготовим закрывающие документы для продления."
		if draft != want {
			t.Fatalf("draft mismatch:\ngot:\n%s\n\nwant:\n%s", draft, want)
		}
	})

	t.Run("person display name uses personal greeting and no masculine verb", func(t *testing.T) {
		personName := "Иван Петров"
		bal := int64(300_000)
		autoOn := true
		acc := domain.ParsedAccount{
			ExternalID:   "acc_person",
			DisplayName:  &personName,
			BalanceMinor: &bal,
			Currency:     "RUB",
		}
		svcs := []domain.ParsedService{{
			AccountExternalID: "acc_person",
			ExternalID:        "srv_person",
			PlanName:          "VPS Lite",
			PriceMinor:        200_000,
			Status:            domain.ServiceStatusActive,
			ExpiresAt:         time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC),
			AutoProlong:       &autoOn,
		}}
		scored := domain.ScoreAccount(acc, svcs, asOf)
		variants := domain.BuildDraftVariants(acc, scored)

		if !strings.HasPrefix(variants.Email, "Здравствуйте, Иван Петров!\n\n") {
			t.Fatalf("expected personal greeting, got:\n%s", variants.Email)
		}
		if strings.Contains(variants.Email, "Решил лично") {
			t.Fatalf("expected no masculine phrasing in draft:\n%s", variants.Email)
		}
		if !strings.Contains(variants.Email, "Пишем уточнить") {
			t.Fatalf("expected neutral phrasing 'Пишем уточнить' in draft:\n%s", variants.Email)
		}
		if variants.Short == "" || variants.Short == variants.Email {
			t.Fatalf("expected distinct non-empty Short draft, got:\n%q", variants.Short)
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
		if !strings.Contains(draft, "услуга «srv_fallback»") {
			t.Errorf("expected fallback to service external_id, got:\n%s", draft)
		}
		if !strings.Contains(draft, "сейчас приостановлена") {
			t.Errorf("expected suspended scenario priority, got:\n%s", draft)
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
