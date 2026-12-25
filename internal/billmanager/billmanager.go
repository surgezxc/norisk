package billmanager

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"norisk/internal/domain"
	"norisk/internal/ingest"
)

const (
	// DefaultTimeout is the default HTTP timeout for BILLmanager API requests.
	DefaultTimeout = 60 * time.Second
	// MaxResponseBytes limits a single BILLmanager API response page (20 MiB).
	MaxResponseBytes = 20 * 1024 * 1024
	// DefaultPageSize is the number of records requested per API page.
	DefaultPageSize = 1000
	// MaxPages bounds pagination to prevent infinite loops.
	MaxPages = 500
)

var (
	// ErrSyncDisabledInDemo is returned when sync-billmanager is invoked with NORISK_DEMO_MODE=true.
	ErrSyncDisabledInDemo = errors.New("sync-billmanager is disabled in demo mode")
	// ErrDropConfirmationRequired is returned when >20% active services disappeared and ConfirmDrop is false.
	ErrDropConfirmationRequired = errors.New("active service drop exceeds 20%: confirmation required (--confirm-drop)")
	// ErrRedirectBlocked is returned when BILLmanager responds with an HTTP redirect.
	ErrRedirectBlocked = errors.New("HTTP redirects are forbidden for BILLmanager API requests")
	// ErrSSRFBlocked is returned when a target IP is in a forbidden network range.
	ErrSSRFBlocked = errors.New("connection to forbidden IP range blocked (SSRF protection)")
)

var allowedFuncs = map[string]struct{}{
	"item":    {},
	"account": {},
}

var (
	alwaysBlockedPrefixes = []netip.Prefix{
		netip.MustParsePrefix("fd00:ec2::254/128"),
		netip.MustParsePrefix("100.100.100.200/32"),
		netip.MustParsePrefix("64:ff9b::/96"),
		netip.MustParsePrefix("64:ff9b:1::/48"),
		netip.MustParsePrefix("192.0.0.0/24"),
		netip.MustParsePrefix("198.18.0.0/15"),
		netip.MustParsePrefix("240.0.0.0/4"),
		netip.MustParsePrefix("255.255.255.255/32"),
	}
	cgnatPrefix = netip.MustParsePrefix("100.64.0.0/10")
)

// SourceFetcher retrieves a billing snapshot from an external BILLmanager source.
type SourceFetcher interface {
	Fetch(ctx context.Context, asOf time.Time) (*domain.ParsedSnapshot, error)
}

// APIConfig configures APIFetcher for BILLmanager 6 HTTP JSON API.
type APIConfig struct {
	BaseURL         string
	Token           string
	AllowPrivateNet bool
	Timeout         time.Duration
	PageSize        int
	HTTPClient      *http.Client // optional override for unit tests only
}

// APIFetcher fetches accounts and services from BILLmanager 6 HTTP API (out=json).
type APIFetcher struct {
	endpoint string
	token    string
	client   *http.Client
	pageSize int
}

// NewAPIFetcher validates configuration and constructs a hardened APIFetcher.
func NewAPIFetcher(cfg APIConfig) (*APIFetcher, error) {
	rawURL := strings.TrimSpace(cfg.BaseURL)
	if rawURL == "" {
		return nil, errors.New("NORISK_BILLMANAGER_URL is required")
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, errors.New("invalid NORISK_BILLMANAGER_URL")
	}
	if u.User != nil {
		return nil, errors.New("NORISK_BILLMANAGER_URL must not contain userinfo")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("NORISK_BILLMANAGER_URL must not contain query parameters or fragment")
	}
	if u.Host == "" {
		return nil, errors.New("NORISK_BILLMANAGER_URL must include host")
	}

	if cfg.HTTPClient == nil {
		if !strings.EqualFold(u.Scheme, "https") {
			return nil, errors.New("NORISK_BILLMANAGER_URL must use https://")
		}
	} else {
		if !strings.EqualFold(u.Scheme, "https") && !strings.EqualFold(u.Scheme, "http") {
			return nil, errors.New("NORISK_BILLMANAGER_URL must use http(s)://")
		}
	}

	token := strings.TrimSpace(cfg.Token)
	if token == "" {
		return nil, errors.New("NORISK_BILLMANAGER_TOKEN is required")
	}

	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	pageSize := cfg.PageSize
	if pageSize <= 0 {
		pageSize = DefaultPageSize
	}

	var client *http.Client
	if cfg.HTTPClient != nil {
		cloned := *cfg.HTTPClient
		if cloned.Timeout <= 0 {
			cloned.Timeout = timeout
		}
		cloned.CheckRedirect = denyRedirects
		client = &cloned
	} else {
		client = NewSafeHTTPClient(timeout, cfg.AllowPrivateNet)
	}

	return &APIFetcher{
		endpoint: u.String(),
		token:    token,
		client:   client,
		pageSize: pageSize,
	}, nil
}

