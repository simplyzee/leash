/*
Copyright 2026 simplyzee.
*/

package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	leashv1alpha1 "github.com/simplyzee/leash/api/v1alpha1"
	"github.com/simplyzee/leash/internal/money"
)

// UsageStore persists a policy's daily usage, shared by every gateway replica.
type UsageStore interface {
	// Add adds delta (counts for delta.Day) to the stored usage and returns
	// what is stored afterwards. A stored day older than delta.Day is replaced;
	// a newer one is left alone. limits set Exhausted.
	Add(ctx context.Context, policy types.NamespacedName, delta leashv1alpha1.TokenUsage, limits Limits) (leashv1alpha1.TokenUsage, error)
}

// Limits are a policy's daily budgets; nil means none.
type Limits struct {
	Tokens     *int64
	CostMicros *int64
}

// limitsOf reads a policy's budgets. A cost budget that doesn't parse (the
// CRD's validation stops that) counts as none.
func limitsOf(p *leashv1alpha1.AgentPolicy) Limits {
	var l Limits
	if m := p.Spec.Models; m != nil {
		l.Tokens = m.DailyTokenBudget
		if m.DailyCostBudget != "" {
			if c, err := money.ParseUSD(m.DailyCostBudget); err == nil {
				l.CostMicros = &c
			}
		}
	}
	return l
}

func (l Limits) tokensSpent(u leashv1alpha1.TokenUsage) bool {
	return l.Tokens != nil && u.TotalTokens >= *l.Tokens
}

func (l Limits) costSpent(u leashv1alpha1.TokenUsage) bool {
	return l.CostMicros != nil && u.CostMicros >= *l.CostMicros
}

// finish fills in the fields worked out from the counts.
func (l Limits) finish(u *leashv1alpha1.TokenUsage) {
	u.TotalTokens = money.Sum(u.InputTokens, u.OutputTokens)
	u.Cost = ""
	if u.CostMicros > 0 {
		u.Cost = money.FormatUSD(u.CostMicros)
	}
	u.Exhausted = l.tokensSpent(*u) || l.costSpent(*u)
}

// BudgetState is a policy's usage today against its limits.
type BudgetState struct {
	Usage  leashv1alpha1.TokenUsage
	Limits Limits
}

// TokensSpent reports whether the token budget is used up.
func (s BudgetState) TokensSpent() bool { return s.Limits.tokensSpent(s.Usage) }

// CostSpent reports whether the cost budget is used up.
func (s BudgetState) CostSpent() bool { return s.Limits.costSpent(s.Usage) }

// Budget tracks token usage per AgentPolicy per UTC day, across any number of
// gateway replicas. The shared total lives in AgentPolicy status.usage. Each
// replica adds its own calls there every flush interval, and between flushes
// counts what it has not written yet on top of the latest total it has seen.
// So a budget can be overshot by at most what the replicas spend in one flush
// interval.
type Budget struct {
	store UsageStore
	now   func() time.Time

	mu      sync.Mutex
	entries map[types.NamespacedName]*budgetEntry
}

type budgetEntry struct {
	// pending is what this replica has counted and not yet written.
	pending leashv1alpha1.TokenUsage
	// shared is the latest stored total this replica knows of, from the
	// policy it was handed or from its own last write, whichever is higher.
	shared leashv1alpha1.TokenUsage
	limits Limits
	// reset asks the next flush to write today's (possibly zero) usage over
	// an earlier day's.
	reset bool
}

// NewBudget returns a Budget that persists to store.
func NewBudget(store UsageStore) *Budget {
	return &Budget{store: store, now: time.Now, entries: map[types.NamespacedName]*budgetEntry{}}
}

func utcDay(t time.Time) string { return t.UTC().Format("2006-01-02") }

// newer reports whether a is a later state of the same day's count than b.
func newer(a, b leashv1alpha1.TokenUsage) bool {
	if a.Day != b.Day {
		return a.Day > b.Day
	}
	if a.TotalTokens != b.TotalTokens {
		return a.TotalTokens > b.TotalTokens
	}
	return a.CostMicros > b.CostMicros
}

