//go:build envtest

/*
Copyright 2026 simplyzee.
*/

// Package envtest runs Leash's CRDs and controllers against a real API server
// (etcd + kube-apiserver), so the validation rules in the generated CRDs and the
// objects the controllers write are checked the way a cluster checks them.
//
//	make test-envtest
package envtest

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	leashv1alpha1 "github.com/simplyzee/leash/api/v1alpha1"
	"github.com/simplyzee/leash/internal/controller"
	"github.com/simplyzee/leash/internal/gateway"
)

const ns = "leash-envtest"

var (
	k8s     client.Client
	restCfg *rest.Config
	scheme  = runtime.NewScheme()
)

func TestMain(m *testing.M) {
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		panic(err)
	}
	if err := leashv1alpha1.AddToScheme(scheme); err != nil {
		panic(err)
	}
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := env.Start()
	if err != nil {
		panic(err)
	}
	restCfg = cfg
	k8s, err = client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		panic(err)
	}
	if err := k8s.Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}); err != nil {
		panic(err)
	}
	code := m.Run()
	_ = env.Stop()
	os.Exit(code)
}

func validPolicy(name string) *leashv1alpha1.AgentPolicy {
	return &leashv1alpha1.AgentPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: leashv1alpha1.AgentPolicySpec{
			AgentSelector: metav1.LabelSelector{MatchLabels: map[string]string{"app": "agent"}},
			Egress: leashv1alpha1.EgressSpec{
				FQDNs:     []leashv1alpha1.FQDNRule{{MatchName: "api.anthropic.com"}},
				Endpoints: []leashv1alpha1.EndpointRule{{Namespace: "mcp", Selector: metav1.LabelSelector{MatchLabels: map[string]string{"app": "mcp"}}, Ports: []int32{8080}}},
				CIDRs:     []leashv1alpha1.CIDRRule{{CIDR: "10.0.0.0/8", Except: []string{"10.1.0.0/16"}}},
			},
			Models: &leashv1alpha1.ModelPolicy{Allow: []string{"claude-sonnet-*"}},
		},
	}
}

func validIdentity(name string) *leashv1alpha1.AgentIdentity {
	return &leashv1alpha1.AgentIdentity{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: leashv1alpha1.AgentIdentitySpec{
			ServiceAccountName: "agent",
			Vault:              &leashv1alpha1.VaultSpec{TTL: &metav1.Duration{Duration: 15 * time.Minute}, SecretPaths: []string{"secret/data/agents/*"}},
		},
	}
}

// expectCreate creates obj and checks the API server's verdict.
func expectCreate(t *testing.T, obj client.Object, wantErr string) {
	t.Helper()
	err := k8s.Create(context.Background(), obj)
	switch {
	case wantErr == "" && err != nil:
		t.Fatalf("want accepted, got: %v", err)
	case wantErr != "" && err == nil:
		t.Fatalf("want rejected with %q, but it was accepted", wantErr)
	case wantErr != "" && !strings.Contains(err.Error(), wantErr):
		t.Fatalf("want rejection containing %q, got: %v", wantErr, err)
	}
}

