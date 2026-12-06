/*
Copyright 2026 simplyzee.
*/

package controller

import (
	"fmt"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	leashv1 "github.com/simplyzee/leash/api/v1"
)

// namespaceNameLabel is set on every namespace by Kubernetes 1.21 and later.
const namespaceNameLabel = "kubernetes.io/metadata.name"

// KubernetesBackend enforces AgentPolicies with standard networking.k8s.io/v1
// NetworkPolicy, for clusters without Cilium. It needs a CNI that enforces
// NetworkPolicy (Calico, Antrea, the AWS VPC CNI network policy agent, and others).
//
// Limits compared with the Cilium backend, all failed closed and reported through
// the Degraded condition:
//   - FQDN rules cannot be expressed, so FQDN destinations stay blocked.
//     Use egress.cidrs to pin external destinations instead.
//   - DNS lookups cannot be filtered by name, so DNS is only opened when there
//     are in-cluster endpoints to resolve.
//   - NetworkPolicy has no deny rules. The kill switch removes every allow rule
//     from Leash's policy, but another NetworkPolicy that selects the same pods
//     can still allow traffic.
type KubernetesBackend struct {
	// Gateway, if set, is allowed for policies that use it.
	Gateway *GatewayTarget
}

var _ Backend = &KubernetesBackend{}

func (b *KubernetesBackend) Name() string { return string(leashv1.BackendKubernetes) }

func (b *KubernetesBackend) NewObject() client.Object { return &networkingv1.NetworkPolicy{} }

func (b *KubernetesBackend) Apply(p *leashv1.AgentPolicy, obj client.Object) ([]string, error) {
	np, ok := obj.(*networkingv1.NetworkPolicy)
	if !ok {
		return nil, fmt.Errorf("kubernetes backend: expected *networkingv1.NetworkPolicy, got %T", obj)
	}
	spec, warnings, err := BuildNetworkPolicySpec(p, b.Gateway)
	if err != nil {
		return nil, err
	}
	np.Spec = spec
	return warnings, nil
}

// BuildNetworkPolicySpec returns the NetworkPolicy spec for p and warnings for any
// rules that could not be enforced.
func BuildNetworkPolicySpec(p *leashv1.AgentPolicy, gw *GatewayTarget) (networkingv1.NetworkPolicySpec, []string, error) {
	if err := ValidatePolicy(p); err != nil {
		return networkingv1.NetworkPolicySpec{}, nil, err
	}

	spec := networkingv1.NetworkPolicySpec{
		PodSelector: *p.Spec.AgentSelector.DeepCopy(),
		// Egress only: listing Egress with no rules denies all egress, and
		// leaving Ingress out keeps inbound traffic to the agents untouched.
		PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress},
	}

	if p.Spec.Frozen {
		return spec, []string{
			"kill switch on the kubernetes backend removes all of Leash's allow rules, but NetworkPolicy has no deny rules: another NetworkPolicy selecting these agents can still allow egress",
		}, nil
	}

	e := p.Spec.Egress
	endpoints := egressEndpoints(p, gw)
	var warnings []string
	var rules []networkingv1.NetworkPolicyEgressRule

	if len(endpoints) > 0 {
		dnsNS, dnsLabels := dnsTarget(e)
		udp, tcp := corev1.ProtocolUDP, corev1.ProtocolTCP
		port53 := intstr.FromInt32(53)
		rules = append(rules, networkingv1.NetworkPolicyEgressRule{
			To: []networkingv1.NetworkPolicyPeer{{
				NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{namespaceNameLabel: dnsNS}},
				PodSelector:       &metav1.LabelSelector{MatchLabels: copyLabels(dnsLabels)},
			}},
			Ports: []networkingv1.NetworkPolicyPort{
				{Protocol: &udp, Port: &port53},
				{Protocol: &tcp, Port: &port53},
			},
		})
	}

	for _, ep := range endpoints {
		rules = append(rules, networkingv1.NetworkPolicyEgressRule{
			To: []networkingv1.NetworkPolicyPeer{{
				NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{namespaceNameLabel: endpointNamespace(p, ep)}},
				PodSelector:       ep.Selector.DeepCopy(),
			}},
			Ports: tcpPorts(ep.Ports),
		})
	}

	for _, c := range e.CIDRs {
		block := &networkingv1.IPBlock{CIDR: c.CIDR}
		if len(c.Except) > 0 {
			block.Except = append([]string(nil), c.Except...)
		}
		rules = append(rules, networkingv1.NetworkPolicyEgressRule{
			To:    []networkingv1.NetworkPolicyPeer{{IPBlock: block}},
			Ports: tcpPorts(c.Ports),
		})
	}

	if n := len(e.FQDNs); n > 0 {
		warnings = append(warnings, fmt.Sprintf(
			"%d FQDN rule(s) cannot be enforced by Kubernetes NetworkPolicy and are blocked; use egress.cidrs or install Cilium", n))
		if len(endpoints) == 0 {
			warnings = append(warnings, "DNS is blocked because the kubernetes backend cannot filter lookups by name and no in-cluster endpoints need resolving")
		}
	}

	spec.Egress = rules
	return spec, warnings, nil
}

func tcpPorts(ports []int32) []networkingv1.NetworkPolicyPort {
	if len(ports) == 0 {
		return nil
	}
	out := make([]networkingv1.NetworkPolicyPort, 0, len(ports))
	for _, p := range sortedPorts(ports) {
		proto := corev1.ProtocolTCP
		port := intstr.FromInt32(p)
		out = append(out, networkingv1.NetworkPolicyPort{Protocol: &proto, Port: &port})
	}
	return out
}

func copyLabels(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
