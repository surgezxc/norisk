package web

import (
	"bytes"
	"database/sql"
	"encoding/csv"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"norisk/internal/cohort"
	"norisk/internal/domain"
)

// QueueViewOption describes one available queue cohort/segment option in the view dropdown.
type QueueViewOption struct {
	Value    string
	Label    string
	Selected bool
	TestID   string
}

// QueueSortOption describes one available sort option for the queue toolbar dropdown.
type QueueSortOption struct {
	Value    string
	Label    string
	Selected bool
}

type queueRowView struct {
	Item       cohort.QueueItem
	Tab        string
	MinLossRub int64
	Status     string
	Search     string
	Signal     string
	Plan       string
	Sort       string
	ReturnURL  string
	AsOf       time.Time
	CSRFToken  string
}

// CustomerURL returns the customer card URL preserving queue context (min_loss, sort, plan, return_to).
func (r queueRowView) CustomerURL() string {
	return buildCustomerCardURL(r.Item.AccountID, r.MinLossRub, r.Sort, r.Plan, r.ReturnURL)
}

// DaysLeftLabel formats a concise Russian relative expiry label relative to the snapshot as_of date.
func (r queueRowView) DaysLeftLabel() string {
	if r.Item.NearestExpiresAt == nil || r.Item.NearestExpiresAt.IsZero() || r.AsOf.IsZero() {
		return ""
	}
	expDay := r.Item.NearestExpiresAt.UTC().Truncate(24 * time.Hour)
	asOfDay := r.AsOf.UTC().Truncate(24 * time.Hour)
	days := int(expDay.Sub(asOfDay) / (24 * time.Hour))
	switch {
	case days == 0:
		return "сегодня"
	case days < 0:
		return fmt.Sprintf("просрочено %d дн.", -days)
	default:
		return fmt.Sprintf("через %d дн.", days)
	}
}

type queuePageData struct {
	basePageData
	Tab              string
	MinLossRub       int64
	Status           string
	Search           string
	Signal           string
	Plan             string
	Sort             string
	EffectiveSort    string
	ViewOptions      []QueueViewOption
	SortOptions      []QueueSortOption
	OOB              bool
	HasRuns          bool
	HasActiveFilters bool
	LimitedDataMode  bool
	ErasedFlash      bool
	CooldownFlash    bool
	NoControlMode    bool
	ControlPercent   int
	ConfigMinLossRub int64
	ConfigVIPLossRub int64
	AsOf             time.Time
	Queue            cohort.QueueResult
	Rows             []queueRowView
}

type queueActionHTMXData struct {
	ShowRow      bool
	SwapFullList bool
	Row          queueRowView
	Page         queuePageData
}

// QueueURL builds a canonical /queue URL preserving min_loss, search, signal, valid sort for the target tab, status (for work), and page > 1.
func (d queuePageData) QueueURL(tab, status, sort string, page int) string {
	return d.QueueURLWithSignal(tab, status, d.Signal, sort, page)
}

// QueueURLWithSignal builds a canonical /queue URL with an explicit signal filter.
func (d queuePageData) QueueURLWithSignal(tab, status, signal, sort string, page int) string {
	return d.buildQueueURL(tab, status, signal, d.Plan, sort, page)
}

// QueueURLWithoutPlan builds a canonical /queue URL resetting the plan filter while keeping other active filters.
func (d queuePageData) QueueURLWithoutPlan() string {
	return d.buildQueueURL(d.Tab, d.Status, d.Signal, "", d.Sort, 1)
}

// StartWorkURL builds the customer card URL for the primary queue CTA button.
func (d queuePageData) StartWorkURL() string {
	if d.Queue.Summary.FirstPendingAccountID == nil {
		return ""
	}
	return buildCustomerCardURL(*d.Queue.Summary.FirstPendingAccountID, d.MinLossRub, d.Sort, d.Plan, d.ReturnURL())
}

func (d queuePageData) buildQueueURL(tab, status, signal, plan, sort string, page int) string {
	targetTab := strings.TrimSpace(tab)
	if targetTab != cohort.TabWork && targetTab != cohort.TabControl && targetTab != cohort.TabLowRisk && targetTab != cohort.TabNoScore {
		targetTab = d.Tab
	}
	if targetTab != cohort.TabWork && targetTab != cohort.TabControl && targetTab != cohort.TabLowRisk && targetTab != cohort.TabNoScore {
		targetTab = cohort.TabWork
	}

	params := url.Values{}
	params.Set("tab", targetTab)
	params.Set("min_loss", strconv.FormatInt(d.MinLossRub, 10))
	if targetTab == cohort.TabWork {
		st := strings.TrimSpace(status)
		if st == cohort.StatusFilterAll || st == cohort.StatusFilterPending || st == cohort.StatusFilterContacted || st == cohort.StatusFilterSkipped {
			params.Set("status", st)
		}
	}
	if s := strings.TrimSpace(d.Search); s != "" {
		params.Set("q", s)
	}
	if sig := cohort.NormalizeQueueSignal(signal); sig != cohort.SignalAll {
		params.Set("signal", sig)
	}
	if p := strings.TrimSpace(plan); p != "" {
		params.Set("plan", p)
	}
	if validSort := normalizeSortForTab(targetTab, sort); validSort != "" {
		params.Set("sort", validSort)
	}
	if page > 1 {
		params.Set("page", strconv.Itoa(page))
	}
	return "/queue?" + params.Encode()
}

// ReturnQuery returns the URL-encoded query string representing the current queue filters and pagination.
func (d queuePageData) ReturnQuery() string {
	u := d.QueueURL(d.Tab, d.Status, d.Sort, d.Queue.Page)
	if idx := strings.IndexByte(u, '?'); idx >= 0 {
		return u[idx+1:]
	}
	return ""
}

// ReturnURL returns the canonical /queue?... URL for the current queue state.
func (d queuePageData) ReturnURL() string {
	return d.QueueURL(d.Tab, d.Status, d.Sort, d.Queue.Page)
}

// ExportCSVURL returns /queue/export.csv preserving active queue filters and sort order.
func (d queuePageData) ExportCSVURL() string {
	params := url.Values{}
	targetTab := d.Tab
	if targetTab == "" {
		targetTab = cohort.TabWork
	}
	params.Set("tab", targetTab)
	params.Set("min_loss", strconv.FormatInt(d.MinLossRub, 10))
	if targetTab == cohort.TabWork && d.Status != "" {
		params.Set("status", d.Status)
	}
	if s := strings.TrimSpace(d.Search); s != "" {
		params.Set("q", s)
	}
	if sig := cohort.NormalizeQueueSignal(d.Signal); sig != cohort.SignalAll {
		params.Set("signal", sig)
	}
	if p := strings.TrimSpace(d.Plan); p != "" {
		params.Set("plan", p)
	}
	if validSort := normalizeSortForTab(targetTab, d.Sort); validSort != "" {
		params.Set("sort", validSort)
	}
	return "/queue/export.csv?" + params.Encode()
}

