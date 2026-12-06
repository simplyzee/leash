/*
Copyright 2026 simplyzee.
*/

package controller

import (
	"context"
	"fmt"
	networkingv1 "k8s.io/api/networking/v1"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	leashv1alpha1 "github.com/simplyzee/leash/api/v1alpha1"
	"github.com/simplyzee/leash/internal/audit"
	"github.com/simplyzee/leash/internal/redact"
	"github.com/simplyzee/leash/internal/toolrules"
)

// Condition reasons and event reasons.
const (
	ReasonEnforced         = "Enforced"
	ReasonFrozen           = "Frozen"
	ReasonUnfrozen         = "Unfrozen"
	ReasonScaledToZero     = "ScaledToZero"
	ReasonRestored         = "Restored"
	ReasonScaleFailed      = "ScaleFailed"
	ReasonInvalidPolicy    = "InvalidPolicy"
	ReasonBackendError     = "BackendError"
	ReasonUnsupportedRules = "UnsupportedRules"
	ReasonAllRulesEnforced = "AllRulesEnforced"
)

// AgentPolicyReconciler turns AgentPolicies into network policies on the active backend.
type AgentPolicyReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder record.EventRecorder
	Backend  Backend
	// Audit receives kill-switch changes; nothing is recorded if nil.
	Audit audit.Sink
	// APIReader reads workloads uncached when the kill switch scales them, so the
	// operator does not cache every Deployment in the cluster. Defaults to Client.
	APIReader client.Reader
}

// frozenRecheck is how often a policy that scales to zero is checked while
// frozen, to catch workloads scaled back up or created since.
const frozenRecheck = 30 * time.Second

func (r *AgentPolicyReconciler) audit(p *leashv1alpha1.AgentPolicy, action, reason string) {
	if r.Audit != nil {
		r.Audit.Record(audit.Event{Source: "operator", Action: action, Namespace: p.Namespace, Policy: p.Name, Reason: reason})
	}
}

// +kubebuilder:rbac:groups=leash.simplyzee.dev,resources=agentpolicies,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=leash.simplyzee.dev,resources=agentpolicies/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=leash.simplyzee.dev,resources=agentpolicies/finalizers,verbs=update
// +kubebuilder:rbac:groups=cilium.io,resources=ciliumnetworkpolicies,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch

