package cohort_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"norisk/internal/cohort"
	"norisk/internal/domain"
	"norisk/internal/ingest"
	"norisk/internal/report"
	"norisk/internal/storage"
)

func fixturePath(name string) string {
	return filepath.Join("..", "..", "docs", "fixtures", name)
}

func openTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := storage.OpenInMemory(context.Background())
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func lookupAccountID(t *testing.T, db *sql.DB, extID string) int64 {
	t.Helper()
	var id int64
	if err := db.QueryRow(`SELECT id FROM accounts WHERE external_id = ?`, extID).Scan(&id); err != nil {
		t.Fatalf("lookup %s: %v", extID, err)
	}
	return id
}

func TestQueue_Sorting_Filtering_NextAccount_AndCustomerDetail(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	imp := ingest.NewImporter(db, ingest.Options{ControlPercent: 30, WindowDays: 30}, nil)
	t.Cleanup(imp.Close)
	svc := cohort.NewService(db)

	f, err := os.Open(fixturePath("snapshot_1.csv"))
	if err != nil {
		t.Fatalf("open snapshot_1: %v", err)
	}
	defer f.Close()
	if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader: f,
		AsOf:   time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("import snapshot_1: %v", err)
	}

	// Work tab: acc_101 (loss 375000) then acc_105 (loss 338000).
	qWork, err := svc.ListQueue(ctx, cohort.QueueFilter{Tab: cohort.TabWork})
	if err != nil {
		t.Fatalf("ListQueue work: %v", err)
	}
	if qWork.TabCounts.Work != 2 || qWork.TabCounts.Control != 1 || qWork.TabCounts.NoScore != 1 {
		t.Fatalf("unexpected tab counts: %+v", qWork.TabCounts)
	}
	if len(qWork.Items) != 2 || qWork.Items[0].ExternalID != "acc_101" || qWork.Items[1].ExternalID != "acc_105" {
		t.Fatalf("unexpected work ordering: %+v", qWork.Items)
	}

	// Filter min_loss = 350000: only acc_101 in work, 0 in control.
	qFiltered, err := svc.ListQueue(ctx, cohort.QueueFilter{Tab: cohort.TabWork, MinLossMinor: 350_000})
	if err != nil {
		t.Fatalf("ListQueue filtered: %v", err)
	}
	if len(qFiltered.Items) != 1 || qFiltered.Items[0].ExternalID != "acc_101" || qFiltered.TabCounts.Control != 0 {
		t.Fatalf("unexpected min_loss filtered result: items=%+v counts=%+v", qFiltered.Items, qFiltered.TabCounts)
	}

	// Control tab: acc_102.
	qCtrl, err := svc.ListQueue(ctx, cohort.QueueFilter{Tab: cohort.TabControl})
	if err != nil {
		t.Fatalf("ListQueue control: %v", err)
	}
	if len(qCtrl.Items) != 1 || qCtrl.Items[0].ExternalID != "acc_102" {
		t.Fatalf("unexpected control items: %+v", qCtrl.Items)
	}

	// NoScore tab: acc_104.
	qNoScore, err := svc.ListQueue(ctx, cohort.QueueFilter{Tab: cohort.TabNoScore})
	if err != nil {
		t.Fatalf("ListQueue no_score: %v", err)
	}
	if len(qNoScore.Items) != 1 || qNoScore.Items[0].ExternalID != "acc_104" {
		t.Fatalf("unexpected no_score items: %+v", qNoScore.Items)
	}

	// Customer detail for work account acc_101: has draft, top factors, CanAct=true, NextAccountID=acc_105.
	acc101ID := lookupAccountID(t, db, "acc_101")
	acc102ID := lookupAccountID(t, db, "acc_102")
	acc105ID := lookupAccountID(t, db, "acc_105")

	d101, err := svc.GetCustomerDetail(ctx, acc101ID, 0)
	if err != nil {
		t.Fatalf("GetCustomerDetail acc_101: %v", err)
	}
	if !d101.CanAct || d101.DraftText == "" || len(d101.TopFactors) == 0 {
		t.Fatalf("expected actionable detail with draft and top factors for acc_101: %+v", d101)
	}
	if d101.NextAccountID == nil || *d101.NextAccountID != acc105ID {
		t.Fatalf("expected NextAccountID=%d (acc_105), got %v", acc105ID, d101.NextAccountID)
	}

	// With min_loss=350000, acc_105 (338000) is filtered out => NextAccountID == nil.
	d101HighMin, err := svc.GetCustomerDetail(ctx, acc101ID, 350_000)
	if err != nil {
		t.Fatalf("GetCustomerDetail high min_loss: %v", err)
	}
	if d101HighMin.NextAccountID != nil {
		t.Fatalf("expected nil NextAccountID when no other account meets min_loss, got %d", *d101HighMin.NextAccountID)
	}

	// Customer detail for control account acc_102: CanAct=false and no draft.
	d102, err := svc.GetCustomerDetail(ctx, acc102ID, 0)
	if err != nil {
		t.Fatalf("GetCustomerDetail acc_102: %v", err)
	}
	if d102.CanAct || d102.DraftText != "" {
		t.Fatalf("control customer must be read-only without draft: CanAct=%v draft=%q", d102.CanAct, d102.DraftText)
	}
}

