package controller

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	agentsv1alpha1 "github.com/weftplane/weftplane-operator/api/v1alpha1"
	"github.com/weftplane/weftplane-operator/internal/adapter"
	"github.com/weftplane/weftplane-operator/internal/bundle"
	reconcilekit "github.com/weftplane/weftplane-operator/internal/reconcile"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
)

// AgentReleaseReconciler drives the deploy flow (§6.1): pin check → gate seam
// → adapter render → SSA children → status aggregation; deletion drains in
// reverse render order (§6.4). All child and status writes go through the
// reconcile kit.
type AgentReleaseReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Registry *adapter.Registry
	// Bundles resolves release artifacts by digest for adapters
	// that consume bundle metadata; nil disables resolution.
	Bundles BundleResolver
	// PolicyGate enables the gate seam: with enforcement on, rendering also
	// requires an explicit PolicyCompliant=True (§4.11). An explicit False
	// blocks regardless of this flag.
	PolicyGate bool
	Recorder   record.EventRecorder
	// Lease refreshes per-release gateway tokens; nil fails closed for
	// Gateway-provider releases with LeaseRefreshFailed.
	Lease LeaseRefresher
}

// BundleResolver is the consumer-side view of the digest-pinned OCI puller.
type BundleResolver interface {
	Resolve(ctx context.Context, ref agentsv1alpha1.ArtifactRef) (bundle.Result, error)
}

// RBAC per design-operator.md §7.1 (exact verbs). The kagent-group and
// apps/core child rows are chart-gated by adapter enablement (split ClusterRole, §9.1).
// +kubebuilder:rbac:groups=agents.weftplane.io,resources=agentreleases,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=agents.weftplane.io,resources=agentreleases/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=agents.weftplane.io,resources=mcpartifacts,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=agents.weftplane.io,resources=agentdefinitions,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=agents.weftplane.io,resources=agentskills,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=agents.weftplane.io,resources=agentprompts,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=agents.weftplane.io,resources=agentpolicies;agentfleets;agentworkflows,verbs=get;list;watch
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=secrets,verbs=create;update;patch
// +kubebuilder:rbac:groups=api.kagent.dev,resources=agents;agenttemplates;modelconfigs;remotemcpservers;harnesses;egresspolicies,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch;update
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch;update
// +kubebuilder:rbac:groups=coordination.k8s.io,resources=leases,verbs=get;create;update

