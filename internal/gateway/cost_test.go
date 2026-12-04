/*
Copyright 2026 simplyzee.
*/

package gateway

import (
	"net/http"
	"strings"
	"testing"
	"time"

	leashv1alpha1 "github.com/simplyzee/leash/api/v1alpha1"
	"github.com/simplyzee/leash/internal/audit"
)

func fptr(v float64) *float64 { return &v }

func TestPriceFor(t *testing.T) {
	u := &Upstream{Prices: map[string]Price{
		"claude-*":            {Input: 1},
		"claude-sonnet-*":     {Input: 3},
		"claude-sonnet-4-5":   {Input: 4},
		"claude-sonnet-4-5-*": {Input: 5},
	}}
	for model, want := range map[string]float64{
		"claude-sonnet-4-5":          4, // exact wins
		"claude-sonnet-4-5-20250929": 5, // longest glob
		"claude-sonnet-4":            3,
		"claude-haiku-4-5":           1,
	} {
		p, ok := u.PriceFor(model)
		if !ok || p.Input != want {
			t.Errorf("%s: got %v %v, want %v", model, p.Input, ok, want)
		}
	}
	if _, ok := u.PriceFor("gpt-4.1"); ok {
		t.Error("gpt-4.1 has no price")
	}
	if _, ok := (*Upstream)(nil).PriceFor("x"); ok {
		t.Error("nil upstream")
	}
}

func TestPriceCost(t *testing.T) {
	p := Price{Input: 3, Output: 15, CacheRead: fptr(0.3), CacheWrite: fptr(3.75)}
	// 1,000 uncached input ($0.003), 10,000 cache reads ($0.003), 1,000 cache
	// writes ($0.00375), 2,000 output ($0.03).
	got := p.Cost(Usage{Input: 12_000, CacheRead: 10_000, CacheWrite: 1_000, Output: 2_000})
	if want := int64(3000 + 3000 + 3750 + 30000); got != want {
		t.Fatalf("cost = %d, want %d", got, want)
	}
	// Cache prices default to the input price.
	if got := (Price{Input: 2}).Cost(Usage{Input: 1000, CacheRead: 500}); got != 2000 {
		t.Fatalf("default cache price: %d", got)
	}
}

func TestUsageCacheFields(t *testing.T) {
	u, ok := usageFromJSON([]byte(`{"usage":{"input_tokens":10,"cache_read_input_tokens":50,"cache_creation_input_tokens":20,"output_tokens":5}}`))
	if !ok || u != (Usage{Input: 80, Output: 5, CacheRead: 50, CacheWrite: 20}) {
		t.Fatalf("anthropic: %+v", u)
	}
	u, ok = usageFromJSON([]byte(`{"usage":{"prompt_tokens":100,"completion_tokens":7,"prompt_tokens_details":{"cached_tokens":60}}}`))
	if !ok || u != (Usage{Input: 100, Output: 7, CacheRead: 60}) {
		t.Fatalf("openai: %+v", u)
	}
}

func TestParseConfigPrices(t *testing.T) {
	cfg, err := ParseConfig([]byte(`
providers:
  anthropic:
    url: https://api.anthropic.com
    prices:
      "claude-sonnet-*": {input: 3, output: 15}
`), func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	if p, ok := cfg.Providers["anthropic"].PriceFor("claude-sonnet-4-5"); !ok || p.Output != 15 {
		t.Fatalf("price = %+v %v", p, ok)
	}
	for name, yaml := range map[string]string{
		"negative": "{input: -1, output: 1}",
		"bad glob": "{input: 1, output: 1}",
	} {
		key := `"claude-*"`
		if name == "bad glob" {
			key = `"claude-["`
		}
		_, err := ParseConfig([]byte("providers:\n  anthropic:\n    url: https://api.anthropic.com\n    prices:\n      "+key+": "+yaml+"\n"),
			func(string) string { return "" })
		if err == nil || !strings.Contains(err.Error(), "prices") {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func withCostBudget(budget string) func(*leashv1alpha1.AgentPolicy) {
	return func(p *leashv1alpha1.AgentPolicy) {
		p.Spec.Models.DailyTokenBudget = nil
		p.Spec.Models.DailyCostBudget = budget
	}
}

func TestCostBudgetExhausted(t *testing.T) {
	// $0.003 of input and $0.015 of output per call.
	up := newUpstream(t, "application/json", `{"usage":{"input_tokens":1000,"output_tokens":1000}}`)
	h := newHarness(t, testPolicy(withCostBudget("0.01")), up.URL, up.URL)

	resp, body := h.post(t, "/anthropic/v1/messages", `{"model":"claude-sonnet-4-5"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("first call: %d %s", resp.StatusCode, body)
	}
	deadline := time.Now().Add(2 * time.Second)
	for h.budget.Check(h.policy).Usage.CostMicros != 18_000 {
		if time.Now().After(deadline) {
			t.Fatalf("cost = %d", h.budget.Check(h.policy).Usage.CostMicros)
		}
		time.Sleep(5 * time.Millisecond)
	}

	resp, body = h.post(t, "/anthropic/v1/messages", `{"model":"claude-sonnet-4-5"}`)
	if resp.StatusCode != http.StatusTooManyRequests || !strings.Contains(body, "daily cost budget of $0.01 spent") {
		t.Fatalf("second call: %d %s", resp.StatusCode, body)
	}
	if up.calls() != 1 {
		t.Fatalf("upstream calls = %d", up.calls())
	}
	var audited int64
	for _, e := range h.audit.all() {
		if e.Action == audit.ActionModelUsage {
			audited += e.CostMicros
		}
	}
	if audited != 18_000 {
		t.Fatalf("audited cost = %d", audited)
	}
}

func TestUnpricedModelUnderCostBudget(t *testing.T) {
	up := newUpstream(t, "application/json", `{"usage":{"prompt_tokens":1,"completion_tokens":1}}`)

	// gpt-4.1-mini is allowed, but the openai provider has no prices.
	h := newHarness(t, testPolicy(withCostBudget("5")), up.URL, up.URL)
	resp, body := h.post(t, "/openai/v1/chat/completions", `{"model":"gpt-4.1-mini"}`)
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(body, `"gpt-4.1-mini" has no price`) {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	if up.calls() != 0 {
		t.Fatal("unpriced call reached upstream")
	}

	// Without a cost budget it goes through, uncosted.
	h = newHarness(t, testPolicy(nil), up.URL, up.URL)
	if resp, body := h.post(t, "/openai/v1/chat/completions", `{"model":"gpt-4.1-mini"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
}

func TestMergeUsageCost(t *testing.T) {
	limit := int64(1_000_000)
	stored := leashv1alpha1.TokenUsage{Day: "2026-12-04", CostMicros: 990_000}
	u := MergeUsage(&stored, leashv1alpha1.TokenUsage{Day: "2026-12-04", CostMicros: 20_000}, Limits{CostMicros: &limit})
	if u.CostMicros != 1_010_000 || u.Cost != "1.01" || !u.Exhausted {
		t.Fatalf("%+v", u)
	}
}

func TestLimitsOf(t *testing.T) {
	l := limitsOf(testPolicy(withCostBudget("25.50")))
	if l.Tokens != nil || l.CostMicros == nil || *l.CostMicros != 25_500_000 {
		t.Fatalf("%+v", l)
	}
	if l := limitsOf(testPolicy(nil)); l.CostMicros != nil || l.Tokens == nil {
		t.Fatalf("%+v", l)
	}
}
