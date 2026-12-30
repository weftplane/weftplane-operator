// Package kagent renders AgentReleases for the kagent runtime (design §4.10
// kagent column, §5.3). Children are api.kagent.dev/v1alpha3 objects built as
// unstructured (kagent types are not vendored) plus one typed ConfigMap for
// the release's inline prompt bodies (parent and sub-agents): bodies are
// keyed prompt-<promptName> and referenced from prompt templates via
// include("<configmap>/prompt-<promptName>") — promptTemplate.dataSources
// carries the ConfigMap once, alias omitted. Every emitted slice is sorted
// and child order is fixed, so Define is byte-identical for identical
// inputs (G-O7).
package kagent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	agentsv1alpha1 "github.com/weftplane/weftplane-operator/api/v1alpha1"
	"github.com/weftplane/weftplane-operator/internal/adapter"
	"github.com/weftplane/weftplane-operator/internal/agentcfg"
	reconcilekit "github.com/weftplane/weftplane-operator/internal/reconcile"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	kagentGroup   = "api.kagent.dev"
	kagentVersion = "v1alpha3"
)

// providerEnum mirrors the kagent ModelConfig provider enum (kagent v1.0.1
// CRDs). Providers outside it fail closed (§5.3 rule 1): provider strings
// carry semantics that must not be silently mapped.
var providerEnum = map[string]bool{
	"Anthropic":         true,
	"OpenAI":            true,
	"AzureOpenAI":       true,
	"Ollama":            true,
	"Gemini":            true,
	"GeminiVertexAI":    true,
	"AnthropicVertexAI": true,
	"Bedrock":           true,
	"SAPAICore":         true,
	"Foundry":           true,
	"Mistral":           true,
}

// Options carry the chart-provided defaults the rendered children reference.
type Options struct {
	// HarnessName is the kagent Harness every rendered Agent binds to
	// (chart-provided default).
	HarnessName string
	// GatewayEndpoint is the chart-provided OpenAI-compatible endpoint of the
	// weftplane Gateway (adapters.kagent.gatewayEndpoint). Empty is legal at
	// construction; it fail-closes at render only when a provider Gateway
	// ModelProfile actually arrives (§4.2, §5.3 rule 1).
	GatewayEndpoint string
}

// New validates Options. Fail fast at construction, never per render.
func New(opts Options) (*Adapter, error) {
	if opts.HarnessName == "" {
		return nil, fmt.Errorf("kagent harness name is required (chart-provided default Harness)")
	}
	return &Adapter{opts: opts}, nil
}

// Adapter renders the kagent runtime (§4.10).
type Adapter struct {
	opts Options
}

var (
	_ adapter.RuntimeAdapter          = (*Adapter)(nil)
	_ adapter.BundleConsumer          = (*Adapter)(nil)
	_ adapter.RuntimeShaper           = (*Adapter)(nil)
	_ adapter.PrimaryWorkloadProvider = (*Adapter)(nil)
	_ adapter.WatchSourceProvider     = (*Adapter)(nil)
)

// refusef marks a fail-closed "cannot represent this input" seam with its
// §4.11 SyncFailed reason so the controller surfaces a named condition
// instead of a generic RenderFailed.
func refusef(reason, format string, args ...any) error {
	return &adapter.RenderError{Reason: reason, Err: fmt.Errorf(format, args...)}
}

// Name implements RuntimeAdapter; equals the AgentRelease runtime adapter string.
func (a *Adapter) Name() string { return "kagent" }

// For implements RuntimeAdapter.
func (a *Adapter) For(runtime string) bool { return runtime == "kagent" }

// RendersRuntimeShape implements RuntimeShaper: kagent children carry no
// workload shape, so a non-default spec.runtime must fail closed upstream
// rather than be dropped here (§4.11 RuntimeUnsupported).
func (a *Adapter) RendersRuntimeShape() bool { return false }

// PrimaryWorkload implements PrimaryWorkloadProvider: the kagent Agent CR is
// the release's primary child — there is no Deployment on this path.
func (a *Adapter) PrimaryWorkload(release *agentsv1alpha1.AgentRelease) client.Object {
	obj := kagentObject("Agent")
	obj.SetName("wp-" + release.Name)
	obj.SetNamespace(release.Namespace)
	return obj
}