// Reconcile implements the §6.1 flow. Ordering is load-bearing: the C1 pin
// check reads the CURRENT object and runs before every child write — SSA
// apply included — so an unpinned release can never deploy anything.
func (r *AgentReleaseReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	release := &agentsv1alpha1.AgentRelease{}
	if err := r.Get(ctx, req.NamespacedName, release); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	key := req.NamespacedName

	if !release.DeletionTimestamp.IsZero() {
		return r.reconcileDelete(ctx, release)
	}

	// C1 backstop: every-reconcile pin check from current spec + annotations.
	// Fail-closed — no child is created or updated on failure.
	ann := release.Annotations[agentsv1alpha1.AnnDigest]
	switch {
	case ann == "":
		return r.failClosed(ctx, key, release, reconcilekit.ReasonDigestUnpinned,
			"annotation annotations.weftplane.io/digest is required before rendering (C1)",
			reconcilekit.EventDigestUnpinned)
	case ann != release.Spec.Artifact.Digest:
		return r.failClosed(ctx, key, release, reconcilekit.ReasonDigestMismatch,
			fmt.Sprintf("digest annotation %q does not match spec.artifact.digest (C1)", ann),
			reconcilekit.EventDigestUnpinned)
	}

	if err := reconcilekit.EnsureFinalizer(ctx, r.Client, release, agentsv1alpha1.FinalizerCleanup); err != nil {
		return ctrl.Result{}, err
	}

	// Gate seam (§4.11): an explicit PolicyCompliant=False denies regardless
	// of configuration; a missing decision blocks only under enforcement.
	pol := findCondition(release.Status.Conditions, agentsv1alpha1.ConditionPolicyCompliant)
	if pol != nil && pol.Status == metav1.ConditionFalse {
		return r.policyBlocked(ctx, key, release, "the policy gate denied this release")
	}
	if r.PolicyGate && (pol == nil || pol.Status != metav1.ConditionTrue) {
		return r.policyBlocked(ctx, key, release, "waiting for a policy gate decision (PolicyCompliant absent)")
	}

	ad, err := r.Registry.For(release.Spec.Runtime.Adapter)
	if err != nil {
		return r.failClosed(ctx, key, release, reconcilekit.ReasonAdapterMissing,
			err.Error(), reconcilekit.EventAdapterMissing)
	}

	// Runtime-shape guard (§4.11): an adapter that renders no workload shape
	// cannot honor a non-default spec.runtime — failing closed beats silently
	// dropping it. RenderInput carries no spec.runtime, so this check is
	// controller-side. CRD defaulting (replicas=1, serviceAccountName=default)
	// makes stored defaults indistinguishable from explicit sets, so
	// "explicit" means "differs from the defaulted value"; a default-valued
	// shape passes as a no-op.
	if !rendersRuntimeShape(ad) && runtimeShapeExplicitlySet(&release.Spec.Runtime) {
		return r.failClosed(ctx, key, release, reconcilekit.ReasonRuntimeUnsupported,
			fmt.Sprintf("adapter %q does not render the spec.runtime workload shape (replicas/resources/imagePullSecrets/serviceAccountName); the release sets a non-default shape that would be dropped", ad.Name()),
			reconcilekit.EventRuntimeUnsupported)
	}

	in, rerr := r.resolveInputs(ctx, release)
	if rerr != nil {
		return r.syncFailed(ctx, key, release, reconcilekit.ReasonRenderFailed, rerr.Error(),
			reconcilekit.EventRenderFailed, rerr)
	}

	staleBundle, berr := r.resolveBundle(ctx, release, ad, &in)
	if berr != nil {
		if errors.Is(berr, bundle.ErrDigestMismatch) {
			return r.failClosed(ctx, key, release, reconcilekit.ReasonDigestMismatch,
				berr.Error(), reconcilekit.EventDigestUnpinned)
		}
		if errors.Is(berr, bundle.ErrHostNotAllowed) {
			return r.failClosed(ctx, key, release, reconcilekit.ReasonHostNotAllowed,
				berr.Error(), reconcilekit.EventHostNotAllowed)
		}
		return r.syncFailed(ctx, key, release, reconcilekit.ReasonBundleUnavailable, berr.Error(),
			reconcilekit.EventBundleUnavailable, berr)
	}

	slot, ferr := reconcilekit.AcquireRenderSlot(ctx)
	if ferr != nil {
		return ctrl.Result{}, ferr
	}
	renderCtx, cancel := context.WithDeadline(ctx, reconcilekit.RenderDeadline())
	defer cancel()
	start := time.Now()
	objs, derr := reconcilekit.RenderSafe(func() ([]client.Object, error) {
		return ad.Define(renderCtx, in)
	})
	slot()
	renderReason, eventReason, deterministic := renderFailureReason(derr)
	reconcilekit.ObserveRender(ad.Name(), renderReason, time.Since(start))
	if derr != nil {
		var requeue error
		if !deterministic {
			requeue = derr
		}
		return r.syncFailed(ctx, key, release, renderReason, derr.Error(), eventReason, requeue)
	}

	reconcilekit.SortChildren(objs)
	if msg, bad := renderedChildViolation(objs); bad {
		return r.syncFailed(ctx, key, release, reconcilekit.ReasonRuntimeMaintainedSecret, msg,
			reconcilekit.EventRuntimeMaintainedSecret, nil)
	}
	lease, leaseErr := r.refreshReleaseLease(ctx, release, usesGatewayProvider(in))
	if leaseErr != nil {
		return r.syncFailed(ctx, key, release, reconcilekit.ReasonSSAConflict, leaseErr.Error(),
			reconcilekit.EventRenderFailed, leaseErr)
	}
	for _, obj := range objs {
		if err := reconcilekit.Apply(ctx, r.Client, r.Scheme, release, obj); err != nil {
			return r.syncFailed(ctx, key, release, reconcilekit.ReasonSSAConflict, err.Error(),
				reconcilekit.EventRenderFailed, err)
		}
	}

	refs, set, err := reconcilekit.DigestSet(objs)
	if err != nil {
		return r.syncFailed(ctx, key, release, reconcilekit.ReasonRenderFailed, err.Error(),
			reconcilekit.EventRenderFailed, err)
	}

	// Observe the primary workload post-apply; sub-agent health is isolated (§6.5).
	primary := primaryWorkload(ad, release)
	obsChildren := []client.Object{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(primary), primary); err == nil {
		obsChildren = append(obsChildren, primary)
	} else if !apierrors.IsNotFound(err) {
		return r.syncFailed(ctx, key, release, reconcilekit.ReasonRenderFailed, err.Error(),
			reconcilekit.EventChildrenUnhealthy, err)
	}
	obs, oerr := ad.Observe(ctx, adapter.ObserveInput{Release: release, Children: obsChildren})
	if oerr != nil {
		return r.syncFailed(ctx, key, release, reconcilekit.ReasonRenderFailed, oerr.Error(),
			reconcilekit.EventChildrenUnhealthy, oerr)
	}

	if err := r.updateReleaseStatus(ctx, key, release, ad, refs, obs, staleBundle, lease); err != nil {
		return ctrl.Result{}, err
	}
	if lease.err != nil {
		r.Recorder.Event(release, "Warning", reconcilekit.EventLeaseRefreshFailed, lease.err.Error())
	}
	if err := r.setDigestSetAnnotation(ctx, key, set); err != nil {
		return ctrl.Result{}, err
	}
	r.Recorder.Eventf(release, "Normal", reconcilekit.EventReconciled,
		"rendered %d children via %s (digest-set %s)", len(objs), ad.Name(), shortDigest(set))
	if lease.gateway && r.Lease != nil {
		return ctrl.Result{RequeueAfter: gatewayLeaseRefreshInterval}, nil
	}
	return ctrl.Result{}, nil
}

