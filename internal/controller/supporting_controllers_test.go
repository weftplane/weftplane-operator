package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	agentsv1alpha1 "github.com/weftplane/weftplane-operator/api/v1alpha1"
	reconcilekit "github.com/weftplane/weftplane-operator/internal/reconcile"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

var digestB64 = "sha256:" + strings.Repeat("b", 64)

func supportScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(s))
	utilruntime.Must(agentsv1alpha1.AddToScheme(s))
	return s
}

func supportClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	return fake.NewClientBuilder().
		WithScheme(supportScheme(t)).
		WithStatusSubresource(
			&agentsv1alpha1.AgentRelease{},
			&agentsv1alpha1.AgentDefinition{},
			&agentsv1alpha1.AgentSkill{},
			&agentsv1alpha1.AgentPrompt{},
			&agentsv1alpha1.MCPArtifact{},
		).
		WithObjects(objs...).
		Build()
}

func supportRecorder() record.EventRecorder { return record.NewFakeRecorder(32) }

func supportReq(ns, name string) reconcile.Request {
	return reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: name}}
}

func artifactSkill(pinned bool) *agentsv1alpha1.AgentSkill {
	s := &agentsv1alpha1.AgentSkill{
		ObjectMeta: metav1.ObjectMeta{Name: "triage", Namespace: "default", Generation: 1},
		Spec: agentsv1alpha1.AgentSkillSpec{
			Source: agentsv1alpha1.AgentSkillSource{Artifact: &agentsv1alpha1.ArtifactRef{
				Repository: "ghcr.io/weftplane/skills", Digest: digestB64,
			}},
		},
	}
	if pinned {
		s.Annotations = map[string]string{agentsv1alpha1.AnnDigest: digestB64}
	}
	return s
}

func TestAgentSkillArtifactPinEnforced(t *testing.T) {
	ctx := context.Background()
	req := supportReq("default", "triage")

	r := &AgentSkillReconciler{Client: supportClient(t, artifactSkill(false)), Scheme: supportScheme(t), Recorder: supportRecorder()}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatal(err)
	}
	skill := &agentsv1alpha1.AgentSkill{}
	if err := r.Get(ctx, req.NamespacedName, skill); err != nil {
		t.Fatal(err)
	}
	if rc := findCondition(skill.Status.Conditions, agentsv1alpha1.ConditionReady); rc == nil || rc.Reason != reconcilekit.ReasonDigestUnpinned {
		t.Errorf("unpinned skill Ready = %+v, want reason DigestUnpinned", rc)
	}

	r = &AgentSkillReconciler{Client: supportClient(t, artifactSkill(true)), Scheme: supportScheme(t), Recorder: supportRecorder()}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatal(err)
	}
	skill = &agentsv1alpha1.AgentSkill{}
	if err := r.Get(ctx, req.NamespacedName, skill); err != nil {
		t.Fatal(err)
	}
	if rc := findCondition(skill.Status.Conditions, agentsv1alpha1.ConditionReady); rc == nil || rc.Status != metav1.ConditionTrue {
		t.Errorf("pinned skill Ready = %+v, want True", rc)
	}
	if skill.Status.ResolvedDigest != digestB64 {
		t.Errorf("resolvedDigest = %q, want the artifact digest", skill.Status.ResolvedDigest)
	}
}

func TestAgentSkillInlinePinFormatChecked(t *testing.T) {
	ctx := context.Background()
	req := supportReq("default", "inline")
	inline := &agentsv1alpha1.AgentSkill{
		ObjectMeta: metav1.ObjectMeta{Name: "inline", Namespace: "default", Generation: 1},
		Spec: agentsv1alpha1.AgentSkillSpec{
			Source: agentsv1alpha1.AgentSkillSource{Inline: &agentsv1alpha1.InlineSkill{Procedure: "step"}},
		},
	}

	// Absent annotation: refused (C2a requires the pin even for embodied content).
	r := &AgentSkillReconciler{Client: supportClient(t, inline.DeepCopy()), Scheme: supportScheme(t), Recorder: supportRecorder()}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatal(err)
	}
	skill := &agentsv1alpha1.AgentSkill{}
	_ = r.Get(ctx, req.NamespacedName, skill)
	if rc := findCondition(skill.Status.Conditions, agentsv1alpha1.ConditionReady); rc == nil || rc.Status != metav1.ConditionFalse {
		t.Errorf("inline skill without annotation: Ready = %+v, want False", rc)
	}

	// Well-formed pin of the embodied content: Ready.
	inline.Annotations = map[string]string{agentsv1alpha1.AnnDigest: digestB64}
	r = &AgentSkillReconciler{Client: supportClient(t, inline), Scheme: supportScheme(t), Recorder: supportRecorder()}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatal(err)
	}
	skill = &agentsv1alpha1.AgentSkill{}
	_ = r.Get(ctx, req.NamespacedName, skill)
	if rc := findCondition(skill.Status.Conditions, agentsv1alpha1.ConditionReady); rc == nil || rc.Status != metav1.ConditionTrue {
		t.Errorf("inline skill with format-checked pin: Ready = %+v, want True", rc)
	}
}

