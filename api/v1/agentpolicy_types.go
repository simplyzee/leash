/*
Copyright 2026 simplyzee.
*/

package v1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Phase is the summary state in AgentPolicy and AgentIdentity status. The
// conditions are the source of truth; the phase is derived from them.
type Phase string

// Phases reported in AgentPolicy status (Frozen and Error in AgentIdentity's too).
const (
	PhaseEnforced Phase = "Enforced"
	PhaseFrozen   Phase = "Frozen"
	PhaseError    Phase = "Error"
)

// NetworkBackend is the engine that enforces an AgentPolicy's egress rules.
type NetworkBackend string

// Network backends that can enforce an AgentPolicy.
const (
	BackendCilium     NetworkBackend = "cilium"
	BackendKubernetes NetworkBackend = "kubernetes"
)

// Condition types reported in AgentPolicy status.
const (
	// ConditionReady is True when the policy has been written to the network backend.
	ConditionReady = "Ready"
	// ConditionDegraded is True when some rules in the spec cannot be enforced by the
	// active backend (for example FQDN rules without Cilium). Unenforceable rules are
	// always failed closed: the traffic they would allow stays blocked.
	ConditionDegraded = "Degraded"
	// ConditionEgressWidened is True when other network policies also allow egress
	// from the agent pods, so they can reach more than this AgentPolicy allows.
	// Network policies add up; Leash can't take away what another one allows.
	ConditionEgressWidened = "EgressWidened"
)

// AgentPolicySpec defines what a set of AI agent pods is allowed to do.
// +kubebuilder:validation:XValidation:rule="(has(self.agentSelector.matchLabels) && size(self.agentSelector.matchLabels) > 0) || (has(self.agentSelector.matchExpressions) && size(self.agentSelector.matchExpressions) > 0)",message="agentSelector must not be empty; an empty selector would leash every pod in the namespace"
type AgentPolicySpec struct {
	// AgentSelector selects the agent pods, in this namespace, that the policy applies to.
	// +required
	AgentSelector metav1.LabelSelector `json:"agentSelector"`

	// Egress is the allowlist of destinations the agents may reach.
	// Anything not listed is denied. With the Cilium backend this includes DNS
	// lookups of names that are not listed.
	// +optional
	Egress EgressSpec `json:"egress,omitempty"`

	// Frozen is the kill switch. When true, all egress from the selected agents is
	// denied, including DNS, regardless of the allowlist. The Leash gateway also
	// refuses every model and MCP call from them.
	// +optional
	Frozen bool `json:"frozen,omitempty"`

	// OnFreeze says what else the kill switch does, beyond cutting egress.
	// +optional
	OnFreeze *FreezeSpec `json:"onFreeze,omitempty"`

	// Models restricts model API calls the agents send through the Leash gateway.
	// When set, egress to the gateway is allowed automatically. If unset, the
	// gateway refuses model calls from these agents.
	// +optional
	Models *ModelPolicy `json:"models,omitempty"`

	// MCP restricts MCP tool use through the Leash gateway. When set, egress to the
	// gateway is allowed automatically. If unset, the gateway refuses MCP calls
	// from these agents.
	// +optional
	MCP *MCPPolicy `json:"mcp,omitempty"`

	// RateLimits cap how fast the agents may call models and tools, per minute,
	// shared by every pod the policy selects. Calls over a limit are refused, not
	// queued: model calls get 429 with Retry-After.
	// +optional
	RateLimits *RateLimits `json:"rateLimits,omitempty"`
}

// ModelPolicy restricts model API calls.
type ModelPolicy struct {
	// Allow lists the models the agents may call. Entries may use * globs, for
	// example claude-sonnet-* or gpt-4.1-mini.
	// +required
	// +listType=atomic
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=256
	Allow []string `json:"allow"`

	// DailyTokenBudget caps input plus output tokens per UTC day, shared by every
	// agent this policy selects. Once it is used up the gateway answers 429 until
	// midnight UTC: agents are paused, not killed. A call already in flight may
	// overshoot the budget slightly.
	// +optional
	// +kubebuilder:validation:Minimum=1
	DailyTokenBudget *int64 `json:"dailyTokenBudget,omitempty"`

	// DailyCostBudget caps spending per UTC day, in US dollars (for example
	// "25.00"), priced from the gateway's provider prices. Like the token budget,
	// once it's spent the gateway answers 429 until midnight UTC. Models with no
	// price are refused while it's set.
	// +optional
	// +kubebuilder:validation:Pattern=`^[0-9]{1,9}(\.[0-9]{1,2})?$`
	DailyCostBudget string `json:"dailyCostBudget,omitempty"`
}

