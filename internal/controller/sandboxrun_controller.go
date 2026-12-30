package controller

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	agentsv1alpha1 "github.com/weftplane/weftplane-operator/api/v1alpha1"
	reconcilekit "github.com/weftplane/weftplane-operator/internal/reconcile"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// Sandbox teardown/expiry cadences. The deadline itself is WALL-CLOCK
// (§5.6): requeues schedule to the absolute expiresAt, never to a count.
const (
	sandboxLeasePollInterval = 5 * time.Second
	sandboxReadyPollInterval = 15 * time.Second
	sandboxTeardownPoll      = 10 * time.Second
	sandboxStuckPollInterval = 30 * time.Second
	sandboxStuckAfter        = 10 * time.Minute
	sandboxSweepInterval     = 5 * time.Minute
	sandboxMaxRequeue        = 1 * time.Hour
	sandboxFinalizer         = agentsv1alpha1.FinalizerTeardown
)

// Sandbox teardown/leak metrics (§9.3): a stuck finalizer alarms rather
// than blocking forever.
var (
	sandboxTeardownStuck = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "weftplane_operator_sandbox_teardown_stuck_total",
		Help: "Sandbox namespaces stuck in Terminating past the alarm threshold during teardown (§5.6).",
	})
	sandboxOrphansReaped = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "weftplane_operator_sandbox_orphans_reaped_total",
		Help: "Sandbox namespaces deleted by the orphan sweep (labeled sandbox, no live SandboxRun).",
	})
)

func init() {
	metrics.Registry.MustRegister(sandboxTeardownStuck, sandboxOrphansReaped)
}

// SandboxRunReconciler provisions wp-sbx-<runId>, enforces the wall-clock
// TTL, and drives ordered teardown (design-studio.md §5.1-§5.7,
// OQ-studio-02). All child and status writes go through the reconcile kit;
// the deadline re-derives from durable CR state on every start (no external
// state).
type SandboxRunReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder record.EventRecorder
	// RuntimeImage is the digest-pinned agent runtime image — the ONE
	// runtime pin shared with the custom-agent adapter (chart comment).
	RuntimeImage string
	// GatewayEndpoint is the OpenAI-compatible weftplane Gateway endpoint;
	// EMPTY fail-closes any definition with model/MCP egress at provision
	// (§5.3 rule 1 — never silently map).
	GatewayEndpoint string
	// now is wall-clock; overridable in tests (same package).
	now func() time.Time
}

// NewSandboxRunReconciler validates the constructor inputs and fail-fasts:
// a sandbox operator that cannot render a pinned runtime must not start
// (same posture as the custom-agent adapter images).
func NewSandboxRunReconciler(runtimeImage, gatewayEndpoint string) (*SandboxRunReconciler, error) {
	if err := checkPinnedImage(runtimeImage); err != nil {
		return nil, err
	}
	return &SandboxRunReconciler{RuntimeImage: runtimeImage, GatewayEndpoint: gatewayEndpoint}, nil
}

// checkPinnedImage requires name@sha256:<64 hex> — a mutable tag here would
// break the no-tag rule (§5.4).
func checkPinnedImage(img string) error {
	repo, digest, ok := strings.Cut(img, "@")
	bad := fmt.Errorf("sandbox runtime image must be name@sha256:<64 hex>, got %q", img)
	if !ok || repo == "" || !strings.HasPrefix(digest, "sha256:") || len(digest) != len("sha256:")+64 {
		return bad
	}
	for _, r := range digest[len("sha256:"):] {
		if r < '0' || r > '9' && r < 'a' || r > 'f' {
			return bad
		}
	}
	return nil
}

// RBAC (design-operator.md §7.1 + §4.12): the sandbox controller is the one
// sanctioned exception to "secrets: none" — it copies the §5.3 lease/ingest
// Secrets from the CR namespace into wp-sbx-* namespaces (create-only,
// content never logged) and manages the sandbox namespace's
// quota/limitrange/netpol.
// +kubebuilder:rbac:groups=agents.weftplane.io,resources=sandboxruns,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=agents.weftplane.io,resources=sandboxruns/status,verbs=get;update;patch
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch;create;delete;patch
// +kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=resourcequotas;limitranges,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create

