package notify

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"norisk/internal/billmanager"
	"norisk/internal/domain"
	"norisk/internal/storage"
)

const (
	// DefaultTopItems is the default number of top risk customers included in a digest.
	DefaultTopItems = 10
	// MaxTopItems caps the number of top risk customers in a single digest.
	MaxTopItems = 50
	// DefaultTimeout is the HTTP timeout for Telegram and Webhook notifications.
	DefaultTimeout = 15 * time.Second
	// MaxResponseBytes caps notification HTTP response reads (1 MiB).
	MaxResponseBytes = 1024 * 1024
	// DefaultTelegramBaseURL is the official Telegram Bot API origin.
	DefaultTelegramBaseURL = "https://api.telegram.org"
	// MetaKeyLastDigestRunID stores the last sent run_id in app_meta for deduplication.
	MetaKeyLastDigestRunID = "last_digest_run_id"
	// SignatureHeader is the HMAC-SHA256 webhook signature header name.
	SignatureHeader = "X-NoRisk-Signature"
)

var (
	// ErrDigestDisabledInDemo is returned when digest sending is attempted in demo mode.
	ErrDigestDisabledInDemo = errors.New("digest sending is disabled in demo mode")
	// ErrNoCompletedRuns is returned when there are no completed score runs in the database.
	ErrNoCompletedRuns = errors.New("no completed score runs found")
	// ErrNoChannelsConfigured is returned when neither Telegram nor Webhook is configured.
	ErrNoChannelsConfigured = errors.New("no notification channels configured (set NORISK_TELEGRAM_BOT_TOKEN + NORISK_TELEGRAM_CHAT_ID or NORISK_NOTIFY_WEBHOOK_URL)")
)

// SafeDigestItem is a strictly PII-free summary of a single prioritized account.
type SafeDigestItem struct {
	AccountID         int64  `json:"account_id"`
	RiskScore         int    `json:"risk_score"`
	ExpectedLossMinor int64  `json:"expected_loss_minor"`
	PriorityBucket    string `json:"priority_bucket"`
	DetailPath        string `json:"detail_path"`
}

// SafeDigestPayload is a strictly PII-free digest payload (no display_name, email, phone, external_id, plan_name, or note).
type SafeDigestPayload struct {
	RunID                  int64            `json:"run_id"`
	AsOf                   string           `json:"as_of"`
	WorkCount              int              `json:"work_count"`
	VIPWorkCount           int              `json:"vip_work_count"`
	TotalExpectedLossMinor int64            `json:"total_expected_loss_minor"`
	TopItems               []SafeDigestItem `json:"top_items"`
	Alerts                 []string         `json:"alerts"`
}

// BuildOptions configures digest assembly from SQLite.
type BuildOptions struct {
	Top          int
	PublicOrigin string
}

