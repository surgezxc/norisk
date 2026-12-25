package storage

import (
	"context"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	RoleOwner          = "owner"
	RoleSeniorOperator = "senior_operator"
	RoleOperator       = "operator"

	DefaultPBKDF2Iterations = 600_000
	MinPBKDF2Iterations     = 100_000
	MaxPBKDF2Iterations     = 5_000_000
	pbkdf2Algorithm         = "pbkdf2_sha256"
	pbkdf2SaltBytes         = 16
	pbkdf2HashBytes         = 32

	MinUserPasswordRunes = 10
	MaxUsernameRunes     = 64
	MaxDisplayNameRunes  = 64
	defaultAuditLimit    = 100
	maxAuditLimit        = 1000
)

var (
	ErrUserNotFound    = errors.New("user not found")
	ErrUserExists      = errors.New("user already exists")
	ErrInvalidRole     = errors.New("invalid role")
	ErrInvalidUsername = errors.New("invalid username")
	ErrWeakPassword    = errors.New("password must be at least 10 characters")
	ErrLastActiveOwner = errors.New("cannot downgrade or disable the last active owner")

	dummyPBKDF2Salt = []byte("norisk-dummy-slt")
)

// User represents an RBAC account in the users table.
type User struct {
	ID             int64
	Username       string
	DisplayName    string
	Role           string
	PasswordHash   string
	SessionVersion int
	IsActive       bool
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// CreateUserParams describes inputs for creating a new RBAC user.
type CreateUserParams struct {
	Username    string
	DisplayName string
	Role        string
	Password    string
}

// AuditEntry represents one immutable record in audit_log (152-FZ: zero PII, zero action_logs.note).
type AuditEntry struct {
	ID          int64
	ActorUserID *int64
	ActorName   string
	ActorRole   string
	EventType   string
	AccountID   *int64
	DetailsJSON string
	CreatedAt   time.Time
}

// IsValidRole returns true for the three supported RBAC roles.
func IsValidRole(role string) bool {
	switch role {
	case RoleOwner, RoleSeniorOperator, RoleOperator:
		return true
	default:
		return false
	}
}

// ValidatePassword checks password length requirements (>= 10 runes, <= 1024 bytes).
func ValidatePassword(password string) error {
	if utf8.RuneCountInString(password) < MinUserPasswordRunes || len(password) > 1024 {
		return ErrWeakPassword
	}
	return nil
}

// ValidateUsername checks username formatting and length.
func ValidateUsername(username string) (string, error) {
	trimmed := strings.TrimSpace(username)
	if trimmed == "" || utf8.RuneCountInString(trimmed) > MaxUsernameRunes {
		return "", ErrInvalidUsername
	}
	if strings.ContainsAny(trimmed, "\r\n\x00") {
		return "", ErrInvalidUsername
	}
	return trimmed, nil
}

// HashPassword hashes password with PBKDF2-HMAC-SHA256 (600,000 iterations, 16-byte random salt).
func HashPassword(password string) (string, error) {
	return hashPasswordWithIterations(password, DefaultPBKDF2Iterations)
}

func hashPasswordWithIterations(password string, iterations int) (string, error) {
	if password == "" {
		return "", errors.New("password must not be empty")
	}
	if iterations < 1 || iterations > MaxPBKDF2Iterations {
		return "", fmt.Errorf("invalid PBKDF2 iteration count: %d", iterations)
	}
	salt := make([]byte, pbkdf2SaltBytes)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("generate password salt: %w", err)
	}
	derived, err := pbkdf2.Key(sha256.New, password, salt, iterations, pbkdf2HashBytes)
	if err != nil {
		return "", fmt.Errorf("derive pbkdf2 key: %w", err)
	}
	return fmt.Sprintf("%s$%d$%s$%s", pbkdf2Algorithm, iterations, hex.EncodeToString(salt), hex.EncodeToString(derived)), nil
}

// VerifyPassword verifies a plaintext password against a stored pbkdf2_sha256 hash in constant time.
func VerifyPassword(password, encoded string) bool {
	if password == "" || encoded == "" {
		return false
	}
	parts := strings.Split(encoded, "$")
	if len(parts) != 4 || parts[0] != pbkdf2Algorithm {
		return false
	}
	iterations, err := strconv.Atoi(parts[1])
	if err != nil || iterations < MinPBKDF2Iterations || iterations > MaxPBKDF2Iterations {
		return false
	}
	salt, err := hex.DecodeString(parts[2])
	if err != nil || len(salt) < pbkdf2SaltBytes {
		return false
	}
	wantHash, err := hex.DecodeString(parts[3])
	if err != nil || len(wantHash) != pbkdf2HashBytes {
		return false
	}
	gotHash, err := pbkdf2.Key(sha256.New, password, salt, iterations, pbkdf2HashBytes)
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare(gotHash, wantHash) == 1
}

