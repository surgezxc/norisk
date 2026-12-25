package backup

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"

	"norisk/internal/domain"
	"norisk/internal/storage"
)

const (
	// KeyBytes is the required AES-256 key length in bytes.
	KeyBytes = 32
	// EnvBackupKey is the environment variable holding the AES-256 backup key (raw 32 bytes or 64 hex chars).
	EnvBackupKey = "NORISK_BACKUP_KEY"

	envelopeMagic   = "NRBK"
	envelopeVersion = uint8(1)
	nonceSize       = 12
	tombstoneVer    = 1
)

var (
	// ErrInvalidEnvelope is returned when ciphertext magic, version, or tag verification fails.
	ErrInvalidEnvelope = errors.New("invalid or corrupted backup envelope (or wrong key)")
	// ErrTargetDBExists is returned by Restore when DBPath exists and Force is false.
	ErrTargetDBExists = errors.New("target database already exists (pass --force to overwrite)")
)

// TombstoneFile is the encrypted JSON payload storing erased external_id hashes across backups.
type TombstoneFile struct {
	Version     int      `json:"version"`
	PIIHashSalt string   `json:"pii_hash_salt"`
	ExtraSalts  []string `json:"extra_salts,omitempty"`
	Hashes      []string `json:"hashes"`
}

// BackupOptions configures hot encrypted SQLite backup.
type BackupOptions struct {
	DBPath            string
	OutPath           string
	KeyFile           string
	InitKey           bool
	Key               []byte // optional explicit 32-byte key (overrides KeyFile/env when non-empty)
	TombstonesOutPath string
	RetentionDays     int
	Now               func() time.Time
}

// BackupResult reports hot backup outcome without exposing keys or PII.
type BackupResult struct {
	OutPath           string
	TombstonesOutPath string
	KeyInitialized    bool
	TombstonesCount   int
	PrunedBackups     int
	SizeBytes         int64
	IntegrityOK       bool
}

// RestoreOptions configures encrypted SQLite restore with 152-FZ tombstone replay.
type RestoreOptions struct {
	InPath         string
	DBPath         string
	KeyFile        string
	Key            []byte // optional explicit 32-byte key (overrides KeyFile/env when non-empty)
	TombstonesPath string
	Force          bool
	Now            func() time.Time
}

// RestoreResult reports restore and 152-FZ replay outcome.
type RestoreResult struct {
	RestoredPath           string
	TombstonesTotal        int
	ReplayedErasedAccounts int
	IntegrityOK            bool
}

// InitKey generates a 32-byte random AES-256 key file with 0600 permissions (failing if it already exists).
func InitKey(path string) ([]byte, error) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return nil, errors.New("key file path must not be empty")
	}
	if dir := filepath.Dir(trimmed); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("create key directory: %w", err)
		}
	}
	key := make([]byte, KeyBytes)
	if _, err := rand.Read(key); err != nil {
		return nil, fmt.Errorf("generate backup key: %w", err)
	}
	f, err := os.OpenFile(trimmed, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, fmt.Errorf("create key file: %w", err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(trimmed)
		}
	}()
	if _, err := f.Write(key); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("write key file: %w", err)
	}
	if err := f.Close(); err != nil {
		return nil, fmt.Errorf("close key file: %w", err)
	}
	cleanup = false
	return key, nil
}

// LoadOrInitKey loads a 32-byte key from keyFile (or creates it if initIfMissing=true),
// or from NORISK_BACKUP_KEY when keyFile is empty.
func LoadOrInitKey(keyFile string, initIfMissing bool) ([]byte, bool, error) {
	trimmed := strings.TrimSpace(keyFile)
	if trimmed != "" {
		info, err := os.Stat(trimmed)
		if err == nil {
			if perm := info.Mode().Perm(); perm&0o077 != 0 {
				return nil, false, fmt.Errorf("key file %s has overly permissive permissions %04o; run: chmod 600 %s", trimmed, perm, trimmed)
			}
			raw, rErr := os.ReadFile(trimmed)
			if rErr != nil {
				return nil, false, fmt.Errorf("read key file: %w", rErr)
			}
			key, pErr := ParseKeyMaterial(raw)
			if pErr != nil {
				return nil, false, fmt.Errorf("invalid key file: %w", pErr)
			}
			return key, false, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return nil, false, fmt.Errorf("stat key file: %w", err)
		}
		if !initIfMissing {
			return nil, false, errors.New("key file does not exist (pass --init-key to create it)")
		}
		key, iErr := InitKey(trimmed)
		if iErr != nil {
			return nil, false, iErr
		}
		return key, true, nil
	}

	rawEnv := os.Getenv(EnvBackupKey)
	if rawEnv == "" {
		return nil, false, fmt.Errorf("--key-file or %s is required", EnvBackupKey)
	}
	key, err := ParseKeyMaterial([]byte(rawEnv))
	if err != nil {
		return nil, false, fmt.Errorf("invalid %s: %w", EnvBackupKey, err)
	}
	return key, false, nil
}

