package webhook

import (
	"context"
	"errors"
	"strings"
	"testing"

	agentsv1alpha1 "github.com/weftplane/weftplane-operator/api/v1alpha1"
	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

func statusContext() context.Context {
	return admission.NewContextWithRequest(context.Background(), admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{SubResource: "status"},
	})
}

var pin = "sha256:" + strings.Repeat("a", 64)

func testScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(s))
	utilruntime.Must(agentsv1alpha1.AddToScheme(s))
	return s
}

func readerWith(t *testing.T, objs ...client.Object) client.Reader {
	t.Helper()
	return fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(objs...).Build()
}

func TestDigestAnnotationMatrix(t *testing.T) {
	cases := []struct {
		name     string
		ann      map[string]string
		expected string
		wantErr  bool
	}{
		{"absent", nil, pin, true},
		{"absent format-only", nil, "", true},
		{"malformed", map[string]string{agentsv1alpha1.AnnDigest: "v1"}, pin, true},
		{"bare non-digest rejected (C2a)", map[string]string{agentsv1alpha1.AnnDigest: "v1"}, "", true},
		{"equal", map[string]string{agentsv1alpha1.AnnDigest: pin}, pin, false},
		{"mismatch", map[string]string{agentsv1alpha1.AnnDigest: pin}, "sha256:" + strings.Repeat("b", 64), true},
		{"format-only ok", map[string]string{agentsv1alpha1.AnnDigest: pin}, "", false},
		{"uppercase rejected", map[string]string{agentsv1alpha1.AnnDigest: "sha256:" + strings.Repeat("A", 64)}, "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := digestAnnotation(tc.ann, tc.expected, nil)
			if (err != nil) != tc.wantErr {
				t.Fatalf("digestAnnotation = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

func TestValidateRelease(t *testing.T) {
	ctx := context.Background()
	v := &Validators{Reader: readerWith(t,
		&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "agent-sa", Namespace: "default"}})}

	rel := func(saName, ann string) *agentsv1alpha1.AgentRelease {
		r := &agentsv1alpha1.AgentRelease{
			ObjectMeta: metav1.ObjectMeta{Name: "r1", Namespace: "default"},
			Spec: agentsv1alpha1.AgentReleaseSpec{
				Artifact: agentsv1alpha1.ArtifactRef{Repository: "ghcr.io/weftplane/agents", Digest: pin},
			},
		}
		r.Spec.Runtime.ServiceAccountName = saName
		if ann != "" {
			r.Annotations = map[string]string{agentsv1alpha1.AnnDigest: ann}
		}
		return r
	}

	if err := v.validateRelease(ctx, nil, rel("", pin)); err != nil {
		t.Fatalf("valid release rejected: %v", err)
	}
	if err := v.validateRelease(ctx, nil, rel("agent-sa", pin)); err != nil {
		t.Fatalf("release with resolvable SA rejected: %v", err)
	}
	if err := v.validateRelease(ctx, nil, rel("ghost", pin)); err == nil {
		t.Error("unresolvable serviceAccountName accepted")
	}
	if err := v.validateRelease(ctx, nil, rel("", "sha256:"+strings.Repeat("b", 64))); err == nil {
		t.Error("annotation/spec digest mismatch accepted")
	}

	// Fleet-revision monotonicity.
	old := rel("", pin)
	old.Status.AppliedFleetRevision = 42
	fleeted := rel("", pin)
	fleeted.Annotations[agentsv1alpha1.AnnFleetRevision] = "41"
	if err := v.validateRelease(ctx, old, fleeted); err == nil {
		t.Error("fleet-revision regression accepted")
	}
	if err := v.validateRelease(ctx, old, rel("", pin)); err == nil {
		t.Error("fleet-revision strip accepted")
	}
	equal := rel("", pin)
	equal.Annotations[agentsv1alpha1.AnnFleetRevision] = "42"
	if err := v.validateRelease(ctx, old, equal); err != nil {
		t.Fatalf("fleet-revision equal re-apply rejected: %v", err)
	}

	// Status-subresource writes skip digest/annotation checks (a legacy object
	// with a stale, malformed, or missing pin must still persist controller
	// status) and external ServiceAccount reads, but retain fleet-revision
	// monotonicity.
	statusCtx := statusContext()
	ghostOld, ghostNew := rel("ghost", pin), rel("ghost", pin)
	if err := v.validateRelease(statusCtx, ghostOld, ghostNew); err != nil {
		t.Fatalf("status write refused after SA deletion: %v", err)
	}
	for _, tc := range []struct {
		name string
		ann  string
	}{
		{"mismatched digest", "sha256:" + strings.Repeat("b", 64)},
		{"malformed digest", "v1"},
		{"missing digest", ""},
	} {
		legacyOld, legacyNew := rel("", tc.ann), rel("", tc.ann)
		if err := v.validateRelease(statusCtx, legacyOld, legacyNew); err != nil {
			t.Fatalf("status write with legacy %s refused: %v", tc.name, err)
		}
	}
	statusOld := rel("", pin)
	statusOld.Status.AppliedFleetRevision = 42
	statusRegressed := rel("", pin)
	statusRegressed.Annotations[agentsv1alpha1.AnnFleetRevision] = "41"
	if err := v.validateRelease(statusCtx, statusOld, statusRegressed); err == nil {
		t.Error("status write fleet-revision regression accepted")
	}
}

func TestValidateSkillPinForms(t *testing.T) {
	inline := func(ann string) *agentsv1alpha1.AgentSkill {
		s := &agentsv1alpha1.AgentSkill{
			ObjectMeta: metav1.ObjectMeta{Name: "s", Namespace: "default"},
			Spec: agentsv1alpha1.AgentSkillSpec{
				Source: agentsv1alpha1.AgentSkillSource{Inline: &agentsv1alpha1.InlineSkill{Procedure: "p"}},
			},
		}
		if ann != "" {
			s.Annotations = map[string]string{agentsv1alpha1.AnnDigest: ann}
		}
		return s
	}
	if err := validateSkill(inline(pin)); err != nil {
		t.Fatalf("inline skill with a well-formed pin rejected: %v", err)
	}
	if err := validateSkill(inline("v1")); err == nil {
		t.Error("bare non-digest annotation accepted (C2a)")
	}
	if err := validateSkill(inline("")); err == nil {
		t.Error("inline skill without annotation accepted")
	}

	art := func(digest, ann string) *agentsv1alpha1.AgentSkill {
		s := &agentsv1alpha1.AgentSkill{
			ObjectMeta: metav1.ObjectMeta{Name: "s", Namespace: "default"},
			Spec: agentsv1alpha1.AgentSkillSpec{Source: agentsv1alpha1.AgentSkillSource{
				Artifact: &agentsv1alpha1.ArtifactRef{Repository: "ghcr.io/weftplane/skills", Digest: digest},
			}},
		}
		if ann != "" {
			s.Annotations = map[string]string{agentsv1alpha1.AnnDigest: ann}
		}
		return s
	}
	if err := validateSkill(art(pin, pin)); err != nil {
		t.Fatalf("artifact skill with equal pin rejected: %v", err)
	}
	if err := validateSkill(art(pin, "sha256:"+strings.Repeat("b", 64))); err == nil {
		t.Error("artifact skill with mismatched pin accepted")
	}
}

func TestValidatePromptPlaceholders(t *testing.T) {
	prompt := func(template string, variables ...string) *agentsv1alpha1.AgentPrompt {
		p := &agentsv1alpha1.AgentPrompt{
			ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "default"},
			Spec: agentsv1alpha1.AgentPromptSpec{
				Source: agentsv1alpha1.AgentPromptSource{
					Inline: &agentsv1alpha1.InlinePrompt{
						Templates: []agentsv1alpha1.PromptTemplate{{Name: "user", Template: template}},
					},
				},
			},
		}
		p.Annotations = map[string]string{agentsv1alpha1.AnnDigest: pin}
		for _, v := range variables {
			p.Spec.Variables = append(p.Spec.Variables, agentsv1alpha1.ParameterDef{Name: v})
		}
		return p
	}

	if err := validatePrompt(prompt("Hello {{.name}}, {{ .city }}!", "name", "city")); err != nil {
		t.Fatalf("declared placeholders rejected: %v", err)
	}
	if err := validatePrompt(prompt("Hello {{.missing}}!", "name")); err == nil {
		t.Error("undeclared placeholder accepted (C2: placeholders ⊆ variables)")
	}
	if err := validatePrompt(prompt("No placeholders")); err != nil {
		t.Fatalf("template without placeholders rejected: %v", err)
	}
}

func TestValidateMCP(t *testing.T) {
	image := func(ann string) *agentsv1alpha1.MCPArtifact {
		m := &agentsv1alpha1.MCPArtifact{
			ObjectMeta: metav1.ObjectMeta{Name: "m", Namespace: "default"},
			Spec: agentsv1alpha1.MCPArtifactSpec{
				Transport: "streamable-http",
				Source: agentsv1alpha1.MCPSource{Image: &agentsv1alpha1.MCPImageSource{
					Repository: "ghcr.io/weftplane/mcp", Digest: pin, Port: 8080,
				}},
			},
		}
		if ann != "" {
			m.Annotations = map[string]string{agentsv1alpha1.AnnDigest: ann}
		}
		return m
	}
	if err := validateMCP(image(pin)); err != nil {
		t.Fatalf("image MCP with equal pin rejected: %v", err)
	}
	if err := validateMCP(image("sha256:" + strings.Repeat("b", 64))); err == nil {
		t.Error("image MCP with mismatched pin accepted")
	}
	if err := validateMCP(image("")); err == nil {
		t.Error("image MCP without annotation accepted")
	}

	remote := &agentsv1alpha1.MCPArtifact{
		ObjectMeta: metav1.ObjectMeta{Name: "r", Namespace: "default"},
		Spec: agentsv1alpha1.MCPArtifactSpec{
			Transport: "streamable-http",
			Source:    agentsv1alpha1.MCPSource{Remote: &agentsv1alpha1.MCPRemoteSource{URL: "https://mcp.example.com"}},
		},
	}
	remote.Annotations = map[string]string{agentsv1alpha1.AnnDigest: pin}
	if err := validateMCP(remote); err != nil {
		t.Fatalf("remote MCP with format-only pin rejected: %v", err)
	}
	remote.Annotations = nil
	if err := validateMCP(remote); err == nil {
		t.Error("remote MCP without annotation accepted")
	}

	stdio := &agentsv1alpha1.MCPArtifact{
		ObjectMeta: metav1.ObjectMeta{Name: "s", Namespace: "default"},
		Spec: agentsv1alpha1.MCPArtifactSpec{
			Transport: "stdio",
			Source:    agentsv1alpha1.MCPSource{Stdio: &agentsv1alpha1.MCPStdioSource{Command: []string{"npx"}}},
		},
	}
	if err := validateMCP(stdio); err != nil {
		t.Fatalf("stdio MCP must be annotation-exempt: %v", err)
	}

	dup := image(pin)
	dup.Spec.Tools = []agentsv1alpha1.MCPTool{{Name: "t1"}, {Name: "t1"}}
	if err := validateMCP(dup); err == nil {
		t.Error("duplicate tool name accepted")
	}
}

func definitionFixtures() (def *agentsv1alpha1.AgentDefinition, mcp *agentsv1alpha1.MCPArtifact, skill *agentsv1alpha1.AgentSkill, sub *agentsv1alpha1.AgentDefinition) {
	mcp = &agentsv1alpha1.MCPArtifact{
		ObjectMeta: metav1.ObjectMeta{Name: "weather", Namespace: "default"},
		Spec: agentsv1alpha1.MCPArtifactSpec{
			Transport: "stdio",
			Source:    agentsv1alpha1.MCPSource{Stdio: &agentsv1alpha1.MCPStdioSource{Command: []string{"npx"}}},
			Tools:     []agentsv1alpha1.MCPTool{{Name: "get"}, {Name: "put"}},
		},
	}
	skill = &agentsv1alpha1.AgentSkill{
		ObjectMeta: metav1.ObjectMeta{Name: "triage", Namespace: "default"},
		Spec: agentsv1alpha1.AgentSkillSpec{Source: agentsv1alpha1.AgentSkillSource{
			Artifact: &agentsv1alpha1.ArtifactRef{Repository: "ghcr.io/weftplane/skills", Digest: pin},
		}},
	}
	skill.Annotations = map[string]string{agentsv1alpha1.AnnDigest: pin}
	sub = &agentsv1alpha1.AgentDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "helper", Namespace: "default"},
		Spec: agentsv1alpha1.AgentDefinitionSpec{
			ModelProfile: agentsv1alpha1.ModelProfile{Provider: "Gateway", Model: "m1"},
		},
	}
	def = &agentsv1alpha1.AgentDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "root", Namespace: "default"},
		Spec: agentsv1alpha1.AgentDefinitionSpec{
			ModelProfile: agentsv1alpha1.ModelProfile{Provider: "Gateway", Model: "m1"},
			Tools:        []agentsv1alpha1.ToolRef{{MCPRef: agentsv1alpha1.LocalObjectRef{Name: "weather"}, Tools: []string{"get"}}},
			Skills:       []agentsv1alpha1.PinnedRef{{Ref: agentsv1alpha1.ObjectDigestRef{Name: "triage", Digest: pin}}},
		},
	}
	return def, mcp, skill, sub
}

