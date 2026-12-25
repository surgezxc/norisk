package web

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"norisk/internal/cohort"
	"norisk/internal/config"
	"norisk/internal/domain"
	"norisk/internal/ingest"
	"norisk/internal/report"
	"norisk/internal/storage"
	webassets "norisk/web"
)

const (
	defaultDemoOperatorName  = "Демо-оператор"
	maxOperatorNameRunes     = 64
	defaultLoginFailDelay    = 250 * time.Millisecond
	productEventWriteTimeout = 2 * time.Second
	retentionCleanupInterval = 24 * time.Hour
	feedbackIPLimit          = 10
	feedbackIPWindow         = 10 * time.Minute
	feedbackGlobalLimit      = 100
	feedbackGlobalWindow     = 1 * time.Hour
	demoStartIPLimit         = 10
	demoStartIPWindow        = 5 * time.Minute
	landingIPLimit           = 30
	landingIPWindow          = 5 * time.Minute
	loginGetIPLimit          = 60
	loginGetIPWindow         = 5 * time.Minute
	demoLoginIPLimit         = 20
	demoLoginIPWindow        = 5 * time.Minute
	demoActionIPLimit        = 60
	demoActionIPWindow       = 5 * time.Minute
	demoActionSessLimit      = 60
	demoActionSessWindow     = 5 * time.Minute
	demoActionGlobalLimit    = 500
	demoActionGlobalWindow   = 1 * time.Hour
	productEventGlobalLimit  = 1000
	productEventGlobalWindow = 1 * time.Hour
	maxConcurrentImports     = 2
)

// Server wires HTTP routes, auth/CSRF middleware, domain services, templates, and static assets.
type Server struct {
	cfg                          config.Config
	db                           *sql.DB
	sessions                     *SessionStore
	loginLimiter                 *loginRateLimiter
	loginGetIPLimiter            *loginRateLimiter
	demoLoginIPLimiter           *loginRateLimiter
	demoActionIPLimiter          *loginRateLimiter
	demoActionSessLimiter        *loginRateLimiter
	demoActionGlobalLimiter      *loginRateLimiter
	productEventGlobalLimiter    *loginRateLimiter
	feedbackLimiter              *loginRateLimiter
	feedbackIPLimiter            *loginRateLimiter
	feedbackGlobalLimiter        *loginRateLimiter
	demoStartIPLimiter           *loginRateLimiter
	landingIPLimiter             *loginRateLimiter
	demoDestructiveGlobalLimiter *loginRateLimiter
	demoDestructiveMu            sync.Mutex
	importSem                    chan struct{}
	location                     *time.Location
	loginFailDelay               time.Duration
	eventWriteTimeout            time.Duration
	demoSeedMu                   sync.Mutex
	pendingStore                 *ingest.PendingStore
	importer                     *ingest.Importer
	cohortSvc                    *cohort.Service
	reportSvc                    *report.Service
	templates                    map[string]*template.Template
	handler                      http.Handler
	logger                       *slog.Logger
	now                          func() time.Time
	retentionStopCh              chan struct{}
	retentionDoneCh              chan struct{}
	retentionCloseOnce           sync.Once
}

type sidebarStatus struct {
	HasRuns        bool
	LatestAsOf     time.Time
	AccountsTotal  int
	ControlPercent int
	NoControlMode  bool
	WorkTotal      int
	WorkHandled    int
	WorkPending    int
	ControlCount   int
}

type basePageData struct {
	Title           string
	ActiveNav       string
	Authenticated   bool
	OperatorName    string
	CSRFToken       string
	DemoMode        bool
	PublicLanding   bool
	IsLanding       bool
	NoIndex         bool
	Sidebar         sidebarStatus
	MetaDescription string
	CanonicalURL    string
	OGTitle         string
	OGDescription   string
	OGURL           string
	OGImage         string
	OGImageAlt      string
	JSONLD          template.JS
}

type loginPageData struct {
	basePageData
	Error         string
	OperatorInput string
}

type errorPageData struct {
	basePageData
	Heading string
	Error   string
}