// ParseKeyMaterial accepts either raw 32 bytes or a 64-character hex string (trimmed of whitespace).
func ParseKeyMaterial(raw []byte) ([]byte, error) {
	if len(raw) == KeyBytes {
		out := make([]byte, KeyBytes)
		copy(out, raw)
		return out, nil
	}
	trimmed := strings.TrimSpace(string(raw))
	if len(trimmed) == KeyBytes*2 {
		decoded, err := hex.DecodeString(trimmed)
		if err != nil {
			return nil, fmt.Errorf("decode hex key: %w", err)
		}
		if len(decoded) == KeyBytes {
			return decoded, nil
		}
	}
	return nil, fmt.Errorf("backup key must be exactly %d raw bytes or %d hex characters", KeyBytes, KeyBytes*2)
}

// Encrypt seals plaintext using AES-256-GCM with the NRBK v1 envelope format.
func Encrypt(key, plaintext []byte) ([]byte, error) {
	if len(key) != KeyBytes {
		return nil, fmt.Errorf("invalid key length %d: expected %d bytes", len(key), KeyBytes)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("init AES cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("init GCM: %w", err)
	}

	nonce := make([]byte, nonceSize)
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, fmt.Errorf("generate nonce: %w", err)
	}

	header := make([]byte, 0, len(envelopeMagic)+1)
	header = append(header, envelopeMagic...)
	header = append(header, envelopeVersion)

	out := make([]byte, 0, len(header)+nonceSize+len(plaintext)+gcm.Overhead())
	out = append(out, header...)
	out = append(out, nonce...)
	out = gcm.Seal(out, nonce, plaintext, header)
	return out, nil
}

// Decrypt verifies and decrypts an NRBK v1 AES-256-GCM envelope.
func Decrypt(key, data []byte) ([]byte, error) {
	if len(key) != KeyBytes {
		return nil, fmt.Errorf("invalid key length %d: expected %d bytes", len(key), KeyBytes)
	}
	headerLen := len(envelopeMagic) + 1
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("init AES cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("init GCM: %w", err)
	}

	minLen := headerLen + nonceSize + gcm.Overhead()
	if len(data) < minLen {
		return nil, ErrInvalidEnvelope
	}
	if string(data[:len(envelopeMagic)]) != envelopeMagic {
		return nil, ErrInvalidEnvelope
	}
	if data[len(envelopeMagic)] != envelopeVersion {
		return nil, fmt.Errorf("%w: unsupported version %d", ErrInvalidEnvelope, data[len(envelopeMagic)])
	}

	header := data[:headerLen]
	nonce := data[headerLen : headerLen+nonceSize]
	ciphertext := data[headerLen+nonceSize:]

	plaintext, err := gcm.Open(nil, nonce, ciphertext, header)
	if err != nil {
		return nil, ErrInvalidEnvelope
	}
	return plaintext, nil
}

