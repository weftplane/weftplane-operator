package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"

	agentsv1alpha1 "github.com/weftplane/weftplane-operator/api/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/managedfields"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const sandboxTestRunID = "0198f3ac2b7c"

// sandboxTestNow is the harness's fixed wall clock; r.now is offset from it.
var sandboxTestNow = time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)

var testRefDigest = "sha256:" + strings.Repeat("a", 64)

func shaOf(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// digestOfDef hashes the definition over its canonical JSON form — the same
// contract validateSandboxSpec enforces (studio composition/canon.go).
func digestOfDef(def []byte) string {
	canon, err := canonicalSandboxDefinition(def)
	if err != nil {
		panic(err)
	}
	return shaOf(canon)
}

func sandboxDef() []byte {
	return []byte(`{"modelProfile":{"provider":"Gateway","model":"claude-haiku-5-5"},"instructions":{"inline":"triage the page"},"tools":[{"mcpRef":{"name":"fleet-mcp"},"tools":["fleet.list"]}]}`)
}

func validSandboxCR() *agentsv1alpha1.SandboxRun {
	def := sandboxDef()
	return &agentsv1alpha1.SandboxRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:        SandboxCRPrefix + sandboxTestRunID,
			Namespace:   SandboxCRNamespace,
			Annotations: map[string]string{agentsv1alpha1.AnnSandbox: "true"},
		},
		Spec: agentsv1alpha1.SandboxRunSpec{
			Workspace:        "acme",
			Project:          "sre-assistant",
			DefinitionDigest: digestOfDef(def),
			Definition:       runtime.RawExtension{Raw: def},
			TTL:              "2h0m0s",
			Resources:        agentsv1alpha1.SandboxResource{CPU: "4", Memory: "8Gi", Pods: 10},
			Budget:           &agentsv1alpha1.SandboxBudget{TokenCap: 200000, CostCapMicros: 5000000},
			GatewayLease:     agentsv1alpha1.SandboxGatewayLease{SecretName: "wp-sbx-" + sandboxTestRunID + "-lease"},
			EgressProfile:    SandboxEgressGatewayLens,
			Redaction:        agentsv1alpha1.SandboxRedaction{Ruleset: 1},
			Telemetry:        agentsv1alpha1.SandboxTelemetry{Ingest: true},
		},
	}
}

func sandboxSecrets() []client.Object {
	return []client.Object{
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "wp-sbx-" + sandboxTestRunID + "-lease", Namespace: SandboxCRNamespace},
			Type:       corev1.SecretTypeOpaque,
			Data:       map[string][]byte{SandboxLeaseTokenKey: []byte("lease-token-bytes")},
		},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: sandboxIngestSecretName(sandboxTestRunID), Namespace: SandboxCRNamespace},
			Type:       corev1.SecretTypeOpaque,
			Data:       map[string][]byte{SandboxLeaseTokenKey: []byte("ingest-token-bytes")},
		},
	}
}

func sandboxClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	// One deduced type converter for live+config objects: the fake client's
	// default converter pair mixes generated and deduced schemas, which SMD
	// refuses to merge on SSA apply.
	return fake.NewClientBuilder().
		WithScheme(supportScheme(t)).
		WithStatusSubresource(&agentsv1alpha1.SandboxRun{}, &appsv1.Deployment{}).
		WithTypeConverters(managedfields.NewDeducedTypeConverter()).
		WithObjects(objs...).
		Build()
}

type sandboxHarness struct {
	client client.Client
	rec    *record.FakeRecorder
	req    reconcile.Request
}

func newSandboxHarness(t *testing.T, mutate ...func(*agentsv1alpha1.SandboxRun)) (*SandboxRunReconciler, *sandboxHarness) {
	t.Helper()
	cr := validSandboxCR()
	for _, m := range mutate {
		m(cr)
	}
	objs := append([]client.Object{cr}, sandboxSecrets()...)
	c := sandboxClient(t, objs...)
	rec := record.NewFakeRecorder(64)
	r := &SandboxRunReconciler{
		Client:          c,
		Scheme:          supportScheme(t),
		Recorder:        rec,
		RuntimeImage:    "ghcr.io/weftplane/agent-runtime@sha256:" + strings.Repeat("a", 64),
		GatewayEndpoint: "http://gateway.weftplane-system.svc:8080",
		now:             func() time.Time { return sandboxTestNow },
	}
	return r, &sandboxHarness{client: c, rec: rec, req: supportReq(SandboxCRNamespace, SandboxCRPrefix+sandboxTestRunID)}
}

// dropSandboxSecrets removes the sanctioned secrets so a warmup reconcile
// stops at LeasePending (finalizer attached, nothing provisioned).
func dropSandboxSecrets(t *testing.T, h *sandboxHarness) {
	t.Helper()
	for _, s := range sandboxSecrets() {
		if err := h.client.Delete(context.Background(), s); err != nil {
			t.Fatalf("delete secret: %v", err)
		}
	}
}

func sandboxCondition(t *testing.T, c client.Client, condType string) metav1.Condition {
	t.Helper()
	cr := &agentsv1alpha1.SandboxRun{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: SandboxCRNamespace, Name: SandboxCRPrefix + sandboxTestRunID}, cr); err != nil {
		t.Fatalf("get CR: %v", err)
	}
	for i := range cr.Status.Conditions {
		if cr.Status.Conditions[i].Type == condType {
			return cr.Status.Conditions[i]
		}
	}
	t.Fatalf("condition %q not present in %v", condType, cr.Status.Conditions)
	return metav1.Condition{}
}

func drainEvents(t *testing.T, rec *record.FakeRecorder) []string {
	t.Helper()
	var out []string
	for {
		select {
		case e := <-rec.Events:
			out = append(out, e)
		default:
			return out
		}
	}
}

