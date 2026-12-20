package config

import (
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"strconv"
	"strings"
)

const (
	DefaultAddr           = ":8080"
	DefaultDBPath         = "./data/norisk.db"
	DefaultControlPercent = 30
	DefaultMinLossRub     = 0
	DefaultVIPLossRub     = 0
	DefaultWindowDays     = 30
	MaxLossRub            = math.MaxInt64 / 100
)

// Config holds runtime settings loaded from environment variables.
type Config struct {
	Addr           string
	DBPath         string
	AdminPassword  string
	DemoMode       bool
	ControlPercent int
	MinLossRub     int64
	VIPLossRub     int64
	WindowDays     int
	CookieSecure   bool
	TrustedOrigins []string
	PublicLanding  bool
	DemoAutoSeed   bool
	FeedbackURL    string
}

// MinLossMinor returns NORISK_MIN_LOSS_RUB converted to minor currency units.
func (c Config) MinLossMinor() int64 {
	return c.MinLossRub * 100
}

// VIPLossMinor returns NORISK_VIP_LOSS_RUB converted to minor currency units.
func (c Config) VIPLossMinor() int64 {
	return c.VIPLossRub * 100
}

// LoadFromEnv loads and validates configuration from process environment variables.
func LoadFromEnv() (Config, error) {
	return Load(os.LookupEnv)
}

// Load parses and validates configuration using the provided lookup function.
func Load(lookup func(string) (string, bool)) (Config, error) {
	cfg := Config{
		Addr:           DefaultAddr,
		DBPath:         DefaultDBPath,
		ControlPercent: DefaultControlPercent,
		MinLossRub:     DefaultMinLossRub,
		VIPLossRub:     DefaultVIPLossRub,
		WindowDays:     DefaultWindowDays,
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

	if v, ok := lookup("NORISK_TRUSTED_ORIGINS"); ok && strings.TrimSpace(v) != "" {
		origins, err := parseTrustedOrigins(v)
		if err != nil {
			return Config{}, err
		}
		cfg.TrustedOrigins = origins
	}

	if cfg.PublicLanding, err = parseBoolEnv(lookup, "NORISK_PUBLIC_LANDING", false); err != nil {
		return Config{}, err
	}

	if cfg.DemoAutoSeed, err = parseBoolEnv(lookup, "NORISK_DEMO_AUTOSEED", false); err != nil {
		return Config{}, err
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

	if !cfg.DemoMode && strings.TrimSpace(cfg.AdminPassword) == "" {
		return Config{}, errors.New("NORISK_ADMIN_PASSWORD must be set when NORISK_DEMO_MODE is false")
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