func TestAgentPolicyValidation(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(*leashv1alpha1.AgentPolicy)
		wantErr string
	}{
		{"valid", nil, ""},
		{"empty selector", func(p *leashv1alpha1.AgentPolicy) { p.Spec.AgentSelector = metav1.LabelSelector{} }, "agentSelector must not be empty"},
		{"fqdn with both fields", func(p *leashv1alpha1.AgentPolicy) {
			p.Spec.Egress.FQDNs = []leashv1alpha1.FQDNRule{{MatchName: "a.com", MatchPattern: "*.a.com"}}
		}, "exactly one of matchName or matchPattern"},
		{"fqdn with neither field", func(p *leashv1alpha1.AgentPolicy) { p.Spec.Egress.FQDNs = []leashv1alpha1.FQDNRule{{}} }, "exactly one of matchName or matchPattern"},
		{"fqdn with a bad character", func(p *leashv1alpha1.AgentPolicy) {
			p.Spec.Egress.FQDNs = []leashv1alpha1.FQDNRule{{MatchName: "evil.com\nmalicious"}}
		}, "matchName"},
		{"port out of range", func(p *leashv1alpha1.AgentPolicy) { p.Spec.Egress.Endpoints[0].Ports = []int32{70000} }, "ports"},
		{"empty model allowlist", func(p *leashv1alpha1.AgentPolicy) { p.Spec.Models.Allow = nil }, "allow"},
		{"approval timeout too long", func(p *leashv1alpha1.AgentPolicy) {
			p.Spec.MCP = &leashv1alpha1.MCPPolicy{ApprovalTimeout: &metav1.Duration{Duration: 2 * time.Hour}, Servers: []leashv1alpha1.MCPServerRule{{Name: "github"}}}
		}, "approvalTimeout must be between 30s and 1h"},
		{"mcp server listed twice", func(p *leashv1alpha1.AgentPolicy) {
			p.Spec.MCP = &leashv1alpha1.MCPPolicy{Servers: []leashv1alpha1.MCPServerRule{{Name: "github"}, {Name: "github"}}}
		}, "Duplicate value"},
		{"too many denied tools", func(p *leashv1alpha1.AgentPolicy) {
			p.Spec.MCP = &leashv1alpha1.MCPPolicy{Servers: []leashv1alpha1.MCPServerRule{{Name: "github", DenyTools: make([]string, 129)}}}
			for i := range p.Spec.MCP.Servers[0].DenyTools {
				p.Spec.MCP.Servers[0].DenyTools[i] = fmt.Sprintf("tool_%d", i)
			}
		}, "denyTools"},
		{"mcp server name too long", func(p *leashv1alpha1.AgentPolicy) {
			p.Spec.MCP = &leashv1alpha1.MCPPolicy{Servers: []leashv1alpha1.MCPServerRule{{Name: strings.Repeat("g", 64)}}}
		}, "name"},
		{"too many cidr exceptions", func(p *leashv1alpha1.AgentPolicy) {
			except := make([]string, 33)
			for i := range except {
				except[i] = fmt.Sprintf("10.0.%d.0/24", i)
			}
			p.Spec.Egress.CIDRs = []leashv1alpha1.CIDRRule{{CIDR: "10.0.0.0/8", Except: except}}
		}, "except"},
		{"empty model name", func(p *leashv1alpha1.AgentPolicy) { p.Spec.Models.Allow = []string{""} }, "allow"},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := validPolicy("policy-" + string(rune('a'+i)))
			if tc.mutate != nil {
				tc.mutate(p)
			}
			expectCreate(t, p, tc.wantErr)
		})
	}
}

