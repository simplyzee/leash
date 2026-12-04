/*
Copyright 2026 simplyzee.
*/

package money

import "testing"

func TestParseAndFormat(t *testing.T) {
	for in, want := range map[string]Micros{"25": 25_000_000, "25.5": 25_500_000, "0.01": 10_000, "$3.75": 3_750_000, "0": 0} {
		got, err := ParseUSD(in)
		if err != nil || got != want {
			t.Errorf("ParseUSD(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "-1", "abc", "1.2345678", ".5"} {
		if _, err := ParseUSD(bad); err == nil {
			t.Errorf("ParseUSD(%q): want an error", bad)
		}
	}
	for m, want := range map[Micros]string{0: "0.00", 18_424_999: "18.42", 18_425_000: "18.43", 25_000_000: "25.00", 4_999: "0.00", 5_000: "0.01"} {
		if got := FormatUSD(m); got != want {
			t.Errorf("FormatUSD(%d) = %q, want %q", m, got, want)
		}
	}
}

func TestPerMillion(t *testing.T) {
	// 1,000 tokens at $3 per million is $0.003.
	if got := PerMillion(1000, 3); got != 3000 {
		t.Fatalf("got %d", got)
	}
	if got := PerMillion(1_000_000, 0.3); got != 300_000 {
		t.Fatalf("got %d", got)
	}
	if PerMillion(0, 3) != 0 || PerMillion(10, 0) != 0 {
		t.Fatal("zero")
	}
}
