//go:build envtest

// Integration tests against a real kube-apiserver (envtest); skipped unless
// KUBEBUILDER_ASSETS is set — run via `make test-envtest`.
package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	agentsv1alpha1 "github.com/weftplane/weftplane-operator/api/v1alpha1"
	"github.com/weftplane/weftplane-operator/internal/adapter"
	"github.com/weftplane/weftplane-operator/internal/adapter/customagent"
	"github.com/weftplane/weftplane-operator/internal/adapter/kagent"
	reconcilekit "github.com/weftplane/weftplane-operator/internal/reconcile"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	ctrmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

var pinDigest = "sha256:" + repeat("7", 64)

func repeat(s string, n int) string {
	out := make([]byte, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, s...)
	}
	return string(out)
}

// One control plane + manager per test binary: controller names are unique
// per process, so per-test managers collide on the metrics registry.
var (
	bootOnce  sync.Once
	shared    client.Client
	bootErr   error
	shutdown  func()
	sharedCtx context.Context
)

func startEnvtest(t *testing.T) client.Client {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS not set; run make test-envtest")
	}
	bootOnce.Do(boot)
	if bootErr != nil {
		t.Fatal(bootErr)
	}
	return shared
}

func boot() {
	env := &envtest.Environment{CRDDirectoryPaths: []string{"../../chart/crds"}}
	cfg, err := env.Start()
	if err != nil {
		bootErr = fmt.Errorf("envtest start: %w", err)
		return
	}
	s := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(s))
	utilruntime.Must(agentsv1alpha1.AddToScheme(s))

	admin, err := client.New(cfg, client.Options{Scheme: s})
	if err != nil {
		bootErr = fmt.Errorf("admin client: %w", err)
		_ = env.Stop()
		return
	}
	// Fail loudly if envtest did not install the chart CRDs (a silently
	// skipped directory shows up later as RESTMapper NoMatch).
	crdList := &unstructured.UnstructuredList{}
	crdList.SetGroupVersionKind(schema.GroupVersionKind{Group: "apiextensions.k8s.io", Version: "v1", Kind: "CustomResourceDefinitionList"})
	if err := admin.List(context.Background(), crdList); err != nil {
		bootErr = fmt.Errorf("list CRDs: %w", err)
		_ = env.Stop()
		return
	}
	if len(crdList.Items) == 0 {
		bootErr = fmt.Errorf("envtest installed no CRDs from %v", env.CRDDirectoryPaths)
		_ = env.Stop()
		return
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "wp-test"}}
	if err := admin.Create(context.Background(), ns); err != nil {
		bootErr = fmt.Errorf("create test namespace: %w", err)
		_ = env.Stop()
		return
	}

	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:  s,
		Metrics: metricsserver.Options{BindAddress: "0"},
	})
	if err != nil {
		bootErr = fmt.Errorf("manager: %w", err)
		_ = env.Stop()
		return
	}
	if err := (&AgentReleaseReconciler{
		Client:   mgr.GetClient(),
		Scheme:   mgr.GetScheme(),
		Registry: adapter.NewRegistry(),
	}).SetupWithManager(mgr); err != nil {
		bootErr = fmt.Errorf("release controller: %w", err)
		_ = env.Stop()
		return
	}
	for _, rc := range []interface{ SetupWithManager(ctrl.Manager) error }{
		&AgentDefinitionReconciler{Client: mgr.GetClient(), Scheme: mgr.GetScheme()},
		&AgentSkillReconciler{Client: mgr.GetClient(), Scheme: mgr.GetScheme()},
		&AgentPromptReconciler{Client: mgr.GetClient(), Scheme: mgr.GetScheme()},
		&MCPArtifactReconciler{Client: mgr.GetClient(), Scheme: mgr.GetScheme()},
	} {
		if err := rc.SetupWithManager(mgr); err != nil {
			bootErr = fmt.Errorf("supporting controller: %w", err)
			_ = env.Stop()
			return
		}
	}
	sbx, err := NewSandboxRunReconciler("ghcr.io/weftplane/agent-runtime@sha256:"+repeat("a", 64), "http://gateway.weftplane-system.svc:8080")
	if err != nil {
		bootErr = fmt.Errorf("sandbox reconciler: %w", err)
		_ = env.Stop()
		return
	}
	sbx.Client, sbx.Scheme, sbx.Recorder = mgr.GetClient(), mgr.GetScheme(), mgr.GetEventRecorderFor("weftplane-operator")
	if err := sbx.SetupWithManager(mgr); err != nil {
		bootErr = fmt.Errorf("sandbox controller: %w", err)
		_ = env.Stop()
		return
	}

	sharedCtx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- mgr.Start(sharedCtx) }()
	shutdown = func() {
		cancel()
		<-done
		_ = env.Stop()
	}
	shared = mgr.GetClient()
}

func TestMain(m *testing.M) {
	ctrl.SetLogger(zap.New(zap.WriteTo(os.Stderr), zap.UseDevMode(true)))
	code := m.Run()
	if shutdown != nil {
		shutdown()
	}
	if customShutdown != nil {
		customShutdown()
	}
	if kagentShutdown != nil {
		kagentShutdown()
	}
	os.Exit(code)
}

func eventually(t *testing.T, timeout time.Duration, probe func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if probe() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal(msg)
}

func TestEnvtestSkillPinStatus(t *testing.T) {
	c := startEnvtest(t)
	ctx := context.Background()
	mk := func(name string, pinned bool) *agentsv1alpha1.AgentSkill {
		s := &agentsv1alpha1.AgentSkill{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "wp-test", Generation: 1},
			Spec: agentsv1alpha1.AgentSkillSpec{
				Source: agentsv1alpha1.AgentSkillSource{Artifact: &agentsv1alpha1.ArtifactRef{
					Repository: "ghcr.io/weftplane/skills", Digest: pinDigest,
				}},
			},
		}
		if pinned {
			s.Annotations = map[string]string{agentsv1alpha1.AnnDigest: pinDigest}
		}
		return s
	}
	if err := c.Create(ctx, mk("unpinned", false)); err != nil {
		t.Fatal(err)
	}
	if err := c.Create(ctx, mk("pinned", true)); err != nil {
		t.Fatal(err)
	}

	eventually(t, 30*time.Second, func() bool {
		got := &agentsv1alpha1.AgentSkill{}
		if err := c.Get(ctx, client.ObjectKey{Namespace: "wp-test", Name: "unpinned"}, got); err != nil {
			return false
		}
		rc := findCondition(got.Status.Conditions, agentsv1alpha1.ConditionReady)
		return rc != nil && rc.Reason == reconcilekit.ReasonDigestUnpinned
	}, "unpinned skill never reported DigestUnpinned")

	eventually(t, 30*time.Second, func() bool {
		got := &agentsv1alpha1.AgentSkill{}
		if err := c.Get(ctx, client.ObjectKey{Namespace: "wp-test", Name: "pinned"}, got); err != nil {
			return false
		}
		rc := findCondition(got.Status.Conditions, agentsv1alpha1.ConditionReady)
		return rc != nil && rc.Status == metav1.ConditionTrue
	}, "pinned skill never reported Ready")
}