func TestSandboxValidateSpecRefusals(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*agentsv1alpha1.SandboxRun)
		reason string
	}{
		{"wrong name prefix", func(cr *agentsv1alpha1.SandboxRun) { cr.Name = "run-123" }, ReasonSandboxDefinitionInvalid},
		{"empty workspace", func(cr *agentsv1alpha1.SandboxRun) { cr.Spec.Workspace = "" }, ReasonSandboxDefinitionInvalid},
		{"missing sandbox annotation", func(cr *agentsv1alpha1.SandboxRun) { cr.Annotations = nil }, ReasonSandboxDefinitionInvalid},
		{"invalid release digest", func(cr *agentsv1alpha1.SandboxRun) {
			cr.Annotations[agentsv1alpha1.AnnReleaseDigest] = "sha256:XYZ"
		}, ReasonSandboxDefinitionInvalid},
		{"uppercase release digest", func(cr *agentsv1alpha1.SandboxRun) {
			cr.Annotations[agentsv1alpha1.AnnReleaseDigest] = "sha256:" + strings.Repeat("A", 64)
		}, ReasonSandboxDefinitionInvalid},
		{"release digest wrong algorithm", func(cr *agentsv1alpha1.SandboxRun) {
			cr.Annotations[agentsv1alpha1.AnnReleaseDigest] = "sha512:" + strings.Repeat("a", 64)
		}, ReasonSandboxDefinitionInvalid},
		{"digest mismatch", func(cr *agentsv1alpha1.SandboxRun) { cr.Spec.DefinitionDigest = testRefDigest }, "DigestMismatch"},
		{"over-limit definition", func(cr *agentsv1alpha1.SandboxRun) {
			over := []byte(`{"k":"` + strings.Repeat("a", SandboxMaxDefinitionBytes) + `"}`)
			cr.Spec.Definition = runtime.RawExtension{Raw: over}
			cr.Spec.DefinitionDigest = digestOfDef(over)
		}, ReasonSandboxDefinitionInvalid},
		{"non-JSON definition", func(cr *agentsv1alpha1.SandboxRun) {
			cr.Spec.Definition = runtime.RawExtension{Raw: []byte("not json")}
			cr.Spec.DefinitionDigest = testRefDigest // unreachable: canonicalization refuses first
		}, ReasonSandboxDefinitionInvalid},
		{"ttl over max", func(cr *agentsv1alpha1.SandboxRun) { cr.Spec.TTL = "9h" }, ReasonSandboxInvalidTTL},
		{"ttl zero", func(cr *agentsv1alpha1.SandboxRun) { cr.Spec.TTL = "0s" }, ReasonSandboxInvalidTTL},
		{"ttl negative", func(cr *agentsv1alpha1.SandboxRun) { cr.Spec.TTL = "-1h" }, ReasonSandboxInvalidTTL},
		{"ttl unparseable", func(cr *agentsv1alpha1.SandboxRun) { cr.Spec.TTL = "two hours" }, ReasonSandboxInvalidTTL},
		{"bad cpu quantity", func(cr *agentsv1alpha1.SandboxRun) { cr.Spec.Resources.CPU = "four" }, ReasonSandboxInvalidResources},
		{"bad memory quantity", func(cr *agentsv1alpha1.SandboxRun) { cr.Spec.Resources.Memory = "huge" }, ReasonSandboxInvalidResources},
		{"zero pods", func(cr *agentsv1alpha1.SandboxRun) { cr.Spec.Resources.Pods = 0 }, ReasonSandboxInvalidResources},
		{"egress inconsistent", func(cr *agentsv1alpha1.SandboxRun) { cr.Spec.EgressProfile = SandboxEgressGateway }, ReasonSandboxDefinitionInvalid},
		{"unknown egress profile", func(cr *agentsv1alpha1.SandboxRun) { cr.Spec.EgressProfile = "open-internet" }, ReasonSandboxDefinitionInvalid},
		{"missing lease secret name", func(cr *agentsv1alpha1.SandboxRun) { cr.Spec.GatewayLease.SecretName = "" }, ReasonSandboxLeasePending},
		{"non-gateway provider", func(cr *agentsv1alpha1.SandboxRun) {
			alt := []byte(`{"modelProfile":{"provider":"OpenAI","model":"m"},"instructions":{"inline":"x"}}`)
			cr.Spec.Definition = runtime.RawExtension{Raw: alt}
			cr.Spec.DefinitionDigest = digestOfDef(alt)
		}, ReasonSandboxDefinitionInvalid},
		{"api key secret ref", func(cr *agentsv1alpha1.SandboxRun) {
			alt := []byte(`{"modelProfile":{"provider":"Gateway","model":"m","apiKeySecretRef":{"name":"k"}},"instructions":{"inline":"x"}}`)
			cr.Spec.Definition = runtime.RawExtension{Raw: alt}
			cr.Spec.DefinitionDigest = digestOfDef(alt)
		}, ReasonSandboxDefinitionInvalid},
		{"artifact instructions", func(cr *agentsv1alpha1.SandboxRun) {
			alt := []byte(`{"modelProfile":{"provider":"Gateway","model":"m"},"instructions":{"artifactRef":{"repository":"r","digest":"` + testRefDigest + `"}}}`)
			cr.Spec.Definition = runtime.RawExtension{Raw: alt}
			cr.Spec.DefinitionDigest = digestOfDef(alt)
		}, ReasonSandboxDefinitionInvalid},
		{"skills present", func(cr *agentsv1alpha1.SandboxRun) {
			alt := []byte(`{"modelProfile":{"provider":"Gateway","model":"m"},"instructions":{"inline":"x"},"skills":[{"ref":{"name":"s","digest":"` + testRefDigest + `"}}]}`)
			cr.Spec.Definition = runtime.RawExtension{Raw: alt}
			cr.Spec.DefinitionDigest = digestOfDef(alt)
		}, ReasonSandboxDefinitionInvalid},
		{"prompts present", func(cr *agentsv1alpha1.SandboxRun) {
			alt := []byte(`{"modelProfile":{"provider":"Gateway","model":"m"},"instructions":{"inline":"x"},"prompts":[{"name":"p"}]}`)
			cr.Spec.Definition = runtime.RawExtension{Raw: alt}
			cr.Spec.DefinitionDigest = digestOfDef(alt)
		}, ReasonSandboxDefinitionInvalid},
		{"sub-agents present", func(cr *agentsv1alpha1.SandboxRun) {
			alt := []byte(`{"modelProfile":{"provider":"Gateway","model":"m"},"instructions":{"inline":"x"},"subAgents":[{"name":"s"}]}`)
			cr.Spec.Definition = runtime.RawExtension{Raw: alt}
			cr.Spec.DefinitionDigest = digestOfDef(alt)
		}, ReasonSandboxDefinitionInvalid},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cr := validSandboxCR()
			tc.mutate(cr)
			reason, err := validateSandboxSpec(cr)
			if err == nil || reason != tc.reason {
				t.Fatalf("reason=%q err=%v, want %q", reason, err, tc.reason)
			}
		})
	}

	if reason, err := validateSandboxSpec(validSandboxCR()); reason != "" || err != nil {
		t.Fatalf("valid CR refused: reason=%q err=%v", reason, err)
	}
	withDigest := validSandboxCR()
	withDigest.Annotations[agentsv1alpha1.AnnReleaseDigest] = "sha256:" + strings.Repeat("a", 64)
	if reason, err := validateSandboxSpec(withDigest); reason != "" || err != nil {
		t.Fatalf("valid release digest refused: reason=%q err=%v", reason, err)
	}
}

