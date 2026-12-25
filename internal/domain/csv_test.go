package domain_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/text/encoding/charmap"

	"norisk/internal/domain"
)

func fixturePath(name string) string {
	return filepath.Join("..", "..", "docs", "fixtures", name)
}

func TestParseCSV_UTF8BOM_AndNullVsZero(t *testing.T) {
	raw, err := os.ReadFile(fixturePath("snapshot_1.csv"))
	if err != nil {
		t.Fatalf("read snapshot_1.csv: %v", err)
	}

	// Prepend UTF-8 BOM to verify BOM stripping.
	withBOM := append([]byte{0xEF, 0xBB, 0xBF}, raw...)
	snap, err := domain.ParseCSV(bytes.NewReader(withBOM), domain.CSVParseOptions{})
	if err != nil {
		t.Fatalf("ParseCSV failed: %v", err)
	}

	if snap.Delimiter != ',' {
		t.Fatalf("expected delimiter ',', got %q", snap.Delimiter)
	}
	if snap.DetectedCP1251 {
		t.Fatalf("expected UTF-8 detection, got CP1251")
	}
	if len(snap.Accounts) != 5 {
		t.Fatalf("expected 5 accounts, got %d", len(snap.Accounts))
	}
	if snap.RowCount != 6 {
		t.Fatalf("expected 6 rows, got %d", snap.RowCount)
	}

	byID := make(map[string]domain.ParsedAccount, len(snap.Accounts))
	for _, a := range snap.Accounts {
		byID[a.ExternalID] = a
	}

	// acc_101 has explicit balance=0.00 and auto_prolong=0 (must be non-nil 0/false).
	acc101 := byID["acc_101"]
	if acc101.BalanceMinor == nil || *acc101.BalanceMinor != 0 {
		t.Fatalf("acc_101 expected non-nil balance 0, got %v", acc101.BalanceMinor)
	}
	if acc101.Services[0].AutoProlong == nil || *acc101.Services[0].AutoProlong {
		t.Fatalf("acc_101 expected non-nil auto_prolong=false, got %v", acc101.Services[0].AutoProlong)
	}

	// acc_103 has empty balance, auto_prolong, created_at (must be nil, never 0/false).
	acc103 := byID["acc_103"]
	if acc103.BalanceMinor != nil {
		t.Fatalf("acc_103 expected nil balance, got %d", *acc103.BalanceMinor)
	}
	if acc103.Services[0].AutoProlong != nil {
		t.Fatalf("acc_103 expected nil auto_prolong, got %v", *acc103.Services[0].AutoProlong)
	}
	if acc103.Services[0].CreatedAt != nil {
		t.Fatalf("acc_103 expected nil created_at, got %v", *acc103.Services[0].CreatedAt)
	}
}

