package controller

import (
	"encoding/json"
	"fmt"

	agentsv1alpha1 "github.com/weftplane/weftplane-operator/api/v1alpha1"
	"github.com/weftplane/weftplane-operator/internal/agentcfg"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

// Sandbox materialization (design-studio.md §5.7): the security-relevant
// subset the controller provisions inside wp-sbx-<runId>. All renderers are
// pure and deterministic; every child carries the unit label set.

// A2A serving ports (§5.8): the runtime binds 8080; the Service publishes 80.
const (
	sandboxContainerPort = int32(8080)
	sandboxServicePort   = int32(80)

	// sandboxLeaseEnv names the env var carrying the lease token (sourced
	// from the copied lease Secret); it is the credential for both model
	// calls and MCP egress through the Gateway. WP_LEASE_FILE points the
	// §7.5 lease-mount reader at the same secret; WP_SANDBOX_RUN_ID stamps
	// §4.6's weftplane.sandbox.run_id identity on emitted telemetry.
	sandboxLeaseEnv = "WP_LEASE"
)

// sandboxChildLabels label every rendered child.
func sandboxChildLabels() map[string]string {
	return map[string]string{
		"app.kubernetes.io/managed-by": "weftplane-operator",
		"agents.weftplane.io/kind":     "sandbox-agent",
	}
}

// sandboxUnitName is the Deployment/ConfigMap/Service base name inside the
// sandbox namespace.
func sandboxUnitName(runID string) string {
	return SandboxCRPrefix + runID
}

// sandboxNamespace renders wp-sbx-<runId> with the §5.7 label set: the orphan
// sweep keys on the first; Lens queries and cost attribution on the others.
func sandboxNamespace(runID, workspace string) *corev1.Namespace {
	return &corev1.Namespace{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Namespace"},
		ObjectMeta: metav1.ObjectMeta{
			Name: sandboxNamespaceName(runID),
			Labels: map[string]string{
				SandboxLabelSandbox:   "true",
				SandboxLabelWorkspace: workspace,
				SandboxLabelRunID:     runID,
			},
		},
	}
}

// sandboxResourceQuota renders the §5.7 quota verbatim from spec.resources.
func sandboxResourceQuota(runID string, res agentsv1alpha1.SandboxResource) (*corev1.ResourceQuota, error) {
	cpu, mem, err := sandboxQuantities(res)
	if err != nil {
		return nil, err
	}
	return &corev1.ResourceQuota{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ResourceQuota"},
		ObjectMeta: metav1.ObjectMeta{Name: "quota", Namespace: sandboxNamespaceName(runID), Labels: sandboxChildLabels()},
		Spec: corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{
			corev1.ResourcePods:           resource.MustParse(fmt.Sprintf("%d", res.Pods)),
			corev1.ResourceRequestsCPU:    cpu,
			corev1.ResourceRequestsMemory: mem,
			corev1.ResourceLimitsCPU:      cpu,
			corev1.ResourceLimitsMemory:   mem,
		}},
	}, nil
}

// sandboxLimitRange injects requests/limits on any container that does not
// size itself: defaults are the full spec.resources — the namespace is
// purpose-built for one run, so an unsized pod is capped at exactly what the
// namespace was granted (§5.7: ResourceQuota + LimitRange from spec.resources).
func sandboxLimitRange(runID string, res agentsv1alpha1.SandboxResource) (*corev1.LimitRange, error) {
	cpu, mem, err := sandboxQuantities(res)
	if err != nil {
		return nil, err
	}
	return &corev1.LimitRange{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "LimitRange"},
		ObjectMeta: metav1.ObjectMeta{Name: "limits", Namespace: sandboxNamespaceName(runID), Labels: sandboxChildLabels()},
		Spec: corev1.LimitRangeSpec{
			Limits: []corev1.LimitRangeItem{{
				Type: corev1.LimitTypeContainer,
				Default: corev1.ResourceList{
					corev1.ResourceCPU:    cpu,
					corev1.ResourceMemory: mem,
				},
				DefaultRequest: corev1.ResourceList{
					corev1.ResourceCPU:    cpu,
					corev1.ResourceMemory: mem,
				},
			}},
		},
	}, nil
}

func sandboxQuantities(res agentsv1alpha1.SandboxResource) (cpu, mem resource.Quantity, err error) {
	if cpu, err = resource.ParseQuantity(res.CPU); err != nil {
		return resource.Quantity{}, resource.Quantity{}, fmt.Errorf("resources.cpu: %w", err)
	}
	if mem, err = resource.ParseQuantity(res.Memory); err != nil {
		return resource.Quantity{}, resource.Quantity{}, fmt.Errorf("resources.memory: %w", err)
	}
	return cpu, mem, nil
}

