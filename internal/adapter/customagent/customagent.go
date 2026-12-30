// Package customagent is the fallback runtime adapter: it renders
// an AgentRelease as a Deployment + ConfigMap (§4.10 custom-agent column) with
// an init-container that pulls bundle layers by digest. No secret material is
// ever rendered into the ConfigMap — every secret path is valueFrom.
package customagent

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	agentsv1alpha1 "github.com/weftplane/weftplane-operator/api/v1alpha1"
	"github.com/weftplane/weftplane-operator/internal/adapter"
	"github.com/weftplane/weftplane-operator/internal/agentcfg"
	reconcilekit "github.com/weftplane/weftplane-operator/internal/reconcile"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// A2A serving ports (§5.8): the runtime binds 8080; the per-unit Service
// publishes it on 80.
const (
	a2aContainerPort = 8080
	a2aServicePort   = 80
)

// Options are the digest-pinned images the adapter renders. Both are required
// and must carry a sha256 pin — a mutable tag here would break the no-tag rule
// (§5.4) and the init-container swap defense.
type Options struct {
	// PullerImage is the bundle-puller image, name@sha256:... The puller reads
	// /cfg/pull.json and fetches each artifact into /bundle by digest; its
	// registry-auth contract is the puller image's own.
	PullerImage string
	// RuntimeImage is the generic agent runtime image, name@sha256:..., which
	// mounts /bundle and reads the rendered config.
	RuntimeImage string
	// GatewayEndpoint is the Gateway endpoint for provider Gateway profiles.
	// Empty is legal at construction; Gateway profiles fail closed at render.
	GatewayEndpoint string
}

// New validates Options and returns the adapter. Fail-closed: an unpinned
// image is a construction error, never a render-time surprise.
func New(opts Options) (*Adapter, error) {
	if err := checkPinned("puller", opts.PullerImage); err != nil {
		return nil, err
	}
	if err := checkPinned("runtime", opts.RuntimeImage); err != nil {
		return nil, err
	}
	return &Adapter{opts: opts}, nil
}