// WatchSources implements WatchSourceProvider: Agent status changes (its
// controller writes conditions post-compile) must re-trigger the release
// reconcile so status aggregation flows without operator input.
func (a *Adapter) WatchSources() []client.Object {
	return []client.Object{kagentObject("Agent")}
}

// NeedsBundle implements BundleConsumer: the render hashes the release
// artifact digest into the ModelConfig name, and bundle config feeds the
// definition seam opening post-GA.
func (a *Adapter) NeedsBundle() bool { return true }

// Define renders the kagent children (§4.10 kagent column). Pure.
func (a *Adapter) Define(ctx context.Context, in adapter.RenderInput) ([]client.Object, error) {
	if in.Release == nil {
		return nil, fmt.Errorf("render input missing release")
	}
	if in.Definition == nil {
		return nil, refusef(reconcilekit.ReasonDefinitionUnsupported, "bundle-embedded definitions are not supported by the kagent adapter yet (definition seam open, M3b)")
	}
	// Releaser-supplied values have no kagent target; silently dropping
	// them (incl. secretKeyRef) would misconfigure the agent — fail closed.
	if len(in.Values) > 0 {
		return nil, refusef(reconcilekit.ReasonValuesUnsupported, "release values are not supported by the kagent adapter; drop the values or use the custom-agent adapter")
	}
	ns := in.Release.Namespace

	mcpByName := make(map[string]agentsv1alpha1.MCPArtifact, len(in.MCPServers))
	for _, m := range in.MCPServers {
		mcpByName[m.Name] = m
	}

	// ModelConfig children are content-addressed: the name hashes
	// provider+model+release artifact digest, so the main agent and its
	// sub-agents share one child when their ModelProfiles match and get
	// distinct children when they do not. The hash does not cover baseUrl, so
	// a same-name different-endpoint collision fails closed instead of
	// silently rendering the first profile's endpoint everywhere.
	modelConfigs := map[string]*unstructured.Unstructured{}
	modelConfigBaseURLs := map[string]string{}
	modelConfigFor := func(def *agentsv1alpha1.AgentDefinition) (string, error) {
		p := def.Spec.ModelProfile
		// Gateway is weftplane's routing provider (§4.2): it is legal here and
		// renders through providerBlock as an OpenAI-shaped ModelConfig pointed
		// at the chart's gatewayEndpoint. Every other provider must be in the
		// kagent enum (§5.3 rule 1).
		if p.Provider != "Gateway" && !providerEnum[p.Provider] {
			return "", refusef(reconcilekit.ReasonProviderUnsupported, "model provider %q is not mapped by the kagent adapter (§5.3: never silently map)", p.Provider)
		}
		if len(p.Parameters) > 0 {
			return "", refusef(reconcilekit.ReasonParametersUnsupported, "modelProfile.parameters are not mapped by the kagent adapter; kagent parameters are typed per-provider and unmapped keys fail closed (D-op-05)")
		}
		name := modelConfigName(p, in.Release.Spec.Artifact.Digest, in.Release.Name)
		if prev, ok := modelConfigBaseURLs[name]; ok {
			if prev != p.BaseURL {
				return "", refusef(reconcilekit.ReasonModelConfigConflict, "model config name collision: provider %q model %q profiles differ in baseUrl but hash to %s", p.Provider, p.Model, name)
			}
			return name, nil
		}
		blockKey, block, err := providerBlock(p, a.opts.GatewayEndpoint)
		if err != nil {
			return "", err
		}
		modelConfigBaseURLs[name] = p.BaseURL
		modelConfigs[name] = modelConfigObject(name, ns, in.Release.Name, p, renderedProvider(p), blockKey, block)
		return name, nil
	}

	if err := requireInlineInstructions(in.Definition); err != nil {
		return nil, err
	}
	mcName, err := modelConfigFor(in.Definition)
	if err != nil {
		return nil, err
	}
	mcpTools, err := mcpToolEntries(in.Definition, mcpByName)
	if err != nil {
		return nil, err
	}
	skills, err := skillEntries(in.Definition, in.Skills)
	if err != nil {
		return nil, err
	}
	subNames := make([]string, 0, len(in.Definition.Spec.SubAgents))
	for _, sa := range in.Definition.Spec.SubAgents {
		subNames = append(subNames, sa.Name)
	}
	sort.Strings(subNames)

	defs := make([]*agentsv1alpha1.AgentDefinition, 0, len(subNames)+1)
	defs = append(defs, in.Definition)
	for _, name := range subNames {
		sub, ok := in.SubDefinitions[name]
		if !ok {
			return nil, fmt.Errorf("sub-agent agentdefinition %q not pre-fetched", name)
		}
		defs = append(defs, sub)
	}
	cfgName := promptConfigMapName(in.Release.Name)
	cfgData, err := promptData(defs, in.Prompts)
	if err != nil {
		return nil, err
	}

	tools := append(mcpTools, subAgentEntries(in.Definition, in.Release.Name)...)

	inline := map[string]interface{}{
		"systemPrompt": *in.Definition.Spec.Instructions.Inline,
		"modelConfig":  map[string]interface{}{"name": mcName, "namespace": ns},
	}
	if in.Definition.Spec.Description != "" {
		inline["description"] = in.Definition.Spec.Description
	}
	if raw := in.Definition.Spec.OutputSchema; raw != nil && len(raw.Raw) > 0 {
		var decoded interface{}
		if err := json.Unmarshal(raw.Raw, &decoded); err != nil {
			return nil, fmt.Errorf("decode output schema: %w", err)
		}
		inline["outputSchema"] = decoded
	}
	if len(tools) > 0 {
		inline["tools"] = tools
	}
	if len(skills) > 0 {
		inline["skills"] = skills
	}
	if len(in.Definition.Spec.Prompts) > 0 {
		inline["promptTemplate"] = map[string]interface{}{"dataSources": promptSources(cfgName)}
	}
	agent := kagentObject("Agent")
	agent.SetName("wp-" + in.Release.Name)
	agent.SetNamespace(ns)
	// kagent requires exactly one of template.inline|template.ref; we always
	// render the inline form.
	agent.Object["spec"] = map[string]interface{}{
		"harnessRef": map[string]interface{}{"name": a.opts.HarnessName},
		"template":   map[string]interface{}{"inline": inline},
	}

	children := []client.Object{agent}

	// RemoteMCPServers are named exactly the MCPArtifact name so
	// tools[].mcp.server references resolve in-namespace.
	sorted := make([]agentsv1alpha1.MCPArtifact, len(in.MCPServers))
	copy(sorted, in.MCPServers)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Name < sorted[j].Name })
	for _, m := range sorted {
		obj, err := remoteMCPServerObject(m, ns)
		if err != nil {
			return nil, err
		}
		children = append(children, obj)
	}

	// Sub-agent templates render BEFORE the ModelConfig children are
	// collected: a sub-agent with its own ModelProfile is a distinct
	// content-addressed child, and appending first would ship a dangling
	// modelConfig reference on its AgentTemplate.
	for _, name := range subNames {
		at, err := a.renderAgentTemplate(name, in, mcpByName, modelConfigFor)
		if err != nil {
			return nil, err
		}
		children = append(children, at)
	}

	for _, name := range sortedNames(modelConfigs) {
		children = append(children, modelConfigs[name])
	}

	if len(cfgData) > 0 {
		children = append(children, &corev1.ConfigMap{
			TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
			ObjectMeta: metav1.ObjectMeta{Name: cfgName, Namespace: ns, Labels: childLabels()},
			Data:       cfgData,
		})
	}
	return children, nil
}

