/*
Copyright 2026 simplyzee.
*/

package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	leashv1alpha1 "github.com/simplyzee/leash/api/v1alpha1"
	"github.com/simplyzee/leash/internal/vault"
)

// fakeVault is an in-memory VaultClient.
type fakeVault struct {
	policies  map[string]string
	roles     map[string]vault.KubernetesRole // "<mount>/<name>"
	jwtRoles  map[string]vault.JWTRole        // "<mount>/<name>"
	entities  map[string]*fakeEntity          // by id
	nextID    int
	failWith  error
	revoked   []string
	revokeErr error
}

func (f *fakeVault) RevokePrefix(_ context.Context, prefix string) error {
	if f.revokeErr != nil {
		return f.revokeErr
	}
	f.revoked = append(f.revoked, prefix)
	return nil
}

type fakeEntity struct {
	name, alias string
	disabled    bool
}

func newFakeVault() *fakeVault {
	return &fakeVault{policies: map[string]string{}, roles: map[string]vault.KubernetesRole{},
		jwtRoles: map[string]vault.JWTRole{}, entities: map[string]*fakeEntity{}}
}

func (f *fakeVault) PutPolicy(_ context.Context, name, rules string) error {
	if f.failWith != nil {
		return f.failWith
	}
	f.policies[name] = rules
	return nil
}

func (f *fakeVault) DeletePolicy(_ context.Context, name string) error {
	delete(f.policies, name)
	return nil
}

func (f *fakeVault) PutKubernetesRole(_ context.Context, mount, name string, role vault.KubernetesRole) error {
	f.roles[mount+"/"+name] = role
	return nil
}

func (f *fakeVault) PutJWTRole(_ context.Context, mount, name string, role vault.JWTRole) error {
	f.jwtRoles[mount+"/"+name] = role
	return nil
}

func (f *fakeVault) DeleteAuthRole(_ context.Context, mount, name string) error {
	delete(f.roles, mount+"/"+name)
	delete(f.jwtRoles, mount+"/"+name)
	return nil
}

func (f *fakeVault) EnsureEntity(_ context.Context, name, _, alias string, _ map[string]string) (vault.Entity, error) {
	for id, e := range f.entities {
		if e.alias == alias {
			return vault.Entity{ID: id, Created: e.name == name}, nil
		}
	}
	f.nextID++
	id := fmt.Sprintf("entity-%d", f.nextID)
	f.entities[id] = &fakeEntity{name: name, alias: alias}
	return vault.Entity{ID: id, Created: true}, nil
}

func (f *fakeVault) SetEntityDisabled(_ context.Context, id string, disabled bool) error {
	e, ok := f.entities[id]
	if !ok {
		return fmt.Errorf("entity %s not found", id)
	}
	e.disabled = disabled
	return nil
}

func (f *fakeVault) DeleteEntity(_ context.Context, id string) error {
	delete(f.entities, id)
	return nil
}

func newIdentity(mutate func(*leashv1alpha1.AgentIdentity)) *leashv1alpha1.AgentIdentity {
	id := &leashv1alpha1.AgentIdentity{
		ObjectMeta: metav1.ObjectMeta{Name: "claude", Namespace: "agents"},
		Spec: leashv1alpha1.AgentIdentitySpec{
			ServiceAccountName: "claude-agent",
			PolicyRef:          &leashv1alpha1.PolicyReference{Name: "claude"},
			Vault: &leashv1alpha1.VaultSpec{
				TTL:         &metav1.Duration{Duration: 10 * time.Minute},
				SecretPaths: []string{"secret/data/agents/claude/github-token", "database/creds/readonly"},
			},
		},
	}
	if mutate != nil {
		mutate(id)
	}
	return id
}

func newIdentityReconciler(t *testing.T, v VaultClient, objs ...client.Object) (*AgentIdentityReconciler, client.Client) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := leashv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(objs...).
		WithStatusSubresource(&leashv1alpha1.AgentIdentity{}, &leashv1alpha1.AgentPolicy{}).
		WithIndex(&leashv1alpha1.AgentIdentity{}, PolicyRefIndex, IndexIdentityByPolicyRef).
		Build()
	return &AgentIdentityReconciler{Client: c, Scheme: scheme, Recorder: record.NewFakeRecorder(50), Vault: v,
		VaultAllowedPaths: []string{"secret/data/agents/", "database/creds/", "aws/creds/"}}, c
}

func reconcileIdentity(t *testing.T, r *AgentIdentityReconciler, id *leashv1alpha1.AgentIdentity) {
	t.Helper()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: id.Name, Namespace: id.Namespace}}
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
}