func TestSandboxReconcileRefusesFailClosed(t *testing.T) {
	r, h := newSandboxHarness(t, func(cr *agentsv1alpha1.SandboxRun) { cr.Spec.DefinitionDigest = testRefDigest })
	ctx := context.Background()
	if _, err := r.Reconcile(ctx, h.req); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	cond := sandboxCondition(t, h.client, agentsv1alpha1.ConditionProvisioned)
	if cond.Status != metav1.ConditionFalse || cond.Reason != "DigestMismatch" {
		t.Fatalf("want DigestMismatch/False, got %s/%s", cond.Reason, cond.Status)
	}
	if err := h.client.Get(ctx, types.NamespacedName{Name: sandboxNamespaceName(sandboxTestRunID)}, &corev1.Namespace{}); !apierrors.IsNotFound(err) {
		t.Fatalf("namespace created despite refusal: %v", err)
	}
}

func TestSandboxProvisionStampsOnce(t *testing.T) {
	r, h := newSandboxHarness(t)
	ctx := context.Background()

	if _, err := r.Reconcile(ctx, h.req); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	cr := &agentsv1alpha1.SandboxRun{}
	if err := h.client.Get(ctx, h.req.NamespacedName, cr); err != nil {
		t.Fatalf("get: %v", err)
	}
	if cr.Status.Namespace != sandboxNamespaceName(sandboxTestRunID) {
		t.Fatalf("status.namespace %q", cr.Status.Namespace)
	}
	if cr.Status.ProvisionedAt == nil || cr.Status.ExpiresAt == nil {
		t.Fatalf("provision stamps missing: %+v", cr.Status)
	}
	if want := sandboxTestNow.Add(2 * time.Hour); !cr.Status.ExpiresAt.Time.Equal(want) {
		t.Fatalf("expiresAt %v, want %v", cr.Status.ExpiresAt.Time, want)
	}
	if cr.Status.AppliedBudget == nil || cr.Status.AppliedBudget.TokenCap != 200000 || cr.Status.AppliedBudget.CostCapMicros != 5000000 {
		t.Fatalf("appliedBudget %+v", cr.Status.AppliedBudget)
	}
	if cond := sandboxCondition(t, h.client, agentsv1alpha1.ConditionProvisioned); cond.Status != metav1.ConditionTrue {
		t.Fatalf("Provisioned=%s reason=%s", cond.Status, cond.Reason)
	}

	// Every §5.7 child exists in the sandbox namespace.
	nsName := sandboxNamespaceName(sandboxTestRunID)
	for _, get := range []func() error{
		func() error { return h.client.Get(ctx, types.NamespacedName{Name: nsName}, &corev1.Namespace{}) },
		func() error {
			return h.client.Get(ctx, types.NamespacedName{Namespace: nsName, Name: "quota"}, &corev1.ResourceQuota{})
		},
		func() error {
			return h.client.Get(ctx, types.NamespacedName{Namespace: nsName, Name: "limits"}, &corev1.LimitRange{})
		},
		func() error {
			return h.client.Get(ctx, types.NamespacedName{Namespace: nsName, Name: "egress-allowlist"}, &networkingv1.NetworkPolicy{})
		},
		func() error {
			return h.client.Get(ctx, types.NamespacedName{Namespace: nsName, Name: sandboxUnitName(sandboxTestRunID)}, &appsv1.Deployment{})
		},
		func() error {
			return h.client.Get(ctx, types.NamespacedName{Namespace: nsName, Name: sandboxUnitName(sandboxTestRunID)}, &corev1.Service{})
		},
		func() error {
			return h.client.Get(ctx, types.NamespacedName{Namespace: nsName, Name: sandboxUnitName(sandboxTestRunID) + "-cfg"}, &corev1.ConfigMap{})
		},
		func() error {
			return h.client.Get(ctx, types.NamespacedName{Namespace: nsName, Name: "wp-sbx-" + sandboxTestRunID + "-lease"}, &corev1.Secret{})
		},
		func() error {
			return h.client.Get(ctx, types.NamespacedName{Namespace: nsName, Name: sandboxIngestSecretName(sandboxTestRunID)}, &corev1.Secret{})
		},
		func() error {
			return h.client.Get(ctx, types.NamespacedName{Namespace: nsName, Name: sandboxDefinitionCRName}, &agentsv1alpha1.AgentDefinition{})
		},
	} {
		if err := get(); err != nil {
			t.Fatalf("child missing: %v", err)
		}
	}

	// A later spec.ttl edit cannot extend the deadline (§5.6).
	cr.Spec.TTL = "8h"
	if err := h.client.Update(ctx, cr); err != nil {
		t.Fatalf("ttl edit: %v", err)
	}
	if _, err := r.Reconcile(ctx, h.req); err != nil {
		t.Fatalf("reconcile 2: %v", err)
	}
	cr2 := &agentsv1alpha1.SandboxRun{}
	if err := h.client.Get(ctx, h.req.NamespacedName, cr2); err != nil {
		t.Fatalf("get 2: %v", err)
	}
	if !cr2.Status.ExpiresAt.Time.Equal(cr.Status.ExpiresAt.Time) {
		t.Fatalf("expiresAt moved: %v -> %v", cr.Status.ExpiresAt.Time, cr2.Status.ExpiresAt.Time)
	}
}

