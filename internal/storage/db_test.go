package storage

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOpenFileDBPragmasSchemaAndIdempotency(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "nested", "norisk.db")

	db, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open(%q) failed: %v", dbPath, err)
	}
	defer func() { _ = db.Close() }()

	// Verify WAL mode is active on the connection.
	var journalMode string
	if err := db.QueryRowContext(ctx, "PRAGMA journal_mode;").Scan(&journalMode); err != nil {
		t.Fatalf("query journal_mode: %v", err)
	}
	if !strings.EqualFold(journalMode, "wal") {
		t.Fatalf("PRAGMA journal_mode = %q, want wal", journalMode)
	}

	// Verify foreign_keys=1 is active on the connection.
	var fk int
	if err := db.QueryRowContext(ctx, "PRAGMA foreign_keys;").Scan(&fk); err != nil {
		t.Fatalf("query foreign_keys: %v", err)
	}
	if fk != 1 {
		t.Fatalf("PRAGMA foreign_keys = %d, want 1", fk)
	}

	// Verify busy_timeout=5000.
	var busyTimeout int
	if err := db.QueryRowContext(ctx, "PRAGMA busy_timeout;").Scan(&busyTimeout); err != nil {
		t.Fatalf("query busy_timeout: %v", err)
	}
	if busyTimeout != 5000 {
		t.Fatalf("PRAGMA busy_timeout = %d, want 5000", busyTimeout)
	}

	// Verify secure_delete=1 (152-FZ physical overwrite of deleted/updated PII pages).
	var secureDelete int
	if err := db.QueryRowContext(ctx, "PRAGMA secure_delete;").Scan(&secureDelete); err != nil {
		t.Fatalf("query secure_delete: %v", err)
	}
	if secureDelete != 1 {
		t.Fatalf("PRAGMA secure_delete = %d, want 1", secureDelete)
	}

	// Verify user_version=5 per docs/schema.sql.
	var userVersion int
	if err := db.QueryRowContext(ctx, "PRAGMA user_version;").Scan(&userVersion); err != nil {
		t.Fatalf("query user_version: %v", err)
	}
	if userVersion != 5 {
		t.Fatalf("PRAGMA user_version = %d, want 5", userVersion)
	}

	// Verify all domain/meta tables + schema_migrations exist.
	expectedTables := []string{
		"score_runs",
		"accounts",
		"services",
		"work_assignments",
		"action_logs",
		"service_events",
		"app_meta",
		"users",
		"audit_log",
		"erased_external_ids",
		"account_cohorts",
		"schema_migrations",
	}
	for _, tbl := range expectedTables {
		var name string
		err := db.QueryRowContext(ctx, "SELECT name FROM sqlite_master WHERE type='table' AND name=?", tbl).Scan(&name)
		if err != nil {
			t.Fatalf("expected table %q to exist: %v", tbl, err)
		}
	}

	// Verify accounts.erased_at exists and is nullable (152-FZ requirement in docs/schema.sql).
	rows, err := db.QueryContext(ctx, "PRAGMA table_info(accounts);")
	if err != nil {
		t.Fatalf("table_info(accounts): %v", err)
	}
	defer func() { _ = rows.Close() }()

	foundErasedAt := false
	for rows.Next() {
		var (
			cid      int
			name     string
			colType  string
			notNull  int
			dfltVal  any
			pk       int
		)
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dfltVal, &pk); err != nil {
			t.Fatalf("scan table_info: %v", err)
		}
		if name == "erased_at" {
			foundErasedAt = true
			if notNull != 0 {
				t.Fatalf("accounts.erased_at must be nullable, got notnull=%d", notNull)
			}
		}
	}
	if !foundErasedAt {
		t.Fatal("accounts.erased_at column not found")
	}

	// Verify FK enforcement actually rejects orphan rows.
	_, err = db.ExecContext(ctx, `
		INSERT INTO services (account_id, external_id, plan_name, price_minor, payment_term, status, expires_at, last_run_id)
		VALUES (999999, 'srv_orphan', 'VPS', 10000, 'month', 'active', '2026-12-31T00:00:00Z', 999999);
	`)
	if err == nil {
		t.Fatal("expected foreign key constraint error when inserting orphan service, got nil")
	}

	// Verify idempotency of repeated Migrate calls.
	if err := Migrate(ctx, db); err != nil {
		t.Fatalf("second Migrate() call failed: %v", err)
	}
	var migCount int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(1) FROM schema_migrations WHERE version = 5").Scan(&migCount); err != nil {
		t.Fatalf("count schema_migrations: %v", err)
	}
	if migCount != 1 {
		t.Fatalf("schema_migrations count for version 5 = %d, want 1", migCount)
	}

	// Close and re-open existing file DB to confirm persistence and idempotency.
	if err := db.Close(); err != nil {
		t.Fatalf("close db: %v", err)
	}
	db2, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("re-open db failed: %v", err)
	}
	defer func() { _ = db2.Close() }()

	if err := db2.QueryRowContext(ctx, "PRAGMA foreign_keys;").Scan(&fk); err != nil || fk != 1 {
		t.Fatalf("after reopen PRAGMA foreign_keys = %d (err=%v), want 1", fk, err)
	}
	if err := db2.QueryRowContext(ctx, "PRAGMA secure_delete;").Scan(&secureDelete); err != nil || secureDelete != 1 {
		t.Fatalf("after reopen PRAGMA secure_delete = %d (err=%v), want 1", secureDelete, err)
	}

	// Verify pii_hash_salt is 32-byte hex (64 chars) and persisted across reopen.
	var salt1, salt2 string
	if err := db2.QueryRowContext(ctx, `SELECT value FROM app_meta WHERE key = ?`, MetaKeyPIIHashSalt).Scan(&salt1); err != nil {
		t.Fatalf("query pii_hash_salt: %v", err)
	}
	if len(salt1) != 64 {
		t.Fatalf("expected 64-char hex pii_hash_salt, got len=%d", len(salt1))
	}
	if err := Migrate(ctx, db2); err != nil {
		t.Fatalf("repeat Migrate after reopen failed: %v", err)
	}
	if err := db2.QueryRowContext(ctx, `SELECT value FROM app_meta WHERE key = ?`, MetaKeyPIIHashSalt).Scan(&salt2); err != nil {
		t.Fatalf("re-query pii_hash_salt: %v", err)
	}
	if salt1 != salt2 {
		t.Fatalf("pii_hash_salt changed across idempotent Migrate calls")
	}
}