func definitionFixture() (*agentsv1alpha1.AgentDefinition, *agentsv1alpha1.AgentSkill) {
	def := &agentsv1alpha1.AgentDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "helper", Namespace: "default", Generation: 2},
		Spec: agentsv1alpha1.AgentDefinitionSpec{
			ModelProfile: agentsv1alpha1.ModelProfile{Provider: "Gateway", Model: "m1"},
			Instructions: agentsv1alpha1.Instructions{Inline: ptrTo("Be helpful.")},
			Skills:       []agentsv1alpha1.PinnedRef{{Ref: agentsv1alpha1.ObjectDigestRef{Name: "triage", Digest: digestB64}}},
		},
	}
	return def, artifactSkill(true)
}

func ptrTo(s string) *string { return &s }

func TestAgentDefinitionResolvesRefs(t *testing.T) {
	def, skill := definitionFixture()
	r := &AgentDefinitionReconciler{
		Client:   supportClient(t, def, skill),
		Scheme:   supportScheme(t),
		Recorder: supportRecorder(),
	}
	ctx := context.Background()
	if _, err := r.Reconcile(ctx, supportReq("default", "helper")); err != nil {
		t.Fatal(err)
	}
	got := &agentsv1alpha1.AgentDefinition{}
	if err := r.Get(ctx, supportReq("default", "helper").NamespacedName, got); err != nil {
		t.Fatal(err)
	}
	if rc := findCondition(got.Status.Conditions, agentsv1alpha1.ConditionReady); rc == nil || rc.Reason != "RefsResolved" {
		t.Errorf("Ready = %+v, want RefsResolved", rc)
	}
	if len(got.Status.ResolvedRefs) != 1 || got.Status.ResolvedRefs[0].Name != "triage" {
		t.Errorf("resolvedRefs = %+v", got.Status.ResolvedRefs)
	}
}

func TestAgentDefinitionDigestMismatch(t *testing.T) {
	def, skill := definitionFixture()
	def.Spec.Skills[0].Ref.Digest = "sha256:" + strings.Repeat("c", 64)
	r := &AgentDefinitionReconciler{
		Client:   supportClient(t, def, skill),
		Scheme:   supportScheme(t),
		Recorder: supportRecorder(),
	}
	if _, err := r.Reconcile(context.Background(), supportReq("default", "helper")); err != nil {
		t.Fatal(err)
	}
	got := &agentsv1alpha1.AgentDefinition{}
	if err := r.Get(context.Background(), supportReq("default", "helper").NamespacedName, got); err != nil {
		t.Fatal(err)
	}
	if rc := findCondition(got.Status.Conditions, agentsv1alpha1.ConditionReady); rc == nil || rc.Reason != reconcilekit.ReasonDigestMismatch {
		t.Errorf("Ready = %+v, want DigestMismatch", rc)
	}
}

func TestAgentDefinitionMissingRef(t *testing.T) {
	def, _ := definitionFixture() // skill not created
	r := &AgentDefinitionReconciler{
		Client:   supportClient(t, def),
		Scheme:   supportScheme(t),
		Recorder: supportRecorder(),
	}
	if _, err := r.Reconcile(context.Background(), supportReq("default", "helper")); err != nil {
		t.Fatal(err)
	}
	got := &agentsv1alpha1.AgentDefinition{}
	if err := r.Get(context.Background(), supportReq("default", "helper").NamespacedName, got); err != nil {
		t.Fatal(err)
	}
	if rc := findCondition(got.Status.Conditions, agentsv1alpha1.ConditionReady); rc == nil || rc.Status != metav1.ConditionFalse {
		t.Errorf("Ready = %+v, want False when a ref is missing", rc)
	}
}

