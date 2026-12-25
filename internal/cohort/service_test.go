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

	// Work tab: acc_101 (loss 381271) then acc_102 (loss 90403).
	qWork, err := svc.ListQueue(ctx, cohort.QueueFilter{Tab: cohort.TabWork})
	if err != nil {
		t.Fatalf("ListQueue work: %v", err)
	}
	if qWork.TabCounts.Work != 2 || qWork.TabCounts.Control != 1 || qWork.TabCounts.NoScore != 1 {
		t.Fatalf("unexpected tab counts: %+v", qWork.TabCounts)
	}
	if len(qWork.Items) != 2 || qWork.Items[0].ExternalID != "acc_101" || qWork.Items[1].ExternalID != "acc_102" {
		t.Fatalf("unexpected work ordering: %+v", qWork.Items)
	}

	// Filter min_loss = 180000: acc_101 (196168) in work, acc_105 (185076) in control.
	qFiltered, err := svc.ListQueue(ctx, cohort.QueueFilter{Tab: cohort.TabWork, MinLossMinor: 180_000})
	if err != nil {
		t.Fatalf("ListQueue filtered: %v", err)
	}
	if len(qFiltered.Items) != 1 || qFiltered.Items[0].ExternalID != "acc_101" || qFiltered.TabCounts.Control != 1 {
		t.Fatalf("unexpected min_loss filtered result: items=%+v counts=%+v", qFiltered.Items, qFiltered.TabCounts)
	}

	// Control tab: acc_105.
	qCtrl, err := svc.ListQueue(ctx, cohort.QueueFilter{Tab: cohort.TabControl})
	if err != nil {
		t.Fatalf("ListQueue control: %v", err)
	}
	if len(qCtrl.Items) != 1 || qCtrl.Items[0].ExternalID != "acc_105" {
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

	// Customer detail for work account acc_101: has draft, top factors, CanAct=true, NextAccountID=acc_102.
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
	if d101.NextAccountID == nil || *d101.NextAccountID != acc102ID {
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

	// Customer detail for control account acc_105: CanAct=false and no draft.
	d105, err := svc.GetCustomerDetail(ctx, acc105ID, 0)
	if err != nil {
		t.Fatalf("GetCustomerDetail acc_105: %v", err)
	}
	if d105.CanAct || d105.DraftText != "" {
		t.Fatalf("control customer must be read-only without draft: CanAct=%v draft=%q", d105.CanAct, d105.DraftText)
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

	// Control account (acc_105) must return ErrControlCohortForbidden and write 0 rows to action_logs.
	acc105ID := lookupAccountID(t, db, "acc_105")
	if _, err := svc.RecordAction(ctx, cohort.ActionRequest{
		AccountID:  acc105ID,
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
	if qLow.Items[0].RiskScore == nil || *qLow.Items[0].RiskScore != 63 {
		t.Errorf("acc_103 risk_score = %v, want 63", qLow.Items[0].RiskScore)
	}
	if qLow.Summary.WorkTotal != 2 || qLow.Summary.WorkPending != 2 || qLow.Summary.WorkHandled != 0 {
		t.Errorf("unexpected summary: %+v", qLow.Summary)
	}
	if qLow.Summary.FirstPendingAccountID == nil {
		t.Error("expected non-nil FirstPendingAccountID")
	}
}

func TestNormalizeAndEffectiveQueueSort(t *testing.T) {
	// Source: task specification (whitelist & per-tab defaults).
	validSorts := []string{
		cohort.SortLossDesc,
		cohort.SortLossAsc,
		cohort.SortRiskDesc,
		cohort.SortRiskAsc,
		cohort.SortClientAsc,
		cohort.SortClientDesc,
		cohort.SortStatusAsc,
		cohort.SortStatusDesc,
	}
	for _, s := range validSorts {
		if got := cohort.NormalizeQueueSort(s); got != s {
			t.Errorf("NormalizeQueueSort(%q) = %q, want %q", s, got, s)
		}
		if got := cohort.NormalizeQueueSort("  " + s + " "); got != s {
			t.Errorf("NormalizeQueueSort(trimmed %q) = %q, want %q", s, got, s)
		}
	}

	for _, bad := range []string{"", "unknown", "loss", "risk_desc; DROP TABLE accounts", "1=1 ORDER BY id"} {
		if got := cohort.NormalizeQueueSort(bad); got != cohort.SortDefault {
			t.Errorf("NormalizeQueueSort(%q) = %q, want %q", bad, got, cohort.SortDefault)
		}
	}

	cases := []struct {
		tab  string
		sort string
		want string
	}{
		{cohort.TabWork, "", cohort.SortLossDesc},
		{cohort.TabWork, "risk_desc; DROP TABLE accounts", cohort.SortLossDesc},
		{cohort.TabWork, cohort.SortStatusAsc, cohort.SortStatusAsc},
		{cohort.TabWork, cohort.SortStatusDesc, cohort.SortStatusDesc},
		{cohort.TabControl, "", cohort.SortLossDesc},
		{cohort.TabControl, cohort.SortStatusAsc, cohort.SortLossDesc},
		{cohort.TabControl, cohort.SortStatusDesc, cohort.SortLossDesc},
		{cohort.TabControl, cohort.SortRiskAsc, cohort.SortRiskAsc},
		{cohort.TabLowRisk, "", cohort.SortRiskDesc},
		{cohort.TabLowRisk, cohort.SortStatusAsc, cohort.SortRiskDesc},
		{cohort.TabLowRisk, cohort.SortLossAsc, cohort.SortLossAsc},
		{cohort.TabNoScore, "", cohort.SortDefault},
		{cohort.TabNoScore, cohort.SortLossDesc, cohort.SortDefault},
		{cohort.TabNoScore, cohort.SortRiskDesc, cohort.SortDefault},
		{cohort.TabNoScore, cohort.SortStatusAsc, cohort.SortDefault},
		{cohort.TabNoScore, cohort.SortClientAsc, cohort.SortClientAsc},
		{cohort.TabNoScore, cohort.SortClientDesc, cohort.SortClientDesc},
	}
	for _, tc := range cases {
		if got := cohort.EffectiveQueueSort(tc.tab, tc.sort); got != tc.want {
			t.Errorf("EffectiveQueueSort(%q, %q) = %q, want %q", tc.tab, tc.sort, got, tc.want)
		}
	}
}

func TestListQueue_AllSortModesAcrossTabs(t *testing.T) {
	// Source: docs/adr/003-rules-snapshot-diff-and-cohort-freeze.md (scoring & deterministic 50/50 split).
	ctx := context.Background()
	db := openTestDB(t)
	imp := ingest.NewImporter(db, ingest.Options{ControlPercent: 50, WindowDays: 30}, nil)
	t.Cleanup(imp.Close)
	svc := cohort.NewService(db)

	snap := strings.Join([]string{
		"account_id,service_id,display_name,email,balance,plan_name,price,payment_term,status,created_at,expires_at,auto_prolong",
		// High-risk candidates in mid bucket (100_000..499_999); 50/50 split alternates work/control by external_id ASC:
		// acc_01 -> work (score=70, loss=280000, display="Gamma")
		"acc_01,srv_01,Gamma,c1@example.test,0,VPS,4000,month,active,2025-01-01,2026-12-03,0",
		// acc_02 -> control (score=75, loss=150000, display="alpha")
		"acc_02,srv_02,alpha,c2@example.test,0,VPS,2000,month,active,2026-11-15,2026-12-03,0",
		// acc_03 -> work (score=95, loss=190000, display="" -> fallback "acc_03")
		"acc_03,srv_03,,c3@example.test,0,VPS,2000,month,suspended,2025-01-01,2026-12-03,0",
		// acc_04 -> control (score=100, loss=400000, display="Zulu")
		"acc_04,srv_04,Zulu,c4@example.test,0,VPS,4000,month,suspended,2026-11-15,2026-12-03,0",
		// acc_05 -> work (score=75, loss=225000, display="beta")
		"acc_05,srv_05,beta,c5@example.test,0,VPS,3000,month,active,2026-11-15,2026-12-03,0",
		// acc_06 -> control (score=70, loss=210000, display="Mike")
		"acc_06,srv_06,Mike,c6@example.test,0,VPS,3000,month,active,2025-01-01,2026-12-03,0",
		// Low-risk (<70):
		// acc_07 (score=48, loss=48000, display="charlie")
		"acc_07,srv_07,charlie,c7@example.test,0,VPS,1000,month,active,2025-01-01,2026-12-06,1",
		// acc_08 (score=36, loss=180000, display="Bravo")
		"acc_08,srv_08,Bravo,c8@example.test,0,VPS,5000,month,active,2025-01-01,2026-12-10,1",
		// acc_09 (score=30, loss=90000, display="alpha_low")
		"acc_09,srv_09,alpha_low,c9@example.test,0,VPS,3000,month,active,2025-01-01,2026-12-20,0",
		// No-score:
		"acc_10,srv_10,Zebra,c10@example.test,0,VPS,1000,month,deleted,2025-01-01,2026-12-03,0",
		"acc_11,srv_11,alpha_ns,c11@example.test,0,VPS,1000,month,deleted,2025-01-01,2026-12-03,0",
		"acc_12,srv_12,,c12@example.test,0,VPS,1000,month,deleted,2025-01-01,2026-12-03,0",
	}, "\n")

	if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader: strings.NewReader(snap),
		AsOf:   time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("import snap: %v", err)
	}

	// Resolve which accounts landed in work/control under deterministic SHA-256 split.
	qWorkBase, err := svc.ListQueue(ctx, cohort.QueueFilter{Tab: cohort.TabWork, Sort: cohort.SortLossDesc})
	if err != nil {
		t.Fatalf("ListQueue work base: %v", err)
	}
	if len(qWorkBase.Items) < 3 {
		t.Fatalf("expected >= 3 work accounts, got %d", len(qWorkBase.Items))
	}
	// Mark first as contacted, last as skipped, remaining stay none.
	contactedID := qWorkBase.Items[0].ExternalID
	skippedID := qWorkBase.Items[len(qWorkBase.Items)-1].ExternalID
	workLossDesc := make([]string, len(qWorkBase.Items))
	workLossAsc := make([]string, len(qWorkBase.Items))
	wantStatusAsc := make([]string, 0, len(qWorkBase.Items))
	wantStatusDesc := make([]string, 0, len(qWorkBase.Items))
	for i, it := range qWorkBase.Items {
		workLossDesc[i] = it.ExternalID
		workLossAsc[len(qWorkBase.Items)-1-i] = it.ExternalID
		if it.ExternalID != contactedID && it.ExternalID != skippedID {
			wantStatusAsc = append(wantStatusAsc, it.ExternalID)
		}
	}
	wantStatusAsc = append(wantStatusAsc, contactedID, skippedID)
	wantStatusDesc = append(wantStatusDesc, skippedID, contactedID)
	for _, it := range qWorkBase.Items {
		if it.ExternalID != contactedID && it.ExternalID != skippedID {
			wantStatusDesc = append(wantStatusDesc, it.ExternalID)
		}
	}

	if _, err := svc.RecordAction(ctx, cohort.ActionRequest{
		AccountID:  lookupAccountID(t, db, contactedID),
		OperatorID: "Оператор",
		Status:     domain.ActionStatusContacted,
	}); err != nil {
		t.Fatalf("RecordAction %s: %v", contactedID, err)
	}
	if _, err := svc.RecordAction(ctx, cohort.ActionRequest{
		AccountID:  lookupAccountID(t, db, skippedID),
		OperatorID: "Оператор",
		Status:     domain.ActionStatusSkipped,
	}); err != nil {
		t.Fatalf("RecordAction %s: %v", skippedID, err)
	}

	assertOrder := func(tab, sortKey string, want []string) {
		t.Helper()
		res, err := svc.ListQueue(ctx, cohort.QueueFilter{Tab: tab, Sort: sortKey})
		if err != nil {
			t.Fatalf("ListQueue(tab=%q, sort=%q): %v", tab, sortKey, err)
		}
		got := make([]string, len(res.Items))
		for i, it := range res.Items {
			got[i] = it.ExternalID
		}
		if len(got) != len(want) {
			t.Fatalf("ListQueue(tab=%q, sort=%q) len=%d (%v), want %d (%v)", tab, sortKey, len(got), got, len(want), want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("ListQueue(tab=%q, sort=%q) = %v, want %v", tab, sortKey, got, want)
			}
		}
	}

	// Verify status sorting works accurately for work tab.
	assertOrder(cohort.TabWork, cohort.SortStatusAsc, wantStatusAsc)
	assertOrder(cohort.TabWork, cohort.SortStatusDesc, wantStatusDesc)

	// Control tab: verify all items are returned and status_* falls back cleanly to loss_desc.
	qCtrlDef, err := svc.ListQueue(ctx, cohort.QueueFilter{Tab: cohort.TabControl, Sort: cohort.SortDefault})
	if err != nil || len(qCtrlDef.Items) < 2 {
		t.Fatalf("ListQueue control default: len=%d err=%v", len(qCtrlDef.Items), err)
	}
	ctrlLossDesc := make([]string, len(qCtrlDef.Items))
	ctrlLossAsc := make([]string, len(qCtrlDef.Items))
	for i, it := range qCtrlDef.Items {
		ctrlLossDesc[i] = it.ExternalID
		ctrlLossAsc[len(qCtrlDef.Items)-1-i] = it.ExternalID
	}
	assertOrder(cohort.TabControl, cohort.SortStatusAsc, ctrlLossDesc)
	assertOrder(cohort.TabControl, cohort.SortStatusDesc, ctrlLossDesc)
	assertOrder(cohort.TabControl, cohort.SortLossAsc, ctrlLossAsc)

	// Work tab: loss_desc and invalid SQL injection fallback.
	assertOrder(cohort.TabWork, cohort.SortDefault, workLossDesc)
	assertOrder(cohort.TabWork, cohort.SortLossDesc, workLossDesc)
	assertOrder(cohort.TabWork, cohort.SortLossAsc, workLossAsc)
	assertOrder(cohort.TabWork, "risk_desc; DROP TABLE accounts", workLossDesc)

	// Low-risk tab: default = risk_desc; status_* falls back to risk_desc.
	assertOrder(cohort.TabLowRisk, cohort.SortDefault, []string{"acc_07", "acc_08", "acc_09"})
	assertOrder(cohort.TabLowRisk, cohort.SortRiskDesc, []string{"acc_07", "acc_08", "acc_09"})
	assertOrder(cohort.TabLowRisk, cohort.SortRiskAsc, []string{"acc_09", "acc_08", "acc_07"})
	assertOrder(cohort.TabLowRisk, cohort.SortLossDesc, []string{"acc_08", "acc_09", "acc_07"})
	assertOrder(cohort.TabLowRisk, cohort.SortLossAsc, []string{"acc_07", "acc_09", "acc_08"})
	assertOrder(cohort.TabLowRisk, cohort.SortClientAsc, []string{"acc_09", "acc_08", "acc_07"})
	assertOrder(cohort.TabLowRisk, cohort.SortClientDesc, []string{"acc_07", "acc_08", "acc_09"})
	assertOrder(cohort.TabLowRisk, cohort.SortStatusAsc, []string{"acc_07", "acc_08", "acc_09"})

	// No-score tab: default = external_id ASC; only client_asc/client_desc supported.
	assertOrder(cohort.TabNoScore, cohort.SortDefault, []string{"acc_10", "acc_11", "acc_12"})
	assertOrder(cohort.TabNoScore, cohort.SortClientAsc, []string{"acc_12", "acc_11", "acc_10"})
	assertOrder(cohort.TabNoScore, cohort.SortClientDesc, []string{"acc_10", "acc_11", "acc_12"})
	assertOrder(cohort.TabNoScore, cohort.SortRiskDesc, []string{"acc_10", "acc_11", "acc_12"})
}

func TestListQueue_CyrillicAndYoClientSorting(t *testing.T) {
	// Source: Unicode case-folding + Russian 'ё' == 'е' collation requirement.
	// Expected client_asc order for {"Яндекс", "альфа", "Ёлка", "Ель", "Бета", "ёжик", "Елка"}:
	//   "альфа" < "Бета" < "ёжик" ("ежик") < "Ёлка" ("елка", tie-break external_id ASC) < "Елка" ("елка") < "Ель" ("ель") < "Яндекс" ("яндекс").
	ctx := context.Background()
	db := openTestDB(t)
	imp := ingest.NewImporter(db, ingest.Options{ControlPercent: 0, WindowDays: 30}, nil)
	t.Cleanup(imp.Close)
	svc := cohort.NewService(db)

	snap := strings.Join([]string{
		"account_id,service_id,display_name,email,balance,plan_name,price,payment_term,status,created_at,expires_at,auto_prolong",
		// Work tab (high risk: score >= 70).
		"wk_01,swk_01,Яндекс,w1@example.test,0,VPS,2000,month,suspended,2025-01-01,2026-12-03,0",
		"wk_02,swk_02,альфа,w2@example.test,0,VPS,2000,month,suspended,2025-01-01,2026-12-03,0",
		"wk_03,swk_03,Ёлка,w3@example.test,0,VPS,2000,month,suspended,2025-01-01,2026-12-03,0",
		"wk_04,swk_04,Ель,w4@example.test,0,VPS,2000,month,suspended,2025-01-01,2026-12-03,0",
		"wk_05,swk_05,Бета,w5@example.test,0,VPS,2000,month,suspended,2025-01-01,2026-12-03,0",
		"wk_06,swk_06,ёжик,w6@example.test,0,VPS,2000,month,suspended,2025-01-01,2026-12-03,0",
		"wk_07,swk_07,Елка,w7@example.test,0,VPS,2000,month,suspended,2025-01-01,2026-12-03,0",
		// Low-risk tab (score < 70).
		"lr_01,slr_01,Яндекс,l1@example.test,0,VPS,2000,month,active,2025-01-01,2026-12-20,0",
		"lr_02,slr_02,альфа,l2@example.test,0,VPS,2000,month,active,2025-01-01,2026-12-20,0",
		"lr_03,slr_03,Ёлка,l3@example.test,0,VPS,2000,month,active,2025-01-01,2026-12-20,0",
		"lr_04,slr_04,Ель,l4@example.test,0,VPS,2000,month,active,2025-01-01,2026-12-20,0",
		"lr_05,slr_05,Бета,l5@example.test,0,VPS,2000,month,active,2025-01-01,2026-12-20,0",
		"lr_06,slr_06,ёжик,l6@example.test,0,VPS,2000,month,active,2025-01-01,2026-12-20,0",
		"lr_07,slr_07,Елка,l7@example.test,0,VPS,2000,month,active,2025-01-01,2026-12-20,0",
		// No-score tab.
		"ns_01,sns_01,Яндекс,n1@example.test,0,VPS,2000,month,deleted,2025-01-01,2026-12-03,0",
		"ns_02,sns_02,альфа,n2@example.test,0,VPS,2000,month,deleted,2025-01-01,2026-12-03,0",
		"ns_03,sns_03,Ёлка,n3@example.test,0,VPS,2000,month,deleted,2025-01-01,2026-12-03,0",
		"ns_04,sns_04,Ель,n4@example.test,0,VPS,2000,month,deleted,2025-01-01,2026-12-03,0",
		"ns_05,sns_05,Бета,n5@example.test,0,VPS,2000,month,deleted,2025-01-01,2026-12-03,0",
		"ns_06,sns_06,ёжик,n6@example.test,0,VPS,2000,month,deleted,2025-01-01,2026-12-03,0",
		"ns_07,sns_07,Елка,n7@example.test,0,VPS,2000,month,deleted,2025-01-01,2026-12-03,0",
	}, "\n")

	if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader: strings.NewReader(snap),
		AsOf:   time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("import snap: %v", err)
	}

	assertTab := func(tab, sortKey string, want []string) {
		t.Helper()
		res, err := svc.ListQueue(ctx, cohort.QueueFilter{Tab: tab, Sort: sortKey})
		if err != nil {
			t.Fatalf("ListQueue(tab=%q, sort=%q): %v", tab, sortKey, err)
		}
		got := make([]string, len(res.Items))
		for i, it := range res.Items {
			got[i] = it.ExternalID
		}
		if len(got) != len(want) {
			t.Fatalf("ListQueue(tab=%q, sort=%q) len=%d (%v), want %d (%v)", tab, sortKey, len(got), got, len(want), want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("ListQueue(tab=%q, sort=%q) = %v, want %v", tab, sortKey, got, want)
			}
		}
	}

	assertTab(cohort.TabWork, cohort.SortClientAsc, []string{"wk_02", "wk_05", "wk_06", "wk_03", "wk_07", "wk_04", "wk_01"})
	assertTab(cohort.TabWork, cohort.SortClientDesc, []string{"wk_01", "wk_04", "wk_07", "wk_03", "wk_06", "wk_05", "wk_02"})

	assertTab(cohort.TabLowRisk, cohort.SortClientAsc, []string{"lr_02", "lr_05", "lr_06", "lr_03", "lr_07", "lr_04", "lr_01"})
	assertTab(cohort.TabLowRisk, cohort.SortClientDesc, []string{"lr_01", "lr_04", "lr_07", "lr_03", "lr_06", "lr_05", "lr_02"})

	assertTab(cohort.TabNoScore, cohort.SortClientAsc, []string{"ns_02", "ns_05", "ns_06", "ns_03", "ns_07", "ns_04", "ns_01"})
	assertTab(cohort.TabNoScore, cohort.SortClientDesc, []string{"ns_01", "ns_04", "ns_07", "ns_03", "ns_06", "ns_05", "ns_02"})
}

func TestGetCustomerDetail_RespectsScoringPreset(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	imp := ingest.NewImporter(db, ingest.Options{
		ControlPercent: 30,
		WindowDays:     30,
		ScoringPreset:  domain.PresetUrgency,
	}, nil)
	t.Cleanup(imp.Close)
	svc := cohort.NewService(db).WithScoringPreset(domain.PresetUrgency)

	csvBody := "account_id,service_id,display_name,price,status,expires_at,balance,auto_prolong\n" +
		"acc_u1,srv_u1,ООО Ургенси,2000.00,active,2026-12-03,0.00,0\n"
	if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader: strings.NewReader(csvBody),
		AsOf:   time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("ImportCSV: %v", err)
	}

	accID := lookupAccountID(t, db, "acc_u1")
	detail, err := svc.GetCustomerDetail(ctx, accID, 0)
	if err != nil {
		t.Fatalf("GetCustomerDetail: %v", err)
	}
	if detail.RiskScore == nil || len(detail.Services) != 1 {
		t.Fatalf("unexpected detail: %+v", detail)
	}
	if detail.Services[0].ServiceScore != *detail.RiskScore {
		t.Fatalf("detail service score (%d) != DB risk score (%d) under PresetUrgency",
			detail.Services[0].ServiceScore, *detail.RiskScore)
	}
}

func TestQueue_HidesRenewedFromPending_AndEraseClearsPhonePreservesReasonTag(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	imp := ingest.NewImporter(db, ingest.Options{ControlPercent: 0, WindowDays: 30}, nil)
	t.Cleanup(imp.Close)
	svc := cohort.NewService(db)

	snap1 := strings.Join([]string{
		"account_id,service_id,display_name,phone,balance,price,status,expires_at,auto_prolong",
		"acc_r,srv_r,Клиент 1,+79991234567,0,5000,active,2026-12-03,0",
		"acc_k,srv_k,Клиент 2,+79997654321,0,3000,active,2026-12-03,0",
	}, "\n")
	if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader: strings.NewReader(snap1),
		AsOf:   time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("import snap1: %v", err)
	}

	// acc_r renews on snap2 (risk drops below 70), acc_k stays at high risk.
	snap2 := strings.Join([]string{
		"account_id,service_id,display_name,phone,balance,price,status,expires_at,auto_prolong",
		"acc_r,srv_r,Клиент 1,+79991234567,0,5000,active,2027-01-03,0",
		"acc_k,srv_k,Клиент 2,+79997654321,0,3000,active,2026-12-03,0",
	}, "\n")
	if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader: strings.NewReader(snap2),
		AsOf:   time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("import snap2: %v", err)
	}

	qPending, err := svc.ListQueue(ctx, cohort.QueueFilter{Tab: cohort.TabWork, Status: cohort.StatusFilterPending})
	if err != nil {
		t.Fatalf("ListQueue pending: %v", err)
	}
	if len(qPending.Items) != 1 || qPending.Items[0].ExternalID != "acc_k" {
		t.Fatalf("expected only acc_k in pending after acc_r renewed, got %+v", qPending.Items)
	}

	accRID := lookupAccountID(t, db, "acc_r")
	if _, err := svc.RecordAction(ctx, cohort.ActionRequest{
		AccountID:  accRID,
		OperatorID: "Оператор",
		Status:     domain.ActionStatusContacted,
		Note:       "Секретная заметка",
		ReasonTag:  domain.ReasonTagWillRenew,
	}); err != nil {
		t.Fatalf("RecordAction with reason_tag: %v", err)
	}
	if _, err := svc.RecordAction(ctx, cohort.ActionRequest{
		AccountID:  accRID,
		OperatorID: "Оператор",
		Status:     domain.ActionStatusContacted,
		ReasonTag:  "not_a_valid_tag",
	}); !errors.Is(err, cohort.ErrInvalidReasonTag) {
		t.Fatalf("expected ErrInvalidReasonTag, got %v", err)
	}

	if err := svc.EraseAccount(ctx, accRID); err != nil {
		t.Fatalf("EraseAccount: %v", err)
	}
	var phone, note, reasonTag sql.NullString
	if err := db.QueryRow(`SELECT phone FROM accounts WHERE id = ?`, accRID).Scan(&phone); err != nil {
		t.Fatalf("query erased phone: %v", err)
	}
	if phone.Valid {
		t.Fatalf("expected phone=NULL after EraseAccount, got %q", phone.String)
	}
	if err := db.QueryRow(`SELECT note, reason_tag FROM action_logs WHERE account_id = ? LIMIT 1`, accRID).Scan(&note, &reasonTag); err != nil {
		t.Fatalf("query action_log after erase: %v", err)
	}
	if note.Valid {
		t.Fatalf("expected note=NULL after EraseAccount, got %q", note.String)
	}
	if !reasonTag.Valid || reasonTag.String != domain.ReasonTagWillRenew {
		t.Fatalf("expected anonymized reason_tag preserved, got %+v", reasonTag)
	}
}