// reconcileDelete drains children in reverse render order (§6.4) and releases
// the finalizer only once they are absent. Deletion is cleanup, not creation —
// the C1 pin check does not gate it. The force-delete annotation skips the
// ordered drain and leaves children to owner-reference GC.
func (r *AgentReleaseReconciler) reconcileDelete(ctx context.Context, release *agentsv1alpha1.AgentRelease) (ctrl.Result, error) {
	if release.Annotations[agentsv1alpha1.AnnForceDelete] != "" {
		if err := reconcilekit.RemoveFinalizer(ctx, r.Client, release, agentsv1alpha1.FinalizerCleanup); err != nil {
			return ctrl.Result{}, err
		}
		r.Recorder.Event(release, "Normal", reconcilekit.EventForceDeleted,
			"force-delete set; children left to owner-reference GC")
		return ctrl.Result{}, nil
	}

	children, err := r.drainList(ctx, release)
	if err != nil {
		return ctrl.Result{}, err
	}
	remaining, err := reconcilekit.Drain(ctx, r.Client, children)
	if err != nil {
		return ctrl.Result{}, err
	}
	if remaining {
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}
	if err := reconcilekit.RemoveFinalizer(ctx, r.Client, release, agentsv1alpha1.FinalizerCleanup); err != nil {
		return ctrl.Result{}, err
	}
	r.Recorder.Event(release, "Normal", reconcilekit.EventDrained, "children drained; finalizer released")
	return ctrl.Result{}, nil
}