// Reconcile implements §5.2: validate fail-closed → provision once (stamping
// expiresAt exactly once) → readiness → wall-clock TTL expiry → ordered
// teardown under the TeardownComplete finalizer.
func (r *SandboxRunReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if r.now == nil {
		r.now = time.Now
	}
	cr := &agentsv1alpha1.SandboxRun{}
	if err := r.Get(ctx, req.NamespacedName, cr); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	key := req.NamespacedName

	if !cr.DeletionTimestamp.IsZero() {
		return r.teardown(ctx, cr)
	}

	// Fail-closed backstop on EVERY reconcile before any write (the C1
	// pattern): a spec that no longer validates must never (re-)materialize.
	if reason, verr := validateSandboxSpec(cr); verr != nil {
		return r.refuse(ctx, key, cr, reason, verr.Error())
	}

	if err := reconcilekit.EnsureFinalizer(ctx, r.Client, cr, sandboxFinalizer); err != nil {
		return ctrl.Result{}, err
	}

	ttl, err := time.ParseDuration(cr.Spec.TTL)
	if err != nil {
		return r.refuse(ctx, key, cr, ReasonSandboxInvalidTTL, err.Error())
	}

	// Deadline derivation (§5.6): the stamped expiresAt is the authority; a
	// crash between provision-write and expiresAt-write re-derives from
	// durable provisionedAt — both are CR state, none external. The deadline
	// is never recomputed from a later spec.ttl: it cannot be extended.
	deadline := r.deadline(cr, ttl)
	if !deadline.IsZero() && !r.now().Before(deadline) {
		return r.expire(ctx, cr)
	}

	if cr.Status.ProvisionedAt == nil {
		return r.provision(ctx, key, cr, ttl)
	}
	return r.observe(ctx, key, cr, deadline)
}

// deadline resolves the wall-clock expiry: the stamped expiresAt, else
// provisionedAt+ttl (crash-mid-provision restart), else zero (not yet
// provisioned).
func (r *SandboxRunReconciler) deadline(cr *agentsv1alpha1.SandboxRun, ttl time.Duration) time.Time {
	if cr.Status.ExpiresAt != nil {
		return cr.Status.ExpiresAt.Time
	}
	if cr.Status.ProvisionedAt != nil {
		return cr.Status.ProvisionedAt.Add(ttl)
	}
	return time.Time{}
}