func getIdentity(t *testing.T, c client.Client, id *leashv1alpha1.AgentIdentity) *leashv1alpha1.AgentIdentity {
	t.Helper()
	got := &leashv1alpha1.AgentIdentity{}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(id), got); err != nil {
		t.Fatal(err)
	}
	return got
}

func setPolicyFrozen(t *testing.T, c client.Client, name, ns string, frozen bool) {
	t.Helper()
	p := &leashv1alpha1.AgentPolicy{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: name, Namespace: ns}, p); err != nil {
		t.Fatal(err)
	}
	p.Spec.Frozen = frozen
	if err := c.Update(context.Background(), p); err != nil {
		t.Fatal(err)
	}
}

func TestIdentityLifecycle(t *testing.T) {
	ctx := context.Background()
	v := newFakeVault()
	id := newIdentity(nil)
	policy := newPolicy(nil) // agents/claude
	r, c := newIdentityReconciler(t, v, id, policy)

	// Create: ServiceAccount, finalizer and Vault objects.
	reconcileIdentity(t, r, id)

	sa := &corev1.ServiceAccount{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: "agents", Name: "claude-agent"}, sa); err != nil {
		t.Fatalf("ServiceAccount not created: %v", err)
	}
	if refs := sa.GetOwnerReferences(); len(refs) != 1 || refs[0].Name != "claude" {
		t.Fatalf("ServiceAccount owner refs: %#v", refs)
	}

	got := getIdentity(t, c, id)
	if !controllerutil.ContainsFinalizer(got, IdentityFinalizer) {
		t.Fatal("finalizer not added")
	}
	if got.Status.Phase != leashv1alpha1.PhaseActive {
		t.Fatalf("phase = %q", got.Status.Phase)
	}
	assertIdentityReady(t, got, metav1.ConditionTrue)

	const name = "leash.agents.claude"
	vs := got.Status.Vault
	if vs == nil || vs.Role != name || vs.Policy != name || vs.AuthMount != "kubernetes" || vs.EntityAlias != "agents/claude-agent" || !vs.EntityManaged {
		t.Fatalf("status.vault = %#v", vs)
	}
	role, ok := v.roles["kubernetes/"+name]
	if !ok || role.TTL != 10*time.Minute || role.ServiceAccountNames[0] != "claude-agent" || role.Namespaces[0] != "agents" || role.Policies[0] != name {
		t.Fatalf("role = %#v (found %v)", role, ok)
	}
	if hcl := v.policies[name]; !strings.Contains(hcl, `path "secret/data/agents/claude/github-token"`) {
		t.Fatalf("policy = %q", hcl)
	}
	if e := v.entities[vs.EntityID]; e == nil || e.disabled {
		t.Fatalf("entity should exist and be enabled: %#v", e)
	}

	// The AgentPolicy kill switch reaches the identity.
	setPolicyFrozen(t, c, "claude", "agents", true)
	if reqs := r.identitiesForPolicy(ctx, policy); len(reqs) != 1 || reqs[0].Name != "claude" {
		t.Fatalf("identitiesForPolicy = %v", reqs)
	}
	reconcileIdentity(t, r, id)
	got = getIdentity(t, c, id)
	if got.Status.Phase != leashv1alpha1.PhaseFrozen || got.Status.FrozenAt == nil {
		t.Fatalf("want Frozen with frozenAt, got %#v", got.Status)
	}
	if !v.entities[vs.EntityID].disabled {
		t.Fatal("entity should be disabled while frozen")
	}

	setPolicyFrozen(t, c, "claude", "agents", false)
	reconcileIdentity(t, r, id)
	got = getIdentity(t, c, id)
	if got.Status.Phase != leashv1alpha1.PhaseActive || got.Status.FrozenAt != nil || v.entities[vs.EntityID].disabled {
		t.Fatalf("want Active and entity enabled, got %#v", got.Status)
	}

	// Delete: Vault objects removed, then the finalizer.
	if err := c.Delete(ctx, got); err != nil {
		t.Fatal(err)
	}
	reconcileIdentity(t, r, id)
	if len(v.policies) != 0 || len(v.roles) != 0 || len(v.entities) != 0 {
		t.Fatalf("vault not cleaned up: policies=%v roles=%v entities=%v", v.policies, v.roles, v.entities)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(id), &leashv1alpha1.AgentIdentity{}); !apierrors.IsNotFound(err) {
		t.Fatalf("identity should be gone, got %v", err)
	}
}

