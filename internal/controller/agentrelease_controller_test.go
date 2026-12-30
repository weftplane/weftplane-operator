package controller

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	agentsv1alpha1 "github.com/weftplane/weftplane-operator/api/v1alpha1"
	"github.com/weftplane/weftplane-operator/internal/adapter"
	"github.com/weftplane/weftplane-operator/internal/adapter/customagent"
	"github.com/weftplane/weftplane-operator/internal/bundle"
	reconcilekit "github.com/weftplane/weftplane-operator/internal/reconcile"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

var digest = "sha256:" + strings.Repeat("a", 64)

func testScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(s))
	utilruntime.Must(agentsv1alpha1.AddToScheme(s))
	return s
}

func newReconciler(t *testing.T, objs ...client.Object) (*AgentReleaseReconciler, client.Client) {
	t.Helper()
	s := testScheme(t)
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&agentsv1alpha1.AgentRelease{}).
		WithObjects(objs...).
		Build()
	ca, err := customagent.New(customagent.Options{
		PullerImage:     "ghcr.io/weftplane/bundle-puller@" + digest,
		RuntimeImage:    "ghcr.io/weftplane/agent-runtime@" + digest,
		GatewayEndpoint: "http://gateway.weftplane-system.svc:8080/v1",
	})
	if err != nil {
		t.Fatal(err)
	}
	return &AgentReleaseReconciler{
		Client:   c,
		Scheme:   s,
		Registry: adapter.NewRegistry(ca),
		Recorder: record.NewFakeRecorder(32),
	}, c
}

func reqFor(ns, name string) reconcile.Request {
	return reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: name}}
}

func pinnedRelease() *agentsv1alpha1.AgentRelease {
	return &agentsv1alpha1.AgentRelease{
		ObjectMeta: metav1.ObjectMeta{
			Name: "r1", Namespace: "default", UID: "uid-r1", Generation: 3,
			Annotations: map[string]string{agentsv1alpha1.AnnDigest: digest},
		},
		// In-memory fixtures bypass CRD defaults, so the adapter is explicit;
		// on a cluster the schema default is "kagent".
		Spec: agentsv1alpha1.AgentReleaseSpec{
			Artifact:      agentsv1alpha1.ArtifactRef{Repository: "ghcr.io/weftplane/bundles", Digest: digest},
			DefinitionRef: &agentsv1alpha1.LocalObjectRef{Name: "helper"},
			Runtime:       agentsv1alpha1.RuntimeSpec{Adapter: "custom-agent"},
		},
	}
}

func overlayDefinition() *agentsv1alpha1.AgentDefinition {
	return &agentsv1alpha1.AgentDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "helper", Namespace: "default"},
		Spec: agentsv1alpha1.AgentDefinitionSpec{
			ModelProfile: agentsv1alpha1.ModelProfile{Provider: "Gateway", Model: "m1"},
			Instructions: agentsv1alpha1.Instructions{Inline: ptr.To("Be helpful.")},
		},
	}
}

func findCond(t *testing.T, c client.Client, key types.NamespacedName, condType string) *metav1.Condition {
	t.Helper()
	rel := &agentsv1alpha1.AgentRelease{}
	if err := c.Get(context.Background(), key, rel); err != nil {
		t.Fatal(err)
	}
	for i := range rel.Status.Conditions {
		if rel.Status.Conditions[i].Type == condType {
			return &rel.Status.Conditions[i]
		}
	}
	return nil
}

func childMissing(t *testing.T, c client.Client, key types.NamespacedName, obj client.Object) {
	t.Helper()
	if err := c.Get(context.Background(), key, obj); err == nil {
		t.Fatalf("%T %s unexpectedly exists", obj, key.Name)
	}
}