func checkPinned(name, img string) error {
	repo, digest, ok := strings.Cut(img, "@")
	bad := fmt.Errorf("custom-agent %s image must be name@sha256:<64 hex>, got %q", name, img)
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

// Adapter renders the custom-agent fallback (§4.10).
type Adapter struct {
	opts Options
}

// Name implements RuntimeAdapter; equals the AgentRelease runtime adapter string.
func (a *Adapter) Name() string { return "custom-agent" }

// For implements RuntimeAdapter.
func (a *Adapter) For(runtime string) bool { return runtime == "custom-agent" }

// RendersRuntimeShape implements RuntimeShaper: the rendered Deployment
// consumes spec.runtime (replicas, resources, imagePullSecrets,
// serviceAccountName) directly, so any explicit shape is honored (§4.2).
func (a *Adapter) RendersRuntimeShape() bool { return true }

// envName sanitizes a key into a WP_-prefixed env var name. Distinct keys
// colliding onto one name fail closed later: duplicate env vars are rejected
// by the apiserver, surfacing as SyncFailed rather than a silent overwrite.
func envName(prefix, key string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(prefix + key) {
		switch {
		case r >= 'A' && r <= 'Z' || r >= '0' && r <= '9':
			b.WriteRune(r)
		case b.Len() > 0:
			b.WriteByte('_')
		}
	}
	if name := strings.Trim(b.String(), "_"); name != "" {
		return name
	}
	return "WP_UNNAMED"
}

// pullEntry is one artifact the init-container fetches by digest.
type pullEntry struct {
	Repository string `json:"repository"`
	Digest     string `json:"digest"`
	Dest       string `json:"dest"`
}

// The config contract is owned by internal/agentcfg (§5.8); these aliases keep
// the render-side call sites stable while the runtime parses the same type.
type (
	agentConfig     = agentcfg.Config
	modelConfig     = agentcfg.Model
	mcpServerConfig = agentcfg.MCPServer
	skillConfig     = agentcfg.Skill
	promptConfig    = agentcfg.Prompt
)

// Define renders the release children (§4.10). Pure.
func (a *Adapter) Define(ctx context.Context, in adapter.RenderInput) ([]client.Object, error) {
	if in.Release == nil {
		return nil, fmt.Errorf("render input missing release")
	}
	main := unit{
		Release:    in.Release,
		Definition: in.Definition,
		Skills:     in.Skills,
		Prompts:    in.Prompts,
		MCPServers: in.MCPServers,
		Values:     in.Values,
	}
	children, err := a.renderUnit(main)
	if err != nil {
		return nil, err
	}
	// Sub-agents: one Deployment+ConfigMap per resolved definition (§4.1/§4.10).
	// They share the MCP/prompt/skill pools but not the release values.
	names := make([]string, 0, len(in.SubDefinitions))
	for name := range in.SubDefinitions {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		kids, err := a.renderUnit(unit{
			Release:    in.Release,
			Definition: in.SubDefinitions[name],
			Skills:     in.Skills,
			Prompts:    in.Prompts,
			MCPServers: in.MCPServers,
			Suffix:     "-sub-" + name,
		})
		if err != nil {
			return nil, fmt.Errorf("sub-agent %q: %w", name, err)
		}
		children = append(children, kids...)
	}
	return children, nil
}

// unit is one rendered agent (the release itself or a sub-agent).
type unit struct {
	Release    *agentsv1alpha1.AgentRelease
	Definition *agentsv1alpha1.AgentDefinition
	Skills     map[string]*agentsv1alpha1.AgentSkill
	Prompts    map[string]*agentsv1alpha1.AgentPrompt
	MCPServers []agentsv1alpha1.MCPArtifact
	Values     map[string]agentsv1alpha1.ValueSource
	Suffix     string
}

func (a *Adapter) renderUnit(u unit) ([]client.Object, error) {
	if u.Definition == nil {
		return nil, fmt.Errorf("definition is required for custom-agent rendering")
	}
	replicas := int32(1)
	if u.Release.Spec.Runtime.Replicas != nil {
		replicas = *u.Release.Spec.Runtime.Replicas
	}
	base := "wp-" + u.Release.Name + u.Suffix
	cfg, env, pulls, err := a.buildConfig(u)
	if err != nil {
		return nil, err
	}
	// Identity for the A2A agent card (§5.8): the definition's name/description
	// and this unit's Service DNS.
	cfg.Name = u.Definition.Name
	cfg.Description = u.Definition.Spec.Description
	cfg.URL = "http://" + base + "." + u.Release.Namespace + ".svc"
	cfgBytes, err := json.Marshal(cfg)
	if err != nil {
		return nil, fmt.Errorf("marshal agent config: %w", err)
	}
	pullBytes, err := json.Marshal(pulls)
	if err != nil {
		return nil, fmt.Errorf("marshal pull manifest: %w", err)
	}

	// §4.10 names the dedicated keys; config.json is the runtime's machine
	// contract and embeds the same content.
	cmData := map[string]string{
		"config.json": string(cfgBytes),
		"pull.json":   string(pullBytes),
	}
	if cfg.Instructions != "" {
		cmData["instructions"] = cfg.Instructions
	}
	if len(cfg.OutputSchema) > 0 {
		cmData["output-schema.json"] = string(cfg.OutputSchema)
	}
	cm := &corev1.ConfigMap{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{Name: base + "-cfg", Namespace: u.Release.Namespace, Labels: unitLabels(u.Release)},
		Data:       cmData,
	}
	dep := &appsv1.Deployment{
		TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
		ObjectMeta: metav1.ObjectMeta{Name: base, Namespace: u.Release.Namespace, Labels: unitLabels(u.Release)},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: selectorLabels(u.Release, u.Suffix)},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: selectorLabels(u.Release, u.Suffix)},
				Spec:       a.podSpec(u, base, env, cfg.Model.Provider == "Gateway"),
			},
		},
	}
	// §5.8 plumbing, not publication: the A2A Service is discovered
	// by the Gateway via labels; status.endpoint stays ABSENT for both
	// adapters in v0.1.
	svc := &corev1.Service{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Service"},
		ObjectMeta: metav1.ObjectMeta{Name: base, Namespace: u.Release.Namespace, Labels: unitLabels(u.Release)},
		Spec: corev1.ServiceSpec{
			Type:     corev1.ServiceTypeClusterIP,
			Selector: selectorLabels(u.Release, u.Suffix),
			Ports: []corev1.ServicePort{{
				Name:       "a2a",
				Protocol:   corev1.ProtocolTCP,
				Port:       a2aServicePort,
				TargetPort: intstr.FromInt32(a2aContainerPort),
			}},
		},
	}
	return []client.Object{cm, dep, svc}, nil
}

