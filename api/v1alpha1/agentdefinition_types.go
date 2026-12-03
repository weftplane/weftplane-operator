package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// ModelProfile selects the model provider and parameters (§4.1).
// +kubebuilder:validation:XValidation:rule="self.provider == 'Gateway' || has(self.apiKeySecretRef)",message="apiKeySecretRef is required unless provider is Gateway"
type ModelProfile struct {
	// Provider is an open string: OpenAI|Anthropic|AzureOpenAI|Gemini|Bedrock|Ollama|Gateway and future ones; adapters fail closed on unmapped values.
	// +kubebuilder:validation:MaxLength=64
	Provider string `json:"provider"`
	// +kubebuilder:validation:MaxLength=255
	Model string `json:"model"`
	// BaseURL is a self-hosted or gateway endpoint; never a secret.
	// +kubebuilder:validation:MaxLength=2048
	BaseURL string `json:"baseUrl,omitempty"`
	// Parameters are plain data only; self is the map, macros iterate its keys.
	// MaxProperties bounds the CEL cost of the key predicate (apiserver budget).
	// +kubebuilder:validation:MaxProperties=64
	// +kubebuilder:validation:XValidation:rule="self.all(k, !k.lowerAscii().matches('(^|[_-])(password|passwd|secret|token|api[_-]?key|private[_-]?key|credential|access[_-]?key)([_-]|$)'))",message="parameters must not contain secret-shaped keys (D10)"
	Parameters map[string]string `json:"parameters,omitempty"`
	// APIKeySecretRef is required unless Provider is "Gateway" (key held by the Gateway).
	APIKeySecretRef *SecretKeyRef `json:"apiKeySecretRef,omitempty"`
}

// Instructions is the system-prompt source; exactly one of the three sources (CEL).
// +kubebuilder:validation:XValidation:rule="[(has(self.inline)), (has(self.configMapRef)), (has(self.artifactRef))].filter(e, e).size() == 1",message="exactly one of inline, configMapRef, artifactRef is required"
type Instructions struct {
	Inline       *string          `json:"inline,omitempty"`
	ConfigMapRef *ConfigMapKeyRef `json:"configMapRef,omitempty"`
	ArtifactRef  *ArtifactRef     `json:"artifactRef,omitempty"`
}

// ToolRef references an MCPArtifact in the same namespace with an optional tool allowlist.
type ToolRef struct {
	MCPRef LocalObjectRef `json:"mcpRef"`
	// Tools is an allowlist; the subset check against the MCPArtifact is a
	// validating-webhook referential check (§3.4), not in-schema CEL.
	Tools []string `json:"tools,omitempty"`
}

// SubAgentRef names an AgentDefinition in the same namespace (§4.1).
type SubAgentRef struct {
	// Name is a DNS-1123 subdomain.
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern="^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$"
	Name string `json:"name"`
}

// AgentDefinitionRuntime selects the rendering adapter (§4.1).
type AgentDefinitionRuntime struct {
	// Adapter defaults to kagent; custom-agent selects the fallback adapter.
	// +kubebuilder:default="kagent"
	// +kubebuilder:validation:Enum=kagent;custom-agent
	Adapter string `json:"adapter,omitempty"`
}

// AgentDefinitionSpec is the declarative shape of an agent — the identity half;
// AgentRelease is the deployment half (§4.1). List caps (tools/skills <= 50,
// prompts/subAgents <= 20, kagent parity) are structural MaxItems, not CEL.
type AgentDefinitionSpec struct {
	Description  string       `json:"description,omitempty"`
	ModelProfile ModelProfile `json:"modelProfile"`
	Instructions Instructions `json:"instructions"`
	// +kubebuilder:validation:MaxItems=50
	Tools []ToolRef `json:"tools,omitempty"`
	// Skills and Prompts items cross-check the named object's digest at reconcile
	// time — a cross-object check, so it lives in the webhook/controller, not CEL.
	// +kubebuilder:validation:MaxItems=50
	Skills []PinnedRef `json:"skills,omitempty"`
	// +kubebuilder:validation:MaxItems=20
	Prompts []PinnedRef `json:"prompts,omitempty"`
	// +kubebuilder:validation:MaxItems=20
	SubAgents []SubAgentRef `json:"subAgents,omitempty"`
	// InputSchema and OutputSchema are JSON Schemas. RawExtension is the
	// controller-tools-recognized free-form type (x-kubernetes-preserve-unknown-fields);
	// apiextensions.JSON is not (plain interface{} in k8s v0.37).
	InputSchema  *runtime.RawExtension  `json:"inputSchema,omitempty"`
	OutputSchema *runtime.RawExtension  `json:"outputSchema,omitempty"`
	Runtime      AgentDefinitionRuntime `json:"runtime,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,path=agentdefinitions,singular=agentdefinition
// +kubebuilder:storageversion
// +kubebuilder:printcolumn:name="Adapter",type=string,JSONPath=`.spec.runtime.adapter`
// +kubebuilder:printcolumn:name="Model",type=string,JSONPath=`.spec.modelProfile.model`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="!has(self.spec.subAgents) || !self.spec.subAgents.exists(s, s.name == self.metadata.name)",message="an AgentDefinition may not reference itself (D-op-11; deeper cycles are a webhook graph check)"

// AgentDefinition is the identity half of an agent: model profile, instructions,
// tool/skill/prompt references, sub-agents, and I/O schemas (§4.1). An AgentRelease
// either references a registry bundle embedding this shape or an AgentDefinition overlay.
type AgentDefinition struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   AgentDefinitionSpec   `json:"spec"`
	Status AgentDefinitionStatus `json:"status,omitempty"`
}

// AgentDefinitionStatus is validation + resolution state; the agentrelease-controller
// consumes resolved definitions (§3.2).
type AgentDefinitionStatus struct {
	StatusCommon `json:",inline"`
	ResolvedRefs []ResolvedRef `json:"resolvedRefs,omitempty"`
}

// +kubebuilder:object:root=true

// AgentDefinitionList contains a list of AgentDefinition.
type AgentDefinitionList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []AgentDefinition `json:"items"`
}

func init() {
	SchemeBuilder.Register(&AgentDefinition{}, &AgentDefinitionList{})
}
