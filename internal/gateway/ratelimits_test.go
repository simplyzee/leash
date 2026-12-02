/*
Copyright 2026 simplyzee.
*/

package gateway

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	authnv1 "k8s.io/api/authentication/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	leashv1alpha1 "github.com/simplyzee/leash/api/v1alpha1"
	"github.com/simplyzee/leash/internal/audit"
	"github.com/simplyzee/leash/internal/ratelimit"
)

func ptr(n int64) *int64 { return &n }

type memRateStore struct{ notes []string }

func (m *memRateStore) SetRateLimited(_ context.Context, key types.NamespacedName, limit string, _ time.Time) error {
	m.notes = append(m.notes, key.String()+" "+limit)
	return nil
}

func TestModelRequestsPerMinute(t *testing.T) {
	up := newUpstream(t, "application/json", `{"usage":{"input_tokens":5,"output_tokens":5}}`)
	h := newHarness(t, testPolicy(func(p *leashv1alpha1.AgentPolicy) {
		p.Spec.RateLimits = &leashv1alpha1.RateLimits{ModelRequestsPerMinute: ptr(2)}
	}), up.URL, up.URL)
	h.srv.Limiter = ratelimit.New(nil)
	store := &memRateStore{}
	h.srv.RateLimited = NewRateLimitRecorder(store)

	for i := 0; i < 2; i++ {
		if resp, body := h.post(t, "/anthropic/v1/messages", `{"model":"claude-sonnet-4-5"}`); resp.StatusCode != http.StatusOK {
			t.Fatalf("call %d: %d %s", i, resp.StatusCode, body)
		}
	}
	resp, body := h.post(t, "/anthropic/v1/messages", `{"model":"claude-sonnet-4-5"}`)
	if resp.StatusCode != http.StatusTooManyRequests || !strings.Contains(body, "rate limit of 2 model requests a minute") {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
	if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err != nil || s < 1 || s > 60 {
		t.Fatalf("Retry-After = %q", resp.Header.Get("Retry-After"))
	}
	if up.calls() != 2 {
		t.Fatalf("upstream calls = %d, want 2", up.calls())
	}
	var found bool
	for _, e := range h.audit.all() {
		found = found || (e.Decision == audit.RateLimited && e.Limit == LimitModelRequests)
	}
	if !found {
		t.Fatal("no rate_limited audit event")
	}
	if err := h.srv.RateLimited.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(store.notes) != 1 || store.notes[0] != "agents/claude modelRequestsPerMinute" {
		t.Fatalf("status notes = %v", store.notes)
	}
}

func TestModelTokensPerMinute(t *testing.T) {
	up := newUpstream(t, "application/json", `{"usage":{"input_tokens":80,"output_tokens":40}}`)
	h := newHarness(t, testPolicy(func(p *leashv1alpha1.AgentPolicy) {
		p.Spec.Models.DailyTokenBudget = nil
		p.Spec.RateLimits = &leashv1alpha1.RateLimits{ModelTokensPerMinute: ptr(100)}
	}), up.URL, up.URL)
	h.srv.Limiter = ratelimit.New(nil)

	// The first call is let through and uses 120 tokens; the next is refused.
	if resp, body := h.post(t, "/anthropic/v1/messages", `{"model":"claude-sonnet-4-5"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
	resp, body := h.post(t, "/anthropic/v1/messages", `{"model":"claude-sonnet-4-5"}`)
	if resp.StatusCode != http.StatusTooManyRequests || !strings.Contains(body, "100 model tokens a minute") {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
}

func TestToolCallsPerMinute(t *testing.T) {
	up := newUpstream(t, "application/json", `{"jsonrpc":"2.0","id":1,"result":{}}`)
	h := newHarness(t, testPolicy(func(p *leashv1alpha1.AgentPolicy) {
		p.Spec.RateLimits = &leashv1alpha1.RateLimits{ToolCallsPerMinute: ptr(1)}
	}), up.URL, up.URL)
	h.srv.Limiter = ratelimit.New(nil)

	call := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_issue","arguments":{}}}`
	if _, body := h.post(t, "/mcp/github", call); !strings.Contains(body, `"result"`) {
		t.Fatalf("first call: %s", body)
	}
	_, body := h.post(t, "/mcp/github", call)
	if msg := rpcErrorMessage(t, body); !strings.Contains(msg, "rate limit of 1 tool calls a minute reached; retry in") {
		t.Fatalf("message = %q", msg)
	}
	// A denied tool is refused for being denied, and doesn't use up the limit.
	_, body = h.post(t, "/mcp/github", `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"delete_repo"}}`)
	if msg := rpcErrorMessage(t, body); !strings.Contains(msg, "denied") {
		t.Fatalf("message = %q", msg)
	}
	if up.calls() != 1 {
		t.Fatalf("upstream calls = %d, want 1", up.calls())
	}
	// Other requests to the server aren't tool calls.
	if _, body := h.post(t, "/mcp/github", `{"jsonrpc":"2.0","id":3,"method":"tools/list"}`); !strings.Contains(body, `"result"`) {
		t.Fatalf("tools/list: %s", body)
	}
}

func TestNoRateLimitsWithoutLimiter(t *testing.T) {
	up := newUpstream(t, "application/json", `{}`)
	h := newHarness(t, testPolicy(func(p *leashv1alpha1.AgentPolicy) {
		p.Spec.RateLimits = &leashv1alpha1.RateLimits{ModelRequestsPerMinute: ptr(1)}
	}), up.URL, up.URL)
	for i := 0; i < 3; i++ {
		if resp, _ := h.post(t, "/anthropic/v1/messages", `{"model":"claude-sonnet-4-5"}`); resp.StatusCode != http.StatusOK {
			t.Fatalf("call %d refused without a limiter", i)
		}
	}
}

func TestAuditWriterThrottlesRateLimited(t *testing.T) {
	var buf bytes.Buffer
	w := audit.NewWriter(&buf, "gateway")
	start := time.Unix(1_800_000_000, 0)
	e := audit.Event{Action: audit.ActionMCPCall, Decision: audit.RateLimited, Namespace: "agents", Policy: "claude", Limit: LimitToolCalls}
	for i := 0; i < 5; i++ {
		e.Time = start.Add(time.Duration(i) * time.Second)
		w.Record(e)
	}
	e.Time = start.Add(61 * time.Second)
	w.Record(e)
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 2 || strings.Contains(lines[0], "suppressed") || !strings.Contains(lines[1], `"suppressed":4`) {
		t.Fatalf("lines = %q", lines)
	}
	// Other decisions are never throttled.
	buf.Reset()
	for i := 0; i < 3; i++ {
		w.Record(audit.Event{Action: audit.ActionMCPCall, Decision: audit.Denied, Namespace: "agents", Policy: "claude", Time: start})
	}
	if n := strings.Count(buf.String(), "\n"); n != 3 {
		t.Fatalf("denied lines = %d, want 3", n)
	}
}

func reviewingClient(t *testing.T, status authnv1.TokenReviewStatus) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if tr, ok := obj.(*authnv1.TokenReview); ok {
				if tr.Spec.Token == "good" {
					tr.Status = status
				}
				return nil
			}
			return c.Create(ctx, obj, opts...)
		},
	}).Build()
}

