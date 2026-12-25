package anonymize_test

import (
	"bytes"
	"context"
	"encoding/csv"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/text/encoding/charmap"

	"norisk/internal/anonymize"
	"norisk/internal/backtest"
	"norisk/internal/domain"
)

func TestLoadOrInitSalt(t *testing.T) {
	t.Run("missing without init fails", func(t *testing.T) {
		saltPath := filepath.Join(t.TempDir(), "missing.salt")
		if _, _, err := anonymize.LoadOrInitSalt(saltPath, false); err == nil {
			t.Fatal("expected error when salt file is missing and init=false")
		}
		if _, err := os.Stat(saltPath); !os.IsNotExist(err) {
			t.Fatalf("salt file should not have been created")
		}
	})

	t.Run("init creates 32-byte salt with 0600 permissions", func(t *testing.T) {
		saltPath := filepath.Join(t.TempDir(), "sub", "norisk.salt")
		salt1, initialized, err := anonymize.LoadOrInitSalt(saltPath, true)
		if err != nil {
			t.Fatalf("LoadOrInitSalt init=true: %v", err)
		}
		if !initialized {
			t.Fatal("expected initialized=true on first creation")
		}
		if len(salt1) != anonymize.DefaultSaltBytes {
			t.Fatalf("salt len = %d, want %d", len(salt1), anonymize.DefaultSaltBytes)
		}
		info, err := os.Stat(saltPath)
		if err != nil {
			t.Fatalf("stat salt file: %v", err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("salt file perm = %o, want 0600", perm)
		}

		// Subsequent call loads the exact same salt.
		salt2, initialized2, err := anonymize.LoadOrInitSalt(saltPath, false)
		if err != nil {
			t.Fatalf("LoadOrInitSalt reload: %v", err)
		}
		if initialized2 {
			t.Fatal("expected initialized=false on reload")
		}
		if !bytes.Equal(salt1, salt2) {
			t.Fatal("reloaded salt differs from initialized salt")
		}
	})

	t.Run("rejects short salt even with init", func(t *testing.T) {
		saltPath := filepath.Join(t.TempDir(), "short.salt")
		if err := os.WriteFile(saltPath, []byte("short-salt"), 0o600); err != nil {
			t.Fatalf("write short salt: %v", err)
		}
		if _, _, err := anonymize.LoadOrInitSalt(saltPath, true); err == nil {
			t.Fatal("expected error for salt < 16 bytes")
		}
	})

	t.Run("rejects overly permissive existing salt file", func(t *testing.T) {
		saltPath := filepath.Join(t.TempDir(), "world.salt")
		if err := os.WriteFile(saltPath, []byte("0123456789abcdef0123456789abcdef"), 0o600); err != nil {
			t.Fatalf("write salt: %v", err)
		}
		if err := os.Chmod(saltPath, 0o644); err != nil {
			t.Fatalf("chmod salt: %v", err)
		}
		_, _, err := anonymize.LoadOrInitSalt(saltPath, false)
		if err == nil {
			t.Fatal("expected error for 0644 salt file")
		}
		if !strings.Contains(err.Error(), "chmod 600") {
			t.Fatalf("expected error to suggest chmod 600, got: %v", err)
		}
	})
}

func TestSanitizeCSVCell(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"VPS Pro", "VPS Pro"},
		{"=CMD|'/C calc'!A0", "'=CMD|'/C calc'!A0"},
		{"+SUM(1,2)", "'+SUM(1,2)"},
		{"-10% discount", "'-10% discount"},
		{"@mention", "'@mention"},
		{"\t=1+1", "'\t=1+1"},
		{"\r=1+1", "'\r=1+1"},
		{"\n=1+1", "'\n=1+1"},
		{"\u00A0=1+1", "'\u00A0=1+1"},
		{"  =1+1", "'  =1+1"},
		{" \n+1", "' \n+1"},
	}
	for _, tc := range cases {
		if got := anonymize.SanitizeCSVCell(tc.in); got != tc.want {
			t.Errorf("SanitizeCSVCell(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	// Numeric money formatting preserves negative numbers untouched.
	if got := anonymize.FormatMoney(-35000, domain.PriceUnitRub); got != "-350.00" {
		t.Fatalf("FormatMoney(-35000, rub) = %q, want -350.00", got)
	}
	if got := anonymize.FormatMoney(-5, domain.PriceUnitRub); got != "-0.05" {
		t.Fatalf("FormatMoney(-5, rub) = %q, want -0.05", got)
	}
}

func TestCheckCellPII(t *testing.T) {
	leaks := []string{
		"admin@hosting.ru",
		"VPS it@severlog.example.test",
		"+7 (900) 000-00-01",
		"89001234567",
		"8-900-123-45-67",
		"(495) 123-45-67",
		"support 123-45-67",
		"тариф 9001234567",
	}
	for _, cell := range leaks {
		if _, leaked := anonymize.CheckCellPII(cell); !leaked {
			t.Errorf("CheckCellPII(%q) = false, want true", cell)
		}
	}

	safe := []string{
		"",
		"acc_0123456789abcdef0123456789abcdef",
		"srv_fedcba9876543210fedcba9876543210",
		"plan_1a2b3c4d",
		"2026-12-03T00:00:00Z",
		"25000.00",
		"-350.00",
		"100000000.00",
		"VPS HighLoad 2026",
	}
	for _, cell := range safe {
		if kind, leaked := anonymize.CheckCellPII(cell); leaked {
			t.Errorf("CheckCellPII(%q) false positive (%s)", cell, kind)
		}
	}
}

func TestAnonymizeAllowlistAndFormulas(t *testing.T) {
	dir := t.TempDir()
	inPath := filepath.Join(dir, "in.csv")
	outPath := filepath.Join(dir, "out.csv")
	saltPath := filepath.Join(dir, "salt.bin")

	csvContent := strings.Join([]string{
		"account_id,service_id,display_name,email,phone,passport,inn,balance,plan_name,price,payment_term,status,created_at,expires_at,auto_prolong",
		"cust_1,srv_1,Иван Петров,ivan@example.ru,+7 (999) 111-22-33,4500 123456,7701234567,-350.00,Тариф ivan.ru,990.00,month,active,2025-01-10,2026-12-05,false",
		"cust_2,srv_2,ООО Ромашка,romashka@example.ru,89992223344,4500 654321,7707654321,1500.00,=SUM(A1;B1),2400.00,quarter,suspended,,2026-12-02,",
	}, "\n") + "\n"
	if err := os.WriteFile(inPath, []byte(csvContent), 0o600); err != nil {
		t.Fatalf("write input: %v", err)
	}

	res, err := anonymize.Run(anonymize.Options{
		InPath:   inPath,
		OutPath:  outPath,
		SaltFile: saltPath,
		InitSalt: true,
	})
	if err != nil {
		t.Fatalf("anonymize.Run: %v", err)
	}
	if res.AccountsCount != 2 || res.ServicesCount != 2 {
		t.Fatalf("unexpected counts: %+v", res)
	}

	outBytes, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("read out: %v", err)
	}
	outText := string(outBytes)
	for _, secret := range []string{"cust_1", "srv_1", "Иван", "Петров", "Ромашка", "ivan@example.ru", "999", "4500 123456", "7701234567", "ivan.ru", "SUM(A1", "passport", "inn", "display_name", "email", "phone"} {
		if strings.Contains(outText, secret) {
			t.Fatalf("output leaked %q:\n%s", secret, outText)
		}
	}

	r := csv.NewReader(bytes.NewReader(outBytes))
	records, err := r.ReadAll()
	if err != nil {
		t.Fatalf("parse output CSV: %v", err)
	}
	if len(records) != 3 {
		t.Fatalf("got %d rows, want 3", len(records))
	}
	if !slices.Equal(records[0], anonymize.OutputHeaders) {
		t.Fatalf("header = %v, want %v", records[0], anonymize.OutputHeaders)
	}
	// Negative balance preserved as valid number.
	if records[1][7] != "-350.00" {
		t.Fatalf("row 1 balance = %q, want -350.00", records[1][7])
	}
	// plan_name replaced with deterministic plan_<hash8>.
	if !strings.HasPrefix(records[1][9], "plan_") || len(records[1][9]) != len("plan_")+8 {
		t.Fatalf("row 1 plan_name = %q, want plan_<8hex>", records[1][9])
	}

	// Verify keep-plan-name=true sanitizes formula trigger without altering negative balance.
	outKeepPath := filepath.Join(dir, "out_keep.csv")
	if _, err := anonymize.Run(anonymize.Options{
		InPath:       inPath,
		OutPath:      outKeepPath,
		SaltFile:     saltPath,
		KeepPlanName: true,
	}); err != nil {
		t.Fatalf("anonymize.Run keep-plan-name=true: %v", err)
	}
	keepBytes, err := os.ReadFile(outKeepPath)
	if err != nil {
		t.Fatalf("read out_keep: %v", err)
	}
	keepRecords, err := csv.NewReader(bytes.NewReader(keepBytes)).ReadAll()
	if err != nil {
		t.Fatalf("parse out_keep: %v", err)
	}
	if keepRecords[2][9] != "'=SUM(A1;B1)" {
		t.Fatalf("formula plan_name = %q, want sanitized quote prefix", keepRecords[2][9])
	}
}

func TestAnonymizeRejectsLeakedPIIInPlanNameAndLeavesNoDirtyFile(t *testing.T) {
	cases := []struct {
		name     string
		planName string
		wantKind string
	}{
		{name: "email_in_plan_name", planName: "VPS owner@clientdomain.ru", wantKind: "email"},
		{name: "phone_plus7_in_plan_name", planName: "VPS +7 (900) 123-45-67", wantKind: "phone"},
		{name: "phone_8_in_plan_name", planName: "Тариф 89001234567", wantKind: "phone"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			inPath := filepath.Join(dir, "in.csv")
			outPath := filepath.Join(dir, "out.csv")
			saltPath := filepath.Join(dir, "salt.bin")

			csvContent := "account_id,service_id,price,status,expires_at,plan_name\n" +
				"a1,s1,1000.00,active,2026-12-10," + tc.planName + "\n"
			if err := os.WriteFile(inPath, []byte(csvContent), 0o600); err != nil {
				t.Fatalf("write input: %v", err)
			}

			_, err := anonymize.Run(anonymize.Options{
				InPath:       inPath,
				OutPath:      outPath,
				SaltFile:     saltPath,
				InitSalt:     true,
				KeepPlanName: true,
			})
			if err == nil {
				t.Fatalf("expected post-scan error for %q, got nil", tc.planName)
			}
			if !strings.Contains(err.Error(), tc.wantKind) {
				t.Fatalf("expected error to mention %q, got: %v", tc.wantKind, err)
			}
			// Error message must NOT leak raw PII value.
			if strings.Contains(err.Error(), tc.planName) {
				t.Fatalf("error leaked raw plan_name PII: %v", err)
			}
			// Output file must NOT exist on disk.
			if _, statErr := os.Stat(outPath); !os.IsNotExist(statErr) {
				t.Fatalf("dirty output file exists at %s", outPath)
			}
			// No temporary files should remain in dir.
			entries, readDirErr := os.ReadDir(dir)
			if readDirErr != nil {
				t.Fatalf("ReadDir: %v", readDirErr)
			}
			for _, e := range entries {
				if strings.HasPrefix(e.Name(), ".norisk-anonymize-") {
					t.Fatalf("leftover temp file found: %s", e.Name())
				}
			}
		})
	}
}

