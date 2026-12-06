/*
Copyright 2026 simplyzee.
*/

package controller

import (
	"fmt"
	"strconv"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	leashv1 "github.com/simplyzee/leash/api/v1"
)

// CiliumNetworkPolicyGVK is managed as unstructured so Leash does not depend on
// the Cilium Go module, and still starts on clusters without Cilium.
var CiliumNetworkPolicyGVK = schema.GroupVersionKind{Group: "cilium.io", Version: "v2", Kind: "CiliumNetworkPolicy"}

const ciliumPodNamespaceLabel = "k8s:io.kubernetes.pod.namespace"

// CiliumBackend enforces AgentPolicies with CiliumNetworkPolicy. It supports every
// rule type, restricts DNS lookups to allowed names, and implements the kill switch
// with an egress deny rule, which takes precedence over any other allow policy.
// Requires Cilium 1.15 or later.
type CiliumBackend struct {
	// ClusterDomain is used to allow DNS lookups of in-cluster endpoint services.
	ClusterDomain string
	// Gateway, if set, is allowed for policies that use it.
	Gateway *GatewayTarget
}

var _ Backend = &CiliumBackend{}

func (b *CiliumBackend) Name() string { return string(leashv1.BackendCilium) }

func (b *CiliumBackend) NewObject() client.Object {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(CiliumNetworkPolicyGVK)
	return u
}

func (b *CiliumBackend) Apply(p *leashv1.AgentPolicy, obj client.Object) ([]string, error) {
	u, ok := obj.(*unstructured.Unstructured)
	if !ok {
		return nil, fmt.Errorf("cilium backend: expected *unstructured.Unstructured, got %T", obj)
	}
	spec, err := BuildCiliumPolicySpec(p, b.ClusterDomain, b.Gateway)
	if err != nil {
		return nil, err
	}
	u.Object["spec"] = runtime.DeepCopyJSONValue(spec)
	return nil, nil
}

// BuildCiliumPolicySpec returns the spec of the CiliumNetworkPolicy for p. Values
// are JSON-compatible (strings, bools, maps and slices) so they are safe to store
// in an unstructured object.
func BuildCiliumPolicySpec(p *leashv1.AgentPolicy, clusterDomain string, gw *GatewayTarget) (map[string]interface{}, error) {
	if err := ValidatePolicy(p); err != nil {
		return nil, err
	}
	if clusterDomain == "" {
		clusterDomain = defaultClusterDomain
	}

	spec := map[string]interface{}{
		"description":      fmt.Sprintf("Managed by Leash AgentPolicy %s/%s. Do not edit.", p.Namespace, p.Name),
		"endpointSelector": ciliumSelector(p.Spec.AgentSelector, nil),
		// Only take over egress; ingress to the agents is left to other policies.
		"enableDefaultDeny": map[string]interface{}{"egress": true, "ingress": false},
	}

	if p.Spec.Frozen {
		spec["egressDeny"] = ciliumDenyAll()
		return spec, nil
	}

	egress := buildCiliumEgress(p, clusterDomain, gw)
	if len(egress) == 0 {
		// Nothing allowed: deny explicitly rather than rely on default-deny semantics.
		spec["egressDeny"] = ciliumDenyAll()
		return spec, nil
	}
	spec["egress"] = egress
	return spec, nil
}