// drainList enumerates children for deletion: the render order when inputs
// still resolve, else an owner-reference scan (the definition may already be
// gone). Both paths hand Drain a dependencies-first list, which it reverses.
// Bundle resolution on this path is best-effort — deletion must not block on
// the registry, so an outage falls back to the owner scan.
func (r *AgentReleaseReconciler) drainList(ctx context.Context, release *agentsv1alpha1.AgentRelease) ([]client.Object, error) {
	if ad, aerr := r.Registry.For(release.Spec.Runtime.Adapter); aerr == nil {
		if in, ierr := r.resolveInputs(ctx, release); ierr == nil {
			if _, berr := r.resolveBundle(ctx, release, ad, &in); berr == nil {
				slot, ferr := reconcilekit.AcquireRenderSlot(ctx)
				if ferr != nil {
					return nil, ferr
				}
				start := time.Now()
				objs, derr := reconcilekit.RenderSafe(func() ([]client.Object, error) {
					return ad.Define(ctx, in)
				})
				slot()
				renderReason := reconcilekit.ReasonReconciled
				if derr != nil {
					renderReason = reconcilekit.ReasonRenderFailed
				}
				reconcilekit.ObserveRender(ad.Name(), renderReason, time.Since(start))
				if derr == nil {
					reconcilekit.SortChildren(objs)
					return objs, nil
				}
			}
		}
	}
	return r.ownedChildren(ctx, release)
}

// ownedChildren lists the release's controller-owned ConfigMaps, Deployments,
// and Services (§5.8 per-unit A2A Services), the deletion fallback when
// rendering is no longer possible.
func (r *AgentReleaseReconciler) ownedChildren(ctx context.Context, release *agentsv1alpha1.AgentRelease) ([]client.Object, error) {
	uid := release.UID
	var out []client.Object
	cms := &corev1.ConfigMapList{}
	if err := r.List(ctx, cms, client.InNamespace(release.Namespace)); err != nil {
		return nil, err
	}
	for i := range cms.Items {
		if ownedBy(&cms.Items[i], uid) {
			out = append(out, &cms.Items[i])
		}
	}
	deps := &appsv1.DeploymentList{}
	if err := r.List(ctx, deps, client.InNamespace(release.Namespace)); err != nil {
		return nil, err
	}
	for i := range deps.Items {
		if ownedBy(&deps.Items[i], uid) {
			out = append(out, &deps.Items[i])
		}
	}
	svcs := &corev1.ServiceList{}
	if err := r.List(ctx, svcs, client.InNamespace(release.Namespace)); err != nil {
		return nil, err
	}
	for i := range svcs.Items {
		if ownedBy(&svcs.Items[i], uid) {
			out = append(out, &svcs.Items[i])
		}
	}
	return out, nil
}

func ownedBy(obj client.Object, uid types.UID) bool {
	for _, ref := range obj.GetOwnerReferences() {
		if ref.UID == uid && ref.Controller != nil && *ref.Controller {
			return true
		}
	}
	return false
}

// maxDecisionIDLen matches the +kubebuilder:validation:MaxLength=255 cap on
// StatusCommon.DecisionID (agentreleases CRD).
const maxDecisionIDLen = 255

// mirrorDecisionID copies Gate's post-admission decision-id annotation into
// status (§4.0): the Operator never sets the annotation, only mirrors it, and
// an absent annotation clears any previously mirrored value. An annotation
// longer than the CRD's DecisionID cap is skipped — never clamped
// (truncation would corrupt the Gate reference) — and reported so the caller
// can warn; mirroring it verbatim would fail every status write and wedge
// the release. Returns true when an oversized annotation was skipped.
func mirrorDecisionID(rel *agentsv1alpha1.AgentRelease) bool {
	ann, ok := rel.Annotations[agentsv1alpha1.AnnDecisionID]
	if !ok {
		rel.Status.StatusCommon.DecisionID = ""
		return false
	}
	if len(ann) > maxDecisionIDLen {
		return true
	}
	rel.Status.StatusCommon.DecisionID = ann
	return false
}

