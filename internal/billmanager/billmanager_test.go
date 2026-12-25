package billmanager_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"norisk/internal/billmanager"
	"norisk/internal/cohort"
	"norisk/internal/domain"
	"norisk/internal/storage"
)

func TestValidateRemoteAddrSSRFPolicy(t *testing.T) {
	alwaysBlocked := []string{
		"127.0.0.1",
		"127.255.0.1",
		"::1",
		"::ffff:127.0.0.1",
		"169.254.169.254",
		"::ffff:169.254.169.254",
		"fe80::1",
		"0.0.0.0",
		"0.1.2.3",
		"::",
		"224.0.0.1",
		"ff02::1",
		"fd00:ec2::254",
		"100.100.100.200",
		"::ffff:100.100.100.200",
		"64:ff9b::127.0.0.1",
		"64:ff9b:1::10.0.0.1",
		"192.0.0.1",
		"198.18.0.1",
		"198.19.255.254",
		"240.0.0.1",
		"255.255.255.255",
	}
	for _, raw := range alwaysBlocked {
		addr := netip.MustParseAddr(raw)
		for _, allowPriv := range []bool{false, true} {
			if err := billmanager.ValidateRemoteAddr(addr, allowPriv); !errors.Is(err, billmanager.ErrSSRFBlocked) {
				t.Errorf("ValidateRemoteAddr(%s, allowPriv=%v) = %v, want ErrSSRFBlocked", raw, allowPriv, err)
			}
		}
	}

	privateAddrs := []string{
		"10.0.0.5",
		"172.16.5.10",
		"192.168.1.50",
		"100.64.0.1",
		"100.127.255.254",
		"fc00::1",
		"fd12:3456::1",
	}
	for _, raw := range privateAddrs {
		addr := netip.MustParseAddr(raw)
		if err := billmanager.ValidateRemoteAddr(addr, false); !errors.Is(err, billmanager.ErrSSRFBlocked) {
			t.Errorf("ValidateRemoteAddr(%s, allowPriv=false) = %v, want ErrSSRFBlocked", raw, err)
		}
		if err := billmanager.ValidateRemoteAddr(addr, true); err != nil {
			t.Errorf("ValidateRemoteAddr(%s, allowPriv=true) unexpected err: %v", raw, err)
		}
	}

	publicAddr := netip.MustParseAddr("93.184.216.34")
	if err := billmanager.ValidateRemoteAddr(publicAddr, false); err != nil {
		t.Errorf("ValidateRemoteAddr(public) unexpected err: %v", err)
	}
}

func TestNewAPIFetcherValidationAndRedirectBlocked(t *testing.T) {
	if _, err := billmanager.NewAPIFetcher(billmanager.APIConfig{BaseURL: "", Token: "tok"}); err == nil {
		t.Fatal("expected error for empty URL")
	}
	if _, err := billmanager.NewAPIFetcher(billmanager.APIConfig{BaseURL: "http://billing.example.com/billmgr", Token: "tok"}); err == nil {
		t.Fatal("expected error for insecure http:// URL when HTTPClient is nil")
	}
	if _, err := billmanager.NewAPIFetcher(billmanager.APIConfig{BaseURL: "https://user:pass@billing.example.com/billmgr", Token: "tok"}); err == nil {
		t.Fatal("expected error for userinfo in URL")
	}
	if _, err := billmanager.NewAPIFetcher(billmanager.APIConfig{BaseURL: "https://billing.example.com/billmgr?auth=secret", Token: "tok"}); err == nil {
		t.Fatal("expected error for query in URL")
	}
	if _, err := billmanager.NewAPIFetcher(billmanager.APIConfig{BaseURL: "https://billing.example.com/billmgr", Token: ""}); err == nil {
		t.Fatal("expected error for empty token")
	}

	// Redirects must be blocked even with custom HTTPClient.
	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://evil.example.com/", http.StatusFound)
	}))
	defer redirSrv.Close()

	fetcher, err := billmanager.NewAPIFetcher(billmanager.APIConfig{
		BaseURL:    redirSrv.URL,
		Token:      "super-secret-token-123",
		HTTPClient: redirSrv.Client(),
	})
	if err != nil {
		t.Fatalf("NewAPIFetcher: %v", err)
	}
	_, err = fetcher.Fetch(context.Background(), time.Now())
	if !errors.Is(err, billmanager.ErrRedirectBlocked) {
		t.Fatalf("expected ErrRedirectBlocked, got: %v", err)
	}
	if strings.Contains(err.Error(), "super-secret-token-123") {
		t.Fatalf("error leaked secret token: %v", err)
	}
}