// Reconcile writes the network policy for one AgentPolicy and reports status.
func (r *AgentPolicyReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	policy := &leashv1alpha1.AgentPolicy{}
	if err := r.Get(ctx, req.NamespacedName, policy); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !policy.DeletionTimestamp.IsZero() {
		// The generated policy has an owner reference and is garbage-collected with it.
		return ctrl.Result{}, nil
	}

	original := policy.Status.DeepCopy()
	policy.Status.Backend = r.Backend.Name()

	if err := ValidatePolicy(policy); err != nil {
		// Bad input will not fix itself: report it and wait for the spec to change.
		// Any previously generated policy is left in place.
		setReady(policy, leashv1alpha1.PhaseError, metav1.ConditionFalse, ReasonInvalidPolicy, err.Error())
		r.Recorder.Event(policy, corev1.EventTypeWarning, ReasonInvalidPolicy, err.Error())
		return ctrl.Result{}, r.updateStatus(ctx, policy, original)
	}

	obj := r.Backend.NewObject()
	obj.SetName(PolicyObjectName(policy))
	obj.SetNamespace(policy.Namespace)

	var warnings []string
	op, err := controllerutil.CreateOrUpdate(ctx, r.Client, obj, func() error {
		labels := obj.GetLabels()
		if labels == nil {
			labels = map[string]string{}
		}
		labels[ManagedByLabel] = ManagedByValue
		labels[PolicyLabel] = policy.Name
		obj.SetLabels(labels)

		w, err := r.Backend.Apply(policy, obj)
		if err != nil {
			return err
		}
		warnings = w
		return controllerutil.SetControllerReference(policy, obj, r.Scheme)
	})
	if err != nil {
		msg := fmt.Sprintf("writing %s network policy %s: %v", r.Backend.Name(), obj.GetName(), err)
		setReady(policy, leashv1alpha1.PhaseError, metav1.ConditionFalse, ReasonBackendError, msg)
		if serr := r.updateStatus(ctx, policy, original); serr != nil {
			log.Error(serr, "updating status")
		}
		return ctrl.Result{}, err
	}
	if op != controllerutil.OperationResultNone {
		log.Info("network policy reconciled", "backend", r.Backend.Name(), "name", obj.GetName(), "operation", op)
	}
	policy.Status.NetworkPolicy = obj.GetName()

	wasFrozen := original.Phase == leashv1alpha1.PhaseFrozen
	if policy.Spec.Frozen {
		if !wasFrozen {
			now := metav1.Now()
			policy.Status.FrozenAt = &now
			r.Recorder.Event(policy, corev1.EventTypeWarning, ReasonFrozen, "Kill switch engaged: all egress from the selected agents is denied")
			r.audit(policy, audit.ActionFreeze, "kill switch engaged: all egress denied")
		}
		setReady(policy, leashv1alpha1.PhaseFrozen, metav1.ConditionTrue, ReasonFrozen, "Kill switch engaged: all egress denied")
	} else {
		if wasFrozen {
			policy.Status.FrozenAt = nil
			r.Recorder.Event(policy, corev1.EventTypeNormal, ReasonUnfrozen, "Kill switch released: egress restored to the allowlist")
			r.audit(policy, audit.ActionUnfreeze, "kill switch released: egress restored to the allowlist")
		}
		setReady(policy, leashv1alpha1.PhaseEnforced, metav1.ConditionTrue, ReasonEnforced,
			fmt.Sprintf("Egress allowlist enforced by %s network policy %s", r.Backend.Name(), obj.GetName()))
	}
	warnings = append(warnings, toolRuleWarnings(policy)...)
	if policy.Spec.MCP != nil {
		if _, err := redact.New(policy.Spec.MCP.Redaction); err != nil {
			warnings = append(warnings, "mcp.redaction is invalid, so the gateway withholds every MCP result: "+err.Error())
		}
	}
	r.setDegraded(policy, original, warnings)
	r.setWidened(ctx, policy, original)

	result, err := r.reconcileScale(ctx, policy, original)
	if err != nil {
		if serr := r.updateStatus(ctx, policy, original); serr != nil {
			log.Error(serr, "updating status")
		}
		return ctrl.Result{}, err
	}
	if result.RequeueAfter == 0 || result.RequeueAfter > overlapRecheck {
		result.RequeueAfter = overlapRecheck
	}
	return result, r.updateStatus(ctx, policy, original)
}

// reconcileScale scales the agents' workloads to zero while frozen (when
// spec.onFreeze.scaleToZero is set), and restores them afterwards.
func (r *AgentPolicyReconciler) reconcileScale(ctx context.Context, p *leashv1alpha1.AgentPolicy, original *leashv1alpha1.AgentPolicyStatus) (ctrl.Result, error) {
	scale := p.Spec.Frozen && p.Spec.OnFreeze != nil && p.Spec.OnFreeze.ScaleToZero
	if !scale {
		if len(p.Status.ScaledDown) == 0 {
			return ctrl.Result{}, nil
		}
		restored := p.Status.ScaledDown
		if err := r.restore(ctx, p); err != nil {
			r.Recorder.Event(p, corev1.EventTypeWarning, ReasonScaleFailed, "Restoring agent workloads: "+err.Error())
			return ctrl.Result{}, err
		}
		r.Recorder.Event(p, corev1.EventTypeNormal, ReasonRestored, "Restored "+describeScaled(restored))
		r.audit(p, audit.ActionRestore, "restored "+describeScaled(restored))
		return ctrl.Result{}, nil
	}

	note, err := r.scaleDown(ctx, p)
	if err != nil {
		r.Recorder.Event(p, corev1.EventTypeWarning, ReasonScaleFailed, "Scaling agent workloads to zero: "+err.Error())
		return ctrl.Result{}, err
	}
	if !equality.Semantic.DeepEqual(original.ScaledDown, p.Status.ScaledDown) && len(p.Status.ScaledDown) > 0 {
		r.Recorder.Event(p, corev1.EventTypeWarning, ReasonScaledToZero, "Scaled to zero: "+describeScaled(p.Status.ScaledDown))
		r.audit(p, audit.ActionScaleToZero, "scaled to zero: "+describeScaled(p.Status.ScaledDown))
	}
	msg := "Kill switch engaged: all egress denied"
	if n := len(p.Status.ScaledDown); n > 0 {
		msg += fmt.Sprintf("; %d workload(s) scaled to zero", n)
	}
	if note != "" {
		msg += "; " + note
	}
	setReady(p, leashv1alpha1.PhaseFrozen, metav1.ConditionTrue, ReasonFrozen, msg)
	return ctrl.Result{RequeueAfter: frozenRecheck}, nil
}

