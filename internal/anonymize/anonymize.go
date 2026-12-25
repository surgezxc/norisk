package anonymize

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/binary"
	"encoding/csv"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"norisk/internal/domain"
	_ "modernc.org/sqlite"
)

const (
	// MinSaltBytes is the minimum accepted salt length in bytes for --salt-file.
	MinSaltBytes = 16
	// RecommendedSaltBytes is the recommended minimum salt length in bytes.
	RecommendedSaltBytes = 32
	// DefaultSaltBytes is the length of a newly generated salt file (32 random bytes).
	DefaultSaltBytes = 32
	// EnvAnonymizeSalt is the environment variable for anonymization salt when --salt-file is omitted.
	EnvAnonymizeSalt = "NORISK_ANONYMIZE_SALT"
	// SmallDatasetAccountsThreshold triggers a re-identification warning below this account count.
	SmallDatasetAccountsThreshold = 50
)

const (
	// DateModeExact keeps dates exact (RFC3339 UTC). Default in Go Options for backward compatibility.
	DateModeExact = "exact"
	// DateModeShift shifts all dates of each account by a deterministic per-account HMAC offset in [-30, +30] \ {0} days.
	DateModeShift = "shift"
	// DateModeWeek rounds dates down to the Monday UTC date (YYYY-MM-DD).
	DateModeWeek = "week"
	// DateModeMonth rounds dates down to the first day of the UTC month (YYYY-MM-DD).
	DateModeMonth = "month"
)

// OutputHeaders is the strict allowlist of anonymized CSV columns without PII (152-FZ).
var OutputHeaders = []string{
	"account_id",
	"service_id",
	"price",
	"payment_term",
	"expires_at",
	"status",
	"auto_prolong",
	"balance",
	"created_at",
	"plan_name",
}

var (
	emailPattern = regexp.MustCompile(`(?i)[a-z0-9._%+\-]+@[a-z0-9.\-]+\.[a-z]{2,}`)
	phonePatterns = []*regexp.Regexp{
		// International format starting with + (7..15 digits with spaces/dashes/parens/dots).
		regexp.MustCompile(`\+\s*\d(?:[\s\-().]*\d){6,14}`),
		// 11-digit RU/CIS numbers starting with 7 or 8 (with optional formatting).
		regexp.MustCompile(`(?:^|[^\p{L}\d_.])(?:7|8)(?:[\s\-()]*\d){10}(?:$|[^\p{L}\d_.])`),
		// 10-digit RU mobile starting with 9 (with optional formatting).
		regexp.MustCompile(`(?:^|[^\p{L}\d_.])9\d{2}[\s\-()]*\d{3}[\s\-()]*\d{2}[\s\-()]*\d{2}(?:$|[^\p{L}\d_.])`),
		// Area code in parentheses followed by local number, e.g. (495) 123-45-67.
		regexp.MustCompile(`(?:^|[^\p{L}\d_.])\(\d{3,5}\)[\s\-]*\d{2,3}[\s\-]*\d{2}[\s\-]*\d{2}(?:$|[^\p{L}\d_.])`),
		// 7-digit dashed local phone, e.g. 123-45-67 (distinct from YYYY-MM-DD dates).
		regexp.MustCompile(`(?:^|[^\p{L}\d_.])\d{3}-\d{2}-\d{2}(?:$|[^\p{L}\d_.])`),
	}
)

// Options configures CSV anonymization (152-FZ).
type Options struct {
	InPath            string
	OutPath           string
	SaltFile          string
	SaltEnv           string // optional explicit salt override; when SaltFile=="" falls back to NORISK_ANONYMIZE_SALT
	InitSalt          bool
	ClientsPath       string
	KeepPlanName      bool
	PriceUnit         domain.PriceUnit
	DBSaltCheckPath   string
	DateMode          string // exact (default), shift, week, month
	QuantizeStepMinor int64
	MinK              int
	StrictK           bool
}

// Result reports anonymized row/entity counts without exposing PII.
type Result struct {
	AccountsCount       int
	ServicesCount       int
	SkippedOrderRows    int
	DetectedCP1251      bool
	SaltInitialized     bool
	OutPath             string
	KMinTarget          int
	RarePlansMerged     int
	KViolationsBefore   int
	KViolationsAfter    int
	SmallDatasetWarning bool
	Warnings            []string
}