// ColumnSortURL returns the /queue URL that activates or toggles sorting by the given table column ("client", "risk", "loss", "status").
func (d queuePageData) ColumnSortURL(col string) string {
	effective := d.EffectiveSort
	if effective == "" && d.Tab != cohort.TabNoScore {
		effective = cohort.EffectiveQueueSort(d.Tab, d.Sort)
	}

	var nextSort string
	switch col {
	case "client":
		if effective == cohort.SortClientAsc {
			nextSort = cohort.SortClientDesc
		} else {
			nextSort = cohort.SortClientAsc
		}
	case "risk":
		if effective == cohort.SortRiskDesc {
			nextSort = cohort.SortRiskAsc
		} else {
			nextSort = cohort.SortRiskDesc
		}
	case "loss":
		if effective == cohort.SortLossDesc {
			nextSort = cohort.SortLossAsc
		} else {
			nextSort = cohort.SortLossDesc
		}
	case "status":
		if effective == cohort.SortStatusAsc {
			nextSort = cohort.SortStatusDesc
		} else {
			nextSort = cohort.SortStatusAsc
		}
	default:
		nextSort = d.Sort
	}

	return d.QueueURL(d.Tab, d.Status, nextSort, 1)
}

// ColumnSortDir returns "asc", "desc", or "" if col is not the active sort column.
func (d queuePageData) ColumnSortDir(col string) string {
	effective := d.EffectiveSort
	if effective == "" && d.Tab != cohort.TabNoScore {
		effective = cohort.EffectiveQueueSort(d.Tab, d.Sort)
	}

	switch col {
	case "client":
		switch effective {
		case cohort.SortClientAsc:
			return "asc"
		case cohort.SortClientDesc:
			return "desc"
		}
	case "risk":
		switch effective {
		case cohort.SortRiskAsc:
			return "asc"
		case cohort.SortRiskDesc:
			return "desc"
		}
	case "loss":
		switch effective {
		case cohort.SortLossAsc:
			return "asc"
		case cohort.SortLossDesc:
			return "desc"
		}
	case "status":
		switch effective {
		case cohort.SortStatusAsc:
			return "asc"
		case cohort.SortStatusDesc:
			return "desc"
		}
	}
	return ""
}

// ColumnAriaSort returns "ascending", "descending", or "none" for table header aria-sort attributes.
func (d queuePageData) ColumnAriaSort(col string) string {
	switch d.ColumnSortDir(col) {
	case "asc":
		return "ascending"
	case "desc":
		return "descending"
	default:
		return "none"
	}
}

type customerPageData struct {
	basePageData
	Detail      *cohort.CustomerDetail
	MinLossRub  int64
	Sort        string
	Plan        string
	ReturnURL   string
	BillingURL  string
	DraftShort  string
	DraftEmail  string
	ReasonTags  []domain.ReasonTagOption
	ActionError string
	EraseError  string
}

// NextCustomerURL returns the URL for the next pending customer preserving min_loss, sort, plan, and return_to.
func (d customerPageData) NextCustomerURL() string {
	if d.Detail == nil || d.Detail.NextAccountID == nil {
		return ""
	}
	return buildCustomerCardURL(*d.Detail.NextAccountID, d.MinLossRub, d.Sort, d.Plan, d.ReturnURL)
}