// renderAgentTemplate renders one sub-agent. AgentTemplate spec fields are
// flat (no template nesting), unlike Agent — verified against the kagent
// v1.0.1 AgentTemplateSpec.
func (a *Adapter) renderAgentTemplate(subName string, in adapter.RenderInput, mcpByName map[string]agentsv1alpha1.MCPArtifact, modelConfigFor func(*agentsv1alpha1.AgentDefinition) (string, error)) (*unstructured.Unstructured, error) {
	sub, ok := in.SubDefinitions[subName]
	if !ok {
		return nil, fmt.Errorf("sub-agent agentdefinition %q not pre-fetched", subName)
	}
	// The controller resolves sub-definitions one level down, so a nested
	// sub-agent graph cannot render — fail closed rather than emit a dangling
	// templateRef.
	if len(sub.Spec.SubAgents) > 0 {
		return nil, refusef(reconcilekit.ReasonSubAgentsUnsupported, "sub-agent %q declares nested sub-agents; the kagent adapter renders one level (M2)", subName)
	}
	if err := requireInlineInstructions(sub); err != nil {
		return nil, fmt.Errorf("sub-agent %q: %w", subName, err)
	}
	mcName, err := modelConfigFor(sub)
	if err != nil {
		return nil, fmt.Errorf("sub-agent %q: %w", subName, err)
	}
	tools, err := mcpToolEntries(sub, mcpByName)
	if err != nil {
		return nil, fmt.Errorf("sub-agent %q: %w", subName, err)
	}
	skills, err := skillEntries(sub, in.Skills)
	if err != nil {
		return nil, fmt.Errorf("sub-agent %q: %w", subName, err)
	}
	at := kagentObject("AgentTemplate")
	at.SetName(agentTemplateName(in.Release.Name, subName))
	at.SetNamespace(in.Release.Namespace)
	spec := map[string]interface{}{
		"systemPrompt": *sub.Spec.Instructions.Inline,
		"modelConfig":  map[string]interface{}{"name": mcName, "namespace": in.Release.Namespace},
	}
	if sub.Spec.Description != "" {
		spec["description"] = sub.Spec.Description
	}
	if len(tools) > 0 {
		spec["tools"] = tools
	}
	if len(skills) > 0 {
		spec["skills"] = skills
	}
	if len(sub.Spec.Prompts) > 0 {
		spec["promptTemplate"] = map[string]interface{}{"dataSources": promptSources(promptConfigMapName(in.Release.Name))}
	}
	at.Object["spec"] = spec
	return at, nil
}