func unitLabels(r *agentsv1alpha1.AgentRelease) map[string]string {
	return map[string]string{
		"app.kubernetes.io/managed-by": "weftplane-operator",
		"agents.weftplane.io/kind":     "agent",
	}
}

func selectorLabels(r *agentsv1alpha1.AgentRelease, suffix string) map[string]string {
	return map[string]string{
		"app.kubernetes.io/managed-by": "weftplane-operator",
		"agents.weftplane.io/release":  r.Name + suffix,
	}
}

// buildConfig produces the agent config, env vars, and pull manifest for one
// unit. Secret material never enters cfg: it goes to env, and cfg
// references the env var name.
func (a *Adapter) buildConfig(u unit) (cfg agentConfig, env []corev1.EnvVar, pulls []pullEntry, err error) {
	def := u.Definition
	profile := def.Spec.ModelProfile
	cfg.Model = modelConfig{
		Provider: profile.Provider,
		Model:    profile.Model,
		BaseURL:  profile.BaseURL,
		Params:   profile.Parameters,
	}
	if profile.Provider == "Gateway" {
		endpoint := strings.TrimSpace(a.opts.GatewayEndpoint)
		if endpoint == "" {
			return cfg, env, pulls, &adapter.RenderError{Reason: reconcilekit.ReasonProviderUnsupported, Err: fmt.Errorf("provider Gateway requires the chart value adapters.customAgent.gatewayEndpoint, which is unset; the operator will not guess an endpoint (§5.3 rule 1)")}
		}
		if profile.APIKeySecretRef != nil {
			return cfg, env, pulls, &adapter.RenderError{Reason: reconcilekit.ReasonProviderUnsupported, Err: fmt.Errorf("provider Gateway holds provider keys at the Gateway (D10); drop ModelProfile.apiKeySecretRef or declare the provider directly")}
		}
		if profile.BaseURL != "" {
			return cfg, env, pulls, &adapter.RenderError{Reason: reconcilekit.ReasonProviderUnsupported, Err: fmt.Errorf("provider Gateway routes through the chart-configured gatewayEndpoint; ModelProfile.baseUrl would be silently dropped")}
		}
		cfg.Model.BaseURL = endpoint
		env = append(env, corev1.EnvVar{Name: agentcfg.LeaseTokenFileEnv, Value: agentcfg.LeaseTokenPath})
	} else if profile.APIKeySecretRef != nil {
		cfg.Model.APIKeyEnv = "WP_API_KEY"
		env = append(env, corev1.EnvVar{
			Name: "WP_API_KEY",
			ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: profile.APIKeySecretRef.Name},
				Key:                  profile.APIKeySecretRef.Key,
			}},
		})
	}

	// The release bundle is pulled into every unit (sub-definitions may be
	// bundle-embedded).
	art := u.Release.Spec.Artifact
	pulls = append(pulls, pullEntry{Repository: art.Repository, Digest: art.Digest, Dest: "agent/"})

	switch {
	case def.Spec.Instructions.Inline != nil:
		cfg.Instructions = *def.Spec.Instructions.Inline
	case def.Spec.Instructions.ArtifactRef != nil:
		ref := *def.Spec.Instructions.ArtifactRef
		cfg.InstructionsArtifact = &ref
		pulls = append(pulls, pullEntry{Repository: ref.Repository, Digest: ref.Digest, Dest: "instructions/" + ref.Path})
	default:
		return cfg, env, pulls, fmt.Errorf("instructions configMapRef must be resolved to inline by the controller before Define")
	}

	if def.Spec.OutputSchema != nil {
		raw, err := json.Marshal(def.Spec.OutputSchema)
		if err != nil {
			return cfg, env, pulls, fmt.Errorf("marshal output schema: %w", err)
		}
		cfg.OutputSchema = raw
	}

	mcpByName := make(map[string]agentsv1alpha1.MCPArtifact, len(u.MCPServers))
	for _, m := range u.MCPServers {
		mcpByName[m.Name] = m
	}
	for _, tr := range def.Spec.Tools {
		m, ok := mcpByName[tr.MCPRef.Name]
		if !ok {
			return cfg, env, pulls, fmt.Errorf("referenced MCPArtifact %q not pre-fetched", tr.MCPRef.Name)
		}
		mc, mcpEnv, err := mcpConfig(m, tr.Tools)
		if err != nil {
			return cfg, env, pulls, err
		}
		env = append(env, mcpEnv...)
		cfg.MCPServers = append(cfg.MCPServers, mc)
	}

	for _, pr := range def.Spec.Skills {
		skill := u.Skills[pr.Ref.Name]
		if skill == nil {
			return cfg, env, pulls, fmt.Errorf("referenced AgentSkill %q not pre-fetched", pr.Ref.Name)
		}
		sc := skillConfig{Name: pr.Ref.Name, Digest: pr.Ref.Digest, RequiredTools: skill.Spec.RequiredTools}
		if inline := skill.Spec.Source.Inline; inline != nil {
			sc.Procedure = inline.Procedure
			sc.Examples = inline.Examples
		} else if art := skill.Spec.Source.Artifact; art != nil {
			pulls = append(pulls, pullEntry{Repository: art.Repository, Digest: art.Digest, Dest: "skills/" + pr.Ref.Name})
		}
		cfg.Skills = append(cfg.Skills, sc)
	}

	for _, pr := range def.Spec.Prompts {
		p := u.Prompts[pr.Ref.Name]
		if p == nil {
			return cfg, env, pulls, fmt.Errorf("referenced AgentPrompt %q not pre-fetched", pr.Ref.Name)
		}
		pc := promptConfig{Name: pr.Ref.Name}
		if inline := p.Spec.Source.Inline; inline != nil {
			pc.Templates = map[string]string{}
			for _, t := range inline.Templates {
				pc.Templates[t.Name] = t.Template
			}
			for _, v := range p.Spec.Variables {
				pc.Variables = append(pc.Variables, v.Name)
			}
		}
		cfg.Prompts = append(cfg.Prompts, pc)
	}

	// Values: plain data into config; secret refs become env vars referenced
	// by name. ValueSource is exactly-one by schema; the default guards
	// invalid in-memory input.
	cfg.Values = map[string]string{}
	cfg.ValuesSecretEnv = map[string]string{}
	keys := make([]string, 0, len(u.Values))
	for k := range u.Values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		vs := u.Values[k]
		switch {
		case vs.SecretKeyRef != nil:
			name := envName("WP_VALUE_", k)
			cfg.ValuesSecretEnv[k] = name
			env = append(env, corev1.EnvVar{
				Name: name,
				ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: vs.SecretKeyRef.Name},
					Key:                  vs.SecretKeyRef.Key,
				}},
			})
		case vs.Value != "":
			cfg.Values[k] = vs.Value
		default:
			return cfg, env, pulls, fmt.Errorf("value %q has neither value nor secretKeyRef", k)
		}
	}
	return cfg, env, pulls, nil
}

