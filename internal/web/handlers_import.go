package web

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"norisk/internal/cohort"
	"norisk/internal/domain"
	"norisk/internal/ingest"
	"norisk/internal/storage"
	webassets "norisk/web"
)

const recentRunsLimit = 10

type scoreRunRow struct {
	ID            int64
	Source        string
	AsOf          time.Time
	Status        string
	AccountsTotal int
	ScoredCount   int
	NoScoreCount  int
	Note          string
	CreatedAt     time.Time
}

type importResultView struct {
	Kind               string // "" | completed | awaiting_confirm | validation_error | error | info
	RunID              int64
	AsOf               time.Time
	AccountsTotal      int
	ScoredCount        int
	NoScoreCount       int
	RenewedEvents      int
	ChurnedEvents      int
	AssignedWork       int
	AssignedControl    int
	AssignedVIP        int
	NoControlMode      bool
	PendingToken       string
	PrevActiveCount    int
	MissingActiveCount int
	MissingPct         string
	SkippedOrderRows   int
	LimitedDataMode    bool
	CSRFToken          string
	Errors             []domain.FieldError
	Message            string
	NextStepHint       string
	ShowDemoLinks      bool
}

type importPageData struct {
	basePageData
	ImportResult          importResultView
	Runs                  []scoreRunRow
	OOB                   bool
	DemoAutoSeed          bool
	DemoStage             int // 0: no completed runs, 1: snapshot 1 loaded, 2: snapshot 2+ loaded
	DemoActionsCount      int
	DemoWorkCount         int
	DemoControlCount      int
	ActiveControlPercent  int
	DefaultControlPercent int
	SelectedQueueMode     string
	HasActiveAssignments  bool
}

