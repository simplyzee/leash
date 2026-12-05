/*
Copyright 2026 simplyzee.
*/

package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	leashv1alpha1 "github.com/simplyzee/leash/api/v1alpha1"
)

// ---- fakes ----

type staticResolver struct {
	caller *Caller
	err    error
}

func (r *staticResolver) Resolve(context.Context, string) (*Caller, error) { return r.caller, r.err }

type memStore struct {
	mu    sync.Mutex
	saved map[types.NamespacedName]leashv1alpha1.TokenUsage
}

func (m *memStore) Add(_ context.Context, k types.NamespacedName, delta leashv1alpha1.TokenUsage, limits Limits) (leashv1alpha1.TokenUsage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.saved == nil {
		m.saved = map[types.NamespacedName]leashv1alpha1.TokenUsage{}
	}
	var stored *leashv1alpha1.TokenUsage
	if u, ok := m.saved[k]; ok {
		stored = &u
	}
	u := MergeUsage(stored, delta, limits)
	m.saved[k] = u
	return u, nil
}

// policyFrom returns p with status.usage as the store has it, like a replica's cache would.
func (m *memStore) policyFrom(p *leashv1alpha1.AgentPolicy) *leashv1alpha1.AgentPolicy {
	m.mu.Lock()
	defer m.mu.Unlock()
	p = p.DeepCopy()
	if u, ok := m.saved[types.NamespacedName{Namespace: p.Namespace, Name: p.Name}]; ok {
		p.Status.Usage = &u
	}
	return p
}

type fakeApprover struct {
	approve bool
	reason  string
	got     []ApprovalRequest
}

func (f *fakeApprover) Approve(_ context.Context, req ApprovalRequest) (bool, string, error) {
	f.got = append(f.got, req)
	return f.approve, f.reason, nil
}

// upstream records requests and replies with a canned response.
type upstream struct {
	*httptest.Server
	mu       sync.Mutex
	requests []*http.Request
	bodies   []string
}

func newUpstream(t *testing.T, contentType, body string) *upstream {
	t.Helper()
	u := &upstream{}
	u.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		u.mu.Lock()
		u.requests = append(u.requests, r)
		u.bodies = append(u.bodies, string(b))
		u.mu.Unlock()
		w.Header().Set("Content-Type", contentType)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(u.Close)
	return u
}

func (u *upstream) calls() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.requests)
}

func testPolicy(mutate func(*leashv1alpha1.AgentPolicy)) *leashv1alpha1.AgentPolicy {
	budget := int64(1000)
	p := &leashv1alpha1.AgentPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "claude", Namespace: "agents"},
		Spec: leashv1alpha1.AgentPolicySpec{
			AgentSelector: metav1.LabelSelector{MatchLabels: map[string]string{"app": "claude-agent"}},
			Models:        &leashv1alpha1.ModelPolicy{Allow: []string{"claude-sonnet-*", "gpt-4.1-mini"}, DailyTokenBudget: &budget},
			MCP: &leashv1alpha1.MCPPolicy{Servers: []leashv1alpha1.MCPServerRule{{
				Name:            "github",
				DenyTools:       []string{"delete_*"},
				RequireApproval: []string{"merge_pull_request"},
			}}},
		},
	}
	if mutate != nil {
		mutate(p)
	}
	return p
}

type harness struct {
	srv      *Server
	gw       *httptest.Server
	budget   *Budget
	store    *memStore
	approver *fakeApprover
	policy   *leashv1alpha1.AgentPolicy
	audit    *memSink
}

func newHarness(t *testing.T, policy *leashv1alpha1.AgentPolicy, providerURL, mcpURL string) *harness {
	t.Helper()
	yaml := fmt.Sprintf(`
providers:
  anthropic:
    url: %s
    auth:
      header: x-api-key
      valueFromEnv: ANTHROPIC_API_KEY
    prices:
      "claude-sonnet-*": {input: 3, output: 15, cacheRead: 0.3, cacheWrite: 3.75}
  openai:
    url: %s
mcpServers:
  github:
    url: %s/mcp
`, providerURL, providerURL, mcpURL)
	return newHarnessWithConfig(t, policy, yaml, map[string]string{"ANTHROPIC_API_KEY": "sk-gateway"})
}

