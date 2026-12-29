package web

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"html/template"
	"net"
	"net/http"
	"net/mail"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"norisk/internal/cohort"
	"norisk/internal/domain"
	"norisk/internal/ingest"
	"norisk/internal/storage"
	webassets "norisk/web"
)

const (
	landingPageTitle        = "Анализ рисков оттока для хостинг-провайдеров"
	landingOGTitle          = "NoRisk — контроль оттока клиентов для хостинг-провайдеров (152-ФЗ)"
	landingMetaDescription  = "Контроль рисков оттока клиентов для хостинг-провайдеров на BILLmanager и CSV: очередь потерь в рублях, причина риска, контрольная группа 70/30 и архитектура с учётом требований 152-ФЗ."
	landingOGImageAlt       = "NoRisk — приоритетная очередь удержания клиентов для хостинг-провайдеров"
	legalMetaDescription    = "Правовая информация и реквизиты демонстрационного стенда NoRisk для хостинг-провайдеров (152-ФЗ)."
	privacyMetaDescription  = "Политика обработки персональных данных демонстрационного стенда NoRisk: состав сведений, цели, сроки хранения, права субъектов и требования 152-ФЗ."
	termsMetaDescription    = "Пользовательское соглашение публичной песочницы NoRisk: условия тестирования на синтетических данных, ограничения стенда и порядок пилота."
	consentDocumentVersion  = "2026-12-v1"
	consentDocumentDateRU   = "30.12.2026"
	consentMetaDescription  = "Согласие на обработку персональных данных при отправке обращения через форму обратной связи сайта NoRisk (152-ФЗ)."
	contactsMetaDescription = "Контакты и реквизиты оператора публичного стенда NoRisk для запросов на расчёт по обезличенным CSV, пилот и обращений по 152-ФЗ."
	feedbackSuccessMessage  = "Спасибо! Отзыв сохранён."
	maxEventPathRunes       = 128
	maxEventReferrerRunes   = 128
	maxEventUTMSourceRunes  = 64
	maxFeedbackRoleRunes    = 160
	minFeedbackMsgRunes     = 3
	maxFeedbackMsgRunes     = 2000
	maxProductEventsCap     = 100_000
)

type landingFAQItem struct {
	Question string
	Answer   string
}

var landingFAQItems = []landingFAQItem{
	{
		Question: "Как соблюдается 152-ФЗ и что происходит с данными клиентов?",
		Answer:   "В открытой песочнице используются только вымышленные синтетические профили. В боевом контуре система устанавливается на ваш сервер в РФ или на отдельный VPS, арендованный вашей компанией в РФ, не делает внешних сетевых запросов и поддерживает обезличивание ПДн клиента по запросу.",
	},
	{
		Question: "Можно ли загрузить свой CSV-файл в онлайн-демо?",
		Answer:   "Нет. Загрузка произвольных CSV-файлов на публичном стенде технически заблокирована, чтобы не собирать и не хранить чужие персональные данные. Для проверки на ваших данных мы проводим отдельный расчёт на обезличенных выгрузках.",
	},
	{
		Question: "Откуда берутся данные и какие биллинги поддерживаются?",
		Answer:   "NoRisk принимает CSV-выгрузки клиентов и услуг из BILLmanager и других биллингов по понятному контракту колонок (UTF-8 или Windows-1251, разделитель запятая или точка с запятой). Формат вашей выгрузки проверяем до старта на обезличенном файле.",
	},
	{
		Question: "Почему не свой SQL на 10 строк?",
		Answer:   "Для простого напоминания об оплате достаточно SQL-скрипта или триггера биллинга. NoRisk решает другую задачу: мультифакторное ранжирование потерь в рублях (срок, баланс, статус, автопродление, возраст услуги), единый журнал контактов без спама, защита контрольной группы 70/30 с честным замером по всей группе (ITT) и предохранитель при пропаже > 20% активных услуг.",
	},
	{
		Question: "Как часто обновлять CSV и как безопасно передать данные?",
		Answer:   "В работе выгрузку достаточно обновлять 1–2 раза в неделю вручную или по cron. Для предварительной проверки можно передать обезличенный CSV без ФИО и контактов под NDA или запустить расчёт локально у себя командой norisk backtest без передачи данных наружу.",
	},
	{
		Question: "Сколько стоит и на каких условиях?",
		Answer:   "Проверка формата выгрузки и ретроспективный бэктест на вашей истории бесплатны. Далее проводим 30-дневный пилот и переходим на помесячную подписку по договору без годового локапа; условия зависят от формата развёртывания и обсуждаются после расчёта.",
	},
}

type landingPreviewRow struct {
	DisplayName string
	Reason      string
	LossText    string
	Score       int
	Cohort      string // "work" | "control"
}

type landingPreviewData struct {
	AccountsTotal int
	RiskLossText  string
	WorkCount     int
	ControlCount  int
	TopRows       []landingPreviewRow
}

var (
	landingPreviewOnce  sync.Once
	cachedLandingPreview landingPreviewData
)

func getDemoLandingPreview() landingPreviewData {
	landingPreviewOnce.Do(func() {
		cachedLandingPreview = buildDemoLandingPreview()
	})
	return cachedLandingPreview
}

func buildDemoLandingPreview() landingPreviewData {
	raw, err := webassets.FS.ReadFile("demo/snapshot_1.csv")
	if err != nil {
		return landingPreviewData{}
	}
	snap, err := domain.ParseCSV(bytes.NewReader(raw), domain.CSVParseOptions{
		PriceUnit: domain.PriceUnitRub,
		Currency:  domain.DefaultCurrency,
	})
	if err != nil {
		return landingPreviewData{}
	}

	asOf := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	type scoredRow struct {
		acc    domain.ParsedAccount
		scored domain.AccountScore
	}
	scoredList := make([]scoredRow, 0, len(snap.Accounts))
	candidates := make([]domain.SplitCandidate, 0, len(snap.Accounts))
	var highRiskLossMinor int64

	for i, acc := range snap.Accounts {
		sc := domain.ScoreAccount(acc, acc.Services, asOf)
		scoredList = append(scoredList, scoredRow{acc: acc, scored: sc})
		if sc.RiskScore != nil && *sc.RiskScore >= domain.HighRiskThreshold && sc.ExpectedLossMinor != nil {
			highRiskLossMinor += *sc.ExpectedLossMinor
		}
		candidates = append(candidates, domain.SplitCandidate{
			AccountID:         int64(i + 1),
			ExternalID:        acc.ExternalID,
			RiskScore:         sc.RiskScore,
			ExpectedLossMinor: sc.ExpectedLossValue(),
			LossBucket:        sc.LossBucket,
		})
	}

	assignments := domain.AssignCohorts(candidates, nil, domain.SplitOptions{
		ControlPercent: 30,
	})
	cohortByID := make(map[string]string, len(assignments))
	workCnt, ctrlCnt := 0, 0
	for _, a := range assignments {
		cohortByID[a.ExternalID] = a.Cohort
		if a.Cohort == domain.CohortControl {
			ctrlCnt++
		} else {
			workCnt++
		}
	}

	type sortablePreview struct {
		lossMinor  int64
		externalID string
		row        landingPreviewRow
	}
	sortable := make([]sortablePreview, 0, len(assignments))
	for _, item := range scoredList {
		cohort, ok := cohortByID[item.acc.ExternalID]
		if !ok || item.scored.RiskScore == nil {
			continue
		}
		name := item.acc.ExternalID
		if item.acc.DisplayName != nil && strings.TrimSpace(*item.acc.DisplayName) != "" {
			name = strings.TrimSpace(*item.acc.DisplayName)
		}
		sortable = append(sortable, sortablePreview{
			lossMinor:  item.scored.ExpectedLossValue(),
			externalID: item.acc.ExternalID,
			row: landingPreviewRow{
				DisplayName: name,
				Reason:      item.scored.RiskReason,
				LossText:    domain.FormatMoneyMinor(item.scored.ExpectedLossValue(), domain.DefaultCurrency),
				Score:       *item.scored.RiskScore,
				Cohort:      cohort,
			},
		})
	}
	sort.Slice(sortable, func(i, j int) bool {
		if sortable[i].lossMinor != sortable[j].lossMinor {
			return sortable[i].lossMinor > sortable[j].lossMinor
		}
		return sortable[i].externalID < sortable[j].externalID
	})
	topRows := make([]landingPreviewRow, 0, 3)
	for i := 0; i < len(sortable) && i < 3; i++ {
		topRows = append(topRows, sortable[i].row)
	}

	wholeRubMinor := ((highRiskLossMinor + 50) / 100) * 100
	riskLossText := strings.Replace(domain.FormatMoneyMinor(wholeRubMinor, domain.DefaultCurrency), ",00 ", " ", 1)

	return landingPreviewData{
		AccountsTotal: len(snap.Accounts),
		RiskLossText:  riskLossText,
		WorkCount:     workCnt,
		ControlCount:  ctrlCnt,
		TopRows:       topRows,
	}
}

