package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// SandboxRun condition types (design-operator.md §4.12, filed from
// design-studio.md §5.1/OQ-studio-02). Each has exactly one writer: the
// sandboxrun controller.
const (
	ConditionProvisioned      = "Provisioned"
	ConditionTeardownComplete = "TeardownComplete"
)

// FinalizerTeardown drives ordered sandbox teardown (§5.6): the namespace is
// deleted, the lease revocation and budget-close signals are issued, and only
// then is the CR allowed to go away.
const FinalizerTeardown = "agents.weftplane.io/teardown"

// AnnSandbox marks a SandboxRun CR and its namespace for the orphan sweep and
// the sandbox admission context (§5.3).
const AnnSandbox = "weftplane.io/sandbox"

// AnnReleaseDigest optionally carries the release revision content hash
// (^sha256:[a-f0-9]{64}$) on a SandboxRun; materialized as WP_RELEASE_DIGEST
// and a pod-template annotation for emitted telemetry (§4.12).
const AnnReleaseDigest = "weftplane.release.digest"

// AnnLeaseRevoked is stamped on the CR during teardown so Core can act on the
// revocation even after the events have scrolled away (§5.6).
const AnnLeaseRevoked = "agents.weftplane.io/lease-revoked"

// SandboxResource are the per-namespace ResourceQuota inputs (§5.1). CPU and
// memory are Kubernetes quantities; pods is the object cap.
type SandboxResource struct {
	// +kubebuilder:validation:MaxLength=64
	CPU string `json:"cpu"`
	// +kubebuilder:validation:MaxLength=64
	Memory string `json:"memory"`
	// +kubebuilder:validation:Minimum=1
	Pods int `json:"pods"`
}

// SandboxBudget carries the studio-computed clamped caps (§5.5): the applied
// values are stamped into status.appliedBudget at Provisioned so the run view
// shows what was enforced. Optional until the studio composer rider lands;
// absent means no budget caps were submitted with the run.
type SandboxBudget struct {
	// +kubebuilder:validation:Minimum=0
	TokenCap int64 `json:"tokenCap"`
	// +kubebuilder:validation:Minimum=0
	CostCapMicros int64 `json:"costCapMicros"`
}

// AppliedBudget is the operator-stamped record of the caps actually enforced
// for the run (§5.5); operator-owned status, never re-derived.
type AppliedBudget struct {
	TokenCap      int64 `json:"tokenCap"`
	CostCapMicros int64 `json:"costCapMicros"`
}

// SandboxGatewayLease names the Secret the run-scoped gateway token rides in
// (§5.1): written via Core into the CR's namespace, copied into the sandbox
// namespace by the controller.
type SandboxGatewayLease struct {
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern="^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$"
	SecretName string `json:"secretName"`
}

// SandboxRedaction is the Lens ruleset stamp (§4.7); recorded, never applied
// by the Operator — redaction is studio-side before persistence.
type SandboxRedaction struct {
	Ruleset int `json:"ruleset"`
}

// SandboxTelemetry controls the lens-ingest egress allowance (§5.3): when
// true, the run-scoped ingest Secret is injected and the NetworkPolicy gains
// the lens-ingest egress rule.
type SandboxTelemetry struct {
	Ingest bool `json:"ingest"`
}

