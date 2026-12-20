package web

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"norisk/internal/domain"
	"norisk/internal/ingest"
	"norisk/internal/storage"
	webassets "norisk/web"
)

const (
	landingPageTitle       = "NoRisk — Анализ рисков оттока для хостинг-провайдеров"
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

	s.renderPage(w, http.StatusOK, "landing.html", landingPageData{
		basePageData: basePageData{
			Title:         landingPageTitle,
			Authenticated: sess.Authenticated,
			OperatorName:  sess.OperatorName,
			CSRFToken:     sess.CSRFToken,
			DemoMode:      s.cfg.DemoMode,
			PublicLanding: s.cfg.PublicLanding,
			IsLanding:     true,
		},
		FeedbackURL:           s.cfg.FeedbackURL,
		FeedbackSuccess:       r.URL.Query().Get("feedback") == "ok",
		DefaultControlPercent: s.defaultControlPercent(),
		SelectedQueueMode:     queueModeFromControlPercent(s.activeControlPercent(r.Context())),
		Preview:               getDemoLandingPreview(),
	})
}

func (s *Server) ensureDemoSeeded(ctx context.Context, sessionID string) error {
	s.demoSeedMu.Lock()
	defer s.demoSeedMu.Unlock()

	if s.db == nil {
		return errors.New("database is not initialized")
	}

	var completed int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM score_runs WHERE status = 'completed'`).Scan(&completed); err != nil {
		return err
	}
	if completed > 0 {
		return nil
	}

	pct := s.activeControlPercent(ctx)
	return s.importDemoSnapshot1(ctx, sessionID, &pct)
}

func (s *Server) ensureDemoSeededWithMode(ctx context.Context, sessionID string, controlPercent int) error {
	s.demoSeedMu.Lock()
	defer s.demoSeedMu.Unlock()

	if s.db == nil {
		return errors.New("database is not initialized")
	}

	var completed int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM score_runs WHERE status = 'completed'`).Scan(&completed); err != nil {
		return err
	}

	currentPct := s.activeControlPercent(ctx)
	if completed > 0 && currentPct == controlPercent {
		return nil
	}

	if completed > 0 {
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
	return s.importDemoSnapshot1(ctx, sessionID, &controlPercent)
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

func (s *Server) importDemoSnapshot1(ctx context.Context, sessionID string, controlPercent *int) error {
	raw, err := webassets.FS.ReadFile("demo/snapshot_1.csv")
	if err != nil {
		return err
	}
	_, err = s.importer.ImportCSV(ctx, ingest.ImportRequest{
		Reader:         bytes.NewReader(raw),
		Source:         domain.RunSourceDemo,
		AsOf:           time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		PriceUnit:      domain.PriceUnitRub,
		SessionID:      sessionID,
		ConfirmDrop:    false,
		ControlPercent: controlPercent,
	})
	return err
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

	rawMode := strings.TrimSpace(r.PostFormValue("queue_mode"))
	if rawMode != "" {
		desiredPct, modeOK := s.parseQueueMode(rawMode)
		if !modeOK {
			http.Error(w, "Bad Request", http.StatusBadRequest)
			return
		}
		if err := s.ensureDemoSeededWithMode(r.Context(), sess.ID, desiredPct); err != nil {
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

	rateLimitKey := sess.ID
	if allowed, retryAfter := s.feedbackLimiter.Allow(rateLimitKey); !allowed {
		secs := retryAfterSeconds(retryAfter)
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		s.renderFeedbackError(w, r, sess, http.StatusTooManyRequests, "Слишком много отправок. Попробуйте снова позже.", "", "")
		return
	}

	roleOrContact := strings.TrimSpace(r.PostFormValue("role_or_contact"))
	message := strings.TrimSpace(r.PostFormValue("message"))
	sourcePage := normalizeSourcePage(r.PostFormValue("source_page"))

	if utf8.RuneCountInString(roleOrContact) > maxFeedbackRoleRunes {
		s.renderFeedbackError(w, r, sess, http.StatusUnprocessableEntity,
			"Поле «Роль или контакт» должно быть не длиннее 160 символов.", roleOrContact, message)
		return
	}

	msgLen := utf8.RuneCountInString(message)
	if msgLen < minFeedbackMsgRunes || msgLen > maxFeedbackMsgRunes {
		s.renderFeedbackError(w, r, sess, http.StatusUnprocessableEntity,
			"Сообщение должно содержать от 3 до 2000 символов.", roleOrContact, message)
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
) {
	if isHTMX(r) {
		s.renderBlock(w, status, "landing.html", "feedback_result", feedbackResultView{
			Status:  "error",
			Message: errMsg,
		})
		return
	}
	s.renderPage(w, status, "landing.html", landingPageData{
		basePageData: basePageData{
			Title:         landingPageTitle,
			Authenticated: sess.Authenticated,
			OperatorName:  sess.OperatorName,
			CSRFToken:     sess.CSRFToken,
			DemoMode:      s.cfg.DemoMode,
			PublicLanding: s.cfg.PublicLanding,
			IsLanding:     true,
		},
		FeedbackURL:           s.cfg.FeedbackURL,
		FeedbackError:         errMsg,
		RoleInput:             roleInput,
		MessageInput:          messageInput,
		DefaultControlPercent: s.defaultControlPercent(),
		SelectedQueueMode:     queueModeFromControlPercent(s.activeControlPercent(r.Context())),
		Preview:               getDemoLandingPreview(),
	})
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

	if _, err := s.db.ExecContext(r.Context(), `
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