func TestAPIFetcherPaginationMappingAndNoTokenLeak(t *testing.T) {
	const secretToken = "bm_secret_tok_987654"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("expected POST, got %s", r.Method)
		}
		if r.URL.RawQuery != "" {
			t.Errorf("token/params must not be in URL query, got %q", r.URL.RawQuery)
		}
		bodyBytes, _ := io.ReadAll(r.Body)
		form, err := url.ParseQuery(string(bodyBytes))
		if err != nil {
			t.Fatalf("parse POST form: %v", err)
		}
		if form.Get("auth") != secretToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if form.Get("out") != "json" {
			t.Errorf("expected out=json, got %q", form.Get("out"))
		}

		fn := form.Get("func")
		page := form.Get("p_num")
		w.Header().Set("Content-Type", "application/json")

		switch fn {
		case "account":
			if page == "1" {
				_, _ = io.WriteString(w, `{
					"doc": {
						"p_elems": "2",
						"elem": [
							{"id": {"$": "101"}, "name": {"$": "ООО Альфа"}, "email": "alpha@example.test", "phone": "+79990001122", "balance": {"$": "-350.50"}}
						]
					}
				}`)
			} else {
				_, _ = io.WriteString(w, `{
					"doc": {
						"p_elems": "2",
						"elem": [
							{"id": "102", "name": "ИП Бета", "balance": 1200.00}
						]
					}
				}`)
			}
		case "item":
			// Page 1 has 1 active + 1 ordered (ignored BEFORE date/price validation!).
			if page == "1" {
				_, _ = io.WriteString(w, `{
					"doc": {
						"p_elems": "4",
						"elem": [
							{"id": {"$": "s1"}, "account": {"$": "101"}, "pricelist": {"$": "VPS Pro"}, "status": {"$": "2"}, "cost": {"$": "1299.90"}, "period": "1", "expiredate": "2026-12-03", "opendate": "2026-01-10", "autoprolong": "off"},
							{"id": "s_ord", "account": "101", "pricelist": "Order", "status": "ordered", "cost": "INVALID_COST", "expiredate": "NOT_A_DATE"}
						]
					}
				}`)
			} else {
				_, _ = io.WriteString(w, `{
					"doc": {
						"p_elems": "4",
						"elem": [
							{"id": "s2", "account": "102", "pricelist": "Cloud", "status": "3", "cost": "500.00", "period": "quarter", "expiredate": "2026-12-02", "autoprolong": "0"},
							{"id": "s3", "account": "102", "pricelist": "Old", "status": "4", "cost": "100.00", "period": "12", "expiredate": "2026-11-01", "autoprolong": "on"}
						]
					}
				}`)
			}
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	fetcher, err := billmanager.NewAPIFetcher(billmanager.APIConfig{
		BaseURL:    srv.URL,
		Token:      secretToken,
		PageSize:   2,
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewAPIFetcher: %v", err)
	}

	snap, err := fetcher.Fetch(context.Background(), time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(snap.Accounts) != 2 || snap.RowCount != 3 || snap.SkippedOrderRows != 1 {
		t.Fatalf("unexpected snapshot counts: accounts=%d rows=%d skipped=%d", len(snap.Accounts), snap.RowCount, snap.SkippedOrderRows)
	}

	acc101 := snap.Accounts[0]
	if acc101.ExternalID != "101" || acc101.BalanceMinor == nil || *acc101.BalanceMinor != -35050 {
		t.Fatalf("unexpected acc101: %+v", acc101)
	}
	s1 := snap.ServicesByID["s1"]
	if s1.Status != domain.ServiceStatusActive || s1.PriceMinor != 129990 || s1.PaymentTerm != domain.PaymentTermMonth || s1.AutoProlong == nil || *s1.AutoProlong {
		t.Fatalf("unexpected s1: %+v", s1)
	}
	s2 := snap.ServicesByID["s2"]
	if s2.Status != domain.ServiceStatusSuspended || s2.PaymentTerm != domain.PaymentTermQuarter {
		t.Fatalf("unexpected s2: %+v", s2)
	}
	s3 := snap.ServicesByID["s3"]
	if s3.Status != domain.ServiceStatusCancelled || s3.PaymentTerm != domain.PaymentTermYear || s3.AutoProlong == nil || !*s3.AutoProlong {
		t.Fatalf("unexpected s3: %+v", s3)
	}
}

func TestSyncLifecycleGuardrail152FZAndDemoBlock(t *testing.T) {
	ctx := context.Background()
	db, err := storage.OpenInMemory(ctx)
	if err != nil {
		t.Fatalf("OpenInMemory: %v", err)
	}
	defer func() { _ = db.Close() }()

	// Seed 6 active services across 6 accounts via mock server #1.
	var mode atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		fn := r.Form.Get("func")
		w.Header().Set("Content-Type", "application/json")
		curMode := mode.Load()

		if fn == "account" {
			elems := make([]string, 0, 6)
			limit := 6
			if curMode == 1 {
				limit = 2 // >20% drop! (4 of 6 missing)
			}
			for i := 1; i <= limit; i++ {
				elems = append(elems, fmt.Sprintf(`{"id":"acc_%d","name":"Клиент %d","balance":"-100.00"}`, i, i))
			}
			_, _ = fmt.Fprintf(w, `{"doc":{"elem":[%s]}}`, strings.Join(elems, ","))
			return
		}
		if fn == "item" {
			elems := make([]string, 0, 6)
			limit := 6
			if curMode == 1 {
				limit = 2
			}
			for i := 1; i <= limit; i++ {
				elems = append(elems, fmt.Sprintf(`{"id":"svc_%d","account":"acc_%d","pricelist":"VPS","status":"2","cost":"1000.00","period":"month","expiredate":"2026-12-03","autoprolong":"0"}`, i, i))
			}
			_, _ = fmt.Fprintf(w, `{"doc":{"elem":[%s]}}`, strings.Join(elems, ","))
			return
		}
	}))
	defer srv.Close()

	fetcher, err := billmanager.NewAPIFetcher(billmanager.APIConfig{
		BaseURL:    srv.URL,
		Token:      "login:secret_password_xyz",
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewAPIFetcher: %v", err)
	}

	// DemoMode must block without calling fetcher.
	if _, err := billmanager.Sync(ctx, db, fetcher, billmanager.SyncOptions{DemoMode: true}); !errors.Is(err, billmanager.ErrSyncDisabledInDemo) {
		t.Fatalf("expected ErrSyncDisabledInDemo, got: %v", err)
	}

	// DryRun fetches counts without touching SQLite.
	dryRes, err := billmanager.Sync(ctx, db, fetcher, billmanager.SyncOptions{
		AsOf:   time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		DryRun: true,
	})
	if err != nil || !dryRes.DryRun || dryRes.AccountsTotal != 6 || dryRes.ServicesTotal != 6 {
		t.Fatalf("unexpected dryRun result: res=%+v err=%v", dryRes, err)
	}
	var runCount int
	_ = db.QueryRowContext(ctx, `SELECT COUNT(1) FROM score_runs`).Scan(&runCount)
	if runCount != 0 {
		t.Fatalf("dry-run must not write score_runs, got %d", runCount)
	}

	// Real sync #1.
	res1, err := billmanager.Sync(ctx, db, fetcher, billmanager.SyncOptions{
		AsOf: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	})
	if err != nil || res1.Status != domain.RunStatusCompleted || res1.AccountsTotal != 6 || res1.LimitedDataMode {
		t.Fatalf("sync #1 failed: res=%+v err=%v", res1, err)
	}
	var src string
	_ = db.QueryRowContext(ctx, `SELECT source FROM score_runs WHERE id = ?`, res1.RunID).Scan(&src)
	if src != domain.RunSourceBillmanager {
		t.Fatalf("score_runs.source = %q, want billmanager", src)
	}

	// Erase acc_1 under 152-FZ and verify re-sync does NOT resurrect acc_1!
	var acc1DBID int64
	_ = db.QueryRowContext(ctx, `SELECT id FROM accounts WHERE external_id = 'acc_1'`).Scan(&acc1DBID)
	if err := cohort.NewService(db).EraseAccount(ctx, acc1DBID); err != nil {
		t.Fatalf("EraseAccount: %v", err)
	}

	// Sync #2 with 4 of 6 (well, 4 of 5 non-erased) missing -> >20% drop guardrail MUST trigger without auto-confirm!
	mode.Store(1)
	res2, err := billmanager.Sync(ctx, db, fetcher, billmanager.SyncOptions{
		AsOf:        time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC),
		ConfirmDrop: false,
	})
	if !errors.Is(err, billmanager.ErrDropConfirmationRequired) {
		t.Fatalf("expected ErrDropConfirmationRequired, got res=%+v err=%v", res2, err)
	}
	if res2 == nil || res2.Status != domain.RunStatusAwaitingConfirm {
		t.Fatalf("expected awaiting_confirm result, got: %+v", res2)
	}

	// Confirm drop completes sync #2 and still does NOT resurrect acc_1.
	res2Conf, err := billmanager.Sync(ctx, db, fetcher, billmanager.SyncOptions{
		AsOf:        time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC),
		ConfirmDrop: true,
	})
	if err != nil || res2Conf.Status != domain.RunStatusCompleted {
		t.Fatalf("confirmed sync #2 failed: res=%+v err=%v", res2Conf, err)
	}
	var cntErased int
	_ = db.QueryRowContext(ctx, `SELECT COUNT(1) FROM accounts WHERE external_id = 'acc_1'`).Scan(&cntErased)
	if cntErased != 0 {
		t.Fatal("erased account acc_1 resurrected during billmanager sync!")
	}
}
