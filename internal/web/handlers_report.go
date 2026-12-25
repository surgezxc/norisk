package web

import (
	"net/http"
	"strconv"
	"strings"

	"norisk/internal/report"
)

type reportPageData struct {
	basePageData
	WindowDays       int
	MinLossRub       int64
	NoControlMode    bool
	Report           report.Report
	HasResolvedDelta bool
	DeltaResolvedPP  float64
	HasAssignedDelta bool
	DeltaAssignedPP  float64
}

func (s *Server) handleReportGet(w http.ResponseWriter, r *http.Request) {
	sess, _ := SessionFromContext(r.Context())
	q := r.URL.Query()

	rawWindow := strings.TrimSpace(q.Get("window"))
	if rawWindow == "" {
		// Soft fallback for callers passing ?days=30|60|90.
		rawWindow = strings.TrimSpace(q.Get("days"))
	}
	windowDays := report.DefaultWindowDays
	if parsed, err := strconv.Atoi(rawWindow); err == nil && (parsed == 30 || parsed == 60 || parsed == 90) {
		windowDays = parsed
	}

	minLossRub := parseMinLossRub(q.Get("min_loss"), s.cfg.MinLossRub)

	db, release, err := s.requestDB(r.Context(), sess)
	if err != nil {
		s.handleSandboxAcquireError(w, r, sess, err, "acquire db for report failed")
		return
	}
	defer release()

	activeControlPercent := s.activeControlPercentDB(r.Context(), db)
	reportSvc := s.reportForDB(db)

	rep, err := reportSvc.BuildReport(r.Context(), report.Filter{
		WindowDays:    windowDays,
		MinLossMinor:  minLossRub * 100,
		NoControlMode: activeControlPercent == 0,
	})
	if err != nil {
		s.logger.Error("build report failed", "window_days", windowDays, "err", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	noControlMode := activeControlPercent == 0 && rep.Control.AssignedTotal == 0
	if activeControlPercent == 0 && rep.Control.AssignedTotal > 0 {
		rep, err = reportSvc.BuildReport(r.Context(), report.Filter{
			WindowDays:    windowDays,
			MinLossMinor:  minLossRub * 100,
			NoControlMode: false,
		})
		if err != nil {
			s.logger.Error("rebuild report with control failed", "window_days", windowDays, "err", err)
			http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			return
		}
	}

	isReportHTMX := isHTMX(r) && strings.TrimSpace(r.Header.Get("HX-Target")) == "report-body"
	base := s.baseData(sess, "Отчёт", "report")
	if !isReportHTMX {
		base = s.baseDataWithSidebarDB(r.Context(), db, sess, "Отчёт", "report")
	}

	data := reportPageData{
		basePageData:  base,
		WindowDays:    rep.WindowDays,
		MinLossRub:    minLossRub,
		NoControlMode: noControlMode,
		Report:        rep,
	}

	if !noControlMode && rep.Work.CustomersResolved > 0 && rep.Control.CustomersResolved > 0 {
		data.HasResolvedDelta = true
		data.DeltaResolvedPP = (rep.Work.RenewedOfResolvedRate - rep.Control.RenewedOfResolvedRate) * 100.0
	}
	if !noControlMode && rep.Work.AssignedTotal > 0 && rep.Control.AssignedTotal > 0 {
		data.HasAssignedDelta = true
		data.DeltaAssignedPP = (rep.Work.RenewedOfAssignedRate - rep.Control.RenewedOfAssignedRate) * 100.0
	}

	if isReportHTMX {
		s.renderBlock(w, http.StatusOK, "report.html", "report_body", data)
		return
	}
	if !isHTMX(r) {
		s.recordProductEvent(r, "report_view")
	}
	s.renderPage(w, http.StatusOK, "report.html", data)
}