// MCPPolicy restricts MCP tool use.
type MCPPolicy struct {
	// Servers the agents may use, named as in the gateway's MCP server registry.
	// Servers that are not listed are refused.
	// +required
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	Servers []MCPServerRule `json:"servers"`

	// ApprovalTimeout is how long a tool call waits for a human decision before it
	// is refused. Between 30s and 1h; defaults to 5m.
	// +optional
	// +kubebuilder:default="5m"
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('30s') && duration(self) <= duration('1h')",message="approvalTimeout must be between 30s and 1h"
	ApprovalTimeout *metav1.Duration `json:"approvalTimeout,omitempty"`

	// Redaction removes secrets from what MCP servers send back, before the
	// agents see it. On by default, with the default detectors.
	// +optional
	// +kubebuilder:default={}
	Redaction *Redaction `json:"redaction,omitempty"`
}

// RedactionAction is what happens to an MCP result that contains a secret.
// +kubebuilder:validation:Enum=Replace;Block
type RedactionAction string

const (
	// RedactReplace replaces each secret with [REDACTED <detector>].
	RedactReplace RedactionAction = "Replace"
	// RedactBlock withholds the whole result and returns an error instead.
	RedactBlock RedactionAction = "Block"
)

// Redaction configures secret redaction in MCP results.
type Redaction struct {
	// Enabled turns redaction on or off. Defaults to true.
	// +optional
	// +kubebuilder:default=true
	Enabled *bool `json:"enabled,omitempty"`

	// Action is Replace (the default) or Block.
	// +optional
	// +kubebuilder:default=Replace
	Action RedactionAction `json:"action,omitempty"`

	// Detectors are the built-in detectors to use, by name. "default" means
	// every detector that's on by default. Defaults to ["default"].
	// +optional
	// +kubebuilder:default={"default"}
	// +listType=set
	// +kubebuilder:validation:MaxItems=32
	Detectors []string `json:"detectors,omitempty"`

	// Patterns are your own detectors: RE2 regular expressions.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=32
	Patterns []RedactionPattern `json:"patterns,omitempty"`
}

// RedactionPattern is a detector of your own.
type RedactionPattern struct {
	// Name appears in [REDACTED <name>], audit events and metrics.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Name string `json:"name"`

	// Regex is an RE2 regular expression. Every match is a secret.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=1024
	Regex string `json:"regex"`
}

// MCPServerRule sets which tools of one MCP server the agents may call.
// Rules are checked in order: denyTools, then requireApproval, then allowTools.
type MCPServerRule struct {
	// Name of the server in the gateway's MCP server registry.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	Name string `json:"name"`

	// AllowTools lists the tools (with * globs) the agents may call. If empty,
	// every tool that is not denied is allowed.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=128
	// +kubebuilder:validation:items:MaxLength=256
	AllowTools []string `json:"allowTools,omitempty"`

	// DenyTools lists tools (with * globs) that are always refused. Denied tools
	// are also hidden from tools/list.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=128
	// +kubebuilder:validation:items:MaxLength=256
	DenyTools []string `json:"denyTools,omitempty"`

	// RequireApproval lists tools (with * globs) that need a human to approve each
	// call, through a ToolApproval resource.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=128
	// +kubebuilder:validation:items:MaxLength=256
	RequireApproval []string `json:"requireApproval,omitempty"`

	// ToolRules check each call's arguments. They only ever make the rules above
	// stricter: a call that allowTools, denyTools and requireApproval let through
	// or hold is then checked against these rules in order, and the first that
	// matches denies it or holds it for approval.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=32
	ToolRules []ToolRule `json:"toolRules,omitempty"`
}

// RateLimits are per-minute limits over a sliding one-minute window. Unset
// fields have no limit.
type RateLimits struct {
	// ModelRequestsPerMinute caps model API requests.
	// +optional
	// +kubebuilder:validation:Minimum=1
	ModelRequestsPerMinute *int64 `json:"modelRequestsPerMinute,omitempty"`

	// ModelTokensPerMinute caps input plus output tokens. A call's tokens are
	// known only once it finishes, so new calls are refused after the limit is
	// reached, and a call in flight can take the total past it.
	// +optional
	// +kubebuilder:validation:Minimum=1
	ModelTokensPerMinute *int64 `json:"modelTokensPerMinute,omitempty"`

	// ToolCallsPerMinute caps MCP tools/call requests.
	// +optional
	// +kubebuilder:validation:Minimum=1
	ToolCallsPerMinute *int64 `json:"toolCallsPerMinute,omitempty"`
}

