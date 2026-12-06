/*
Copyright 2026 simplyzee.
*/

package controller

import (
	"context"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	leashv1 "github.com/simplyzee/leash/api/v1"
)

func owner(kind, name string) []metav1.OwnerReference {
	return []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: kind, Name: name, UID: types.UID(name), Controller: ptr.To(true)}}
}

func agentWorkloads() []client.Object {
	labels := map[string]string{"app": "claude-agent"}
	return []client.Object{
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "claude", Namespace: "agents"},
			Spec: appsv1.DeploymentSpec{Replicas: ptr.To[int32](3)}},
		&appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Name: "claude-7d9f", Namespace: "agents", OwnerReferences: owner("Deployment", "claude")}},
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "claude-7d9f-a", Namespace: "agents", Labels: labels, OwnerReferences: owner("ReplicaSet", "claude-7d9f")}},
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "claude-7d9f-b", Namespace: "agents", Labels: labels, OwnerReferences: owner("ReplicaSet", "claude-7d9f")}},
		&appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "worker", Namespace: "agents"},
			Spec: appsv1.StatefulSetSpec{Replicas: ptr.To[int32](1)}},
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "worker-0", Namespace: "agents", Labels: labels, OwnerReferences: owner("StatefulSet", "worker")}},
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "debug", Namespace: "agents", Labels: labels}},
		// Not selected by the policy.
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "agents"}, Spec: appsv1.DeploymentSpec{Replicas: ptr.To[int32](2)}},
	}
}

func replicas(t *testing.T, c client.Client, obj client.Object) (int32, map[string]string) {
	t.Helper()
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(obj), obj); err != nil {
		t.Fatal(err)
	}
	switch o := obj.(type) {
	case *appsv1.Deployment:
		return *o.Spec.Replicas, o.Annotations
	case *appsv1.StatefulSet:
		return *o.Spec.Replicas, o.Annotations
	}
	t.Fatalf("unexpected %T", obj)
	return 0, nil
}

func TestFreezeScalesToZeroAndRestores(t *testing.T) {
	policy := newPolicy(func(p *leashv1.AgentPolicy) {
		p.Spec.Frozen = true
		p.Spec.OnFreeze = &leashv1.FreezeSpec{ScaleToZero: true}
	})
	r, c := newTestReconciler(t, &KubernetesBackend{}, append(agentWorkloads(), policy)...)
	sink := &auditSink{}
	r.Audit = sink
	deploy := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "claude", Namespace: "agents"}}
	sts := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "worker", Namespace: "agents"}}
	web := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "agents"}}

	res, err := r.Reconcile(context.Background(), reqFor(policy))
	if err != nil {
		t.Fatal(err)
	}
	if res.RequeueAfter != frozenRecheck {
		t.Fatalf("a frozen policy that scales should be rechecked, got %v", res.RequeueAfter)
	}
	if n, ann := replicas(t, c, deploy); n != 0 || ann[ReplicasBeforeFreezeAnnotation] != "3" || ann[FrozenByAnnotation] != "claude" {
		t.Fatalf("deployment: %d replicas, annotations %v", n, ann)
	}
	if n, _ := replicas(t, c, sts); n != 0 {
		t.Fatalf("statefulset: %d replicas", n)
	}
	if n, _ := replicas(t, c, web); n != 2 {
		t.Fatal("workloads the policy doesn't select must be left alone")
	}
	got := getPolicy(t, c, policy)
	want := []leashv1.ScaledWorkload{{Kind: "Deployment", Name: "claude", Replicas: 3}, {Kind: "StatefulSet", Name: "worker", Replicas: 1}}
	if len(got.Status.ScaledDown) != 2 || got.Status.ScaledDown[0] != want[0] || got.Status.ScaledDown[1] != want[1] {
		t.Fatalf("scaledDown = %+v", got.Status.ScaledDown)
	}
	if got.Status.Phase != leashv1.PhaseFrozen {
		t.Fatalf("phase %s", got.Status.Phase)
	}

	// Someone scales it back up while frozen: it goes back to zero, and the
	// original count is still what gets restored.
	d := &appsv1.Deployment{}
	_ = c.Get(context.Background(), client.ObjectKeyFromObject(deploy), d)
	d.Spec.Replicas = ptr.To[int32](5)
	if err := c.Update(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	reconcileOnce(t, r, policy)
	if n, ann := replicas(t, c, deploy); n != 0 || ann[ReplicasBeforeFreezeAnnotation] != "3" {
		t.Fatalf("after scale-up while frozen: %d, %v", n, ann)
	}

	// Unfreeze restores the replicas and clears the annotations.
	got = getPolicy(t, c, policy)
	got.Spec.Frozen = false
	if err := c.Update(context.Background(), got); err != nil {
		t.Fatal(err)
	}
	reconcileOnce(t, r, policy)
	if n, ann := replicas(t, c, deploy); n != 3 || ann[ReplicasBeforeFreezeAnnotation] != "" || ann[FrozenByAnnotation] != "" {
		t.Fatalf("restored deployment: %d, %v", n, ann)
	}
	if n, _ := replicas(t, c, sts); n != 1 {
		t.Fatalf("restored statefulset: %d", n)
	}
	if got := getPolicy(t, c, policy); len(got.Status.ScaledDown) != 0 || got.Status.Phase != leashv1.PhaseEnforced {
		t.Fatalf("after unfreeze: %+v", got.Status)
	}
	var actions []string
	for _, e := range sink.events {
		actions = append(actions, e.Action)
	}
	if len(actions) != 4 || actions[0] != "policy.freeze" || actions[1] != "policy.scale_to_zero" || actions[2] != "policy.unfreeze" || actions[3] != "policy.restore" {
		t.Fatalf("audit = %v", actions)
	}
}