// Backup performs a consistent hot backup of a live WAL SQLite database using VACUUM INTO,
// verifies PRAGMA integrity_check == "ok", encrypts it with AES-256-GCM atomically,
// optionally exports & merges encrypted 152-FZ tombstones, and prunes old backups by retention.
func Backup(ctx context.Context, opts BackupOptions) (BackupResult, error) {
	dbPath := strings.TrimSpace(opts.DBPath)
	outPath := strings.TrimSpace(opts.OutPath)
	tombstonesOut := strings.TrimSpace(opts.TombstonesOutPath)

	if dbPath == "" {
		return BackupResult{}, errors.New("--db is required")
	}
	if outPath == "" {
		return BackupResult{}, errors.New("--out is required")
	}
	if opts.RetentionDays < 0 {
		return BackupResult{}, errors.New("--retention-days must be >= 0")
	}

	dbInfo, err := os.Stat(dbPath)
	if err != nil {
		return BackupResult{}, fmt.Errorf("stat source database: %w", err)
	}
	if dbInfo.IsDir() {
		return BackupResult{}, fmt.Errorf("source database path %q is a directory", dbPath)
	}

	var key []byte
	var keyInit bool
	if len(opts.Key) > 0 {
		key, err = ParseKeyMaterial(opts.Key)
		if err != nil {
			return BackupResult{}, err
		}
	} else {
		key, keyInit, err = LoadOrInitKey(opts.KeyFile, opts.InitKey)
		if err != nil {
			return BackupResult{}, err
		}
	}

	outDir := filepath.Dir(outPath)
	if outDir != "" && outDir != "." {
		if err := os.MkdirAll(outDir, 0o750); err != nil {
			return BackupResult{}, fmt.Errorf("create backup directory: %w", err)
		}
	}

	db, err := storage.Open(ctx, dbPath)
	if err != nil {
		return BackupResult{}, fmt.Errorf("open source database: %w", err)
	}
	defer func() { _ = db.Close() }()

	tmpDir, err := os.MkdirTemp(outDir, ".norisk-backup-work-*")
	if err != nil {
		return BackupResult{}, fmt.Errorf("create temp backup dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()
	_ = os.Chmod(tmpDir, 0o700)

	dumpPath := filepath.Join(tmpDir, "snapshot.sqlite")
	if _, err := db.ExecContext(ctx, `VACUUM INTO ?`, dumpPath); err != nil {
		return BackupResult{}, fmt.Errorf("VACUUM INTO temp dump: %w", err)
	}
	if err := os.Chmod(dumpPath, 0o600); err != nil {
		return BackupResult{}, fmt.Errorf("chmod temp dump: %w", err)
	}

	if err := checkSQLiteIntegrity(ctx, dumpPath); err != nil {
		return BackupResult{}, fmt.Errorf("backup dump integrity check: %w", err)
	}

	dumpBytes, err := os.ReadFile(dumpPath)
	if err != nil {
		return BackupResult{}, fmt.Errorf("read temp dump: %w", err)
	}
	encrypted, err := Encrypt(key, dumpBytes)
	if err != nil {
		return BackupResult{}, fmt.Errorf("encrypt backup: %w", err)
	}
	if err := writeFileAtomic(outPath, encrypted, 0o600); err != nil {
		return BackupResult{}, fmt.Errorf("write encrypted backup: %w", err)
	}

	res := BackupResult{
		OutPath:           outPath,
		TombstonesOutPath: tombstonesOut,
		KeyInitialized:    keyInit,
		SizeBytes:         int64(len(encrypted)),
		IntegrityOK:       true,
	}

	if tombstonesOut != "" {
		cnt, tErr := exportAndMergeTombstones(ctx, db, tombstonesOut, key)
		if tErr != nil {
			return BackupResult{}, tErr
		}
		res.TombstonesCount = cnt
	}

	if opts.RetentionDays > 0 {
		nowFn := opts.Now
		if nowFn == nil {
			nowFn = func() time.Time { return time.Now().UTC() }
		}
		pruned, pErr := pruneOldBackups(outPath, tombstonesOut, opts.RetentionDays, nowFn())
		if pErr != nil {
			return BackupResult{}, pErr
		}
		res.PrunedBackups = pruned
	}

	return res, nil
}

// Restore decrypts an NRBK v1 backup, verifies integrity_check, replays all 152-FZ tombstones
// (from both --tombstones and any pre-existing target DB), runs VACUUM + wal_checkpoint(TRUNCATE),
// and atomically replaces DBPath with 0600 permissions.
func Restore(ctx context.Context, opts RestoreOptions) (RestoreResult, error) {
	inPath := strings.TrimSpace(opts.InPath)
	dbPath := strings.TrimSpace(opts.DBPath)
	tombstonesPath := strings.TrimSpace(opts.TombstonesPath)

	if inPath == "" {
		return RestoreResult{}, errors.New("--in is required")
	}
	if dbPath == "" {
		return RestoreResult{}, errors.New("--db is required")
	}

	var key []byte
	var err error
	if len(opts.Key) > 0 {
		key, err = ParseKeyMaterial(opts.Key)
		if err != nil {
			return RestoreResult{}, err
		}
	} else {
		key, _, err = LoadOrInitKey(opts.KeyFile, false)
		if err != nil {
			return RestoreResult{}, err
		}
	}

	targetExists := false
	if info, statErr := os.Stat(dbPath); statErr == nil {
		if info.IsDir() {
			return RestoreResult{}, fmt.Errorf("target db path %q is a directory", dbPath)
		}
		if !opts.Force {
			return RestoreResult{}, ErrTargetDBExists
		}
		targetExists = true
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return RestoreResult{}, fmt.Errorf("stat target database: %w", statErr)
	}

	encBytes, err := os.ReadFile(inPath)
	if err != nil {
		return RestoreResult{}, fmt.Errorf("read backup file: %w", err)
	}
	plainBytes, err := Decrypt(key, encBytes)
	if err != nil {
		return RestoreResult{}, fmt.Errorf("decrypt backup: %w", err)
	}

	dbDir := filepath.Dir(dbPath)
	if dbDir != "" && dbDir != "." {
		if err := os.MkdirAll(dbDir, 0o750); err != nil {
			return RestoreResult{}, fmt.Errorf("create target db directory: %w", err)
		}
	}

	tmpFile, err := os.CreateTemp(dbDir, ".norisk-restore-*.db")
	if err != nil {
		return RestoreResult{}, fmt.Errorf("create temp restore db: %w", err)
	}
	tmpDBPath := tmpFile.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpDBPath)
			_ = os.Remove(tmpDBPath + "-wal")
			_ = os.Remove(tmpDBPath + "-shm")
		}
	}()

	if _, err := tmpFile.Write(plainBytes); err != nil {
		_ = tmpFile.Close()
		return RestoreResult{}, fmt.Errorf("write temp restore db: %w", err)
	}
	if err := tmpFile.Chmod(0o600); err != nil {
		_ = tmpFile.Close()
		return RestoreResult{}, fmt.Errorf("chmod temp restore db: %w", err)
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return RestoreResult{}, fmt.Errorf("sync temp restore db: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return RestoreResult{}, fmt.Errorf("close temp restore db: %w", err)
	}

	if err := checkSQLiteIntegrity(ctx, tmpDBPath); err != nil {
		return RestoreResult{}, fmt.Errorf("restored db integrity check: %w", err)
	}

	// Collect union of all 152-FZ tombstones and salts before modifying restored DB.
	hashSet := make(map[string]struct{})
	saltSet := make(map[string]struct{})

	if tombstonesPath != "" {
		tf, tErr := loadEncryptedTombstones(tombstonesPath, key)
		if tErr != nil {
			return RestoreResult{}, fmt.Errorf("load tombstones file: %w", tErr)
		}
		if tf.PIIHashSalt != "" {
			saltSet[tf.PIIHashSalt] = struct{}{}
		}
		for _, es := range tf.ExtraSalts {
			if es != "" {
				saltSet[es] = struct{}{}
			}
		}
		for _, h := range tf.Hashes {
			if h != "" {
				hashSet[h] = struct{}{}
			}
		}
	}

	if targetExists {
		curSalt, curExtraSalts, curHashes, cErr := readExistingDBTombstones(ctx, dbPath)
		if cErr != nil {
			return RestoreResult{}, fmt.Errorf("read existing target db tombstones: %w", cErr)
		}
		if curSalt != "" {
			saltSet[curSalt] = struct{}{}
		}
		for _, es := range curExtraSalts {
			if es != "" {
				saltSet[es] = struct{}{}
			}
		}
		for _, h := range curHashes {
			if h != "" {
				hashSet[h] = struct{}{}
			}
		}
	}

	nowFn := opts.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	nowStr := domain.FormatUTC(nowFn())

	restoredDB, err := storage.Open(ctx, tmpDBPath)
	if err != nil {
		return RestoreResult{}, fmt.Errorf("open restored db: %w", err)
	}

	replayedCount, totalTombstones, replayErr := replayTombstones(ctx, restoredDB, hashSet, saltSet, nowStr)
	if replayErr != nil {
		_ = restoredDB.Close()
		return RestoreResult{}, replayErr
	}

	// Purge deleted/overwritten PII pages from main DB and WAL (152-FZ).
	if _, err := restoredDB.ExecContext(ctx, `PRAGMA secure_delete = ON;`); err != nil {
		_ = restoredDB.Close()
		return RestoreResult{}, fmt.Errorf("enable secure_delete before vacuum: %w", err)
	}
	if _, err := restoredDB.ExecContext(ctx, `VACUUM;`); err != nil {
		_ = restoredDB.Close()
		return RestoreResult{}, fmt.Errorf("vacuum restored db: %w", err)
	}
	var busy, logFrames, checkpointed int
	if err := restoredDB.QueryRowContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE);`).Scan(&busy, &logFrames, &checkpointed); err != nil {
		_ = restoredDB.Close()
		return RestoreResult{}, fmt.Errorf("wal_checkpoint(TRUNCATE) restored db: %w", err)
	}
	if busy != 0 {
		_ = restoredDB.Close()
		return RestoreResult{}, fmt.Errorf("wal_checkpoint(TRUNCATE) busy (%d): WAL could not be fully truncated", busy)
	}
	if err := restoredDB.Close(); err != nil {
		return RestoreResult{}, fmt.Errorf("close restored db: %w", err)
	}

	_ = os.Remove(tmpDBPath + "-wal")
	_ = os.Remove(tmpDBPath + "-shm")
	if err := os.Chmod(tmpDBPath, 0o600); err != nil {
		return RestoreResult{}, fmt.Errorf("chmod final restored db: %w", err)
	}

	if err := os.Rename(tmpDBPath, dbPath); err != nil {
		return RestoreResult{}, fmt.Errorf("replace target database: %w", err)
	}
	cleanupTmp = false
	_ = os.Remove(dbPath + "-wal")
	_ = os.Remove(dbPath + "-shm")
	if err := os.Chmod(dbPath, 0o600); err != nil {
		return RestoreResult{}, fmt.Errorf("chmod target database: %w", err)
	}

	return RestoreResult{
		RestoredPath:           dbPath,
		TombstonesTotal:        totalTombstones,
		ReplayedErasedAccounts: replayedCount,
		IntegrityOK:            true,
	}, nil
}

func replayTombstones(
	ctx context.Context,
	db *sql.DB,
	externalHashes map[string]struct{},
	externalSalts map[string]struct{},
	nowStr string,
) (replayed int, totalTombstones int, err error) {
	tx, err := storage.BeginImmediate(ctx, db)
	if err != nil {
		return 0, 0, fmt.Errorf("begin replay tx: %w", err)
	}
	defer func() {
		if tx != nil {
			_ = tx.Rollback()
		}
	}()

	if _, err := tx.ExecContext(ctx, `PRAGMA secure_delete = ON;`); err != nil {
		return 0, 0, fmt.Errorf("enable secure_delete in replay tx: %w", err)
	}

	restoredSalt, err := storage.GetPIIHashSaltTx(ctx, tx)
	if err != nil {
		return 0, 0, fmt.Errorf("load restored pii_hash_salt: %w", err)
	}
	existingExtraSalts, err := storage.GetPIIHashExtraSaltsTx(ctx, tx)
	if err != nil {
		return 0, 0, fmt.Errorf("load restored pii_hash_extra_salts: %w", err)
	}
	allExtraSalts := make([]string, 0, len(externalSalts)+len(existingExtraSalts))
	for s := range externalSalts {
		if s != "" && s != restoredSalt {
			allExtraSalts = append(allExtraSalts, s)
		}
	}
	for _, s := range existingExtraSalts {
		if s != "" && s != restoredSalt {
			allExtraSalts = append(allExtraSalts, s)
		}
	}
	if err := storage.SavePIIHashExtraSaltsTx(ctx, tx, restoredSalt, allExtraSalts); err != nil {
		return 0, 0, fmt.Errorf("save restored pii_hash_extra_salts: %w", err)
	}

	allHashes := make(map[string]struct{}, len(externalHashes))
	for h := range externalHashes {
		allHashes[h] = struct{}{}
		if _, err := tx.ExecContext(ctx, `
			INSERT OR IGNORE INTO erased_external_ids (external_id_hash, erased_at)
			VALUES (?, ?)
		`, h, nowStr); err != nil {
			return 0, 0, fmt.Errorf("insert replayed tombstone: %w", err)
		}
	}

	// Also include tombstones already inside the backup itself.
	existingRows, err := tx.QueryContext(ctx, `SELECT external_id_hash FROM erased_external_ids`)
	if err != nil {
		return 0, 0, fmt.Errorf("query existing tombstones in restored db: %w", err)
	}
	for existingRows.Next() {
		var h string
		if sErr := existingRows.Scan(&h); sErr != nil {
			_ = existingRows.Close()
			return 0, 0, fmt.Errorf("scan tombstone: %w", sErr)
		}
		if h != "" {
			allHashes[h] = struct{}{}
		}
	}
	if err := existingRows.Err(); err != nil {
		_ = existingRows.Close()
		return 0, 0, err
	}
	_ = existingRows.Close()

	if len(allHashes) > 0 {
		salts := make([]string, 0, 1+len(allExtraSalts))
		if restoredSalt != "" {
			salts = append(salts, restoredSalt)
		}
		seenSalt := map[string]struct{}{restoredSalt: {}}
		for _, s := range allExtraSalts {
			if s == "" {
				continue
			}
			if _, ok := seenSalt[s]; !ok {
				seenSalt[s] = struct{}{}
				salts = append(salts, s)
			}
		}

		type accountCandidate struct {
			id    int64
			extID string
		}
		var candidates []accountCandidate
		accRows, err := tx.QueryContext(ctx, `SELECT id, external_id FROM accounts WHERE erased_at IS NULL ORDER BY id ASC`)
		if err != nil {
			return 0, 0, fmt.Errorf("query non-erased accounts for replay: %w", err)
		}
		for accRows.Next() {
			var c accountCandidate
			if sErr := accRows.Scan(&c.id, &c.extID); sErr != nil {
				_ = accRows.Close()
				return 0, 0, fmt.Errorf("scan account for replay: %w", sErr)
			}
			candidates = append(candidates, c)
		}
		if err := accRows.Err(); err != nil {
			_ = accRows.Close()
			return 0, 0, err
		}
		_ = accRows.Close()

		for _, acc := range candidates {
			matched := false
			for _, s := range salts {
				if _, ok := allHashes[storage.HashExternalID(s, acc.extID)]; ok {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}

			// Ensure hash under restoredSalt is also recorded so future imports stay blocked.
			restoredHash := storage.HashExternalID(restoredSalt, acc.extID)
			allHashes[restoredHash] = struct{}{}
			if _, err := tx.ExecContext(ctx, `
				INSERT OR REPLACE INTO erased_external_ids (external_id_hash, erased_at)
				VALUES (?, ?)
			`, restoredHash, nowStr); err != nil {
				return 0, 0, fmt.Errorf("record restored tombstone for account %d: %w", acc.id, err)
			}

			erasedExtID, genErr := randomErasedExternalID()
			if genErr != nil {
				return 0, 0, fmt.Errorf("generate erased account external_id: %w", genErr)
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE accounts
				SET external_id = ?, display_name = NULL, email = NULL, phone = NULL, erased_at = ?, updated_at = ?
				WHERE id = ?
			`, erasedExtID, nowStr, nowStr, acc.id); err != nil {
				return 0, 0, fmt.Errorf("erase replayed account %d: %w", acc.id, err)
			}

			svcRows, err := tx.QueryContext(ctx, `SELECT id FROM services WHERE account_id = ? ORDER BY id ASC`, acc.id)
			if err != nil {
				return 0, 0, fmt.Errorf("query services for replayed account %d: %w", acc.id, err)
			}
			var serviceIDs []int64
			for svcRows.Next() {
				var sid int64
				if sErr := svcRows.Scan(&sid); sErr != nil {
					_ = svcRows.Close()
					return 0, 0, fmt.Errorf("scan service id for replayed account %d: %w", acc.id, sErr)
				}
				serviceIDs = append(serviceIDs, sid)
			}
			if err := svcRows.Err(); err != nil {
				_ = svcRows.Close()
				return 0, 0, err
			}
			_ = svcRows.Close()

			for _, sid := range serviceIDs {
				erasedSvcExtID, svcGenErr := randomErasedExternalID()
				if svcGenErr != nil {
					return 0, 0, fmt.Errorf("generate erased service external_id: %w", svcGenErr)
				}
				if _, err := tx.ExecContext(ctx, `
					UPDATE services
					SET external_id = ?, plan_name = ''
					WHERE id = ?
				`, erasedSvcExtID, sid); err != nil {
					return 0, 0, fmt.Errorf("erase replayed service %d for account %d: %w", sid, acc.id, err)
				}
			}

			if _, err := tx.ExecContext(ctx, `
				UPDATE action_logs
				SET note = NULL
				WHERE account_id = ?
			`, acc.id); err != nil {
				return 0, 0, fmt.Errorf("clear action_logs notes for account %d: %w", acc.id, err)
			}

			if _, err := tx.ExecContext(ctx, `
				UPDATE work_assignments
				SET is_active = 0
				WHERE account_id = ?
			`, acc.id); err != nil {
				return 0, 0, fmt.Errorf("deactivate work_assignments for account %d: %w", acc.id, err)
			}

			if _, err := tx.ExecContext(ctx, `
				DELETE FROM account_cohorts
				WHERE account_id = ?
			`, acc.id); err != nil {
				return 0, 0, fmt.Errorf("delete account_cohorts for account %d: %w", acc.id, err)
			}

			replayed++
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, 0, fmt.Errorf("commit replay tx: %w", err)
	}
	tx = nil
	return replayed, len(allHashes), nil
}