// Run parses an input CSV (and optional clients.csv), anonymizes IDs with HMAC-SHA256,
// strips all PII columns via a strict allowlist, applies optional date generalization,
// amount quantization, rare-plan merging and k-anonymity enforcement, sanitizes formula triggers,
// post-scans every output cell for leaked emails/phones, and atomically writes OutPath only on success.
func Run(opts Options) (Result, error) {
	inPath := strings.TrimSpace(opts.InPath)
	outPath := strings.TrimSpace(opts.OutPath)
	saltPath := strings.TrimSpace(opts.SaltFile)
	clientsPath := strings.TrimSpace(opts.ClientsPath)
	dbSaltCheckPath := strings.TrimSpace(opts.DBSaltCheckPath)

	if inPath == "" {
		return Result{}, errors.New("--in is required")
	}
	if outPath == "" {
		return Result{}, errors.New("--out is required")
	}

	dateMode, err := normalizeDateMode(opts.DateMode)
	if err != nil {
		return Result{}, err
	}
	if opts.QuantizeStepMinor < 0 {
		return Result{}, errors.New("--quantize-step must be >= 0")
	}
	if opts.MinK < 0 {
		return Result{}, errors.New("--k-min must be >= 0")
	}

	unit := opts.PriceUnit
	if unit == "" {
		unit = domain.PriceUnitRub
	}
	if unit != domain.PriceUnitRub && unit != domain.PriceUnitMinor {
		return Result{}, fmt.Errorf("unsupported price unit %q (expected rub or minor)", unit)
	}

	if err := ensureDistinctOutputPath(inPath, clientsPath, outPath); err != nil {
		return Result{}, err
	}

	var salt []byte
	var saltInit bool
	var warnings []string

	if saltPath != "" {
		salt, saltInit, err = LoadOrInitSalt(saltPath, opts.InitSalt)
		if err != nil {
			return Result{}, err
		}
		if len(salt) < RecommendedSaltBytes {
			warnings = append(warnings, fmt.Sprintf("salt file is %d bytes (< recommended %d bytes); consider rotating to a 32-byte salt", len(salt), RecommendedSaltBytes))
		}
	} else {
		rawEnv := opts.SaltEnv
		if rawEnv == "" {
			rawEnv = os.Getenv(EnvAnonymizeSalt)
		}
		if rawEnv == "" {
			return Result{}, errors.New("--salt-file or NORISK_ANONYMIZE_SALT is required")
		}
		salt, err = ParseSaltEnv(rawEnv)
		if err != nil {
			return Result{}, err
		}
	}

	if dbSaltCheckPath != "" {
		if err := checkDBSaltMismatch(dbSaltCheckPath, salt); err != nil {
			return Result{}, err
		}
	}

	snap, err := parseInputFiles(inPath, clientsPath, unit)
	if err != nil {
		return Result{}, err
	}

	rows, kStats := buildAnonymizedRows(snap, salt, opts.KeepPlanName, dateMode, opts.QuantizeStepMinor, opts.MinK)
	if opts.MinK > 0 {
		if dateMode == DateModeExact {
			warnings = append(warnings, "k-anonymity with --date-mode=exact keeps exact dates in quasi-identifiers; consider --date-mode=week or --date-mode=month")
		}
		if opts.QuantizeStepMinor == 0 {
			warnings = append(warnings, "k-anonymity with --quantize-step=0 keeps exact balances and initial prices; consider setting --quantize-step")
		}
		if kStats.ViolationsAfter > 0 {
			if opts.StrictK {
				return Result{}, fmt.Errorf("k-anonymity check failed: %d rows remain in groups smaller than k=%d", kStats.ViolationsAfter, opts.MinK)
			}
			warnings = append(warnings, fmt.Sprintf("k-anonymity (k=%d): %d rows remain in equivalence classes smaller than %d after generalization", opts.MinK, kStats.ViolationsAfter, opts.MinK))
		}
	}

	smallDatasetWarning := len(snap.Accounts) < SmallDatasetAccountsThreshold
	if smallDatasetWarning {
		warnings = append(warnings, fmt.Sprintf("small dataset (%d accounts < %d): higher re-identification risk even after anonymization", len(snap.Accounts), SmallDatasetAccountsThreshold))
	}

	outDir := filepath.Dir(outPath)
	tmpFile, err := os.CreateTemp(outDir, ".norisk-anonymize-*.tmp")
	if err != nil {
		return Result{}, fmt.Errorf("create temp output file: %w", err)
	}
	tmpPath := tmpFile.Name()
	defer func() {
		if tmpPath != "" {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := writeAnonymizedRows(tmpFile, rows, unit); err != nil {
		_ = tmpFile.Close()
		return Result{}, err
	}
	if err := tmpFile.Close(); err != nil {
		return Result{}, fmt.Errorf("close temp output file: %w", err)
	}

	if err := postScanCSVFile(tmpPath); err != nil {
		return Result{}, err
	}

	if err := os.Rename(tmpPath, outPath); err != nil {
		return Result{}, fmt.Errorf("rename output file: %w", err)
	}
	tmpPath = ""

	servicesCount := 0
	for _, acc := range snap.Accounts {
		servicesCount += len(acc.Services)
	}

	return Result{
		AccountsCount:       len(snap.Accounts),
		ServicesCount:       servicesCount,
		SkippedOrderRows:    snap.SkippedOrderRows,
		DetectedCP1251:      snap.DetectedCP1251,
		SaltInitialized:     saltInit,
		OutPath:             outPath,
		KMinTarget:          opts.MinK,
		RarePlansMerged:     kStats.RarePlansMerged,
		KViolationsBefore:   kStats.ViolationsBefore,
		KViolationsAfter:    kStats.ViolationsAfter,
		SmallDatasetWarning: smallDatasetWarning,
		Warnings:            warnings,
	}, nil
}

// LoadOrInitSalt reads an existing salt file (>= 16 bytes), or creates a 32-byte random
// salt file with 0600 permissions when initIfMissing is true and the file does not exist.
func LoadOrInitSalt(path string, initIfMissing bool) ([]byte, bool, error) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return nil, false, errors.New("salt file path must not be empty")
	}

	info, err := os.Stat(trimmed)
	if err == nil {
		if perm := info.Mode().Perm(); perm&0o077 != 0 {
			return nil, false, fmt.Errorf("salt file %s has overly permissive permissions %04o; run: chmod 600 %s", trimmed, perm, trimmed)
		}
		raw, rErr := os.ReadFile(trimmed)
		if rErr != nil {
			return nil, false, fmt.Errorf("read salt file: %w", rErr)
		}
		if len(raw) < MinSaltBytes {
			return nil, false, fmt.Errorf("salt file must contain at least %d bytes (got %d)", MinSaltBytes, len(raw))
		}
		return raw, false, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, false, fmt.Errorf("stat salt file: %w", err)
	}
	if !initIfMissing {
		return nil, false, errors.New("salt file does not exist (pass --init-salt to create it)")
	}

	if dir := filepath.Dir(trimmed); dir != "" && dir != "." {
		if mkErr := os.MkdirAll(dir, 0o700); mkErr != nil {
			return nil, false, fmt.Errorf("create salt directory: %w", mkErr)
		}
	}

	salt := make([]byte, DefaultSaltBytes)
	if _, rErr := rand.Read(salt); rErr != nil {
		return nil, false, fmt.Errorf("generate random salt: %w", rErr)
	}

	f, oErr := os.OpenFile(trimmed, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if oErr != nil {
		return nil, false, fmt.Errorf("create salt file: %w", oErr)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(trimmed)
		}
	}()

	if _, wErr := f.Write(salt); wErr != nil {
		_ = f.Close()
		return nil, false, fmt.Errorf("write salt file: %w", wErr)
	}
	if cErr := f.Close(); cErr != nil {
		return nil, false, fmt.Errorf("close salt file: %w", cErr)
	}
	cleanup = false
	return salt, true, nil
}