type landingPageData struct {
	basePageData
	FeedbackURL           string
	FeedbackSuccess       bool
	FeedbackError         string
	RoleInput             string
	MessageInput          string
	ConsentChecked        bool
	DefaultControlPercent int
	SelectedQueueMode     string
	Preview               landingPreviewData
	FAQItems              []landingFAQItem
}

type feedbackResultView struct {
	Status  string // "" | "ok" | "error"
	Message string
}

func (d landingPageData) FeedbackView() feedbackResultView {
	if d.FeedbackSuccess {
		return feedbackResultView{
			Status:  "ok",
			Message: feedbackSuccessMessage,
		}
	}
	if d.FeedbackError != "" {
		return feedbackResultView{
			Status:  "error",
			Message: d.FeedbackError,
		}
	}
	return feedbackResultView{}
}

func (s *Server) handleRootPublicOrIndex(w http.ResponseWriter, r *http.Request) {
	if sess, ok := s.sessionFromRequest(r); ok && sess.Authenticated {
		s.requireAuth(http.HandlerFunc(s.handleIndex)).ServeHTTP(w, r)
		return
	}
	s.handleLandingGet(w, r)
}

func (s *Server) handleLandingGet(w http.ResponseWriter, r *http.Request) {
	if !s.cfg.PublicLanding {
		http.NotFound(w, r)
		return
	}

	if allowed, retryAfter := s.landingIPLimiter.AllowAndRecord(s.clientIP(r)); !allowed {
		secs := retryAfterSeconds(retryAfter)
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		if s.logger != nil {
			s.logger.Warn("landing rate limited", "retry_after_sec", secs)
		}
		http.Error(w, fmt.Sprintf("Слишком много запросов. Повторите попытку через %d сек.", secs), http.StatusTooManyRequests)
		return
	}

	sess, ok := s.sessionFromRequest(r)
	if !ok || !sess.Authenticated {
		var err error
		sess, err = s.ensurePreAuthSession(w, r)
		if err != nil {
			s.logger.Error("create pre-auth session for landing failed", "err", err)
			http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			return
		}
	}

	s.recordProductEvent(r, "landing_view")

	metaDesc, ogTitle, ogDesc, ogURL, ogImage := s.publicPageMeta("/", landingOGTitle, landingMetaDescription)

	s.renderPage(w, http.StatusOK, "landing.html", landingPageData{
		basePageData: basePageData{
			Title:           landingPageTitle,
			Authenticated:   sess.Authenticated,
			OperatorName:    sess.OperatorName,
			CSRFToken:       sess.CSRFToken,
			DemoMode:        s.cfg.DemoMode,
			PublicLanding:   s.cfg.PublicLanding,
			IsLanding:       true,
			NoIndex:         !s.cfg.PublicLanding,
			MetaDescription: metaDesc,
			CanonicalURL:    ogURL,
			OGTitle:         ogTitle,
			OGDescription:   ogDesc,
			OGURL:           ogURL,
			OGImage:         ogImage,
			OGImageAlt:      landingOGImageAlt,
			JSONLD:          buildLandingJSONLD(s.publicOrigin(), landingMetaDescription, landingFAQItems),
		},
		FeedbackURL:           s.cfg.FeedbackURL,
		FeedbackSuccess:       r.URL.Query().Get("feedback") == "ok",
		DefaultControlPercent: s.defaultControlPercent(),
		SelectedQueueMode:     queueModeFromControlPercent(s.defaultControlPercent()),
		Preview:               getDemoLandingPreview(),
		FAQItems:              landingFAQItems,
	})
}

func (s *Server) handlePrivacyGet(w http.ResponseWriter, r *http.Request) {
	s.renderLegalPage(w, r, "privacy.html", "Политика обработки персональных данных", "privacy")
}

func (s *Server) handleTermsGet(w http.ResponseWriter, r *http.Request) {
	s.renderLegalPage(w, r, "terms.html", "Пользовательское соглашение", "terms")
}

func (s *Server) handleConsentGet(w http.ResponseWriter, r *http.Request) {
	s.renderLegalPage(w, r, "consent.html", "Согласие на обработку персональных данных", "consent")
}

func (s *Server) handleContactsRequisitesGet(w http.ResponseWriter, r *http.Request) {
	s.renderLegalPage(w, r, "contacts_requisites.html", "Контакты и реквизиты", "contacts-requisites")
}

type legalPageData struct {
	basePageData
	OperatorName       string
	OperatorStatus     string
	OperatorINN        string
	OperatorOGRN       string
	OperatorAddress    string
	OperatorEmail      string
	OperatorEmailValid bool
	ConsentVersion     string
	ConsentDateRU      string
}

func isValidOperatorEmail(email string) bool {
	if email == "" || strings.TrimSpace(email) != email {
		return false
	}
	if strings.ContainsAny(email, " \t\r\n<>\"'(),:;[]\\?&#/%") {
		return false
	}
	addr, err := mail.ParseAddress(email)
	if err != nil || addr.Address != email {
		return false
	}
	at := strings.LastIndexByte(email, '@')
	if at <= 0 || at >= len(email)-1 {
		return false
	}
	domainPart := email[at+1:]
	if !strings.Contains(domainPart, ".") || strings.HasPrefix(domainPart, ".") || strings.HasSuffix(domainPart, ".") {
		return false
	}
	return true
}

func (s *Server) publicOrigin() string {
	if len(s.cfg.TrustedOrigins) == 0 {
		return ""
	}
	return strings.TrimRight(strings.TrimSpace(s.cfg.TrustedOrigins[0]), "/")
}

func (s *Server) publicPageMeta(pagePath, ogTitle, description string) (metaDesc, outTitle, outDesc, ogURL, ogImage string) {
	normalizedPath := "/" + strings.TrimLeft(strings.TrimSpace(pagePath), "/")

	origin := s.publicOrigin()
	if origin != "" {
		ogURL = origin + normalizedPath
		ogImage = origin + "/static/og-cover.png"
	} else {
		ogURL = ""
		ogImage = "/static/og-cover.png"
	}
	return description, ogTitle, description, ogURL, ogImage
}

type sitemapURLSet struct {
	XMLName xml.Name     `xml:"http://www.sitemaps.org/schemas/sitemap/0.9 urlset"`
	URLs    []sitemapURL `xml:"url"`
}

type sitemapURL struct {
	Loc string `xml:"loc"`
}