func TestParseCSV_Windows1251_NBSP_CommaDecimal_RussianHeaders(t *testing.T) {
	// Source from docs/test-plan.md & docs/csv-contract.md: CP1251 encoding, ';' delimiter,
	// Russian/BILLmanager synonyms, NBSP (\u00A0) in numbers, decimal comma, DD.MM.YYYY date.
	utf8CSV := strings.Join([]string{
		"Код клиента;ID услуги;Компания;Эл_почта;Текущий баланс;Тариф;Стоимость;Период;Состояние;Дата открытия;Действует до;Автопродление",
		"ru_01;srv_ru_01;ООО Ромашка;info@romashka.test;-1\u00A0250,50;VPS Облако;4\u00A0500,75;месяц;приостановлена;15.11.2026;05.12.2026;нет",
		"ru_02;srv_ru_02;ИП Сокол;;2 000,00;Хостинг Про;1 500,00;год;активна;;10.12.2026;да",
	}, "\r\n")

	cp1251Bytes, err := charmap.Windows1251.NewEncoder().Bytes([]byte(utf8CSV))
	if err != nil {
		t.Fatalf("encode CP1251: %v", err)
	}

	snap, err := domain.ParseCSV(bytes.NewReader(cp1251Bytes), domain.CSVParseOptions{})
	if err != nil {
		t.Fatalf("ParseCSV CP1251 failed: %v", err)
	}
	if !snap.DetectedCP1251 {
		t.Fatalf("expected CP1251 fallback detection")
	}
	if snap.Delimiter != ';' {
		t.Fatalf("expected ';' delimiter, got %q", snap.Delimiter)
	}
	if len(snap.Accounts) != 2 {
		t.Fatalf("expected 2 accounts, got %d", len(snap.Accounts))
	}

	acc1 := snap.Accounts[0]
	if acc1.ExternalID != "ru_01" {
		t.Fatalf("unexpected external_id: %q", acc1.ExternalID)
	}
	if acc1.DisplayName == nil || *acc1.DisplayName != "ООО Ромашка" {
		t.Fatalf("unexpected display_name: %v", acc1.DisplayName)
	}
	if acc1.BalanceMinor == nil || *acc1.BalanceMinor != -125050 {
		t.Fatalf("expected balance -125050, got %v", acc1.BalanceMinor)
	}
	svc1 := acc1.Services[0]
	if svc1.PriceMinor != 450075 {
		t.Fatalf("expected price 450075, got %d", svc1.PriceMinor)
	}
	if svc1.Status != domain.ServiceStatusSuspended {
		t.Fatalf("expected status suspended, got %q", svc1.Status)
	}
	if svc1.AutoProlong == nil || *svc1.AutoProlong {
		t.Fatalf("expected auto_prolong=false, got %v", svc1.AutoProlong)
	}
	if domain.FormatUTC(svc1.ExpiresAt) != "2026-12-05T00:00:00Z" {
		t.Fatalf("unexpected expires_at: %s", domain.FormatUTC(svc1.ExpiresAt))
	}
	if svc1.CreatedAt == nil || domain.FormatUTC(*svc1.CreatedAt) != "2026-11-15T00:00:00Z" {
		t.Fatalf("unexpected created_at: %v", svc1.CreatedAt)
	}

	acc2 := snap.Accounts[1]
	if acc2.Email != nil {
		t.Fatalf("expected nil email for empty cell, got %q", *acc2.Email)
	}
	if acc2.BalanceMinor == nil || *acc2.BalanceMinor != 200000 {
		t.Fatalf("expected balance 200000, got %v", acc2.BalanceMinor)
	}
	if acc2.Services[0].PaymentTerm != domain.PaymentTermYear {
		t.Fatalf("expected payment_term=year, got %q", acc2.Services[0].PaymentTerm)
	}
	if acc2.Services[0].AutoProlong == nil || !*acc2.Services[0].AutoProlong {
		t.Fatalf("expected auto_prolong=true, got %v", acc2.Services[0].AutoProlong)
	}
}

func TestParseCSV_InvalidFixture_NoPIILeakage(t *testing.T) {
	// Source: docs/fixtures/snapshot_invalid.csv and docs/fixtures/expected.json (invalid_csv).
	expRaw, err := os.ReadFile(fixturePath("expected.json"))
	if err != nil {
		t.Fatalf("read expected.json: %v", err)
	}
	var expected struct {
		InvalidCSV struct {
			File         string   `json:"file"`
			MustNotLeak  []string `json:"must_not_contain_pii_in_errors"`
		} `json:"invalid_csv"`
	}
	if err := json.Unmarshal(expRaw, &expected); err != nil {
		t.Fatalf("unmarshal expected.json: %v", err)
	}

	f, err := os.Open(fixturePath(expected.InvalidCSV.File))
	if err != nil {
		t.Fatalf("open %s: %v", expected.InvalidCSV.File, err)
	}
	defer f.Close()

	_, parseErr := domain.ParseCSV(f, domain.CSVParseOptions{})
	if parseErr == nil {
		t.Fatalf("expected validation error for %s, got nil", expected.InvalidCSV.File)
	}

	var valErr *domain.ValidationError
	if !errors.As(parseErr, &valErr) {
		t.Fatalf("expected *domain.ValidationError, got %T: %v", parseErr, parseErr)
	}
	if len(valErr.Errors) < 4 {
		t.Fatalf("expected at least 4 validation errors (negative price, duplicate service_id, bad date, unknown status), got %d: %+v", len(valErr.Errors), valErr.Errors)
	}

	// Verify specific structured error codes and row numbers.
	foundCodes := make(map[string]int)
	allErrText := valErr.Error()
	for _, fe := range valErr.Errors {
		foundCodes[fe.Field+":"+fe.Code] = fe.Row
		allErrText += " " + fe.Field + " " + fe.Code + " " + fe.Message
	}
	if foundCodes["price:negative_value"] != 2 {
		t.Errorf("expected row 2 price:negative_value, got %+v", valErr.Errors)
	}
	if foundCodes["service_id:duplicate_service_id"] != 3 {
		t.Errorf("expected row 3 service_id:duplicate_service_id, got %+v", valErr.Errors)
	}
	if foundCodes["expires_at:invalid_date"] != 3 {
		t.Errorf("expected row 3 expires_at:invalid_date, got %+v", valErr.Errors)
	}
	if foundCodes["status:invalid_status"] != 3 {
		t.Errorf("expected row 3 status:invalid_status, got %+v", valErr.Errors)
	}

	// 152-FZ strict check: no raw cell values or PII anywhere in errors.
	forbidden := append([]string{"acc_901", "acc_902", "srv_9001", "bad-date", "unknown_status", "-50.00"}, expected.InvalidCSV.MustNotLeak...)
	for _, secret := range forbidden {
		if strings.Contains(allErrText, secret) {
			t.Fatalf("152-FZ violation: error output leaked raw value %q in %q", secret, allErrText)
		}
	}
}