func TestBeginImmediate_AcquiresWriteLockImmediately(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "locktest.db")

	db1, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open db1: %v", err)
	}
	defer func() { _ = db1.Close() }()

	// Open a second connection with busy_timeout=0 so a held write lock fails immediately with SQLITE_BUSY.
	db2, err := sql.Open("sqlite", dbPath+"?_pragma=busy_timeout(0)&_txlock=immediate")
	if err != nil {
		t.Fatalf("open db2: %v", err)
	}
	defer func() { _ = db2.Close() }()

	tx1, err := BeginImmediate(ctx, db1)
	if err != nil {
		t.Fatalf("BeginImmediate on db1: %v", err)
	}
	defer func() { _ = tx1.Rollback() }()

	// Without executing any INSERT/UPDATE on tx1, db2 must fail to start a write tx immediately.
	tx2, err := BeginImmediate(ctx, db2)
	if err == nil {
		_ = tx2.Rollback()
		t.Fatal("expected SQLITE_BUSY on concurrent BeginImmediate, but second writer succeeded")
	}
}

func TestOpenInMemory(t *testing.T) {
	ctx := context.Background()
	db, err := OpenInMemory(ctx)
	if err != nil {
		t.Fatalf("OpenInMemory failed: %v", err)
	}
	defer func() { _ = db.Close() }()

	var fk int
	if err := db.QueryRowContext(ctx, "PRAGMA foreign_keys;").Scan(&fk); err != nil || fk != 1 {
		t.Fatalf("in-memory PRAGMA foreign_keys = %d (err=%v), want 1", fk, err)
	}
	var secureDelete int
	if err := db.QueryRowContext(ctx, "PRAGMA secure_delete;").Scan(&secureDelete); err != nil || secureDelete != 1 {
		t.Fatalf("in-memory PRAGMA secure_delete = %d (err=%v), want 1", secureDelete, err)
	}

	if err := Migrate(ctx, db); err != nil {
		t.Fatalf("repeat Migrate on in-memory DB failed: %v", err)
	}
}

