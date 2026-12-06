/*
Copyright 2026 simplyzee.
*/

package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	leashv1 "github.com/simplyzee/leash/api/v1"
)

// ReplicasBeforeFreezeAnnotation on a Deployment or StatefulSet records the
// replicas to restore when the kill switch that scaled it to zero is released.
const ReplicasBeforeFreezeAnnotation = "leash.simplyzee.dev/replicas-before-freeze"

// FrozenByAnnotation names the AgentPolicy that scaled a workload to zero.
const FrozenByAnnotation = "leash.simplyzee.dev/frozen-by"

// +kubebuilder:rbac:groups=apps,resources=deployments;statefulsets,verbs=get;patch
// +kubebuilder:rbac:groups=apps,resources=replicasets,verbs=get
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch

func (r *AgentPolicyReconciler) reader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

type workloadRef struct{ kind, name string }

var podListGVK = corev1.SchemeGroupVersion.WithKind("PodList")

// ownerWorkloads finds the Deployments and StatefulSets owning the policy's
// pods. It also returns how many pods have no such owner.
func (r *AgentPolicyReconciler) ownerWorkloads(ctx context.Context, p *leashv1.AgentPolicy) ([]workloadRef, int, error) {
	sel, err := metav1.LabelSelectorAsSelector(&p.Spec.AgentSelector)
	if err != nil {
		return nil, 0, err
	}
	pods := &metav1.PartialObjectMetadataList{}
	pods.SetGroupVersionKind(podListGVK)
	if err := r.List(ctx, pods, client.InNamespace(p.Namespace), client.MatchingLabelsSelector{Selector: sel}); err != nil {
		return nil, 0, err
	}
	seen := map[workloadRef]bool{}
	unowned := 0
	for _, pod := range pods.Items {
		ref, err := r.podWorkload(ctx, p.Namespace, pod.OwnerReferences)
		if err != nil {
			return nil, 0, err
		}
		if ref == nil {
			unowned++
			continue
		}
		seen[*ref] = true
	}
	out := make([]workloadRef, 0, len(seen))
	for ref := range seen {
		out = append(out, ref)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].kind+out[i].name < out[j].kind+out[j].name })
	return out, unowned, nil
}

func (r *AgentPolicyReconciler) podWorkload(ctx context.Context, ns string, owners []metav1.OwnerReference) (*workloadRef, error) {
	for _, o := range owners {
		if o.Controller == nil || !*o.Controller {
			continue
		}
		switch {
		case o.APIVersion == "apps/v1" && o.Kind == "StatefulSet":
			return &workloadRef{"StatefulSet", o.Name}, nil
		case o.APIVersion == "apps/v1" && o.Kind == "ReplicaSet":
			rs := &appsv1.ReplicaSet{}
			if err := r.reader().Get(ctx, types.NamespacedName{Namespace: ns, Name: o.Name}, rs); err != nil {
				return nil, client.IgnoreNotFound(err)
			}
			for _, ro := range rs.OwnerReferences {
				if ro.Controller != nil && *ro.Controller && ro.APIVersion == "apps/v1" && ro.Kind == "Deployment" {
					return &workloadRef{"Deployment", ro.Name}, nil
				}
			}
		}
	}
	return nil, nil
}

func (r *AgentPolicyReconciler) getWorkload(ctx context.Context, ns string, ref workloadRef) (client.Object, *int32, error) {
	key := types.NamespacedName{Namespace: ns, Name: ref.name}
	switch ref.kind {
	case "Deployment":
		d := &appsv1.Deployment{}
		if err := r.reader().Get(ctx, key, d); err != nil {
			return nil, nil, err
		}
		return d, d.Spec.Replicas, nil
	case "StatefulSet":
		s := &appsv1.StatefulSet{}
		if err := r.reader().Get(ctx, key, s); err != nil {
			return nil, nil, err
		}
		return s, s.Spec.Replicas, nil
	}
	return nil, nil, fmt.Errorf("unsupported workload kind %q", ref.kind)
}

func (r *AgentPolicyReconciler) patchWorkload(ctx context.Context, obj client.Object, replicas int32, annotations map[string]interface{}) error {
	patch, err := json.Marshal(map[string]interface{}{
		"metadata": map[string]interface{}{"annotations": annotations},
		"spec":     map[string]interface{}{"replicas": replicas},
	})
	if err != nil {
		return err
	}
	return r.Patch(ctx, obj, client.RawPatch(types.MergePatchType, patch))
}

// scaleDown scales the policy's workloads to zero, recording what to restore.
// It is safe to run again: a workload already at zero keeps its record. It
// returns a note for anything it could not stop.
func (r *AgentPolicyReconciler) scaleDown(ctx context.Context, p *leashv1.AgentPolicy) (string, error) {
	refs, unowned, err := r.ownerWorkloads(ctx, p)
	if err != nil {
		return "", err
	}
	recorded := map[workloadRef]int32{}
	for _, w := range p.Status.ScaledDown {
		recorded[workloadRef{w.Kind, w.Name}] = w.Replicas
	}
	for _, ref := range refs {
		obj, replicas, err := r.getWorkload(ctx, p.Namespace, ref)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return "", err
		}
		current := int32(1)
		if replicas != nil {
			current = *replicas
		}
		if current == 0 {
			if _, ok := recorded[ref]; !ok {
				// Already at zero, not by us: nothing to restore later.
				if v, ok := obj.GetAnnotations()[ReplicasBeforeFreezeAnnotation]; ok {
					if n, err := strconv.ParseInt(v, 10, 32); err == nil {
						recorded[ref] = int32(n)
					}
				}
			}
			continue
		}
		before := current
		if prev, ok := recorded[ref]; ok && prev > 0 {
			before = prev // scaled back up while frozen: restore what it had before the freeze
		}
		if err := r.patchWorkload(ctx, obj, 0, map[string]interface{}{
			ReplicasBeforeFreezeAnnotation: strconv.Itoa(int(before)),
			FrozenByAnnotation:             p.Name,
		}); err != nil {
			return "", err
		}
		recorded[ref] = before
	}
	p.Status.ScaledDown = toScaled(recorded)
	if unowned > 0 {
		return fmt.Sprintf("%d agent pod(s) have no Deployment or StatefulSet and keep running, isolated", unowned), nil
	}
	return "", nil
}

// restore puts back the replicas the kill switch took away. A workload someone
// scaled up again in the meantime is left as it is.
func (r *AgentPolicyReconciler) restore(ctx context.Context, p *leashv1.AgentPolicy) error {
	for _, w := range p.Status.ScaledDown {
		ref := workloadRef{w.Kind, w.Name}
		obj, replicas, err := r.getWorkload(ctx, p.Namespace, ref)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return err
		}
		target := w.Replicas
		if replicas != nil && *replicas != 0 {
			target = *replicas
		}
		if err := r.patchWorkload(ctx, obj, target, map[string]interface{}{
			ReplicasBeforeFreezeAnnotation: nil,
			FrozenByAnnotation:             nil,
		}); err != nil {
			return err // the record stays; restoring again is harmless
		}
	}
	p.Status.ScaledDown = nil
	return nil
}

func toScaled(m map[workloadRef]int32) []leashv1.ScaledWorkload {
	if len(m) == 0 {
		return nil
	}
	out := make([]leashv1.ScaledWorkload, 0, len(m))
	for ref, n := range m {
		out = append(out, leashv1.ScaledWorkload{Kind: ref.kind, Name: ref.name, Replicas: n})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Kind+out[i].Name < out[j].Kind+out[j].Name })
	return out
}