func TestIdentityAdoptedEntityIsReenabledNotDeleted(t *testing.T) {
	ctx := context.Background()
	v := newFakeVault()
	// Vault already made an entity on an earlier login.
	v.entities["vault-made"] = &fakeEntity{name: "entity_1234", alias: "agents/claude-agent", disabled: true}
	id := newIdentity(func(id *leashv1alpha1.AgentIdentity) { id.Spec.PolicyRef = nil })
	r, c := newIdentityReconciler(t, v, id)

	reconcileIdentity(t, r, id)
	got := getIdentity(t, c, id)
	if got.Status.Vault.EntityID != "vault-made" || got.Status.Vault.EntityManaged {
		t.Fatalf("want adopted entity, got %#v", got.Status.Vault)
	}
	if v.entities["vault-made"].disabled {
		t.Fatal("adopted entity should be enabled")
	}

	if err := c.Delete(ctx, got); err != nil {
		t.Fatal(err)
	}
	reconcileIdentity(t, r, id)
	if _, ok := v.entities["vault-made"]; !ok {
		t.Fatal("adopted entity must not be deleted")
	}
}

func TestIdentityKeepsExistingServiceAccount(t *testing.T) {
	existing := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "claude-agent", Namespace: "agents", Labels: map[string]string{"team": "ai"}}}
	id := newIdentity(func(id *leashv1alpha1.AgentIdentity) { id.Spec.PolicyRef = nil })
	r, c := newIdentityReconciler(t, newFakeVault(), id, existing)

	reconcileIdentity(t, r, id)
	sa := &corev1.ServiceAccount{}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(existing), sa); err != nil {
		t.Fatal(err)
	}
	if len(sa.OwnerReferences) != 0 || sa.Labels[ManagedByLabel] != "" {
		t.Fatalf("existing ServiceAccount must not be taken over: %#v", sa.ObjectMeta)
	}
}

func TestIdentityWithoutVaultConfigured(t *testing.T) {
	id := newIdentity(nil)
	r, c := newIdentityReconciler(t, nil, id, newPolicy(nil))

	reconcileIdentity(t, r, id)
	got := getIdentity(t, c, id)
	assertIdentityReason(t, got, metav1.ConditionFalse, ReasonVaultNotConfigured)
	if controllerutil.ContainsFinalizer(got, IdentityFinalizer) {
		t.Fatal("no finalizer without Vault")
	}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "agents", Name: "claude-agent"}, &corev1.ServiceAccount{}); err != nil {
		t.Fatalf("ServiceAccount should still be created: %v", err)
	}
}

func TestIdentityMissingPolicyRef(t *testing.T) {
	v := newFakeVault()
	id := newIdentity(nil) // policyRef claude does not exist
	r, c := newIdentityReconciler(t, v, id)

	reconcileIdentity(t, r, id)
	got := getIdentity(t, c, id)
	assertIdentityReason(t, got, metav1.ConditionFalse, ReasonPolicyNotFound)
	if e := v.entities[got.Status.Vault.EntityID]; e == nil || e.disabled {
		t.Fatal("entity should still be set up and enabled")
	}
}

func TestIdentityVaultErrorIsReported(t *testing.T) {
	v := newFakeVault()
	v.failWith = fmt.Errorf("permission denied")
	id := newIdentity(func(id *leashv1alpha1.AgentIdentity) { id.Spec.PolicyRef = nil })
	r, c := newIdentityReconciler(t, v, id)

	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: id.Name, Namespace: id.Namespace}}
	if _, err := r.Reconcile(context.Background(), req); err == nil {
		t.Fatal("want error to trigger a retry")
	}
	assertIdentityReason(t, getIdentity(t, c, id), metav1.ConditionFalse, ReasonVaultError)
}