func requireInlineInstructions(def *agentsv1alpha1.AgentDefinition) error {
	if def.Spec.Instructions.Inline == nil {
		return refusef(reconcilekit.ReasonInstructionsUnsupported, "kagent rendering requires inline instructions (configMapRef is resolved by the controller; artifactRef has no kagent mapping in M2)")
	}
	return nil
}

// kagentObject returns an unstructured object with the kagent GVK and the
// shared child labels; fields are built into .Object because the kagent types
// are not vendored.
func kagentObject(kind string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(schema.GroupVersionKind{Group: kagentGroup, Version: kagentVersion, Kind: kind})
	u.SetLabels(childLabels())
	return u
}

func childLabels() map[string]string {
	return map[string]string{
		"app.kubernetes.io/managed-by": "weftplane-operator",
		"agents.weftplane.io/kind":     "agent",
	}
}

// modelConfigName content-addresses the ModelConfig over provider, model, and
// the release artifact digest (§4.10): first 8 lowercase hex chars of sha256.
// Gateway profiles also bind the release name because their apiKeySecret is the
// per-release lease Secret (§7.5).
func modelConfigName(p agentsv1alpha1.ModelProfile, artifactDigest, releaseName string) string {
	input := p.Provider + "\n" + p.Model + "\n" + artifactDigest
	if p.Provider == "Gateway" {
		input += "\n" + releaseName
	}
	sum := sha256.Sum256([]byte(input))
	return "wp-mc-" + hex.EncodeToString(sum[:4])
}