// sandboxNetworkPolicy renders the §5.7 egress-allowlist VERBATIM: egress to
// the Gateway namespace always, to the lens-ingest namespace only when
// telemetry.ingest; ingress only on the A2A serving port from Studio-labeled
// pods in any namespace (empty namespaceSelector + podSelector, since Studio
// labels its pods). No IP blocks, no DNS wildcards — the sanctioned
// destinations are platform services with their own authn.
func sandboxNetworkPolicy(runID string, telemetryIngest bool) *networkingv1.NetworkPolicy {
	egress := []networkingv1.NetworkPolicyEgressRule{
		{To: []networkingv1.NetworkPolicyPeer{{
			NamespaceSelector: &metav1.LabelSelector{
				MatchLabels: map[string]string{"weftplane.io/gateway": "true"},
			},
		}}},
	}
	if telemetryIngest {
		egress = append(egress, networkingv1.NetworkPolicyEgressRule{
			To: []networkingv1.NetworkPolicyPeer{{
				NamespaceSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{"weftplane.io/lens-ingest": "true"},
				},
			}},
		})
	}
	ingressPort := intstr.FromInt32(sandboxContainerPort)
	ingressProtocol := corev1.ProtocolTCP
	return &networkingv1.NetworkPolicy{
		TypeMeta: metav1.TypeMeta{APIVersion: "networking.k8s.io/v1", Kind: "NetworkPolicy"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "egress-allowlist",
			Namespace: sandboxNamespaceName(runID),
			Labels:    sandboxChildLabels(),
		},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress, networkingv1.PolicyTypeIngress},
			Egress:      egress,
			Ingress: []networkingv1.NetworkPolicyIngressRule{
				{
					From: []networkingv1.NetworkPolicyPeer{{
						NamespaceSelector: &metav1.LabelSelector{},
						PodSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{"weftplane.io/studio": "true"},
						},
					}},
					Ports: []networkingv1.NetworkPolicyPort{{
						Protocol: &ingressProtocol,
						Port:     &ingressPort,
					}},
				},
			},
		},
	}
}

// validateSandboxDefinition unmarshals the embedded AgentDefinition (§4.12:
// the v1alpha1 spec shape) and refuses anything demanding material the
// sandbox namespace cannot carry. §5.3 sanctions exactly two Secrets (lease +
// ingest) and no registry pulls: the definition rides inline, so skills and
// prompts — whose content lives in same-namespace objects that §5.7 forbids
// here — are named refusals, never silent drops.
func validateSandboxDefinition(def []byte) error {
	spec, err := parseSandboxDefinition(def)
	if err != nil {
		return err
	}
	if spec.ModelProfile.Provider == "" {
		return fmt.Errorf("modelProfile.provider is required")
	}
	if spec.ModelProfile.Provider != "Gateway" {
		return fmt.Errorf("modelProfile.provider %q: sandbox agents route through the Gateway (D10 — keys stay in the Gateway); only provider Gateway is materializable", spec.ModelProfile.Provider)
	}
	if spec.ModelProfile.APIKeySecretRef != nil {
		return fmt.Errorf("modelProfile.apiKeySecretRef: the sandbox namespace carries exactly the lease and ingest Secrets (§5.3)")
	}
	if spec.Instructions.Inline == nil {
		return fmt.Errorf("instructions: sandbox materialization supports inline instructions only (no bundle pull in wp-sbx namespaces)")
	}
	if len(spec.Skills) > 0 {
		return fmt.Errorf("skills: skill content lives in AgentSkill objects, which §5.7 excludes from the sandbox namespace; a self-contained definition carries none")
	}
	if len(spec.Prompts) > 0 {
		return fmt.Errorf("prompts: prompt content lives in AgentPrompt objects, which §5.7 excludes from the sandbox namespace; a self-contained definition carries none")
	}
	if len(spec.SubAgents) > 0 {
		return fmt.Errorf("subAgents: a sandbox materializes exactly one agent (§5)")
	}
	return nil
}

// parseSandboxDefinition decodes the embedded definition as the v1alpha1
// AgentDefinition spec shape (§4.12: the definition is the spec JSON — the
// run identity lives in the CR name, not the embedded object). Unknown
// fields are ignored (forward-compatible); known-but-unsupported shapes are
// refused by validateSandboxDefinition.
func parseSandboxDefinition(def []byte) (*agentsv1alpha1.AgentDefinitionSpec, error) {
	spec := &agentsv1alpha1.AgentDefinitionSpec{}
	if err := json.Unmarshal(def, spec); err != nil {
		return nil, fmt.Errorf("spec.definition is not an AgentDefinition: %w", err)
	}
	return spec, nil
}

