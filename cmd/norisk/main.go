package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"norisk/internal/anonymize"
	"norisk/internal/backup"
	"norisk/internal/backtest"
	"norisk/internal/billmanager"
	"norisk/internal/config"
	"norisk/internal/domain"
	"norisk/internal/ingest"
	"norisk/internal/notify"
	"norisk/internal/storage"
	"norisk/internal/web"
)

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "anonymize":
			if err := runAnonymize(os.Args[2:], os.Stdout, os.Stderr); err != nil {
				fmt.Fprintf(os.Stderr, "anonymize failed: %v\n", err)
				os.Exit(1)
			}
			return
		case "backtest":
			if err := runBacktest(context.Background(), os.Args[2:], os.Stdout, os.Stderr); err != nil {
				fmt.Fprintf(os.Stderr, "backtest failed: %v\n", err)
				os.Exit(1)
			}
			return
		case "stats":
			if err := runStats(context.Background(), os.Args[2:], os.Stdout, os.Stderr); err != nil {
				fmt.Fprintf(os.Stderr, "stats failed: %v\n", err)
				os.Exit(1)
			}
			return
		case "backup":
			if err := runBackup(context.Background(), os.Args[2:], os.Stdout, os.Stderr); err != nil {
				fmt.Fprintf(os.Stderr, "backup failed: %v\n", err)
				os.Exit(1)
			}
			return
		case "restore":
			if err := runRestore(context.Background(), os.Args[2:], os.Stdout, os.Stderr); err != nil {
				fmt.Fprintf(os.Stderr, "restore failed: %v\n", err)
				os.Exit(1)
			}
			return
		case "sync-billmanager":
			if err := runSyncBillmanager(context.Background(), os.Args[2:], os.Stdout, os.Stderr); err != nil {
				fmt.Fprintf(os.Stderr, "sync-billmanager failed: %v\n", err)
				os.Exit(1)
			}
			return
		case "digest":
			if err := runDigest(context.Background(), os.Args[2:], os.Stdout, os.Stderr); err != nil {
				fmt.Fprintf(os.Stderr, "digest failed: %v\n", err)
				os.Exit(1)
			}
			return
		case "users":
			if err := runUsers(context.Background(), os.Args[2:], os.Stdout, os.Stderr); err != nil {
				fmt.Fprintf(os.Stderr, "users failed: %v\n", err)
				os.Exit(1)
			}
			return
		}
	}

	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	if err := run(logger); err != nil {
		logger.Error("norisk exited with error", "err", err)
		os.Exit(1)
	}
}

func runAnonymize(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("anonymize", flag.ContinueOnError)
	fs.SetOutput(stderr)

	inPath := fs.String("in", "", "path to input billing CSV file")
	outPath := fs.String("out", "", "path to anonymized output CSV file")
	saltFile := fs.String("salt-file", "", "path to HMAC-SHA256 salt file (>= 16 bytes; falls back to NORISK_ANONYMIZE_SALT)")
	initSalt := fs.Bool("init-salt", false, "create salt file with 32 random bytes (0600) if missing")
	clientsPath := fs.String("clients", "", "optional path to clients.csv (BILLmanager two-file export)")
	keepPlanName := fs.Bool("keep-plan-name", false, "keep sanitized plan_name instead of replacing with plan_<hash8>")
	unitRaw := fs.String("unit", string(domain.PriceUnitRub), "price unit in CSV: rub or minor")
	dbSaltCheck := fs.String("db-salt-check", "", "optional SQLite DB path to verify anonymization salt != pii_hash_salt")
	dateMode := fs.String("date-mode", anonymize.DateModeExact, "date generalization mode: exact (default), shift, week, or month")
	quantizeStepRub := fs.Int64("quantize-step", 0, "price/balance rounding step in RUB (0 = disabled)")
	kMin := fs.Int("k-min", 0, "minimum k-anonymity equivalence class size and rare plan threshold (0 = disabled)")
	strictK := fs.Bool("strict-k", false, "fail without writing output if k-anonymity cannot be satisfied")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected positional arguments (%d)", fs.NArg())
	}

	unit := domain.PriceUnit(strings.ToLower(strings.TrimSpace(*unitRaw)))
	if unit != domain.PriceUnitRub && unit != domain.PriceUnitMinor {
		return fmt.Errorf("invalid --unit %q: expected rub or minor", *unitRaw)
	}
	if *quantizeStepRub < 0 || *quantizeStepRub > math.MaxInt64/100 {
		return fmt.Errorf("invalid --quantize-step %d: must be between 0 and %d", *quantizeStepRub, math.MaxInt64/100)
	}

	res, err := anonymize.Run(anonymize.Options{
		InPath:            *inPath,
		OutPath:           *outPath,
		SaltFile:          *saltFile,
		InitSalt:          *initSalt,
		ClientsPath:       *clientsPath,
		KeepPlanName:      *keepPlanName,
		PriceUnit:         unit,
		DBSaltCheckPath:   *dbSaltCheck,
		DateMode:          *dateMode,
		QuantizeStepMinor: *quantizeStepRub * 100,
		MinK:              *kMin,
		StrictK:           *strictK,
	})
	if err != nil {
		return err
	}

	for _, w := range res.Warnings {
		_, _ = fmt.Fprintf(stderr, "warning: %s\n", w)
	}

	if res.KMinTarget > 0 {
		_, err = fmt.Fprintf(stdout, "anonymized: accounts=%d services=%d skipped_orders=%d cp1251=%t salt_initialized=%t k_min=%d rare_plans_merged=%d k_violations=%d->%d out=%s\n",
			res.AccountsCount, res.ServicesCount, res.SkippedOrderRows, res.DetectedCP1251, res.SaltInitialized,
			res.KMinTarget, res.RarePlansMerged, res.KViolationsBefore, res.KViolationsAfter, res.OutPath)
		return err
	}

	_, err = fmt.Fprintf(stdout, "anonymized: accounts=%d services=%d skipped_orders=%d cp1251=%t salt_initialized=%t out=%s\n",
		res.AccountsCount, res.ServicesCount, res.SkippedOrderRows, res.DetectedCP1251, res.SaltInitialized, res.OutPath)
	return err
}

