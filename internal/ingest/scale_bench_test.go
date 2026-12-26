package ingest_test

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"norisk/internal/cohort"
	"norisk/internal/domain"
	"norisk/internal/ingest"
	"norisk/internal/report"
	"norisk/internal/storage"
)

const (
	scaleAccounts = 10_000
	scaleServices = 15_000
)

func buildSynthetic10kSnapshots(asOf1, asOf2 time.Time) (snap1CSV []byte, snap2CSV []byte) {
	var b1, b2 bytes.Buffer
	// Preallocate roughly ~1.8 MB per CSV.
	b1.Grow(2 * 1024 * 1024)
	b2.Grow(2 * 1024 * 1024)

	header := "account_id,service_id,price,payment_term,status,created_at,expires_at,auto_prolong,balance,display_name,email,plan_name\n"
	b1.WriteString(header)
	b2.WriteString(header)

	createdOld := asOf1.AddDate(-1, -2, 0).Format("2006-01-02")
	createdNew := asOf1.AddDate(0, -1, 0).Format("2006-01-02")

	expSoon := asOf1.AddDate(0, 0, 2).Format("2006-01-02")
	expMid := asOf1.AddDate(0, 0, 14).Format("2006-01-02")
	expFar := asOf1.AddDate(0, 2, 0).Format("2006-01-02")
	expRenewed := asOf2.AddDate(0, 1, 5).Format("2006-01-02")

	svcSeq := 0
	for accIdx := 1; accIdx <= scaleAccounts; accIdx++ {
		accID := fmt.Sprintf("acc_%05d", accIdx)
		displayName := fmt.Sprintf("Synth Client %05d", accIdx)
		email := fmt.Sprintf("c%05d@synth.invalid", accIdx)

		svcCount := 1
		if accIdx <= scaleServices-scaleAccounts {
			svcCount = 2
		}

		// Profile mix across 10k synthetic accounts:
		// ~35% high-risk, ~60% low-risk, ~5% cancelled (no_score).
		isHighRisk := accIdx%20 < 7
		isCancelledOnly := accIdx%20 == 19

		balance := "2500.00"
		if isHighRisk {
			balance = "-350.00"
		}

		for s := 0; s < svcCount; s++ {
			svcSeq++
			svcID := fmt.Sprintf("srv_%05d", svcSeq)

			price := "990.00"
			if accIdx%10 == 0 {
				price = "15000.00"
			} else if accIdx%3 == 0 {
				price = "2400.00"
			}

			term := "month"
			if svcSeq%7 == 0 {
				term = "quarter"
			}

			status1 := "active"
			exp1 := expFar
			auto1 := "true"
			created1 := createdOld
			if isCancelledOnly {
				status1 = "cancelled"
				exp1 = expMid
				auto1 = "false"
			} else if isHighRisk {
				if accIdx%4 == 0 {
					status1 = "suspended"
				}
				exp1 = expSoon
				auto1 = "false"
				created1 = createdNew
			}

			plan := "VPS-Synth"
			writeRow := func(buf *bytes.Buffer, st, exp, ap string) {
				buf.WriteString(accID)
				buf.WriteByte(',')
				buf.WriteString(svcID)
				buf.WriteByte(',')
				buf.WriteString(price)
				buf.WriteByte(',')
				buf.WriteString(term)
				buf.WriteByte(',')
				buf.WriteString(st)
				buf.WriteByte(',')
				buf.WriteString(created1)
				buf.WriteByte(',')
				buf.WriteString(exp)
				buf.WriteByte(',')
				buf.WriteString(ap)
				buf.WriteByte(',')
				buf.WriteString(balance)
				buf.WriteByte(',')
				buf.WriteString(displayName)
				buf.WriteByte(',')
				buf.WriteString(email)
				buf.WriteByte(',')
				buf.WriteString(plan)
				buf.WriteByte('\n')
			}

			writeRow(&b1, status1, exp1, auto1)

			// Snapshot 2 transitions (keeps missing active ratio well below 20% guardrail):
			// - ~20% of high-risk services renew (expires_at shifts forward, status=active)
			// - ~5% of high-risk services churn (omitted when account has 2 services, cancelled otherwise)
			if isHighRisk && s == 0 {
				switch accIdx % 20 {
				case 0, 1, 2, 3:
					writeRow(&b2, "active", expRenewed, "true")
				case 4:
					if svcCount == 1 {
						writeRow(&b2, "cancelled", exp1, "false")
					}
					// if svcCount == 2, omit srv_1 -> churned by disappearance while keeping 10k accounts
				default:
					writeRow(&b2, status1, exp1, auto1)
				}
			} else {
				writeRow(&b2, status1, exp1, auto1)
			}
		}
	}

	return b1.Bytes(), b2.Bytes()
}