func imageMCP(ann string) *agentsv1alpha1.MCPArtifact {
	m := &agentsv1alpha1.MCPArtifact{
		ObjectMeta: metav1.ObjectMeta{Name: "weather", Namespace: "default", UID: "uid-mcp", Generation: 1},
		Spec: agentsv1alpha1.MCPArtifactSpec{
			Transport: "streamable-http",
			Source: agentsv1alpha1.MCPSource{Image: &agentsv1alpha1.MCPImageSource{
				Repository: "ghcr.io/weftplane/mcp-weather",
				Digest:     digestB64,
				Port:       8080,
			}},
		},
	}
	if ann != "" {
		m.Annotations = map[string]string{agentsv1alpha1.AnnDigest: ann}
	}
	return m
}

func TestMCPImageSourcePinGatesRendering(t *testing.T) {
	ctx := context.Background()
	req := supportReq("default", "weather")

	// Unpinned: no child is written.
	r := &MCPArtifactReconciler{Client: supportClient(t, imageMCP("")), Scheme: supportScheme(t), Recorder: supportRecorder()}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatal(err)
	}
	if err := r.Get(ctx, types.NamespacedName{Namespace: "default", Name: "weather"}, &appsv1.Deployment{}); err == nil {
		t.Error("deployment rendered for an unpinned image source (C1-class failure)")
	}
	mcp := &agentsv1alpha1.MCPArtifact{}
	_ = r.Get(ctx, req.NamespacedName, mcp)
	if rc := findCondition(mcp.Status.Conditions, agentsv1alpha1.ConditionReady); rc == nil || rc.Reason != reconcilekit.ReasonDigestUnpinned {
		t.Errorf("Ready = %+v, want DigestUnpinned", rc)
	}

	// Pinned: Deployment + Service rendered, endpoint + workload status set.
	r = &MCPArtifactReconciler{Client: supportClient(t, imageMCP(digestB64)), Scheme: supportScheme(t), Recorder: supportRecorder()}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatal(err)
	}
	dep := &appsv1.Deployment{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: "default", Name: "weather"}, dep); err != nil {
		t.Fatal(err)
	}
	if got := dep.Spec.Template.Spec.Containers[0].Image; got != "ghcr.io/weftplane/mcp-weather@"+digestB64 {
		t.Errorf("deployment image = %q", got)
	}
	svc := &corev1.Service{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: "default", Name: "weather"}, svc); err != nil {
		t.Fatal(err)
	}
	mcp = &agentsv1alpha1.MCPArtifact{}
	_ = r.Get(ctx, req.NamespacedName, mcp)
	if mcp.Status.Endpoint != "weather.default.svc:8080" {
		t.Errorf("endpoint = %q", mcp.Status.Endpoint)
	}
	if mcp.Status.Workload == nil || mcp.Status.Workload.Name != "weather" {
		t.Errorf("workload = %+v", mcp.Status.Workload)
	}
}

func TestMCPRemoteRequiresAnnotation(t *testing.T) {
	ctx := context.Background()
	req := supportReq("default", "remote")
	remote := &agentsv1alpha1.MCPArtifact{
		ObjectMeta: metav1.ObjectMeta{Name: "remote", Namespace: "default", Generation: 1},
		Spec: agentsv1alpha1.MCPArtifactSpec{
			Transport: "streamable-http",
			Source:    agentsv1alpha1.MCPSource{Remote: &agentsv1alpha1.MCPRemoteSource{URL: "https://mcp.example.com"}},
		},
	}

	r := &MCPArtifactReconciler{Client: supportClient(t, remote.DeepCopy()), Scheme: supportScheme(t), Recorder: supportRecorder()}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatal(err)
	}
	mcp := &agentsv1alpha1.MCPArtifact{}
	_ = r.Get(ctx, req.NamespacedName, mcp)
	if rc := findCondition(mcp.Status.Conditions, agentsv1alpha1.ConditionReady); rc == nil || rc.Status != metav1.ConditionFalse {
		t.Errorf("remote without annotation: Ready = %+v, want False", rc)
	}

	remote.Annotations = map[string]string{agentsv1alpha1.AnnDigest: digestB64}
	r = &MCPArtifactReconciler{Client: supportClient(t, remote), Scheme: supportScheme(t), Recorder: supportRecorder()}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatal(err)
	}
	mcp = &agentsv1alpha1.MCPArtifact{}
	_ = r.Get(ctx, req.NamespacedName, mcp)
	if mcp.Status.Endpoint != "https://mcp.example.com" {
		t.Errorf("endpoint = %q, want the remote URL", mcp.Status.Endpoint)
	}
	if mcp.Status.Workload != nil {
		t.Error("remote MCP must not deploy a workload")
	}
}

