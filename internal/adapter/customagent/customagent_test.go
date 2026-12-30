package customagent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	agentsv1alpha1 "github.com/weftplane/weftplane-operator/api/v1alpha1"
	"github.com/weftplane/weftplane-operator/internal/adapter"
	"github.com/weftplane/weftplane-operator/internal/agentcfg"
	reconcile "github.com/weftplane/weftplane-operator/internal/reconcile"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const digestA = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
const digestB = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

func testAdapter(t *testing.T) *Adapter {
	t.Helper()
	a, err := New(Options{
		PullerImage:  "ghcr.io/weftplane/bundle-puller@" + digestA,
		RuntimeImage: "ghcr.io/weftplane/agent-runtime@" + digestB,
	})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func fixture() adapter.RenderInput {
	release := &agentsv1alpha1.AgentRelease{
		ObjectMeta: metav1.ObjectMeta{Name: "r1", Namespace: "agents"},
		Spec: agentsv1alpha1.AgentReleaseSpec{
			Artifact: agentsv1alpha1.ArtifactRef{
				Repository: "ghcr.io/weftplane/bundles",
				Digest:     "sha256:" + strings.Repeat("c", 64),
			},
			Runtime: agentsv1alpha1.RuntimeSpec{Replicas: int32Ptr(2)},
		},
	}
	def := &agentsv1alpha1.AgentDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "helper", Namespace: "agents"},
		Spec: agentsv1alpha1.AgentDefinitionSpec{
			ModelProfile: agentsv1alpha1.ModelProfile{
				Provider:        "Anthropic",
				Model:           "claude-sonnet-5-5",
				APIKeySecretRef: &agentsv1alpha1.SecretKeyRef{Name: "model-key", Key: "api-key"},
			},
			Instructions: agentsv1alpha1.Instructions{Inline: ptr("Be helpful.")},
			Tools: []agentsv1alpha1.ToolRef{{
				MCPRef: agentsv1alpha1.LocalObjectRef{Name: "weather"},
				Tools:  []string{"lookup"},
			}},
			Skills:  []agentsv1alpha1.PinnedRef{{Ref: agentsv1alpha1.ObjectDigestRef{Name: "triage", Digest: digestA}}},
			Prompts: []agentsv1alpha1.PinnedRef{{Ref: agentsv1alpha1.ObjectDigestRef{Name: "greeting", Digest: digestB}}},
		},
	}
	sub := def.DeepCopy()
	sub.Name = "sub-helper"
	sub.Spec.Instructions = agentsv1alpha1.Instructions{ArtifactRef: &agentsv1alpha1.ArtifactRef{
		Repository: "ghcr.io/weftplane/bundles", Digest: digestA, Path: "prompts.md",
	}}
	mcp := agentsv1alpha1.MCPArtifact{
		ObjectMeta: metav1.ObjectMeta{Name: "weather", Namespace: "agents"},
		Spec: agentsv1alpha1.MCPArtifactSpec{
			Transport: "streamable-http",
			Source: agentsv1alpha1.MCPSource{Image: &agentsv1alpha1.MCPImageSource{
				Repository: "ghcr.io/weftplane/mcp-weather",
				Digest:     digestA,
				Port:       8080,
			}},
			HeadersFrom: []agentsv1alpha1.HeaderSource{{
				Name:         "Authorization",
				SecretKeyRef: agentsv1alpha1.SecretKeyRef{Name: "weather-auth", Key: "token"},
			}},
		},
	}
	return adapter.RenderInput{
		Release:        release,
		Definition:     def,
		SubDefinitions: map[string]*agentsv1alpha1.AgentDefinition{"sub-helper": sub},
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
					Templates: []agentsv1alpha1.PromptTemplate{{Name: "system", Template: "Hello {{.name}}"}},
				}},
			}},
		},
		MCPServers: []agentsv1alpha1.MCPArtifact{mcp},
		Values: map[string]agentsv1alpha1.ValueSource{
			"api_token": {SecretKeyRef: &agentsv1alpha1.SecretKeyRef{Name: "vals", Key: "token"}},
			"log_level": {Value: "debug"},
		},
	}
}

