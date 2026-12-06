/*
Copyright 2026 simplyzee.
*/

package v1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// PhaseActive is reported by an AgentIdentity whose credentials are usable.
const PhaseActive Phase = "Active"

// VaultAuthMethod is how agents log in to Vault.
type VaultAuthMethod string

// Vault auth methods.
const (
	VaultAuthKubernetes VaultAuthMethod = "kubernetes"
	VaultAuthJWT        VaultAuthMethod = "jwt"
)

// ConditionUnguardedPods is True on an AgentIdentity when pods run as its
// ServiceAccount without being selected by its AgentPolicy: they can read the
// agent's Vault secrets with no egress allowlist or kill switch.
const ConditionUnguardedPods = "UnguardedPods"

// ConditionPodsWithoutIdentity is True when agent pods selected by the
// AgentPolicy run as a different ServiceAccount, so they can't log in to Vault
// as this identity.
const ConditionPodsWithoutIdentity = "PodsWithoutIdentity"

// ConditionPolicyLinked is True when spec.policyRef names an AgentPolicy that
// exists. Without one, freezing a policy doesn't reach the identity, and its
// pods aren't checked for the policy's guardrails.
const ConditionPolicyLinked = "PolicyLinked"

// AgentIdentitySpec gives agents a ServiceAccount and short-lived Vault credentials.
type AgentIdentitySpec struct {
	// ServiceAccountName the agents run as. Leash creates it if it doesn't exist,
	// and leaves an existing one untouched.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	ServiceAccountName string `json:"serviceAccountName"`

	// PolicyRef names an AgentPolicy in this namespace. When that policy's kill
	// switch is engaged, this identity's Vault entity is disabled too, so every
	// token the agents hold stops working immediately.
	// +optional
	PolicyRef *PolicyReference `json:"policyRef,omitempty"`

	// Vault issues the agents short-lived tokens through the Kubernetes auth method.
	// Leash manages a Vault ACL policy, an auth role and an identity entity for it.
	// +optional
	Vault *VaultSpec `json:"vault,omitempty"`
}

// PolicyReference refers to an AgentPolicy in the same namespace.
type PolicyReference struct {
	// Name of the AgentPolicy.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
}