// warnOversizedDecisionID records the skip reported by mirrorDecisionID; the
// event fires once per status write and the recorder aggregates repeats.
func (r *AgentReleaseReconciler) warnOversizedDecisionID(release *agentsv1alpha1.AgentRelease, skipped bool) {
	if skipped {
		r.Recorder.Eventf(release, "Warning", reconcilekit.EventDecisionIDSkipped,
			"decision-id annotation exceeds %d characters; not mirrored (never clamped) — fix the annotation to restore mirroring", maxDecisionIDLen)
	}
}

// updateReleaseStatus writes the §4.11 condition matrix through the kit: the
// Operator owns Ready/Placed/SyncFailed and never touches Verified/PolicyCompliant.
// A stale-bundle render (outage fallback) is still a successful sync —
// SyncFailed stays False but carries BundleStale so degradation is visible.
func (r *AgentReleaseReconciler) updateReleaseStatus(ctx context.Context, key types.NamespacedName, release *agentsv1alpha1.AgentRelease, ad adapter.RuntimeAdapter, refs []agentsv1alpha1.ChildRef, obs adapter.Observation, staleBundle bool, lease leaseOutcome) error {
	decisionSkipped := false
	err := reconcilekit.UpdateStatus(ctx, r.Client, key, &agentsv1alpha1.AgentRelease{}, func(rel *agentsv1alpha1.AgentRelease) {
		decisionSkipped = mirrorDecisionID(rel)
		maintainRevisions(rel)
		rel.Status.StatusCommon.ObservedGeneration = rel.Generation
		rel.Status.Adapter = ad.Name()
		rel.Status.Children = refs
		rel.Status.Endpoint = obs.Endpoint
		switch health := ad.Health(obs); health {
		case adapter.HealthHealthy:
			reconcilekit.SetCondition(&rel.Status.StatusCommon.Conditions, rel.Generation,
				agentsv1alpha1.ConditionReady, "ChildrenHealthy", metav1.ConditionTrue, "rendered children are available")
		case adapter.HealthProgressing:
			reconcilekit.SetCondition(&rel.Status.StatusCommon.Conditions, rel.Generation,
				agentsv1alpha1.ConditionReady, "ChildrenProgressing", metav1.ConditionFalse, "workload exists but is not yet available")
		default:
			reconcilekit.SetCondition(&rel.Status.StatusCommon.Conditions, rel.Generation,
				agentsv1alpha1.ConditionReady, "WorkloadMissing", metav1.ConditionFalse, "primary workload is absent")
		}
		placed := metav1.ConditionFalse
		placedReason := "WorkloadMissing"
		if obs.Observed {
			placed, placedReason = metav1.ConditionTrue, "WorkloadObserved"
		}
		reconcilekit.SetCondition(&rel.Status.StatusCommon.Conditions, rel.Generation,
			agentsv1alpha1.ConditionPlaced, placedReason, placed, "")
		syncReason, syncMsg := reconcilekit.ReasonReconciled, ""
		if staleBundle {
			syncReason, syncMsg = reconcilekit.ReasonBundleStale, "rendered from cached bundle metadata; registry unavailable"
		}
		reconcilekit.SetCondition(&rel.Status.StatusCommon.Conditions, rel.Generation,
			agentsv1alpha1.ConditionSyncFailed, syncReason, metav1.ConditionFalse, syncMsg)
		if lease.gateway {
			if lease.err != nil {
				reconcilekit.SetCondition(&rel.Status.StatusCommon.Conditions, rel.Generation,
					agentsv1alpha1.ConditionLeaseRefreshFailed, reconcilekit.ReasonLeaseRefreshFailed, metav1.ConditionTrue, lease.err.Error())
			} else {
				reconcilekit.SetCondition(&rel.Status.StatusCommon.Conditions, rel.Generation,
					agentsv1alpha1.ConditionLeaseRefreshFailed, reconcilekit.ReasonLeaseRefreshed, metav1.ConditionFalse, "gateway lease refreshed")
			}
		} else {
			apimeta.RemoveStatusCondition(&rel.Status.StatusCommon.Conditions, agentsv1alpha1.ConditionLeaseRefreshFailed)
		}
	})
	if err != nil {
		return err
	}
	r.warnOversizedDecisionID(release, decisionSkipped)
	return nil
}