// TestReconcileDigestUnpinnedBackstop is the C1 invariant: no child is
// created, and SyncFailed carries DigestUnpinned.
func TestReconcileDigestUnpinnedBackstop(t *testing.T) {
	r, c := newReconciler(t, &agentsv1alpha1.AgentRelease{
		ObjectMeta: metav1.ObjectMeta{Name: "r1", Namespace: "default", UID: "uid-r1", Generation: 1},
		Spec: agentsv1alpha1.AgentReleaseSpec{
			Artifact:      agentsv1alpha1.ArtifactRef{Repository: "ghcr.io/weftplane/bundles", Digest: digest},
			DefinitionRef: &agentsv1alpha1.LocalObjectRef{Name: "helper"},
		},
	}, overlayDefinition())
	ctx := context.Background()

	res, err := r.Reconcile(ctx, reqFor("default", "r1"))
	if err != nil {
		t.Fatal(err)
	}
	if res.RequeueAfter != 0 {
		t.Error("deterministic failures must not requeue")
	}
	if sc := findCond(t, c, reqFor("default", "r1").NamespacedName, agentsv1alpha1.ConditionSyncFailed); sc == nil || sc.Reason != reconcilekit.ReasonDigestUnpinned {
		t.Errorf("SyncFailed reason = %+v, want DigestUnpinned", sc)
	}
	if rc := findCond(t, c, reqFor("default", "r1").NamespacedName, agentsv1alpha1.ConditionReady); rc == nil || rc.Status != metav1.ConditionFalse {
		t.Error("Ready must be false while unpinned")
	}
	childMissing(t, c, types.NamespacedName{Namespace: "default", Name: "wp-r1"}, &appsv1.Deployment{})
	childMissing(t, c, types.NamespacedName{Namespace: "default", Name: "wp-r1-cfg"}, &corev1.ConfigMap{})
}

func TestReconcileDigestMismatch(t *testing.T) {
	rel := pinnedRelease()
	rel.Annotations[agentsv1alpha1.AnnDigest] = "sha256:" + strings.Repeat("b", 64)
	r, c := newReconciler(t, rel, overlayDefinition())
	if _, err := r.Reconcile(context.Background(), reqFor("default", "r1")); err != nil {
		t.Fatal(err)
	}
	if sc := findCond(t, c, reqFor("default", "r1").NamespacedName, agentsv1alpha1.ConditionSyncFailed); sc == nil || sc.Reason != reconcilekit.ReasonDigestMismatch {
		t.Errorf("SyncFailed reason = %+v, want DigestMismatch", sc)
	}
	childMissing(t, c, types.NamespacedName{Namespace: "default", Name: "wp-r1"}, &appsv1.Deployment{})
}

func TestReconcilePolicyBlocked(t *testing.T) {
	rel := pinnedRelease()
	rel.Status.StatusCommon.Conditions = []metav1.Condition{{
		Type: agentsv1alpha1.ConditionPolicyCompliant, Status: metav1.ConditionFalse,
		Reason: "Denied", LastTransitionTime: metav1.Now(),
	}}
	r, c := newReconciler(t, rel, overlayDefinition())
	if _, err := r.Reconcile(context.Background(), reqFor("default", "r1")); err != nil {
		t.Fatal(err)
	}
	if rc := findCond(t, c, reqFor("default", "r1").NamespacedName, agentsv1alpha1.ConditionReady); rc == nil || rc.Reason != reconcilekit.ReasonPolicyBlocked {
		t.Errorf("Ready reason = %+v, want PolicyBlocked", rc)
	}
	if sc := findCond(t, c, reqFor("default", "r1").NamespacedName, agentsv1alpha1.ConditionSyncFailed); sc != nil && sc.Status == metav1.ConditionTrue {
		t.Error("a gate denial is not a sync failure")
	}
	childMissing(t, c, types.NamespacedName{Namespace: "default", Name: "wp-r1"}, &appsv1.Deployment{})
}

func TestReconcilePolicyGateWaits(t *testing.T) {
	rel := pinnedRelease()
	r, c := newReconciler(t, rel, overlayDefinition())
	r.PolicyGate = true
	if _, err := r.Reconcile(context.Background(), reqFor("default", "r1")); err != nil {
		t.Fatal(err)
	}
	if rc := findCond(t, c, reqFor("default", "r1").NamespacedName, agentsv1alpha1.ConditionReady); rc == nil || rc.Reason != reconcilekit.ReasonPolicyBlocked {
		t.Errorf("Ready reason = %+v, want PolicyBlocked while the gate has not decided", rc)
	}
	childMissing(t, c, types.NamespacedName{Namespace: "default", Name: "wp-r1"}, &appsv1.Deployment{})
}

func TestReconcileAdapterMissing(t *testing.T) {
	rel := pinnedRelease()
	rel.Spec.Runtime.Adapter = "kagent" // registry only has custom-agent
	r, c := newReconciler(t, rel, overlayDefinition())
	if _, err := r.Reconcile(context.Background(), reqFor("default", "r1")); err != nil {
		t.Fatal(err)
	}
	if sc := findCond(t, c, reqFor("default", "r1").NamespacedName, agentsv1alpha1.ConditionSyncFailed); sc == nil || sc.Reason != reconcilekit.ReasonAdapterMissing {
		t.Errorf("SyncFailed reason = %+v, want AdapterMissing", sc)
	}
	childMissing(t, c, types.NamespacedName{Namespace: "default", Name: "wp-r1"}, &appsv1.Deployment{})
}