func TestRecordAction_ForbiddenForControlAndUnassigned(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	imp := ingest.NewImporter(db, ingest.Options{ControlPercent: 30, WindowDays: 30}, nil)
	t.Cleanup(imp.Close)
	svc := cohort.NewService(db)

	f, err := os.Open(fixturePath("snapshot_1.csv"))
	if err != nil {
		t.Fatalf("open snapshot_1: %v", err)
	}
	defer f.Close()
	if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader: f,
		AsOf:   time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("import snapshot_1: %v", err)
	}

	// Control account (acc_102) must return ErrControlCohortForbidden and write 0 rows to action_logs.
	acc102ID := lookupAccountID(t, db, "acc_102")
	if _, err := svc.RecordAction(ctx, cohort.ActionRequest{
		AccountID:  acc102ID,
		OperatorID: "Оператор",
		Status:     domain.ActionStatusContacted,
		Note:       "Не должно записаться",
	}); !errors.Is(err, cohort.ErrControlCohortForbidden) {
		t.Fatalf("expected ErrControlCohortForbidden, got %v", err)
	}

	// Unassigned low-risk account (acc_103) must return ErrNoActiveAssignment.
	acc103ID := lookupAccountID(t, db, "acc_103")
	if _, err := svc.RecordAction(ctx, cohort.ActionRequest{
		AccountID:  acc103ID,
		OperatorID: "Оператор",
		Status:     domain.ActionStatusContacted,
	}); !errors.Is(err, cohort.ErrNoActiveAssignment) {
		t.Fatalf("expected ErrNoActiveAssignment, got %v", err)
	}

	var logCnt int
	if err := db.QueryRow(`SELECT COUNT(1) FROM action_logs`).Scan(&logCnt); err != nil {
		t.Fatalf("count action_logs: %v", err)
	}
	if logCnt != 0 {
		t.Fatalf("expected 0 action_logs after rejected actions, got %d", logCnt)
	}
}