// resolveBundle fetches the release artifact's manifest + config when the
// adapter consumes bundle metadata; a nil resolver or a non-bundle
// adapter is a no-op. It reports whether the served copy came from the
// expired-cache fallback, and records a warning event when it did.
func (r *AgentReleaseReconciler) resolveBundle(ctx context.Context, release *agentsv1alpha1.AgentRelease, ad adapter.RuntimeAdapter, in *adapter.RenderInput) (bool, error) {
	bc, ok := ad.(adapter.BundleConsumer)
	if !ok || !bc.NeedsBundle() || r.Bundles == nil {
		return false, nil
	}
	res, err := r.Bundles.Resolve(ctx, release.Spec.Artifact)
	if err != nil {
		return false, err
	}
	if res.Stale {
		r.Recorder.Event(release, "Warning", reconcilekit.EventBundleStale,
			"registry unavailable; serving cached bundle metadata for "+release.Spec.Artifact.Digest)
	}
	in.Bundle = &res.Meta
	return res.Stale, nil
}

func (r *AgentReleaseReconciler) setDigestSetAnnotation(ctx context.Context, key types.NamespacedName, set string) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		live := &agentsv1alpha1.AgentRelease{}
		if err := r.Get(ctx, key, live); err != nil {
			return err
		}
		if live.Annotations[agentsv1alpha1.AnnDigestSet] == set {
			return nil
		}
		before := live.DeepCopy()
		if live.Annotations == nil {
			live.Annotations = map[string]string{}
		}
		live.Annotations[agentsv1alpha1.AnnDigestSet] = set
		return r.Patch(ctx, live, client.MergeFrom(before))
	})
}

// failClosed records a deterministic, non-retryable failure: SyncFailed with
// the given reason, Ready=false, an event, and no requeue (the watch
// re-triggers on the next relevant write).
func (r *AgentReleaseReconciler) failClosed(ctx context.Context, key types.NamespacedName, release *agentsv1alpha1.AgentRelease, reason, msg, eventReason string) (ctrl.Result, error) {
	return r.syncFailed(ctx, key, release, reason, msg, eventReason, nil)
}

// primaryWorkload returns the object the controller observes as the release's
// primary child: the wp-<release> Deployment unless the adapter declares a
// different primary (the kagent path's is the Agent CR — no Deployment exists
// there). The result must carry GVK, name, and namespace.
func primaryWorkload(ad adapter.RuntimeAdapter, release *agentsv1alpha1.AgentRelease) client.Object {
	if pwp, ok := ad.(adapter.PrimaryWorkloadProvider); ok {
		return pwp.PrimaryWorkload(release)
	}
	return &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "wp-" + release.Name, Namespace: release.Namespace}}
}

// renderFailureReason maps a render outcome to the SyncFailed condition
// reason, the event reason, and whether the failure is deterministic. A named
// refusal (adapter.RenderError, §4.11) passes its reason through verbatim and
// is deterministic — the input will not change on retry, so the watch
// re-triggers instead of a requeue. An adapter panic keeps the generic
// RenderFailed condition with the AdapterCrash event (prior behavior);
// anything else is generic RenderFailed and retried.
func renderFailureReason(derr error) (reason, eventReason string, deterministic bool) {
	reason, eventReason = reconcilekit.ReasonRenderFailed, reconcilekit.EventRenderFailed
	var rerr *adapter.RenderError
	if errors.As(derr, &rerr) {
		return rerr.Reason, rerr.Reason, true
	}
	if errors.Is(derr, reconcilekit.ErrAdapterPanic) {
		eventReason = reconcilekit.EventAdapterCrash
	}
	return reason, eventReason, false
}