// NewServer creates an HTTP server handler configured with security middleware,
// ingest/cohort/report services, embedded templates, static assets, and demo fixtures.
func NewServer(cfg config.Config, db *sql.DB, logger *slog.Logger) (*Server, error) {
	if logger == nil {
		logger = slog.Default()
	}

	loc := cfg.ResolvedLocation()
	tmpls, err := parseTemplates(webassets.FS, loc)
	if err != nil {
		return nil, err
	}
	staticHandler, err := newStaticHandler(webassets.FS)
	if err != nil {
		return nil, err
	}

	// Start background stores only after all fallible initialization has succeeded.
	pendingStore := ingest.NewPendingStore(ingest.DefaultPendingTTL)
	importer := ingest.NewImporter(db, ingest.Options{
		ControlPercent: cfg.ControlPercent,
		MinLossMinor:   cfg.MinLossMinor(),
		VIPLossMinor:   cfg.VIPLossMinor(),
		WindowDays:     cfg.WindowDays,
		Currency:       domain.DefaultCurrency,
		ScoringPreset:  cfg.ScoringPreset,
	}, pendingStore)

	s := &Server{
		cfg:                       cfg,
		db:                        db,
		sessions:                  NewSessionStore(DefaultSessionTTL),
		loginLimiter:              newLoginRateLimiter(defaultLoginMaxFailures, defaultLoginRateWindow, defaultLoginMaxTrackedIPs),
		loginGetIPLimiter:         newLoginRateLimiter(loginGetIPLimit, loginGetIPWindow, 4096),
		demoLoginIPLimiter:        newLoginRateLimiter(demoLoginIPLimit, demoLoginIPWindow, 4096),
		demoActionIPLimiter:       newLoginRateLimiter(demoActionIPLimit, demoActionIPWindow, 4096),
		demoActionSessLimiter:     newLoginRateLimiter(demoActionSessLimit, demoActionSessWindow, 4096),
		demoActionGlobalLimiter:   newLoginRateLimiter(demoActionGlobalLimit, demoActionGlobalWindow, 1),
		productEventGlobalLimiter: newLoginRateLimiter(productEventGlobalLimit, productEventGlobalWindow, 1),
		feedbackLimiter:           newLoginRateLimiter(5, 10*time.Minute, 4096),
		feedbackIPLimiter:         newLoginRateLimiter(feedbackIPLimit, feedbackIPWindow, 4096),
		feedbackGlobalLimiter:     newLoginRateLimiter(feedbackGlobalLimit, feedbackGlobalWindow, 1),
		demoStartIPLimiter:        newLoginRateLimiter(demoStartIPLimit, demoStartIPWindow, 4096),
		landingIPLimiter:          newLoginRateLimiter(landingIPLimit, landingIPWindow, 4096),
		importSem:                 make(chan struct{}, maxConcurrentImports),
		location:                  loc,
		loginFailDelay:            defaultLoginFailDelay,
		eventWriteTimeout:     productEventWriteTimeout,
		pendingStore:          pendingStore,
		importer:              importer,
		cohortSvc:             cohort.NewService(db).WithLogger(logger).WithScoringPreset(cfg.ScoringPreset),
		reportSvc:             report.NewService(db),
		templates:             tmpls,
		logger:                logger,
		now:                   func() time.Time { return time.Now().UTC() },
		retentionStopCh:       make(chan struct{}),
		retentionDoneCh:       make(chan struct{}),
	}

	if cfg.DemoMode && cfg.PublicLanding && cfg.DemoDestructiveCooldown > 0 {
		s.demoDestructiveGlobalLimiter = newLoginRateLimiter(1, cfg.DemoDestructiveCooldown, 1)
	}
	if cfg.DemoMode && cfg.PublicLanding && !cfg.CookieSecure {
		logger.Warn("insecure cookie configuration for public demo: NORISK_COOKIE_SECURE is false while NORISK_DEMO_MODE=true and NORISK_PUBLIC_LANDING=true; set NORISK_COOKIE_SECURE=true behind HTTPS")
	}
	if cfg.DemoMode && cfg.PublicLanding {
		var missing []string
		if strings.TrimSpace(cfg.OperatorName) == "" {
			missing = append(missing, "NORISK_OPERATOR_NAME")
		}
		if strings.TrimSpace(cfg.OperatorINN) == "" {
			missing = append(missing, "NORISK_OPERATOR_INN")
		}
		trimmedEmail := strings.TrimSpace(cfg.OperatorEmail)
		if trimmedEmail == "" {
			missing = append(missing, "NORISK_OPERATOR_EMAIL")
		} else if !isValidOperatorEmail(trimmedEmail) {
			logger.Warn("NORISK_OPERATOR_EMAIL is invalid for public demo: mailto link will be disabled on /privacy, /terms, and /contacts-requisites until a valid email is set")
		}
		if len(missing) > 0 {
			logger.Warn("legal operator details are incomplete for public demo: set missing env vars for /privacy, /terms, and /contacts-requisites",
				"missing", strings.Join(missing, ", "))
		}
	}

	if s.db != nil {
		if err := s.cleanupRetention(context.Background()); err != nil {
			s.logger.Warn("startup retention cleanup failed", "err", err)
		}
	}
	s.startRetentionCleanup(retentionCleanupInterval)

	if cfg.DemoMode && cfg.DemoAutoSeed {
		if err := s.ensureDemoSeeded(context.Background(), "autoseed"); err != nil {
			s.Close()
			return nil, fmt.Errorf("demo autoseed: %w", err)
		}
	}

	mux := http.NewServeMux()

	// Public endpoints.
	mux.HandleFunc("GET /healthz", s.handleHealthz)
	mux.HandleFunc("GET /robots.txt", s.handleRobotsTxtGet)
	mux.HandleFunc("GET /sitemap.xml", s.handleSitemapXMLGet)
	mux.HandleFunc("GET /llms.txt", s.handleLLMsTxtGet)
	mux.HandleFunc("GET /favicon.ico", s.handleFaviconIcoGet)
	mux.Handle("GET /static/", staticHandler)
	mux.HandleFunc("GET /login", s.handleLoginGet)
	mux.HandleFunc("POST /login", s.handleLoginPost)
	mux.HandleFunc("GET /landing", s.handleLandingGet)
	mux.HandleFunc("GET /privacy", s.handlePrivacyGet)
	mux.HandleFunc("GET /terms", s.handleTermsGet)
	mux.HandleFunc("GET /contacts-requisites", s.handleContactsRequisitesGet)
	mux.HandleFunc("GET /tools/csv-check", s.handleToolsCSVCheckGet)
	mux.HandleFunc("POST /demo/start", s.handleDemoStartPost)
	mux.HandleFunc("POST /feedback", s.handleFeedbackPost)

	// Protected endpoints (auth + CSRF on mutations).
	mux.Handle("POST /logout", s.protected(http.HandlerFunc(s.handleLogoutPost)))
	if s.cfg.PublicLanding {
		mux.HandleFunc("GET /{$}", s.handleRootPublicOrIndex)
	} else {
		mux.Handle("GET /{$}", s.protected(http.HandlerFunc(s.handleIndex)))
	}

	mux.Handle("GET /import", s.protected(http.HandlerFunc(s.handleImportGet)))
	mux.Handle("POST /import", s.protected(http.HandlerFunc(s.handleImportPost)))
	mux.Handle("POST /demo/load", s.protected(http.HandlerFunc(s.handleDemoLoadPost)))
	mux.Handle("POST /demo/advance", s.protected(http.HandlerFunc(s.handleDemoAdvancePost)))
	mux.Handle("POST /demo/reset", s.protected(http.HandlerFunc(s.handleDemoResetPost)))
	mux.Handle("GET /demo/template.csv", s.protected(http.HandlerFunc(s.handleDemoTemplateGet)))

	mux.Handle("GET /queue", s.protected(http.HandlerFunc(s.handleQueueGet)))
	mux.Handle("GET /queue/export.csv", s.protected(http.HandlerFunc(s.handleQueueExportCSV)))
	mux.Handle("GET /customers/{id}", s.protected(http.HandlerFunc(s.handleCustomerGet)))
	mux.Handle("POST /customers/{id}/actions", s.protected(http.HandlerFunc(s.handleCustomerActionPost)))
	mux.Handle("POST /customers/{id}/erase", s.protected(http.HandlerFunc(s.handleCustomerErasePost)))

	mux.Handle("GET /report", s.protected(http.HandlerFunc(s.handleReportGet)))

	s.handler = s.securityHeadersMiddleware(mux)
	return s, nil
}