func ptr(s string) *string { return &s }

func int32Ptr(i int32) *int32 { return &i }

func TestNewRejectsUnpinnedImages(t *testing.T) {
	cases := map[string]Options{
		"tag":        {PullerImage: "repo/img:latest", RuntimeImage: "repo/rt@" + digestA},
		"no pin":     {PullerImage: "repo/img", RuntimeImage: "repo/rt@" + digestA},
		"short":      {PullerImage: "repo/img@sha256:abc", RuntimeImage: "repo/rt@" + digestA},
		"upper hex":  {PullerImage: "repo/img@sha256:" + strings.ToUpper(strings.Repeat("a", 64)), RuntimeImage: "repo/rt@" + digestA},
		"bad digest": {PullerImage: "repo/rt@" + digestA, RuntimeImage: "repo/img@sha1:" + strings.Repeat("a", 40)},
	}
	for name, opts := range cases {
		if _, err := New(opts); err == nil {
			t.Errorf("%s: New accepted an unpinned image", name)
		}
	}
	if _, err := New(Options{PullerImage: "repo/img@" + digestA, RuntimeImage: "repo/rt@" + digestB}); err != nil {
		t.Errorf("valid pins rejected: %v", err)
	}
}

// TestDefineDeterministic is the G-O7 invariant: two Identical renders produce
// an identical digest-set, including when maps are built in different orders.
func TestDefineDeterministic(t *testing.T) {
	a := testAdapter(t)
	ctx := context.Background()

	in1 := fixture()
	in2 := fixture()
	// Rebuild values in a different insertion order; Go randomizes map range
	// order but the adapter must sort before rendering.
	in2.Values = map[string]agentsv1alpha1.ValueSource{
		"log_level": {Value: "debug"},
		"api_token": {SecretKeyRef: &agentsv1alpha1.SecretKeyRef{Name: "vals", Key: "token"}},
	}

	kids1, err := a.Define(ctx, in1)
	if err != nil {
		t.Fatal(err)
	}
	kids2, err := a.Define(ctx, in2)
	if err != nil {
		t.Fatal(err)
	}
	_, set1, err := reconcile.DigestSet(kids1)
	if err != nil {
		t.Fatal(err)
	}
	_, set2, err := reconcile.DigestSet(kids2)
	if err != nil {
		t.Fatal(err)
	}
	if set1 != set2 {
		t.Fatalf("digest-set differs across identical renders:\n%s\n%s", set1, set2)
	}
	if len(kids1) != 6 {
		t.Fatalf("expected 6 children (main + 1 sub-agent, each Deployment+ConfigMap+Service), got %d", len(kids1))
	}
}

func childByName(children []client.Object, name string) client.Object {
	for _, o := range children {
		if o.GetName() == name {
			return o
		}
	}
	return nil
}

// childByKindName finds a child by concrete type + name; the Deployment and
// Service of one unit share a name (§5.8).
func childByKindName[T client.Object](children []client.Object, name string) T {
	for _, o := range children {
		if o.GetName() == name {
			if v, ok := o.(T); ok {
				return v
			}
		}
	}
	var zero T
	return zero
}