// NewSafeHTTPClient builds an http.Client with SSRF protection in net.Dialer.Control and disabled redirects.
func NewSafeHTTPClient(timeout time.Duration, allowPrivateNet bool) *http.Client {
	dialer := &net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
		Control: func(_, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return fmt.Errorf("%w: invalid address", ErrSSRFBlocked)
			}
			addr, err := netip.ParseAddr(host)
			if err != nil {
				return fmt.Errorf("%w: non-IP address", ErrSSRFBlocked)
			}
			return ValidateRemoteAddr(addr, allowPrivateNet)
		},
	}
	transport := &http.Transport{
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          4,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	return &http.Client{
		Timeout:       timeout,
		Transport:     transport,
		CheckRedirect: denyRedirects,
	}
}

// ValidateRemoteAddr checks whether addr is safe to connect to according to SSRF policy.
// Loopback, link-local/cloud metadata, unspecified, and multicast addresses are ALWAYS blocked.
// RFC1918 and IPv6 ULA are blocked unless allowPrivateNet is true.
func ValidateRemoteAddr(addr netip.Addr, allowPrivateNet bool) error {
	addr = addr.Unmap()
	if !addr.IsValid() {
		return fmt.Errorf("%w: invalid IP", ErrSSRFBlocked)
	}
	if addr.IsLoopback() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsMulticast() || addr.IsUnspecified() {
		return fmt.Errorf("%w: loopback/link-local/unspecified/multicast IP", ErrSSRFBlocked)
	}
	if addr.Is4() {
		v4 := addr.As4()
		if v4[0] == 0 {
			return fmt.Errorf("%w: 0.0.0.0/8 IP", ErrSSRFBlocked)
		}
	}
	for _, p := range alwaysBlockedPrefixes {
		if p.Contains(addr) {
			return fmt.Errorf("%w: reserved/metadata/NAT64 IP", ErrSSRFBlocked)
		}
	}
	if !allowPrivateNet && (addr.IsPrivate() || cgnatPrefix.Contains(addr)) {
		return fmt.Errorf("%w: private network IP (set NORISK_BILLMANAGER_ALLOW_PRIVATE_NET=true for on-prem LAN)", ErrSSRFBlocked)
	}
	return nil
}

func denyRedirects(_ *http.Request, _ []*http.Request) error {
	return ErrRedirectBlocked
}

// Fetch retrieves accounts and services from BILLmanager 6 API and maps them to ParsedSnapshot.
func (f *APIFetcher) Fetch(ctx context.Context, _ time.Time) (*domain.ParsedSnapshot, error) {
	accountElems, err := f.fetchAllPages(ctx, "account")
	if err != nil {
		return nil, fmt.Errorf("fetch BILLmanager accounts: %w", err)
	}
	itemElems, err := f.fetchAllPages(ctx, "item")
	if err != nil {
		return nil, fmt.Errorf("fetch BILLmanager items: %w", err)
	}
	return mapBILLmanagerSnapshot(accountElems, itemElems)
}

