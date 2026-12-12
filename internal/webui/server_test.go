/*
Copyright 2026 simplyzee.
*/

package webui

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	leashv1 "github.com/simplyzee/leash/api/v1"
	"github.com/simplyzee/leash/internal/audit"
)

var now = time.Date(2026, 12, 12, 14, 0, 0, 0, time.UTC)

func ts(d time.Duration) *metav1.Time { t := metav1.NewTime(now.Add(d)); return &t }

func fixtures() []client.Object {
	budget := int64(2_000_000)
	return []client.Object{
		&leashv1.AgentPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "claude", Namespace: "agents"},
			Spec: leashv1.AgentPolicySpec{
				AgentSelector: metav1.LabelSelector{MatchLabels: map[string]string{"app": "claude"}},
				Egress:        leashv1.EgressSpec{FQDNs: []leashv1.FQDNRule{{MatchName: "api.github.com", Ports: []int32{443}}}},
				Models:        &leashv1.ModelPolicy{Allow: []string{"claude-*"}, DailyTokenBudget: &budget, DailyCostBudget: "25"},
				MCP: &leashv1.MCPPolicy{Servers: []leashv1.MCPServerRule{{Name: "github", DenyTools: []string{"delete_*"},
					RequireApproval: []string{"merge_pull_request"}}}},
			},
			Status: leashv1.AgentPolicyStatus{
				Phase: leashv1.PhaseEnforced, Backend: "cilium",
				Usage: &leashv1.TokenUsage{Day: "2026-12-12", TotalTokens: 500_000, CostMicros: 3_100_000},
				Conditions: []metav1.Condition{{Type: leashv1.ConditionEgressWidened, Status: metav1.ConditionTrue,
					Reason: "OtherPolicies", Message: "allow-all-egress also selects these pods"}},
			},
		},
		&leashv1.AgentPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "codex", Namespace: "agents"},
			Spec: leashv1.AgentPolicySpec{
				AgentSelector: metav1.LabelSelector{MatchLabels: map[string]string{"app": "codex"}},
				Frozen:        true,
			},
			Status: leashv1.AgentPolicyStatus{Phase: leashv1.PhaseFrozen, FrozenAt: ts(-time.Hour)},
		},
		&leashv1.AgentIdentity{
			ObjectMeta: metav1.ObjectMeta{Name: "claude", Namespace: "agents"},
			Spec: leashv1.AgentIdentitySpec{ServiceAccountName: "claude", PolicyRef: &leashv1.PolicyReference{Name: "claude"},
				Vault: &leashv1.VaultSpec{SecretPaths: []string{"secret/data/agents/claude/github-token"}}},
			Status: leashv1.AgentIdentityStatus{Phase: leashv1.PhaseActive, Conditions: []metav1.Condition{{
				Type: leashv1.ConditionUnguardedPods, Status: metav1.ConditionTrue, Reason: "Unguarded", Message: "debug-shell runs as claude"}}},
		},
		&leashv1.AgentRun{
			ObjectMeta: metav1.ObjectMeta{Name: "claude-0", Namespace: "agents"},
			Spec:       leashv1.AgentRunSpec{Policy: "claude", Pod: "claude-0"},
			Status: leashv1.AgentRunStatus{Phase: leashv1.RunRunning, LastActivity: ts(-30 * time.Second),
				Tokens: leashv1.TokenCounts{Total: 48_210}, ToolCalls: 12, Denied: 2},
		},
		&leashv1.AgentRun{
			ObjectMeta: metav1.ObjectMeta{Name: "claude-old", Namespace: "agents"},
			Spec:       leashv1.AgentRunSpec{Policy: "claude", Pod: "claude-old"},
			Status:     leashv1.AgentRunStatus{Phase: leashv1.RunCompleted, LastActivity: ts(-time.Hour), Denied: 9},
		},
		&leashv1.ToolApproval{
			ObjectMeta: metav1.ObjectMeta{Name: "merge-x7k2p", Namespace: "agents", CreationTimestamp: metav1.NewTime(now.Add(-time.Minute))},
			Spec: leashv1.ToolApprovalSpec{Policy: "claude", Pod: "claude-0", ServiceAccount: "claude", Server: "github",
				Tool: "merge_pull_request", Arguments: `{"pull_number":42}`, ExpiresAt: ts(4 * time.Minute)},
		},
		&leashv1.ToolApproval{
			ObjectMeta: metav1.ObjectMeta{Name: "expired", Namespace: "agents", CreationTimestamp: metav1.NewTime(now.Add(-10 * time.Minute))},
			Spec:       leashv1.ToolApprovalSpec{Policy: "claude", Pod: "claude-0", Server: "github", Tool: "create_release", ExpiresAt: ts(-5 * time.Minute)},
		},
		&leashv1.ToolApproval{
			ObjectMeta: metav1.ObjectMeta{Name: "ancient", Namespace: "agents", CreationTimestamp: metav1.NewTime(now.Add(-72 * time.Hour))},
			Spec: leashv1.ToolApprovalSpec{Policy: "claude", Pod: "claude-0", Server: "github", Tool: "x",
				Decision: leashv1.DecisionApproved, DecidedBy: "zee", DecidedAt: ts(-71 * time.Hour)},
		},
	}
}