// TestSandboxMaterializesDefinitionCR pins the §5.7 definition-CR child:
// spec verbatim from the CR's spec.definition, the admitting digest as the
// annotation, deterministic name in the per-run namespace.
func TestSandboxMaterializesDefinitionCR(t *testing.T) {
	r, h := newSandboxHarness(t)
	ctx := context.Background()

	if _, err := r.Reconcile(ctx, h.req); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	defCR := &agentsv1alpha1.AgentDefinition{}
	nsName := sandboxNamespaceName(sandboxTestRunID)
	if err := h.client.Get(ctx, types.NamespacedName{Namespace: nsName, Name: sandboxDefinitionCRName}, defCR); err != nil {
		t.Fatalf("definition CR missing: %v", err)
	}
	if defCR.Spec.ModelProfile.Provider != "Gateway" || defCR.Spec.ModelProfile.Model != "claude-haiku-5-5" {
		t.Fatalf("spec.modelProfile not verbatim: %+v", defCR.Spec.ModelProfile)
	}
	if defCR.Spec.Instructions.Inline == nil || *defCR.Spec.Instructions.Inline != "triage the page" {
		t.Fatalf("spec.instructions not verbatim: %+v", defCR.Spec.Instructions)
	}
	if len(defCR.Spec.Tools) != 1 || defCR.Spec.Tools[0].MCPRef.Name != "fleet-mcp" {
		t.Fatalf("spec.tools not verbatim: %+v", defCR.Spec.Tools)
	}
	cr := &agentsv1alpha1.SandboxRun{}
	if err := h.client.Get(ctx, h.req.NamespacedName, cr); err != nil {
		t.Fatalf("get CR: %v", err)
	}
	if got := defCR.Annotations[agentsv1alpha1.AnnSandboxDigest]; got != cr.Spec.DefinitionDigest {
		t.Fatalf("annotation %q, want the admitting digest %q", got, cr.Spec.DefinitionDigest)
	}
	for k, want := range sandboxChildLabels() {
		if defCR.Labels[k] != want {
			t.Fatalf("label %s = %q, want %q", k, defCR.Labels[k], want)
		}
	}
}

func TestSandboxReconcileRefusesInvalidReleaseDigest(t *testing.T) {
	r, h := newSandboxHarness(t, func(cr *agentsv1alpha1.SandboxRun) {
		cr.Annotations[agentsv1alpha1.AnnReleaseDigest] = "sha256:not-hex"
	})
	ctx := context.Background()
	if _, err := r.Reconcile(ctx, h.req); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	cond := sandboxCondition(t, h.client, agentsv1alpha1.ConditionProvisioned)
	if cond.Status != metav1.ConditionFalse || cond.Reason != ReasonSandboxDefinitionInvalid {
		t.Fatalf("want %s/False, got %s/%s", ReasonSandboxDefinitionInvalid, cond.Reason, cond.Status)
	}
	if err := h.client.Get(ctx, types.NamespacedName{Name: sandboxNamespaceName(sandboxTestRunID)}, &corev1.Namespace{}); !apierrors.IsNotFound(err) {
		t.Fatalf("namespace created despite invalid release digest: %v", err)
	}
}

func TestSandboxReleaseDigestPropagatesToDeployment(t *testing.T) {
	digest := "sha256:" + strings.Repeat("c", 64)
	r, h := newSandboxHarness(t, func(cr *agentsv1alpha1.SandboxRun) {
		cr.Annotations[agentsv1alpha1.AnnReleaseDigest] = digest
	})
	ctx := context.Background()
	if _, err := r.Reconcile(ctx, h.req); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	dep := &appsv1.Deployment{}
	nsName := sandboxNamespaceName(sandboxTestRunID)
	if err := h.client.Get(ctx, types.NamespacedName{Namespace: nsName, Name: sandboxUnitName(sandboxTestRunID)}, dep); err != nil {
		t.Fatalf("deployment missing: %v", err)
	}
	if got := dep.Spec.Template.Annotations[agentsv1alpha1.AnnReleaseDigest]; got != digest {
		t.Fatalf("pod template annotation = %q, want %q", got, digest)
	}
	found := false
	for _, e := range dep.Spec.Template.Spec.Containers[0].Env {
		if e.Name == SandboxReleaseDigestEnv {
			found = true
			if e.Value != digest {
				t.Fatalf("%s = %q, want %q", SandboxReleaseDigestEnv, e.Value, digest)
			}
		}
	}
	if !found {
		t.Fatalf("%s env missing", SandboxReleaseDigestEnv)
	}
}