func TestPeersReceive(t *testing.T) {
	const sa = "system:serviceaccount:leash-system:leash-gateway"
	newPeers := func(status authnv1.TokenReviewStatus) (*Peers, *ratelimit.Limiter) {
		l := ratelimit.New(nil)
		l.SetPeers([]string{"192.0.2.1"})
		return &Peers{Limiter: l, Reviewer: reviewingClient(t, status), Username: sa, Log: logr.Discard()}, l
	}
	counts := `{"counts":[{"p":"agents/claude","l":"toolCallsPerMinute","s":{"` + strconv.FormatInt(time.Now().Unix(), 10) + `":5}}]}`
	post := func(p *Peers, token string) int {
		req := httptest.NewRequest(http.MethodPost, PeerPath, strings.NewReader(counts))
		req.RemoteAddr = "192.0.2.1:41000"
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, req)
		return rec.Code
	}
	ok := authnv1.TokenReviewStatus{Authenticated: true, User: authnv1.UserInfo{Username: sa}, Audiences: []string{PeerAudience}}

	p, l := newPeers(ok)
	if code := post(p, "good"); code != http.StatusNoContent {
		t.Fatalf("code = %d", code)
	}
	if r := l.Take(ratelimit.Key{Policy: "agents/claude", Limit: LimitToolCalls}, 5, 1); r.OK || r.Used != 5 {
		t.Fatalf("peer counts not used: %+v", r)
	}

	for name, c := range map[string]struct {
		status authnv1.TokenReviewStatus
		token  string
		want   int
	}{
		"no token":       {ok, "", http.StatusUnauthorized},
		"bad token":      {ok, "bad", http.StatusForbidden},
		"other account":  {authnv1.TokenReviewStatus{Authenticated: true, User: authnv1.UserInfo{Username: "system:serviceaccount:agents:claude"}, Audiences: []string{PeerAudience}}, "good", http.StatusForbidden},
		"other audience": {authnv1.TokenReviewStatus{Authenticated: true, User: authnv1.UserInfo{Username: sa}, Audiences: []string{"https://kubernetes.default.svc"}}, "good", http.StatusForbidden},
	} {
		p, l := newPeers(c.status)
		if code := post(p, c.token); code != c.want {
			t.Errorf("%s: code = %d, want %d", name, code, c.want)
		}
		if r := l.Take(ratelimit.Key{Policy: "agents/claude", Limit: LimitToolCalls}, 100, 1); r.Used != 1 {
			t.Errorf("%s: refused counts were used: %+v", name, r)
		}
	}
}