func (s *Server) handleRobotsTxtGet(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	if !s.cfg.PublicLanding {
		_, _ = w.Write([]byte("User-agent: *\nDisallow: /\n"))
		return
	}
	const allowDisallowRules = "" +
		"Allow: /$\n" +
		"Allow: /landing\n" +
		"Allow: /llms.txt\n" +
		"Allow: /privacy\n" +
		"Allow: /terms\n" +
		"Allow: /consent\n" +
		"Allow: /contacts-requisites\n" +
		"Allow: /tools/\n" +
		"Allow: /static/\n" +
		"Disallow: /queue\n" +
		"Disallow: /import\n" +
		"Disallow: /customers/\n" +
		"Disallow: /report\n" +
		"Disallow: /login\n" +
		"Disallow: /logout\n" +
		"Disallow: /admin/\n" +
		"Disallow: /demo/\n" +
		"Disallow: /feedback\n"

	var b strings.Builder
	b.WriteString("User-agent: *\n")
	b.WriteString("User-agent: Googlebot\n")
	b.WriteString("User-agent: Bingbot\n")
	b.WriteString("User-agent: OAI-SearchBot\n")
	b.WriteString("User-agent: GPTBot\n")
	b.WriteString("User-agent: ChatGPT-User\n")
	b.WriteString("User-agent: PerplexityBot\n")
	b.WriteString("User-agent: ClaudeBot\n")
	b.WriteString("User-agent: Google-Extended\n")
	b.WriteString(allowDisallowRules)
	b.WriteString("\nUser-agent: Yandex\n")
	b.WriteString(allowDisallowRules)
	b.WriteString("Clean-param: utm_source&utm_medium&utm_campaign&utm_content&utm_term&feedback /\n")
	if origin := s.publicOrigin(); origin != "" {
		b.WriteString("\nSitemap: ")
		b.WriteString(origin)
		b.WriteString("/sitemap.xml\n")
	}
	_, _ = w.Write([]byte(b.String()))
}

