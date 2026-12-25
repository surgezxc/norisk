package anonymize

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"norisk/internal/domain"
)

const (
	// MinSaltBytes is the minimum accepted salt length in bytes.
	MinSaltBytes = 16
	// DefaultSaltBytes is the length of a newly generated salt file (32 random bytes).
	DefaultSaltBytes = 32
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
	InPath       string
	OutPath      string
	SaltFile     string
	InitSalt     bool
	ClientsPath  string
	KeepPlanName bool
	PriceUnit    domain.PriceUnit
}

// Result reports anonymized row/entity counts without exposing PII.
type Result struct {
	AccountsCount    int
	ServicesCount    int
	SkippedOrderRows int
	DetectedCP1251   bool
	SaltInitialized  bool
	OutPath          string
}

// Run parses an input CSV (and optional clients.csv), anonymizes IDs with HMAC-SHA256,
// strips all PII columns via a strict allowlist, sanitizes formula triggers, post-scans
// every output cell for leaked emails/phones, and atomically writes OutPath only on success.
func Run(opts Options) (Result, error) {
	inPath := strings.TrimSpace(opts.InPath)
	outPath := strings.TrimSpace(opts.OutPath)
	saltPath := strings.TrimSpace(opts.SaltFile)
	clientsPath := strings.TrimSpace(opts.ClientsPath)

	if inPath == "" {
		return Result{}, errors.New("--in is required")
	}
	if outPath == "" {
		return Result{}, errors.New("--out is required")
	}
	if saltPath == "" {
		return Result{}, errors.New("--salt-file is required")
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

	salt, saltInit, err := LoadOrInitSalt(saltPath, opts.InitSalt)
	if err != nil {
		return Result{}, err
	}

	snap, err := parseInputFiles(inPath, clientsPath, unit)
	if err != nil {
		return Result{}, err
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

	if err := writeAnonymizedCSV(tmpFile, snap, salt, unit, opts.KeepPlanName); err != nil {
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
		AccountsCount:    len(snap.Accounts),
		ServicesCount:    servicesCount,
		SkippedOrderRows: snap.SkippedOrderRows,
		DetectedCP1251:   snap.DetectedCP1251,
		SaltInitialized:  saltInit,
		OutPath:          outPath,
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

func writeAnonymizedCSV(w io.Writer, snap *domain.ParsedSnapshot, salt []byte, unit domain.PriceUnit, keepPlanName bool) error {
	cw := csv.NewWriter(w)
	if err := cw.Write(OutputHeaders); err != nil {
		return fmt.Errorf("write CSV header: %w", err)
	}

	for _, acc := range snap.Accounts {
		anonAccID := SanitizeCSVCell(HashAccountID(salt, acc.ExternalID))
		balanceStr := ""
		if acc.BalanceMinor != nil {
			balanceStr = FormatMoney(*acc.BalanceMinor, unit)
		}

		for _, svc := range acc.Services {
			anonSvcID := SanitizeCSVCell(HashServiceID(salt, svc.ExternalID))
			priceStr := FormatMoney(svc.PriceMinor, unit)
			termStr := SanitizeCSVCell(svc.PaymentTerm)
			expiresStr := SanitizeCSVCell(svc.ExpiresAt.UTC().Format(time.RFC3339))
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
				createdStr = SanitizeCSVCell(svc.CreatedAt.UTC().Format(time.RFC3339))
			}

			planStr := ""
			if keepPlanName {
				planStr = SanitizeCSVCell(svc.PlanName)
			} else {
				planStr = SanitizeCSVCell(HashPlanName(salt, svc.PlanName))
			}

			row := []string{
				anonAccID,
				anonSvcID,
				priceStr,
				termStr,
				expiresStr,
				statusStr,
				autoProlongStr,
				balanceStr,
				createdStr,
				planStr,
			}
			if err := cw.Write(row); err != nil {
				return fmt.Errorf("write CSV row: %w", err)
			}
		}
	}

	cw.Flush()
	if err := cw.Error(); err != nil {
		return fmt.Errorf("flush CSV output: %w", err)
	}
	return nil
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
