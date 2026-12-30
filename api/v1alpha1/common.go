package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Condition types (design-operator.md §4.0/§4.11). Each type has exactly one writer.
const (
	ConditionReady              = "Ready"
	ConditionVerified           = "Verified"
	ConditionPolicyCompliant    = "PolicyCompliant"
	ConditionPlaced             = "Placed"
	ConditionSyncFailed         = "SyncFailed"
	ConditionLeaseRefreshFailed = "LeaseRefreshFailed"
)

// Finalizers.
const (
	// FinalizerCleanup drives ordered drain of rendered children (§6.4).
	FinalizerCleanup = "agents.weftplane.io/cleanup"
)

// Annotations (§4.0).
const (
	AnnDigest        = "annotations.weftplane.io/digest"
	AnnChannel       = "agents.weftplane.io/channel"
	AnnDecisionID    = "agents.weftplane.io/decision-id"
	AnnFleetRevision = "agents.weftplane.io/fleet-revision"
	AnnDigestSet     = "agents.weftplane.io/digest-set"
	// AnnForceDelete bypasses a stuck drain (§6.4); grants no privilege beyond
	// CR update — an updater can always remove the finalizer directly.
	AnnForceDelete = "agents.weftplane.io/force-delete"
	// AnnSandboxDigest carries the owning SandboxRun's spec.definitionDigest
	// on a §5.7 sandbox-materialized AgentDefinition (the definition itself
	// is the CR spec, so the pin records what the run was admitted against).
	AnnSandboxDigest = "annotations.weftplane.io/sandbox-digest"
	// AnnRuntimeMaintained marks Secrets written by the operator's lease
	// refresh loop; only those Secrets are excluded from the digest-set.
	AnnRuntimeMaintained  = "weftplane.io/runtime-maintained"
	RuntimeMaintainedTrue = "true"
)

// SecretShapePredicate is the published regex for secret-shaped keys in free-form
// string maps (§7.4). The CEL rules and the validating webhook share it; keep the
// literal inside the kubebuilder markers in sync with this constant.
const SecretShapePredicate = `(^|[_-])(password|passwd|secret|token|api[_-]?key|private[_-]?key|credential|access[_-]?key)([_-]|$)`

// ArtifactRef pins an OCI artifact by digest (§4.9). Channels resolve at write
// time, never at runtime (§5.4); the digest is the only authoritative reference.
type ArtifactRef struct {
	// Repository is `<registry-host>/<path>` validated against the OCI distribution
	// grammar (lowercase alphanumerics; separators . _ __ - between runs; no tag/digest
	// suffix — the pin lives in Digest). Registries with non-standard ports are not
	// representable in v1alpha1.
	// +kubebuilder:validation:MaxLength=255
	// +kubebuilder:validation:Pattern="^[a-z0-9]+((\\.|_|__|-+)[a-z0-9]+)*(/[a-z0-9]+((\\.|_|__|-+)[a-z0-9]+)*)*$"
	Repository string `json:"repository"`
	// Digest is the immutable pin; enforced to sha256 form everywhere it appears.
	// +kubebuilder:validation:Pattern="^sha256:[a-f0-9]{64}$"
	Digest string `json:"digest"`
	// Version is informational only; the digest is authoritative.
	// +kubebuilder:validation:MaxLength=128
	Version string `json:"version,omitempty"`
	// Path is layer-relative; traversal is rejected (§4.4). The pattern encodes
	// "no '..' substring" in RE2 (a CEL contains() rule exceeds the apiserver cost
	// budget on unbounded strings); MaxLength bounds the string for cost estimation.
	// +kubebuilder:validation:MaxLength=512
	// +kubebuilder:validation:Pattern="^([^.]|\\.[^.])*$"
	Path string `json:"path,omitempty"`
}

// PinnedRef nests an ObjectDigestRef under a "ref" key — the on-wire shape of
// AgentDefinition.spec.skills/prompts items (§4.1).
type PinnedRef struct {
	Ref ObjectDigestRef `json:"ref"`
}