func (f *APIFetcher) fetchAllPages(ctx context.Context, fnName string) ([]map[string]bmValue, error) {
	if _, ok := allowedFuncs[fnName]; !ok {
		return nil, fmt.Errorf("forbidden BILLmanager func %q", fnName)
	}

	var all []map[string]bmValue
	seenIDs := make(map[string]struct{})
	var expectedTotal *int

	for page := 1; page <= MaxPages; page++ {
		doc, err := f.fetchPage(ctx, fnName, page)
		if err != nil {
			return nil, err
		}
		if expectedTotal == nil && doc.PElems != nil {
			total := int(*doc.PElems)
			expectedTotal = &total
		}

		elems := doc.Elems
		if len(elems) == 0 {
			if expectedTotal != nil && len(all) < *expectedTotal {
				return nil, fmt.Errorf("incomplete pagination for %s: got %d of %d records", fnName, len(all), *expectedTotal)
			}
			break
		}

		newInPage := 0
		for _, el := range elems {
			if id := firstNonEmpty(el, "id", "service_id", "account_id"); id != "" {
				if _, exists := seenIDs[id]; !exists {
					seenIDs[id] = struct{}{}
					newInPage++
				}
			}
		}
		if page > 1 && newInPage == 0 && len(seenIDs) > 0 {
			return nil, fmt.Errorf("pagination loop detected for %s at page %d", fnName, page)
		}

		all = append(all, elems...)

		if expectedTotal != nil && len(all) >= *expectedTotal {
			break
		}
		if expectedTotal == nil && len(elems) < f.pageSize {
			break
		}
		if page == MaxPages {
			return nil, fmt.Errorf("pagination limit (%d pages) exceeded for %s", MaxPages, fnName)
		}
	}

	return all, nil
}

func (f *APIFetcher) fetchPage(ctx context.Context, fnName string, page int) (*bmDoc, error) {
	form := url.Values{}
	form.Set("func", fnName)
	form.Set("out", "json")
	form.Set("p_num", strconv.Itoa(page))
	form.Set("p_cnt", strconv.Itoa(f.pageSize))
	if strings.Contains(f.token, ":") {
		form.Set("authinfo", f.token)
	} else {
		form.Set("auth", f.token)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("build BILLmanager request: %s", sanitizeSecret(err.Error(), f.token))
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := f.client.Do(req)
	if err != nil {
		if errors.Is(err, ErrRedirectBlocked) {
			return nil, ErrRedirectBlocked
		}
		if errors.Is(err, ErrSSRFBlocked) {
			return nil, err
		}
		return nil, fmt.Errorf("BILLmanager API request failed: %s", sanitizeSecret(err.Error(), f.token))
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("BILLmanager API returned HTTP %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read BILLmanager response: %w", err)
	}
	if len(body) > MaxResponseBytes {
		return nil, fmt.Errorf("BILLmanager response exceeds %d bytes limit", MaxResponseBytes)
	}

	var envelope bmEnvelope
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, fmt.Errorf("decode BILLmanager JSON: %w", err)
	}
	if envelope.Doc.Error != nil {
		code := envelope.Doc.Error.Code
		if code == "" {
			code = "api_error"
		}
		return nil, fmt.Errorf("BILLmanager API error (%s)", sanitizeSecret(code, f.token))
	}
	return &envelope.Doc, nil
}

type bmEnvelope struct {
	Doc bmDoc `json:"doc"`
}

type bmDoc struct {
	Elems  []map[string]bmValue `json:"elem"`
	PElems *bmIntValue          `json:"p_elems"`
	Error  *bmError             `json:"error"`
}

type bmError struct {
	Code string `json:"$code"`
}

// bmIntValue unmarshals integer fields encoded as 10, "10", or {"$": "10"}.
type bmIntValue int

func (v *bmIntValue) UnmarshalJSON(data []byte) error {
	var bv bmValue
	if err := bv.UnmarshalJSON(data); err != nil {
		return err
	}
	s := strings.TrimSpace(string(bv))
	if s == "" {
		*v = 0
		return nil
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return err
	}
	*v = bmIntValue(n)
	return nil
}

// bmValue unmarshals BILLmanager JSON field values which may be string, number, bool, null, or {"$": "..."}.
type bmValue string

func (v *bmValue) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		*v = ""
		return nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(data, &s); err != nil {
			return err
		}
		*v = bmValue(s)
		return nil
	}
	if trimmed[0] == '{' {
		var obj struct {
			Dollar json.RawMessage `json:"$"`
		}
		if err := json.Unmarshal(data, &obj); err != nil {
			return err
		}
		if len(obj.Dollar) == 0 {
			*v = ""
			return nil
		}
		var nested bmValue
		if err := nested.UnmarshalJSON(obj.Dollar); err != nil {
			return err
		}
		*v = nested
		return nil
	}
	if trimmed == "true" || trimmed == "false" {
		*v = bmValue(trimmed)
		return nil
	}
	// Number or other primitive scalar.
	*v = bmValue(trimmed)
	return nil
}

