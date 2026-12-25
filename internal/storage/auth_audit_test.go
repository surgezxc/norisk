package storage

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPBKDF2HashAndVerifyPassword(t *testing.T) {
	const password = "correct-horse-battery-staple"

	hash1, err := HashPassword(password)
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	hash2, err := HashPassword(password)
	if err != nil {
		t.Fatalf("HashPassword #2: %v", err)
	}
	if hash1 == hash2 {
		t.Fatal("expected random 16-byte salt to produce distinct hashes")
	}

	parts := strings.Split(hash1, "$")
	if len(parts) != 4 || parts[0] != "pbkdf2_sha256" || parts[1] != "600000" {
		t.Fatalf("unexpected hash format: %q", hash1)
	}
	if len(parts[2]) != 32 || len(parts[3]) != 64 {
		t.Fatalf("unexpected salt/hash hex lengths: salt=%d hash=%d", len(parts[2]), len(parts[3]))
	}

	if !VerifyPassword(password, hash1) {
		t.Fatal("VerifyPassword returned false for valid password")
	}
	if VerifyPassword("wrong-password", hash1) {
		t.Fatal("VerifyPassword returned true for wrong password")
	}
	if VerifyPassword("", hash1) || VerifyPassword(password, "") {
		t.Fatal("VerifyPassword must reject empty password or hash")
	}

	// Weak iteration counts (< MinPBKDF2Iterations) must be rejected even if the key matches.
	weakHash, err := hashPasswordWithIterations(password, 1000)
	if err != nil {
		t.Fatalf("hashPasswordWithIterations: %v", err)
	}
	if VerifyPassword(password, weakHash) {
		t.Fatal("VerifyPassword must reject hashes with iterations < MinPBKDF2Iterations")
	}

	for _, bad := range []string{
		"bcrypt$12$abcd$ef01",
		"pbkdf2_sha256$600000$short$00",
		"pbkdf2_sha256$notint$00112233445566778899aabbccddeeff$00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff",
	} {
		if VerifyPassword(password, bad) {
			t.Errorf("VerifyPassword must reject malformed hash %q", bad)
		}
	}
}

