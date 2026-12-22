package web

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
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
	landingPageTitle       = "Анализ рисков оттока для хостинг-провайдеров"
	landingOGTitle         = "NoRisk — контроль оттока клиентов для хостинг-провайдеров (152-ФЗ)"
	landingMetaDescription = "Контроль рисков оттока клиентов для хостинг-провайдеров на BILLmanager и CSV: очередь потерь в рублях, причина риска, контрольная группа 70/30 и соответствие 152-ФЗ."
	legalMetaDescription   = "Правовая информация и реквизиты демонстрационного стенда NoRisk для хостинг-провайдеров (152-ФЗ)."
	feedbackSuccessMessage = "Спасибо! Отзыв сохранён."
	maxEventPathRunes      = 128
	maxEventReferrerRunes  = 128
	maxEventUTMSourceRunes = 64
	maxFeedbackRoleRunes   = 160
	minFeedbackMsgRunes    = 3
	maxFeedbackMsgRunes    = 2000
)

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
		s.handleIndex(w, r)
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

	metaDesc, ogTitle, ogDesc, ogURL, ogImage := s.publicPageMeta(r.URL.Path, landingOGTitle, landingMetaDescription)

	s.renderPage(w, http.StatusOK, "landing.html", landingPageData{
		basePageData: basePageData{
			Title:           landingPageTitle,
			Authenticated:   sess.Authenticated,
			OperatorName:    sess.OperatorName,
			CSRFToken:       sess.CSRFToken,
			DemoMode:        s.cfg.DemoMode,
			PublicLanding:   s.cfg.PublicLanding,
			IsLanding:       true,
			MetaDescription: metaDesc,
			OGTitle:         ogTitle,
			OGDescription:   ogDesc,
			OGURL:           ogURL,
			OGImage:         ogImage,
		},
		FeedbackURL:           s.cfg.FeedbackURL,
		FeedbackSuccess:       r.URL.Query().Get("feedback") == "ok",
		DefaultControlPercent: s.defaultControlPercent(),
		SelectedQueueMode:     queueModeFromControlPercent(s.activeControlPercent(r.Context())),
		Preview:               getDemoLandingPreview(),
	})
}

func (s *Server) handlePrivacyGet(w http.ResponseWriter, r *http.Request) {
	s.renderLegalPage(w, r, "privacy.html", "Политика обработки персональных данных", "privacy")
}

func (s *Server) handleTermsGet(w http.ResponseWriter, r *http.Request) {
	s.renderLegalPage(w, r, "terms.html", "Пользовательское соглашение", "terms")
}

func (s *Server) handleContactsRequisitesGet(w http.ResponseWriter, r *http.Request) {
	s.renderLegalPage(w, r, "contacts_requisites.html", "Контакты и реквизиты", "contacts-requisites")
}

type legalPageData struct {
	basePageData
	OperatorName       string
	OperatorStatus     string
	OperatorINN        string
	OperatorEmail      string
	OperatorEmailValid bool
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
	if !s.cfg.PublicLanding {
		_, _ = w.Write([]byte("User-agent: *\nDisallow: /\n"))
		return
	}
	var b strings.Builder
	b.WriteString("User-agent: *\n")
	b.WriteString("Allow: /$\n")
	b.WriteString("Allow: /landing\n")
	b.WriteString("Allow: /privacy\n")
	b.WriteString("Allow: /terms\n")
	b.WriteString("Allow: /contacts-requisites\n")
	b.WriteString("Allow: /static/\n")
	b.WriteString("Disallow: /queue\n")
	b.WriteString("Disallow: /import\n")
	b.WriteString("Disallow: /customers/\n")
	b.WriteString("Disallow: /report\n")
	b.WriteString("Disallow: /login\n")
	b.WriteString("Disallow: /logout\n")
	b.WriteString("Disallow: /demo/\n")
	b.WriteString("Disallow: /feedback\n")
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
			{Loc: origin + "/landing"},
			{Loc: origin + "/privacy"},
			{Loc: origin + "/terms"},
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
	_, _ = w.Write([]byte(xml.Header))
	_, _ = w.Write(payload)
	_, _ = w.Write([]byte("\n"))
}

