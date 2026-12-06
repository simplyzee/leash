/*
Copyright 2026 simplyzee.
*/

package controller

import (
	"errors"
	"fmt"
	"net"
	"path"
	"sort"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	leashv1 "github.com/simplyzee/leash/api/v1"
)

// Labels set on every generated network policy.
const (
	ManagedByLabel = "app.kubernetes.io/managed-by"
	ManagedByValue = "leash"
	PolicyLabel    = "leash.simplyzee.dev/agent-policy"
)

const (
	defaultDNSNamespace        = "kube-system"
	defaultClusterDomain       = "cluster.local"
	defaultFQDNPort      int32 = 443
	backendModeAuto            = "auto"
)

var defaultDNSLabels = map[string]string{"k8s-app": "kube-dns"}

// Backend turns an AgentPolicy into a network policy object for one enforcement engine.
type Backend interface {
	// Name is the backend name reported in status: cilium or kubernetes.
	Name() string
	// NewObject returns an empty object of the kind this backend manages.
	NewObject() client.Object
	// Apply writes the desired policy for p into obj, an object from NewObject.
	// It returns human-readable warnings for rules the backend cannot enforce;
	// those rules must be failed closed (left blocked).
	Apply(p *leashv1.AgentPolicy, obj client.Object) ([]string, error)
}

// NewBackend returns the backend with the given name. gw may be nil.
func NewBackend(name, clusterDomain string, gw *GatewayTarget) (Backend, error) {
	switch name {
	case string(leashv1.BackendCilium):
		return &CiliumBackend{ClusterDomain: clusterDomain, Gateway: gw}, nil
	case string(leashv1.BackendKubernetes):
		return &KubernetesBackend{Gateway: gw}, nil
	default:
		return nil, fmt.Errorf("unknown network backend %q: want cilium or kubernetes", name)
	}
}

// PolicyObjectName is the name of the network policy generated for p.
func PolicyObjectName(p *leashv1.AgentPolicy) string {
	return "leash-" + p.Name
}

// ValidatePolicy catches specs the CRD schema cannot, and protects against
// clusters where the CRD validation was skipped or is out of date.
func ValidatePolicy(p *leashv1.AgentPolicy) error {
	var errs []error
	sel := p.Spec.AgentSelector
	if len(sel.MatchLabels) == 0 && len(sel.MatchExpressions) == 0 {
		errs = append(errs, errors.New("agentSelector must not be empty; an empty selector would leash every pod in the namespace"))
	} else if _, err := metav1.LabelSelectorAsSelector(&sel); err != nil {
		errs = append(errs, fmt.Errorf("agentSelector: %w", err))
	}

	e := p.Spec.Egress
	for i, f := range e.FQDNs {
		if (f.MatchName == "") == (f.MatchPattern == "") {
			errs = append(errs, fmt.Errorf("egress.fqdns[%d]: exactly one of matchName or matchPattern must be set", i))
		}
	}
	for i, ep := range e.Endpoints {
		if _, err := metav1.LabelSelectorAsSelector(&ep.Selector); err != nil {
			errs = append(errs, fmt.Errorf("egress.endpoints[%d].selector: %w", i, err))
		}
	}
	for i, c := range e.CIDRs {
		if _, _, err := net.ParseCIDR(c.CIDR); err != nil {
			errs = append(errs, fmt.Errorf("egress.cidrs[%d].cidr: %w", i, err))
		}
		for j, ex := range c.Except {
			if _, _, err := net.ParseCIDR(ex); err != nil {
				errs = append(errs, fmt.Errorf("egress.cidrs[%d].except[%d]: %w", i, j, err))
			}
		}
	}
	if m := p.Spec.Models; m != nil {
		if len(m.Allow) == 0 {
			errs = append(errs, errors.New("models.allow must list at least one model"))
		}
		errs = append(errs, validGlobs("models.allow", m.Allow)...)
	}
	if mcp := p.Spec.MCP; mcp != nil {
		seen := map[string]bool{}
		for i, srv := range mcp.Servers {
			field := fmt.Sprintf("mcp.servers[%d]", i)
			if srv.Name == "" {
				errs = append(errs, fmt.Errorf("%s.name is required", field))
			} else if seen[srv.Name] {
				errs = append(errs, fmt.Errorf("%s.name %q is listed twice", field, srv.Name))
			}
			seen[srv.Name] = true
			errs = append(errs, validGlobs(field+".allowTools", srv.AllowTools)...)
			errs = append(errs, validGlobs(field+".denyTools", srv.DenyTools)...)
			errs = append(errs, validGlobs(field+".requireApproval", srv.RequireApproval)...)
		}
	}
	return errors.Join(errs...)
}

func validGlobs(field string, patterns []string) []error {
	var errs []error
	for i, p := range patterns {
		if p == "" {
			errs = append(errs, fmt.Errorf("%s[%d] must not be empty", field, i))
		} else if _, err := path.Match(p, ""); err != nil {
			errs = append(errs, fmt.Errorf("%s[%d] %q: %w", field, i, p, err))
		}
	}
	return errs
}

// GatewayTarget is where the Leash gateway runs. Policies that use the gateway
// (spec.models or spec.mcp) are allowed egress to it automatically.
type GatewayTarget struct {
	Namespace string
	Labels    map[string]string
	Port      int32
}

// usesGateway reports whether p needs egress to the gateway.
func usesGateway(p *leashv1.AgentPolicy) bool {
	return p.Spec.Models != nil || p.Spec.MCP != nil
}

// egressEndpoints returns the policy's endpoints plus the gateway, when used.
func egressEndpoints(p *leashv1.AgentPolicy, gw *GatewayTarget) []leashv1.EndpointRule {
	eps := p.Spec.Egress.Endpoints
	if gw == nil || !usesGateway(p) {
		return eps
	}
	out := append([]leashv1.EndpointRule(nil), eps...)
	rule := leashv1.EndpointRule{
		Namespace: gw.Namespace,
		Selector:  metav1.LabelSelector{MatchLabels: copyLabels(gw.Labels)},
	}
	if gw.Port > 0 {
		rule.Ports = []int32{gw.Port}
	}
	return append(out, rule)
}

// dnsTarget returns the namespace and labels of the cluster DNS pods.
func dnsTarget(e leashv1.EgressSpec) (string, map[string]string) {
	ns, labels := defaultDNSNamespace, defaultDNSLabels
	if e.DNS != nil {
		if e.DNS.Namespace != "" {
			ns = e.DNS.Namespace
		}
		if len(e.DNS.MatchLabels) > 0 {
			labels = e.DNS.MatchLabels
		}
	}
	return ns, labels
}

// endpointNamespace defaults an endpoint rule's namespace to the policy's.
func endpointNamespace(p *leashv1.AgentPolicy, ep leashv1.EndpointRule) string {
	if ep.Namespace != "" {
		return ep.Namespace
	}
	return p.Namespace
}

// sortedPorts de-duplicates and sorts ports so generated policies are stable.
func sortedPorts(ports []int32) []int32 {
	seen := make(map[int32]bool, len(ports))
	out := make([]int32, 0, len(ports))
	for _, p := range ports {
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}
