/*
Copyright 2026 simplyzee.
*/

package controller

import (
	"context"
	"sort"
	"testing"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	toolscache "k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	leashv1 "github.com/simplyzee/leash/api/v1"
	"github.com/simplyzee/leash/internal/vault"
)

type fakeTokens struct {
	tokens  map[string]vault.TokenInfo
	lookups int
	revoked []string
}

func (f *fakeTokens) ListAccessors(context.Context) ([]string, error) {
	out := make([]string, 0, len(f.tokens))
	for a := range f.tokens {
		out = append(out, a)
	}
	return out, nil
}

func (f *fakeTokens) LookupAccessor(_ context.Context, a string) (vault.TokenInfo, error) {
	f.lookups++
	info, ok := f.tokens[a]
	if !ok {
		return vault.TokenInfo{}, vault.ErrTokenGone
	}
	return info, nil
}

func (f *fakeTokens) RevokeAccessor(_ context.Context, a string) error {
	delete(f.tokens, a)
	f.revoked = append(f.revoked, a)
	return nil
}

func (f *fakeTokens) add(accessor, role, podUID string, created time.Time) {
	f.tokens[accessor] = vault.TokenInfo{Accessor: accessor, Created: created,
		Meta: map[string]string{"role": role, vault.MetaPodUID: podUID, vault.MetaPodName: "pod-" + podUID}}
}

func (f *fakeTokens) takeRevoked() []string {
	r := f.revoked
	f.revoked = nil
	sort.Strings(r)
	return r
}

func sweeperIdentity(name string, method leashv1.VaultAuthMethod) *leashv1.AgentIdentity {
	return &leashv1.AgentIdentity{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "agents"},
		Spec:       leashv1.AgentIdentitySpec{ServiceAccountName: name},
		Status: leashv1.AgentIdentityStatus{Vault: &leashv1.VaultStatus{
			AuthMethod: method, Role: "leash.agents." + name}},
	}
}

func sweptPod(uid string, phase corev1.PodPhase) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "pod-" + uid, Namespace: "agents", UID: types.UID(uid)},
		Status:     corev1.PodStatus{Phase: phase},
	}
}

func TestTokenSweeper(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := leashv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		sweeperIdentity("claude", AuthMethodJWT),
		sweeperIdentity("legacy", AuthMethodKubernetes),
		sweptPod("running", corev1.PodRunning),
		sweptPod("done", corev1.PodSucceeded),
		sweptPod("leaving", corev1.PodRunning),
	).Build()

	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	v := &fakeTokens{tokens: map[string]vault.TokenInfo{}}
	v.add("a-running", "leash.agents.claude", "running", now)
	v.add("a-done", "leash.agents.claude", "done", now)
	v.add("a-leaving", "leash.agents.claude", "leaving", now)
	v.add("a-unseen-new", "leash.agents.claude", "unseen", now.Add(-time.Minute))
	v.add("a-unseen-old", "leash.agents.claude", "ghost", now.Add(-10*time.Minute))
	v.add("a-legacy", "leash.agents.legacy", "done", now.Add(-time.Hour)) // not JWT
	v.add("a-other", "some-other-role", "done", now.Add(-time.Hour))      // not Leash's
	v.add("a-nopod", "leash.agents.claude", "", now.Add(-time.Hour))      // no pod UID

	rec := record.NewFakeRecorder(20)
	s := &TokenSweeper{Client: c, Vault: v, Recorder: rec, Log: logr.Discard(),
		Grace: DefaultTokenGrace, Now: func() time.Time { return now }}

	if err := s.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if got := v.takeRevoked(); len(got) != 2 || got[0] != "a-done" || got[1] != "a-unseen-old" {
		t.Fatalf("first sweep revoked %v, want [a-done a-unseen-old]", got)
	}
	select {
	case e := <-rec.Events:
		if e == "" {
			t.Fatal("empty event")
		}
	default:
		t.Fatal("no event recorded")
	}

	// Lookups are cached: a second sweep with nothing changed looks nothing up.
	lookups := v.lookups
	if err := s.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if v.lookups != lookups || len(v.takeRevoked()) != 0 {
		t.Fatalf("second sweep: lookups %d -> %d, revoked %v", lookups, v.lookups, v.revoked)
	}

	// A pod Leash saw running is deleted: its token goes at once, even
	// though it is younger than the grace period.
	if err := c.Delete(ctx, sweptPod("leaving", corev1.PodRunning)); err != nil {
		t.Fatal(err)
	}
	if err := s.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if got := v.takeRevoked(); len(got) != 1 || got[0] != "a-leaving" {
		t.Fatalf("after delete revoked %v, want [a-leaving]", got)
	}

	// The deleted pod's JWT replayed: the new token goes at once too.
	if err := s.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	v.add("a-replayed", "leash.agents.claude", "leaving", now)
	if err := s.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if got := v.takeRevoked(); len(got) != 1 || got[0] != "a-replayed" {
		t.Fatalf("replayed JWT revoked %v, want [a-replayed]", got)
	}

	// A pod that is being deleted counts as exited.
	p := &corev1.Pod{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: "agents", Name: "pod-running"}, p); err != nil {
		t.Fatal(err)
	}
	p.Finalizers = []string{"test/hold"}
	if err := c.Update(ctx, p); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(ctx, p); err != nil {
		t.Fatal(err)
	}
	if err := s.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if got := v.takeRevoked(); len(got) != 1 || got[0] != "a-running" {
		t.Fatalf("terminating pod revoked %v, want [a-running]", got)
	}

	// A pod Leash only ever saw finished is deleted, and its JWT replayed:
	// the new token goes at once, without the grace period.
	if err := c.Delete(ctx, sweptPod("done", corev1.PodSucceeded)); err != nil {
		t.Fatal(err)
	}
	v.add("a-done-replayed", "leash.agents.claude", "done", now)
	if err := s.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if got := v.takeRevoked(); len(got) != 1 || got[0] != "a-done-replayed" {
		t.Fatalf("replayed JWT of a finished pod revoked %v, want [a-done-replayed]", got)
	}

	// The unseen token is revoked once it outlives the grace period.
	now = now.Add(DefaultTokenGrace)
	if err := s.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if got := v.takeRevoked(); len(got) != 1 || got[0] != "a-unseen-new" {
		t.Fatalf("after grace revoked %v, want [a-unseen-new]", got)
	}
	for _, a := range []string{"a-legacy", "a-other", "a-nopod"} {
		if _, ok := v.tokens[a]; !ok {
			t.Fatalf("%s should not be revoked", a)
		}
	}
}