// providerBlock places ModelProfile.BaseURL into the provider's kagent config
// block: the v1.0.1 CRD has no top-level spec.baseUrl, and structural pruning
// would silently strip one (the provider would then hit its default endpoint).
// A nil block means the provider default endpoint applies. Providers whose
// blocks require fields ModelProfile does not carry have no valid rendering
// and fail closed (§5.3 rule 1).
//
// Gateway is the exception to the per-profile endpoint: kagent has no Gateway
// enum value, so the profile renders as OpenAI pointed at the chart-provided
// gatewayEndpoint — the documented, fail-closed mapping (§4.2, §5.3 rule 1,
// decision log). The Gateway holds provider keys, so a profile that
// also declares a secret or its own endpoint is contradictory input and is
// refused rather than silently dropped.
func providerBlock(p agentsv1alpha1.ModelProfile, gatewayEndpoint string) (string, map[string]interface{}, error) {
	switch p.Provider {
	case "Gateway":
		if gatewayEndpoint == "" {
			return "", nil, refusef(reconcilekit.ReasonProviderUnsupported, "provider Gateway requires the chart value adapters.kagent.gatewayEndpoint, which is unset; the operator will not guess an endpoint (§5.3 rule 1)")
		}
		if p.APIKeySecretRef != nil {
			return "", nil, refusef(reconcilekit.ReasonProviderUnsupported, "provider Gateway holds provider keys at the Gateway (D10); drop ModelProfile.apiKeySecretRef or declare the provider directly")
		}
		if p.BaseURL != "" {
			return "", nil, refusef(reconcilekit.ReasonProviderUnsupported, "provider Gateway routes through the chart-configured gatewayEndpoint; ModelProfile.baseUrl would be silently dropped")
		}
		return "openAI", map[string]interface{}{"baseUrl": gatewayEndpoint}, nil
	case "OpenAI":
		return optionalBaseURL(p, "openAI", "baseUrl")
	case "Anthropic":
		return optionalBaseURL(p, "anthropic", "baseUrl")
	case "Gemini":
		return optionalBaseURL(p, "gemini", "baseUrl")
	case "Mistral":
		return optionalBaseURL(p, "mistral", "baseUrl")
	case "Ollama":
		return optionalBaseURL(p, "ollama", "host")
	case "AzureOpenAI":
		if p.BaseURL == "" {
			return "", nil, refusef(reconcilekit.ReasonProviderUnsupported, "provider AzureOpenAI requires ModelProfile.baseUrl (kagent azureOpenAI.azureEndpoint is required)")
		}
		// The block's CEL requires apiVersion unless apiFormat is responses,
		// and ModelProfile carries no apiVersion — responses is the only valid
		// rendering of a bare endpoint.
		return "azureOpenAI", map[string]interface{}{"azureEndpoint": p.BaseURL, "apiFormat": "responses"}, nil
	case "SAPAICore":
		if p.BaseURL == "" {
			return "", nil, refusef(reconcilekit.ReasonProviderUnsupported, "provider SAPAICore requires ModelProfile.baseUrl (kagent sapAICore.baseUrl is required)")
		}
		return "sapAICore", map[string]interface{}{"baseUrl": p.BaseURL}, nil
	default:
		// bedrock needs region, foundry needs deployment+endpoint, and the
		// vertex variants need location+projectID — none are on ModelProfile.
		return "", nil, refusef(reconcilekit.ReasonProviderUnsupported, "provider %s requires kagent config fields ModelProfile does not carry; no valid ModelConfig is renderable", p.Provider)
	}
}

// renderedProvider maps the declared ModelProfile provider to the kagent
// ModelConfig provider it renders as. Only Gateway differs: kagent has no
// Gateway enum value, so it renders as OpenAI (the ModelConfig name hash still
// covers the DECLARED provider, keeping Gateway and direct-OpenAI profiles of
// the same model distinct children).
func renderedProvider(p agentsv1alpha1.ModelProfile) string {
	if p.Provider == "Gateway" {
		return "OpenAI"
	}
	return p.Provider
}

func optionalBaseURL(p agentsv1alpha1.ModelProfile, block, field string) (string, map[string]interface{}, error) {
	if p.BaseURL == "" {
		return "", nil, nil
	}
	return block, map[string]interface{}{field: p.BaseURL}, nil
}

func modelConfigObject(name, ns, releaseName string, p agentsv1alpha1.ModelProfile, provider, blockKey string, block map[string]interface{}) *unstructured.Unstructured {
	spec := map[string]interface{}{"provider": provider, "model": p.Model}
	if block != nil {
		spec[blockKey] = block
	}
	if p.Provider == "Gateway" {
		spec["apiKeySecret"] = agentcfg.LeaseSecretName(releaseName)
		spec["apiKeySecretKey"] = agentcfg.LeaseTokenKey
	} else if p.APIKeySecretRef != nil {
		spec["apiKeySecret"] = p.APIKeySecretRef.Name
		spec["apiKeySecretKey"] = p.APIKeySecretRef.Key
	}
	mc := kagentObject("ModelConfig")
	mc.SetName(name)
	mc.SetNamespace(ns)
	mc.Object["spec"] = spec
	return mc
}

