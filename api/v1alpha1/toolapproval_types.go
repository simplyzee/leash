/*
Copyright 2026 simplyzee.
*/

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Tool approval decisions.
const (
	DecisionApproved = "Approved"
	DecisionDenied   = "Denied"
)

// ToolApprovalSpec describes one MCP tool call waiting for a human decision.
// The Leash gateway fills in everything except decision.
// Every field but decision and reason is fixed once created. The rule lists them
// all; a test checks that each field of this struct is in it.
// +kubebuilder:validation:XValidation:rule="self.policy == oldSelf.policy && self.pod == oldSelf.pod && self.server == oldSelf.server && self.tool == oldSelf.tool && has(self.arguments) == has(oldSelf.arguments) && (!has(self.arguments) || self.arguments == oldSelf.arguments) && has(self.rule) == has(oldSelf.rule) && (!has(self.rule) || self.rule == oldSelf.rule) && has(self.expiresAt) == has(oldSelf.expiresAt) && (!has(self.expiresAt) || self.expiresAt == oldSelf.expiresAt)",message="only decision and reason can be changed"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.decision) || (has(self.decision) && self.decision == oldSelf.decision)",message="decision is final once made"
type ToolApprovalSpec struct {
	// Policy is the AgentPolicy that requires the approval.
	// +required
	// +kubebuilder:validation:MaxLength=253
	Policy string `json:"policy"`

	// Pod is the agent pod that made the call.
	// +required
	// +kubebuilder:validation:MaxLength=253
	Pod string `json:"pod"`

	// Server is the MCP server, from the gateway registry.
	// +required
	// +kubebuilder:validation:MaxLength=63
	Server string `json:"server"`

	// Tool is the tool being called.
	// +required
	// +kubebuilder:validation:MaxLength=256
	Tool string `json:"tool"`

	// Arguments are the call's JSON arguments, truncated to 4 KiB.
	// +optional
	// +kubebuilder:validation:MaxLength=8192
	Arguments string `json:"arguments,omitempty"`

	// Rule is the AgentPolicy tool rule that held the call, if one did.
	// +optional
	// +kubebuilder:validation:MaxLength=63
	Rule string `json:"rule,omitempty"`

	// ExpiresAt is when the gateway stops waiting and refuses the call.
	// +optional
	ExpiresAt *metav1.Time `json:"expiresAt,omitempty"`

	// Decision is set by a human: Approved or Denied. It cannot be changed once set.
	// +optional
	// +kubebuilder:validation:Enum=Approved;Denied
	Decision string `json:"decision,omitempty"`

	// Reason is an optional note from the person deciding.
	// +optional
	// +kubebuilder:validation:MaxLength=1024
	Reason string `json:"reason,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:shortName=tap,categories=leash
// +kubebuilder:printcolumn:name="Decision",type=string,JSONPath=`.spec.decision`
// +kubebuilder:printcolumn:name="Server",type=string,JSONPath=`.spec.server`
// +kubebuilder:printcolumn:name="Tool",type=string,JSONPath=`.spec.tool`
// +kubebuilder:printcolumn:name="Pod",type=string,JSONPath=`.spec.pod`
// +kubebuilder:printcolumn:name="Expires",type=date,JSONPath=`.spec.expiresAt`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// ToolApproval is a request for a human to approve one MCP tool call.
// Approve it with:
//
//	kubectl patch tap <name> --type merge -p '{"spec":{"decision":"Approved"}}'
type ToolApproval struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec ToolApprovalSpec `json:"spec"`
}

// +kubebuilder:object:root=true

// ToolApprovalList contains a list of ToolApproval.
type ToolApprovalList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ToolApproval `json:"items"`
}

func init() {
	SchemeBuilder.Register(&ToolApproval{}, &ToolApprovalList{})
}