func TestAnonymizeWindows1251SemicolonAndSplitClients(t *testing.T) {
	dir := t.TempDir()
	servicesPath := filepath.Join(dir, "services_cp1251.csv")
	clientsPath := filepath.Join(dir, "clients_cp1251.csv")
	outPath := filepath.Join(dir, "anon.csv")
	saltPath := filepath.Join(dir, "salt.bin")

	servicesUTF8 := strings.Join([]string{
		"ID клиента;ID услуги;Тариф;Цена;Период;Статус;Дата окончания;Автопродление",
		"cli_100;srv_200;Облако Про;1200,50;месяц;активна;05.12.2026;да",
		"cli_101;srv_201;VPS Старт;500,00;месяц;остановлена;02.12.2026;нет",
	}, "\r\n") + "\r\n"

	clientsUTF8 := strings.Join([]string{
		"Код клиента;ФИО;Почта;Телефон;Баланс",
		"cli_100;ООО Тест;test@test.example.test;+7 900 111 22 33;-250,00",
		"cli_101;ИП Сидоров А.А.;sidorov@example.test;89004445566;1000,00",
	}, "\r\n") + "\r\n"

	enc := charmap.Windows1251.NewEncoder()
	servicesCP1251, err := enc.Bytes([]byte(servicesUTF8))
	if err != nil {
		t.Fatalf("encode services CP1251: %v", err)
	}
	clientsCP1251, err := enc.Bytes([]byte(clientsUTF8))
	if err != nil {
		t.Fatalf("encode clients CP1251: %v", err)
	}

	if err := os.WriteFile(servicesPath, servicesCP1251, 0o600); err != nil {
		t.Fatalf("write services: %v", err)
	}
	if err := os.WriteFile(clientsPath, clientsCP1251, 0o600); err != nil {
		t.Fatalf("write clients: %v", err)
	}

	res, err := anonymize.Run(anonymize.Options{
		InPath:      servicesPath,
		ClientsPath: clientsPath,
		OutPath:     outPath,
		SaltFile:    saltPath,
		InitSalt:    true,
	})
	if err != nil {
		t.Fatalf("anonymize.Run split CP1251: %v", err)
	}
	if !res.DetectedCP1251 {
		t.Fatal("expected DetectedCP1251=true")
	}
	if res.AccountsCount != 2 || res.ServicesCount != 2 {
		t.Fatalf("unexpected counts: %+v", res)
	}

	outBytes, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("read anon.csv: %v", err)
	}
	outText := string(outBytes)
	for _, pii := range []string{"ООО Тест", "Сидоров", "test@test.example.test", "sidorov@example.test", "900", "cli_100", "srv_200", "Облако Про"} {
		if strings.Contains(outText, pii) {
			t.Fatalf("output leaked %q:\n%s", pii, outText)
		}
	}

	// Verify output parses cleanly via domain.ParseCSV with merged negative balance from clients.csv.
	snap, err := domain.ParseCSV(bytes.NewReader(outBytes), domain.CSVParseOptions{PriceUnit: domain.PriceUnitRub})
	if err != nil {
		t.Fatalf("domain.ParseCSV on anonymized output: %v", err)
	}
	if len(snap.Accounts) != 2 {
		t.Fatalf("parsed accounts = %d, want 2", len(snap.Accounts))
	}
	if snap.Accounts[0].DisplayName != nil || snap.Accounts[0].Email != nil || snap.Accounts[0].Phone != nil {
		t.Fatalf("expected nil PII fields in parsed anonymized account: %+v", snap.Accounts[0])
	}

	// Find account with -250.00 balance merged from clients.csv.
	foundNegBalance := false
	for _, acc := range snap.Accounts {
		if acc.BalanceMinor != nil && *acc.BalanceMinor == -25000 {
			foundNegBalance = true
		}
	}
	if !foundNegBalance {
		t.Fatal("expected merged negative balance -25000 from clients.csv to survive anonymization")
	}
}