func TestReconcileRendersChildren(t *testing.T) {
	r, c := newReconciler(t, pinnedRelease(), overlayDefinition())
	ctx := context.Background()
	if _, err := r.Reconcile(ctx, reqFor("default", "r1")); err != nil {
		t.Fatal(err)
	}

	dep := &appsv1.Deployment{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: "default", Name: "wp-r1"}, dep); err != nil {
		t.Fatal(err)
	}
	if dep.Spec.Template.Spec.AutomountServiceAccountToken == nil || *dep.Spec.Template.Spec.AutomountServiceAccountToken {
		t.Error("rendered pod must not automount a service account token")
	}
	cm := &corev1.ConfigMap{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: "default", Name: "wp-r1-cfg"}, cm); err != nil {
		t.Fatal(err)
	}
	if _, ok := cm.Data["config.json"]; !ok {
		t.Error("config.json missing from rendered ConfigMap")
	}

	key := reqFor("default", "r1").NamespacedName
	rel := &agentsv1alpha1.AgentRelease{}
	if err := c.Get(ctx, key, rel); err != nil {
		t.Fatal(err)
	}
	if rel.Status.Adapter != "custom-agent" {
		t.Errorf("status.adapter = %q", rel.Status.Adapter)
	}
	if len(rel.Status.Children) != 3 {
		t.Errorf("status.children = %d entries, want 3 (Deployment, ConfigMap, Service)", len(rel.Status.Children))
	}
	// §5.8 plumbing ≠ publication: the A2A Service exists as cluster
	// plumbing, but status.endpoint stays ABSENT for both adapters in v0.1.
	svc := &corev1.Service{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: "default", Name: "wp-r1"}, svc); err != nil {
		t.Fatal(err)
	}
	if rel.Status.Endpoint != "" {
		t.Errorf("status.endpoint = %q, want absent", rel.Status.Endpoint)
	}
	if rel.Status.StatusCommon.ObservedGeneration != 3 {
		t.Errorf("observedGeneration = %d, want 3", rel.Status.StatusCommon.ObservedGeneration)
	}
	// A freshly applied Deployment reports no Available condition yet, so the
	// first reconcile is Progressing, not Ready.
	if rc := findCond(t, c, key, agentsv1alpha1.ConditionReady); rc == nil || rc.Reason != "ChildrenProgressing" {
		t.Errorf("Ready = %+v, want reason ChildrenProgressing", rc)
	}
	if pc := findCond(t, c, key, agentsv1alpha1.ConditionPlaced); pc == nil || pc.Status != metav1.ConditionTrue {
		t.Errorf("Placed = %+v, want True", pc)
	}
	if set := rel.Annotations[agentsv1alpha1.AnnDigestSet]; !strings.HasPrefix(set, "sha256:") {
		t.Errorf("digest-set annotation = %q", set)
	}
}

func drainedRelease() *agentsv1alpha1.AgentRelease {
	rel := pinnedRelease()
	rel.Finalizers = []string{agentsv1alpha1.FinalizerCleanup}
	rel.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	return rel
}

func ownedChild(name string) client.Object {
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name: "wp-r1", Namespace: "default", UID: "child-1",
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "agents.weftplane.io/v1alpha1", Kind: "AgentRelease",
				Name: "r1", UID: "uid-r1", Controller: ptr.To(true),
			}},
		},
	}
	if name == "cm" {
		dep.Name = "wp-r1-cfg"
	}
	return dep
}

func TestReconcileDeleteDrains(t *testing.T) {
	r, c := newReconciler(t, drainedRelease(), ownedChild("cm"), ownedChild("dep"))
	ctx := context.Background()
	// First pass issues the deletes and reports remaining via requeue; the
	// second pass finds the children absent and releases the finalizer.
	res, err := r.Reconcile(ctx, reqFor("default", "r1"))
	if err != nil {
		t.Fatal(err)
	}
	if res.RequeueAfter == 0 {
		t.Fatal("expected a requeue while children are being deleted")
	}
	if _, err := r.Reconcile(ctx, reqFor("default", "r1")); err != nil {
		t.Fatal(err)
	}
	childMissing(t, c, types.NamespacedName{Namespace: "default", Name: "wp-r1"}, &appsv1.Deployment{})
	childMissing(t, c, types.NamespacedName{Namespace: "default", Name: "wp-r1-cfg"}, &corev1.ConfigMap{})
	// Finalizer released: the fake client completes the pending delete.
	if err := c.Get(ctx, reqFor("default", "r1").NamespacedName, &agentsv1alpha1.AgentRelease{}); err == nil {
		t.Error("release still present after drain; finalizer was not released")
	}
}

