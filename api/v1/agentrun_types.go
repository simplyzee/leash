/*
Copyright 2026 simplyzee.
*/

package v1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// RunPhase is Running while the agent pod exists, then Completed.
type RunPhase string

// Run phases.
const (
	RunRunning   RunPhase = "Running"
	RunCompleted RunPhase = "Completed"
)

// DenialKind says what a refused call was for.
type DenialKind string

// Denial kinds.
const (
	DenialModel DenialKind = "model"
	DenialMCP   DenialKind = "mcp"
)

// AgentRunSpec identifies the run: one agent pod, under one AgentPolicy.
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec is immutable"
type AgentRunSpec struct {
	// Policy is the AgentPolicy the agent ran under.
	// +required
	Policy string `json:"policy"`

	// Pod is the agent pod.
	// +required
	Pod string `json:"pod"`

	// PodUID tells this run apart from an earlier pod with the same name.
	// +optional
	PodUID string `json:"podUID,omitempty"`
}

// TokenCounts counts model tokens.
type TokenCounts struct {
	Input  int64 `json:"input,omitempty"`
	Output int64 `json:"output,omitempty"`
	Total  int64 `json:"total,omitempty"`
}

// ApprovalCounts counts human approvals of tool calls.
type ApprovalCounts struct {
	Requested int64 `json:"requested,omitempty"`
	Approved  int64 `json:"approved,omitempty"`
	Denied    int64 `json:"denied,omitempty"`
}

// ModelUsage is one model's share of a run.
type ModelUsage struct {
	Name         string `json:"name"`
	Calls        int64  `json:"calls,omitempty"`
	InputTokens  int64  `json:"inputTokens,omitempty"`
	OutputTokens int64  `json:"outputTokens,omitempty"`
	// CostMicros is this model's cost, in millionths of a US dollar.
	CostMicros int64 `json:"costMicros,omitempty"`
}

// ToolUsage is one MCP tool's share of a run.
type ToolUsage struct {
	Server string `json:"server"`
	Name   string `json:"name"`
	Calls  int64  `json:"calls,omitempty"`
	Denied int64  `json:"denied,omitempty"`
}

// Denial is a refused call.
type Denial struct {
	Time metav1.Time `json:"time"`
	// Kind is model or mcp.
	// +kubebuilder:validation:Enum=model;mcp
	Kind DenialKind `json:"kind"`
	// Target is the model, or server/tool.
	Target string `json:"target,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// AgentRunStatus is what the agent did, as seen by the Leash gateway.
type AgentRunStatus struct {
	// Phase is Running while the pod exists, then Completed.
	// +optional
	// +kubebuilder:validation:Enum=Running;Completed
	Phase RunPhase `json:"phase,omitempty"`

	// +optional
	StartedAt *metav1.Time `json:"startedAt,omitempty"`
	// +optional
	LastActivity *metav1.Time `json:"lastActivity,omitempty"`
	// +optional
	EndedAt *metav1.Time `json:"endedAt,omitempty"`

	// ServiceAccount is the agent pod's ServiceAccount.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	ServiceAccount string `json:"serviceAccount,omitempty"`

	// LastTraceID is the trace of the run's latest gateway request, when the
	// gateway's tracing is on.
	// +optional
	// +kubebuilder:validation:MaxLength=32
	LastTraceID string `json:"lastTraceID,omitempty"`

	// Tokens used by model calls.
	// +optional
	Tokens TokenCounts `json:"tokens,omitempty"`
	// CostMicros is what the model calls cost, in millionths of a US dollar,
	// when the gateway has prices for the models used.
	// +optional
	CostMicros int64 `json:"costMicros,omitempty"`
	// Cost is CostMicros in dollars, to the cent, for reading.
	// +optional
	Cost string `json:"cost,omitempty"`
	// ModelCalls that reached a provider.
	// +optional
	ModelCalls int64 `json:"modelCalls,omitempty"`
	// ToolCalls that reached an MCP server.
	// +optional
	ToolCalls int64 `json:"toolCalls,omitempty"`
	// Denied counts every refused model or tool call, budget refusals included.
	// +optional
	Denied int64 `json:"denied,omitempty"`

	// Redactions counts secrets removed from MCP results.
	// +optional
	Redactions int64 `json:"redactions,omitempty"`
	// +optional
	Approvals ApprovalCounts `json:"approvals,omitempty"`

	// Models used, most tokens first (at most 20).
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=20
	Models []ModelUsage `json:"models,omitempty"`
	// Tools called or refused, most calls first (at most 50).
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=50
	Tools []ToolUsage `json:"tools,omitempty"`

	// LastDenial is the most recent refused call.
	// +optional
	LastDenial *Denial `json:"lastDenial,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=arun,categories=leash
// +kubebuilder:storageversion
// +kubebuilder:printcolumn:name="Policy",type=string,JSONPath=`.spec.policy`
// +kubebuilder:printcolumn:name="Pod",type=string,JSONPath=`.spec.pod`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Tokens",type=integer,JSONPath=`.status.tokens.total`
// +kubebuilder:printcolumn:name="Model Calls",type=integer,JSONPath=`.status.modelCalls`
// +kubebuilder:printcolumn:name="Tool Calls",type=integer,JSONPath=`.status.toolCalls`
// +kubebuilder:printcolumn:name="Denied",type=integer,JSONPath=`.status.denied`
// +kubebuilder:printcolumn:name="Last Activity",type=date,JSONPath=`.status.lastActivity`

// AgentRun records what one agent pod did through the Leash gateway: tokens,
// models, tool calls, denials and approvals. The gateway writes it; the operator
// marks it Completed when the pod is gone and deletes it after the retention period.
type AgentRun struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   AgentRunSpec   `json:"spec"`
	Status AgentRunStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// AgentRunList contains a list of AgentRun.
type AgentRunList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []AgentRun `json:"items"`
}

func init() {
	SchemeBuilder.Register(&AgentRun{}, &AgentRunList{})
}