// sandboxDefinitionCRName is the materialized AgentDefinition's name inside
// wp-sbx-<runId>: one definition per run namespace, so the name carries no
// per-run suffix.
const sandboxDefinitionCRName = "run-def"

// sandboxAgentDefinition renders the §5.7 definition CR: spec is the
// SandboxRun's spec.definition verbatim — already hash-verified against
// spec.definitionDigest by the DigestMismatch gate, so the annotation
// records the admitting digest rather than re-pinning the CR. The sandbox
// runtime consumes the composed config; the CR is the cluster-state record
// of what the run is defined by (Gate stamps its §6.4 condition on it).
func sandboxAgentDefinition(runID string, spec *agentsv1alpha1.AgentDefinitionSpec, definitionDigest string) *agentsv1alpha1.AgentDefinition {
	return &agentsv1alpha1.AgentDefinition{
		TypeMeta: metav1.TypeMeta{APIVersion: agentsv1alpha1.GroupVersion.String(), Kind: "AgentDefinition"},
		ObjectMeta: metav1.ObjectMeta{
			Name:        sandboxDefinitionCRName,
			Namespace:   sandboxNamespaceName(runID),
			Labels:      sandboxChildLabels(),
			Annotations: map[string]string{agentsv1alpha1.AnnSandboxDigest: definitionDigest},
		},
		Spec: *spec,
	}
}

// buildSandboxConfig renders the agentcfg config the runtime image consumes
// (/cfg/config.json). Secret material never enters cfg — credentials ride as
// env var names. The lease is the only credential: model calls and MCP egress
// present it against the Gateway, whose endpoint is operator-configured and
// fail-closed when unset (§5.3 rule 1 — never silently map).
func buildSandboxConfig(runID, gatewayEndpoint string, spec *agentsv1alpha1.AgentDefinitionSpec) (agentcfg.Config, error) {
	if gatewayEndpoint == "" {
		return agentcfg.Config{}, fmt.Errorf("gateway endpoint is not configured; sandbox model/MCP egress fail-closed (§5.3 rule 1)")
	}
	cfg := agentcfg.Config{
		Name: sandboxUnitName(runID),
		URL:  fmt.Sprintf("http://%s.%s.svc", sandboxUnitName(runID), sandboxNamespaceName(runID)),
		Model: agentcfg.Model{
			Provider:  spec.ModelProfile.Provider,
			Model:     spec.ModelProfile.Model,
			BaseURL:   gatewayEndpoint,
			APIKeyEnv: sandboxLeaseEnv,
		},
	}
	cfg.Instructions = *spec.Instructions.Inline
	if spec.OutputSchema != nil {
		raw, err := json.Marshal(spec.OutputSchema)
		if err != nil {
			return agentcfg.Config{}, fmt.Errorf("marshal output schema: %w", err)
		}
		cfg.OutputSchema = raw
	}
	for _, tr := range spec.Tools {
		// Every tool egresses through the Gateway MCP proxy with the run
		// lease: in-namespace MCPArtifacts do not exist in a sandbox
		// (§5.2 — the agent reaches MCP through Gateway with the run lease).
		cfg.MCPServers = append(cfg.MCPServers, agentcfg.MCPServer{
			Name:      tr.MCPRef.Name,
			Transport: "streamable-http",
			URL:       gatewayEndpoint,
			Headers:   map[string]string{"Authorization": sandboxLeaseEnv},
			Tools:     tr.Tools,
		})
	}
	return cfg, nil
}

// sandboxConfigMap renders the config the runtime mounts at /cfg.
func sandboxConfigMap(runID string, cfg agentcfg.Config) (*corev1.ConfigMap, error) {
	cfgBytes, err := json.Marshal(cfg)
	if err != nil {
		return nil, fmt.Errorf("marshal agent config: %w", err)
	}
	data := map[string]string{"config.json": string(cfgBytes)}
	if cfg.Instructions != "" {
		data["instructions"] = cfg.Instructions
	}
	if len(cfg.OutputSchema) > 0 {
		data["output-schema.json"] = string(cfg.OutputSchema)
	}
	return &corev1.ConfigMap{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{Name: sandboxUnitName(runID) + "-cfg", Namespace: sandboxNamespaceName(runID), Labels: sandboxChildLabels()},
		Data:       data,
	}, nil
}

