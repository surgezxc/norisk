package notify_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"norisk/internal/billmanager"
	"norisk/internal/cohort"
	"norisk/internal/domain"
	"norisk/internal/ingest"
	"norisk/internal/notify"
	"norisk/internal/storage"
)

func TestBuildDigestZeroPIIAndAwaitingConfirmAlert(t *testing.T) {
	ctx := context.Background()
	db, err := storage.OpenInMemory(ctx)
	if err != nil {
		t.Fatalf("OpenInMemory: %v", err)
	}
	defer func() { _ = db.Close() }()

	imp := ingest.NewImporter(db, ingest.Options{
		ControlPercent: 0,
		VIPLossMinor:   100_000, // 1000 RUB -> VIP
		WindowDays:     30,
	}, nil)

	csvData := strings.Join([]string{
		"account_id,service_id,display_name,email,phone,balance,plan_name,price,payment_term,status,expires_at,auto_prolong",
		"ext_vip_1,srv_vip_1,Иван Петров Секретный,ivan.secret@example.test,+7 999 888 77 66,-1000.00,ТарифСекретVIP,5000.00,month,active,2026-12-02,false",
		"ext_work_2,srv_work_2,ООО Ромашка,romashka@example.test,+7 999 555 44 33,-200.00,ТарифОбычный,900.00,month,active,2026-12-03,false",
		"ext_work_3,srv_work_3,ИП Сокол,sokol@example.test,+7 999 333 22 11,-100.00,ТарифСтарт,800.00,month,active,2026-12-03,false",
		"ext_work_4,srv_work_4,АО Волна,volna@example.test,+7 999 444 22 11,-100.00,ТарифСтарт,800.00,month,active,2026-12-03,false",
		"ext_work_5,srv_work_5,ООО Полюс,polus@example.test,+7 999 555 22 11,-100.00,ТарифСтарт,800.00,month,active,2026-12-03,false",
		"ext_erased_6,srv_erased_6,Удал Клиент,erased@example.test,+7 999 111 00 99,-500.00,ТарифУдаленный,3000.00,month,active,2026-12-02,false",
	}, "\n") + "\n"

	res, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader: strings.NewReader(csvData),
		AsOf:   time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	})
	if err != nil || res.Status != domain.RunStatusCompleted {
		t.Fatalf("ImportCSV: res=%+v err=%v", res, err)
	}

	// Add action log note with PII-like string on ext_vip_1 and erase ext_erased_6.
	var vipID, erasedID int64
	if err := db.QueryRowContext(ctx, `SELECT id FROM accounts WHERE external_id = 'ext_vip_1'`).Scan(&vipID); err != nil {
		t.Fatalf("query vipID: %v", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT id FROM accounts WHERE external_id = 'ext_erased_6'`).Scan(&erasedID); err != nil {
		t.Fatalf("query erasedID: %v", err)
	}

	cSvc := cohort.NewService(db)
	if _, err := cSvc.RecordAction(ctx, cohort.ActionRequest{
		AccountID:  vipID,
		OperatorID: "op1",
		Status:     domain.ActionStatusContacted,
		Note:       "СекретнаяЗаметкаОператора",
		ReasonTag:  domain.ReasonTagPrice,
	}); err != nil {
		t.Fatalf("RecordAction: %v", err)
	}
	if err := cSvc.EraseAccount(ctx, erasedID); err != nil {
		t.Fatalf("EraseAccount: %v", err)
	}

	// Trigger awaiting_confirm run (>20% drop: 4 of 5 non-erased active services missing).
	awRes, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader: strings.NewReader("account_id,service_id,price,status,expires_at\next_work_2,srv_work_2,900.00,active,2026-12-03\n"),
		AsOf:   time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC),
	})
	if err != nil || awRes.Status != domain.RunStatusAwaitingConfirm {
		t.Fatalf("expected awaiting_confirm run, got res=%+v err=%v", awRes, err)
	}

	payload, err := notify.BuildDigest(ctx, db, notify.BuildOptions{
		Top:          10,
		PublicOrigin: "https://norisk.internal/",
	})
	if err != nil {
		t.Fatalf("BuildDigest: %v", err)
	}

	if payload.RunID != res.RunID {
		t.Fatalf("RunID = %d, want latest completed %d", payload.RunID, res.RunID)
	}
	if payload.WorkCount != 5 || payload.VIPWorkCount != 1 {
		t.Fatalf("unexpected counts: work=%d vip=%d", payload.WorkCount, payload.VIPWorkCount)
	}
	if len(payload.TopItems) != 5 {
		t.Fatalf("TopItems len = %d, want 5", len(payload.TopItems))
	}
	if payload.TopItems[0].DetailPath != fmt.Sprintf("https://norisk.internal/customers/%d", vipID) {
		t.Fatalf("unexpected DetailPath: %q", payload.TopItems[0].DetailPath)
	}
	if len(payload.Alerts) == 0 || !strings.Contains(payload.Alerts[0], "пропажи >20%") {
		t.Fatalf("expected awaiting_confirm alert, got: %v", payload.Alerts)
	}

	// Verify ZERO PII in both JSON and formatted text.
	jsonBytes, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	text := notify.FormatDigestText(payload)
	combined := string(jsonBytes) + "\n" + text

	for _, forbidden := range []string{
		"Иван", "Петров", "Секретный", "ivan.secret@example.test", "888 77 66",
		"ООО Ромашка", "romashka@example.test", "555 44 33",
		"Удал Клиент", "erased@example.test",
		"ТарифСекретVIP", "ТарифОбычный", "ТарифУдаленный",
		"ext_vip_1", "ext_work_2", "ext_erased_3",
		"СекретнаяЗаметкаОператора",
	} {
		if strings.Contains(combined, forbidden) {
			t.Fatalf("digest leaked forbidden PII %q:\n%s", forbidden, combined)
		}
	}
}

func TestSendDigestTelegramWebhookHMACDeduplicationAndDemoMode(t *testing.T) {
	ctx := context.Background()
	db, err := storage.OpenInMemory(ctx)
	if err != nil {
		t.Fatalf("OpenInMemory: %v", err)
	}
	defer func() { _ = db.Close() }()

	imp := ingest.NewImporter(db, ingest.Options{ControlPercent: 0}, nil)
	if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader: strings.NewReader("account_id,service_id,display_name,price,status,expires_at,auto_prolong\na1,s1,Иван,2000.00,active,2026-12-02,false\n"),
		AsOf:   time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("ImportCSV: %v", err)
	}

	payload, err := notify.BuildDigest(ctx, db, notify.BuildOptions{Top: 5})
	if err != nil {
		t.Fatalf("BuildDigest: %v", err)
	}

	var tgCalls, whCalls atomic.Int32
	const whSecret = "webhook_hmac_secret_123"
	const botToken = "123456:ABC_SECRET_TOKEN"

	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tgCalls.Add(1)
		if !strings.Contains(r.URL.Path, "/bot"+botToken+"/sendMessage") {
			t.Errorf("unexpected telegram path: %s", r.URL.Path)
		}
		var body struct {
			ChatID string `json:"chat_id"`
			Text   string `json:"text"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode telegram body: %v", err)
		}
		if body.ChatID != "-100999" || !strings.Contains(body.Text, "#1") || strings.Contains(body.Text, "Иван") {
			t.Errorf("unexpected telegram payload: %+v", body)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer tgSrv.Close()

	whSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		whCalls.Add(1)
		rawBody, _ := io.ReadAll(r.Body)
		sig := r.Header.Get(notify.SignatureHeader)
		mac := hmac.New(sha256.New, []byte(whSecret))
		mac.Write(rawBody)
		wantSig := "sha256=" + hex.EncodeToString(mac.Sum(nil))
		if sig != wantSig {
			t.Errorf("webhook signature = %q, want %q", sig, wantSig)
		}
		var got notify.SafeDigestPayload
		if err := json.Unmarshal(rawBody, &got); err != nil {
			t.Fatalf("decode webhook json: %v", err)
		}
		if got.RunID != payload.RunID || strings.Contains(string(rawBody), "Иван") {
			t.Errorf("unexpected webhook payload: %s", string(rawBody))
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer whSrv.Close()

	// 1. DemoMode blocks sending with zero HTTP calls.
	if _, err := notify.SendDigest(ctx, db, payload, notify.SendOptions{
		DemoMode:         true,
		TelegramBotToken: botToken,
		TelegramChatID:   "-100999",
		TelegramBaseURL:  tgSrv.URL,
		WebhookURL:       whSrv.URL,
		HTTPClient:       tgSrv.Client(),
	}); !errors.Is(err, notify.ErrDigestDisabledInDemo) {
		t.Fatalf("expected ErrDigestDisabledInDemo, got: %v", err)
	}
	if tgCalls.Load() != 0 || whCalls.Load() != 0 {
		t.Fatal("DemoMode made network calls")
	}

	// 2. First real send delivers to both channels.
	opts := notify.SendOptions{
		TelegramBotToken: botToken,
		TelegramChatID:   "-100999",
		TelegramBaseURL:  tgSrv.URL,
		WebhookURL:       whSrv.URL,
		WebhookSecret:    whSecret,
		HTTPClient:       tgSrv.Client(),
	}
	sr1, err := notify.SendDigest(ctx, db, payload, opts)
	if err != nil || !sr1.SentTelegram || !sr1.SentWebhook || sr1.SkippedDuplicate {
		t.Fatalf("first send failed: res=%+v err=%v", sr1, err)
	}
	if tgCalls.Load() != 1 || whCalls.Load() != 1 {
		t.Fatalf("unexpected call counts: tg=%d wh=%d", tgCalls.Load(), whCalls.Load())
	}

	// 3. Second send without Force is deduplicated (0 HTTP calls).
	sr2, err := notify.SendDigest(ctx, db, payload, opts)
	if err != nil || !sr2.SkippedDuplicate || sr2.SentTelegram || sr2.SentWebhook {
		t.Fatalf("second send should skip duplicate: res=%+v err=%v", sr2, err)
	}
	if tgCalls.Load() != 1 || whCalls.Load() != 1 {
		t.Fatal("duplicate send made HTTP calls")
	}

	// 4. Third send with Force=true sends again.
	opts.Force = true
	sr3, err := notify.SendDigest(ctx, db, payload, opts)
	if err != nil || sr3.SkippedDuplicate || !sr3.SentTelegram || !sr3.SentWebhook {
		t.Fatalf("forced send failed: res=%+v err=%v", sr3, err)
	}
	if tgCalls.Load() != 2 || whCalls.Load() != 2 {
		t.Fatalf("expected 2 calls each after force, got tg=%d wh=%d", tgCalls.Load(), whCalls.Load())
	}
}

func TestSendDigestHTTPSSecurityAndRedirectBlocked(t *testing.T) {
	ctx := context.Background()
	db, err := storage.OpenInMemory(ctx)
	if err != nil {
		t.Fatalf("OpenInMemory: %v", err)
	}
	defer func() { _ = db.Close() }()

	payload := notify.SafeDigestPayload{RunID: 1, AsOf: "2026-12-01T00:00:00Z"}

	// Insecure http:// webhook without custom HTTPClient must fail.
	if _, err := notify.SendDigest(ctx, db, payload, notify.SendOptions{
		WebhookURL: "http://webhook.example.com/hook",
	}); err == nil {
		t.Fatal("expected error for insecure http:// webhook URL")
	}

	// Redirects must be blocked.
	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://evil.example.com", http.StatusFound)
	}))
	defer redirSrv.Close()

	if _, err := notify.SendDigest(ctx, db, payload, notify.SendOptions{
		WebhookURL: redirSrv.URL,
		HTTPClient: redirSrv.Client(),
	}); !errors.Is(err, billmanager.ErrRedirectBlocked) {
		t.Fatalf("expected ErrRedirectBlocked, got: %v", err)
	}
}

