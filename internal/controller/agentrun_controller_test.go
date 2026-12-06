/*
Copyright 2026 simplyzee.
*/

package controller

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	leashv1 "github.com/simplyzee/leash/api/v1"
)

func newRunReconciler(t *testing.T, now *time.Time, objs ...client.Object) (*AgentRunReconciler, client.Client) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := leashv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).
		WithStatusSubresource(&leashv1.AgentRun{}).Build()
	return &AgentRunReconciler{Client: c, Retention: time.Hour, now: func() time.Time { return *now }}, c
}

func agentRun(podUID string) *leashv1.AgentRun {
	return &leashv1.AgentRun{
		ObjectMeta: metav1.ObjectMeta{Name: "claude-0", Namespace: "agents"},
		Spec:       leashv1.AgentRunSpec{Policy: "claude", Pod: "claude-0", PodUID: podUID},
		Status:     leashv1.AgentRunStatus{Phase: leashv1.RunRunning, ModelCalls: 3},
	}
}

func runPod(uid string, phase corev1.PodPhase) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "claude-0", Namespace: "agents", UID: types.UID(uid)},
		Status:     corev1.PodStatus{Phase: phase},
	}
}

func reconcileRun(t *testing.T, r *AgentRunReconciler) reconcile.Result {
	t.Helper()
	res, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "agents", Name: "claude-0"}})
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	return res
}

func getRun(t *testing.T, c client.Client) (*leashv1.AgentRun, bool) {
	t.Helper()
	run := &leashv1.AgentRun{}
	err := c.Get(context.Background(), types.NamespacedName{Namespace: "agents", Name: "claude-0"}, run)
	if apierrors.IsNotFound(err) {
		return nil, false
	}
	if err != nil {
		t.Fatal(err)
	}
	return run, true
}

func TestAgentRunStaysRunningWhilePodRuns(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	r, c := newRunReconciler(t, &now, agentRun("uid-1"), runPod("uid-1", corev1.PodRunning))
	if res := reconcileRun(t, r); res.RequeueAfter == 0 {
		t.Fatal("a running run should be rechecked later")
	}
	if run, _ := getRun(t, c); run.Status.Phase != leashv1.RunRunning || run.Status.EndedAt != nil {
		t.Fatalf("status = %+v", run.Status)
	}
}

func TestAgentRunCompletesAndExpires(t *testing.T) {
	for name, pod := range map[string]*corev1.Pod{
		"pod deleted":  nil,
		"pod finished": runPod("uid-1", corev1.PodSucceeded),
		"pod replaced": runPod("uid-2", corev1.PodRunning),
		"pod failed":   runPod("uid-1", corev1.PodFailed),
	} {
		t.Run(name, func(t *testing.T) {
			now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
			objs := []client.Object{agentRun("uid-1")}
			if pod != nil {
				objs = append(objs, pod)
			}
			r, c := newRunReconciler(t, &now, objs...)

			res := reconcileRun(t, r)
			run, _ := getRun(t, c)
			if run.Status.Phase != leashv1.RunCompleted || run.Status.EndedAt == nil || !run.Status.EndedAt.Time.Equal(now) {
				t.Fatalf("status = %+v", run.Status)
			}
			if run.Status.ModelCalls != 3 {
				t.Fatal("completing a run must keep its counts")
			}
			if res.RequeueAfter != time.Hour {
				t.Fatalf("requeue after %v, want the retention period", res.RequeueAfter)
			}

			now = now.Add(30 * time.Minute)
			if res := reconcileRun(t, r); res.RequeueAfter != 30*time.Minute {
				t.Fatalf("requeue after %v", res.RequeueAfter)
			}
			now = now.Add(31 * time.Minute)
			reconcileRun(t, r)
			if _, ok := getRun(t, c); ok {
				t.Fatal("run should be deleted after the retention period")
			}
		})
	}
}

func TestAgentRunMissingIsIgnored(t *testing.T) {
	now := time.Now()
	r, _ := newRunReconciler(t, &now)
	reconcileRun(t, r)
}