func firstNonEmpty(m map[string]bmValue, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k]; ok {
			s := strings.TrimSpace(string(v))
			if s != "" {
				return s
			}
		}
	}
	return ""
}

func mapBILLmanagerSnapshot(accountElems, itemElems []map[string]bmValue) (*domain.ParsedSnapshot, error) {
	accountsMap := make(map[string]*domain.ParsedAccount, len(accountElems))

	for idx, el := range accountElems {
		extID := firstNonEmpty(el, "id", "account_id")
		if extID == "" {
			return nil, fmt.Errorf("account record #%d missing id", idx+1)
		}
		acc := &domain.ParsedAccount{
			ExternalID: extID,
			Currency:   domain.DefaultCurrency,
		}
		if name := firstNonEmpty(el, "name", "fullname", "realname", "display_name"); name != "" {
			acc.DisplayName = &name
		}
		if email := firstNonEmpty(el, "email"); email != "" {
			acc.Email = &email
		}
		if phone := firstNonEmpty(el, "phone"); phone != "" {
			acc.Phone = &phone
		}
		if balRaw := firstNonEmpty(el, "balance", "account_balance"); balRaw != "" {
			bal, err := domain.ParseMinorUnits(balRaw, domain.PriceUnitRub, true)
			if err != nil {
				return nil, fmt.Errorf("invalid balance on account #%d: %w", idx+1, err)
			}
			acc.BalanceMinor = &bal
		}
		if cur := strings.ToUpper(firstNonEmpty(el, "currency")); cur != "" {
			acc.Currency = cur
		}
		accountsMap[extID] = acc
	}

	servicesByID := make(map[string]domain.ParsedService, len(itemElems))
	skippedOrders := 0
	rowCount := 0

	for idx, el := range itemElems {
		rawStatus := strings.ToLower(firstNonEmpty(el, "status", "itemstatus"))
		if isIgnoredBILLmanagerStatus(rawStatus) {
			skippedOrders++
			continue
		}

		svcID := firstNonEmpty(el, "id", "service_id")
		if svcID == "" {
			return nil, fmt.Errorf("item record #%d missing id", idx+1)
		}
		if _, dup := servicesByID[svcID]; dup {
			return nil, fmt.Errorf("duplicate service id #%d", idx+1)
		}

		accID := firstNonEmpty(el, "account", "account_id", "user")
		if accID == "" {
			return nil, fmt.Errorf("item record #%d missing account", idx+1)
		}

		status, ok := mapBILLmanagerStatus(rawStatus)
		if !ok {
			return nil, fmt.Errorf("item record #%d has unsupported status", idx+1)
		}

		priceRaw := firstNonEmpty(el, "cost", "price")
		if priceRaw == "" {
			return nil, fmt.Errorf("item record #%d missing cost/price", idx+1)
		}
		priceMinor, err := domain.ParseMinorUnits(priceRaw, domain.PriceUnitRub, false)
		if err != nil {
			return nil, fmt.Errorf("item record #%d invalid cost/price: %w", idx+1, err)
		}

		expRaw := firstNonEmpty(el, "expiredate", "expires_at")
		if expRaw == "" {
			return nil, fmt.Errorf("item record #%d missing expiredate", idx+1)
		}
		expiresAt, err := parseBILLmanagerDate(expRaw)
		if err != nil {
			return nil, fmt.Errorf("item record #%d invalid expiredate", idx+1)
		}

		var createdAt *time.Time
		if crRaw := firstNonEmpty(el, "opendate", "created_at"); crRaw != "" {
			ct, cErr := parseBILLmanagerDate(crRaw)
			if cErr != nil {
				return nil, fmt.Errorf("item record #%d invalid opendate", idx+1)
			}
			createdAt = &ct
		}

		var autoProlong *bool
		if apRaw := strings.ToLower(firstNonEmpty(el, "autoprolong", "auto_prolong")); apRaw != "" && apRaw != "null" {
			val, valid := parseAutoProlongStr(apRaw)
			if !valid {
				return nil, fmt.Errorf("item record #%d invalid autoprolong", idx+1)
			}
			autoProlong = &val
		}

		planName := firstNonEmpty(el, "pricelist", "plan_name", "itemtype", "name")
		paymentTerm := mapBILLmanagerPaymentTerm(firstNonEmpty(el, "period", "payment_term"))

		svc := domain.ParsedService{
			AccountExternalID: accID,
			ExternalID:        svcID,
			PlanName:          planName,
			PriceMinor:        priceMinor,
			PaymentTerm:       paymentTerm,
			Status:            status,
			CreatedAt:         createdAt,
			ExpiresAt:         expiresAt,
			AutoProlong:       autoProlong,
		}

		acc, exists := accountsMap[accID]
		if !exists {
			acc = &domain.ParsedAccount{
				ExternalID: accID,
				Currency:   domain.DefaultCurrency,
			}
			accountsMap[accID] = acc
		}
		acc.Services = append(acc.Services, svc)
		servicesByID[svcID] = svc
		rowCount++
	}

	accountIDs := make([]string, 0, len(accountsMap))
	for id := range accountsMap {
		accountIDs = append(accountIDs, id)
	}
	sort.Strings(accountIDs)

	accounts := make([]domain.ParsedAccount, 0, len(accountIDs))
	for _, id := range accountIDs {
		acc := accountsMap[id]
		if len(acc.Services) == 0 {
			continue
		}
		sort.Slice(acc.Services, func(i, j int) bool {
			return acc.Services[i].ExternalID < acc.Services[j].ExternalID
		})
		accounts = append(accounts, *acc)
	}

	return &domain.ParsedSnapshot{
		Accounts:         accounts,
		ServicesByID:     servicesByID,
		RowCount:         rowCount,
		SkippedOrderRows: skippedOrders,
	}, nil
}