func TestEmbeddedSchemaMatchesDocsSchema(t *testing.T) {
	docsSchema, err := os.ReadFile(filepath.Join("..", "..", "docs", "schema.sql"))
	if err != nil {
		t.Fatalf("read docs/schema.sql: %v", err)
	}
	if string(docsSchema) != schemaSQL {
		t.Fatal("internal/storage/schema.sql has drifted from docs/schema.sql")
	}
}

func TestMigratePreExistingV1DBCreatesAppSettingsAndPreservesData(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "legacy-v1.db")

	// Simulate an older v1 DB that has schema_migrations(version=1), PRAGMA user_version=1,
	// core tables with existing data, and NO app_settings / product_events / feedback_entries tables.
	rawDB, err := sql.Open("sqlite", dbPath+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatalf("open legacy db: %v", err)
	}
	_, err = rawDB.ExecContext(ctx, `
		PRAGMA user_version = 1;
		CREATE TABLE schema_migrations (
			version    INTEGER PRIMARY KEY,
			applied_at TEXT    NOT NULL
		);
		INSERT INTO schema_migrations (version, applied_at) VALUES (1, '2026-12-01T00:00:00Z');
		CREATE TABLE score_runs (
			id             INTEGER PRIMARY KEY AUTOINCREMENT,
			source         TEXT    NOT NULL,
			as_of          TEXT    NOT NULL,
			status         TEXT    NOT NULL,
			accounts_total INTEGER NOT NULL DEFAULT 0,
			scored_count   INTEGER NOT NULL DEFAULT 0,
			no_score_count INTEGER NOT NULL DEFAULT 0,
			note           TEXT    NOT NULL DEFAULT '',
			created_at     TEXT    NOT NULL
		);
		INSERT INTO score_runs (source, as_of, status, accounts_total, scored_count, no_score_count, note, created_at)
		VALUES ('csv', '2026-12-01T00:00:00Z', 'completed', 5, 4, 1, 'legacy run', '2026-12-01T00:00:00Z');
		CREATE TABLE accounts (
			id                  INTEGER PRIMARY KEY AUTOINCREMENT,
			external_id         TEXT    NOT NULL UNIQUE,
			display_name        TEXT,
			email               TEXT,
			balance_minor       INTEGER,
			currency            TEXT    NOT NULL DEFAULT 'RUB',
			score_status        TEXT    NOT NULL,
			risk_score          INTEGER,
			expected_loss_minor INTEGER,
			risk_reason         TEXT    NOT NULL DEFAULT '',
			last_run_id         INTEGER NOT NULL REFERENCES score_runs(id),
			updated_at          TEXT    NOT NULL,
			erased_at           TEXT
		);
		INSERT INTO accounts (external_id, display_name, score_status, risk_score, expected_loss_minor, last_run_id, updated_at)
		VALUES ('acc_legacy', 'Legacy Client', 'scored', 80, 100000, 1, '2026-12-01T00:00:00Z');
	`)
	if err != nil {
		_ = rawDB.Close()
		t.Fatalf("seed legacy v1 db: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close legacy db: %v", err)
	}

	db, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open(legacy v1 db) failed: %v", err)
	}
	defer func() { _ = db.Close() }()

	// Verify app_settings and other v1 extension tables were created.
	for _, tbl := range []string{"app_settings", "app_meta", "erased_external_ids", "product_events", "feedback_entries"} {
		var name string
		if err := db.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type='table' AND name=?`, tbl).Scan(&name); err != nil {
			t.Fatalf("expected migrated table %q to exist: %v", tbl, err)
		}
	}

	// Verify pre-existing data in score_runs and accounts is preserved.
	var note string
	if err := db.QueryRowContext(ctx, `SELECT note FROM score_runs WHERE id = 1`).Scan(&note); err != nil || note != "legacy run" {
		t.Fatalf("legacy score_runs lost or modified: note=%q err=%v", note, err)
	}
	var extID string
	if err := db.QueryRowContext(ctx, `SELECT external_id FROM accounts WHERE external_id = 'acc_legacy'`).Scan(&extID); err != nil {
		t.Fatalf("legacy account lost: %v", err)
	}
}

func TestSettingsAndControlPercentCRUDValidation(t *testing.T) {
	ctx := context.Background()
	db, err := OpenInMemory(ctx)
	if err != nil {
		t.Fatalf("OpenInMemory: %v", err)
	}
	defer func() { _ = db.Close() }()

	// Missing key returns ("", false, nil) and fallback for GetControlPercent.
	val, ok, err := GetSetting(ctx, db, "missing_key")
	if err != nil || ok || val != "" {
		t.Fatalf("GetSetting(missing) = (%q, %v, %v), want (\"\", false, nil)", val, ok, err)
	}
	pct, err := GetControlPercent(ctx, db, 25)
	if err != nil || pct != 25 {
		t.Fatalf("GetControlPercent(unset, fallback=25) = (%d, %v), want (25, nil)", pct, err)
	}

	// SetSetting + GetSetting upsert.
	if err := SetSetting(ctx, db, "custom_key", "v1"); err != nil {
		t.Fatalf("SetSetting v1: %v", err)
	}
	if err := SetSetting(ctx, db, "custom_key", "v2"); err != nil {
		t.Fatalf("SetSetting v2: %v", err)
	}
	val, ok, err = GetSetting(ctx, db, "custom_key")
	if err != nil || !ok || val != "v2" {
		t.Fatalf("GetSetting(custom_key) = (%q, %v, %v), want (\"v2\", true, nil)", val, ok, err)
	}

	// SetControlPercent rejects < 0 and > 50, accepts 0..50.
	for _, invalid := range []int{-1, -100, 51, 99} {
		if err := SetControlPercent(ctx, db, invalid); err == nil {
			t.Errorf("SetControlPercent(%d) succeeded, want validation error", invalid)
		}
	}
	for _, valid := range []int{0, 20, 50} {
		if err := SetControlPercent(ctx, db, valid); err != nil {
			t.Fatalf("SetControlPercent(%d): %v", valid, err)
		}
		got, err := GetControlPercent(ctx, db, 30)
		if err != nil || got != valid {
			t.Fatalf("GetControlPercent after SetControlPercent(%d) = (%d, %v), want (%d, nil)", valid, got, err, valid)
		}
	}

	// Out-of-range or non-numeric values directly in DB return fallback safely.
	for _, badRaw := range []string{"abc", "-5", "75", ""} {
		if err := SetSetting(ctx, db, SettingKeyControlPercent, badRaw); err != nil {
			t.Fatalf("SetSetting(%q): %v", badRaw, err)
		}
		got, err := GetControlPercent(ctx, db, 30)
		if err != nil || got != 30 {
			t.Fatalf("GetControlPercent(raw=%q, fallback=30) = (%d, %v), want (30, nil)", badRaw, got, err)
		}
	}
}

func TestOpenFileDBSetsSynchronousNormalAndTempStoreMemory(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "pragmas.db")

	check := func(db *sql.DB, phase string) {
		t.Helper()
		var syncMode int
		if err := db.QueryRowContext(ctx, "PRAGMA synchronous;").Scan(&syncMode); err != nil {
			t.Fatalf("%s: query PRAGMA synchronous: %v", phase, err)
		}
		// SQLite synchronous levels: 0=OFF, 1=NORMAL, 2=FULL, 3=EXTRA.
		if syncMode != 1 {
			t.Fatalf("%s: PRAGMA synchronous = %d, want 1 (NORMAL)", phase, syncMode)
		}

		var tempStore int
		if err := db.QueryRowContext(ctx, "PRAGMA temp_store;").Scan(&tempStore); err != nil {
			t.Fatalf("%s: query PRAGMA temp_store: %v", phase, err)
		}
		// SQLite temp_store levels: 0=DEFAULT, 1=FILE, 2=MEMORY.
		if tempStore != 2 {
			t.Fatalf("%s: PRAGMA temp_store = %d, want 2 (MEMORY)", phase, tempStore)
		}
	}

	db, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open(%q) failed: %v", dbPath, err)
	}
	check(db, "initial open")
	if err := db.Close(); err != nil {
		t.Fatalf("close db: %v", err)
	}

	db2, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("re-open(%q) failed: %v", dbPath, err)
	}
	defer func() { _ = db2.Close() }()
	check(db2, "reopen")
}

func TestMigrateV1ToV2PreservesDataAndBackfillsStickyCohorts(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "v1.db")

	rawDB, err := sql.Open("sqlite", dbPath+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatalf("open raw v1 db: %v", err)
	}
	v1DDL := `
		CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL);
		CREATE TABLE score_runs (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			source TEXT NOT NULL CHECK (source IN ('csv', 'demo', 'billmanager')),
			as_of TEXT NOT NULL,
			status TEXT NOT NULL CHECK (status IN ('completed', 'rejected', 'awaiting_confirm')),
			accounts_total INTEGER NOT NULL DEFAULT 0,
			scored_count INTEGER NOT NULL DEFAULT 0,
			no_score_count INTEGER NOT NULL DEFAULT 0,
			note TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL
		);
		CREATE TABLE accounts (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			external_id TEXT NOT NULL UNIQUE,
			display_name TEXT,
			email TEXT,
			balance_minor INTEGER,
			currency TEXT NOT NULL DEFAULT 'RUB',
			score_status TEXT NOT NULL DEFAULT 'no_score',
			risk_score INTEGER,
			expected_loss_minor INTEGER,
			risk_reason TEXT NOT NULL DEFAULT '',
			last_run_id INTEGER NOT NULL REFERENCES score_runs(id),
			updated_at TEXT NOT NULL,
			erased_at TEXT
		);
		CREATE TABLE services (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			account_id INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
			external_id TEXT NOT NULL UNIQUE,
			plan_name TEXT NOT NULL DEFAULT '',
			price_minor INTEGER NOT NULL,
			payment_term TEXT NOT NULL DEFAULT 'month',
			status TEXT NOT NULL,
			created_at TEXT,
			expires_at TEXT NOT NULL,
			auto_prolong INTEGER,
			last_run_id INTEGER NOT NULL REFERENCES score_runs(id)
		);
		CREATE TABLE work_assignments (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			account_id INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
			assigned_run_id INTEGER NOT NULL REFERENCES score_runs(id),
			cohort TEXT NOT NULL CHECK (cohort IN ('work', 'control', 'vip_work')),
			loss_bucket TEXT NOT NULL,
			window_start_at TEXT NOT NULL,
			window_end_at TEXT NOT NULL,
			initial_score INTEGER NOT NULL,
			expected_loss_minor INTEGER NOT NULL,
			is_active INTEGER NOT NULL DEFAULT 1
		);
		CREATE TABLE action_logs (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			account_id INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
			assignment_id INTEGER NOT NULL REFERENCES work_assignments(id) ON DELETE CASCADE,
			operator_id TEXT NOT NULL,
			status TEXT NOT NULL,
			score_at_action INTEGER NOT NULL,
			note TEXT,
			created_at TEXT NOT NULL
		);
		INSERT INTO schema_migrations (version, applied_at) VALUES (1, '2026-12-01T00:00:00Z');
		INSERT INTO score_runs (source, as_of, status, accounts_total, scored_count, no_score_count, note, created_at)
			VALUES ('csv', '2026-12-01T00:00:00Z', 'completed', 2, 2, 0, '', '2026-12-01T00:00:00Z');
		INSERT INTO accounts (external_id, display_name, score_status, risk_score, expected_loss_minor, last_run_id, updated_at)
			VALUES ('acc_w', 'Work Client', 'scored', 80, 100000, 1, '2026-12-01T00:00:00Z');
		INSERT INTO accounts (external_id, display_name, score_status, risk_score, expected_loss_minor, last_run_id, updated_at)
			VALUES ('acc_c', 'Control Client', 'scored', 75, 90000, 1, '2026-12-01T00:00:00Z');
		INSERT INTO work_assignments (account_id, assigned_run_id, cohort, loss_bucket, window_start_at, window_end_at, initial_score, expected_loss_minor, is_active)
			VALUES (1, 1, 'work', 'mid', '2026-12-01T00:00:00Z', '2026-12-31T00:00:00Z', 80, 100000, 1);
		INSERT INTO work_assignments (account_id, assigned_run_id, cohort, loss_bucket, window_start_at, window_end_at, initial_score, expected_loss_minor, is_active)
			VALUES (2, 1, 'control', 'low', '2026-12-01T00:00:00Z', '2026-12-31T00:00:00Z', 75, 90000, 1);
		PRAGMA user_version = 1;
	`
	if _, err := rawDB.ExecContext(ctx, v1DDL); err != nil {
		t.Fatalf("seed v1 db: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close raw v1 db: %v", err)
	}

	db, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open v1 db for migration failed: %v", err)
	}
	defer func() { _ = db.Close() }()

	var userVersion int
	if err := db.QueryRowContext(ctx, `PRAGMA user_version;`).Scan(&userVersion); err != nil {
		t.Fatalf("query user_version: %v", err)
	}
	if userVersion != 5 {
		t.Fatalf("user_version = %d, want 5", userVersion)
	}

	// Verify v3 columns & indexes were created during v1 -> v2 -> v3 upgrade.
	for _, colCheck := range []struct {
		table  string
		column string
	}{
		{"accounts", "top_factors_json"},
		{"services", "service_score"},
		{"services", "expected_loss_minor"},
		{"services", "factors_json"},
	} {
		tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			t.Fatalf("begin read tx: %v", err)
		}
		exists, err := columnExistsTx(ctx, tx, colCheck.table, colCheck.column)
		_ = tx.Rollback()
		if err != nil || !exists {
			t.Fatalf("expected %s.%s after v1->v2->v3 migration (exists=%v, err=%v)", colCheck.table, colCheck.column, exists, err)
		}
	}
	for _, idxName := range []string{
		"ix_action_logs_account_time",
		"ix_work_assignments_window_cohort",
	} {
		var name string
		if err := db.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type='index' AND name=?`, idxName).Scan(&name); err != nil {
			t.Fatalf("expected index %q after v1->v2->v3 migration: %v", idxName, err)
		}
	}

	// Verify sticky cohorts were backfilled.
	var cohort1, cohort2 string
	if err := db.QueryRowContext(ctx, `SELECT cohort FROM account_cohorts WHERE account_id = 1`).Scan(&cohort1); err != nil {
		t.Fatalf("query account_cohorts[1]: %v", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT cohort FROM account_cohorts WHERE account_id = 2`).Scan(&cohort2); err != nil {
		t.Fatalf("query account_cohorts[2]: %v", err)
	}
	if cohort1 != "work" || cohort2 != "control" {
		t.Fatalf("backfilled sticky cohorts = (%q, %q), want (work, control)", cohort1, cohort2)
	}

	// Re-open must be idempotent.
	if err := db.Close(); err != nil {
		t.Fatalf("close migrated db: %v", err)
	}
	db2, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("re-open migrated v2 db failed: %v", err)
	}
	defer func() { _ = db2.Close() }()

	var limitedMode int
	if err := db2.QueryRowContext(ctx, `SELECT limited_data_mode FROM score_runs WHERE id = 1`).Scan(&limitedMode); err != nil {
		t.Fatalf("query score_runs.limited_data_mode: %v", err)
	}
	if limitedMode != 0 {
		t.Fatalf("limited_data_mode = %d, want 0", limitedMode)
	}
}

func TestMigrateV2ToV3IdempotentWithPreexistingColumns(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "v2.db")

	rawDB, err := sql.Open("sqlite", dbPath+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatalf("open raw v2 db: %v", err)
	}
	v2DDL := `
		CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL);
		CREATE TABLE score_runs (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			source TEXT NOT NULL,
			as_of TEXT NOT NULL,
			status TEXT NOT NULL,
			accounts_total INTEGER NOT NULL DEFAULT 0,
			scored_count INTEGER NOT NULL DEFAULT 0,
			no_score_count INTEGER NOT NULL DEFAULT 0,
			note TEXT NOT NULL DEFAULT '',
			limited_data_mode INTEGER NOT NULL DEFAULT 0,
			created_at TEXT NOT NULL
		);
		CREATE TABLE accounts (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			external_id TEXT NOT NULL UNIQUE,
			display_name TEXT,
			email TEXT,
			phone TEXT,
			balance_minor INTEGER,
			currency TEXT NOT NULL DEFAULT 'RUB',
			score_status TEXT NOT NULL DEFAULT 'no_score',
			risk_score INTEGER,
			expected_loss_minor INTEGER,
			nearest_payment_minor INTEGER,
			risk_reason TEXT NOT NULL DEFAULT '',
			last_run_id INTEGER NOT NULL REFERENCES score_runs(id),
			updated_at TEXT NOT NULL,
			erased_at TEXT
		);
		CREATE TABLE services (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			account_id INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
			external_id TEXT NOT NULL UNIQUE,
			plan_name TEXT NOT NULL DEFAULT '',
			price_minor INTEGER NOT NULL,
			payment_term TEXT NOT NULL DEFAULT 'month',
			status TEXT NOT NULL,
			created_at TEXT,
			expires_at TEXT NOT NULL,
			auto_prolong INTEGER,
			last_run_id INTEGER NOT NULL REFERENCES score_runs(id)
		);
		CREATE TABLE work_assignments (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			account_id INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
			assigned_run_id INTEGER NOT NULL REFERENCES score_runs(id),
			cohort TEXT NOT NULL,
			loss_bucket TEXT NOT NULL,
			window_start_at TEXT NOT NULL,
			window_end_at TEXT NOT NULL,
			initial_score INTEGER NOT NULL,
			expected_loss_minor INTEGER NOT NULL,
			is_active INTEGER NOT NULL DEFAULT 1
		);
		CREATE TABLE action_logs (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			account_id INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
			assignment_id INTEGER NOT NULL REFERENCES work_assignments(id) ON DELETE CASCADE,
			operator_id TEXT NOT NULL,
			status TEXT NOT NULL,
			score_at_action INTEGER NOT NULL,
			note TEXT,
			reason_tag TEXT,
			created_at TEXT NOT NULL
		);
		CREATE TABLE service_events (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			service_id INTEGER NOT NULL REFERENCES services(id) ON DELETE CASCADE,
			account_id INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
			score_run_id INTEGER NOT NULL REFERENCES score_runs(id),
			assignment_id INTEGER REFERENCES work_assignments(id) ON DELETE SET NULL,
			event_type TEXT NOT NULL,
			cohort TEXT NOT NULL,
			contact_status TEXT NOT NULL,
			amount_minor INTEGER NOT NULL,
			prev_expires_at TEXT NOT NULL,
			new_expires_at TEXT,
			detected_at TEXT NOT NULL
		);
		CREATE TABLE account_cohorts (
			account_id INTEGER PRIMARY KEY REFERENCES accounts(id) ON DELETE CASCADE,
			cohort TEXT NOT NULL,
			assigned_at TEXT NOT NULL
		);
		-- Pre-create one column to prove idempotency.
		ALTER TABLE services ADD COLUMN service_score INTEGER;
		INSERT INTO schema_migrations (version, applied_at) VALUES (2, '2026-12-01T00:00:00Z');
		INSERT INTO score_runs (source, as_of, status, accounts_total, scored_count, no_score_count, note, created_at)
			VALUES ('csv', '2026-12-01T00:00:00Z', 'completed', 1, 1, 0, '', '2026-12-01T00:00:00Z');
		INSERT INTO accounts (external_id, score_status, risk_score, expected_loss_minor, last_run_id, updated_at)
			VALUES ('acc_v2', 'scored', 75, 100000, 1, '2026-12-01T00:00:00Z');
		PRAGMA user_version = 2;
	`
	if _, err := rawDB.ExecContext(ctx, v2DDL); err != nil {
		t.Fatalf("seed v2 db: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close v2 db: %v", err)
	}

	db, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open(v2 db) failed: %v", err)
	}
	defer func() { _ = db.Close() }()

	var uv int
	if err := db.QueryRowContext(ctx, `PRAGMA user_version;`).Scan(&uv); err != nil || uv != 5 {
		t.Fatalf("user_version = %d (err=%v), want 5", uv, err)
	}
	// Repeat Migrate idempotently.
	if err := Migrate(ctx, db); err != nil {
		t.Fatalf("repeat Migrate failed: %v", err)
	}
	var ext string
	if err := db.QueryRowContext(ctx, `SELECT external_id FROM accounts WHERE external_id = 'acc_v2'`).Scan(&ext); err != nil {
		t.Fatalf("v2 account missing after migration: %v", err)
	}
	for _, idxName := range []string{
		"ix_service_events_assignment_type",
		"ix_action_logs_account_time",
		"ix_work_assignments_window_cohort",
	} {
		var name string
		if err := db.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type='index' AND name=?`, idxName).Scan(&name); err != nil {
			t.Fatalf("expected index %q after v2->v3 migration: %v", idxName, err)
		}
	}
	for _, colCheck := range []struct {
		table  string
		column string
	}{
		{"accounts", "top_factors_json"},
		{"services", "service_score"},
		{"services", "expected_loss_minor"},
		{"services", "factors_json"},
	} {
		tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			t.Fatalf("begin read tx: %v", err)
		}
		exists, err := columnExistsTx(ctx, tx, colCheck.table, colCheck.column)
		_ = tx.Rollback()
		if err != nil || !exists {
			t.Fatalf("expected %s.%s after v2->v3 migration (exists=%v, err=%v)", colCheck.table, colCheck.column, exists, err)
		}
	}
}

