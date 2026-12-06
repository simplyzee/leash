/*
Copyright 2026 simplyzee.
*/

package controller

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	leashv1 "github.com/simplyzee/leash/api/v1"
)

// overlapRecheck is how often policies and identities re-check things that
// change without an event Leash watches (pod labels, other policy kinds).
const overlapRecheck = 5 * time.Minute

// Condition reasons for overlap checks.
const (
	ReasonOtherPoliciesAllowEgress = "OtherPoliciesAllowEgress"
	ReasonNoOtherEgress            = "NoOtherPolicies"
	ReasonUnguardedPods            = "UnguardedPods"
	ReasonAllPodsGuarded           = "AllPodsGuarded"
	ReasonPodsWithoutIdentity      = "PodsWithoutIdentity"
	ReasonAllAgentsUseIdentity     = "AllAgentsUseIdentity"
)

// agentLabelSets returns the label sets to test other selectors against: the
// running agent pods', or, with none running, the policy's matchLabels.
func agentLabelSets(ctx context.Context, c client.Reader, p *leashv1.AgentPolicy) ([]labels.Set, error) {
	sel, err := metav1.LabelSelectorAsSelector(&p.Spec.AgentSelector)
	if err != nil {
		return nil, err
	}
	pods := &metav1.PartialObjectMetadataList{}
	pods.SetGroupVersionKind(podListGVK)
	if err := c.List(ctx, pods, client.InNamespace(p.Namespace), client.MatchingLabelsSelector{Selector: sel}); err != nil {
		return nil, err
	}
	var sets []labels.Set
	for _, pod := range pods.Items {
		sets = append(sets, labels.Set(pod.Labels))
	}
	if len(sets) == 0 && len(p.Spec.AgentSelector.MatchLabels) > 0 {
		sets = append(sets, labels.Set(p.Spec.AgentSelector.MatchLabels))
	}
	return sets, nil
}

func selectsAny(sel labels.Selector, sets []labels.Set) bool {
	for _, s := range sets {
		if sel.Matches(s) {
			return true
		}
	}
	return false
}

func controlledBy(obj metav1.Object, uid types.UID) bool {
	for _, o := range obj.GetOwnerReferences() {
		if o.UID == uid && o.Controller != nil && *o.Controller {
			return true
		}
	}
	return false
}

// npAllowsEgress reports whether a NetworkPolicy has egress allow rules.
func npAllowsEgress(np *networkingv1.NetworkPolicy) bool {
	if len(np.Spec.Egress) == 0 {
		return false
	}
	if len(np.Spec.PolicyTypes) == 0 {
		return true // egress rules present imply the Egress type
	}
	for _, t := range np.Spec.PolicyTypes {
		if t == networkingv1.PolicyTypeEgress {
			return true
		}
	}
	return false
}

