package storage

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	sqlite "modernc.org/sqlite"
)

const (
	currentSchemaVersion     = 5
	MetaKeyPIIHashSalt       = "pii_hash_salt"
	MetaKeyPIIHashExtraSalts = "pii_hash_extra_salts"
	MetaKeySplitSalt         = "split_salt"
	SettingKeyControlPercent = "control_percent"
	piiSaltByteLen           = 32
	CollationRuNocase        = "norisk_ru_nocase"
	FuncRuFold               = "norisk_ru_fold"
)

var registerCollationsOnce sync.Once

func init() {
	registerSQLiteCollations()
}

func registerSQLiteCollations() {
	registerCollationsOnce.Do(func() {
		sqlite.MustRegisterCollationUtf8(CollationRuNocase, func(left, right string) int {
			return strings.Compare(normalizeRuSortKey(left), normalizeRuSortKey(right))
		})
		_ = sqlite.RegisterDeterministicScalarFunction(FuncRuFold, 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
			if len(args) == 0 || args[0] == nil {
				return nil, nil
			}
			switch v := args[0].(type) {
			case string:
				return normalizeRuSortKey(v), nil
			case []byte:
				return normalizeRuSortKey(string(v)), nil
			default:
				return normalizeRuSortKey(fmt.Sprint(v)), nil
			}
		})
	})
}

func normalizeRuSortKey(s string) string {
	return strings.ReplaceAll(strings.ToLower(s), "ё", "е")
}

//go:embed schema.sql
var schemaSQL string

// Open opens a SQLite database with WAL mode and synchronous=NORMAL (for file-backed DBs),
// temp_store=MEMORY, foreign_keys=ON, busy_timeout=5000, secure_delete=ON,
// single writer connection pool, and applies idempotent schema migrations.
func Open(ctx context.Context, dbPath string) (*sql.DB, error) {
	trimmed := strings.TrimSpace(dbPath)
	if trimmed == "" {
		return nil, errors.New("database path must not be empty")
	}

	isMemory := isMemoryDSN(trimmed)
	if !isMemory && !strings.HasPrefix(trimmed, "file:") {
		dir := filepath.Dir(trimmed)
		if dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o750); err != nil {
				return nil, fmt.Errorf("create db directory %q: %w", dir, err)
			}
		}
	}

	registerSQLiteCollations()

	dsn := buildDSN(trimmed, isMemory)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}

	// Single connection guarantees PRAGMA settings stick to the connection
	// and avoids intra-process write lock contention on SQLite.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping sqlite: %w", err)
	}

	if err := applyPragmas(ctx, db, isMemory); err != nil {
		_ = db.Close()
		return nil, err
	}

	if err := Migrate(ctx, db); err != nil {
		_ = db.Close()
		return nil, err
	}

	return db, nil
}

// OpenInMemory opens an isolated in-memory SQLite database with schema migrated.
func OpenInMemory(ctx context.Context) (*sql.DB, error) {
	return Open(ctx, ":memory:")
}

// OpenSandbox opens a cloned per-session demo sandbox SQLite database with WAL mode,
// secure_delete=ON, immediate tx lock, and bounded memory pragmas (cache_size=-512, mmap_size=0).
func OpenSandbox(ctx context.Context, dbPath string) (*sql.DB, error) {
	trimmed := strings.TrimSpace(dbPath)
	if trimmed == "" || isMemoryDSN(trimmed) {
		return nil, errors.New("sandbox database path must be a file path")
	}

	registerSQLiteCollations()

	dsn := buildDSN(trimmed, false) + "&_pragma=cache_size(-512)&_pragma=mmap_size(0)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sandbox sqlite: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping sandbox sqlite: %w", err)
	}
	if err := applyPragmas(ctx, db, false); err != nil {
		_ = db.Close()
		return nil, err
	}
	if _, err := db.ExecContext(ctx, "PRAGMA cache_size = -512; PRAGMA mmap_size = 0;"); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("set sandbox memory pragmas: %w", err)
	}
	return db, nil
}

