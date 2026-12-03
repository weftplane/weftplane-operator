package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// PromptTemplate is one named template with Go-style {{.var}} placeholders (§4.5).
type PromptTemplate struct {
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
	// Template text; placeholders must be a subset of the declared variables
	// (validating-webhook check — RE2 extraction is not expressible in CEL).
	Template string `json:"template"`
}

// InlinePrompt is the inline form of an AgentPrompt source (§4.5).
type InlinePrompt struct {
	// Templates: 1..20 named templates (system, user, few-shot…).
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=20
	Templates []PromptTemplate `json:"templates"`
}

// AgentPromptSource is exactly one of inline | artifact (CEL).
// +kubebuilder:validation:XValidation:rule="[(has(self.inline)), (has(self.artifact))].filter(e, e).size() == 1",message="exactly one of inline, artifact is required"
type AgentPromptSource struct {
	Inline   *InlinePrompt `json:"inline,omitempty"`
	Artifact *ArtifactRef  `json:"artifact,omitempty"`
}

// ModelHints is advisory only (§4.5).
type ModelHints struct {
	Provider string `json:"provider,omitempty"`
	// +kubebuilder:validation:Minimum=0
	ContextWindow int32 `json:"contextWindow,omitempty"`
}

// AgentPromptSpec is a version-controlled prompt template with declared variables (§4.5).
type AgentPromptSpec struct {
	Description string            `json:"description,omitempty"`
	Source      AgentPromptSource `json:"source"`
	Variables   []ParameterDef    `json:"variables,omitempty"`
	ModelHints  *ModelHints       `json:"modelHints,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,path=agentprompts,singular=agentprompt
// +kubebuilder:storageversion
// NOTE: the §4.0 digest-annotation check is NOT expressible in CRD validation CEL —
// metadata.annotations is not exposed to the CEL environment (verified k8s 1.37).
// Enforcement: §3.4 validating webhook + reconcile-time condition.
// +kubebuilder:printcolumn:name="Templates",type=string,JSONPath=`.spec.source.inline.templates[*].name`
// +kubebuilder:printcolumn:name="Source",type=string,JSONPath=`.spec.source.artifact.digest`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// AgentPrompt is a version-controlled prompt template (§4.5); rendered into agent
// configuration — never into ConfigMaps containing secret material.
type AgentPrompt struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   AgentPromptSpec   `json:"spec"`
	Status AgentPromptStatus `json:"status,omitempty"`
}

// AgentPromptStatus is validation state (§4.5).
type AgentPromptStatus struct {
	StatusCommon `json:",inline"`
}

// +kubebuilder:object:root=true

// AgentPromptList contains a list of AgentPrompt.
type AgentPromptList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []AgentPrompt `json:"items"`
}

func init() {
	SchemeBuilder.Register(&AgentPrompt{}, &AgentPromptList{})
}
