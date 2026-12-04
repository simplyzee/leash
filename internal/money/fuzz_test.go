/*
Copyright 2026 simplyzee.
*/

package money

import (
	"math"
	"regexp"
	"testing"
)

var cents = regexp.MustCompile(`^[0-9]{1,9}(\.[0-9]{1,2})?$`)

func FuzzParseUSD(f *testing.F) {
	for _, s := range []string{"25", "25.50", "0.01", "$3", " 7 ", "-1", "1e9", "99999999999999", "1.2345678", ""} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		m, err := ParseUSD(s)
		if err != nil {
			return
		}
		if m < 0 {
			t.Fatalf("ParseUSD(%q) = %d", s, m)
		}
		// Amounts the CRD allows survive a round trip to the cent.
		if cents.MatchString(s) {
			if back, err := ParseUSD(FormatUSD(m)); err != nil || back != m {
				t.Fatalf("%q -> %d -> %q -> %d, %v", s, m, FormatUSD(m), back, err)
			}
		}
	})
}

func FuzzPerMillionAndSum(f *testing.F) {
	f.Add(int64(1000), 3.0, int64(5))
	f.Add(int64(math.MaxInt64), 1e9, int64(math.MaxInt64))
	f.Add(int64(-5), math.NaN(), int64(-1))
	f.Add(int64(7), math.Inf(1), int64(0))
	f.Fuzz(func(t *testing.T, n int64, price float64, other int64) {
		c := PerMillion(n, price)
		if c < 0 {
			t.Fatalf("PerMillion(%d, %v) = %d", n, price, c)
		}
		s := Sum(c, other, c)
		if s < 0 || s < c || (other > 0 && s < other) {
			t.Fatalf("Sum(%d, %d, %d) = %d", c, other, c, s)
		}
	})
}