func TestAnonymizeDemoSnapshotsPreservesBacktestMetricsExactly(t *testing.T) {
	ctx := context.Background()
	demo1 := filepath.Join("..", "..", "web", "demo", "snapshot_1.csv")
	demo2 := filepath.Join("..", "..", "web", "demo", "snapshot_2.csv")

	dir := t.TempDir()
	saltPath := filepath.Join(dir, "demo.salt")
	anon1 := filepath.Join(dir, "anon_1.csv")
	anon2 := filepath.Join(dir, "anon_2.csv")

	res1, err := anonymize.Run(anonymize.Options{
		InPath:   demo1,
		OutPath:  anon1,
		SaltFile: saltPath,
		InitSalt: true,
	})
	if err != nil {
		t.Fatalf("anonymize demo1: %v", err)
	}
	if !res1.SaltInitialized {
		t.Fatal("expected SaltInitialized=true for first snapshot")
	}

	res2, err := anonymize.Run(anonymize.Options{
		InPath:   demo2,
		OutPath:  anon2,
		SaltFile: saltPath,
	})
	if err != nil {
		t.Fatalf("anonymize demo2: %v", err)
	}
	if res2.SaltInitialized {
		t.Fatal("expected SaltInitialized=false when reusing existing salt")
	}

	// Ensure 0 leaks of names/emails/phones/original IDs in both anonymized CSVs.
	for _, p := range []string{anon1, anon2} {
		raw, rErr := os.ReadFile(p)
		if rErr != nil {
			t.Fatalf("read %s: %v", p, rErr)
		}
		text := string(raw)
		for _, forbidden := range []string{"@", "example.test", "+7", "ООО", "ИП ", "АО ", "Студия", "СеверЛогистик", "Соколов", "demo_", "ds_", "Dedicated Xeon"} {
			if strings.Contains(text, forbidden) {
				t.Fatalf("anonymized file %s contains forbidden token %q", p, forbidden)
			}
		}
	}

	asOf1 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	asOf2 := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)

	for _, preset := range []domain.ScoringPreset{
		domain.PresetBalanced,
		domain.PresetMoney,
		domain.PresetUrgency,
		domain.PresetStatus,
	} {
		origRes, err := backtest.Run(ctx, backtest.Options{
			Snapshots: []backtest.SnapshotSpec{
				{Path: demo1, AsOf: asOf1},
				{Path: demo2, AsOf: asOf2},
			},
			PriceUnit:     domain.PriceUnitRub,
			ScoringPreset: preset,
		})
		if err != nil {
			t.Fatalf("backtest original (%s): %v", preset, err)
		}

		anonRes, err := backtest.Run(ctx, backtest.Options{
			Snapshots: []backtest.SnapshotSpec{
				{Path: anon1, AsOf: asOf1},
				{Path: anon2, AsOf: asOf2},
			},
			PriceUnit:     domain.PriceUnitRub,
			ScoringPreset: preset,
		})
		if err != nil {
			t.Fatalf("backtest anonymized (%s): %v", preset, err)
		}

		if anonRes.EventsTotal != origRes.EventsTotal ||
			anonRes.RenewedTotal != origRes.RenewedTotal ||
			anonRes.ChurnedTotal != origRes.ChurnedTotal ||
			anonRes.MixedTotal != origRes.MixedTotal ||
			anonRes.ServiceEventsTotal != origRes.ServiceEventsTotal {
			t.Fatalf("[%s] outcome counts mismatch: anon=%+v orig=%+v", preset, anonRes, origRes)
		}
		if anonRes.All != origRes.All && !liftMetricsEqual(anonRes.All, origRes.All) {
			t.Fatalf("[%s] All metrics mismatch: anon=%+v orig=%+v", preset, anonRes.All, origRes.All)
		}
		if !liftMetricsEqual(anonRes.ActiveOnly, origRes.ActiveOnly) {
			t.Fatalf("[%s] ActiveOnly metrics mismatch: anon=%+v orig=%+v", preset, anonRes.ActiveOnly, origRes.ActiveOnly)
		}
		if !floatPtrEqual(anonRes.RevenueLift, origRes.RevenueLift) {
			t.Fatalf("[%s] RevenueLift mismatch: anon=%v orig=%v", preset, anonRes.RevenueLift, origRes.RevenueLift)
		}
		if anonRes.HighChurnedMRRShare != origRes.HighChurnedMRRShare ||
			anonRes.TotalMRR != origRes.TotalMRR ||
			anonRes.HighMRR != origRes.HighMRR ||
			anonRes.TotalChurnedMRR != origRes.TotalChurnedMRR ||
			anonRes.HighChurnedMRR != origRes.HighChurnedMRR {
			t.Fatalf("[%s] MRR mismatch: anon=(%v,%d,%d,%d,%d) orig=(%v,%d,%d,%d,%d)",
				preset,
				anonRes.HighChurnedMRRShare, anonRes.TotalMRR, anonRes.HighMRR, anonRes.TotalChurnedMRR, anonRes.HighChurnedMRR,
				origRes.HighChurnedMRRShare, origRes.TotalMRR, origRes.HighMRR, origRes.TotalChurnedMRR, origRes.HighChurnedMRR)
		}
	}
}

