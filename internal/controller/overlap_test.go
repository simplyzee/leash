/*
Copyright 2026 simplyzee.
*/

package controller

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	leashv1 "github.com/simplyzee/leash/api/v1"
)

func agentPod(name, sa string, labels map[string]string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "agents", Labels: labels},
		Spec:       corev1.PodSpec{ServiceAccountName: sa},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
}

var agentLabels = map[string]string{"app": "claude-agent", "team": "ai"}

func egressNP(name string, selector map[string]string, rules bool) *networkingv1.NetworkPolicy {
	np := &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "agents"},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: selector},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress},
		},
	}
	if rules {
		np.Spec.Egress = []networkingv1.NetworkPolicyEgressRule{{}} // allow all
	}
	return np
}

func condition(t *testing.T, conds []metav1.Condition, typ string) *metav1.Condition {
	t.Helper()
	c := meta.FindStatusCondition(conds, typ)
	if c == nil {
		t.Fatalf("no %s condition in %+v", typ, conds)
	}
	return c
}

func TestEgressWidenedByOtherNetworkPolicies(t *testing.T) {
	policy := newPolicy(nil)
	r, c := newTestReconciler(t, &KubernetesBackend{}, policy,
		agentPod("claude-0", "claude-agent", agentLabels),
		egressNP("allow-all-egress", map[string]string{"team": "ai"}, true), // widens
		egressNP("deny-egress", map[string]string{"team": "ai"}, false),     // deny-all: doesn't widen
		egressNP("web-egress", map[string]string{"app": "web"}, true),       // other pods
		egressNP("everything", nil, true),                                   // empty selector: every pod
	)
	reconcileOnce(t, r, policy)
	cond := condition(t, getPolicy(t, c, policy).Status.Conditions, leashv1.ConditionEgressWidened)
	if cond.Status != metav1.ConditionTrue || !strings.Contains(cond.Message, "NetworkPolicy/allow-all-egress, NetworkPolicy/everything also allow egress") ||
		!strings.Contains(cond.Message, "even while frozen") {
		t.Fatalf("condition = %+v", cond)
	}
	if strings.Contains(cond.Message, "deny-egress") || strings.Contains(cond.Message, "web-egress") {
		t.Fatalf("only policies that allow egress from the agents count: %s", cond.Message)
	}
	// Leash's own generated policy never counts.
	if strings.Contains(cond.Message, "leash-") {
		t.Fatalf("own policy listed: %s", cond.Message)
	}
}

func TestEgressNotWidened(t *testing.T) {
	policy := newPolicy(nil)
	r, c := newTestReconciler(t, &KubernetesBackend{}, policy, egressNP("web-egress", map[string]string{"app": "web"}, true))
	reconcileOnce(t, r, policy)
	// No agent pods running: the policy's matchLabels stand in for them.
	if cond := condition(t, getPolicy(t, c, policy).Status.Conditions, leashv1.ConditionEgressWidened); cond.Status != metav1.ConditionFalse {
		t.Fatalf("condition = %+v", cond)
	}
}

func TestCiliumPoliciesWiden(t *testing.T) {
	policy := newPolicy(nil)
	cnp := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "cilium.io/v2", "kind": "CiliumNetworkPolicy",
		"metadata": map[string]interface{}{"name": "allow-world", "namespace": "agents"},
		"spec": map[string]interface{}{
			"endpointSelector": map[string]interface{}{"matchLabels": map[string]interface{}{"k8s:app": "claude-agent"}},
			"egress":           []interface{}{map[string]interface{}{"toEntities": []interface{}{"world"}}},
		},
	}}
	r, c := newTestReconciler(t, &CiliumBackend{ClusterDomain: "cluster.local"}, policy, cnp, agentPod("claude-0", "claude-agent", agentLabels))
	reconcileOnce(t, r, policy)
	cond := condition(t, getPolicy(t, c, policy).Status.Conditions, leashv1.ConditionEgressWidened)
	if cond.Status != metav1.ConditionTrue || !strings.Contains(cond.Message, "CiliumNetworkPolicy/allow-world") ||
		!strings.Contains(cond.Message, "kill switch still blocks everything") {
		t.Fatalf("condition = %+v", cond)
	}
}

func TestIdentityPodChecks(t *testing.T) {
	v := newFakeVault()
	id := newIdentity(nil) // ServiceAccount claude-agent, policy claude (selects app=claude-agent)
	objs := []client.Object{id, newPolicy(nil),
		agentPod("claude-0", "claude-agent", agentLabels),                        // fine
		agentPod("claude-1", "default", agentLabels),                             // agent without the identity
		agentPod("scraper", "claude-agent", map[string]string{"app": "scraper"}), // unguarded
	}
	r, c := newIdentityReconciler(t, v, objs...)
	reconcileIdentity(t, r, id)
	got := getIdentity(t, c, id)
	ug := condition(t, got.Status.Conditions, leashv1.ConditionUnguardedPods)
	if ug.Status != metav1.ConditionTrue || !strings.Contains(ug.Message, "Pod scraper run as ServiceAccount claude-agent") {
		t.Fatalf("UnguardedPods = %+v", ug)
	}
	wo := condition(t, got.Status.Conditions, leashv1.ConditionPodsWithoutIdentity)
	if wo.Status != metav1.ConditionTrue || !strings.Contains(wo.Message, "claude-1 (default)") {
		t.Fatalf("PodsWithoutIdentity = %+v", wo)
	}
	if got.Status.Phase != leashv1.PhaseActive {
		t.Fatal("warnings must not change the phase")
	}
}

func TestIdentityPodChecksClean(t *testing.T) {
	id := newIdentity(nil)
	r, c := newIdentityReconciler(t, newFakeVault(), id, newPolicy(nil), agentPod("claude-0", "claude-agent", agentLabels))
	reconcileIdentity(t, r, id)
	got := getIdentity(t, c, id)
	for _, typ := range []string{leashv1.ConditionUnguardedPods, leashv1.ConditionPodsWithoutIdentity} {
		if cond := condition(t, got.Status.Conditions, typ); cond.Status != metav1.ConditionFalse {
			t.Fatalf("%s = %+v", typ, cond)
		}
	}
}