// mcpToolEntries renders one inline.tools entry per ToolRef, sorted by server
// name. kagent requires exactly one of mcp|subAgent per entry; the server
// reference is the TypedObjectReference object form — v1.0.1 requires kind
// (RemoteMCPServer), main defaults it, and both accept the explicit kind, so
// it is always emitted. The reference resolves in-namespace, so namespace is
// omitted.
func mcpToolEntries(def *agentsv1alpha1.AgentDefinition, mcpByName map[string]agentsv1alpha1.MCPArtifact) ([]interface{}, error) {
	type entry struct {
		server string
		tools  []string
	}
	entries := make([]entry, 0, len(def.Spec.Tools))
	for _, tr := range def.Spec.Tools {
		if _, ok := mcpByName[tr.MCPRef.Name]; !ok {
			return nil, fmt.Errorf("referenced MCPArtifact %q not pre-fetched", tr.MCPRef.Name)
		}
		entries = append(entries, entry{server: tr.MCPRef.Name, tools: tr.Tools})
	}
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].server < entries[j].server })
	out := make([]interface{}, 0, len(entries))
	for _, e := range entries {
		mcp := map[string]interface{}{
			"server": map[string]interface{}{"kind": "RemoteMCPServer", "name": e.server},
		}
		if len(e.tools) > 0 {
			mcp["tools"] = stringSlice(e.tools)
		}
		out = append(out, map[string]interface{}{"mcp": mcp})
	}
	return out, nil
}

// stringSlice converts to the JSON-shaped form unstructured objects require:
// DeepCopyJSONValue panics on []string, so raw typed slices must never enter
// an unstructured .Object map.
func stringSlice(ss []string) []interface{} {
	out := make([]interface{}, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}

// subAgentEntries renders the parent's subAgent tool entries, sorted by name.
// SubAgentRef carries no description, so a fixed-template one is synthesized:
// the kagent CRD requires it (minLength 1) and omitting it fails every
// sub-agent release at admission.
func subAgentEntries(def *agentsv1alpha1.AgentDefinition, releaseName string) []interface{} {
	names := make([]string, 0, len(def.Spec.SubAgents))
	for _, sa := range def.Spec.SubAgents {
		names = append(names, sa.Name)
	}
	sort.Strings(names)
	out := make([]interface{}, 0, len(names))
	for _, n := range names {
		out = append(out, map[string]interface{}{
			"subAgent": map[string]interface{}{
				"name":        n,
				"description": "Weftplane-managed sub-agent " + n,
				"templateRef": map[string]interface{}{"name": agentTemplateName(releaseName, n)},
			},
		})
	}
	return out
}

// skillEntries renders inline.skills for one definition, sorted by name.
// Inline AgentSkills fail closed: kagent can only pull digest-pinned OCI
// artifacts, so an inline procedure has no faithful mapping (§5.3 rule 1).
func skillEntries(def *agentsv1alpha1.AgentDefinition, skills map[string]*agentsv1alpha1.AgentSkill) ([]interface{}, error) {
	type entry struct {
		name string
		oci  string
	}
	entries := make([]entry, 0, len(def.Spec.Skills))
	for _, pr := range def.Spec.Skills {
		skill := skills[pr.Ref.Name]
		if skill == nil {
			return nil, fmt.Errorf("referenced AgentSkill %q not pre-fetched", pr.Ref.Name)
		}
		art := skill.Spec.Source.Artifact
		if art == nil {
			return nil, refusef(reconcilekit.ReasonSkillsUnsupported, "inline skill %q has no OCI artifact; kagent requires digest-pinned sources", pr.Ref.Name)
		}
		if art.Digest != pr.Ref.Digest {
			return nil, fmt.Errorf("skill %q artifact digest %s does not match pinned digest %s", pr.Ref.Name, art.Digest, pr.Ref.Digest)
		}
		entries = append(entries, entry{name: pr.Ref.Name, oci: art.Repository + "@" + art.Digest})
	}
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].name < entries[j].name })
	out := make([]interface{}, 0, len(entries))
	for _, e := range entries {
		out = append(out, map[string]interface{}{
			"name": e.name,
			"source": map[string]interface{}{
				"artifact": map[string]interface{}{"oci": e.oci},
			},
		})
	}
	return out, nil
}