// ValueSource is plain data or a secret reference — never a literal secret.
// Exactly one of the two sources must be set; secret-shaped keys may not carry a
// literal value (enforced on the maps holding ValueSource entries).
// +kubebuilder:validation:XValidation:rule="has(self.value) != has(self.secretKeyRef)",message="exactly one of value or secretKeyRef is required (D10)"
type ValueSource struct {
	// Value is plain configuration data; never a secret.
	// +kubebuilder:validation:MaxLength=4096
	Value string `json:"value,omitempty"`
	// SecretKeyRef is resolved by kubelet at pod start; the Operator never reads it.
	SecretKeyRef *SecretKeyRef `json:"secretKeyRef,omitempty"`
}

// SecretKeyRef targets a key of a Secret in the same namespace.
type SecretKeyRef struct {
	// Name is a DNS-1123 subdomain (Secret name).
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern="^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$"
	Name string `json:"name"`
	// Key is a Secret key (k8s key charset).
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern="^[-._a-zA-Z0-9]+$"
	Key string `json:"key"`
}

// ConfigMapKeyRef targets a key of a ConfigMap in the same namespace.
type ConfigMapKeyRef struct {
	// Name is a DNS-1123 subdomain (ConfigMap name).
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern="^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$"
	Name string `json:"name"`
	// Key is a ConfigMap key (k8s key charset).
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern="^[-._a-zA-Z0-9]+$"
	Key string `json:"key"`
}

// LocalObjectRef names an object in the same namespace.
type LocalObjectRef struct {
	// Name is a DNS-1123 subdomain.
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern="^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$"
	Name string `json:"name"`
}

// ObjectDigestRef names a same-namespace object plus its pinned digest.
type ObjectDigestRef struct {
	// Name is a DNS-1123 subdomain.
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern="^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$"
	Name string `json:"name"`
	// Digest is the pinned digest of the referenced object's artifact.
	// +kubebuilder:validation:Pattern="^sha256:[a-f0-9]{64}$"
	Digest string `json:"digest"`
}

// ResolvedRef records a reference resolved at last reconcile (§4.1 status).
type ResolvedRef struct {
	// +kubebuilder:validation:MaxLength=253
	Kind string `json:"kind"`
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
	// +kubebuilder:validation:Pattern="^sha256:[a-f0-9]{64}$"
	Digest string `json:"digest,omitempty"`
}

// ChildRef identifies a rendered child and its canonical digest (§5.5 digest-set).
type ChildRef struct {
	// +kubebuilder:validation:MaxLength=253
	Kind string `json:"kind"`
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
	// +kubebuilder:validation:Pattern="^sha256:[a-f0-9]{64}$"
	Digest string `json:"digest,omitempty"`
}

// WorkloadRef names the workload an adapter rendered for a spec (§4.3 status).
type WorkloadRef struct {
	// +kubebuilder:validation:MaxLength=253
	Kind string `json:"kind"`
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
}

// ParameterDef declares a named input; plain metadata, never values (§4.4).
type ParameterDef struct {
	// +kubebuilder:validation:MaxLength=255
	Name        string `json:"name"`
	Type        string `json:"type,omitempty"`
	Description string `json:"description,omitempty"`
	Required    bool   `json:"required,omitempty"`
}

// StatusCommon is the observedGeneration + conditions preamble shared by statuses.
type StatusCommon struct {
	// ObservedGeneration is set on every status write (§4.0).
	ObservedGeneration int64 `json:"observedGeneration"`
	// DecisionID mirrors the agents.weftplane.io/decision-id annotation that
	// Gate's controller writes post-admission (§4.0). The Operator copies it
	// into status and never sets the annotation itself; absent annotation
	// means no gate decision is recorded.
	// +optional
	// +kubebuilder:validation:MaxLength=255
	DecisionID string             `json:"decisionId,omitempty"`
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}