// RateLimitedStatus records when a rate limit last refused a call.
type RateLimitedStatus struct {
	// Limit is the field of spec.rateLimits that was reached.
	Limit string `json:"limit"`
	// LastTime is when it last refused a call, written at most about once a
	// minute.
	LastTime metav1.Time `json:"lastTime"`
}

// ToolRuleAction is what happens to a call that matches a ToolRule.
// +kubebuilder:validation:Enum=Deny;RequireApproval
type ToolRuleAction string

const (
	// ToolRuleDeny refuses the call.
	ToolRuleDeny ToolRuleAction = "Deny"
	// ToolRuleRequireApproval holds the call for a human, through a ToolApproval.
	ToolRuleRequireApproval ToolRuleAction = "RequireApproval"
)

// ToolRule denies a tool call, or holds it for approval, when a CEL condition on
// its arguments is true.
type ToolRule struct {
	// Name identifies the rule in refusals, audit events and ToolApprovals.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Name string `json:"name"`

	// Tools are the tool names (with * globs) the rule applies to.
	// +required
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=128
	// +kubebuilder:validation:items:MaxLength=256
	// +listType=atomic
	Tools []string `json:"tools"`

	// When is a CEL expression over args, the call's arguments object, that
	// returns true when the rule applies. Use has(args.x) for optional fields.
	// If it fails to evaluate, the call is denied.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=4096
	When string `json:"when"`

	// Action is Deny or RequireApproval.
	// +required
	Action ToolRuleAction `json:"action"`

	// Message is added to the refusal or approval request, to say why.
	// +optional
	// +kubebuilder:validation:MaxLength=256
	Message string `json:"message,omitempty"`
}

// FreezeSpec says what else the kill switch does.
type FreezeSpec struct {
	// ScaleToZero scales the Deployments and StatefulSets that own the selected
	// agent pods to zero while frozen, and restores their replicas on unfreeze.
	// Pods with no such owner stay running, isolated.
	// +optional
	ScaleToZero bool `json:"scaleToZero,omitempty"`
}

// ScaledWorkload is a workload the kill switch scaled to zero.
type ScaledWorkload struct {
	// Kind is Deployment or StatefulSet.
	// +kubebuilder:validation:Enum=Deployment;StatefulSet
	Kind string `json:"kind"`
	Name string `json:"name"`
	// Replicas to restore on unfreeze.
	Replicas int32 `json:"replicas"`
}

// TokenUsage is the gateway's model token count for the current UTC day.
type TokenUsage struct {
	// Day is the UTC date (YYYY-MM-DD) the counts are for.
	Day string `json:"day,omitempty"`
	// InputTokens used today.
	InputTokens int64 `json:"inputTokens,omitempty"`
	// OutputTokens used today.
	OutputTokens int64 `json:"outputTokens,omitempty"`
	// TotalTokens is input plus output.
	TotalTokens int64 `json:"totalTokens,omitempty"`
	// CostMicros is today's spend in millionths of a US dollar, when the
	// gateway has prices for the models used.
	CostMicros int64 `json:"costMicros,omitempty"`
	// Cost is CostMicros in dollars, to the cent, for reading.
	Cost string `json:"cost,omitempty"`
	// Exhausted is true once the daily budget is used up.
	Exhausted bool `json:"exhausted,omitempty"`
}

// EgressSpec is an allowlist of egress destinations.
type EgressSpec struct {
	// FQDNs the agents may connect to, such as a model provider API.
	// Requires the Cilium backend. On the Kubernetes NetworkPolicy backend these
	// rules cannot be expressed and are blocked; the policy reports Degraded.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=64
	FQDNs []FQDNRule `json:"fqdns,omitempty"`

	// Endpoints are in-cluster pods the agents may connect to, such as MCP servers.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=64
	Endpoints []EndpointRule `json:"endpoints,omitempty"`

	// CIDRs the agents may connect to. Works on every backend, so use these to pin
	// external destinations when Cilium is not available.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=64
	CIDRs []CIDRRule `json:"cidrs,omitempty"`

	// DNS identifies the cluster DNS pods. Defaults to pods labelled
	// k8s-app=kube-dns in kube-system (CoreDNS on most distributions, including EKS).
	// +optional
	DNS *DNSServer `json:"dns,omitempty"`
}

// FQDNRule allows egress to a DNS name. Exactly one of matchName or matchPattern must be set.
// +kubebuilder:validation:XValidation:rule="has(self.matchName) != has(self.matchPattern)",message="exactly one of matchName or matchPattern must be set"
type FQDNRule struct {
	// MatchName is an exact DNS name, for example api.anthropic.com.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[-a-zA-Z0-9_.]+$`
	MatchName string `json:"matchName,omitempty"`

	// MatchPattern is a DNS name with wildcards, for example *.githubusercontent.com.
	// In Cilium, * matches within a single DNS label.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[-a-zA-Z0-9_.*]+$`
	MatchPattern string `json:"matchPattern,omitempty"`

	// Ports allowed (TCP). Defaults to 443.
	// +optional
	// +kubebuilder:default={443}
	// +listType=atomic
	// +kubebuilder:validation:items:Minimum=1
	// +kubebuilder:validation:items:Maximum=65535
	Ports []int32 `json:"ports,omitempty"`
}

