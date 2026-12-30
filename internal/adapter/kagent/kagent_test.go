package kagent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"reflect"
	"strings"
	"testing"

	agentsv1alpha1 "github.com/weftplane/weftplane-operator/api/v1alpha1"
	"github.com/weftplane/weftplane-operator/internal/adapter"
	reconcilekit "github.com/weftplane/weftplane-operator/internal/reconcile"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	digestA = "sha256:" + "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	digestB = "sha256:" + "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	digestC = "sha256:" + "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
)

const harness = "wp-harness"

func testAdapter(t *testing.T) *Adapter {
	t.Helper()
	a, err := New(Options{HarnessName: harness})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// expectedMCName pins the §4.10 content-addressing: first 8 lowercase hex
// chars of sha256 over provider, model, and the release artifact digest; a
// Gateway profile adds the release name because its lease Secret is per-release.
func expectedMCName(provider, model, artifactDigest string, releaseName ...string) string {
	input := provider + "\n" + model + "\n" + artifactDigest
	if provider == "Gateway" && len(releaseName) > 0 {
		input += "\n" + releaseName[0]
	}
	sum := sha256.Sum256([]byte(input))
	return "wp-mc-" + hex.EncodeToString(sum[:4])
}

func fixture() adapter.RenderInput {
	release := &agentsv1alpha1.AgentRelease{
		ObjectMeta: metav1.ObjectMeta{Name: "r1", Namespace: "agents"},
		Spec: agentsv1alpha1.AgentReleaseSpec{
			Artifact: agentsv1alpha1.ArtifactRef{Repository: "ghcr.io/weftplane/bundles", Digest: digestC},
		},
	}
	def := &agentsv1alpha1.AgentDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "helper", Namespace: "agents"},
		Spec: agentsv1alpha1.AgentDefinitionSpec{
			Description: "helper agent",
			ModelProfile: agentsv1alpha1.ModelProfile{
				Provider:        "Anthropic",
				Model:           "m1",
				APIKeySecretRef: &agentsv1alpha1.SecretKeyRef{Name: "model-key", Key: "api-key"},
			},
			Instructions: agentsv1alpha1.Instructions{Inline: ptr("Be helpful.")},
			Tools: []agentsv1alpha1.ToolRef{
				{MCPRef: agentsv1alpha1.LocalObjectRef{Name: "weather"}, Tools: []string{"lookup"}},
				{MCPRef: agentsv1alpha1.LocalObjectRef{Name: "docs"}},
			},
			Skills:    []agentsv1alpha1.PinnedRef{{Ref: agentsv1alpha1.ObjectDigestRef{Name: "triage", Digest: digestA}}},
			Prompts:   []agentsv1alpha1.PinnedRef{{Ref: agentsv1alpha1.ObjectDigestRef{Name: "greeting", Digest: digestB}}},
			SubAgents: []agentsv1alpha1.SubAgentRef{{Name: "research"}},
		},
	}
	sub := def.DeepCopy()
	sub.Name = "research"
	sub.Spec.Description = "research sub"
	sub.Spec.Instructions = agentsv1alpha1.Instructions{Inline: ptr("Research things.")}
	sub.Spec.Tools = []agentsv1alpha1.ToolRef{{MCPRef: agentsv1alpha1.LocalObjectRef{Name: "weather"}, Tools: []string{"fetch"}}}
	sub.Spec.SubAgents = nil

	weather := agentsv1alpha1.MCPArtifact{
		ObjectMeta: metav1.ObjectMeta{Name: "weather", Namespace: "agents"},
		Spec: agentsv1alpha1.MCPArtifactSpec{
			Transport: "streamable-http",
			Source: agentsv1alpha1.MCPSource{Image: &agentsv1alpha1.MCPImageSource{
				Repository: "ghcr.io/weftplane/mcp-weather",
				Digest:     digestA,
				Port:       8080,
			}},
		},
	}
	docs := agentsv1alpha1.MCPArtifact{
		ObjectMeta: metav1.ObjectMeta{Name: "docs", Namespace: "agents"},
		Spec: agentsv1alpha1.MCPArtifactSpec{
			Transport:   "streamable-http",
			Description: "doc search",
			Source:      agentsv1alpha1.MCPSource{Remote: &agentsv1alpha1.MCPRemoteSource{URL: "https://docs.example.com/mcp"}},
		},
	}
	return adapter.RenderInput{
		Release:        release,
		Definition:     def,
		SubDefinitions: map[string]*agentsv1alpha1.AgentDefinition{"research": sub},
		Skills: map[string]*agentsv1alpha1.AgentSkill{
			"triage": {ObjectMeta: metav1.ObjectMeta{Name: "triage"}, Spec: agentsv1alpha1.AgentSkillSpec{
				Source: agentsv1alpha1.AgentSkillSource{Artifact: &agentsv1alpha1.ArtifactRef{
					Repository: "ghcr.io/weftplane/skills", Digest: digestA,
				}},
			}},
		},
		Prompts: map[string]*agentsv1alpha1.AgentPrompt{
			"greeting": {ObjectMeta: metav1.ObjectMeta{Name: "greeting"}, Spec: agentsv1alpha1.AgentPromptSpec{
				Source: agentsv1alpha1.AgentPromptSource{Inline: &agentsv1alpha1.InlinePrompt{
					Templates: []agentsv1alpha1.PromptTemplate{
						{Name: "system", Template: "Hello {{.name}}"},
						{Name: "closing", Template: "Bye."},
					},
				}},
			}},
		},
		MCPServers: []agentsv1alpha1.MCPArtifact{weather, docs},
	}
}

func ptr(s string) *string { return &s }

