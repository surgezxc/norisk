package config

import (
	"errors"
	"fmt"
	"math"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"norisk/internal/domain"
)

const (
	DefaultAddr                    = ":8080"
	DefaultDBPath                  = "./data/norisk.db"
	DefaultControlPercent          = 30
	DefaultMinLossRub              = 0
	DefaultVIPLossRub              = 0
	DefaultWindowDays              = 30
	DefaultTimezone                = "Europe/Moscow"
	DefaultDemoDestructiveCooldown = 60 * time.Second
	DefaultDemoMaxSandboxes        = 40
	DefaultDemoSandboxTTL          = 20 * time.Minute
	DefaultDemoSandboxOpenPool     = 10
	MaxLossRub                     = math.MaxInt64 / 100
)

// Config holds runtime settings loaded from environment variables.
type Config struct {
	Addr           string
	DBPath         string
	AdminPassword  string
	AuthUsersOnly  bool
	DemoMode       bool
	ControlPercent int
	MinLossRub     int64
	VIPLossRub     int64
	WindowDays     int
	ScoringPreset  domain.ScoringPreset
	Timezone       string
	Location       *time.Location
	CookieSecure   bool
	TrustedOrigins []string
	TrustedProxies []netip.Prefix
	PublicLanding           bool
	DemoAutoSeed            bool
	DemoDestructiveCooldown time.Duration
	DemoMaxSandboxes        int
	DemoSandboxTTL          time.Duration
	DemoSandboxOpenPool     int
	FeedbackURL             string
	BillingAccountURL       string
	OperatorName            string
	OperatorStatus          string
	OperatorINN             string
	OperatorOGRN            string
	OperatorAddress         string
	OperatorEmail           string
}

// MinLossMinor returns NORISK_MIN_LOSS_RUB converted to minor currency units.
func (c Config) MinLossMinor() int64 {
	return c.MinLossRub * 100
}

// VIPLossMinor returns NORISK_VIP_LOSS_RUB converted to minor currency units.
func (c Config) VIPLossMinor() int64 {
	return c.VIPLossRub * 100
}

// ResolvedLocation returns Location if set, or loads Timezone (defaulting to Europe/Moscow).
func (c Config) ResolvedLocation() *time.Location {
	if c.Location != nil {
		return c.Location
	}
	tz := strings.TrimSpace(c.Timezone)
	if tz == "" {
		tz = DefaultTimezone
	}
	if strings.EqualFold(tz, "UTC") {
		return time.UTC
	}
	if loc, err := time.LoadLocation(tz); err == nil {
		return loc
	}
	return time.FixedZone("МСК", 3*3600)
}

// LoadFromEnv loads and validates configuration from process environment variables.
func LoadFromEnv() (Config, error) {
	return Load(os.LookupEnv)
}