// Handler returns the root http.Handler for use with http.Server or httptest.
func (s *Server) Handler() http.Handler {
	return s.handler
}

// Close stops background workers (PendingStore, SessionStore, rate limiters, retention cleanup) and wipes RAM buffers.
func (s *Server) Close() {
	if s == nil {
		return
	}
	if s.retentionStopCh != nil {
		s.retentionCloseOnce.Do(func() {
			close(s.retentionStopCh)
			if s.retentionDoneCh != nil {
				<-s.retentionDoneCh
			}
		})
	}
	if s.pendingStore != nil {
		s.pendingStore.Close()
	}
	if s.sessions != nil {
		s.sessions.Close()
	}
	if s.loginLimiter != nil {
		s.loginLimiter.Close()
	}
	if s.loginGetIPLimiter != nil {
		s.loginGetIPLimiter.Close()
	}
	if s.demoLoginIPLimiter != nil {
		s.demoLoginIPLimiter.Close()
	}
	if s.demoActionIPLimiter != nil {
		s.demoActionIPLimiter.Close()
	}
	if s.demoActionSessLimiter != nil {
		s.demoActionSessLimiter.Close()
	}
	if s.demoActionGlobalLimiter != nil {
		s.demoActionGlobalLimiter.Close()
	}
	if s.productEventGlobalLimiter != nil {
		s.productEventGlobalLimiter.Close()
	}
	if s.feedbackLimiter != nil {
		s.feedbackLimiter.Close()
	}
	if s.feedbackIPLimiter != nil {
		s.feedbackIPLimiter.Close()
	}
	if s.feedbackGlobalLimiter != nil {
		s.feedbackGlobalLimiter.Close()
	}
	if s.demoStartIPLimiter != nil {
		s.demoStartIPLimiter.Close()
	}
	if s.landingIPLimiter != nil {
		s.landingIPLimiter.Close()
	}
	if s.demoDestructiveGlobalLimiter != nil {
		s.demoDestructiveGlobalLimiter.Close()
	}
}

