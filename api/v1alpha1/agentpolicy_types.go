package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// PolicyScope selects the workspaces, kinds, and target CRs a policy applies to (§4.6).
type PolicyScope struct {
	// Workspaces: empty = all.
	Workspaces []string `json:"workspaces,omitempty"`
	// Kinds: publish | promotion | deploy | runtime.
	Kinds []string `json:"kinds,omitempty"`
	// Selector is a label selector over target CRs.
	Selector *metav1.LabelSelector `json:"selector,omitempty"`
}

// CELPolicy is a CEL rule using the versioned C5 built-in set (§4.6).
type CELPolicy struct {
	Expression string `json:"expression"`
}

// RegoPolicy is a Rego bundle reference; bundles are pinned by digest and
// cosign-verified by Gate.
type RegoPolicy struct {
	BundleRef ArtifactRef `json:"bundleRef"`
}

// PolicyRule is one governance rule; the DSL is owned by Gate (C5) — this is the
// storage shape (§4.6). The type discriminator must match the payload present.
// +kubebuilder:validation:XValidation:rule="(self.type == 'cel' && has(self.cel) && !has(self.rego)) || (self.type == 'rego' && has(self.rego) && !has(self.cel))",message="type must match payload: cel requires cel and forbids rego; rego requires rego and forbids cel"
type PolicyRule struct {
	// +kubebuilder:validation:MinLength=1
	ID string `json:"id"`
	// Type is cel | rego.
	// +kubebuilder:validation:Enum=cel;rego
	Type string      `json:"type"`
	Cel  *CELPolicy  `json:"cel,omitempty"`
	Rego *RegoPolicy `json:"rego,omitempty"`
	// Action is allow | deny | require-approval.
	// +kubebuilder:validation:Enum=allow;deny;require-approval
	Action  string `json:"action"`
	Message string `json:"message,omitempty"`
}

// Enforcement selects hard (deny) or audit mode (§4.6).
type Enforcement struct {
	// Mode is hard | audit.
	// +kubebuilder:validation:Enum=hard;audit
	Mode string `json:"mode"`
}

// AgentPolicySpec is the governance constraint storage shape (§4.6).
type AgentPolicySpec struct {
	Scope       PolicyScope  `json:"scope"`
	Rules       []PolicyRule `json:"rules"`
	Enforcement Enforcement  `json:"enforcement,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,path=agentpolicies,singular=agentpolicy
// +kubebuilder:storageversion

// AgentPolicy is schema only: the Operator defines the storage shape; Gate (C5)
// owns semantics, evaluation, and the policy webhook. Status is written by Gate,
// not the Operator (§4.6).
type AgentPolicy struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   AgentPolicySpec   `json:"spec"`
	Status AgentPolicyStatus `json:"status,omitempty"`
}

// AgentPolicyStatus is written by Gate (C5) (§4.6).
type AgentPolicyStatus struct {
	StatusCommon `json:",inline"`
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