// HashAccountID returns a deterministic HMAC-SHA256 identifier for account_id.
func HashAccountID(salt []byte, externalID string) string {
	return "acc_" + hmacHex(salt, "account", externalID)[:32]
}

// HashServiceID returns a deterministic HMAC-SHA256 identifier for service_id.
func HashServiceID(salt []byte, externalID string) string {
	return "srv_" + hmacHex(salt, "service", externalID)[:32]
}

// HashPlanName returns a deterministic anonymous plan_name code `plan_<hash8>`, or "" if empty.
func HashPlanName(salt []byte, planName string) string {
	if planName == "" {
		return ""
	}
	return "plan_" + hmacHex(salt, "plan", planName)[:8]
}

func hmacHex(salt []byte, domainTag, value string) string {
	mac := hmac.New(sha256.New, salt)
	mac.Write([]byte(domainTag))
	mac.Write([]byte{':'})
	mac.Write([]byte(value))
	return hex.EncodeToString(mac.Sum(nil))
}

// SanitizeCSVCell neutralizes spreadsheet formula injection triggers (=, +, -, @, \t, \r, \n)
// on string cells by prefixing a single quote. Numeric cells (price, balance) must NOT
// be passed here so negative numbers remain valid numbers.
func SanitizeCSVCell(s string) string {
	if s == "" {
		return s
	}
	if isFormulaTrigger(s[0]) {
		return "'" + s
	}
	trimmed := strings.TrimLeftFunc(s, unicode.IsSpace)
	if trimmed != "" && isFormulaTrigger(trimmed[0]) {
		return "'" + s
	}
	return s
}