func TestSandboxWaitsForLease(t *testing.T) {
	r, h := newSandboxHarness(t)
	// Remove both sanctioned secrets: the wait must precede any write.
	for _, s := range sandboxSecrets() {
		if err := h.client.Delete(context.Background(), s); err != nil {
			t.Fatalf("delete secret: %v", err)
		}
	}
	ctx := context.Background()
	if _, err := r.Reconcile(ctx, h.req); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	cond := sandboxCondition(t, h.client, agentsv1alpha1.ConditionProvisioned)
	if cond.Reason != ReasonSandboxLeasePending || cond.Status != metav1.ConditionFalse {
		t.Fatalf("want LeasePending/False, got %s/%s", cond.Reason, cond.Status)
	}
	if err := h.client.Get(ctx, types.NamespacedName{Name: sandboxNamespaceName(sandboxTestRunID)}, &corev1.Namespace{}); !apierrors.IsNotFound(err) {
		t.Fatalf("namespace created before the lease landed: %v", err)
	}
}

func TestSandboxTTLExpiryReaps(t *testing.T) {
	r, h := newSandboxHarness(t)
	ctx := context.Background()
	if _, err := r.Reconcile(ctx, h.req); err != nil {
		t.Fatalf("provision: %v", err)
	}
	// Advance wall-clock past the deadline; expiry reaps ns + CR.
	r.now = func() time.Time { return sandboxTestNow.Add(3 * time.Hour) }
	if _, err := r.Reconcile(ctx, h.req); err != nil {
		t.Fatalf("expiry reconcile: %v", err)
	}
	if err := h.client.Get(ctx, types.NamespacedName{Name: sandboxNamespaceName(sandboxTestRunID)}, &corev1.Namespace{}); !apierrors.IsNotFound(err) {
		t.Fatalf("namespace survived the deadline: %v", err)
	}
	cr := &agentsv1alpha1.SandboxRun{}
	if err := h.client.Get(ctx, h.req.NamespacedName, cr); err != nil {
		t.Fatalf("get: %v", err)
	}
	if cr.DeletionTimestamp.IsZero() {
		t.Fatalf("CR not marked for deletion")
	}
	// Teardown completes: events, finalizer released, CR gone.
	if _, err := r.Reconcile(ctx, h.req); err != nil {
		t.Fatalf("teardown reconcile: %v", err)
	}
	events := drainEvents(t, h.rec)
	joined := strings.Join(events, "|")
	for _, want := range []string{ReasonSandboxExpired, "LeaseRevokeIssued", "BudgetClosed"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("event %q missing from %v", want, events)
		}
	}
	if err := h.client.Get(ctx, h.req.NamespacedName, &agentsv1alpha1.SandboxRun{}); !apierrors.IsNotFound(err) {
		t.Fatalf("CR survived teardown: %v", err)
	}
}

func TestSandboxTeardownWaitsForNamespaceGone(t *testing.T) {
	r, h := newSandboxHarness(t)
	dropSandboxSecrets(t, h)
	ctx := context.Background()
	// Attach the finalizer through a normal reconcile (stops at LeasePending),
	// then stage a live namespace and mark the CR deleting.
	if _, err := r.Reconcile(ctx, h.req); err != nil {
		t.Fatalf("warmup reconcile: %v", err)
	}
	liveNS := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: sandboxNamespaceName(sandboxTestRunID)}}
	if err := h.client.Create(ctx, liveNS); err != nil {
		t.Fatalf("create ns: %v", err)
	}
	cr := &agentsv1alpha1.SandboxRun{}
	if err := h.client.Get(ctx, h.req.NamespacedName, cr); err != nil {
		t.Fatalf("get: %v", err)
	}
	if err := h.client.Delete(ctx, cr); err != nil {
		t.Fatalf("delete: %v", err)
	}

	if _, err := r.Reconcile(ctx, h.req); err != nil {
		t.Fatalf("teardown reconcile: %v", err)
	}
	cr2 := &agentsv1alpha1.SandboxRun{}
	if err := h.client.Get(ctx, h.req.NamespacedName, cr2); err != nil {
		t.Fatalf("get: %v", err)
	}
	if cr2.DeletionTimestamp.IsZero() {
		t.Fatalf("CR deletionTimestamp cleared early")
	}
	if _, ok := cr2.Annotations[agentsv1alpha1.AnnLeaseRevoked]; ok {
		t.Fatalf("lease-revoke issued before the namespace was gone")
	}
	// Namespace gone → finalize.
	if _, err := r.Reconcile(ctx, h.req); err != nil {
		t.Fatalf("finalize reconcile: %v", err)
	}
	if err := h.client.Get(ctx, h.req.NamespacedName, &agentsv1alpha1.SandboxRun{}); !apierrors.IsNotFound(err) {
		t.Fatalf("finalizer not released: %v", err)
	}
	if !strings.Contains(strings.Join(drainEvents(t, h.rec), "|"), "LeaseRevokeIssued") {
		t.Fatalf("lease revoke event missing")
	}
}