func TestEnvtestReleaseFailsAdapterMissing(t *testing.T) {
	c := startEnvtest(t)
	ctx := context.Background()

	rel := &agentsv1alpha1.AgentRelease{
		ObjectMeta: metav1.ObjectMeta{Name: "r1", Namespace: "wp-test", Generation: 1},
		Spec: agentsv1alpha1.AgentReleaseSpec{
			Artifact: agentsv1alpha1.ArtifactRef{Repository: "ghcr.io/weftplane/agents", Digest: pinDigest},
		},
	}
	rel.Annotations = map[string]string{agentsv1alpha1.AnnDigest: pinDigest}
	if err := c.Create(ctx, rel); err != nil {
		t.Fatal(err)
	}
	eventually(t, 30*time.Second, func() bool {
		got := &agentsv1alpha1.AgentRelease{}
		if err := c.Get(ctx, client.ObjectKey{Namespace: "wp-test", Name: "r1"}, got); err != nil {
			return false
		}
		rc := findCondition(got.Status.Conditions, agentsv1alpha1.ConditionSyncFailed)
		return rc != nil && rc.Reason == reconcilekit.ReasonAdapterMissing
	}, "release never reported AdapterMissing")
}

func TestEnvtestMCPAppliesService(t *testing.T) {
	c := startEnvtest(t)
	ctx := context.Background()

	mcp := &agentsv1alpha1.MCPArtifact{
		ObjectMeta: metav1.ObjectMeta{Name: "weather", Namespace: "wp-test", Generation: 1},
		Spec: agentsv1alpha1.MCPArtifactSpec{
			Transport: "streamable-http",
			Source: agentsv1alpha1.MCPSource{Image: &agentsv1alpha1.MCPImageSource{
				Repository: "ghcr.io/weftplane/mcp-weather", Digest: pinDigest, Port: 8080,
			}},
		},
	}
	mcp.Annotations = map[string]string{agentsv1alpha1.AnnDigest: pinDigest}
	if err := c.Create(ctx, mcp); err != nil {
		t.Fatal(err)
	}
	eventually(t, 30*time.Second, func() bool {
		return c.Get(ctx, client.ObjectKey{Namespace: "wp-test", Name: "weather"}, &corev1.Service{}) == nil
	}, "pinned image MCP never rendered its Service")
	eventually(t, 30*time.Second, func() bool {
		got := &agentsv1alpha1.MCPArtifact{}
		if err := c.Get(ctx, client.ObjectKey{Namespace: "wp-test", Name: "weather"}, got); err != nil {
			return false
		}
		return got.Status.Endpoint == "weather.wp-test.svc:8080"
	}, "endpoint status never set")
	eventually(t, 30*time.Second, func() bool {
		return c.Get(ctx, client.ObjectKey{Namespace: "wp-test", Name: "weather"}, &appsv1.Deployment{}) == nil
	}, "deployment never rendered")
}

// Second control plane for the kagent path: the shared boot registers no
// kagent adapter (its watch would open an informer for an absent CRD), so
// this boot installs the pinned v1.0.1 Agent CRD alongside the chart CRDs
// and runs the controller with the real kagent adapter. A fresh metrics
// registry keeps the two managers out of each other's registries.
var (
	kagentOnce     sync.Once
	kagentShared   client.Client
	kagentAdmin    client.Client
	kagentBootErr  error
	kagentShutdown func()
)

func startKagentEnvtest(t *testing.T) (client.Client, client.Client) {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS not set; run make test-envtest")
	}
	kagentOnce.Do(kagentBoot)
	if kagentBootErr != nil {
		t.Fatal(kagentBootErr)
	}
	return kagentShared, kagentAdmin
}

func kagentBoot() {
	ctrmetrics.Registry = prometheus.NewRegistry()
	env := &envtest.Environment{
		CRDDirectoryPaths: []string{"../../chart/crds", "../../testdata/kagent/v1.0.1"},
	}
	cfg, err := env.Start()
	if err != nil {
		kagentBootErr = fmt.Errorf("envtest start: %w", err)
		return
	}
	s := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(s))
	utilruntime.Must(agentsv1alpha1.AddToScheme(s))

	admin, err := client.New(cfg, client.Options{Scheme: s})
	if err != nil {
		kagentBootErr = fmt.Errorf("admin client: %w", err)
		_ = env.Stop()
		return
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "wp-kagent"}}
	if err := admin.Create(context.Background(), ns); err != nil {
		kagentBootErr = fmt.Errorf("create test namespace: %w", err)
		_ = env.Stop()
		return
	}

	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme: s,
		// Both boots name their controller "agentrelease"; the name registry
		// is process-global, so the second boot skips the duplicate check
		// (its metrics go to a fresh registry, so the collision it guards
		// against cannot happen).
		Controller: config.Controller{SkipNameValidation: ptr.To(true)},
		Metrics:    metricsserver.Options{BindAddress: "0"},
	})
	if err != nil {
		kagentBootErr = fmt.Errorf("manager: %w", err)
		_ = env.Stop()
		return
	}
	ka, err := kagent.New(kagent.Options{HarnessName: "test-harness"})
	if err != nil {
		kagentBootErr = fmt.Errorf("kagent adapter: %w", err)
		_ = env.Stop()
		return
	}
	if err := (&AgentReleaseReconciler{
		Client:   mgr.GetClient(),
		Scheme:   mgr.GetScheme(),
		Registry: adapter.NewRegistry(ka),
	}).SetupWithManager(mgr); err != nil {
		kagentBootErr = fmt.Errorf("release controller: %w", err)
		_ = env.Stop()
		return
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	kagentShutdown = func() {
		cancel()
		<-done
		_ = env.Stop()
	}
	kagentShared = mgr.GetClient()
	kagentAdmin = admin
}