func TestBuildDigestExcludesAccountsWithoutActiveServicesFromTotals(t *testing.T) {
	ctx := context.Background()
	db, err := storage.OpenInMemory(ctx)
	if err != nil {
		t.Fatalf("OpenInMemory: %v", err)
	}
	defer func() { _ = db.Close() }()

	imp := ingest.NewImporter(db, ingest.Options{
		ControlPercent: 0,
		VIPLossMinor:   2000_00,
	}, nil)
	snap1 := strings.Join([]string{
		"account_id,service_id,display_name,price,status,expires_at,auto_prolong",
		"acc_keep,svc_keep,Keep Client,1000.00,active,2026-12-03,false",
		"acc_gone,svc_gone,Gone VIP Client,5000.00,active,2026-12-03,false",
	}, "\n") + "\n"
	if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader: strings.NewReader(snap1),
		AsOf:   time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("ImportCSV snap1: %v", err)
	}

	// On day 2, acc_gone's only service is deleted, while acc_gone still has an active work_assignment in window.
	snap2 := strings.Join([]string{
		"account_id,service_id,display_name,price,status,expires_at,auto_prolong",
		"acc_keep,svc_keep,Keep Client,1000.00,active,2026-12-03,false",
		"acc_gone,svc_gone,Gone VIP Client,5000.00,deleted,2026-12-03,false",
	}, "\n") + "\n"
	if _, err := imp.ImportCSV(ctx, ingest.ImportRequest{
		Reader:      strings.NewReader(snap2),
		AsOf:        time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC),
		ConfirmDrop: true,
	}); err != nil {
		t.Fatalf("ImportCSV snap2: %v", err)
	}

	payload, err := notify.BuildDigest(ctx, db, notify.BuildOptions{Top: 10})
	if err != nil {
		t.Fatalf("BuildDigest: %v", err)
	}
	if payload.WorkCount != 1 || payload.VIPWorkCount != 0 || len(payload.TopItems) != 1 {
		t.Fatalf("expected WorkCount=1 VIPWorkCount=0 len(TopItems)=1, got %+v", payload)
	}
	if payload.TotalExpectedLossMinor != payload.TopItems[0].ExpectedLossMinor {
		t.Fatalf("TotalExpectedLossMinor=%d != TopItems[0].ExpectedLossMinor=%d",
			payload.TotalExpectedLossMinor, payload.TopItems[0].ExpectedLossMinor)
	}
}

