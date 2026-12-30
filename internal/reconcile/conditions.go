// Package reconcilekit is the shared reconcile kit: condition
// helpers, finalizer/drain, SSA apply, digest-set, and controller options.
// Controllers write children and status ONLY through this package — no raw
// client writes (plan A3 done-when).
package reconcilekit

import (
	"context"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Event reasons (design-operator.md §3.3, §6.4, §6.5, freeze condition C1).
const (
	EventReconciled              = "Reconciled"
	EventRenderFailed            = "RenderFailed"
	EventChildrenUnhealthy       = "ChildrenUnhealthy"
	EventPolicyBlocked           = "PolicyBlocked"
	EventDrained                 = "Drained"
	EventForceDeleted            = "ForceDeleted"
	EventAdapterMissing          = "AdapterMissing"
	EventAdapterCrash            = "AdapterCrash"
	EventDigestUnpinned          = "DigestUnpinned"
	EventBundleUnavailable       = "BundleUnavailable"
	EventBundleStale             = "BundleStale"
	EventHostNotAllowed          = "HostNotAllowed"
	EventDecisionIDSkipped       = "DecisionIDSkipped"
	EventLeaseRefreshFailed      = "LeaseRefreshFailed"
	EventRuntimeMaintainedSecret = "RuntimeMaintainedSecret"

	// Named refusal events mirror the fail-closed render-seam reasons above:
	// the event reason equals the condition reason for exact greppability.
	EventRuntimeUnsupported      = "RuntimeUnsupported"
	EventValuesUnsupported       = "ValuesUnsupported"
	EventParametersUnsupported   = "ParametersUnsupported"
	EventProviderUnsupported     = "ProviderUnsupported"
	EventStdioUnsupported        = "StdioUnsupported"
	EventSkillsUnsupported       = "SkillsUnsupported"
	EventInstructionsUnsupported = "InstructionsUnsupported"
	EventDefinitionUnsupported   = "DefinitionUnsupported"
	EventSubAgentsUnsupported    = "SubAgentsUnsupported"
	EventModelConfigConflict     = "ModelConfigConflict"
)

// SyncFailedReason values carry the failure cause (design §4.11; freeze C1).
const (
	ReasonDigestUnpinned          = "DigestUnpinned"
	ReasonDigestMismatch          = "DigestMismatch"
	ReasonRenderFailed            = "RenderFailed"
	ReasonAdapterMissing          = "AdapterMissing"
	ReasonAdapterCrash            = "AdapterCrash"
	ReasonSSAConflict             = "SSAConflict"
	ReasonBundleUnavailable       = "BundleUnavailable"
	ReasonBundleStale             = "BundleStale"
	ReasonHostNotAllowed          = "HostNotAllowed"
	ReasonPolicyBlocked           = "PolicyBlocked"
	ReasonLeaseRefreshFailed      = "LeaseRefreshFailed"
	ReasonLeaseRefreshed          = "LeaseRefreshed"
	ReasonRuntimeMaintainedSecret = "RuntimeMaintainedSecret"
)

// Fail-closed render seams are surfaced through adapter.RenderError with one
// of these reasons, so a "cannot represent this input" refusal never degrades
// to a generic RenderFailed (§4.11: the reason carries the cause). The
// controller passes RenderError.Reason through verbatim; the runtime-shape
// guard is controller-side because RenderInput carries no spec.runtime.
const (
	ReasonRuntimeUnsupported      = "RuntimeUnsupported"
	ReasonValuesUnsupported       = "ValuesUnsupported"
	ReasonParametersUnsupported   = "ParametersUnsupported"
	ReasonProviderUnsupported     = "ProviderUnsupported"
	ReasonStdioUnsupported        = "StdioUnsupported"
	ReasonSkillsUnsupported       = "SkillsUnsupported"
	ReasonInstructionsUnsupported = "InstructionsUnsupported"
	ReasonDefinitionUnsupported   = "DefinitionUnsupported"
	ReasonSubAgentsUnsupported    = "SubAgentsUnsupported"
	ReasonModelConfigConflict     = "ModelConfigConflict"
)

// SetCondition sets one condition with observedGeneration on a conditions
// slice. Each condition type has exactly one writer (§4.11); callers only set
// conditions they own.
func SetCondition(conds *[]metav1.Condition, observedGeneration int64, condType, reason string, status metav1.ConditionStatus, message string) {
	meta.SetStatusCondition(conds, metav1.Condition{
		Type:               condType,
		Status:             status,
		ObservedGeneration: observedGeneration,
		Reason:             reason,
		Message:            message,
	})
}

// UpdateStatus re-reads obj, applies mutate to the live copy, and writes the
// full status subresource under an optimistic lock with conflict retry. The
// write is an Update rather than a merge patch: schemas with required status
// fields (AgentRelease §5.6) reject a patch that leaves them null, and a merge
// patch omits unchanged zero values. Mutating the live copy (not a stale one)
// preserves conditions written by other owners (R-op-07: Gate writes
// Verified/PolicyCompliant; the Operator never clobbers them). A mutate that
// changes nothing skips the write entirely: an unconditional write would bump
// the resourceVersion on every reconcile, feeding the controller's own watch
// a fresh event and churning RVs against other status writers (Gate).
func UpdateStatus[T client.Object](ctx context.Context, c client.Client, name types.NamespacedName, out T, mutate func(T)) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := c.Get(ctx, name, out); err != nil {
			return err
		}
		before := out.DeepCopyObject()
		mutate(out)
		if equality.Semantic.DeepEqual(before, out) {
			return nil
		}
		return c.Status().Update(ctx, out)
	})
}
