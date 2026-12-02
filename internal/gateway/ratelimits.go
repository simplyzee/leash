/*
Copyright 2026 simplyzee.
*/

package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	leashv1alpha1 "github.com/simplyzee/leash/api/v1alpha1"
	"github.com/simplyzee/leash/internal/ratelimit"
)

// The fields of spec.rateLimits, as named in refusals and status.
const (
	LimitModelRequests = "modelRequestsPerMinute"
	LimitModelTokens   = "modelTokensPerMinute"
	LimitToolCalls     = "toolCallsPerMinute"
)

var limitNouns = map[string]string{
	LimitModelRequests: "model requests",
	LimitModelTokens:   "model tokens",
	LimitToolCalls:     "tool calls",
}

// rateLimited describes a refusal.
type rateLimited struct {
	limit string // which limit
	max   int64  // its configured value
	res   ratelimit.Result
}

func (r *rateLimited) retrySeconds() int {
	s := int((r.res.RetryAfter + time.Second - 1) / time.Second)
	return max(s, 1)
}

func (r *rateLimited) reason() string {
	return fmt.Sprintf("rate limit of %d %s a minute reached; retry in %ds", r.max, limitNouns[r.limit], r.retrySeconds())
}

func rateKey(p *leashv1alpha1.AgentPolicy, limit string) ratelimit.Key {
	return ratelimit.Key{Policy: p.Namespace + "/" + p.Name, Limit: limit}
}

// limitModelCall checks a model call against the policy's token and request
// limits, counting the request if it's let through. nil means go ahead.
func (s *Server) limitModelCall(p *leashv1alpha1.AgentPolicy) *rateLimited {
	rl := p.Spec.RateLimits
	if s.Limiter == nil || rl == nil {
		return nil
	}
	if m := rl.ModelTokensPerMinute; m != nil {
		if r := s.Limiter.Full(rateKey(p, LimitModelTokens), *m); !r.OK {
			return &rateLimited{LimitModelTokens, *m, r}
		}
	}
	if m := rl.ModelRequestsPerMinute; m != nil {
		if r := s.Limiter.Take(rateKey(p, LimitModelRequests), *m, 1); !r.OK {
			return &rateLimited{LimitModelRequests, *m, r}
		}
	}
	return nil
}

// countModelTokens adds a finished call's tokens to the per-minute token limit.
func (s *Server) countModelTokens(p *leashv1alpha1.AgentPolicy, u Usage) {
	if s.Limiter == nil || p.Spec.RateLimits == nil || p.Spec.RateLimits.ModelTokensPerMinute == nil {
		return
	}
	s.Limiter.Add(rateKey(p, LimitModelTokens), u.Input+u.Output)
}

// limitToolCall checks one tools/call against the policy's tool call limit,
// counting it if it's let through. nil means go ahead.
func (s *Server) limitToolCall(p *leashv1alpha1.AgentPolicy) *rateLimited {
	rl := p.Spec.RateLimits
	if s.Limiter == nil || rl == nil || rl.ToolCallsPerMinute == nil {
		return nil
	}
	m := *rl.ToolCallsPerMinute
	if r := s.Limiter.Take(rateKey(p, LimitToolCalls), m, 1); !r.OK {
		return &rateLimited{LimitToolCalls, m, r}
	}
	return nil
}

func (s *Server) noteRateLimited(p *leashv1alpha1.AgentPolicy, limit string) {
	if s.RateLimited != nil {
		s.RateLimited.Note(types.NamespacedName{Namespace: p.Namespace, Name: p.Name}, limit, s.clock())
	}
}

// RateLimitStore writes status.rateLimited.
type RateLimitStore interface {
	SetRateLimited(ctx context.Context, key types.NamespacedName, limit string, at time.Time) error
}

// RateLimitRecorder writes when each policy was last rate limited, at most
// about once a minute per policy, so a refused loop doesn't become a write loop.
type RateLimitRecorder struct {
	store RateLimitStore

	mu      sync.Mutex
	pending map[types.NamespacedName]rateLimitNote
	written map[types.NamespacedName]time.Time
}

type rateLimitNote struct {
	limit string
	at    time.Time
}

// NewRateLimitRecorder returns a recorder that writes to store.
func NewRateLimitRecorder(store RateLimitStore) *RateLimitRecorder {
	return &RateLimitRecorder{store: store, pending: map[types.NamespacedName]rateLimitNote{}, written: map[types.NamespacedName]time.Time{}}
}

// Note records a refusal, to be written on the next flush.
func (r *RateLimitRecorder) Note(key types.NamespacedName, limit string, at time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if w, ok := r.written[key]; ok && at.Sub(w) < time.Minute {
		return
	}
	r.pending[key] = rateLimitNote{limit, at}
}

// Flush writes pending notes.
func (r *RateLimitRecorder) Flush(ctx context.Context) error {
	r.mu.Lock()
	pending := r.pending
	r.pending = map[types.NamespacedName]rateLimitNote{}
	for k, n := range pending {
		r.written[k] = n.at
	}
	for k, w := range r.written {
		if time.Since(w) > time.Hour {
			delete(r.written, k)
		}
	}
	r.mu.Unlock()
	var firstErr error
	for k, n := range pending {
		if err := r.store.SetRateLimited(ctx, k, n.limit, n.at); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// Run flushes every interval until ctx is done.
func (r *RateLimitRecorder) Run(ctx context.Context, interval time.Duration, onErr func(error)) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := r.Flush(ctx); err != nil && onErr != nil {
				onErr(err)
			}
		}
	}
}

// SetRateLimited writes status.rateLimited. It's a plain merge patch: the
// field is the gateway's alone, and the latest write wins.
func (s *StatusStore) SetRateLimited(ctx context.Context, key types.NamespacedName, limit string, at time.Time) error {
	patch, err := json.Marshal(map[string]interface{}{
		"status": map[string]interface{}{
			"rateLimited": map[string]interface{}{
				"limit":    limit,
				"lastTime": metav1.NewTime(at).Rfc3339Copy(),
			},
		},
	})
	if err != nil {
		return err
	}
	p := &leashv1alpha1.AgentPolicy{}
	p.Namespace, p.Name = key.Namespace, key.Name
	return client.IgnoreNotFound(s.Client.Status().Patch(ctx, p, client.RawPatch(types.MergePatchType, patch)))
}