// promptData collects the prompt ConfigMap data for a definition set (the
// release definition plus its sub-agents), keyed prompt-<promptName> —
// AgentPrompt names are namespace-unique, so keys never collide across
// definitions. Template bodies join with a newline in declared order —
// deterministic.
func promptData(defs []*agentsv1alpha1.AgentDefinition, prompts map[string]*agentsv1alpha1.AgentPrompt) (map[string]string, error) {
	data := map[string]string{}
	for _, def := range defs {
		for _, pr := range def.Spec.Prompts {
			p := prompts[pr.Ref.Name]
			if p == nil {
				return nil, fmt.Errorf("referenced AgentPrompt %q not pre-fetched", pr.Ref.Name)
			}
			inline := p.Spec.Source.Inline
			if inline == nil {
				return nil, fmt.Errorf("prompt %q has no inline templates; kagent adapter supports inline prompts only", pr.Ref.Name)
			}
			parts := make([]string, 0, len(inline.Templates))
			for _, t := range inline.Templates {
				parts = append(parts, t.Template)
			}
			data["prompt-"+pr.Ref.Name] = strings.Join(parts, "\n")
		}
	}
	return data, nil
}

// promptConfigMapName is the release-scoped ConfigMap carrying the release's
// inline prompt bodies.
func promptConfigMapName(releaseName string) string {
	return "wp-" + releaseName + "-cfg"
}

// promptSources renders promptTemplate.dataSources: exactly one entry naming
// the prompt ConfigMap, alias omitted. The pinned CRD types the list as a
// map keyed by name (per-prompt entries sharing the ConfigMap name are
// rejected as duplicates, so 2+-prompt definitions could never sync), and
// with the alias omitted template bodies reference prompt data as
// include("<configmap>/prompt-<promptName>").
func promptSources(cmName string) []interface{} {
	return []interface{}{map[string]interface{}{"name": cmName}}
}

// remoteMCPServerObject maps one MCPArtifact: transport → protocol; remote →
// URL, image → the supporting controller's Service DNS. stdio fails closed.
// The description is required by kagent and is
// always deterministic; headersFrom carries secret references only — literal
// secret values are never rendered.
func remoteMCPServerObject(m agentsv1alpha1.MCPArtifact, ns string) (*unstructured.Unstructured, error) {
	var protocol string
	switch m.Spec.Transport {
	case "streamable-http":
		protocol = "STREAMABLE_HTTP"
	case "sse":
		protocol = "SSE"
	default:
		return nil, refusef(reconcilekit.ReasonStdioUnsupported, "stdio MCP %q is not supported by the kagent adapter", m.Name)
	}
	var url string
	switch {
	case m.Spec.Source.Remote != nil:
		url = m.Spec.Source.Remote.URL
	case m.Spec.Source.Image != nil:
		url = fmt.Sprintf("http://%s.%s.svc:%d", m.Name, ns, m.Spec.Source.Image.Port)
	case m.Spec.Source.Stdio != nil:
		return nil, refusef(reconcilekit.ReasonStdioUnsupported, "stdio MCP %q is not supported by the kagent adapter", m.Name)
	default:
		return nil, fmt.Errorf("MCPArtifact %q has no source", m.Name)
	}
	desc := m.Spec.Description
	if desc == "" {
		desc = "weftplane-managed MCP server " + m.Name
	}
	obj := kagentObject("RemoteMCPServer")
	obj.SetName(m.Name)
	obj.SetNamespace(ns)
	spec := map[string]interface{}{
		"protocol":    protocol,
		"url":         url,
		"description": desc,
	}
	if hf := headersFromEntries(m.Spec.HeadersFrom); len(hf) > 0 {
		spec["headersFrom"] = hf
	}
	obj.Object["spec"] = spec
	return obj, nil
}