// sandboxDeployment renders the custom-adapter-shaped agent Deployment:
// hardened podSpec, automountServiceAccountToken false (§5.3 — no K8s API,
// no identity), the lease mounted read-only at the §7.5 path, explicit
// requests/limits within the namespace quota. An optional validated release
// digest rides WP_RELEASE_DIGEST and the pod-template annotation (§4.12 C9).
func sandboxDeployment(runID, runtimeImage, leaseSecretName string, res agentsv1alpha1.SandboxResource, cfg agentcfg.Config, releaseDigest string) (*appsv1.Deployment, error) {
	cpu, mem, err := sandboxQuantities(res)
	if err != nil {
		return nil, err
	}
	replicas := int32(1)
	env := []corev1.EnvVar{
		{Name: sandboxLeaseEnv, ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: leaseSecretName},
			Key:                  SandboxLeaseTokenKey,
		}}},
		{Name: SandboxLeaseFileEnv, Value: SandboxLeaseMountPath + "/token"},
		{Name: SandboxRunIDEnv, Value: runID},
	}
	var podAnnotations map[string]string
	if releaseDigest != "" {
		env = append(env, corev1.EnvVar{Name: SandboxReleaseDigestEnv, Value: releaseDigest})
		podAnnotations = map[string]string{agentsv1alpha1.AnnReleaseDigest: releaseDigest}
	}
	return &appsv1.Deployment{
		TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
		ObjectMeta: metav1.ObjectMeta{Name: sandboxUnitName(runID), Namespace: sandboxNamespaceName(runID), Labels: sandboxChildLabels()},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: sandboxChildLabels()},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: sandboxChildLabels(), Annotations: podAnnotations},
				Spec: corev1.PodSpec{
					AutomountServiceAccountToken: boolPtr(false),
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot: boolPtr(true),
						RunAsUser:    int64Ptr(65532),
						SeccompProfile: &corev1.SeccompProfile{
							Type: corev1.SeccompProfileTypeRuntimeDefault,
						},
					},
					Volumes: []corev1.Volume{
						{Name: "cfg", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
							LocalObjectReference: corev1.LocalObjectReference{Name: sandboxUnitName(runID) + "-cfg"},
						}}},
						{Name: "lease", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
							SecretName: leaseSecretName,
							Items:      []corev1.KeyToPath{{Key: SandboxLeaseTokenKey, Path: "token"}},
						}}},
						{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
					},
					Containers: []corev1.Container{{
						Name:  "agent",
						Image: runtimeImage,
						Args:  []string{"--config", "/cfg/config.json"},
						Env:   env,
						Ports: []corev1.ContainerPort{{
							Name:          "a2a",
							ContainerPort: sandboxContainerPort,
							Protocol:      corev1.ProtocolTCP,
						}},
						VolumeMounts: []corev1.VolumeMount{
							{Name: "cfg", MountPath: "/cfg", ReadOnly: true},
							{Name: "lease", MountPath: SandboxLeaseMountPath, ReadOnly: true},
							{Name: "tmp", MountPath: "/tmp"},
						},
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{corev1.ResourceCPU: cpu, corev1.ResourceMemory: mem},
							Limits:   corev1.ResourceList{corev1.ResourceCPU: cpu, corev1.ResourceMemory: mem},
						},
						SecurityContext: sandboxContainerSecurity(),
					}},
				},
			},
		},
	}, nil
}

// The eval endpoint is the only ingress (§5.3): a plain ClusterIP Service —
// no NodePort/LoadBalancer anywhere in the sandbox namespace.
func sandboxService(runID string) *corev1.Service {
	return &corev1.Service{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Service"},
		ObjectMeta: metav1.ObjectMeta{Name: sandboxUnitName(runID), Namespace: sandboxNamespaceName(runID), Labels: sandboxChildLabels()},
		Spec: corev1.ServiceSpec{
			Type:     corev1.ServiceTypeClusterIP,
			Selector: sandboxChildLabels(),
			Ports: []corev1.ServicePort{{
				Name:       "a2a",
				Protocol:   corev1.ProtocolTCP,
				Port:       sandboxServicePort,
				TargetPort: intstr.FromInt32(sandboxContainerPort),
			}},
		},
	}
}

// copySandboxSecret renders the sandbox-namespace copy of a sanctioned
// secret from the CR's namespace (§5.3: the lease, and the ingest token when
// telemetry.ingest). Data is copied verbatim and never logged.
func copySandboxSecret(src *corev1.Secret, namespace string) *corev1.Secret {
	data := make(map[string][]byte, len(src.Data))
	for k, v := range src.Data {
		data[k] = v
	}
	return &corev1.Secret{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      src.Name,
			Namespace: namespace,
			Labels:    sandboxChildLabels(),
		},
		Type: src.Type,
		Data: data,
	}
}

func sandboxContainerSecurity() *corev1.SecurityContext {
	return &corev1.SecurityContext{
		AllowPrivilegeEscalation: boolPtr(false),
		ReadOnlyRootFilesystem:   boolPtr(true),
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
	}
}

func int64Ptr(i int64) *int64 { return &i }