func TestMCPDeleteDrainsChildren(t *testing.T) {
	mcp := imageMCP(digestB64)
	mcp.Finalizers = []string{agentsv1alpha1.FinalizerCleanup}
	mcp.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	r := &MCPArtifactReconciler{
		Client: supportClient(t, mcp,
			&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "weather", Namespace: "default", UID: "d1"}},
			&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "weather", Namespace: "default", UID: "s1"}},
		),
		Scheme:   supportScheme(t),
		Recorder: supportRecorder(),
	}
	ctx := context.Background()
	res, err := r.Reconcile(ctx, supportReq("default", "weather"))
	if err != nil {
		t.Fatal(err)
	}
	if res.RequeueAfter == 0 {
		t.Fatal("expected a requeue while children delete")
	}
	if _, err := r.Reconcile(ctx, supportReq("default", "weather")); err != nil {
		t.Fatal(err)
	}
	if err := r.Get(ctx, types.NamespacedName{Namespace: "default", Name: "weather"}, &appsv1.Deployment{}); err == nil {
		t.Error("deployment survived drain")
	}
	if err := r.Get(ctx, types.NamespacedName{Namespace: "default", Name: "weather"}, &corev1.Service{}); err == nil {
		t.Error("service survived drain")
	}
}

// supportCond is findCond for the supporting kinds: fetch obj by key and
// return its condition of condType (nil when absent).
func supportCond(t *testing.T, c client.Client, key types.NamespacedName, condType string, obj client.Object) *metav1.Condition {
	t.Helper()
	if err := c.Get(context.Background(), key, obj); err != nil {
		t.Fatalf("get %T: %v", obj, err)
	}
	var conds []metav1.Condition
	switch v := obj.(type) {
	case *agentsv1alpha1.MCPArtifact:
		conds = v.Status.Conditions
	case *agentsv1alpha1.AgentDefinition:
		conds = v.Status.Conditions
	default:
		t.Fatalf("unsupported kind %T", obj)
	}
	for i := range conds {
		if conds[i].Type == condType {
			return &conds[i]
		}
	}
	return nil
}

func weatherObj() client.Object     { return &agentsv1alpha1.MCPArtifact{} }
func sampleAgentObj() client.Object { return &agentsv1alpha1.AgentDefinition{} }

func imageArtifact() *agentsv1alpha1.MCPArtifact {
	m := &agentsv1alpha1.MCPArtifact{
		ObjectMeta: metav1.ObjectMeta{Name: "weather", Namespace: "default", Generation: 1},
		Spec: agentsv1alpha1.MCPArtifactSpec{
			Source: agentsv1alpha1.MCPSource{Image: &agentsv1alpha1.MCPImageSource{
				Repository: "registry.internal/weft/mcp-weather",
				Digest:     digestB64,
				Port:       8080,
			}},
			Transport: "streamable-http",
		},
	}
	m.Annotations = map[string]string{agentsv1alpha1.AnnDigest: digestB64}
	return m
}

func withPolicyCondition(cond metav1.Condition) func(client.Object) {
	return func(o client.Object) {
		switch v := o.(type) {
		case *agentsv1alpha1.MCPArtifact:
			v.Status.StatusCommon.Conditions = append(v.Status.StatusCommon.Conditions, cond)
		case *agentsv1alpha1.AgentDefinition:
			v.Status.StatusCommon.Conditions = append(v.Status.StatusCommon.Conditions, cond)
		}
	}
}