// TestKagentStatusAggregation drives the full kagent loop against the pinned
// CRD: release → Agent child → controller-style Agent status write → watch
// re-trigger → release Ready. The kagent path renders no Service, so the
// contract on the endpoint is its absence.
func TestKagentStatusAggregation(t *testing.T) {
	k, admin := startKagentEnvtest(t)
	ctx := context.Background()
	ns := "wp-kagent"

	def := &agentsv1alpha1.AgentDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "kdef", Namespace: ns},
		Spec: agentsv1alpha1.AgentDefinitionSpec{
			ModelProfile: agentsv1alpha1.ModelProfile{
				Provider: "OpenAI", Model: "m1",
				APIKeySecretRef: &agentsv1alpha1.SecretKeyRef{Name: "kdef-key", Key: "key"},
			},
			Instructions: agentsv1alpha1.Instructions{Inline: ptr.To("Be helpful.")},
		},
	}
	if err := k.Create(ctx, def); err != nil {
		t.Fatal(err)
	}
	rel := &agentsv1alpha1.AgentRelease{
		ObjectMeta: metav1.ObjectMeta{
			Name: "kr1", Namespace: ns, UID: "uid-kr1", Generation: 1,
			Annotations: map[string]string{agentsv1alpha1.AnnDigest: pinDigest},
		},
		Spec: agentsv1alpha1.AgentReleaseSpec{
			Artifact:      agentsv1alpha1.ArtifactRef{Repository: "ghcr.io/weftplane/bundles", Digest: pinDigest},
			DefinitionRef: &agentsv1alpha1.LocalObjectRef{Name: "kdef"},
			Runtime:       agentsv1alpha1.RuntimeSpec{Adapter: "kagent"},
		},
	}
	if err := k.Create(ctx, rel); err != nil {
		t.Fatal(err)
	}

	agentKey := types.NamespacedName{Namespace: ns, Name: "wp-kr1"}
	agent := &unstructured.Unstructured{}
	agent.SetGroupVersionKind(schema.GroupVersionKind{Group: "api.kagent.dev", Version: "v1alpha3", Kind: "Agent"})
	eventually(t, 30*time.Second, func() bool {
		return k.Get(ctx, agentKey, agent) == nil
	}, "kagent Agent child never rendered")

	// Simulate the kagent controller's post-compile status write: Ready=True
	// for the current generation. Written via the admin client so the cached
	// copy is not served stale for the mutation.
	live := agent.DeepCopy()
	if err := admin.Get(ctx, agentKey, live); err != nil {
		t.Fatal(err)
	}
	err := unstructured.SetNestedSlice(live.Object, []interface{}{
		map[string]interface{}{
			"type":               "Ready",
			"status":             "True",
			"observedGeneration": int64(1),
			"reason":             "Compiled",
			"message":            "agent compiled",
			"lastTransitionTime": time.Now().UTC().Format(time.RFC3339),
		},
	}, "status", "conditions")
	if err != nil {
		t.Fatal(err)
	}
	if err := admin.Status().Update(ctx, live); err != nil {
		t.Fatal(err)
	}

	relKey := types.NamespacedName{Namespace: ns, Name: "kr1"}
	eventually(t, 30*time.Second, func() bool {
		rc := findCond(t, k, relKey, agentsv1alpha1.ConditionReady)
		return rc != nil && rc.Status == metav1.ConditionTrue && rc.Reason == "ChildrenHealthy"
	}, "release Ready never reflected the kagent Agent status")

	// The kagent path renders no Service: the endpoint contract is its absence.
	relNow := &agentsv1alpha1.AgentRelease{}
	if err := k.Get(ctx, relKey, relNow); err != nil {
		t.Fatal(err)
	}
	if relNow.Status.Endpoint != "" {
		t.Errorf("Endpoint = %q, want empty (kagent path renders no Service)", relNow.Status.Endpoint)
	}
	if pc := findCond(t, k, relKey, agentsv1alpha1.ConditionPlaced); pc == nil || pc.Status != metav1.ConditionTrue {
		t.Errorf("Placed = %+v, want True (Agent workload observed)", pc)
	}
}

// Gate contract tests (§4.11): Gate's controller owns the decision-id
// annotation and the PolicyCompliant/Verified conditions; the Operator only
// mirrors the annotation into status and never writes those conditions. Both
// tests use the shared boot's empty registry, so the release takes the
// fail-closed AdapterMissing path — enough to drive a status write.

// gateStubWrite simulates Gate's controller post-admission: the decision-id
// annotation on the main resource and PolicyCompliant/Verified conditions on
// the status subresource, both under the weftplane-gate field manager. Both
// writes retry on conflict — the operator reconciles concurrently and bumps
// the resourceVersion, exactly as a real Gate controller would face.
func gateStubWrite(t *testing.T, c client.Client, key types.NamespacedName, decisionID string) {
	t.Helper()
	ctx := context.Background()
	if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		rel := &agentsv1alpha1.AgentRelease{}
		if err := c.Get(ctx, key, rel); err != nil {
			return err
		}
		if rel.Annotations == nil {
			rel.Annotations = map[string]string{}
		}
		rel.Annotations[agentsv1alpha1.AnnDecisionID] = decisionID
		return c.Update(ctx, rel, &client.UpdateOptions{FieldManager: "weftplane-gate"})
	}); err != nil {
		t.Fatal(err)
	}
	if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		rel := &agentsv1alpha1.AgentRelease{}
		if err := c.Get(ctx, key, rel); err != nil {
			return err
		}
		rel.Status.Conditions = append(rel.Status.Conditions,
			metav1.Condition{Type: agentsv1alpha1.ConditionPolicyCompliant, Status: metav1.ConditionTrue,
				Reason: "Allowed", ObservedGeneration: rel.Generation, LastTransitionTime: metav1.Now()},
			metav1.Condition{Type: agentsv1alpha1.ConditionVerified, Status: metav1.ConditionTrue,
				Reason: "Verified", ObservedGeneration: rel.Generation, LastTransitionTime: metav1.Now()},
		)
		return c.Status().Update(ctx, rel, &client.SubResourceUpdateOptions{UpdateOptions: client.UpdateOptions{FieldManager: "weftplane-gate"}})
	}); err != nil {
		t.Fatal(err)
	}
}