func TestValidateDefinition(t *testing.T) {
	ctx := context.Background()
	def, mcp, skill, sub := definitionFixtures()
	v := &Validators{Reader: readerWith(t, mcp, skill, sub)}
	if err := v.validateDefinition(ctx, def); err != nil {
		t.Fatalf("valid definition rejected: %v", err)
	}

	allow := def.DeepCopy()
	allow.Spec.Tools[0].Tools = []string{"get", "nope"}
	if err := v.validateDefinition(ctx, allow); err == nil {
		t.Error("allowlist violation accepted")
	}

	gone := def.DeepCopy()
	gone.Spec.Tools[0].MCPRef.Name = "ghost"
	if err := v.validateDefinition(ctx, gone); err == nil {
		t.Error("missing MCPArtifact accepted")
	}

	mismatch := def.DeepCopy()
	mismatch.Spec.Skills[0].Ref.Digest = "sha256:" + strings.Repeat("b", 64)
	if err := v.validateDefinition(ctx, mismatch); err == nil {
		t.Error("skill pin mismatch accepted")
	}

	missing := def.DeepCopy()
	missing.Spec.Skills[0].Ref.Name = "ghost"
	if err := v.validateDefinition(ctx, missing); err == nil {
		t.Error("missing skill accepted")
	}

	cycle := def.DeepCopy()
	cycle.Spec.SubAgents = []agentsv1alpha1.SubAgentRef{{Name: "helper"}}
	sub.Spec.SubAgents = []agentsv1alpha1.SubAgentRef{{Name: "root"}} // helper -> root: cycle
	v2 := &Validators{Reader: readerWith(t, mcp, skill, sub)}
	if err := v2.validateDefinition(ctx, cycle); err == nil {
		t.Error("sub-agent cycle reaching root accepted (D-op-11)")
	}

	// Status writes skip cross-resource reads (even with an empty reader) so a
	// definition's status is writable after its referenced objects are gone.
	dangling := def.DeepCopy()
	dangling.Status.ObservedGeneration = 2
	if err := (&Validators{Reader: readerWith(t)}).validateDefinition(statusContext(), dangling); err != nil {
		t.Fatalf("status write on definition refused: %v", err)
	}
}