// DummyPasswordVerify performs a constant-work PBKDF2-HMAC-SHA256 derivation (600,000 iterations)
// to prevent timing side channels when a username does not exist.
func DummyPasswordVerify(password string) {
	DummyPasswordVerifyWithIterations(password, DefaultPBKDF2Iterations)
}

// DummyPasswordVerifyWithIterations performs a PBKDF2-HMAC-SHA256 derivation with the given iteration count.
func DummyPasswordVerifyWithIterations(password string, iterations int) {
	if iterations < 1 || iterations > MaxPBKDF2Iterations {
		iterations = DefaultPBKDF2Iterations
	}
	derived, err := pbkdf2.Key(sha256.New, password, dummyPBKDF2Salt, iterations, pbkdf2HashBytes)
	if err != nil {
		return
	}
	_ = subtle.ConstantTimeCompare(derived, derived)
}

// CreateUser validates inputs, hashes password with PBKDF2-SHA256, and inserts a new user.
func CreateUser(ctx context.Context, db *sql.DB, params CreateUserParams) (User, error) {
	if db == nil {
		return User{}, errors.New("database is not initialized")
	}
	username, err := ValidateUsername(params.Username)
	if err != nil {
		return User{}, err
	}
	if !IsValidRole(params.Role) {
		return User{}, ErrInvalidRole
	}
	if err := ValidatePassword(params.Password); err != nil {
		return User{}, err
	}
	displayName := strings.TrimSpace(params.DisplayName)
	if displayName == "" {
		displayName = username
	}
	if utf8.RuneCountInString(displayName) > MaxDisplayNameRunes || strings.ContainsAny(displayName, "\r\n\x00") {
		return User{}, errors.New("invalid display_name")
	}

	pwHash, err := HashPassword(params.Password)
	if err != nil {
		return User{}, err
	}
	now := time.Now().UTC().Truncate(time.Second)
	nowStr := now.Format(time.RFC3339)

	res, err := db.ExecContext(ctx, `
		INSERT INTO users (username, display_name, role, password_hash, session_version, is_active, created_at, updated_at)
		VALUES (?, ?, ?, ?, 1, 1, ?, ?)
	`, username, displayName, params.Role, pwHash, nowStr, nowStr)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique") {
			return User{}, ErrUserExists
		}
		return User{}, fmt.Errorf("insert user: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return User{}, fmt.Errorf("read inserted user id: %w", err)
	}
	return GetUserByID(ctx, db, id)
}

// GetUserByUsername loads a user by username (case-insensitive via schema COLLATE NOCASE).
func GetUserByUsername(ctx context.Context, db *sql.DB, username string) (User, error) {
	if db == nil {
		return User{}, errors.New("database is not initialized")
	}
	trimmed := strings.TrimSpace(username)
	if trimmed == "" {
		return User{}, ErrUserNotFound
	}
	row := db.QueryRowContext(ctx, `
		SELECT id, username, display_name, role, password_hash, session_version, is_active, created_at, updated_at
		FROM users
		WHERE username = ?
	`, trimmed)
	return scanUser(row)
}

// GetUserByID loads a user by primary key ID.
func GetUserByID(ctx context.Context, db *sql.DB, id int64) (User, error) {
	if db == nil {
		return User{}, errors.New("database is not initialized")
	}
	if id <= 0 {
		return User{}, ErrUserNotFound
	}
	row := db.QueryRowContext(ctx, `
		SELECT id, username, display_name, role, password_hash, session_version, is_active, created_at, updated_at
		FROM users
		WHERE id = ?
	`, id)
	return scanUser(row)
}

