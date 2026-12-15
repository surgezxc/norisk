package domain

import (
	"fmt"
	"strings"
)

// SelectPrimaryService picks the highest-priority scorable service for outreach draft generation:
// highest service_score, then highest service_expected_loss_minor, then services.external_id ASC.
func SelectPrimaryService(scored AccountScore) (ServiceScore, bool) {
	var best ServiceScore
	found := false
	for _, ss := range scored.Services {
		if !ss.Scorable {
			continue
		}
		if !found || isBetterPrimaryService(ss, best) {
			best = ss
			found = true
		}
	}
	return best, found
}

func isBetterPrimaryService(a, b ServiceScore) bool {
	if a.Score != b.Score {
		return a.Score > b.Score
	}
	if a.ExpectedLossMinor != b.ExpectedLossMinor {
		return a.ExpectedLossMinor > b.ExpectedLossMinor
	}
	return a.Service.ExternalID < b.Service.ExternalID
}

// BuildDraft generates the Russian outreach message template per docs/routes-and-ui.md section 4.
// Returns an empty string when the account has no active/suspended services.
func BuildDraft(acc ParsedAccount, scored AccountScore) string {
	primary, ok := SelectPrimaryService(scored)
	if !ok {
		return ""
	}

	clientLabel := acc.ExternalID
	if acc.DisplayName != nil && strings.TrimSpace(*acc.DisplayName) != "" {
		clientLabel = strings.TrimSpace(*acc.DisplayName)
	}

	serviceLabel := primary.Service.ExternalID
	if strings.TrimSpace(primary.Service.PlanName) != "" {
		serviceLabel = strings.TrimSpace(primary.Service.PlanName)
	}

	expiresAtRU := primary.Service.ExpiresAt.UTC().Format("02.01.2006")
	currency := acc.Currency
	if currency == "" {
		currency = DefaultCurrency
	}
	priceRub := FormatMoneyMinor(primary.Service.PriceMinor, currency)

	riskHint := buildRiskHint(acc.BalanceMinor, primary.Service)

	var b strings.Builder
	fmt.Fprintf(&b, "Здравствуйте, %s!\n\n", clientLabel)
	fmt.Fprintf(&b, "Напоминаем, что по услуге «%s» приближается дата окончания (%s), стоимость продления — %s.\n", serviceLabel, expiresAtRU, priceRub)
	if riskHint != "" {
		b.WriteString(riskHint)
		b.WriteByte('\n')
	}
	b.WriteString("Подскажите, пожалуйста, планируете ли вы продление или нужна помощь с тарифом / оплатой? Готовы оперативно помочь.")
	return b.String()
}

func buildRiskHint(balanceMinor *int64, svc ParsedService) string {
	if svc.Status == ServiceStatusSuspended {
		return "Сейчас услуга приостановлена — готовы помочь восстановить работу без потери данных."
	}
	if svc.AutoProlong != nil && !*svc.AutoProlong {
		return "Обратили внимание, что автопродление услуги сейчас отключено."
	}
	if balanceMinor != nil && *balanceMinor < svc.PriceMinor {
		return "Текущего баланса на счёте недостаточно для автоматического продления."
	}
	return ""
}
