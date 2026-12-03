package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// RuntimeSpec is the release runtime: adapter selection plus workload shape (§4.2).
type RuntimeSpec struct {
	// Adapter is kagent | custom-agent; the default renders via kagent.
	// +kubebuilder:default="kagent"
	// +kubebuilder:validation:Enum=kagent;custom-agent
	Adapter string `json:"adapter,omitempty"`
	// Replicas defaults to 1; range 0..99.
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=99
	Replicas  *int32                       `json:"replicas,omitempty"`
	Resources *corev1.ResourceRequirements `json:"resources,omitempty"`
	// ImagePullSecrets are secret *references* only; kubelet resolves them.
	ImagePullSecrets []corev1.LocalObjectReference `json:"imagePullSecrets,omitempty"`
	// ServiceAccountName must resolve to an existing SA in-namespace (webhook check, §7.1).
	// +kubebuilder:default="default"
	ServiceAccountName string `json:"serviceAccountName,omitempty"`
}

// AgentReleaseSpec is the desired state of a release (§4.2). The artifact pin is
// immutable: changing it is a new release, never an in-place mutation (§6.3).
// +kubebuilder:validation:XValidation:rule="oldSelf.artifact.digest == self.artifact.digest && oldSelf.artifact.repository == self.artifact.repository",message="spec.artifact is immutable — create a new AgentRelease to change the pin (§6.3)"
// Plain transition rule (update-only evaluation): no optionalOldSelf wrapper and no
// orValue default — an empty-string CEL literal in a doc comment is rewritten to
// U+201D by gofmt's quote normalization, which breaks the CEL parse.
type AgentReleaseSpec struct {
	// Artifact is THE reference: by digest, always (§5.1 rule 1).
	Artifact ArtifactRef `json:"artifact"`
	// DefinitionRef is an optional AgentDefinition overlay in the same namespace.
	DefinitionRef *LocalObjectRef `json:"definitionRef,omitempty"`
	Runtime       RuntimeSpec     `json:"runtime,omitempty"`
	// Values are per-release config; exactly one of value | secretKeyRef per entry
	// (on ValueSource), and secret-shaped keys may not carry a literal value.
	// MaxProperties bounds the CEL cost of the key predicate (apiserver budget).
	// +kubebuilder:validation:MaxProperties=128
	// +kubebuilder:validation:XValidation:rule="self.all(k, !k.lowerAscii().matches('(^|[_-])(password|passwd|secret|token|api[_-]?key|private[_-]?key|credential|access[_-]?key)([_-]|$)') || !has(self[k].value))",message="secret-shaped keys must use secretKeyRef, not a literal value (D10)"
	Values map[string]ValueSource `json:"values,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,path=agentreleases,singular=agentrelease
// +kubebuilder:storageversion
// +kubebuilder:printcolumn:name="Artifact",type=string,JSONPath=`.spec.artifact.repository`
// +kubebuilder:printcolumn:name="Version",type=string,JSONPath=`.spec.artifact.version`
// +kubebuilder:printcolumn:name="Adapter",type=string,JSONPath=`.spec.runtime.adapter`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="has(self.spec.artifact) && self.spec.artifact.digest.matches('^sha256:[a-f0-9]{64}$')",message="spec.artifact.digest is required and must be a sha256 digest"
// NOTE: the §4.0/§4.2 digest-annotation check (required, == spec.artifact.digest) is
// NOT expressible in CRD validation CEL — metadata.annotations is not exposed to the
// CEL environment (verified k8s 1.37: "undefined field"). Enforcement: §3.4 validating
// webhook + reconcile-time SyncFailed/Ready=false (fail-closed, never deploy unpinned).

// AgentRelease binds an immutable artifact (by digest) to a target environment;
// it is the CR that drives all reconciliation and carries deployment status (§4.2).
// Rollback creates a NEW release (§6.3); the writer resolves any channel to a
// digest at write time.
type AgentRelease struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   AgentReleaseSpec   `json:"spec"`
	Status AgentReleaseStatus `json:"status,omitempty"`
}

// AgentReleaseStatus is the observed state of a release (§4.2/§4.9). Revision and
// AppliedFleetRevision are monotonic at the schema level (§5.6) — even a
// privileged writer cannot regress them.
// +kubebuilder:validation:XValidation:rule="self.revision >= oldSelf.revision && self.appliedFleetRevision >= oldSelf.appliedFleetRevision",message="status.revision and status.appliedFleetRevision are monotonic (§5.6)"
type AgentReleaseStatus struct {
	StatusCommon `json:",inline"`
	// Revision is monotonically increasing; it never decreases across controller restarts (§5.6).
	Revision int64 `json:"revision"`
	// AppliedFleetRevision mirrors agents.weftplane.io/fleet-revision (0 = none); regressions are denied.
	AppliedFleetRevision int64 `json:"appliedFleetRevision"`
	// Children is the rendered set with digests (§5.5 evidence).
	Children []ChildRef `json:"children,omitempty"`
	Endpoint string     `json:"endpoint,omitempty"`
	// Adapter is the adapter that rendered (== spec.runtime.adapter).
	Adapter string `json:"adapter,omitempty"`
}

// +kubebuilder:object:root=true

// AgentReleaseList contains a list of AgentRelease.
type AgentReleaseList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []AgentRelease `json:"items"`
}

func init() {
	SchemeBuilder.Register(&AgentRelease{}, &AgentReleaseList{})
}