func runUsers(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		_, _ = fmt.Fprintln(stderr, "Usage: norisk users <add|list|set-role|reset-password|disable|enable> [flags]")
		if len(args) == 0 {
			return errors.New("missing users subcommand")
		}
		return nil
	}

	subcmd := args[0]
	rest := args[1:]
	switch subcmd {
	case "add":
		return runUsersAdd(ctx, rest, stdout, stderr)
	case "list":
		return runUsersList(ctx, rest, stdout, stderr)
	case "set-role":
		return runUsersSetRole(ctx, rest, stdout, stderr)
	case "reset-password":
		return runUsersResetPassword(ctx, rest, stdout, stderr)
	case "disable":
		return runUsersSetActive(ctx, rest, false, stdout, stderr)
	case "enable":
		return runUsersSetActive(ctx, rest, true, stdout, stderr)
	default:
		return fmt.Errorf("unknown users subcommand %q (expected add, list, set-role, reset-password, disable, enable)", subcmd)
	}
}

func resolveCLIPassword(passwordFlag, passwordEnvFlag string) (string, error) {
	hasDirect := passwordFlag != ""
	envName := strings.TrimSpace(passwordEnvFlag)
	hasEnv := envName != ""
	if hasDirect && hasEnv {
		return "", errors.New("specify either --password or --password-env, not both")
	}
	var pw string
	switch {
	case hasDirect:
		pw = passwordFlag
	case hasEnv:
		val, ok := os.LookupEnv(envName)
		if !ok || val == "" {
			return "", fmt.Errorf("environment variable %q is empty or unset", envName)
		}
		pw = val
	default:
		return "", errors.New("password is required (--password or --password-env)")
	}
	if err := storage.ValidatePassword(pw); err != nil {
		return "", err
	}
	return pw, nil
}

func marshalAuditDetails(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	return string(b)
}

func runUsersAdd(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("users add", flag.ContinueOnError)
	fs.SetOutput(stderr)

	dbPath := fs.String("db", defaultDBPathFromEnv(), "path to SQLite database")
	username := fs.String("username", "", "login username")
	displayName := fs.String("display-name", "", "operator display name (defaults to username)")
	role := fs.String("role", "", "role: owner, senior_operator, or operator")
	password := fs.String("password", "", "user password (>= 10 characters)")
	passwordEnv := fs.String("password-env", "", "env var containing user password (>= 10 characters)")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected positional arguments (%d)", fs.NArg())
	}

	cleanUsername, err := storage.ValidateUsername(*username)
	if err != nil {
		return err
	}
	cleanRole := strings.TrimSpace(*role)
	if !storage.IsValidRole(cleanRole) {
		return fmt.Errorf("invalid --role %q: expected owner, senior_operator, or operator", *role)
	}
	pw, err := resolveCLIPassword(*password, *passwordEnv)
	if err != nil {
		return err
	}

	db, err := storage.Open(ctx, *dbPath)
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer func() { _ = db.Close() }()

	u, err := storage.CreateUser(ctx, db, storage.CreateUserParams{
		Username:    cleanUsername,
		DisplayName: *displayName,
		Role:        cleanRole,
		Password:    pw,
	})
	if err != nil {
		return err
	}

	if err := storage.AppendAuditLog(ctx, db, storage.AuditEntry{
		ActorName:   "cli",
		ActorRole:   storage.RoleOwner,
		EventType:   "user_created",
		DetailsJSON: marshalAuditDetails(map[string]any{"target_user_id": u.ID, "role": u.Role, "action": "add"}),
	}); err != nil {
		return err
	}

	_, err = fmt.Fprintf(stdout, "user created: id=%d username=%s role=%s active=%t\n", u.ID, u.Username, u.Role, u.IsActive)
	return err
}

func runUsersList(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("users list", flag.ContinueOnError)
	fs.SetOutput(stderr)

	dbPath := fs.String("db", defaultDBPathFromEnv(), "path to SQLite database")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected positional arguments (%d)", fs.NArg())
	}

	db, err := storage.Open(ctx, *dbPath)
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer func() { _ = db.Close() }()

	users, err := storage.ListUsers(ctx, db)
	if err != nil {
		return err
	}
	if len(users) == 0 {
		_, err = fmt.Fprintln(stdout, "(пользователей нет)")
		return err
	}
	for _, u := range users {
		if _, err := fmt.Fprintf(stdout, "id=%d username=%s display_name=%q role=%s active=%t session_version=%d\n",
			u.ID, u.Username, u.DisplayName, u.Role, u.IsActive, u.SessionVersion); err != nil {
			return err
		}
	}
	return nil
}

func runUsersSetRole(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("users set-role", flag.ContinueOnError)
	fs.SetOutput(stderr)

	dbPath := fs.String("db", defaultDBPathFromEnv(), "path to SQLite database")
	username := fs.String("username", "", "login username")
	role := fs.String("role", "", "new role: owner, senior_operator, or operator")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected positional arguments (%d)", fs.NArg())
	}
	cleanRole := strings.TrimSpace(*role)
	if !storage.IsValidRole(cleanRole) {
		return fmt.Errorf("invalid --role %q: expected owner, senior_operator, or operator", *role)
	}

	db, err := storage.Open(ctx, *dbPath)
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer func() { _ = db.Close() }()

	u, err := storage.GetUserByUsername(ctx, db, *username)
	if err != nil {
		return err
	}
	if err := storage.SetUserRole(ctx, db, u.ID, cleanRole); err != nil {
		return err
	}
	if err := storage.AppendAuditLog(ctx, db, storage.AuditEntry{
		ActorName:   "cli",
		ActorRole:   storage.RoleOwner,
		EventType:   "user_updated",
		DetailsJSON: marshalAuditDetails(map[string]any{"target_user_id": u.ID, "role": cleanRole, "action": "set_role"}),
	}); err != nil {
		return err
	}

	_, err = fmt.Fprintf(stdout, "user updated: id=%d username=%s role=%s\n", u.ID, u.Username, cleanRole)
	return err
}

