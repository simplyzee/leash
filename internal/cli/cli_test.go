/*
Copyright 2026 simplyzee.
*/

package cli

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	leashv1alpha1 "github.com/simplyzee/leash/api/v1alpha1"
)

var now = time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)

func ts(d time.Duration) *metav1.Time { t := metav1.NewTime(now.Add(d)); return &t }

func fixtures() []client.Object {
	budget := int64(2_000_000)
	return []client.Object{
		&leashv1alpha1.AgentPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "claude", Namespace: "agents"},
			Spec: leashv1alpha1.AgentPolicySpec{
				AgentSelector: metav1.LabelSelector{MatchLabels: map[string]string{"app": "claude"}},
				Models:        &leashv1alpha1.ModelPolicy{Allow: []string{"claude-*"}, DailyTokenBudget: &budget},
			},
			Status: leashv1alpha1.AgentPolicyStatus{
				Phase: leashv1alpha1.PhaseEnforced, Backend: "cilium",
				Usage: &leashv1alpha1.TokenUsage{Day: "2026-11-28", TotalTokens: 500_000},
			},
		},
		&leashv1alpha1.AgentPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "codex", Namespace: "agents"},
			Spec: leashv1alpha1.AgentPolicySpec{
				AgentSelector: metav1.LabelSelector{MatchLabels: map[string]string{"app": "codex"}},
				Frozen:        true,
			},
			Status: leashv1alpha1.AgentPolicyStatus{Phase: leashv1alpha1.PhaseFrozen, Backend: "kubernetes", FrozenAt: ts(-time.Hour)},
		},
		&leashv1alpha1.AgentPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: "elsewhere"},
			Spec:       leashv1alpha1.AgentPolicySpec{AgentSelector: metav1.LabelSelector{MatchLabels: map[string]string{"a": "b"}}},
		},
		&leashv1alpha1.AgentRun{
			ObjectMeta: metav1.ObjectMeta{Name: "claude-0", Namespace: "agents", Labels: map[string]string{"leash.simplyzee.dev/policy": "claude"}},
			Spec:       leashv1alpha1.AgentRunSpec{Policy: "claude", Pod: "claude-0"},
			Status: leashv1alpha1.AgentRunStatus{Phase: leashv1alpha1.RunRunning, LastActivity: ts(-30 * time.Second),
				Tokens: leashv1alpha1.TokenCounts{Total: 48_210}, ModelCalls: 37, ToolCalls: 12, Denied: 2,
				Approvals:  leashv1alpha1.ApprovalCounts{Requested: 1, Approved: 1},
				LastDenial: &leashv1alpha1.Denial{Time: *ts(-time.Hour), Kind: "mcp", Target: "github/delete_repo", Reason: "denied by policy"}},
		},
		&leashv1alpha1.AgentRun{
			ObjectMeta: metav1.ObjectMeta{Name: "claude-old", Namespace: "agents", Labels: map[string]string{"leash.simplyzee.dev/policy": "claude"}},
			Spec:       leashv1alpha1.AgentRunSpec{Policy: "claude", Pod: "claude-old"},
			Status:     leashv1alpha1.AgentRunStatus{Phase: leashv1alpha1.RunCompleted, LastActivity: ts(-3 * time.Hour)},
		},
		&leashv1alpha1.ToolApproval{
			ObjectMeta: metav1.ObjectMeta{Name: "merge-pull-request-x7k2p", Namespace: "agents", CreationTimestamp: *ts(-time.Minute)},
			Spec: leashv1alpha1.ToolApprovalSpec{Policy: "claude", Pod: "claude-0", Server: "github", Tool: "merge_pull_request",
				Arguments: `{ "pr": 42 }`, ExpiresAt: ts(4 * time.Minute)},
		},
		&leashv1alpha1.ToolApproval{
			ObjectMeta: metav1.ObjectMeta{Name: "expired-one", Namespace: "agents", CreationTimestamp: *ts(-time.Hour)},
			Spec:       leashv1alpha1.ToolApprovalSpec{Policy: "claude", Pod: "claude-0", Server: "github", Tool: "x", ExpiresAt: ts(-55 * time.Minute)},
		},
		&leashv1alpha1.ToolApproval{
			ObjectMeta: metav1.ObjectMeta{Name: "decided", Namespace: "agents"},
			Spec:       leashv1alpha1.ToolApprovalSpec{Policy: "claude", Pod: "claude-0", Server: "github", Tool: "y", Decision: "Denied"},
		},
	}
}

func newEnv(t *testing.T, objs ...client.Object) (*Env, *bytes.Buffer) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := leashv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).
		WithStatusSubresource(&leashv1alpha1.AgentPolicy{}, &leashv1alpha1.AgentRun{}).Build()
	out := &bytes.Buffer{}
	return &Env{Client: c, Namespace: "agents", Out: out, Now: func() time.Time { return now }, PollInterval: time.Millisecond,
		WhoAmI: func(context.Context) (string, error) { return "alice@example.com", nil }}, out
}