func TestEraseAccount_152FZ_ErasesPIIAndPreservesReportAggregates(t *testing.T) {
	// Source: docs/schema.sql, docs/routes-and-ui.md (/erase), docs/test-plan.md.
	ctx := context.Background()
	db := openTestDB(t)
	imp := ingest.NewImporter(db, ingest.Options{ControlPercent: 30, WindowDays: 30}, nil)
	t.Cleanup(imp.Close)
	cohortSvc := cohort.NewService(db)
	reportSvc := report.NewService(db)

	f1, err := os.Open(fixturePath("snapshot_1.csv"))
	if err != nil {
		t.Fatalf("open snapshot_1: %v", err)
	}
	defer f1.Close()
	if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader: f1,
		AsOf:   time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("import snapshot_1: %v", err)
	}

	acc101ID := lookupAccountID(t, db, "acc_101")
	if _, err := cohortSvc.RecordAction(ctx, cohort.ActionRequest{
		AccountID:  acc101ID,
		OperatorID: "Оператор",
		Status:     domain.ActionStatusContacted,
		Note:       "Личный телефон +7-999-000-00-00",
	}); err != nil {
		t.Fatalf("record action: %v", err)
	}

	f2, err := os.Open(fixturePath("snapshot_2.csv"))
	if err != nil {
		t.Fatalf("open snapshot_2: %v", err)
	}
	defer f2.Close()
	if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader: f2,
		AsOf:   time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("import snapshot_2: %v", err)
	}

	beforeRep, err := reportSvc.BuildReport(ctx, report.Filter{WindowDays: 30})
	if err != nil {
		t.Fatalf("report before erase: %v", err)
	}

	// Erase acc_101 per 152-FZ.
	if err := cohortSvc.EraseAccount(ctx, acc101ID); err != nil {
		t.Fatalf("EraseAccount: %v", err)
	}

	// 1. Verify all PII columns are wiped in DB.
	var (
		extID       string
		displayName sql.NullString
		email       sql.NullString
		erasedAt    sql.NullString
	)
	if err := db.QueryRow(`
		SELECT external_id, display_name, email, erased_at FROM accounts WHERE id = ?
	`, acc101ID).Scan(&extID, &displayName, &email, &erasedAt); err != nil {
		t.Fatalf("query erased account: %v", err)
	}
	if !strings.HasPrefix(extID, "erased:") || len(extID) != len("erased:")+32 {
		t.Fatalf("expected external_id='erased:<32hex>', got %q", extID)
	}
	if displayName.Valid || email.Valid {
		t.Fatalf("expected NULL display_name and email, got (%+v, %+v)", displayName, email)
	}
	if !erasedAt.Valid {
		t.Fatalf("expected erased_at to be set")
	}

	var nonNullNotes, activeAsgns int
	if err := db.QueryRow(`SELECT COUNT(1) FROM action_logs WHERE account_id = ? AND note IS NOT NULL`, acc101ID).Scan(&nonNullNotes); err != nil {
		t.Fatalf("count non-null notes: %v", err)
	}
	if err := db.QueryRow(`SELECT COUNT(1) FROM work_assignments WHERE account_id = ? AND is_active = 1`, acc101ID).Scan(&activeAsgns); err != nil {
		t.Fatalf("count active assignments: %v", err)
	}
	if nonNullNotes != 0 || activeAsgns != 0 {
		t.Fatalf("expected 0 non-null notes and 0 active assignments after erase, got (%d, %d)", nonNullNotes, activeAsgns)
	}

	// 2. Verify erased account disappears from queue and customer detail returns ErrAccountNotFound.
	q, err := cohortSvc.ListQueue(ctx, cohort.QueueFilter{Tab: cohort.TabWork})
	if err != nil {
		t.Fatalf("ListQueue after erase: %v", err)
	}
	for _, it := range q.Items {
		if it.AccountID == acc101ID {
			t.Fatalf("erased account still present in queue")
		}
	}
	if _, err := cohortSvc.GetCustomerDetail(ctx, acc101ID, 0); !errors.Is(err, cohort.ErrAccountNotFound) {
		t.Fatalf("expected ErrAccountNotFound for erased account, got %v", err)
	}

	// 3. Verify anonymized A/B report aggregates are completely preserved!
	afterRep, err := reportSvc.BuildReport(ctx, report.Filter{WindowDays: 30})
	if err != nil {
		t.Fatalf("report after erase: %v", err)
	}
	if afterRep.Work != beforeRep.Work || afterRep.Control != beforeRep.Control || afterRep.WorkBreakdown != beforeRep.WorkBreakdown {
		t.Fatalf("report aggregates changed after 152-FZ erase!\nbefore: %+v\nafter:  %+v", beforeRep, afterRep)
	}
}

