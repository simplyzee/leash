/*
Copyright 2026 simplyzee.
*/

package controller

import (
	"reflect"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"

	leashv1 "github.com/simplyzee/leash/api/v1"
)

type m = map[string]interface{}
type l = []interface{}

func newPolicy(mutate func(*leashv1.AgentPolicy)) *leashv1.AgentPolicy {
	p := &leashv1.AgentPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "claude", Namespace: "agents"},
		Spec: leashv1.AgentPolicySpec{
			AgentSelector: metav1.LabelSelector{MatchLabels: map[string]string{"app": "claude-agent"}},
			Egress: leashv1.EgressSpec{
				FQDNs: []leashv1.FQDNRule{{MatchName: "api.anthropic.com"}},
				Endpoints: []leashv1.EndpointRule{{
					Namespace: "mcp",
					Selector:  metav1.LabelSelector{MatchLabels: map[string]string{"app": "github-mcp"}},
					Ports:     []int32{8080},
				}},
				CIDRs: []leashv1.CIDRRule{{CIDR: "10.20.0.0/16", Except: []string{"10.20.1.0/24"}, Ports: []int32{5432}}},
			},
		},
	}
	if mutate != nil {
		mutate(p)
	}
	return p
}

func tcp(ports ...string) l {
	list := l{}
	for _, p := range ports {
		list = append(list, m{"port": p, "protocol": "TCP"})
	}
	return l{m{"ports": list}}
}

// --- validation ---