func mustRun(t *testing.T, env *Env, cmd string, args ...string) string {
	t.Helper()
	out := env.Out.(*bytes.Buffer)
	out.Reset()
	if err := Run(context.Background(), env, cmd, args); err != nil {
		t.Fatalf("%s %v: %v", cmd, args, err)
	}
	return out.String()
}

func wantLines(t *testing.T, out string, want ...string) {
	t.Helper()
	for _, w := range want {
		found := false
		for _, line := range strings.Split(out, "\n") {
			if strings.Join(strings.Fields(line), " ") == w {
				found = true
			}
		}
		if !found {
			t.Errorf("missing line %q in:\n%s", w, out)
		}
	}
}

func TestStatus(t *testing.T) {
	env, _ := newEnv(t, fixtures()...)
	out := mustRun(t, env, "status")
	wantLines(t, out,
		"NAME PHASE BACKEND TOKENS TODAY AGENTS APPROVALS NOTES",
		"claude Enforced cilium 500k / 2M (25%) 1 1 pending",
		"codex Frozen kubernetes - 0 - frozen since 2026-11-28 11:00Z",
	)
	if strings.Contains(out, "other") {
		t.Fatal("status must stay in the namespace")
	}

	env.All = true
	wantLines(t, mustRun(t, env, "status"), "elsewhere other - - - 0 -")
}

func TestStatusEmpty(t *testing.T) {
	env, _ := newEnv(t)
	if out := mustRun(t, env, "status"); !strings.Contains(out, "No AgentPolicies found in namespace agents") {
		t.Fatal(out)
	}
}

func TestRuns(t *testing.T) {
	env, _ := newEnv(t, fixtures()...)
	out := mustRun(t, env, "runs", "--policy", "claude")
	wantLines(t, out, "claude-0 claude Running 48.2k 37 12 2 1/1 30s ago github/delete_repo: denied by policy")
	if strings.Index(out, "claude-0") > strings.Index(out, "claude-old") {
		t.Fatal("most recent activity first")
	}
	if out := mustRun(t, env, "runs", "--policy", "codex"); !strings.Contains(out, "No AgentRuns") {
		t.Fatal(out)
	}
}

func TestApprovals(t *testing.T) {
	env, _ := newEnv(t, fixtures()...)
	out := mustRun(t, env, "approvals")
	wantLines(t, out, `merge-pull-request-x7k2p claude-0 github/merge_pull_request {"pr":42} 1m ago expires in 4m`)
	if strings.Contains(out, "expired-one") || strings.Contains(out, "decided") {
		t.Fatalf("only pending approvals by default:\n%s", out)
	}
	out = mustRun(t, env, "approvals", "--all")
	if !strings.Contains(out, "Expired") || !strings.Contains(out, "Denied") {
		t.Fatalf("--all shows decided and expired:\n%s", out)
	}
}

func TestApproveAndDeny(t *testing.T) {
	env, _ := newEnv(t, fixtures()...)
	out := mustRun(t, env, "approve", "merge-pull-request-x7k2p")
	if !strings.Contains(out, "Approved github/merge_pull_request for claude-0") {
		t.Fatal(out)
	}
	a := &leashv1alpha1.ToolApproval{}
	if err := env.Client.Get(context.Background(), types.NamespacedName{Namespace: "agents", Name: "merge-pull-request-x7k2p"}, a); err != nil {
		t.Fatal(err)
	}
	if a.Spec.Decision != "Approved" || a.Spec.Reason != "approved by alice@example.com via kubectl leash" ||
		a.Spec.DecidedBy != "alice@example.com" || a.Spec.DecidedAt == nil || !a.Spec.DecidedAt.Time.Equal(env.Now().UTC().Truncate(time.Second)) {
		t.Fatalf("spec = %+v", a.Spec)
	}

	for name, want := range map[string]string{
		"merge-pull-request-x7k2p": "already approved",
		"expired-one":              "has expired",
		"nope":                     "no ToolApproval nope",
	} {
		if err := Run(context.Background(), env, "deny", []string{name, "--reason", "no"}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("deny %s: %v, want %q", name, err, want)
		}
	}
	if err := Run(context.Background(), env, "approve", nil); !IsUsage(err) {
		t.Fatalf("approve without a name: %v", err)
	}
}

func TestDenyWithReason(t *testing.T) {
	objs := fixtures()
	env, _ := newEnv(t, objs...)
	mustRun(t, env, "deny", "--reason", "not on a Friday", "merge-pull-request-x7k2p")
	a := &leashv1alpha1.ToolApproval{}
	_ = env.Client.Get(context.Background(), types.NamespacedName{Namespace: "agents", Name: "merge-pull-request-x7k2p"}, a)
	if a.Spec.Decision != "Denied" || a.Spec.Reason != "not on a Friday" {
		t.Fatalf("spec = %+v", a.Spec)
	}
}