func TestReconcileDeleteForce(t *testing.T) {
	rel := drainedRelease()
	rel.Annotations[agentsv1alpha1.AnnForceDelete] = "true"
	r, c := newReconciler(t, rel, ownedChild("cm"), ownedChild("dep"))
	ctx := context.Background()
	if _, err := r.Reconcile(ctx, reqFor("default", "r1")); err != nil {
		t.Fatal(err)
	}
	// Children survive; owner-reference GC collects them.
	if err := c.Get(ctx, types.NamespacedName{Namespace: "default", Name: "wp-r1"}, &appsv1.Deployment{}); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, reqFor("default", "r1").NamespacedName, &agentsv1alpha1.AgentRelease{}); err == nil {
		t.Error("force-delete must release the finalizer immediately")
	}
}

type stubLease struct {
	token string
	err   error
	calls []leaseCall
}

type leaseCall struct {
	namespace, name, digest string
}

func (s *stubLease) Refresh(_ context.Context, namespace, name, digest string) (string, error) {
	s.calls = append(s.calls, leaseCall{namespace: namespace, name: name, digest: digest})
	return s.token, s.err
}

func TestReconcileGatewayLeaseRefresh(t *testing.T) {
	r, c := newReconciler(t, pinnedRelease(), overlayDefinition())
	lease := &stubLease{token: "lease-token-1"}
	r.Lease = lease
	ctx := context.Background()
	res, err := r.Reconcile(ctx, reqFor("default", "r1"))
	if err != nil {
		t.Fatal(err)
	}
	if res.RequeueAfter != gatewayLeaseRefreshInterval {
		t.Errorf("requeue = %v, want %v", res.RequeueAfter, gatewayLeaseRefreshInterval)
	}
	if len(lease.calls) != 1 || lease.calls[0] != (leaseCall{namespace: "default", name: "r1", digest: digest}) {
		t.Fatalf("lease refresh calls = %+v", lease.calls)
	}
	key := reqFor("default", "r1").NamespacedName
	sec := &corev1.Secret{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: "default", Name: "wp-gw-lease-r1"}, sec); err != nil {
		t.Fatalf("lease Secret not written: %v", err)
	}
	if string(sec.Data["token"]) != "lease-token-1" {
		t.Errorf("lease token = %q", sec.Data["token"])
	}
	if sec.Annotations[agentsv1alpha1.AnnRuntimeMaintained] != agentsv1alpha1.RuntimeMaintainedTrue {
		t.Errorf("lease Secret annotations = %v", sec.Annotations)
	}
	if len(sec.OwnerReferences) != 1 || sec.OwnerReferences[0].Name != "r1" {
		t.Errorf("lease Secret ownerRefs = %+v", sec.OwnerReferences)
	}
	if cond := findCond(t, c, key, agentsv1alpha1.ConditionLeaseRefreshFailed); cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != reconcilekit.ReasonLeaseRefreshed {
		t.Errorf("LeaseRefreshFailed = %+v, want False/LeaseRefreshed", cond)
	}
	rel := &agentsv1alpha1.AgentRelease{}
	if err := c.Get(ctx, key, rel); err != nil {
		t.Fatal(err)
	}
	for _, child := range rel.Status.Children {
		if child.Name == "wp-gw-lease-r1" {
			t.Error("lease Secret entered status.children")
		}
	}
}