type failingGetReader struct {
	client.Reader
	err error
}

func (f failingGetReader) Get(context.Context, client.ObjectKey, client.Object, ...client.GetOption) error {
	return f.err
}

// TestValidateDefinitionLookupErrors pins the D8 message contract: a dangling
// reference reports "does not exist" (never a trailing "<nil>" from
// IgnoreNotFound), while a non-NotFound lookup failure surfaces the real error.
func TestValidateDefinitionLookupErrors(t *testing.T) {
	ctx := context.Background()
	def, mcp, skill, _ := definitionFixtures()
	v := &Validators{Reader: readerWith(t, mcp, skill)}

	missingMCP := def.DeepCopy()
	missingMCP.Spec.Tools[0].MCPRef.Name = "ghost"
	err := v.validateDefinition(ctx, missingMCP)
	if err == nil {
		t.Fatal("missing MCPArtifact accepted")
	}
	if msg := err.Error(); !strings.Contains(msg, "referenced MCPArtifact does not exist") || strings.Contains(msg, "<nil>") {
		t.Fatalf("NotFound MCPArtifact message = %q, want does-not-exist without <nil>", msg)
	}

	broken := &Validators{Reader: failingGetReader{err: errors.New("forbidden reading MCPArtifacts")}}
	err = broken.validateDefinition(ctx, def)
	if err == nil {
		t.Fatal("MCPArtifact lookup failure treated as success")
	}
	if msg := err.Error(); !strings.Contains(msg, "referenced MCPArtifact lookup failed: forbidden reading MCPArtifacts") {
		t.Fatalf("non-NotFound MCPArtifact message = %q, want lookup failure with underlying error", msg)
	}

	missingSkill := def.DeepCopy()
	missingSkill.Spec.Skills[0].Ref.Name = "ghost"
	if err := v.validateDefinition(ctx, missingSkill); err == nil ||
		!strings.Contains(err.Error(), "referenced AgentSkill does not exist") || strings.Contains(err.Error(), "<nil>") {
		t.Fatalf("missing AgentSkill message = %v, want does-not-exist without <nil>", err)
	}

	missingPrompt := def.DeepCopy()
	missingPrompt.Spec.Prompts = []agentsv1alpha1.PinnedRef{{Ref: agentsv1alpha1.ObjectDigestRef{Name: "ghost", Digest: pin}}}
	if err := v.validateDefinition(ctx, missingPrompt); err == nil ||
		!strings.Contains(err.Error(), "referenced AgentPrompt does not exist") || strings.Contains(err.Error(), "<nil>") {
		t.Fatalf("missing AgentPrompt message = %v, want does-not-exist without <nil>", err)
	}

	missingSub := def.DeepCopy()
	missingSub.Spec.SubAgents = []agentsv1alpha1.SubAgentRef{{Name: "ghost"}}
	if err := v.validateDefinition(ctx, missingSub); err == nil ||
		!strings.Contains(err.Error(), `referenced AgentDefinition "ghost" does not exist`) || strings.Contains(err.Error(), "<nil>") {
		t.Fatalf("missing sub-agent message = %v, want does-not-exist without <nil>", err)
	}
}