func TestParseCSV_AccountConflictAndMissingColumns(t *testing.T) {
	t.Run("account field conflict without PII leak", func(t *testing.T) {
		csvData := strings.Join([]string{
			"account_id,service_id,email,price,expires_at,status",
			"acc_1,srv_1,first-secret@example.test,1000,2026-12-10,active",
			"acc_1,srv_2,second-secret@example.test,1000,2026-12-10,active",
		}, "\n")

		_, err := domain.ParseCSV(strings.NewReader(csvData), domain.CSVParseOptions{})
		var valErr *domain.ValidationError
		if !errors.As(err, &valErr) {
			t.Fatalf("expected ValidationError, got %v", err)
		}
		if len(valErr.Errors) != 1 || valErr.Errors[0].Code != "account_field_conflict" || valErr.Errors[0].Field != "email" {
			t.Fatalf("unexpected error list: %+v", valErr.Errors)
		}
		serialized := valErr.Error() + " " + valErr.Errors[0].Message
		if strings.Contains(serialized, "first-secret@example.test") || strings.Contains(serialized, "second-secret@example.test") {
			t.Fatalf("PII leaked in conflict error: %q", serialized)
		}
	})

	t.Run("missing required column", func(t *testing.T) {
		csvData := "account_id,service_id,price,status\nacc_1,srv_1,1000,active\n"
		_, err := domain.ParseCSV(strings.NewReader(csvData), domain.CSVParseOptions{})
		var valErr *domain.ValidationError
		if !errors.As(err, &valErr) {
			t.Fatalf("expected ValidationError, got %v", err)
		}
		if len(valErr.Errors) != 1 || valErr.Errors[0].Field != "expires_at" || valErr.Errors[0].Code != "missing_column" {
			t.Fatalf("unexpected errors: %+v", valErr.Errors)
		}
	})

	t.Run("price unit minor exact integer parsing", func(t *testing.T) {
		got, err := domain.ParseMinorUnits("1\u00A0500", domain.PriceUnitMinor, false)
		if err != nil || got != 1500 {
			t.Fatalf("expected 1500 minor units, got %d, err=%v", got, err)
		}
		if _, err := domain.ParseMinorUnits("15.50", domain.PriceUnitMinor, false); err == nil {
			t.Fatalf("expected error for fractional minor units")
		}
	})
}

