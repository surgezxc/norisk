package domain

import (
	"fmt"
	"sort"
	"strings"
)

// DraftVariants holds short (ticket/messenger) and detailed (email) outreach drafts.
type DraftVariants struct {
	Short string
	Email string
}

var legalEntityPrefixes = map[string]struct{}{
	"ООО":  {},
	"АО":   {},
	"ЗАО":  {},
	"ПАО":  {},
	"ОАО":  {},
	"ИП":   {},
	"НКО":  {},
	"ФГУП": {},
}

// SelectPrimaryService picks the highest-priority scorable service for outreach draft generation:
// paid services (PriceMinor > 0) take precedence over free services, then highest service_score,
// then highest service_expected_loss_minor (MRR), then services.external_id ASC.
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
	aPaid := a.Service.PriceMinor > 0
	bPaid := b.Service.PriceMinor > 0
	if aPaid != bPaid {
		return aPaid
	}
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
	return BuildDraftVariants(acc, scored).Email
}

// BuildDraftVariants generates both short (ticket/messenger) and full (email) Russian outreach drafts.
// Returns empty variants when the account has no active/suspended services.
func BuildDraftVariants(acc ParsedAccount, scored AccountScore) DraftVariants {
	primary, ok := SelectPrimaryService(scored)
	if !ok {
		return DraftVariants{}
	}

	clientLabel := acc.ExternalID
	hasDisplayName := false
	if acc.DisplayName != nil && strings.TrimSpace(*acc.DisplayName) != "" {
		clientLabel = strings.TrimSpace(*acc.DisplayName)
		hasDisplayName = true
	}

	serviceLabel := serviceDisplayLabel(primary.Service)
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
	insufficientBalance := hasInsufficientBalanceForDraft(primary, acc, scored)

	var emailB strings.Builder
	var shortB strings.Builder

	if hasDisplayName && isLegalEntityName(clientLabel) {
		fmt.Fprintf(&emailB, "Здравствуйте! Пишем по аккаунту %s.\n\n", clientLabel)
		fmt.Fprintf(&shortB, "Здравствуйте! По аккаунту %s: ", clientLabel)
	} else {
		fmt.Fprintf(&emailB, "Здравствуйте, %s!\n\n", clientLabel)
		fmt.Fprintf(&shortB, "Здравствуйте, %s! ", clientLabel)
	}

	switch {
	case primary.Service.Status == ServiceStatusSuspended:
		fmt.Fprintf(&emailB, "Видим, что услуга «%s» сейчас приостановлена (дата окончания — %s, продление — %s).\n", serviceLabel, expiresAtRU, priceRub)
		emailB.WriteString("Мы готовы помочь быстро восстановить работу без потери данных — при необходимости можем обсудить отсрочку (обещанный платёж) или удобный способ оплаты. Актуальна ли для вас эта услуга?")
		fmt.Fprintf(&shortB, "услуга «%s» (%s, до %s) приостановлена. Актуальна ли она и нужна ли помощь с восстановлением или отсрочкой?", serviceLabel, priceRub, expiresAtRU)
	case autoTurnedOff || (primary.Service.AutoProlong != nil && !*primary.Service.AutoProlong):
		fmt.Fprintf(&emailB, "По услуге «%s» (%s до %s) отключено автопродление.\n", serviceLabel, priceRub, expiresAtRU)
		emailB.WriteString("Подскажите, всё ли вас устраивает по ресурсам и стабильности работы? Если нужно — поможем пересмотреть тариф или подготовим закрывающие документы для продления.")
		fmt.Fprintf(&shortB, "по услуге «%s» (%s до %s) отключено автопродление. Подскажите, планируете продлевать или нужна помощь с тарифом/документами?", serviceLabel, priceRub, expiresAtRU)
	case primary.Service.AutoProlong != nil && *primary.Service.AutoProlong && insufficientBalance:
		fmt.Fprintf(&emailB, "По услуге «%s» включено автопродление на %s (%s), но текущего баланса недостаточно для списания.\n", serviceLabel, expiresAtRU, priceRub)
		emailB.WriteString("Напишите, пожалуйста, если нужна ссылка на пополнение, счёт для юрлица или помощь с оплатой — проследим, чтобы сервис не остановился.")
		fmt.Fprintf(&shortB, "по услуге «%s» (%s до %s) включено автопродление, но не хватает средств на балансе. Нужна ссылка на пополнение или счёт?", serviceLabel, priceRub, expiresAtRU)
	default:
		fmt.Fprintf(&emailB, "Пишем уточнить по услуге «%s» (текущий период до %s, стоимость продления — %s).\n", serviceLabel, expiresAtRU, priceRub)
		emailB.WriteString("Всё ли работает как нужно? Если планируете изменения по нагрузке или нужна помощь с продлением/тарифом — дайте знать, оперативно подключимся.")
		fmt.Fprintf(&shortB, "услуга «%s» (%s) действует до %s. Всё ли в порядке по работе и нужна ли помощь с продлением?", serviceLabel, priceRub, expiresAtRU)
	}

	atRiskPaid := collectAtRiskPaidServices(scored.Services)
	if len(atRiskPaid) >= 2 {
		emailB.WriteString("\n\nУслуги в зоне внимания:")
		limit := len(atRiskPaid)
		if limit > 5 {
			limit = 5
		}
		for i := 0; i < limit; i++ {
			ss := atRiskPaid[i]
			fmt.Fprintf(&emailB, "\n- «%s» — до %s, %s",
				serviceDisplayLabel(ss.Service),
				ss.Service.ExpiresAt.UTC().Format("02.01.2006"),
				FormatMoneyMinor(ss.Service.PriceMinor, currency),
			)
		}
		fmt.Fprintf(&shortB, " (Всего в зоне внимания услуг: %d.)", len(atRiskPaid))
	}

	return DraftVariants{
		Short: shortB.String(),
		Email: emailB.String(),
	}
}

func serviceDisplayLabel(svc ParsedService) string {
	if p := strings.TrimSpace(svc.PlanName); p != "" {
		return p
	}
	return svc.ExternalID
}

func isLegalEntityName(name string) bool {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return false
	}
	fields := strings.Fields(trimmed)
	if len(fields) == 0 {
		return false
	}
	token := strings.Trim(fields[0], ".,:;\"'«»()[]")
	_, ok := legalEntityPrefixes[strings.ToUpper(token)]
	return ok
}

func hasInsufficientBalanceForDraft(primary ServiceScore, acc ParsedAccount, scored AccountScore) bool {
	for _, f := range primary.Factors {
		if f.Code != "balance_coverage" {
			continue
		}
		msg := strings.ToLower(f.Message)
		if strings.Contains(msg, "недостаточно") || strings.Contains(msg, "отрицательный") || strings.Contains(msg, "частично") {
			return true
		}
		return false
	}
	if acc.BalanceMinor == nil {
		return false
	}
	due := primary.Service.PriceMinor
	if scored.NearestPaymentMinor != nil && *scored.NearestPaymentMinor > due {
		due = *scored.NearestPaymentMinor
	}
	return *acc.BalanceMinor < due
}

func collectAtRiskPaidServices(services []ServiceScore) []ServiceScore {
	out := make([]ServiceScore, 0)
	for _, ss := range services {
		if !ss.Scorable || ss.Service.PriceMinor <= 0 || ss.Score < AtRiskServiceThreshold {
			continue
		}
		out = append(out, ss)
	}
	sort.Slice(out, func(i, j int) bool {
		return isBetterPrimaryService(out[i], out[j])
	})
	return out
}