func TestReconcileGatewayLeaseFailureStillAppliesChildren(t *testing.T) {
	r, c := newReconciler(t, pinnedRelease(), overlayDefinition())
	r.Lease = &stubLease{err: fmt.Errorf("gateway lease refresh failed: status 503")}
	ctx := context.Background()
	res, err := r.Reconcile(ctx, reqFor("default", "r1"))
	if err != nil {
		t.Fatal(err)
	}
	if res.RequeueAfter != gatewayLeaseRefreshInterval {
		t.Errorf("requeue = %v, want %v", res.RequeueAfter, gatewayLeaseRefreshInterval)
	}
	key := reqFor("default", "r1").NamespacedName
	if err := c.Get(ctx, types.NamespacedName{Namespace: "default", Name: "wp-r1"}, &appsv1.Deployment{}); err != nil {
		t.Errorf("children must still apply on lease failure: %v", err)
	}
	if cond := findCond(t, c, key, agentsv1alpha1.ConditionLeaseRefreshFailed); cond == nil || cond.Status != metav1.ConditionTrue ||
		cond.Reason != reconcilekit.ReasonLeaseRefreshFailed || cond.Message != "gateway lease refresh failed: status 503" {
		t.Errorf("LeaseRefreshFailed = %+v, want True/LeaseRefreshFailed", cond)
	}
	childMissing(t, c, types.NamespacedName{Namespace: "default", Name: "wp-gw-lease-r1"}, &corev1.Secret{})
	select {
	case ev := <-r.Recorder.(*record.FakeRecorder).Events:
		if !strings.Contains(ev, reconcilekit.EventLeaseRefreshFailed) {
			t.Errorf("event = %q, want LeaseRefreshFailed", ev)
		}
	default:
		t.Fatal("no LeaseRefreshFailed event recorded")
	}
}

func TestReconcileGatewayLeaseNotConfiguredFailsClosed(t *testing.T) {
	r, c := newReconciler(t, pinnedRelease(), overlayDefinition())
	ctx := context.Background()
	res, err := r.Reconcile(ctx, reqFor("default", "r1"))
	if err != nil {
		t.Fatal(err)
	}
	if res.RequeueAfter != 0 {
		t.Errorf("requeue = %v, want 0 with no refresher configured", res.RequeueAfter)
	}
	key := reqFor("default", "r1").NamespacedName
	if cond := findCond(t, c, key, agentsv1alpha1.ConditionLeaseRefreshFailed); cond == nil || cond.Status != metav1.ConditionTrue ||
		cond.Reason != reconcilekit.ReasonLeaseRefreshFailed || !strings.Contains(cond.Message, "refresher is not configured") {
		t.Errorf("LeaseRefreshFailed = %+v, want True/not configured", cond)
	}
	childMissing(t, c, types.NamespacedName{Namespace: "default", Name: "wp-gw-lease-r1"}, &corev1.Secret{})
}

func TestReconcileNonGatewayDoesNotRefreshLease(t *testing.T) {
	def := overlayDefinition()
	def.Spec.ModelProfile = agentsv1alpha1.ModelProfile{Provider: "Anthropic", Model: "claude-sonnet-5-5"}
	r, c := newReconciler(t, pinnedRelease(), def)
	lease := &stubLease{token: "unused"}
	r.Lease = lease
	ctx := context.Background()
	res, err := r.Reconcile(ctx, reqFor("default", "r1"))
	if err != nil {
		t.Fatal(err)
	}
	if res.RequeueAfter != 0 || len(lease.calls) != 0 {
		t.Errorf("non-Gateway release refreshed a lease: requeue=%v calls=%+v", res.RequeueAfter, lease.calls)
	}
	if cond := findCond(t, c, reqFor("default", "r1").NamespacedName, agentsv1alpha1.ConditionLeaseRefreshFailed); cond != nil {
		t.Errorf("non-Gateway release has LeaseRefreshFailed = %+v", cond)
	}
	childMissing(t, c, types.NamespacedName{Namespace: "default", Name: "wp-gw-lease-r1"}, &corev1.Secret{})
}

func TestReconcileRejectsRuntimeMaintainedChildren(t *testing.T) {
	res := bundle.Result{Meta: adapter.BundleMeta{
		Artifact: agentsv1alpha1.ArtifactRef{Repository: "ghcr.io/weftplane/bundles", Digest: digest},
		Config:   []byte(`{"schemaVersion":1}`),
	}}
	cases := map[string]client.Object{
		"spoofed annotation": &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
			Name: "not-reserved", Namespace: "default",
			Annotations: map[string]string{agentsv1alpha1.AnnRuntimeMaintained: agentsv1alpha1.RuntimeMaintainedTrue},
		}},
		"reserved prefix": &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "wp-gw-lease-other", Namespace: "default"}},
	}
	for name, child := range cases {
		t.Run(name, func(t *testing.T) {
			r, c := bundleReconciler(t, res, nil, bundleRelease(), overlayDefinition())
			r.Registry = adapter.NewRegistry(&bundleStubAdapter{needs: true, children: []client.Object{child}})
			ctx := context.Background()
			if _, err := r.Reconcile(ctx, reqFor("default", "r1")); err != nil {
				t.Fatal(err)
			}
			rc := findCond(t, c, reqFor("default", "r1").NamespacedName, agentsv1alpha1.ConditionSyncFailed)
			if rc == nil || rc.Status != metav1.ConditionTrue || rc.Reason != reconcilekit.ReasonRuntimeMaintainedSecret {
				t.Errorf("SyncFailed = %+v, want RuntimeMaintainedSecret", rc)
			}
			childMissing(t, c, types.NamespacedName{Namespace: "default", Name: child.GetName()}, &corev1.Secret{})
		})
	}
}