func TestParseCSV_BillmanagerStatusesCurrencyAndPhoneNoLeak(t *testing.T) {
	csvData := strings.Join([]string{
		"account_id,service_id,display_name,phone,price,balance,status,expires_at",
		"acc_1,srv_1,ООО Тест,+79991112233,5 000,00 RUB,2 500 руб.,active,2026-12-03",
		"acc_1,srv_2,ООО Тест,+79991112233,1 200 ₽,,обрабатывается,2026-12-04",
		"acc_1,srv_3,ООО Тест,+79991112233,800,00 RUB,,ожидает оплаты,2026-12-04",
	}, "\n")
	// Note: commas inside unquoted "5 000,00 RUB" require semicolon delimiter or quotes.
	semiData := strings.Join([]string{
		"account_id;service_id;display_name;phone;price;balance;status;expires_at",
		"acc_1;srv_1;ООО Тест;+79991112233;5 000,00 RUB;2 500 руб.;active;2026-12-03",
		"acc_1;srv_2;ООО Тест;+79991112233;1 200 ₽;;обрабатывается;2026-12-04",
		"acc_1;srv_3;ООО Тест;+79991112233;800,00 RUB;;ожидает оплаты;2026-12-04",
	}, "\n")
	_ = csvData

	snap, err := domain.ParseCSV(strings.NewReader(semiData), domain.CSVParseOptions{PriceUnit: domain.PriceUnitRub})
	if err != nil {
		t.Fatalf("ParseCSV failed: %v", err)
	}
	if snap.SkippedOrderRows != 2 {
		t.Fatalf("SkippedOrderRows = %d, want 2", snap.SkippedOrderRows)
	}
	if len(snap.Accounts) != 1 || len(snap.Accounts[0].Services) != 1 {
		t.Fatalf("unexpected parsed accounts/services: %+v", snap.Accounts)
	}
	acc := snap.Accounts[0]
	if acc.Phone == nil || *acc.Phone != "+79991112233" {
		t.Fatalf("Phone = %v, want +79991112233", acc.Phone)
	}
	if acc.Services[0].PriceMinor != 500_000 {
		t.Fatalf("PriceMinor = %d, want 500000", acc.Services[0].PriceMinor)
	}
	if acc.BalanceMinor == nil || *acc.BalanceMinor != 250_000 {
		t.Fatalf("BalanceMinor = %v, want 250000", acc.BalanceMinor)
	}

	// Phone value must never leak into ValidationError message.
	secretPhone := "+79995556677"
	conflictCSV := strings.Join([]string{
		"account_id;service_id;phone;price;status;expires_at",
		"acc_1;srv_1;" + secretPhone + ";1000;active;2026-12-03",
		"acc_1;srv_2;+79998889900;1000;active;2026-12-04",
	}, "\n")
	_, err = domain.ParseCSV(strings.NewReader(conflictCSV), domain.CSVParseOptions{})
	if err == nil {
		t.Fatal("expected account_field_conflict error for differing phone")
	}
	var valErr *domain.ValidationError
	if !errors.As(err, &valErr) {
		t.Fatalf("expected *ValidationError, got %T", err)
	}
	if strings.Contains(valErr.Error(), secretPhone) || strings.Contains(valErr.Errors[0].Message, secretPhone) {
		t.Fatalf("PII phone leaked into validation error: %+v", valErr)
	}
}

func TestParseSplitCSV_TwoFilesAndClientsPriority(t *testing.T) {
	servicesCSV := strings.Join([]string{
		"account_id,service_id,display_name,price,status,expires_at,auto_prolong",
		"acc_1,srv_1,Old Name,5000,active,2026-12-03,0",
		"acc_2,srv_2,,2000,active,2026-12-04,1",
	}, "\n")
	clientsCSV := strings.Join([]string{
		"account_id;display_name;email;phone;balance",
		"acc_1;Master Name;master@example.test;+79990001122;1 500,00 RUB",
	}, "\n")

	snap, err := domain.ParseSplitCSV(strings.NewReader(servicesCSV), strings.NewReader(clientsCSV), domain.CSVParseOptions{PriceUnit: domain.PriceUnitRub})
	if err != nil {
		t.Fatalf("ParseSplitCSV failed: %v", err)
	}
	if len(snap.Accounts) != 2 {
		t.Fatalf("expected 2 accounts, got %d", len(snap.Accounts))
	}
	acc1 := snap.Accounts[0]
	if acc1.DisplayName == nil || *acc1.DisplayName != "Master Name" {
		t.Fatalf("expected clients.csv display_name priority, got %v", acc1.DisplayName)
	}
	if acc1.Email == nil || *acc1.Email != "master@example.test" {
		t.Fatalf("expected merged email, got %v", acc1.Email)
	}
	if acc1.Phone == nil || *acc1.Phone != "+79990001122" {
		t.Fatalf("expected merged phone, got %v", acc1.Phone)
	}
	if acc1.BalanceMinor == nil || *acc1.BalanceMinor != 150_000 {
		t.Fatalf("expected merged balance 150000, got %v", acc1.BalanceMinor)
	}
}