func newClient(t *testing.T) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := leashv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(fixtures()...).Build()
}

// fixedClients is one user and one client, for tests.
type fixedClients struct {
	c    client.Client
	user string
}

func (f fixedClients) For(*http.Request) (client.Client, User, error) {
	return f.c, User{Name: f.user}, nil
}

type recorder struct {
	mu     sync.Mutex
	events []audit.Event
}

func (r *recorder) Record(e audit.Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, e)
}

func newServer(t *testing.T, write bool) (*Server, client.Client, *recorder) {
	c := newClient(t)
	rec := &recorder{}
	return &Server{Clients: fixedClients{c, "zee@simplyzee.dev"}, WriteActions: write, Audit: rec,
		Now: func() time.Time { return now }}, c, rec
}

func post(path, body string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Leash-Request", "1")
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	return r
}

func serve(s *Server, r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	return w
}

func TestSnapshot(t *testing.T) {
	s, _, _ := newServer(t, false)
	w := serve(s, httptest.NewRequest(http.MethodGet, "/api/snapshot?namespace=agents", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	var snap Snapshot
	if err := json.Unmarshal(w.Body.Bytes(), &snap); err != nil {
		t.Fatal(err)
	}
	if snap.Totals.Policies != 2 || snap.Totals.Frozen != 1 || snap.Totals.AgentsRunning != 1 || snap.Totals.Pending != 1 {
		t.Errorf("totals = %+v", snap.Totals)
	}
	if snap.Totals.Refused != 2 {
		t.Errorf("refused = %d, want 2 (completed runs don't count)", snap.Totals.Refused)
	}
	if snap.Totals.TokensToday != 500_000 || snap.Totals.CostTodayMicro != 3_100_000 || snap.Totals.CostBudgetMicro != 25_000_000 {
		t.Errorf("usage totals = %+v", snap.Totals)
	}
	// Waiting first; the 3-day-old decision is left out.
	if len(snap.Approvals) != 2 || snap.Approvals[0].Name != "merge-x7k2p" || snap.Approvals[0].State != "Waiting" ||
		snap.Approvals[1].State != "Expired" {
		t.Errorf("approvals = %+v", snap.Approvals)
	}
	if snap.Runs[0].Name != "claude-0" {
		t.Errorf("running runs should come first: %+v", snap.Runs)
	}
	kinds := []string{}
	for _, a := range snap.Attention {
		kinds = append(kinds, a.Kind)
	}
	if got, want := strings.Join(kinds, ","), "approval,unguarded,widened,frozen"; got != want {
		t.Errorf("attention = %s, want %s", got, want)
	}
	p := snap.Policies[0]
	if p.Name != "claude" || p.Agents != 1 || p.Pending != 1 || len(p.Identities) != 1 ||
		p.Egress[0] != "api.github.com:443" || p.ApprovalTimeout != "5m0s" || p.Redaction != "on (Replace)" {
		t.Errorf("policy = %+v", p)
	}
}

func TestDecide(t *testing.T) {
	s, c, rec := newServer(t, true)
	w := serve(s, post("/api/approvals/agents/merge-x7k2p", `{"decision":"Approved"}`))
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	a := &leashv1.ToolApproval{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "agents", Name: "merge-x7k2p"}, a); err != nil {
		t.Fatal(err)
	}
	if a.Spec.Decision != leashv1.DecisionApproved || a.Spec.DecidedBy != "zee@simplyzee.dev" || a.Spec.DecidedAt == nil ||
		!strings.Contains(a.Spec.Reason, "web UI") {
		t.Errorf("spec = %+v", a.Spec)
	}
	if len(rec.events) != 1 {
		t.Fatalf("audit = %+v", rec.events)
	}
	e := rec.events[0]
	if e.Action != audit.ActionApprovalDecide || e.Decision != audit.Approved || e.Actor != "zee@simplyzee.dev" ||
		e.Tool != "merge_pull_request" || e.Source != "webui" {
		t.Errorf("audit event = %+v", e)
	}

	// A decision is final.
	if w := serve(s, post("/api/approvals/agents/merge-x7k2p", `{"decision":"Denied"}`)); w.Code != http.StatusConflict {
		t.Errorf("deciding twice: status %d", w.Code)
	}
	// Expired calls can't be decided.
	if w := serve(s, post("/api/approvals/agents/expired", `{"decision":"Approved"}`)); w.Code != http.StatusConflict {
		t.Errorf("expired: status %d", w.Code)
	}
	if w := serve(s, post("/api/approvals/agents/nope", `{"decision":"Approved"}`)); w.Code != http.StatusNotFound {
		t.Errorf("missing: status %d", w.Code)
	}
	if w := serve(s, post("/api/approvals/agents/merge-x7k2p", `{"decision":"Maybe"}`)); w.Code != http.StatusBadRequest {
		t.Errorf("bad decision: status %d", w.Code)
	}
	if w := serve(s, post("/api/approvals/agents/merge-x7k2p", `{"decision":"Denied","extra":1}`)); w.Code != http.StatusBadRequest {
		t.Errorf("unknown field: status %d", w.Code)
	}
}

func TestDecideDenyWithReason(t *testing.T) {
	s, c, rec := newServer(t, true)
	if w := serve(s, post("/api/approvals/agents/merge-x7k2p", `{"decision":"Denied","reason":"not on a Friday"}`)); w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	a := &leashv1.ToolApproval{}
	_ = c.Get(context.Background(), types.NamespacedName{Namespace: "agents", Name: "merge-x7k2p"}, a)
	if a.Spec.Decision != leashv1.DecisionDenied || a.Spec.Reason != "not on a Friday" {
		t.Errorf("spec = %+v", a.Spec)
	}
	if rec.events[0].Decision != audit.ApprovalDenied {
		t.Errorf("audit = %+v", rec.events[0])
	}
}

// Two people deciding at once: the second patch carries a stale
// resourceVersion and is refused.
func TestDecideRace(t *testing.T) {
	s, c, _ := newServer(t, true)
	ctx := context.Background()
	key := types.NamespacedName{Namespace: "agents", Name: "merge-x7k2p"}
	stale := &leashv1.ToolApproval{}
	if err := c.Get(ctx, key, stale); err != nil {
		t.Fatal(err)
	}
	s.Clients = fixedClients{&staleGet{Client: c, obj: stale.DeepCopy()}, "alex"}
	other := stale.DeepCopy()
	other.Spec.Decision, other.Spec.DecidedBy = leashv1.DecisionDenied, "zee"
	if err := c.Update(ctx, other); err != nil {
		t.Fatal(err)
	}
	if w := serve(s, post("/api/approvals/agents/merge-x7k2p", `{"decision":"Approved"}`)); w.Code != http.StatusConflict {
		t.Errorf("status %d: %s", w.Code, w.Body)
	}
	got := &leashv1.ToolApproval{}
	_ = c.Get(ctx, key, got)
	if got.Spec.Decision != leashv1.DecisionDenied {
		t.Errorf("the first decision was overwritten: %+v", got.Spec)
	}
}

// staleGet returns an old copy of one object, as if it was read just before
// someone else changed it.
type staleGet struct {
	client.Client
	obj *leashv1.ToolApproval
}

func (s *staleGet) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if a, ok := obj.(*leashv1.ToolApproval); ok && key.Name == s.obj.Name {
		s.obj.DeepCopyInto(a)
		return nil
	}
	return s.Client.Get(ctx, key, obj, opts...)
}