func runUsersResetPassword(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("users reset-password", flag.ContinueOnError)
	fs.SetOutput(stderr)

	dbPath := fs.String("db", defaultDBPathFromEnv(), "path to SQLite database")
	username := fs.String("username", "", "login username")
	password := fs.String("password", "", "new password (>= 10 characters)")
	passwordEnv := fs.String("password-env", "", "env var containing new password (>= 10 characters)")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected positional arguments (%d)", fs.NArg())
	}
	pw, err := resolveCLIPassword(*password, *passwordEnv)
	if err != nil {
		return err
	}

	db, err := storage.Open(ctx, *dbPath)
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer func() { _ = db.Close() }()

	u, err := storage.GetUserByUsername(ctx, db, *username)
	if err != nil {
		return err
	}
	if err := storage.ResetUserPassword(ctx, db, u.ID, pw); err != nil {
		return err
	}
	if err := storage.AppendAuditLog(ctx, db, storage.AuditEntry{
		ActorName:   "cli",
		ActorRole:   storage.RoleOwner,
		EventType:   "user_updated",
		DetailsJSON: marshalAuditDetails(map[string]any{"target_user_id": u.ID, "action": "reset_password"}),
	}); err != nil {
		return err
	}

	_, err = fmt.Fprintf(stdout, "password reset: id=%d username=%s\n", u.ID, u.Username)
	return err
}

func runUsersSetActive(ctx context.Context, args []string, active bool, stdout, stderr io.Writer) error {
	cmdName := "users disable"
	actionName := "disable"
	eventType := "user_disabled"
	if active {
		cmdName = "users enable"
		actionName = "enable"
		eventType = "user_updated"
	}

	fs := flag.NewFlagSet(cmdName, flag.ContinueOnError)
	fs.SetOutput(stderr)

	dbPath := fs.String("db", defaultDBPathFromEnv(), "path to SQLite database")
	username := fs.String("username", "", "login username")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected positional arguments (%d)", fs.NArg())
	}

	db, err := storage.Open(ctx, *dbPath)
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer func() { _ = db.Close() }()

	u, err := storage.GetUserByUsername(ctx, db, *username)
	if err != nil {
		return err
	}
	if err := storage.SetUserActive(ctx, db, u.ID, active); err != nil {
		return err
	}
	if err := storage.AppendAuditLog(ctx, db, storage.AuditEntry{
		ActorName:   "cli",
		ActorRole:   storage.RoleOwner,
		EventType:   eventType,
		DetailsJSON: marshalAuditDetails(map[string]any{"target_user_id": u.ID, "is_active": active, "action": actionName}),
	}); err != nil {
		return err
	}

	_, err = fmt.Fprintf(stdout, "user %sd: id=%d username=%s active=%t\n", actionName, u.ID, u.Username, active)
	return err
}

func defaultDBPathFromEnv() string {
	if v := strings.TrimSpace(os.Getenv("NORISK_DB_PATH")); v != "" {
		return v
	}
	return config.DefaultDBPath
}

func runBackup(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("backup", flag.ContinueOnError)
	fs.SetOutput(stderr)

	dbPath := fs.String("db", defaultDBPathFromEnv(), "path to source SQLite database")
	outPath := fs.String("out", "", "path to encrypted backup output file")
	keyFile := fs.String("key-file", "", "path to 32-byte AES-256 key file (falls back to NORISK_BACKUP_KEY)")
	initKey := fs.Bool("init-key", false, "create key file with 32 random bytes (0600) if missing")
	tombstonesOut := fs.String("tombstones-out", "", "optional path to encrypted 152-FZ tombstones file (merged if exists)")
	retentionDays := fs.Int("retention-days", 0, "prune old backup files older than N days in output dir (0 = disabled)")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected positional arguments (%d)", fs.NArg())
	}

	res, err := backup.Backup(ctx, backup.BackupOptions{
		DBPath:            *dbPath,
		OutPath:           *outPath,
		KeyFile:           *keyFile,
		InitKey:           *initKey,
		TombstonesOutPath: *tombstonesOut,
		RetentionDays:     *retentionDays,
	})
	if err != nil {
		return err
	}

	_, err = fmt.Fprintf(stdout, "backup: out=%s size=%d integrity_ok=%t key_initialized=%t tombstones=%d pruned=%d\n",
		res.OutPath, res.SizeBytes, res.IntegrityOK, res.KeyInitialized, res.TombstonesCount, res.PrunedBackups)
	return err
}

func runRestore(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("restore", flag.ContinueOnError)
	fs.SetOutput(stderr)

	inPath := fs.String("in", "", "path to encrypted backup file")
	dbPath := fs.String("db", defaultDBPathFromEnv(), "path to target SQLite database")
	keyFile := fs.String("key-file", "", "path to 32-byte AES-256 key file (falls back to NORISK_BACKUP_KEY)")
	tombstonesPath := fs.String("tombstones", "", "optional path to encrypted 152-FZ tombstones file")
	force := fs.Bool("force", false, "allow overwriting existing target database")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected positional arguments (%d)", fs.NArg())
	}

	res, err := backup.Restore(ctx, backup.RestoreOptions{
		InPath:         *inPath,
		DBPath:         *dbPath,
		KeyFile:        *keyFile,
		TombstonesPath: *tombstonesPath,
		Force:          *force,
	})
	if err != nil {
		return err
	}

	_, err = fmt.Fprintf(stdout, "restore: db=%s integrity_ok=%t tombstones=%d replayed_erased=%d\n",
		res.RestoredPath, res.IntegrityOK, res.TombstonesTotal, res.ReplayedErasedAccounts)
	return err
}

func runSyncBillmanager(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	return runSyncBillmanagerWithClient(ctx, args, stdout, stderr, nil)
}