func TestQueue_NoDuplicateBetweenWorkAndNoScore(t *testing.T) {
	// Source: code review Minor #7 — an account with an active work assignment whose services
	// later become cancelled/deleted (score_status='no_score') must NOT appear in both work and no_score tabs.
	ctx := context.Background()
	db := openTestDB(t)
	imp := ingest.NewImporter(db, ingest.Options{ControlPercent: 0, WindowDays: 30}, nil)
	t.Cleanup(imp.Close)
	svc := cohort.NewService(db)

	snap1 := strings.Join([]string{
		"account_id,service_id,balance,price,status,created_at,expires_at,auto_prolong",
		"acc_gone,srv_gone,0,5000,active,2026-11-10,2026-12-03,0",
	}, "\n")
	if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader: strings.NewReader(snap1),
		AsOf:   time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("import snap1: %v", err)
	}

	snap2 := strings.Join([]string{
		"account_id,service_id,balance,price,status,created_at,expires_at,auto_prolong",
		"acc_gone,srv_gone,0,5000,cancelled,2026-11-10,2026-12-03,0",
	}, "\n")
	if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader: strings.NewReader(snap2),
		AsOf:   time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("import snap2: %v", err)
	}

	qWork, err := svc.ListQueue(ctx, cohort.QueueFilter{Tab: cohort.TabWork})
	if err != nil {
		t.Fatalf("ListQueue work: %v", err)
	}
	qNoScore, err := svc.ListQueue(ctx, cohort.QueueFilter{Tab: cohort.TabNoScore})
	if err != nil {
		t.Fatalf("ListQueue no_score: %v", err)
	}
	if qWork.TabCounts.Work != 0 || len(qWork.Items) != 0 {
		t.Errorf("no_score account must not appear in work tab: counts=%+v items=%+v", qWork.TabCounts, qWork.Items)
	}
	if qNoScore.TabCounts.NoScore != 1 || len(qNoScore.Items) != 1 || qNoScore.Items[0].ExternalID != "acc_gone" {
		t.Errorf("expected acc_gone only in no_score tab: counts=%+v items=%+v", qNoScore.TabCounts, qNoScore.Items)
	}
}

func TestRecordAction_NoteLengthLimit1000Runes(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	imp := ingest.NewImporter(db, ingest.Options{ControlPercent: 0, WindowDays: 30}, nil)
	t.Cleanup(imp.Close)
	svc := cohort.NewService(db)

	snap := strings.Join([]string{
		"account_id,service_id,balance,price,status,created_at,expires_at,auto_prolong",
		"acc_note,srv_note,0,5000,active,2026-11-10,2026-12-03,0",
	}, "\n")
	if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader: strings.NewReader(snap),
		AsOf:   time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("import: %v", err)
	}
	accID := lookupAccountID(t, db, "acc_note")

	// Exactly 1000 Cyrillic runes must succeed.
	okNote := strings.Repeat("Я", 1000)
	if _, err := svc.RecordAction(ctx, cohort.ActionRequest{
		AccountID:  accID,
		OperatorID: "Оператор",
		Status:     domain.ActionStatusContacted,
		Note:       okNote,
	}); err != nil {
		t.Fatalf("1000-rune note should succeed, got %v", err)
	}

	// 1001 Cyrillic runes must fail with ErrNoteTooLong.
	tooLongNote := strings.Repeat("Я", 1001)
	if _, err := svc.RecordAction(ctx, cohort.ActionRequest{
		AccountID:  accID,
		OperatorID: "Оператор",
		Status:     domain.ActionStatusContacted,
		Note:       tooLongNote,
	}); !errors.Is(err, cohort.ErrNoteTooLong) {
		t.Fatalf("1001-rune note: got %v, want ErrNoteTooLong", err)
	}
}

func TestFindNextPendingAccountID_MatchesListQueueTieBreaker(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	imp := ingest.NewImporter(db, ingest.Options{ControlPercent: 0, WindowDays: 30}, nil)
	t.Cleanup(imp.Close)
	svc := cohort.NewService(db)

	// Three accounts with identical expected_loss_minor and risk_score; tie-breaker must be external_id ASC.
	snap := strings.Join([]string{
		"account_id,service_id,balance,price,status,created_at,expires_at,auto_prolong",
		"acc_c,srv_c,0,5000,active,2026-11-10,2026-12-03,0",
		"acc_a,srv_a,0,5000,active,2026-11-10,2026-12-03,0",
		"acc_b,srv_b,0,5000,active,2026-11-10,2026-12-03,0",
	}, "\n")
	if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader: strings.NewReader(snap),
		AsOf:   time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("import: %v", err)
	}

	q, err := svc.ListQueue(ctx, cohort.QueueFilter{Tab: cohort.TabWork, Status: cohort.StatusFilterPending})
	if err != nil {
		t.Fatalf("ListQueue: %v", err)
	}
	if len(q.Items) != 3 || q.Items[0].ExternalID != "acc_a" || q.Items[1].ExternalID != "acc_b" || q.Items[2].ExternalID != "acc_c" {
		t.Fatalf("unexpected queue tie-breaker order: %+v", q.Items)
	}

	nextID, err := svc.FindNextPendingAccountID(ctx, q.Items[0].AccountID, 0)
	if err != nil {
		t.Fatalf("FindNextPendingAccountID: %v", err)
	}
	if nextID == nil || *nextID != q.Items[1].AccountID {
		t.Fatalf("next pending account = %v, want %d (acc_b)", nextID, q.Items[1].AccountID)
	}
}