func (s *Server) clientIP(r *http.Request) string {
	return clientIPFromRequest(r, s.cfg.TrustedProxies)
}

func (s *Server) allowDemoDestructiveOp(_ *http.Request) (bool, time.Duration) {
	if !s.cfg.DemoMode || !s.cfg.PublicLanding || s.cfg.DemoDestructiveCooldown <= 0 {
		return true, 0
	}
	s.demoDestructiveMu.Lock()
	defer s.demoDestructiveMu.Unlock()

	if allowed, retryAfter := s.demoDestructiveGlobalLimiter.Allow("global"); !allowed {
		return false, retryAfter
	}
	s.demoDestructiveGlobalLimiter.RecordFailure("global")
	return true, 0
}

func (s *Server) startRetentionCleanup(interval time.Duration) {
	if interval <= 0 {
		interval = retentionCleanupInterval
	}
	ticker := time.NewTicker(interval)
	go func() {
		defer ticker.Stop()
		defer close(s.retentionDoneCh)
		for {
			select {
			case <-s.retentionStopCh:
				return
			case <-ticker.C:
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				if err := s.cleanupRetention(ctx); err != nil {
					s.logger.Warn("scheduled retention cleanup failed", "err", err)
				}
				cancel()
			}
		}
	}()
}

func (s *Server) baseData(sess Session, title, activeNav string) basePageData {
	return basePageData{
		Title:         title,
		ActiveNav:     activeNav,
		Authenticated: sess.Authenticated,
		OperatorName:  sess.OperatorName,
		CSRFToken:     sess.CSRFToken,
		DemoMode:      s.cfg.DemoMode,
		PublicLanding: s.cfg.PublicLanding,
		NoIndex:       true,
	}
}

func (s *Server) baseDataWithSidebar(ctx context.Context, sess Session, title, activeNav string) basePageData {
	data := s.baseData(sess, title, activeNav)
	if sess.Authenticated {
		data.Sidebar = s.loadSidebarStatus(ctx)
	}
	return data
}