func runSyncBillmanagerWithClient(ctx context.Context, args []string, stdout, stderr io.Writer, overrideClient *http.Client) error {
	defaultCtrlPct := config.DefaultControlPercent
	if rawCP := strings.TrimSpace(os.Getenv("NORISK_CONTROL_PERCENT")); rawCP != "" {
		v, pErr := strconv.Atoi(rawCP)
		if pErr != nil || v < 0 || v > 50 {
			return fmt.Errorf("invalid NORISK_CONTROL_PERCENT %q: must be between 0 and 50", rawCP)
		}
		defaultCtrlPct = v
	}
	defaultMinLossRub := int64(config.DefaultMinLossRub)
	if rawML := strings.TrimSpace(os.Getenv("NORISK_MIN_LOSS_RUB")); rawML != "" {
		v, pErr := strconv.ParseInt(rawML, 10, 64)
		if pErr != nil || v < 0 || v > config.MaxLossRub {
			return fmt.Errorf("invalid NORISK_MIN_LOSS_RUB %q: must be between 0 and %d", rawML, config.MaxLossRub)
		}
		defaultMinLossRub = v
	}
	vipLossRub := int64(config.DefaultVIPLossRub)
	if rawVIP := strings.TrimSpace(os.Getenv("NORISK_VIP_LOSS_RUB")); rawVIP != "" {
		v, pErr := strconv.ParseInt(rawVIP, 10, 64)
		if pErr != nil || v < 0 || v > config.MaxLossRub {
			return fmt.Errorf("invalid NORISK_VIP_LOSS_RUB %q: must be between 0 and %d", rawVIP, config.MaxLossRub)
		}
		vipLossRub = v
	}
	windowDays := config.DefaultWindowDays
	if rawWD := strings.TrimSpace(os.Getenv("NORISK_WINDOW_DAYS")); rawWD != "" {
		v, pErr := strconv.Atoi(rawWD)
		if pErr != nil || v <= 0 || v > 365 {
			return fmt.Errorf("invalid NORISK_WINDOW_DAYS %q: must be between 1 and 365", rawWD)
		}
		windowDays = v
	}
	scoringPreset := domain.PresetBalanced
	if rawSP := strings.TrimSpace(os.Getenv("NORISK_SCORING_PRESET")); rawSP != "" {
		p, pErr := domain.ParseScoringPreset(rawSP)
		if pErr != nil {
			return fmt.Errorf("invalid NORISK_SCORING_PRESET: %w", pErr)
		}
		scoringPreset = p
	}

	fs := flag.NewFlagSet("sync-billmanager", flag.ContinueOnError)
	fs.SetOutput(stderr)

	dbPath := fs.String("db", defaultDBPathFromEnv(), "path to SQLite database")
	asOfRaw := fs.String("as-of", "", "snapshot timestamp in RFC3339 or YYYY-MM-DD (default: now UTC)")
	dryRun := fs.Bool("dry-run", false, "fetch and parse snapshot counters without writing to SQLite")
	confirmDrop := fs.Bool("confirm-drop", false, "allow >20% active service disappearance")
	controlPercent := fs.Int("control-percent", defaultCtrlPct, "control group percentage (0..50)")
	minLossRub := fs.Int64("min-loss-rub", defaultMinLossRub, "minimum expected loss in RUB for work/control assignment")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected positional arguments (%d)", fs.NArg())
	}
	if *controlPercent < 0 || *controlPercent > 50 {
		return fmt.Errorf("invalid --control-percent %d: must be between 0 and 50", *controlPercent)
	}
	if *minLossRub < 0 || *minLossRub > math.MaxInt64/100 {
		return fmt.Errorf("invalid --min-loss-rub %d: must be between 0 and %d", *minLossRub, math.MaxInt64/100)
	}

	controlPercentSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "control-percent" {
			controlPercentSet = true
		}
	})

	demoMode := false
	if rawDemo := strings.TrimSpace(os.Getenv("NORISK_DEMO_MODE")); rawDemo != "" {
		b, bErr := strconv.ParseBool(rawDemo)
		if bErr != nil {
			return fmt.Errorf("invalid NORISK_DEMO_MODE: %w", bErr)
		}
		demoMode = b
	}
	if demoMode {
		return billmanager.ErrSyncDisabledInDemo
	}

	var asOf time.Time
	if strings.TrimSpace(*asOfRaw) != "" {
		parsed, pErr := parseCLIAsOf(*asOfRaw)
		if pErr != nil {
			return fmt.Errorf("invalid --as-of: %w", pErr)
		}
		asOf = parsed
	}

	allowPrivateNet := false
	if rawPriv := strings.TrimSpace(os.Getenv("NORISK_BILLMANAGER_ALLOW_PRIVATE_NET")); rawPriv != "" {
		b, bErr := strconv.ParseBool(rawPriv)
		if bErr != nil {
			return fmt.Errorf("invalid NORISK_BILLMANAGER_ALLOW_PRIVATE_NET: %w", bErr)
		}
		allowPrivateNet = b
	}

	timeout := billmanager.DefaultTimeout
	if rawSec := strings.TrimSpace(os.Getenv("NORISK_SYNC_TIMEOUT_SEC")); rawSec != "" {
		sec, sErr := strconv.Atoi(rawSec)
		if sErr != nil || sec <= 0 {
			return fmt.Errorf("invalid NORISK_SYNC_TIMEOUT_SEC: must be a positive integer")
		}
		timeout = time.Duration(sec) * time.Second
	}

	fetcher, err := billmanager.NewAPIFetcher(billmanager.APIConfig{
		BaseURL:         os.Getenv("NORISK_BILLMANAGER_URL"),
		Token:           os.Getenv("NORISK_BILLMANAGER_TOKEN"),
		AllowPrivateNet: allowPrivateNet,
		Timeout:         timeout,
		HTTPClient:      overrideClient,
	})
	if err != nil {
		return err
	}

	var db *sql.DB
	if !*dryRun {
		db, err = storage.Open(ctx, *dbPath)
		if err != nil {
			return fmt.Errorf("open database: %w", err)
		}
		defer func() { _ = db.Close() }()
	}

	var cpPtr *int
	if controlPercentSet {
		cp := *controlPercent
		cpPtr = &cp
	}
	res, syncErr := billmanager.Sync(ctx, db, fetcher, billmanager.SyncOptions{
		AsOf:           asOf,
		DryRun:         *dryRun,
		ConfirmDrop:    *confirmDrop,
		DemoMode:       demoMode,
		ControlPercent: cpPtr,
		IngestOptions: ingest.Options{
			ControlPercent: *controlPercent,
			MinLossMinor:   *minLossRub * 100,
			VIPLossMinor:   vipLossRub * 100,
			WindowDays:     windowDays,
			Currency:       domain.DefaultCurrency,
			ScoringPreset:  scoringPreset,
		},
	})
	if res != nil {
		_, _ = fmt.Fprintf(stdout, "sync-billmanager: status=%s run_id=%d accounts=%d services=%d scored=%d no_score=%d limited_data=%t skipped_orders=%d missing_balance=%d missing_autoprolong=%d\n",
			res.Status, res.RunID, res.AccountsTotal, res.ServicesTotal, res.ScoredCount, res.NoScoreCount,
			res.LimitedDataMode, res.SkippedOrderRows, res.MissingBalanceCount, res.MissingAutoProlongCount)
	}
	return syncErr
}