func TestSecretSafety(t *testing.T) {
	a := testAdapter(t)
	children, err := a.Define(context.Background(), fixture())
	if err != nil {
		t.Fatal(err)
	}
	dep, ok := childByName(children, "wp-r1").(*appsv1.Deployment)
	if !ok {
		t.Fatal("wp-r1 Deployment not rendered")
	}
	cm, ok := childByName(children, "wp-r1-cfg").(*corev1.ConfigMap)
	if !ok {
		t.Fatal("wp-r1-cfg ConfigMap not rendered")
	}
	cfgJSON := cm.Data["config.json"]

	// Every env var must carry its secret via valueFrom; no plaintext env values.
	for _, c := range dep.Spec.Template.Spec.Containers {
		for _, e := range c.Env {
			if e.Value != "" {
				t.Errorf("env %s carries a plaintext value (D10)", e.Name)
			}
			if e.ValueFrom == nil || e.ValueFrom.SecretKeyRef == nil {
				t.Errorf("env %s has no secretKeyRef", e.Name)
			}
		}
	}
	// Secret values are referenced from config by env name only.
	if !strings.Contains(cfgJSON, "WP_API_KEY") {
		t.Error("config.json does not reference WP_API_KEY")
	}
	if !strings.Contains(cfgJSON, "WP_VALUE_API_TOKEN") {
		t.Error("config.json does not reference the secret value env name")
	}
	if strings.Contains(cfgJSON, "model-key") || strings.Contains(cfgJSON, "weather-auth") {
		t.Error("config.json embeds a secret object name")
	}
	// MCP image source maps to Service DNS with the header env reference.
	if !strings.Contains(cfgJSON, "weather.agents.svc:8080") {
		t.Error("MCP image source did not map to Service DNS")
	}
	if !strings.Contains(cfgJSON, "WP_MCP_WEATHER_0_AUTHORIZATION") {
		t.Error("MCP header secret env name missing from config")
	}
}

