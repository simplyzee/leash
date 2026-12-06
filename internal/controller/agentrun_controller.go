/*
Copyright 2026 simplyzee.
*/

package controller

import (
	"context"
	"encoding/json"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	leashv1 "github.com/simplyzee/leash/api/v1"
)

// DefaultRunRetention is how long a Completed AgentRun is kept.
const DefaultRunRetention = 7 * 24 * time.Hour

// AgentRunReconciler marks AgentRuns Completed once their pod is gone, and
// deletes them after the retention period.
type AgentRunReconciler struct {
	client.Client
	// PodReader reads pods without a cache, so the operator only caches pod metadata.
	PodReader client.Reader
	// Retention is how long a Completed run is kept; 0 means DefaultRunRetention.
	Retention time.Duration
	now       func() time.Time
}

// +kubebuilder:rbac:groups=leash.simplyzee.dev,resources=agentruns,verbs=get;list;watch;delete
// +kubebuilder:rbac:groups=leash.simplyzee.dev,resources=agentruns/status,verbs=get;update;patch
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch

func (r *AgentRunReconciler) clock() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now()
}

func (r *AgentRunReconciler) retention() time.Duration {
	if r.Retention > 0 {
		return r.Retention
	}
	return DefaultRunRetention
}

// Reconcile updates one AgentRun's lifecycle.
func (r *AgentRunReconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	run := &leashv1.AgentRun{}
	if err := r.Get(ctx, req.NamespacedName, run); err != nil {
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}
	now := r.clock()

	if run.Status.Phase != leashv1.RunCompleted {
		running, err := r.podRunning(ctx, run)
		if err != nil {
			return reconcile.Result{}, err
		}
		if running {
			// Pod events normally wake the run; this is a backstop.
			return reconcile.Result{RequeueAfter: 10 * time.Minute}, nil
		}
		ended := metav1.NewTime(now.UTC().Truncate(time.Second))
		patch, err := json.Marshal(map[string]interface{}{
			"status": map[string]interface{}{"phase": leashv1.RunCompleted, "endedAt": ended},
		})
		if err != nil {
			return reconcile.Result{}, err
		}
		if err := r.Status().Patch(ctx, run, client.RawPatch(types.MergePatchType, patch)); err != nil {
			return reconcile.Result{}, client.IgnoreNotFound(err)
		}
		run.Status.Phase, run.Status.EndedAt = leashv1.RunCompleted, &ended
	}

	ended := run.CreationTimestamp.Time
	if run.Status.EndedAt != nil {
		ended = run.Status.EndedAt.Time
	}
	if left := ended.Add(r.retention()).Sub(now); left > 0 {
		return reconcile.Result{RequeueAfter: left}, nil
	}
	err := r.Delete(ctx, run, client.Preconditions{UID: &run.UID})
	return reconcile.Result{}, client.IgnoreNotFound(err)
}

// podRunning reports whether the run's pod still exists and has not finished.
func (r *AgentRunReconciler) podRunning(ctx context.Context, run *leashv1.AgentRun) (bool, error) {
	pod := &corev1.Pod{}
	reader := r.PodReader
	if reader == nil {
		reader = r.Client
	}
	err := reader.Get(ctx, types.NamespacedName{Namespace: run.Namespace, Name: run.Spec.Pod}, pod)
	switch {
	case apierrors.IsNotFound(err):
		return false, nil
	case err != nil:
		return false, err
	}
	if run.Spec.PodUID != "" && string(pod.UID) != run.Spec.PodUID {
		return false, nil
	}
	if !pod.DeletionTimestamp.IsZero() {
		return false, nil
	}
	return pod.Status.Phase != corev1.PodSucceeded && pod.Status.Phase != corev1.PodFailed, nil
}

// SetupWithManager registers the controller. Pod changes wake the run of the
// same name, so a run completes as soon as its pod goes.
func (r *AgentRunReconciler) SetupWithManager(mgr manager.Manager) error {
	return builder.ControllerManagedBy(mgr).
		For(&leashv1.AgentRun{}).
		Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(func(_ context.Context, obj client.Object) []reconcile.Request {
			return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: obj.GetNamespace(), Name: obj.GetName()}}}
		}), builder.OnlyMetadata).
		Named("agentrun").
		Complete(r)
}
