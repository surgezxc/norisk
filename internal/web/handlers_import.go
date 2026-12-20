package web

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"mime"
	"net/http"
	"strings"
	"time"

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
	CSRFToken          string
	Errors             []domain.FieldError
	Message            string
	NextStepHint       string
}

type importPageData struct {
	basePageData
	ImportResult          importResultView
	Runs                  []scoreRunRow
	OOB                   bool
	DemoStage             int // 0: no completed runs, 1: snapshot 1 loaded, 2: snapshot 2+ loaded
	DemoActionsCount      int
	ActiveControlPercent  int
	DefaultControlPercent int
	SelectedQueueMode     string
	HasActiveAssignments  bool
}

func (s *Server) handleImportGet(w http.ResponseWriter, r *http.Request) {
	sess, _ := SessionFromContext(r.Context())
	runs, err := s.loadRecentRuns(r.Context(), recentRunsLimit)
	if err != nil {
		s.logger.Error("load score_runs failed", "err", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	var resView importResultView
	if r.URL.Query().Get("reset") == "1" {
		msg := "Демо-данные очищены. Нажмите «1. Загрузить демо-снимок 1 (День 1)», чтобы начать сценарий заново."
		if s.cfg.DemoAutoSeed {
			msg = "Демо-данные сброшены к Дню 1 (снимок 1 автоматически восстановлен)."
		}
		resView = importResultView{
			Kind:    "info",
			Message: msg,
		}
	}

	demoStage, demoActions := s.loadDemoProgress(r.Context())
	activePct := s.activeControlPercent(r.Context())
	s.renderPage(w, http.StatusOK, "import.html", importPageData{
		basePageData:          s.baseData(sess, "Импорт", "import"),
		ImportResult:          resView,
		Runs:                  runs,
		DemoStage:             demoStage,
		DemoActionsCount:      demoActions,
		ActiveControlPercent:  activePct,
		DefaultControlPercent: s.defaultControlPercent(),
		SelectedQueueMode:     queueModeFromControlPercent(activePct),
		HasActiveAssignments:  s.hasActiveAssignments(r.Context()),
	})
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

	mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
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

	res, err := s.importer.ImportCSV(r.Context(), ingest.ImportRequest{
		Reader:         file,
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

	step := strings.TrimSpace(r.FormValue("step"))
	var (
		assetPath   string
		asOf        time.Time
		overridePct *int
	)
	switch step {
	case "1":
		assetPath = "demo/snapshot_1.csv"
		asOf = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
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
	case "2":
		assetPath = "demo/snapshot_2.csv"
		asOf = time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
	default:
		s.renderImportOutcome(w, r, sess, http.StatusBadRequest, importResultView{
			Kind:    "error",
			Message: "Некорректный шаг демо (ожидается шаг 1 или шаг 2).",
		})
		return
	}

	raw, err := webassets.FS.ReadFile(assetPath)
	if err != nil {
		s.logger.Error("read embedded demo fixture failed", "step", step, "err", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	s.demoSeedMu.Lock()
	defer s.demoSeedMu.Unlock()

	var (
		hint          string
		controlPctPtr *int
	)
	if step == "1" {
		desiredPct := s.activeControlPercent(r.Context())
		if overridePct != nil {
			desiredPct = *overridePct
		}
		controlPctPtr = &desiredPct

		var existingRuns int
		if qErr := s.db.QueryRowContext(r.Context(), `SELECT COUNT(1) FROM score_runs`).Scan(&existingRuns); qErr != nil {
			s.logger.Error("check existing demo runs failed", "err", qErr)
			http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			return
		}
		if existingRuns > 0 {
			if rErr := s.resetDemoTablesWithControlTx(r.Context(), &desiredPct); rErr != nil {
				s.logger.Error("reset demo before step 1 reload failed", "err", rErr)
				http.Error(w, "Internal Server Error", http.StatusInternalServerError)
				return
			}
			if s.pendingStore != nil {
				s.pendingStore.Clear()
			}
		} else {
			if sErr := storage.SetControlPercent(r.Context(), s.db, desiredPct); sErr != nil {
				s.logger.Error("save demo control_percent failed", "err", sErr)
				http.Error(w, "Internal Server Error", http.StatusInternalServerError)
				return
			}
		}

		if desiredPct == 0 {
			hint = "Шаг 1 выполнен (режим: все в работу). Откройте Очередь, обработайте клиентов (отметьте «Связались» или «Пропустить»), затем вернитесь сюда и загрузите Демо-снимок 2."
		} else {
			hint = "Шаг 1 выполнен. Откройте Очередь, обработайте клиентов из рабочей группы (отметьте «Связались» или «Пропустить»), затем вернитесь сюда и загрузите Демо-снимок 2."
		}
	} else {
		if s.activeControlPercent(r.Context()) == 0 {
			hint = "Шаг 2 выполнен. Откройте Отчёт, чтобы посмотреть показатели продлений и удержания."
		} else {
			hint = "Шаг 2 выполнен. Откройте Отчёт, чтобы сравнить долю продлений в рабочей и контрольной группах."
		}
	}

	res, err := s.importer.ImportCSV(r.Context(), ingest.ImportRequest{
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
	s.handleImportResult(w, r, sess, domain.RunSourceDemo, res, err, hint)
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

	s.demoSeedMu.Lock()
	defer s.demoSeedMu.Unlock()

	desiredPct := s.activeControlPercent(r.Context())
	if overridePct != nil {
		desiredPct = *overridePct
	}

	if err := s.resetDemoTablesWithControlTx(r.Context(), &desiredPct); err != nil {
		s.logger.Error("demo reset delete failed", "err", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	// Clear pending import snapshots across all active sessions.
	s.pendingStore.Clear()

	resetMsg := "Демо-данные очищены. Нажмите «1. Загрузить демо-снимок 1 (День 1)», чтобы начать сценарий заново."
	if s.cfg.DemoAutoSeed {
		if err := s.importDemoSnapshot1(r.Context(), sess.ID, &desiredPct); err != nil {
			s.logger.Error("demo reset auto-reseed failed", "err", err)
			http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			return
		}
		resetMsg = "Демо-данные сброшены к Дню 1 (снимок 1 автоматически восстановлен)."
	}

	s.logger.Info("demo database reset completed")

	if isHTMX(r) {
		s.renderImportOutcome(w, r, sess, http.StatusOK, importResultView{
			Kind:    "info",
			Message: resetMsg,
		})
		return
	}
	http.Redirect(w, r, "/import?reset=1", http.StatusSeeOther)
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
			s.renderImportOutcome(w, r, sess, http.StatusUnprocessableEntity, importResultView{
				Kind:    "validation_error",
				Errors:  valErr.Errors,
				Message: msg,
			})
			return
		}
		if errors.Is(err, ingest.ErrOutOfOrderSnapshot) {
			s.logger.Warn("snapshot import rejected: out-of-order as_of", "source", source)
			s.renderImportOutcome(w, r, sess, http.StatusConflict, importResultView{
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
		pct := math.Round(res.MissingRatio * 1000) / 10
		s.renderImportOutcome(w, r, sess, http.StatusConflict, importResultView{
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
	s.renderImportOutcome(w, r, sess, http.StatusOK, completedImportView(res, nextStepHint, s.activeControlPercent(r.Context()) == 0))
}

func completedImportView(res ingest.ImportResult, hint string, noControlMode bool) importResultView {
	return importResultView{
		Kind:            "completed",
		RunID:           res.RunID,
		AsOf:            res.AsOf,
		AccountsTotal:   res.AccountsTotal,
		ScoredCount:     res.ScoredCount,
		NoScoreCount:    res.NoScoreCount,
		RenewedEvents:   res.RenewedEvents,
		ChurnedEvents:   res.ChurnedEvents,
		AssignedWork:    res.AssignedWork,
		AssignedControl: res.AssignedControl,
		AssignedVIP:     res.AssignedVIP,
		NoControlMode:   noControlMode && res.AssignedControl == 0,
		NextStepHint:    hint,
	}
}

func (s *Server) renderImportOutcome(w http.ResponseWriter, r *http.Request, sess Session, status int, resView importResultView) {
	runs, err := s.loadRecentRuns(r.Context(), recentRunsLimit)
	if err != nil {
		s.logger.Error("load recent runs after import failed", "err", err)
	}

	demoStage, demoActions := s.loadDemoProgress(r.Context())
	activePct := s.activeControlPercent(r.Context())
	hasActive := s.hasActiveAssignments(r.Context())
	selectedMode := queueModeFromControlPercent(activePct)
	if !s.cfg.DemoMode && !hasActive && (r.Form != nil || r.MultipartForm != nil) {
		if rawMode := strings.TrimSpace(r.FormValue("queue_mode")); rawMode != "" {
			if parsedPct, ok := s.parseQueueMode(rawMode); ok {
				selectedMode = queueModeFromControlPercent(parsedPct)
			}
		}
	}
	data := importPageData{
		basePageData:          s.baseData(sess, "Импорт", "import"),
		ImportResult:          resView,
		Runs:                  runs,
		OOB:                   isHTMX(r),
		DemoStage:             demoStage,
		DemoActionsCount:      demoActions,
		ActiveControlPercent:  activePct,
		DefaultControlPercent: s.defaultControlPercent(),
		SelectedQueueMode:     selectedMode,
		HasActiveAssignments:  hasActive,
	}

	if isHTMX(r) {
		s.renderBlock(w, status, "import.html", "import_htmx", data)
		return
	}
	s.renderPage(w, status, "import.html", data)
}

func (s *Server) loadRecentRuns(ctx context.Context, limit int) ([]scoreRunRow, error) {
	if s.db == nil {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, `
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

func (s *Server) loadDemoProgress(ctx context.Context) (stage int, actions int) {
	if s.db == nil || !s.cfg.DemoMode {
		return 0, 0
	}
	var completed int
	var latestAsOf string
	err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(1), COALESCE(MAX(as_of), '')
		FROM score_runs
		WHERE status = 'completed'
	`).Scan(&completed, &latestAsOf)
	if err != nil || completed == 0 {
		return 0, 0
	}
	stage = 1
	if latestAsOf >= "2026-12-08T00:00:00Z" || completed >= 2 {
		stage = 2
	}
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM action_logs`).Scan(&actions)
	return stage, actions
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