func TestFreezeWithoutScaleToZeroLeavesWorkloads(t *testing.T) {
	policy := newPolicy(func(p *leashv1.AgentPolicy) { p.Spec.Frozen = true })
	r, c := newTestReconciler(t, &KubernetesBackend{}, append(agentWorkloads(), policy)...)
	res, err := r.Reconcile(context.Background(), reqFor(policy))
	if err != nil {
		t.Fatal(err)
	}
	if res.RequeueAfter != overlapRecheck {
		t.Fatalf("only the routine recheck, got %v", res.RequeueAfter)
	}
	if n, _ := replicas(t, c, &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "claude", Namespace: "agents"}}); n != 3 {
		t.Fatalf("replicas = %d", n)
	}
}

func TestRestoreKeepsAManualScaleUp(t *testing.T) {
	policy := newPolicy(func(p *leashv1.AgentPolicy) {
		p.Status.ScaledDown = []leashv1.ScaledWorkload{{Kind: "Deployment", Name: "claude", Replicas: 3}, {Kind: "Deployment", Name: "gone", Replicas: 1}}
	})
	objs := agentWorkloads()
	objs[0].(*appsv1.Deployment).Spec.Replicas = ptr.To[int32](1) // scaled up by hand after the freeze
	r, c := newTestReconciler(t, &KubernetesBackend{}, append(objs, policy)...)
	reconcileOnce(t, r, policy)
	if n, _ := replicas(t, c, &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "claude", Namespace: "agents"}}); n != 1 {
		t.Fatalf("replicas = %d, want the manual 1", n)
	}
	if got := getPolicy(t, c, policy); len(got.Status.ScaledDown) != 0 {
		t.Fatalf("scaledDown = %+v (a deleted workload is dropped)", got.Status.ScaledDown)
	}
}

func reqFor(p *leashv1.AgentPolicy) ctrl.Request {
	return ctrl.Request{NamespacedName: types.NamespacedName{Namespace: p.Namespace, Name: p.Name}}
}