// Load parses and validates configuration using the provided lookup function.
func Load(lookup func(string) (string, bool)) (Config, error) {
	cfg := Config{
		Addr:                    DefaultAddr,
		DBPath:                  DefaultDBPath,
		ControlPercent:          DefaultControlPercent,
		MinLossRub:              DefaultMinLossRub,
		VIPLossRub:              DefaultVIPLossRub,
		WindowDays:              DefaultWindowDays,
		ScoringPreset:           domain.PresetBalanced,
		Timezone:                DefaultTimezone,
		DemoDestructiveCooldown: DefaultDemoDestructiveCooldown,
		DemoMaxSandboxes:        DefaultDemoMaxSandboxes,
		DemoSandboxTTL:          DefaultDemoSandboxTTL,
		DemoSandboxOpenPool:     DefaultDemoSandboxOpenPool,
	}

	if v, ok := lookup("NORISK_ADDR"); ok && strings.TrimSpace(v) != "" {
		cfg.Addr = strings.TrimSpace(v)
	}

	if v, ok := lookup("NORISK_DB_PATH"); ok && strings.TrimSpace(v) != "" {
		cfg.DBPath = strings.TrimSpace(v)
	}

	if v, ok := lookup("NORISK_ADMIN_PASSWORD"); ok {
		cfg.AdminPassword = v
	}

	var err error
	if cfg.DemoMode, err = parseBoolEnv(lookup, "NORISK_DEMO_MODE", false); err != nil {
		return Config{}, err
	}

	if cfg.AuthUsersOnly, err = parseBoolEnv(lookup, "NORISK_AUTH_USERS_ONLY", false); err != nil {
		return Config{}, err
	}

	if cfg.CookieSecure, err = parseBoolEnv(lookup, "NORISK_COOKIE_SECURE", false); err != nil {
		return Config{}, err
	}

	if cfg.ControlPercent, err = parseIntEnv(lookup, "NORISK_CONTROL_PERCENT", DefaultControlPercent); err != nil {
		return Config{}, err
	}
	if cfg.ControlPercent < 0 || cfg.ControlPercent > 50 {
		return Config{}, fmt.Errorf("NORISK_CONTROL_PERCENT must be between 0 and 50, got %d", cfg.ControlPercent)
	}

	if cfg.MinLossRub, err = parseInt64Env(lookup, "NORISK_MIN_LOSS_RUB", DefaultMinLossRub); err != nil {
		return Config{}, err
	}
	if cfg.MinLossRub < 0 || cfg.MinLossRub > MaxLossRub {
		return Config{}, fmt.Errorf("NORISK_MIN_LOSS_RUB must be between 0 and %d, got %d", MaxLossRub, cfg.MinLossRub)
	}

	if cfg.VIPLossRub, err = parseInt64Env(lookup, "NORISK_VIP_LOSS_RUB", DefaultVIPLossRub); err != nil {
		return Config{}, err
	}
	if cfg.VIPLossRub < 0 || cfg.VIPLossRub > MaxLossRub {
		return Config{}, fmt.Errorf("NORISK_VIP_LOSS_RUB must be between 0 and %d, got %d", MaxLossRub, cfg.VIPLossRub)
	}

	if cfg.WindowDays, err = parseIntEnv(lookup, "NORISK_WINDOW_DAYS", DefaultWindowDays); err != nil {
		return Config{}, err
	}
	if cfg.WindowDays <= 0 || cfg.WindowDays > 365 {
		return Config{}, fmt.Errorf("NORISK_WINDOW_DAYS must be between 1 and 365, got %d", cfg.WindowDays)
	}

	if v, ok := lookup("NORISK_SCORING_PRESET"); ok && strings.TrimSpace(v) != "" {
		preset, err := domain.ParseScoringPreset(v)
		if err != nil {
			return Config{}, fmt.Errorf("NORISK_SCORING_PRESET: %w", err)
		}
		cfg.ScoringPreset = preset
	}

	if v, ok := lookup("NORISK_TIMEZONE"); ok && strings.TrimSpace(v) != "" {
		cfg.Timezone = strings.TrimSpace(v)
	}
	if strings.EqualFold(cfg.Timezone, "UTC") {
		cfg.Timezone = "UTC"
		cfg.Location = time.UTC
	} else {
		loc, err := time.LoadLocation(cfg.Timezone)
		if err != nil {
			return Config{}, fmt.Errorf("NORISK_TIMEZONE invalid %q: %w", cfg.Timezone, err)
		}
		cfg.Location = loc
	}

	if v, ok := lookup("NORISK_TRUSTED_ORIGINS"); ok && strings.TrimSpace(v) != "" {
		origins, err := parseTrustedOrigins(v)
		if err != nil {
			return Config{}, err
		}
		cfg.TrustedOrigins = origins
	}

	if v, ok := lookup("NORISK_TRUSTED_PROXIES"); ok && strings.TrimSpace(v) != "" {
		proxies, err := parseTrustedProxies(v)
		if err != nil {
			return Config{}, err
		}
		cfg.TrustedProxies = proxies
	}

	if cfg.PublicLanding, err = parseBoolEnv(lookup, "NORISK_PUBLIC_LANDING", false); err != nil {
		return Config{}, err
	}

	if cfg.DemoAutoSeed, err = parseBoolEnv(lookup, "NORISK_DEMO_AUTOSEED", false); err != nil {
		return Config{}, err
	}

	if v, ok := lookup("NORISK_DEMO_DESTRUCTIVE_COOLDOWN"); ok && strings.TrimSpace(v) != "" {
		d, err := time.ParseDuration(strings.TrimSpace(v))
		if err != nil || d < 0 {
			return Config{}, fmt.Errorf("NORISK_DEMO_DESTRUCTIVE_COOLDOWN must be a non-negative duration: %q", strings.TrimSpace(v))
		}
		cfg.DemoDestructiveCooldown = d
	}

	if cfg.DemoMaxSandboxes, err = parseIntEnv(lookup, "NORISK_DEMO_MAX_SANDBOXES", DefaultDemoMaxSandboxes); err != nil {
		return Config{}, err
	}
	if cfg.DemoMaxSandboxes < 1 {
		return Config{}, fmt.Errorf("NORISK_DEMO_MAX_SANDBOXES must be >= 1, got %d", cfg.DemoMaxSandboxes)
	}

	if v, ok := lookup("NORISK_DEMO_SANDBOX_TTL"); ok && strings.TrimSpace(v) != "" {
		d, err := time.ParseDuration(strings.TrimSpace(v))
		if err != nil || d <= 0 {
			return Config{}, fmt.Errorf("NORISK_DEMO_SANDBOX_TTL must be a positive duration: %q", strings.TrimSpace(v))
		}
		cfg.DemoSandboxTTL = d
	}

	if cfg.DemoSandboxOpenPool, err = parseIntEnv(lookup, "NORISK_DEMO_SANDBOX_OPEN_POOL", DefaultDemoSandboxOpenPool); err != nil {
		return Config{}, err
	}
	if cfg.DemoSandboxOpenPool < 2 {
		return Config{}, fmt.Errorf("NORISK_DEMO_SANDBOX_OPEN_POOL must be >= 2, got %d", cfg.DemoSandboxOpenPool)
	}

	if v, ok := lookup("NORISK_FEEDBACK_URL"); ok {
		trimmed := strings.TrimSpace(v)
		if trimmed != "" {
			u, err := url.Parse(trimmed)
			if err != nil || u.Scheme != "https" || u.Host == "" {
				return Config{}, fmt.Errorf("NORISK_FEEDBACK_URL must be a valid https URL: %q", trimmed)
			}
			cfg.FeedbackURL = trimmed
		}
	}

	if v, ok := lookup("NORISK_BILLING_ACCOUNT_URL"); ok {
		trimmed := strings.TrimSpace(v)
		if trimmed != "" {
			if !strings.Contains(trimmed, "{account_id}") {
				return Config{}, fmt.Errorf("NORISK_BILLING_ACCOUNT_URL must contain {account_id} placeholder: %q", trimmed)
			}
			u1, err1 := url.Parse(strings.ReplaceAll(trimmed, "{account_id}", "123"))
			u2, err2 := url.Parse(strings.ReplaceAll(trimmed, "{account_id}", "456"))
			if err1 != nil || err2 != nil || (u1.Scheme != "http" && u1.Scheme != "https") || u1.Host == "" ||
				u1.User != nil || u2.User != nil || u1.Scheme != u2.Scheme || u1.Host != u2.Host {
				return Config{}, fmt.Errorf("NORISK_BILLING_ACCOUNT_URL must be a valid http(s) URL without userinfo or authority placeholder: %q", trimmed)
			}
			cfg.BillingAccountURL = trimmed
		}
	}

	if v, ok := lookup("NORISK_OPERATOR_NAME"); ok {
		cfg.OperatorName = strings.TrimSpace(v)
	}
	if v, ok := lookup("NORISK_OPERATOR_STATUS"); ok {
		cfg.OperatorStatus = strings.TrimSpace(v)
	}
	if v, ok := lookup("NORISK_OPERATOR_INN"); ok {
		cfg.OperatorINN = strings.TrimSpace(v)
	}
	if v, ok := lookup("NORISK_OPERATOR_OGRN"); ok {
		cfg.OperatorOGRN = strings.TrimSpace(v)
	}
	if v, ok := lookup("NORISK_OPERATOR_ADDRESS"); ok {
		cfg.OperatorAddress = strings.TrimSpace(v)
	}
	if v, ok := lookup("NORISK_OPERATOR_EMAIL"); ok {
		cfg.OperatorEmail = strings.TrimSpace(v)
	}

	if !cfg.DemoMode && !cfg.AuthUsersOnly && strings.TrimSpace(cfg.AdminPassword) == "" {
		return Config{}, errors.New("NORISK_ADMIN_PASSWORD must be set when NORISK_DEMO_MODE is false (or set NORISK_AUTH_USERS_ONLY=true)")
	}

	return cfg, nil
}