func TestValidateIdentity(t *testing.T) {
	cases := map[string]struct {
		paths   []string
		revoke  []string
		ttl     time.Duration
		wantErr string
	}{
		"valid":          {paths: []string{"secret/data/a", "kv/+/b/*"}},
		"sys path":       {paths: []string{"sys/policies/acl/root"}, wantErr: "not allowed"},
		"auth path":      {paths: []string{"auth/token/create"}, wantErr: "not allowed"},
		"leading glob":   {paths: []string{"*"}, wantErr: "must be <mount>/<path>"},
		"glob mount":     {paths: []string{"*/data"}, wantErr: "must be <mount>/<path>"},
		"hcl injection":  {paths: []string{`secret/x" {} path "sys/*`}, wantErr: "must be <mount>/<path>"},
		"no paths":       {paths: nil, wantErr: "at least one path"},
		"ttl too long":   {paths: []string{"secret/a"}, ttl: 48 * time.Hour, wantErr: "between 1m and 24h"},
		"leading slash":  {paths: []string{"/secret/a"}, wantErr: "must be <mount>/<path>"},
		"revoke ok":      {paths: []string{"database/creds/claude"}, revoke: []string{"database/creds/claude"}},
		"revoke outside": {paths: []string{"database/creds/claude"}, revoke: []string{"database/creds/other"}, wantErr: "under one"},
		"revoke sys":     {paths: []string{"secret/a"}, revoke: []string{"sys/leases"}, wantErr: "not allowed"},
		"revoke glob":    {paths: []string{"aws/creds/*"}, revoke: []string{"aws/creds/*"}, wantErr: "must be <mount>/<path>"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			id := newIdentity(func(id *leashv1alpha1.AgentIdentity) {
				id.Spec.Vault.SecretPaths = tc.paths
				id.Spec.Vault.RevokeOnFreeze = tc.revoke
				if tc.ttl != 0 {
					id.Spec.Vault.TTL = &metav1.Duration{Duration: tc.ttl}
				}
			})
			err := ValidateIdentity(id)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("want error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestVaultPolicyHCL(t *testing.T) {
	id := newIdentity(func(id *leashv1alpha1.AgentIdentity) {
		id.Spec.Vault.SecretPaths = []string{"secret/data/b", "secret/data/a", "secret/data/b"}
	})
	want := `# Managed by Leash AgentIdentity agents/claude. Do not edit.

path "secret/data/a" {
  capabilities = ["read"]
}

path "secret/data/b" {
  capabilities = ["read"]
}
`
	if got := VaultPolicyHCL(id); got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

func assertIdentityReady(t *testing.T, id *leashv1alpha1.AgentIdentity, want metav1.ConditionStatus) {
	t.Helper()
	for _, c := range id.Status.Conditions {
		if c.Type == leashv1alpha1.ConditionReady {
			if c.Status != want {
				t.Fatalf("Ready = %s (%s: %s), want %s", c.Status, c.Reason, c.Message, want)
			}
			return
		}
	}
	t.Fatal("no Ready condition")
}

func assertIdentityReason(t *testing.T, id *leashv1alpha1.AgentIdentity, status metav1.ConditionStatus, reason string) {
	t.Helper()
	for _, c := range id.Status.Conditions {
		if c.Type == leashv1alpha1.ConditionReady {
			if c.Status != status || c.Reason != reason {
				t.Fatalf("Ready = %s/%s (%s), want %s/%s", c.Status, c.Reason, c.Message, status, reason)
			}
			return
		}
	}
	t.Fatal("no Ready condition")
}

func TestFreezeRevokesLeases(t *testing.T) {
	v := newFakeVault()
	id := newIdentity(func(id *leashv1alpha1.AgentIdentity) {
		id.Spec.Vault.SecretPaths = []string{"database/creds/claude-agent", "aws/creds/*"}
		id.Spec.Vault.RevokeOnFreeze = []string{"database/creds/claude-agent", "aws/creds/claude"}
	})
	r, c := newIdentityReconciler(t, v, id, newPolicy(nil))
	reconcileIdentity(t, r, id)
	if len(v.revoked) != 0 {
		t.Fatal("nothing is revoked while active")
	}

	setPolicyFrozen(t, c, "claude", "agents", true)
	v.revokeErr = errors.New("permission denied")
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(id)}); err == nil {
		t.Fatal("a failed revocation should be retried")
	}
	got := getIdentity(t, c, id)
	if got.Status.Phase != leashv1alpha1.PhaseFrozen || got.Status.LeasesRevokedAt != nil {
		t.Fatalf("after failure: %+v", got.Status)
	}
	assertIdentityReady(t, got, metav1.ConditionFalse)

	v.revokeErr = nil
	reconcileIdentity(t, r, id)
	if strings.Join(v.revoked, ",") != "database/creds/claude-agent,aws/creds/claude" {
		t.Fatalf("revoked = %v", v.revoked)
	}
	got = getIdentity(t, c, id)
	if got.Status.LeasesRevokedAt == nil || got.Status.Phase != leashv1alpha1.PhaseFrozen {
		t.Fatalf("status = %+v", got.Status)
	}
	assertIdentityReady(t, got, metav1.ConditionTrue)

	// Once per freeze.
	reconcileIdentity(t, r, id)
	if len(v.revoked) != 2 {
		t.Fatalf("revoked again: %v", v.revoked)
	}

	// Unfreeze clears it, so the next freeze revokes again.
	setPolicyFrozen(t, c, "claude", "agents", false)
	reconcileIdentity(t, r, id)
	if got := getIdentity(t, c, id); got.Status.LeasesRevokedAt != nil {
		t.Fatal("unfreeze should clear leasesRevokedAt")
	}
	setPolicyFrozen(t, c, "claude", "agents", true)
	reconcileIdentity(t, r, id)
	if len(v.revoked) != 4 {
		t.Fatalf("second freeze: %v", v.revoked)
	}
}

func TestLeasePrefixAllowed(t *testing.T) {
	paths := []string{"database/creds/claude", "aws/creds/*", "kv/+/x/*"}
	for prefix, want := range map[string]bool{
		"database/creds/claude":     true,
		"database/creds/claude/abc": true,
		"database/creds/claudette":  false,
		"database/creds":            false,
		"aws/creds/claude":          true,
		"aws/other":                 false,
		"kv/a/x/y":                  false, // + globs must be listed exactly
	} {
		if got := LeasePrefixAllowed(paths, prefix); got != want {
			t.Errorf("LeasePrefixAllowed(%q) = %v, want %v", prefix, got, want)
		}
	}
}

func TestIdentityJWTAuth(t *testing.T) {
	v := newFakeVault()
	id := newIdentity(func(id *leashv1alpha1.AgentIdentity) { id.Spec.Vault.AuthMethod = AuthMethodJWT })
	r, c := newIdentityReconciler(t, v, id, newPolicy(nil))
	reconcileIdentity(t, r, id)

	const name = "leash.agents.claude"
	got := getIdentity(t, c, id)
	vs := got.Status.Vault
	if vs == nil || vs.AuthMethod != AuthMethodJWT || vs.AuthMount != "jwt" ||
		vs.EntityAlias != "system:serviceaccount:agents:claude-agent" {
		t.Fatalf("status.vault = %#v", vs)
	}
	role, ok := v.jwtRoles["jwt/"+name]
	if !ok || role.Subject != "system:serviceaccount:agents:claude-agent" || role.Audience != "vault" ||
		role.TTL != 10*time.Minute || role.Policies[0] != name {
		t.Fatalf("jwt role = %#v (found %v)", role, ok)
	}
	if len(v.roles) != 0 {
		t.Fatalf("kubernetes roles = %v", v.roles)
	}

	// Switching back to Kubernetes auth moves the role.
	got.Spec.Vault.AuthMethod = ""
	if err := c.Update(context.Background(), got); err != nil {
		t.Fatal(err)
	}
	reconcileIdentity(t, r, id)
	if _, ok := v.jwtRoles["jwt/"+name]; ok {
		t.Fatal("jwt role not removed")
	}
	if _, ok := v.roles["kubernetes/"+name]; !ok {
		t.Fatal("kubernetes role not created")
	}
	if vs := getIdentity(t, c, id).Status.Vault; vs.AuthMethod != AuthMethodKubernetes || vs.EntityAlias != "agents/claude-agent" {
		t.Fatalf("status.vault = %#v", vs)
	}
}

func TestIdentityPolicyLinked(t *testing.T) {
	linked := func(t *testing.T, id *leashv1alpha1.AgentIdentity, status metav1.ConditionStatus, reason string) {
		t.Helper()
		c := meta.FindStatusCondition(id.Status.Conditions, leashv1alpha1.ConditionPolicyLinked)
		if c == nil || c.Status != status || c.Reason != reason {
			t.Fatalf("PolicyLinked = %+v, want %s/%s", c, status, reason)
		}
	}

	id := newIdentity(nil)
	r, c := newIdentityReconciler(t, newFakeVault(), id, newPolicy(nil))
	reconcileIdentity(t, r, id)
	linked(t, getIdentity(t, c, id), metav1.ConditionTrue, ReasonLinked)

	id = newIdentity(nil)
	r, c = newIdentityReconciler(t, newFakeVault(), id)
	reconcileIdentity(t, r, id)
	linked(t, getIdentity(t, c, id), metav1.ConditionFalse, ReasonPolicyNotFound)

	id = newIdentity(func(id *leashv1alpha1.AgentIdentity) { id.Spec.PolicyRef = nil })
	r, c = newIdentityReconciler(t, newFakeVault(), id)
	rec := record.NewFakeRecorder(10)
	r.Recorder = rec
	reconcileIdentity(t, r, id)
	reconcileIdentity(t, r, id) // no second warning for the same state
	linked(t, getIdentity(t, c, id), metav1.ConditionFalse, ReasonNoPolicyRef)
	warnings := 0
	for len(rec.Events) > 0 {
		if e := <-rec.Events; strings.Contains(e, ReasonNoPolicyRef) {
			warnings++
		}
	}
	if warnings != 1 {
		t.Fatalf("%d NoPolicyRef warnings, want 1", warnings)
	}
}
