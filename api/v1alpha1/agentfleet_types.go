package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ClusterOverride patches values for one cluster (§4.7).
type ClusterOverride struct {
	// ClusterName is a DNS-1123 subdomain (Fleet-registered cluster name).
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern="^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$"
	ClusterName string `json:"clusterName"`
	// Values follow the AgentRelease ValueSource rules (exactly-one via the shared
	// type). NOTE: the secret-shaped-key rule is NOT repeated here — the map-index
	// CEL cost exceeds the apiserver budget in this nested context (45.7x); the §3.4
	// validating webhook performs secret-shape defense-in-depth on free-form maps.
	// +kubebuilder:validation:MaxProperties=128
	Values map[string]ValueSource `json:"values,omitempty"`
}

// RolloutStep is one strategy step (§4.7).
type RolloutStep struct {
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=100
	TargetPercent int32  `json:"targetPercent"`
	PauseDuration string `json:"pauseDuration,omitempty"`
}

// RolloutStrategy selects the placement rollout shape (§4.7).
type RolloutStrategy struct {
	// Type is all-at-once | rolling | canary.
	// +kubebuilder:validation:Enum=all-at-once;rolling;canary
	Type  string        `json:"type,omitempty"`
	Steps []RolloutStep `json:"steps,omitempty"`
}

// Placement is the multi-cluster placement spec (§4.7).
type Placement struct {
	// ClusterSelector is a label selector over Fleet-registered clusters.
	ClusterSelector *metav1.LabelSelector `json:"clusterSelector,omitempty"`
	Overrides       []ClusterOverride     `json:"overrides,omitempty"`
	Strategy        *RolloutStrategy      `json:"strategy,omitempty"`
}

// AgentFleetSpec is the placement spec (§4.7).
type AgentFleetSpec struct {
	// ReleaseRef is the source AgentRelease. It resolves in the AgentFleet's own
	// namespace by default, or in the namespace named by the AgentFleet metadata
	// annotation `weftplane.io/release-namespace` when present and non-empty
	// (Fleet validates it as a DNS-1123 label and fails closed when invalid).
	ReleaseRef LocalObjectRef `json:"releaseRef"`
	Placement  Placement      `json:"placement"`
}

// PerClusterStatus records per-cluster placement state (§4.7).
type PerClusterStatus struct {
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern="^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$"
	Cluster    string             `json:"cluster"`
	Revision   int64              `json:"revision"`
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,path=agentfleets,singular=agentfleet
// +kubebuilder:storageversion

// AgentFleet is schema only: placement logic, rollout, and status are Fleet's (C7).
// The Operator merely honors the final per-cluster manifests Fleet produces (§4.7, §3.5).
type AgentFleet struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   AgentFleetSpec   `json:"spec"`
	Status AgentFleetStatus `json:"status,omitempty"`
}

// AgentFleetStatus is written by Fleet (C7) (§4.7).
type AgentFleetStatus struct {
	StatusCommon `json:",inline"`
	PerCluster   []PerClusterStatus `json:"perCluster,omitempty"`
}

// +kubebuilder:object:root=true

// AgentFleetList contains a list of AgentFleet.
type AgentFleetList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []AgentFleet `json:"items"`
}

func init() {
	SchemeBuilder.Register(&AgentFleet{}, &AgentFleetList{})
}