// TestValidateDefinitionSandboxCarveOut: §5.7 sandbox-materialized
// definitions live in wp-sbx-* where the referenced objects intentionally do
// not exist (tools ride the Gateway MCP proxy); the DigestMismatch gate on
// the owning SandboxRun is their validation, so the cross-resource checks
// skip the namespace — with an EMPTY reader proving no ref is consulted.
func TestValidateDefinitionSandboxCarveOut(t *testing.T) {
	def, _, _, _ := definitionFixtures()
	def.Spec.SubAgents = []agentsv1alpha1.SubAgentRef{{Name: "ghost"}}
	def.Spec.Skills[0].Ref.Name = "ghost"
	def.Spec.Tools[0].MCPRef.Name = "ghost"
	def.Namespace = "wp-sbx-0198f3ac2b7c"

	v := &Validators{Reader: readerWith(t)} // nothing exists — the carve-out must not read
	if err := v.validateDefinition(context.Background(), def); err != nil {
		t.Fatalf("sandbox-materialized definition refused: %v", err)
	}

	outside := def.DeepCopy()
	outside.Namespace = "default"
	v2 := &Validators{Reader: readerWith(t)}
	if err := v2.validateDefinition(context.Background(), outside); err == nil {
		t.Error("the same dangling refs accepted outside a sandbox namespace")
	}
}