func randomErasedExternalID() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return "erased:" + hex.EncodeToString(buf), nil
}

func checkSQLiteIntegrity(ctx context.Context, dbPath string) error {
	dsn := dbPath + "?_pragma=query_only(1)&_pragma=busy_timeout(5000)"
	if strings.Contains(dbPath, "?") {
		dsn = dbPath + "&_pragma=query_only(1)&_pragma=busy_timeout(5000)"
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return fmt.Errorf("open sqlite for integrity_check: %w", err)
	}
	defer func() { _ = db.Close() }()

	rows, err := db.QueryContext(ctx, `PRAGMA integrity_check;`)
	if err != nil {
		return fmt.Errorf("run PRAGMA integrity_check: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var msgs []string
	for rows.Next() {
		var msg string
		if sErr := rows.Scan(&msg); sErr != nil {
			return fmt.Errorf("scan integrity_check: %w", sErr)
		}
		msgs = append(msgs, msg)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(msgs) != 1 || !strings.EqualFold(strings.TrimSpace(msgs[0]), "ok") {
		return fmt.Errorf("integrity_check failed: %s", strings.Join(msgs, "; "))
	}
	return nil
}

func readExistingDBTombstones(ctx context.Context, dbPath string) (string, []string, []string, error) {
	dsn := dbPath + "?_pragma=query_only(1)&_pragma=busy_timeout(5000)"
	if strings.Contains(dbPath, "?") {
		dsn = dbPath + "&_pragma=query_only(1)&_pragma=busy_timeout(5000)"
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return "", nil, nil, err
	}
	defer func() { _ = db.Close() }()

	var salt string
	err = db.QueryRowContext(ctx, `SELECT value FROM app_meta WHERE key = ?`, storage.MetaKeyPIIHashSalt).Scan(&salt)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		if strings.Contains(err.Error(), "no such table") {
			return "", nil, nil, nil
		}
		return "", nil, nil, err
	}

	var extraSalts []string
	var extraRaw string
	exErr := db.QueryRowContext(ctx, `SELECT value FROM app_meta WHERE key = ?`, storage.MetaKeyPIIHashExtraSalts).Scan(&extraRaw)
	if exErr == nil && strings.TrimSpace(extraRaw) != "" {
		parsed, pErr := storage.ParseExtraSaltsJSON(extraRaw)
		if pErr != nil {
			return "", nil, nil, pErr
		}
		extraSalts = parsed
	} else if exErr != nil && !errors.Is(exErr, sql.ErrNoRows) && !strings.Contains(exErr.Error(), "no such table") {
		return "", nil, nil, exErr
	}

	rows, err := db.QueryContext(ctx, `SELECT external_id_hash FROM erased_external_ids`)
	if err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return salt, extraSalts, nil, nil
		}
		return "", nil, nil, err
	}
	defer func() { _ = rows.Close() }()

	var hashes []string
	for rows.Next() {
		var h string
		if sErr := rows.Scan(&h); sErr != nil {
			return "", nil, nil, sErr
		}
		if h != "" {
			hashes = append(hashes, h)
		}
	}
	return salt, extraSalts, hashes, rows.Err()
}