// provision creates the namespace children, copies the sanctioned secrets,
// and stamps the once-only provision state (§5.1/§5.7).
func (r *SandboxRunReconciler) provision(ctx context.Context, key types.NamespacedName, cr *agentsv1alpha1.SandboxRun, ttl time.Duration) (ctrl.Result, error) {
	runID, err := sandboxRunID(cr.Name)
	if err != nil {
		return r.refuse(ctx, key, cr, ReasonSandboxDefinitionInvalid, err.Error())
	}

	// The lease rides from the CR namespace (§5.3: written via Core); the
	// ingest Secret only when telemetry.ingest. Both must exist BEFORE the
	// agent pod admits — a missing secret is a wait, not a failure.
	lease, err := r.secret(ctx, cr.Namespace, cr.Spec.GatewayLease.SecretName)
	if err != nil {
		return r.waitLease(ctx, key, cr, err)
	}
	if cr.Spec.Telemetry.Ingest {
		if _, err := r.secret(ctx, cr.Namespace, sandboxIngestSecretName(runID)); err != nil {
			return r.waitLease(ctx, key, cr, err)
		}
	}

	def, err := parseSandboxDefinition(cr.Spec.Definition.Raw)
	if err != nil {
		return r.refuse(ctx, key, cr, ReasonSandboxDefinitionInvalid, err.Error())
	}
	cfg, err := buildSandboxConfig(runID, r.GatewayEndpoint, def)
	if err != nil {
		return r.refuse(ctx, key, cr, ReasonSandboxDefinitionInvalid, err.Error())
	}
	cm, err := sandboxConfigMap(runID, cfg)
	if err != nil {
		return r.refuse(ctx, key, cr, ReasonSandboxDefinitionInvalid, err.Error())
	}
	// The namespace leads every other apply: SSA creates into a namespace
	// that must already exist on a real apiserver.
	if err := r.applyChild(ctx, sandboxNamespace(runID, cr.Spec.Workspace)); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.applyChild(ctx, copySandboxSecret(lease, sandboxNamespaceName(runID))); err != nil {
		return ctrl.Result{}, err
	}
	if cr.Spec.Telemetry.Ingest {
		ingest, err := r.secret(ctx, cr.Namespace, sandboxIngestSecretName(runID))
		if err != nil {
			return r.waitLease(ctx, key, cr, err)
		}
		if err := r.applyChild(ctx, copySandboxSecret(ingest, sandboxNamespaceName(runID))); err != nil {
			return ctrl.Result{}, err
		}
	}
	// The §5.7 definition CR: the digest-verified spec.definition
	// materialized as cluster state in the sandbox namespace — same SSA
	// reconcile as every other child (the namespace already exists).
	if err := r.applyChild(ctx, sandboxAgentDefinition(runID, def, cr.Spec.DefinitionDigest)); err != nil {
		return ctrl.Result{}, err
	}
	// Quota/limitrange/netpol target the namespace; applied after it exists
	// so a same-reconcile create order is not load-bearing.
	quota, err := sandboxResourceQuota(runID, cr.Spec.Resources)
	if err != nil {
		return r.refuse(ctx, key, cr, ReasonSandboxInvalidResources, err.Error())
	}
	limits, err := sandboxLimitRange(runID, cr.Spec.Resources)
	if err != nil {
		return r.refuse(ctx, key, cr, ReasonSandboxInvalidResources, err.Error())
	}
	for _, child := range []client.Object{quota, limits, sandboxNetworkPolicy(runID, cr.Spec.Telemetry.Ingest), cm} {
		if err := r.applyChild(ctx, child); err != nil {
			return ctrl.Result{}, err
		}
	}
	dep, err := sandboxDeployment(runID, r.RuntimeImage, cr.Spec.GatewayLease.SecretName, cr.Spec.Resources, cfg, cr.Annotations[agentsv1alpha1.AnnReleaseDigest])
	if err != nil {
		return r.refuse(ctx, key, cr, ReasonSandboxInvalidResources, err.Error())
	}
	if err := r.applyChild(ctx, dep); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.applyChild(ctx, sandboxService(runID)); err != nil {
		return ctrl.Result{}, err
	}

	// Once-only provision stamp (§5.6: expiresAt never extended). The
	// deadline derives from the stamped provisionedAt, not a later spec.ttl.
	now := metav1.NewTime(r.now())
	err = reconcilekit.UpdateStatus(ctx, r.Client, key, &agentsv1alpha1.SandboxRun{}, func(o *agentsv1alpha1.SandboxRun) {
		if o.Status.ProvisionedAt != nil {
			return
		}
		o.Status.ObservedGeneration = o.Generation
		o.Status.Namespace = sandboxNamespaceName(runID)
		o.Status.ProvisionedAt = &now
		exp := metav1.NewTime(now.Add(ttl))
		o.Status.ExpiresAt = &exp
		if o.Spec.Budget != nil {
			o.Status.AppliedBudget = &agentsv1alpha1.AppliedBudget{
				TokenCap:      o.Spec.Budget.TokenCap,
				CostCapMicros: o.Spec.Budget.CostCapMicros,
			}
		}
		reconcilekit.SetCondition(&o.Status.StatusCommon.Conditions, o.Generation,
			agentsv1alpha1.ConditionProvisioned, "NamespaceProvisioned", metav1.ConditionTrue,
			fmt.Sprintf("sandbox namespace %s provisioned; expires %s", sandboxNamespaceName(runID), exp.Format(time.RFC3339)))
	})
	if err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: clampRequeue(time.Until(now.Add(ttl)))}, nil
}

