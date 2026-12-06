/*
Copyright 2026 simplyzee.
*/

package controller

import (
	"context"
	"testing"

	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	leashv1alpha1 "github.com/simplyzee/leash/api/v1alpha1"
	"github.com/simplyzee/leash/internal/audit"
)

func newTestReconciler(t *testing.T, backend Backend, objs ...client.Object) (*AgentPolicyReconciler, client.Client) {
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
		WithStatusSubresource(&leashv1alpha1.AgentPolicy{}).
		Build()
	return &AgentPolicyReconciler{
		Client:   c,
		Scheme:   scheme,
		Recorder: record.NewFakeRecorder(20),
		Backend:  backend,
	}, c
}

func reconcileOnce(t *testing.T, r *AgentPolicyReconciler, p *leashv1alpha1.AgentPolicy) {
	t.Helper()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: p.Name, Namespace: p.Namespace}}
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
}

func getPolicy(t *testing.T, c client.Client, p *leashv1alpha1.AgentPolicy) *leashv1alpha1.AgentPolicy {
	t.Helper()
	got := &leashv1alpha1.AgentPolicy{}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(p), got); err != nil {
		t.Fatal(err)
	}
	return got
}

func getGenerated(t *testing.T, c client.Client, b Backend, p *leashv1alpha1.AgentPolicy) client.Object {
	t.Helper()
	obj := b.NewObject()
	key := types.NamespacedName{Name: PolicyObjectName(p), Namespace: p.Namespace}
	if err := c.Get(context.Background(), key, obj); err != nil {
		t.Fatalf("get generated policy: %v", err)
	}
	return obj
}

func setFrozen(t *testing.T, c client.Client, p *leashv1alpha1.AgentPolicy, frozen bool) {
	t.Helper()
	cur := getPolicy(t, c, p)
	cur.Spec.Frozen = frozen
	if err := c.Update(context.Background(), cur); err != nil {
		t.Fatal(err)
	}
}

func assertOwned(t *testing.T, obj client.Object, p *leashv1alpha1.AgentPolicy) {
	t.Helper()
	refs := obj.GetOwnerReferences()
	if len(refs) != 1 || refs[0].Name != p.Name || refs[0].Kind != "AgentPolicy" || refs[0].Controller == nil || !*refs[0].Controller {
		t.Fatalf("want controller owner reference to AgentPolicy %s, got %#v", p.Name, refs)
	}
	if obj.GetLabels()[ManagedByLabel] != ManagedByValue || obj.GetLabels()[PolicyLabel] != p.Name {
		t.Fatalf("missing leash labels: %v", obj.GetLabels())
	}
}

func assertCondition(t *testing.T, p *leashv1alpha1.AgentPolicy, condType string, want metav1.ConditionStatus) {
	t.Helper()
	cond := meta.FindStatusCondition(p.Status.Conditions, condType)
	if cond == nil || cond.Status != want {
		t.Fatalf("condition %s: want %s, got %#v", condType, want, cond)
	}
}

func TestReconcileCiliumFreezeAndRelease(t *testing.T) {
	policy := newPolicy(nil)
	backend := &CiliumBackend{ClusterDomain: "cluster.local"}
	r, c := newTestReconciler(t, backend, policy)
	sink := &auditSink{}
	r.Audit = sink

	reconcileOnce(t, r, policy)
	cnp := getGenerated(t, c, backend, policy).(*unstructured.Unstructured)
	assertOwned(t, cnp, policy)
	if _, found, _ := unstructured.NestedSlice(cnp.Object, "spec", "egress"); !found {
		t.Fatal("want egress allowlist")
	}
	got := getPolicy(t, c, policy)
	if got.Status.Phase != leashv1alpha1.PhaseEnforced || got.Status.Backend != "cilium" || got.Status.NetworkPolicy != "leash-claude" {
		t.Fatalf("unexpected status: %#v", got.Status)
	}
	assertCondition(t, got, leashv1alpha1.ConditionReady, metav1.ConditionTrue)
	assertCondition(t, got, leashv1alpha1.ConditionDegraded, metav1.ConditionFalse)

	setFrozen(t, c, policy, true)
	reconcileOnce(t, r, policy)
	cnp = getGenerated(t, c, backend, policy).(*unstructured.Unstructured)
	if _, found, _ := unstructured.NestedSlice(cnp.Object, "spec", "egress"); found {
		t.Fatal("frozen policy must not keep allow rules")
	}
	if _, found, _ := unstructured.NestedSlice(cnp.Object, "spec", "egressDeny"); !found {
		t.Fatal("frozen policy must deny all egress")
	}
	got = getPolicy(t, c, policy)
	if got.Status.Phase != leashv1alpha1.PhaseFrozen || got.Status.FrozenAt == nil {
		t.Fatalf("want Frozen with frozenAt, got %#v", got.Status)
	}

	setFrozen(t, c, policy, false)
	reconcileOnce(t, r, policy)
	got = getPolicy(t, c, policy)
	if got.Status.Phase != leashv1alpha1.PhaseEnforced || got.Status.FrozenAt != nil {
		t.Fatalf("want Enforced without frozenAt, got %#v", got.Status)
	}

	reconcileOnce(t, r, policy) // no change: no audit line
	if len(sink.events) != 2 || sink.events[0].Action != audit.ActionFreeze || sink.events[1].Action != audit.ActionUnfreeze ||
		sink.events[0].Policy != "claude" || sink.events[0].Source != "operator" {
		t.Fatalf("audit events = %+v", sink.events)
	}
}