func isIgnoredBILLmanagerStatus(raw string) bool {
	switch raw {
	case "1", "ordered", "processing", "pending", "in_progress", "awaiting_payment", "unpaid",
		"заказана", "заказан", "обрабатывается", "в обработке", "ожидает оплаты", "создается", "создаётся", "настраивается":
		return true
	default:
		return false
	}
}

func mapBILLmanagerStatus(raw string) (string, bool) {
	switch raw {
	case "2", "active", "enabled", "ok", "активна", "активен", "работает", "действует":
		return domain.ServiceStatusActive, true
	case "3", "suspended", "stopped", "stopping", "paused", "остановлена", "останавливается", "приостановлена", "заблокирована":
		return domain.ServiceStatusSuspended, true
	case "4", "deleted", "deleting", "removed", "terminated", "удалена", "удаляется", "удалён", "удален",
		"cancelled", "canceled", "отменена", "отменён", "отменен":
		return domain.ServiceStatusCancelled, true
	default:
		return "", false
	}
}

func mapBILLmanagerPaymentTerm(raw string) string {
	v := strings.ToLower(strings.TrimSpace(raw))
	switch v {
	case "", "1", "month", "monthly", "месяц", "1 месяц":
		return domain.PaymentTermMonth
	case "3", "quarter", "quarterly", "квартал", "3 месяца":
		return domain.PaymentTermQuarter
	case "6", "half_year", "halfyear", "полугодие", "6 месяцев":
		return domain.PaymentTermHalfYear
	case "12", "year", "yearly", "annual", "год", "12 месяцев", "1 год":
		return domain.PaymentTermYear
	case "week", "weekly", "неделя":
		return domain.PaymentTermWeek
	case "day", "daily", "день":
		return domain.PaymentTermDay
	case "hour", "hourly", "час":
		return domain.PaymentTermHour
	default:
		return domain.PaymentTermOther
	}
}

func parseBILLmanagerDate(raw string) (time.Time, error) {
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05",
		"2006-01-02T15:04:05",
		"2006-01-02",
		"02.01.2006 15:04:05",
		"02.01.2006",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC().Truncate(time.Second), nil
		}
	}
	return time.Time{}, errors.New("invalid date")
}

func parseAutoProlongStr(v string) (bool, bool) {
	switch v {
	case "1", "true", "yes", "да", "вкл", "on":
		return true, true
	case "0", "false", "no", "нет", "выкл", "off":
		return false, true
	default:
		return false, false
	}
}

func sanitizeSecret(msg, secret string) string {
	if secret == "" {
		return msg
	}
	return strings.ReplaceAll(msg, secret, "[REDACTED]")
}