// SandboxRunSpec is the studio-authored half of the CR (§5.1); field names
// mirror the studio composer (internal/sandbox/compose.go) exactly. The
// embedded definition is self-contained: materialization never depends on
// studio being reachable.
type SandboxRunSpec struct {
	// Workspace owns the run; rides the namespace label for Lens queries and
	// cost attribution (§5.7).
	// +kubebuilder:validation:MaxLength=63
	Workspace string `json:"workspace"`
	// Project is informational (§5.1).
	// +kubebuilder:validation:MaxLength=253
	Project string `json:"project,omitempty"`
	// DefinitionDigest pins the embedded definition: "sha256:<64 hex>",
	// verified by the controller before any child is created.
	// +kubebuilder:validation:Pattern="^sha256:[a-f0-9]{64}$"
	DefinitionDigest string `json:"definitionDigest"`
	// Definition is the AgentDefinition JSON (v1alpha1 spec shape), ≤ 256 KiB,
	// verified against definitionDigest (§5.1). RawExtension preserves it
	// byte-exact for the hash check; required by the schema, and its
	// non-emptiness/well-formedness is a controller backstop (a CEL rule
	// cannot see inside a preserved-unknown object).
	Definition runtime.RawExtension `json:"definition"`
	// TTL is the hard teardown deadline (§5.6): parsed as a Go duration,
	// bounded (0, 8h] by the controller backstop; expiresAt is derived once
	// at provision and never extended.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=32
	TTL string `json:"ttl"`
	// Resources feeds the per-namespace ResourceQuota + LimitRange (§5.7).
	Resources SandboxResource `json:"resources"`
	// Budget carries the studio-computed clamped caps (RATIFIED addition,
	// §5.5); stamped into status.appliedBudget at Provisioned. Optional —
	// the studio composer rider adds it in a follow-up.
	// +optional
	Budget *SandboxBudget `json:"budget,omitempty"`
	// GatewayLease names the lease Secret in the CR's namespace (§5.3).
	GatewayLease SandboxGatewayLease `json:"gatewayLease"`
	// EgressProfile is the only allowed profile set (§5.3): "gateway"
	// always, "gateway+lens" exactly when telemetry.ingest (CEL-enforced).
	// +kubebuilder:validation:Enum=gateway;gateway+lens
	EgressProfile string `json:"egressProfile"`
	// Redaction is the Lens ruleset stamp (§4.7).
	Redaction SandboxRedaction `json:"redaction"`
	// Telemetry controls the lens-ingest egress allowance (§5.3).
	Telemetry SandboxTelemetry `json:"telemetry"`
}

// SandboxRunStatus is operator-owned only (§5.1): studio/Core never write it.
// expiresAt is set once at provision and never extended (§5.6).
type SandboxRunStatus struct {
	StatusCommon `json:",inline"`
	// Namespace is the ephemeral sandbox namespace (wp-sbx-<runId>).
	// +kubebuilder:validation:MaxLength=253
	Namespace string `json:"namespace,omitempty"`
	// ProvisionedAt is stamped once at provision; the TTL deadline is derived
	// from it on every controller restart (deterministic, no external state).
	// +optional
	ProvisionedAt *metav1.Time `json:"provisionedAt,omitempty"`
	// ExpiresAt is provisionedAt + ttl, stamped once and never extended
	// (§5.6: wall-clock enforcement).
	// +optional
	ExpiresAt *metav1.Time `json:"expiresAt,omitempty"`
	// AppliedBudget records the caps actually enforced (§5.5). Absent when
	// the CR carried no spec.budget.
	// +optional
	AppliedBudget *AppliedBudget `json:"appliedBudget,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,path=sandboxruns,singular=sandboxrun
// +kubebuilder:storageversion
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Expires",type=date,JSONPath=`.status.expiresAt`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="self.metadata.name.startsWith('sbx-')",message="SandboxRun names are sbx-<runId> (§5.1)"
// +kubebuilder:validation:XValidation:rule="(self.spec.egressProfile == 'gateway+lens') == self.spec.telemetry.ingest",message="egressProfile gateway+lens is allowed exactly when telemetry.ingest is set (§5.3)"
// The weftplane.io/sandbox=true annotation requirement is NOT expressible in
// CEL — metadata.annotations is not exposed to the CEL environment (verified
// k8s 1.37, see agentprompt_types.go). Enforcement: reconcile-time condition.

// SandboxRun is an ephemeral single-run sandbox (§5.1): studio composes it,
// Core's service account writes it, and the Operator owns reconciliation and
// the entire status. The sandbox namespace wp-sbx-<runId> is created by the
// controller and reaped at the hard deadline.
type SandboxRun struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   SandboxRunSpec   `json:"spec"`
	Status SandboxRunStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// SandboxRunList contains a list of SandboxRun.
type SandboxRunList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []SandboxRun `json:"items"`
}

func init() {
	SchemeBuilder.Register(&SandboxRun{}, &SandboxRunList{})
}