// ciliumEndpointSelector turns a Cilium endpointSelector into a label selector,
// dropping Cilium's k8s: and any: source prefixes.
func ciliumEndpointSelector(raw map[string]interface{}) (labels.Selector, error) {
	ls := &metav1.LabelSelector{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(raw, ls); err != nil {
		return nil, err
	}
	strip := func(k string) string {
		for _, p := range []string{"k8s:", "any:"} {
			k = strings.TrimPrefix(k, p)
		}
		return k
	}
	ml := map[string]string{}
	for k, v := range ls.MatchLabels {
		ml[strip(k)] = v
	}
	ls.MatchLabels = ml
	for i := range ls.MatchExpressions {
		ls.MatchExpressions[i].Key = strip(ls.MatchExpressions[i].Key)
	}
	return metav1.LabelSelectorAsSelector(ls)
}

// wideningPolicies lists other network policies that allow egress from the
// policy's agents.
func (r *AgentPolicyReconciler) wideningPolicies(ctx context.Context, p *leashv1.AgentPolicy) ([]string, error) {
	sets, err := agentLabelSets(ctx, r.Client, p)
	if err != nil || len(sets) == 0 {
		return nil, err
	}
	var found []string

	nps := &networkingv1.NetworkPolicyList{}
	if err := r.List(ctx, nps, client.InNamespace(p.Namespace)); err != nil && !meta.IsNoMatchError(err) {
		return nil, err
	}
	for i := range nps.Items {
		np := &nps.Items[i]
		if controlledBy(np, p.UID) || !npAllowsEgress(np) {
			continue
		}
		sel, err := metav1.LabelSelectorAsSelector(&np.Spec.PodSelector)
		if err == nil && selectsAny(sel, sets) {
			found = append(found, "NetworkPolicy/"+np.Name)
		}
	}

	if r.Backend != nil && r.Backend.Name() == string(leashv1.BackendCilium) {
		cnps := &unstructured.UnstructuredList{}
		cnps.SetGroupVersionKind(CiliumNetworkPolicyGVK.GroupVersion().WithKind("CiliumNetworkPolicyList"))
		if err := r.List(ctx, cnps, client.InNamespace(p.Namespace)); err != nil && !meta.IsNoMatchError(err) {
			return nil, err
		}
		for i := range cnps.Items {
			cnp := &cnps.Items[i]
			if controlledBy(cnp, p.UID) {
				continue
			}
			egress, _, _ := unstructured.NestedSlice(cnp.Object, "spec", "egress")
			if len(egress) == 0 {
				continue
			}
			raw, ok, _ := unstructured.NestedMap(cnp.Object, "spec", "endpointSelector")
			if !ok {
				continue
			}
			sel, err := ciliumEndpointSelector(raw)
			if err == nil && selectsAny(sel, sets) {
				found = append(found, "CiliumNetworkPolicy/"+cnp.GetName())
			}
		}
	}
	sort.Strings(found)
	return found, nil
}

// setWidened records whether other policies widen the agents' egress.
func (r *AgentPolicyReconciler) setWidened(ctx context.Context, p *leashv1.AgentPolicy, original *leashv1.AgentPolicyStatus) {
	found, err := r.wideningPolicies(ctx, p)
	if err != nil {
		// Best effort: a failed check leaves the previous condition in place.
		return
	}
	cond := metav1.Condition{
		Type:               leashv1.ConditionEgressWidened,
		Status:             metav1.ConditionFalse,
		Reason:             ReasonNoOtherEgress,
		Message:            "No other network policy allows egress from these agents",
		ObservedGeneration: p.Generation,
	}
	if len(found) > 0 {
		cond.Status = metav1.ConditionTrue
		cond.Reason = ReasonOtherPoliciesAllowEgress
		cond.Message = fmt.Sprintf("%s also allow egress from these agents, so they can reach more than this policy allows",
			strings.Join(found, ", "))
		if r.Backend != nil && r.Backend.Name() == string(leashv1.BackendCilium) {
			cond.Message += " (the kill switch still blocks everything)"
		} else {
			cond.Message += ", even while frozen"
		}
		if prev := meta.FindStatusCondition(original.Conditions, cond.Type); prev == nil || prev.Message != cond.Message {
			r.Recorder.Event(p, corev1.EventTypeWarning, ReasonOtherPoliciesAllowEgress, cond.Message)
		}
	}
	meta.SetStatusCondition(&p.Status.Conditions, cond)
}

// policiesInNamespace maps an object to every AgentPolicy in its namespace.
func policiesInNamespace(c client.Client) func(context.Context, client.Object) []reconcile.Request {
	return func(ctx context.Context, obj client.Object) []reconcile.Request {
		list := &leashv1.AgentPolicyList{}
		if err := c.List(ctx, list, client.InNamespace(obj.GetNamespace())); err != nil {
			return nil
		}
		reqs := make([]reconcile.Request, 0, len(list.Items))
		for _, p := range list.Items {
			reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: p.Namespace, Name: p.Name}})
		}
		return reqs
	}
}

// ---- identities ----