func TestMigrateV4ToV5IdempotentAndPreservesFeedback(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "v4.db")

	rawDB, err := sql.Open("sqlite", dbPath+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatalf("open raw v4 db: %v", err)
	}
	v4DDL := `
		CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL);
		CREATE TABLE feedback_entries (
			id              INTEGER PRIMARY KEY AUTOINCREMENT,
			role_or_contact TEXT    NOT NULL DEFAULT '',
			message         TEXT    NOT NULL CHECK (length(trim(message)) > 0 AND length(message) <= 2000),
			source_page     TEXT    NOT NULL DEFAULT '',
			created_at      TEXT    NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now'))
		);
		INSERT INTO schema_migrations (version, applied_at) VALUES (4, '2026-12-20T00:00:00Z');
		INSERT INTO feedback_entries (role_or_contact, message, source_page, created_at)
			VALUES ('CTO legacy', 'Сохранённое обращение из v4', 'landing', '2026-12-20T10:00:00Z');
		PRAGMA user_version = 4;
	`
	if _, err := rawDB.ExecContext(ctx, v4DDL); err != nil {
		_ = rawDB.Close()
		t.Fatalf("seed v4 db: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close raw v4 db: %v", err)
	}

	db, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open(v4 db): %v", err)
	}
	defer func() { _ = db.Close() }()

	var uv int
	if err := db.QueryRowContext(ctx, `PRAGMA user_version;`).Scan(&uv); err != nil || uv != 5 {
		t.Fatalf("user_version = %d (err=%v), want 5", uv, err)
	}

	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatalf("begin read tx: %v", err)
	}
	for _, col := range []string{"consent_accepted_at", "consent_version"} {
		exists, colErr := columnExistsTx(ctx, tx, "feedback_entries", col)
		if colErr != nil || !exists {
			_ = tx.Rollback()
			t.Fatalf("expected feedback_entries.%s after v4->v5 migration (exists=%v, err=%v)", col, exists, colErr)
		}
	}
	_ = tx.Rollback()

	var role, msg, src, consentAt, consentVer string
	if err := db.QueryRowContext(ctx, `
		SELECT role_or_contact, message, source_page, consent_accepted_at, consent_version
		FROM feedback_entries WHERE id = 1
	`).Scan(&role, &msg, &src, &consentAt, &consentVer); err != nil {
		t.Fatalf("query migrated feedback_entries row: %v", err)
	}
	if role != "CTO legacy" || msg != "Сохранённое обращение из v4" || src != "landing" || consentAt != "" || consentVer != "" {
		t.Fatalf("unexpected migrated feedback row: role=%q msg=%q src=%q consentAt=%q consentVer=%q", role, msg, src, consentAt, consentVer)
	}

	// Idempotent repeat Migrate must succeed and keep version 5 recorded once.
	if err := Migrate(ctx, db); err != nil {
		t.Fatalf("repeat Migrate failed: %v", err)
	}
	var migCount int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(1) FROM schema_migrations WHERE version = 5`).Scan(&migCount); err != nil {
		t.Fatalf("count schema_migrations v5: %v", err)
	}
	if migCount != 1 {
		t.Fatalf("schema_migrations count for version 5 = %d, want 1", migCount)
	}
}