func parseBoolEnv(lookup func(string) (string, bool), key string, def bool) (bool, error) {
	raw, ok := lookup(key)
	if !ok || strings.TrimSpace(raw) == "" {
		return def, nil
	}
	val, err := strconv.ParseBool(strings.TrimSpace(raw))
	if err != nil {
		return false, fmt.Errorf("invalid boolean for %s: %w", key, err)
	}
	return val, nil
}

func parseIntEnv(lookup func(string) (string, bool), key string, def int) (int, error) {
	raw, ok := lookup(key)
	if !ok || strings.TrimSpace(raw) == "" {
		return def, nil
	}
	val, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return 0, fmt.Errorf("invalid integer for %s: %w", key, err)
	}
	return val, nil
}

func parseInt64Env(lookup func(string) (string, bool), key string, def int64) (int64, error) {
	raw, ok := lookup(key)
	if !ok || strings.TrimSpace(raw) == "" {
		return def, nil
	}
	val, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid integer for %s: %w", key, err)
	}
	return val, nil
}

func parseTrustedOrigins(raw string) ([]string, error) {
	parts := strings.Split(raw, ",")
	origins := make([]string, 0, len(parts))
	for _, p := range parts {
		trimmed := strings.TrimSpace(p)
		if trimmed == "" {
			continue
		}
		u, err := url.Parse(trimmed)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Path != "" && u.Path != "/" {
			return nil, fmt.Errorf("invalid origin in NORISK_TRUSTED_ORIGINS: %q", trimmed)
		}
		normalized := strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host)
		origins = append(origins, normalized)
	}
	return origins, nil
}

func parseTrustedProxies(raw string) ([]netip.Prefix, error) {
	parts := strings.Split(raw, ",")
	proxies := make([]netip.Prefix, 0, len(parts))
	for _, p := range parts {
		trimmed := strings.TrimSpace(p)
		if trimmed == "" {
			continue
		}
		prefix, err := netip.ParsePrefix(trimmed)
		if err != nil {
			return nil, fmt.Errorf("invalid CIDR in NORISK_TRUSTED_PROXIES: %q", trimmed)
		}
		proxies = append(proxies, prefix.Masked())
	}
	return proxies, nil
}