// OpenReadOnly opens a SQLite database file in strict read-only mode with bounded memory pragmas.
func OpenReadOnly(ctx context.Context, dbPath string) (*sql.DB, error) {
	trimmed := strings.TrimSpace(dbPath)
	if trimmed == "" || isMemoryDSN(trimmed) {
		return nil, errors.New("read-only database path must be a file path")
	}

	registerSQLiteCollations()

	sep := "?"
	if strings.Contains(trimmed, "?") {
		sep = "&"
	}
	dsn := trimmed + sep + strings.Join([]string{
		"mode=ro",
		"_pragma=query_only(1)",
		"_pragma=foreign_keys(1)",
		"_pragma=busy_timeout(5000)",
		"_pragma=cache_size(-512)",
		"_pragma=mmap_size(0)",
	}, "&")
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open read-only sqlite: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping read-only sqlite: %w", err)
	}
	return db, nil
}

// BeginImmediate starts a write transaction using SQLite BEGIN IMMEDIATE
// (enabled via _txlock=immediate on connections opened by Open).
func BeginImmediate(ctx context.Context, db *sql.DB) (*sql.Tx, error) {
	return db.BeginTx(ctx, &sql.TxOptions{ReadOnly: false})
}

// HashExternalID computes an irreversible salted SHA-256 hex digest of an external_id (152-FZ).
func HashExternalID(salt, externalID string) string {
	sum := sha256.Sum256([]byte(salt + ":" + externalID))
	return hex.EncodeToString(sum[:])
}

// GetPIIHashSaltTx returns the 32-byte hex salt from app_meta, generating and storing it if absent.
func GetPIIHashSaltTx(ctx context.Context, tx *sql.Tx) (string, error) {
	var salt string
	err := tx.QueryRowContext(ctx, `SELECT value FROM app_meta WHERE key = ?`, MetaKeyPIIHashSalt).Scan(&salt)
	if err == nil && salt != "" {
		return salt, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("query %s: %w", MetaKeyPIIHashSalt, err)
	}

	buf := make([]byte, piiSaltByteLen)
	if _, rErr := rand.Read(buf); rErr != nil {
		return "", fmt.Errorf("generate %s: %w", MetaKeyPIIHashSalt, rErr)
	}
	generated := hex.EncodeToString(buf)
	if _, eErr := tx.ExecContext(ctx, `INSERT OR IGNORE INTO app_meta (key, value) VALUES (?, ?)`, MetaKeyPIIHashSalt, generated); eErr != nil {
		return "", fmt.Errorf("store %s: %w", MetaKeyPIIHashSalt, eErr)
	}
	if err := tx.QueryRowContext(ctx, `SELECT value FROM app_meta WHERE key = ?`, MetaKeyPIIHashSalt).Scan(&salt); err != nil {
		return "", fmt.Errorf("reload %s: %w", MetaKeyPIIHashSalt, err)
	}
	return salt, nil
}

// GetPIIHashExtraSaltsTx returns any historical PII hash salts preserved across 152-FZ backup/restore.
func GetPIIHashExtraSaltsTx(ctx context.Context, tx *sql.Tx) ([]string, error) {
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT value FROM app_meta WHERE key = ?`, MetaKeyPIIHashExtraSalts).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("query %s: %w", MetaKeyPIIHashExtraSalts, err)
	}
	return ParseExtraSaltsJSON(raw)
}

// ParseExtraSaltsJSON decodes a JSON array of non-empty deduplicated salts.
func ParseExtraSaltsJSON(raw string) ([]string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	var list []string
	if err := json.Unmarshal([]byte(trimmed), &list); err != nil {
		return nil, fmt.Errorf("parse %s: %w", MetaKeyPIIHashExtraSalts, err)
	}
	seen := make(map[string]struct{}, len(list))
	out := make([]string, 0, len(list))
	for _, s := range list {
		if s == "" {
			continue
		}
		if _, ok := seen[s]; !ok {
			seen[s] = struct{}{}
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out, nil
}

// SavePIIHashExtraSaltsTx stores deduplicated extra salts (excluding primarySalt) in app_meta.
func SavePIIHashExtraSaltsTx(ctx context.Context, tx *sql.Tx, primarySalt string, extraSalts []string) error {
	seen := make(map[string]struct{}, len(extraSalts))
	filtered := make([]string, 0, len(extraSalts))
	for _, s := range extraSalts {
		if s == "" || s == primarySalt {
			continue
		}
		if _, ok := seen[s]; !ok {
			seen[s] = struct{}{}
			filtered = append(filtered, s)
		}
	}
	sort.Strings(filtered)
	if len(filtered) == 0 {
		if _, err := tx.ExecContext(ctx, `DELETE FROM app_meta WHERE key = ?`, MetaKeyPIIHashExtraSalts); err != nil {
			return fmt.Errorf("clear %s: %w", MetaKeyPIIHashExtraSalts, err)
		}
		return nil
	}
	raw, err := json.Marshal(filtered)
	if err != nil {
		return fmt.Errorf("marshal %s: %w", MetaKeyPIIHashExtraSalts, err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT OR REPLACE INTO app_meta (key, value)
		VALUES (?, ?)
	`, MetaKeyPIIHashExtraSalts, string(raw)); err != nil {
		return fmt.Errorf("save %s: %w", MetaKeyPIIHashExtraSalts, err)
	}
	return nil
}