// bundleStubAdapter renders one ConfigMap (or explicit children) and declares
// whether it consumes resolved bundle metadata; it exercises controller wiring.
type bundleStubAdapter struct {
	needs    bool
	children []client.Object
}

func (b *bundleStubAdapter) Name() string       { return "stub" }
func (b *bundleStubAdapter) For(rt string) bool { return rt == "stub" }
func (b *bundleStubAdapter) NeedsBundle() bool  { return b.needs }
func (b *bundleStubAdapter) Define(_ context.Context, _ adapter.RenderInput) ([]client.Object, error) {
	if len(b.children) > 0 {
		return b.children, nil
	}
	return []client.Object{&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "wp-r1-cfg", Namespace: "default"}}}, nil
}
func (b *bundleStubAdapter) Observe(_ context.Context, _ adapter.ObserveInput) (adapter.Observation, error) {
	return adapter.Observation{Observed: true, Available: true}, nil
}
func (b *bundleStubAdapter) Health(adapter.Observation) adapter.Health { return adapter.HealthHealthy }

type stubResolver struct {
	res bundle.Result
	err error
}

func (s *stubResolver) Resolve(_ context.Context, ref agentsv1alpha1.ArtifactRef) (bundle.Result, error) {
	return s.res, s.err
}

func bundleReconciler(t *testing.T, res bundle.Result, resErr error, objs ...client.Object) (*AgentReleaseReconciler, client.Client) {
	t.Helper()
	s := testScheme(t)
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&agentsv1alpha1.AgentRelease{}).
		WithObjects(objs...).
		Build()
	return &AgentReleaseReconciler{
		Client:   c,
		Scheme:   s,
		Registry: adapter.NewRegistry(&bundleStubAdapter{needs: true}),
		Bundles:  &stubResolver{res: res, err: resErr},
		Recorder: record.NewFakeRecorder(32),
	}, c
}

func bundleRelease() *agentsv1alpha1.AgentRelease {
	return &agentsv1alpha1.AgentRelease{
		ObjectMeta: metav1.ObjectMeta{
			Name: "r1", Namespace: "default", UID: "uid-r1", Generation: 1,
			Annotations: map[string]string{agentsv1alpha1.AnnDigest: digest},
		},
		Spec: agentsv1alpha1.AgentReleaseSpec{
			Artifact:      agentsv1alpha1.ArtifactRef{Repository: "ghcr.io/weftplane/bundles", Digest: digest},
			DefinitionRef: &agentsv1alpha1.LocalObjectRef{Name: "helper"},
			Runtime:       agentsv1alpha1.RuntimeSpec{Adapter: "stub"},
		},
	}
}

func TestReconcileBundleDigestMismatchFailsClosed(t *testing.T) {
	r, c := bundleReconciler(t, bundle.Result{}, fmt.Errorf("mismatch: %w", bundle.ErrDigestMismatch), bundleRelease(), overlayDefinition())
	ctx := context.Background()
	if _, err := r.Reconcile(ctx, reqFor("default", "r1")); err != nil {
		t.Fatal(err)
	}
	rc := findCond(t, c, reqFor("default", "r1").NamespacedName, agentsv1alpha1.ConditionSyncFailed)
	if rc == nil || rc.Reason != reconcilekit.ReasonDigestMismatch {
		t.Fatalf("SyncFailed = %+v, want reason DigestMismatch", rc)
	}
	childMissing(t, c, types.NamespacedName{Namespace: "default", Name: "wp-r1-cfg"}, &corev1.ConfigMap{})
}

func TestReconcileBundleUnavailableRetries(t *testing.T) {
	r, c := bundleReconciler(t, bundle.Result{}, fmt.Errorf("down: %w", bundle.ErrUnavailable), bundleRelease(), overlayDefinition())
	ctx := context.Background()
	if _, err := r.Reconcile(ctx, reqFor("default", "r1")); err == nil {
		t.Fatal("registry outage must surface as a retryable error")
	}
	rc := findCond(t, c, reqFor("default", "r1").NamespacedName, agentsv1alpha1.ConditionSyncFailed)
	if rc == nil || rc.Reason != reconcilekit.ReasonBundleUnavailable {
		t.Fatalf("SyncFailed = %+v, want reason BundleUnavailable", rc)
	}
}

