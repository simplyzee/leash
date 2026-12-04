/*
Copyright 2026 simplyzee.
*/

// Package money handles US dollar amounts as whole micro-dollars, so sums
// don't drift.
package money

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

// Micros is an amount in millionths of a US dollar.
type Micros = int64

// ParseUSD parses a dollar amount such as "25" or "25.50".
func ParseUSD(s string) (Micros, error) {
	s = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(s), "$"))
	whole, frac, _ := strings.Cut(s, ".")
	if whole == "" || len(frac) > 6 {
		return 0, fmt.Errorf("invalid dollar amount %q", s)
	}
	w, err := strconv.ParseInt(whole, 10, 64)
	if err != nil || w < 0 || w > math.MaxInt64/1_000_000-1 {
		return 0, fmt.Errorf("invalid dollar amount %q", s)
	}
	var f int64
	if frac != "" {
		f, err = strconv.ParseInt(frac+strings.Repeat("0", 6-len(frac)), 10, 64)
		if err != nil || f < 0 {
			return 0, fmt.Errorf("invalid dollar amount %q", s)
		}
	}
	return w*1_000_000 + f, nil
}

// FormatUSD formats an amount to the cent, rounding half up: "18.42".
func FormatUSD(m Micros) string {
	cents := (m + 5_000) / 10_000
	return fmt.Sprintf("%d.%02d", cents/100, cents%100)
}

// PerMillion is the cost of n tokens at price dollars per million tokens.
func PerMillion(n int64, price float64) Micros {
	if n <= 0 || price <= 0 {
		return 0
	}
	// price $/MTok × n tok = price × n micro-dollars.
	return int64(math.Round(price * float64(n)))
}
