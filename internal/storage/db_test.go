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

	// Verify user_version=1 per docs/schema.sql.
	var userVersion int
	if err := db.QueryRowContext(ctx, "PRAGMA user_version;").Scan(&userVersion); err != nil {
		t.Fatalf("query user_version: %v", err)
	}
	if userVersion != 1 {
		t.Fatalf("PRAGMA user_version = %d, want 1", userVersion)
	}

	// Verify all 8 domain/meta tables + schema_migrations exist.
	expectedTables := []string{
		"score_runs",
		"accounts",
		"services",
		"work_assignments",
		"action_logs",
		"service_events",
		"app_meta",
		"erased_external_ids",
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
	if err := db.QueryRowContext(ctx, "SELECT COUNT(1) FROM schema_migrations WHERE version = 1").Scan(&migCount); err != nil {
		t.Fatalf("count schema_migrations: %v", err)
	}
	if migCount != 1 {
		t.Fatalf("schema_migrations count for version 1 = %d, want 1", migCount)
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