func childByName(children []client.Object, name string) client.Object {
	for _, o := range children {
		if o.GetName() == name {
			return o
		}
	}
	return nil
}

func mustNestedString(t *testing.T, obj map[string]interface{}, want string, fields ...string) {
	t.Helper()
	got, found, err := unstructured.NestedString(obj, fields...)
	if err != nil || !found || got != want {
		t.Errorf("path %v = %q (found=%v, err=%v), want %q", fields, got, found, err, want)
	}
}

func mustNestedMap(t *testing.T, obj map[string]interface{}, fields ...string) map[string]interface{} {
	t.Helper()
	got, found, err := unstructured.NestedMap(obj, fields...)
	if err != nil || !found {
		t.Fatalf("path %v missing (err=%v)", fields, err)
	}
	return got
}

func mustNestedSlice(t *testing.T, obj map[string]interface{}, fields ...string) []interface{} {
	t.Helper()
	got, found, err := unstructured.NestedSlice(obj, fields...)
	if err != nil || !found {
		t.Fatalf("path %v missing (err=%v)", fields, err)
	}
	return got
}

func TestAdapterIdentity(t *testing.T) {
	a := testAdapter(t)
	if a.Name() != "kagent" {
		t.Errorf("Name() = %q, want kagent", a.Name())
	}
	if !a.For("kagent") || a.For("custom-agent") {
		t.Error("For() does not match exactly the kagent runtime string")
	}
	if !a.NeedsBundle() {
		t.Error("kagent must consume resolved bundle metadata")
	}
}