func isFormulaTrigger(b byte) bool {
	switch b {
	case '=', '+', '-', '@', '\t', '\r', '\n':
		return true
	default:
		return false
	}
}

func ensureDistinctOutputPath(inPath, clientsPath, outPath string) error {
	absOut, err := filepath.Abs(outPath)
	if err != nil {
		return fmt.Errorf("resolve output path: %w", err)
	}
	absIn, err := filepath.Abs(inPath)
	if err != nil {
		return fmt.Errorf("resolve input path: %w", err)
	}
	if absIn == absOut {
		return errors.New("--out must not overwrite --in")
	}
	if clientsPath != "" {
		absClients, err := filepath.Abs(clientsPath)
		if err != nil {
			return fmt.Errorf("resolve clients path: %w", err)
		}
		if absClients == absOut {
			return errors.New("--out must not overwrite --clients")
		}
	}
	return nil
}

// FormatMoney formats minor units as decimal rubles (for PriceUnitRub) or integer minor units (for PriceUnitMinor).
func FormatMoney(minor int64, unit domain.PriceUnit) string {
	if unit == domain.PriceUnitMinor {
		return strconv.FormatInt(minor, 10)
	}
	sign := ""
	var abs uint64
	if minor < 0 {
		sign = "-"
		abs = uint64(-(minor + 1)) + 1
	} else {
		abs = uint64(minor)
	}
	return fmt.Sprintf("%s%d.%02d", sign, abs/100, abs%100)
}

// CheckCellPII scans a single output cell for leaked email addresses or phone numbers.
// Returns the detected PII category ("email" or "phone") without returning the raw value.
func CheckCellPII(cell string) (string, bool) {
	if cell == "" {
		return "", false
	}
	if emailPattern.MatchString(cell) {
		return "email", true
	}
	for _, re := range phonePatterns {
		if re.MatchString(cell) {
			return "phone", true
		}
	}
	return "", false
}

func parseInputFiles(inPath, clientsPath string, unit domain.PriceUnit) (*domain.ParsedSnapshot, error) {
	inFile, err := os.Open(inPath)
	if err != nil {
		return nil, fmt.Errorf("open input CSV: %w", err)
	}
	defer func() { _ = inFile.Close() }()

	var clientsReader io.Reader
	if clientsPath != "" {
		cf, cErr := os.Open(clientsPath)
		if cErr != nil {
			return nil, fmt.Errorf("open clients CSV: %w", cErr)
		}
		defer func() { _ = cf.Close() }()
		clientsReader = cf
	}

	snap, err := domain.ParseSplitCSV(inFile, clientsReader, domain.CSVParseOptions{
		PriceUnit: unit,
		Currency:  domain.DefaultCurrency,
	})
	if err != nil {
		var valErr *domain.ValidationError
		if errors.As(err, &valErr) {
			return nil, fmt.Errorf("csv validation failed: %s", formatValidationErrors(valErr))
		}
		return nil, fmt.Errorf("parse input CSV: %w", err)
	}
	return snap, nil
}