// observe tracks readiness toward the wall-clock deadline.
func (r *SandboxRunReconciler) observe(ctx context.Context, key types.NamespacedName, cr *agentsv1alpha1.SandboxRun, deadline time.Time) (ctrl.Result, error) {
	runID, err := sandboxRunID(cr.Name)
	if err != nil {
		return r.refuse(ctx, key, cr, ReasonSandboxDefinitionInvalid, err.Error())
	}
	dep := &appsv1.Deployment{}
	gerr := r.Get(ctx, types.NamespacedName{Namespace: sandboxNamespaceName(runID), Name: sandboxUnitName(runID)}, dep)
	ready := gerr == nil && deploymentAvailable(dep)
	if err := reconcilekit.UpdateStatus(ctx, r.Client, key, &agentsv1alpha1.SandboxRun{}, func(o *agentsv1alpha1.SandboxRun) {
		o.Status.ObservedGeneration = o.Generation
		reason, status, msg := ReasonSandboxAgentProgressing, metav1.ConditionFalse, "waiting for the agent Deployment to become available"
		if ready {
			reason, status, msg = ReasonSandboxAgentAvailable, metav1.ConditionTrue, "the agent Deployment is available"
		}
		reconcilekit.SetCondition(&o.Status.StatusCommon.Conditions, o.Generation,
			agentsv1alpha1.ConditionReady, reason, status, msg)
	}); err != nil {
		return ctrl.Result{}, err
	}
	if !ready {
		return ctrl.Result{RequeueAfter: sandboxReadyPollInterval}, nil
	}
	// Ready: the next touch is the wall-clock deadline itself.
	return ctrl.Result{RequeueAfter: clampRequeue(time.Until(deadline))}, nil
}

// expire fires at the wall-clock deadline: the namespace goes and the CR is
// deleted so the finalizer teardown (lease revoke → budget close) runs
// exactly once. §5.6: no namespace, lease, or budget survives its deadline.
func (r *SandboxRunReconciler) expire(ctx context.Context, cr *agentsv1alpha1.SandboxRun) (ctrl.Result, error) {
	runID, _ := sandboxRunID(cr.Name)
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: sandboxNamespaceName(runID)}}
	if err := r.Delete(ctx, ns); client.IgnoreNotFound(err) != nil {
		return ctrl.Result{}, err
	}
	r.Recorder.Event(cr, "Normal", ReasonSandboxExpired,
		fmt.Sprintf("sandbox %s reached its hard deadline; reaping", cr.Name))
	err := r.Delete(ctx, cr)
	if apierrors.IsNotFound(err) {
		return ctrl.Result{}, nil
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

// teardown runs under the TeardownComplete finalizer, in §5.6 order: the
// namespace is deleted; once it is gone the lease-revocation signal is
// issued (event + annotation for Core), then the budget-close event, and
// only then is the finalizer released. A namespace stuck Terminating beyond
// the alarm threshold emits TeardownStuck (event + metric) and keeps
// polling — it never wedges the queue and never releases early.
func (r *SandboxRunReconciler) teardown(ctx context.Context, cr *agentsv1alpha1.SandboxRun) (ctrl.Result, error) {
	runID, _ := sandboxRunID(cr.Name)
	ns := &corev1.Namespace{}
	err := r.Get(ctx, types.NamespacedName{Name: sandboxNamespaceName(runID)}, ns)
	switch {
	case apierrors.IsNotFound(err):
		return r.finalizeTeardown(ctx, cr)
	case err != nil:
		return ctrl.Result{}, err
	}
	if err := r.Delete(ctx, ns); err != nil {
		return ctrl.Result{}, err
	}
	// Wall clock comes from r.now so the alarm threshold is testable and
	// consistent with the TTL path.
	if !ns.DeletionTimestamp.IsZero() && r.now().Sub(ns.DeletionTimestamp.Time) > sandboxStuckAfter {
		sandboxTeardownStuck.Inc()
		r.Recorder.Event(cr, "Warning", ReasonSandboxTeardownStuck,
			fmt.Sprintf("namespace %s has been Terminating for %s; alarming without releasing the finalizer",
				ns.Name, r.now().Sub(ns.DeletionTimestamp.Time).Round(time.Second)))
		return ctrl.Result{RequeueAfter: sandboxStuckPollInterval}, nil
	}
	return ctrl.Result{RequeueAfter: sandboxTeardownPoll}, nil
}

// finalizeTeardown issues the Core-actionable signals and releases the CR.
func (r *SandboxRunReconciler) finalizeTeardown(ctx context.Context, cr *agentsv1alpha1.SandboxRun) (ctrl.Result, error) {
	// Lease revocation for Core (§5.6): event + annotation, so the signal
	// survives event scrolling.
	if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		live := &agentsv1alpha1.SandboxRun{}
		if err := r.Get(ctx, client.ObjectKeyFromObject(cr), live); err != nil {
			return err
		}
		before := live.DeepCopy()
		if live.Annotations == nil {
			live.Annotations = map[string]string{}
		}
		if _, ok := live.Annotations[agentsv1alpha1.AnnLeaseRevoked]; !ok {
			live.Annotations[agentsv1alpha1.AnnLeaseRevoked] = "true"
			if err := r.Patch(ctx, live, client.MergeFrom(before)); err != nil {
				return err
			}
		}
		return nil
	}); err != nil && !apierrors.IsNotFound(err) {
		return ctrl.Result{}, err
	}
	r.Recorder.Event(cr, "Normal", "LeaseRevokeIssued",
		fmt.Sprintf("lease %s revocation requested at teardown", cr.Spec.GatewayLease.SecretName))
	r.Recorder.Event(cr, "Normal", "BudgetClosed", "run budget closed at teardown (§5.6)")

	if err := reconcilekit.UpdateStatus(ctx, r.Client, client.ObjectKeyFromObject(cr), &agentsv1alpha1.SandboxRun{}, func(o *agentsv1alpha1.SandboxRun) {
		o.Status.ObservedGeneration = o.Generation
		reconcilekit.SetCondition(&o.Status.StatusCommon.Conditions, o.Generation,
			agentsv1alpha1.ConditionTeardownComplete, "NamespaceReaped", metav1.ConditionTrue,
			"sandbox namespace deleted; lease revocation and budget close issued")
	}); err != nil && !apierrors.IsNotFound(err) {
		return ctrl.Result{}, err
	}
	live := &agentsv1alpha1.SandboxRun{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(cr), live); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if err := reconcilekit.RemoveFinalizer(ctx, r.Client, live, sandboxFinalizer); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	return ctrl.Result{}, nil
}