// checkIdentityPods compares the pods running as the identity's ServiceAccount
// with the pods its AgentPolicy selects.
func (r *AgentIdentityReconciler) checkIdentityPods(ctx context.Context, id *leashv1.AgentIdentity, original *leashv1.AgentIdentityStatus) {
	if id.Spec.PolicyRef == nil {
		meta.RemoveStatusCondition(&id.Status.Conditions, leashv1.ConditionUnguardedPods)
		meta.RemoveStatusCondition(&id.Status.Conditions, leashv1.ConditionPodsWithoutIdentity)
		return
	}
	p := &leashv1.AgentPolicy{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: id.Namespace, Name: id.Spec.PolicyRef.Name}, p); err != nil {
		return
	}
	sel, err := metav1.LabelSelectorAsSelector(&p.Spec.AgentSelector)
	if err != nil {
		return
	}
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	pods := &corev1.PodList{}
	if err := reader.List(ctx, pods, client.InNamespace(id.Namespace)); err != nil {
		return
	}
	var unguarded, without []string
	for _, pod := range pods.Items {
		if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
			continue
		}
		selected := sel.Matches(labels.Set(pod.Labels))
		usesSA := pod.Spec.ServiceAccountName == id.Spec.ServiceAccountName
		switch {
		case usesSA && !selected:
			unguarded = append(unguarded, pod.Name)
		case selected && !usesSA:
			without = append(without, fmt.Sprintf("%s (%s)", pod.Name, saOrDefault(pod.Spec.ServiceAccountName)))
		}
	}

	ug := metav1.Condition{Type: leashv1.ConditionUnguardedPods, Status: metav1.ConditionFalse, Reason: ReasonAllPodsGuarded,
		Message: "Every pod running as " + id.Spec.ServiceAccountName + " is selected by AgentPolicy " + p.Name, ObservedGeneration: id.Generation}
	if len(unguarded) > 0 {
		ug.Status, ug.Reason = metav1.ConditionTrue, ReasonUnguardedPods
		ug.Message = fmt.Sprintf("%s run as ServiceAccount %s but AgentPolicy %s doesn't select them: they can read this identity's Vault secrets with no egress allowlist or kill switch",
			listNames(unguarded), id.Spec.ServiceAccountName, p.Name)
		if prev := meta.FindStatusCondition(original.Conditions, ug.Type); prev == nil || prev.Message != ug.Message {
			r.Recorder.Event(id, corev1.EventTypeWarning, ReasonUnguardedPods, ug.Message)
		}
	}
	meta.SetStatusCondition(&id.Status.Conditions, ug)

	wo := metav1.Condition{Type: leashv1.ConditionPodsWithoutIdentity, Status: metav1.ConditionFalse, Reason: ReasonAllAgentsUseIdentity,
		Message: "Every agent pod of AgentPolicy " + p.Name + " runs as " + id.Spec.ServiceAccountName, ObservedGeneration: id.Generation}
	if len(without) > 0 {
		wo.Status, wo.Reason = metav1.ConditionTrue, ReasonPodsWithoutIdentity
		wo.Message = fmt.Sprintf("%s are selected by AgentPolicy %s but don't run as %s, so they can't log in to Vault as this identity",
			listNames(without), p.Name, id.Spec.ServiceAccountName)
		if prev := meta.FindStatusCondition(original.Conditions, wo.Type); prev == nil || prev.Message != wo.Message {
			r.Recorder.Event(id, corev1.EventTypeWarning, ReasonPodsWithoutIdentity, wo.Message)
		}
	}
	meta.SetStatusCondition(&id.Status.Conditions, wo)
}

func saOrDefault(sa string) string {
	if sa == "" {
		return "default"
	}
	return sa
}

// listNames lists up to five names, then a count.
func listNames(names []string) string {
	sort.Strings(names)
	label := "Pod "
	if len(names) > 1 {
		label = "Pods "
	}
	if len(names) > 5 {
		return label + strings.Join(names[:5], ", ") + fmt.Sprintf(" and %d more", len(names)-5)
	}
	return label + strings.Join(names, ", ")
}
