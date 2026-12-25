package domain

import (
	"bytes"
	"testing"

	"golang.org/x/text/encoding/charmap"
)

func validServiceStatus(status string) bool {
	switch status {
	case ServiceStatusActive, ServiceStatusSuspended, ServiceStatusCancelled, ServiceStatusDeleted:
		return true
	default:
		return false
	}
}

func validPaymentTerm(term string) bool {
	switch term {
	case PaymentTermHour, PaymentTermDay, PaymentTermWeek, PaymentTermMonth,
		PaymentTermQuarter, PaymentTermHalfYear, PaymentTermYear, PaymentTermOther:
		return true
	default:
		return false
	}
}

func FuzzParseCSV(f *testing.F) {
	seeds := [][]byte{
		// Standard comma-delimited UTF-8 CSV
		[]byte("account_id,service_id,price,status,expires_at,plan_name,payment_term,balance,auto_prolong,display_name\n" +
			"acc_1,srv_1,1500.00,active,2026-12-31,VPS Pro,1 месяц,500.00,true,Тестовый Клиент 1\n"),

		// UTF-8 BOM + semicolon + Cyrillic headers + quoted fields + comma decimal
		append([]byte{0xEF, 0xBB, 0xBF}, []byte("клиент_id;услуга_id;цена;статус;оплачено_до;тариф;период;баланс;автопродление;имя\n"+
			"\"acc_2\";\"srv_2\";\"1\u00A0200,50\";активна;2026-12-15;\"Тариф; Базовый, 1\";3 месяца;-100,00;нет;\"ООО \"\"Пример\"\"\"\n")...),

		// BILLmanager-style headers with order row and multiple terms
		[]byte("id,account_id,pricelist,cost,period,status,expiredate,opendate,autoprolong,balance,name\n" +
			"srv_10,acc_10,Shared SSD,499.00,1 год,2,2027-01-15,2025-01-15,on,1000,Host One\n" +
			"srv_11,acc_10,Order Row,100.00,1 месяц,1,2027-01-15,2026-01-15,off,1000,Host One\n"),

		// Empty / whitespace / blank lines
		[]byte(""),
		[]byte("\r\n   \n\t\n"),

		// Negative price (must be rejected cleanly without panic)
		[]byte("account_id,service_id,price,status,expires_at\nacc_neg,srv_neg,-50.00,active,2026-12-31\n"),

		// Malformed quotes and missing columns
		[]byte("account_id;service_id;price\n\"unterminated;srv_q;100\n"),
		[]byte("account_id,service_id\nacc_only,srv_only\n"),
	}

	// CP1251 encoded CSV with Cyrillic headers and terms
	cp1251Source := "клиент_id;услуга_id;цена;статус;оплачено_до;тариф;период;имя\n" +
		"acc_cp1;srv_cp1;990,00;активна;31.12.2026;Виртуальный хостинг;1 месяц;Клиент Кириллица\n" +
		"acc_cp2;srv_cp2;2990,00;приостановлена;15.12.2026;Выделенный сервер;3 месяца;Второй Клиент\n"
	if cp1251Bytes, err := charmap.Windows1251.NewEncoder().Bytes([]byte(cp1251Source)); err == nil {
		seeds = append(seeds, cp1251Bytes)
	}

	for _, seed := range seeds {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		snap, err := ParseCSV(bytes.NewReader(data), CSVParseOptions{})
		if err != nil {
			_ = err.Error()
			if snap != nil {
				t.Fatalf("expected nil snapshot when ParseCSV returns error %v", err)
			}
			return
		}
		if snap == nil {
			t.Fatal("ParseCSV returned nil snapshot with nil error")
		}
		if len(snap.Accounts) == 0 {
			t.Fatal("ParseCSV succeeded with 0 accounts")
		}
		if len(snap.ServicesByID) == 0 {
			t.Fatal("ParseCSV succeeded with 0 services")
		}
		if snap.RowCount <= 0 {
			t.Fatalf("ParseCSV succeeded with non-positive RowCount=%d", snap.RowCount)
		}
		if snap.Delimiter != ',' && snap.Delimiter != ';' {
			t.Fatalf("unexpected delimiter %q", snap.Delimiter)
		}

		seenSvc := 0
		for _, acc := range snap.Accounts {
			if acc.ExternalID == "" {
				t.Fatal("account has empty ExternalID")
			}
			if acc.Currency == "" {
				t.Fatalf("account %q has empty Currency", acc.ExternalID)
			}
			if len(acc.Services) == 0 {
				t.Fatalf("account %q has 0 services", acc.ExternalID)
			}
			if acc.DisplayName != nil {
				_ = *acc.DisplayName
			}
			if acc.Email != nil {
				_ = *acc.Email
			}
			if acc.Phone != nil {
				_ = *acc.Phone
			}
			if acc.BalanceMinor != nil {
				_ = *acc.BalanceMinor
			}

			for _, svc := range acc.Services {
				seenSvc++
				if svc.ExternalID == "" {
					t.Fatalf("account %q has service with empty ExternalID", acc.ExternalID)
				}
				if svc.AccountExternalID != acc.ExternalID {
					t.Fatalf("service %q AccountExternalID=%q != account %q", svc.ExternalID, svc.AccountExternalID, acc.ExternalID)
				}
				if svc.PriceMinor < 0 {
					t.Fatalf("service %q has negative PriceMinor=%d", svc.ExternalID, svc.PriceMinor)
				}
				if svc.ExpiresAt.IsZero() {
					t.Fatalf("service %q has zero ExpiresAt", svc.ExternalID)
				}
				if !validServiceStatus(svc.Status) {
					t.Fatalf("service %q has invalid Status=%q", svc.ExternalID, svc.Status)
				}
				if !validPaymentTerm(svc.PaymentTerm) {
					t.Fatalf("service %q has invalid PaymentTerm=%q", svc.ExternalID, svc.PaymentTerm)
				}
				if svc.CreatedAt != nil {
					_ = svc.CreatedAt.UTC()
				}
				if svc.AutoProlong != nil {
					_ = *svc.AutoProlong
				}
				mapped, ok := snap.ServicesByID[svc.ExternalID]
				if !ok {
					t.Fatalf("service %q missing from ServicesByID", svc.ExternalID)
				}
				if mapped.AccountExternalID != acc.ExternalID || mapped.PriceMinor != svc.PriceMinor {
					t.Fatalf("ServicesByID mismatch for %q", svc.ExternalID)
				}
			}
		}

		if seenSvc != len(snap.ServicesByID) {
			t.Fatalf("account services count %d != ServicesByID count %d", seenSvc, len(snap.ServicesByID))
		}
	})
}

func FuzzNormalizePaymentTerm(f *testing.F) {
	seeds := []string{
		"",
		"   ",
		"\u00A0",
		"hour",
		"day",
		"week",
		"month",
		"quarter",
		"half_year",
		"year",
		"other",
		"1 месяц",
		"3 месяца",
		"6 месяцев",
		"12 месяцев",
		"1 год",
		"месяц",
		"КВАРТАЛ",
		"полугодие",
		"ежеквартально",
		"почасовой",
		"30 дней",
		"7 дней",
		"1 день",
		"1 час",
		"другое",
		"неизвестно",
		"  1\u00A0месяц  ",
		"\xff\xfe",
	}

	for _, seed := range seeds {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, raw string) {
		got := normalizePaymentTerm(raw)
		if !validPaymentTerm(got) {
			t.Fatalf("normalizePaymentTerm(%q) returned invalid term %q", raw, got)
		}
		again := normalizePaymentTerm(got)
		if again != got {
			t.Fatalf("normalizePaymentTerm not idempotent: f(%q)=%q, f(%q)=%q", raw, got, got, again)
		}
	})
}