// condOf is a pure condition lookup — unlike findCond it never Fatals, so it
// is safe inside eventually probes where a cache-lag Get error means "not
// yet", not "never".
func condOf(rel *agentsv1alpha1.AgentRelease, condType string) *metav1.Condition {
	for i := range rel.Status.Conditions {
		if rel.Status.Conditions[i].Type == condType {
			return &rel.Status.Conditions[i]
		}
	}
	return nil
}

func TestGateWritesPreservedAcrossReconcile(t *testing.T) {
	c := startEnvtest(t)
	ctx := context.Background()

	rel := &agentsv1alpha1.AgentRelease{
		ObjectMeta: metav1.ObjectMeta{
			Name: "g1", Namespace: "wp-test", UID: "uid-g1", Generation: 1,
			Annotations: map[string]string{agentsv1alpha1.AnnDigest: pinDigest},
		},
		Spec: agentsv1alpha1.AgentReleaseSpec{
			Artifact:      agentsv1alpha1.ArtifactRef{Repository: "ghcr.io/weftplane/bundles", Digest: pinDigest},
			DefinitionRef: &agentsv1alpha1.LocalObjectRef{Name: "helper"},
			Runtime:       agentsv1alpha1.RuntimeSpec{Adapter: "custom-agent"},
		},
	}
	if err := c.Create(ctx, rel); err != nil {
		t.Fatal(err)
	}

	// Wait for a first operator status write before the stub lands, so the
	// subsequent flip proves a post-gate reconcile actually ran.
	key := types.NamespacedName{Namespace: "wp-test", Name: "g1"}
	eventually(t, 30*time.Second, func() bool {
		relNow := &agentsv1alpha1.AgentRelease{}
		if err := c.Get(ctx, key, relNow); err != nil {
			return false
		}
		sc := condOf(relNow, agentsv1alpha1.ConditionSyncFailed)
		return sc != nil && sc.Reason == "AdapterMissing"
	}, "operator never recorded the AdapterMissing failure")

	gateStubWrite(t, c, key, "gate-dec-1234")

	// Steady state: the operator re-reconciles (policy now passes), fails
	// closed again on the missing adapter, and the gate's conditions and the
	// mirrored decision survive. A transient cache-lag window can drop them
	// for one write; the contract is that they are never permanently erased.
	eventually(t, 30*time.Second, func() bool {
		relNow := &agentsv1alpha1.AgentRelease{}
		if err := c.Get(ctx, key, relNow); err != nil {
			return false
		}
		sc := condOf(relNow, agentsv1alpha1.ConditionSyncFailed)
		pc := condOf(relNow, agentsv1alpha1.ConditionPolicyCompliant)
		vc := condOf(relNow, agentsv1alpha1.ConditionVerified)
		return sc != nil && sc.Reason == "AdapterMissing" &&
			pc != nil && pc.Status == metav1.ConditionTrue &&
			vc != nil && vc.Status == metav1.ConditionTrue &&
			relNow.Status.DecisionID == "gate-dec-1234"
	}, "gate-written conditions or mirrored decisionId did not survive operator reconciles")
}

func TestOperatorNeverSetsGateConditions(t *testing.T) {
	c := startEnvtest(t)
	ctx := context.Background()

	rel := &agentsv1alpha1.AgentRelease{
		ObjectMeta: metav1.ObjectMeta{
			Name: "g2", Namespace: "wp-test", UID: "uid-g2", Generation: 1,
			Annotations: map[string]string{agentsv1alpha1.AnnDigest: pinDigest},
		},
		Spec: agentsv1alpha1.AgentReleaseSpec{
			Artifact:      agentsv1alpha1.ArtifactRef{Repository: "ghcr.io/weftplane/bundles", Digest: pinDigest},
			DefinitionRef: &agentsv1alpha1.LocalObjectRef{Name: "helper"},
			Runtime:       agentsv1alpha1.RuntimeSpec{Adapter: "custom-agent"},
		},
	}
	if err := c.Create(ctx, rel); err != nil {
		t.Fatal(err)
	}

	// No gate artifacts anywhere: the operator reaches its own failure path
	// (AdapterMissing) without ever producing a gate-owned condition or a
	// decision id.
	key := types.NamespacedName{Namespace: "wp-test", Name: "g2"}
	eventually(t, 30*time.Second, func() bool {
		relNow := &agentsv1alpha1.AgentRelease{}
		if err := c.Get(ctx, key, relNow); err != nil {
			return false
		}
		sc := condOf(relNow, agentsv1alpha1.ConditionSyncFailed)
		return sc != nil && sc.Reason == "AdapterMissing"
	}, "operator never recorded the AdapterMissing failure")

	relNow := &agentsv1alpha1.AgentRelease{}
	if err := c.Get(ctx, key, relNow); err != nil {
		t.Fatal(err)
	}
	if relNow.Status.DecisionID != "" {
		t.Errorf("DecisionID = %q, want empty (operator never sets a gate decision)", relNow.Status.DecisionID)
	}
	for _, cond := range relNow.Status.Conditions {
		if cond.Type == agentsv1alpha1.ConditionPolicyCompliant || cond.Type == agentsv1alpha1.ConditionVerified {
			t.Errorf("operator wrote gate-owned condition %q", cond.Type)
		}
	}
}

// Third control plane: custom-agent rendering for the lifecycle tests
// (§6.2 scale, §6.3 rollback coexistence, §6.5/§8 queue stall, restart
// persistence). Unlike the empty-registry shared boot, this one registers the
// custom-agent adapter so releases render real Deployments. The manager is
// restartable on the same control plane: TestRestartPreservesReleaseStatus
// (keep it LAST in this file — it stops the manager and swaps in a fresh
// one).
var (
	customOnce     sync.Once
	customShared   client.Client
	customBootErr  error
	customStopMgr  func()
	customShutdown func()
	customCfg      *rest.Config
	customEnv      *envtest.Environment
)

func startCustomEnvtest(t *testing.T) client.Client {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS not set; run make test-envtest")
	}
	customOnce.Do(customBoot)
	if customBootErr != nil {
		t.Fatal(customBootErr)
	}
	return customShared
}

// customRelease is a renderable release fixture against the custom control
// plane's shared good-def definition.
func customRelease(name string) *agentsv1alpha1.AgentRelease {
	return &agentsv1alpha1.AgentRelease{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: "wp-custom", Generation: 1,
			Annotations: map[string]string{agentsv1alpha1.AnnDigest: pinDigest},
		},
		Spec: agentsv1alpha1.AgentReleaseSpec{
			Artifact:      agentsv1alpha1.ArtifactRef{Repository: "ghcr.io/weftplane/agents", Digest: pinDigest},
			DefinitionRef: &agentsv1alpha1.LocalObjectRef{Name: "good-def"},
			Runtime:       agentsv1alpha1.RuntimeSpec{Adapter: "custom-agent"},
		},
	}
}