func (s *Server) handleSitemapXMLGet(w http.ResponseWriter, r *http.Request) {
	if !s.cfg.PublicLanding {
		http.NotFound(w, r)
		return
	}
	origin := s.publicOrigin()
	if origin == "" {
		http.NotFound(w, r)
		return
	}
	doc := sitemapURLSet{
		URLs: []sitemapURL{
			{Loc: origin + "/"},
			{Loc: origin + "/tools/csv-check"},
			{Loc: origin + "/privacy"},
			{Loc: origin + "/terms"},
			{Loc: origin + "/consent"},
			{Loc: origin + "/contacts-requisites"},
		},
	}
	payload, err := xml.MarshalIndent(doc, "", "  ")
	if err != nil {
		if s.logger != nil {
			s.logger.Error("marshal sitemap.xml failed", "err", err)
		}
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	_, _ = w.Write([]byte(xml.Header))
	_, _ = w.Write(payload)
	_, _ = w.Write([]byte("\n"))
}

func (s *Server) renderLegalPage(w http.ResponseWriter, r *http.Request, pageName, title, activeNav string) {
	if !s.cfg.PublicLanding && !s.cfg.DemoMode {
		http.NotFound(w, r)
		return
	}
	sess, _ := s.sessionFromRequest(r)
	base := s.baseData(sess, title, activeNav)
	base.IsLanding = true
	base.NoIndex = !s.cfg.PublicLanding
	base.OGImageAlt = landingOGImageAlt
	desc := legalMetaDescription
	switch activeNav {
	case "privacy":
		desc = privacyMetaDescription
	case "terms":
		desc = termsMetaDescription
	case "consent":
		desc = consentMetaDescription
	case "contacts-requisites":
		desc = contactsMetaDescription
	}
	base.MetaDescription, base.OGTitle, base.OGDescription, base.OGURL, base.OGImage = s.publicPageMeta(
		r.URL.Path, title+" — NoRisk", desc,
	)
	base.CanonicalURL = base.OGURL
	base.JSONLD = buildLegalJSONLD(s.publicOrigin(), r.URL.Path, title, desc)

	email := strings.TrimSpace(s.cfg.OperatorEmail)
	data := legalPageData{
		basePageData:       base,
		OperatorName:       strings.TrimSpace(s.cfg.OperatorName),
		OperatorStatus:     strings.TrimSpace(s.cfg.OperatorStatus),
		OperatorINN:        strings.TrimSpace(s.cfg.OperatorINN),
		OperatorOGRN:       strings.TrimSpace(s.cfg.OperatorOGRN),
		OperatorAddress:    strings.TrimSpace(s.cfg.OperatorAddress),
		OperatorEmail:      email,
		OperatorEmailValid: isValidOperatorEmail(email),
		ConsentVersion:     consentDocumentVersion,
		ConsentDateRU:      consentDocumentDateRU,
	}
	s.renderPage(w, http.StatusOK, pageName, data)
}

func (s *Server) handleLLMsTxtGet(w http.ResponseWriter, r *http.Request) {
	if !s.cfg.PublicLanding {
		http.NotFound(w, r)
		return
	}
	origin := s.publicOrigin()
	if origin == "" {
		http.NotFound(w, r)
		return
	}
	var b strings.Builder
	b.WriteString("# NoRisk\n\n")
	b.WriteString("> Сервис контроля рисков оттока клиентов для хостинг-провайдеров на BILLmanager и CSV (152-ФЗ).\n\n")
	b.WriteString("## Ключевые факты\n")
	b.WriteString("- Целевая аудитория: малые и средние хостинг-провайдеры РФ и СНГ на BILLmanager 6 и других биллингах с CSV-выгрузкой.\n")
	b.WriteString("- Скоринг и приоритет: оценка 0–100 по 5 факторам риска, сортировка очереди по оценке потерь MRR в рублях и явный статус «без оценки» при нехватке данных.\n")
	b.WriteString("- Формат данных: единый CSV или раздельный импорт услуг и клиентов из BILLmanager 6 (UTF-8 и Windows-1251, разделитель `,` или `;`), включая 5-колоночный режим «Только сроки и статусы».\n")
	b.WriteString("- Контроль эффекта: замороженная контрольная группа 70/30 (или режим 100/0 без контроля), отчёт по уникальным клиентам (ITT) и предохранитель при пропаже более 20% активных услуг.\n")
	b.WriteString("- Безопасность и 152-ФЗ: один бинарник на Go + SQLite WAL, установка на ваш сервер в РФ или на отдельный VPS, арендованный вашей компанией в РФ, отсутствие внешних сетевых запросов и автоотправки писем, обезличивание ПДн по запросу.\n")
	b.WriteString("- Песочница и проверка до старта: изолированная интерактивная песочница для каждой сессии на синтетических данных, бесплатная проверка формата CSV в браузере и офлайн-бэктест на обезличенной истории (`norisk backtest`), далее 30-дневный пилот по договору.\n\n")
	b.WriteString("## Для кого\n")
	b.WriteString("- Малые и средние хостинг-провайдеры РФ и СНГ на BILLmanager 6 и других биллингах с помесячной и регулярной подпиской.\n")
	b.WriteString("- Команды поддержки и удержания, которым нужна приоритизированная очередь потерь в рублях без собственного отдела аналитики.\n\n")
	b.WriteString("## Основные возможности\n")
	b.WriteString("- Приоритетная очередь рисков по оценке потерь MRR (MRR × оценочный коэффициент риска 1–70%, некалиброванный); сумма ближайшего платежа показывается отдельно.\n")
	b.WriteString("- Прозрачный скоринг 0–100 с объяснением причин и честным статусом «без оценки» при нехватке данных.\n")
	b.WriteString("- Раздельный импорт двух CSV из BILLmanager 6 (услуги + клиенты в UTF-8 и Windows-1251) и режим «Только сроки и статусы».\n")
	b.WriteString("- Замороженная контрольная группа 70/30 или режим 100/0 без контроля, сравнительный отчёт по уникальным клиентам.\n")
	b.WriteString("- Работа с учётом требований 152-ФЗ: установка на ваш сервер в РФ или на отдельный VPS, арендованный вашей компанией в РФ, обезличивание ПДн клиента, отсутствие внешних запросов.\n\n")
	b.WriteString("## Отличие от встроенного BI BILLmanager 6\n")
	b.WriteString("- Встроенный BI показывает исторические дашборды и отчёты, но не строит ежедневную очередь удержания с причинами риска, черновиками контакта и A/B-замером продлений 70/30.\n")
	b.WriteString("- NoRisk превращает выгрузки BILLmanager 6 в рабочий процесс оператора: кого звонить сегодня, почему есть риск, что написать и сколько рублей удержано.\n\n")
	b.WriteString("## Страницы\n")
	fmt.Fprintf(&b, "- [Главная и интерактивное демо](%s/)\n", origin)
	fmt.Fprintf(&b, "- [Калькулятор потерь от тихого оттока](%s/#calculator)\n", origin)
	fmt.Fprintf(&b, "- [Локальный валидатор CSV-выгрузок (совместимость с BILLmanager 6)](%s/tools/csv-check)\n", origin)
	fmt.Fprintf(&b, "- [Политика обработки ПДн](%s/privacy)\n", origin)
	fmt.Fprintf(&b, "- [Пользовательское соглашение](%s/terms)\n", origin)
	fmt.Fprintf(&b, "- [Согласие на обработку ПДн](%s/consent)\n", origin)
	fmt.Fprintf(&b, "- [Контакты и реквизиты](%s/contacts-requisites)\n", origin)

	email := strings.TrimSpace(s.cfg.OperatorEmail)
	if isValidOperatorEmail(email) {
		b.WriteString("\n## Контакты\n")
		fmt.Fprintf(&b, "- Email: %s\n", email)
	}

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	_, _ = w.Write([]byte(b.String()))
}

func (s *Server) handleFaviconIcoGet(w http.ResponseWriter, r *http.Request) {
	data, err := webassets.FS.ReadFile("static/favicon-120.png")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	_, _ = w.Write(data)
}

func buildLandingJSONLD(origin, description string, faq []landingFAQItem) template.JS {
	if origin == "" {
		return ""
	}
	faqEntities := make([]map[string]any, 0, len(faq))
	for _, item := range faq {
		faqEntities = append(faqEntities, map[string]any{
			"@type": "Question",
			"name":  item.Question,
			"acceptedAnswer": map[string]any{
				"@type": "Answer",
				"text":  item.Answer,
			},
		})
	}
	graph := map[string]any{
		"@context": "https://schema.org",
		"@graph": []map[string]any{
			{
				"@type": "Organization",
				"@id":   origin + "/#organization",
				"name":  "NoRisk",
				"url":   origin + "/",
				"logo":  origin + "/static/favicon-120.png",
			},
			{
				"@type":       "WebSite",
				"@id":         origin + "/#website",
				"url":         origin + "/",
				"name":        "NoRisk",
				"description": description,
				"inLanguage":  "ru-RU",
				"publisher": map[string]any{
					"@id": origin + "/#organization",
				},
			},
			{
				"@type":               "SoftwareApplication",
				"@id":                 origin + "/#software",
				"name":                "NoRisk",
				"applicationCategory": "BusinessApplication",
				"operatingSystem":     "Linux",
				"inLanguage":          "ru-RU",
				"description":         description,
				"url":                 origin + "/",
			},
			{
				"@type":      "FAQPage",
				"@id":        origin + "/#faq",
				"mainEntity": faqEntities,
			},
		},
	}
	raw, err := json.Marshal(graph)
	if err != nil {
		return ""
	}
	return template.JS(raw)
}

func buildLegalJSONLD(origin, pagePath, title, description string) template.JS {
	if origin == "" {
		return ""
	}
	normalizedPath := "/" + strings.TrimLeft(strings.TrimSpace(pagePath), "/")
	pageType := "WebPage"
	if normalizedPath == "/contacts-requisites" {
		pageType = "ContactPage"
	}
	pageURL := origin + normalizedPath
	graph := map[string]any{
		"@context": "https://schema.org",
		"@graph": []map[string]any{
			{
				"@type":       pageType,
				"@id":         pageURL + "#webpage",
				"url":         pageURL,
				"name":        title,
				"description": description,
				"inLanguage":  "ru-RU",
			},
			{
				"@type": "BreadcrumbList",
				"@id":   pageURL + "#breadcrumbs",
				"itemListElement": []map[string]any{
					{
						"@type":    "ListItem",
						"position": 1,
						"name":     "Главная",
						"item":     origin + "/",
					},
					{
						"@type":    "ListItem",
						"position": 2,
						"name":     title,
						"item":     pageURL,
					},
				},
			},
		},
	}
	raw, err := json.Marshal(graph)
	if err != nil {
		return ""
	}
	return template.JS(raw)
}

type toolsCSVCheckPageData struct {
	basePageData
}

func (s *Server) handleToolsCSVCheckGet(w http.ResponseWriter, r *http.Request) {
	if !s.cfg.PublicLanding {
		http.NotFound(w, r)
		return
	}

	sess, _ := s.sessionFromRequest(r)
	const title = "Локальный валидатор CSV-выгрузок (совместимость с BILLmanager 6)"
	const desc = "Бесплатная проверка CSV-выгрузок BILLmanager 6 и других биллингов в браузере без отправки данных на сервер (152-ФЗ): кодировка UTF-8 и Windows-1251, разделитель, обязательные колонки, даты, цены и режим «Только сроки и статусы»."

	base := s.baseData(sess, title, "tools-csv-check")
	base.IsLanding = true
	base.NoIndex = !s.cfg.PublicLanding
	base.OGImageAlt = landingOGImageAlt
	base.MetaDescription, base.OGTitle, base.OGDescription, base.OGURL, base.OGImage = s.publicPageMeta(
		"/tools/csv-check", title+" — NoRisk", desc,
	)
	base.CanonicalURL = base.OGURL
	base.JSONLD = buildToolsCSVCheckJSONLD(s.publicOrigin(), title, desc)

	s.renderPage(w, http.StatusOK, "tools_csv_check.html", toolsCSVCheckPageData{
		basePageData: base,
	})
}

func buildToolsCSVCheckJSONLD(origin, title, description string) template.JS {
	if origin == "" {
		return ""
	}
	pageURL := origin + "/tools/csv-check"
	graph := map[string]any{
		"@context": "https://schema.org",
		"@graph": []map[string]any{
			{
				"@type":               "WebApplication",
				"@id":                 pageURL + "#webapp",
				"url":                 pageURL,
				"name":                title,
				"description":         description,
				"applicationCategory": "UtilitiesApplication",
				"operatingSystem":     "Any",
				"browserRequirements": "Requires JavaScript",
				"inLanguage":          "ru-RU",
				"offers": map[string]any{
					"@type":         "Offer",
					"price":         "0",
					"priceCurrency": "RUB",
				},
			},
			{
				"@type": "BreadcrumbList",
				"@id":   pageURL + "#breadcrumbs",
				"itemListElement": []map[string]any{
					{
						"@type":    "ListItem",
						"position": 1,
						"name":     "Главная",
						"item":     origin + "/",
					},
					{
						"@type":    "ListItem",
						"position": 2,
						"name":     title,
						"item":     pageURL,
					},
				},
			},
		},
	}
	raw, err := json.Marshal(graph)
	if err != nil {
		return ""
	}
	return template.JS(raw)
}

const (
	demoLatestAsOfStr    = "2026-12-08T00:00:00Z"
	demoTeamOperatorName = "Менеджер удержания"
)

var (
	demoSnap1AsOf = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	demoSnap2AsOf = time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
)

func (s *Server) demoSnapshotProgress(ctx context.Context) (totalRuns int, completed int, latestAsOf string, err error) {
	return s.demoSnapshotProgressDB(ctx, s.db)
}

func (s *Server) demoSnapshotProgressDB(ctx context.Context, db *sql.DB) (totalRuns int, completed int, latestAsOf string, err error) {
	err = db.QueryRowContext(ctx, `
		SELECT
			COUNT(1),
			COALESCE(SUM(CASE WHEN status = 'completed' THEN 1 ELSE 0 END), 0),
			COALESCE(MAX(CASE WHEN status = 'completed' THEN as_of ELSE '' END), '')
		FROM score_runs
	`).Scan(&totalRuns, &completed, &latestAsOf)
	return totalRuns, completed, latestAsOf, err
}

func (s *Server) ensureDemoSeeded(ctx context.Context, sessionID string) error {
	return s.ensureDemoSeededDB(ctx, s.db, sessionID)
}

func (s *Server) ensureDemoSeededDB(ctx context.Context, db *sql.DB, sessionID string) error {
	s.demoSeedMu.Lock()
	defer s.demoSeedMu.Unlock()

	if db == nil {
		return errors.New("database is not initialized")
	}

	totalRuns, completed, _, err := s.demoSnapshotProgressDB(ctx, db)
	if err != nil {
		return err
	}
	if completed >= 1 {
		return nil
	}

	pct := s.activeControlPercentDB(ctx, db)
	if totalRuns > 0 {
		if err := s.resetDemoTablesWithControlTxDB(ctx, db, &pct); err != nil {
			return err
		}
		if s.pendingStore != nil {
			s.pendingStore.DeleteBySession(sessionID)
		}
	} else {
		if err := storage.SetControlPercent(ctx, db, pct); err != nil {
			return err
		}
	}
	res1, err := s.importDemoSnapshotDB(ctx, db, "demo/snapshot_1.csv", demoSnap1AsOf, sessionID, &pct)
	if err != nil {
		return err
	}
	if res1.Status != domain.RunStatusCompleted {
		return errors.New("demo snapshot 1 did not complete")
	}
	return nil
}

type demoCooldownError struct {
	retryAfter time.Duration
}

func (e *demoCooldownError) Error() string {
	return fmt.Sprintf("demo destructive operation cooldown active (%s)", e.retryAfter)
}

func (s *Server) resetDemoTablesWithControlTx(ctx context.Context, controlPercent *int) error {
	return s.resetDemoTablesWithControlTxDB(ctx, s.db, controlPercent)
}

func (s *Server) resetDemoTablesWithControlTxDB(ctx context.Context, db *sql.DB, controlPercent *int) error {
	tx, err := storage.BeginImmediate(ctx, db)
	if err != nil {
		return err
	}
	defer func() {
		if tx != nil {
			_ = tx.Rollback()
		}
	}()

	deleteOrder := []string{
		`DELETE FROM service_events`,
		`DELETE FROM action_logs`,
		`DELETE FROM work_assignments`,
		`DELETE FROM services`,
		`DELETE FROM accounts`,
		`DELETE FROM score_runs`,
		`DELETE FROM erased_external_ids`,
	}
	for _, stmt := range deleteOrder {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}

	if controlPercent != nil {
		if err := storage.SetControlPercentTx(ctx, tx, *controlPercent); err != nil {
			return err
		}
	}

	if err := tx.Commit(); err != nil {
		return err
	}
	tx = nil
	return nil
}

func (s *Server) importDemoSnapshotDB(ctx context.Context, db *sql.DB, assetPath string, asOf time.Time, sessionID string, controlPercent *int) (ingest.ImportResult, error) {
	raw, err := webassets.FS.ReadFile(assetPath)
	if err != nil {
		return ingest.ImportResult{}, err
	}
	return s.importerForDB(db).ImportCSV(ctx, ingest.ImportRequest{
		Reader:         bytes.NewReader(raw),
		Source:         domain.RunSourceDemo,
		AsOf:           asOf,
		PriceUnit:      domain.PriceUnitRub,
		SessionID:      sessionID,
		ConfirmDrop:    false,
		ControlPercent: controlPercent,
	})
}

func (s *Server) importDemoBothSnapshotsDB(ctx context.Context, db *sql.DB, sessionID string, controlPercent *int) (ingest.ImportResult, ingest.ImportResult, error) {
	res1, err := s.importDemoSnapshotDB(ctx, db, "demo/snapshot_1.csv", demoSnap1AsOf, sessionID, controlPercent)
	if err != nil {
		return ingest.ImportResult{}, ingest.ImportResult{}, err
	}
	if res1.Status != domain.RunStatusCompleted {
		return ingest.ImportResult{}, ingest.ImportResult{}, errors.New("demo snapshot 1 did not complete")
	}
	if err := s.seedDemoManagerActionsDB(ctx, db); err != nil {
		return res1, ingest.ImportResult{}, err
	}
	res2, err := s.importDemoSnapshotDB(ctx, db, "demo/snapshot_2.csv", demoSnap2AsOf, sessionID, nil)
	if err != nil {
		return res1, ingest.ImportResult{}, err
	}
	if res2.Status != domain.RunStatusCompleted {
		return res1, res2, errors.New("demo snapshot 2 did not complete")
	}
	return res1, res2, nil
}

// advanceDemoToDay8 transitions the demo sandbox from Day 1 (or empty DB) to Day 8:
// seeds deterministic team actions for untouched work-cohort accounts while preserving
// any user-recorded actions, then imports demo/snapshot_2.csv. Idempotent when Day 8
// is already loaded. Caller must hold s.demoSeedMu.
func (s *Server) advanceDemoToDay8(ctx context.Context, sessionID string) (advanced bool, res ingest.ImportResult, err error) {
	return s.advanceDemoToDay8DB(ctx, s.db, sessionID)
}

func (s *Server) advanceDemoToDay8DB(ctx context.Context, db *sql.DB, sessionID string) (advanced bool, res ingest.ImportResult, err error) {
	totalRuns, completed, latestAsOf, err := s.demoSnapshotProgressDB(ctx, db)
	if err != nil {
		return false, ingest.ImportResult{}, err
	}
	if completed >= 2 && latestAsOf >= demoLatestAsOfStr {
		return false, ingest.ImportResult{}, nil
	}
	if completed == 0 {
		pct := s.activeControlPercentDB(ctx, db)
		if totalRuns > 0 {
			if err := s.resetDemoTablesWithControlTxDB(ctx, db, &pct); err != nil {
				return false, ingest.ImportResult{}, err
			}
			if s.pendingStore != nil {
				s.pendingStore.DeleteBySession(sessionID)
			}
		} else {
			if err := storage.SetControlPercent(ctx, db, pct); err != nil {
				return false, ingest.ImportResult{}, err
			}
		}
		res1, err := s.importDemoSnapshotDB(ctx, db, "demo/snapshot_1.csv", demoSnap1AsOf, sessionID, &pct)
		if err != nil {
			return false, ingest.ImportResult{}, err
		}
		if res1.Status != domain.RunStatusCompleted {
			return false, ingest.ImportResult{}, errors.New("demo snapshot 1 did not complete")
		}
	}

	if err := s.seedDemoManagerActionsDB(ctx, db); err != nil {
		return false, ingest.ImportResult{}, err
	}
	res2, err := s.importDemoSnapshotDB(ctx, db, "demo/snapshot_2.csv", demoSnap2AsOf, sessionID, nil)
	if err != nil {
		return false, res2, err
	}
	if res2.Status != domain.RunStatusCompleted {
		return false, res2, errors.New("demo snapshot 2 did not complete")
	}
	return true, res2, nil
}

// seedDemoManagerActionsDB inserts deterministic manager actions dated 2026-12-02..2026-12-06
// for work/vip_work accounts that do not yet have any action_logs entries.
// Control-cohort accounts are strictly excluded.
func (s *Server) seedDemoManagerActionsDB(ctx context.Context, db *sql.DB) error {
	type workRow struct {
		accountID         int64
		externalID        string
		expectedLossMinor int64
		hasAction         bool
	}
	rows, err := db.QueryContext(ctx, `
		SELECT a.id, a.external_id, wa.expected_loss_minor,
		       EXISTS (SELECT 1 FROM action_logs al WHERE al.assignment_id = wa.id) AS has_action
		FROM work_assignments wa
		JOIN accounts a ON a.id = wa.account_id
		WHERE wa.is_active = 1
		  AND a.erased_at IS NULL
		  AND wa.cohort IN ('work', 'vip_work')
		ORDER BY wa.expected_loss_minor DESC, a.external_id ASC
	`)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()

	var workAccounts []workRow
	for rows.Next() {
		var r workRow
		var hasInt int
		if err := rows.Scan(&r.accountID, &r.externalID, &r.expectedLossMinor, &hasInt); err != nil {
			return err
		}
		r.hasAction = hasInt != 0
		workAccounts = append(workAccounts, r)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	_ = rows.Close()
	if len(workAccounts) == 0 {
		return nil
	}

	type prevSvc struct {
		externalID string
		expiresAt  time.Time
	}
	prevByAcc := make(map[int64][]prevSvc, len(workAccounts))
	svcRows, err := db.QueryContext(ctx, `
		SELECT s.account_id, s.external_id, s.expires_at
		FROM services s
		JOIN work_assignments wa ON wa.account_id = s.account_id AND wa.is_active = 1
		JOIN accounts a ON a.id = wa.account_id
		WHERE a.erased_at IS NULL
		  AND wa.cohort IN ('work', 'vip_work')
		  AND s.status IN ('active', 'suspended')
	`)
	if err != nil {
		return err
	}
	defer func() { _ = svcRows.Close() }()

	for svcRows.Next() {
		var accID int64
		var extID, expStr string
		if err := svcRows.Scan(&accID, &extID, &expStr); err != nil {
			return err
		}
		expAt, err := domain.ParseUTC(expStr)
		if err != nil {
			return err
		}
		prevByAcc[accID] = append(prevByAcc[accID], prevSvc{externalID: extID, expiresAt: expAt})
	}
	if err := svcRows.Err(); err != nil {
		return err
	}
	_ = svcRows.Close()

	raw2, err := webassets.FS.ReadFile("demo/snapshot_2.csv")
	if err != nil {
		return err
	}
	snap2, err := domain.ParseCSV(bytes.NewReader(raw2), domain.CSVParseOptions{
		PriceUnit: domain.PriceUnitRub,
		Currency:  domain.DefaultCurrency,
	})
	if err != nil {
		return err
	}
	snap2Services := make(map[string]domain.ParsedService, len(snap2.Accounts)*2)
	for _, acc := range snap2.Accounts {
		for _, svc := range acc.Services {
			snap2Services[svc.ExternalID] = svc
		}
	}

	var renewedList, mixedList, churnedList []workRow
	for _, wr := range workAccounts {
		var hasRenewed, hasChurned bool
		for _, prev := range prevByAcc[wr.accountID] {
			inc, found := snap2Services[prev.externalID]
			if !found || inc.Status == domain.ServiceStatusCancelled || inc.Status == domain.ServiceStatusDeleted {
				hasChurned = true
			} else if inc.ExpiresAt.UTC().Truncate(time.Second).After(prev.expiresAt.UTC().Truncate(time.Second)) {
				hasRenewed = true
			}
		}
		switch {
		case hasRenewed && hasChurned:
			mixedList = append(mixedList, wr)
		case hasRenewed:
			renewedList = append(renewedList, wr)
		case hasChurned:
			churnedList = append(churnedList, wr)
		}
	}

	renewedNotes := []struct {
		note string
		tag  string
	}{
		{note: "Созвонились, клиент подтвердил продление", tag: domain.ReasonTagWillRenew},
		{note: "Отправили счёт на продление и согласовали оплату", tag: domain.ReasonTagAccountingDelay},
		{note: "Обсудили нагрузку в тикете, продлил тариф", tag: domain.ReasonTagWillRenew},
		{note: "Напомнили о дате списания, оплата прошла", tag: domain.ReasonTagPaymentFailed},
		{note: "Уточнили условия тарифа, клиент продлил услуги", tag: domain.ReasonTagPrice},
	}
	churnedNotes := []struct {
		note string
		tag  string
	}{
		{note: "Связались по телефону, клиент планирует закрытие проекта", tag: domain.ReasonTagProjectClosed},
		{note: "Предложили перенос на младший тариф, клиент отказался", tag: domain.ReasonTagPrice},
		{note: "Клиент переходит на другую площадку", tag: domain.ReasonTagCompetitor},
		{note: "Были обращения в поддержку, продление не подтверждено", tag: domain.ReasonTagSupportIssue},
	}
	skippedNotes := []string{
		"Нет ответа по телефону, перенесли контакт",
		"Не удалось дозвониться, оставили на повторный звонок",
	}

	type plannedAction struct {
		row       workRow
		status    string
		note      string
		reasonTag string
	}
	var planned []plannedAction

	noActionRenewed := 0
	if len(renewedList) >= 4 {
		noActionRenewed = len(renewedList) / 10
		if noActionRenewed < 3 {
			noActionRenewed = 3
		}
	}
	skipRenewedIdx := -1
	if len(renewedList)-noActionRenewed >= 2 {
		skipRenewedIdx = len(renewedList) - noActionRenewed - 1
	}
	for i, wr := range renewedList {
		if i >= len(renewedList)-noActionRenewed {
			continue
		}
		if i == skipRenewedIdx {
			planned = append(planned, plannedAction{
				row:    wr,
				status: domain.ActionStatusSkipped,
				note:   skippedNotes[len(planned)%len(skippedNotes)],
			})
			continue
		}
		entry := renewedNotes[i%len(renewedNotes)]
		planned = append(planned, plannedAction{
			row:       wr,
			status:    domain.ActionStatusContacted,
			note:      entry.note,
			reasonTag: entry.tag,
		})
	}

	for i, wr := range mixedList {
		entry := renewedNotes[(i+2)%len(renewedNotes)]
		planned = append(planned, plannedAction{
			row:       wr,
			status:    domain.ActionStatusContacted,
			note:      entry.note,
			reasonTag: entry.tag,
		})
	}

	contactedChurned := (len(churnedList) + 1) * 4 / 10
	skippedChurned := 0
	if len(churnedList)-contactedChurned >= 3 {
		skippedChurned = 2
	}
	for i, wr := range churnedList {
		if i < contactedChurned {
			entry := churnedNotes[i%len(churnedNotes)]
			planned = append(planned, plannedAction{
				row:       wr,
				status:    domain.ActionStatusContacted,
				note:      entry.note,
				reasonTag: entry.tag,
			})
		} else if i < contactedChurned+skippedChurned {
			planned = append(planned, plannedAction{
				row:    wr,
				status: domain.ActionStatusSkipped,
				note:   skippedNotes[i%len(skippedNotes)],
			})
		}
	}

	for idx, act := range planned {
		if act.row.hasAction {
			continue
		}
		actionTime := time.Date(2026, 12, 2+(idx%5), 10+(idx%8), (idx*7)%60, 0, 0, time.UTC)
		svc := cohort.NewService(db).WithClock(func() time.Time { return actionTime })
		if _, err := svc.RecordAction(ctx, cohort.ActionRequest{
			AccountID:  act.row.accountID,
			OperatorID: demoTeamOperatorName,
			Status:     act.status,
			Note:       act.note,
			ReasonTag:  act.reasonTag,
		}); err != nil {
			return err
		}
	}

	return nil
}

func (s *Server) handleDemoStartPost(w http.ResponseWriter, r *http.Request) {
	if !s.cfg.DemoMode {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	if !s.validateOriginOrReferer(r) {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	if requestMediaType(r) == "multipart/form-data" {
		http.Error(w, "Unsupported Media Type", http.StatusUnsupportedMediaType)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxFormBodyBytes)

	sess, ok := s.sessionFromRequest(r)
	if !ok {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}

	providedCSRF, err := extractCSRFToken(r, false)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			http.Error(w, "Request Entity Too Large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	if !tokensMatch(sess.CSRFToken, providedCSRF) {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}

	if err := r.ParseForm(); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			http.Error(w, "Request Entity Too Large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}

	if allowed, retryAfter := s.demoStartIPLimiter.AllowAndRecord(s.clientIP(r)); !allowed {
		secs := retryAfterSeconds(retryAfter)
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		if s.logger != nil {
			s.logger.Warn("demo start rate limited", "retry_after_sec", secs)
		}
		http.Error(w, fmt.Sprintf("Слишком много запусков демо с вашего IP. Повторите попытку через %d сек.", secs), http.StatusTooManyRequests)
		return
	}

	rawMode := strings.TrimSpace(r.PostFormValue("queue_mode"))
	desiredPct := s.defaultControlPercent()
	hasExplicitMode := false
	if rawMode != "" {
		parsedPct, modeOK := s.parseQueueMode(rawMode)
		if !modeOK {
			http.Error(w, "Bad Request", http.StatusBadRequest)
			return
		}
		desiredPct = parsedPct
		hasExplicitMode = true
	}

	cooldownRedirect := false
	s.demoDestructiveMu.Lock()
	if hasExplicitMode && desiredPct != s.lastDemoStartMode {
		if s.cfg.DemoMode && s.cfg.PublicLanding && s.cfg.DemoDestructiveCooldown > 0 && s.demoDestructiveGlobalLimiter != nil {
			if allowed, retryAfter := s.demoDestructiveGlobalLimiter.Allow("global"); !allowed {
				if s.logger != nil {
					s.logger.Warn("demo start mode change cooldown active, redirecting into active demo",
						"retry_after_sec", retryAfterSeconds(retryAfter))
				}
				cooldownRedirect = true
				desiredPct = s.lastDemoStartMode
			} else {
				s.demoDestructiveGlobalLimiter.RecordFailure("global")
				s.lastDemoStartMode = desiredPct
			}
		} else {
			s.lastDemoStartMode = desiredPct
		}
	}
	s.demoDestructiveMu.Unlock()

	tplName := templateNameForDemo(s.cfg.DemoAutoSeed, desiredPct)
	if !s.cfg.DemoAutoSeed {
		// /demo/start from public landing always provisions a seeded Day 1 sandbox for the chosen mode.
		tplName = templateNameForDemo(true, desiredPct)
	}

	sandboxMissing := sess.Authenticated && !sess.SandboxReadOnly && (sess.SandboxID == "" || (s.sandboxes != nil && !s.sandboxes.Exists(sess.SandboxID)))
	if !sess.Authenticated || sandboxMissing {
		authMeta := s.newDemoAuthMeta(defaultDemoOperatorName, tplName, s.clientIP(r))
		authSess, err := s.sessions.RotateToAuthenticatedWithMeta(sess.ID, authMeta)
		if err != nil {
			if authMeta.SandboxID != "" && s.sandboxes != nil {
				s.sandboxes.Delete(authMeta.SandboxID)
			}
			s.logger.Error("rotate session on demo start failed", "err", err)
			http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			return
		}
		s.setSessionCookie(w, r, authSess)
	} else if !cooldownRedirect && hasExplicitMode && !sess.SandboxReadOnly && s.sandboxes != nil {
		unlockOp := s.sandboxes.LockOp(sess.SandboxID)
		err := s.sandboxes.ResetSandbox(r.Context(), sess.SandboxID, tplName)
		unlockOp()
		if errors.Is(err, ErrSandboxNotFound) {
			authMeta := s.newDemoAuthMeta(defaultDemoOperatorName, tplName, s.clientIP(r))
			authSess, rotErr := s.sessions.RotateToAuthenticatedWithMeta(sess.ID, authMeta)
			if rotErr != nil {
				if authMeta.SandboxID != "" && s.sandboxes != nil {
					s.sandboxes.Delete(authMeta.SandboxID)
				}
				s.logger.Error("rotate session on expired demo start failed", "err", rotErr)
				http.Error(w, "Internal Server Error", http.StatusInternalServerError)
				return
			}
			s.setSessionCookie(w, r, authSess)
		} else if err != nil {
			s.handleSandboxAcquireError(w, r, sess, err, "reset demo sandbox on demo start failed")
			return
		}
	}

	s.recordProductEvent(r, "demo_start")
	if cooldownRedirect {
		http.Redirect(w, r, "/queue?cooldown=1", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/queue", http.StatusSeeOther)
}

func (s *Server) handleFeedbackPost(w http.ResponseWriter, r *http.Request) {
	if !s.cfg.PublicLanding {
		http.NotFound(w, r)
		return
	}
	if !s.validateOriginOrReferer(r) {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	if requestMediaType(r) == "multipart/form-data" {
		http.Error(w, "Unsupported Media Type", http.StatusUnsupportedMediaType)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxFormBodyBytes)

	sess, ok := s.sessionFromRequest(r)
	if !ok {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}

	providedCSRF, err := extractCSRFToken(r, false)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			http.Error(w, "Request Entity Too Large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	if !tokensMatch(sess.CSRFToken, providedCSRF) {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}

	if err := r.ParseForm(); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			http.Error(w, "Request Entity Too Large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}

	// Honeypot check: silently acknowledge without persisting.
	if strings.TrimSpace(r.PostFormValue("website")) != "" {
		s.renderFeedbackSuccess(w, r)
		return
	}

	clientIP := s.clientIP(r)
	if allowed, retryAfter := s.feedbackIPLimiter.AllowAndRecord(clientIP); !allowed {
		secs := retryAfterSeconds(retryAfter)
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		if s.logger != nil {
			s.logger.Warn("feedback IP rate limited", "retry_after_sec", secs)
		}
		s.renderFeedbackError(w, r, sess, http.StatusTooManyRequests, "Слишком много отправок с вашего IP. Попробуйте снова позже.", "", "", false)
		return
	}

	rateLimitKey := sess.ID
	if allowed, retryAfter := s.feedbackLimiter.Allow(rateLimitKey); !allowed {
		secs := retryAfterSeconds(retryAfter)
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		s.renderFeedbackError(w, r, sess, http.StatusTooManyRequests, "Слишком много отправок. Попробуйте снова позже.", "", "", false)
		return
	}

	if allowed, retryAfter := s.feedbackGlobalLimiter.Allow("global"); !allowed {
		secs := retryAfterSeconds(retryAfter)
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		if s.logger != nil {
			s.logger.Warn("feedback global rate limited", "retry_after_sec", secs)
		}
		s.renderFeedbackError(w, r, sess, http.StatusTooManyRequests, "Превышен общий лимит отправки отзывов. Попробуйте снова позже.", "", "", false)
		return
	}

	roleOrContact := strings.TrimSpace(r.PostFormValue("role_or_contact"))
	message := strings.TrimSpace(r.PostFormValue("message"))
	sourcePage := normalizeSourcePage(r.PostFormValue("source_page"))
	consentAccepted := isConsentAccepted(r.PostFormValue("privacy_consent"))

	if utf8.RuneCountInString(roleOrContact) > maxFeedbackRoleRunes {
		s.renderFeedbackError(w, r, sess, http.StatusUnprocessableEntity,
			"Поле «Роль или контакт» должно быть не длиннее 160 символов.", roleOrContact, message, consentAccepted)
		return
	}

	msgLen := utf8.RuneCountInString(message)
	if msgLen < minFeedbackMsgRunes || msgLen > maxFeedbackMsgRunes {
		s.renderFeedbackError(w, r, sess, http.StatusUnprocessableEntity,
			"Сообщение должно содержать от 3 до 2000 символов.", roleOrContact, message, consentAccepted)
		return
	}

	if !consentAccepted {
		s.renderFeedbackError(w, r, sess, http.StatusUnprocessableEntity,
			"Подтвердите согласие на обработку персональных данных.", roleOrContact, message, false)
		return
	}

	if s.db == nil {
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	consentAcceptedAt := s.now().UTC().Format(time.RFC3339)
	if _, err := s.db.ExecContext(r.Context(), `
		INSERT INTO feedback_entries (role_or_contact, message, source_page, consent_accepted_at, consent_version)
		VALUES (?, ?, ?, ?, ?)
	`, roleOrContact, message, sourcePage, consentAcceptedAt, consentDocumentVersion); err != nil {
		s.logger.Error("insert feedback entry failed", "err", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	s.recordProductEvent(r, "feedback_submit")
	s.feedbackLimiter.RecordFailure(rateLimitKey)
	s.feedbackGlobalLimiter.RecordFailure("global")
	s.logger.Info("feedback submitted", "source_page", sourcePage, "message_len", msgLen)

	s.renderFeedbackSuccess(w, r)
}

func (s *Server) renderFeedbackSuccess(w http.ResponseWriter, r *http.Request) {
	if isHTMX(r) {
		s.renderBlock(w, http.StatusOK, "landing.html", "feedback_result", feedbackResultView{
			Status:  "ok",
			Message: feedbackSuccessMessage,
		})
		return
	}
	http.Redirect(w, r, "/landing?feedback=ok#feedback", http.StatusSeeOther)
}

func (s *Server) renderFeedbackError(
	w http.ResponseWriter,
	r *http.Request,
	sess Session,
	status int,
	errMsg string,
	roleInput string,
	messageInput string,
	consentChecked bool,
) {
	if isHTMX(r) {
		s.renderBlock(w, status, "landing.html", "feedback_result", feedbackResultView{
			Status:  "error",
			Message: errMsg,
		})
		return
	}
	metaDesc, ogTitle, ogDesc, ogURL, ogImage := s.publicPageMeta("/", landingOGTitle, landingMetaDescription)
	s.renderPage(w, status, "landing.html", landingPageData{
		basePageData: basePageData{
			Title:           landingPageTitle,
			Authenticated:   sess.Authenticated,
			OperatorName:    sess.OperatorName,
			CSRFToken:       sess.CSRFToken,
			DemoMode:        s.cfg.DemoMode,
			PublicLanding:   s.cfg.PublicLanding,
			IsLanding:       true,
			NoIndex:         !s.cfg.PublicLanding,
			MetaDescription: metaDesc,
			CanonicalURL:    ogURL,
			OGTitle:         ogTitle,
			OGDescription:   ogDesc,
			OGURL:           ogURL,
			OGImage:         ogImage,
			OGImageAlt:      landingOGImageAlt,
			JSONLD:          buildLandingJSONLD(s.publicOrigin(), landingMetaDescription, landingFAQItems),
		},
		FeedbackURL:           s.cfg.FeedbackURL,
		FeedbackError:         errMsg,
		RoleInput:             roleInput,
		MessageInput:          messageInput,
		ConsentChecked:        consentChecked,
		DefaultControlPercent: s.defaultControlPercent(),
		SelectedQueueMode:     queueModeFromControlPercent(s.defaultControlPercent()),
		Preview:               getDemoLandingPreview(),
		FAQItems:              landingFAQItems,
	})
}

func isConsentAccepted(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "on", "yes":
		return true
	default:
		return false
	}
}

var knownBotUASubstrings = []string{
	"googlebot",
	"yandex",
	"bingbot",
	"gptbot",
	"oai-searchbot",
	"chatgpt-user",
	"perplexitybot",
	"claudebot",
	"telegrambot",
	"twitterbot",
	"facebookexternalhit",
	"slackbot",
	"applebot",
	"duckduckbot",
	"ahrefsbot",
	"semrushbot",
	"curl/",
	"wget/",
}

func isKnownBotUserAgent(ua string) bool {
	if ua == "" {
		return false
	}
	lower := strings.ToLower(ua)
	for _, sub := range knownBotUASubstrings {
		if strings.Contains(lower, sub) {
			return true
		}
	}
	return false
}

func (s *Server) recordProductEvent(r *http.Request, eventName string) {
	if !s.cfg.PublicLanding || s.db == nil {
		return
	}
	if isKnownBotUserAgent(r.Header.Get("User-Agent")) {
		return
	}
	if s.productEventGlobalLimiter != nil {
		if allowed, _ := s.productEventGlobalLimiter.AllowAndRecord("global"); !allowed {
			return
		}
	}

	var referrerHost string
	if ref := strings.TrimSpace(r.Header.Get("Referer")); ref != "" {
		if u, err := url.Parse(ref); err == nil {
			refHost := strings.ToLower(strings.Trim(u.Hostname(), "[]"))
			reqHost := extractHostname(r.Host)
			if refHost != "" && !strings.EqualFold(refHost, reqHost) {
				referrerHost = truncateRunes(refHost, maxEventReferrerRunes)
			}
		}
	}

	utmSource := truncateRunes(strings.TrimSpace(r.URL.Query().Get("utm_source")), maxEventUTMSourceRunes)
	path := truncateRunes(r.URL.Path, maxEventPathRunes)

	timeout := s.eventWriteTimeout
	if timeout <= 0 {
		timeout = productEventWriteTimeout
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()

	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO product_events (event_name, path, referrer_host, utm_source)
		VALUES (?, ?, ?, ?)
	`, eventName, path, referrerHost, utmSource); err != nil {
		s.logger.Warn("record product event failed", "event_name", eventName, "err", err)
	}
}

func extractHostname(hostPort string) string {
	trimmed := strings.TrimSpace(hostPort)
	if trimmed == "" {
		return ""
	}
	if h, _, err := net.SplitHostPort(trimmed); err == nil {
		return strings.ToLower(strings.Trim(h, "[]"))
	}
	return strings.ToLower(strings.Trim(trimmed, "[]"))
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	var b strings.Builder
	count := 0
	for _, r := range s {
		if count >= maxRunes {
			break
		}
		b.WriteRune(r)
		count++
	}
	return b.String()
}

func normalizeSourcePage(raw string) string {
	switch strings.TrimSpace(raw) {
	case "landing", "demo", "import", "queue", "report":
		return strings.TrimSpace(raw)
	default:
		return "landing"
	}
}

const (
	feedbackRetentionYears = 1
	productEventRetentionDays = 90
)

func (s *Server) cleanupRetention(ctx context.Context) error {
	if s.db == nil {
		return nil
	}
	nowFn := s.now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	now := nowFn().UTC()
	feedbackCutoff := now.AddDate(-feedbackRetentionYears, 0, 0).Format(time.RFC3339)
	eventsCutoff := now.AddDate(0, 0, -productEventRetentionDays).Format(time.RFC3339)

	fbRes, err := s.db.ExecContext(ctx, `DELETE FROM feedback_entries WHERE created_at < ?`, feedbackCutoff)
	if err != nil {
		return fmt.Errorf("delete expired feedback_entries: %w", err)
	}
	evRes, err := s.db.ExecContext(ctx, `DELETE FROM product_events WHERE created_at < ?`, eventsCutoff)
	if err != nil {
		return fmt.Errorf("delete expired product_events: %w", err)
	}

	fbDeleted, _ := fbRes.RowsAffected()
	evDeleted, _ := evRes.RowsAffected()

	capRes, capErr := s.db.ExecContext(ctx, `
		DELETE FROM product_events
		WHERE id NOT IN (
			SELECT id FROM product_events
			ORDER BY created_at DESC, id DESC
			LIMIT ?
		)
	`, maxProductEventsCap)
	if capErr != nil {
		return fmt.Errorf("cap product_events: %w", capErr)
	}
	capDeleted, _ := capRes.RowsAffected()
	evDeleted += capDeleted

	if fbDeleted > 0 {
		var busy, walPages, checkpointed int
		if cpErr := s.db.QueryRowContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE);`).Scan(&busy, &walPages, &checkpointed); cpErr != nil {
			if s.logger != nil {
				s.logger.Warn("wal_checkpoint truncate failed after feedback cleanup", "err", cpErr)
			}
		} else if busy != 0 && s.logger != nil {
			s.logger.Warn("wal_checkpoint truncate returned busy after feedback cleanup", "busy", busy)
		}
	}

	if (fbDeleted > 0 || evDeleted > 0) && s.logger != nil {
		s.logger.Info("retention cleanup completed", "feedback_deleted", fbDeleted, "events_deleted", evDeleted)
	}
	return nil
}