func setupScale10kDB(tb testing.TB) (*sql.DB, []byte, []byte, time.Time, time.Time) {
	tb.Helper()
	ctx := context.Background()
	dbPath := filepath.Join(tb.TempDir(), "scale10k.db")
	db, err := storage.Open(ctx, dbPath)
	if err != nil {
		tb.Fatalf("open scale db: %v", err)
	}
	tb.Cleanup(func() { _ = db.Close() })

	asOf1 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	asOf2 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	snap1, snap2 := buildSynthetic10kSnapshots(asOf1, asOf2)
	return db, snap1, snap2, asOf1, asOf2
}

func seedScaleOperatorActions(tb testing.TB, db *sql.DB, cohortSvc *cohort.Service, limit int) int {
	tb.Helper()
	ctx := context.Background()
	qRes, err := cohortSvc.ListQueue(ctx, cohort.QueueFilter{
		Tab:      cohort.TabWork,
		Page:     1,
		PageSize: limit,
	})
	if err != nil {
		tb.Fatalf("list work queue for seeding actions: %v", err)
	}
	tags := []string{
		domain.ReasonTagPrice,
		domain.ReasonTagPaymentFailed,
		domain.ReasonTagWillRenew,
		domain.ReasonTagAccountingDelay,
	}
	logged := 0
	for i, item := range qRes.Items {
		status := domain.ActionStatusContacted
		if i%5 == 0 {
			status = domain.ActionStatusSkipped
		}
		_, err := cohortSvc.RecordAction(ctx, cohort.ActionRequest{
			AccountID:  item.AccountID,
			OperatorID: "op_scale",
			Status:     status,
			Note:       "scale test action " + strconv.Itoa(i),
			ReasonTag:  tags[i%len(tags)],
		})
		if err != nil {
			tb.Fatalf("record scale action for account %d: %v", item.AccountID, err)
		}
		logged++
	}
	return logged
}

func explainQueryPlan(t *testing.T, db *sql.DB, name, query string, args ...any) []string {
	t.Helper()
	rows, err := db.Query("EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN (%s): %v", name, err)
	}
	defer rows.Close()

	var details []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatalf("scan query plan (%s): %v", name, err)
		}
		details = append(details, fmt.Sprintf("[id=%d parent=%d] %s", id, parent, detail))
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows err (%s): %v", name, err)
	}
	t.Logf("EXPLAIN QUERY PLAN %s:\n  %s", name, strings.Join(details, "\n  "))
	return details
}