func (s *Server) handleImportGet(w http.ResponseWriter, r *http.Request) {
	sess, _ := SessionFromContext(r.Context())
	db, release, err := s.requestDB(r.Context(), sess)
	if err != nil {
		s.handleSandboxAcquireError(w, r, sess, err, "acquire db for import failed")
		return
	}
	defer release()

	runs, err := s.loadRecentRunsDB(r.Context(), db, recentRunsLimit)
	if err != nil {
		s.logger.Error("load score_runs failed", "err", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	var resView importResultView
	if r.URL.Query().Get("reset") == "1" {
		msg := "Данные песочницы очищены. Нажмите «Загрузить День 1», чтобы загрузить стартовый снимок."
		showLinks := false
		if s.cfg.DemoAutoSeed {
			msg = "Песочница сброшена к исходным данным (День 1)."
			showLinks = true
		}
		resView = importResultView{
			Kind:          "info",
			Message:       msg,
			ShowDemoLinks: showLinks,
		}
	}

	activePct := s.activeControlPercentDB(r.Context(), db)
	data := s.buildImportPageDataDB(r.Context(), db, sess, resView, runs, false, queueModeFromControlPercent(activePct))
	s.renderPage(w, http.StatusOK, "import.html", data)
}

func (s *Server) tryAcquireImportSem(w http.ResponseWriter, r *http.Request, sess Session) (func(), bool) {
	if s.importSem == nil {
		return func() {}, true
	}
	select {
	case s.importSem <- struct{}{}:
		return func() { <-s.importSem }, true
	default:
		w.Header().Set("Retry-After", "5")
		s.renderImportOutcome(w, r, sess, http.StatusTooManyRequests, importResultView{
			Kind:    "error",
			Message: "Сервер уже обрабатывает несколько импортов. Повторите попытку через несколько секунд.",
		})
		return nil, false
	}
}

func (s *Server) handleImportPost(w http.ResponseWriter, r *http.Request) {
	sess, _ := SessionFromContext(r.Context())

	if s.cfg.DemoMode {
		s.renderImportOutcome(w, r, sess, http.StatusForbidden, importResultView{
			Kind:    "error",
			Message: "Демо-режим: загрузка произвольных CSV с реальными ПДн отключена. Используйте встроенные демо-снимки.",
		})
		return
	}

	mediaType := requestMediaType(r)
	if mediaType == "multipart/form-data" {
		defer func() {
			if r.MultipartForm != nil {
				_ = r.MultipartForm.RemoveAll()
			}
		}()
		if r.MultipartForm == nil {
			r.Body = http.MaxBytesReader(w, r.Body, maxMultipartMemoryBytes)
			if err := r.ParseMultipartForm(maxMultipartMemoryBytes); err != nil {
				var maxErr *http.MaxBytesError
				if errors.As(err, &maxErr) {
					s.renderImportOutcome(w, r, sess, http.StatusUnprocessableEntity, importResultView{
						Kind: "validation_error",
						Errors: []domain.FieldError{{
							Row:     0,
							Field:   "file",
							Code:    "file_too_large",
							Message: "Файл превышает максимально допустимый размер 20 МБ",
						}},
					})
					return
				}
				s.renderImportOutcome(w, r, sess, http.StatusUnprocessableEntity, importResultView{
					Kind: "validation_error",
					Errors: []domain.FieldError{{
						Row:     0,
						Field:   "file",
						Code:    "invalid_multipart",
						Message: "Не удалось разобрать загруженную форму",
					}},
				})
				return
			}
		}
	} else {
		release, ok := s.tryAcquireImportSem(w, r, sess)
		if !ok {
			return
		}
		defer release()

		r.Body = http.MaxBytesReader(w, r.Body, maxFormBodyBytes)
		if err := r.ParseForm(); err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				http.Error(w, "Request Entity Too Large", http.StatusRequestEntityTooLarge)
				return
			}
		}
	}

	// Branch A: confirmation of a paused (>20% drop) snapshot bound to current session.
	if strings.EqualFold(strings.TrimSpace(r.FormValue("confirm_drop")), "true") {
		pendingToken := strings.TrimSpace(r.FormValue("pending_token"))
		res, err := s.importer.ConfirmPending(r.Context(), ingest.ConfirmRequest{
			PendingToken: pendingToken,
			SessionID:    sess.ID,
		})
		if err != nil {
			switch {
			case errors.Is(err, ingest.ErrPendingSessionMismatch):
				s.logger.Warn("pending import confirmation rejected: session mismatch")
				s.renderImportOutcome(w, r, sess, http.StatusForbidden, importResultView{
					Kind:    "error",
					Message: "Токен подтверждения принадлежит другой сессии.",
				})
				return
			case errors.Is(err, ingest.ErrPendingNotFound), errors.Is(err, ingest.ErrPendingExpired):
				s.renderImportOutcome(w, r, sess, http.StatusConflict, importResultView{
					Kind:    "error",
					Message: "Токен подтверждения не найден или истёк (срок действия 10 минут). Загрузите CSV-файл повторно.",
				})
				return
			case errors.Is(err, ingest.ErrPendingStale):
				s.renderImportOutcome(w, r, sess, http.StatusConflict, importResultView{
					Kind:    "error",
					Message: "С момента паузы импорта база уже изменилась (был выполнен другой импорт). Загрузите CSV-файл заново.",
				})
				return
			case errors.Is(err, ingest.ErrOutOfOrderSnapshot):
				s.renderImportOutcome(w, r, sess, http.StatusConflict, importResultView{
					Kind:    "error",
					Message: "Дата среза снимка раньше последнего завершённого импорта. Загрузите файл заново с актуальной датой.",
				})
				return
			default:
				s.logger.Error("confirm pending import failed", "err", err)
				http.Error(w, "Internal Server Error", http.StatusInternalServerError)
				return
			}
		}

		s.logger.Info("csv import confirmed and completed",
			"run_id", res.RunID,
			"accounts_total", res.AccountsTotal,
			"renewed", res.RenewedEvents,
			"churned", res.ChurnedEvents,
		)
		s.recordAudit(r.Context(), sess, "import_completed", nil, map[string]any{
			"run_id":         res.RunID,
			"accounts_total": res.AccountsTotal,
			"renewed":        res.RenewedEvents,
			"churned":        res.ChurnedEvents,
			"confirm_drop":   true,
		})
		s.renderImportOutcome(w, r, sess, http.StatusOK, completedImportView(res, "", s.activeControlPercent(r.Context()) == 0))
		return
	}

	// Branch B: new CSV file upload.
	file, _, err := r.FormFile("file")
	if err != nil {
		s.renderImportOutcome(w, r, sess, http.StatusUnprocessableEntity, importResultView{
			Kind: "validation_error",
			Errors: []domain.FieldError{{
				Row:     0,
				Field:   "file",
				Code:    "missing_file",
				Message: "Выберите CSV-файл для загрузки",
			}},
		})
		return
	}
	defer func() { _ = file.Close() }()

	asOf, err := parseOptionalAsOf(r.FormValue("as_of"))
	if err != nil {
		s.renderImportOutcome(w, r, sess, http.StatusUnprocessableEntity, importResultView{
			Kind: "validation_error",
			Errors: []domain.FieldError{{
				Row:     0,
				Field:   "as_of",
				Code:    "invalid_date",
				Message: "Некорректный формат даты среза (используйте ГГГГ-ММ-ДД)",
			}},
		})
		return
	}

	priceUnit, err := parsePriceUnit(r.FormValue("unit"))
	if err != nil {
		s.renderImportOutcome(w, r, sess, http.StatusUnprocessableEntity, importResultView{
			Kind: "validation_error",
			Errors: []domain.FieldError{{
				Row:     0,
				Field:   "unit",
				Code:    "invalid_unit",
				Message: "Недопустимая единица измерения (ожидается: рубли или копейки)",
			}},
		})
		return
	}

	var controlPctPtr *int
	if rawMode := strings.TrimSpace(r.FormValue("queue_mode")); rawMode != "" {
		parsedPct, modeOK := s.parseQueueMode(rawMode)
		if !modeOK {
			s.renderImportOutcome(w, r, sess, http.StatusUnprocessableEntity, importResultView{
				Kind: "validation_error",
				Errors: []domain.FieldError{{
					Row:     0,
					Field:   "queue_mode",
					Code:    "invalid_queue_mode",
					Message: "Недопустимый режим распределения очереди",
				}},
			})
			return
		}
		controlPctPtr = &parsedPct
	}

	if effectiveSessionRole(sess) == storage.RoleSeniorOperator {
		if controlPctPtr != nil {
			currentPct := s.activeControlPercentDB(r.Context(), s.db)
			if *controlPctPtr != currentPct {
				s.denyRole(w, r, sess, storage.RoleOwner)
				return
			}
		}
		controlPctPtr = nil
	}

	var clientsFile io.ReadCloser
	if cf, _, cfErr := r.FormFile("clients_file"); cfErr == nil {
		clientsFile = cf
		defer func() { _ = clientsFile.Close() }()
	}

	res, err := s.importer.ImportCSV(r.Context(), ingest.ImportRequest{
		Reader:         file,
		ClientsReader:  clientsFile,
		Source:         domain.RunSourceCSV,
		AsOf:           asOf,
		PriceUnit:      priceUnit,
		SessionID:      sess.ID,
		ConfirmDrop:    false,
		ControlPercent: controlPctPtr,
	})
	s.handleImportResult(w, r, sess, domain.RunSourceCSV, res, err, "")
}

