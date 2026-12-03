package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// MCPImageSource is a containerized MCP server, deployed in-cluster (§4.3).
type MCPImageSource struct {
	// Repository is `<registry-host>/<path>` validated against the OCI distribution
	// grammar (see ArtifactRef.Repository).
	// +kubebuilder:validation:MaxLength=255
	// +kubebuilder:validation:Pattern="^[a-z0-9]+((\\.|_|__|-+)[a-z0-9]+)*(/[a-z0-9]+((\\.|_|__|-+)[a-z0-9]+)*)*$"
	Repository string `json:"repository"`
	// +kubebuilder:validation:Pattern="^sha256:[a-f0-9]{64}$"
	Digest  string   `json:"digest"`
	Command []string `json:"command,omitempty"`
	Args    []string `json:"args,omitempty"`
	// Port is the MCP server's HTTP port.
	// +kubebuilder:default=8080
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port"`
	// ArgsFrom injects plain-data args from a ConfigMap.
	ArgsFrom *ConfigMapKeyRef `json:"args_from,omitempty"`
}

// MCPRemoteSource is a remote MCP over HTTPS — referenced only, never deployed.
type MCPRemoteSource struct {
	// URL must be https (CEL rule row in §4.3; enforced structurally here).
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:Pattern="^https://"
	URL string `json:"url"`
}

// MCPStdioSource is a local-process MCP — resolved inside the agent's pod by the runtime.
type MCPStdioSource struct {
	Command []string `json:"command,omitempty"`
	Args    []string `json:"args,omitempty"`
}

// MCPSource is exactly one of image | remote | stdio (CEL).
// +kubebuilder:validation:XValidation:rule="[(has(self.image)), (has(self.remote)), (has(self.stdio))].filter(e, e).size() == 1",message="exactly one of image, remote, stdio is required"
type MCPSource struct {
	Image  *MCPImageSource  `json:"image,omitempty"`
	Remote *MCPRemoteSource `json:"remote,omitempty"`
	Stdio  *MCPStdioSource  `json:"stdio,omitempty"`
}

// MCPTool is one informational tool entry; the allowlist source for AgentDefinition.tools.
type MCPTool struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=255
	Name string `json:"name"`
	// +kubebuilder:validation:MaxLength=1024
	Description string `json:"description,omitempty"`
}

// HeaderSource is one auth header; secrets ONLY via secretKeyRef.
type HeaderSource struct {
	// Name is an HTTP header token.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern="^[a-zA-Z0-9-]+$"
	Name string `json:"name"`
	// SecretKeyRef is required — the Operator never renders literal auth values.
	SecretKeyRef SecretKeyRef `json:"secretKeyRef"`
}

// MCPExpose controls rendering of the ClusterIP Service for image sources.
type MCPExpose struct {
	// Service defaults to true (structural default).
	// +kubebuilder:default=true
	Service bool `json:"service"`
}

// MCPArtifactSpec registers an MCP server: source, transport, capabilities, tools (§4.3).
// +kubebuilder:validation:XValidation:rule="(has(self.source.image) && (self.transport == 'stdio' || self.transport == 'streamable-http' || self.transport == 'sse')) || (has(self.source.remote) && (self.transport == 'sse' || self.transport == 'streamable-http')) || (has(self.source.stdio) && self.transport == 'stdio')",message="transport must be compatible with the source (image: stdio|streamable-http|sse; remote: sse|streamable-http; stdio: stdio)"
type MCPArtifactSpec struct {
	Source MCPSource `json:"source"`
	// Transport is stdio | sse | streamable-http.
	// +kubebuilder:validation:Enum=stdio;sse;streamable-http
	Transport string `json:"transport"`
	// Description is surfaced to agents choosing tools.
	Description string `json:"description,omitempty"`
	// Capabilities: tools | resources | prompts | sampling | roots. The enum
	// must sit on items — a bare Enum marker on a slice lands on the array
	// schema, rejecting every element (controller-gen marker routing).
	// +kubebuilder:validation:items:Enum=tools;resources;prompts;sampling;roots
	Capabilities []string `json:"capabilities,omitempty"`
	// Tools is informational; allowlist source for AgentDefinition.tools.
	// Non-empty names enforced by MCPTool.Name MinLength=1 (not CEL — the CEL
	// empty-string literal '' would trip gofmt's doc-comment quote normalization).
	// MaxItems keeps the uniqueness CEL estimate inside the CRD admission budget.
	// +kubebuilder:validation:MaxItems=50
	// +kubebuilder:validation:XValidation:rule="self.all(i, self.filter(j, j.name == i.name).size() == 1)",message="tools[].name must be unique (design-operator.md §4.3)"
	Tools []MCPTool `json:"tools,omitempty"`
	// HeadersFrom carries auth headers; secrets only via secretKeyRef.
	HeadersFrom []HeaderSource `json:"headersFrom,omitempty"`
	// Resources applies to deployed image-source MCP servers.
	Resources *corev1.ResourceRequirements `json:"resources,omitempty"`
	Expose    *MCPExpose                   `json:"expose,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,path=mcpartifacts,singular=mcpartifact
// +kubebuilder:storageversion
// NOTE: the §4.0 digest-annotation check (required for image/remote, == spec.source.image.digest)
// is NOT expressible in CRD validation CEL — metadata.annotations is not exposed to the CEL
// environment (verified k8s 1.37). Enforcement: §3.4 validating webhook + reconcile-time condition.
// +kubebuilder:printcolumn:name="Source",type=string,JSONPath=`.spec.source.remote.url`
// +kubebuilder:printcolumn:name="Transport",type=string,JSONPath=`.spec.transport`
// +kubebuilder:printcolumn:name="Tools",type=string,JSONPath=`.spec.tools[*].name`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// MCPArtifact registers an MCP server (§4.3). The mcpartifact-controller renders
// Deployment+Service for source.image only; remote and stdio are referenced, not
// deployed — egress enforcement lives with the Gateway, not here.
type MCPArtifact struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   MCPArtifactSpec   `json:"spec"`
	Status MCPArtifactStatus `json:"status,omitempty"`
}

// MCPArtifactStatus exposes the resolved endpoint and rendered workload (§3.2).
type MCPArtifactStatus struct {
	StatusCommon `json:",inline"`
	// Endpoint: remote: spec.source.remote.url; image: <name>.<ns>.svc:<port>; stdio: "" (n/a).
	Endpoint string `json:"endpoint,omitempty"`
	// Workload is the Deployment name when deployed, else absent.
	Workload *WorkloadRef `json:"workload,omitempty"`
}

// +kubebuilder:object:root=true

// MCPArtifactList contains a list of MCPArtifact.
type MCPArtifactList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []MCPArtifact `json:"items"`
}

func init() {
	SchemeBuilder.Register(&MCPArtifact{}, &MCPArtifactList{})
}