func customBoot() {
	customEnv = &envtest.Environment{CRDDirectoryPaths: []string{"../../chart/crds"}}
	cfg, err := customEnv.Start()
	if err != nil {
		customBootErr = fmt.Errorf("envtest start: %w", err)
		return
	}
	customCfg = cfg
	s := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(s))
	utilruntime.Must(agentsv1alpha1.AddToScheme(s))

	admin, err := client.New(cfg, client.Options{Scheme: s})
	if err != nil {
		customBootErr = fmt.Errorf("admin client: %w", err)
		_ = customEnv.Stop()
		return
	}
	if err := admin.Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "wp-custom"}}); err != nil {
		customBootErr = fmt.Errorf("create test namespace: %w", err)
		_ = customEnv.Stop()
		return
	}
	if err := admin.Create(context.Background(), &agentsv1alpha1.AgentDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "good-def", Namespace: "wp-custom"},
		Spec: agentsv1alpha1.AgentDefinitionSpec{
			ModelProfile: agentsv1alpha1.ModelProfile{Provider: "Gateway", Model: "m1"},
			Instructions: agentsv1alpha1.Instructions{Inline: ptr.To("Be helpful.")},
		},
	}); err != nil {
		customBootErr = fmt.Errorf("create shared definition: %w", err)
		_ = customEnv.Stop()
		return
	}

	c, err := customStartManager()
	if err != nil {
		customBootErr = err
		_ = customEnv.Stop()
		return
	}
	customShared = c
	customShutdown = func() {
		if customStopMgr != nil {
			customStopMgr()
		}
		_ = customEnv.Stop()
	}
}

// customStartManager runs one manager against the custom control plane.
// Every manager gets a fresh metrics registry and skips the process-global
// controller-name check (the shared boot's controller is still registered).
func customStartManager() (client.Client, error) {
	ctrmetrics.Registry = prometheus.NewRegistry()
	s := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(s))
	utilruntime.Must(agentsv1alpha1.AddToScheme(s))

	mgr, err := ctrl.NewManager(customCfg, ctrl.Options{
		Scheme:     s,
		Controller: config.Controller{SkipNameValidation: ptr.To(true)},
		Metrics:    metricsserver.Options{BindAddress: "0"},
	})
	if err != nil {
		return nil, fmt.Errorf("manager: %w", err)
	}
	ca, err := customagent.New(customagent.Options{
		PullerImage:     "ghcr.io/weftplane/puller@" + pinDigest,
		RuntimeImage:    "ghcr.io/weftplane/runtime@" + pinDigest,
		GatewayEndpoint: "http://gateway.weftplane-system.svc:8080/v1",
	})
	if err != nil {
		return nil, fmt.Errorf("custom-agent adapter: %w", err)
	}
	if err := (&AgentReleaseReconciler{
		Client:   mgr.GetClient(),
		Scheme:   mgr.GetScheme(),
		Registry: adapter.NewRegistry(ca),
	}).SetupWithManager(mgr); err != nil {
		return nil, fmt.Errorf("release controller: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	if !mgr.GetCache().WaitForCacheSync(ctx) {
		cancel()
		<-done
		return nil, fmt.Errorf("custom manager cache sync failed")
	}
	customStopMgr = func() {
		cancel()
		<-done
	}
	return mgr.GetClient(), nil
}

// TestScaleConvergesInPlace covers §6.2: a scale PATCH re-renders the same
// child in place — the Deployment name never changes and the release reaches
// Ready on the new shape.
func TestScaleConvergesInPlace(t *testing.T) {
	c := startCustomEnvtest(t)
	ctx := context.Background()
	if err := c.Create(ctx, customRelease("sc1")); err != nil {
		t.Fatal(err)
	}

	depKey := types.NamespacedName{Namespace: "wp-custom", Name: "wp-sc1"}
	eventually(t, 60*time.Second, func() bool {
		dep := &appsv1.Deployment{}
		if err := c.Get(ctx, depKey, dep); err != nil {
			return false
		}
		return dep.Spec.Replicas != nil && *dep.Spec.Replicas == 1
	}, "wp-sc1 never rendered with the default replica count")

	live := &agentsv1alpha1.AgentRelease{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: "wp-custom", Name: "sc1"}, live); err != nil {
		t.Fatal(err)
	}
	before := live.DeepCopy()
	live.Spec.Runtime.Replicas = ptr.To(int32(3))
	if err := c.Patch(ctx, live, client.MergeFrom(before)); err != nil {
		t.Fatal(err)
	}

	eventually(t, 60*time.Second, func() bool {
		dep := &appsv1.Deployment{}
		if err := c.Get(ctx, depKey, dep); err != nil {
			return false
		}
		return dep.Spec.Replicas != nil && *dep.Spec.Replicas == 3
	}, "wp-sc1 never converged to the patched replica count")

	// envtest has no Deployment controller, so the workload can never report
	// Available; the release contract here is synced-and-placed, not Ready.
	eventually(t, 30*time.Second, func() bool {
		relNow := &agentsv1alpha1.AgentRelease{}
		if err := c.Get(ctx, types.NamespacedName{Namespace: "wp-custom", Name: "sc1"}, relNow); err != nil {
			return false
		}
		sc := condOf(relNow, agentsv1alpha1.ConditionSyncFailed)
		pc := condOf(relNow, agentsv1alpha1.ConditionPlaced)
		return sc != nil && sc.Status == metav1.ConditionFalse &&
			pc != nil && pc.Status == metav1.ConditionTrue
	}, "release never synced-and-placed after the scale PATCH")
}