// Migrate applies the embedded schema idempotently using schema_migrations and PRAGMA user_version.
func Migrate(ctx context.Context, db *sql.DB) error {
	if _, err := db.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version    INTEGER PRIMARY KEY,
			applied_at TEXT    NOT NULL
		);
	`); err != nil {
		return fmt.Errorf("ensure schema_migrations table: %w", err)
	}

	var maxVersion int
	if err := db.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&maxVersion); err != nil {
		return fmt.Errorf("check schema_migrations: %w", err)
	}

	tx, err := BeginImmediate(ctx, db)
	if err != nil {
		return fmt.Errorf("begin migration tx: %w", err)
	}
	defer func() {
		if tx != nil {
			_ = tx.Rollback()
		}
	}()

	now := time.Now().UTC().Format(time.RFC3339)

	if maxVersion == 0 {
		ddl := stripTopLevelPragmas(schemaSQL)
		if _, err := tx.ExecContext(ctx, ddl); err != nil {
			return fmt.Errorf("apply schema v%d: %w", currentSchemaVersion, err)
		}

		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`, currentSchemaVersion, now); err != nil {
			return fmt.Errorf("record schema migration v%d: %w", currentSchemaVersion, err)
		}

		if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d;", currentSchemaVersion)); err != nil {
			return fmt.Errorf("set user_version: %w", err)
		}
	} else {
		// Ensure 152-FZ metadata/tombstone and Product Radar tables exist even on pre-existing v1 DBs.
		if _, err := tx.ExecContext(ctx, `
			CREATE TABLE IF NOT EXISTS app_meta (
				key   TEXT PRIMARY KEY,
				value TEXT NOT NULL
			);
			CREATE TABLE IF NOT EXISTS erased_external_ids (
				external_id_hash TEXT PRIMARY KEY,
				erased_at        TEXT NOT NULL
			);
			CREATE TABLE IF NOT EXISTS product_events (
				id            INTEGER PRIMARY KEY AUTOINCREMENT,
				event_name    TEXT    NOT NULL CHECK (length(trim(event_name)) > 0 AND length(event_name) <= 64),
				path          TEXT    NOT NULL DEFAULT '',
				referrer_host TEXT    NOT NULL DEFAULT '',
				utm_source    TEXT    NOT NULL DEFAULT '',
				created_at    TEXT    NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now'))
			);
			CREATE INDEX IF NOT EXISTS idx_product_events_name_time ON product_events (event_name, created_at);
			CREATE TABLE IF NOT EXISTS feedback_entries (
				id              INTEGER PRIMARY KEY AUTOINCREMENT,
				role_or_contact TEXT    NOT NULL DEFAULT '',
				message         TEXT    NOT NULL CHECK (length(trim(message)) > 0 AND length(message) <= 2000),
				source_page     TEXT    NOT NULL DEFAULT '',
				created_at      TEXT    NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now'))
			);
			CREATE INDEX IF NOT EXISTS idx_feedback_entries_created ON feedback_entries (created_at);
			CREATE TABLE IF NOT EXISTS app_settings (
				key   TEXT PRIMARY KEY,
				value TEXT NOT NULL
			);
		`); err != nil {
			return fmt.Errorf("ensure v1 extension tables: %w", err)
		}

		if maxVersion < 2 {
			if err := migrateV1ToV2Tx(ctx, tx, now); err != nil {
				return fmt.Errorf("migrate v1 to v2: %w", err)
			}
		}
		if maxVersion < 3 {
			if err := migrateV2ToV3Tx(ctx, tx, now); err != nil {
				return fmt.Errorf("migrate v2 to v3: %w", err)
			}
		}
		if maxVersion < 4 {
			if err := migrateV3ToV4Tx(ctx, tx, now); err != nil {
				return fmt.Errorf("migrate v3 to v4: %w", err)
			}
		}
		if maxVersion < 5 {
			if err := migrateV4ToV5Tx(ctx, tx, now); err != nil {
				return fmt.Errorf("migrate v4 to v5: %w", err)
			}
		}
	}

	if _, err := GetPIIHashSaltTx(ctx, tx); err != nil {
		return fmt.Errorf("ensure pii hash salt: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit migration tx: %w", err)
	}
	tx = nil
	return nil
}