// newHarnessWithConfig runs a gateway with the given config, reading
// credentials from env.
func newHarnessWithConfig(t *testing.T, policy *leashv1alpha1.AgentPolicy, yaml string, env map[string]string) *harness {
	t.Helper()
	cfg, err := ParseConfig([]byte(yaml), func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	store := &memStore{}
	h := &harness{
		budget:   NewBudget(store),
		store:    store,
		approver: &fakeApprover{},
		policy:   policy,
		audit:    &memSink{},
	}
	h.srv = &Server{
		Config:   cfg,
		Resolver: &staticResolver{caller: &Caller{Pod: types.NamespacedName{Namespace: "agents", Name: "claude-0"}, PodUID: "uid-1", Policy: policy}},
		Budget:   h.budget,
		Approver: h.approver,
		Metrics:  NewMetrics(nil),
		Audit:    h.audit,
		Log:      logr.Discard(),
	}
	h.gw = httptest.NewServer(h.srv)
	t.Cleanup(h.gw.Close)
	return h
}

func (h *harness) post(t *testing.T, path, body string, headers ...string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, h.gw.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

func (h *harness) used() int64 {
	u, _ := h.budget.Usage(types.NamespacedName{Namespace: "agents", Name: "claude"})
	return u.TotalTokens
}

// waitUsed waits for metering, which finishes as the proxy closes the upstream
// body, possibly just after the client has read the last byte.
func (h *harness) waitUsed(t *testing.T, want int64) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for h.used() != want {
		if time.Now().After(deadline) {
			t.Fatalf("used = %d, want %d", h.used(), want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// ---- model API ----

func TestModelCallForwardedWithGatewayKeyAndMetered(t *testing.T) {
	up := newUpstream(t, "application/json", `{"id":"msg_1","usage":{"input_tokens":120,"output_tokens":30,"cache_read_input_tokens":50}}`)
	h := newHarness(t, testPolicy(nil), up.URL, up.URL)

	resp, body := h.post(t, "/anthropic/v1/messages?beta=true", `{"model":"claude-sonnet-4-5","max_tokens":10}`, "x-api-key", "sk-agent-own-key")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	if up.calls() != 1 {
		t.Fatalf("upstream calls = %d", up.calls())
	}
	got := up.requests[0]
	if got.URL.Path != "/v1/messages" || got.URL.RawQuery != "beta=true" {
		t.Fatalf("upstream got %s?%s", got.URL.Path, got.URL.RawQuery)
	}
	if k := got.Header.Get("X-Api-Key"); k != "sk-gateway" {
		t.Fatalf("upstream x-api-key = %q, want the gateway's key", k)
	}
	h.waitUsed(t, 200) // 120 input + 50 cache read + 30 output
}

func TestModelNotInAllowlist(t *testing.T) {
	up := newUpstream(t, "application/json", `{}`)
	h := newHarness(t, testPolicy(nil), up.URL, up.URL)

	resp, body := h.post(t, "/anthropic/v1/messages", `{"model":"claude-opus-4-5"}`)
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "not in the AgentPolicy allowlist") {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	if up.calls() != 0 {
		t.Fatal("refused call reached upstream")
	}
}

func TestModelBudgetExhausted(t *testing.T) {
	up := newUpstream(t, "application/json", `{"usage":{"input_tokens":1,"output_tokens":1}}`)
	h := newHarness(t, testPolicy(nil), up.URL, up.URL)
	h.budget.Add(h.policy, 900, 100, 0)

	resp, body := h.post(t, "/anthropic/v1/messages", `{"model":"claude-sonnet-4-5"}`)
	if resp.StatusCode != http.StatusTooManyRequests || !strings.Contains(body, "budget exhausted") {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	if resp.Header.Get("Retry-After") == "" {
		t.Fatal("want Retry-After")
	}
	if up.calls() != 0 {
		t.Fatal("call over budget reached upstream")
	}
}

func TestModelFrozenAndNoModelsSection(t *testing.T) {
	up := newUpstream(t, "application/json", `{}`)
	for name, mutate := range map[string]func(*leashv1alpha1.AgentPolicy){
		"frozen":    func(p *leashv1alpha1.AgentPolicy) { p.Spec.Frozen = true },
		"no models": func(p *leashv1alpha1.AgentPolicy) { p.Spec.Models = nil },
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, testPolicy(mutate), up.URL, up.URL)
			resp, _ := h.post(t, "/anthropic/v1/messages", `{"model":"claude-sonnet-4-5"}`)
			if resp.StatusCode != http.StatusForbidden {
				t.Fatalf("status %d", resp.StatusCode)
			}
		})
	}
	if up.calls() != 0 {
		t.Fatal("refused call reached upstream")
	}
}

func TestAnthropicStreamingUsage(t *testing.T) {
	stream := strings.Join([]string{
		"event: message_start",
		`data: {"type":"message_start","message":{"id":"m","usage":{"input_tokens":25,"output_tokens":1}}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","delta":{"text":"hi"}}`,
		"",
		"event: message_delta",
		`data: {"type":"message_delta","usage":{"output_tokens":40}}`,
		"",
		"event: message_stop",
		`data: {"type":"message_stop"}`,
		"", "",
	}, "\n")
	up := newUpstream(t, "text/event-stream", stream)
	h := newHarness(t, testPolicy(nil), up.URL, up.URL)

	resp, body := h.post(t, "/anthropic/v1/messages", `{"model":"claude-sonnet-4-5","stream":true}`)
	if resp.StatusCode != http.StatusOK || body != stream {
		t.Fatalf("stream not passed through untouched: %d", resp.StatusCode)
	}
	h.waitUsed(t, 65)
}

func TestOpenAIStreamingUsage(t *testing.T) {
	stream := "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}],\"usage\":null}\n\n" +
		"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":11,\"completion_tokens\":7}}\n\n" +
		"data: [DONE]\n\n"
	up := newUpstream(t, "text/event-stream; charset=utf-8", stream)
	h := newHarness(t, testPolicy(nil), up.URL, up.URL)

	resp, _ := h.post(t, "/openai/v1/chat/completions", `{"model":"gpt-4.1-mini","stream":true}`, "Authorization", "Bearer agent-key")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	h.waitUsed(t, 18)
	// No auth configured for openai: the agent's own key passes through.
	if got := up.requests[0].Header.Get("Authorization"); got != "Bearer agent-key" {
		t.Fatalf("Authorization = %q", got)
	}
}

func TestUnknownCallerRefused(t *testing.T) {
	up := newUpstream(t, "application/json", `{}`)
	h := newHarness(t, testPolicy(nil), up.URL, up.URL)
	h.srv.Resolver = &staticResolver{err: &CallerError{"pod agents/x is not selected by any AgentPolicy"}}

	resp, body := h.post(t, "/anthropic/v1/messages", `{"model":"claude-sonnet-4-5"}`)
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "not selected by any AgentPolicy") {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
}

// ---- MCP ----

func rpcErrorMessage(t *testing.T, body string) string {
	t.Helper()
	var resp struct {
		ID    json.RawMessage `json:"id"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(body), &resp); err != nil || resp.Error == nil {
		t.Fatalf("want JSON-RPC error, got %s", body)
	}
	return resp.Error.Message
}

func TestMCPDeniedToolNeverReachesServer(t *testing.T) {
	up := newUpstream(t, "application/json", `{"jsonrpc":"2.0","id":1,"result":{}}`)
	h := newHarness(t, testPolicy(nil), up.URL, up.URL)

	_, body := h.post(t, "/mcp/github", `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"delete_repo","arguments":{}}}`)
	if msg := rpcErrorMessage(t, body); !strings.Contains(msg, `"delete_repo" is denied`) {
		t.Fatalf("message = %q", msg)
	}
	if !strings.Contains(body, `"id":7`) {
		t.Fatalf("error must echo the request id: %s", body)
	}
	if up.calls() != 0 {
		t.Fatal("denied call reached the MCP server")
	}
}

func TestMCPAllowedToolForwarded(t *testing.T) {
	up := newUpstream(t, "application/json", `{"jsonrpc":"2.0","id":1,"result":{"content":[]}}`)
	h := newHarness(t, testPolicy(nil), up.URL, up.URL)

	resp, body := h.post(t, "/mcp/github", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_issue"}}`, "Mcp-Session-Id", "abc")
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, `"result"`) {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	got := up.requests[0]
	if got.URL.Path != "/mcp" || got.Header.Get("Mcp-Session-Id") != "abc" {
		t.Fatalf("upstream got path %q session %q", got.URL.Path, got.Header.Get("Mcp-Session-Id"))
	}
}

func TestMCPUnlistedServerRefused(t *testing.T) {
	up := newUpstream(t, "application/json", `{}`)
	h := newHarness(t, testPolicy(func(p *leashv1alpha1.AgentPolicy) {
		p.Spec.MCP.Servers[0].Name = "jira"
	}), up.URL, up.URL)

	resp, body := h.post(t, "/mcp/github", `{"jsonrpc":"2.0","id":1,"method":"initialize"}`)
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(rpcErrorMessage(t, body), "not allowed") {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
}

const toolList = `{"jsonrpc":"2.0","id":2,"result":{"tools":[{"name":"get_issue"},{"name":"delete_repo"},{"name":"merge_pull_request"}]}}`

func toolNames(t *testing.T, doc string) []string {
	t.Helper()
	var msg struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(doc), &msg); err != nil {
		t.Fatalf("bad tools/list response %q: %v", doc, err)
	}
	var names []string
	for _, tl := range msg.Result.Tools {
		names = append(names, tl.Name)
	}
	return names
}

func TestMCPToolsListHidesDeniedTools(t *testing.T) {
	up := newUpstream(t, "application/json", toolList)
	h := newHarness(t, testPolicy(nil), up.URL, up.URL)

	_, body := h.post(t, "/mcp/github", `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	if got := strings.Join(toolNames(t, body), ","); got != "get_issue,merge_pull_request" {
		t.Fatalf("tools = %s", got)
	}
}

func TestMCPToolsListHidesDeniedToolsInSSE(t *testing.T) {
	up := newUpstream(t, "text/event-stream", "event: message\ndata: "+toolList+"\n\n")
	h := newHarness(t, testPolicy(nil), up.URL, up.URL)

	_, body := h.post(t, "/mcp/github", `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	data := ""
	for _, line := range strings.Split(body, "\n") {
		if d, ok := strings.CutPrefix(line, "data: "); ok {
			data = d
		}
	}
	if got := strings.Join(toolNames(t, data), ","); got != "get_issue,merge_pull_request" {
		t.Fatalf("tools = %s (body %q)", got, body)
	}
}

func TestMCPApproval(t *testing.T) {
	call := `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"merge_pull_request","arguments":{"pr":42}}}`

	t.Run("approved", func(t *testing.T) {
		up := newUpstream(t, "application/json", `{"jsonrpc":"2.0","id":3,"result":{}}`)
		h := newHarness(t, testPolicy(nil), up.URL, up.URL)
		h.approver.approve = true

		_, body := h.post(t, "/mcp/github", call)
		if !strings.Contains(body, `"result"`) || up.calls() != 1 {
			t.Fatalf("approved call not forwarded: %s", body)
		}
		req := h.approver.got[0]
		if req.Tool != "merge_pull_request" || req.Server != "github" || string(req.Arguments) != `{"pr":42}` || req.Timeout != 5*time.Minute {
			t.Fatalf("approval request = %+v", req)
		}
	})

	t.Run("denied", func(t *testing.T) {
		up := newUpstream(t, "application/json", `{}`)
		h := newHarness(t, testPolicy(nil), up.URL, up.URL)
		h.approver.reason = "tool call denied by a human"

		_, body := h.post(t, "/mcp/github", call)
		if msg := rpcErrorMessage(t, body); !strings.Contains(msg, "denied by a human") {
			t.Fatalf("message = %q", msg)
		}
		if up.calls() != 0 {
			t.Fatal("unapproved call reached the MCP server")
		}
	})

	t.Run("batched", func(t *testing.T) {
		up := newUpstream(t, "application/json", `{}`)
		h := newHarness(t, testPolicy(nil), up.URL, up.URL)
		h.approver.approve = true

		_, body := h.post(t, "/mcp/github", "["+call+"]")
		if msg := rpcErrorMessage(t, body); !strings.Contains(msg, "batched") {
			t.Fatalf("message = %q", msg)
		}
		if len(h.approver.got) != 0 || up.calls() != 0 {
			t.Fatal("batched approval must be refused without asking")
		}
	})
}

// ---- rules ----

func TestToolDecision(t *testing.T) {
	p := testPolicy(func(p *leashv1alpha1.AgentPolicy) {
		p.Spec.MCP.Servers[0].AllowTools = []string{"get_*", "list_*"}
	})
	cases := []struct {
		server, tool string
		want         Decision
	}{
		{"github", "get_issue", Allow},
		{"github", "create_issue", Deny},  // not in allowTools
		{"github", "delete_branch", Deny}, // denyTools
		{"github", "merge_pull_request", NeedsApproval},
		{"jira", "get_issue", Deny}, // server not listed
	}
	for _, c := range cases {
		if got, reason := ToolDecision(p, c.server, c.tool); got != c.want {
			t.Errorf("%s/%s = %s (%s), want %s", c.server, c.tool, got, reason, c.want)
		}
	}
}

// ---- budget ----

// check is the token-budget view of Budget.Check.
func check(b *Budget, p *leashv1alpha1.AgentPolicy) (ok bool, used, limit int64) {
	st := b.Check(p)
	if st.Limits.Tokens != nil {
		limit = *st.Limits.Tokens
	}
	return !st.Usage.Exhausted, st.Usage.TotalTokens, limit
}

func TestBudgetDayRolloverAndPersistence(t *testing.T) {
	key := types.NamespacedName{Namespace: "agents", Name: "claude"}
	store := &memStore{saved: map[types.NamespacedName]leashv1alpha1.TokenUsage{
		key: {Day: "2026-11-28", InputTokens: 600, OutputTokens: 300, TotalTokens: 900},
	}}
	b := NewBudget(store)
	day1 := time.Date(2026, 11, 28, 23, 59, 0, 0, time.UTC)
	b.now = func() time.Time { return day1 }

	// After a restart, today's count comes back from status.
	p := store.policyFrom(testPolicy(nil))
	if ok, used, limit := check(b, p); !ok || used != 900 || limit != 1000 {
		t.Fatalf("Check = %v %d %d", ok, used, limit)
	}
	b.Add(p, 50, 50, 0)
	if ok, _, _ := check(b, p); ok {
		t.Fatal("budget should be exhausted at 1000")
	}
	if err := b.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	saved := store.saved[key]
	if saved.TotalTokens != 1000 || !saved.Exhausted || saved.Day != "2026-11-28" {
		t.Fatalf("saved = %+v", saved)
	}
	// Still exhausted from what this replica wrote, even before its cache catches up.
	if ok, used, _ := check(b, p); ok || used != 1000 {
		t.Fatalf("after flush Check = %v %d", ok, used)
	}

	// Midnight UTC resets it.
	b.now = func() time.Time { return day1.Add(2 * time.Minute) }
	if ok, used, _ := check(b, p); !ok || used != 0 {
		t.Fatalf("after midnight Check = %v %d", ok, used)
	}
	if err := b.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if saved := store.saved[key]; saved.Day != "2026-11-29" || saved.TotalTokens != 0 || saved.Exhausted {
		t.Fatalf("saved after rollover = %+v", saved)
	}
}

func TestBudgetSharedAcrossReplicas(t *testing.T) {
	key := types.NamespacedName{Namespace: "agents", Name: "claude"}
	store := &memStore{}
	a, b := NewBudget(store), NewBudget(store)
	now := func() time.Time { return time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC) }
	a.now, b.now = now, now
	ctx := context.Background()

	a.Add(store.policyFrom(testPolicy(nil)), 400, 200, 0)
	b.Add(store.policyFrom(testPolicy(nil)), 100, 100, 0)
	if err := a.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if err := b.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if got := store.saved[key]; got.TotalTokens != 800 || got.InputTokens != 500 {
		t.Fatalf("replicas must add, not overwrite: %+v", got)
	}

	// Replica a sees b's tokens once its policy cache has them, and adds its own unflushed ones.
	p := store.policyFrom(testPolicy(nil))
	a.Add(p, 150, 0, 0)
	if ok, used, _ := check(a, p); !ok || used != 950 {
		t.Fatalf("a: Check = %v %d", ok, used)
	}
	b.Add(p, 60, 0, 0)
	if ok, used, _ := check(b, p); !ok || used != 860 {
		t.Fatalf("b: Check = %v %d", ok, used)
	}
	_ = a.Flush(ctx)
	_ = b.Flush(ctx)
	if got := store.saved[key]; got.TotalTokens != 1010 || !got.Exhausted {
		t.Fatalf("total = %+v", got)
	}
	// A stale cache never lowers what a replica knows (950, from its own write).
	if ok, used, _ := check(a, testPolicy(nil)); !ok || used != 950 {
		t.Fatalf("stale policy: Check = %v %d", ok, used)
	}
}

func TestMergeUsage(t *testing.T) {
	limit := int64(100)
	d := func(day string, in int64) leashv1alpha1.TokenUsage {
		return leashv1alpha1.TokenUsage{Day: day, InputTokens: in, TotalTokens: in}
	}
	if u := MergeUsage(nil, d("2026-11-28", 50), Limits{Tokens: &limit}); u.TotalTokens != 50 || u.Exhausted {
		t.Fatalf("nil: %+v", u)
	}
	old := d("2026-11-27", 99)
	if u := MergeUsage(&old, d("2026-11-28", 10), Limits{Tokens: &limit}); u.Day != "2026-11-28" || u.TotalTokens != 10 {
		t.Fatalf("older day replaced: %+v", u)
	}
	cur := d("2026-11-29", 5)
	if u := MergeUsage(&cur, d("2026-11-28", 10), Limits{Tokens: &limit}); u != cur {
		t.Fatalf("late delta for yesterday must not touch today: %+v", u)
	}
	same := d("2026-11-28", 95)
	if u := MergeUsage(&same, d("2026-11-28", 10), Limits{Tokens: &limit}); u.TotalTokens != 105 || !u.Exhausted {
		t.Fatalf("same day adds: %+v", u)
	}
}

func TestBudgetUnlimited(t *testing.T) {
	b := NewBudget(&memStore{})
	p := testPolicy(func(p *leashv1alpha1.AgentPolicy) { p.Spec.Models.DailyTokenBudget = nil })
	b.Add(p, 1_000_000, 1_000_000, 0)
	if ok, _, limit := check(b, p); !ok || limit != 0 {
		t.Fatal("no budget means no limit")
	}
}

// ---- config ----

func TestParseConfigErrors(t *testing.T) {
	cases := map[string]string{
		"bad url":       "providers:\n  anthropic:\n    url: not-a-url\n",
		"missing env":   "providers:\n  anthropic:\n    url: https://api.anthropic.com\n    auth:\n      header: x-api-key\n      valueFromEnv: NOPE\n",
		"reserved name": "providers:\n  mcp:\n    url: https://example.com\n",
		"unknown field": "providers:\n  anthropic:\n    url: https://api.anthropic.com\n    timeout: 5\n",
		"bad name":      "mcpServers:\n  GitHub:\n    url: http://github-mcp\n",
	}
	for name, doc := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseConfig([]byte(doc), func(string) string { return "" }); err == nil {
				t.Fatal("want error")
			}
		})
	}
}