// mcpConfig renders one MCPArtifact into the runtime config section (§4.10):
// image → Service DNS; remote → URL; stdio → command/args.
func mcpConfig(m agentsv1alpha1.MCPArtifact, allowlist []string) (mcpServerConfig, []corev1.EnvVar, error) {
	out := mcpServerConfig{Name: m.Name, Transport: m.Spec.Transport, Tools: allowlist}
	var env []corev1.EnvVar
	switch {
	case m.Spec.Source.Image != nil:
		out.URL = fmt.Sprintf("%s.%s.svc:%d", m.Name, m.Namespace, m.Spec.Source.Image.Port)
	case m.Spec.Source.Remote != nil:
		out.URL = m.Spec.Source.Remote.URL
	case m.Spec.Source.Stdio != nil:
		out.Command = m.Spec.Source.Stdio.Command
		out.Args = m.Spec.Source.Stdio.Args
	default:
		return out, env, fmt.Errorf("MCPArtifact %q has no source", m.Name)
	}
	for i, h := range m.Spec.HeadersFrom {
		envVar := envName("WP_MCP_"+m.Name+"_", fmt.Sprintf("%d_%s", i, h.Name))
		if out.Headers == nil {
			out.Headers = map[string]string{}
		}
		out.Headers[h.Name] = envVar
		env = append(env, corev1.EnvVar{
			Name: envVar,
			ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: h.SecretKeyRef.Name},
				Key:                  h.SecretKeyRef.Key,
			}},
		})
	}
	return out, env, nil
}