// refuse stamps a fail-closed Provisioned=False with the named reason and
// mirrors it as an event (reason == condition reason, §4.11).
func (r *SandboxRunReconciler) refuse(ctx context.Context, key types.NamespacedName, cr *agentsv1alpha1.SandboxRun, reason, msg string) (ctrl.Result, error) {
	if err := reconcilekit.UpdateStatus(ctx, r.Client, key, &agentsv1alpha1.SandboxRun{}, func(o *agentsv1alpha1.SandboxRun) {
		o.Status.ObservedGeneration = o.Generation
		reconcilekit.SetCondition(&o.Status.StatusCommon.Conditions, o.Generation,
			agentsv1alpha1.ConditionProvisioned, reason, metav1.ConditionFalse, msg)
	}); err != nil {
		return ctrl.Result{}, err
	}
	r.Recorder.Event(cr, "Warning", reason, msg)
	return ctrl.Result{}, nil
}

// waitLease requeues while a sanctioned secret has not landed in the CR
// namespace yet (studio-api → Core writes it); a wait, not a failure.
func (r *SandboxRunReconciler) waitLease(ctx context.Context, key types.NamespacedName, cr *agentsv1alpha1.SandboxRun, err error) (ctrl.Result, error) {
	msg := fmt.Sprintf("waiting for the sanctioned secret: %v", client.IgnoreNotFound(err))
	if err2 := reconcilekit.UpdateStatus(ctx, r.Client, key, &agentsv1alpha1.SandboxRun{}, func(o *agentsv1alpha1.SandboxRun) {
		o.Status.ObservedGeneration = o.Generation
		reconcilekit.SetCondition(&o.Status.StatusCommon.Conditions, o.Generation,
			agentsv1alpha1.ConditionProvisioned, ReasonSandboxLeasePending, metav1.ConditionFalse, msg)
	}); err2 != nil {
		return ctrl.Result{}, err2
	}
	return ctrl.Result{RequeueAfter: sandboxLeasePollInterval}, nil
}

func (r *SandboxRunReconciler) secret(ctx context.Context, namespace, name string) (*corev1.Secret, error) {
	s := &corev1.Secret{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, s); err != nil {
		return nil, err
	}
	return s, nil
}