func runDigest(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	return runDigestWithClient(ctx, args, stdout, stderr, nil, "")
}

func runDigestWithClient(ctx context.Context, args []string, stdout, stderr io.Writer, overrideClient *http.Client, telegramBaseURL string) error {
	fs := flag.NewFlagSet("digest", flag.ContinueOnError)
	fs.SetOutput(stderr)

	dbPath := fs.String("db", defaultDBPathFromEnv(), "path to SQLite database")
	top := fs.Int("top", notify.DefaultTopItems, "number of top accounts in digest")
	dryRun := fs.Bool("dry-run", false, "print text and JSON digest without sending")
	force := fs.Bool("force", false, "send even if already sent for latest run_id")
	publicOrigin := fs.String("public-origin", "", "optional base URL for customer detail links (e.g. https://norisk.example.com)")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected positional arguments (%d)", fs.NArg())
	}
	if *top <= 0 || *top > notify.MaxTopItems {
		return fmt.Errorf("invalid --top %d: must be between 1 and %d", *top, notify.MaxTopItems)
	}

	demoMode := false
	if rawDemo := strings.TrimSpace(os.Getenv("NORISK_DEMO_MODE")); rawDemo != "" {
		b, bErr := strconv.ParseBool(rawDemo)
		if bErr != nil {
			return fmt.Errorf("invalid NORISK_DEMO_MODE: %w", bErr)
		}
		demoMode = b
	}

	db, err := storage.Open(ctx, *dbPath)
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer func() { _ = db.Close() }()

	payload, err := notify.BuildDigest(ctx, db, notify.BuildOptions{
		Top:          *top,
		PublicOrigin: *publicOrigin,
	})
	if err != nil {
		return err
	}

	if *dryRun {
		if _, err := fmt.Fprintln(stdout, notify.FormatDigestText(payload)); err != nil {
			return err
		}
		if _, err := fmt.Fprintln(stdout, ""); err != nil {
			return err
		}
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(payload)
	}

	allowPrivateNet := false
	if rawPriv := strings.TrimSpace(os.Getenv("NORISK_NOTIFY_ALLOW_PRIVATE_NET")); rawPriv != "" {
		b, bErr := strconv.ParseBool(rawPriv)
		if bErr != nil {
			return fmt.Errorf("invalid NORISK_NOTIFY_ALLOW_PRIVATE_NET: %w", bErr)
		}
		allowPrivateNet = b
	}

	sendRes, err := notify.SendDigest(ctx, db, payload, notify.SendOptions{
		DemoMode:         demoMode,
		Force:            *force,
		AllowPrivateNet:  allowPrivateNet,
		TelegramBotToken: os.Getenv("NORISK_TELEGRAM_BOT_TOKEN"),
		TelegramChatID:   os.Getenv("NORISK_TELEGRAM_CHAT_ID"),
		TelegramBaseURL:  telegramBaseURL,
		WebhookURL:       os.Getenv("NORISK_NOTIFY_WEBHOOK_URL"),
		WebhookSecret:    os.Getenv("NORISK_NOTIFY_WEBHOOK_SECRET"),
		HTTPClient:       overrideClient,
	})
	if err != nil {
		return err
	}

	_, err = fmt.Fprintf(stdout, "digest: run_id=%d skipped_duplicate=%t sent_telegram=%t sent_webhook=%t\n",
		sendRes.RunID, sendRes.SkippedDuplicate, sendRes.SentTelegram, sendRes.SentWebhook)
	return err
}

func parseCLIAsOf(raw string) (time.Time, error) {
	trimmed := strings.TrimSpace(raw)
	if t, err := time.Parse(time.RFC3339, trimmed); err == nil {
		return t.UTC().Truncate(time.Second), nil
	}
	if t, err := time.Parse("2006-01-02", trimmed); err == nil {
		return t.UTC().Truncate(time.Second), nil
	}
	return time.Time{}, errors.New("expected RFC3339 or YYYY-MM-DD")
}