func TestSandboxTeardownStuckAlarms(t *testing.T) {
	r, h := newSandboxHarness(t)
	dropSandboxSecrets(t, h)
	ctx := context.Background()
	if _, err := r.Reconcile(ctx, h.req); err != nil {
		t.Fatalf("warmup reconcile: %v", err)
	}
	// A namespace wedged Terminating (held by a foreign finalizer): the fake
	// client stamps deletionTimestamp on Delete, and the reconciler's clock
	// is advanced past the alarm threshold.
	liveNS := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name:       sandboxNamespaceName(sandboxTestRunID),
		Finalizers: []string{"example.com/held"},
	}}
	if err := h.client.Create(ctx, liveNS); err != nil {
		t.Fatalf("create ns: %v", err)
	}
	r.now = func() time.Time { return time.Now().Add(15 * time.Minute) }
	if err := h.client.Delete(ctx, liveNS); err != nil {
		t.Fatalf("delete ns: %v", err)
	}
	cr := &agentsv1alpha1.SandboxRun{}
	if err := h.client.Get(ctx, h.req.NamespacedName, cr); err != nil {
		t.Fatalf("get: %v", err)
	}
	if err := h.client.Delete(ctx, cr); err != nil {
		t.Fatalf("delete: %v", err)
	}

	if _, err := r.Reconcile(ctx, h.req); err != nil {
		t.Fatalf("stuck reconcile: %v", err)
	}
	if !strings.Contains(strings.Join(drainEvents(t, h.rec), "|"), ReasonSandboxTeardownStuck) {
		t.Fatalf("TeardownStuck event missing")
	}
	// The finalizer holds: the CR stays, alarming rather than releasing.
	if err := h.client.Get(ctx, h.req.NamespacedName, cr); err != nil {
		t.Fatalf("get: %v", err)
	}
	if cr.DeletionTimestamp.IsZero() {
		t.Fatalf("CR not deleting")
	}
}

func TestSandboxObserveReady(t *testing.T) {
	r, h := newSandboxHarness(t)
	ctx := context.Background()
	if _, err := r.Reconcile(ctx, h.req); err != nil {
		t.Fatalf("provision: %v", err)
	}
	dep := &appsv1.Deployment{}
	if err := h.client.Get(ctx, types.NamespacedName{Namespace: sandboxNamespaceName(sandboxTestRunID), Name: sandboxUnitName(sandboxTestRunID)}, dep); err != nil {
		t.Fatalf("get deployment: %v", err)
	}
	dep.Status.Conditions = []appsv1.DeploymentCondition{{Type: appsv1.DeploymentAvailable, Status: corev1.ConditionTrue}}
	if err := h.client.Status().Update(ctx, dep); err != nil {
		t.Fatalf("update deployment: %v", err)
	}
	if _, err := r.Reconcile(ctx, h.req); err != nil {
		t.Fatalf("observe reconcile: %v", err)
	}
	cond := sandboxCondition(t, h.client, agentsv1alpha1.ConditionReady)
	if cond.Status != metav1.ConditionTrue || cond.Reason != ReasonSandboxAgentAvailable {
		t.Fatalf("want AgentAvailable/True, got %s/%s", cond.Reason, cond.Status)
	}
}

func TestSandboxOrphanSweep(t *testing.T) {
	r, h := newSandboxHarness(t)
	ctx := context.Background()

	orphan := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name:   sandboxNamespaceName("orphan1"),
		Labels: map[string]string{SandboxLabelSandbox: "true", SandboxLabelRunID: "orphan1"},
	}}
	if err := h.client.Create(ctx, orphan); err != nil {
		t.Fatalf("create orphan: %v", err)
	}
	terminating := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name:       sandboxNamespaceName("gone1"),
		Labels:     map[string]string{SandboxLabelSandbox: "true", SandboxLabelRunID: "gone1"},
		Finalizers: []string{"example.com/held"},
	}}
	if err := h.client.Create(ctx, terminating); err != nil {
		t.Fatalf("create terminating: %v", err)
	}
	if err := h.client.Delete(ctx, terminating); err != nil {
		t.Fatalf("delete terminating: %v", err)
	}

	s := &SandboxOrphanSweeper{Client: h.client, Recorder: h.rec, Interval: time.Minute}
	if err := s.Sweep(ctx); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if err := h.client.Get(ctx, types.NamespacedName{Name: sandboxNamespaceName("orphan1")}, &corev1.Namespace{}); !apierrors.IsNotFound(err) {
		t.Fatalf("orphan survived: %v", err)
	}
	if err := h.client.Get(ctx, types.NamespacedName{Name: sandboxNamespaceName("gone1")}, &corev1.Namespace{}); err != nil {
		t.Fatalf("terminating ns touched: %v", err)
	}
	// The live CR's namespace is provisioned and must survive the sweep.
	if _, err := r.Reconcile(ctx, h.req); err != nil {
		t.Fatalf("provision: %v", err)
	}
	if err := s.Sweep(ctx); err != nil {
		t.Fatalf("sweep 2: %v", err)
	}
	if err := h.client.Get(ctx, types.NamespacedName{Name: sandboxNamespaceName(sandboxTestRunID)}, &corev1.Namespace{}); err != nil {
		t.Fatalf("live sandbox reaped: %v", err)
	}
	if !strings.Contains(strings.Join(drainEvents(t, h.rec), "|"), "OrphanReaped") {
		t.Fatalf("OrphanReaped event missing")
	}
}

