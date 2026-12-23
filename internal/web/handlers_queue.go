package web

import (
	"database/sql"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"strconv"
	"strings"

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
	Sort       string
	CSRFToken  string
}

type queuePageData struct {
	basePageData
	Tab              string
	MinLossRub       int64
	Status           string
	Sort             string
	EffectiveSort    string
	ViewOptions      []QueueViewOption
	SortOptions      []QueueSortOption
	OOB              bool
	HasRuns          bool
	LimitedDataMode  bool
	ErasedFlash      bool
	NoControlMode    bool
	ControlPercent   int
	ConfigMinLossRub int64
	ConfigVIPLossRub int64
	Queue            cohort.QueueResult
	Rows             []queueRowView
}

// QueueURL builds a canonical /queue URL preserving min_loss, valid sort for the target tab, status (for work), and page > 1.
func (d queuePageData) QueueURL(tab, status, sort string, page int) string {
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
	if validSort := normalizeSortForTab(targetTab, sort); validSort != "" {
		params.Set("sort", validSort)
	}
	if page > 1 {
		params.Set("page", strconv.Itoa(page))
	}
	return "/queue?" + params.Encode()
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
	BillingURL  string
	ReasonTags  []domain.ReasonTagOption
	ActionError string
	EraseError  string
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

	page := 1
	if p, err := strconv.Atoi(strings.TrimSpace(q.Get("page"))); err == nil && p >= 1 {
		page = p
	}

	sortParam := normalizeSortForTab(tab, q.Get("sort"))

	res, err := s.cohortSvc.ListQueue(r.Context(), cohort.QueueFilter{
		Tab:          tab,
		MinLossMinor: minLossRub * 100,
		Status:       status,
		Sort:         sortParam,
		Page:         page,
		PageSize:     cohort.DefaultPageSize,
	})
	if err != nil {
		s.logger.Error("list queue failed", "err", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	activeControlPercent := s.activeControlPercent(r.Context())
	noControlMode := activeControlPercent == 0 && res.TabCounts.Control == 0
	if noControlMode && tab == cohort.TabControl {
		tab = cohort.TabWork
		sortParam = normalizeSortForTab(tab, sortParam)
		res, err = s.cohortSvc.ListQueue(r.Context(), cohort.QueueFilter{
			Tab:          tab,
			MinLossMinor: minLossRub * 100,
			Status:       status,
			Sort:         sortParam,
			Page:         page,
			PageSize:     cohort.DefaultPageSize,
		})
		if err != nil {
			s.logger.Error("list queue fallback failed", "err", err)
			http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			return
		}
	}

	sortParam = normalizeSortForTab(res.Tab, sortParam)
	effectiveSort := cohort.EffectiveQueueSort(res.Tab, sortParam)
	sortOptions := buildQueueSortOptions(res.Tab, effectiveSort)
	viewOptions := buildQueueViewOptions(res.Tab, res.TabCounts, noControlMode)

	hasRuns := false
	limitedDataMode := false
	if s.db != nil {
		var cnt int
		if err := s.db.QueryRowContext(r.Context(), `SELECT COUNT(1) FROM score_runs WHERE status = 'completed'`).Scan(&cnt); err == nil && cnt > 0 {
			hasRuns = true
			var lm int
			if lmErr := s.db.QueryRowContext(r.Context(), `
				SELECT limited_data_mode FROM score_runs
				WHERE status = 'completed'
				ORDER BY as_of DESC, id DESC LIMIT 1
			`).Scan(&lm); lmErr == nil {
				limitedDataMode = lm == 1
			}
		}
	}

	rows := make([]queueRowView, 0, len(res.Items))
	for _, item := range res.Items {
		rows = append(rows, queueRowView{
			Item:       item,
			Tab:        res.Tab,
			MinLossRub: minLossRub,
			Status:     status,
			Sort:       sortParam,
			CSRFToken:  sess.CSRFToken,
		})
	}

	isQueueHTMX := isHTMX(r) && strings.TrimSpace(r.Header.Get("HX-Target")) == "queue-table"
	data := queuePageData{
		basePageData:     s.baseDataWithSidebar(r.Context(), sess, "Очередь", "queue"),
		Tab:              res.Tab,
		MinLossRub:       minLossRub,
		Status:           status,
		Sort:             sortParam,
		EffectiveSort:    effectiveSort,
		ViewOptions:      viewOptions,
		SortOptions:      sortOptions,
		OOB:              isQueueHTMX,
		HasRuns:          hasRuns,
		LimitedDataMode:  limitedDataMode,
		ErasedFlash:      q.Get("erased") == "1",
		NoControlMode:    noControlMode,
		ControlPercent:   activeControlPercent,
		ConfigMinLossRub: s.cfg.MinLossRub,
		ConfigVIPLossRub: s.cfg.VIPLossRub,
		Queue:            res,
		Rows:             rows,
	}

	if isQueueHTMX {
		s.renderBlock(w, http.StatusOK, "queue.html", "queue_htmx", data)
		return
	}
	if !isHTMX(r) {
		s.recordProductEvent(r, "queue_view")
	}
	s.renderPage(w, http.StatusOK, "queue.html", data)
}

func (s *Server) handleCustomerGet(w http.ResponseWriter, r *http.Request) {
	sess, _ := SessionFromContext(r.Context())

	accountID, ok := parsePositiveID(r.PathValue("id"))
	if !ok {
		s.renderErrorPage(w, r, http.StatusNotFound, "Клиент не найден", "Запрошенный клиент не найден или был обезличен.")
		return
	}

	minLossRub := parseMinLossRub(r.URL.Query().Get("min_loss"), s.cfg.MinLossRub)
	detail, err := s.cohortSvc.GetCustomerDetail(r.Context(), accountID, minLossRub*100)
	if err != nil {
		if errors.Is(err, cohort.ErrAccountNotFound) {
			s.renderErrorPage(w, r, http.StatusNotFound, "Клиент не найден", "Запрошенный клиент не найден или был обезличен.")
			return
		}
		s.logger.Error("get customer detail failed", "account_id", accountID, "err", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	if !isHTMX(r) {
		s.recordProductEvent(r, "customer_view")
	}
	s.renderPage(w, http.StatusOK, "customer.html", customerPageData{
		basePageData: s.baseDataWithSidebar(r.Context(), sess, "Карточка клиента", "queue"),
		Detail:       detail,
		MinLossRub:   minLossRub,
		BillingURL:   s.buildBillingAccountURL(detail.ExternalID),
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

	_, err := s.cohortSvc.RecordAction(r.Context(), cohort.ActionRequest{
		AccountID:  accountID,
		OperatorID: sess.OperatorName,
		Status:     status,
		Note:       note,
		ReasonTag:  reasonTag,
	})
	if err != nil {
		switch {
		case errors.Is(err, cohort.ErrAccountNotFound):
			s.renderActionError(w, r, sess, http.StatusNotFound, source, accountID, minLossRub, "Клиент не найден.", false)
			return
		case errors.Is(err, cohort.ErrAccountErased):
			s.renderActionError(w, r, sess, http.StatusConflict, source, accountID, minLossRub, "Клиент был обезличен по 152-ФЗ; фиксация действий невозможна.", false)
			return
		case errors.Is(err, cohort.ErrControlCohortForbidden):
			s.logger.Warn("action rejected for control cohort", "account_id", accountID)
			s.renderActionError(w, r, sess, http.StatusConflict, source, accountID, minLossRub, "Действия для клиентов контрольной группы запрещены.", true)
			return
		case errors.Is(err, cohort.ErrNoActiveAssignment):
			s.renderActionError(w, r, sess, http.StatusConflict, source, accountID, minLossRub, "У клиента нет активного назначения в рабочей очереди.", true)
			return
		case errors.Is(err, cohort.ErrNoteTooLong):
			s.renderActionError(w, r, sess, http.StatusBadRequest, source, accountID, minLossRub, "Заметка слишком длинная (максимум 1000 символов).", true)
			return
		case errors.Is(err, cohort.ErrInvalidReasonTag):
			s.renderActionError(w, r, sess, http.StatusBadRequest, source, accountID, minLossRub, "Недопустимый тег причины.", true)
			return
		case errors.Is(err, cohort.ErrInvalidActionStatus), errors.Is(err, cohort.ErrInvalidOperator):
			s.renderActionError(w, r, sess, http.StatusBadRequest, source, accountID, minLossRub, "Некорректный статус действия.", true)
			return
		default:
			s.logger.Error("record customer action failed", "account_id", accountID, "err", err)
			http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			return
		}
	}

	s.logger.Info("customer action recorded", "account_id", accountID, "status", status)
	s.recordProductEvent(r, "action_logged")

	if isHTMX(r) {
		detail, detailErr := s.cohortSvc.GetCustomerDetail(r.Context(), accountID, minLossRub*100)
		if detailErr != nil {
			s.logger.Error("reload customer after action failed", "account_id", accountID, "err", detailErr)
			http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			return
		}

		hxTarget := strings.TrimSpace(r.Header.Get("HX-Target"))
		if source == "queue" || strings.HasPrefix(hxTarget, "queue-row-") {
			s.renderBlock(w, http.StatusOK, "queue.html", "queue_row", queueRowView{
				Item:       queueItemFromDetail(detail),
				Tab:        tab,
				MinLossRub: minLossRub,
				Status:     filterStatus,
				Sort:       sortParam,
				CSRFToken:  sess.CSRFToken,
			})
			return
		}

		s.renderBlock(w, http.StatusOK, "customer.html", "action_panel", customerPageData{
			basePageData: s.baseData(sess, "Карточка клиента", "queue"),
			Detail:       detail,
			MinLossRub:   minLossRub,
			BillingURL:   s.buildBillingAccountURL(detail.ExternalID),
			ReasonTags:   domain.AllReasonTags,
		})
		return
	}

	if source == "queue" {
		params := url.Values{}
		params.Set("tab", tab)
		params.Set("min_loss", strconv.FormatInt(minLossRub, 10))
		params.Set("status", filterStatus)
		if sortParam != "" {
			params.Set("sort", sortParam)
		}
		http.Redirect(w, r, "/queue?"+params.Encode(), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/customers/%d?min_loss=%d", accountID, minLossRub), http.StatusSeeOther)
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
	if confirm != "УДАЛИТЬ" {
		const eraseErrMsg = "Для подтверждения обезличивания введите ровно УДАЛИТЬ."
		if isHTMX(r) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprintf(w, `<div id="erase-result" class="alert-error mt-md" role="alert" data-testid="erase-error">%s</div>`, template.HTMLEscapeString(eraseErrMsg))
			return
		}
		minLossRub := parseMinLossRub(r.FormValue("min_loss"), s.cfg.MinLossRub)
		detail, err := s.cohortSvc.GetCustomerDetail(r.Context(), accountID, minLossRub*100)
		if err != nil {
			if errors.Is(err, cohort.ErrAccountNotFound) {
				s.renderErrorPage(w, r, http.StatusNotFound, "Клиент не найден", "Запрошенный клиент не найден или был обезличен.")
				return
			}
			s.logger.Error("reload customer after invalid erase confirm failed", "account_id", accountID, "err", err)
			http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			return
		}
		s.renderPage(w, http.StatusBadRequest, "customer.html", customerPageData{
			basePageData: s.baseDataWithSidebar(r.Context(), sess, "Карточка клиента", "queue"),
			Detail:       detail,
			MinLossRub:   minLossRub,
			EraseError:   eraseErrMsg,
		})
		return
	}

	if s.db != nil {
		var erasedAt sql.NullString
		err := s.db.QueryRowContext(r.Context(), `SELECT erased_at FROM accounts WHERE id = ?`, accountID).Scan(&erasedAt)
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
		detail, err := s.cohortSvc.GetCustomerDetail(r.Context(), accountID, minLossRub*100)
		if err != nil {
			if errors.Is(err, cohort.ErrAccountNotFound) {
				s.renderErrorPage(w, r, http.StatusNotFound, "Клиент не найден", "Запрошенный клиент не найден или был обезличен.")
				return
			}
			s.logger.Error("reload customer after erase cooldown failed", "account_id", accountID, "err", err)
			http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			return
		}
		s.renderPage(w, http.StatusTooManyRequests, "customer.html", customerPageData{
			basePageData: s.baseDataWithSidebar(r.Context(), sess, "Карточка клиента", "queue"),
			Detail:       detail,
			MinLossRub:   minLossRub,
			EraseError:   eraseCooldownMsg,
		})
		return
	}

	if err := s.cohortSvc.EraseAccount(r.Context(), accountID); err != nil {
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

	// Strictly anonymized audit entry per 152-FZ (no PII).
	s.logger.Info("account erased per 152-FZ", "account_id", accountID)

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
	hxTarget := strings.TrimSpace(r.Header.Get("HX-Target"))
	if (source == "queue" || strings.HasPrefix(hxTarget, "queue-row-")) && isHTMX(r) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(status)
		_, _ = fmt.Fprintf(w, `<tr id="queue-row-%d"><td colspan="7"><div class="alert-error" role="alert" data-testid="action-error">%s</div></td></tr>`, accountID, template.HTMLEscapeString(msg))
		return
	}

	if reloadDetail {
		detail, err := s.cohortSvc.GetCustomerDetail(r.Context(), accountID, minLossRub*100)
		if err == nil {
			data := customerPageData{
				basePageData: s.baseDataWithSidebar(r.Context(), sess, "Карточка клиента", "queue"),
				Detail:       detail,
				MinLossRub:   minLossRub,
				BillingURL:   s.buildBillingAccountURL(detail.ExternalID),
				ReasonTags:   domain.AllReasonTags,
				ActionError:  msg,
			}
			if isHTMX(r) {
				s.renderBlock(w, status, "customer.html", "action_panel", data)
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
	return item
}

func (s *Server) buildBillingAccountURL(externalID string) string {
	tmpl := strings.TrimSpace(s.cfg.BillingAccountURL)
	if tmpl == "" || strings.TrimSpace(externalID) == "" {
		return ""
	}
	return strings.ReplaceAll(tmpl, "{account_id}", url.QueryEscape(externalID))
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