// applyChild SSA-applies one child with no owner reference: the CR lives in
// weftplane-system, the children in wp-sbx-<runId> — cross-namespace owner
// references are forbidden, and §5.6 teardown deletes the namespace, which
// GCs everything inside it.
func (r *SandboxRunReconciler) applyChild(ctx context.Context, obj client.Object) error {
	return reconcilekit.Apply(ctx, r.Client, r.Scheme, nil, obj)
}

func deploymentAvailable(dep *appsv1.Deployment) bool {
	for _, c := range dep.Status.Conditions {
		if c.Type == appsv1.DeploymentAvailable && c.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

func clampRequeue(d time.Duration) time.Duration {
	if d <= 0 {
		return time.Nanosecond
	}
	if d > sandboxMaxRequeue {
		return sandboxMaxRequeue
	}
	return d
}

// SetupWithManager registers the controller and the orphan sweep.
func (r *SandboxRunReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.Recorder == nil {
		r.Recorder = mgr.GetEventRecorderFor("weftplane-operator")
	}
	if r.now == nil {
		r.now = time.Now
	}
	if err := mgr.Add(&SandboxOrphanSweeper{Client: r.Client, Recorder: r.Recorder, Interval: sandboxSweepInterval, now: r.now}); err != nil {
		return err
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&agentsv1alpha1.SandboxRun{}).
		Watches(&appsv1.Deployment{}, handler.EnqueueRequestsFromMapFunc(r.sandboxesForNamespace)).
		WithOptions(reconcilekit.Options()).
		Named("sandboxrun").
		Complete(r)
}

// sandboxesForNamespace requeues on Deployment changes so readiness
// converges event-driven, not by polling alone.
func (r *SandboxRunReconciler) sandboxesForNamespace(ctx context.Context, obj client.Object) []reconcile.Request {
	list := &agentsv1alpha1.SandboxRunList{}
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

// SandboxOrphanSweeper covers the half-orphan §5.6 names: a namespace
// labeled weftplane.io/sandbox=true with no live SandboxRun CR is deleted.
// The inverse (CR without namespace) is the controller's own teardown path.
type SandboxOrphanSweeper struct {
	client.Client
	Recorder record.EventRecorder
	Interval time.Duration
	now      func() time.Time
}

// Start implements manager.Runnable; sweeps once at start (crash recovery)
// then on the interval. Sweep errors log and continue — a transient list
// failure must not take the manager down; the next tick retries.
func (s *SandboxOrphanSweeper) Start(ctx context.Context) error {
	if s.now == nil {
		s.now = time.Now
	}
	logger := log.Log.WithName("sandbox-orphan-sweep")
	sweep := func() {
		if err := s.Sweep(ctx); err != nil {
			logger.Error(err, "orphan sweep failed; retrying next interval")
		}
	}
	sweep()
	t := time.NewTicker(s.Interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			sweep()
		}
	}
}

// Sweep deletes sandbox-labeled namespaces whose derived SandboxRun CR does
// not exist. CRs with a deletionTimestamp count as live — their finalizer
// owns the namespace teardown; racing it would fight the ordered drain.
func (s *SandboxOrphanSweeper) Sweep(ctx context.Context) error {
	live := map[string]bool{}
	list := &agentsv1alpha1.SandboxRunList{}
	if err := s.List(ctx, list); err != nil {
		return err
	}
	for i := range list.Items {
		live[list.Items[i].Name] = true
	}
	nss := &corev1.NamespaceList{}
	if err := s.List(ctx, nss, client.MatchingLabels{SandboxLabelSandbox: "true"}); err != nil {
		return err
	}
	for i := range nss.Items {
		ns := &nss.Items[i]
		if !ns.DeletionTimestamp.IsZero() {
			continue
		}
		runID := ns.Labels[SandboxLabelRunID]
		if runID == "" {
			runID = strings.TrimPrefix(ns.Name, SandboxNamespacePrefix)
		}
		if live[SandboxCRPrefix+runID] {
			continue
		}
		if err := s.Delete(ctx, ns); client.IgnoreNotFound(err) != nil {
			return err
		}
		sandboxOrphansReaped.Inc()
		s.Recorder.Event(ns, "Normal", "OrphanReaped",
			fmt.Sprintf("sandbox namespace %s has no live SandboxRun CR; reaped (§5.6)", ns.Name))
	}
	return nil
}