func (s *Server) renderLegalPage(w http.ResponseWriter, r *http.Request, pageName, title, activeNav string) {
	sess, _ := s.sessionFromRequest(r)
	base := s.baseData(sess, title, activeNav)
	base.IsLanding = true
	base.MetaDescription, base.OGTitle, base.OGDescription, base.OGURL, base.OGImage = s.publicPageMeta(
		r.URL.Path, title+" — NoRisk", legalMetaDescription,
	)

	email := strings.TrimSpace(s.cfg.OperatorEmail)
	data := legalPageData{
		basePageData:       base,
		OperatorName:       strings.TrimSpace(s.cfg.OperatorName),
		OperatorStatus:     strings.TrimSpace(s.cfg.OperatorStatus),
		OperatorINN:        strings.TrimSpace(s.cfg.OperatorINN),
		OperatorEmail:      email,
		OperatorEmailValid: isValidOperatorEmail(email),
	}
	s.renderPage(w, http.StatusOK, pageName, data)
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
	err = s.db.QueryRowContext(ctx, `
		SELECT
			COUNT(1),
			COALESCE(SUM(CASE WHEN status = 'completed' THEN 1 ELSE 0 END), 0),
			COALESCE(MAX(CASE WHEN status = 'completed' THEN as_of ELSE '' END), '')
		FROM score_runs
	`).Scan(&totalRuns, &completed, &latestAsOf)
	return totalRuns, completed, latestAsOf, err
}