// rendersRuntimeShape reports whether the adapter renders the release runtime
// shape. Adapters that do not implement RuntimeShaper are assumed not to
// (fail-closed default): a new adapter must opt in explicitly.
func rendersRuntimeShape(ad adapter.RuntimeAdapter) bool {
	rs, ok := ad.(adapter.RuntimeShaper)
	return ok && rs.RendersRuntimeShape()
}

// runtimeShapeExplicitlySet reports whether spec.runtime carries a workload
// shape an adapter must honor. CRD defaulting writes replicas=1 and
// serviceAccountName=default into stored objects, so an explicit-but-default
// value is indistinguishable from a defaulted one — and semantically a no-op
// — so only values that differ from the defaults count as explicit.
func runtimeShapeExplicitlySet(rt *agentsv1alpha1.RuntimeSpec) bool {
	if rt == nil {
		return false
	}
	if rt.Replicas != nil && *rt.Replicas != 1 {
		return true
	}
	if rt.Resources != nil {
		return true
	}
	if len(rt.ImagePullSecrets) > 0 {
		return true
	}
	return rt.ServiceAccountName != "" && rt.ServiceAccountName != "default"
}

// maintainRevisions applies §5.6 to every AgentRelease status write: revision
// = max(previous, generation), and the fleet-revision annotation is copied
// monotonically (regression rules live in the validating webhook).
// Required because the schema marks both fields required on the subresource —
// a partial status write is invalid.
func maintainRevisions(rel *agentsv1alpha1.AgentRelease) {
	if rel.Generation > rel.Status.Revision {
		rel.Status.Revision = rel.Generation
	}
	if ann := rel.Annotations[agentsv1alpha1.AnnFleetRevision]; ann != "" {
		if v, err := strconv.ParseInt(ann, 10, 64); err == nil && v > rel.Status.AppliedFleetRevision {
			rel.Status.AppliedFleetRevision = v
		}
	}
}

// policyBlocked denies rendering on gate seam conditions without SyncFailed
// (a gate denial is not a sync failure, §4.11).
func (r *AgentReleaseReconciler) policyBlocked(ctx context.Context, key types.NamespacedName, release *agentsv1alpha1.AgentRelease, msg string) (ctrl.Result, error) {
	decisionSkipped := false
	err := reconcilekit.UpdateStatus(ctx, r.Client, key, &agentsv1alpha1.AgentRelease{}, func(rel *agentsv1alpha1.AgentRelease) {
		decisionSkipped = mirrorDecisionID(rel)
		maintainRevisions(rel)
		rel.Status.StatusCommon.ObservedGeneration = rel.Generation
		reconcilekit.SetCondition(&rel.Status.StatusCommon.Conditions, rel.Generation,
			agentsv1alpha1.ConditionReady, reconcilekit.ReasonPolicyBlocked, metav1.ConditionFalse, msg)
	})
	if err != nil {
		return ctrl.Result{}, err
	}
	r.warnOversizedDecisionID(release, decisionSkipped)
	r.Recorder.Event(release, "Warning", reconcilekit.EventPolicyBlocked, msg)
	return ctrl.Result{}, nil
}