func TestMigrateV3ToV4PreservesDataAndEnforcesAppendOnlyAudit(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "v3.db")

	rawDB, err := sql.Open("sqlite", dbPath+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatalf("open raw v3 db: %v", err)
	}
	v3DDL := `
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
		INSERT INTO schema_migrations (version, applied_at) VALUES (3, '2026-12-01T00:00:00Z');
		INSERT INTO score_runs (source, as_of, status, accounts_total, scored_count, no_score_count, note, created_at)
			VALUES ('csv', '2026-12-01T00:00:00Z', 'completed', 2, 2, 0, 'v3-keep', '2026-12-01T00:00:00Z');
		PRAGMA user_version = 3;
	`
	if _, err := rawDB.ExecContext(ctx, v3DDL); err != nil {
		_ = rawDB.Close()
		t.Fatalf("seed v3 db: %v", err)
	}
	_ = rawDB.Close()

	db, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open(v3 db): %v", err)
	}
	defer func() { _ = db.Close() }()

	var uv int
	if err := db.QueryRowContext(ctx, `PRAGMA user_version;`).Scan(&uv); err != nil || uv != 4 {
		t.Fatalf("user_version = %d (err=%v), want 4", uv, err)
	}

	var note string
	if err := db.QueryRowContext(ctx, `SELECT note FROM score_runs WHERE id = 1`).Scan(&note); err != nil || note != "v3-keep" {
		t.Fatalf("v3 data lost after migration: note=%q err=%v", note, err)
	}

	// Verify append-only triggers reject UPDATE and DELETE on audit_log.
	if err := AppendAuditLog(ctx, db, AuditEntry{
		ActorName:   "cli",
		ActorRole:   RoleOwner,
		EventType:   "user_created",
		DetailsJSON: `{"target_user_id":1}`,
	}); err != nil {
		t.Fatalf("AppendAuditLog: %v", err)
	}

	if _, err := db.ExecContext(ctx, `UPDATE audit_log SET event_type = 'tampered' WHERE id = 1`); err == nil || !strings.Contains(err.Error(), "append-only") {
		t.Fatalf("expected append-only error on UPDATE audit_log, got: %v", err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM audit_log WHERE id = 1`); err == nil || !strings.Contains(err.Error(), "append-only") {
		t.Fatalf("expected append-only error on DELETE audit_log, got: %v", err)
	}

	// Repeat Migrate idempotently.
	if err := Migrate(ctx, db); err != nil {
		t.Fatalf("repeat Migrate failed: %v", err)
	}
}

func TestUserCRUDAndAuditLog(t *testing.T) {
	ctx := context.Background()
	db, err := OpenInMemory(ctx)
	if err != nil {
		t.Fatalf("OpenInMemory: %v", err)
	}
	defer func() { _ = db.Close() }()

	// Validation errors.
	if _, err := CreateUser(ctx, db, CreateUserParams{Username: "alice", Role: "superuser", Password: "longpassword123"}); !errors.Is(err, ErrInvalidRole) {
		t.Fatalf("expected ErrInvalidRole, got: %v", err)
	}
	if _, err := CreateUser(ctx, db, CreateUserParams{Username: "alice", Role: RoleOwner, Password: "short"}); !errors.Is(err, ErrWeakPassword) {
		t.Fatalf("expected ErrWeakPassword, got: %v", err)
	}
	if _, err := CreateUser(ctx, db, CreateUserParams{Username: "   ", Role: RoleOwner, Password: "longpassword123"}); !errors.Is(err, ErrInvalidUsername) {
		t.Fatalf("expected ErrInvalidUsername, got: %v", err)
	}

	u, err := CreateUser(ctx, db, CreateUserParams{
		Username:    "Alice",
		DisplayName: "Алиса",
		Role:        RoleOperator,
		Password:    "strong-pass-1234",
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	if u.ID <= 0 || u.SessionVersion != 1 || !u.IsActive || u.Role != RoleOperator {
		t.Fatalf("unexpected created user: %+v", u)
	}

	// Case-insensitive lookup + duplicate rejection.
	got, err := GetUserByUsername(ctx, db, "alice")
	if err != nil || got.ID != u.ID {
		t.Fatalf("GetUserByUsername(alice) = (%+v, %v)", got, err)
	}
	if _, err := CreateUser(ctx, db, CreateUserParams{
		Username: "ALICE",
		Role:     RoleOwner,
		Password: "strong-pass-1234",
	}); !errors.Is(err, ErrUserExists) {
		t.Fatalf("expected ErrUserExists on case-insensitive duplicate, got: %v", err)
	}

	// SetUserRole increments session_version.
	if err := SetUserRole(ctx, db, u.ID, RoleSeniorOperator); err != nil {
		t.Fatalf("SetUserRole: %v", err)
	}
	got, _ = GetUserByID(ctx, db, u.ID)
	if got.Role != RoleSeniorOperator || got.SessionVersion != 2 {
		t.Fatalf("after SetUserRole: %+v", got)
	}

	// ResetUserPassword increments session_version and updates hash.
	if err := ResetUserPassword(ctx, db, u.ID, "new-strong-pass-5678"); err != nil {
		t.Fatalf("ResetUserPassword: %v", err)
	}
	got, _ = GetUserByID(ctx, db, u.ID)
	if got.SessionVersion != 3 || !VerifyPassword("new-strong-pass-5678", got.PasswordHash) || VerifyPassword("strong-pass-1234", got.PasswordHash) {
		t.Fatalf("after ResetUserPassword: ver=%d verify_new=%t", got.SessionVersion, VerifyPassword("new-strong-pass-5678", got.PasswordHash))
	}

	// SetUserActive disables and increments session_version.
	if err := SetUserActive(ctx, db, u.ID, false); err != nil {
		t.Fatalf("SetUserActive(false): %v", err)
	}
	cnt, err := CountActiveUsers(ctx, db)
	if err != nil || cnt != 0 {
		t.Fatalf("CountActiveUsers = (%d, %v), want 0", cnt, err)
	}
	got, _ = GetUserByID(ctx, db, u.ID)
	if got.IsActive || got.SessionVersion != 4 {
		t.Fatalf("after SetUserActive(false): %+v", got)
	}

	users, err := ListUsers(ctx, db)
	if err != nil || len(users) != 1 {
		t.Fatalf("ListUsers = (%d, %v), want 1", len(users), err)
	}

	// Audit log ordering & account_id.
	accID := int64(42)
	if err := AppendAuditLog(ctx, db, AuditEntry{
		ActorUserID: &u.ID,
		ActorName:   u.Username,
		ActorRole:   RoleSeniorOperator,
		EventType:   "customer_erased",
		AccountID:   &accID,
		DetailsJSON: `{}`,
		CreatedAt:   time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("AppendAuditLog: %v", err)
	}
	entries, err := ListAuditLog(ctx, db, 10)
	if err != nil || len(entries) != 1 {
		t.Fatalf("ListAuditLog = (%d, %v), want 1", len(entries), err)
	}
	if entries[0].EventType != "customer_erased" || entries[0].AccountID == nil || *entries[0].AccountID != 42 {
		t.Fatalf("unexpected audit entry: %+v", entries[0])
	}
}

func TestCountUsersAndAtomicLastActiveOwnerProtection(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "owners.db")
	db, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = db.Close() }()

	if cnt, err := CountUsers(ctx, db); err != nil || cnt != 0 {
		t.Fatalf("empty CountUsers = (%d, %v), want 0", cnt, err)
	}

	owner1, err := CreateUser(ctx, db, CreateUserParams{
		Username: "owner_a", Role: RoleOwner, Password: "OwnerPassword#1",
	})
	if err != nil {
		t.Fatalf("create owner_a: %v", err)
	}
	op1, err := CreateUser(ctx, db, CreateUserParams{
		Username: "op_a", Role: RoleOperator, Password: "OperatorPassword#1",
	})
	if err != nil {
		t.Fatalf("create op_a: %v", err)
	}
	if err := SetUserActive(ctx, db, op1.ID, false); err != nil {
		t.Fatalf("disable op_a: %v", err)
	}
	// CountUsers counts BOTH active and inactive users.
	if cnt, err := CountUsers(ctx, db); err != nil || cnt != 2 {
		t.Fatalf("CountUsers = (%d, %v), want 2", cnt, err)
	}

	// Cannot downgrade or disable the last active owner.
	if err := SetUserRole(ctx, db, owner1.ID, RoleSeniorOperator); !errors.Is(err, ErrLastActiveOwner) {
		t.Fatalf("SetUserRole last owner = %v, want ErrLastActiveOwner", err)
	}
	if err := SetUserActive(ctx, db, owner1.ID, false); !errors.Is(err, ErrLastActiveOwner) {
		t.Fatalf("SetUserActive(false) last owner = %v, want ErrLastActiveOwner", err)
	}

	// With 2 active owners, concurrent disable attempts must leave at least 1 active owner.
	owner2, err := CreateUser(ctx, db, CreateUserParams{
		Username: "owner_b", Role: RoleOwner, Password: "OwnerPassword#2",
	})
	if err != nil {
		t.Fatalf("create owner_b: %v", err)
	}
	errCh := make(chan error, 2)
	go func() { errCh <- SetUserActive(ctx, db, owner1.ID, false) }()
	go func() { errCh <- SetUserRole(ctx, db, owner2.ID, RoleOperator) }()
	e1, e2 := <-errCh, <-errCh
	if (e1 == nil && e2 == nil) || (e1 != nil && e2 != nil) {
		t.Fatalf("expected exactly one concurrent owner-removal to succeed and one to fail with ErrLastActiveOwner, got e1=%v e2=%v", e1, e2)
	}
	if e1 != nil && !errors.Is(e1, ErrLastActiveOwner) {
		t.Fatalf("unexpected e1: %v", e1)
	}
	if e2 != nil && !errors.Is(e2, ErrLastActiveOwner) {
		t.Fatalf("unexpected e2: %v", e2)
	}
	activeOwners, err := CountActiveOwners(ctx, db)
	if err != nil || activeOwners != 1 {
		t.Fatalf("CountActiveOwners after concurrent race = (%d, %v), want 1", activeOwners, err)
	}

	// Smoke check DummyPasswordVerifyWithIterations.
	DummyPasswordVerifyWithIterations("any-password", 1000)
}