type auditSink struct{ events []audit.Event }

func (s *auditSink) Record(e audit.Event) { s.events = append(s.events, e) }

func TestReconcileKubernetesFallback(t *testing.T) {
	policy := newPolicy(nil)
	backend := &KubernetesBackend{}
	r, c := newTestReconciler(t, backend, policy)

	reconcileOnce(t, r, policy)
	np := getGenerated(t, c, backend, policy).(*networkingv1.NetworkPolicy)
	assertOwned(t, np, policy)
	if len(np.Spec.Egress) != 3 {
		t.Fatalf("want DNS, endpoint and CIDR rules, got %#v", np.Spec.Egress)
	}

	got := getPolicy(t, c, policy)
	if got.Status.Backend != "kubernetes" || got.Status.Phase != leashv1alpha1.PhaseEnforced {
		t.Fatalf("unexpected status: %#v", got.Status)
	}
	assertCondition(t, got, leashv1alpha1.ConditionReady, metav1.ConditionTrue)
	// The FQDN rule cannot be enforced without Cilium.
	assertCondition(t, got, leashv1alpha1.ConditionDegraded, metav1.ConditionTrue)

	setFrozen(t, c, policy, true)
	reconcileOnce(t, r, policy)
	np = getGenerated(t, c, backend, policy).(*networkingv1.NetworkPolicy)
	if len(np.Spec.Egress) != 0 {
		t.Fatalf("frozen NetworkPolicy must have no allow rules, got %#v", np.Spec.Egress)
	}
	if got := getPolicy(t, c, policy); got.Status.Phase != leashv1alpha1.PhaseFrozen {
		t.Fatalf("want Frozen, got %s", got.Status.Phase)
	}
}

func TestReconcileInvalidPolicyReportsError(t *testing.T) {
	policy := newPolicy(func(p *leashv1alpha1.AgentPolicy) { p.Spec.AgentSelector = metav1.LabelSelector{} })
	backend := &KubernetesBackend{}
	r, c := newTestReconciler(t, backend, policy)

	reconcileOnce(t, r, policy)

	got := getPolicy(t, c, policy)
	if got.Status.Phase != leashv1alpha1.PhaseError {
		t.Fatalf("want Error phase, got %q", got.Status.Phase)
	}
	assertCondition(t, got, leashv1alpha1.ConditionReady, metav1.ConditionFalse)

	err := c.Get(context.Background(), types.NamespacedName{Name: PolicyObjectName(policy), Namespace: policy.Namespace}, &networkingv1.NetworkPolicy{})
	if !apierrors.IsNotFound(err) {
		t.Fatalf("no policy should be generated for an invalid spec, got err=%v", err)
	}
}

// The gateway writes status.usage while the operator reconciles. The operator's
// status write must neither overwrite it nor fail on the newer resourceVersion.
func TestReconcileKeepsGatewayStatus(t *testing.T) {
	p := newPolicy(nil)
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := leashv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	gatewayWrote := false
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(p).
		WithStatusSubresource(&leashv1alpha1.AgentPolicy{}).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if err := cl.Get(ctx, key, obj, opts...); err != nil {
					return err
				}
				if _, ok := obj.(*leashv1alpha1.AgentPolicy); ok && !gatewayWrote {
					// Just after the operator reads the policy, the gateway
					// records usage.
					gatewayWrote = true
					cur := &leashv1alpha1.AgentPolicy{}
					if err := cl.Get(ctx, key, cur); err != nil {
						return err
					}
					patch := []byte(`{"status":{"usage":{"day":"2026-12-06","totalTokens":42}}}`)
					return cl.Status().Patch(ctx, cur, client.RawPatch(types.MergePatchType, patch))
				}
				return nil
			},
		}).
		Build()
	r := &AgentPolicyReconciler{Client: c, Scheme: scheme, Recorder: record.NewFakeRecorder(20), Backend: &CiliumBackend{ClusterDomain: "cluster.local"}}

	reconcileOnce(t, r, p)
	got := getPolicy(t, c, p)
	if !gatewayWrote {
		t.Fatal("the simulated gateway write didn't happen")
	}
	if got.Status.Usage == nil || got.Status.Usage.TotalTokens != 42 {
		t.Fatalf("the gateway's usage was lost: %+v", got.Status.Usage)
	}
	if got.Status.Phase != leashv1alpha1.PhaseEnforced {
		t.Fatalf("the operator's status wasn't written: phase %q", got.Status.Phase)
	}
}