func TestAgentIdentityValidation(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(*leashv1alpha1.AgentIdentity)
		wantErr string
	}{
		{"valid", nil, ""},
		{"sys path", func(a *leashv1alpha1.AgentIdentity) { a.Spec.Vault.SecretPaths = []string{"sys/policies/acl/root"} }, "sys/, auth/ and identity/ paths are not allowed"},
		{"identity path", func(a *leashv1alpha1.AgentIdentity) { a.Spec.Vault.SecretPaths = []string{"identity/entity/id/x"} }, "not allowed"},
		{"leading glob", func(a *leashv1alpha1.AgentIdentity) { a.Spec.Vault.SecretPaths = []string{"*"} }, "secretPaths"},
		{"glob mount", func(a *leashv1alpha1.AgentIdentity) { a.Spec.Vault.SecretPaths = []string{"*/data/x"} }, "secretPaths"},
		{"hcl injection", func(a *leashv1alpha1.AgentIdentity) { a.Spec.Vault.SecretPaths = []string{`secret/x" {} path "sys/*`} }, "secretPaths"},
		{"no paths", func(a *leashv1alpha1.AgentIdentity) { a.Spec.Vault.SecretPaths = nil }, "secretPaths"},
		{"ttl too long", func(a *leashv1alpha1.AgentIdentity) { a.Spec.Vault.TTL = &metav1.Duration{Duration: 48 * time.Hour} }, "ttl must be between 1m and 24h"},
		{"ttl too short", func(a *leashv1alpha1.AgentIdentity) { a.Spec.Vault.TTL = &metav1.Duration{Duration: 10 * time.Second} }, "ttl must be between 1m and 24h"},
		{"revoke under a secret path", func(a *leashv1alpha1.AgentIdentity) {
			a.Spec.Vault.SecretPaths = []string{"database/creds/claude", "aws/creds/*"}
			a.Spec.Vault.RevokeOnFreeze = []string{"database/creds/claude", "aws/creds/claude-agent"}
		}, ""},
		{"revoke sys", func(a *leashv1alpha1.AgentIdentity) {
			a.Spec.Vault.SecretPaths = []string{"secret/a"}
			a.Spec.Vault.RevokeOnFreeze = []string{"sys/leases"}
		}, "not allowed"},
		{"revoke glob", func(a *leashv1alpha1.AgentIdentity) {
			a.Spec.Vault.SecretPaths = []string{"aws/creds/*"}
			a.Spec.Vault.RevokeOnFreeze = []string{"aws/creds/*"}
		}, "revokeOnFreeze"},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := validIdentity("identity-" + string(rune('a'+i)))
			if tc.mutate != nil {
				tc.mutate(a)
			}
			expectCreate(t, a, tc.wantErr)
		})
	}
}

func TestToolApprovalDecisionIsFinal(t *testing.T) {
	ctx := context.Background()
	ta := &leashv1alpha1.ToolApproval{
		ObjectMeta: metav1.ObjectMeta{Name: "merge-pr", Namespace: ns},
		Spec: leashv1alpha1.ToolApprovalSpec{Policy: "agent", Pod: "agent-0", Server: "github", Tool: "merge_pull_request",
			Arguments: `{"repo":"leash","pr":42}`},
	}
	expectCreate(t, ta, "")

	cur := &leashv1alpha1.ToolApproval{}
	get := func() { t.Helper(); _ = k8s.Get(ctx, client.ObjectKeyFromObject(ta), cur) }

	for field, change := range map[string]func(){
		"tool":      func() { cur.Spec.Tool = "delete_repo" },
		"arguments": func() { cur.Spec.Arguments = `{"repo":"other"}` },
		"rule":      func() { cur.Spec.Rule = "some-rule" },
		"expiresAt": func() { later := metav1.NewTime(time.Now().Add(time.Hour)); cur.Spec.ExpiresAt = &later },
	} {
		get()
		change()
		if err := k8s.Update(ctx, cur); err == nil || !strings.Contains(err.Error(), "only decision, reason, decidedBy and decidedAt can be changed") {
			t.Fatalf("changing %s must be refused, got %v", field, err)
		}
	}

	get()
	cur.Spec.Reason = "looked at the diff"
	if err := k8s.Update(ctx, cur); err != nil {
		t.Fatalf("adding a reason: %v", err)
	}

	get()
	cur.Spec.Decision = "Maybe"
	if err := k8s.Update(ctx, cur); err == nil {
		t.Fatal("an unknown decision must be refused")
	}

	get()
	cur.Spec.Decision = leashv1alpha1.DecisionApproved
	if err := k8s.Update(ctx, cur); err != nil {
		t.Fatalf("approving: %v", err)
	}

	get()
	cur.Spec.Decision = leashv1alpha1.DecisionDenied
	if err := k8s.Update(ctx, cur); err == nil || !strings.Contains(err.Error(), "decision is final") {
		t.Fatalf("changing a made decision must be refused, got %v", err)
	}
}