func TestParseCSV_Wave1_BillmanagerCompat_Merge_Currency_AndDoS(t *testing.T) {
	t.Run("ignored order status with empty price and expires_at does not fail", func(t *testing.T) {
		csvData := strings.Join([]string{
			"account_id;service_id;pricelist;servicestatus;price;expires_at",
			"acc_1;srv_ord;VPS Order;заказана;;",
			"acc_1;srv_pend;VPS Pend;pending;;",
			"acc_1;srv_ok;VPS Active;active;1500;2026-12-10",
		}, "\n")
		snap, err := domain.ParseCSV(strings.NewReader(csvData), domain.CSVParseOptions{})
		if err != nil {
			t.Fatalf("ParseCSV failed on ignored orders with empty fields: %v", err)
		}
		if snap.SkippedOrderRows != 2 {
			t.Fatalf("SkippedOrderRows = %d, want 2", snap.SkippedOrderRows)
		}
		if len(snap.Accounts) != 1 || len(snap.Accounts[0].Services) != 1 {
			t.Fatalf("unexpected parsed accounts: %+v", snap.Accounts)
		}
		if snap.Accounts[0].Services[0].PlanName != "VPS Active" {
			t.Fatalf("expected PlanName from Pricelist, got %q", snap.Accounts[0].Services[0].PlanName)
		}
	})

	t.Run("extended payment_term normalization and negative prefixed currency", func(t *testing.T) {
		csvData := strings.Join([]string{
			"account_id;service_id;accountname;тарифный план;price;balance;status;expires_at;payment_term",
			"acc_1;srv_1;ООО Вектор;Тариф 1;1000;-$100;active;2026-12-10;ежемесячно",
			"acc_1;srv_2;ООО Вектор;Тариф 2;3000;-₽500;active;2026-12-11;3 месяца",
			"acc_2;srv_3;;Тариф 3;6000;;active;2026-12-12;6 месяцев",
			"acc_2;srv_4;;Тариф 4;12000;;active;2026-12-13;раз в год",
			"acc_3;srv_5;;Тариф 5;700;;active;2026-12-14;1 неделя",
			"acc_3;srv_6;;Тариф 6;100;;active;2026-12-15;ежедневно",
			"acc_3;srv_7;;Тариф 7;10;;active;2026-12-16;почасовой",
		}, "\n")
		// Check negative prefixed currencies independently:
		bal1, err := domain.ParseMinorUnits("-$100", domain.PriceUnitRub, true)
		if err != nil || bal1 != -10_000 {
			t.Fatalf("-$100 = (%d, %v), want (-10000, nil)", bal1, err)
		}
		bal2, err := domain.ParseMinorUnits("-₽500", domain.PriceUnitRub, true)
		if err != nil || bal2 != -50_000 {
			t.Fatalf("-₽500 = (%d, %v), want (-50000, nil)", bal2, err)
		}

		// Replace acc_1 second row balance with same value to test term parsing without conflict:
		csvData = strings.Replace(csvData, "-₽500", "-$100", 1)
		snap, err := domain.ParseCSV(strings.NewReader(csvData), domain.CSVParseOptions{})
		if err != nil {
			t.Fatalf("ParseCSV failed: %v", err)
		}
		terms := map[string]string{}
		for _, a := range snap.Accounts {
			for _, s := range a.Services {
				terms[s.ExternalID] = s.PaymentTerm
			}
		}
		wantTerms := map[string]string{
			"srv_1": domain.PaymentTermMonth,
			"srv_2": domain.PaymentTermQuarter,
			"srv_3": domain.PaymentTermHalfYear,
			"srv_4": domain.PaymentTermYear,
			"srv_5": domain.PaymentTermWeek,
			"srv_6": domain.PaymentTermDay,
			"srv_7": domain.PaymentTermHour,
		}
		for sid, want := range wantTerms {
			if terms[sid] != want {
				t.Errorf("%s payment_term = %q, want %q", sid, terms[sid], want)
			}
		}
	})

	t.Run("multiline client optional fields merge without false conflict", func(t *testing.T) {
		csvData := strings.Join([]string{
			"account_id;service_id;display_name;email;phone;balance;price;status;expires_at",
			"acc_1;srv_1;ООО Альфа;;+79990001122;;1000;active;2026-12-10",
			"acc_1;srv_2;;a@alpha.test;;2500;2000;active;2026-12-11",
		}, "\n")
		snap, err := domain.ParseCSV(strings.NewReader(csvData), domain.CSVParseOptions{})
		if err != nil {
			t.Fatalf("ParseCSV merge failed: %v", err)
		}
		acc := snap.Accounts[0]
		if acc.DisplayName == nil || *acc.DisplayName != "ООО Альфа" ||
			acc.Email == nil || *acc.Email != "a@alpha.test" ||
			acc.Phone == nil || *acc.Phone != "+79990001122" ||
			acc.BalanceMinor == nil || *acc.BalanceMinor != 250_000 {
			t.Fatalf("merged account fields mismatch: %+v", acc)
		}
	})

	t.Run("clients.csv ignores service columns and propagates CP1251", func(t *testing.T) {
		servicesCSV := "account_id,service_id,price,status,expires_at\nacc_1,srv_1,1000,active,2026-12-10\n"
		clientsUTF8 := "id;название;тариф;status;balance\nacc_1;ООО Клиент;ЛишнийТариф;active;500\n"
		clientsCP1251, err := charmap.Windows1251.NewEncoder().Bytes([]byte(clientsUTF8))
		if err != nil {
			t.Fatal(err)
		}
		snap, err := domain.ParseSplitCSV(strings.NewReader(servicesCSV), bytes.NewReader(clientsCP1251), domain.CSVParseOptions{})
		if err != nil {
			t.Fatalf("ParseSplitCSV failed: %v", err)
		}
		if !snap.DetectedCP1251 {
			t.Fatal("expected DetectedCP1251=true when clients.csv is CP1251")
		}
		if snap.Accounts[0].DisplayName == nil || *snap.Accounts[0].DisplayName != "ООО Клиент" {
			t.Fatalf("unexpected merged DisplayName: %v", snap.Accounts[0].DisplayName)
		}
	})

	t.Run("missing_column reports canonical names without PII", func(t *testing.T) {
		csvData := "account_id,СекретныйЗаголовокPII,price,status\na1,val,1000,active\n"
		_, err := domain.ParseCSV(strings.NewReader(csvData), domain.CSVParseOptions{})
		var valErr *domain.ValidationError
		if !errors.As(err, &valErr) {
			t.Fatalf("expected ValidationError, got %v", err)
		}
		msg := valErr.Error()
		if !strings.Contains(msg, "account_id") || !strings.Contains(msg, "price") || !strings.Contains(msg, "status") {
			t.Fatalf("expected recognized canonical column names in missing_column error, got: %s", msg)
		}
		if strings.Contains(msg, "СекретныйЗаголовокPII") {
			t.Fatalf("raw header leaked into error: %s", msg)
		}
	})

	t.Run("too_many_columns > 256", func(t *testing.T) {
		cols := make([]string, 257)
		for i := range cols {
			cols[i] = "col"
		}
		_, err := domain.ParseCSV(strings.NewReader(strings.Join(cols, ",")+"\n"), domain.CSVParseOptions{})
		var valErr *domain.ValidationError
		if !errors.As(err, &valErr) || len(valErr.Errors) == 0 || valErr.Errors[0].Code != "too_many_columns" {
			t.Fatalf("expected too_many_columns, got %v", err)
		}
	})

	t.Run("too_many_rows > 150000 including empty rows", func(t *testing.T) {
		var b strings.Builder
		b.WriteString("account_id,service_id,price,status,expires_at\n")
		for i := 0; i < 150001; i++ {
			b.WriteString(",,,,\n")
		}
		_, err := domain.ParseCSV(strings.NewReader(b.String()), domain.CSVParseOptions{})
		var valErr *domain.ValidationError
		if !errors.As(err, &valErr) || len(valErr.Errors) == 0 || valErr.Errors[0].Code != "too_many_rows" {
			t.Fatalf("expected too_many_rows for 150001 empty records, got %v", err)
		}
	})
}