// migrateV1ToV2Tx upgrades an existing v1 SQLite database idempotently to schema v2.
func migrateV1ToV2Tx(ctx context.Context, tx *sql.Tx, now string) error {
	alterColumns := []struct {
		table  string
		column string
		ddl    string
	}{
		{"score_runs", "limited_data_mode", `ALTER TABLE score_runs ADD COLUMN limited_data_mode INTEGER NOT NULL DEFAULT 0 CHECK (limited_data_mode IN (0, 1))`},
		{"accounts", "phone", `ALTER TABLE accounts ADD COLUMN phone TEXT`},
		{"accounts", "nearest_payment_minor", `ALTER TABLE accounts ADD COLUMN nearest_payment_minor INTEGER CHECK (nearest_payment_minor IS NULL OR nearest_payment_minor >= 0)`},
		{"action_logs", "reason_tag", `ALTER TABLE action_logs ADD COLUMN reason_tag TEXT CHECK (reason_tag IS NULL OR reason_tag IN ('price', 'support_issue', 'payment_failed', 'accounting_delay', 'project_closed', 'competitor', 'will_renew', 'other'))`},
	}

	for _, col := range alterColumns {
		tExists, tErr := tableExistsTx(ctx, tx, col.table)
		if tErr != nil {
			return fmt.Errorf("check table %s: %w", col.table, tErr)
		}
		if !tExists {
			continue
		}
		exists, err := columnExistsTx(ctx, tx, col.table, col.column)
		if err != nil {
			return fmt.Errorf("check column %s.%s: %w", col.table, col.column, err)
		}
		if !exists {
			if _, err := tx.ExecContext(ctx, col.ddl); err != nil {
				return fmt.Errorf("add column %s.%s: %w", col.table, col.column, err)
			}
		}
	}

	if _, err := tx.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS account_cohorts (
			account_id  INTEGER PRIMARY KEY REFERENCES accounts(id) ON DELETE CASCADE,
			cohort      TEXT    NOT NULL CHECK (cohort IN ('work', 'control')),
			assigned_at TEXT    NOT NULL
		);
	`); err != nil {
		return fmt.Errorf("create account_cohorts table: %w", err)
	}

	// Backfill sticky cohorts from each account's earliest work/control assignment if table exists.
	waExists, waErr := tableExistsTx(ctx, tx, "work_assignments")
	if waErr != nil {
		return fmt.Errorf("check table work_assignments: %w", waErr)
	}
	if waExists {
		if _, err := tx.ExecContext(ctx, `
			INSERT OR IGNORE INTO account_cohorts (account_id, cohort, assigned_at)
			SELECT wa.account_id, wa.cohort, wa.window_start_at
			FROM work_assignments wa
			WHERE wa.cohort IN ('work', 'control')
			  AND wa.id = (
			      SELECT wa2.id FROM work_assignments wa2
			      WHERE wa2.account_id = wa.account_id AND wa2.cohort IN ('work', 'control')
			      ORDER BY wa2.window_start_at ASC, wa2.id ASC
			      LIMIT 1
			  )
		`); err != nil {
			return fmt.Errorf("backfill account_cohorts: %w", err)
		}
	}

	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO schema_migrations (version, applied_at) VALUES (2, ?)`, now); err != nil {
		return fmt.Errorf("record schema migration v2: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `PRAGMA user_version = 2;`); err != nil {
		return fmt.Errorf("set user_version=2: %w", err)
	}
	return nil
}