func exportAndMergeTombstones(ctx context.Context, db *sql.DB, path string, key []byte) (int, error) {
	var salt string
	err := db.QueryRowContext(ctx, `SELECT value FROM app_meta WHERE key = ?`, storage.MetaKeyPIIHashSalt).Scan(&salt)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("read pii_hash_salt: %w", err)
	}

	hashSet := make(map[string]struct{})
	extraSaltSet := make(map[string]struct{})

	var extraRaw string
	exErr := db.QueryRowContext(ctx, `SELECT value FROM app_meta WHERE key = ?`, storage.MetaKeyPIIHashExtraSalts).Scan(&extraRaw)
	if exErr == nil && strings.TrimSpace(extraRaw) != "" {
		parsed, pErr := storage.ParseExtraSaltsJSON(extraRaw)
		if pErr != nil {
			return 0, pErr
		}
		for _, es := range parsed {
			if es != "" && es != salt {
				extraSaltSet[es] = struct{}{}
			}
		}
	} else if exErr != nil && !errors.Is(exErr, sql.ErrNoRows) {
		return 0, fmt.Errorf("read pii_hash_extra_salts: %w", exErr)
	}

	rows, err := db.QueryContext(ctx, `SELECT external_id_hash FROM erased_external_ids`)
	if err != nil {
		return 0, fmt.Errorf("query erased_external_ids: %w", err)
	}
	for rows.Next() {
		var h string
		if sErr := rows.Scan(&h); sErr != nil {
			_ = rows.Close()
			return 0, fmt.Errorf("scan erased_external_id_hash: %w", sErr)
		}
		if h != "" {
			hashSet[h] = struct{}{}
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, err
	}
	_ = rows.Close()

	// Merge with pre-existing encrypted tombstones file so deleted IDs are never lost.
	if _, statErr := os.Stat(path); statErr == nil {
		prev, lErr := loadEncryptedTombstones(path, key)
		if lErr != nil {
			return 0, fmt.Errorf("merge existing tombstones %s: %w", path, lErr)
		}
		if prev.PIIHashSalt != "" && prev.PIIHashSalt != salt {
			extraSaltSet[prev.PIIHashSalt] = struct{}{}
		}
		for _, es := range prev.ExtraSalts {
			if es != "" && es != salt {
				extraSaltSet[es] = struct{}{}
			}
		}
		for _, h := range prev.Hashes {
			if h != "" {
				hashSet[h] = struct{}{}
			}
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return 0, fmt.Errorf("stat existing tombstones: %w", statErr)
	}

	hashes := make([]string, 0, len(hashSet))
	for h := range hashSet {
		hashes = append(hashes, h)
	}
	sort.Strings(hashes)

	extraSalts := make([]string, 0, len(extraSaltSet))
	for s := range extraSaltSet {
		extraSalts = append(extraSalts, s)
	}
	sort.Strings(extraSalts)

	tf := TombstoneFile{
		Version:     tombstoneVer,
		PIIHashSalt: salt,
		ExtraSalts:  extraSalts,
		Hashes:      hashes,
	}
	rawJSON, err := json.MarshalIndent(tf, "", "  ")
	if err != nil {
		return 0, fmt.Errorf("marshal tombstones JSON: %w", err)
	}
	enc, err := Encrypt(key, rawJSON)
	if err != nil {
		return 0, fmt.Errorf("encrypt tombstones: %w", err)
	}
	if err := writeFileAtomic(path, enc, 0o600); err != nil {
		return 0, fmt.Errorf("write encrypted tombstones: %w", err)
	}
	return len(hashes), nil
}

func loadEncryptedTombstones(path string, key []byte) (TombstoneFile, error) {
	enc, err := os.ReadFile(path)
	if err != nil {
		return TombstoneFile{}, err
	}
	plain, err := Decrypt(key, enc)
	if err != nil {
		return TombstoneFile{}, err
	}
	var tf TombstoneFile
	if err := json.Unmarshal(plain, &tf); err != nil {
		return TombstoneFile{}, fmt.Errorf("parse tombstones JSON: %w", err)
	}
	return tf, nil
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return err
		}
	}
	tmpFile, err := os.CreateTemp(dir, ".norisk-atomic-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := tmpFile.Chmod(perm); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := tmpFile.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func pruneOldBackups(outPath, tombstonesOut string, retentionDays int, now time.Time) (int, error) {
	dir := filepath.Dir(outPath)
	outBase := filepath.Base(outPath)
	tombBase := ""
	if tombstonesOut != "" && filepath.Dir(tombstonesOut) == dir {
		tombBase = filepath.Base(tombstonesOut)
	}

	ext := strings.ToLower(filepath.Ext(outBase))
	if ext != ".nrbk" && ext != ".enc" {
		return 0, nil
	}
	prefix := backupRetentionPrefix(outBase)
	cutoff := now.Add(-time.Duration(retentionDays) * 24 * time.Hour)

	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, fmt.Errorf("read backup dir for retention: %w", err)
	}

	pruned := 0
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if name == outBase || (tombBase != "" && name == tombBase) {
			continue
		}
		lower := strings.ToLower(name)
		// Never touch tombstones files.
		if strings.Contains(lower, "tombstone") {
			continue
		}
		if strings.ToLower(filepath.Ext(name)) != ext {
			continue
		}
		if prefix != "" && !strings.HasPrefix(name, prefix) {
			continue
		}
		info, iErr := entry.Info()
		if iErr != nil {
			continue
		}
		if info.ModTime().Before(cutoff) {
			if rErr := os.Remove(filepath.Join(dir, name)); rErr != nil {
				return pruned, fmt.Errorf("prune old backup %s: %w", name, rErr)
			}
			pruned++
		}
	}
	return pruned, nil
}

// backupRetentionPrefix extracts the leading non-digit prefix of a backup filename
// (e.g. "norisk-2026-12-01.nrbk" -> "norisk-").
func backupRetentionPrefix(base string) string {
	stem := strings.TrimSuffix(base, filepath.Ext(base))
	for i, r := range stem {
		if unicode.IsDigit(r) {
			return stem[:i]
		}
	}
	return ""
}