func runBacktest(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("backtest", flag.ContinueOnError)
	fs.SetOutput(stderr)

	snapshotsRaw := fs.String("snapshots", "", "comma-separated list of <path>:<YYYY-MM-DD|RFC3339> or <services.csv>+<clients.csv>:<date>")
	asJSON := fs.Bool("json", false, "output result as JSON")
	unitRaw := fs.String("unit", string(domain.PriceUnitRub), "price unit in CSV: rub or minor")
	confirmDrop := fs.Bool("confirm-drop", false, "allow >20% active service disappearance between snapshots")
	presetRaw := fs.String("preset", string(domain.PresetBalanced), "scoring preset: balanced, money, urgency, status, or all")
	minLossRub := fs.Int64("min-loss", 0, "minimum expected loss in RUB to include accounts")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected positional arguments (%d): separate snapshots with a comma inside --snapshots", fs.NArg())
	}
	if *minLossRub < 0 {
		return fmt.Errorf("invalid --min-loss %d: must be >= 0", *minLossRub)
	}
	minLossMinor := *minLossRub * 100

	specs, err := backtest.ParseSnapshotsFlag(*snapshotsRaw)
	if err != nil {
		return err
	}

	unit := domain.PriceUnit(strings.ToLower(strings.TrimSpace(*unitRaw)))
	if unit != domain.PriceUnitRub && unit != domain.PriceUnitMinor {
		return fmt.Errorf("invalid --unit %q: expected rub or minor", *unitRaw)
	}

	presetNorm := strings.ToLower(strings.TrimSpace(*presetRaw))
	if presetNorm == "all" {
		presets := []domain.ScoringPreset{
			domain.PresetBalanced,
			domain.PresetMoney,
			domain.PresetUrgency,
			domain.PresetStatus,
		}
		results := make([]backtest.Result, 0, len(presets))
		for _, p := range presets {
			res, err := backtest.Run(ctx, backtest.Options{
				Snapshots:     specs,
				PriceUnit:     unit,
				ConfirmDrop:   *confirmDrop,
				ScoringPreset: p,
				MinLossMinor:  minLossMinor,
			})
			if err != nil {
				return err
			}
			results = append(results, res)
		}
		if *asJSON {
			enc := json.NewEncoder(stdout)
			enc.SetIndent("", "  ")
			return enc.Encode(results)
		}
		return backtest.FormatComparisonText(stdout, results)
	}

	preset, err := domain.ParseScoringPreset(*presetRaw)
	if err != nil {
		return fmt.Errorf("invalid --preset: %w", err)
	}

	res, err := backtest.Run(ctx, backtest.Options{
		Snapshots:     specs,
		PriceUnit:     unit,
		ConfirmDrop:   *confirmDrop,
		ScoringPreset: preset,
		MinLossMinor:  minLossMinor,
	})
	if err != nil {
		return err
	}

	if *asJSON {
		return backtest.FormatJSON(stdout, res)
	}
	return backtest.FormatText(stdout, res)
}

type statsReport struct {
	WindowDays  int               `json:"window_days"`
	Events      []eventCountStat  `json:"events"`
	Referrers   []sourceCountStat `json:"referrers"`
	UTMSources  []sourceCountStat `json:"utm_sources"`
	Feedback    []feedbackEntryStat `json:"feedback"`
	Operational operationalStats  `json:"operational"`
}

type operationalStats struct {
	ScoreRunsTotal       int     `json:"score_runs_total"`
	ScoreRunsCompleted   int     `json:"score_runs_completed"`
	ScoreRunsInWindow    int     `json:"score_runs_in_window"`
	LatestAsOf           string  `json:"latest_as_of,omitempty"`
	ActiveAssignments    int     `json:"active_assignments"`
	ActiveWork           int     `json:"active_work"`
	ActiveControl        int     `json:"active_control"`
	WorkHandled          int     `json:"work_handled"`
	WorkHandledRate      float64 `json:"work_handled_rate"`
	ActionLogsTotal      int     `json:"action_logs_total"`
	ActionLogsInWindow   int     `json:"action_logs_in_window"`
	ContactedLogsTotal   int     `json:"contacted_logs_total"`
	ContactedLogsWindow  int     `json:"contacted_logs_in_window"`
}

type eventCountStat struct {
	EventName string `json:"event_name"`
	Total     int    `json:"total"`
	Last7Days int    `json:"last_7_days"`
	InWindow  int    `json:"in_window"`
}

type sourceCountStat struct {
	Value string `json:"value"`
	Count int    `json:"count"`
}

type feedbackEntryStat struct {
	ID                int64  `json:"id"`
	CreatedAt         string `json:"created_at"`
	SourcePage        string `json:"source_page"`
	RoleOrContact     string `json:"role_or_contact"`
	Message           string `json:"message"`
	ConsentAcceptedAt string `json:"consent_accepted_at"`
	ConsentVersion    string `json:"consent_version"`
}

func runStats(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("stats", flag.ContinueOnError)
	fs.SetOutput(stderr)

	defaultDB := strings.TrimSpace(os.Getenv("NORISK_DB_PATH"))
	if defaultDB == "" {
		defaultDB = config.DefaultDBPath
	}
	dbPath := fs.String("db", defaultDB, "path to SQLite database")
	asJSON := fs.Bool("json", false, "output result as JSON")
	days := fs.Int("days", 7, "lookback window in days")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected positional arguments (%d)", fs.NArg())
	}
	if *days <= 0 {
		return fmt.Errorf("invalid --days %d: must be >= 1", *days)
	}

	db, err := storage.Open(ctx, *dbPath)
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer func() { _ = db.Close() }()

	since := time.Now().UTC().Add(-time.Duration(*days) * 24 * time.Hour)
	rep, err := collectStats(ctx, db, since, *days)
	if err != nil {
		return err
	}

	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(rep)
	}
	return formatStatsText(stdout, rep)
}