func TestMCPArtifactPolicyBlocked(t *testing.T) {
	ctx := context.Background()
	mcp := imageArtifact()
	mcp.Status.StatusCommon.Conditions = []metav1.Condition{{
		Type: agentsv1alpha1.ConditionPolicyCompliant, Status: metav1.ConditionFalse,
		Reason: "Denied", LastTransitionTime: metav1.Now(),
	}}
	r := &MCPArtifactReconciler{Client: supportClient(t, mcp), Scheme: supportScheme(t), Recorder: supportRecorder()}
	if _, err := r.Reconcile(ctx, supportReq("default", "weather")); err != nil {
		t.Fatal(err)
	}
	var got agentsv1alpha1.MCPArtifact
	if err := r.Get(ctx, supportReq("default", "weather").NamespacedName, &got); err != nil {
		t.Fatal(err)
	}
	if rc := supportCond(t, r.Client, supportReq("default", "weather").NamespacedName, agentsv1alpha1.ConditionReady, weatherObj()); rc == nil || rc.Reason != reconcilekit.ReasonPolicyBlocked {
		t.Errorf("Ready reason = %+v, want PolicyBlocked", rc)
	}
	if got.Status.Endpoint != "" || got.Status.Workload != nil {
		t.Errorf("denied artifact reports endpoint=%q workload=%+v, want none", got.Status.Endpoint, got.Status.Workload)
	}
	if err := r.Get(ctx, types.NamespacedName{Namespace: "default", Name: "weather"}, &appsv1.Deployment{}); err == nil {
		t.Error("denied artifact must render no deployment")
	}
	if err := r.Get(ctx, types.NamespacedName{Namespace: "default", Name: "weather"}, &corev1.Service{}); err == nil {
		t.Error("denied artifact must render no service")
	}
}

func TestMCPArtifactPolicyGateWaits(t *testing.T) {
	ctx := context.Background()
	mcp := imageArtifact()
	r := &MCPArtifactReconciler{Client: supportClient(t, mcp), Scheme: supportScheme(t), Recorder: supportRecorder(), PolicyGate: true}
	if _, err := r.Reconcile(ctx, supportReq("default", "weather")); err != nil {
		t.Fatal(err)
	}
	if rc := supportCond(t, r.Client, supportReq("default", "weather").NamespacedName, agentsv1alpha1.ConditionReady, weatherObj()); rc == nil || rc.Reason != reconcilekit.ReasonPolicyBlocked {
		t.Errorf("Ready reason = %+v, want PolicyBlocked while the gate has not decided", rc)
	}
	if err := r.Get(ctx, types.NamespacedName{Namespace: "default", Name: "weather"}, &appsv1.Deployment{}); err == nil {
		t.Error("undecided gate must render no deployment")
	}
}

func TestMCPArtifactPolicyCompliantRenders(t *testing.T) {
	ctx := context.Background()
	mcp := imageArtifact()
	mcp.Status.StatusCommon.Conditions = []metav1.Condition{{
		Type: agentsv1alpha1.ConditionPolicyCompliant, Status: metav1.ConditionTrue,
		Reason: "PolicyAllowed", LastTransitionTime: metav1.Now(),
	}}
	r := &MCPArtifactReconciler{Client: supportClient(t, mcp), Scheme: supportScheme(t), Recorder: supportRecorder(), PolicyGate: true}
	if _, err := r.Reconcile(ctx, supportReq("default", "weather")); err != nil {
		t.Fatal(err)
	}
	if rc := supportCond(t, r.Client, supportReq("default", "weather").NamespacedName, agentsv1alpha1.ConditionReady, weatherObj()); rc == nil || rc.Reason != "Deployed" {
		t.Errorf("Ready reason = %+v, want Deployed under an explicit allow", rc)
	}
	if err := r.Get(ctx, types.NamespacedName{Namespace: "default", Name: "weather"}, &appsv1.Deployment{}); err != nil {
		t.Errorf("allowed artifact must render its deployment: %v", err)
	}
}