// entry returns p's entry, brought up to date with p's status and the current
// UTC day. Callers hold b.mu.
func (b *Budget) entry(p *leashv1alpha1.AgentPolicy) *budgetEntry {
	key := types.NamespacedName{Namespace: p.Namespace, Name: p.Name}
	today := utcDay(b.now())
	e := b.entries[key]
	if e == nil {
		e = &budgetEntry{}
		b.entries[key] = e
	}
	if s := p.Status.Usage; s != nil && newer(*s, e.shared) {
		e.shared = *s
	}
	if e.shared.Day != today {
		if e.shared.Day != "" {
			e.reset = true // clear an earlier day's numbers from status
		}
		e.shared = leashv1alpha1.TokenUsage{Day: today}
	}
	if e.pending.Day != today {
		e.pending = leashv1alpha1.TokenUsage{Day: today} // the budget for that day is gone
	}
	e.limits = limitsOf(p)
	return e
}

func (e *budgetEntry) total() leashv1alpha1.TokenUsage {
	u := e.shared
	u.InputTokens = money.Sum(u.InputTokens, e.pending.InputTokens)
	u.OutputTokens = money.Sum(u.OutputTokens, e.pending.OutputTokens)
	u.CostMicros = money.Sum(u.CostMicros, e.pending.CostMicros)
	e.limits.finish(&u)
	return u
}

// Check returns p's usage today and its limits. Usage.Exhausted is true once
// either budget is used up.
func (b *Budget) Check(p *leashv1alpha1.AgentPolicy) BudgetState {
	b.mu.Lock()
	defer b.mu.Unlock()
	e := b.entry(p)
	return BudgetState{Usage: e.total(), Limits: e.limits}
}

// Add records what one call used: tokens, and its cost in micro-dollars when
// the model has a price.
func (b *Budget) Add(p *leashv1alpha1.AgentPolicy, input, output, costMicros int64) {
	if input == 0 && output == 0 && costMicros == 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	e := b.entry(p)
	e.pending.InputTokens = money.Sum(e.pending.InputTokens, input)
	e.pending.OutputTokens = money.Sum(e.pending.OutputTokens, output)
	e.pending.CostMicros = money.Sum(e.pending.CostMicros, costMicros)
	e.pending.TotalTokens = money.Sum(e.pending.InputTokens, e.pending.OutputTokens)
}

// Usage returns today's usage for a policy as this replica sees it.
func (b *Budget) Usage(key types.NamespacedName) (leashv1alpha1.TokenUsage, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	e, ok := b.entries[key]
	if !ok {
		return leashv1alpha1.TokenUsage{}, false
	}
	return e.total(), true
}

// Flush adds this replica's unwritten usage to the store.
func (b *Budget) Flush(ctx context.Context) error {
	type job struct {
		key    types.NamespacedName
		delta  leashv1alpha1.TokenUsage
		limits Limits
	}
	b.mu.Lock()
	var jobs []job
	for k, e := range b.entries {
		if e.pending.TotalTokens > 0 || e.pending.CostMicros > 0 || e.reset {
			jobs = append(jobs, job{k, e.pending, e.limits})
			e.pending = leashv1alpha1.TokenUsage{Day: e.pending.Day}
			e.reset = false
		}
	}
	b.mu.Unlock()

	var errs []error
	for _, j := range jobs {
		stored, err := b.store.Add(ctx, j.key, j.delta, j.limits)
		b.mu.Lock()
		e := b.entries[j.key]
		switch {
		case e == nil:
		case err != nil:
			errs = append(errs, err)
			if e.pending.Day == j.delta.Day { // put it back for the next flush
				e.pending.InputTokens = money.Sum(e.pending.InputTokens, j.delta.InputTokens)
				e.pending.OutputTokens = money.Sum(e.pending.OutputTokens, j.delta.OutputTokens)
				e.pending.CostMicros = money.Sum(e.pending.CostMicros, j.delta.CostMicros)
				e.pending.TotalTokens = e.pending.InputTokens + e.pending.OutputTokens
			}
			if j.delta.TotalTokens == 0 && j.delta.CostMicros == 0 {
				e.reset = true
			}
		case newer(stored, e.shared):
			e.shared = stored
		}
		b.mu.Unlock()
	}
	return errors.Join(errs...)
}