func TestGoldenShape(t *testing.T) {
	a := testAdapter(t)
	children, err := a.Define(context.Background(), fixture())
	if err != nil {
		t.Fatal(err)
	}
	if len(children) != 6 {
		t.Fatalf("got %d children, want 6 (Agent, ModelConfig, 2 RemoteMCPServer, AgentTemplate, ConfigMap)", len(children))
	}

	agent, ok := childByName(children, "wp-r1").(*unstructured.Unstructured)
	if !ok {
		t.Fatal("Agent wp-r1 not rendered as unstructured")
	}
	if want := (schema.GroupVersionKind{Group: "api.kagent.dev", Version: "v1alpha3", Kind: "Agent"}); agent.GroupVersionKind() != want {
		t.Errorf("Agent GVK = %v, want %v", agent.GroupVersionKind(), want)
	}
	if agent.GetLabels()["app.kubernetes.io/managed-by"] != "weftplane-operator" {
		t.Error("Agent is missing the managed-by label")
	}
	mustNestedString(t, agent.Object, harness, "spec", "harnessRef", "name")
	mustNestedString(t, agent.Object, "Be helpful.", "spec", "template", "inline", "systemPrompt")
	mustNestedString(t, agent.Object, "helper agent", "spec", "template", "inline", "description")
	mcRef := mustNestedMap(t, agent.Object, "spec", "template", "inline", "modelConfig")
	if mcRef["name"] != expectedMCName("Anthropic", "m1", digestC) || mcRef["namespace"] != "agents" {
		t.Errorf("inline.modelConfig = %v", mcRef)
	}

	tools := mustNestedSlice(t, agent.Object, "spec", "template", "inline", "tools")
	if len(tools) != 3 {
		t.Fatalf("inline.tools = %v, want 3 entries (2 mcp + 1 subAgent)", tools)
	}
	docsTool, ok := tools[0].(map[string]interface{})["mcp"].(map[string]interface{})
	if !ok {
		t.Fatalf("tools[0] = %v, want an mcp entry", tools[0])
	}
	docsServer, ok := docsTool["server"].(map[string]interface{})
	if !ok || docsServer["kind"] != "RemoteMCPServer" || docsServer["name"] != "docs" {
		t.Errorf("tools[0].mcp.server = %v, want {kind: RemoteMCPServer, name: docs} (sorted first)", docsTool["server"])
	}
	if _, has := docsTool["tools"]; has {
		t.Error("docs has no allowlist; the tools key must be omitted")
	}
	weatherTool, ok := tools[1].(map[string]interface{})["mcp"].(map[string]interface{})
	if !ok {
		t.Fatalf("tools[1] = %v, want an mcp entry", tools[1])
	}
	weatherServer, ok := weatherTool["server"].(map[string]interface{})
	if !ok || weatherServer["kind"] != "RemoteMCPServer" || weatherServer["name"] != "weather" {
		t.Errorf("tools[1].mcp.server = %v, want {kind: RemoteMCPServer, name: weather}", weatherTool["server"])
	}
	if allow := weatherTool["tools"]; !reflect.DeepEqual(allow, []interface{}{"lookup"}) {
		t.Errorf("weather allowlist = %v, want [lookup]", allow)
	}
	subEntry, ok := tools[2].(map[string]interface{})["subAgent"].(map[string]interface{})
	if !ok || subEntry["name"] != "research" {
		t.Fatalf("tools[2] = %v, want subAgent research", tools[2])
	}
	if ref := subEntry["templateRef"].(map[string]interface{})["name"]; ref != "wp-r1-at-research" {
		t.Errorf("subAgent templateRef = %v", ref)
	}
	if desc := subEntry["description"]; desc != "Weftplane-managed sub-agent research" {
		t.Errorf("subAgent description = %v, want the synthesized required description", desc)
	}

	skills := mustNestedSlice(t, agent.Object, "spec", "template", "inline", "skills")
	if len(skills) != 1 {
		t.Fatalf("inline.skills = %v, want 1", skills)
	}
	skill := skills[0].(map[string]interface{})
	if skill["name"] != "triage" {
		t.Errorf("skill name = %v, want triage", skill["name"])
	}
	oci := skill["source"].(map[string]interface{})["artifact"].(map[string]interface{})["oci"]
	if oci != "ghcr.io/weftplane/skills@"+digestA {
		t.Errorf("skill oci = %v", oci)
	}

	pt := mustNestedMap(t, agent.Object, "spec", "template", "inline", "promptTemplate")
	dataSources := pt["dataSources"].([]interface{})
	if len(dataSources) != 1 {
		t.Fatalf("dataSources = %v, want 1", dataSources)
	}
	ds := dataSources[0].(map[string]interface{})
	if ds["name"] != "wp-r1-cfg" {
		t.Errorf("dataSource = %v, want name=wp-r1-cfg", ds)
	}
	if _, has := ds["alias"]; has {
		t.Errorf("dataSource carries alias %v; alias must be omitted so include() keys on the ConfigMap name", ds["alias"])
	}

	docsObj, ok := childByName(children, "docs").(*unstructured.Unstructured)
	if !ok {
		t.Fatal("RemoteMCPServer docs not rendered")
	}
	mustNestedString(t, docsObj.Object, "STREAMABLE_HTTP", "spec", "protocol")
	mustNestedString(t, docsObj.Object, "https://docs.example.com/mcp", "spec", "url")
	mustNestedString(t, docsObj.Object, "doc search", "spec", "description")
	weatherObj := childByName(children, "weather").(*unstructured.Unstructured)
	mustNestedString(t, weatherObj.Object, "STREAMABLE_HTTP", "spec", "protocol")
	mustNestedString(t, weatherObj.Object, "http://weather.agents.svc:8080", "spec", "url")
	mustNestedString(t, weatherObj.Object, "weftplane-managed MCP server weather", "spec", "description")

	mc, ok := childByName(children, expectedMCName("Anthropic", "m1", digestC)).(*unstructured.Unstructured)
	if !ok {
		t.Fatal("content-addressed ModelConfig not rendered")
	}
	mustNestedString(t, mc.Object, "Anthropic", "spec", "provider")
	mustNestedString(t, mc.Object, "m1", "spec", "model")
	mustNestedString(t, mc.Object, "model-key", "spec", "apiKeySecret")
	mustNestedString(t, mc.Object, "api-key", "spec", "apiKeySecretKey")
	if _, found, _ := unstructured.NestedString(mc.Object, "spec", "baseUrl"); found {
		t.Error("kagent ModelConfig has no top-level spec.baseUrl; BaseURL must live in the provider block")
	}

	at, ok := childByName(children, "wp-r1-at-research").(*unstructured.Unstructured)
	if !ok {
		t.Fatal("AgentTemplate wp-r1-at-research not rendered")
	}
	// AgentTemplateSpec fields are flat on spec (no template nesting).
	mustNestedString(t, at.Object, "Research things.", "spec", "systemPrompt")
	mustNestedString(t, at.Object, "research sub", "spec", "description")
	atMC := mustNestedMap(t, at.Object, "spec", "modelConfig")
	if atMC["name"] != expectedMCName("Anthropic", "m1", digestC) {
		t.Errorf("AgentTemplate modelConfig = %v", atMC)
	}
	atTools := mustNestedSlice(t, at.Object, "spec", "tools")
	if len(atTools) != 1 {
		t.Fatalf("AgentTemplate tools = %v, want 1", atTools)
	}
	atMCP := atTools[0].(map[string]interface{})["mcp"].(map[string]interface{})
	atServer, ok := atMCP["server"].(map[string]interface{})
	if !ok || atServer["kind"] != "RemoteMCPServer" || atServer["name"] != "weather" || !reflect.DeepEqual(atMCP["tools"], []interface{}{"fetch"}) {
		t.Errorf("AgentTemplate mcp entry = %v", atMCP)
	}

	cm, ok := childByName(children, "wp-r1-cfg").(*corev1.ConfigMap)
	if !ok {
		t.Fatal("prompt ConfigMap not rendered as typed corev1.ConfigMap")
	}
	if got := cm.Data["prompt-greeting"]; got != "Hello {{.name}}\nBye." {
		t.Errorf("prompt-greeting = %q, want joined template bodies", got)
	}
}