type anonymizedRow struct {
	accountExtID string // used only in-memory for per-account rare plan counting; never written
	anonAccID    string
	anonSvcID    string
	priceMinor   int64
	paymentTerm  string
	expiresStr   string
	status       string
	autoProlong  string
	balanceMinor *int64
	createdStr   string
	planStr      string
}

type kAnonymityStats struct {
	RarePlansMerged  int
	ViolationsBefore int
	ViolationsAfter  int
}

func buildAnonymizedRows(
	snap *domain.ParsedSnapshot,
	salt []byte,
	keepPlanName bool,
	dateMode string,
	quantizeStepMinor int64,
	minK int,
) ([]anonymizedRow, kAnonymityStats) {
	rows := make([]anonymizedRow, 0, snap.RowCount)

	for _, acc := range snap.Accounts {
		anonAccID := SanitizeCSVCell(HashAccountID(salt, acc.ExternalID))
		var qBalance *int64
		if acc.BalanceMinor != nil {
			b := *acc.BalanceMinor
			if quantizeStepMinor > 0 {
				b = quantizeBalanceMinor(b, quantizeStepMinor)
			}
			qBalance = &b
		}

		shiftDays := 0
		if dateMode == DateModeShift {
			shiftDays = AccountDateShiftDays(salt, acc.ExternalID)
		}

		for _, svc := range acc.Services {
			anonSvcID := SanitizeCSVCell(HashServiceID(salt, svc.ExternalID))
			priceMinor := svc.PriceMinor
			if quantizeStepMinor > 0 {
				priceMinor = quantizePriceMinor(priceMinor, quantizeStepMinor)
			}
			termStr := SanitizeCSVCell(svc.PaymentTerm)
			expiresStr := SanitizeCSVCell(formatDateByMode(svc.ExpiresAt, dateMode, shiftDays))
			statusStr := SanitizeCSVCell(svc.Status)

			autoProlongStr := ""
			if svc.AutoProlong != nil {
				if *svc.AutoProlong {
					autoProlongStr = "true"
				} else {
					autoProlongStr = "false"
				}
			}

			createdStr := ""
			if svc.CreatedAt != nil {
				createdStr = SanitizeCSVCell(formatDateByMode(*svc.CreatedAt, dateMode, shiftDays))
			}

			planStr := ""
			if keepPlanName {
				planStr = SanitizeCSVCell(svc.PlanName)
			} else {
				planStr = SanitizeCSVCell(HashPlanName(salt, svc.PlanName))
			}

			rows = append(rows, anonymizedRow{
				accountExtID: acc.ExternalID,
				anonAccID:    anonAccID,
				anonSvcID:    anonSvcID,
				priceMinor:   priceMinor,
				paymentTerm:  termStr,
				expiresStr:   expiresStr,
				status:       statusStr,
				autoProlong:  autoProlongStr,
				balanceMinor: qBalance,
				createdStr:   createdStr,
				planStr:      planStr,
			})
		}
	}

	var stats kAnonymityStats
	if minK > 0 && len(rows) > 0 {
		stats = applyKAnonymity(rows, minK, quantizeStepMinor)
	}
	return rows, stats
}

func applyKAnonymity(rows []anonymizedRow, minK int, baseStepMinor int64) kAnonymityStats {
	var stats kAnonymityStats

	// Step 1: merge rare plan_names (< minK unique accounts) into "other_plan".
	planAccounts := make(map[string]map[string]struct{})
	for _, r := range rows {
		if r.planStr == "" || r.planStr == "other_plan" {
			continue
		}
		accs, ok := planAccounts[r.planStr]
		if !ok {
			accs = make(map[string]struct{})
			planAccounts[r.planStr] = accs
		}
		accs[r.accountExtID] = struct{}{}
	}

	rarePlans := make(map[string]struct{})
	for plan, accs := range planAccounts {
		if len(accs) < minK {
			rarePlans[plan] = struct{}{}
		}
	}
	stats.RarePlansMerged = len(rarePlans)
	if len(rarePlans) > 0 {
		for i := range rows {
			if _, rare := rarePlans[rows[i].planStr]; rare {
				rows[i].planStr = "other_plan"
			}
		}
	}

	// Step 2: check quasi-identifier equivalence classes.
	stats.ViolationsBefore = countKViolations(rows, minK)
	if stats.ViolationsBefore == 0 {
		return stats
	}

	// First pass generalization for violating rows: collapse non-empty plan_name -> "other_plan".
	violating := findViolatingRowIndices(rows, minK)
	for _, idx := range violating {
		if rows[idx].planStr != "" && rows[idx].planStr != "other_plan" {
			rows[idx].planStr = "other_plan"
		}
	}

	// Second pass generalization for remaining violating rows: coarsen price buckets.
	coarseSteps := buildCoarsePriceSteps(baseStepMinor)
	for _, step := range coarseSteps {
		violating = findViolatingRowIndices(rows, minK)
		if len(violating) == 0 {
			break
		}
		for _, idx := range violating {
			rows[idx].priceMinor = quantizePriceMinor(rows[idx].priceMinor, step)
		}
	}

	stats.ViolationsAfter = countKViolations(rows, minK)
	return stats
}