func TestPassThroughValidators(t *testing.T) {
	var p passThroughValidator[*agentsv1alpha1.AgentPolicy]
	var f passThroughValidator[*agentsv1alpha1.AgentFleet]
	obj := &agentsv1alpha1.AgentPolicy{}
	if _, err := p.ValidateCreate(context.Background(), obj); err != nil {
		t.Fatalf("policy pass-through denied: %v", err)
	}
	if _, err := p.ValidateUpdate(context.Background(), obj, obj); err != nil {
		t.Fatalf("policy pass-through denied: %v", err)
	}
	if _, err := p.ValidateDelete(context.Background(), obj); err != nil {
		t.Fatalf("policy pass-through denied: %v", err)
	}
	if _, err := f.ValidateCreate(context.Background(), &agentsv1alpha1.AgentFleet{}); err != nil {
		t.Fatalf("fleet pass-through denied: %v", err)
	}
}

func TestValidateWorkflow(t *testing.T) {
	steps := func(ss ...agentsv1alpha1.WorkflowStep) *agentsv1alpha1.AgentWorkflow {
		return &agentsv1alpha1.AgentWorkflow{
			ObjectMeta: metav1.ObjectMeta{Name: "w", Namespace: "default"},
			Spec:       agentsv1alpha1.AgentWorkflowSpec{Steps: ss},
		}
	}
	if err := validateWorkflow(steps(
		agentsv1alpha1.WorkflowStep{Name: "s1"},
		agentsv1alpha1.WorkflowStep{Name: "s2", DependsOn: []string{"s1"}},
	)); err != nil {
		t.Fatalf("valid DAG rejected: %v", err)
	}
	if err := validateWorkflow(steps(
		agentsv1alpha1.WorkflowStep{Name: "s1"},
		agentsv1alpha1.WorkflowStep{Name: "s1"},
	)); err == nil {
		t.Error("duplicate step names accepted")
	}
	if err := validateWorkflow(steps(
		agentsv1alpha1.WorkflowStep{Name: "s1", DependsOn: []string{"s2"}},
		agentsv1alpha1.WorkflowStep{Name: "s2"},
	)); err == nil {
		t.Error("forward dependsOn accepted (positional rule, §4.8)")
	}
	if err := validateWorkflow(steps(
		agentsv1alpha1.WorkflowStep{Name: "s1", DependsOn: []string{"ghost"}},
	)); err == nil {
		t.Error("dependsOn of a nonexistent step accepted")
	}
}