func collectStats(ctx context.Context, db *sql.DB, since time.Time, windowDays int) (statsReport, error) {
	rep := statsReport{
		WindowDays: windowDays,
		Events:     []eventCountStat{},
		Referrers:  []sourceCountStat{},
		UTMSources: []sourceCountStat{},
		Feedback:   []feedbackEntryStat{},
	}

	cutoff := since.UTC().Format(time.RFC3339)
	eventRows, err := db.QueryContext(ctx, `
		SELECT event_name,
		       COUNT(1) AS total,
		       COALESCE(SUM(CASE WHEN created_at >= ? THEN 1 ELSE 0 END), 0) AS in_window
		FROM product_events
		GROUP BY event_name
		ORDER BY total DESC, event_name ASC
	`, cutoff)
	if err != nil {
		return rep, fmt.Errorf("query product_events: %w", err)
	}
	defer func() { _ = eventRows.Close() }()
	for eventRows.Next() {
		var row eventCountStat
		if err := eventRows.Scan(&row.EventName, &row.Total, &row.InWindow); err != nil {
			return rep, fmt.Errorf("scan product_events: %w", err)
		}
		row.Last7Days = row.InWindow
		rep.Events = append(rep.Events, row)
	}
	if err := eventRows.Err(); err != nil {
		return rep, err
	}

	refRows, err := db.QueryContext(ctx, `
		SELECT referrer_host, COUNT(1) AS cnt
		FROM product_events
		WHERE referrer_host != ''
		GROUP BY referrer_host
		ORDER BY cnt DESC, referrer_host ASC
		LIMIT 20
	`)
	if err != nil {
		return rep, fmt.Errorf("query referrers: %w", err)
	}
	defer func() { _ = refRows.Close() }()
	for refRows.Next() {
		var row sourceCountStat
		if err := refRows.Scan(&row.Value, &row.Count); err != nil {
			return rep, fmt.Errorf("scan referrers: %w", err)
		}
		rep.Referrers = append(rep.Referrers, row)
	}
	if err := refRows.Err(); err != nil {
		return rep, err
	}

	utmRows, err := db.QueryContext(ctx, `
		SELECT utm_source, COUNT(1) AS cnt
		FROM product_events
		WHERE utm_source != ''
		GROUP BY utm_source
		ORDER BY cnt DESC, utm_source ASC
		LIMIT 20
	`)
	if err != nil {
		return rep, fmt.Errorf("query utm_sources: %w", err)
	}
	defer func() { _ = utmRows.Close() }()
	for utmRows.Next() {
		var row sourceCountStat
		if err := utmRows.Scan(&row.Value, &row.Count); err != nil {
			return rep, fmt.Errorf("scan utm_sources: %w", err)
		}
		rep.UTMSources = append(rep.UTMSources, row)
	}
	if err := utmRows.Err(); err != nil {
		return rep, err
	}

	fbRows, err := db.QueryContext(ctx, `
		SELECT id, created_at, source_page, role_or_contact, message, consent_accepted_at, consent_version
		FROM feedback_entries
		ORDER BY created_at DESC, id DESC
	`)
	if err != nil {
		return rep, fmt.Errorf("query feedback_entries: %w", err)
	}
	defer func() { _ = fbRows.Close() }()
	for fbRows.Next() {
		var row feedbackEntryStat
		if err := fbRows.Scan(&row.ID, &row.CreatedAt, &row.SourcePage, &row.RoleOrContact, &row.Message, &row.ConsentAcceptedAt, &row.ConsentVersion); err != nil {
			return rep, fmt.Errorf("scan feedback_entries: %w", err)
		}
		rep.Feedback = append(rep.Feedback, row)
	}
	if err := fbRows.Err(); err != nil {
		return rep, err
	}

	// Operational DB summary: score_runs, active work_assignments, action_logs contacts & handled share.
	var latestAsOf sql.NullString
	if err := db.QueryRowContext(ctx, `
		SELECT
			COUNT(1),
			COALESCE(SUM(CASE WHEN status = 'completed' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN created_at >= ? THEN 1 ELSE 0 END), 0),
			MAX(CASE WHEN status = 'completed' THEN as_of ELSE NULL END)
		FROM score_runs
	`, cutoff).Scan(
		&rep.Operational.ScoreRunsTotal,
		&rep.Operational.ScoreRunsCompleted,
		&rep.Operational.ScoreRunsInWindow,
		&latestAsOf,
	); err != nil {
		return rep, fmt.Errorf("query operational score_runs: %w", err)
	}
	if latestAsOf.Valid {
		rep.Operational.LatestAsOf = latestAsOf.String
	}

	if err := db.QueryRowContext(ctx, `
		SELECT
			COUNT(1),
			COALESCE(SUM(CASE WHEN wa.cohort IN ('work', 'vip_work') THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN wa.cohort = 'control' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN wa.cohort IN ('work', 'vip_work') AND COALESCE(
				(SELECT CASE al.status
							WHEN 'contacted' THEN 'contacted'
							WHEN 'skipped' THEN 'skipped'
							ELSE 'none'
						END
				 FROM action_logs al
				 WHERE al.assignment_id = wa.id
				 ORDER BY al.created_at DESC, al.id DESC
				 LIMIT 1),
				'none'
			) != 'none' THEN 1 ELSE 0 END), 0)
		FROM work_assignments wa
		JOIN accounts a ON a.id = wa.account_id
		WHERE wa.is_active = 1 AND a.erased_at IS NULL
	`).Scan(
		&rep.Operational.ActiveAssignments,
		&rep.Operational.ActiveWork,
		&rep.Operational.ActiveControl,
		&rep.Operational.WorkHandled,
	); err != nil {
		return rep, fmt.Errorf("query operational work_assignments: %w", err)
	}
	if rep.Operational.ActiveWork > 0 {
		rep.Operational.WorkHandledRate = float64(rep.Operational.WorkHandled) / float64(rep.Operational.ActiveWork)
	}

	if err := db.QueryRowContext(ctx, `
		SELECT
			COUNT(1),
			COALESCE(SUM(CASE WHEN created_at >= ? THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN status = 'contacted' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN status = 'contacted' AND created_at >= ? THEN 1 ELSE 0 END), 0)
		FROM action_logs
	`, cutoff, cutoff).Scan(
		&rep.Operational.ActionLogsTotal,
		&rep.Operational.ActionLogsInWindow,
		&rep.Operational.ContactedLogsTotal,
		&rep.Operational.ContactedLogsWindow,
	); err != nil {
		return rep, fmt.Errorf("query operational action_logs: %w", err)
	}

	return rep, nil
}