func buildCoarsePriceSteps(baseStepMinor int64) []int64 {
	if baseStepMinor <= 0 {
		baseStepMinor = 10_000 // 100 RUB
	}
	candidates := []int64{
		safeMul64(baseStepMinor, 5),
		safeMul64(baseStepMinor, 10),
		safeMul64(baseStepMinor, 50),
		100_000,    // 1 000 RUB
		500_000,    // 5 000 RUB
		1_000_000,  // 10 000 RUB
		5_000_000,  // 50 000 RUB
		10_000_000, // 100 000 RUB
	}
	var out []int64
	seen := make(map[int64]struct{}, len(candidates))
	for _, c := range candidates {
		if c <= baseStepMinor && c < 100_000 {
			continue
		}
		if _, ok := seen[c]; !ok {
			seen[c] = struct{}{}
			out = append(out, c)
		}
	}
	slices.Sort(out)
	return out
}

func safeMul64(a, b int64) int64 {
	if a == 0 || b == 0 {
		return 0
	}
	if a > math.MaxInt64/b {
		return math.MaxInt64 / 2
	}
	return a * b
}

func qiKey(r anonymizedRow) string {
	bal := ""
	if r.balanceMinor != nil {
		bal = strconv.FormatInt(*r.balanceMinor, 10)
	}
	return fmt.Sprintf("%s\x00%d\x00%s\x00%s\x00%s\x00%s\x00%s\x00%s",
		r.planStr, r.priceMinor, r.paymentTerm, r.status, r.autoProlong, bal, r.expiresStr, r.createdStr)
}

func buildQIEquivalenceCounts(rows []anonymizedRow) map[string]int {
	accsByKey := make(map[string]map[string]struct{}, len(rows))
	for _, r := range rows {
		k := qiKey(r)
		accs, ok := accsByKey[k]
		if !ok {
			accs = make(map[string]struct{})
			accsByKey[k] = accs
		}
		accs[r.accountExtID] = struct{}{}
	}
	counts := make(map[string]int, len(accsByKey))
	for k, accs := range accsByKey {
		counts[k] = len(accs)
	}
	return counts
}

func countKViolations(rows []anonymizedRow, minK int) int {
	counts := buildQIEquivalenceCounts(rows)
	violations := 0
	for _, r := range rows {
		if counts[qiKey(r)] < minK {
			violations++
		}
	}
	return violations
}

func findViolatingRowIndices(rows []anonymizedRow, minK int) []int {
	counts := buildQIEquivalenceCounts(rows)
	var out []int
	for i, r := range rows {
		if counts[qiKey(r)] < minK {
			out = append(out, i)
		}
	}
	return out
}

func writeAnonymizedRows(w io.Writer, rows []anonymizedRow, unit domain.PriceUnit) error {
	cw := csv.NewWriter(w)
	if err := cw.Write(OutputHeaders); err != nil {
		return fmt.Errorf("write CSV header: %w", err)
	}

	for _, r := range rows {
		balanceStr := ""
		if r.balanceMinor != nil {
			balanceStr = FormatMoney(*r.balanceMinor, unit)
		}
		row := []string{
			r.anonAccID,
			r.anonSvcID,
			FormatMoney(r.priceMinor, unit),
			r.paymentTerm,
			r.expiresStr,
			r.status,
			r.autoProlong,
			balanceStr,
			r.createdStr,
			r.planStr,
		}
		if err := cw.Write(row); err != nil {
			return fmt.Errorf("write CSV row: %w", err)
		}
	}

	cw.Flush()
	if err := cw.Error(); err != nil {
		return fmt.Errorf("flush CSV output: %w", err)
	}
	return nil
}

