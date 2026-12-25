package config

import (
	"math"
	"strconv"
	"strings"
	"testing"
	"time"
)

func mapLookup(env map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) {
		v, ok := env[k]
		return v, ok
	}
}

func TestLoadFailClosedWithoutAdminPassword(t *testing.T) {
	// Source: Phase 0.2 security invariant (fail-closed when NORISK_DEMO_MODE=false and password empty).
	_, err := Load(mapLookup(map[string]string{}))
	if err == nil {
		t.Fatal("expected error when NORISK_ADMIN_PASSWORD is missing and NORISK_DEMO_MODE=false")
	}
	if !strings.Contains(err.Error(), "NORISK_ADMIN_PASSWORD") {
		t.Fatalf("expected error mentioning NORISK_ADMIN_PASSWORD, got: %v", err)
	}

	_, err = Load(mapLookup(map[string]string{
		"NORISK_DEMO_MODE":      "false",
		"NORISK_ADMIN_PASSWORD": "   ",
	}))
	if err == nil {
		t.Fatal("expected error for whitespace-only NORISK_ADMIN_PASSWORD")
	}

	cfgUsersOnly, err := Load(mapLookup(map[string]string{
		"NORISK_DEMO_MODE":      "false",
		"NORISK_AUTH_USERS_ONLY": "true",
	}))
	if err != nil {
		t.Fatalf("NORISK_AUTH_USERS_ONLY=true should allow empty NORISK_ADMIN_PASSWORD, got: %v", err)
	}
	if !cfgUsersOnly.AuthUsersOnly {
		t.Fatal("expected AuthUsersOnly=true")
	}
}

