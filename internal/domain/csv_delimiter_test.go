package domain

import "testing"

func TestDetectDelimiter_EdgeCasesAndZeroAllocs(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want rune
	}{
		{"comma", "account_id,service_id,price\n1,2,3\n", ','},
		{"semicolon", "account_id;service_id;price\n1;2;3\n", ';'},
		{"leading blank lines", "\n  \n\t\naccount_id;service_id;price\n", ';'},
		{"quoted semicolons with comma delim", `"a;b;c",service_id,price`, ','},
		{"quoted commas with semicolon delim", `"a,b,c";service_id;price`, ';'},
		{"no trailing newline", "a;b;c", ';'},
		{"empty input", "   \n\n", ','},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := detectDelimiter([]byte(tc.raw)); got != tc.want {
				t.Fatalf("detectDelimiter(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}

	payload := []byte("\n\naccount_id;service_id;price;expires_at;status\n" + "1;2;3;2026-12-10;active\n")
	allocs := testing.AllocsPerRun(100, func() {
		if got := detectDelimiter(payload); got != ';' {
			t.Fatalf("unexpected delimiter %q", got)
		}
	})
	if allocs != 0 {
		t.Fatalf("detectDelimiter allocated %.1f times per run, want 0", allocs)
	}
}