// migrateV2ToV3Tx upgrades an existing v2 SQLite database idempotently to schema v3.
func migrateV2ToV3Tx(ctx context.Context, tx *sql.Tx, now string) error {
	alterColumns := []struct {
		table  string
		column string
		ddl    string
	}{
		{"services", "service_score", `ALTER TABLE services ADD COLUMN service_score INTEGER CHECK (service_score IS NULL OR (service_score >= 0 AND service_score <= 100))`},
		{"services", "expected_loss_minor", `ALTER TABLE services ADD COLUMN expected_loss_minor INTEGER CHECK (expected_loss_minor IS NULL OR expected_loss_minor >= 0)`},
		{"services", "factors_json", `ALTER TABLE services ADD COLUMN factors_json TEXT NOT NULL DEFAULT ''`},
		{"accounts", "top_factors_json", `ALTER TABLE accounts ADD COLUMN top_factors_json TEXT NOT NULL DEFAULT ''`},
	}

	for _, col := range alterColumns {
		tExists, tErr := tableExistsTx(ctx, tx, col.table)
		if tErr != nil {
			return fmt.Errorf("check table %s: %w", col.table, tErr)
		}
		if !tExists {
			continue
		}
		exists, err := columnExistsTx(ctx, tx, col.table, col.column)
		if err != nil {
			return fmt.Errorf("check column %s.%s: %w", col.table, col.column, err)
		}
		if !exists {
			if _, err := tx.ExecContext(ctx, col.ddl); err != nil {
				return fmt.Errorf("add column %s.%s: %w", col.table, col.column, err)
			}
		}
	}

	indexes := []struct {
		table string
		ddl   string
	}{
		{"service_events", `CREATE INDEX IF NOT EXISTS ix_service_events_assignment_type ON service_events(assignment_id, event_type);`},
		{"action_logs", `CREATE INDEX IF NOT EXISTS ix_action_logs_account_time ON action_logs(account_id, created_at DESC, id DESC);`},
		{"work_assignments", `CREATE INDEX IF NOT EXISTS ix_work_assignments_window_cohort ON work_assignments(window_start_at, cohort, expected_loss_minor);`},
	}
	for _, idx := range indexes {
		tExists, tErr := tableExistsTx(ctx, tx, idx.table)
		if tErr != nil {
			return fmt.Errorf("check table %s for index: %w", idx.table, tErr)
		}
		if !tExists {
			continue
		}
		if _, err := tx.ExecContext(ctx, idx.ddl); err != nil {
			return fmt.Errorf("create index on %s: %w", idx.table, err)
		}
	}

	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO schema_migrations (version, applied_at) VALUES (3, ?)`, now); err != nil {
		return fmt.Errorf("record schema migration v3: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `PRAGMA user_version = 3;`); err != nil {
		return fmt.Errorf("set user_version=3: %w", err)
	}
	return nil
}

// migrateV3ToV4Tx upgrades an existing v3 SQLite database idempotently to schema v4 (users + append-only audit_log).
func migrateV3ToV4Tx(ctx context.Context, tx *sql.Tx, now string) error {
	if _, err := tx.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS users (
			id              INTEGER PRIMARY KEY AUTOINCREMENT,
			username        TEXT    NOT NULL UNIQUE COLLATE NOCASE,
			display_name    TEXT    NOT NULL,
			role            TEXT    NOT NULL CHECK (role IN ('owner', 'senior_operator', 'operator')),
			password_hash   TEXT    NOT NULL,
			session_version INTEGER NOT NULL DEFAULT 1,
			is_active       INTEGER NOT NULL DEFAULT 1 CHECK (is_active IN (0, 1)),
			created_at      TEXT    NOT NULL,
			updated_at      TEXT    NOT NULL
		);

		CREATE TABLE IF NOT EXISTS audit_log (
			id            INTEGER PRIMARY KEY AUTOINCREMENT,
			actor_user_id INTEGER REFERENCES users(id),
			actor_name    TEXT    NOT NULL,
			actor_role    TEXT    NOT NULL DEFAULT '',
			event_type    TEXT    NOT NULL,
			account_id    INTEGER,
			details_json  TEXT    NOT NULL DEFAULT '{}',
			created_at    TEXT    NOT NULL
		);

		CREATE INDEX IF NOT EXISTS idx_audit_log_created_at
			ON audit_log (created_at DESC, id DESC);

		CREATE INDEX IF NOT EXISTS idx_audit_log_event_type
			ON audit_log (event_type, created_at DESC);

		CREATE TRIGGER IF NOT EXISTS trg_audit_log_no_update
			BEFORE UPDATE ON audit_log
		BEGIN
			SELECT RAISE(ABORT, 'audit_log is append-only');
		END;

		CREATE TRIGGER IF NOT EXISTS trg_audit_log_no_delete
			BEFORE DELETE ON audit_log
		BEGIN
			SELECT RAISE(ABORT, 'audit_log is append-only');
		END;
	`); err != nil {
		return fmt.Errorf("create v4 auth & audit tables: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO schema_migrations (version, applied_at) VALUES (4, ?)`, now); err != nil {
		return fmt.Errorf("record schema migration v4: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `PRAGMA user_version = 4;`); err != nil {
		return fmt.Errorf("set user_version=4: %w", err)
	}
	return nil
}

// migrateV4ToV5Tx upgrades an existing v4 SQLite database idempotently to schema v5 (feedback consent metadata).
func migrateV4ToV5Tx(ctx context.Context, tx *sql.Tx, now string) error {
	tExists, err := tableExistsTx(ctx, tx, "feedback_entries")
	if err != nil {
		return fmt.Errorf("check table feedback_entries: %w", err)
	}
	if tExists {
		alterColumns := []struct {
			column string
			ddl    string
		}{
			{"consent_accepted_at", `ALTER TABLE feedback_entries ADD COLUMN consent_accepted_at TEXT NOT NULL DEFAULT ''`},
			{"consent_version", `ALTER TABLE feedback_entries ADD COLUMN consent_version TEXT NOT NULL DEFAULT ''`},
		}
		for _, col := range alterColumns {
			exists, colErr := columnExistsTx(ctx, tx, "feedback_entries", col.column)
			if colErr != nil {
				return fmt.Errorf("check column feedback_entries.%s: %w", col.column, colErr)
			}
			if !exists {
				if _, execErr := tx.ExecContext(ctx, col.ddl); execErr != nil {
					return fmt.Errorf("add column feedback_entries.%s: %w", col.column, execErr)
				}
			}
		}
	}

	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO schema_migrations (version, applied_at) VALUES (5, ?)`, now); err != nil {
		return fmt.Errorf("record schema migration v5: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `PRAGMA user_version = 5;`); err != nil {
		return fmt.Errorf("set user_version=5: %w", err)
	}
	return nil
}

func tableExistsTx(ctx context.Context, tx *sql.Tx, table string) (bool, error) {
	var name string
	err := tx.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func columnExistsTx(ctx context.Context, tx *sql.Tx, table, column string) (bool, error) {
	rows, err := tx.QueryContext(ctx, fmt.Sprintf("PRAGMA table_info(%s);", table))
	if err != nil {
		return false, err
	}
	defer rows.Close()

	for rows.Next() {
		var (
			cid       int
			name      string
			colType   string
			notNull   int
			dfltValue sql.NullString
			pk        int
		)
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dfltValue, &pk); err != nil {
			return false, err
		}
		if strings.EqualFold(name, column) {
			return true, nil
		}
	}
	return false, rows.Err()
}

// GetSetting reads a string setting from app_settings. Returns ("", false, nil) if absent.
func GetSetting(ctx context.Context, db *sql.DB, key string) (string, bool, error) {
	if db == nil {
		return "", false, nil
	}
	var val string
	err := db.QueryRowContext(ctx, `SELECT value FROM app_settings WHERE key = ?`, key).Scan(&val)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("get setting %q: %w", key, err)
	}
	return val, true, nil
}

// GetSettingTx reads a string setting from app_settings inside tx. Returns ("", false, nil) if absent.
func GetSettingTx(ctx context.Context, tx *sql.Tx, key string) (string, bool, error) {
	var val string
	err := tx.QueryRowContext(ctx, `SELECT value FROM app_settings WHERE key = ?`, key).Scan(&val)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("get setting %q: %w", key, err)
	}
	return val, true, nil
}

// SetSetting upserts a string setting into app_settings.
func SetSetting(ctx context.Context, db *sql.DB, key, value string) error {
	if db == nil {
		return errors.New("database is not initialized")
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO app_settings (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value
	`, key, value); err != nil {
		return fmt.Errorf("set setting %q: %w", key, err)
	}
	return nil
}