func TestReconcileBundleStaleStillSyncs(t *testing.T) {
	res := bundle.Result{Stale: true, Meta: adapter.BundleMeta{
		Artifact: agentsv1alpha1.ArtifactRef{Repository: "ghcr.io/weftplane/bundles", Digest: digest},
		Config:   []byte(`{"schemaVersion":1}`),
	}}
	r, c := bundleReconciler(t, res, nil, bundleRelease(), overlayDefinition())
	ctx := context.Background()
	if _, err := r.Reconcile(ctx, reqFor("default", "r1")); err != nil {
		t.Fatal(err)
	}
	rc := findCond(t, c, reqFor("default", "r1").NamespacedName, agentsv1alpha1.ConditionSyncFailed)
	if rc == nil || rc.Status != metav1.ConditionFalse || rc.Reason != reconcilekit.ReasonBundleStale {
		t.Fatalf("SyncFailed = %+v, want False/BundleStale", rc)
	}
	if err := c.Get(ctx, types.NamespacedName{Namespace: "default", Name: "wp-r1-cfg"}, &corev1.ConfigMap{}); err != nil {
		t.Fatalf("stale-bundle render must still apply children: %v", err)
	}
	select {
	case ev := <-r.Recorder.(*record.FakeRecorder).Events:
		if !strings.Contains(ev, reconcilekit.EventBundleStale) {
			t.Fatalf("event = %q, want a BundleStale warning", ev)
		}
	default:
		t.Fatal("no BundleStale event recorded")
	}
}

// refusingAdapter wraps bundleStubAdapter with a Define that returns a named
// §4.11 refusal, exercising the controller's RenderError reason mapping.
type refusingAdapter struct {
	bundleStubAdapter
}

func (r *refusingAdapter) Define(_ context.Context, _ adapter.RenderInput) ([]client.Object, error) {
	return nil, &adapter.RenderError{
		Reason: reconcilekit.ReasonValuesUnsupported,
		Err:    fmt.Errorf("release values are not supported by the refusing adapter"),
	}
}

func TestReconcileRuntimeShapeFailsClosedOnNonShaper(t *testing.T) {
	rel := bundleRelease()
	three := int32(3)
	rel.Spec.Runtime.Replicas = &three
	r, c := bundleReconciler(t, bundle.Result{}, nil, rel, overlayDefinition())
	ctx := context.Background()
	if _, err := r.Reconcile(ctx, reqFor("default", "r1")); err != nil {
		t.Fatal(err)
	}
	rc := findCond(t, c, reqFor("default", "r1").NamespacedName, agentsv1alpha1.ConditionSyncFailed)
	if rc == nil || rc.Reason != reconcilekit.ReasonRuntimeUnsupported {
		t.Fatalf("SyncFailed = %+v, want reason RuntimeUnsupported", rc)
	}
	select {
	case ev := <-r.Recorder.(*record.FakeRecorder).Events:
		if !strings.Contains(ev, reconcilekit.EventRuntimeUnsupported) {
			t.Fatalf("event = %q, want RuntimeUnsupported", ev)
		}
	default:
		t.Fatal("no RuntimeUnsupported event recorded")
	}
	childMissing(t, c, types.NamespacedName{Namespace: "default", Name: "wp-r1-cfg"}, &corev1.ConfigMap{})
}

func TestReconcileDefaultRuntimeShapePassesNonShaper(t *testing.T) {
	res := bundle.Result{Meta: adapter.BundleMeta{
		Artifact: agentsv1alpha1.ArtifactRef{Repository: "ghcr.io/weftplane/bundles", Digest: digest},
		Config:   []byte(`{"schemaVersion":1}`),
	}}
	rel := bundleRelease()
	one := int32(1)
	rel.Spec.Runtime.Replicas = &one
	rel.Spec.Runtime.ServiceAccountName = "default"
	r, c := bundleReconciler(t, res, nil, rel, overlayDefinition())
	ctx := context.Background()
	if _, err := r.Reconcile(ctx, reqFor("default", "r1")); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, types.NamespacedName{Namespace: "default", Name: "wp-r1-cfg"}, &corev1.ConfigMap{}); err != nil {
		t.Fatalf("explicit-but-default shape must pass as a no-op: %v", err)
	}
}

