package backup_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"norisk/internal/backup"
	"norisk/internal/cohort"
	"norisk/internal/domain"
	"norisk/internal/ingest"
	"norisk/internal/storage"
)

func TestBackupKeyInitLoadAndPermissions(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "keys", "backup.key")

	// Missing without --init-key fails.
	if _, _, err := backup.LoadOrInitKey(keyPath, false); err == nil {
		t.Fatal("expected error when key file is missing and init=false")
	}

	// Init creates 32-byte key with 0600 permissions.
	key1, init1, err := backup.LoadOrInitKey(keyPath, true)
	if err != nil {
		t.Fatalf("LoadOrInitKey init: %v", err)
	}
	if !init1 || len(key1) != backup.KeyBytes {
		t.Fatalf("unexpected init result: init=%v len=%d", init1, len(key1))
	}
	info, err := os.Stat(keyPath)
	if err != nil {
		t.Fatalf("stat key: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("key perm = %o, want 0600", info.Mode().Perm())
	}

	// Reload returns same key.
	key2, init2, err := backup.LoadOrInitKey(keyPath, false)
	if err != nil {
		t.Fatalf("reload key: %v", err)
	}
	if init2 || !bytes.Equal(key1, key2) {
		t.Fatal("reloaded key mismatch")
	}

	// Overly permissive key file is rejected.
	if err := os.Chmod(keyPath, 0o644); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	if _, _, err := backup.LoadOrInitKey(keyPath, false); err == nil {
		t.Fatal("expected error for 0644 key file")
	}

	// Env key supports 64-char hex and rejects invalid length.
	t.Setenv(backup.EnvBackupKey, "too-short")
	if _, _, err := backup.LoadOrInitKey("", false); err == nil {
		t.Fatal("expected error for short NORISK_BACKUP_KEY")
	}
	t.Setenv(backup.EnvBackupKey, strings.Repeat("ab", 32))
	envKey, _, err := backup.LoadOrInitKey("", false)
	if err != nil || len(envKey) != 32 {
		t.Fatalf("expected valid 64-hex NORISK_BACKUP_KEY, got err=%v len=%d", err, len(envKey))
	}
}

func TestEncryptDecryptRejectsWrongKeyAndCorruptedEnvelope(t *testing.T) {
	key := bytes.Repeat([]byte{0x11}, backup.KeyBytes)
	wrongKey := bytes.Repeat([]byte{0x22}, backup.KeyBytes)
	plain := []byte("secret sqlite database bytes")

	enc, err := backup.Encrypt(key, plain)
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	if string(enc[:4]) != "NRBK" || enc[4] != 1 {
		t.Fatalf("unexpected envelope header: %x", enc[:5])
	}

	dec, err := backup.Decrypt(key, enc)
	if err != nil || !bytes.Equal(dec, plain) {
		t.Fatalf("Decrypt failed: err=%v", err)
	}

	if _, err := backup.Decrypt(wrongKey, enc); !errors.Is(err, backup.ErrInvalidEnvelope) {
		t.Fatalf("expected ErrInvalidEnvelope for wrong key, got: %v", err)
	}

	// Corrupt AAD version byte.
	badVer := append([]byte(nil), enc...)
	badVer[4] = 2
	if _, err := backup.Decrypt(key, badVer); !errors.Is(err, backup.ErrInvalidEnvelope) {
		t.Fatalf("expected ErrInvalidEnvelope for bad version, got: %v", err)
	}

	// Corrupt ciphertext byte.
	badBody := append([]byte(nil), enc...)
	badBody[len(badBody)-1] ^= 0xff
	if _, err := backup.Decrypt(key, badBody); !errors.Is(err, backup.ErrInvalidEnvelope) {
		t.Fatalf("expected ErrInvalidEnvelope for tampered ciphertext, got: %v", err)
	}
}