func TestScale10kQueryPlans(t *testing.T) {
	ctx := context.Background()
	db, snap1, snap2, asOf1, asOf2 := setupScale10kDB(t)

	imp := ingest.NewImporter(db, ingest.Options{
		ControlPercent: 30,
		MinLossMinor:   0,
		VIPLossMinor:   1_000_000,
		WindowDays:     30,
		Currency:       domain.DefaultCurrency,
	}, nil)
	defer imp.Close()

	start1 := time.Now()
	res1, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader:    bytes.NewReader(snap1),
		Source:    domain.RunSourceCSV,
		AsOf:      asOf1,
		PriceUnit: domain.PriceUnitRub,
	})
	dur1 := time.Since(start1)
	if err != nil {
		t.Fatalf("import snapshot 1 failed: %v", err)
	}
	if res1.AccountsTotal != scaleAccounts {
		t.Fatalf("snapshot 1 AccountsTotal = %d, want %d", res1.AccountsTotal, scaleAccounts)
	}

	cohortSvc := cohort.NewService(db)
	actionsLogged := seedScaleOperatorActions(t, db, cohortSvc, 200)

	start2 := time.Now()
	res2, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader:    bytes.NewReader(snap2),
		Source:    domain.RunSourceCSV,
		AsOf:      asOf2,
		PriceUnit: domain.PriceUnitRub,
	})
	dur2 := time.Since(start2)
	if err != nil {
		t.Fatalf("import snapshot 2 failed: %v", err)
	}
	if res2.RenewedEvents == 0 || res2.ChurnedEvents == 0 {
		t.Fatalf("expected non-zero diff events in snapshot 2, got renewed=%d churned=%d", res2.RenewedEvents, res2.ChurnedEvents)
	}

	// Update SQLite planner statistics after 10k/15k population so EXPLAIN QUERY PLAN reflects realistic production plans.
	if _, err := db.ExecContext(ctx, `ANALYZE`); err != nil {
		t.Fatalf("ANALYZE failed: %v", err)
	}

	startQueue := time.Now()
	qRes, err := cohortSvc.ListQueue(ctx, cohort.QueueFilter{
		Tab:      cohort.TabWork,
		Page:     1,
		PageSize: cohort.DefaultPageSize,
	})
	durQueue := time.Since(startQueue)
	if err != nil {
		t.Fatalf("ListQueue failed: %v", err)
	}
	if qRes.TotalCount == 0 || len(qRes.Items) == 0 {
		t.Fatalf("expected non-empty work queue, got total=%d items=%d", qRes.TotalCount, len(qRes.Items))
	}

	startSidebar := time.Now()
	sidebar, err := cohortSvc.LoadSidebarSummary(ctx, 0)
	durSidebar := time.Since(startSidebar)
	if err != nil {
		t.Fatalf("LoadSidebarSummary failed: %v", err)
	}
	if !sidebar.HasRuns || sidebar.AccountsTotal != res2.AccountsTotal {
		t.Fatalf("unexpected sidebar summary: %+v (want AccountsTotal=%d)", sidebar, res2.AccountsTotal)
	}

	reportSvc := report.NewService(db)
	startReport := time.Now()
	rep, err := reportSvc.BuildReport(ctx, report.Filter{WindowDays: 30})
	durReport := time.Since(startReport)
	if err != nil {
		t.Fatalf("BuildReport failed: %v", err)
	}
	if !rep.HasData || !rep.HasOutcomes {
		t.Fatalf("expected report data and outcomes: %+v", rep)
	}

	t.Logf("10k/15k timings: import_s1=%s (accounts=%d, scored=%d, no_score=%d, work=%d, vip=%d, ctrl=%d), actions_logged=%d, import_s2=%s (renewed=%d, churned=%d), list_queue=%s (work_total=%d), sidebar=%s, build_report=%s (work_resolved=%d, ctrl_resolved=%d)",
		dur1.Round(time.Millisecond), res1.AccountsTotal, res1.ScoredCount, res1.NoScoreCount, res1.AssignedWork, res1.AssignedVIP, res1.AssignedControl,
		actionsLogged,
		dur2.Round(time.Millisecond), res2.RenewedEvents, res2.ChurnedEvents,
		durQueue.Round(time.Millisecond), qRes.TotalCount,
		durSidebar.Round(time.Millisecond),
		durReport.Round(time.Millisecond), rep.Work.CustomersResolved, rep.Control.CustomersResolved,
	)

	startStr := domain.FormatUTC(asOf2.Add(-30 * 24 * time.Hour))
	latestStr := domain.FormatUTC(asOf2)

	queueWorkSQL, queueWorkArgs := cohort.BuildAssignedQueueQuery(
		cohort.TabWork, 0, cohort.StatusFilterAll, "", cohort.SignalAll, "", cohort.SortLossDesc, 1, cohort.DefaultPageSize,
	)
	queueWorkPlanSQL, queueWorkPlanArgs := cohort.BuildAssignedQueueQueryWithPlan(
		cohort.TabWork, 0, cohort.StatusFilterAll, "", cohort.SignalAll, "", "VPS-Synth", cohort.SortLossDesc, 1, cohort.DefaultPageSize,
	)
	sidebarSQL, sidebarArgs := cohort.BuildSidebarSummaryQuery(0)
	reportAsgnSQL, reportAsgnArgs := report.BuildWorkAssignmentsQuery(0, startStr, latestStr)
	reportEventsSQL, reportEventsArgs := report.BuildServiceEventsQuery(0, startStr, latestStr)
	reportActionLogsSQL, reportActionLogsArgs := report.BuildActionLogsQuery(0, startStr, latestStr)
	reportPortfolioSQL := report.BuildPortfolioRiskQuery()

	plans := []struct {
		name  string
		query string
		args  []any
	}{
		{
			name:  "queue_work_page",
			query: queueWorkSQL,
			args:  queueWorkArgs,
		},
		{
			name:  "queue_work_page_with_plan",
			query: queueWorkPlanSQL,
			args:  queueWorkPlanArgs,
		},
		{
			name:  "sidebar_summary",
			query: sidebarSQL,
			args:  sidebarArgs,
		},
		{
			name:  "report_work_assignments",
			query: reportAsgnSQL,
			args:  reportAsgnArgs,
		},
		{
			name:  "report_service_events",
			query: reportEventsSQL,
			args:  reportEventsArgs,
		},
		{
			name:  "report_action_logs",
			query: reportActionLogsSQL,
			args:  reportActionLogsArgs,
		},
		{
			name:  "report_portfolio_risk",
			query: reportPortfolioSQL,
			args:  nil,
		},
	}

	for _, tc := range plans {
		details := explainQueryPlan(t, db, tc.name, tc.query, tc.args...)
		for _, line := range details {
			if hasAnyScan(line, "service_events", "se") {
				t.Fatalf("%s triggered scan on service_events: %s", tc.name, line)
			}
			if hasUnindexedScan(line, "action_logs", "al") {
				t.Fatalf("%s triggered unindexed full table scan on action_logs: %s", tc.name, line)
			}
			if hasUnindexedScan(line, "work_assignments", "wa") {
				t.Fatalf("%s triggered unindexed full table scan on work_assignments: %s", tc.name, line)
			}
			if hasUnindexedScan(line, "services", "s") {
				t.Fatalf("%s triggered unindexed full table scan on services: %s", tc.name, line)
			}
		}
	}
}