// TestRollbackChildrenCoexistAndDrain covers §6.3: two releases hold their
// own wp-<release>-* children simultaneously; deleting one drains only its
// children and the survivor is untouched.
func TestRollbackChildrenCoexistAndDrain(t *testing.T) {
	c := startCustomEnvtest(t)
	ctx := context.Background()
	if err := c.Create(ctx, customRelease("rb-a")); err != nil {
		t.Fatal(err)
	}
	if err := c.Create(ctx, customRelease("rb-b")); err != nil {
		t.Fatal(err)
	}

	aKey := types.NamespacedName{Namespace: "wp-custom", Name: "wp-rb-a"}
	bKey := types.NamespacedName{Namespace: "wp-custom", Name: "wp-rb-b"}
	eventually(t, 60*time.Second, func() bool {
		return c.Get(ctx, aKey, &appsv1.Deployment{}) == nil &&
			c.Get(ctx, bKey, &appsv1.Deployment{}) == nil
	}, "rollback children never coexisted (wp-rb-a and wp-rb-b)")

	if err := c.Delete(ctx, &agentsv1alpha1.AgentRelease{ObjectMeta: metav1.ObjectMeta{Name: "rb-a", Namespace: "wp-custom"}}); err != nil {
		t.Fatal(err)
	}
	eventually(t, 60*time.Second, func() bool {
		aRel := &agentsv1alpha1.AgentRelease{}
		if err := c.Get(ctx, types.NamespacedName{Namespace: "wp-custom", Name: "rb-a"}, aRel); err == nil {
			return false // finalizer still draining
		}
		return c.Get(ctx, aKey, &appsv1.Deployment{}) != nil &&
			c.Get(ctx, bKey, &appsv1.Deployment{}) == nil
	}, "rb-a drain did not complete or rb-b lost its workload")
}

// TestQueueStallPoisonedReleaseDoesNotBlockGoodOnes covers §6.5/§8: one
// poisoned release (its definition never exists) retries with backoff while
// 99 good releases in the same namespace all converge.
func TestQueueStallPoisonedReleaseDoesNotBlockGoodOnes(t *testing.T) {
	c := startCustomEnvtest(t)
	ctx := context.Background()

	poisoned := customRelease("stall-00")
	poisoned.Spec.DefinitionRef.Name = "missing-def"
	if err := c.Create(ctx, poisoned); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 99; i++ {
		if err := c.Create(ctx, customRelease(fmt.Sprintf("stall-%02d", i))); err != nil {
			t.Fatal(err)
		}
	}

	eventually(t, 90*time.Second, func() bool {
		deps := &appsv1.DeploymentList{}
		if err := c.List(ctx, deps, client.InNamespace("wp-custom")); err != nil {
			return false
		}
		got := 0
		for _, dep := range deps.Items {
			if strings.HasPrefix(dep.Name, "wp-stall-") && dep.Name != "wp-stall-00" {
				got++
			}
		}
		return got == 99
	}, "the 99 good releases never converged while one poisoned release stalled")

	poisonedNow := &agentsv1alpha1.AgentRelease{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: "wp-custom", Name: "stall-00"}, poisonedNow); err != nil {
		t.Fatal(err)
	}
	sc := condOf(poisonedNow, agentsv1alpha1.ConditionSyncFailed)
	if sc == nil || sc.Status != metav1.ConditionTrue {
		t.Errorf("poisoned release SyncFailed = %+v, want True", sc)
	}
}

// TestRestartPreservesReleaseStatus covers restart persistence (§6.5): the
// post-restart reconcile must not regress persisted status. The fleet-revision
// annotation is stripped before the restart, so the surviving
// AppliedFleetRevision can only come from the status subresource. Keep this
// test LAST in the file — it replaces the custom boot's manager.
func TestRestartPreservesReleaseStatus(t *testing.T) {
	c := startCustomEnvtest(t)
	ctx := context.Background()

	rel := customRelease("rs1")
	rel.Annotations[agentsv1alpha1.AnnFleetRevision] = "7"
	if err := c.Create(ctx, rel); err != nil {
		t.Fatal(err)
	}

	relKey := types.NamespacedName{Namespace: "wp-custom", Name: "rs1"}
	eventually(t, 60*time.Second, func() bool {
		relNow := &agentsv1alpha1.AgentRelease{}
		if err := c.Get(ctx, relKey, relNow); err != nil {
			return false
		}
		return relNow.Status.AppliedFleetRevision == 7 &&
			c.Get(ctx, types.NamespacedName{Namespace: "wp-custom", Name: "wp-rs1"}, &appsv1.Deployment{}) == nil
	}, "rs1 never converged with its fleet revision applied")

	live := &agentsv1alpha1.AgentRelease{}
	if err := c.Get(ctx, relKey, live); err != nil {
		t.Fatal(err)
	}
	before := live.DeepCopy()
	delete(live.Annotations, agentsv1alpha1.AnnFleetRevision)
	if err := c.Patch(ctx, live, client.MergeFrom(before)); err != nil {
		t.Fatal(err)
	}

	customStopMgr()
	nc, err := customStartManager()
	if err != nil {
		t.Fatal(err)
	}

	eventually(t, 60*time.Second, func() bool {
		relNow := &agentsv1alpha1.AgentRelease{}
		if err := nc.Get(ctx, relKey, relNow); err != nil {
			return false
		}
		sc := condOf(relNow, agentsv1alpha1.ConditionSyncFailed)
		return relNow.Status.AppliedFleetRevision == 7 &&
			relNow.Status.Revision == 1 &&
			sc != nil && sc.Status == metav1.ConditionFalse && sc.Reason == "Reconciled"
	}, "post-restart reconcile lost or regressed persisted release status")
}

// bootNamespacedEnv starts a dedicated control plane whose ONLY reconciler
// runs behind a namespaced cache, so both assertions attribute to
// that manager alone (the shared and custom control planes run cluster-scoped
// managers that would race the observation).
func bootNamespacedEnv(t *testing.T) (scoped client.Client, direct client.Client) {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS not set; run make test-envtest")
	}
	env := &envtest.Environment{CRDDirectoryPaths: []string{"../../chart/crds"}}
	cfg, err := env.Start()
	if err != nil {
		t.Fatalf("envtest start: %v", err)
	}
	t.Cleanup(func() { _ = env.Stop() })

	s := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(s))
	utilruntime.Must(agentsv1alpha1.AddToScheme(s))

	admin, err := client.New(cfg, client.Options{Scheme: s})
	if err != nil {
		t.Fatalf("admin client: %v", err)
	}
	for _, ns := range []string{"wp-ns-managed", "wp-ns-unmanaged"} {
		if err := admin.Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}); err != nil {
			t.Fatalf("create namespace %s: %v", ns, err)
		}
	}

	ctrmetrics.Registry = prometheus.NewRegistry()
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:     s,
		Controller: config.Controller{SkipNameValidation: ptr.To(true)},
		Metrics:    metricsserver.Options{BindAddress: "0"},
		Cache:      cache.Options{DefaultNamespaces: map[string]cache.Config{"wp-ns-managed": {}}},
	})
	if err != nil {
		t.Fatalf("namespaced manager: %v", err)
	}
	if err := (&AgentDefinitionReconciler{Client: mgr.GetClient(), Scheme: mgr.GetScheme()}).SetupWithManager(mgr); err != nil {
		t.Fatalf("definition controller: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	if !mgr.GetCache().WaitForCacheSync(ctx) {
		t.Fatal("namespaced manager cache sync failed")
	}
	direct, err = client.New(cfg, client.Options{Scheme: s})
	if err != nil {
		t.Fatalf("direct client: %v", err)
	}
	return mgr.GetClient(), direct
}