func TestValidatePolicy(t *testing.T) {
	cases := map[string]struct {
		mutate  func(*leashv1.AgentPolicy)
		wantErr string
	}{
		"valid": {},
		"empty selector": {
			mutate:  func(p *leashv1.AgentPolicy) { p.Spec.AgentSelector = metav1.LabelSelector{} },
			wantErr: "agentSelector must not be empty",
		},
		"bad selector operator": {
			mutate: func(p *leashv1.AgentPolicy) {
				p.Spec.AgentSelector = metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "app", Operator: "Nope"}}}
			},
			wantErr: "agentSelector",
		},
		"fqdn with both fields": {
			mutate: func(p *leashv1.AgentPolicy) {
				p.Spec.Egress.FQDNs = []leashv1.FQDNRule{{MatchName: "a.com", MatchPattern: "*.a.com"}}
			},
			wantErr: "exactly one of matchName or matchPattern",
		},
		"fqdn with neither field": {
			mutate:  func(p *leashv1.AgentPolicy) { p.Spec.Egress.FQDNs = []leashv1.FQDNRule{{}} },
			wantErr: "exactly one of matchName or matchPattern",
		},
		"bad cidr": {
			mutate: func(p *leashv1.AgentPolicy) {
				p.Spec.Egress.CIDRs = []leashv1.CIDRRule{{CIDR: "10.0.0.0/99"}}
			},
			wantErr: "egress.cidrs[0].cidr",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			err := ValidatePolicy(newPolicy(tc.mutate))
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("want error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

// --- cilium backend ---

func TestCiliumAllowlist(t *testing.T) {
	spec, err := BuildCiliumPolicySpec(newPolicy(nil), "cluster.local", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := spec["egressDeny"]; ok {
		t.Fatal("unexpected egressDeny in allowlist mode")
	}
	if got, want := spec["endpointSelector"], (m{"matchLabels": m{"app": "claude-agent"}}); !reflect.DeepEqual(got, want) {
		t.Fatalf("endpointSelector:\n got %#v\nwant %#v", got, want)
	}

	want := l{
		// DNS first, restricted to the allowed names.
		m{
			"toEndpoints": l{m{"matchLabels": m{"k8s:io.kubernetes.pod.namespace": "kube-system", "k8s-app": "kube-dns"}}},
			"toPorts": l{m{
				"ports": l{m{"port": "53", "protocol": "ANY"}},
				"rules": m{"dns": l{
					m{"matchName": "api.anthropic.com"},
					m{"matchPattern": "*.mcp.svc.cluster.local"},
				}},
			}},
		},
		m{"toFQDNs": l{m{"matchName": "api.anthropic.com"}}, "toPorts": tcp("443")},
		m{
			"toEndpoints": l{m{"matchLabels": m{"app": "github-mcp", "k8s:io.kubernetes.pod.namespace": "mcp"}}},
			"toPorts":     tcp("8080"),
		},
		m{"toCIDRSet": l{m{"cidr": "10.20.0.0/16", "except": l{"10.20.1.0/24"}}}, "toPorts": tcp("5432")},
	}
	if got := spec["egress"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("egress:\n got %#v\nwant %#v", got, want)
	}

	// Everything must be storable in an unstructured object.
	_ = runtime.DeepCopyJSONValue(spec)
}

func TestCiliumFrozenDeniesEverything(t *testing.T) {
	spec, err := BuildCiliumPolicySpec(newPolicy(func(p *leashv1.AgentPolicy) { p.Spec.Frozen = true }), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := spec["egress"]; ok {
		t.Fatal("frozen policy must not carry allow rules")
	}
	if got, want := spec["egressDeny"], (l{m{"toEntities": l{"all"}}}); !reflect.DeepEqual(got, want) {
		t.Fatalf("egressDeny: got %#v want %#v", got, want)
	}
}

func TestCiliumNoRulesDeniesEverything(t *testing.T) {
	spec, err := BuildCiliumPolicySpec(newPolicy(func(p *leashv1.AgentPolicy) {
		p.Spec.Egress = leashv1.EgressSpec{}
	}), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := spec["egressDeny"]; !ok {
		t.Fatal("a policy with no allow rules must deny all egress")
	}
}

func TestCiliumPortsAreSortedAndDeduplicated(t *testing.T) {
	spec, err := BuildCiliumPolicySpec(newPolicy(func(p *leashv1.AgentPolicy) {
		p.Spec.Egress = leashv1.EgressSpec{FQDNs: []leashv1.FQDNRule{{MatchPattern: "*.example.com", Ports: []int32{8443, 443, 443}}}}
	}), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	rule := spec["egress"].([]interface{})[1].(map[string]interface{})
	if got, want := rule["toPorts"], tcp("443", "8443"); !reflect.DeepEqual(got, want) {
		t.Fatalf("toPorts: got %#v want %#v", got, want)
	}
}

func TestCiliumCustomDNSAndClusterDomain(t *testing.T) {
	spec, err := BuildCiliumPolicySpec(newPolicy(func(p *leashv1.AgentPolicy) {
		p.Spec.Egress = leashv1.EgressSpec{
			Endpoints: []leashv1.EndpointRule{{Selector: metav1.LabelSelector{MatchLabels: map[string]string{"app": "mcp"}}}},
			DNS:       &leashv1.DNSServer{Namespace: "dns", MatchLabels: map[string]string{"app": "coredns"}},
		}
	}), "corp.internal", nil)
	if err != nil {
		t.Fatal(err)
	}
	dns := spec["egress"].([]interface{})[0].(map[string]interface{})
	wantPeer := l{m{"matchLabels": m{"k8s:io.kubernetes.pod.namespace": "dns", "app": "coredns"}}}
	if !reflect.DeepEqual(dns["toEndpoints"], wantPeer) {
		t.Fatalf("dns peer: got %#v want %#v", dns["toEndpoints"], wantPeer)
	}
	names := dns["toPorts"].([]interface{})[0].(map[string]interface{})["rules"].(map[string]interface{})["dns"]
	// Endpoint namespace defaults to the policy namespace.
	if want := (l{m{"matchPattern": "*.agents.svc.corp.internal"}}); !reflect.DeepEqual(names, want) {
		t.Fatalf("dns names: got %#v want %#v", names, want)
	}
}

// --- kubernetes backend ---

func TestKubernetesAllowlistFailsClosedOnFQDNs(t *testing.T) {
	spec, warnings, err := BuildNetworkPolicySpec(newPolicy(nil), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(spec.PolicyTypes, []networkingv1.PolicyType{networkingv1.PolicyTypeEgress}) {
		t.Fatalf("policyTypes: got %v", spec.PolicyTypes)
	}
	if !reflect.DeepEqual(spec.PodSelector.MatchLabels, map[string]string{"app": "claude-agent"}) {
		t.Fatalf("podSelector: got %v", spec.PodSelector)
	}

	// DNS + endpoint + CIDR. The FQDN rule is dropped, i.e. blocked.
	if len(spec.Egress) != 3 {
		t.Fatalf("want 3 egress rules, got %d: %#v", len(spec.Egress), spec.Egress)
	}

	dns := spec.Egress[0]
	if got := dns.To[0].NamespaceSelector.MatchLabels; !reflect.DeepEqual(got, map[string]string{namespaceNameLabel: "kube-system"}) {
		t.Fatalf("dns namespace selector: %v", got)
	}
	if len(dns.Ports) != 2 || *dns.Ports[0].Protocol != corev1.ProtocolUDP || *dns.Ports[1].Protocol != corev1.ProtocolTCP || dns.Ports[0].Port.IntValue() != 53 {
		t.Fatalf("dns ports: %#v", dns.Ports)
	}

	ep := spec.Egress[1]
	if got := ep.To[0].NamespaceSelector.MatchLabels; !reflect.DeepEqual(got, map[string]string{namespaceNameLabel: "mcp"}) {
		t.Fatalf("endpoint namespace selector: %v", got)
	}
	if got := ep.To[0].PodSelector.MatchLabels; !reflect.DeepEqual(got, map[string]string{"app": "github-mcp"}) {
		t.Fatalf("endpoint pod selector: %v", got)
	}
	if want := intstr.FromInt32(8080); len(ep.Ports) != 1 || *ep.Ports[0].Port != want {
		t.Fatalf("endpoint ports: %#v", ep.Ports)
	}

	cidr := spec.Egress[2]
	if b := cidr.To[0].IPBlock; b == nil || b.CIDR != "10.20.0.0/16" || !reflect.DeepEqual(b.Except, []string{"10.20.1.0/24"}) {
		t.Fatalf("ipBlock: %#v", cidr.To[0].IPBlock)
	}

	if len(warnings) != 1 || !strings.Contains(warnings[0], "1 FQDN rule(s) cannot be enforced") {
		t.Fatalf("warnings: %v", warnings)
	}
}

func TestKubernetesFQDNOnlyBlocksDNSToo(t *testing.T) {
	spec, warnings, err := BuildNetworkPolicySpec(newPolicy(func(p *leashv1.AgentPolicy) {
		p.Spec.Egress = leashv1.EgressSpec{FQDNs: []leashv1.FQDNRule{{MatchName: "api.anthropic.com"}}}
	}), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(spec.Egress) != 0 {
		t.Fatalf("want no allow rules (deny all egress), got %#v", spec.Egress)
	}
	if len(warnings) != 2 {
		t.Fatalf("want FQDN and DNS warnings, got %v", warnings)
	}
}

func TestKubernetesFrozen(t *testing.T) {
	spec, warnings, err := BuildNetworkPolicySpec(newPolicy(func(p *leashv1.AgentPolicy) { p.Spec.Frozen = true }), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(spec.Egress) != 0 || len(spec.PolicyTypes) != 1 || spec.PolicyTypes[0] != networkingv1.PolicyTypeEgress {
		t.Fatalf("frozen spec must deny all egress: %#v", spec)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "no deny rules") {
		t.Fatalf("want deny-precedence warning, got %v", warnings)
	}
}

func TestNewBackend(t *testing.T) {
	for _, name := range []string{string(leashv1.BackendCilium), string(leashv1.BackendKubernetes)} {
		b, err := NewBackend(name, "", nil)
		if err != nil || b.Name() != name {
			t.Fatalf("NewBackend(%q) = %v, %v", name, b, err)
		}
	}
	if _, err := NewBackend("calico", "", nil); err == nil {
		t.Fatal("want error for unknown backend")
	}
}

var testGateway = &GatewayTarget{Namespace: "leash-system", Labels: map[string]string{"app.kubernetes.io/name": "leash-gateway"}, Port: 8080}

func usingGateway(p *leashv1.AgentPolicy) {
	p.Spec.Egress = leashv1.EgressSpec{}
	p.Spec.Models = &leashv1.ModelPolicy{Allow: []string{"claude-sonnet-*"}}
}

func TestCiliumAllowsGatewayWhenUsed(t *testing.T) {
	spec, err := BuildCiliumPolicySpec(newPolicy(usingGateway), "cluster.local", testGateway)
	if err != nil {
		t.Fatal(err)
	}
	want := l{
		m{
			"toEndpoints": l{m{"matchLabels": m{"k8s:io.kubernetes.pod.namespace": "kube-system", "k8s-app": "kube-dns"}}},
			"toPorts": l{m{
				"ports": l{m{"port": "53", "protocol": "ANY"}},
				"rules": m{"dns": l{m{"matchPattern": "*.leash-system.svc.cluster.local"}}},
			}},
		},
		m{
			"toEndpoints": l{m{"matchLabels": m{"app.kubernetes.io/name": "leash-gateway", "k8s:io.kubernetes.pod.namespace": "leash-system"}}},
			"toPorts":     tcp("8080"),
		},
	}
	if got := spec["egress"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("egress:\n got %#v\nwant %#v", got, want)
	}
}

func TestGatewayNotAllowedWhenUnused(t *testing.T) {
	spec, err := BuildCiliumPolicySpec(newPolicy(func(p *leashv1.AgentPolicy) { p.Spec.Egress = leashv1.EgressSpec{} }), "", testGateway)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := spec["egressDeny"]; !ok {
		t.Fatal("a policy without models/mcp and no rules must still deny all egress")
	}
}

func TestKubernetesAllowsGatewayWhenUsed(t *testing.T) {
	spec, warnings, err := BuildNetworkPolicySpec(newPolicy(usingGateway), testGateway)
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", warnings)
	}
	// DNS + gateway
	if len(spec.Egress) != 2 {
		t.Fatalf("want 2 rules, got %#v", spec.Egress)
	}
	gw := spec.Egress[1]
	if got := gw.To[0].NamespaceSelector.MatchLabels[namespaceNameLabel]; got != "leash-system" {
		t.Fatalf("gateway namespace = %q", got)
	}
	if got := gw.To[0].PodSelector.MatchLabels["app.kubernetes.io/name"]; got != "leash-gateway" {
		t.Fatalf("gateway selector = %v", gw.To[0].PodSelector)
	}
}

func TestValidatePolicyGatewayRules(t *testing.T) {
	p := newPolicy(func(p *leashv1.AgentPolicy) {
		p.Spec.Models = &leashv1.ModelPolicy{Allow: []string{"claude-[sonnet"}}
		p.Spec.MCP = &leashv1.MCPPolicy{Servers: []leashv1.MCPServerRule{{Name: "github"}, {Name: "github"}}}
	})
	err := ValidatePolicy(p)
	if err == nil || !strings.Contains(err.Error(), "models.allow[0]") || !strings.Contains(err.Error(), "listed twice") {
		t.Fatalf("want glob and duplicate-server errors, got %v", err)
	}
}