func (s *Server) handleQueueGet(w http.ResponseWriter, r *http.Request) {
	sess, _ := SessionFromContext(r.Context())
	q := r.URL.Query()

	tab := strings.TrimSpace(q.Get("tab"))
	if tab != cohort.TabWork && tab != cohort.TabControl && tab != cohort.TabLowRisk && tab != cohort.TabNoScore {
		tab = cohort.TabWork
	}

	minLossRub := parseMinLossRub(q.Get("min_loss"), s.cfg.MinLossRub)
	status := strings.TrimSpace(q.Get("status"))
	if status != cohort.StatusFilterAll &&
		status != cohort.StatusFilterPending &&
		status != cohort.StatusFilterContacted &&
		status != cohort.StatusFilterSkipped {
		status = cohort.StatusFilterAll
	}

	search := strings.TrimSpace(q.Get("q"))
	signal := cohort.NormalizeQueueSignal(q.Get("signal"))
	plan := strings.TrimSpace(q.Get("plan"))

	page := 1
	if p, err := strconv.Atoi(strings.TrimSpace(q.Get("page"))); err == nil && p >= 1 {
		page = p
	}

	sortParam := normalizeSortForTab(tab, q.Get("sort"))

	db, release, err := s.requestDB(r.Context(), sess)
	if err != nil {
		s.handleSandboxAcquireError(w, r, sess, err, "acquire db for queue failed")
		return
	}
	defer release()

	cohortSvc := s.cohortForDB(db)
	activeControlPercent := s.activeControlPercentDB(r.Context(), db)
	sidebar := s.loadSidebarStatusDB(r.Context(), db)
	noControlMode := activeControlPercent == 0 && sidebar.ControlCount == 0
	if noControlMode && tab == cohort.TabControl {
		tab = cohort.TabWork
		sortParam = normalizeSortForTab(tab, sortParam)
	}

	res, err := cohortSvc.ListQueue(r.Context(), cohort.QueueFilter{
		Tab:          tab,
		MinLossMinor: minLossRub * 100,
		Status:       status,
		Signal:       signal,
		Plan:         plan,
		Search:       search,
		Sort:         sortParam,
		Page:         page,
		PageSize:     cohort.DefaultPageSize,
	})
	if err != nil {
		s.logger.Error("list queue failed", "err", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	sortParam = normalizeSortForTab(res.Tab, sortParam)
	effectiveSort := cohort.EffectiveQueueSort(res.Tab, sortParam)
	sortOptions := buildQueueSortOptions(res.Tab, effectiveSort)
	viewOptions := buildQueueViewOptions(res.Tab, res.TabCounts, noControlMode)

	hasRuns := sidebar.HasRuns
	latestAsOf := sidebar.LatestAsOf
	limitedDataMode := false
	if db != nil && hasRuns {
		var lm int
		if err := db.QueryRowContext(r.Context(), `
			SELECT limited_data_mode
			FROM score_runs
			WHERE status = 'completed'
			ORDER BY as_of DESC, id DESC
			LIMIT 1
		`).Scan(&lm); err == nil {
			limitedDataMode = lm == 1
		}
	}

	isQueueHTMX := isHTMX(r) && strings.TrimSpace(r.Header.Get("HX-Target")) == "queue-table"
	base := s.baseData(sess, "Очередь", "queue")
	if !isQueueHTMX {
		base.Sidebar = sidebar
	}

	data := queuePageData{
		basePageData:     base,
		Tab:              res.Tab,
		MinLossRub:       minLossRub,
		Status:           status,
		Search:           search,
		Signal:           signal,
		Plan:             plan,
		Sort:             sortParam,
		EffectiveSort:    effectiveSort,
		ViewOptions:      viewOptions,
		SortOptions:      sortOptions,
		OOB:              isQueueHTMX,
		HasRuns:          hasRuns,
		HasActiveFilters: computeHasActiveFiltersWithPlan(res.Tab, minLossRub, status, search, signal, plan),
		LimitedDataMode:  limitedDataMode,
		ErasedFlash:      q.Get("erased") == "1",
		CooldownFlash:    q.Get("cooldown") == "1",
		NoControlMode:    noControlMode,
		ControlPercent:   activeControlPercent,
		ConfigMinLossRub: s.cfg.MinLossRub,
		ConfigVIPLossRub: s.cfg.VIPLossRub,
		AsOf:             latestAsOf,
		Queue:            res,
	}

	returnURL := data.ReturnURL()
	rows := make([]queueRowView, 0, len(res.Items))
	for _, item := range res.Items {
		rows = append(rows, queueRowView{
			Item:       item,
			Tab:        res.Tab,
			MinLossRub: minLossRub,
			Status:     status,
			Search:     search,
			Signal:     signal,
			Plan:       plan,
			Sort:       sortParam,
			ReturnURL:  returnURL,
			AsOf:       latestAsOf,
			CSRFToken:  sess.CSRFToken,
		})
	}
	data.Rows = rows

	if isQueueHTMX {
		s.renderBlock(w, http.StatusOK, "queue.html", "queue_htmx", data)
		return
	}
	if !isHTMX(r) {
		s.recordProductEvent(r, "queue_view")
	}
	s.renderPage(w, http.StatusOK, "queue.html", data)
}

func (s *Server) handleQueueExportCSV(w http.ResponseWriter, r *http.Request) {
	sess, _ := SessionFromContext(r.Context())
	q := r.URL.Query()

	tab := strings.TrimSpace(q.Get("tab"))
	if tab != cohort.TabWork && tab != cohort.TabControl && tab != cohort.TabLowRisk && tab != cohort.TabNoScore {
		tab = cohort.TabWork
	}

	minLossRub := parseMinLossRub(q.Get("min_loss"), s.cfg.MinLossRub)
	status := strings.TrimSpace(q.Get("status"))
	if status != cohort.StatusFilterAll &&
		status != cohort.StatusFilterPending &&
		status != cohort.StatusFilterContacted &&
		status != cohort.StatusFilterSkipped {
		status = cohort.StatusFilterAll
	}
	search := strings.TrimSpace(q.Get("q"))
	signal := cohort.NormalizeQueueSignal(q.Get("signal"))
	plan := strings.TrimSpace(q.Get("plan"))
	sortParam := normalizeSortForTab(tab, q.Get("sort"))

	db, release, err := s.requestDB(r.Context(), sess)
	if err != nil {
		s.handleSandboxAcquireError(w, r, sess, err, "acquire db for export csv failed")
		return
	}
	defer release()

	cohortSvc := s.cohortForDB(db)
	if tab == cohort.TabControl && s.activeControlPercentDB(r.Context(), db) == 0 {
		if qRes, err := cohortSvc.ListQueue(r.Context(), cohort.QueueFilter{
			Tab:          cohort.TabWork,
			MinLossMinor: minLossRub * 100,
			Page:         1,
			PageSize:     1,
		}); err == nil && qRes.TabCounts.Control == 0 {
			tab = cohort.TabWork
			sortParam = normalizeSortForTab(tab, sortParam)
		}
	}

	items, err := cohortSvc.ListQueueAllForExport(r.Context(), cohort.QueueFilter{
		Tab:          tab,
		MinLossMinor: minLossRub * 100,
		Status:       status,
		Signal:       signal,
		Plan:         plan,
		Search:       search,
		Sort:         sortParam,
	})
	if err != nil {
		s.logger.Error("export queue csv failed", "err", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	var buf bytes.Buffer
	buf.Write([]byte{0xEF, 0xBB, 0xBF})
	cw := csv.NewWriter(&buf)
	if err := cw.Write([]string{
		"external_id",
		"display_name",
		"email",
		"cohort",
		"risk_score",
		"expected_loss_rub",
		"nearest_payment_rub",
		"nearest_expires_at",
		"risk_reason",
		"status",
	}); err != nil {
		s.logger.Error("write csv header failed", "err", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	for _, item := range items {
		dispName := ""
		if item.DisplayName != nil {
			dispName = *item.DisplayName
		}
		email := ""
		if item.Email != nil {
			email = *item.Email
		}
		scoreStr := ""
		if item.RiskScore != nil {
			scoreStr = strconv.Itoa(*item.RiskScore)
		}
		lossStr := ""
		if item.ExpectedLossMinor != nil {
			lossStr = formatMinorDecimal(*item.ExpectedLossMinor)
		} else if item.AssignmentLossMinor > 0 {
			lossStr = formatMinorDecimal(item.AssignmentLossMinor)
		}
		payStr := ""
		if item.NearestPaymentMinor != nil {
			payStr = formatMinorDecimal(*item.NearestPaymentMinor)
		}
		expStr := ""
		if item.NearestExpiresAt != nil && !item.NearestExpiresAt.IsZero() {
			expStr = item.NearestExpiresAt.UTC().Format("2006-01-02")
		}

		row := []string{
			sanitizeCSVFormulaCell(item.ExternalID),
			sanitizeCSVFormulaCell(dispName),
			sanitizeCSVFormulaCell(email),
			sanitizeCSVFormulaCell(item.Cohort),
			scoreStr,
			lossStr,
			payStr,
			expStr,
			sanitizeCSVFormulaCell(item.RiskReason),
			sanitizeCSVFormulaCell(item.ActionStatus),
		}
		if err := cw.Write(row); err != nil {
			s.logger.Error("write csv row failed", "err", err)
			http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			return
		}
	}
	cw.Flush()
	if err := cw.Error(); err != nil {
		s.logger.Error("flush csv writer failed", "err", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	s.recordAudit(r.Context(), sess, "queue_exported", nil, map[string]any{
		"tab":   tab,
		"count": len(items),
	})

	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="norisk-queue.csv"`)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}

// sanitizeCSVFormulaCell neutralizes CSV spreadsheet formula injection by prefixing
// a single quote when a non-empty cell starts with =, +, -, @, \t, or \r (ignoring leading spaces).
func sanitizeCSVFormulaCell(s string) string {
	if s == "" {
		return s
	}
	trimmedLeft := strings.TrimLeft(s, " \t\r\n")
	if trimmedLeft == "" {
		if s[0] == '\t' || s[0] == '\r' {
			return "'" + s
		}
		return s
	}
	switch trimmedLeft[0] {
	case '=', '+', '-', '@', '\t', '\r':
		return "'" + s
	default:
		return s
	}
}

func formatMinorDecimal(minor int64) string {
	neg := minor < 0
	abs := minor
	if neg {
		abs = -abs
	}
	if neg {
		return fmt.Sprintf("-%d.%02d", abs/100, abs%100)
	}
	return fmt.Sprintf("%d.%02d", abs/100, abs%100)
}

func (s *Server) handleCustomerGet(w http.ResponseWriter, r *http.Request) {
	sess, _ := SessionFromContext(r.Context())

	accountID, ok := parsePositiveID(r.PathValue("id"))
	if !ok {
		s.renderErrorPage(w, r, http.StatusNotFound, "Клиент не найден", "Запрошенный клиент не найден или был обезличен.")
		return
	}

	minLossRub := parseMinLossRub(r.URL.Query().Get("min_loss"), s.cfg.MinLossRub)
	sortParam := cohort.NormalizeQueueSort(r.URL.Query().Get("sort"))
	returnURL := sanitizeReturnQueueURL(r.URL.Query().Get("return_to"), minLossRub)
	plan := strings.TrimSpace(r.URL.Query().Get("plan"))
	if plan == "" {
		plan = extractPlanFromReturnURL(returnURL)
	}

	db, release, err := s.requestDB(r.Context(), sess)
	if err != nil {
		s.handleSandboxAcquireError(w, r, sess, err, "acquire db for customer failed")
		return
	}
	defer release()

	cohortSvc := s.cohortForDB(db)
	detail, err := cohortSvc.GetCustomerDetail(r.Context(), accountID, minLossRub*100)
	if err != nil {
		if errors.Is(err, cohort.ErrAccountNotFound) {
			s.renderErrorPage(w, r, http.StatusNotFound, "Клиент не найден", "Запрошенный клиент не найден или был обезличен.")
			return
		}
		s.logger.Error("get customer detail failed", "account_id", accountID, "err", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	if detail.CanAct && (sortParam != "" || plan != "") {
		if nextID, nextErr := cohortSvc.FindNextPendingAccountIDWithPlan(r.Context(), accountID, minLossRub*100, sortParam, plan); nextErr == nil {
			detail.NextAccountID = nextID
		}
	}

	drafts := buildCustomerDraftVariants(detail)
	if !isHTMX(r) {
		s.recordProductEvent(r, "customer_view")
	}
	s.renderPage(w, http.StatusOK, "customer.html", customerPageData{
		basePageData: s.baseDataWithSidebarDB(r.Context(), db, sess, "Карточка клиента", "queue"),
		Detail:       detail,
		MinLossRub:   minLossRub,
		Sort:         sortParam,
		Plan:         plan,
		ReturnURL:    returnURL,
		BillingURL:   s.buildBillingAccountURL(detail.ExternalID),
		DraftShort:   drafts.Short,
		DraftEmail:   drafts.Email,
		ReasonTags:   domain.AllReasonTags,
	})
}

func (s *Server) handleCustomerActionPost(w http.ResponseWriter, r *http.Request) {
	sess, _ := SessionFromContext(r.Context())

	accountID, ok := parsePositiveID(r.PathValue("id"))
	if !ok {
		http.NotFound(w, r)
		return
	}

	if err := r.ParseForm(); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			http.Error(w, "Request Entity Too Large", http.StatusRequestEntityTooLarge)
			return
		}
	}
	status := strings.TrimSpace(r.FormValue("status"))
	note := r.FormValue("note")
	reasonTag := strings.TrimSpace(r.FormValue("reason_tag"))
	source := strings.TrimSpace(r.FormValue("source"))
	tab := strings.TrimSpace(r.FormValue("tab"))
	if tab != cohort.TabWork && tab != cohort.TabControl && tab != cohort.TabLowRisk && tab != cohort.TabNoScore {
		tab = cohort.TabWork
	}
	filterStatus := strings.TrimSpace(r.FormValue("filter_status"))
	if filterStatus != cohort.StatusFilterAll &&
		filterStatus != cohort.StatusFilterPending &&
		filterStatus != cohort.StatusFilterContacted &&
		filterStatus != cohort.StatusFilterSkipped {
		filterStatus = cohort.StatusFilterAll
	}
	minLossRub := parseMinLossRub(r.FormValue("min_loss"), s.cfg.MinLossRub)
	sortParam := normalizeSortForTab(tab, r.FormValue("sort"))
	search := strings.TrimSpace(r.FormValue("q"))
	signal := cohort.NormalizeQueueSignal(r.FormValue("signal"))
	nextPipeline := strings.TrimSpace(r.FormValue("next")) == "1"
	returnURL := sanitizeReturnQueueURL(r.FormValue("return_to"), minLossRub)
	plan := strings.TrimSpace(r.FormValue("plan"))
	if plan == "" {
		plan = extractPlanFromReturnURL(returnURL)
	}

	if sess.SandboxReadOnly {
		w.Header().Set("Retry-After", "60")
		s.renderActionError(w, r, sess, http.StatusTooManyRequests, source, accountID, minLossRub,
			"Достигнут лимит активных демо-песочниц — включён режим только чтения. Повторите попытку через 60 сек.", true)
		return
	}

	if s.cfg.DemoMode && s.cfg.PublicLanding {
		clientIP := s.clientIP(r)
		allowedIP, retryIP := s.demoActionIPLimiter.Allow(clientIP)
		allowedSess, retrySess := s.demoActionSessLimiter.Allow(sess.ID)
		allowedGlob, retryGlob := s.demoActionGlobalLimiter.Allow("global")
		if !allowedIP || !allowedSess || !allowedGlob {
			retryAfter := retryIP
			if !allowedSess && retrySess > retryAfter {
				retryAfter = retrySess
			}
			if !allowedGlob && retryGlob > retryAfter {
				retryAfter = retryGlob
			}
			secs := retryAfterSeconds(retryAfter)
			w.Header().Set("Retry-After", strconv.Itoa(secs))
			if s.logger != nil {
				s.logger.Warn("demo action rate limited", "retry_after_sec", secs)
			}
			s.renderActionError(w, r, sess, http.StatusTooManyRequests, source, accountID, minLossRub,
				fmt.Sprintf("Слишком много действий в демо-режиме. Повторите попытку через %d сек.", secs), true)
			return
		}
		s.demoActionIPLimiter.RecordFailure(clientIP)
		s.demoActionSessLimiter.RecordFailure(sess.ID)
		s.demoActionGlobalLimiter.RecordFailure("global")
	}

	db, release, err := s.requestDB(r.Context(), sess)
	if err != nil {
		s.handleSandboxAcquireError(w, r, sess, err, "acquire db for customer action failed")
		return
	}
	defer release()

	cohortSvc := s.cohortForDB(db)
	_, err = cohortSvc.RecordAction(r.Context(), cohort.ActionRequest{
		AccountID:  accountID,
		OperatorID: sess.OperatorName,
		Status:     status,
		Note:       note,
		ReasonTag:  reasonTag,
	})
	if err != nil {
		switch {
		case errors.Is(err, cohort.ErrAccountNotFound):
			s.renderActionErrorDB(w, r, db, sess, http.StatusNotFound, source, accountID, minLossRub, "Клиент не найден.", false)
			return
		case errors.Is(err, cohort.ErrAccountErased):
			s.renderActionErrorDB(w, r, db, sess, http.StatusConflict, source, accountID, minLossRub, "Клиент был обезличен по 152-ФЗ; фиксация действий невозможна.", false)
			return
		case errors.Is(err, cohort.ErrControlCohortForbidden):
			s.logger.Warn("action rejected for control cohort", "account_id", accountID)
			s.renderActionErrorDB(w, r, db, sess, http.StatusConflict, source, accountID, minLossRub, "Действия для клиентов контрольной группы запрещены.", true)
			return
		case errors.Is(err, cohort.ErrNoActiveAssignment):
			s.renderActionErrorDB(w, r, db, sess, http.StatusConflict, source, accountID, minLossRub, "У клиента нет активного назначения в рабочей очереди.", true)
			return
		case errors.Is(err, cohort.ErrNoteTooLong):
			s.renderActionErrorDB(w, r, db, sess, http.StatusBadRequest, source, accountID, minLossRub, "Заметка слишком длинная (максимум 1000 символов).", true)
			return
		case errors.Is(err, cohort.ErrInvalidReasonTag):
			s.renderActionErrorDB(w, r, db, sess, http.StatusBadRequest, source, accountID, minLossRub, "Недопустимый тег причины.", true)
			return
		case errors.Is(err, cohort.ErrInvalidActionStatus), errors.Is(err, cohort.ErrInvalidOperator):
			s.renderActionErrorDB(w, r, db, sess, http.StatusBadRequest, source, accountID, minLossRub, "Некорректный статус действия.", true)
			return
		default:
			s.logger.Error("record customer action failed", "account_id", accountID, "err", err)
			http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			return
		}
	}

	s.logger.Info("customer action recorded", "account_id", accountID, "status", status)
	s.recordAudit(r.Context(), sess, "customer_action", &accountID, map[string]any{
		"status":     status,
		"reason_tag": reasonTag,
	})
	s.recordProductEvent(r, "action_logged")

	if nextPipeline {
		nextID, nextErr := cohortSvc.FindNextPendingAccountIDWithPlan(r.Context(), accountID, minLossRub*100, sortParam, plan)
		if nextErr != nil {
			s.logger.Warn("find next pending after action failed", "account_id", accountID, "err", nextErr)
		}
		target := returnURL
		if nextID != nil {
			target = buildCustomerCardURL(*nextID, minLossRub, sortParam, plan, returnURL)
		}
		if isHTMX(r) {
			w.Header().Set("HX-Redirect", target)
			w.WriteHeader(http.StatusOK)
			return
		}
		http.Redirect(w, r, target, http.StatusSeeOther)
		return
	}

	if isHTMX(r) {
		detail, detailErr := cohortSvc.GetCustomerDetail(r.Context(), accountID, minLossRub*100)
		if detailErr != nil {
			s.logger.Error("reload customer after action failed", "account_id", accountID, "err", detailErr)
			http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			return
		}

		hxTarget := strings.TrimSpace(r.Header.Get("HX-Target"))
		if source == "queue" || strings.HasPrefix(hxTarget, "queue-row-") {
			qRes, qErr := cohortSvc.ListQueue(r.Context(), cohort.QueueFilter{
				Tab:          tab,
				MinLossMinor: minLossRub * 100,
				Status:       filterStatus,
				Signal:       signal,
				Plan:         plan,
				Search:       search,
				Sort:         sortParam,
				Page:         1,
				PageSize:     cohort.DefaultPageSize,
			})
			if qErr != nil {
				s.logger.Error("reload queue summary after action failed", "account_id", accountID, "err", qErr)
				http.Error(w, "Internal Server Error", http.StatusInternalServerError)
				return
			}

			activeControlPercent := s.activeControlPercentDB(r.Context(), db)
			base := s.baseData(sess, "Очередь", "queue")
			base.Sidebar = s.loadSidebarStatusDB(r.Context(), db)
			if !base.Sidebar.HasRuns {
				base.Sidebar.HasRuns = true
			}
			noControlMode := activeControlPercent == 0 && base.Sidebar.ControlCount == 0
			base.Sidebar.ControlPercent = activeControlPercent
			base.Sidebar.NoControlMode = noControlMode

			showRow := true
			switch filterStatus {
			case cohort.StatusFilterPending:
				showRow = detail.ActionStatus == domain.ContactStatusNone
			case cohort.StatusFilterContacted:
				showRow = detail.ActionStatus == domain.ContactStatusContacted
			case cohort.StatusFilterSkipped:
				showRow = detail.ActionStatus == domain.ContactStatusSkipped
			}

			effectiveSort := cohort.EffectiveQueueSort(qRes.Tab, sortParam)
			pageData := queuePageData{
				basePageData:     base,
				Tab:              qRes.Tab,
				MinLossRub:       minLossRub,
				Status:           filterStatus,
				Search:           search,
				Signal:           signal,
				Plan:             plan,
				Sort:             sortParam,
				EffectiveSort:    effectiveSort,
				ViewOptions:      buildQueueViewOptions(qRes.Tab, qRes.TabCounts, noControlMode),
				SortOptions:      buildQueueSortOptions(qRes.Tab, effectiveSort),
				OOB:              true,
				HasRuns:          true,
				HasActiveFilters: computeHasActiveFiltersWithPlan(qRes.Tab, minLossRub, filterStatus, search, signal, plan),
				NoControlMode:    noControlMode,
				ControlPercent:   activeControlPercent,
				ConfigMinLossRub: s.cfg.MinLossRub,
				ConfigVIPLossRub: s.cfg.VIPLossRub,
				AsOf:             base.Sidebar.LatestAsOf,
				Queue:            qRes,
			}
			rowView := queueRowView{
				Item:       queueItemFromDetail(detail),
				Tab:        tab,
				MinLossRub: minLossRub,
				Status:     filterStatus,
				Search:     search,
				Signal:     signal,
				Plan:       plan,
				Sort:       sortParam,
				ReturnURL:  pageData.ReturnURL(),
				AsOf:       base.Sidebar.LatestAsOf,
				CSRFToken:  sess.CSRFToken,
			}
			s.renderBlock(w, http.StatusOK, "queue.html", "queue_action_oob", queueActionHTMXData{
				ShowRow:      showRow,
				SwapFullList: !showRow && qRes.TotalCount == 0,
				Row:          rowView,
				Page:         pageData,
			})
			return
		}

		if detail.CanAct && (sortParam != "" || plan != "") {
			if nextID, nextErr := cohortSvc.FindNextPendingAccountIDWithPlan(r.Context(), accountID, minLossRub*100, sortParam, plan); nextErr == nil {
				detail.NextAccountID = nextID
			}
		}
		drafts := buildCustomerDraftVariants(detail)
		s.renderBlock(w, http.StatusOK, "customer.html", "customer_action_htmx", customerPageData{
			basePageData: s.baseDataWithSidebarDB(r.Context(), db, sess, "Карточка клиента", "queue"),
			Detail:       detail,
			MinLossRub:   minLossRub,
			Sort:         sortParam,
			Plan:         plan,
			ReturnURL:    returnURL,
			BillingURL:   s.buildBillingAccountURL(detail.ExternalID),
			DraftShort:   drafts.Short,
			DraftEmail:   drafts.Email,
			ReasonTags:   domain.AllReasonTags,
		})
		return
	}

	if source == "queue" {
		params := url.Values{}
		params.Set("tab", tab)
		params.Set("min_loss", strconv.FormatInt(minLossRub, 10))
		params.Set("status", filterStatus)
		if search != "" {
			params.Set("q", search)
		}
		if signal != "" && signal != cohort.SignalAll {
			params.Set("signal", signal)
		}
		if plan != "" {
			params.Set("plan", plan)
		}
		if sortParam != "" {
			params.Set("sort", sortParam)
		}
		http.Redirect(w, r, "/queue?"+params.Encode(), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, buildCustomerCardURL(accountID, minLossRub, sortParam, plan, returnURL), http.StatusSeeOther)
}

func (s *Server) handleCustomerErasePost(w http.ResponseWriter, r *http.Request) {
	sess, _ := SessionFromContext(r.Context())

	accountID, ok := parsePositiveID(r.PathValue("id"))
	if !ok {
		if isHTMX(r) {
			http.NotFound(w, r)
			return
		}
		s.renderErrorPage(w, r, http.StatusNotFound, "Клиент не найден", "Запрошенный клиент не найден или был обезличен.")
		return
	}

	if err := r.ParseForm(); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			http.Error(w, "Request Entity Too Large", http.StatusRequestEntityTooLarge)
			return
		}
	}
	confirm := r.FormValue("confirm")

	db, release, err := s.requestDB(r.Context(), sess)
	if err != nil {
		s.handleSandboxAcquireError(w, r, sess, err, "acquire db for erase failed")
		return
	}
	defer release()

	cohortSvc := s.cohortForDB(db)

	if sess.SandboxReadOnly {
		w.Header().Set("Retry-After", "60")
		const roMsg = "Достигнут лимит активных демо-песочниц — включён режим только чтения. Повторите попытку через 60 сек."
		if isHTMX(r) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = fmt.Fprintf(w, `<div id="erase-result" class="alert-error mt-md" role="alert" data-testid="erase-error">%s</div>`, template.HTMLEscapeString(roMsg))
			return
		}
		http.Error(w, roMsg, http.StatusTooManyRequests)
		return
	}

	if confirm != "УДАЛИТЬ" {
		const eraseErrMsg = "Для подтверждения обезличивания введите ровно УДАЛИТЬ."
		if isHTMX(r) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprintf(w, `<div id="erase-result" class="alert-error mt-md" role="alert" data-testid="erase-error">%s</div>`, template.HTMLEscapeString(eraseErrMsg))
			return
		}
		minLossRub := parseMinLossRub(r.FormValue("min_loss"), s.cfg.MinLossRub)
		sortParam := cohort.NormalizeQueueSort(r.FormValue("sort"))
		returnURL := sanitizeReturnQueueURL(r.FormValue("return_to"), minLossRub)
		plan := strings.TrimSpace(r.FormValue("plan"))
		if plan == "" {
			plan = extractPlanFromReturnURL(returnURL)
		}
		detail, err := cohortSvc.GetCustomerDetail(r.Context(), accountID, minLossRub*100)
		if err != nil {
			if errors.Is(err, cohort.ErrAccountNotFound) {
				s.renderErrorPage(w, r, http.StatusNotFound, "Клиент не найден", "Запрошенный клиент не найден или был обезличен.")
				return
			}
			s.logger.Error("reload customer after invalid erase confirm failed", "account_id", accountID, "err", err)
			http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			return
		}
		if detail.CanAct && (sortParam != "" || plan != "") {
			if nextID, nextErr := cohortSvc.FindNextPendingAccountIDWithPlan(r.Context(), accountID, minLossRub*100, sortParam, plan); nextErr == nil {
				detail.NextAccountID = nextID
			}
		}
		drafts := buildCustomerDraftVariants(detail)
		s.renderPage(w, http.StatusBadRequest, "customer.html", customerPageData{
			basePageData: s.baseDataWithSidebarDB(r.Context(), db, sess, "Карточка клиента", "queue"),
			Detail:       detail,
			MinLossRub:   minLossRub,
			Sort:         sortParam,
			Plan:         plan,
			ReturnURL:    returnURL,
			BillingURL:   s.buildBillingAccountURL(detail.ExternalID),
			DraftShort:   drafts.Short,
			DraftEmail:   drafts.Email,
			ReasonTags:   domain.AllReasonTags,
			EraseError:   eraseErrMsg,
		})
		return
	}

	if db != nil {
		var erasedAt sql.NullString
		err := db.QueryRowContext(r.Context(), `SELECT erased_at FROM accounts WHERE id = ?`, accountID).Scan(&erasedAt)
		if errors.Is(err, sql.ErrNoRows) || erasedAt.Valid {
			if isHTMX(r) {
				http.NotFound(w, r)
				return
			}
			s.renderErrorPage(w, r, http.StatusNotFound, "Клиент не найден", "Запрошенный клиент не найден или был обезличен.")
			return
		}
		if err != nil {
			s.logger.Error("check account before erase failed", "account_id", accountID, "err", err)
			http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			return
		}
	}

	if allowed, retryAfter := s.allowDemoDestructiveOp(r); !allowed {
		secs := retryAfterSeconds(retryAfter)
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		if s.logger != nil {
			s.logger.Warn("demo customer erase cooldown active", "retry_after_sec", secs)
		}
		eraseCooldownMsg := fmt.Sprintf("Обезличивание клиентов в демо-режиме временно ограничено. Повторите попытку через %d сек.", secs)
		if isHTMX(r) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = fmt.Fprintf(w, `<div id="erase-result" class="alert-error mt-md" role="alert" data-testid="erase-error">%s</div>`, template.HTMLEscapeString(eraseCooldownMsg))
			return
		}
		minLossRub := parseMinLossRub(r.FormValue("min_loss"), s.cfg.MinLossRub)
		sortParam := cohort.NormalizeQueueSort(r.FormValue("sort"))
		returnURL := sanitizeReturnQueueURL(r.FormValue("return_to"), minLossRub)
		plan := strings.TrimSpace(r.FormValue("plan"))
		if plan == "" {
			plan = extractPlanFromReturnURL(returnURL)
		}
		detail, err := cohortSvc.GetCustomerDetail(r.Context(), accountID, minLossRub*100)
		if err != nil {
			if errors.Is(err, cohort.ErrAccountNotFound) {
				s.renderErrorPage(w, r, http.StatusNotFound, "Клиент не найден", "Запрошенный клиент не найден или был обезличен.")
				return
			}
			s.logger.Error("reload customer after erase cooldown failed", "account_id", accountID, "err", err)
			http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			return
		}
		if detail.CanAct && (sortParam != "" || plan != "") {
			if nextID, nextErr := cohortSvc.FindNextPendingAccountIDWithPlan(r.Context(), accountID, minLossRub*100, sortParam, plan); nextErr == nil {
				detail.NextAccountID = nextID
			}
		}
		drafts := buildCustomerDraftVariants(detail)
		s.renderPage(w, http.StatusTooManyRequests, "customer.html", customerPageData{
			basePageData: s.baseDataWithSidebarDB(r.Context(), db, sess, "Карточка клиента", "queue"),
			Detail:       detail,
			MinLossRub:   minLossRub,
			Sort:         sortParam,
			Plan:         plan,
			ReturnURL:    returnURL,
			BillingURL:   s.buildBillingAccountURL(detail.ExternalID),
			DraftShort:   drafts.Short,
			DraftEmail:   drafts.Email,
			ReasonTags:   domain.AllReasonTags,
			EraseError:   eraseCooldownMsg,
		})
		return
	}

	origExternalID, err := cohortSvc.EraseAccountWithExternalID(r.Context(), accountID)
	if err != nil {
		if errors.Is(err, cohort.ErrAccountNotFound) {
			if isHTMX(r) {
				http.NotFound(w, r)
				return
			}
			s.renderErrorPage(w, r, http.StatusNotFound, "Клиент не найден", "Запрошенный клиент не найден или был обезличен.")
			return
		}
		s.logger.Error("erase account failed", "account_id", accountID, "err", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	s.pendingStore.PurgeExternalID(origExternalID)

	// Strictly anonymized audit entry per 152-FZ (no PII).
	s.logger.Info("account erased per 152-FZ", "account_id", accountID)
	s.recordAudit(r.Context(), sess, "customer_erased", &accountID, nil)

	if isHTMX(r) {
		w.Header().Set("HX-Redirect", "/queue?erased=1")
		w.WriteHeader(http.StatusOK)
		return
	}
	http.Redirect(w, r, "/queue?erased=1", http.StatusSeeOther)
}

func (s *Server) renderActionError(
	w http.ResponseWriter,
	r *http.Request,
	sess Session,
	status int,
	source string,
	accountID int64,
	minLossRub int64,
	msg string,
	reloadDetail bool,
) {
	if s.cfg.DemoMode && s.sandboxes != nil && sess.Authenticated {
		db, release, err := s.requestDB(r.Context(), sess)
		if err == nil {
			defer release()
			s.renderActionErrorDB(w, r, db, sess, status, source, accountID, minLossRub, msg, reloadDetail)
			return
		}
	}
	s.renderActionErrorDB(w, r, s.db, sess, status, source, accountID, minLossRub, msg, reloadDetail)
}

func (s *Server) renderActionErrorDB(
	w http.ResponseWriter,
	r *http.Request,
	db *sql.DB,
	sess Session,
	status int,
	source string,
	accountID int64,
	minLossRub int64,
	msg string,
	reloadDetail bool,
) {
	hxTarget := strings.TrimSpace(r.Header.Get("HX-Target"))
	if (source == "queue" || strings.HasPrefix(hxTarget, "queue-row-")) && isHTMX(r) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(status)
		_, _ = fmt.Fprintf(w, `<tr id="queue-row-%d"><td colspan="7"><div class="alert-error" role="alert" data-testid="action-error">%s</div></td></tr>`, accountID, template.HTMLEscapeString(msg))
		return
	}

	if reloadDetail && db != nil {
		cohortSvc := s.cohortForDB(db)
		detail, err := cohortSvc.GetCustomerDetail(r.Context(), accountID, minLossRub*100)
		if err == nil {
			sortParam := cohort.NormalizeQueueSort(r.FormValue("sort"))
			returnURL := sanitizeReturnQueueURL(r.FormValue("return_to"), minLossRub)
			plan := strings.TrimSpace(r.FormValue("plan"))
			if plan == "" {
				plan = extractPlanFromReturnURL(returnURL)
			}
			if detail.CanAct && (sortParam != "" || plan != "") {
				if nextID, nextErr := cohortSvc.FindNextPendingAccountIDWithPlan(r.Context(), accountID, minLossRub*100, sortParam, plan); nextErr == nil {
					detail.NextAccountID = nextID
				}
			}
			drafts := buildCustomerDraftVariants(detail)
			data := customerPageData{
				basePageData: s.baseDataWithSidebarDB(r.Context(), db, sess, "Карточка клиента", "queue"),
				Detail:       detail,
				MinLossRub:   minLossRub,
				Sort:         sortParam,
				Plan:         plan,
				ReturnURL:    returnURL,
				BillingURL:   s.buildBillingAccountURL(detail.ExternalID),
				DraftShort:   drafts.Short,
				DraftEmail:   drafts.Email,
				ReasonTags:   domain.AllReasonTags,
				ActionError:  msg,
			}
			if isHTMX(r) {
				s.renderBlock(w, status, "customer.html", "customer_action_htmx", data)
				return
			}
			s.renderPage(w, status, "customer.html", data)
			return
		}
		if !errors.Is(err, cohort.ErrAccountNotFound) {
			s.logger.Error("reload customer detail after action error failed", "account_id", accountID, "err", err)
		}
	}

	if isHTMX(r) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(status)
		_, _ = fmt.Fprintf(w, `<section id="action-panel" class="card" data-testid="action-panel"><div class="alert-error" role="alert" data-testid="action-error">%s</div></section>`, template.HTMLEscapeString(msg))
		return
	}

	heading := "Клиент не найден"
	if status == http.StatusConflict {
		heading = "Действие недоступно"
	} else if status == http.StatusBadRequest {
		heading = "Ошибка запроса"
	}
	s.renderErrorPage(w, r, status, heading, msg)
}

func computeHasActiveFiltersWithPlan(tab string, minLossRub int64, status, search, signal, plan string) bool {
	if strings.TrimSpace(plan) != "" {
		return true
	}
	return computeHasActiveFilters(tab, minLossRub, status, search, signal)
}

func computeHasActiveFilters(tab string, minLossRub int64, status, search, signal string) bool {
	if strings.TrimSpace(search) != "" {
		return true
	}
	if sig := cohort.NormalizeQueueSignal(signal); sig != cohort.SignalAll {
		return true
	}
	if tab == cohort.TabWork && status != "" && status != cohort.StatusFilterAll {
		return true
	}
	if (tab == cohort.TabWork || tab == cohort.TabControl) && minLossRub > 0 {
		return true
	}
	return false
}

func queueItemFromDetail(d *cohort.CustomerDetail) cohort.QueueItem {
	item := cohort.QueueItem{
		AccountID:           d.AccountID,
		ExternalID:          d.ExternalID,
		DisplayName:         d.DisplayName,
		Email:               d.Email,
		Currency:            d.Currency,
		ScoreStatus:         d.ScoreStatus,
		RiskScore:           d.RiskScore,
		ExpectedLossMinor:   d.ExpectedLossMinor,
		NearestPaymentMinor: d.NearestPaymentMinor,
		RiskReason:          d.RiskReason,
		ActionStatus:        d.ActionStatus,
		UpdatedAt:           d.UpdatedAt,
	}
	if d.Assignment != nil {
		item.Cohort = d.Assignment.Cohort
		item.LossBucket = d.Assignment.LossBucket
		item.AssignmentLossMinor = d.Assignment.ExpectedLossMinor
		we := d.Assignment.WindowEndAt
		item.WindowEndAt = &we
	}
	for _, svc := range d.Services {
		if !svc.Scorable {
			continue
		}
		if svc.Status == domain.ServiceStatusSuspended {
			item.HasSuspended = true
		}
		if !svc.ExpiresAt.IsZero() && (item.NearestExpiresAt == nil || svc.ExpiresAt.Before(*item.NearestExpiresAt)) {
			t := svc.ExpiresAt
			item.NearestExpiresAt = &t
		}
	}
	return item
}

func (s *Server) buildBillingAccountURL(externalID string) string {
	tmpl := strings.TrimSpace(s.cfg.BillingAccountURL)
	ext := strings.TrimSpace(externalID)
	if tmpl == "" || ext == "" {
		return ""
	}
	pathPart := tmpl
	suffixPart := ""
	if idx := strings.IndexAny(tmpl, "?#"); idx >= 0 {
		pathPart = tmpl[:idx]
		suffixPart = tmpl[idx:]
	}
	pathEsc := url.PathEscape(ext)
	if ext == "." {
		pathEsc = "%2E"
	} else if ext == ".." {
		pathEsc = "%2E%2E"
	}
	queryEsc := url.QueryEscape(ext)
	return strings.ReplaceAll(pathPart, "{account_id}", pathEsc) +
		strings.ReplaceAll(suffixPart, "{account_id}", queryEsc)
}

func sanitizeReturnQueueURL(raw string, minLossRub int64) string {
	fallback := fmt.Sprintf("/queue?min_loss=%d", minLossRub)
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.ContainsAny(trimmed, "\\\r\n") || strings.HasPrefix(trimmed, "//") {
		return fallback
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme != "" || u.Host != "" || u.User != nil || u.Path != "/queue" {
		return fallback
	}
	return u.RequestURI()
}

func extractPlanFromReturnURL(returnURL string) string {
	u, err := url.Parse(returnURL)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(u.Query().Get("plan"))
}

func buildCustomerCardURL(accountID int64, minLossRub int64, sortParam, planParam, returnURL string) string {
	params := url.Values{}
	params.Set("min_loss", strconv.FormatInt(minLossRub, 10))
	if s := cohort.NormalizeQueueSort(sortParam); s != "" {
		params.Set("sort", s)
	}
	if p := strings.TrimSpace(planParam); p != "" {
		params.Set("plan", p)
	}
	defaultReturn := fmt.Sprintf("/queue?min_loss=%d", minLossRub)
	if returnURL != "" && returnURL != defaultReturn {
		params.Set("return_to", returnURL)
	}
	return fmt.Sprintf("/customers/%d?%s", accountID, params.Encode())
}

func buildCustomerDraftVariants(detail *cohort.CustomerDetail) domain.DraftVariants {
	if detail == nil || !detail.CanAct {
		return domain.DraftVariants{}
	}
	acc := domain.ParsedAccount{
		ExternalID:   detail.ExternalID,
		DisplayName:  detail.DisplayName,
		Email:        detail.Email,
		Phone:        detail.Phone,
		BalanceMinor: detail.BalanceMinor,
		Currency:     detail.Currency,
	}
	services := make([]domain.ServiceScore, 0, len(detail.Services))
	for _, svc := range detail.Services {
		services = append(services, domain.ServiceScore{
			Service: domain.ParsedService{
				AccountExternalID: detail.ExternalID,
				ExternalID:        svc.ExternalID,
				PlanName:          svc.PlanName,
				PriceMinor:        svc.PriceMinor,
				PaymentTerm:       svc.PaymentTerm,
				Status:            svc.Status,
				CreatedAt:         svc.CreatedAt,
				ExpiresAt:         svc.ExpiresAt,
				AutoProlong:       svc.AutoProlong,
			},
			Scorable:          svc.Scorable,
			Score:             svc.ServiceScore,
			MonthlyPriceMinor: domain.MonthlyPriceMinor(svc.PriceMinor, svc.PaymentTerm),
			ExpectedLossMinor: svc.ExpectedLossMinor,
			Factors:           svc.Factors,
		})
	}
	scored := domain.AccountScore{
		AccountExternalID:   detail.ExternalID,
		ScoreStatus:         detail.ScoreStatus,
		RiskScore:           detail.RiskScore,
		ExpectedLossMinor:   detail.ExpectedLossMinor,
		NearestPaymentMinor: detail.NearestPaymentMinor,
		RiskReason:          detail.RiskReason,
		TopFactors:          detail.TopFactors,
		Services:            services,
	}
	return domain.BuildDraftVariants(acc, scored)
}

func parsePositiveID(raw string) (int64, bool) {
	id, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

func normalizeSortForTab(tab, rawSort string) string {
	s := cohort.NormalizeQueueSort(rawSort)
	if s == "" {
		return ""
	}
	switch tab {
	case cohort.TabNoScore:
		if s == cohort.SortClientAsc || s == cohort.SortClientDesc {
			return s
		}
		return ""
	case cohort.TabControl, cohort.TabLowRisk:
		if s == cohort.SortStatusAsc || s == cohort.SortStatusDesc {
			return ""
		}
		return s
	default:
		return s
	}
}

func buildQueueViewOptions(activeTab string, counts cohort.QueueTabCounts, noControlMode bool) []QueueViewOption {
	opts := []QueueViewOption{
		{
			Value:    cohort.TabWork,
			Label:    fmt.Sprintf("Рабочая очередь (%d)", counts.Work),
			Selected: activeTab == cohort.TabWork,
			TestID:   "tab-work",
		},
	}
	if !(noControlMode && counts.Control == 0) {
		opts = append(opts, QueueViewOption{
			Value:    cohort.TabControl,
			Label:    fmt.Sprintf("Контрольная группа (%d)", counts.Control),
			Selected: activeTab == cohort.TabControl,
			TestID:   "tab-control",
		})
	}
	opts = append(opts,
		QueueViewOption{
			Value:    cohort.TabLowRisk,
			Label:    fmt.Sprintf("Низкий риск < 70 (%d)", counts.LowRisk),
			Selected: activeTab == cohort.TabLowRisk,
			TestID:   "tab-low-risk",
		},
		QueueViewOption{
			Value:    cohort.TabNoScore,
			Label:    fmt.Sprintf("Без оценки (%d)", counts.NoScore),
			Selected: activeTab == cohort.TabNoScore,
			TestID:   "tab-no-score",
		},
	)
	return opts
}

func buildQueueSortOptions(tab, effectiveSort string) []QueueSortOption {
	var opts []QueueSortOption
	switch tab {
	case cohort.TabNoScore:
		opts = []QueueSortOption{
			{Value: cohort.SortDefault, Label: "По умолчанию"},
			{Value: cohort.SortClientAsc, Label: "Клиент: А–Я"},
			{Value: cohort.SortClientDesc, Label: "Клиент: Я–А"},
		}
	case cohort.TabLowRisk:
		opts = []QueueSortOption{
			{Value: cohort.SortRiskDesc, Label: "Сначала высокий риск"},
			{Value: cohort.SortRiskAsc, Label: "Сначала низкий риск"},
			{Value: cohort.SortLossDesc, Label: "Сначала большие потери"},
			{Value: cohort.SortLossAsc, Label: "Сначала меньшие потери"},
			{Value: cohort.SortClientAsc, Label: "Клиент: А–Я"},
			{Value: cohort.SortClientDesc, Label: "Клиент: Я–А"},
		}
	case cohort.TabControl:
		opts = []QueueSortOption{
			{Value: cohort.SortLossDesc, Label: "Сначала большие потери"},
			{Value: cohort.SortLossAsc, Label: "Сначала меньшие потери"},
			{Value: cohort.SortRiskDesc, Label: "Сначала высокий риск"},
			{Value: cohort.SortRiskAsc, Label: "Сначала низкий риск"},
			{Value: cohort.SortClientAsc, Label: "Клиент: А–Я"},
			{Value: cohort.SortClientDesc, Label: "Клиент: Я–А"},
		}
	default:
		opts = []QueueSortOption{
			{Value: cohort.SortLossDesc, Label: "Сначала большие потери"},
			{Value: cohort.SortLossAsc, Label: "Сначала меньшие потери"},
			{Value: cohort.SortRiskDesc, Label: "Сначала высокий риск"},
			{Value: cohort.SortRiskAsc, Label: "Сначала низкий риск"},
			{Value: cohort.SortStatusAsc, Label: "Сначала не отработаны"},
			{Value: cohort.SortStatusDesc, Label: "Сначала пропущенные и отработанные"},
			{Value: cohort.SortClientAsc, Label: "Клиент: А–Я"},
			{Value: cohort.SortClientDesc, Label: "Клиент: Я–А"},
		}
	}
	for i := range opts {
		opts[i].Selected = opts[i].Value == effectiveSort
	}
	return opts
}