func TestMCPArtifactNoGateRendersWithoutDecision(t *testing.T) {
	ctx := context.Background()
	mcp := imageArtifact()
	r := &MCPArtifactReconciler{Client: supportClient(t, mcp), Scheme: supportScheme(t), Recorder: supportRecorder()}
	if _, err := r.Reconcile(ctx, supportReq("default", "weather")); err != nil {
		t.Fatal(err)
	}
	if rc := supportCond(t, r.Client, supportReq("default", "weather").NamespacedName, agentsv1alpha1.ConditionReady, weatherObj()); rc == nil || rc.Reason != "Deployed" {
		t.Errorf("Ready reason = %+v, want Deployed without enforcement (identical to AgentRelease)", rc)
	}
}

func minimalDefinition() *agentsv1alpha1.AgentDefinition {
	inline := "You are a sample agent."
	return &agentsv1alpha1.AgentDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "sample-agent", Namespace: "default", Generation: 1},
		Spec: agentsv1alpha1.AgentDefinitionSpec{
			ModelProfile: agentsv1alpha1.ModelProfile{Model: "claude-sonnet-4", Provider: "Gateway"},
			Instructions: agentsv1alpha1.Instructions{Inline: &inline},
		},
	}
}

func TestAgentDefinitionPolicyBlocked(t *testing.T) {
	ctx := context.Background()
	def := minimalDefinition()
	def.Status.StatusCommon.Conditions = []metav1.Condition{{
		Type: agentsv1alpha1.ConditionPolicyCompliant, Status: metav1.ConditionFalse,
		Reason: "Denied", LastTransitionTime: metav1.Now(),
	}}
	r := &AgentDefinitionReconciler{Client: supportClient(t, def), Scheme: supportScheme(t), Recorder: supportRecorder()}
	if _, err := r.Reconcile(ctx, supportReq("default", "sample-agent")); err != nil {
		t.Fatal(err)
	}
	if rc := supportCond(t, r.Client, supportReq("default", "sample-agent").NamespacedName, agentsv1alpha1.ConditionReady, sampleAgentObj()); rc == nil || rc.Reason != reconcilekit.ReasonPolicyBlocked {
		t.Errorf("Ready reason = %+v, want PolicyBlocked", rc)
	}
	var got agentsv1alpha1.AgentDefinition
	if err := r.Get(ctx, supportReq("default", "sample-agent").NamespacedName, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Status.ResolvedRefs) != 0 {
		t.Errorf("denied definition reports %d resolved refs, want none", len(got.Status.ResolvedRefs))
	}
}

func TestAgentDefinitionPolicyGateWaits(t *testing.T) {
	ctx := context.Background()
	def := minimalDefinition()
	r := &AgentDefinitionReconciler{Client: supportClient(t, def), Scheme: supportScheme(t), Recorder: supportRecorder(), PolicyGate: true}
	if _, err := r.Reconcile(ctx, supportReq("default", "sample-agent")); err != nil {
		t.Fatal(err)
	}
	if rc := supportCond(t, r.Client, supportReq("default", "sample-agent").NamespacedName, agentsv1alpha1.ConditionReady, sampleAgentObj()); rc == nil || rc.Reason != reconcilekit.ReasonPolicyBlocked {
		t.Errorf("Ready reason = %+v, want PolicyBlocked while the gate has not decided", rc)
	}
}

func TestAgentDefinitionPolicyCompliantResolves(t *testing.T) {
	ctx := context.Background()
	def := minimalDefinition()
	def.Status.StatusCommon.Conditions = []metav1.Condition{{
		Type: agentsv1alpha1.ConditionPolicyCompliant, Status: metav1.ConditionTrue,
		Reason: "PolicyAllowed", LastTransitionTime: metav1.Now(),
	}}
	r := &AgentDefinitionReconciler{Client: supportClient(t, def), Scheme: supportScheme(t), Recorder: supportRecorder(), PolicyGate: true}
	if _, err := r.Reconcile(ctx, supportReq("default", "sample-agent")); err != nil {
		t.Fatal(err)
	}
	if rc := supportCond(t, r.Client, supportReq("default", "sample-agent").NamespacedName, agentsv1alpha1.ConditionReady, sampleAgentObj()); rc == nil || rc.Reason != "RefsResolved" {
		t.Errorf("Ready reason = %+v, want RefsResolved under an explicit allow", rc)
	}
}