func TestFreezeWaitsForOperator(t *testing.T) {
	env, _ := newEnv(t, fixtures()...)
	key := types.NamespacedName{Namespace: "agents", Name: "claude"}
	ctx := context.Background()

	// Stand in for the operator: report Frozen once spec.frozen is set.
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 2000; i++ {
			p := &leashv1alpha1.AgentPolicy{}
			if env.Client.Get(ctx, key, p) == nil && p.Spec.Frozen {
				p.Status.Phase = leashv1alpha1.PhaseFrozen
				_ = env.Client.Status().Update(ctx, p)
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()
	out := mustRun(t, env, "freeze", "claude")
	<-done
	if !strings.Contains(out, "AgentPolicy claude is Frozen") {
		t.Fatal(out)
	}

	// No operator: unfreeze times out, but the spec change is made.
	err := Run(ctx, env, "unfreeze", []string{"claude", "--timeout", "0s"})
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("err = %v", err)
	}
	p := &leashv1alpha1.AgentPolicy{}
	_ = env.Client.Get(ctx, key, p)
	if p.Spec.Frozen {
		t.Fatal("unfreeze should still clear spec.frozen")
	}

	out = mustRun(t, env, "freeze", "claude", "--wait=false")
	if !strings.Contains(out, "freeze requested") {
		t.Fatal(out)
	}
	if err := Run(ctx, env, "freeze", []string{"missing"}); err == nil || !strings.Contains(err.Error(), "no AgentPolicy missing") {
		t.Fatalf("err = %v", err)
	}
}

func TestHuman(t *testing.T) {
	for n, want := range map[int64]string{0: "0", 999: "999", 1000: "1k", 48_210: "48.2k", 2_000_000: "2M", 1_240_000: "1.2M"} {
		if got := human(n); got != want {
			t.Errorf("human(%d) = %q, want %q", n, got, want)
		}
	}
}

func TestFreezeScaleToZeroFlag(t *testing.T) {
	env, _ := newEnv(t, fixtures()...)
	mustRun(t, env, "freeze", "claude", "--scale-to-zero", "--wait=false")
	p := &leashv1alpha1.AgentPolicy{}
	_ = env.Client.Get(context.Background(), types.NamespacedName{Namespace: "agents", Name: "claude"}, p)
	if !p.Spec.Frozen || p.Spec.OnFreeze == nil || !p.Spec.OnFreeze.ScaleToZero {
		t.Fatalf("spec = %+v", p.Spec)
	}
	if err := Run(context.Background(), env, "unfreeze", []string{"claude", "--scale-to-zero"}); !IsUsage(err) {
		t.Fatalf("unfreeze has no --scale-to-zero: %v", err)
	}
}

func TestTokensWithCost(t *testing.T) {
	budget := int64(2_000_000)
	p := &leashv1alpha1.AgentPolicy{Spec: leashv1alpha1.AgentPolicySpec{
		Models: &leashv1alpha1.ModelPolicy{DailyTokenBudget: &budget, DailyCostBudget: "25"},
	}}
	p.Status.Usage = &leashv1alpha1.TokenUsage{Day: "2026-12-04", TotalTokens: 500_000, CostMicros: 18_424_000}
	if got, want := tokens(p, "2026-12-04"), "500k / 2M (25%), $18.42 / $25.00 (73%)"; got != want {
		t.Errorf("with budgets: %q, want %q", got, want)
	}
	// Spend shows without a cost budget, and yesterday's counts don't.
	p.Spec.Models = &leashv1alpha1.ModelPolicy{}
	if got, want := tokens(p, "2026-12-04"), "500k, $18.42"; got != want {
		t.Errorf("spend only: %q, want %q", got, want)
	}
	if got, want := tokens(p, "2026-12-05"), "0"; got != want {
		t.Errorf("new day: %q, want %q", got, want)
	}
}

func TestDecideNeedsAUserName(t *testing.T) {
	env, _ := newEnv(t, fixtures()...)
	env.WhoAmI = func(context.Context) (string, error) { return "", errors.New("SelfSubjectReview is not allowed") }
	err := Run(context.Background(), env, "approve", []string{"merge-pull-request-x7k2p"})
	if err == nil || !strings.Contains(err.Error(), "decidedBy") {
		t.Fatalf("approve without a user name: %v", err)
	}
	a := &leashv1alpha1.ToolApproval{}
	_ = env.Client.Get(context.Background(), types.NamespacedName{Namespace: "agents", Name: "merge-pull-request-x7k2p"}, a)
	if a.Spec.Decision != "" {
		t.Fatal("decided without a decidedBy")
	}
}