// ParseSaltEnv validates and decodes NORISK_ANONYMIZE_SALT: accepts either a hex string
// of >= 64 hex chars (decoding to >= 32 bytes) or a raw string of >= 32 bytes,
// rejecting whitespace-only and low-entropy strings (< 8 unique bytes).
func ParseSaltEnv(raw string) ([]byte, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, fmt.Errorf("%s must not be empty", EnvAnonymizeSalt)
	}
	if isHexString(trimmed) {
		if len(trimmed) < RecommendedSaltBytes*2 || len(trimmed)%2 != 0 {
			return nil, fmt.Errorf("%s hex string must be at least %d hex characters (%d bytes)", EnvAnonymizeSalt, RecommendedSaltBytes*2, RecommendedSaltBytes)
		}
		decoded, err := hex.DecodeString(trimmed)
		if err != nil {
			return nil, fmt.Errorf("decode %s hex: %w", EnvAnonymizeSalt, err)
		}
		if len(decoded) < RecommendedSaltBytes {
			return nil, fmt.Errorf("%s decoded salt must be at least %d bytes", EnvAnonymizeSalt, RecommendedSaltBytes)
		}
		if countUniqueBytes(decoded) < 8 {
			return nil, fmt.Errorf("%s has too low entropy (at least 8 unique bytes required)", EnvAnonymizeSalt)
		}
		return decoded, nil
	}
	if len(trimmed) < RecommendedSaltBytes {
		return nil, fmt.Errorf("%s must be at least %d bytes (got %d)", EnvAnonymizeSalt, RecommendedSaltBytes, len(trimmed))
	}
	saltBytes := []byte(trimmed)
	if countUniqueBytes(saltBytes) < 8 {
		return nil, fmt.Errorf("%s has too low entropy (at least 8 unique bytes required)", EnvAnonymizeSalt)
	}
	return saltBytes, nil
}

func countUniqueBytes(b []byte) int {
	var seen [256]bool
	unique := 0
	for _, v := range b {
		if !seen[v] {
			seen[v] = true
			unique++
		}
	}
	return unique
}

func isHexString(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func checkDBSaltMismatch(dbPath string, salt []byte) error {
	info, err := os.Stat(dbPath)
	if err != nil {
		return fmt.Errorf("stat target db for salt check: %w", err)
	}
	if info.IsDir() {
		return fmt.Errorf("target db path %q is a directory", dbPath)
	}
	dsn := dbPath + "?_pragma=query_only(1)&_pragma=busy_timeout(5000)"
	if strings.Contains(dbPath, "?") {
		dsn = dbPath + "&_pragma=query_only(1)&_pragma=busy_timeout(5000)"
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return fmt.Errorf("open target db for salt check: %w", err)
	}
	defer func() { _ = db.Close() }()

	var dbSalt string
	err = db.QueryRow(`SELECT value FROM app_meta WHERE key = 'pii_hash_salt'`).Scan(&dbSalt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return nil
		}
		return fmt.Errorf("query pii_hash_salt from target db: %w", err)
	}

	if subtle.ConstantTimeCompare(salt, []byte(dbSalt)) == 1 {
		return errors.New("anonymization salt must not match pii_hash_salt in target database")
	}
	if decoded, decErr := hex.DecodeString(strings.TrimSpace(dbSalt)); decErr == nil {
		if subtle.ConstantTimeCompare(salt, decoded) == 1 {
			return errors.New("anonymization salt must not match pii_hash_salt in target database")
		}
	}
	saltHex := strings.ToLower(hex.EncodeToString(salt))
	if subtle.ConstantTimeCompare([]byte(saltHex), []byte(strings.ToLower(strings.TrimSpace(dbSalt)))) == 1 {
		return errors.New("anonymization salt must not match pii_hash_salt in target database")
	}
	return nil
}

func normalizeDateMode(raw string) (string, error) {
	mode := strings.ToLower(strings.TrimSpace(raw))
	if mode == "" {
		return DateModeExact, nil
	}
	switch mode {
	case DateModeExact, DateModeShift, DateModeWeek, DateModeMonth:
		return mode, nil
	default:
		return "", fmt.Errorf("unsupported --date-mode %q (expected exact, shift, week, or month)", raw)
	}
}