func TestReconcileNamedRenderRefusalCarriesReason(t *testing.T) {
	r, c := bundleReconciler(t, bundle.Result{}, nil, bundleRelease(), overlayDefinition())
	r.Registry = adapter.NewRegistry(&refusingAdapter{bundleStubAdapter{needs: false}})
	ctx := context.Background()
	if _, err := r.Reconcile(ctx, reqFor("default", "r1")); err != nil {
		t.Fatal(err)
	}
	rc := findCond(t, c, reqFor("default", "r1").NamespacedName, agentsv1alpha1.ConditionSyncFailed)
	if rc == nil || rc.Reason != reconcilekit.ReasonValuesUnsupported {
		t.Fatalf("SyncFailed = %+v, want reason ValuesUnsupported", rc)
	}
	select {
	case ev := <-r.Recorder.(*record.FakeRecorder).Events:
		if !strings.Contains(ev, reconcilekit.EventValuesUnsupported) {
			t.Fatalf("event = %q, want ValuesUnsupported", ev)
		}
	default:
		t.Fatal("no ValuesUnsupported event recorded")
	}
}

// F-3: an oversized decision-id annotation is skipped — the prior mirrored
// value is retained (never clamped) and the caller is told to warn; a valid
// annotation mirrors and an absent one clears.
func TestMirrorDecisionIDSkipRules(t *testing.T) {
	rel := &agentsv1alpha1.AgentRelease{}
	rel.Status.StatusCommon.DecisionID = "gate-dec-1234"
	rel.Annotations = map[string]string{agentsv1alpha1.AnnDecisionID: strings.Repeat("d", 256)}
	if skipped := mirrorDecisionID(rel); !skipped {
		t.Fatal("oversized annotation not reported skipped")
	}
	if got := rel.Status.DecisionID; got != "gate-dec-1234" {
		t.Errorf("DecisionID = %q, want the prior mirrored value (skip, never clamp)", got)
	}

	rel.Annotations[agentsv1alpha1.AnnDecisionID] = "gate-dec-5678"
	if skipped := mirrorDecisionID(rel); skipped {
		t.Fatal("valid annotation reported skipped")
	}
	if got := rel.Status.DecisionID; got != "gate-dec-5678" {
		t.Errorf("DecisionID = %q, want gate-dec-5678", got)
	}

	delete(rel.Annotations, agentsv1alpha1.AnnDecisionID)
	if skipped := mirrorDecisionID(rel); skipped {
		t.Fatal("absent annotation reported skipped")
	}
	if got := rel.Status.DecisionID; got != "" {
		t.Errorf("DecisionID = %q, want cleared on absent annotation", got)
	}
}

// F-3 regression: an oversized decision-id annotation must not wedge status
// writes — the reconcile still records its failure condition, the oversized
// value is never mirrored, and the skip is warned.
func TestReconcileOversizedDecisionIDStillWritesStatus(t *testing.T) {
	rel := pinnedRelease()
	rel.Spec.Runtime.Adapter = "kagent" // registry only has custom-agent
	rel.Annotations[agentsv1alpha1.AnnDecisionID] = strings.Repeat("d", 256)
	r, c := newReconciler(t, rel, overlayDefinition())
	ctx := context.Background()
	if _, err := r.Reconcile(ctx, reqFor("default", "r1")); err != nil {
		t.Fatal(err)
	}
	if sc := findCond(t, c, reqFor("default", "r1").NamespacedName, agentsv1alpha1.ConditionSyncFailed); sc == nil || sc.Reason != reconcilekit.ReasonAdapterMissing {
		t.Fatalf("SyncFailed = %+v, want AdapterMissing (status write must succeed)", sc)
	}
	live := &agentsv1alpha1.AgentRelease{}
	if err := c.Get(ctx, reqFor("default", "r1").NamespacedName, live); err != nil {
		t.Fatal(err)
	}
	if got := live.Status.DecisionID; got != "" {
		t.Errorf("DecisionID = %q, want empty (oversized annotation is skipped, not clamped)", got)
	}
	found := false
	for i := 0; i < 5 && !found; i++ {
		select {
		case ev := <-r.Recorder.(*record.FakeRecorder).Events:
			found = strings.Contains(ev, reconcilekit.EventDecisionIDSkipped)
		default:
		}
	}
	if !found {
		t.Fatal("no DecisionIDSkipped event recorded")
	}
}