// VaultSpec configures the agents' Vault access.
type VaultSpec struct {
	// AuthMethod the agents log in with:
	//   - kubernetes (the default): Vault's Kubernetes auth method.
	//   - jwt: Vault's JWT auth method, validating the pods' projected
	//     ServiceAccount tokens. Each Vault token then records the pod it was
	//     issued to, and Leash revokes a pod's tokens once the pod exits.
	// +optional
	// +kubebuilder:default=kubernetes
	// +kubebuilder:validation:Enum=kubernetes;jwt
	AuthMethod VaultAuthMethod `json:"authMethod,omitempty"`

	// AuthMount is the path of the auth method the agents log in with. Defaults
	// to kubernetes, or jwt with authMethod jwt.
	// +optional
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9_\-.]+(/[A-Za-z0-9_\-.]+)*$`
	AuthMount string `json:"authMount,omitempty"`

	// Audience the agents' projected ServiceAccount tokens must be issued for,
	// with authMethod jwt. Defaults to vault.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	Audience string `json:"audience,omitempty"`

	// TTL of tokens issued to the agents, between 1m and 24h. Defaults to 15m.
	// Tokens cannot be renewed past it, so agents must log in again.
	// +optional
	// +kubebuilder:default="15m"
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('1m') && duration(self) <= duration('24h')",message="ttl must be between 1m and 24h"
	TTL *metav1.Duration `json:"ttl,omitempty"`

	// SecretPaths the agents may read, for example
	// secret/data/agents/claude/github-token or database/creds/readonly.
	// Later path segments may use Vault globs (* and +). The first segment must be
	// a literal mount name, and sys/, auth/ and identity/ are not allowed.
	// +required
	// +listType=atomic
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MaxLength=256
	// +kubebuilder:validation:items:Pattern=`^[A-Za-z0-9_\-.]+/[A-Za-z0-9_\-./+*]*$`
	// +kubebuilder:validation:XValidation:rule="self.all(p, !p.startsWith('sys/') && !p.startsWith('auth/') && !p.startsWith('identity/'))",message="sys/, auth/ and identity/ paths are not allowed"
	SecretPaths []string `json:"secretPaths"`

	// RevokeOnFreeze lists lease prefixes to revoke when the kill switch is
	// engaged, for example database/creds/claude-agent. Disabling the entity
	// already rejects the agents' Vault tokens; this also invalidates dynamic
	// credentials (database passwords, cloud keys) they were issued, which
	// would otherwise stay valid until their TTL. Revocation hits every lease
	// under the prefix, so use roles dedicated to this agent. Each prefix must
	// be one of secretPaths or under one (checked by the operator, which reports
	// InvalidIdentity otherwise), and the operator's Vault token needs
	// update and sudo on sys/leases/revoke-prefix/<prefix>.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:items:MaxLength=256
	// +kubebuilder:validation:items:Pattern=`^[A-Za-z0-9_\-.]+(/[A-Za-z0-9_\-.]+)+$`
	// +kubebuilder:validation:XValidation:rule="self.all(p, !p.startsWith('sys/') && !p.startsWith('auth/') && !p.startsWith('identity/') && !p.startsWith('cubbyhole/'))",message="sys/, auth/, identity/ and cubbyhole/ prefixes are not allowed"
	RevokeOnFreeze []string `json:"revokeOnFreeze,omitempty"`
}

// VaultStatus reports what Leash manages in Vault for this identity.
type VaultStatus struct {
	// AuthMethod, AuthMount and Role the agents log in with:
	// vault write auth/<authMount>/login role=<role> jwt=<service account token>
	AuthMethod VaultAuthMethod `json:"authMethod,omitempty"`
	AuthMount  string          `json:"authMount,omitempty"`
	Role       string          `json:"role,omitempty"`

	// Policy is the Vault ACL policy granting read on secretPaths.
	Policy string `json:"policy,omitempty"`

	// EntityID of the Vault identity entity the agents' tokens belong to.
	EntityID string `json:"entityID,omitempty"`

	// EntityAlias is <namespace>/<serviceAccountName> on the auth mount, or
	// system:serviceaccount:<namespace>:<serviceAccountName> with jwt.
	EntityAlias string `json:"entityAlias,omitempty"`

	// EntityManaged is true when Leash created the entity, and so deletes it with
	// the identity. An entity Vault created on an earlier login is re-enabled and
	// left in place instead.
	EntityManaged bool `json:"entityManaged,omitempty"`
}

// AgentIdentityStatus defines the observed state of AgentIdentity.
type AgentIdentityStatus struct {
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Phase is Active, Frozen or Error.
	// +optional
	// +kubebuilder:validation:Enum=Active;Frozen;Error
	Phase Phase `json:"phase,omitempty"`

	// ServiceAccount the agents run as.
	// +optional
	ServiceAccount string `json:"serviceAccount,omitempty"`

	// Vault reports the managed Vault objects.
	// +optional
	Vault *VaultStatus `json:"vault,omitempty"`

	// FrozenAt is when the linked AgentPolicy's kill switch last disabled this identity.
	// +optional
	FrozenAt *metav1.Time `json:"frozenAt,omitempty"`

	// LeasesRevokedAt is when the spec.vault.revokeOnFreeze leases were revoked
	// for the current freeze. Cleared on unfreeze.
	// +optional
	LeasesRevokedAt *metav1.Time `json:"leasesRevokedAt,omitempty"`

	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=aid,categories=leash
// +kubebuilder:storageversion
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="ServiceAccount",type=string,JSONPath=`.spec.serviceAccountName`
// +kubebuilder:printcolumn:name="Vault Role",type=string,JSONPath=`.status.vault.role`
// +kubebuilder:printcolumn:name="Policy",type=string,JSONPath=`.spec.policyRef.name`,priority=1
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// AgentIdentity gives agents a scoped ServiceAccount and short-lived Vault credentials
// that the AgentPolicy kill switch can cut off instantly.
type AgentIdentity struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   AgentIdentitySpec   `json:"spec"`
	Status AgentIdentityStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// AgentIdentityList contains a list of AgentIdentity.
type AgentIdentityList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []AgentIdentity `json:"items"`
}

func init() {
	SchemeBuilder.Register(&AgentIdentity{}, &AgentIdentityList{})
}