func TestSandboxNetworkPolicyShape(t *testing.T) {
	withLens := sandboxNetworkPolicy(sandboxTestRunID, true)
	if len(withLens.Spec.Egress) != 2 {
		t.Fatalf("lens profile egress rules: %d", len(withLens.Spec.Egress))
	}
	if withLens.Spec.Egress[0].To[0].NamespaceSelector.MatchLabels["weftplane.io/gateway"] != "true" {
		t.Fatalf("gateway selector: %v", withLens.Spec.Egress[0].To[0].NamespaceSelector)
	}
	if withLens.Spec.Egress[1].To[0].NamespaceSelector.MatchLabels["weftplane.io/lens-ingest"] != "true" {
		t.Fatalf("lens selector: %v", withLens.Spec.Egress[1].To[0].NamespaceSelector)
	}
	if len(withLens.Spec.Ingress) != 1 || len(withLens.Spec.Ingress[0].From) != 1 {
		t.Fatalf("ingress: %v", withLens.Spec.Ingress)
	}
	peer := withLens.Spec.Ingress[0].From[0]
	if peer.NamespaceSelector == nil || len(peer.NamespaceSelector.MatchLabels) != 0 || len(peer.NamespaceSelector.MatchExpressions) != 0 {
		t.Fatalf("studio ingress namespaceSelector must be empty (all namespaces): %+v", peer.NamespaceSelector)
	}
	if peer.PodSelector == nil || peer.PodSelector.MatchLabels["weftplane.io/studio"] != "true" || len(peer.PodSelector.MatchLabels) != 1 {
		t.Fatalf("studio ingress podSelector: %+v", peer.PodSelector)
	}
	peerJSON, err := json.Marshal(peer)
	if err != nil {
		t.Fatalf("marshal ingress peer: %v", err)
	}
	if !strings.Contains(string(peerJSON), `"namespaceSelector":{}`) || !strings.Contains(string(peerJSON), `"podSelector":{"matchLabels":{"weftplane.io/studio":"true"}}`) {
		t.Fatalf("studio ingress peer JSON = %s", peerJSON)
	}
	ports := withLens.Spec.Ingress[0].Ports
	if len(ports) != 1 || ports[0].Protocol == nil || *ports[0].Protocol != corev1.ProtocolTCP || ports[0].Port == nil || ports[0].Port.IntVal != sandboxContainerPort || ports[0].Port.StrVal != "" {
		t.Fatalf("studio ingress port restriction = %+v, want TCP/%d", ports, sandboxContainerPort)
	}
	if len(withLens.Spec.PolicyTypes) != 2 {
		t.Fatalf("policy types: %v", withLens.Spec.PolicyTypes)
	}
	if len(withLens.Spec.PodSelector.MatchLabels) != 0 {
		t.Fatalf("netpol must select every pod in the namespace")
	}

	withoutLens := sandboxNetworkPolicy(sandboxTestRunID, false)
	if len(withoutLens.Spec.Egress) != 1 {
		t.Fatalf("gateway-only egress rules: %d", len(withoutLens.Spec.Egress))
	}

	// VERBATIM constraint: no IP blocks, no DNS wildcard material anywhere.
	for _, np := range []*networkingv1.NetworkPolicy{withLens, withoutLens} {
		b, _ := json.Marshal(np)
		if strings.Contains(string(b), "ipBlock") || strings.Contains(string(b), "dns") {
			t.Fatalf("netpol carries an IP block or DNS wildcard: %s", b)
		}
	}
}

func TestSandboxDeploymentShape(t *testing.T) {
	def, err := parseSandboxDefinition(sandboxDef())
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	cfg, err := buildSandboxConfig(sandboxTestRunID, "http://gw:8080", def)
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	res := agentsv1alpha1.SandboxResource{CPU: "4", Memory: "8Gi", Pods: 10}
	dep, err := sandboxDeployment(sandboxTestRunID, "ghcr.io/x/runtime@sha256:"+strings.Repeat("a", 64), "wp-sbx-lease", res, cfg, "")
	if err != nil {
		t.Fatalf("deployment: %v", err)
	}
	pod := dep.Spec.Template.Spec
	if pod.AutomountServiceAccountToken == nil || *pod.AutomountServiceAccountToken {
		t.Fatalf("automountServiceAccountToken must be false (§5.3)")
	}
	if pod.ServiceAccountName != "" {
		t.Fatalf("sandbox pods never name a service account")
	}
	if pod.SecurityContext == nil || pod.SecurityContext.RunAsNonRoot == nil || !*pod.SecurityContext.RunAsNonRoot {
		t.Fatalf("runAsNonRoot required")
	}
	var leaseVol *corev1.Volume
	for i := range pod.Volumes {
		if pod.Volumes[i].Name == "lease" {
			leaseVol = &pod.Volumes[i]
		}
	}
	if leaseVol == nil || leaseVol.VolumeSource.Secret == nil || leaseVol.VolumeSource.Secret.SecretName != "wp-sbx-lease" {
		t.Fatalf("lease volume: %+v", leaseVol)
	}
	if len(leaseVol.VolumeSource.Secret.Items) != 1 || leaseVol.VolumeSource.Secret.Items[0].Path != "token" {
		t.Fatalf("lease subpath: %+v", leaseVol.VolumeSource.Secret.Items)
	}
	foundLeaseEnv, foundFileEnv, foundRunIDEnv := false, false, false
	for _, e := range pod.Containers[0].Env {
		switch e.Name {
		case sandboxLeaseEnv:
			foundLeaseEnv = e.ValueFrom != nil && e.ValueFrom.SecretKeyRef != nil && e.ValueFrom.SecretKeyRef.Key == SandboxLeaseTokenKey
		case SandboxLeaseFileEnv:
			foundFileEnv = e.Value == SandboxLeaseMountPath+"/token"
		case SandboxRunIDEnv:
			foundRunIDEnv = e.Value == sandboxTestRunID
		}
	}
	if !foundLeaseEnv || !foundFileEnv || !foundRunIDEnv {
		t.Fatalf("env missing: lease=%v file=%v runid=%v", foundLeaseEnv, foundFileEnv, foundRunIDEnv)
	}
	for _, e := range pod.Containers[0].Env {
		if e.Name == SandboxReleaseDigestEnv {
			t.Fatalf("release digest env present without annotation: %+v", e)
		}
	}
	if _, ok := dep.Spec.Template.Annotations[agentsv1alpha1.AnnReleaseDigest]; ok {
		t.Fatalf("release digest pod annotation present without annotation")
	}
	if pod.Containers[0].Resources.Requests.Cpu().String() != "4" || pod.Containers[0].Resources.Limits.Memory().String() != "8Gi" {
		t.Fatalf("container resources: %+v", pod.Containers[0].Resources)
	}
	sc := pod.Containers[0].SecurityContext
	if sc == nil || sc.ReadOnlyRootFilesystem == nil || !*sc.ReadOnlyRootFilesystem || sc.AllowPrivilegeEscalation == nil || *sc.AllowPrivilegeEscalation {
		t.Fatalf("container security context: %+v", sc)
	}
	svc := sandboxService(sandboxTestRunID)
	if svc.Spec.Type != corev1.ServiceTypeClusterIP || svc.Spec.Ports[0].TargetPort.IntVal != sandboxContainerPort {
		t.Fatalf("eval endpoint service: %+v", svc.Spec)
	}

	digest := "sha256:" + strings.Repeat("b", 64)
	dep, err = sandboxDeployment(sandboxTestRunID, "ghcr.io/x/runtime@sha256:"+strings.Repeat("a", 64), "wp-sbx-lease", res, cfg, digest)
	if err != nil {
		t.Fatalf("deployment with digest: %v", err)
	}
	var gotDigestEnv string
	for _, e := range dep.Spec.Template.Spec.Containers[0].Env {
		if e.Name == SandboxReleaseDigestEnv {
			gotDigestEnv = e.Value
		}
	}
	if gotDigestEnv != digest {
		t.Fatalf("%s = %q, want %q", SandboxReleaseDigestEnv, gotDigestEnv, digest)
	}
	if got := dep.Spec.Template.Annotations[agentsv1alpha1.AnnReleaseDigest]; got != digest {
		t.Fatalf("pod annotation %s = %q, want %q", agentsv1alpha1.AnnReleaseDigest, got, digest)
	}
}