// ListUsers returns all users ordered by ID ascending.
func ListUsers(ctx context.Context, db *sql.DB) ([]User, error) {
	if db == nil {
		return nil, errors.New("database is not initialized")
	}
	rows, err := db.QueryContext(ctx, `
		SELECT id, username, display_name, role, password_hash, session_version, is_active, created_at, updated_at
		FROM users
		ORDER BY id ASC
	`)
	if err != nil {
		return nil, fmt.Errorf("list users: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []User
	for rows.Next() {
		u, scanErr := scanUser(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// CountUsers returns the total number of users in the users table (both active and inactive).
func CountUsers(ctx context.Context, db *sql.DB) (int, error) {
	if db == nil {
		return 0, errors.New("database is not initialized")
	}
	var cnt int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(1) FROM users`).Scan(&cnt); err != nil {
		return 0, fmt.Errorf("count users: %w", err)
	}
	return cnt, nil
}

// CountActiveUsers returns the count of active users in the users table.
func CountActiveUsers(ctx context.Context, db *sql.DB) (int, error) {
	if db == nil {
		return 0, errors.New("database is not initialized")
	}
	var cnt int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(1) FROM users WHERE is_active = 1`).Scan(&cnt); err != nil {
		return 0, fmt.Errorf("count active users: %w", err)
	}
	return cnt, nil
}

// CountActiveOwners returns the count of active owner accounts in the users table.
func CountActiveOwners(ctx context.Context, db *sql.DB) (int, error) {
	if db == nil {
		return 0, errors.New("database is not initialized")
	}
	var cnt int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(1) FROM users WHERE is_active = 1 AND role = ?`, RoleOwner).Scan(&cnt); err != nil {
		return 0, fmt.Errorf("count active owners: %w", err)
	}
	return cnt, nil
}

// SetUserRole updates the user's role and increments session_version to revoke active sessions.
// Prevents downgrading the last active owner atomically inside a BEGIN IMMEDIATE transaction.
func SetUserRole(ctx context.Context, db *sql.DB, userID int64, role string) error {
	if db == nil {
		return errors.New("database is not initialized")
	}
	if !IsValidRole(role) {
		return ErrInvalidRole
	}

	tx, err := BeginImmediate(ctx, db)
	if err != nil {
		return fmt.Errorf("begin set user role tx: %w", err)
	}
	defer func() {
		if tx != nil {
			_ = tx.Rollback()
		}
	}()

	var curRole string
	var isActiveInt int
	if err := tx.QueryRowContext(ctx, `SELECT role, is_active FROM users WHERE id = ?`, userID).Scan(&curRole, &isActiveInt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrUserNotFound
		}
		return fmt.Errorf("lookup user for role update: %w", err)
	}

	if isActiveInt != 0 && curRole == RoleOwner && role != RoleOwner {
		var owners int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM users WHERE is_active = 1 AND role = ?`, RoleOwner).Scan(&owners); err != nil {
			return fmt.Errorf("count active owners: %w", err)
		}
		if owners <= 1 {
			return ErrLastActiveOwner
		}
	}

	nowStr := time.Now().UTC().Truncate(time.Second).Format(time.RFC3339)
	res, err := tx.ExecContext(ctx, `
		UPDATE users
		SET role = ?, session_version = session_version + 1, updated_at = ?
		WHERE id = ?
	`, role, nowStr, userID)
	if err != nil {
		return fmt.Errorf("update user role: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("check rows affected: %w", err)
	}
	if n == 0 {
		return ErrUserNotFound
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit set user role tx: %w", err)
	}
	tx = nil
	return nil
}

// ResetUserPassword updates the user's password hash and increments session_version.
func ResetUserPassword(ctx context.Context, db *sql.DB, userID int64, newPassword string) error {
	if db == nil {
		return errors.New("database is not initialized")
	}
	if err := ValidatePassword(newPassword); err != nil {
		return err
	}
	pwHash, err := HashPassword(newPassword)
	if err != nil {
		return err
	}
	nowStr := time.Now().UTC().Truncate(time.Second).Format(time.RFC3339)
	res, err := db.ExecContext(ctx, `
		UPDATE users
		SET password_hash = ?, session_version = session_version + 1, updated_at = ?
		WHERE id = ?
	`, pwHash, nowStr, userID)
	if err != nil {
		return fmt.Errorf("reset user password: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("check rows affected: %w", err)
	}
	if n == 0 {
		return ErrUserNotFound
	}
	return nil
}

// SetUserActive enables or disables a user and increments session_version.
// Prevents disabling the last active owner atomically inside a BEGIN IMMEDIATE transaction.
func SetUserActive(ctx context.Context, db *sql.DB, userID int64, active bool) error {
	if db == nil {
		return errors.New("database is not initialized")
	}

	tx, err := BeginImmediate(ctx, db)
	if err != nil {
		return fmt.Errorf("begin set user active tx: %w", err)
	}
	defer func() {
		if tx != nil {
			_ = tx.Rollback()
		}
	}()

	var curRole string
	var curActiveInt int
	if err := tx.QueryRowContext(ctx, `SELECT role, is_active FROM users WHERE id = ?`, userID).Scan(&curRole, &curActiveInt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrUserNotFound
		}
		return fmt.Errorf("lookup user for active toggle: %w", err)
	}

	if !active && curActiveInt != 0 && curRole == RoleOwner {
		var owners int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM users WHERE is_active = 1 AND role = ?`, RoleOwner).Scan(&owners); err != nil {
			return fmt.Errorf("count active owners: %w", err)
		}
		if owners <= 1 {
			return ErrLastActiveOwner
		}
	}

	activeInt := 0
	if active {
		activeInt = 1
	}
	nowStr := time.Now().UTC().Truncate(time.Second).Format(time.RFC3339)
	res, err := tx.ExecContext(ctx, `
		UPDATE users
		SET is_active = ?, session_version = session_version + 1, updated_at = ?
		WHERE id = ?
	`, activeInt, nowStr, userID)
	if err != nil {
		return fmt.Errorf("set user active: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("check rows affected: %w", err)
	}
	if n == 0 {
		return ErrUserNotFound
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit set user active tx: %w", err)
	}
	tx = nil
	return nil
}

// AppendAuditLog inserts one immutable audit_log entry.
func AppendAuditLog(ctx context.Context, db *sql.DB, entry AuditEntry) error {
	if db == nil {
		return errors.New("database is not initialized")
	}
	eventType := strings.TrimSpace(entry.EventType)
	if eventType == "" {
		return errors.New("audit event_type must not be empty")
	}
	actorName := strings.TrimSpace(entry.ActorName)
	if actorName == "" {
		actorName = "system"
	}
	details := strings.TrimSpace(entry.DetailsJSON)
	if details == "" {
		details = "{}"
	} else if !json.Valid([]byte(details)) {
		return errors.New("audit details_json must be valid JSON")
	}
	createdAt := entry.CreatedAt.UTC()
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}

	var actorUserID any
	if entry.ActorUserID != nil && *entry.ActorUserID > 0 {
		actorUserID = *entry.ActorUserID
	}
	var accountID any
	if entry.AccountID != nil && *entry.AccountID > 0 {
		accountID = *entry.AccountID
	}

	if _, err := db.ExecContext(ctx, `
		INSERT INTO audit_log (actor_user_id, actor_name, actor_role, event_type, account_id, details_json, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
	`, actorUserID, actorName, strings.TrimSpace(entry.ActorRole), eventType, accountID, details, createdAt.Format(time.RFC3339)); err != nil {
		return fmt.Errorf("append audit_log: %w", err)
	}
	return nil
}

// ListAuditLog returns the most recent audit_log entries ordered newest first.
func ListAuditLog(ctx context.Context, db *sql.DB, limit int) ([]AuditEntry, error) {
	if db == nil {
		return nil, errors.New("database is not initialized")
	}
	if limit <= 0 {
		limit = defaultAuditLimit
	}
	if limit > maxAuditLimit {
		limit = maxAuditLimit
	}

	rows, err := db.QueryContext(ctx, `
		SELECT id, actor_user_id, actor_name, actor_role, event_type, account_id, details_json, created_at
		FROM audit_log
		ORDER BY created_at DESC, id DESC
		LIMIT ?
	`, limit)
	if err != nil {
		return nil, fmt.Errorf("list audit_log: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []AuditEntry
	for rows.Next() {
		var (
			e         AuditEntry
			actorID   sql.NullInt64
			accountID sql.NullInt64
			createdAt string
		)
		if err := rows.Scan(&e.ID, &actorID, &e.ActorName, &e.ActorRole, &e.EventType, &accountID, &e.DetailsJSON, &createdAt); err != nil {
			return nil, fmt.Errorf("scan audit_log: %w", err)
		}
		if actorID.Valid {
			v := actorID.Int64
			e.ActorUserID = &v
		}
		if accountID.Valid {
			v := accountID.Int64
			e.AccountID = &v
		}
		if t, err := time.Parse(time.RFC3339, createdAt); err == nil {
			e.CreatedAt = t.UTC()
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanUser(row rowScanner) (User, error) {
	var (
		u         User
		activeInt int
		createdAt string
		updatedAt string
	)
	if err := row.Scan(
		&u.ID, &u.Username, &u.DisplayName, &u.Role,
		&u.PasswordHash, &u.SessionVersion, &activeInt,
		&createdAt, &updatedAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return User{}, ErrUserNotFound
		}
		return User{}, fmt.Errorf("scan user: %w", err)
	}
	u.IsActive = activeInt != 0
	if t, err := time.Parse(time.RFC3339, createdAt); err == nil {
		u.CreatedAt = t.UTC()
	}
	if t, err := time.Parse(time.RFC3339, updatedAt); err == nil {
		u.UpdatedAt = t.UTC()
	}
	return u, nil
}