func TestHotBackupRestoreAnd152FZTombstoneReplay(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "live.db")
	keyPath := filepath.Join(dir, "backup.key")
	backup1Path := filepath.Join(dir, "norisk-2026-12-01.nrbk")
	tombstonesPath := filepath.Join(dir, "norisk.tombstones.enc")

	// Seed live WAL database with 2 customers (one with unique PII + note + plan).
	db, err := storage.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	imp := ingest.NewImporter(db, ingest.Options{ControlPercent: 0, WindowDays: 30}, nil)
	csvData := strings.Join([]string{
		"account_id,service_id,display_name,email,phone,balance,plan_name,price,payment_term,status,expires_at,auto_prolong",
		"ext_ivan,svc_ivan,Иван Петров Тестовый,ivan.unique@example.test,+7 999 777 66 55,-500.00,СекретныйТарифИвана,1200.00,month,active,2026-12-03,false",
		"ext_anna,svc_anna,Анна Смирнова,anna@example.test,+7 999 111 22 33,1000.00,Cloud Pro,1500.00,month,active,2026-12-03,false",
	}, "\n") + "\n"
	res, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader:    strings.NewReader(csvData),
		Source:    domain.RunSourceCSV,
		AsOf:      time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		PriceUnit: domain.PriceUnitRub,
	})
	if err != nil || res.Status != domain.RunStatusCompleted {
		_ = db.Close()
		t.Fatalf("ImportCSV: res=%+v err=%v", res, err)
	}

	var ivanID, annaID int64
	if err := db.QueryRowContext(ctx, `SELECT id FROM accounts WHERE external_id = 'ext_ivan'`).Scan(&ivanID); err != nil {
		_ = db.Close()
		t.Fatalf("query ivanID: %v", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT id FROM accounts WHERE external_id = 'ext_anna'`).Scan(&annaID); err != nil {
		_ = db.Close()
		t.Fatalf("query annaID: %v", err)
	}

	// Add an action_log note for Ivan to verify it gets wiped on replay too.
	cohortSvc := cohort.NewService(db)
	if _, err := cohortSvc.RecordAction(ctx, cohort.ActionRequest{
		AccountID:  ivanID,
		OperatorID: "op1",
		Status:     domain.ActionStatusContacted,
		Note:       "СекретнаяЗаметкаИвана",
		ReasonTag:  domain.ReasonTagPrice,
	}); err != nil {
		_ = db.Close()
		t.Fatalf("RecordAction: %v", err)
	}

	// Take hot backup #1 while DB is open in WAL mode and BEFORE Ivan is erased.
	bRes1, err := backup.Backup(ctx, backup.BackupOptions{
		DBPath:            dbPath,
		OutPath:           backup1Path,
		KeyFile:           keyPath,
		InitKey:           true,
		TombstonesOutPath: tombstonesPath,
	})
	if err != nil {
		_ = db.Close()
		t.Fatalf("Backup 1: %v", err)
	}
	if !bRes1.KeyInitialized || !bRes1.IntegrityOK || bRes1.TombstonesCount != 0 {
		_ = db.Close()
		t.Fatalf("unexpected backup 1 result: %+v", bRes1)
	}

	// Now erase Ivan AFTER backup #1 (152-FZ).
	if err := cohortSvc.EraseAccount(ctx, ivanID); err != nil {
		_ = db.Close()
		t.Fatalf("EraseAccount: %v", err)
	}
	_ = db.Close()

	// Restore backup #1 onto the live DB path (--force required because live.db exists).
	// Without --force it must refuse.
	if _, err := backup.Restore(ctx, backup.RestoreOptions{
		InPath:  backup1Path,
		DBPath:  dbPath,
		KeyFile: keyPath,
	}); !errors.Is(err, backup.ErrTargetDBExists) {
		t.Fatalf("expected ErrTargetDBExists without --force, got: %v", err)
	}

	// Restore with --force (even without passing --tombstones, it reads erased_external_ids from live.db!).
	rRes, err := backup.Restore(ctx, backup.RestoreOptions{
		InPath:  backup1Path,
		DBPath:  dbPath,
		KeyFile: keyPath,
		Force:   true,
	})
	if err != nil {
		t.Fatalf("Restore with --force: %v", err)
	}
	if !rRes.IntegrityOK || rRes.ReplayedErasedAccounts != 1 || rRes.TombstonesTotal < 1 {
		t.Fatalf("unexpected restore result: %+v", rRes)
	}

	// Verify file permissions are 0600 and raw SQLite bytes contain ZERO PII of Ivan!
	info, err := os.Stat(dbPath)
	if err != nil {
		t.Fatalf("stat restored db: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("restored db perm = %o, want 0600", info.Mode().Perm())
	}
	rawDBBytes, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatalf("read raw restored db: %v", err)
	}
	for _, secret := range []string{
		"Иван Петров Тестовый",
		"ivan.unique@example.test",
		"+7 999 777 66 55",
		"СекретныйТарифИвана",
		"СекретнаяЗаметкаИвана",
		"ext_ivan",
		"svc_ivan",
	} {
		if bytes.Contains(rawDBBytes, []byte(secret)) {
			t.Fatalf("raw restored SQLite file still contains erased PII %q after VACUUM + wal_checkpoint(TRUNCATE)!", secret)
		}
	}

	// Verify DB state: Ivan erased, Anna intact.
	restoredDB, err := storage.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("open restored db: %v", err)
	}
	defer func() { _ = restoredDB.Close() }()

	var erasedAt, dispName, email, phone *string
	var extID string
	if err := restoredDB.QueryRowContext(ctx, `SELECT external_id, display_name, email, phone, erased_at FROM accounts WHERE id = ?`, ivanID).
		Scan(&extID, &dispName, &email, &phone, &erasedAt); err != nil {
		t.Fatalf("query Ivan after restore: %v", err)
	}
	if erasedAt == nil || dispName != nil || email != nil || phone != nil || !strings.HasPrefix(extID, "erased:") || len(extID) != len("erased:")+32 {
		t.Fatalf("Ivan was not properly re-erased: ext=%q erasedAt=%v name=%v email=%v phone=%v", extID, erasedAt, dispName, email, phone)
	}

	var annaName string
	if err := restoredDB.QueryRowContext(ctx, `SELECT display_name FROM accounts WHERE id = ?`, annaID).Scan(&annaName); err != nil {
		t.Fatalf("query Anna after restore: %v", err)
	}
	if annaName != "Анна Смирнова" {
		t.Fatalf("Anna display_name = %q, want Анна Смирнова", annaName)
	}
}

func TestTombstoneMergeAcrossDifferentSaltsAndFreshDBRestore(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "backup.key")
	tombPath := filepath.Join(dir, "all.tombstones.enc")

	// DB A: create and erase client "ext_legacy", export tombstones.
	dbAPath := filepath.Join(dir, "dbA.db")
	dbA, err := storage.Open(ctx, dbAPath)
	if err != nil {
		t.Fatalf("open dbA: %v", err)
	}
	impA := ingest.NewImporter(dbA, ingest.Options{}, nil)
	if _, err := impA.ImportCSV(ctx, ingest.ImportRequest{
		Reader: strings.NewReader("account_id,service_id,display_name,price,status,expires_at\next_legacy,svc_leg,Legacy User,100.00,active,2026-12-10\n"),
		AsOf:   time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("import dbA: %v", err)
	}
	if err := cohort.NewService(dbA).EraseAccount(ctx, 1); err != nil {
		t.Fatalf("erase in dbA: %v", err)
	}
	_ = dbA.Close()

	if _, err := backup.Backup(ctx, backup.BackupOptions{
		DBPath:            dbAPath,
		OutPath:           filepath.Join(dir, "bA.nrbk"),
		KeyFile:           keyPath,
		InitKey:           true,
		TombstonesOutPath: tombPath,
	}); err != nil {
		t.Fatalf("backup dbA: %v", err)
	}

	// DB B (different salt!): contains "ext_legacy" (not erased yet) and "ext_second" (erased in B).
	dbBPath := filepath.Join(dir, "dbB.db")
	dbB, err := storage.Open(ctx, dbBPath)
	if err != nil {
		t.Fatalf("open dbB: %v", err)
	}
	impB := ingest.NewImporter(dbB, ingest.Options{}, nil)
	if _, err := impB.ImportCSV(ctx, ingest.ImportRequest{
		Reader: strings.NewReader("account_id,service_id,display_name,price,status,expires_at\next_legacy,svc_leg,Legacy User,100.00,active,2026-12-10\next_second,svc_sec,Second User,200.00,active,2026-12-10\n"),
		AsOf:   time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("import dbB: %v", err)
	}
	if err := cohort.NewService(dbB).EraseAccount(ctx, 2); err != nil {
		t.Fatalf("erase in dbB: %v", err)
	}
	_ = dbB.Close()

	backupBPath := filepath.Join(dir, "bB.nrbk")
	bResB, err := backup.Backup(ctx, backup.BackupOptions{
		DBPath:            dbBPath,
		OutPath:           backupBPath,
		KeyFile:           keyPath,
		TombstonesOutPath: tombPath,
	})
	if err != nil {
		t.Fatalf("backup dbB: %v", err)
	}
	// Merged tombstones must have BOTH hashes (1 from dbA + 1 from dbB = 2).
	if bResB.TombstonesCount != 2 {
		t.Fatalf("expected merged TombstonesCount = 2, got %d", bResB.TombstonesCount)
	}

	// Restore dbB onto a brand new path using the merged tombstones file:
	// ext_legacy (hashed under dbA's salt!) MUST be caught via ExtraSalts and re-erased!
	freshDBPath := filepath.Join(dir, "fresh_restored.db")
	rRes, err := backup.Restore(ctx, backup.RestoreOptions{
		InPath:         backupBPath,
		DBPath:         freshDBPath,
		KeyFile:        keyPath,
		TombstonesPath: tombPath,
	})
	if err != nil {
		t.Fatalf("restore fresh: %v", err)
	}
	if rRes.ReplayedErasedAccounts != 1 {
		t.Fatalf("expected 1 replayed erased account (ext_legacy), got %d", rRes.ReplayedErasedAccounts)
	}

	rawFresh, _ := os.ReadFile(freshDBPath)
	if bytes.Contains(rawFresh, []byte("Legacy User")) || bytes.Contains(rawFresh, []byte("Second User")) {
		t.Fatal("fresh restored DB leaked erased PII")
	}
}

func TestRestorePreservesExtraSaltsAndBlocksFutureImportResurrection(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "backup.key")
	tombPath := filepath.Join(dir, "tombstones.enc")

	// 1. Create DB0 with salt S0 and NO client "ext_erased_later", take backup B0.
	db0Path := filepath.Join(dir, "db0.db")
	db0, err := storage.Open(ctx, db0Path)
	if err != nil {
		t.Fatalf("open db0: %v", err)
	}
	imp0 := ingest.NewImporter(db0, ingest.Options{}, nil)
	if _, err := imp0.ImportCSV(ctx, ingest.ImportRequest{
		Reader: strings.NewReader("account_id,service_id,display_name,price,status,expires_at\next_keep,svc_keep,Keep User,500.00,active,2026-12-10\n"),
		AsOf:   time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("import db0: %v", err)
	}
	_ = db0.Close()

	b0Path := filepath.Join(dir, "b0.nrbk")
	if _, err := backup.Backup(ctx, backup.BackupOptions{
		DBPath:  db0Path,
		OutPath: b0Path,
		KeyFile: keyPath,
		InitKey: true,
	}); err != nil {
		t.Fatalf("backup B0: %v", err)
	}

	// 2. Separate DB1 with distinct salt S1: import client C ("ext_erased_later"), erase C, export tombstones.
	db1Path := filepath.Join(dir, "db1.db")
	db1, err := storage.Open(ctx, db1Path)
	if err != nil {
		t.Fatalf("open db1: %v", err)
	}
	imp1 := ingest.NewImporter(db1, ingest.Options{}, nil)
	if _, err := imp1.ImportCSV(ctx, ingest.ImportRequest{
		Reader: strings.NewReader("account_id,service_id,display_name,price,status,expires_at\next_erased_later,svc_c,Client C,700.00,active,2026-12-10\n"),
		AsOf:   time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("import db1: %v", err)
	}
	if err := cohort.NewService(db1).EraseAccount(ctx, 1); err != nil {
		t.Fatalf("erase Client C in db1: %v", err)
	}
	_ = db1.Close()

	if _, err := backup.Backup(ctx, backup.BackupOptions{
		DBPath:            db1Path,
		OutPath:           filepath.Join(dir, "b1.nrbk"),
		KeyFile:           keyPath,
		TombstonesOutPath: tombPath,
	}); err != nil {
		t.Fatalf("backup db1 tombstones: %v", err)
	}

	// 3. Restore B0 (salt S0, client C was never in B0) with tombstones (salt S1, erased C).
	restoredPath := filepath.Join(dir, "restored.db")
	if _, err := backup.Restore(ctx, backup.RestoreOptions{
		InPath:         b0Path,
		DBPath:         restoredPath,
		KeyFile:        keyPath,
		TombstonesPath: tombPath,
	}); err != nil {
		t.Fatalf("restore B0 with S1 tombstones: %v", err)
	}

	// 4. Subsequent CSV import containing client C MUST NOT resurrect C!
	restoredDB, err := storage.Open(ctx, restoredPath)
	if err != nil {
		t.Fatalf("open restored DB: %v", err)
	}
	defer func() { _ = restoredDB.Close() }()

	impRestored := ingest.NewImporter(restoredDB, ingest.Options{}, nil)
	res, err := impRestored.ImportCSV(ctx, ingest.ImportRequest{
		Reader: strings.NewReader("account_id,service_id,display_name,price,status,expires_at\next_keep,svc_keep,Keep User,500.00,active,2026-12-10\next_erased_later,svc_c,Client C,700.00,active,2026-12-10\n"),
		AsOf:   time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("ImportCSV after restore: %v", err)
	}
	if res.AccountsTotal != 1 {
		t.Fatalf("AccountsTotal = %d, want 1 (erased client C must not resurrect)", res.AccountsTotal)
	}
	var cCount int
	if err := restoredDB.QueryRowContext(ctx, `SELECT COUNT(1) FROM accounts WHERE external_id = 'ext_erased_later'`).Scan(&cCount); err != nil {
		t.Fatalf("query accounts: %v", err)
	}
	if cCount != 0 {
		t.Fatalf("found resurrected client C (%d rows), want 0", cCount)
	}
}

func TestBackupRetentionDoesNotDeleteTombstonesOrFreshBackups(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "src.db")
	keyPath := filepath.Join(dir, "backup.key")
	tombPath := filepath.Join(dir, "norisk-2026-12-01.tombstones.nrbk")

	db, err := storage.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	_ = db.Close()

	// Create old backup (15 days old), fresh backup (2 days old), unrelated file, and old tombstones file.
	oldBackup := filepath.Join(dir, "norisk-2026-11-01.nrbk")
	freshBackup := filepath.Join(dir, "norisk-2026-11-29.nrbk")
	unrelated := filepath.Join(dir, "other-2026-11-01.nrbk")
	for _, p := range []string{oldBackup, freshBackup, unrelated, tombPath} {
		if err := os.WriteFile(p, []byte("dummy"), 0o600); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}

	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	oldTime := now.Add(-15 * 24 * time.Hour)
	freshTime := now.Add(-2 * 24 * time.Hour)
	_ = os.Chtimes(oldBackup, oldTime, oldTime)
	_ = os.Chtimes(unrelated, oldTime, oldTime)
	_ = os.Chtimes(tombPath, oldTime, oldTime)
	_ = os.Chtimes(freshBackup, freshTime, freshTime)

	// Re-encrypt valid tombstones before running Backup with retention=7 (since Backup merges existing tombstones).
	key, err := backup.InitKey(keyPath)
	if err != nil {
		t.Fatalf("InitKey: %v", err)
	}
	encEmptyTomb, err := backup.Encrypt(key, []byte(`{"version":1,"pii_hash_salt":"","hashes":[]}`))
	if err != nil {
		t.Fatalf("encrypt empty tombstones: %v", err)
	}
	if err := os.WriteFile(tombPath, encEmptyTomb, 0o600); err != nil {
		t.Fatalf("write tombstones: %v", err)
	}
	_ = os.Chtimes(tombPath, oldTime, oldTime)

	bRes, err := backup.Backup(ctx, backup.BackupOptions{
		DBPath:            dbPath,
		OutPath:           filepath.Join(dir, "norisk-2026-12-01.nrbk"),
		KeyFile:           keyPath,
		TombstonesOutPath: tombPath,
		RetentionDays:     7,
		Now:               func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("Backup with retention: %v", err)
	}
	if bRes.PrunedBackups != 1 {
		t.Fatalf("PrunedBackups = %d, want 1", bRes.PrunedBackups)
	}
	if _, err := os.Stat(oldBackup); !os.IsNotExist(err) {
		t.Fatalf("expected oldBackup to be deleted")
	}
	for _, mustExist := range []string{freshBackup, unrelated, tombPath} {
		if _, err := os.Stat(mustExist); err != nil {
			t.Fatalf("expected %s to remain: %v", mustExist, err)
		}
	}
}