// TestKubernetesBackendAgainstAPIServer runs the AgentPolicy reconciler with the
// NetworkPolicy backend, so the API server validates what Leash generates.
func TestKubernetesBackendAgainstAPIServer(t *testing.T) {
	ctx := context.Background()
	gw := &controller.GatewayTarget{Namespace: "leash-system", Labels: map[string]string{"app.kubernetes.io/name": "leash-gateway"}, Port: 8080}
	r := &controller.AgentPolicyReconciler{Client: k8s, Scheme: scheme, Recorder: record.NewFakeRecorder(50), Backend: &controller.KubernetesBackend{Gateway: gw}}

	p := validPolicy("reconciled")
	if err := k8s.Create(ctx, p); err != nil {
		t.Fatal(err)
	}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: p.Name}}
	reconcile := func() {
		t.Helper()
		if _, err := r.Reconcile(ctx, req); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
	}

	reconcile()
	np := &networkingv1.NetworkPolicy{}
	if err := k8s.Get(ctx, types.NamespacedName{Namespace: ns, Name: "leash-reconciled"}, np); err != nil {
		t.Fatalf("NetworkPolicy not created: %v", err)
	}
	// DNS + MCP endpoint + gateway + CIDR (the FQDN rule fails closed)
	if len(np.Spec.Egress) != 4 {
		t.Fatalf("want 4 egress rules, got %d: %+v", len(np.Spec.Egress), np.Spec.Egress)
	}
	got := &leashv1alpha1.AgentPolicy{}
	if err := k8s.Get(ctx, req.NamespacedName, got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != leashv1alpha1.PhaseEnforced || got.Status.ObservedGeneration != got.Generation {
		t.Fatalf("status = %+v", got.Status)
	}

	// Freeze: the generated policy is rewritten to deny all egress.
	got.Spec.Frozen = true
	if err := k8s.Update(ctx, got); err != nil {
		t.Fatal(err)
	}
	reconcile()
	if err := k8s.Get(ctx, types.NamespacedName{Namespace: ns, Name: "leash-reconciled"}, np); err != nil {
		t.Fatal(err)
	}
	if len(np.Spec.Egress) != 0 {
		t.Fatalf("frozen NetworkPolicy must have no allow rules, got %+v", np.Spec.Egress)
	}
	if err := k8s.Get(ctx, req.NamespacedName, got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != leashv1alpha1.PhaseFrozen {
		t.Fatalf("phase = %s", got.Status.Phase)
	}
}

func TestAgentRunAgainstAPIServer(t *testing.T) {
	ctx := context.Background()
	store := &gateway.KubeRunStore{Client: k8s}
	now := metav1.NewTime(time.Now().UTC().Truncate(time.Second))
	run := &leashv1alpha1.AgentRun{
		ObjectMeta: metav1.ObjectMeta{Name: "agent-0", Namespace: ns},
		Spec:       leashv1alpha1.AgentRunSpec{Policy: "claude", Pod: "agent-0", PodUID: "uid-1"},
		Status: leashv1alpha1.AgentRunStatus{
			StartedAt: &now, LastActivity: &now, ModelCalls: 2, ToolCalls: 1, Denied: 1,
			Tokens:     leashv1alpha1.TokenCounts{Input: 10, Output: 5, Total: 15},
			Models:     []leashv1alpha1.ModelUsage{{Name: "claude-sonnet-4-5", Calls: 2, InputTokens: 10, OutputTokens: 5}},
			Tools:      []leashv1alpha1.ToolUsage{{Server: "github", Name: "get_issue", Calls: 1}},
			LastDenial: &leashv1alpha1.Denial{Time: now, Kind: "mcp", Target: "github/delete_repo", Reason: "denied"},
		},
	}
	if err := store.Add(ctx, run); err != nil {
		t.Fatalf("add: %v", err)
	}
	// A second add patches status again (the run already exists).
	run.Status = leashv1alpha1.AgentRunStatus{ModelCalls: 1}
	if err := store.Add(ctx, run); err != nil {
		t.Fatalf("second add: %v", err)
	}
	got := &leashv1alpha1.AgentRun{}
	if err := k8s.Get(ctx, types.NamespacedName{Namespace: ns, Name: "agent-0"}, got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != leashv1alpha1.RunRunning || got.Status.ModelCalls != 3 || got.Status.Tokens.Total != 15 ||
		len(got.Status.Models) != 1 || len(got.Status.Tools) != 1 || got.Status.LastDenial == nil {
		t.Fatalf("status = %+v", got.Status)
	}

	got.Spec.Policy = "other"
	if err := k8s.Update(ctx, got); err == nil || !strings.Contains(err.Error(), "spec is immutable") {
		t.Fatalf("want spec immutable, got %v", err)
	}

	// A denial's kind is model or mcp.
	if err := k8s.Get(ctx, types.NamespacedName{Namespace: ns, Name: "agent-0"}, got); err != nil {
		t.Fatal(err)
	}
	bad := got.DeepCopy()
	bad.Status.LastDenial.Kind = "other"
	if err := k8s.Status().Update(ctx, bad); err == nil || !strings.Contains(err.Error(), "kind") {
		t.Fatalf("want an invalid denial kind refused, got %v", err)
	}

	// No pod named agent-0 exists: the operator completes the run.
	r := &controller.AgentRunReconciler{Client: k8s, Retention: time.Hour}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: "agent-0"}}); err != nil {
		t.Fatal(err)
	}
	if err := k8s.Get(ctx, types.NamespacedName{Namespace: ns, Name: "agent-0"}, got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != leashv1alpha1.RunCompleted || got.Status.EndedAt == nil || got.Status.ModelCalls != 3 {
		t.Fatalf("after reconcile: %+v", got.Status)
	}
}