func (s *Server) ensureDemoSeeded(ctx context.Context, sessionID string) error {
	s.demoSeedMu.Lock()
	defer s.demoSeedMu.Unlock()

	if s.db == nil {
		return errors.New("database is not initialized")
	}

	totalRuns, completed, _, err := s.demoSnapshotProgress(ctx)
	if err != nil {
		return err
	}
	if completed >= 1 {
		return nil
	}

	pct := s.activeControlPercent(ctx)
	if totalRuns > 0 {
		if err := s.resetDemoTablesWithControlTx(ctx, &pct); err != nil {
			return err
		}
		if s.pendingStore != nil {
			s.pendingStore.Clear()
		}
	} else {
		if err := storage.SetControlPercent(ctx, s.db, pct); err != nil {
			return err
		}
	}
	res1, err := s.importDemoSnapshot(ctx, "demo/snapshot_1.csv", demoSnap1AsOf, sessionID, &pct)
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

func (s *Server) ensureDemoSeededWithMode(ctx context.Context, r *http.Request, sessionID string, controlPercent int) error {
	s.demoSeedMu.Lock()
	defer s.demoSeedMu.Unlock()

	if s.db == nil {
		return errors.New("database is not initialized")
	}

	totalRuns, completed, _, err := s.demoSnapshotProgress(ctx)
	if err != nil {
		return err
	}

	currentPct := s.activeControlPercent(ctx)
	if completed >= 1 && currentPct == controlPercent {
		return nil
	}

	if totalRuns > 0 {
		if currentPct != controlPercent {
			if allowed, retryAfter := s.allowDemoDestructiveOp(r); !allowed {
				return &demoCooldownError{retryAfter: retryAfter}
			}
		}
		if err := s.resetDemoTablesWithControlTx(ctx, &controlPercent); err != nil {
			return err
		}
		if s.pendingStore != nil {
			s.pendingStore.Clear()
		}
	} else {
		if err := storage.SetControlPercent(ctx, s.db, controlPercent); err != nil {
			return err
		}
	}
	res1, err := s.importDemoSnapshot(ctx, "demo/snapshot_1.csv", demoSnap1AsOf, sessionID, &controlPercent)
	if err != nil {
		return err
	}
	if res1.Status != domain.RunStatusCompleted {
		return errors.New("demo snapshot 1 did not complete")
	}
	return nil
}

func (s *Server) resetDemoTablesWithControlTx(ctx context.Context, controlPercent *int) error {
	tx, err := storage.BeginImmediate(ctx, s.db)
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

func (s *Server) importDemoSnapshot(ctx context.Context, assetPath string, asOf time.Time, sessionID string, controlPercent *int) (ingest.ImportResult, error) {
	raw, err := webassets.FS.ReadFile(assetPath)
	if err != nil {
		return ingest.ImportResult{}, err
	}
	return s.importer.ImportCSV(ctx, ingest.ImportRequest{
		Reader:         bytes.NewReader(raw),
		Source:         domain.RunSourceDemo,
		AsOf:           asOf,
		PriceUnit:      domain.PriceUnitRub,
		SessionID:      sessionID,
		ConfirmDrop:    false,
		ControlPercent: controlPercent,
	})
}

func (s *Server) importDemoBothSnapshots(ctx context.Context, sessionID string, controlPercent *int) (ingest.ImportResult, ingest.ImportResult, error) {
	res1, err := s.importDemoSnapshot(ctx, "demo/snapshot_1.csv", demoSnap1AsOf, sessionID, controlPercent)
	if err != nil {
		return ingest.ImportResult{}, ingest.ImportResult{}, err
	}
	if res1.Status != domain.RunStatusCompleted {
		return ingest.ImportResult{}, ingest.ImportResult{}, errors.New("demo snapshot 1 did not complete")
	}
	if err := s.seedDemoManagerActions(ctx); err != nil {
		return res1, ingest.ImportResult{}, err
	}
	res2, err := s.importDemoSnapshot(ctx, "demo/snapshot_2.csv", demoSnap2AsOf, sessionID, nil)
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
	totalRuns, completed, latestAsOf, err := s.demoSnapshotProgress(ctx)
	if err != nil {
		return false, ingest.ImportResult{}, err
	}
	if completed >= 2 && latestAsOf >= demoLatestAsOfStr {
		return false, ingest.ImportResult{}, nil
	}
	if completed == 0 {
		pct := s.activeControlPercent(ctx)
		if totalRuns > 0 {
			if err := s.resetDemoTablesWithControlTx(ctx, &pct); err != nil {
				return false, ingest.ImportResult{}, err
			}
			if s.pendingStore != nil {
				s.pendingStore.Clear()
			}
		} else {
			if err := storage.SetControlPercent(ctx, s.db, pct); err != nil {
				return false, ingest.ImportResult{}, err
			}
		}
		res1, err := s.importDemoSnapshot(ctx, "demo/snapshot_1.csv", demoSnap1AsOf, sessionID, &pct)
		if err != nil {
			return false, ingest.ImportResult{}, err
		}
		if res1.Status != domain.RunStatusCompleted {
			return false, ingest.ImportResult{}, errors.New("demo snapshot 1 did not complete")
		}
	}

	if err := s.seedDemoManagerActions(ctx); err != nil {
		return false, ingest.ImportResult{}, err
	}
	res2, err := s.importDemoSnapshot(ctx, "demo/snapshot_2.csv", demoSnap2AsOf, sessionID, nil)
	if err != nil {
		return false, res2, err
	}
	if res2.Status != domain.RunStatusCompleted {
		return false, res2, errors.New("demo snapshot 2 did not complete")
	}
	return true, res2, nil
}

// seedDemoManagerActions inserts deterministic manager actions dated 2026-12-02..2026-12-06
// for work/vip_work accounts that do not yet have any action_logs entries.
// Control-cohort accounts are strictly excluded.
func (s *Server) seedDemoManagerActions(ctx context.Context) error {
	type workRow struct {
		accountID         int64
		externalID        string
		expectedLossMinor int64
		hasAction         bool
	}
	rows, err := s.db.QueryContext(ctx, `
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
	svcRows, err := s.db.QueryContext(ctx, `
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

	renewedNotes := []string{
		"Созвонились, клиент подтвердил продление",
		"Отправили счёт на продление и согласовали оплату",
		"Обсудили нагрузку в тикете, продлил тариф",
		"Напомнили о дате списания, оплата прошла",
		"Уточнили условия тарифа, клиент продлил услуги",
	}
	churnedNotes := []string{
		"Связались по телефону, клиент планирует закрытие проекта",
		"Предложили перенос на младший тариф, клиент отказался",
		"Написали в тикет и на почту, продление не подтверждено",
	}
	skippedNotes := []string{
		"Нет ответа по телефону, перенесли контакт",
		"Не удалось дозвониться, оставили на повторный звонок",
	}

	type plannedAction struct {
		row    workRow
		status string
		note   string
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
		planned = append(planned, plannedAction{
			row:    wr,
			status: domain.ActionStatusContacted,
			note:   renewedNotes[i%len(renewedNotes)],
		})
	}

	for i, wr := range mixedList {
		planned = append(planned, plannedAction{
			row:    wr,
			status: domain.ActionStatusContacted,
			note:   renewedNotes[(i+2)%len(renewedNotes)],
		})
	}

	contactedChurned := (len(churnedList) + 1) * 4 / 10
	skippedChurned := 0
	if len(churnedList)-contactedChurned >= 3 {
		skippedChurned = 2
	}
	for i, wr := range churnedList {
		if i < contactedChurned {
			planned = append(planned, plannedAction{
				row:    wr,
				status: domain.ActionStatusContacted,
				note:   churnedNotes[i%len(churnedNotes)],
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
		svc := cohort.NewService(s.db).WithClock(func() time.Time { return actionTime })
		if _, err := svc.RecordAction(ctx, cohort.ActionRequest{
			AccountID:  act.row.accountID,
			OperatorID: demoTeamOperatorName,
			Status:     act.status,
			Note:       act.note,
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
	if rawMode != "" {
		desiredPct, modeOK := s.parseQueueMode(rawMode)
		if !modeOK {
			http.Error(w, "Bad Request", http.StatusBadRequest)
			return
		}
		if err := s.ensureDemoSeededWithMode(r.Context(), r, sess.ID, desiredPct); err != nil {
			var cooldownErr *demoCooldownError
			if errors.As(err, &cooldownErr) {
				secs := retryAfterSeconds(cooldownErr.retryAfter)
				w.Header().Set("Retry-After", strconv.Itoa(secs))
				if s.logger != nil {
					s.logger.Warn("demo start mode change cooldown active", "retry_after_sec", secs)
				}
				http.Error(w, fmt.Sprintf("Смена режима песочницы временно ограничена. Повторите попытку через %d сек.", secs), http.StatusTooManyRequests)
				return
			}
			s.logger.Error("demo start seed with mode failed", "err", err)
			http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			return
		}
	} else {
		if err := s.ensureDemoSeeded(r.Context(), sess.ID); err != nil {
			s.logger.Error("demo start seed failed", "err", err)
			http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			return
		}
	}

	if !sess.Authenticated {
		authSess, err := s.sessions.RotateToAuthenticated(sess.ID, defaultDemoOperatorName)
		if err != nil {
			s.logger.Error("rotate session on demo start failed", "err", err)
			http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			return
		}
		s.setSessionCookie(w, r, authSess)
	}

	s.recordProductEvent(r, "demo_start")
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
			"Подтвердите согласие с политикой обработки персональных данных.", roleOrContact, message, false)
		return
	}

	if s.db == nil {
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	if _, err := s.db.ExecContext(r.Context(), `
		INSERT INTO feedback_entries (role_or_contact, message, source_page)
		VALUES (?, ?, ?)
	`, roleOrContact, message, sourcePage); err != nil {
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
	metaDesc, ogTitle, ogDesc, ogURL, ogImage := s.publicPageMeta("/landing", landingOGTitle, landingMetaDescription)
	s.renderPage(w, status, "landing.html", landingPageData{
		basePageData: basePageData{
			Title:           landingPageTitle,
			Authenticated:   sess.Authenticated,
			OperatorName:    sess.OperatorName,
			CSRFToken:       sess.CSRFToken,
			DemoMode:        s.cfg.DemoMode,
			PublicLanding:   s.cfg.PublicLanding,
			IsLanding:       true,
			MetaDescription: metaDesc,
			OGTitle:         ogTitle,
			OGDescription:   ogDesc,
			OGURL:           ogURL,
			OGImage:         ogImage,
		},
		FeedbackURL:           s.cfg.FeedbackURL,
		FeedbackError:         errMsg,
		RoleInput:             roleInput,
		MessageInput:          messageInput,
		ConsentChecked:        consentChecked,
		DefaultControlPercent: s.defaultControlPercent(),
		SelectedQueueMode:     queueModeFromControlPercent(s.activeControlPercent(r.Context())),
		Preview:               getDemoLandingPreview(),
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

func (s *Server) recordProductEvent(r *http.Request, eventName string) {
	if !s.cfg.PublicLanding || s.db == nil {
		return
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
	if (fbDeleted > 0 || evDeleted > 0) && s.logger != nil {
		s.logger.Info("retention cleanup completed", "feedback_deleted", fbDeleted, "events_deleted", evDeleted)
	}
	return nil
}