func formatStatsText(w io.Writer, rep statsReport) error {
	if _, err := fmt.Fprintln(w, "=== Воронка событий (Product Radar) ==="); err != nil {
		return err
	}
	if len(rep.Events) == 0 {
		if _, err := fmt.Fprintln(w, "(событий пока нет)"); err != nil {
			return err
		}
	} else {
		for _, e := range rep.Events {
			if _, err := fmt.Fprintf(w, "- %s: всего=%d, за %d дней=%d\n", e.EventName, e.Total, rep.WindowDays, e.InWindow); err != nil {
				return err
			}
		}
	}

	if _, err := fmt.Fprintln(w, "\n=== Операционная сводка (БД) ==="); err != nil {
		return err
	}
	latest := rep.Operational.LatestAsOf
	if latest == "" {
		latest = "—"
	}
	if _, err := fmt.Fprintf(w, "- Прогоны (score_runs): всего=%d, завершённых=%d, за %d дней=%d, последний снимок=%s\n",
		rep.Operational.ScoreRunsTotal, rep.Operational.ScoreRunsCompleted, rep.WindowDays, rep.Operational.ScoreRunsInWindow, latest); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "- Активные назначения (work_assignments): всего=%d (work=%d, control=%d)\n",
		rep.Operational.ActiveAssignments, rep.Operational.ActiveWork, rep.Operational.ActiveControl); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "- Отработка очереди: %d/%d (%.1f%%) | контакты в action_logs: всего=%d, за %d дней=%d (записей всего=%d)\n",
		rep.Operational.WorkHandled, rep.Operational.ActiveWork, rep.Operational.WorkHandledRate*100,
		rep.Operational.ContactedLogsTotal, rep.WindowDays, rep.Operational.ContactedLogsWindow, rep.Operational.ActionLogsTotal); err != nil {
		return err
	}

	if _, err := fmt.Fprintln(w, "\n=== Внешние источники (referrer_host) ==="); err != nil {
		return err
	}
	if len(rep.Referrers) == 0 {
		if _, err := fmt.Fprintln(w, "(нет данных)"); err != nil {
			return err
		}
	} else {
		for _, r := range rep.Referrers {
			if _, err := fmt.Fprintf(w, "- %s: %d\n", r.Value, r.Count); err != nil {
				return err
			}
		}
	}

	if _, err := fmt.Fprintln(w, "\n=== UTM-метки (utm_source) ==="); err != nil {
		return err
	}
	if len(rep.UTMSources) == 0 {
		if _, err := fmt.Fprintln(w, "(нет данных)"); err != nil {
			return err
		}
	} else {
		for _, u := range rep.UTMSources {
			if _, err := fmt.Fprintf(w, "- %s: %d\n", u.Value, u.Count); err != nil {
				return err
			}
		}
	}

	if _, err := fmt.Fprintln(w, "\n=== Отзывы (feedback_entries) ==="); err != nil {
		return err
	}
	if len(rep.Feedback) == 0 {
		if _, err := fmt.Fprintln(w, "(отзывов пока нет)"); err != nil {
			return err
		}
	} else {
		for _, fb := range rep.Feedback {
			contact := fb.RoleOrContact
			if contact == "" {
				contact = "—"
			}
			consentInfo := ""
			switch {
			case fb.ConsentVersion != "" && fb.ConsentAcceptedAt != "":
				consentInfo = fmt.Sprintf(" [consent=%s @ %s]", fb.ConsentVersion, fb.ConsentAcceptedAt)
			case fb.ConsentVersion != "":
				consentInfo = fmt.Sprintf(" [consent=%s]", fb.ConsentVersion)
			case fb.ConsentAcceptedAt != "":
				consentInfo = fmt.Sprintf(" [consent=@ %s]", fb.ConsentAcceptedAt)
			}
			if _, err := fmt.Fprintf(w, "#%d [%s] (%s)%s %s: %s\n", fb.ID, fb.CreatedAt, fb.SourcePage, consentInfo, contact, fb.Message); err != nil {
				return err
			}
		}
	}
	return nil
}

func run(logger *slog.Logger) error {
	cfg, err := config.LoadFromEnv()
	if err != nil {
		return fmt.Errorf("invalid configuration: %w", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	db, err := storage.Open(ctx, cfg.DBPath)
	if err != nil {
		return fmt.Errorf("failed to open sqlite database: %w", err)
	}
	defer func() {
		if closeErr := db.Close(); closeErr != nil {
			logger.Error("failed to close database", "err", closeErr)
		}
	}()

	if !cfg.DemoMode {
		totalUsers, uErr := storage.CountUsers(ctx, db)
		if uErr != nil {
			return fmt.Errorf("count users: %w", uErr)
		}
		if cfg.AuthUsersOnly {
			activeOwners, oErr := storage.CountActiveOwners(ctx, db)
			if oErr != nil {
				return fmt.Errorf("count active owners: %w", oErr)
			}
			if activeOwners == 0 {
				return errors.New("NORISK_AUTH_USERS_ONLY=true requires at least one active owner in users table (run: norisk users add --role owner ...)")
			}
		}
		if totalUsers > 0 && strings.TrimSpace(cfg.AdminPassword) != "" {
			logger.Warn("NORISK_ADMIN_PASSWORD is ignored because users table is non-empty (legacy fallback disabled)")
		}
	}

	srv, err := web.NewServer(cfg, db, logger)
	if err != nil {
		return fmt.Errorf("failed to initialize web server: %w", err)
	}
	defer srv.Close()

	httpServer := &http.Server{
		Addr:              cfg.Addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       120 * time.Second,
		WriteTimeout:      90 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("norisk server listening", "addr", cfg.Addr, "demo_mode", cfg.DemoMode)
		if serveErr := httpServer.ListenAndServe(); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			errCh <- serveErr
		}
		close(errCh)
	}()

	select {
	case <-ctx.Done():
		logger.Info("shutting down norisk server")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := httpServer.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("graceful shutdown failed: %w", err)
		}
		return nil
	case err := <-errCh:
		if err != nil {
			return fmt.Errorf("http server error: %w", err)
		}
		return nil
	}
}