// TestNamespacedCacheReconcilesOnlyManagedNamespaces proves the namespace-scoped behavior
// end-to-end: with --watch-namespaces scoping the cache, a definition in a
// managed namespace is reconciled (status written by the namespaced manager),
// while objects in unmanaged namespaces are invisible to the scoped cache and
// never reconciled.
func TestNamespacedCacheReconcilesOnlyManagedNamespaces(t *testing.T) {
	nc, dc := bootNamespacedEnv(t)
	ctx := context.Background()
	spec := agentsv1alpha1.AgentDefinitionSpec{
		ModelProfile: agentsv1alpha1.ModelProfile{Provider: "Gateway", Model: "m1"},
		Instructions: agentsv1alpha1.Instructions{Inline: ptr.To("Be helpful.")},
	}
	for name, ns := range map[string]string{"ns-def": "wp-ns-managed", "unmanaged-def": "wp-ns-unmanaged"} {
		if err := dc.Create(ctx, &agentsv1alpha1.AgentDefinition{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec:       spec,
		}); err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
	}

	managedKey := types.NamespacedName{Namespace: "wp-ns-managed", Name: "ns-def"}
	eventually(t, 60*time.Second, func() bool {
		d := &agentsv1alpha1.AgentDefinition{}
		if err := nc.Get(ctx, managedKey, d); err != nil {
			return false
		}
		return d.Status.StatusCommon.ObservedGeneration == 1
	}, "the namespaced manager never reconciled the managed-namespace definition")

	// Unmanaged namespace: the scoped cache must not surface it (a cluster
	// cache would), and no reconcile may ever write its status.
	unmanagedKey := types.NamespacedName{Namespace: "wp-ns-unmanaged", Name: "unmanaged-def"}
	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		d := &agentsv1alpha1.AgentDefinition{}
		if err := nc.Get(ctx, unmanagedKey, d); err == nil {
			t.Fatal("the scoped cache returned an object from an unmanaged namespace")
		}
		d = &agentsv1alpha1.AgentDefinition{}
		if err := dc.Get(ctx, unmanagedKey, d); err != nil {
			t.Fatalf("direct read of the unmanaged definition: %v", err)
		}
		if d.Status.StatusCommon.ObservedGeneration != 0 {
			t.Fatalf("unmanaged-namespace definition was reconciled: %+v", d.Status)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// F-3 regression: an oversized decision-id annotation must not wedge status
// writes — under real apiserver validation the reconcile still records its
// failure condition and the oversized value is never mirrored.
func TestOversizedDecisionIDDoesNotWedgeStatus(t *testing.T) {
	c := startEnvtest(t)
	ctx := context.Background()

	rel := &agentsv1alpha1.AgentRelease{
		ObjectMeta: metav1.ObjectMeta{
			Name: "g3", Namespace: "wp-test", UID: "uid-g3", Generation: 1,
			Annotations: map[string]string{
				agentsv1alpha1.AnnDigest:     pinDigest,
				agentsv1alpha1.AnnDecisionID: strings.Repeat("d", 256),
			},
		},
		Spec: agentsv1alpha1.AgentReleaseSpec{
			Artifact:      agentsv1alpha1.ArtifactRef{Repository: "ghcr.io/weftplane/bundles", Digest: pinDigest},
			DefinitionRef: &agentsv1alpha1.LocalObjectRef{Name: "helper"},
			Runtime:       agentsv1alpha1.RuntimeSpec{Adapter: "custom-agent"},
		},
	}
	if err := c.Create(ctx, rel); err != nil {
		t.Fatal(err)
	}

	key := types.NamespacedName{Namespace: "wp-test", Name: "g3"}
	eventually(t, 30*time.Second, func() bool {
		relNow := &agentsv1alpha1.AgentRelease{}
		if err := c.Get(ctx, key, relNow); err != nil {
			return false
		}
		sc := condOf(relNow, agentsv1alpha1.ConditionSyncFailed)
		return sc != nil && sc.Reason == "AdapterMissing" && relNow.Status.DecisionID == ""
	}, "oversized decision-id annotation wedged status writes")
}

// sandboxEnvtestRun builds a valid SandboxRun CR for the envtest lane. The
// digest is over the canonical JSON form (validateSandboxSpec contract).
func sandboxEnvtestRun(runID, ttl string) *agentsv1alpha1.SandboxRun {
	def := []byte(`{"modelProfile":{"provider":"Gateway","model":"claude-haiku-5-5"},"instructions":{"inline":"envtest run"}}`)
	return &agentsv1alpha1.SandboxRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:        SandboxCRPrefix + runID,
			Namespace:   SandboxCRNamespace,
			Annotations: map[string]string{agentsv1alpha1.AnnSandbox: "true"},
		},
		Spec: agentsv1alpha1.SandboxRunSpec{
			Workspace:        "envtest",
			DefinitionDigest: "sha256:" + hexSha(mustCanonical(def)),
			Definition:       runtime.RawExtension{Raw: def},
			TTL:              ttl,
			Resources:        agentsv1alpha1.SandboxResource{CPU: "1", Memory: "1Gi", Pods: 5},
			Budget:           &agentsv1alpha1.SandboxBudget{TokenCap: 1000, CostCapMicros: 2000},
			GatewayLease:     agentsv1alpha1.SandboxGatewayLease{SecretName: "wp-sbx-" + runID + "-lease"},
			EgressProfile:    SandboxEgressGatewayLens,
			Redaction:        agentsv1alpha1.SandboxRedaction{Ruleset: 1},
			Telemetry:        agentsv1alpha1.SandboxTelemetry{Ingest: true},
		},
	}
}