// podSpec builds the pod: bundle-pull init container, agent container with
// config env, hardened securityContext, and automountServiceAccountToken:false
// (rendered agents get no API token unless a future schema field expresses
// the need).
func (a *Adapter) podSpec(u unit, base string, env []corev1.EnvVar, gateway bool) corev1.PodSpec {
	rt := u.Release.Spec.Runtime
	pod := corev1.PodSpec{
		AutomountServiceAccountToken: boolPtr(false),
		SecurityContext: &corev1.PodSecurityContext{
			RunAsNonRoot: boolPtr(true),
			RunAsUser:    int64Ptr(65532),
			SeccompProfile: &corev1.SeccompProfile{
				Type: corev1.SeccompProfileTypeRuntimeDefault,
			},
		},
		ImagePullSecrets: rt.ImagePullSecrets,
		Volumes: []corev1.Volume{
			{Name: "bundle", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
			{Name: "cfg", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: base + "-cfg"},
			}}},
			{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
		},
		InitContainers: []corev1.Container{{
			Name:  "bundle-pull",
			Image: a.opts.PullerImage,
			Args:  []string{"--manifest", "/cfg/pull.json", "--dest", "/bundle"},
			VolumeMounts: []corev1.VolumeMount{
				{Name: "bundle", MountPath: "/bundle"},
				{Name: "cfg", MountPath: "/cfg", ReadOnly: true},
			},
			SecurityContext: containerSecurity(),
		}},
		Containers: []corev1.Container{{
			Name:  "agent",
			Image: a.opts.RuntimeImage,
			Env:   env,
			Args:  []string{"--config", "/cfg/config.json", "--bundle", "/bundle"},
			Ports: []corev1.ContainerPort{{
				Name:          "a2a",
				ContainerPort: a2aContainerPort,
				Protocol:      corev1.ProtocolTCP,
			}},
			VolumeMounts: []corev1.VolumeMount{
				{Name: "bundle", MountPath: "/bundle"},
				{Name: "cfg", MountPath: "/cfg", ReadOnly: true},
				{Name: "tmp", MountPath: "/tmp"},
			},
			SecurityContext: containerSecurity(),
		}},
	}
	if gateway {
		leaseVolume := corev1.Volume{Name: "lease", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
			SecretName: agentcfg.LeaseSecretName(u.Release.Name),
			Items:      []corev1.KeyToPath{{Key: agentcfg.LeaseTokenKey, Path: agentcfg.LeaseTokenKey}},
		}}}
		pod.Volumes = append(pod.Volumes, leaseVolume)
		pod.Containers[0].VolumeMounts = append(pod.Containers[0].VolumeMounts,
			corev1.VolumeMount{Name: "lease", MountPath: agentcfg.LeaseMountPath, ReadOnly: true})
	}
	if rt.ServiceAccountName != "" && rt.ServiceAccountName != "default" {
		pod.ServiceAccountName = rt.ServiceAccountName
	}
	if rt.Resources != nil {
		pod.Containers[0].Resources = *rt.Resources
	}
	return pod
}

func containerSecurity() *corev1.SecurityContext {
	return &corev1.SecurityContext{
		AllowPrivilegeEscalation: boolPtr(false),
		ReadOnlyRootFilesystem:   boolPtr(true),
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
	}
}

// Observe maps observed child state to an Observation. The primary workload is
// the Deployment named wp-<release> (no suffix); sub-agent health is not
// release health (§6.5: failure isolation).
func (a *Adapter) Observe(ctx context.Context, in adapter.ObserveInput) (adapter.Observation, error) {
	obs := adapter.Observation{}
	for _, obj := range in.Children {
		dep, ok := obj.(*appsv1.Deployment)
		if !ok || dep.Name != "wp-"+in.Release.Name {
			continue
		}
		obs.Observed = true
		for _, c := range dep.Status.Conditions {
			if c.Type == appsv1.DeploymentAvailable && c.Status == corev1.ConditionTrue {
				obs.Available = true
			}
		}
		return obs, nil
	}
	return obs, nil
}

// Health maps an Observation to release health (§5.2).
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

func boolPtr(b bool) *bool { return &b }

func int64Ptr(i int64) *int64 { return &i }