// EndpointRule allows egress to pods in the cluster.
type EndpointRule struct {
	// Namespace of the target pods. Defaults to the policy's namespace.
	// +optional
	// +kubebuilder:validation:MaxLength=63
	Namespace string `json:"namespace,omitempty"`

	// Selector selects the target pods within Namespace.
	// +required
	Selector metav1.LabelSelector `json:"selector"`

	// Ports allowed (TCP). Empty means all ports.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:items:Minimum=1
	// +kubebuilder:validation:items:Maximum=65535
	Ports []int32 `json:"ports,omitempty"`
}

// CIDRRule allows egress to an IP range.
type CIDRRule struct {
	// CIDR to allow, for example 160.79.104.0/23.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	CIDR string `json:"cidr"`

	// Except lists sub-ranges of CIDR to keep blocked.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MaxLength=64
	Except []string `json:"except,omitempty"`

	// Ports allowed (TCP). Empty means all ports.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:items:Minimum=1
	// +kubebuilder:validation:items:Maximum=65535
	Ports []int32 `json:"ports,omitempty"`
}

// DNSServer identifies the cluster DNS pods.
type DNSServer struct {
	// Namespace the DNS pods run in. Defaults to kube-system.
	// +optional
	// +kubebuilder:default=kube-system
	// +kubebuilder:validation:MaxLength=63
	Namespace string `json:"namespace,omitempty"`

	// MatchLabels selects the DNS pods. Defaults to k8s-app=kube-dns.
	// +optional
	// +kubebuilder:default={"k8s-app":"kube-dns"}
	MatchLabels map[string]string `json:"matchLabels,omitempty"`
}

// AgentPolicyStatus defines the observed state of AgentPolicy.
type AgentPolicyStatus struct {
	// ObservedGeneration is the spec generation last reconciled.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Phase is Enforced, Frozen or Error.
	// +optional
	// +kubebuilder:validation:Enum=Enforced;Frozen;Error
	Phase Phase `json:"phase,omitempty"`

	// Backend is the network backend enforcing this policy: cilium or kubernetes.
	// +optional
	Backend NetworkBackend `json:"backend,omitempty"`

	// NetworkPolicy is the name of the generated CiliumNetworkPolicy or NetworkPolicy.
	// +optional
	NetworkPolicy string `json:"networkPolicy,omitempty"`

	// ScaledDown lists the workloads the kill switch scaled to zero, to be
	// restored on unfreeze.
	// +optional
	// +listType=atomic
	ScaledDown []ScaledWorkload `json:"scaledDown,omitempty"`

	// FrozenAt is when the kill switch was last engaged.
	// +optional
	FrozenAt *metav1.Time `json:"frozenAt,omitempty"`

	// Usage is today's model token usage. Written by the Leash gateway; the
	// operator writes every other status field.
	// +optional
	Usage *TokenUsage `json:"usage,omitempty"`

	// RateLimited is when a rate limit last refused a call, written by the
	// Leash gateway.
	// +optional
	RateLimited *RateLimitedStatus `json:"rateLimited,omitempty"`

	// Conditions: Ready, Degraded and EgressWidened.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=agp,categories=leash
// +kubebuilder:storageversion
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Backend",type=string,JSONPath=`.status.backend`
// +kubebuilder:printcolumn:name="Frozen",type=boolean,JSONPath=`.spec.frozen`
// +kubebuilder:printcolumn:name="Degraded",type=string,JSONPath=`.status.conditions[?(@.type=="Degraded")].status`
// +kubebuilder:printcolumn:name="Tokens Today",type=integer,JSONPath=`.status.usage.totalTokens`
// +kubebuilder:printcolumn:name="Budget",type=integer,JSONPath=`.spec.models.dailyTokenBudget`,priority=1
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// AgentPolicy keeps a set of AI agent pods on a leash: an egress allowlist and a kill switch.
type AgentPolicy struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   AgentPolicySpec   `json:"spec"`
	Status AgentPolicyStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// AgentPolicyList contains a list of AgentPolicy.
type AgentPolicyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []AgentPolicy `json:"items"`
}

func init() {
	SchemeBuilder.Register(&AgentPolicy{}, &AgentPolicyList{})
}