func hasAnyScan(detail string, names ...string) bool {
	for _, name := range names {
		if strings.Contains(detail, "SCAN "+name+" ") || strings.HasSuffix(detail, "SCAN "+name) {
			return true
		}
	}
	return false
}

func hasUnindexedScan(detail string, names ...string) bool {
	if !hasAnyScan(detail, names...) {
		return false
	}
	return !strings.Contains(detail, "USING INDEX") && !strings.Contains(detail, "USING COVERING INDEX")
}

func BenchmarkScale10k(b *testing.B) {
	ctx := context.Background()
	asOf1 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	asOf2 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	snap1, snap2 := buildSynthetic10kSnapshots(asOf1, asOf2)

	b.Run("ImportSnapshot1_10k15k", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			b.StopTimer()
			dbPath := filepath.Join(b.TempDir(), "s1.db")
			db, err := storage.Open(ctx, dbPath)
			if err != nil {
				b.Fatalf("open db: %v", err)
			}
			imp := ingest.NewImporter(db, ingest.Options{
				ControlPercent: 30,
				MinLossMinor:   0,
				VIPLossMinor:   1_000_000,
				WindowDays:     30,
				Currency:       domain.DefaultCurrency,
			}, nil)
			b.StartTimer()
			res, err := imp.ImportCSV(ctx, ingest.ImportRequest{
				Reader:    bytes.NewReader(snap1),
				Source:    domain.RunSourceCSV,
				AsOf:      asOf1,
				PriceUnit: domain.PriceUnitRub,
			})
			b.StopTimer()
			imp.Close()
			_ = db.Close()
			if err != nil {
				b.Fatalf("ImportCSV s1: %v", err)
			}
			if res.AccountsTotal != scaleAccounts {
				b.Fatalf("AccountsTotal = %d, want %d", res.AccountsTotal, scaleAccounts)
			}
		}
	})

	b.Run("ImportSnapshot2_Diff_10k15k", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			b.StopTimer()
			dbPath := filepath.Join(b.TempDir(), "s2.db")
			db, err := storage.Open(ctx, dbPath)
			if err != nil {
				b.Fatalf("open db: %v", err)
			}
			imp := ingest.NewImporter(db, ingest.Options{
				ControlPercent: 30,
				MinLossMinor:   0,
				VIPLossMinor:   1_000_000,
				WindowDays:     30,
				Currency:       domain.DefaultCurrency,
			}, nil)
			if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
				Reader:    bytes.NewReader(snap1),
				Source:    domain.RunSourceCSV,
				AsOf:      asOf1,
				PriceUnit: domain.PriceUnitRub,
			}); err != nil {
				imp.Close()
				_ = db.Close()
				b.Fatalf("seed s1: %v", err)
			}
			b.StartTimer()
			res2, err := imp.ImportCSV(ctx, ingest.ImportRequest{
				Reader:    bytes.NewReader(snap2),
				Source:    domain.RunSourceCSV,
				AsOf:      asOf2,
				PriceUnit: domain.PriceUnitRub,
			})
			b.StopTimer()
			imp.Close()
			_ = db.Close()
			if err != nil {
				b.Fatalf("ImportCSV s2: %v", err)
			}
			if res2.RenewedEvents == 0 || res2.ChurnedEvents == 0 {
				b.Fatalf("unexpected diff events: %+v", res2)
			}
		}
	})

	// Preload a single 10k/15k DB for read/query benchmarks.
	db, _, _, _, _ := setupScale10kDB(b)
	imp := ingest.NewImporter(db, ingest.Options{
		ControlPercent: 30,
		MinLossMinor:   0,
		VIPLossMinor:   1_000_000,
		WindowDays:     30,
		Currency:       domain.DefaultCurrency,
	}, nil)
	defer imp.Close()

	if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader:    bytes.NewReader(snap1),
		Source:    domain.RunSourceCSV,
		AsOf:      asOf1,
		PriceUnit: domain.PriceUnitRub,
	}); err != nil {
		b.Fatalf("preload s1: %v", err)
	}
	cohortSvc := cohort.NewService(db)
	seedScaleOperatorActions(b, db, cohortSvc, 200)
	if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader:    bytes.NewReader(snap2),
		Source:    domain.RunSourceCSV,
		AsOf:      asOf2,
		PriceUnit: domain.PriceUnitRub,
	}); err != nil {
		b.Fatalf("preload s2: %v", err)
	}
	if _, err := db.ExecContext(ctx, `ANALYZE`); err != nil {
		b.Fatalf("ANALYZE: %v", err)
	}

	reportSvc := report.NewService(db)

	b.Run("ListQueue_Work", func(b *testing.B) {
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			res, err := cohortSvc.ListQueue(ctx, cohort.QueueFilter{
				Tab:      cohort.TabWork,
				Page:     1,
				PageSize: cohort.DefaultPageSize,
			})
			if err != nil {
				b.Fatalf("ListQueue: %v", err)
			}
			if len(res.Items) == 0 {
				b.Fatal("ListQueue returned 0 items")
			}
		}
	})

	b.Run("LoadSidebarSummary", func(b *testing.B) {
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			sum, err := cohortSvc.LoadSidebarSummary(ctx, 0)
			if err != nil {
				b.Fatalf("LoadSidebarSummary: %v", err)
			}
			if !sum.HasRuns {
				b.Fatal("LoadSidebarSummary HasRuns=false")
			}
		}
	})

	b.Run("BuildReport_30d", func(b *testing.B) {
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			rep, err := reportSvc.BuildReport(ctx, report.Filter{WindowDays: 30})
			if err != nil {
				b.Fatalf("BuildReport: %v", err)
			}
			if !rep.HasOutcomes {
				b.Fatal("BuildReport HasOutcomes=false")
			}
		}
	})
}