// headersFromEntries renders HeaderSource as kagent headersFrom: the v1.0.1
// ValueSource is flat {name, key, type} with type Secret marking the
// secret-backed form (a nested secretKeyRef would be structurally pruned).
// Sorted by name for canonical output.
func headersFromEntries(hs []agentsv1alpha1.HeaderSource) []interface{} {
	sorted := make([]agentsv1alpha1.HeaderSource, len(hs))
	copy(sorted, hs)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Name < sorted[j].Name })
	out := make([]interface{}, 0, len(sorted))
	for _, h := range sorted {
		out = append(out, map[string]interface{}{
			"name": h.Name,
			"valueFrom": map[string]interface{}{
				"name": h.SecretKeyRef.Name,
				"key":  h.SecretKeyRef.Key,
				"type": "Secret",
			},
		})
	}
	return out
}

func agentTemplateName(releaseName, subName string) string {
	return "wp-" + releaseName + "-at-" + subName
}

func sortedNames(m map[string]*unstructured.Unstructured) []string {
	names := make([]string, 0, len(m))
	for k := range m {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

// Observe is limited for v1.0.0: kagent status aggregation lands post-GA,
// so it only reports whether any rendered children exist.
// Observe maps the fetched primary child (the kagent Agent CR) to an
// Observation. Available means the Agent's Ready condition is True for the
// object's current generation; egress grant admission is independent of Ready
// upstream and surfaces in Details only. Endpoint stays empty — the kagent
// path renders no Service, and that absence is the asserted contract.
func (a *Adapter) Observe(_ context.Context, in adapter.ObserveInput) (adapter.Observation, error) {
	obs := adapter.Observation{Details: map[string]string{}}
	agent := primaryAgent(in.Children)
	if agent == nil {
		return obs, nil
	}
	obs.Observed = true
	generation := agent.GetGeneration()
	conds, found, err := unstructured.NestedSlice(agent.Object, "status", "conditions")
	if err != nil || !found {
		return obs, nil
	}
	for _, c := range conds {
		m, ok := c.(map[string]interface{})
		if !ok {
			continue
		}
		ct, _, _ := unstructured.NestedString(m, "type")
		cs, _, _ := unstructured.NestedString(m, "status")
		og, _, _ := unstructured.NestedInt64(m, "observedGeneration")
		switch ct {
		case "Ready":
			if cs == "True" && og == generation {
				obs.Available = true
			}
			if reason, ok, _ := unstructured.NestedString(m, "reason"); ok && reason != "" {
				obs.Details["readyReason"] = reason
			}
			if msg, ok, _ := unstructured.NestedString(m, "message"); ok && msg != "" {
				obs.Details["readyMessage"] = msg
			}
		case "EgressPoliciesApplied":
			if cs != "True" {
				if reason, ok, _ := unstructured.NestedString(m, "reason"); ok && reason != "" {
					obs.Details["egress"] = reason
				}
			}
		}
	}
	if warnings, ok, _ := unstructured.NestedStringSlice(agent.Object, "status", "warnings"); ok && len(warnings) > 0 {
		obs.Details["warnings"] = strings.Join(warnings, "; ")
	}
	return obs, nil
}

// primaryAgent finds the kagent Agent among the fetched observe children.
func primaryAgent(children []client.Object) *unstructured.Unstructured {
	for _, c := range children {
		u, ok := c.(*unstructured.Unstructured)
		if !ok {
			continue
		}
		gvk := u.GroupVersionKind()
		if gvk.Group == kagentGroup && gvk.Kind == "Agent" {
			return u
		}
	}
	return nil
}

// Health maps an Observation to release health, mirroring the controller's
// Ready mapping: Unknown when the Agent is absent, Progressing while present
// but not Ready for the current generation, Healthy once it is.
func (a *Adapter) Health(obs adapter.Observation) adapter.Health {
	switch {
	case !obs.Observed:
		return adapter.HealthUnknown
	case obs.Available:
		return adapter.HealthHealthy
	default:
		return adapter.HealthProgressing
	}
}