func TestLoadDefaultsWithPassword(t *testing.T) {
	// Expected defaults per docs/adr/003-rules-snapshot-diff-and-cohort-freeze.md and docs/routes-and-ui.md.
	cfg, err := Load(mapLookup(map[string]string{
		"NORISK_ADMIN_PASSWORD": "s3cr3t-password",
	}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.Addr != ":8080" {
		t.Errorf("Addr = %q, want :8080", cfg.Addr)
	}
	if cfg.DBPath != "./data/norisk.db" {
		t.Errorf("DBPath = %q, want ./data/norisk.db", cfg.DBPath)
	}
	if cfg.DemoMode {
		t.Errorf("DemoMode = true, want false")
	}
	if cfg.ControlPercent != 30 {
		t.Errorf("ControlPercent = %d, want 30", cfg.ControlPercent)
	}
	if cfg.MinLossRub != 0 || cfg.MinLossMinor() != 0 {
		t.Errorf("MinLossRub = %d (minor %d), want 0", cfg.MinLossRub, cfg.MinLossMinor())
	}
	if cfg.VIPLossRub != 0 || cfg.VIPLossMinor() != 0 {
		t.Errorf("VIPLossRub = %d (minor %d), want 0", cfg.VIPLossRub, cfg.VIPLossMinor())
	}
	if cfg.WindowDays != 30 {
		t.Errorf("WindowDays = %d, want 30", cfg.WindowDays)
	}
	if cfg.CookieSecure {
		t.Errorf("CookieSecure = true, want false")
	}
}

func TestLoadDemoModeAllowsEmptyPassword(t *testing.T) {
	cfg, err := Load(mapLookup(map[string]string{
		"NORISK_DEMO_MODE": "true",
	}))
	if err != nil {
		t.Fatalf("unexpected error in demo mode: %v", err)
	}
	if !cfg.DemoMode {
		t.Fatal("expected DemoMode=true")
	}
}

func TestLoadCustomValuesAndValidation(t *testing.T) {
	cfg, err := Load(mapLookup(map[string]string{
		"NORISK_ADDR":            "127.0.0.1:9090",
		"NORISK_DB_PATH":         "/data/custom.db",
		"NORISK_ADMIN_PASSWORD":  "strongpass",
		"NORISK_CONTROL_PERCENT": "20",
		"NORISK_MIN_LOSS_RUB":    "1500",
		"NORISK_VIP_LOSS_RUB":    "50000",
		"NORISK_WINDOW_DAYS":     "60",
		"NORISK_COOKIE_SECURE":   "true",
		"NORISK_TRUSTED_ORIGINS": "https://NoRisk.Example.RU, http://localhost:8080/",
	}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Addr != "127.0.0.1:9090" {
		t.Errorf("Addr = %q", cfg.Addr)
	}
	if cfg.DBPath != "/data/custom.db" {
		t.Errorf("DBPath = %q", cfg.DBPath)
	}
	if cfg.ControlPercent != 20 {
		t.Errorf("ControlPercent = %d, want 20", cfg.ControlPercent)
	}
	if cfg.MinLossMinor() != 150000 {
		t.Errorf("MinLossMinor = %d, want 150000", cfg.MinLossMinor())
	}
	if cfg.VIPLossMinor() != 5000000 {
		t.Errorf("VIPLossMinor = %d, want 5000000", cfg.VIPLossMinor())
	}
	if cfg.WindowDays != 60 {
		t.Errorf("WindowDays = %d, want 60", cfg.WindowDays)
	}
	if !cfg.CookieSecure {
		t.Errorf("CookieSecure = false, want true")
	}
	if len(cfg.TrustedOrigins) != 2 || cfg.TrustedOrigins[0] != "https://norisk.example.ru" || cfg.TrustedOrigins[1] != "http://localhost:8080" {
		t.Errorf("TrustedOrigins = %#v", cfg.TrustedOrigins)
	}

	// Out-of-range validations per docs/adr/003.
	badCases := []struct {
		name string
		env  map[string]string
	}{
		{"control > 50", map[string]string{"NORISK_ADMIN_PASSWORD": "p", "NORISK_CONTROL_PERCENT": "51"}},
		{"control < 0", map[string]string{"NORISK_ADMIN_PASSWORD": "p", "NORISK_CONTROL_PERCENT": "-1"}},
		{"min_loss < 0", map[string]string{"NORISK_ADMIN_PASSWORD": "p", "NORISK_MIN_LOSS_RUB": "-10"}},
		{"min_loss overflow", map[string]string{"NORISK_ADMIN_PASSWORD": "p", "NORISK_MIN_LOSS_RUB": strconv.FormatInt(math.MaxInt64/100+1, 10)}},
		{"vip_loss < 0", map[string]string{"NORISK_ADMIN_PASSWORD": "p", "NORISK_VIP_LOSS_RUB": "-1"}},
		{"vip_loss overflow", map[string]string{"NORISK_ADMIN_PASSWORD": "p", "NORISK_VIP_LOSS_RUB": strconv.FormatInt(math.MaxInt64/100+1, 10)}},
		{"window <= 0", map[string]string{"NORISK_ADMIN_PASSWORD": "p", "NORISK_WINDOW_DAYS": "0"}},
		{"bad origin", map[string]string{"NORISK_ADMIN_PASSWORD": "p", "NORISK_TRUSTED_ORIGINS": "ftp://bad.host"}},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Load(mapLookup(tc.env)); err == nil {
				t.Fatalf("expected validation error for case %s", tc.name)
			}
		})
	}
}

func TestLoadProductRadarConfig(t *testing.T) {
	cfg, err := Load(mapLookup(map[string]string{
		"NORISK_ADMIN_PASSWORD": "s3cr3t-password",
	}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.PublicLanding {
		t.Errorf("PublicLanding = true, want false")
	}
	if cfg.DemoAutoSeed {
		t.Errorf("DemoAutoSeed = true, want false")
	}
	if cfg.FeedbackURL != "" {
		t.Errorf("FeedbackURL = %q, want empty", cfg.FeedbackURL)
	}

	cfg, err = Load(mapLookup(map[string]string{
		"NORISK_DEMO_MODE":      "true",
		"NORISK_PUBLIC_LANDING": "true",
		"NORISK_DEMO_AUTOSEED":  "true",
		"NORISK_FEEDBACK_URL":   "  https://feedback.example.com/norisk  ",
	}))
	if err != nil {
		t.Fatalf("unexpected error with valid Product Radar config: %v", err)
	}
	if !cfg.PublicLanding || !cfg.DemoAutoSeed {
		t.Errorf("expected PublicLanding=true and DemoAutoSeed=true, got %+v", cfg)
	}
	if cfg.FeedbackURL != "https://feedback.example.com/norisk" {
		t.Errorf("FeedbackURL = %q, want trimmed https URL", cfg.FeedbackURL)
	}

	// Whitespace-only NORISK_FEEDBACK_URL is treated as empty.
	cfg, err = Load(mapLookup(map[string]string{
		"NORISK_DEMO_MODE":    "true",
		"NORISK_FEEDBACK_URL": "   ",
	}))
	if err != nil {
		t.Fatalf("unexpected error for whitespace NORISK_FEEDBACK_URL: %v", err)
	}
	if cfg.FeedbackURL != "" {
		t.Errorf("FeedbackURL = %q, want empty", cfg.FeedbackURL)
	}

	badFeedbackURLs := []string{
		"http://feedback.example.com",
		"javascript:alert(1)",
		"https://",
		"not-a-url",
		"://missing-scheme",
	}
	for _, raw := range badFeedbackURLs {
		t.Run("bad_feedback_url_"+raw, func(t *testing.T) {
			_, err := Load(mapLookup(map[string]string{
				"NORISK_DEMO_MODE":    "true",
				"NORISK_FEEDBACK_URL": raw,
			}))
			if err == nil {
				t.Fatalf("expected error for NORISK_FEEDBACK_URL=%q", raw)
			}
		})
	}
}

func TestLoadTrustedProxies(t *testing.T) {
	cfg, err := Load(mapLookup(map[string]string{
		"NORISK_ADMIN_PASSWORD": "s3cr3t-password",
	}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(cfg.TrustedProxies) != 0 {
		t.Fatalf("TrustedProxies = %v, want empty by default", cfg.TrustedProxies)
	}

	cfg, err = Load(mapLookup(map[string]string{
		"NORISK_ADMIN_PASSWORD":  "s3cr3t-password",
		"NORISK_TRUSTED_PROXIES": " 127.0.0.1/32, 10.0.0.5/8 , ::1/128 ",
	}))
	if err != nil {
		t.Fatalf("unexpected error with valid CIDRs: %v", err)
	}
	if len(cfg.TrustedProxies) != 3 {
		t.Fatalf("len(TrustedProxies) = %d, want 3", len(cfg.TrustedProxies))
	}
	if got := cfg.TrustedProxies[1].String(); got != "10.0.0.0/8" {
		t.Errorf("TrustedProxies[1] = %q, want masked 10.0.0.0/8", got)
	}

	for _, bad := range []string{"not-a-cidr", "127.0.0.1", "10.0.0.0/33", "2001:db8::/129"} {
		t.Run("bad_"+bad, func(t *testing.T) {
			_, err := Load(mapLookup(map[string]string{
				"NORISK_ADMIN_PASSWORD":  "s3cr3t-password",
				"NORISK_TRUSTED_PROXIES": bad,
			}))
			if err == nil {
				t.Fatalf("expected error for invalid NORISK_TRUSTED_PROXIES=%q", bad)
			}
		})
	}
}

func TestLoadDemoDestructiveCooldown(t *testing.T) {
	cfg, err := Load(mapLookup(map[string]string{
		"NORISK_DEMO_MODE": "true",
	}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.DemoDestructiveCooldown != 60*time.Second {
		t.Fatalf("DemoDestructiveCooldown = %v, want 60s by default", cfg.DemoDestructiveCooldown)
	}
	if cfg.DemoMaxSandboxes != 40 {
		t.Fatalf("DemoMaxSandboxes = %d, want 40", cfg.DemoMaxSandboxes)
	}
	if cfg.DemoSandboxTTL != 20*time.Minute {
		t.Fatalf("DemoSandboxTTL = %v, want 20m", cfg.DemoSandboxTTL)
	}
	if cfg.DemoSandboxOpenPool != 10 {
		t.Fatalf("DemoSandboxOpenPool = %d, want 10", cfg.DemoSandboxOpenPool)
	}

	cfg, err = Load(mapLookup(map[string]string{
		"NORISK_DEMO_MODE":                 "true",
		"NORISK_DEMO_DESTRUCTIVE_COOLDOWN": "0s",
	}))
	if err != nil {
		t.Fatalf("unexpected error for explicit 0s: %v", err)
	}
	if cfg.DemoDestructiveCooldown != 0 {
		t.Fatalf("DemoDestructiveCooldown = %v, want 0", cfg.DemoDestructiveCooldown)
	}

	cfg, err = Load(mapLookup(map[string]string{
		"NORISK_DEMO_MODE":                 "true",
		"NORISK_DEMO_DESTRUCTIVE_COOLDOWN": " 15s ",
		"NORISK_DEMO_MAX_SANDBOXES":        "12",
		"NORISK_DEMO_SANDBOX_TTL":          "10m",
		"NORISK_DEMO_SANDBOX_OPEN_POOL":    "4",
	}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.DemoDestructiveCooldown != 15*time.Second {
		t.Fatalf("DemoDestructiveCooldown = %v, want 15s", cfg.DemoDestructiveCooldown)
	}
	if cfg.DemoMaxSandboxes != 12 || cfg.DemoSandboxTTL != 10*time.Minute || cfg.DemoSandboxOpenPool != 4 {
		t.Fatalf("unexpected sandbox config: max=%d ttl=%v pool=%d", cfg.DemoMaxSandboxes, cfg.DemoSandboxTTL, cfg.DemoSandboxOpenPool)
	}

	for _, env := range []map[string]string{
		{"NORISK_DEMO_MODE": "true", "NORISK_DEMO_DESTRUCTIVE_COOLDOWN": "-1s"},
		{"NORISK_DEMO_MODE": "true", "NORISK_DEMO_DESTRUCTIVE_COOLDOWN": "60"},
		{"NORISK_DEMO_MODE": "true", "NORISK_DEMO_DESTRUCTIVE_COOLDOWN": "invalid"},
		{"NORISK_DEMO_MODE": "true", "NORISK_DEMO_MAX_SANDBOXES": "0"},
		{"NORISK_DEMO_MODE": "true", "NORISK_DEMO_SANDBOX_TTL": "0s"},
		{"NORISK_DEMO_MODE": "true", "NORISK_DEMO_SANDBOX_OPEN_POOL": "1"},
	} {
		if _, err := Load(mapLookup(env)); err == nil {
			t.Fatalf("expected validation error for env %+v", env)
		}
	}
}

func TestLoadOperatorDetails(t *testing.T) {
	// Empty/missing NORISK_OPERATOR_* must succeed in both production and demo modes.
	cfg, err := Load(mapLookup(map[string]string{
		"NORISK_ADMIN_PASSWORD": "s3cr3t-password",
	}))
	if err != nil {
		t.Fatalf("unexpected error without NORISK_OPERATOR_*: %v", err)
	}
	if cfg.OperatorName != "" || cfg.OperatorStatus != "" || cfg.OperatorINN != "" || cfg.OperatorEmail != "" {
		t.Fatalf("expected empty operator fields by default, got %+v", cfg)
	}

	// Whitespace-only values are trimmed to empty strings without error.
	cfg, err = Load(mapLookup(map[string]string{
		"NORISK_DEMO_MODE":       "true",
		"NORISK_OPERATOR_NAME":   "   ",
		"NORISK_OPERATOR_STATUS": "\t ",
		"NORISK_OPERATOR_INN":    "  ",
		"NORISK_OPERATOR_EMAIL":  " \n ",
	}))
	if err != nil {
		t.Fatalf("unexpected error with whitespace NORISK_OPERATOR_*: %v", err)
	}
	if cfg.OperatorName != "" || cfg.OperatorStatus != "" || cfg.OperatorINN != "" || cfg.OperatorEmail != "" {
		t.Fatalf("expected trimmed empty operator fields, got %+v", cfg)
	}

	// Non-empty values are trimmed.
	cfg, err = Load(mapLookup(map[string]string{
		"NORISK_DEMO_MODE":       "true",
		"NORISK_OPERATOR_NAME":   "  Иванов Иван Иванович  ",
		"NORISK_OPERATOR_STATUS": "  Самозанятый (плательщик НПД)  ",
		"NORISK_OPERATOR_INN":    "  123456789012  ",
		"NORISK_OPERATOR_EMAIL":  "  operator@example.test  ",
	}))
	if err != nil {
		t.Fatalf("unexpected error with valid NORISK_OPERATOR_*: %v", err)
	}
	if cfg.OperatorName != "Иванов Иван Иванович" {
		t.Errorf("OperatorName = %q, want %q", cfg.OperatorName, "Иванов Иван Иванович")
	}
	if cfg.OperatorStatus != "Самозанятый (плательщик НПД)" {
		t.Errorf("OperatorStatus = %q, want %q", cfg.OperatorStatus, "Самозанятый (плательщик НПД)")
	}
	if cfg.OperatorINN != "123456789012" {
		t.Errorf("OperatorINN = %q, want %q", cfg.OperatorINN, "123456789012")
	}
	if cfg.OperatorEmail != "operator@example.test" {
		t.Errorf("OperatorEmail = %q, want %q", cfg.OperatorEmail, "operator@example.test")
	}
}

func TestLoadBillingAccountURLValidation(t *testing.T) {
	base := map[string]string{"NORISK_ADMIN_PASSWORD": "secret"}

	// Valid https URL with placeholder.
	envOK := map[string]string{
		"NORISK_ADMIN_PASSWORD":     "secret",
		"NORISK_BILLING_ACCOUNT_URL": "https://bill.example.ru/billmgr?func=user.edit&elid={account_id}",
	}
	cfg, err := Load(mapLookup(envOK))
	if err != nil {
		t.Fatalf("unexpected error for valid billing URL: %v", err)
	}
	if cfg.BillingAccountURL != envOK["NORISK_BILLING_ACCOUNT_URL"] {
		t.Fatalf("BillingAccountURL = %q", cfg.BillingAccountURL)
	}

	// Reject javascript:, missing placeholder, missing host, userinfo, and placeholder in scheme/host.
	for _, bad := range []string{
		"javascript:alert({account_id})",
		"data:text/html,{account_id}",
		"https://bill.example.ru/billmgr?func=user.edit",
		"ftp://bill.example.ru/{account_id}",
		"https:///only-path/{account_id}",
		"https://user:pass@bill.example.ru/{account_id}",
		"https://{account_id}:pass@bill.example.ru/u",
		"https://{account_id}.example.ru/user",
		"{account_id}://bill.example.ru/user",
	} {
		envBad := map[string]string{
			"NORISK_ADMIN_PASSWORD":      base["NORISK_ADMIN_PASSWORD"],
			"NORISK_BILLING_ACCOUNT_URL": bad,
		}
		if _, err := Load(mapLookup(envBad)); err == nil {
			t.Errorf("expected error for invalid NORISK_BILLING_ACCOUNT_URL %q, got nil", bad)
		}
	}
}

func TestLoadTimezone(t *testing.T) {
	cfg, err := Load(mapLookup(map[string]string{
		"NORISK_ADMIN_PASSWORD": "secret",
	}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Timezone != DefaultTimezone || cfg.Location == nil || cfg.Location.String() != "Europe/Moscow" {
		t.Fatalf("default Timezone=%q Location=%v, want Europe/Moscow", cfg.Timezone, cfg.Location)
	}

	cfgUTC, err := Load(mapLookup(map[string]string{
		"NORISK_ADMIN_PASSWORD": "secret",
		"NORISK_TIMEZONE":       "utc",
	}))
	if err != nil {
		t.Fatalf("unexpected error for UTC: %v", err)
	}
	if cfgUTC.Timezone != "UTC" || cfgUTC.Location != time.UTC {
		t.Fatalf("UTC Timezone=%q Location=%v", cfgUTC.Timezone, cfgUTC.Location)
	}

	if _, err := Load(mapLookup(map[string]string{
		"NORISK_ADMIN_PASSWORD": "secret",
		"NORISK_TIMEZONE":       "Invalid/Timezone",
	})); err == nil {
		t.Fatal("expected error for invalid NORISK_TIMEZONE")
	}
}