func TestReadOnly(t *testing.T) {
	s, c, rec := newServer(t, false)
	if w := serve(s, post("/api/approvals/agents/merge-x7k2p", `{"decision":"Approved"}`)); w.Code != http.StatusForbidden {
		t.Errorf("decide: status %d", w.Code)
	}
	if w := serve(s, post("/api/policies/agents/claude/freeze", `{"frozen":true}`)); w.Code != http.StatusForbidden {
		t.Errorf("freeze: status %d", w.Code)
	}
	a := &leashv1.ToolApproval{}
	_ = c.Get(context.Background(), types.NamespacedName{Namespace: "agents", Name: "merge-x7k2p"}, a)
	if a.Spec.Decision != "" || len(rec.events) != 0 {
		t.Errorf("a read-only UI changed something: %+v %+v", a.Spec, rec.events)
	}
	var me meView
	w := serve(s, httptest.NewRequest(http.MethodGet, "/api/me", nil))
	_ = json.Unmarshal(w.Body.Bytes(), &me)
	if me.User != "zee@simplyzee.dev" || me.WriteActions {
		t.Errorf("me = %+v", me)
	}
}

func TestCrossSiteWritesRefused(t *testing.T) {
	s, _, _ := newServer(t, true)
	cases := map[string]func(r *http.Request){
		"no custom header":           func(r *http.Request) { r.Header.Del("X-Leash-Request") },
		"form content type":          func(r *http.Request) { r.Header.Set("Content-Type", "application/x-www-form-urlencoded") },
		"cross-site fetch":           func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "cross-site") },
		"other origin":               func(r *http.Request) { r.Header.Set("Origin", "https://evil.example") },
		"same-site, not same-origin": func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "same-site") },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			r := post("/api/approvals/agents/merge-x7k2p", `{"decision":"Approved"}`)
			mutate(r)
			if w := serve(s, r); w.Code < 400 {
				t.Errorf("status %d", w.Code)
			}
		})
	}
	// The UI's own origin is fine.
	r := post("/api/approvals/agents/merge-x7k2p", `{"decision":"Approved"}`)
	r.Header.Set("Origin", "http://"+r.Host)
	if w := serve(s, r); w.Code != http.StatusOK {
		t.Errorf("same origin: status %d: %s", w.Code, w.Body)
	}
}