type failingRoundTripper struct {
	err error
}

func (f failingRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, f.err
}

func TestSendDigestSanitizesURLAndTokenInErrors(t *testing.T) {
	ctx := context.Background()
	db, err := storage.OpenInMemory(ctx)
	if err != nil {
		t.Fatalf("OpenInMemory: %v", err)
	}
	defer func() { _ = db.Close() }()

	payload := notify.SafeDigestPayload{RunID: 1, AsOf: "2026-12-01T00:00:00Z"}

	// 1. Webhook URL with secret query param must NOT appear in returned error (neither on transport failure nor SSRF).
	secretWebhook := "https://hooks.example.com/services/T000/B000/SUPER_SECRET_HOOK_PATH?token=QUERY_SECRET_XYZ"
	client := &http.Client{Transport: failingRoundTripper{err: errors.New("dial tcp: connection refused")}}
	_, err = notify.SendDigest(ctx, db, payload, notify.SendOptions{
		WebhookURL: secretWebhook,
		HTTPClient: client,
	})
	if err == nil {
		t.Fatal("expected webhook error")
	}
	if strings.Contains(err.Error(), "SUPER_SECRET_HOOK_PATH") || strings.Contains(err.Error(), "QUERY_SECRET_XYZ") || strings.Contains(err.Error(), "hooks.example.com") {
		t.Fatalf("webhook error leaked secret URL: %v", err)
	}

	// 2. SSRF error preserves errors.Is(ErrSSRFBlocked) and does not leak secret URL.
	_, err = notify.SendDigest(ctx, db, payload, notify.SendOptions{
		WebhookURL: "https://127.0.0.1:8443/secret-hook-path?key=TOPSECRET",
	})
	if !errors.Is(err, billmanager.ErrSSRFBlocked) {
		t.Fatalf("expected ErrSSRFBlocked, got: %v", err)
	}
	if strings.Contains(err.Error(), "secret-hook-path") || strings.Contains(err.Error(), "TOPSECRET") {
		t.Fatalf("SSRF error leaked webhook URL: %v", err)
	}

	// 3. Telegram token (including URL-escaped colon) must NEVER appear in error.
	tgToken := "999888777:AAH_SECRET_TG_TOKEN_VALUE"
	_, err = notify.SendDigest(ctx, db, payload, notify.SendOptions{
		TelegramBotToken: tgToken,
		TelegramChatID:   "12345",
		TelegramBaseURL:  "http://127.0.0.1:9999",
		HTTPClient:       &http.Client{Transport: failingRoundTripper{err: fmt.Errorf("post /bot%s/sendMessage failed", tgToken)}},
	})
	if err == nil {
		t.Fatal("expected telegram error")
	}
	if strings.Contains(err.Error(), "AAH_SECRET_TG_TOKEN_VALUE") || strings.Contains(err.Error(), "999888777") {
		t.Fatalf("telegram error leaked bot token: %v", err)
	}
}