func TestRecordAction_ErasedAccountReturnsErrAccountErased(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	imp := ingest.NewImporter(db, ingest.Options{ControlPercent: 0, WindowDays: 30}, nil)
	t.Cleanup(imp.Close)
	svc := cohort.NewService(db)

	snap := strings.Join([]string{
		"account_id,service_id,balance,price,status,created_at,expires_at,auto_prolong",
		"acc_erase_act,srv_erase_act,0,5000,active,2026-11-10,2026-12-03,0",
	}, "\n")
	if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader: strings.NewReader(snap),
		AsOf:   time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("import: %v", err)
	}
	accID := lookupAccountID(t, db, "acc_erase_act")

	if err := svc.EraseAccount(ctx, accID); err != nil {
		t.Fatalf("EraseAccount: %v", err)
	}

	if _, err := svc.RecordAction(ctx, cohort.ActionRequest{
		AccountID:  accID,
		OperatorID: "Оператор",
		Status:     domain.ActionStatusContacted,
	}); !errors.Is(err, cohort.ErrAccountErased) {
		t.Fatalf("RecordAction on erased account = %v, want ErrAccountErased", err)
	}

	// Distinct from a non-existent account ID -> ErrAccountNotFound.
	if _, err := svc.RecordAction(ctx, cohort.ActionRequest{
		AccountID:  999999,
		OperatorID: "Оператор",
		Status:     domain.ActionStatusContacted,
	}); !errors.Is(err, cohort.ErrAccountNotFound) {
		t.Fatalf("RecordAction on missing account = %v, want ErrAccountNotFound", err)
	}
}

func TestEraseAccount_152FZ_FileDBPhysicalWipeAndWALTruncate(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "erase-152fz.db")
	db, err := storage.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	imp := ingest.NewImporter(db, ingest.Options{ControlPercent: 0, WindowDays: 30}, nil)
	t.Cleanup(imp.Close)
	svc := cohort.NewService(db)

	const (
		piiEmail = "unique-152fz-email@example.invalid"
		piiName  = "УникальныйКлиент152ФЗ"
		piiNote  = "УникальнаяЗаметкаСекрет987654"
	)
	snap := strings.Join([]string{
		"account_id,service_id,display_name,email,balance,price,status,created_at,expires_at,auto_prolong",
		fmt.Sprintf("acc_phys_152,srv_phys_152,%s,%s,0,5000,active,2026-11-10,2026-12-03,0", piiName, piiEmail),
	}, "\n")
	if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader: strings.NewReader(snap),
		AsOf:   time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("import: %v", err)
	}
	accID := lookupAccountID(t, db, "acc_phys_152")
	if _, err := svc.RecordAction(ctx, cohort.ActionRequest{
		AccountID:  accID,
		OperatorID: "Оператор",
		Status:     domain.ActionStatusContacted,
		Note:       piiNote,
	}); err != nil {
		t.Fatalf("RecordAction: %v", err)
	}

	if err := svc.EraseAccount(ctx, accID); err != nil {
		t.Fatalf("EraseAccount: %v", err)
	}

	// Verify both main DB file and WAL file no longer contain raw PII bytes.
	for _, p := range []string{dbPath, dbPath + "-wal"} {
		raw, readErr := os.ReadFile(p)
		if errors.Is(readErr, os.ErrNotExist) {
			continue
		}
		if readErr != nil {
			t.Fatalf("read %s: %v", p, readErr)
		}
		for _, needle := range []string{piiEmail, piiName, piiNote, "acc_phys_152", "srv_phys_152"} {
			if bytes.Contains(raw, []byte(needle)) {
				t.Errorf("file %s still contains raw PII %q after EraseAccount + secure_delete + wal_checkpoint(TRUNCATE)", filepath.Base(p), needle)
			}
		}
	}
}