func TestCohort_Wave1_Search_Signal_PageClamp_Hydration_Sidebar_Export_Erase(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	imp := ingest.NewImporter(db, ingest.Options{
		ControlPercent: 0,
		VIPLossMinor:   1_000_000,
		WindowDays:     30,
	}, nil)
	t.Cleanup(imp.Close)
	svc := cohort.NewService(db)

	snap1 := strings.Join([]string{
		"account_id,service_id,display_name,email,phone,balance,price,status,expires_at,auto_prolong",
		"acc_yo,srv_yo,ООО Ёжик Хост,yo@example.test,+79991112233,0,5000,active,2026-12-03,1",
		"acc_susp,srv_susp,ЗАО Спец%Сервис,susp@example.test,+79990001122,0,3000,suspended,2026-12-10,0",
		"acc_vip,srv_vip,ПАО Гигант,vip@example.test,+79995556677,0,30000,active,2026-12-03,0",
		"acc_low,srv_low,ИП Тихий,low@example.test,+79994443322,5000,1000,active,2026-12-25,1",
	}, "\n")
	if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader: strings.NewReader(snap1),
		AsOf:   time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("import snap1: %v", err)
	}

	// Snap2 turns off auto_prolong on acc_yo -> dynamic factor auto_prolong_turned_off must persist & hydrate!
	snap2 := strings.Join([]string{
		"account_id,service_id,display_name,email,phone,balance,price,status,expires_at,auto_prolong",
		"acc_yo,srv_yo,ООО Ёжик Хост,yo@example.test,+79991112233,0,5000,active,2026-12-03,0",
		"acc_susp,srv_susp,ЗАО Спец%Сервис,susp@example.test,+79990001122,0,3000,suspended,2026-12-10,0",
		"acc_vip,srv_vip,ПАО Гигант,vip@example.test,+79995556677,0,30000,active,2026-12-03,0",
		"acc_low,srv_low,ИП Тихий,low@example.test,+79994443322,5000,1000,active,2026-12-25,1",
	}, "\n")
	if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader: strings.NewReader(snap2),
		AsOf:   time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("import snap2: %v", err)
	}

	// 1. Hydrated GetCustomerDetail preserves auto_prolong_turned_off factor from DB.
	yoID := lookupAccountID(t, db, "acc_yo")
	detail, err := svc.GetCustomerDetail(ctx, yoID, 0)
	if err != nil {
		t.Fatalf("GetCustomerDetail(acc_yo): %v", err)
	}
	foundAutoOff := false
	for _, f := range detail.Services[0].Factors {
		if f.Code == "auto_prolong_turned_off" {
			foundAutoOff = true
			break
		}
	}
	if !foundAutoOff {
		t.Fatalf("expected hydrated auto_prolong_turned_off factor from DB, got %+v", detail.Services[0].Factors)
	}

	// Fallback when service_score IS NULL (legacy v2 row).
	if _, err := db.ExecContext(ctx, `UPDATE services SET service_score = NULL WHERE account_id = ?`, yoID); err != nil {
		t.Fatalf("clear service_score for fallback test: %v", err)
	}
	detailFallback, err := svc.GetCustomerDetail(ctx, yoID, 0)
	if err != nil || detailFallback.Services[0].ServiceScore == 0 {
		t.Fatalf("expected fallback scoring when service_score is NULL, got err=%v detail=%+v", err, detailFallback)
	}

	// 2. Cyrillic + ё/е case-insensitive search and LIKE escaping ('%').
	qYo, err := svc.ListQueue(ctx, cohort.QueueFilter{Tab: cohort.TabWork, Search: "ежик"})
	if err != nil || qYo.TotalCount != 1 || qYo.Items[0].ExternalID != "acc_yo" {
		t.Fatalf("cyrillic yo search failed: err=%v res=%+v", err, qYo)
	}
	qEsc, err := svc.ListQueue(ctx, cohort.QueueFilter{Tab: cohort.TabWork, Search: "спец%сервис"})
	if err != nil || qEsc.TotalCount != 1 || qEsc.Items[0].ExternalID != "acc_susp" {
		t.Fatalf("escaped LIKE search failed: err=%v res=%+v", err, qEsc)
	}

	// 3. Signal filters: suspended, expiring_3d, vip.
	qSusp, err := svc.ListQueue(ctx, cohort.QueueFilter{Tab: cohort.TabWork, Signal: cohort.SignalSuspended})
	if err != nil || qSusp.TotalCount != 1 || qSusp.Items[0].ExternalID != "acc_susp" || !qSusp.Items[0].HasSuspended {
		t.Fatalf("signal=suspended failed: err=%v res=%+v", err, qSusp)
	}
	qExp3d, err := svc.ListQueue(ctx, cohort.QueueFilter{Tab: cohort.TabWork, Signal: cohort.SignalExpiring3D})
	if err != nil || qExp3d.TotalCount != 2 {
		t.Fatalf("signal=expiring_3d expected 2 (acc_yo, acc_vip), got err=%v res=%+v", err, qExp3d)
	}
	qVIP, err := svc.ListQueue(ctx, cohort.QueueFilter{Tab: cohort.TabWork, Signal: cohort.SignalVIP})
	if err != nil || qVIP.TotalCount != 1 || qVIP.Items[0].ExternalID != "acc_vip" {
		t.Fatalf("signal=vip failed: err=%v res=%+v", err, qVIP)
	}

	// 4. LowRisk includes nearest_payment_minor and NearestExpiresAt.
	qLow, err := svc.ListQueue(ctx, cohort.QueueFilter{Tab: cohort.TabLowRisk})
	if err != nil || len(qLow.Items) != 1 || qLow.Items[0].NearestPaymentMinor == nil || *qLow.Items[0].NearestPaymentMinor != 100_000 || qLow.Items[0].NearestExpiresAt == nil {
		t.Fatalf("low_risk NearestPaymentMinor/NearestExpiresAt missing: err=%v res=%+v", err, qLow)
	}

	// 5. Huge page number clamped safely to TotalPages without overflow.
	qHugePage, err := svc.ListQueue(ctx, cohort.QueueFilter{Tab: cohort.TabWork, Page: 1_000_000_000, PageSize: 50})
	if err != nil || qHugePage.Page != 1 || len(qHugePage.Items) != 3 {
		t.Fatalf("huge page clamp failed: err=%v page=%d len=%d", err, qHugePage.Page, len(qHugePage.Items))
	}

	// 6. LoadSidebarSummary, ListQueueAllForExport, FindNextPendingAccountIDWithSort.
	side, err := svc.LoadSidebarSummary(ctx, 0)
	if err != nil || !side.HasRuns || side.WorkTotal != 3 || side.WorkPending != 3 || side.AccountsTotal != 4 {
		t.Fatalf("LoadSidebarSummary unexpected: err=%v side=%+v", err, side)
	}
	expItems, err := svc.ListQueueAllForExport(ctx, cohort.QueueFilter{Tab: cohort.TabWork, Sort: cohort.SortClientAsc})
	if err != nil || len(expItems) != 3 {
		t.Fatalf("ListQueueAllForExport unexpected: err=%v len=%d", err, len(expItems))
	}
	nextAsc, err := svc.FindNextPendingAccountIDWithSort(ctx, yoID, 0, cohort.SortLossAsc)
	if err != nil || nextAsc == nil || *nextAsc != lookupAccountID(t, db, "acc_susp") {
		t.Fatalf("FindNextPendingAccountIDWithSort(loss_asc) unexpected: err=%v next=%v", err, nextAsc)
	}

	// 7. EraseAccountWithExternalID returns original external_id and cleans account_cohorts.
	gotExt, err := svc.EraseAccountWithExternalID(ctx, yoID)
	if err != nil || gotExt != "acc_yo" {
		t.Fatalf("EraseAccountWithExternalID = (%q, %v), want (\"acc_yo\", nil)", gotExt, err)
	}
	var acCnt int
	if err := db.QueryRow(`SELECT COUNT(1) FROM account_cohorts WHERE account_id = ?`, yoID).Scan(&acCnt); err != nil || acCnt != 0 {
		t.Fatalf("expected account_cohorts deleted on erase, got %d (err=%v)", acCnt, err)
	}
}
