package config

import (
	"math"
	"strconv"
	"strings"
	"testing"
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
