package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// InlineSkill is the procedure + examples form of an AgentSkill (§4.4).
type InlineSkill struct {
	Procedure string `json:"procedure"`
	// +kubebuilder:validation:MaxItems=20
	Examples []string `json:"examples,omitempty"`
}

// AgentSkillSource is exactly one of inline | artifact (CEL).
// +kubebuilder:validation:XValidation:rule="[(has(self.inline)), (has(self.artifact))].filter(e, e).size() == 1",message="exactly one of inline, artifact is required"
type AgentSkillSource struct {
	Inline   *InlineSkill `json:"inline,omitempty"`
	Artifact *ArtifactRef `json:"artifact,omitempty"`
}

// AgentSkillSpec is a reusable skill: procedure + examples + required tools (§4.4).
type AgentSkillSpec struct {
	Description string           `json:"description,omitempty"`
	Source      AgentSkillSource `json:"source"`
	// RequiredTools are tool names or MCPArtifact names.
	RequiredTools []string       `json:"requiredTools,omitempty"`
	Parameters    []ParameterDef `json:"parameters,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,path=agentskills,singular=agentskill
// +kubebuilder:storageversion
// NOTE: the §4.0 digest-annotation check is NOT expressible in CRD validation CEL —
// metadata.annotations is not exposed to the CEL environment (verified k8s 1.37).
// Enforcement: §3.4 validating webhook + reconcile-time condition.
// +kubebuilder:printcolumn:name="Source",type=string,JSONPath=`.status.resolvedDigest`
// +kubebuilder:printcolumn:name="Tools",type=string,JSONPath=`.spec.requiredTools[*]`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// AgentSkill is a reusable skill attachable to agents (§4.4). Skills are never
// deployed standalone; they are compiled into agents (kagent ArtifactSource.oci).
type AgentSkill struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   AgentSkillSpec   `json:"spec"`
	Status AgentSkillStatus `json:"status,omitempty"`
}

// AgentSkillStatus is validation + resolution state (§4.4).
type AgentSkillStatus struct {
	StatusCommon `json:",inline"`
	// ResolvedDigest equals spec.source.artifact.digest when applicable.
	ResolvedDigest string `json:"resolvedDigest,omitempty"`
}

// +kubebuilder:object:root=true

// AgentSkillList contains a list of AgentSkill.
type AgentSkillList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []AgentSkill `json:"items"`
}

func init() {
	SchemeBuilder.Register(&AgentSkill{}, &AgentSkillList{})
}