// AccountDateShiftDays returns a deterministic non-zero integer day offset in [-30, +30] \ {0}
// derived from HMAC-SHA256(salt, "date_shift:" + externalID).
func AccountDateShiftDays(salt []byte, externalID string) int {
	mac := hmac.New(sha256.New, salt)
	mac.Write([]byte("date_shift:"))
	mac.Write([]byte(externalID))
	sum := mac.Sum(nil)
	idx := int(binary.BigEndian.Uint64(sum[:8]) % 60)
	if idx < 30 {
		return idx - 30 // -30 .. -1
	}
	return idx - 29 // +1 .. +30
}

func formatDateByMode(t time.Time, mode string, shiftDays int) string {
	utc := t.UTC()
	switch mode {
	case DateModeShift:
		return utc.AddDate(0, 0, shiftDays).Format(time.RFC3339)
	case DateModeWeek:
		offset := (int(utc.Weekday()) + 6) % 7 // Monday = 0 .. Sunday = 6
		monday := time.Date(utc.Year(), utc.Month(), utc.Day()-offset, 0, 0, 0, 0, time.UTC)
		return monday.Format("2006-01-02")
	case DateModeMonth:
		first := time.Date(utc.Year(), utc.Month(), 1, 0, 0, 0, 0, time.UTC)
		return first.Format("2006-01-02")
	default:
		return utc.Format(time.RFC3339)
	}
}

func quantizePriceMinor(val, step int64) int64 {
	if step <= 0 || val == 0 {
		return val
	}
	if val < 0 {
		return quantizeBalanceMinor(val, step)
	}
	rounded := quantizePositiveInt64(val, step)
	if rounded < step {
		return step
	}
	return rounded
}

func quantizeBalanceMinor(val, step int64) int64 {
	if step <= 0 || val == 0 {
		return val
	}
	if val > 0 {
		return quantizePositiveInt64(val, step)
	}
	var abs uint64
	if val == math.MinInt64 {
		abs = uint64(math.MaxInt64) + 1
	} else {
		abs = uint64(-val)
	}
	ustep := uint64(step)
	rounded := ((abs + ustep/2) / ustep) * ustep
	if rounded == 0 {
		return 0
	}
	if rounded > math.MaxInt64 {
		return math.MinInt64
	}
	return -int64(rounded)
}

func quantizePositiveInt64(val, step int64) int64 {
	uval := uint64(val)
	ustep := uint64(step)
	rounded := ((uval + ustep/2) / ustep) * ustep
	if rounded > math.MaxInt64 {
		return (math.MaxInt64 / step) * step
	}
	return int64(rounded)
}

func postScanCSVFile(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open temp CSV for post-scan: %w", err)
	}
	defer func() { _ = f.Close() }()

	r := csv.NewReader(f)
	r.FieldsPerRecord = len(OutputHeaders)

	rowNum := 0
	for {
		rec, rErr := r.Read()
		if errors.Is(rErr, io.EOF) {
			break
		}
		if rErr != nil {
			return fmt.Errorf("post-scan read error: %w", rErr)
		}
		rowNum++
		for colIdx, cell := range rec {
			if kind, leaked := CheckCellPII(cell); leaked {
				colName := fmt.Sprintf("col_%d", colIdx+1)
				if colIdx < len(OutputHeaders) {
					colName = OutputHeaders[colIdx]
				}
				return fmt.Errorf("post-scan detected potential PII (%s) at row %d column %s; output file was not written", kind, rowNum, colName)
			}
		}
	}
	return nil
}

func formatValidationErrors(valErr *domain.ValidationError) string {
	if valErr == nil || len(valErr.Errors) == 0 {
		if valErr != nil && valErr.Truncated {
			return "... (truncated)"
		}
		return ""
	}
	parts := make([]string, 0, len(valErr.Errors))
	for _, fe := range valErr.Errors {
		parts = append(parts, fmt.Sprintf("{row:%d field:%s code:%s message:%s}", fe.Row, fe.Field, fe.Code, fe.Message))
	}
	out := strings.Join(parts, "; ")
	if valErr.Truncated {
		out += "; ... (truncated)"
	}
	return out
}