// F-1: the pinned CRD types promptTemplate.dataSources as a list-map keyed
// [name] — per-prompt entries all named wp-<release>-cfg are rejected as
// duplicates, which made any 2+-prompt definition uncreatable. One entry
// names the ConfigMap; both prompt bodies live under their own data keys.
func TestMultiPromptSingleDataSource(t *testing.T) {
	a := testAdapter(t)
	in := fixture()
	in.Definition.Spec.Prompts = append(in.Definition.Spec.Prompts,
		agentsv1alpha1.PinnedRef{Ref: agentsv1alpha1.ObjectDigestRef{Name: "farewell", Digest: digestA}})
	in.Prompts["farewell"] = &agentsv1alpha1.AgentPrompt{
		ObjectMeta: metav1.ObjectMeta{Name: "farewell"},
		Spec: agentsv1alpha1.AgentPromptSpec{Source: agentsv1alpha1.AgentPromptSource{Inline: &agentsv1alpha1.InlinePrompt{
			Templates: []agentsv1alpha1.PromptTemplate{{Name: "main", Template: "Farewell {{.name}}"}},
		}}},
	}
	children, err := a.Define(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	agent := childByName(children, "wp-r1").(*unstructured.Unstructured)
	ds := mustNestedSlice(t, agent.Object, "spec", "template", "inline", "promptTemplate", "dataSources")
	if len(ds) != 1 {
		t.Fatalf("dataSources = %v, want exactly 1 entry (list-map keyed [name])", ds)
	}
	entry := ds[0].(map[string]interface{})
	if entry["name"] != "wp-r1-cfg" {
		t.Errorf("dataSource name = %v, want wp-r1-cfg", entry["name"])
	}
	if _, has := entry["alias"]; has {
		t.Errorf("alias must be omitted so include() keys on the ConfigMap name")
	}
	cm := childByName(children, "wp-r1-cfg").(*corev1.ConfigMap)
	if got := cm.Data["prompt-greeting"]; got != "Hello {{.name}}\nBye." {
		t.Errorf("prompt-greeting = %q", got)
	}
	if got := cm.Data["prompt-farewell"]; got != "Farewell {{.name}}" {
		t.Errorf("prompt-farewell = %q", got)
	}
}

// F-2: sub-definition prompts were pre-fetched by resolveInputs but silently
// dropped. The pinned AgentTemplate CRD supports promptTemplate, so a sub's
// prompts render into it, sharing the release prompt ConfigMap.
func TestSubDefinitionPromptsRendered(t *testing.T) {
	a := testAdapter(t)
	in := fixture()
	in.Definition.Spec.Prompts = nil // only the sub references a prompt
	sub := in.SubDefinitions["research"]
	sub.Spec.Prompts = []agentsv1alpha1.PinnedRef{{Ref: agentsv1alpha1.ObjectDigestRef{Name: "briefing", Digest: digestA}}}
	in.Prompts["briefing"] = &agentsv1alpha1.AgentPrompt{
		ObjectMeta: metav1.ObjectMeta{Name: "briefing"},
		Spec: agentsv1alpha1.AgentPromptSpec{Source: agentsv1alpha1.AgentPromptSource{Inline: &agentsv1alpha1.InlinePrompt{
			Templates: []agentsv1alpha1.PromptTemplate{{Name: "main", Template: "Briefing: {{.topic}}"}},
		}}},
	}
	children, err := a.Define(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	agent := childByName(children, "wp-r1").(*unstructured.Unstructured)
	if _, found, _ := unstructured.NestedMap(agent.Object, "spec", "template", "inline", "promptTemplate"); found {
		t.Error("parent has no prompts; inline.promptTemplate must be absent")
	}
	at := childByName(children, "wp-r1-at-research").(*unstructured.Unstructured)
	ds := mustNestedSlice(t, at.Object, "spec", "promptTemplate", "dataSources")
	if len(ds) != 1 || ds[0].(map[string]interface{})["name"] != "wp-r1-cfg" {
		t.Fatalf("AgentTemplate dataSources = %v, want a single wp-r1-cfg entry", ds)
	}
	cm := childByName(children, "wp-r1-cfg").(*corev1.ConfigMap)
	if got := cm.Data["prompt-briefing"]; got != "Briefing: {{.topic}}" {
		t.Errorf("prompt-briefing = %q, want the sub-definition prompt body", got)
	}
}

// Parent and sub referencing the same AgentPrompt share one ConfigMap key —
// the prompt name is namespace-unique, so duplicate keys cannot arise.
func TestSharedPromptSingleKey(t *testing.T) {
	a := testAdapter(t)
	in := fixture()
	sub := in.SubDefinitions["research"]
	sub.Spec.Prompts = []agentsv1alpha1.PinnedRef{{Ref: agentsv1alpha1.ObjectDigestRef{Name: "greeting", Digest: digestB}}}
	children, err := a.Define(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	cm := childByName(children, "wp-r1-cfg").(*corev1.ConfigMap)
	if len(cm.Data) != 1 {
		t.Fatalf("ConfigMap data = %v, want exactly prompt-greeting", cm.Data)
	}
}

func TestDefineDeterministic(t *testing.T) {
	a := testAdapter(t)
	ctx := context.Background()

	kids1, err := a.Define(ctx, fixture())
	if err != nil {
		t.Fatal(err)
	}
	in2 := fixture()
	// Reverse the MCP slice: the adapter must sort, not trust input order.
	for i, j := 0, len(in2.MCPServers)-1; i < j; i, j = i+1, j-1 {
		in2.MCPServers[i], in2.MCPServers[j] = in2.MCPServers[j], in2.MCPServers[i]
	}
	kids2, err := a.Define(ctx, in2)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(kids1, kids2) {
		t.Fatal("two renders of identical input differ")
	}
}

func TestModelConfigNameStability(t *testing.T) {
	a := testAdapter(t)
	ctx := context.Background()
	name := expectedMCName("Anthropic", "m1", digestC)

	kids1, err := a.Define(ctx, fixture())
	if err != nil {
		t.Fatal(err)
	}
	kids2, err := a.Define(ctx, fixture())
	if err != nil {
		t.Fatal(err)
	}
	if childByName(kids1, name) == nil || childByName(kids2, name) == nil {
		t.Fatalf("ModelConfig %q not rendered consistently across identical inputs", name)
	}

	in := fixture()
	in.Release.Spec.Artifact.Digest = digestB
	kids3, err := a.Define(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if childByName(kids3, expectedMCName("Anthropic", "m1", digestB)) == nil {
		t.Error("a new artifact digest did not produce a new ModelConfig name")
	}
	if childByName(kids3, name) != nil {
		t.Error("the old ModelConfig name survived an artifact digest change")
	}
}

// modelConfigForProfile renders a fixture whose main and sub definitions both
// use the given profile, returning the content-addressed ModelConfig.
func modelConfigForProfile(t *testing.T, a *Adapter, p agentsv1alpha1.ModelProfile) *unstructured.Unstructured {
	t.Helper()
	in := fixture()
	in.Definition.Spec.ModelProfile = p
	in.SubDefinitions["research"].Spec.ModelProfile = p
	kids, err := a.Define(context.Background(), in)
	if err != nil {
		t.Fatalf("provider %s: %v", p.Provider, err)
	}
	mc, ok := childByName(kids, expectedMCName(p.Provider, p.Model, digestC, in.Release.Name)).(*unstructured.Unstructured)
	if !ok {
		t.Fatalf("provider %s: ModelConfig not rendered", p.Provider)
	}
	return mc
}

func TestBaseURLPlacement(t *testing.T) {
	a := testAdapter(t)
	// The v1.0.1 CRD has no top-level spec.baseUrl: BaseURL must land in the
	// provider block, named per provider (openAI/anthropic/gemini/mistral/
	// sapAICore → baseUrl, azureOpenAI → azureEndpoint, ollama → host).
	cases := []struct {
		provider string
		block    []string
		field    string
	}{
		{"OpenAI", []string{"spec", "openAI"}, "baseUrl"},
		{"Anthropic", []string{"spec", "anthropic"}, "baseUrl"},
		{"Gemini", []string{"spec", "gemini"}, "baseUrl"},
		{"Mistral", []string{"spec", "mistral"}, "baseUrl"},
		{"AzureOpenAI", []string{"spec", "azureOpenAI"}, "azureEndpoint"},
		{"Ollama", []string{"spec", "ollama"}, "host"},
		{"SAPAICore", []string{"spec", "sapAICore"}, "baseUrl"},
	}
	for _, tc := range cases {
		p := agentsv1alpha1.ModelProfile{Provider: tc.provider, Model: "m1", BaseURL: "https://proxy.example.com/v1"}
		mc := modelConfigForProfile(t, a, p)
		got, found, err := unstructured.NestedString(mc.Object, append(tc.block, tc.field)...)
		if err != nil || !found || got != p.BaseURL {
			t.Errorf("provider %s: %v.%s = %q (found=%v, err=%v), want %q", tc.provider, tc.block, tc.field, got, found, err, p.BaseURL)
		}
	}

	// The azureOpenAI block's CEL requires apiVersion unless apiFormat is
	// responses, and ModelProfile carries no apiVersion — pin apiFormat.
	azure := modelConfigForProfile(t, a, agentsv1alpha1.ModelProfile{Provider: "AzureOpenAI", Model: "m1", BaseURL: "https://acct.example.com/"})
	af, found, _ := unstructured.NestedString(azure.Object, "spec", "azureOpenAI", "apiFormat")
	if !found || af != "responses" {
		t.Errorf("azureOpenAI apiFormat = %q (found=%v), want responses", af, found)
	}

	// Blocks whose endpoint field is required fail closed on an empty BaseURL,
	// and providers needing unmappable fields fail closed outright.
	for _, tc := range []struct{ provider, baseURL string }{
		{"AzureOpenAI", ""},
		{"SAPAICore", ""},
		{"Bedrock", ""},
		{"Bedrock", "https://x.example.com"},
		{"Foundry", "https://x.example.com"},
		{"GeminiVertexAI", ""},
		{"AnthropicVertexAI", "https://x.example.com"},
	} {
		in := fixture()
		in.Definition.Spec.ModelProfile = agentsv1alpha1.ModelProfile{Provider: tc.provider, Model: "m1", BaseURL: tc.baseURL}
		if _, err := a.Define(context.Background(), in); err == nil {
			t.Errorf("provider %s (baseURL %q): expected fail-closed error", tc.provider, tc.baseURL)
		}
	}

	// Empty BaseURL on a defaulted provider renders no block at all.
	mc := modelConfigForProfile(t, a, agentsv1alpha1.ModelProfile{Provider: "OpenAI", Model: "m1"})
	if _, found, _ := unstructured.NestedString(mc.Object, "spec", "openAI"); found {
		t.Error("empty BaseURL must not render a provider block")
	}
}

func TestModelConfigNameCollisionFailsClosed(t *testing.T) {
	a := testAdapter(t)
	in := fixture()
	// Same provider+model (same hash8) but different endpoints: rendering both
	// under one name would silently point one agent at the wrong endpoint.
	in.Definition.Spec.ModelProfile.BaseURL = "https://a.example.com"
	in.SubDefinitions["research"].Spec.ModelProfile.BaseURL = "https://b.example.com"
	_, err := a.Define(context.Background(), in)
	if err == nil || !strings.Contains(err.Error(), "name collision") {
		t.Errorf("baseUrl collision err = %v, want fail-closed", err)
	}
}

func TestValuesFailClosed(t *testing.T) {
	a := testAdapter(t)
	in := fixture()
	in.Values = map[string]agentsv1alpha1.ValueSource{"log_level": {Value: "debug"}}
	_, err := a.Define(context.Background(), in)
	if !namedReason(t, err, reconcilekit.ReasonValuesUnsupported) {
		t.Errorf("values err = %v, want ValuesUnsupported render error", err)
	}
}

func TestParametersFailClosed(t *testing.T) {
	a := testAdapter(t)
	in := fixture()
	in.Definition.Spec.ModelProfile.Parameters = map[string]string{"temperature": "0.7"}
	_, err := a.Define(context.Background(), in)
	if !namedReason(t, err, reconcilekit.ReasonParametersUnsupported) {
		t.Errorf("parameters err = %v, want ParametersUnsupported render error", err)
	}
}

// namedReason asserts err is an adapter.RenderError carrying reason.
func namedReason(t *testing.T, err error, reason string) bool {
	t.Helper()
	if err == nil {
		return false
	}
	var re *adapter.RenderError
	return errors.As(err, &re) && re.Reason == reason
}

func TestUnmappedProviderFailsClosed(t *testing.T) {
	a := testAdapter(t)
	in := fixture()
	in.Definition.Spec.ModelProfile.Provider = "Cohere"
	in.SubDefinitions["research"].Spec.ModelProfile.Provider = "Cohere"
	_, err := a.Define(context.Background(), in)
	if err == nil || !strings.Contains(err.Error(), "not mapped by the kagent adapter") {
		t.Errorf("unmapped provider err = %v, want fail-closed render error", err)
	}
}

func TestGatewayProviderRendersOpenAI(t *testing.T) {
	const gw = "http://weftplane-gateway.ai-agents.svc.cluster.local:8080/v1"
	a, err := New(Options{HarnessName: harness, GatewayEndpoint: gw})
	if err != nil {
		t.Fatal(err)
	}
	// kagent has no Gateway enum value: the declared provider renders as
	// OpenAI pointed at the chart's gatewayEndpoint (§4.2, §5.3 rule 1).
	p := agentsv1alpha1.ModelProfile{Provider: "Gateway", Model: "claude-haiku-5-5"}
	mc := modelConfigForProfile(t, a, p)

	got, found, err := unstructured.NestedString(mc.Object, "spec", "provider")
	if err != nil || !found || got != "OpenAI" {
		t.Errorf("spec.provider = %q (found=%v, err=%v), want OpenAI", got, found, err)
	}
	got, found, err = unstructured.NestedString(mc.Object, "spec", "model")
	if err != nil || !found || got != p.Model {
		t.Errorf("spec.model = %q (found=%v, err=%v), want %q", got, found, err, p.Model)
	}
	got, found, err = unstructured.NestedString(mc.Object, "spec", "openAI", "baseUrl")
	if err != nil || !found || got != gw {
		t.Errorf("spec.openAI.baseUrl = %q (found=%v, err=%v), want %q", got, found, err, gw)
	}
	got, found, err = unstructured.NestedString(mc.Object, "spec", "apiKeySecret")
	if err != nil || !found || got != "wp-gw-lease-r1" {
		t.Errorf("spec.apiKeySecret = %q (found=%v, err=%v), want wp-gw-lease-r1", got, found, err)
	}
	got, found, err = unstructured.NestedString(mc.Object, "spec", "apiKeySecretKey")
	if err != nil || !found || got != "token" {
		t.Errorf("spec.apiKeySecretKey = %q (found=%v, err=%v), want token", got, found, err)
	}

	// The name hash covers the DECLARED provider and release name: a Gateway
	// profile and a direct-OpenAI profile of the same model are distinct
	// children, and Gateway profiles of different releases do not share a lease.
	in := fixture()
	in.Definition.Spec.ModelProfile = p
	in.SubDefinitions["research"].Spec.ModelProfile = agentsv1alpha1.ModelProfile{Provider: "OpenAI", Model: p.Model}
	kids, err := a.Define(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if childByName(kids, expectedMCName("Gateway", p.Model, digestC, "r1")) == nil {
		t.Error("Gateway profile did not render its own ModelConfig")
	}
	if childByName(kids, expectedMCName("OpenAI", p.Model, digestC)) == nil {
		t.Error("direct-OpenAI profile did not render its own ModelConfig")
	}
	other := fixture()
	other.Release.Name = "r2"
	other.Definition.Spec.ModelProfile = p
	other.SubDefinitions["research"].Spec.ModelProfile = p
	otherKids, err := a.Define(context.Background(), other)
	if err != nil {
		t.Fatal(err)
	}
	if childByName(otherKids, expectedMCName("Gateway", p.Model, digestC, "r2")) == nil {
		t.Error("Gateway ModelConfig name is not release-scoped")
	}
	if childByName(otherKids, expectedMCName("Gateway", p.Model, digestC, "r1")) != nil {
		t.Error("release r2 reused release r1's Gateway ModelConfig name")
	}
}

func TestGatewayProviderFailClosed(t *testing.T) {
	const gw = "http://weftplane-gateway.ai-agents.svc.cluster.local:8080/v1"
	a, err := New(Options{HarnessName: harness, GatewayEndpoint: gw})
	if err != nil {
		t.Fatal(err)
	}
	gwProfile := func(mod func(*agentsv1alpha1.ModelProfile)) agentsv1alpha1.ModelProfile {
		p := agentsv1alpha1.ModelProfile{Provider: "Gateway", Model: "m1"}
		if mod != nil {
			mod(&p)
		}
		return p
	}
	in := func(p agentsv1alpha1.ModelProfile) adapter.RenderInput {
		f := fixture()
		f.Definition.Spec.ModelProfile = p
		f.SubDefinitions["research"].Spec.ModelProfile = p
		return f
	}

	// Endpoint unset: fail-closed, never guessed (§5.3 rule 1).
	if _, err := testAdapter(t).Define(context.Background(), in(gwProfile(nil))); !namedReason(t, err, reconcilekit.ReasonProviderUnsupported) {
		t.Errorf("unset gatewayEndpoint err = %v, want ProviderUnsupported", err)
	}

	// The Gateway holds provider keys: a secretRef on a Gateway profile
	// is contradictory input.
	if _, err := a.Define(context.Background(), in(gwProfile(func(p *agentsv1alpha1.ModelProfile) {
		p.APIKeySecretRef = &agentsv1alpha1.SecretKeyRef{Name: "k", Key: "key"}
	}))); !namedReason(t, err, reconcilekit.ReasonProviderUnsupported) {
		t.Errorf("Gateway + secretRef err = %v, want ProviderUnsupported", err)
	}

	// The endpoint comes from the chart, not the profile.
	if _, err := a.Define(context.Background(), in(gwProfile(func(p *agentsv1alpha1.ModelProfile) {
		p.BaseURL = "https://elsewhere.example.com"
	}))); !namedReason(t, err, reconcilekit.ReasonProviderUnsupported) {
		t.Errorf("Gateway + baseUrl err = %v, want ProviderUnsupported", err)
	}
}

func TestSkillFailures(t *testing.T) {
	a := testAdapter(t)
	ctx := context.Background()

	in := fixture()
	in.Skills["triage"] = &agentsv1alpha1.AgentSkill{
		ObjectMeta: metav1.ObjectMeta{Name: "triage"},
		Spec:       agentsv1alpha1.AgentSkillSpec{Source: agentsv1alpha1.AgentSkillSource{Inline: &agentsv1alpha1.InlineSkill{Procedure: "do"}}},
	}
	_, err := a.Define(ctx, in)
	if err == nil || !strings.Contains(err.Error(), "has no OCI artifact") {
		t.Errorf("inline skill err = %v, want fail-closed", err)
	}

	in = fixture()
	delete(in.Skills, "triage")
	_, err = a.Define(ctx, in)
	if err == nil || !strings.Contains(err.Error(), "not pre-fetched") {
		t.Errorf("missing skill err = %v, want fail-closed", err)
	}

	in = fixture()
	in.Skills["triage"].Spec.Source.Artifact.Digest = digestB
	_, err = a.Define(ctx, in)
	if err == nil || !strings.Contains(err.Error(), "does not match pinned digest") {
		t.Errorf("digest mismatch err = %v, want fail-closed", err)
	}
}

func TestStdioMCPFailsClosed(t *testing.T) {
	a := testAdapter(t)
	in := fixture()
	in.MCPServers = append(in.MCPServers, agentsv1alpha1.MCPArtifact{
		ObjectMeta: metav1.ObjectMeta{Name: "local", Namespace: "agents"},
		Spec: agentsv1alpha1.MCPArtifactSpec{
			Transport: "stdio",
			Source:    agentsv1alpha1.MCPSource{Stdio: &agentsv1alpha1.MCPStdioSource{Command: []string{"/bin/tool"}}},
		},
	})
	_, err := a.Define(context.Background(), in)
	if err == nil || !strings.Contains(err.Error(), "not supported by the kagent adapter") {
		t.Errorf("stdio MCP err = %v, want fail-closed", err)
	}
}

func TestNewRequiresHarness(t *testing.T) {
	if _, err := New(Options{}); err == nil || !strings.Contains(err.Error(), "harness name is required") {
		t.Errorf("New without harness err = %v, want construction error", err)
	}
	if _, err := New(Options{HarnessName: "wp-default"}); err != nil {
		t.Errorf("New with harness rejected: %v", err)
	}
}

func TestDefinitionRequired(t *testing.T) {
	a := testAdapter(t)
	in := fixture()
	in.Definition = nil
	_, err := a.Define(context.Background(), in)
	if err == nil || !strings.Contains(err.Error(), "bundle-embedded") {
		t.Errorf("nil definition err = %v, want bundle-embedded error", err)
	}
}

func TestGeminiProviderPassesThrough(t *testing.T) {
	a := testAdapter(t)
	in := fixture()
	in.Definition.Spec.ModelProfile = agentsv1alpha1.ModelProfile{Provider: "Gemini", Model: "gemini-3"}
	in.SubDefinitions["research"].Spec.ModelProfile = in.Definition.Spec.ModelProfile
	kids, err := a.Define(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	mc, ok := childByName(kids, expectedMCName("Gemini", "gemini-3", digestC)).(*unstructured.Unstructured)
	if !ok {
		t.Fatal("Gemini ModelConfig not rendered")
	}
	mustNestedString(t, mc.Object, "Gemini", "spec", "provider")
	if _, found, err := unstructured.NestedString(mc.Object, "spec", "apiKeySecret"); err == nil && found {
		t.Error("profile without APIKeySecretRef must not render apiKeySecret")
	}
}

func TestSSEProtocol(t *testing.T) {
	a := testAdapter(t)
	in := fixture()
	for i := range in.MCPServers {
		if in.MCPServers[i].Name == "docs" {
			in.MCPServers[i].Spec.Transport = "sse"
		}
	}
	kids, err := a.Define(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	docs := childByName(kids, "docs").(*unstructured.Unstructured)
	mustNestedString(t, docs.Object, "SSE", "spec", "protocol")
}

// TestHeadersFromRendered pins the faithful render of MCPArtifact
// HeadersFrom: input order is reversed relative to the sorted output, and the
// flat ValueSource {name, key, type} mirrors the kagent v1.0.1 CRD, not the
// HeaderSource nesting.
func TestHeadersFromRendered(t *testing.T) {
	a := testAdapter(t)
	in := fixture()
	for i := range in.MCPServers {
		if in.MCPServers[i].Name == "docs" {
			in.MCPServers[i].Spec.HeadersFrom = []agentsv1alpha1.HeaderSource{
				{Name: "X-Trace", SecretKeyRef: agentsv1alpha1.SecretKeyRef{Name: "trace-key", Key: "header"}},
				{Name: "Authorization", SecretKeyRef: agentsv1alpha1.SecretKeyRef{Name: "docs-key", Key: "token"}},
			}
		}
	}
	kids, err := a.Define(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	docs := childByName(kids, "docs").(*unstructured.Unstructured)
	want := []interface{}{
		map[string]interface{}{
			"name":      "Authorization",
			"valueFrom": map[string]interface{}{"name": "docs-key", "key": "token", "type": "Secret"},
		},
		map[string]interface{}{
			"name":      "X-Trace",
			"valueFrom": map[string]interface{}{"name": "trace-key", "key": "header", "type": "Secret"},
		},
	}
	headers := mustNestedSlice(t, docs.Object, "spec", "headersFrom")
	if !reflect.DeepEqual(headers, want) {
		t.Errorf("headersFrom = %v, want the secret-backed entries sorted by name", headers)
	}
}

func TestHeadersFromAbsentWhenEmpty(t *testing.T) {
	a := testAdapter(t)
	kids, err := a.Define(context.Background(), fixture())
	if err != nil {
		t.Fatal(err)
	}
	docs := childByName(kids, "docs").(*unstructured.Unstructured)
	if _, found, _ := unstructured.NestedMap(docs.Object, "spec", "headersFrom"); found {
		t.Error("empty HeadersFrom must not render a headersFrom key")
	}
}

func TestObserveAndHealth(t *testing.T) {
	a := testAdapter(t)
	release := fixture().Release
	ctx := context.Background()

	obs, err := a.Observe(ctx, adapter.ObserveInput{Release: release})
	if err != nil {
		t.Fatal(err)
	}
	if obs.Observed {
		t.Error("no children must not count as observed")
	}
	if a.Health(obs) != adapter.HealthUnknown {
		t.Errorf("missing children health = %s, want Unknown", a.Health(obs))
	}

	// A non-kagent child (e.g. the prompts ConfigMap) is not the primary.
	obs, err = a.Observe(ctx, adapter.ObserveInput{Release: release,
		Children: []client.Object{&unstructured.Unstructured{}}})
	if err != nil {
		t.Fatal(err)
	}
	if obs.Observed {
		t.Error("non-Agent children must not count as observed")
	}

	// Agent present without status: observed but not available.
	obs, err = a.Observe(ctx, adapter.ObserveInput{Release: release,
		Children: []client.Object{agentWithStatus(nil, 1, nil)}})
	if err != nil {
		t.Fatal(err)
	}
	if !obs.Observed || obs.Available {
		t.Errorf("Observed=%v Available=%v, want true/false (no status yet)", obs.Observed, obs.Available)
	}
	if a.Health(obs) != adapter.HealthProgressing {
		t.Errorf("observed-not-ready health = %s, want Progressing", a.Health(obs))
	}

	// Ready for the CURRENT generation: available, healthy, endpoint empty.
	obs, err = a.Observe(ctx, adapter.ObserveInput{Release: release,
		Children: []client.Object{agentWithStatus(map[string]interface{}{
			"type": "Ready", "status": "True", "observedGeneration": int64(1),
		}, 1, nil)}})
	if err != nil {
		t.Fatal(err)
	}
	if !obs.Observed || !obs.Available {
		t.Errorf("Observed=%v Available=%v, want true/true (Ready for generation)", obs.Observed, obs.Available)
	}
	if a.Health(obs) != adapter.HealthHealthy {
		t.Errorf("ready health = %s, want Healthy", a.Health(obs))
	}
	if obs.Endpoint != "" {
		t.Errorf("Endpoint = %q, want empty (kagent path renders no Service)", obs.Endpoint)
	}

	// Ready for a STALE generation is not available.
	obs, err = a.Observe(ctx, adapter.ObserveInput{Release: release,
		Children: []client.Object{agentWithStatus(map[string]interface{}{
			"type": "Ready", "status": "True", "observedGeneration": int64(1),
			"message": "compiled",
		}, 2, nil)}})
	if err != nil {
		t.Fatal(err)
	}
	if obs.Available {
		t.Error("Ready for a stale generation must not count as available")
	}
	if obs.Details["readyMessage"] != "compiled" {
		t.Errorf("Details = %v, want readyMessage surfaced", obs.Details)
	}

	// A failing egress condition surfaces in Details but does not unready the
	// Agent (upstream contract: grant issues do not affect Ready).
	obs, err = a.Observe(ctx, adapter.ObserveInput{Release: release,
		Children: []client.Object{agentWithStatus(map[string]interface{}{
			"type": "Ready", "status": "True", "observedGeneration": int64(1),
		}, 1, map[string]interface{}{
			"type": "EgressPoliciesApplied", "status": "False", "observedGeneration": int64(1), "reason": "EgressPolicyNotFound",
		})}})
	if err != nil {
		t.Fatal(err)
	}
	if !obs.Available {
		t.Error("egress grant issues must not affect Available")
	}
	if obs.Details["egress"] == "" {
		t.Errorf("Details = %v, want the egress condition surfaced", obs.Details)
	}

	// warnings land in Details.
	obs, err = a.Observe(ctx, adapter.ObserveInput{Release: release,
		Children: []client.Object{agentWithStatus(nil, 1, nil, "deprecated field mapped")}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(obs.Details["warnings"], "deprecated field mapped") {
		t.Errorf("Details = %v, want warnings joined", obs.Details)
	}
}

// agentWithStatus builds a kagent Agent unstructured with the given generation,
// an optional Ready condition, one optional extra condition, and warnings.
func agentWithStatus(readyCond map[string]interface{}, generation int64, extra map[string]interface{}, warnings ...string) *unstructured.Unstructured {
	u := kagentObject("Agent") // package-internal helper: sets GVK + labels
	u.SetName("wp-r1")
	u.SetGeneration(generation)
	conds := []interface{}{}
	if readyCond != nil {
		conds = append(conds, readyCond)
	}
	if extra != nil {
		conds = append(conds, extra)
	}
	_ = unstructured.SetNestedSlice(u.Object, conds, "status", "conditions")
	if len(warnings) > 0 {
		_ = unstructured.SetNestedStringSlice(u.Object, warnings, "status", "warnings")
	}
	return u
}