// SetSettingTx upserts a string setting into app_settings inside tx.
func SetSettingTx(ctx context.Context, tx *sql.Tx, key, value string) error {
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO app_settings (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value
	`, key, value); err != nil {
		return fmt.Errorf("set setting %q: %w", key, err)
	}
	return nil
}

// GetControlPercent returns the persisted active window control_percent (0..50), or fallback if unset.
func GetControlPercent(ctx context.Context, db *sql.DB, fallback int) (int, error) {
	raw, ok, err := GetSetting(ctx, db, SettingKeyControlPercent)
	if err != nil || !ok {
		return fallback, err
	}
	parsed, parseErr := strconv.Atoi(strings.TrimSpace(raw))
	if parseErr != nil || parsed < 0 || parsed > 50 {
		return fallback, nil
	}
	return parsed, nil
}

// GetControlPercentTx returns the persisted control_percent inside tx, or fallback if unset.
func GetControlPercentTx(ctx context.Context, tx *sql.Tx, fallback int) (int, error) {
	raw, ok, err := GetSettingTx(ctx, tx, SettingKeyControlPercent)
	if err != nil || !ok {
		return fallback, err
	}
	parsed, parseErr := strconv.Atoi(strings.TrimSpace(raw))
	if parseErr != nil || parsed < 0 || parsed > 50 {
		return fallback, nil
	}
	return parsed, nil
}

// SetControlPercent validates (0..50) and persists control_percent in app_settings.
func SetControlPercent(ctx context.Context, db *sql.DB, percent int) error {
	if percent < 0 || percent > 50 {
		return fmt.Errorf("invalid control_percent %d: must be between 0 and 50", percent)
	}
	return SetSetting(ctx, db, SettingKeyControlPercent, strconv.Itoa(percent))
}

// SetControlPercentTx validates (0..50) and persists control_percent inside tx.
func SetControlPercentTx(ctx context.Context, tx *sql.Tx, percent int) error {
	if percent < 0 || percent > 50 {
		return fmt.Errorf("invalid control_percent %d: must be between 0 and 50", percent)
	}
	return SetSettingTx(ctx, tx, SettingKeyControlPercent, strconv.Itoa(percent))
}

func isMemoryDSN(dsn string) bool {
	return dsn == ":memory:" || strings.HasPrefix(dsn, "file::memory:") || strings.Contains(dsn, "mode=memory")
}

func buildDSN(path string, isMemory bool) string {
	pragmas := []string{
		"_pragma=foreign_keys(1)",
		"_pragma=busy_timeout(5000)",
		"_pragma=secure_delete(1)",
		"_pragma=temp_store(MEMORY)",
		"_txlock=immediate",
	}
	if !isMemory {
		pragmas = append(pragmas,
			"_pragma=journal_mode(WAL)",
			"_pragma=synchronous(NORMAL)",
		)
	}
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	return path + sep + strings.Join(pragmas, "&")
}

func applyPragmas(ctx context.Context, db *sql.DB, isMemory bool) error {
	if _, err := db.ExecContext(ctx, "PRAGMA foreign_keys = ON;"); err != nil {
		return fmt.Errorf("enable foreign_keys: %w", err)
	}
	if _, err := db.ExecContext(ctx, "PRAGMA busy_timeout = 5000;"); err != nil {
		return fmt.Errorf("set busy_timeout: %w", err)
	}
	if _, err := db.ExecContext(ctx, "PRAGMA secure_delete = ON;"); err != nil {
		return fmt.Errorf("enable secure_delete: %w", err)
	}
	if _, err := db.ExecContext(ctx, "PRAGMA temp_store = MEMORY;"); err != nil {
		return fmt.Errorf("set temp_store: %w", err)
	}
	if !isMemory {
		var mode string
		if err := db.QueryRowContext(ctx, "PRAGMA journal_mode = WAL;").Scan(&mode); err != nil {
			return fmt.Errorf("enable WAL mode: %w", err)
		}
		if !strings.EqualFold(mode, "wal") {
			return fmt.Errorf("expected journal_mode=wal, got %q", mode)
		}
		if _, err := db.ExecContext(ctx, "PRAGMA synchronous = NORMAL;"); err != nil {
			return fmt.Errorf("set synchronous=NORMAL: %w", err)
		}
	}
	return nil
}

// stripTopLevelPragmas removes standalone PRAGMA statements from schema.sql
// so the DDL can execute cleanly inside a single SQL transaction.
func stripTopLevelPragmas(sqlText string) string {
	lines := strings.Split(sqlText, "\n")
	filtered := make([]string, 0, len(lines))
	for _, line := range lines {
		if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(line)), "PRAGMA ") {
			continue
		}
		filtered = append(filtered, line)
	}
	return strings.Join(filtered, "\n")
}