// Run flushes every interval until ctx ends, then once more.
func (b *Budget) Run(ctx context.Context, interval time.Duration, onError func(error)) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			flushCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := b.Flush(flushCtx); err != nil && onError != nil {
				onError(err)
			}
			return
		case <-t.C:
			if err := b.Flush(ctx); err != nil && onError != nil {
				onError(err)
			}
		}
	}
}

// StatusStore keeps usage in AgentPolicy status.usage. Writes are
// read-modify-write guarded by resourceVersion, so replicas adding at the same
// time never lose each other's counts, and the operator's status updates are
// left alone.
type StatusStore struct {
	Client client.Client
	// Reader reads the current policy; use an uncached reader so a write is
	// never based on a stale copy. Defaults to Client.
	Reader client.Reader
}

// maxConflictRetries bounds retries when another writer updated the policy first.
const maxConflictRetries = 10

func (s *StatusStore) Add(ctx context.Context, key types.NamespacedName, delta leashv1alpha1.TokenUsage, limits Limits) (leashv1alpha1.TokenUsage, error) {
	reader := s.Reader
	if reader == nil {
		reader = s.Client
	}
	var err error
	for i := 0; i < maxConflictRetries; i++ {
		p := &leashv1alpha1.AgentPolicy{}
		if err = reader.Get(ctx, key, p); err != nil {
			return delta, client.IgnoreNotFound(err)
		}
		u := MergeUsage(p.Status.Usage, delta, limits)
		if p.Status.Usage != nil && *p.Status.Usage == u {
			return u, nil
		}
		// Spell out every field: zero values must overwrite, and the struct's
		// omitempty tags would drop them from a merge patch.
		var patch []byte
		patch, err = json.Marshal(map[string]interface{}{
			"metadata": map[string]interface{}{"resourceVersion": p.ResourceVersion},
			"status": map[string]interface{}{
				"usage": map[string]interface{}{
					"day":          u.Day,
					"inputTokens":  u.InputTokens,
					"outputTokens": u.OutputTokens,
					"totalTokens":  u.TotalTokens,
					"costMicros":   u.CostMicros,
					"cost":         nilIfEmpty(u.Cost),
					"exhausted":    u.Exhausted,
				},
			},
		})
		if err != nil {
			return delta, err
		}
		err = s.Client.Status().Patch(ctx, p, client.RawPatch(types.MergePatchType, patch))
		switch {
		case err == nil:
			return u, nil
		case apierrors.IsConflict(err):
			continue
		default:
			return delta, client.IgnoreNotFound(err)
		}
	}
	return delta, err
}

// MergeUsage adds delta to stored, by the rules of UsageStore.Add.
func MergeUsage(stored *leashv1alpha1.TokenUsage, delta leashv1alpha1.TokenUsage, limits Limits) leashv1alpha1.TokenUsage {
	var u leashv1alpha1.TokenUsage
	switch {
	case stored == nil || stored.Day < delta.Day:
		u = leashv1alpha1.TokenUsage{Day: delta.Day}
	case stored.Day > delta.Day:
		return *stored
	default:
		u = *stored
	}
	u.InputTokens = money.Sum(u.InputTokens, delta.InputTokens)
	u.OutputTokens = money.Sum(u.OutputTokens, delta.OutputTokens)
	u.CostMicros = money.Sum(u.CostMicros, delta.CostMicros)
	limits.finish(&u)
	return u
}

// nilIfEmpty makes an empty string null, so a merge patch removes the field.
func nilIfEmpty(s string) interface{} {
	if s == "" {
		return nil
	}
	return s
}