// BuildDigest builds a strictly PII-free digest from the latest completed score run,
// active work/vip_work assignments, and awaiting_confirm alerts.
func BuildDigest(ctx context.Context, db *sql.DB, opts BuildOptions) (SafeDigestPayload, error) {
	if db == nil {
		return SafeDigestPayload{}, errors.New("database must not be nil")
	}

	top := opts.Top
	if top <= 0 {
		top = DefaultTopItems
	}
	if top > MaxTopItems {
		top = MaxTopItems
	}

	origin, err := normalizePublicOrigin(opts.PublicOrigin)
	if err != nil {
		return SafeDigestPayload{}, err
	}

	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return SafeDigestPayload{}, fmt.Errorf("begin digest read tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var (
		runID           int64
		asOf            string
		limitedDataMode int
	)
	err = tx.QueryRowContext(ctx, `
		SELECT id, as_of, limited_data_mode
		FROM score_runs
		WHERE status = ?
		ORDER BY id DESC
		LIMIT 1
	`, domain.RunStatusCompleted).Scan(&runID, &asOf, &limitedDataMode)
	if errors.Is(err, sql.ErrNoRows) {
		return SafeDigestPayload{}, ErrNoCompletedRuns
	}
	if err != nil {
		return SafeDigestPayload{}, fmt.Errorf("query latest completed score_run: %w", err)
	}

	alerts := make([]string, 0)
	if limitedDataMode == 1 {
		alerts = append(alerts, "Последний импорт выполнен в режиме неполных данных (limited_data_mode)")
	}

	// Check if a newer run is waiting for >20% drop confirmation.
	var awaitingID int64
	var awaitingAsOf string
	awErr := tx.QueryRowContext(ctx, `
		SELECT id, as_of
		FROM score_runs
		WHERE status = ? AND id > ?
		ORDER BY id DESC
		LIMIT 1
	`, domain.RunStatusAwaitingConfirm, runID).Scan(&awaitingID, &awaitingAsOf)
	if awErr == nil {
		alerts = append(alerts, fmt.Sprintf("Требуется подтверждение пропажи >20%% активных услуг (run #%d, снимок %s)", awaitingID, awaitingAsOf))
	} else if !errors.Is(awErr, sql.ErrNoRows) {
		return SafeDigestPayload{}, fmt.Errorf("query awaiting_confirm runs: %w", awErr)
	}

	payload := SafeDigestPayload{
		RunID:    runID,
		AsOf:     asOf,
		TopItems: make([]SafeDigestItem, 0),
		Alerts:   alerts,
	}

	if err := tx.QueryRowContext(ctx, `
		SELECT
			COUNT(1),
			COALESCE(SUM(CASE WHEN wa.cohort = 'vip_work' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(COALESCE(a.expected_loss_minor, wa.expected_loss_minor)), 0)
		FROM work_assignments wa
		JOIN accounts a ON a.id = wa.account_id
		WHERE wa.is_active = 1
		  AND a.erased_at IS NULL
		  AND a.score_status = 'scored'
		  AND wa.cohort IN ('work', 'vip_work')
		  AND EXISTS (
		      SELECT 1 FROM services s
		      WHERE s.account_id = a.id AND s.status IN ('active', 'suspended')
		  )
	`).Scan(&payload.WorkCount, &payload.VIPWorkCount, &payload.TotalExpectedLossMinor); err != nil {
		return SafeDigestPayload{}, fmt.Errorf("query digest totals: %w", err)
	}

	rows, err := tx.QueryContext(ctx, `
		SELECT
			a.id,
			a.risk_score,
			COALESCE(a.expected_loss_minor, wa.expected_loss_minor) AS exp_loss,
			wa.loss_bucket
		FROM work_assignments wa
		JOIN accounts a ON a.id = wa.account_id
		WHERE wa.is_active = 1
		  AND a.erased_at IS NULL
		  AND a.score_status = 'scored'
		  AND wa.cohort IN ('work', 'vip_work')
		  AND EXISTS (
		      SELECT 1 FROM services s
		      WHERE s.account_id = a.id AND s.status IN ('active', 'suspended')
		  )
		ORDER BY exp_loss DESC, a.risk_score DESC, a.id ASC
		LIMIT ?
	`, top)
	if err != nil {
		return SafeDigestPayload{}, fmt.Errorf("query digest top items: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var item SafeDigestItem
		if sErr := rows.Scan(&item.AccountID, &item.RiskScore, &item.ExpectedLossMinor, &item.PriorityBucket); sErr != nil {
			return SafeDigestPayload{}, fmt.Errorf("scan digest item: %w", sErr)
		}
		path := "/customers/" + strconv.FormatInt(item.AccountID, 10)
		if origin != "" {
			path = origin + path
		}
		item.DetailPath = path
		payload.TopItems = append(payload.TopItems, item)
	}
	if err := rows.Err(); err != nil {
		return SafeDigestPayload{}, err
	}

	return payload, nil
}

func normalizePublicOrigin(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	u, err := url.Parse(trimmed)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("invalid --public-origin %q: expected http(s)://host[:port]", raw)
	}
	return strings.TrimRight(u.Scheme+"://"+u.Host+u.Path, "/"), nil
}

// FormatDigestText formats a compact Russian plain-text digest message with zero PII.
func FormatDigestText(p SafeDigestPayload) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "NoRisk дайджест (прогон #%d, снимок %s)\n", p.RunID, p.AsOf)
	fmt.Fprintf(&sb, "В работе: %d (VIP: %d) | Ожидаемые потери: %s\n",
		p.WorkCount, p.VIPWorkCount, domain.FormatMoneyMinor(p.TotalExpectedLossMinor, domain.DefaultCurrency))

	if len(p.Alerts) > 0 {
		sb.WriteString("\nВнимание:\n")
		for _, a := range p.Alerts {
			fmt.Fprintf(&sb, "- %s\n", a)
		}
	}

	if len(p.TopItems) > 0 {
		sb.WriteString("\nТоп рисков:\n")
		for i, item := range p.TopItems {
			fmt.Fprintf(&sb, "%d. #%d — риск %d/100, потери %s (%s) %s\n",
				i+1,
				item.AccountID,
				item.RiskScore,
				domain.FormatMoneyMinor(item.ExpectedLossMinor, domain.DefaultCurrency),
				item.PriorityBucket,
				item.DetailPath,
			)
		}
	} else {
		sb.WriteString("\nАктивных клиентов высокого риска в очереди нет.\n")
	}

	return strings.TrimRight(sb.String(), "\n")
}

