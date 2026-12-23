package domain

import (
	"fmt"
	"strings"
)

// SelectPrimaryService picks the highest-priority scorable service for outreach draft generation:
// highest service_score, then highest service_expected_loss_minor (MRR), then services.external_id ASC.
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

// BuildDraft generates an action-oriented Russian outreach draft tailored to the primary risk scenario.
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

	autoTurnedOff := false
	for _, f := range primary.Factors {
		if f.Code == "auto_prolong_turned_off" {
			autoTurnedOff = true
			break
		}
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Здравствуйте, %s!\n\n", clientLabel)

	switch {
	case primary.Service.Status == ServiceStatusSuspended:
		fmt.Fprintf(&b, "Видим, что услуга «%s» сейчас приостановлена (дата окончания — %s, продление — %s).\n", serviceLabel, expiresAtRU, priceRub)
		b.WriteString("Мы готовы помочь быстро восстановить работу без потери данных — при необходимости можем обсудить отсрочку (обещанный платёж) или удобный способ оплаты. Актуальна ли для вас эта услуга?")
	case autoTurnedOff || (primary.Service.AutoProlong != nil && !*primary.Service.AutoProlong):
		fmt.Fprintf(&b, "По услуге «%s» (%s до %s) отключено автопродление.\n", serviceLabel, priceRub, expiresAtRU)
		b.WriteString("Подскажите, всё ли вас устраивает по ресурсам и стабильности работы? Если нужно — поможем пересмотреть тариф или подготовим закрывающие документы для продления.")
	case primary.Service.AutoProlong != nil && *primary.Service.AutoProlong && acc.BalanceMinor != nil && *acc.BalanceMinor < primary.Service.PriceMinor:
		fmt.Fprintf(&b, "По услуге «%s» включено автопродление на %s (%s), но текущего баланса недостаточно для списания.\n", serviceLabel, expiresAtRU, priceRub)
		b.WriteString("Напишите, пожалуйста, если нужна ссылка на пополнение, счёт для юрлица или помощь с оплатой — проследим, чтобы сервис не остановился.")
	default:
		fmt.Fprintf(&b, "Решил лично уточнить по услуге «%s» (текущий период до %s, стоимость продления — %s).\n", serviceLabel, expiresAtRU, priceRub)
		b.WriteString("Всё ли работает как нужно? Если планируете изменения по нагрузке или нужна помощь с продлением/тарифом — дайте знать, оперативно подключимся.")
	}

	return b.String()
}