func TestGetCustomerDetail_ActionLogsLimit200(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	imp := ingest.NewImporter(db, ingest.Options{ControlPercent: 0, WindowDays: 30}, nil)
	t.Cleanup(imp.Close)
	svc := cohort.NewService(db)

	snap := strings.Join([]string{
		"account_id,service_id,balance,price,status,created_at,expires_at,auto_prolong",
		"acc_many_logs,srv_many_logs,0,5000,active,2026-11-10,2026-12-03,0",
	}, "\n")
	if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader: strings.NewReader(snap),
		AsOf:   time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("import: %v", err)
	}
	accID := lookupAccountID(t, db, "acc_many_logs")
	var assignmentID int64
	if err := db.QueryRow(`SELECT id FROM work_assignments WHERE account_id = ? AND is_active = 1`, accID).Scan(&assignmentID); err != nil {
		t.Fatalf("query assignment: %v", err)
	}

	tx, err := storage.BeginImmediate(ctx, db)
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	baseTime := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	for i := 1; i <= 205; i++ {
		ts := domain.FormatUTC(baseTime.Add(time.Duration(i) * time.Second))
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO action_logs (account_id, assignment_id, operator_id, status, score_at_action, note, created_at)
			VALUES (?, ?, 'Оператор', 'contacted', 75, ?, ?)
		`, accID, assignmentID, fmt.Sprintf("note-%03d", i), ts); err != nil {
			_ = tx.Rollback()
			t.Fatalf("insert action_log %d: %v", i, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit tx: %v", err)
	}

	detail, err := svc.GetCustomerDetail(ctx, accID, 0)
	if err != nil {
		t.Fatalf("GetCustomerDetail: %v", err)
	}
	if len(detail.ActionLogs) != 200 {
		t.Fatalf("len(detail.ActionLogs) = %d, want 200", len(detail.ActionLogs))
	}
	if detail.ActionLogs[0].Note == nil || *detail.ActionLogs[0].Note != "note-205" {
		t.Errorf("most recent log note = %v, want note-205", detail.ActionLogs[0].Note)
	}
	if detail.ActionLogs[199].Note == nil || *detail.ActionLogs[199].Note != "note-006" {
		t.Errorf("oldest returned log note = %v, want note-006", detail.ActionLogs[199].Note)
	}
}

func TestListQueueLowRiskTab(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	imp := ingest.NewImporter(db, ingest.Options{ControlPercent: 30, WindowDays: 30}, nil)
	t.Cleanup(imp.Close)
	svc := cohort.NewService(db)

	f, err := os.Open(fixturePath("snapshot_1.csv"))
	if err != nil {
		t.Fatalf("open snapshot_1.csv: %v", err)
	}
	defer f.Close()

	if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader: f,
		AsOf:   time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("import snapshot_1.csv: %v", err)
	}

	qLow, err := svc.ListQueue(ctx, cohort.QueueFilter{Tab: cohort.TabLowRisk})
	if err != nil {
		t.Fatalf("ListQueue(low_risk): %v", err)
	}
	if qLow.TabCounts.LowRisk != 1 {
		t.Fatalf("TabCounts.LowRisk = %d, want 1", qLow.TabCounts.LowRisk)
	}
	if len(qLow.Items) != 1 || qLow.Items[0].ExternalID != "acc_103" {
		t.Fatalf("low_risk items = %+v, want [acc_103]", qLow.Items)
	}
	if qLow.Items[0].RiskScore == nil || *qLow.Items[0].RiskScore != 28 {
		t.Errorf("acc_103 risk_score = %v, want 28", qLow.Items[0].RiskScore)
	}
	if qLow.Summary.WorkTotal != 2 || qLow.Summary.WorkPending != 2 || qLow.Summary.WorkHandled != 0 {
		t.Errorf("unexpected summary: %+v", qLow.Summary)
	}
	if qLow.Summary.FirstPendingAccountID == nil {
		t.Error("expected non-nil FirstPendingAccountID")
	}
}