func (s *Server) loadSidebarStatus(ctx context.Context) sidebarStatus {
	var st sidebarStatus
	if s.db == nil || s.cohortSvc == nil {
		return st
	}
	sum, err := s.cohortSvc.LoadSidebarSummary(ctx, s.cfg.MinLossMinor())
	if err != nil || !sum.HasRuns {
		return st
	}
	st.HasRuns = true
	st.LatestAsOf = sum.LatestAsOf
	st.AccountsTotal = sum.AccountsTotal
	st.WorkTotal = sum.WorkTotal
	st.WorkHandled = sum.WorkHandled
	st.WorkPending = sum.WorkPending
	st.ControlCount = sum.ControlCount
	st.ControlPercent = s.activeControlPercent(ctx)
	st.NoControlMode = st.ControlPercent == 0 && st.ControlCount == 0
	return st
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	if s.db == nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte("unavailable"))
		return
	}
	pingCtx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.db.PingContext(pingCtx); err != nil {
		s.logger.Error("healthz db ping failed", "err", err)
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte("unavailable"))
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok"))
}

func (s *Server) handleLoginGet(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Robots-Tag", "noindex, nofollow")
	sess, ok := s.sessionFromRequest(r)
	if ok && sess.Authenticated {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	if !ok {
		if allowed, retryAfter := s.loginGetIPLimiter.AllowAndRecord(s.clientIP(r)); !allowed {
			secs := retryAfterSeconds(retryAfter)
			w.Header().Set("Retry-After", strconv.Itoa(secs))
			s.logger.Warn("login GET rate limited", "retry_after_sec", secs)
			http.Error(w, fmt.Sprintf("Слишком много запросов. Повторите попытку через %d сек.", secs), http.StatusTooManyRequests)
			return
		}
	}

	var err error
	sess, err = s.ensurePreAuthSession(w, r)
	if err != nil {
		s.logger.Error("create pre-auth session failed", "err", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	s.renderPage(w, http.StatusOK, "login.html", loginPageData{
		basePageData: basePageData{
			Title:         "Вход",
			CSRFToken:     sess.CSRFToken,
			DemoMode:      s.cfg.DemoMode,
			PublicLanding: s.cfg.PublicLanding,
			NoIndex:       true,
		},
	})
}

func (s *Server) handleLoginPost(w http.ResponseWriter, r *http.Request) {
	if !s.validateOriginOrReferer(r) {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}

	if requestMediaType(r) == "multipart/form-data" {
		http.Error(w, "Unsupported Media Type", http.StatusUnsupportedMediaType)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxFormBodyBytes)

	preSess, ok := s.sessionFromRequest(r)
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
	if !tokensMatch(preSess.CSRFToken, providedCSRF) {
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

	operatorName := strings.TrimSpace(r.PostFormValue("operator_name"))
	if s.cfg.DemoMode {
		if operatorName == "" {
			operatorName = defaultDemoOperatorName
		}
		if utf8.RuneCountInString(operatorName) > maxOperatorNameRunes {
			s.renderLoginStatus(w, http.StatusUnauthorized, preSess.CSRFToken, operatorName, "Имя оператора должно быть не длиннее 64 символов.")
			return
		}
		if allowed, retryAfter := s.demoLoginIPLimiter.AllowAndRecord(s.clientIP(r)); !allowed {
			secs := retryAfterSeconds(retryAfter)
			w.Header().Set("Retry-After", strconv.Itoa(secs))
			s.logger.Warn("demo login rate limited", "retry_after_sec", secs)
			s.renderLoginStatus(w, http.StatusTooManyRequests, preSess.CSRFToken, operatorName,
				fmt.Sprintf("Слишком много попыток входа в демо. Повторите попытку через %d сек.", secs))
			return
		}
	} else {
		clientIP := s.clientIP(r)
		if allowed, retryAfter := s.loginLimiter.Allow(clientIP); !allowed {
			secs := retryAfterSeconds(retryAfter)
			w.Header().Set("Retry-After", strconv.Itoa(secs))
			s.logger.Warn("login rate limited", "retry_after_sec", secs)
			s.renderLoginStatus(w, http.StatusTooManyRequests, preSess.CSRFToken, operatorName,
				fmt.Sprintf("Слишком много неудачных попыток входа. Повторите попытку через %d сек.", secs))
			return
		}

		password := r.PostFormValue("password")
		gotHash := sha256.Sum256([]byte(password))
		wantHash := sha256.Sum256([]byte(s.cfg.AdminPassword))
		passwordOK := subtle.ConstantTimeCompare(gotHash[:], wantHash[:]) == 1
		nameOK := operatorName != "" && utf8.RuneCountInString(operatorName) <= maxOperatorNameRunes
		if !passwordOK || !nameOK {
			failures := s.loginLimiter.RecordFailure(clientIP)
			s.logger.Warn("login failed", "reason", "invalid_credentials", "failures_in_window", failures)
			s.sleepLoginFailDelay(r.Context())
			s.renderLoginStatus(w, http.StatusUnauthorized, preSess.CSRFToken, operatorName, "Неверные учётные данные или не указано имя оператора.")
			return
		}
		s.loginLimiter.Reset(clientIP)
	}

	authSess, err := s.sessions.RotateToAuthenticated(preSess.ID, operatorName)
	if err != nil {
		s.logger.Error("rotate session on login failed", "err", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	s.setSessionCookie(w, r, authSess)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) handleLogoutPost(w http.ResponseWriter, r *http.Request) {
	if sess, ok := SessionFromContext(r.Context()); ok {
		s.pendingStore.DeleteBySession(sess.ID)
		s.sessions.Delete(sess.ID)
	}
	s.clearSessionCookie(w, r)
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	target := "/import"
	if s.db != nil {
		var completed int
		if err := s.db.QueryRowContext(r.Context(), `SELECT COUNT(1) FROM score_runs WHERE status = 'completed'`).Scan(&completed); err == nil && completed > 0 {
			target = "/queue"
		}
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

func (s *Server) ensurePreAuthSession(w http.ResponseWriter, r *http.Request) (Session, error) {
	if sess, ok := s.sessionFromRequest(r); ok && !sess.Authenticated {
		return sess, nil
	}
	sess, err := s.sessions.CreatePreAuth()
	if err != nil {
		return Session{}, err
	}
	s.setSessionCookie(w, r, sess)
	return sess, nil
}

func (s *Server) sleepLoginFailDelay(ctx context.Context) {
	if s.loginFailDelay <= 0 {
		return
	}
	timer := time.NewTimer(s.loginFailDelay)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
	}
}

func (s *Server) renderLoginStatus(w http.ResponseWriter, status int, csrfToken, operatorInput, errMsg string) {
	w.Header().Set("X-Robots-Tag", "noindex, nofollow")
	s.renderPage(w, status, "login.html", loginPageData{
		basePageData: basePageData{
			Title:         "Вход",
			CSRFToken:     csrfToken,
			DemoMode:      s.cfg.DemoMode,
			PublicLanding: s.cfg.PublicLanding,
			NoIndex:       true,
		},
		Error:         errMsg,
		OperatorInput: operatorInput,
	})
}

func (s *Server) renderErrorPage(w http.ResponseWriter, r *http.Request, status int, heading, msg string) {
	sess, _ := SessionFromContext(r.Context())
	s.renderPage(w, status, "error.html", errorPageData{
		basePageData: s.baseDataWithSidebar(r.Context(), sess, heading, ""),
		Heading:      heading,
		Error:        msg,
	})
}

func (s *Server) renderPage(w http.ResponseWriter, status int, name string, data any) {
	s.renderBlock(w, status, name, "layout", data)
}

func (s *Server) renderBlock(w http.ResponseWriter, status int, pageName, blockName string, data any) {
	tmpl, ok := s.templates[pageName]
	if !ok {
		s.logger.Error("template not registered", "template", pageName)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	var buf bytes.Buffer
	if err := tmpl.ExecuteTemplate(&buf, blockName, data); err != nil {
		s.logger.Error("render template failed", "template", pageName, "block", blockName, "err", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = buf.WriteTo(w)
}

func isHTMX(r *http.Request) bool {
	return strings.EqualFold(strings.TrimSpace(r.Header.Get("HX-Request")), "true")
}

func parseMinLossRub(raw string, defaultVal int64) int64 {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return defaultVal
	}
	v, err := strconv.ParseInt(trimmed, 10, 64)
	if err != nil || v < 0 || v > config.MaxLossRub {
		return defaultVal
	}
	return v
}

func (s *Server) activeControlPercent(ctx context.Context) int {
	if s.db == nil {
		return s.cfg.ControlPercent
	}
	pct, err := storage.GetControlPercent(ctx, s.db, s.cfg.ControlPercent)
	if err != nil {
		s.logger.Warn("load active control_percent failed", "err", err)
		return s.cfg.ControlPercent
	}
	return pct
}

func (s *Server) hasActiveAssignments(ctx context.Context) bool {
	if s.db == nil {
		return false
	}
	var cnt int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM work_assignments WHERE is_active = 1`).Scan(&cnt); err != nil {
		return false
	}
	return cnt > 0
}

func (s *Server) defaultControlPercent() int {
	if s.cfg.ControlPercent > 0 {
		return s.cfg.ControlPercent
	}
	return config.DefaultControlPercent
}

func (s *Server) parseQueueMode(raw string) (controlPercent int, ok bool) {
	switch strings.TrimSpace(raw) {
	case "ab_70_30":
		return s.defaultControlPercent(), true
	case "all_work":
		return 0, true
	default:
		return 0, false
	}
}

func queueModeFromControlPercent(controlPercent int) string {
	if controlPercent == 0 {
		return "all_work"
	}
	return "ab_70_30"
}

func staticAssetHashes(assets fs.FS, names ...string) map[string]string {
	hashes := make(map[string]string, len(names))
	for _, name := range names {
		data, err := fs.ReadFile(assets, "static/"+name)
		if err != nil {
			continue
		}
		sum := sha256.Sum256(data)
		hashes[name] = hex.EncodeToString(sum[:4])
	}
	return hashes
}

func parseTemplates(assets fs.FS, loc *time.Location) (map[string]*template.Template, error) {
	hashes := staticAssetHashes(assets, "app.css", "app.js", "htmx.min.js")
	funcs := templateFuncs(loc)
	funcs["assetURL"] = func(name string) string {
		if h, ok := hashes[name]; ok && h != "" {
			return "/static/" + name + "?v=" + h
		}
		return "/static/" + name
	}
	pages := []string{
		"login.html",
		"landing.html",
		"privacy.html",
		"terms.html",
		"contacts_requisites.html",
		"tools_csv_check.html",
		"import.html",
		"queue.html",
		"customer.html",
		"report.html",
		"error.html",
	}
	out := make(map[string]*template.Template, len(pages))
	for _, page := range pages {
		tmpl, err := template.New("layout.html").Funcs(funcs).ParseFS(assets, "templates/layout.html", "templates/"+page)
		if err != nil {
			return nil, fmt.Errorf("parse template %s: %w", page, err)
		}
		out[page] = tmpl
	}
	return out, nil
}

func templateFuncs(loc *time.Location) template.FuncMap {
	if loc == nil {
		loc = time.UTC
	}
	return template.FuncMap{
		"formatMoney": func(minor int64, currency string) string {
			return domain.FormatMoneyMinor(minor, currency)
		},
		"formatMoneyPtr": func(minor *int64, currency string) string {
			if minor == nil {
				return "—"
			}
			return domain.FormatMoneyMinor(*minor, currency)
		},
		"formatBalancePtr": func(minor *int64, currency string) string {
			if minor == nil {
				return "Неизвестен"
			}
			return domain.FormatMoneyMinor(*minor, currency)
		},
		"formatDateRU": func(t time.Time) string {
			if t.IsZero() {
				return "—"
			}
			return t.UTC().Format("02.01.2006")
		},
		"formatDateTimeRU": func(t time.Time) string {
			if t.IsZero() {
				return "—"
			}
			local := t.In(loc)
			if loc.String() == "Europe/Moscow" {
				return local.Format("02.01.2006 15:04 МСК")
			}
			return local.Format("02.01.2006 15:04 MST")
		},
		"formatDatePtrRU": func(t *time.Time) string {
			if t == nil || t.IsZero() {
				return "—"
			}
			return t.UTC().Format("02.01.2006")
		},
		"formatPct": func(rate float64) string {
			return fmt.Sprintf("%.1f%%", rate*100)
		},
		"formatPP": func(pp float64) string {
			if pp > -0.05 && pp < 0.05 {
				pp = 0
			}
			return fmt.Sprintf("%.1f п.п.", pp)
		},
		"derefStr": func(s *string, fallback string) string {
			if s == nil || strings.TrimSpace(*s) == "" {
				return fallback
			}
			return *s
		},
		"derefInt": func(v *int) int {
			if v == nil {
				return 0
			}
			return *v
		},
		"derefInt64": func(v *int64) int64 {
			if v == nil {
				return 0
			}
			return *v
		},
		"mailtoDraftURL": func(email *string, draftText string) string {
			if email == nil || strings.TrimSpace(*email) == "" {
				return ""
			}
			addr := url.PathEscape(strings.TrimSpace(*email))
			subject := strings.ReplaceAll(url.QueryEscape("Продление услуг"), "+", "%20")
			body := strings.ReplaceAll(url.QueryEscape(draftText), "+", "%20")
			return fmt.Sprintf("mailto:%s?subject=%s&body=%s", addr, subject, body)
		},
		"reasonTagRU": func(tag *string) string {
			if tag == nil || strings.TrimSpace(*tag) == "" {
				return ""
			}
			return domain.ReasonTagLabelRU(strings.TrimSpace(*tag))
		},
		"formatDiffers": func(a, b *int64) bool {
			if a == nil || b == nil {
				return false
			}
			return *a != *b
		},
		"serviceStatusRU": func(status string) string {
			switch status {
			case domain.ServiceStatusActive:
				return "Активна"
			case domain.ServiceStatusSuspended:
				return "Приостановлена"
			case domain.ServiceStatusCancelled:
				return "Отменена"
			case domain.ServiceStatusDeleted:
				return "Удалена"
			default:
				return status
			}
		},
		"paymentTermRU": func(term string) string {
			switch term {
			case domain.PaymentTermHour:
				return "Час"
			case domain.PaymentTermDay:
				return "День"
			case domain.PaymentTermWeek:
				return "Неделя"
			case domain.PaymentTermMonth:
				return "Месяц"
			case domain.PaymentTermQuarter:
				return "Квартал"
			case domain.PaymentTermHalfYear:
				return "Полгода"
			case domain.PaymentTermYear:
				return "Год"
			default:
				return "Другой"
			}
		},
		"actionStatusRU": func(status string) string {
			switch status {
			case domain.ActionStatusContacted:
				return "Связались"
			case domain.ActionStatusSkipped:
				return "Пропущен"
			case domain.ActionStatusUndone:
				return "Отменено"
			default:
				return "Не отработан"
			}
		},
		"cohortRU": func(c string) string {
			switch c {
			case domain.CohortWork:
				return "Рабочая"
			case domain.CohortVIPWork:
				return "VIP-клиенты"
			case domain.CohortControl:
				return "Контроль"
			default:
				return "Без назначения"
			}
		},
		"runStatusRU": func(st string) string {
			switch st {
			case domain.RunStatusCompleted:
				return "Завершён"
			case domain.RunStatusRejected:
				return "Отклонён"
			case domain.RunStatusAwaitingConfirm:
				return "Ждёт подтверждения"
			default:
				return st
			}
		},
		"runSourceRU": func(src string) string {
			switch src {
			case domain.RunSourceCSV:
				return "CSV"
			case domain.RunSourceDemo:
				return "Демо"
			case domain.RunSourceBillmanager:
				return "BILLmanager"
			default:
				return src
			}
		},
		"autoProlongRU": func(b *bool) string {
			if b == nil {
				return "Неизвестно"
			}
			if *b {
				return "Вкл"
			}
			return "Выкл"
		},
		"add": func(a, b int) int { return a + b },
		"sub": func(a, b int) int { return a - b },
	}
}

func newStaticHandler(assets fs.FS) (http.Handler, error) {
	sub, err := fs.Sub(assets, "static")
	if err != nil {
		return nil, fmt.Errorf("sub static fs: %w", err)
	}
	fileServer := http.StripPrefix("/static/", http.FileServer(http.FS(sub)))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Cache-Control", "public, max-age=3600")
		fileServer.ServeHTTP(w, r)
	}), nil
}