// SendOptions configures delivery to Telegram Bot API and/or Generic JSON Webhook.
type SendOptions struct {
	DemoMode         bool
	Force            bool
	AllowPrivateNet  bool
	TelegramBotToken string
	TelegramChatID   string
	TelegramBaseURL  string // defaults to https://api.telegram.org
	WebhookURL       string
	WebhookSecret    string
	Timeout          time.Duration
	HTTPClient       *http.Client // optional override for unit tests only
}

// SendResult describes the outcome of SendDigest.
type SendResult struct {
	RunID            int64 `json:"run_id"`
	SkippedDuplicate bool  `json:"skipped_duplicate"`
	SentTelegram     bool  `json:"sent_telegram"`
	SentWebhook      bool  `json:"sent_webhook"`
}

// SendDigest delivers payload to configured channels unless DemoMode is true or RunID was already sent (unless Force=true).
func SendDigest(ctx context.Context, db *sql.DB, payload SafeDigestPayload, opts SendOptions) (SendResult, error) {
	if opts.DemoMode {
		return SendResult{}, ErrDigestDisabledInDemo
	}
	if db == nil {
		return SendResult{}, errors.New("database must not be nil")
	}

	hasTelegram := strings.TrimSpace(opts.TelegramBotToken) != "" || strings.TrimSpace(opts.TelegramChatID) != ""
	if hasTelegram && (strings.TrimSpace(opts.TelegramBotToken) == "" || strings.TrimSpace(opts.TelegramChatID) == "") {
		return SendResult{}, errors.New("both NORISK_TELEGRAM_BOT_TOKEN and NORISK_TELEGRAM_CHAT_ID are required for Telegram delivery")
	}
	hasWebhook := strings.TrimSpace(opts.WebhookURL) != ""
	if !hasTelegram && !hasWebhook {
		return SendResult{}, ErrNoChannelsConfigured
	}

	if !opts.Force {
		lastID, found, err := getLastDigestRunID(ctx, db)
		if err != nil {
			return SendResult{}, err
		}
		if found && lastID == payload.RunID {
			return SendResult{RunID: payload.RunID, SkippedDuplicate: true}, nil
		}
	}

	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	var client *http.Client
	if opts.HTTPClient != nil {
		cloned := *opts.HTTPClient
		if cloned.Timeout <= 0 {
			cloned.Timeout = timeout
		}
		cloned.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
			return billmanager.ErrRedirectBlocked
		}
		client = &cloned
	} else {
		client = billmanager.NewSafeHTTPClient(timeout, opts.AllowPrivateNet)
	}

	res := SendResult{RunID: payload.RunID}

	if hasTelegram {
		if err := sendTelegram(ctx, client, opts, payload); err != nil {
			return res, err
		}
		res.SentTelegram = true
	}

	if hasWebhook {
		if err := sendWebhook(ctx, client, opts, payload); err != nil {
			return res, err
		}
		res.SentWebhook = true
	}

	if err := setLastDigestRunID(ctx, db, payload.RunID); err != nil {
		return res, err
	}
	return res, nil
}

func sendTelegram(ctx context.Context, client *http.Client, opts SendOptions, payload SafeDigestPayload) error {
	base := strings.TrimSpace(opts.TelegramBaseURL)
	if base == "" {
		base = DefaultTelegramBaseURL
	}
	u, err := url.Parse(base)
	if err != nil || u.Host == "" || u.User != nil {
		return errors.New("invalid Telegram API base URL")
	}
	if opts.HTTPClient == nil && !strings.EqualFold(u.Scheme, "https") {
		return errors.New("Telegram API URL must use https://")
	}
	if !strings.EqualFold(u.Scheme, "https") && !strings.EqualFold(u.Scheme, "http") {
		return errors.New("Telegram API URL must use http(s)://")
	}

	token := strings.TrimSpace(opts.TelegramBotToken)
	chatID := strings.TrimSpace(opts.TelegramChatID)
	endpoint := strings.TrimRight(u.String(), "/") + "/bot" + url.PathEscape(token) + "/sendMessage"

	bodyObj := struct {
		ChatID string `json:"chat_id"`
		Text   string `json:"text"`
	}{
		ChatID: chatID,
		Text:   FormatDigestText(payload),
	}
	rawBody, err := json.Marshal(bodyObj)
	if err != nil {
		return fmt.Errorf("marshal Telegram payload: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(rawBody))
	if err != nil {
		return unwrapAndSanitizeHTTPError("build Telegram request", err, token, url.PathEscape(token), endpoint)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return unwrapAndSanitizeHTTPError("send Telegram digest", err, token, url.PathEscape(token), endpoint)
	}
	defer func() { _ = resp.Body.Close() }()

	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, MaxResponseBytes))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("Telegram API returned HTTP %d", resp.StatusCode)
	}
	return nil
}