func TestFreeze(t *testing.T) {
	s, c, rec := newServer(t, true)
	if w := serve(s, post("/api/policies/agents/claude/freeze", `{"frozen":true}`)); w.Code != http.StatusAccepted {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	p := &leashv1.AgentPolicy{}
	_ = c.Get(context.Background(), types.NamespacedName{Namespace: "agents", Name: "claude"}, p)
	if !p.Spec.Frozen {
		t.Error("not frozen")
	}
	if len(rec.events) != 1 || rec.events[0].Action != audit.ActionFreeze || rec.events[0].Actor != "zee@simplyzee.dev" {
		t.Errorf("audit = %+v", rec.events)
	}
	// Freezing a frozen policy changes nothing and logs nothing.
	serve(s, post("/api/policies/agents/claude/freeze", `{"frozen":true}`))
	if len(rec.events) != 1 {
		t.Errorf("audit = %+v", rec.events)
	}
	if w := serve(s, post("/api/policies/agents/claude/freeze", `{"frozen":false}`)); w.Code != http.StatusAccepted {
		t.Fatalf("unfreeze: status %d", w.Code)
	}
	_ = c.Get(context.Background(), types.NamespacedName{Namespace: "agents", Name: "claude"}, p)
	if p.Spec.Frozen || rec.events[1].Action != audit.ActionUnfreeze {
		t.Errorf("unfreeze: frozen=%v audit=%+v", p.Spec.Frozen, rec.events)
	}
}

func TestSecurityHeadersAndStatic(t *testing.T) {
	s, _, _ := newServer(t, false)
	w := serve(s, httptest.NewRequest(http.MethodGet, "/", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "app.js") {
		t.Fatalf("index: status %d", w.Code)
	}
	csp := w.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "frame-ancestors 'none'") || strings.Contains(csp, "unsafe") {
		t.Errorf("CSP = %q", csp)
	}
	for _, f := range []string{"/app.css", "/logo.svg", "/fonts/inter-latin-wght-normal.woff2"} {
		if w := serve(s, httptest.NewRequest(http.MethodGet, f, nil)); w.Code != http.StatusOK {
			t.Errorf("%s: status %d", f, w.Code)
		}
	}
	if w := serve(s, httptest.NewRequest(http.MethodGet, "/api/nope", nil)); w.Code != http.StatusNotFound {
		t.Errorf("unknown API: status %d", w.Code)
	}
}

func TestProxyUser(t *testing.T) {
	p := &ProxyClients{GroupsPrefix: "oidc:"}
	r := httptest.NewRequest(http.MethodGet, "/api/me", nil)
	if _, err := p.user(r); err == nil || err.(*httpError).code != http.StatusUnauthorized {
		t.Errorf("no header: %v", err)
	}

	r.Header.Set("X-Forwarded-User", "system:serviceaccount:leash-system:leash-gateway")
	if _, err := p.user(r); err == nil || err.(*httpError).code != http.StatusForbidden {
		t.Errorf("system user: %v", err)
	}

	r.Header.Set("X-Forwarded-User", "zee@simplyzee.dev")
	r.Header.Add("X-Forwarded-Groups", "platform, approvers")
	r.Header.Add("X-Forwarded-Groups", "approvers")
	u, err := p.user(r)
	if err != nil {
		t.Fatal(err)
	}
	if u.Name != "zee@simplyzee.dev" || strings.Join(u.Groups, ",") != "oidc:approvers,oidc:platform" {
		t.Errorf("user = %+v", u)
	}

	// system: groups are dropped, whatever the identity provider sends.
	q := &ProxyClients{}
	r = httptest.NewRequest(http.MethodGet, "/api/me", nil)
	r.Header.Set("X-Forwarded-User", "zee")
	r.Header.Set("X-Forwarded-Groups", "system:masters,dev")
	u, _ = q.user(r)
	if strings.Join(u.Groups, ",") != "dev" {
		t.Errorf("groups = %v", u.Groups)
	}

	// A prefix can't turn a user into a system user either.
	evil := &ProxyClients{UserPrefix: "system:"}
	if _, err := evil.user(r); err == nil {
		t.Error("a system: prefix was allowed")
	}
}