func liftMetricsEqual(a, b backtest.LiftMetrics) bool {
	return a.AccountsResolved == b.AccountsResolved &&
		a.AccountsRenewed == b.AccountsRenewed &&
		a.AccountsChurned == b.AccountsChurned &&
		a.AccountsMixed == b.AccountsMixed &&
		a.HighAccounts == b.HighAccounts &&
		a.HighChurned == b.HighChurned &&
		a.BaseChurnRate == b.BaseChurnRate &&
		a.HighChurnRate == b.HighChurnRate &&
		a.QueueShare == b.QueueShare &&
		a.ChurnRecall == b.ChurnRecall &&
		floatPtrEqual(a.Lift, b.Lift)
}

func floatPtrEqual(a, b *float64) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func TestRunRejectsInputOverwrite(t *testing.T) {
	dir := t.TempDir()
	inPath := filepath.Join(dir, "in.csv")
	clientsPath := filepath.Join(dir, "clients.csv")
	saltPath := filepath.Join(dir, "salt.bin")

	const inContent = "account_id,service_id,price,status,expires_at\na1,s1,100.00,active,2026-12-10\n"
	const clientsContent = "account_id,balance\na1,500.00\n"
	if err := os.WriteFile(inPath, []byte(inContent), 0o600); err != nil {
		t.Fatalf("write in.csv: %v", err)
	}
	if err := os.WriteFile(clientsPath, []byte(clientsContent), 0o600); err != nil {
		t.Fatalf("write clients.csv: %v", err)
	}

	// Same path via non-canonical relative segment should be rejected.
	sameAsIn := filepath.Join(dir, ".", "in.csv")
	if _, err := anonymize.Run(anonymize.Options{
		InPath:   inPath,
		OutPath:  sameAsIn,
		SaltFile: saltPath,
		InitSalt: true,
	}); err == nil {
		t.Fatal("expected error when --out overwrites --in")
	}
	if got, err := os.ReadFile(inPath); err != nil || string(got) != inContent {
		t.Fatalf("in.csv was modified or unreadable: err=%v", err)
	}

	// --out matching --clients must also be rejected.
	if _, err := anonymize.Run(anonymize.Options{
		InPath:      inPath,
		ClientsPath: clientsPath,
		OutPath:     filepath.Join(dir, ".", "clients.csv"),
		SaltFile:    saltPath,
		InitSalt:    true,
	}); err == nil {
		t.Fatal("expected error when --out overwrites --clients")
	}
	if got, err := os.ReadFile(clientsPath); err != nil || string(got) != clientsContent {
		t.Fatalf("clients.csv was modified or unreadable: err=%v", err)
	}
}