func sendWebhook(ctx context.Context, client *http.Client, opts SendOptions, payload SafeDigestPayload) error {
	rawURL := strings.TrimSpace(opts.WebhookURL)
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" || u.User != nil {
		return errors.New("invalid NORISK_NOTIFY_WEBHOOK_URL")
	}
	if opts.HTTPClient == nil && !strings.EqualFold(u.Scheme, "https") {
		return errors.New("NORISK_NOTIFY_WEBHOOK_URL must use https://")
	}
	if !strings.EqualFold(u.Scheme, "https") && !strings.EqualFold(u.Scheme, "http") {
		return errors.New("NORISK_NOTIFY_WEBHOOK_URL must use http(s)://")
	}

	rawBody, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal webhook payload: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(rawBody))
	if err != nil {
		return unwrapAndSanitizeHTTPError("build webhook request", err, rawURL, u.String())
	}
	req.Header.Set("Content-Type", "application/json")
	if secret := strings.TrimSpace(opts.WebhookSecret); secret != "" {
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write(rawBody)
		req.Header.Set(SignatureHeader, "sha256="+hex.EncodeToString(mac.Sum(nil)))
	}

	resp, err := client.Do(req)
	if err != nil {
		return unwrapAndSanitizeHTTPError("send webhook digest", err, rawURL, u.String())
	}
	defer func() { _ = resp.Body.Close() }()

	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, MaxResponseBytes))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("webhook returned HTTP %d", resp.StatusCode)
	}
	return nil
}

func getLastDigestRunID(ctx context.Context, db *sql.DB) (int64, bool, error) {
	var raw string
	err := db.QueryRowContext(ctx, `SELECT value FROM app_meta WHERE key = ?`, MetaKeyLastDigestRunID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("query %s: %w", MetaKeyLastDigestRunID, err)
	}
	id, pErr := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if pErr != nil {
		return 0, false, nil
	}
	return id, true, nil
}

func setLastDigestRunID(ctx context.Context, db *sql.DB, runID int64) error {
	tx, err := storage.BeginImmediate(ctx, db)
	if err != nil {
		return fmt.Errorf("begin digest meta tx: %w", err)
	}
	defer func() {
		if tx != nil {
			_ = tx.Rollback()
		}
	}()

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO app_meta (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value
	`, MetaKeyLastDigestRunID, strconv.FormatInt(runID, 10)); err != nil {
		return fmt.Errorf("save %s: %w", MetaKeyLastDigestRunID, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit digest meta tx: %w", err)
	}
	tx = nil
	return nil
}

var botPathTokenRe = regexp.MustCompile(`/bot[^/\s]+/`)

func unwrapAndSanitizeHTTPError(prefix string, err error, secrets ...string) error {
	if err == nil {
		return nil
	}
	for {
		var ue *url.Error
		if !errors.As(err, &ue) || ue.Err == nil {
			break
		}
		err = ue.Err
	}
	msg := err.Error()
	for _, s := range secrets {
		if s != "" {
			msg = strings.ReplaceAll(msg, s, "[REDACTED]")
		}
	}
	msg = botPathTokenRe.ReplaceAllString(msg, "/bot[REDACTED]/")
	switch {
	case errors.Is(err, billmanager.ErrSSRFBlocked):
		return fmt.Errorf("%s: %w", prefix, billmanager.ErrSSRFBlocked)
	case errors.Is(err, billmanager.ErrRedirectBlocked):
		return fmt.Errorf("%s: %w", prefix, billmanager.ErrRedirectBlocked)
	default:
		return fmt.Errorf("%s: %s", prefix, msg)
	}
}