func TestSandboxConfigBuilds(t *testing.T) {
	def, err := parseSandboxDefinition(sandboxDef())
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if _, err := buildSandboxConfig(sandboxTestRunID, "", def); err == nil {
		t.Fatalf("empty gateway endpoint must fail closed")
	}
	cfg, err := buildSandboxConfig(sandboxTestRunID, "http://gw:8080", def)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if cfg.Model.BaseURL != "http://gw:8080" || cfg.Model.APIKeyEnv != sandboxLeaseEnv {
		t.Fatalf("model: %+v", cfg.Model)
	}
	if len(cfg.MCPServers) != 1 {
		t.Fatalf("mcp servers: %d", len(cfg.MCPServers))
	}
	m := cfg.MCPServers[0]
	if m.URL != "http://gw:8080" || m.Headers["Authorization"] != sandboxLeaseEnv || len(m.Tools) != 1 || m.Tools[0] != "fleet.list" {
		t.Fatalf("mcp through gateway: %+v", m)
	}
	if cfg.Name != sandboxUnitName(sandboxTestRunID) || cfg.Instructions != "triage the page" {
		t.Fatalf("identity/instructions: %+v", cfg)
	}
}

func TestCopySandboxSecretVerbatim(t *testing.T) {
	src := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "lease", Namespace: SandboxCRNamespace},
		Type:       corev1.SecretTypeOpaque,
		Data:       map[string][]byte{SandboxLeaseTokenKey: []byte("s3cret")},
	}
	got := copySandboxSecret(src, sandboxNamespaceName(sandboxTestRunID))
	if got.Name != "lease" || got.Namespace != sandboxNamespaceName(sandboxTestRunID) || string(got.Data[SandboxLeaseTokenKey]) != "s3cret" || got.Type != corev1.SecretTypeOpaque {
		t.Fatalf("copy: %+v", got)
	}
}

func TestCheckPinnedImage(t *testing.T) {
	if err := checkPinnedImage("ghcr.io/x@sha256:" + strings.Repeat("a", 64)); err != nil {
		t.Fatalf("valid pin refused: %v", err)
	}
	for _, bad := range []string{"", "ghcr.io/x:latest", "ghcr.io/x@sha256:abc", "@sha256:" + strings.Repeat("a", 64), "x@sha256:" + strings.Repeat("G", 64)} {
		if err := checkPinnedImage(bad); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
}

func TestSandboxRunIDShape(t *testing.T) {
	for _, bad := range []string{"", "-x", "UPPER", "a_b", strings.Repeat("a", 60)} {
		if _, err := sandboxRunID(SandboxCRPrefix + bad); err == nil {
			t.Fatalf("runId %q accepted", bad)
		}
	}
	if got, err := sandboxRunID(SandboxCRPrefix + sandboxTestRunID); err != nil || got != sandboxTestRunID {
		t.Fatalf("valid runId refused: %q %v", got, err)
	}
	if got := sandboxIngestSecretName(sandboxTestRunID); got != "wp-sbx-"+sandboxTestRunID+"-ingest" {
		t.Fatalf("ingest name %q", got)
	}
}

func TestClampRequeue(t *testing.T) {
	if clampRequeue(-1) != time.Nanosecond {
		t.Fatalf("negative requeue")
	}
	if clampRequeue(99*time.Hour) != sandboxMaxRequeue {
		t.Fatalf("cap requeue")
	}
	if clampRequeue(30*time.Minute) != 30*time.Minute {
		t.Fatalf("passthrough")
	}
}