func describeScaled(ws []leashv1alpha1.ScaledWorkload) string {
	parts := make([]string, 0, len(ws))
	for _, w := range ws {
		parts = append(parts, fmt.Sprintf("%s/%s (%d replicas)", w.Kind, w.Name, w.Replicas))
	}
	return strings.Join(parts, ", ")
}

func setReady(p *leashv1alpha1.AgentPolicy, phase string, status metav1.ConditionStatus, reason, message string) {
	p.Status.Phase = phase
	p.Status.ObservedGeneration = p.Generation
	meta.SetStatusCondition(&p.Status.Conditions, metav1.Condition{
		Type:               leashv1alpha1.ConditionReady,
		Status:             status,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: p.Generation,
	})
}

func (r *AgentPolicyReconciler) setDegraded(p *leashv1alpha1.AgentPolicy, original *leashv1alpha1.AgentPolicyStatus, warnings []string) {
	cond := metav1.Condition{
		Type:               leashv1alpha1.ConditionDegraded,
		Status:             metav1.ConditionFalse,
		Reason:             ReasonAllRulesEnforced,
		Message:            fmt.Sprintf("All rules are enforced by the %s backend", r.Backend.Name()),
		ObservedGeneration: p.Generation,
	}
	if len(warnings) > 0 {
		cond.Status = metav1.ConditionTrue
		cond.Reason = ReasonUnsupportedRules
		cond.Message = strings.Join(warnings, "; ")
		if prev := meta.FindStatusCondition(original.Conditions, leashv1alpha1.ConditionDegraded); prev == nil || prev.Message != cond.Message {
			r.Recorder.Event(p, corev1.EventTypeWarning, ReasonUnsupportedRules, cond.Message)
		}
	}
	meta.SetStatusCondition(&p.Status.Conditions, cond)
}

// updateStatus patches only the status fields the operator changed. The
// gateway writes usage and rateLimited at the same time, and a patch never
// overwrites them or conflicts with its writes.
// FieldOwner is the field manager the operator writes status as.
const FieldOwner = "leash-operator"

func (r *AgentPolicyReconciler) updateStatus(ctx context.Context, p *leashv1alpha1.AgentPolicy, original *leashv1alpha1.AgentPolicyStatus) error {
	if equality.Semantic.DeepEqual(*original, p.Status) {
		return nil
	}
	base := p.DeepCopy()
	base.Status = *original
	return r.Status().Patch(ctx, p, client.MergeFrom(base), client.FieldOwner(FieldOwner))
}

// SetupWithManager registers the controller. It owns the backend's policy kind so
// that edits to, or deletion of, a generated policy are reverted.
func (r *AgentPolicyReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&leashv1alpha1.AgentPolicy{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Owns(r.Backend.NewObject(), builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		// Other network policies in the namespace may widen the agents' egress.
		Watches(&networkingv1.NetworkPolicy{}, handler.EnqueueRequestsFromMapFunc(policiesInNamespace(mgr.GetClient())),
			builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Named("agentpolicy").
		Complete(r)
}

// toolRuleWarnings compiles each MCP server's tool rules. The gateway denies every
// tool call to a server whose rules don't compile, so they're reported as rules
// that can't be enforced (and fail closed), without holding up the network policy.
func toolRuleWarnings(p *leashv1alpha1.AgentPolicy) []string {
	if p.Spec.MCP == nil {
		return nil
	}
	var out []string
	for _, srv := range p.Spec.MCP.Servers {
		if len(srv.ToolRules) == 0 {
			continue
		}
		if _, err := toolrules.Compile(srv.ToolRules); err != nil {
			out = append(out, fmt.Sprintf("mcp.servers[%s].toolRules don't compile, so the gateway denies every call to %s: %s",
				srv.Name, srv.Name, strings.ReplaceAll(err.Error(), "\n", "; ")))
		}
	}
	return out
}