func TestGatewayProviderRendersLeaseMount(t *testing.T) {
	const gw = "http://gateway.weftplane-system.svc:8080/v1"
	a, err := New(Options{
		PullerImage:     "ghcr.io/weftplane/bundle-puller@" + digestA,
		RuntimeImage:    "ghcr.io/weftplane/agent-runtime@" + digestB,
		GatewayEndpoint: gw,
	})
	if err != nil {
		t.Fatal(err)
	}
	in := fixture()
	profile := agentsv1alpha1.ModelProfile{Provider: "Gateway", Model: "claude-haiku-5-5"}
	in.Definition.Spec.ModelProfile = profile
	in.SubDefinitions["sub-helper"].Spec.ModelProfile = profile
	children, err := a.Define(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	for _, unitName := range []string{"wp-r1", "wp-r1-sub-sub-helper"} {
		dep, ok := childByName(children, unitName).(*appsv1.Deployment)
		if !ok {
			t.Fatalf("%s Deployment not rendered", unitName)
		}
		var leaseVol *corev1.Volume
		for i := range dep.Spec.Template.Spec.Volumes {
			if dep.Spec.Template.Spec.Volumes[i].Name == "lease" {
				leaseVol = &dep.Spec.Template.Spec.Volumes[i]
			}
		}
		if leaseVol == nil || leaseVol.Secret == nil || leaseVol.Secret.SecretName != "wp-gw-lease-r1" {
			t.Fatalf("%s lease volume = %+v", unitName, leaseVol)
		}
		mounted := false
		for _, m := range dep.Spec.Template.Spec.Containers[0].VolumeMounts {
			if m.Name == "lease" && m.MountPath == agentcfg.LeaseMountPath && m.ReadOnly {
				mounted = true
			}
		}
		if !mounted {
			t.Errorf("%s container does not mount the lease Secret read-only at %s", unitName, agentcfg.LeaseMountPath)
		}
		foundEnv := false
		for _, e := range dep.Spec.Template.Spec.Containers[0].Env {
			if e.Name == "WP_API_KEY" {
				t.Errorf("%s Gateway pod must not read a provider API key Secret", unitName)
			}
			if e.Name == agentcfg.LeaseTokenFileEnv {
				foundEnv = true
				if e.Value != agentcfg.LeaseTokenPath || e.ValueFrom != nil {
					t.Errorf("%s %s env = %+v", unitName, agentcfg.LeaseTokenFileEnv, e)
				}
			}
		}
		if !foundEnv {
			t.Errorf("%s missing %s env", unitName, agentcfg.LeaseTokenFileEnv)
		}
	}
	cm := childByName(children, "wp-r1-cfg").(*corev1.ConfigMap)
	var cfg agentcfg.Config
	if err := json.Unmarshal([]byte(cm.Data["config.json"]), &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Model.Provider != "Gateway" || cfg.Model.BaseURL != gw || cfg.Model.APIKeyEnv != "" {
		t.Errorf("rendered model config = %+v", cfg.Model)
	}
	if strings.Contains(cm.Data["config.json"], "model-key") {
		t.Error("Gateway config embeds a provider key Secret name")
	}
}

func TestGatewayProviderFailClosed(t *testing.T) {
	const gw = "http://gateway.weftplane-system.svc:8080/v1"
	render := func(a *Adapter, mod func(*agentsv1alpha1.ModelProfile)) error {
		profile := agentsv1alpha1.ModelProfile{Provider: "Gateway", Model: "m1"}
		if mod != nil {
			mod(&profile)
		}
		in := fixture()
		in.Definition.Spec.ModelProfile = profile
		in.SubDefinitions["sub-helper"].Spec.ModelProfile = profile
		_, err := a.Define(context.Background(), in)
		return err
	}
	providerUnsupported := func(err error) bool {
		var re *adapter.RenderError
		return errors.As(err, &re) && re.Reason == reconcile.ReasonProviderUnsupported
	}

	if err := render(testAdapter(t), nil); !providerUnsupported(err) {
		t.Errorf("unset gatewayEndpoint err = %v, want ProviderUnsupported", err)
	}
	a, err := New(Options{
		PullerImage:     "ghcr.io/weftplane/bundle-puller@" + digestA,
		RuntimeImage:    "ghcr.io/weftplane/agent-runtime@" + digestB,
		GatewayEndpoint: gw,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := render(a, func(p *agentsv1alpha1.ModelProfile) {
		p.APIKeySecretRef = &agentsv1alpha1.SecretKeyRef{Name: "k", Key: "key"}
	}); !providerUnsupported(err) {
		t.Errorf("Gateway + apiKeySecretRef err = %v, want ProviderUnsupported", err)
	}
	if err := render(a, func(p *agentsv1alpha1.ModelProfile) {
		p.BaseURL = "https://elsewhere.example.com"
	}); !providerUnsupported(err) {
		t.Errorf("Gateway + baseUrl err = %v, want ProviderUnsupported", err)
	}
}

func TestSubAgentNamingAndPullManifest(t *testing.T) {
	a := testAdapter(t)
	children, err := a.Define(context.Background(), fixture())
	if err != nil {
		t.Fatal(err)
	}
	subDep, ok := childByName(children, "wp-r1-sub-sub-helper").(*appsv1.Deployment)
	if !ok {
		t.Fatal("sub-agent Deployment wp-r1-sub-sub-helper not rendered")
	}
	if sel := subDep.Spec.Selector.MatchLabels["agents.weftplane.io/release"]; sel != "r1-sub-sub-helper" {
		t.Errorf("sub-agent selector label = %q", sel)
	}
	mainDep := childByName(children, "wp-r1").(*appsv1.Deployment)
	if sel := mainDep.Spec.Selector.MatchLabels["agents.weftplane.io/release"]; sel != "r1" {
		t.Errorf("main selector label = %q", sel)
	}
	if *mainDep.Spec.Replicas != 2 {
		t.Errorf("replicas = %d, want 2", *mainDep.Spec.Replicas)
	}
	if mainDep.Spec.Template.Spec.AutomountServiceAccountToken == nil || *mainDep.Spec.Template.Spec.AutomountServiceAccountToken {
		t.Error("automountServiceAccountToken must be false")
	}

	cm := childByName(children, "wp-r1-cfg").(*corev1.ConfigMap)
	var pulls []pullEntry
	if err := json.Unmarshal([]byte(cm.Data["pull.json"]), &pulls); err != nil {
		t.Fatal(err)
	}
	var dests []string
	for _, p := range pulls {
		dests = append(dests, p.Dest)
	}
	if want, got := "agent/ skills/triage", strings.Join(dests, " "); got != want {
		t.Errorf("pull manifest dests = %q, want %q", got, want)
	}
	// The sub-agent pulls its artifact instructions in its own manifest.
	subCM := childByName(children, "wp-r1-sub-sub-helper-cfg").(*corev1.ConfigMap)
	if !strings.Contains(subCM.Data["pull.json"], "instructions/prompts.md") {
		t.Errorf("sub-agent pull manifest missing instructions entry: %s", subCM.Data["pull.json"])
	}
}

func TestObserveAndHealth(t *testing.T) {
	a := testAdapter(t)
	release := fixture().Release
	ctx := context.Background()

	obs, err := a.Observe(ctx, adapter.ObserveInput{Release: release, Children: nil})
	if err != nil {
		t.Fatal(err)
	}
	if a.Health(obs) != adapter.HealthUnknown {
		t.Errorf("missing workload health = %s, want Unknown", a.Health(obs))
	}

	dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "wp-r1"}}
	obs, err = a.Observe(ctx, adapter.ObserveInput{Release: release, Children: []client.Object{dep}})
	if err != nil {
		t.Fatal(err)
	}
	if a.Health(obs) != adapter.HealthProgressing {
		t.Errorf("unavailable workload health = %s, want Progressing", a.Health(obs))
	}

	dep.Status.Conditions = []appsv1.DeploymentCondition{{
		Type:   appsv1.DeploymentAvailable,
		Status: corev1.ConditionTrue,
	}}
	obs, err = a.Observe(ctx, adapter.ObserveInput{Release: release, Children: []client.Object{dep}})
	if err != nil {
		t.Fatal(err)
	}
	if a.Health(obs) != adapter.HealthHealthy {
		t.Errorf("available workload health = %s, want Healthy", a.Health(obs))
	}
}

// TestA2AServicePlumbing is the §5.8 assertion: every custom-agent
// unit renders a per-unit A2A Service (cluster plumbing for Gateway
// discovery) while status.endpoint publication stays out of the contract —
// the render carries no status object at all, for any child.
func TestA2AServicePlumbing(t *testing.T) {
	a := testAdapter(t)
	children, err := a.Define(context.Background(), fixture())
	if err != nil {
		t.Fatal(err)
	}
	for name, sel := range map[string]string{
		"wp-r1":                "r1",
		"wp-r1-sub-sub-helper": "r1-sub-sub-helper",
	} {
		svc := childByKindName[*corev1.Service](children, name)
		if svc == nil {
			t.Fatalf("A2A Service %s not rendered", name)
		}
		if svc.Spec.Type != corev1.ServiceTypeClusterIP {
			t.Errorf("%s: Service type = %v, want ClusterIP", name, svc.Spec.Type)
		}
		if got := svc.Spec.Selector["agents.weftplane.io/release"]; got != sel {
			t.Errorf("%s: Service selector = %q, want %q", name, got, sel)
		}
		if len(svc.Spec.Ports) != 1 {
			t.Fatalf("%s: Service ports = %d, want 1", name, len(svc.Spec.Ports))
		}
		p := svc.Spec.Ports[0]
		if p.Name != "a2a" || p.Port != 80 || p.TargetPort != intstr.FromInt32(8080) {
			t.Errorf("%s: Service port = %s %d -> %v, want a2a 80 -> 8080", name, p.Name, p.Port, p.TargetPort)
		}
	}

	dep := childByKindName[*appsv1.Deployment](children, "wp-r1")
	if dep == nil {
		t.Fatal("wp-r1 Deployment not rendered")
	}
	var serving bool
	for _, c := range dep.Spec.Template.Spec.Containers {
		if c.Name != "agent" {
			continue
		}
		for _, p := range c.Ports {
			if p.ContainerPort == 8080 {
				serving = true
			}
		}
	}
	if !serving {
		t.Error("agent container does not declare the 8080 A2A port")
	}

	// The runtime's contract parse (agentcfg) reads back the card identity —
	// the render→parse round-trip is the §5.8 drift tripwire.
	cm := childByKindName[*corev1.ConfigMap](children, "wp-r1-cfg")
	if cm == nil {
		t.Fatal("wp-r1-cfg ConfigMap not rendered")
	}
	raw := []byte(cm.Data["config.json"])
	var cfg agentcfg.Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Name != "helper" || cfg.URL != "http://wp-r1.agents.svc" {
		t.Errorf("card identity = %q / %q, want helper / http://wp-r1.agents.svc", cfg.Name, cfg.URL)
	}
	again, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if string(again) != string(raw) {
		t.Error("config.json is not canonical for agentcfg.Config (round-trip drift)")
	}
}