// syncFailed sets SyncFailed + Ready=false with the given reason and records
// a warning event. A non-nil requeueErr is returned for rate-limited retry;
// nil means the failure is deterministic and watch-driven.
func (r *AgentReleaseReconciler) syncFailed(ctx context.Context, key types.NamespacedName, release *agentsv1alpha1.AgentRelease, reason, msg, eventReason string, requeueErr error) (ctrl.Result, error) {
	decisionSkipped := false
	err := reconcilekit.UpdateStatus(ctx, r.Client, key, &agentsv1alpha1.AgentRelease{}, func(rel *agentsv1alpha1.AgentRelease) {
		decisionSkipped = mirrorDecisionID(rel)
		maintainRevisions(rel)
		rel.Status.StatusCommon.ObservedGeneration = rel.Generation
		reconcilekit.SetCondition(&rel.Status.StatusCommon.Conditions, rel.Generation,
			agentsv1alpha1.ConditionSyncFailed, reason, metav1.ConditionTrue, msg)
		reconcilekit.SetCondition(&rel.Status.StatusCommon.Conditions, rel.Generation,
			agentsv1alpha1.ConditionReady, reason, metav1.ConditionFalse, msg)
	})
	if err != nil {
		return ctrl.Result{}, err
	}
	r.warnOversizedDecisionID(release, decisionSkipped)
	r.Recorder.Event(release, "Warning", eventReason, msg)
	return ctrl.Result{}, requeueErr
}

// SetupWithManager registers the controller: owns rendered children, and
// fans supporting-object changes out to every release in their namespace.
// Enabled adapters may declare extra informers (external child kinds such as
// kagent Agents) whose changes enqueue their controller-owned release; these
// watches exist only when the adapter is registered, so installs without it
// never open an informer for an absent CRD.
func (r *AgentReleaseReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.Registry == nil {
		return fmt.Errorf("adapter registry is required")
	}
	if r.Recorder == nil {
		r.Recorder = mgr.GetEventRecorderFor("weftplane-operator")
	}
	b := ctrl.NewControllerManagedBy(mgr).
		For(&agentsv1alpha1.AgentRelease{}).
		Owns(&appsv1.Deployment{}).
		Owns(&corev1.ConfigMap{}).
		Watches(&agentsv1alpha1.AgentDefinition{}, handler.EnqueueRequestsFromMapFunc(r.releasesInNamespace)).
		Watches(&agentsv1alpha1.AgentSkill{}, handler.EnqueueRequestsFromMapFunc(r.releasesInNamespace)).
		Watches(&agentsv1alpha1.AgentPrompt{}, handler.EnqueueRequestsFromMapFunc(r.releasesInNamespace)).
		Watches(&agentsv1alpha1.MCPArtifact{}, handler.EnqueueRequestsFromMapFunc(r.releasesInNamespace)).
		WithOptions(reconcilekit.Options()).
		Named("agentrelease")
	for _, ad := range r.Registry.All() {
		wsp, ok := ad.(adapter.WatchSourceProvider)
		if !ok {
			continue
		}
		for _, src := range wsp.WatchSources() {
			b = b.WatchesRawSource(source.Kind(
				mgr.GetCache(),
				src,
				handler.EnqueueRequestForOwner(mgr.GetScheme(), mgr.GetRESTMapper(),
					&agentsv1alpha1.AgentRelease{}, handler.OnlyControllerOwner()),
			))
		}
	}
	return b.Complete(r)
}

// releasesInNamespace maps a supporting-object change to all releases in its
// namespace: resolution is name-based, so any release may newly reference it.
func (r *AgentReleaseReconciler) releasesInNamespace(ctx context.Context, obj client.Object) []reconcile.Request {
	list := &agentsv1alpha1.AgentReleaseList{}
	if err := r.List(ctx, list, client.InNamespace(obj.GetNamespace())); err != nil {
		return nil
	}
	reqs := make([]reconcile.Request, 0, len(list.Items))
	for i := range list.Items {
		reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{
			Namespace: list.Items[i].Namespace, Name: list.Items[i].Name,
		}})
	}
	return reqs
}

func findCondition(conds []metav1.Condition, condType string) *metav1.Condition {
	for i := range conds {
		if conds[i].Type == condType {
			return &conds[i]
		}
	}
	return nil
}

func shortDigest(set string) string {
	if len(set) > 19 {
		return set[:19]
	}
	return set
}