func (s *Server) handleDemoLoadPost(w http.ResponseWriter, r *http.Request) {
	if !s.cfg.DemoMode {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	sess, _ := SessionFromContext(r.Context())

	if err := r.ParseForm(); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			http.Error(w, "Request Entity Too Large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}

	if sess.SandboxReadOnly {
		w.Header().Set("Retry-After", "60")
		s.renderImportOutcome(w, r, sess, http.StatusTooManyRequests, importResultView{
			Kind:    "error",
			Message: "Достигнут лимит активных демо-песочниц — включён режим только чтения. Повторите попытку через 60 сек.",
		})
		return
	}

	if s.sandboxes != nil && sess.SandboxID != "" {
		unlockOp := s.sandboxes.LockOp(sess.SandboxID)
		defer unlockOp()
	}

	db, release, err := s.requestDB(r.Context(), sess)
	if err != nil {
		s.handleSandboxAcquireError(w, r, sess, err, "acquire db for demo load failed")
		return
	}
	defer release()

	step := strings.TrimSpace(r.FormValue("step"))
	var overridePct *int
	if step == "" || step == "all" || step == "1" {
		if rawMode := strings.TrimSpace(r.FormValue("queue_mode")); rawMode != "" {
			parsedPct, modeOK := s.parseQueueMode(rawMode)
			if !modeOK {
				s.renderImportOutcomeDB(w, r, db, sess, http.StatusBadRequest, importResultView{
					Kind:    "error",
					Message: "Некорректный режим распределения очереди.",
				})
				return
			}
			overridePct = &parsedPct
		}
	}

	switch step {
	case "", "all":
		if s.sandboxes == nil {
			s.demoSeedMu.Lock()
			defer s.demoSeedMu.Unlock()
		}

		desiredPct := s.activeControlPercentDB(r.Context(), db)
		if overridePct != nil {
			desiredPct = *overridePct
		}

		var existingRuns int
		if qErr := db.QueryRowContext(r.Context(), `SELECT COUNT(1) FROM score_runs`).Scan(&existingRuns); qErr != nil {
			s.logger.Error("check existing demo runs failed", "err", qErr)
			http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			return
		}
		if existingRuns > 0 {
			if allowed, retryAfter := s.allowDemoDestructiveOp(r); !allowed {
				secs := retryAfterSeconds(retryAfter)
				w.Header().Set("Retry-After", strconv.Itoa(secs))
				if s.logger != nil {
					s.logger.Warn("demo load cooldown active", "step", step, "retry_after_sec", secs)
				}
				s.renderImportOutcomeDB(w, r, db, sess, http.StatusTooManyRequests, importResultView{
					Kind:    "error",
					Message: fmt.Sprintf("Перезагрузка песочницы временно ограничена. Повторите попытку через %d сек.", secs),
				})
				return
			}
			if rErr := s.resetDemoTablesWithControlTxDB(r.Context(), db, &desiredPct); rErr != nil {
				s.logger.Error("reset demo before full reload failed", "err", rErr)
				http.Error(w, "Internal Server Error", http.StatusInternalServerError)
				return
			}
			if s.pendingStore != nil {
				s.pendingStore.DeleteBySession(sess.ID)
			}
		} else {
			if sErr := storage.SetControlPercent(r.Context(), db, desiredPct); sErr != nil {
				s.logger.Error("save demo control_percent failed", "err", sErr)
				http.Error(w, "Internal Server Error", http.StatusInternalServerError)
				return
			}
		}

		res1, res2, err := s.importDemoBothSnapshotsDB(r.Context(), db, sess.ID, &desiredPct)
		if err != nil {
			s.handleImportResultDB(w, r, db, sess, domain.RunSourceDemo, res2, err, "")
			return
		}
		res2.AssignedWork += res1.AssignedWork
		res2.AssignedControl += res1.AssignedControl
		res2.AssignedVIP += res1.AssignedVIP

		hint := "Песочница готова: загружены День 1 и День 8. Откройте Очередь для работы с карточками или Отчёт для оценки продлений."
		if desiredPct == 0 {
			hint = "Песочница готова (режим: все в работу). Загружены День 1 и День 8 — откройте Очередь или Отчёт."
		}
		s.handleImportResultDB(w, r, db, sess, domain.RunSourceDemo, res2, nil, hint)
		return
	case "advance":
		s.handleDemoAdvanceLocked(w, r, db, sess, "/report")
		return
	case "1":
		// Supported for Day 1 load and incremental step-by-step API compatibility.
	case "2":
		if strings.TrimSpace(r.FormValue("seed_actions")) == "1" {
			target := safeDemoRedirect(r.FormValue("redirect"), "/report")
			s.handleDemoAdvanceLocked(w, r, db, sess, target)
			return
		}
		// Supported for incremental step-by-step API compatibility and unit tests (no extra seeded actions).
	default:
		s.renderImportOutcomeDB(w, r, db, sess, http.StatusBadRequest, importResultView{
			Kind:    "error",
			Message: "Некорректный шаг демо.",
		})
		return
	}

	assetPath := "demo/snapshot_1.csv"
	asOf := demoSnap1AsOf
	if step == "2" {
		assetPath = "demo/snapshot_2.csv"
		asOf = demoSnap2AsOf
	}

	raw, err := webassets.FS.ReadFile(assetPath)
	if err != nil {
		s.logger.Error("read embedded demo fixture failed", "step", step, "err", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	if s.sandboxes == nil {
		s.demoSeedMu.Lock()
		defer s.demoSeedMu.Unlock()
	}

	var (
		hint          string
		controlPctPtr *int
	)
	if step == "1" {
		desiredPct := s.activeControlPercentDB(r.Context(), db)
		if overridePct != nil {
			desiredPct = *overridePct
		}
		controlPctPtr = &desiredPct

		var existingRuns int
		if qErr := db.QueryRowContext(r.Context(), `SELECT COUNT(1) FROM score_runs`).Scan(&existingRuns); qErr != nil {
			s.logger.Error("check existing demo runs failed", "err", qErr)
			http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			return
		}
		if existingRuns > 0 {
			if allowed, retryAfter := s.allowDemoDestructiveOp(r); !allowed {
				secs := retryAfterSeconds(retryAfter)
				w.Header().Set("Retry-After", strconv.Itoa(secs))
				if s.logger != nil {
					s.logger.Warn("demo load cooldown active", "step", step, "retry_after_sec", secs)
				}
				s.renderImportOutcomeDB(w, r, db, sess, http.StatusTooManyRequests, importResultView{
					Kind:    "error",
					Message: fmt.Sprintf("Перезагрузка песочницы временно ограничена. Повторите попытку через %d сек.", secs),
				})
				return
			}
			if rErr := s.resetDemoTablesWithControlTxDB(r.Context(), db, &desiredPct); rErr != nil {
				s.logger.Error("reset demo before step 1 reload failed", "err", rErr)
				http.Error(w, "Internal Server Error", http.StatusInternalServerError)
				return
			}
			if s.pendingStore != nil {
				s.pendingStore.DeleteBySession(sess.ID)
			}
		} else {
			if sErr := storage.SetControlPercent(r.Context(), db, desiredPct); sErr != nil {
				s.logger.Error("save demo control_percent failed", "err", sErr)
				http.Error(w, "Internal Server Error", http.StatusInternalServerError)
				return
			}
		}

		if desiredPct == 0 {
			hint = "Шаг 1 выполнен (режим: все в работу). Откройте Очередь для работы с карточками или перейдите в Отчёт и нажмите «Прокрутить 7 дней»."
		} else {
			hint = "Шаг 1 выполнен. Откройте Очередь, отметьте клиентов из рабочей группы, затем перейдите в Отчёт и нажмите «Прокрутить 7 дней»."
		}
	} else {
		_, completed, latestAsOf, qErr := s.demoSnapshotProgressDB(r.Context(), db)
		if qErr != nil {
			s.logger.Error("check demo snapshot progress failed", "err", qErr)
			http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			return
		}
		if completed >= 2 && latestAsOf >= demoLatestAsOfStr {
			s.renderImportOutcomeDB(w, r, db, sess, http.StatusOK, importResultView{
				Kind:          "info",
				Message:       "Демо-снимок 2 (День 8) уже загружен — данные актуальны.",
				ShowDemoLinks: true,
			})
			return
		}
		if s.activeControlPercentDB(r.Context(), db) == 0 {
			hint = "Шаг 2 выполнен. Откройте Отчёт, чтобы посмотреть показатели продлений и удержания."
		} else {
			hint = "Шаг 2 выполнен. Откройте Отчёт, чтобы сравнить долю продлений в рабочей и контрольной группах."
		}
	}

	res, err := s.importerForDB(db).ImportCSV(r.Context(), ingest.ImportRequest{
		Reader:         bytes.NewReader(raw),
		Source:         domain.RunSourceDemo,
		AsOf:           asOf,
		PriceUnit:      domain.PriceUnitRub,
		SessionID:      sess.ID,
		ConfirmDrop:    false,
		ControlPercent: controlPctPtr,
	})
	if step == "2" && err == nil && res.Status == domain.RunStatusCompleted {
		s.recordProductEvent(r, "demo_step2")
	}
	s.handleImportResultDB(w, r, db, sess, domain.RunSourceDemo, res, err, hint)
}

func safeDemoRedirect(raw, fallback string) string {
	switch strings.TrimSpace(raw) {
	case "/report", "/import", "/queue":
		return strings.TrimSpace(raw)
	default:
		return fallback
	}
}

func (s *Server) handleDemoAdvancePost(w http.ResponseWriter, r *http.Request) {
	if !s.cfg.DemoMode {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	sess, _ := SessionFromContext(r.Context())

	if err := r.ParseForm(); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			http.Error(w, "Request Entity Too Large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}

	if sess.SandboxReadOnly {
		w.Header().Set("Retry-After", "60")
		if isHTMX(r) {
			http.Error(w, "Достигнут лимит активных демо-песочниц — включён режим только чтения. Повторите попытку через 60 сек.", http.StatusTooManyRequests)
			return
		}
		s.renderErrorPage(w, r, http.StatusTooManyRequests, "Режим только чтения", "Достигнут лимит активных демо-песочниц — включён режим только чтения. Повторите попытку через 60 сек.")
		return
	}

	if s.sandboxes != nil && sess.SandboxID != "" {
		unlockOp := s.sandboxes.LockOp(sess.SandboxID)
		defer unlockOp()
	}

	db, release, err := s.requestDB(r.Context(), sess)
	if err != nil {
		s.handleSandboxAcquireError(w, r, sess, err, "acquire db for demo advance failed")
		return
	}
	defer release()

	target := safeDemoRedirect(r.FormValue("redirect"), "/report")
	s.handleDemoAdvanceLocked(w, r, db, sess, target)
}

func (s *Server) handleDemoAdvanceLocked(w http.ResponseWriter, r *http.Request, db *sql.DB, sess Session, redirectTarget string) {
	if s.sandboxes == nil {
		s.demoSeedMu.Lock()
		defer s.demoSeedMu.Unlock()
	}

	advanced, res, err := s.advanceDemoToDay8DB(r.Context(), db, sess.ID)
	if err != nil {
		s.logger.Error("demo advance to day 8 failed", "err", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	if advanced {
		s.recordProductEvent(r, "demo_step2")
		s.logger.Info("demo advanced to day 8",
			"run_id", res.RunID,
			"renewed", res.RenewedEvents,
			"churned", res.ChurnedEvents,
		)
	}

	if isHTMX(r) {
		w.Header().Set("HX-Redirect", redirectTarget)
		w.WriteHeader(http.StatusOK)
		return
	}
	http.Redirect(w, r, redirectTarget, http.StatusSeeOther)
}

func (s *Server) handleDemoResetPost(w http.ResponseWriter, r *http.Request) {
	if !s.cfg.DemoMode {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	sess, _ := SessionFromContext(r.Context())

	if err := r.ParseForm(); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			http.Error(w, "Request Entity Too Large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}

	if sess.SandboxReadOnly {
		w.Header().Set("Retry-After", "60")
		s.renderImportOutcome(w, r, sess, http.StatusTooManyRequests, importResultView{
			Kind:    "error",
			Message: "Достигнут лимит активных демо-песочниц — включён режим только чтения. Повторите попытку через 60 сек.",
		})
		return
	}

	var overridePct *int
	if rawMode := strings.TrimSpace(r.FormValue("queue_mode")); rawMode != "" {
		parsedPct, modeOK := s.parseQueueMode(rawMode)
		if !modeOK {
			s.renderImportOutcome(w, r, sess, http.StatusBadRequest, importResultView{
				Kind:    "error",
				Message: "Некорректный режим распределения очереди.",
			})
			return
		}
		overridePct = &parsedPct
	}

	if allowed, retryAfter := s.allowDemoDestructiveOp(r); !allowed {
		secs := retryAfterSeconds(retryAfter)
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		if s.logger != nil {
			s.logger.Warn("demo reset cooldown active", "retry_after_sec", secs)
		}
		s.renderImportOutcome(w, r, sess, http.StatusTooManyRequests, importResultView{
			Kind:    "error",
			Message: fmt.Sprintf("Сброс песочницы временно ограничен. Повторите попытку через %d сек.", secs),
		})
		return
	}

	if s.sandboxes != nil && sess.SandboxID != "" {
		unlockOp := s.sandboxes.LockOp(sess.SandboxID)
		defer unlockOp()
	} else {
		s.demoSeedMu.Lock()
		defer s.demoSeedMu.Unlock()
	}

	desiredPct := s.defaultControlPercent()
	if s.sandboxes != nil && sess.SandboxID != "" {
		db, release, err := s.sandboxes.AcquireDB(r.Context(), sess.SandboxID)
		if err != nil {
			s.handleSandboxAcquireError(w, r, sess, err, "acquire db for demo reset failed")
			return
		}
		desiredPct = s.activeControlPercentDB(r.Context(), db)
		release()
	}
	if overridePct != nil {
		desiredPct = *overridePct
	}

	if s.sandboxes != nil && sess.SandboxID != "" {
		tplName := templateNameForDemo(s.cfg.DemoAutoSeed, desiredPct)
		if err := s.sandboxes.ResetSandbox(r.Context(), sess.SandboxID, tplName); err != nil {
			s.handleSandboxAcquireError(w, r, sess, err, "demo sandbox reset failed")
			return
		}
	}

	if s.pendingStore != nil {
		s.pendingStore.DeleteBySession(sess.ID)
	}

	resetMsg := "Данные песочницы очищены. Нажмите «Загрузить День 1», чтобы загрузить стартовый снимок."
	showLinks := false
	if s.cfg.DemoAutoSeed {
		resetMsg = "Песочница сброшена к исходным данным (День 1)."
		showLinks = true
	}

	s.logger.Info("demo database reset completed")

	if isHTMX(r) {
		s.renderImportOutcome(w, r, sess, http.StatusOK, importResultView{
			Kind:          "info",
			Message:       resetMsg,
			ShowDemoLinks: showLinks,
		})
		return
	}
	target := safeDemoRedirect(r.FormValue("redirect"), "/import?reset=1")
	if target == "/import" {
		target = "/import?reset=1"
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

func (s *Server) handleDemoTemplateGet(w http.ResponseWriter, r *http.Request) {
	raw, err := webassets.FS.ReadFile("demo/template.csv")
	if err != nil {
		s.logger.Error("read embedded template.csv failed", "err", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="norisk-template.csv"`)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

func (s *Server) handleImportResult(
	w http.ResponseWriter,
	r *http.Request,
	sess Session,
	source string,
	res ingest.ImportResult,
	err error,
	nextStepHint string,
) {
	s.handleImportResultDB(w, r, s.db, sess, source, res, err, nextStepHint)
}

func (s *Server) handleImportResultDB(
	w http.ResponseWriter,
	r *http.Request,
	db *sql.DB,
	sess Session,
	source string,
	res ingest.ImportResult,
	err error,
	nextStepHint string,
) {
	if err != nil {
		var valErr *domain.ValidationError
		if errors.As(err, &valErr) {
			s.logger.Info("snapshot import rejected",
				"source", source,
				"run_id", res.RunID,
				"error_count", len(valErr.Errors),
			)
			msg := ""
			if valErr.Truncated {
				msg = fmt.Sprintf("Показаны первые %d ошибок валидации.", len(valErr.Errors))
			}
			s.renderImportOutcomeDB(w, r, db, sess, http.StatusUnprocessableEntity, importResultView{
				Kind:    "validation_error",
				Errors:  valErr.Errors,
				Message: msg,
			})
			return
		}
		if errors.Is(err, ingest.ErrOutOfOrderSnapshot) {
			s.logger.Warn("snapshot import rejected: out-of-order as_of", "source", source)
			s.renderImportOutcomeDB(w, r, db, sess, http.StatusConflict, importResultView{
				Kind:    "error",
				Message: "Дата среза снимка раньше последнего завершённого импорта. Данные в базе не изменены — загрузите снимок за текущую или более позднюю дату.",
			})
			return
		}
		s.logger.Error("snapshot import failed", "source", source, "err", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	if res.Status == domain.RunStatusAwaitingConfirm {
		s.logger.Info("snapshot import awaiting drop confirmation",
			"source", source,
			"run_id", res.RunID,
			"missing_active", res.MissingActiveCount,
			"prev_active", res.PrevActiveCount,
		)
		s.recordAudit(r.Context(), sess, "import_awaiting_confirm", nil, map[string]any{
			"run_id":         res.RunID,
			"missing_active": res.MissingActiveCount,
			"prev_active":    res.PrevActiveCount,
		})
		pct := math.Round(res.MissingRatio * 1000) / 10
		s.renderImportOutcomeDB(w, r, db, sess, http.StatusConflict, importResultView{
			Kind:               "awaiting_confirm",
			RunID:              res.RunID,
			PendingToken:       res.PendingToken,
			PrevActiveCount:    res.PrevActiveCount,
			MissingActiveCount: res.MissingActiveCount,
			MissingPct:         fmt.Sprintf("%.1f", pct),
			CSRFToken:          sess.CSRFToken,
		})
		return
	}

	s.logger.Info("snapshot import completed",
		"source", source,
		"run_id", res.RunID,
		"accounts_total", res.AccountsTotal,
		"scored_count", res.ScoredCount,
		"no_score_count", res.NoScoreCount,
		"renewed", res.RenewedEvents,
		"churned", res.ChurnedEvents,
	)
	s.recordAudit(r.Context(), sess, "import_completed", nil, map[string]any{
		"run_id":         res.RunID,
		"accounts_total": res.AccountsTotal,
		"renewed":        res.RenewedEvents,
		"churned":        res.ChurnedEvents,
	})
	s.renderImportOutcomeDB(w, r, db, sess, http.StatusOK, completedImportView(res, nextStepHint, s.activeControlPercentDB(r.Context(), db) == 0))
}

func completedImportView(res ingest.ImportResult, hint string, noControlMode bool) importResultView {
	return importResultView{
		Kind:             "completed",
		RunID:            res.RunID,
		AsOf:             res.AsOf,
		AccountsTotal:    res.AccountsTotal,
		ScoredCount:      res.ScoredCount,
		NoScoreCount:     res.NoScoreCount,
		RenewedEvents:    res.RenewedEvents,
		ChurnedEvents:    res.ChurnedEvents,
		AssignedWork:     res.AssignedWork,
		AssignedControl:  res.AssignedControl,
		AssignedVIP:      res.AssignedVIP,
		SkippedOrderRows: res.SkippedOrderRows,
		LimitedDataMode:  res.LimitedDataMode,
		NoControlMode:    noControlMode && res.AssignedControl == 0,
		NextStepHint:     hint,
	}
}

func (s *Server) buildImportPageData(
	ctx context.Context,
	sess Session,
	resView importResultView,
	runs []scoreRunRow,
	oob bool,
	selectedMode string,
) importPageData {
	return s.buildImportPageDataDB(ctx, s.db, sess, resView, runs, oob, selectedMode)
}

func (s *Server) buildImportPageDataDB(
	ctx context.Context,
	db *sql.DB,
	sess Session,
	resView importResultView,
	runs []scoreRunRow,
	oob bool,
	selectedMode string,
) importPageData {
	demoStage, demoActions, demoWork, demoControl := s.loadDemoStatusDB(ctx, db)
	activePct := s.activeControlPercentDB(ctx, db)
	hasActive := s.hasActiveAssignmentsDB(ctx, db)
	if selectedMode == "" {
		selectedMode = queueModeFromControlPercent(activePct)
	}
	return importPageData{
		basePageData:          s.baseDataWithSidebarDB(ctx, db, sess, "Импорт", "import"),
		ImportResult:          resView,
		Runs:                  runs,
		OOB:                   oob,
		DemoAutoSeed:          s.cfg.DemoAutoSeed,
		DemoStage:             demoStage,
		DemoActionsCount:      demoActions,
		DemoWorkCount:         demoWork,
		DemoControlCount:      demoControl,
		ActiveControlPercent:  activePct,
		DefaultControlPercent: s.defaultControlPercent(),
		SelectedQueueMode:     selectedMode,
		HasActiveAssignments:  hasActive,
	}
}

func (s *Server) renderImportOutcome(w http.ResponseWriter, r *http.Request, sess Session, status int, resView importResultView) {
	if s.cfg.DemoMode && s.sandboxes != nil && sess.Authenticated {
		db, release, err := s.requestDB(r.Context(), sess)
		if err == nil {
			defer release()
			s.renderImportOutcomeDB(w, r, db, sess, status, resView)
			return
		}
	}
	s.renderImportOutcomeDB(w, r, s.db, sess, status, resView)
}

func (s *Server) renderImportOutcomeDB(w http.ResponseWriter, r *http.Request, db *sql.DB, sess Session, status int, resView importResultView) {
	runs, err := s.loadRecentRunsDB(r.Context(), db, recentRunsLimit)
	if err != nil {
		s.logger.Error("load recent runs after import failed", "err", err)
	}

	activePct := s.activeControlPercentDB(r.Context(), db)
	hasActive := s.hasActiveAssignmentsDB(r.Context(), db)
	selectedMode := queueModeFromControlPercent(activePct)
	if !s.cfg.DemoMode && !hasActive && (r.Form != nil || r.MultipartForm != nil) {
		if rawMode := strings.TrimSpace(r.FormValue("queue_mode")); rawMode != "" {
			if parsedPct, ok := s.parseQueueMode(rawMode); ok {
				selectedMode = queueModeFromControlPercent(parsedPct)
			}
		}
	}
	data := s.buildImportPageDataDB(r.Context(), db, sess, resView, runs, isHTMX(r), selectedMode)

	if isHTMX(r) {
		s.renderBlock(w, status, "import.html", "import_htmx", data)
		return
	}
	s.renderPage(w, status, "import.html", data)
}

func (s *Server) loadRecentRuns(ctx context.Context, limit int) ([]scoreRunRow, error) {
	return s.loadRecentRunsDB(ctx, s.db, limit)
}

func (s *Server) loadRecentRunsDB(ctx context.Context, db *sql.DB, limit int) ([]scoreRunRow, error) {
	if db == nil {
		return nil, nil
	}
	rows, err := db.QueryContext(ctx, `
		SELECT id, source, as_of, status, accounts_total, scored_count, no_score_count, note, created_at
		FROM score_runs
		ORDER BY id DESC
		LIMIT ?
	`, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	out := make([]scoreRunRow, 0, limit)
	for rows.Next() {
		var (
			r          scoreRunRow
			asOfStr    string
			createdStr string
		)
		if err := rows.Scan(
			&r.ID, &r.Source, &asOfStr, &r.Status,
			&r.AccountsTotal, &r.ScoredCount, &r.NoScoreCount,
			&r.Note, &createdStr,
		); err != nil {
			return nil, err
		}
		if t, err := domain.ParseUTC(asOfStr); err == nil {
			r.AsOf = t
		}
		if t, err := domain.ParseUTC(createdStr); err == nil {
			r.CreatedAt = t
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Server) loadDemoStatus(ctx context.Context) (stage int, actions int, workCount int, controlCount int) {
	return s.loadDemoStatusDB(ctx, s.db)
}

func (s *Server) loadDemoStatusDB(ctx context.Context, db *sql.DB) (stage int, actions int, workCount int, controlCount int) {
	if db == nil || !s.cfg.DemoMode {
		return 0, 0, 0, 0
	}
	_, completed, latestAsOf, err := s.demoSnapshotProgressDB(ctx, db)
	if err != nil || completed == 0 {
		return 0, 0, 0, 0
	}
	stage = 1
	if latestAsOf >= demoLatestAsOfStr || completed >= 2 {
		stage = 2
	}
	_ = db.QueryRowContext(ctx, `SELECT COUNT(1) FROM action_logs`).Scan(&actions)
	svc := s.cohortForDB(db)
	if qRes, qErr := svc.ListQueue(ctx, cohort.QueueFilter{
		Tab:          cohort.TabWork,
		MinLossMinor: s.cfg.MinLossMinor(),
		Page:         1,
		PageSize:     1,
	}); qErr == nil {
		workCount = qRes.TabCounts.Work
		controlCount = qRes.TabCounts.Control
	}
	return stage, actions, workCount, controlCount
}

func parseOptionalAsOf(raw string) (time.Time, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, nil
	}
	layouts := []string{
		time.RFC3339,
		"2006-01-02",
		"2006-01-02 15:04:05",
		"02.01.2006",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, errors.New("invalid as_of date")
}

func parsePriceUnit(raw string) (domain.PriceUnit, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "rub":
		return domain.PriceUnitRub, nil
	case "minor":
		return domain.PriceUnitMinor, nil
	default:
		return "", errors.New("invalid price unit")
	}
}
