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
	noControlMode := s.cfg.ControlPercent == 0

	rep, err := s.reportSvc.BuildReport(r.Context(), report.Filter{
		WindowDays:    windowDays,
		MinLossMinor:  minLossRub * 100,
		NoControlMode: noControlMode,
	})
	if err != nil {
		s.logger.Error("build report failed", "window_days", windowDays, "err", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	data := reportPageData{
		basePageData: s.baseData(sess, "Отчёт", "report"),
		WindowDays:   rep.WindowDays,
		MinLossRub:   minLossRub,
		Report:       rep,
	}

	if !noControlMode && rep.Work.CustomersResolved > 0 && rep.Control.CustomersResolved > 0 {
		data.HasResolvedDelta = true
		data.DeltaResolvedPP = (rep.Work.RenewedOfResolvedRate - rep.Control.RenewedOfResolvedRate) * 100.0
	}
	if !noControlMode && rep.Work.AssignedTotal > 0 && rep.Control.AssignedTotal > 0 {
		data.HasAssignedDelta = true
		data.DeltaAssignedPP = (rep.Work.RenewedOfAssignedRate - rep.Control.RenewedOfAssignedRate) * 100.0
	}

	if isHTMX(r) && strings.TrimSpace(r.Header.Get("HX-Target")) == "report-body" {
		s.renderBlock(w, http.StatusOK, "report.html", "report_body", data)
		return
	}
	s.renderPage(w, http.StatusOK, "report.html", data)
}