func buildCiliumEgress(p *leashv1.AgentPolicy, clusterDomain string, gw *GatewayTarget) []interface{} {
	e := p.Spec.Egress
	var rules, dnsNames []interface{}
	seenDNS := map[string]bool{}
	allowLookup := func(key, value string) {
		if id := key + "=" + value; !seenDNS[id] {
			seenDNS[id] = true
			dnsNames = append(dnsNames, map[string]interface{}{key: value})
		}
	}

	for _, f := range e.FQDNs {
		var fqdn map[string]interface{}
		if f.MatchName != "" {
			fqdn = map[string]interface{}{"matchName": f.MatchName}
			allowLookup("matchName", f.MatchName)
		} else {
			fqdn = map[string]interface{}{"matchPattern": f.MatchPattern}
			allowLookup("matchPattern", f.MatchPattern)
		}
		ports := f.Ports
		if len(ports) == 0 {
			ports = []int32{defaultFQDNPort}
		}
		rules = append(rules, map[string]interface{}{
			"toFQDNs": []interface{}{fqdn},
			"toPorts": ciliumTCPPorts(ports),
		})
	}

	for _, ep := range egressEndpoints(p, gw) {
		ns := endpointNamespace(p, ep)
		rule := map[string]interface{}{
			"toEndpoints": []interface{}{ciliumSelector(ep.Selector, map[string]string{ciliumPodNamespaceLabel: ns})},
		}
		if len(ep.Ports) > 0 {
			rule["toPorts"] = ciliumTCPPorts(ep.Ports)
		}
		rules = append(rules, rule)
		allowLookup("matchPattern", fmt.Sprintf("*.%s.svc.%s", ns, clusterDomain))
	}

	for _, c := range e.CIDRs {
		set := map[string]interface{}{"cidr": c.CIDR}
		if len(c.Except) > 0 {
			except := make([]interface{}, 0, len(c.Except))
			for _, ex := range c.Except {
				except = append(except, ex)
			}
			set["except"] = except
		}
		rule := map[string]interface{}{"toCIDRSet": []interface{}{set}}
		if len(c.Ports) > 0 {
			rule["toPorts"] = ciliumTCPPorts(c.Ports)
		}
		rules = append(rules, rule)
	}

	// DNS is only opened when a name needs resolving, and only for those names:
	// lookups of anything else are refused by Cilium's DNS proxy, which closes
	// DNS as an exfiltration channel.
	if len(dnsNames) > 0 {
		dnsNS, dnsLabels := dnsTarget(e)
		labels := map[string]interface{}{ciliumPodNamespaceLabel: dnsNS}
		for k, v := range dnsLabels {
			labels[k] = v
		}
		dnsRule := map[string]interface{}{
			"toEndpoints": []interface{}{map[string]interface{}{"matchLabels": labels}},
			"toPorts": []interface{}{map[string]interface{}{
				"ports": []interface{}{map[string]interface{}{"port": "53", "protocol": "ANY"}},
				"rules": map[string]interface{}{"dns": dnsNames},
			}},
		}
		rules = append([]interface{}{dnsRule}, rules...)
	}
	return rules
}

func ciliumDenyAll() []interface{} {
	return []interface{}{map[string]interface{}{"toEntities": []interface{}{"all"}}}
}

// ciliumSelector converts a validated LabelSelector into Cilium's endpoint selector
// form, adding extra match labels such as the namespace.
func ciliumSelector(sel metav1.LabelSelector, extra map[string]string) map[string]interface{} {
	out := map[string]interface{}{}
	labels := map[string]interface{}{}
	for k, v := range sel.MatchLabels {
		labels[k] = v
	}
	for k, v := range extra {
		labels[k] = v
	}
	if len(labels) > 0 {
		out["matchLabels"] = labels
	}
	if len(sel.MatchExpressions) > 0 {
		exprs := make([]interface{}, 0, len(sel.MatchExpressions))
		for _, req := range sel.MatchExpressions {
			expr := map[string]interface{}{"key": req.Key, "operator": string(req.Operator)}
			if len(req.Values) > 0 {
				values := make([]interface{}, 0, len(req.Values))
				for _, v := range req.Values {
					values = append(values, v)
				}
				expr["values"] = values
			}
			exprs = append(exprs, expr)
		}
		out["matchExpressions"] = exprs
	}
	return out
}

func ciliumTCPPorts(ports []int32) []interface{} {
	list := make([]interface{}, 0, len(ports))
	for _, p := range sortedPorts(ports) {
		list = append(list, map[string]interface{}{"port": strconv.Itoa(int(p)), "protocol": "TCP"})
	}
	return []interface{}{map[string]interface{}{"ports": list}}
}