// SyncOptions configures a full BILLmanager sync cycle.
type SyncOptions struct {
	AsOf           time.Time
	DryRun         bool
	ConfirmDrop    bool
	DemoMode       bool
	ControlPercent *int
	IngestOptions  ingest.Options
}

// SyncResult contains aggregated, PII-free counters for a BILLmanager sync run.
type SyncResult struct {
	DryRun                  bool
	RunID                   int64
	Status                  string
	AsOf                    time.Time
	AccountsTotal           int
	ServicesTotal           int
	ScoredCount             int
	NoScoreCount            int
	RenewedEvents           int
	ChurnedEvents           int
	AssignedWork            int
	AssignedControl         int
	AssignedVIP             int
	SkippedOrderRows        int
	LimitedDataMode         bool
	MissingBalanceCount     int
	MissingAutoProlongCount int
	PrevActiveCount         int
	MissingActiveCount      int
	MissingRatio            float64
}

// Sync fetches a snapshot from fetcher and (unless DryRun) ingests it atomically into db.
// When >20% active services disappear without ConfirmDrop=true, it records awaiting_confirm
// in SQLite and returns ErrDropConfirmationRequired alongside the populated SyncResult.
func Sync(ctx context.Context, db *sql.DB, fetcher SourceFetcher, opts SyncOptions) (*SyncResult, error) {
	if opts.DemoMode {
		return nil, ErrSyncDisabledInDemo
	}
	if fetcher == nil {
		return nil, errors.New("source fetcher must not be nil")
	}

	asOf := opts.AsOf
	if asOf.IsZero() {
		asOf = time.Now().UTC().Truncate(time.Second)
	} else {
		asOf = asOf.UTC().Truncate(time.Second)
	}

	snap, err := fetcher.Fetch(ctx, asOf)
	if err != nil {
		return nil, err
	}

	servicesTotal := 0
	missingBalance := 0
	missingAutoProlong := 0
	for _, acc := range snap.Accounts {
		if acc.BalanceMinor == nil {
			missingBalance++
		}
		for _, svc := range acc.Services {
			servicesTotal++
			if svc.AutoProlong == nil {
				missingAutoProlong++
			}
		}
	}

	if opts.DryRun {
		return &SyncResult{
			DryRun:                  true,
			Status:                  "dry_run",
			AsOf:                    asOf,
			AccountsTotal:           len(snap.Accounts),
			ServicesTotal:           servicesTotal,
			SkippedOrderRows:        snap.SkippedOrderRows,
			MissingBalanceCount:     missingBalance,
			MissingAutoProlongCount: missingAutoProlong,
		}, nil
	}

	if db == nil {
		return nil, errors.New("database must not be nil")
	}

	imp := ingest.NewImporter(db, opts.IngestOptions, nil)
	defer imp.Close()

	impRes, err := imp.ImportSnapshot(ctx, snap, ingest.ImportSnapshotRequest{
		Source:         domain.RunSourceBillmanager,
		AsOf:           asOf,
		ConfirmDrop:    opts.ConfirmDrop,
		ControlPercent: opts.ControlPercent,
	})
	if err != nil {
		return nil, err
	}

	res := &SyncResult{
		DryRun:                  false,
		RunID:                   impRes.RunID,
		Status:                  impRes.Status,
		AsOf:                    impRes.AsOf,
		AccountsTotal:           impRes.AccountsTotal,
		ServicesTotal:           servicesTotal,
		ScoredCount:             impRes.ScoredCount,
		NoScoreCount:            impRes.NoScoreCount,
		RenewedEvents:           impRes.RenewedEvents,
		ChurnedEvents:           impRes.ChurnedEvents,
		AssignedWork:            impRes.AssignedWork,
		AssignedControl:         impRes.AssignedControl,
		AssignedVIP:             impRes.AssignedVIP,
		SkippedOrderRows:        impRes.SkippedOrderRows,
		LimitedDataMode:         impRes.LimitedDataMode,
		MissingBalanceCount:     missingBalance,
		MissingAutoProlongCount: missingAutoProlong,
		PrevActiveCount:         impRes.PrevActiveCount,
		MissingActiveCount:      impRes.MissingActiveCount,
		MissingRatio:            impRes.MissingRatio,
	}

	if impRes.Status == domain.RunStatusAwaitingConfirm {
		return res, ErrDropConfirmationRequired
	}
	return res, nil
}