// Defaults live in the schema, so the stored object shows what applies.
func TestSchemaDefaults(t *testing.T) {
	ctx := context.Background()
	p := validPolicy("defaults")
	p.Spec.Egress.DNS = &leashv1alpha1.DNSServer{}
	p.Spec.MCP = &leashv1alpha1.MCPPolicy{Servers: []leashv1alpha1.MCPServerRule{{Name: "github"}}}
	expectCreate(t, p, "")
	got := &leashv1alpha1.AgentPolicy{}
	if err := k8s.Get(ctx, client.ObjectKeyFromObject(p), got); err != nil {
		t.Fatal(err)
	}
	if ports := got.Spec.Egress.FQDNs[0].Ports; len(ports) != 1 || ports[0] != 443 {
		t.Errorf("fqdns[0].ports = %v, want [443]", ports)
	}
	if ports := got.Spec.Egress.CIDRs[0].Ports; len(ports) != 0 {
		t.Errorf("cidrs[0].ports = %v, want none (all ports)", ports)
	}
	if d := got.Spec.Egress.DNS; d.Namespace != "kube-system" || d.MatchLabels["k8s-app"] != "kube-dns" {
		t.Errorf("dns = %+v", d)
	}
	if to := got.Spec.MCP.ApprovalTimeout; to == nil || to.Duration != 5*time.Minute {
		t.Errorf("approvalTimeout = %v", to)
	}
	r := got.Spec.MCP.Redaction
	if r == nil || r.Enabled == nil || !*r.Enabled || r.Action != leashv1alpha1.RedactReplace ||
		len(r.Detectors) != 1 || r.Detectors[0] != "default" {
		t.Errorf("redaction = %+v", r)
	}

	id := validIdentity("defaults")
	id.Spec.Vault.TTL = nil
	expectCreate(t, id, "")
	gotID := &leashv1alpha1.AgentIdentity{}
	if err := k8s.Get(ctx, client.ObjectKeyFromObject(id), gotID); err != nil {
		t.Fatal(err)
	}
	if v := gotID.Spec.Vault; v.TTL == nil || v.TTL.Duration != 15*time.Minute || v.AuthMethod != "kubernetes" {
		t.Errorf("vault = ttl %v, authMethod %q", v.TTL, v.AuthMethod)
	}
}