func TestTokenSweeperWithoutJWTIdentities(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := leashv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(sweeperIdentity("legacy", AuthMethodKubernetes)).Build()
	v := &fakeTokens{tokens: map[string]vault.TokenInfo{}}
	v.add("a", "leash.agents.legacy", "x", time.Time{})
	s := &TokenSweeper{Client: c, Vault: v, Log: logr.Discard(), Grace: DefaultTokenGrace}
	if err := s.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if v.lookups != 0 {
		t.Fatalf("looked up %d tokens with no JWT identities", v.lookups)
	}
}

// fakeInformer hands the sweeper's handler to the test.
type fakeInformer struct {
	h toolscache.ResourceEventHandler
}

func (f *fakeInformer) AddEventHandler(h toolscache.ResourceEventHandler) (toolscache.ResourceEventHandlerRegistration, error) {
	f.h = h
	return nil, nil
}

// A pod that comes and goes between two sweeps is still known, from the
// informer, so a token from its JWT is revoked at once rather than after the
// grace period.
func TestTokenSweeperPodBetweenSweeps(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := leashv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(sweeperIdentity("claude", AuthMethodJWT)).Build()
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	v := &fakeTokens{tokens: map[string]vault.TokenInfo{}}
	inf := &fakeInformer{}
	s := &TokenSweeper{Client: c, Vault: v, Log: logr.Discard(), Grace: DefaultTokenGrace,
		Pods: inf, Now: func() time.Time { return now }}

	// The first sweep learns which ServiceAccounts to watch.
	if err := s.watchPods(); err != nil || inf.h == nil {
		t.Fatalf("watchPods: %v", err)
	}
	if err := s.Sweep(ctx); err != nil {
		t.Fatal(err)
	}

	short := sweptPod("short", corev1.PodRunning)
	short.Spec.ServiceAccountName = "claude"
	other := sweptPod("other", corev1.PodRunning)
	other.Spec.ServiceAccountName = "someone-else"
	inf.h.OnAdd(short, false)
	inf.h.OnDelete(toolscache.DeletedFinalStateUnknown{Key: "agents/pod-short", Obj: short})
	inf.h.OnAdd(other, false)

	v.add("a-short", "leash.agents.claude", "short", now)
	if err := s.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if got := v.takeRevoked(); len(got) != 1 || got[0] != "a-short" {
		t.Fatalf("revoked %v, want [a-short]", got)
	}
	if s.wasSeen("other") {
		t.Fatal("a pod of another ServiceAccount was recorded")
	}
}

// A pod can start, log in and be deleted before the first sweep that knows
// its identity uses JWT auth. Its token is still revoked at that sweep, not
// after the grace period.
func TestTokenSweeperPodBeforeIdentityIsWatched(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := leashv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	v := &fakeTokens{tokens: map[string]vault.TokenInfo{}}
	inf := &fakeInformer{}
	s := &TokenSweeper{Client: c, Vault: v, Log: logr.Discard(), Interval: 30 * time.Second,
		Grace: DefaultTokenGrace, Pods: inf, Now: func() time.Time { return now }}
	if err := s.watchPods(); err != nil {
		t.Fatal(err)
	}
	// No JWT identities yet.
	if err := s.Sweep(ctx); err != nil {
		t.Fatal(err)
	}

	if err := c.Create(ctx, sweeperIdentity("claude", AuthMethodJWT)); err != nil {
		t.Fatal(err)
	}
	short := sweptPod("short", corev1.PodRunning)
	short.Spec.ServiceAccountName = "claude"
	other := sweptPod("other", corev1.PodRunning)
	other.Spec.ServiceAccountName = "someone-else"
	inf.h.OnAdd(short, false)
	inf.h.OnAdd(other, false)
	inf.h.OnDelete(short)
	v.add("a-short", "leash.agents.claude", "short", now)

	now = now.Add(s.Interval)
	if err := s.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if got := v.takeRevoked(); len(got) != 1 || got[0] != "a-short" {
		t.Fatalf("revoked %v, want [a-short]", got)
	}

	// A login replayed later with the pod's JWT is revoked too.
	now = now.Add(time.Hour)
	v.add("a-replay", "leash.agents.claude", "short", now)
	if err := s.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if got := v.takeRevoked(); len(got) != 1 || got[0] != "a-replay" {
		t.Fatalf("revoked %v, want [a-replay]", got)
	}

	// Pods of other ServiceAccounts are forgotten, not kept.
	if s.wasSeen("other") || len(s.unwatched) != 0 {
		t.Fatalf("kept a pod of another ServiceAccount: %v", s.unwatched)
	}
}