func hexSha(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func mustCanonical(def []byte) []byte {
	canon, err := canonicalSandboxDefinition(def)
	if err != nil {
		panic(err)
	}
	return canon
}

func sbxCond(cr *agentsv1alpha1.SandboxRun, condType string) *metav1.Condition {
	for i := range cr.Status.Conditions {
		if cr.Status.Conditions[i].Type == condType {
			return &cr.Status.Conditions[i]
		}
	}
	return nil
}

func TestEnvtestSandboxProvisions(t *testing.T) {
	c := startEnvtest(t)
	ctx := context.Background()

	if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: SandboxCRNamespace}}); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatal(err)
	}
	runID := "envtesta"
	for _, s := range []*corev1.Secret{
		{ObjectMeta: metav1.ObjectMeta{Name: "wp-sbx-" + runID + "-lease", Namespace: SandboxCRNamespace}, Type: corev1.SecretTypeOpaque, Data: map[string][]byte{"token": []byte("lease-token")}},
		{ObjectMeta: metav1.ObjectMeta{Name: sandboxIngestSecretName(runID), Namespace: SandboxCRNamespace}, Type: corev1.SecretTypeOpaque, Data: map[string][]byte{"token": []byte("ingest-token")}},
	} {
		if err := c.Create(ctx, s); err != nil && !apierrors.IsAlreadyExists(err) {
			t.Fatal(err)
		}
	}
	if err := c.Create(ctx, sandboxEnvtestRun(runID, "8h")); err != nil {
		t.Fatal(err)
	}
	nsName := sandboxNamespaceName(runID)
	unit := SandboxCRPrefix + runID

	eventually(t, 30*time.Second, func() bool {
		cr := &agentsv1alpha1.SandboxRun{}
		if c.Get(ctx, types.NamespacedName{Namespace: SandboxCRNamespace, Name: SandboxCRPrefix + runID}, cr) != nil {
			return false
		}
		return cr.Status.ProvisionedAt != nil && cr.Status.ExpiresAt != nil && cr.Status.Namespace == nsName
	}, "sandbox never provisioned")

	var ns corev1.Namespace
	if err := c.Get(ctx, types.NamespacedName{Name: nsName}, &ns); err != nil {
		t.Fatalf("sandbox namespace missing: %v", err)
	}
	if ns.Labels[SandboxLabelSandbox] != "true" || ns.Labels[SandboxLabelRunID] != runID {
		t.Fatalf("namespace labels: %v", ns.Labels)
	}

	dep := &appsv1.Deployment{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: nsName, Name: unit}, dep); err != nil {
		t.Fatalf("agent deployment missing: %v", err)
	}
	if dep.Spec.Template.Spec.AutomountServiceAccountToken == nil || *dep.Spec.Template.Spec.AutomountServiceAccountToken {
		t.Fatalf("automountServiceAccountToken must be false (§5.3)")
	}
	if got := c.Get(ctx, types.NamespacedName{Namespace: nsName, Name: "egress-allowlist"}, &networkingv1.NetworkPolicy{}); got != nil {
		t.Fatalf("network policy missing: %v", got)
	}
	if got := c.Get(ctx, types.NamespacedName{Namespace: nsName, Name: "quota"}, &corev1.ResourceQuota{}); got != nil {
		t.Fatalf("quota missing: %v", got)
	}
	for _, secret := range []string{"wp-sbx-" + runID + "-lease", sandboxIngestSecretName(runID)} {
		if got := c.Get(ctx, types.NamespacedName{Namespace: nsName, Name: secret}, &corev1.Secret{}); got != nil {
			t.Fatalf("secret copy %s missing: %v", secret, got)
		}
	}
	cr := &agentsv1alpha1.SandboxRun{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: SandboxCRNamespace, Name: SandboxCRPrefix + runID}, cr); err != nil {
		t.Fatal(err)
	}
	if cr.Status.AppliedBudget == nil || cr.Status.AppliedBudget.TokenCap != 1000 || cr.Status.AppliedBudget.CostCapMicros != 2000 {
		t.Fatalf("appliedBudget not stamped: %+v", cr.Status.AppliedBudget)
	}
	if sbxCond(cr, agentsv1alpha1.ConditionProvisioned) == nil {
		t.Fatalf("Provisioned condition missing")
	}
}

func TestEnvtestSandboxTTLReaps(t *testing.T) {
	c := startEnvtest(t)
	ctx := context.Background()

	if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: SandboxCRNamespace}}); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatal(err)
	}
	runID := "envtestb"
	if err := c.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "wp-sbx-" + runID + "-lease", Namespace: SandboxCRNamespace},
		Type:       corev1.SecretTypeOpaque, Data: map[string][]byte{"token": []byte("lease-token")},
	}); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatal(err)
	}
	cr := sandboxEnvtestRun(runID, "1s")
	cr.Spec.EgressProfile = SandboxEgressGateway
	cr.Spec.Telemetry = agentsv1alpha1.SandboxTelemetry{Ingest: false}
	if err := c.Create(ctx, cr); err != nil {
		t.Fatal(err)
	}
	nsName := sandboxNamespaceName(runID)

	eventually(t, 30*time.Second, func() bool {
		return c.Get(ctx, types.NamespacedName{Name: nsName}, &corev1.Namespace{}) == nil
	}, "sandbox namespace never provisioned")
	// envtest runs no namespace controller: finish namespace deletes by
	// clearing the kubernetes spec finalizer, exactly as the real one would.
	go func() {
		for {
			var nss corev1.NamespaceList
			if err := c.List(ctx, &nss, client.MatchingLabels{SandboxLabelSandbox: "true"}); err == nil {
				for i := range nss.Items {
					if nss.Items[i].DeletionTimestamp.IsZero() {
						continue
					}
					done := nss.Items[i].DeepCopy()
					done.Spec.Finalizers = nil
					_ = c.SubResource("finalize").Update(ctx, done)
				}
			}
			time.Sleep(200 * time.Millisecond)
		}
	}()
	// The wall-clock deadline reaps both the namespace and the CR.
	eventually(t, 60*time.Second, func() bool {
		return apierrors.IsNotFound(c.Get(ctx, types.NamespacedName{Name: nsName}, &corev1.Namespace{}))
	}, "sandbox namespace survived its TTL")
	eventually(t, 30*time.Second, func() bool {
		return apierrors.IsNotFound(c.Get(ctx, types.NamespacedName{Namespace: SandboxCRNamespace, Name: SandboxCRPrefix + runID}, &agentsv1alpha1.SandboxRun{}))
	}, "SandboxRun CR survived its TTL (finalizer never released)")
}
