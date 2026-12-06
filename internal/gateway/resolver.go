/*
Copyright 2026 simplyzee.
*/

package gateway

import (
	"context"
	"fmt"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	leashv1alpha1 "github.com/simplyzee/leash/api/v1alpha1"
)

// PodIPIndex indexes pods by their IPs.
const PodIPIndex = "status.podIPs"

// IndexPodIPs is the field indexer for PodIPIndex. Host-network pods are left
// out: they share the node's IP, so a request from it can't be tied to one pod.
func IndexPodIPs(obj client.Object) []string {
	pod, ok := obj.(*corev1.Pod)
	if !ok || pod.Spec.HostNetwork {
		return nil
	}
	var ips []string
	for _, ip := range pod.Status.PodIPs {
		if ip.IP != "" {
			ips = append(ips, ip.IP)
		}
	}
	if len(ips) == 0 && pod.Status.PodIP != "" {
		ips = append(ips, pod.Status.PodIP)
	}
	return ips
}

// Caller is the agent behind a request.
type Caller struct {
	Pod            types.NamespacedName
	PodUID         types.UID
	ServiceAccount string
	Policy         *leashv1alpha1.AgentPolicy
}

// CallerError means the request could not be tied to exactly one agent and policy.
type CallerError struct{ msg string }

func (e *CallerError) Error() string { return e.msg }

// Resolver finds the agent behind a source IP.
type Resolver interface {
	Resolve(ctx context.Context, ip string) (*Caller, error)
}

// KubeResolver resolves callers from the pod and AgentPolicy cache. The source
// IP of in-cluster traffic is set by the CNI, so agents can't choose it; never
// trust X-Forwarded-For here.
type KubeResolver struct {
	Client client.Reader
}

func (r *KubeResolver) Resolve(ctx context.Context, ip string) (*Caller, error) {
	var pods corev1.PodList
	if err := r.Client.List(ctx, &pods, client.MatchingFields{PodIPIndex: ip}); err != nil {
		return nil, fmt.Errorf("looking up pod for %s: %w", ip, err)
	}
	var live []corev1.Pod
	for _, p := range pods.Items {
		if p.DeletionTimestamp.IsZero() && p.Status.Phase == corev1.PodRunning {
			live = append(live, p)
		}
	}
	switch len(live) {
	case 0:
		return nil, &CallerError{fmt.Sprintf("no running pod has IP %s", ip)}
	case 1:
	default:
		return nil, &CallerError{fmt.Sprintf("%d running pods share IP %s", len(live), ip)}
	}
	pod := live[0]

	var policies leashv1alpha1.AgentPolicyList
	if err := r.Client.List(ctx, &policies, client.InNamespace(pod.Namespace)); err != nil {
		return nil, fmt.Errorf("listing AgentPolicies in %s: %w", pod.Namespace, err)
	}
	var matched []*leashv1alpha1.AgentPolicy
	for i := range policies.Items {
		p := &policies.Items[i]
		sel, err := metav1.LabelSelectorAsSelector(&p.Spec.AgentSelector)
		if err != nil || sel.Empty() {
			continue
		}
		if sel.Matches(labels.Set(pod.Labels)) {
			matched = append(matched, p)
		}
	}
	key := types.NamespacedName{Namespace: pod.Namespace, Name: pod.Name}
	switch len(matched) {
	case 0:
		return nil, &CallerError{fmt.Sprintf("pod %s is not selected by any AgentPolicy", key)}
	case 1:
		return &Caller{Pod: key, PodUID: pod.UID, ServiceAccount: podServiceAccount(&pod), Policy: matched[0]}, nil
	default:
		names := make([]string, 0, len(matched))
		for _, p := range matched {
			names = append(names, p.Name)
		}
		sort.Strings(names)
		return nil, &CallerError{fmt.Sprintf("pod %s is selected by %d AgentPolicies (%s); the gateway needs exactly one",
			key, len(matched), strings.Join(names, ", "))}
	}
}

// podServiceAccount is the pod's ServiceAccount; an empty name means default.
func podServiceAccount(pod *corev1.Pod) string {
	if pod.Spec.ServiceAccountName == "" {
		return "default"
	}
	return pod.Spec.ServiceAccountName
}
