// Chart render tests: helm template against the packaged chart and assert
// which RBAC kinds each mode produces. Requires helm on PATH — CI installs it
// (go-build-test job); skipped where helm is absent.
package chartrender

import (
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	yamlutil "k8s.io/apimachinery/pkg/util/yaml"
)

type renderedDoc struct {
	APIVersion string `yaml:"apiVersion"`
	Kind       string `yaml:"kind"`
	Metadata   struct {
		Name      string `yaml:"name"`
		Namespace string `yaml:"namespace"`
	} `yaml:"metadata"`
	Rules   []rbacv1.PolicyRule `yaml:"rules"`
	RoleRef struct {
		APIGroup string `yaml:"apiGroup"`
		Kind     string `yaml:"kind"`
		Name     string `yaml:"name"`
	} `yaml:"roleRef"`
	Subjects []struct {
		Kind      string `yaml:"kind"`
		Name      string `yaml:"name"`
		Namespace string `yaml:"namespace"`
	} `yaml:"subjects"`
}

func render(t *testing.T, setArgs ...string) []renderedDoc {
	t.Helper()
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm not on PATH")
	}
	chartDir, err := filepath.Abs("../../chart")
	if err != nil {
		t.Fatal(err)
	}
	args := append([]string{"template", "rel", chartDir, "--namespace", "weftplane-system"}, setArgs...)
	out, err := exec.Command("helm", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("helm template %v: %v\n%s", setArgs, err, out)
	}
	var docs []renderedDoc
	dec := yamlutil.NewYAMLOrJSONDecoder(strings.NewReader(string(out)), 4096)
	for {
		var d renderedDoc
		if err := dec.Decode(&d); err != nil {
			break
		}
		if d.Kind != "" {
			docs = append(docs, d)
		}
	}
	return docs
}

// renderRaw returns the full helm template output for tests that assert on
// rendered fields beyond kind/name.
func renderRaw(t *testing.T, setArgs ...string) string {
	t.Helper()
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm not on PATH")
	}
	chartDir, err := filepath.Abs("../../chart")
	if err != nil {
		t.Fatal(err)
	}
	args := append([]string{"template", "rel", chartDir, "--namespace", "weftplane-system"}, setArgs...)
	out, err := exec.Command("helm", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("helm template %v: %v\n%s", setArgs, err, out)
	}
	return string(out)
}

func find(docs []renderedDoc, kind string) []string {
	var names []string
	for _, d := range docs {
		if d.Kind == kind {
			names = append(names, d.Metadata.Name)
		}
	}
	return names
}

// expectRenderError runs helm template and requires it to fail.
func expectRenderError(t *testing.T, setArgs ...string) string {
	t.Helper()
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm not on PATH")
	}
	chartDir, err := filepath.Abs("../../chart")
	if err != nil {
		t.Fatal(err)
	}
	args := append([]string{"template", "rel", chartDir, "--namespace", "weftplane-system"}, setArgs...)
	out, err := exec.Command("helm", args...).CombinedOutput()
	if err == nil {
		t.Fatalf("helm template %v: expected render failure, got success:\n%s", setArgs, out)
	}
	return string(out)
}

func networkPolicyRaw(t *testing.T, out string) string {
	t.Helper()
	for _, doc := range strings.Split(out, "\n---") {
		if strings.Contains(doc, "kind: NetworkPolicy") {
			return doc
		}
	}
	t.Fatal("render has no NetworkPolicy")
	return ""
}

type npIPBlock struct {
	CIDR string `json:"cidr"`
}

type npPeer struct {
	IPBlock *npIPBlock `json:"ipBlock"`
}

type npPort struct {
	Protocol string `json:"protocol"`
	Port     int    `json:"port"`
}

type npEgressRule struct {
	To    []npPeer `json:"to"`
	Ports []npPort `json:"ports"`
}

type npIngressRule struct {
	From  []npPeer `json:"from"`
	Ports []npPort `json:"ports"`
}

type npDoc struct {
	Kind string `json:"kind"`
	Spec struct {
		Ingress []npIngressRule `json:"ingress"`
		Egress  []npEgressRule  `json:"egress"`
	} `json:"spec"`
}

func renderNetworkPolicy(t *testing.T, setArgs ...string) npDoc {
	t.Helper()
	raw := networkPolicyRaw(t, renderRaw(t, setArgs...))
	var np npDoc
	if err := yamlutil.Unmarshal([]byte(raw), &np); err != nil {
		t.Fatalf("unmarshal NetworkPolicy: %v\n%s", err, raw)
	}
	if np.Kind != "NetworkPolicy" {
		t.Fatalf("expected NetworkPolicy, got kind %q", np.Kind)
	}
	return np
}

var baseEgressPorts = []int{443, 8443, 9443, 5000}

func ipBlockEgressRules(np npDoc, cidr string) []npEgressRule {
	var rules []npEgressRule
	for _, r := range np.Spec.Egress {
		if len(r.To) == 1 && r.To[0].IPBlock != nil && r.To[0].IPBlock.CIDR == cidr {
			rules = append(rules, r)
		}
	}
	return rules
}

func isBaseEgressRule(r npEgressRule) bool {
	if len(r.Ports) != len(baseEgressPorts) {
		return false
	}
	for i, p := range r.Ports {
		if p.Protocol != "TCP" || p.Port != baseEgressPorts[i] {
			return false
		}
	}
	return true
}

func assertBaseEgressRule(t *testing.T, np npDoc, cidr string) {
	t.Helper()
	for _, r := range ipBlockEgressRules(np, cidr) {
		if isBaseEgressRule(r) {
			return
		}
	}
	t.Fatalf("NP missing base egress rule (TCP %v to %s); egress=%+v", baseEgressPorts, cidr, np.Spec.Egress)
}

// apiserverPodPorts returns the ports from the apiserver pod-port egress rules
// and asserts each such rule has exactly one TCP port to the expected CIDR.
func apiserverPodPorts(t *testing.T, np npDoc, cidr string) []int {
	t.Helper()
	var ports []int
	for _, r := range ipBlockEgressRules(np, cidr) {
		if isBaseEgressRule(r) {
			continue
		}
		if len(r.Ports) != 1 {
			t.Fatalf("apiserver pod-port egress rule must have exactly one port, got %+v", r.Ports)
		}
		if r.Ports[0].Protocol != "TCP" {
			t.Fatalf("apiserver pod-port egress rule must use TCP, got %q", r.Ports[0].Protocol)
		}
		ports = append(ports, r.Ports[0].Port)
	}
	return ports
}

// TestChartRBACModes pins the RBAC mode split: cluster-scoped mode
// renders the ClusterRole + ClusterRoleBinding; namespaced mode renders no
// operator ClusterRole/RoleBinding, only namespaced Roles plus the two
// mode-independent cluster-scoped sets the operator needs (the self-deleting
// §9.5 crddiff hook and the metrics-auth TokenReview/SubjectAccessReview
// grant — cluster-scoped APIs a namespaced Role cannot grant). A dangling
// ClusterRoleBinding whose roleRef names a deliberately-unrendered
// ClusterRole is pre-authorized RBAC — roleRef is immutable, so it arms
// itself the moment a same-named role exists.
func TestChartRBACModes(t *testing.T) {
	cluster := render(t)
	if n := len(find(cluster, "ClusterRoleBinding")); n != 2 { // operator + crddiff hook
		t.Fatalf("cluster mode: want exactly 2 ClusterRoleBindings, got %d", n)
	}
	if clusterRoles := find(cluster, "ClusterRole"); len(clusterRoles) != 2 { // operator + crddiff hook (kagent disabled)
		t.Fatalf("cluster mode: want 2 ClusterRoles, got %v", clusterRoles)
	}

	namespaced := render(t, "--set", "watchNamespaces={weftplane-system,team-a}")
	for _, name := range find(namespaced, "ClusterRoleBinding") {
		if !strings.HasSuffix(name, "-crddiff-hook") && !strings.HasSuffix(name, "-metrics-auth") {
			t.Fatalf("namespaced mode renders unexpected cluster-scoped RBAC: ClusterRoleBinding %q", name)
		}
	}
	for _, name := range find(namespaced, "ClusterRole") {
		if !strings.HasSuffix(name, "-crddiff-hook") && !strings.HasSuffix(name, "-metrics-auth") {
			t.Fatalf("namespaced mode renders unexpected cluster-scoped RBAC: ClusterRole %q", name)
		}
	}
	if got := find(namespaced, "ClusterRole"); len(got) != 2 { // crddiff hook + metrics-auth
		t.Fatalf("namespaced mode: want 2 ClusterRoles, got %v", got)
	}
	if got := find(namespaced, "ClusterRoleBinding"); len(got) != 2 {
		t.Fatalf("namespaced mode: want 2 ClusterRoleBindings, got %v", got)
	}
	if got := find(namespaced, "Role"); len(got) != 3 { // two managed namespaces + leases
		t.Fatalf("namespaced mode: want 3 Roles, got %v", got)
	}
	if got := find(namespaced, "RoleBinding"); len(got) != 3 {
		t.Fatalf("namespaced mode: want 3 RoleBindings, got %v", got)
	}
}

// TestChartMetricsAuthRBAC pins the D6 fix: /metrics runs
// filters.WithAuthenticationAndAuthorization, which calls TokenReview and
// SubjectAccessReview — cluster-scoped APIs, so a namespaced Role cannot grant
// them. Cluster-scoped mode carries both rules (once each) on the operator
// ClusterRole; namespaced mode renders a dedicated ClusterRole +
// ClusterRoleBinding bound to the operator ServiceAccount.
func TestChartMetricsAuthRBAC(t *testing.T) {
	wantRules := []struct {
		group, resource, verb string
	}{
		{"authentication.k8s.io", "tokenreviews", "create"},
		{"authorization.k8s.io", "subjectaccessreviews", "create"},
	}
	ruleCount := func(rules []rbacv1.PolicyRule, group, resource, verb string) int {
		n := 0
		for _, r := range rules {
			if slices.Contains(r.APIGroups, group) && slices.Contains(r.Resources, resource) && slices.Contains(r.Verbs, verb) {
				n++
			}
		}
		return n
	}
	nonResourceCount := func(rules []rbacv1.PolicyRule, url, verb string) int {
		n := 0
		for _, r := range rules {
			if slices.Contains(r.NonResourceURLs, url) && slices.Contains(r.Verbs, verb) {
				n++
			}
		}
		return n
	}
	findDoc := func(docs []renderedDoc, kind, name string) *renderedDoc {
		for i := range docs {
			if docs[i].Kind == kind && docs[i].Metadata.Name == name {
				return &docs[i]
			}
		}
		return nil
	}

	cluster := render(t)
	main := findDoc(cluster, "ClusterRole", "weftplane-operator")
	if main == nil {
		t.Fatal("cluster mode: missing operator ClusterRole")
	}
	for _, w := range wantRules {
		if got := ruleCount(main.Rules, w.group, w.resource, w.verb); got != 1 {
			t.Fatalf("cluster mode: operator ClusterRole %s/%s %s rule count = %d, want 1", w.group, w.resource, w.verb, got)
		}
	}
	if got := nonResourceCount(main.Rules, "/metrics", "get"); got != 1 {
		t.Fatalf("cluster mode: operator ClusterRole /metrics get rule count = %d, want 1", got)
	}
	for _, name := range find(cluster, "ClusterRole") {
		if strings.HasSuffix(name, "-metrics-auth") {
			t.Fatalf("cluster mode must not render a separate metrics-auth ClusterRole: %q", name)
		}
	}
	for _, name := range find(cluster, "ClusterRoleBinding") {
		if strings.HasSuffix(name, "-metrics-auth") {
			t.Fatalf("cluster mode must not render a separate metrics-auth ClusterRoleBinding: %q", name)
		}
	}

	namespaced := render(t, "--set", "watchNamespaces={weftplane-system,team-a}")
	role := findDoc(namespaced, "ClusterRole", "weftplane-operator-metrics-auth")
	if role == nil {
		t.Fatal("namespaced mode: missing metrics-auth ClusterRole")
	}
	for _, w := range wantRules {
		if got := ruleCount(role.Rules, w.group, w.resource, w.verb); got != 1 {
			t.Fatalf("namespaced mode: metrics-auth ClusterRole %s/%s %s rule count = %d, want 1", w.group, w.resource, w.verb, got)
		}
	}
	if got := nonResourceCount(role.Rules, "/metrics", "get"); got != 1 {
		t.Fatalf("namespaced mode: metrics-auth ClusterRole /metrics get rule count = %d, want 1", got)
	}
	binding := findDoc(namespaced, "ClusterRoleBinding", "weftplane-operator-metrics-auth")
	if binding == nil {
		t.Fatal("namespaced mode: missing metrics-auth ClusterRoleBinding")
	}
	if binding.RoleRef.Kind != "ClusterRole" || binding.RoleRef.Name != "weftplane-operator-metrics-auth" {
		t.Fatalf("metrics-auth binding roleRef = %+v, want ClusterRole weftplane-operator-metrics-auth", binding.RoleRef)
	}
	if len(binding.Subjects) != 1 || binding.Subjects[0].Kind != "ServiceAccount" ||
		binding.Subjects[0].Name != "weftplane-operator" || binding.Subjects[0].Namespace != "weftplane-system" {
		t.Fatalf("metrics-auth binding subjects = %+v, want ServiceAccount weftplane-operator/weftplane-system", binding.Subjects)
	}
}

// TestChartKagentRulesFoldIntoNamespacedRoles pins the §7.1 row-5 fold-in:
// with the adapter enabled, namespaced mode carries the kagent verbs inside
// the per-namespace Roles instead of the split ClusterRole.
func TestChartKagentRulesFoldIntoNamespacedRoles(t *testing.T) {
	pin := "x@sha256:" + strings.Repeat("a", 64)
	docs := render(t,
		"--set", "watchNamespaces={weftplane-system}",
		"--set", "adapters.customAgent.enabled=true",
		"--set", "adapters.customAgent.pullerImage="+pin,
		"--set", "adapters.customAgent.runtimeImage="+pin,
		"--set-string", "adapters.kagent.harness.workloadCommand[0]=/app",
		"--set", "adapters.kagent.enabled=true",
	)
	for _, name := range find(docs, "ClusterRoleBinding") {
		if !strings.HasSuffix(name, "-crddiff-hook") && !strings.HasSuffix(name, "-metrics-auth") {
			t.Fatalf("namespaced+kagent renders unexpected ClusterRoleBinding %q", name)
		}
	}
	for _, name := range find(docs, "ClusterRole") {
		if !strings.HasSuffix(name, "-crddiff-hook") && !strings.HasSuffix(name, "-metrics-auth") {
			t.Fatalf("namespaced+kagent renders unexpected ClusterRole %q", name)
		}
	}
	if got := find(docs, "Role"); len(got) != 2 { // managed namespace + leases
		t.Fatalf("namespaced+kagent: want 2 Roles, got %v", got)
	}
}

// TestChartRegistryEgressAndCA pins the S3-1 live-fix pair: the operator NP
// must allow the registry POD port (NetworkPolicies match post-DNAT, so a
// ClusterIP svc pull surfaces the backing pod's port, not 443) and the
// optional registry CA secret must wire SSL_CERT_FILE + a secret volume,
// omitted entirely when registry.caSecret is unset.
func TestChartRegistryEgressAndCA(t *testing.T) {
	def := renderRaw(t)
	if strings.Contains(def, "SSL_CERT_FILE") {
		t.Fatal("default render must not set SSL_CERT_FILE")
	}
	// Fail-closed default: no egress ipBlock rule at all, so no registry port.
	if strings.Contains(networkPolicyRaw(t, def), "ipBlock") {
		t.Fatal("default NP must render no egress ipBlock rule (fail-closed)")
	}
	withEgress := renderRaw(t, "--set", "networkPolicy.allowEgressCIDRs={10.0.0.0/8}")
	if !strings.Contains(networkPolicyRaw(t, withEgress), "port: 5000") {
		t.Fatal("configured egress NP must allow registry pod port 5000 (post-DNAT egress)")
	}

	withCA := renderRaw(t,
		"--set", "registry.caSecret=my-ca",
		"--set", "registry.caSecretKey=dev.crt",
	)
	for _, want := range []string{"name: SSL_CERT_FILE", "value: /etc/wp-ca/dev.crt", "secretName: my-ca"} {
		if !strings.Contains(withCA, want) {
			t.Fatalf("caSecret render missing %q", want)
		}
	}

	noPort := renderRaw(t,
		"--set", "networkPolicy.allowEgressCIDRs={10.0.0.0/8}",
		"--set", "networkPolicy.registryPodPort=0",
	)
	if strings.Contains(networkPolicyRaw(t, noPort), "port: 5000") {
		t.Fatal("registryPodPort=0 must omit the registry pod port from the NP")
	}

	chartDir, err := filepath.Abs("../../chart")
	if err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("helm", "template", "rel", chartDir,
		"--namespace", "weftplane-system",
		"--set", "registry.caSecret=my-ca",
		"--set", "registry.caSecretKey=",
	).CombinedOutput(); err == nil {
		t.Fatalf("caSecret without caSecretKey must fail at render time:\n%s", out)
	}
}

// TestChartApiserverPodPortsEgress pins the post-DNAT apiserver egress rules
// and the fail-closed NetworkPolicy defaults: the default NP renders no
// ipBlock egress rule (empty CIDR list, empty port list), apiserver pod-port
// rules render only when ports AND an egress destination CIDR (or
// allowAnyEgress) are configured, inputs are normalized and validated
// (scalars, lists, bracket/brace/CSV strings), empty port lists omit the
// rules, and malformed/out-of-range/null values fail the render.
func TestChartApiserverPodPortsEgress(t *testing.T) {
	const testCIDR = "10.0.0.0/8"
	withCIDR := func(args ...string) []string {
		return append([]string{"--set", "networkPolicy.allowEgressCIDRs={" + testCIDR + "}"}, args...)
	}
	valid := []struct {
		name    string
		setArgs []string
		want    []int
		cidr    string
	}{
		{"default ports (empty)", withCIDR(), nil, testCIDR},
		{"allowAnyEgress", []string{"--set", "networkPolicy.allowAnyEgress=true", "--set", "networkPolicy.apiserverPodPorts=6443"}, []int{6443}, "0.0.0.0/0"},
		{"scalar int", withCIDR("--set", "networkPolicy.apiserverPodPorts=6443"), []int{6443}, testCIDR},
		{"bracket string", withCIDR("--set", "networkPolicy.apiserverPodPorts=[6443]"), []int{6443}, testCIDR},
		{"json bracket", withCIDR("--set-json", "networkPolicy.apiserverPodPorts=[6443]"), []int{6443}, testCIDR},
		{"json bracket with spaces", withCIDR("--set-json", `networkPolicy.apiserverPodPorts="[6443, 7443]"`), []int{6443, 7443}, testCIDR},
		{"brace list", withCIDR("--set", "networkPolicy.apiserverPodPorts={6443,7443}"), []int{6443, 7443}, testCIDR},
		{"brace string", withCIDR("--set-json", `networkPolicy.apiserverPodPorts="{6443,7443}"`), []int{6443, 7443}, testCIDR},
		{"csv string", withCIDR("--set-json", `networkPolicy.apiserverPodPorts="6443,7443"`), []int{6443, 7443}, testCIDR},
		{"multi-port json", withCIDR("--set-json", "networkPolicy.apiserverPodPorts=[6443,7443]"), []int{6443, 7443}, testCIDR},
		{"custom CIDR", []string{"--set", "networkPolicy.allowEgressCIDRs={192.168.0.0/16}", "--set", "networkPolicy.apiserverPodPorts=6443"}, []int{6443}, "192.168.0.0/16"},
		{"empty bracket", withCIDR("--set", "networkPolicy.apiserverPodPorts=[]"), nil, testCIDR},
		{"empty brace", withCIDR("--set", "networkPolicy.apiserverPodPorts={}"), nil, testCIDR},
		{"empty json list", withCIDR("--set-json", "networkPolicy.apiserverPodPorts=[]"), nil, testCIDR},
		{"empty json map", withCIDR("--set-json", "networkPolicy.apiserverPodPorts={}"), nil, testCIDR},
	}
	for _, tc := range valid {
		t.Run(tc.name, func(t *testing.T) {
			np := renderNetworkPolicy(t, tc.setArgs...)
			assertBaseEgressRule(t, np, tc.cidr)
			if got := apiserverPodPorts(t, np, tc.cidr); !slices.Equal(got, tc.want) {
				t.Fatalf("apiserver pod ports = %v, want %v", got, tc.want)
			}
		})
	}

	t.Run("fail-closed default", func(t *testing.T) {
		np := renderNetworkPolicy(t)
		for _, r := range np.Spec.Egress {
			for _, p := range r.To {
				if p.IPBlock != nil {
					t.Fatalf("default NP must render no ipBlock egress rule, got %+v", r)
				}
			}
		}
		raw := networkPolicyRaw(t, renderRaw(t))
		if !strings.Contains(raw, "kube-dns") {
			t.Fatal("default NP must still allow cluster DNS egress")
		}
		// Metrics/health ingress has no `from` selector and is intentionally
		// open to any source (kubelet probes + Prometheus scrapes).
		open := false
		for _, r := range np.Spec.Ingress {
			if len(r.From) == 0 && len(r.Ports) == 2 && r.Ports[0].Port == 8080 && r.Ports[1].Port == 8081 {
				open = true
			}
		}
		if !open {
			t.Fatalf("default NP must render the open metrics/health ingress rule (no from): %+v", np.Spec.Ingress)
		}
		// Webhook enabled with no ingress CIDRs / opt-in: no ipBlock ingress.
		wh := networkPolicyRaw(t, renderRaw(t, "--set", "webhook.enabled=true"))
		if strings.Contains(wh, "ipBlock") {
			t.Fatal("webhook-enabled default NP must render no apiserver ingress ipBlock rule (fail-closed)")
		}
	})

	invalid := []struct {
		name    string
		setArgs []string
		wantErr string
	}{
		{"malformed json missing bracket", []string{"--set", "networkPolicy.apiserverPodPorts=[6443"}, "malformed JSON list"},
		{"malformed json non-numeric", []string{"--set", "networkPolicy.apiserverPodPorts=[abc]"}, "malformed JSON list"},
		{"non-numeric", []string{"--set", "networkPolicy.apiserverPodPorts=abc"}, "invalid port"},
		{"non-numeric in list", []string{"--set", "networkPolicy.apiserverPodPorts={6443,abc}"}, "invalid port"},
		{"out of range", []string{"--set", "networkPolicy.apiserverPodPorts=70000"}, "between 1 and 65535"},
		{"json list out of range", []string{"--set-json", "networkPolicy.apiserverPodPorts=[6443,70000]"}, "between 1 and 65535"},
		{"zero", []string{"--set", "networkPolicy.apiserverPodPorts=0"}, "between 1 and 65535"},
		{"negative", []string{"--set", "networkPolicy.apiserverPodPorts=-1"}, "between 1 and 65535"},
		{"fractional float", []string{"--set-json", "networkPolicy.apiserverPodPorts=6443.5"}, "must be an integer"},
		{"json list fractional", []string{"--set-json", "networkPolicy.apiserverPodPorts=[6443.5]"}, "must be an integer"},
		{"null json", []string{"--set-json", "networkPolicy.apiserverPodPorts=null"}, "must not be null"},
		{"null", []string{"--set", "networkPolicy.apiserverPodPorts=null"}, "must not be null"},
		{"map with entries", []string{"--set-json", `networkPolicy.apiserverPodPorts={"a":1}`}, "map must be empty"},
		{"bool", []string{"--set-json", "networkPolicy.apiserverPodPorts=true"}, "unsupported value type"},
		{"null in list", []string{"--set-json", "networkPolicy.apiserverPodPorts=[6443,null]"}, "port must be an integer"},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			out := expectRenderError(t, tc.setArgs...)
			if !strings.Contains(out, tc.wantErr) {
				t.Fatalf("render error missing %q:\n%s", tc.wantErr, out)
			}
		})
	}

	t.Run("disabled renders no NP", func(t *testing.T) {
		out := renderRaw(t, "--set", "networkPolicy.enabled=false")
		if strings.Contains(out, "kind: NetworkPolicy") {
			t.Fatal("networkPolicy.enabled=false must render no NetworkPolicy")
		}
		if docs := render(t, "--set", "networkPolicy.enabled=false"); len(find(docs, "NetworkPolicy")) != 0 {
			t.Fatal("networkPolicy.enabled=false must render no NetworkPolicy")
		}
	})
}

// TestChartWebhookResource pins the 1.0.2 install-hardening fix: with
// webhook.enabled the VWC ships as a REGULAR chart resource — one webhook
// entry per served path (6 validated kinds; SandboxRun, AgentPolicy, and
// AgentFleet register no operator validator and must get no rule), each
// carrying a same-render caBundle and the values-driven failurePolicy — and
// NO hook machinery (the 1.0.1 post-install Job ran /bin/sh on a distroless
// kubectl image and could never start, wedging the release as `failed`; its
// ConfigMap VWC was pathless and 404'd every admission call under
// failurePolicy=Fail).
func TestChartWebhookResource(t *testing.T) {
	out := renderRaw(t, "--set", "webhook.enabled=true")

	if !strings.Contains(out, "kind: ValidatingWebhookConfiguration") {
		t.Fatal("webhook.enabled=true must render a ValidatingWebhookConfiguration as a regular chart resource")
	}
	for _, residue := range []string{"webhook-apply", "webhook-hook", "webhook-vwc", "kubectlImage"} {
		if strings.Contains(out, residue) {
			t.Fatalf("webhook hook machinery residue %q must be gone", residue)
		}
	}

	const pathPrefix = "path: /validate-agents-weftplane-io-v1alpha1-"
	var paths []string
	for _, line := range strings.Split(out, "\n") {
		if p, ok := strings.CutPrefix(strings.TrimSpace(line), pathPrefix); ok {
			paths = append(paths, p)
		}
	}
	want := map[string]bool{
		"agentdefinition": false,
		"agentprompt":     false,
		"agentrelease":    false,
		"agentskill":      false,
		"agentworkflow":   false,
		"mcpartifact":     false,
	}
	if len(paths) != len(want) {
		t.Fatalf("want exactly 6 served webhook paths, got %d: %v", len(paths), paths)
	}
	for _, p := range paths {
		if _, ok := want[p]; !ok {
			t.Fatalf("unserved path /validate-agents-weftplane-io-v1alpha1/%s in the VWC (a rule for an unserved path 404s every matched write under failurePolicy=Fail)", p)
		}
		want[p] = true
	}
	for p, seen := range want {
		if !seen {
			t.Fatalf("missing served webhook path for kind %s", p)
		}
	}
	vwcRaw := ""
	for _, doc := range strings.Split(out, "\n---") {
		if strings.Contains(doc, "kind: ValidatingWebhookConfiguration") {
			vwcRaw = doc
		}
	}
	if vwcRaw == "" {
		t.Fatal("could not isolate the ValidatingWebhookConfiguration document")
	}
	for _, unserved := range []string{"agentpolicies", "agentfleets", "sandboxruns"} {
		if strings.Contains(vwcRaw, unserved) {
			t.Fatalf("unserved resource %q must not appear in the VWC (no operator validator; rule would 404 under failurePolicy=Fail)", unserved)
		}
	}
	if got := strings.Count(out, "failurePolicy: Fail"); got != 6 {
		t.Fatalf("want 6 failurePolicy: Fail entries, got %d", got)
	}
	if got := strings.Count(out, "caBundle: "); got != 6 {
		t.Fatalf("want 6 caBundle entries (one per webhook), got %d", got)
	}
	if ig := renderRaw(t, "--set", "webhook.enabled=true", "--set", "webhook.failurePolicy=Ignore"); strings.Count(ig, "failurePolicy: Ignore") != 6 {
		t.Fatal("webhook.failurePolicy=Ignore must render 6 failurePolicy: Ignore entries")
	}

	// Helm installs Secret → Service → Deployment → VWC (the VWC is an
	// unknown kind to helm's sorter and lands last), and the chart's own
	// install performs no agents.weftplane.io write (Harness/WorkerPool are
	// api.kagent.dev/ate.dev; the release namespace is excluded from the
	// namespaceSelector) — so the VWC landing last cannot wedge the install.
	di := strings.Index(out, "kind: Deployment")
	vi := strings.Index(out, "kind: ValidatingWebhookConfiguration")
	if vi < di {
		t.Fatal("the VWC must render after the Deployment (helm install order)")
	}

	if def := render(t); len(find(def, "ValidatingWebhookConfiguration")) != 0 {
		t.Fatal("webhook disabled (default) must render no ValidatingWebhookConfiguration")
	}

	// Every served resource also matches its status subresource for UPDATE so
	// status writes do not bypass the VWC.
	if got := strings.Count(out, "operations: [\"UPDATE\"]"); got != 6 {
		t.Fatalf("want 6 status-subresource UPDATE rules, got %d", got)
	}
	for _, res := range []string{"agentreleases", "agentdefinitions", "agentskills", "agentprompts", "mcpartifacts", "agentworkflows"} {
		if !strings.Contains(out, "resources: [\""+res+"/status\"]") {
			t.Errorf("VWC missing status rule for %s/status", res)
		}
	}
	for _, res := range []string{"agentpolicies", "agentfleets", "sandboxruns"} {
		if strings.Contains(vwcRaw, "resources: [\""+res+"/status\"]") {
			t.Errorf("VWC must not carry status rule for unserved %s/status", res)
		}
	}
}

type vwcDoc struct {
	Kind     string `yaml:"kind"`
	Webhooks []struct {
		NamespaceSelector struct {
			MatchExpressions []struct {
				Key      string   `yaml:"key"`
				Operator string   `yaml:"operator"`
				Values   []string `yaml:"values"`
			} `yaml:"matchExpressions"`
		} `yaml:"namespaceSelector"`
	} `yaml:"webhooks"`
}

func renderVWC(t *testing.T, setArgs ...string) vwcDoc {
	t.Helper()
	raw := renderRaw(t, setArgs...)
	for _, doc := range strings.Split(raw, "\n---") {
		if !strings.Contains(doc, "kind: ValidatingWebhookConfiguration") {
			continue
		}
		var v vwcDoc
		if err := yamlutil.Unmarshal([]byte(doc), &v); err != nil {
			t.Fatalf("unmarshal ValidatingWebhookConfiguration: %v\n%s", err, doc)
		}
		return v
	}
	t.Fatal("render has no ValidatingWebhookConfiguration")
	return vwcDoc{}
}

// TestChartWebhookNamespaceSelector pins the D8 dedupe: namespaceExclude and
// the release namespace collapse to one value when they match (the default
// weftplane-system), empty/whitespace namespaceExclude contributes nothing,
// and distinct values render in order.
func TestChartWebhookNamespaceSelector(t *testing.T) {
	cases := []struct {
		name   string
		set    []string
		values []string
	}{
		{"default collapses duplicate", nil, []string{"weftplane-system"}},
		{"distinct exclude renders both", []string{"--set", "webhook.namespaceExclude=team-exclude"}, []string{"team-exclude", "weftplane-system"}},
		{"empty exclude omitted", []string{"--set-string", "webhook.namespaceExclude="}, []string{"weftplane-system"}},
		{"whitespace exclude omitted", []string{"--set-json", `webhook.namespaceExclude="   "`}, []string{"weftplane-system"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			set := append([]string{"--set", "webhook.enabled=true"}, tc.set...)
			vwc := renderVWC(t, set...)
			if len(vwc.Webhooks) != 6 {
				t.Fatalf("want 6 webhooks, got %d", len(vwc.Webhooks))
			}
			for i, wh := range vwc.Webhooks {
				exprs := wh.NamespaceSelector.MatchExpressions
				if len(exprs) != 1 || exprs[0].Key != "kubernetes.io/metadata.name" || exprs[0].Operator != "NotIn" {
					t.Fatalf("webhook %d namespaceSelector shape = %+v", i, exprs)
				}
				if !slices.Equal(exprs[0].Values, tc.values) {
					t.Fatalf("webhook %d namespaceSelector values = %v, want %v", i, exprs[0].Values, tc.values)
				}
			}
		})
	}
}

func TestChartGatewayLeaseAndCustomAgentEndpoint(t *testing.T) {
	pin := "x@sha256:" + strings.Repeat("a", 64)
	args := []string{
		"--set", "gatewayLease.enabled=true",
		"--set-string", "gatewayLease.endpoint=https://gateway.weftplane-system.svc:9443",
		"--set", "gatewayLease.clusterName=dev-cluster",
		"--set", "gatewayLease.clientSecret=operator-spiffe",
		"--set", "gatewayLease.caSecret=gateway-internal-ca",
		"--set", "adapters.customAgent.enabled=true",
		"--set", "adapters.customAgent.pullerImage=" + pin,
		"--set", "adapters.customAgent.runtimeImage=" + pin,
		"--set-string", "adapters.customAgent.gatewayEndpoint=http://gateway.weftplane-system.svc:8080/v1",
	}
	out := renderRaw(t, args...)
	for _, want := range []string{
		"--gateway-lease-endpoint=https://gateway.weftplane-system.svc:9443",
		"--gateway-lease-cluster=dev-cluster",
		"--gateway-lease-client-cert=/etc/wp-gateway-lease/client/tls.crt",
		"--gateway-lease-client-key=/etc/wp-gateway-lease/client/tls.key",
		"--gateway-lease-ca=/etc/wp-gateway-lease/ca/ca.crt",
		"--custom-agent-gateway-endpoint=http://gateway.weftplane-system.svc:8080/v1",
		"secretName: operator-spiffe",
		"secretName: gateway-internal-ca",
		"mountPath: /etc/wp-gateway-lease/client",
		"mountPath: /etc/wp-gateway-lease/ca",
		"resources: [\"secrets\"]",
		"verbs: [\"create\", \"update\", \"patch\"]",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("gatewayLease render missing %q", want)
		}
	}
	if strings.Contains(out, "resources: [\"secrets\"]\n    verbs: [\"get\"") {
		t.Error("gateway lease secret rule must be write-only (no get/list/watch)")
	}
	// Extract the secrets rule and pin its exact verbs as write-only.
	idx := strings.Index(out, "resources: [\"secrets\"]")
	if idx < 0 {
		t.Fatal("missing gateway lease secrets rule")
	}
	rule := out[idx:]
	if end := strings.Index(rule, "scope:"); end >= 0 {
		if end > 200 {
			end = 200
		}
		rule = rule[:end]
	}
	if !strings.Contains(rule, "verbs: [\"create\", \"update\", \"patch\"]") {
		t.Errorf("gateway lease secrets rule verbs are not write-only:\n%s", rule)
	}

	def := renderRaw(t)
	for _, unwanted := range []string{"--gateway-lease-", "gateway-lease-client", "operator-spiffe", "gateway-internal-ca", "resources: [\"secrets\"]"} {
		if strings.Contains(def, unwanted) {
			t.Errorf("default render must not contain %q", unwanted)
		}
	}

	// Namespaced mode folds the write-only lease rule into per-namespace Roles.
	ns := renderRaw(t,
		"--set", "watchNamespaces={weftplane-system}",
		"--set", "gatewayLease.enabled=true",
		"--set-string", "gatewayLease.endpoint=https://gateway.weftplane-system.svc:9443",
		"--set", "gatewayLease.clusterName=dev-cluster",
		"--set", "gatewayLease.clientSecret=operator-spiffe",
		"--set", "gatewayLease.caSecret=gateway-internal-ca",
	)
	if !strings.Contains(ns, "resources: [\"secrets\"]") || !strings.Contains(ns, "verbs: [\"create\", \"update\", \"patch\"]") {
		t.Error("namespaced mode missing write-only gateway lease secrets rule")
	}

	for _, tc := range []struct {
		name string
		set  []string
	}{
		{"http endpoint", []string{"--set", "gatewayLease.enabled=true", "--set", "gatewayLease.endpoint=http://gw:9443", "--set", "gatewayLease.clusterName=c", "--set", "gatewayLease.clientSecret=s", "--set", "gatewayLease.caSecret=c"}},
		{"missing cluster", []string{"--set", "gatewayLease.enabled=true", "--set-string", "gatewayLease.endpoint=https://gw:9443", "--set", "gatewayLease.clientSecret=s", "--set", "gatewayLease.caSecret=c"}},
		{"missing client secret", []string{"--set", "gatewayLease.enabled=true", "--set-string", "gatewayLease.endpoint=https://gw:9443", "--set", "gatewayLease.clusterName=c", "--set", "gatewayLease.caSecret=c"}},
		{"missing ca secret", []string{"--set", "gatewayLease.enabled=true", "--set-string", "gatewayLease.endpoint=https://gw:9443", "--set", "gatewayLease.clusterName=c", "--set", "gatewayLease.clientSecret=s"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expectRenderError(t, tc.set...)
		})
	}
}

// TestChartNetworkPolicyCIDRListsAndIngress pins the fail-closed CIDR-list
// convention: explicit lists render one peer/rule per CIDR, allowAny* opt-ins
// render 0.0.0.0/0, lists dedupe, webhook ingress requires webhook.enabled
// plus ingress CIDRs or allowAnyApiserverIngress, and malformed CIDRs fail.
func TestChartNetworkPolicyCIDRListsAndIngress(t *testing.T) {
	np := renderNetworkPolicy(t,
		"--set", "networkPolicy.allowEgressCIDRs={10.0.0.0/8,192.168.0.0/16}",
		"--set", "networkPolicy.apiserverPodPorts=6443",
	)
	for _, cidr := range []string{"10.0.0.0/8", "192.168.0.0/16"} {
		assertBaseEgressRule(t, np, cidr)
		if got := apiserverPodPorts(t, np, cidr); !slices.Equal(got, []int{6443}) {
			t.Fatalf("pod ports for %s = %v, want [6443]", cidr, got)
		}
	}

	anyNP := renderNetworkPolicy(t,
		"--set", "networkPolicy.allowAnyEgress=true",
		"--set", "networkPolicy.allowEgressCIDRs={0.0.0.0/0}",
	)
	if rules := ipBlockEgressRules(anyNP, "0.0.0.0/0"); len(rules) != 1 || !isBaseEgressRule(rules[0]) {
		t.Fatalf("allowAnyEgress + 0.0.0.0/0 must render exactly one base rule, got %+v", rules)
	}

	inNP := renderNetworkPolicy(t,
		"--set", "webhook.enabled=true",
		"--set", "networkPolicy.apiserverIngressCIDRs={10.1.0.0/16,10.2.0.0/16}",
	)
	var ingressRules []npIngressRule
	for _, r := range inNP.Spec.Ingress {
		for _, p := range r.From {
			if p.IPBlock != nil {
				ingressRules = append(ingressRules, r)
				break
			}
		}
	}
	if len(ingressRules) != 1 {
		t.Fatalf("want one ipBlock ingress rule, got %+v", inNP.Spec.Ingress)
	}
	var cidrs []string
	for _, p := range ingressRules[0].From {
		cidrs = append(cidrs, p.IPBlock.CIDR)
	}
	if !slices.Equal(cidrs, []string{"10.1.0.0/16", "10.2.0.0/16"}) {
		t.Fatalf("ingress CIDRs = %v, want [10.1.0.0/16 10.2.0.0/16]", cidrs)
	}
	if len(ingressRules[0].Ports) != 1 || ingressRules[0].Ports[0].Port != 9443 {
		t.Fatalf("ingress ports = %+v, want TCP 9443", ingressRules[0].Ports)
	}

	anyIn := renderNetworkPolicy(t, "--set", "webhook.enabled=true", "--set", "networkPolicy.allowAnyApiserverIngress=true")
	foundAny := false
	for _, r := range anyIn.Spec.Ingress {
		for _, p := range r.From {
			if p.IPBlock != nil && p.IPBlock.CIDR == "0.0.0.0/0" {
				foundAny = true
			}
		}
	}
	if !foundAny {
		t.Fatalf("allowAnyApiserverIngress must render a 0.0.0.0/0 ingress peer: %+v", anyIn.Spec.Ingress)
	}

	off := renderNetworkPolicy(t,
		"--set", "networkPolicy.apiserverIngressCIDRs={10.1.0.0/16}",
		"--set", "networkPolicy.allowAnyApiserverIngress=true",
	)
	for _, r := range off.Spec.Ingress {
		for _, p := range r.From {
			if p.IPBlock != nil {
				t.Fatalf("webhook disabled must render no ipBlock ingress: %+v", off.Spec.Ingress)
			}
		}
	}

	for _, tc := range []struct {
		name    string
		set     []string
		wantErr string
	}{
		{"malformed egress CIDR", []string{"--set", "networkPolicy.allowEgressCIDRs={10.0.0.0}"}, "not a CIDR"},
		{"non-IP egress CIDR", []string{"--set", "networkPolicy.allowEgressCIDRs={not-a-cidr}"}, "not a CIDR"},
		{"malformed ingress CIDR", []string{"--set", "networkPolicy.apiserverIngressCIDRs={bad/8}"}, "not a CIDR"},
		{"non-empty map egress", []string{"--set-json", `networkPolicy.allowEgressCIDRs={"a":"10.0.0.0/8"}`}, "map must be empty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := expectRenderError(t, tc.set...)
			if !strings.Contains(out, tc.wantErr) {
				t.Fatalf("render error missing %q:\n%s", tc.wantErr, out)
			}
		})
	}
}

// TestChartNetworkPolicyCIDRValidationAndCatchAll pins strict CIDR validation
// (IPv4 octet/prefix bounds; IPv6 hex groups, one `::`, exact group counts,
// prefix bounds, no whitespace/zone), prefix-/0 catch-all opt-in semantics
// (rejected unless the matching allowAny* boolean is true, error names the
// flag; accepted and rendered when opted in), and non-bool rejection for
// allowAnyEgress, allowAnyApiserverIngress, and webhook.enabled.
func TestChartNetworkPolicyCIDRValidationAndCatchAll(t *testing.T) {
	valid := []struct {
		name    string
		setArgs []string
		cidr    string
	}{
		{"ipv4", []string{"--set", "networkPolicy.allowEgressCIDRs={10.0.0.0/8}"}, "10.0.0.0/8"},
		{"ipv4 host prefix", []string{"--set", "networkPolicy.allowEgressCIDRs={192.168.1.7/32}"}, "192.168.1.7/32"},
		{"ipv6 compressed", []string{"--set", "networkPolicy.allowEgressCIDRs={2001:db8::/32}"}, "2001:db8::/32"},
		{"ipv6 loopback", []string{"--set", "networkPolicy.allowEgressCIDRs={::1/128}"}, "::1/128"},
		{"ipv6 full groups", []string{"--set", "networkPolicy.allowEgressCIDRs={1:2:3:4:5:6:7:8/64}"}, "1:2:3:4:5:6:7:8/64"},
		{"ipv6 trailing ::", []string{"--set", "networkPolicy.allowEgressCIDRs={fe80::/10}"}, "fe80::/10"},
	}
	for _, tc := range valid {
		t.Run("valid "+tc.name, func(t *testing.T) {
			np := renderNetworkPolicy(t, tc.setArgs...)
			assertBaseEgressRule(t, np, tc.cidr)
		})
	}

	inNP := renderNetworkPolicy(t,
		"--set", "webhook.enabled=true",
		"--set", "networkPolicy.apiserverIngressCIDRs={2001:db8::/32,10.1.0.0/16}",
	)
	var ingressCIDRs []string
	for _, r := range inNP.Spec.Ingress {
		for _, p := range r.From {
			if p.IPBlock != nil {
				ingressCIDRs = append(ingressCIDRs, p.IPBlock.CIDR)
			}
		}
	}
	if !slices.Equal(ingressCIDRs, []string{"2001:db8::/32", "10.1.0.0/16"}) {
		t.Fatalf("ingress CIDRs = %v, want [2001:db8::/32 10.1.0.0/16]", ingressCIDRs)
	}

	malformed := []string{
		"10.0.0.0", "10.0.0.0/33", "10.0.0.0/99", "10.0.0.256/24", "10.0.0.01/24",
		"10.0.0.0/ 24", "10.0.0.0/8 192.168.0.0/16", "10.0.0.0/8/9", "/8",
		"2001:db8:::1/32", "2001:db8::1::2/64", "1:2:3:4:5:6:7/64",
		"1:2:3:4:5:6:7:8:9/64", "12345::/64", "fe80::1%eth0/64", ":::/64",
		"2001:db8::/129", "1:2:3:4:5:6:7:8::/64", ":1:2:3:4:5:6:7/64",
		"::ffff:192.0.2.1/96",
	}
	for _, cidr := range malformed {
		t.Run("malformed "+cidr, func(t *testing.T) {
			out := expectRenderError(t, "--set", "networkPolicy.allowEgressCIDRs={"+cidr+"}")
			if !strings.Contains(out, "is not a CIDR") {
				t.Fatalf("render error missing %q:\n%s", "is not a CIDR", out)
			}
		})
	}

	catchAll := []struct {
		name    string
		setArgs []string
		wantErr string
	}{
		{"egress 0.0.0.0/0", []string{"--set", "networkPolicy.allowEgressCIDRs={0.0.0.0/0}"}, "networkPolicy.allowAnyEgress=true"},
		{"egress non-zero addr /0", []string{"--set", "networkPolicy.allowEgressCIDRs={10.0.0.0/0}"}, "networkPolicy.allowAnyEgress=true"},
		{"egress ipv6 /0", []string{"--set", "networkPolicy.allowEgressCIDRs={::/0}"}, "networkPolicy.allowAnyEgress=true"},
		{"egress ipv6 non-zero addr /0", []string{"--set", "networkPolicy.allowEgressCIDRs={2001:db8::/0}"}, "networkPolicy.allowAnyEgress=true"},
		{"ingress 0.0.0.0/0", []string{"--set", "webhook.enabled=true", "--set", "networkPolicy.apiserverIngressCIDRs={0.0.0.0/0}"}, "networkPolicy.allowAnyApiserverIngress=true"},
		{"ingress ipv6 /0", []string{"--set", "webhook.enabled=true", "--set", "networkPolicy.apiserverIngressCIDRs={::/0}"}, "networkPolicy.allowAnyApiserverIngress=true"},
		{"ingress catch-all with webhook disabled", []string{"--set", "networkPolicy.apiserverIngressCIDRs={::/0}"}, "networkPolicy.allowAnyApiserverIngress=true"},
	}
	for _, tc := range catchAll {
		t.Run("catch-all "+tc.name, func(t *testing.T) {
			out := expectRenderError(t, tc.setArgs...)
			if !strings.Contains(out, tc.wantErr) {
				t.Fatalf("render error missing %q:\n%s", tc.wantErr, out)
			}
		})
	}

	t.Run("catch-all accepted with allowAnyEgress", func(t *testing.T) {
		np := renderNetworkPolicy(t,
			"--set", "networkPolicy.allowAnyEgress=true",
			"--set", "networkPolicy.allowEgressCIDRs={0.0.0.0/0,10.0.0.0/0,::/0}",
		)
		for _, cidr := range []string{"0.0.0.0/0", "10.0.0.0/0", "::/0"} {
			assertBaseEgressRule(t, np, cidr)
		}
		if rules := ipBlockEgressRules(np, "0.0.0.0/0"); len(rules) != 1 {
			t.Fatalf("0.0.0.0/0 must render once (deduped), got %d", len(rules))
		}
	})

	t.Run("catch-all accepted with allowAnyApiserverIngress", func(t *testing.T) {
		np := renderNetworkPolicy(t,
			"--set", "webhook.enabled=true",
			"--set", "networkPolicy.allowAnyApiserverIngress=true",
			"--set", "networkPolicy.apiserverIngressCIDRs={::/0}",
		)
		var cidrs []string
		for _, r := range np.Spec.Ingress {
			for _, p := range r.From {
				if p.IPBlock != nil {
					cidrs = append(cidrs, p.IPBlock.CIDR)
				}
			}
		}
		if !slices.Equal(cidrs, []string{"0.0.0.0/0", "::/0"}) {
			t.Fatalf("ingress CIDRs = %v, want [0.0.0.0/0 ::/0]", cidrs)
		}
	})

	nonBool := []struct {
		name    string
		setArgs []string
		wantErr string
	}{
		{"allowAnyEgress string true", []string{"--set-string", "networkPolicy.allowAnyEgress=true"}, "networkPolicy.allowAnyEgress must be a boolean"},
		{"allowAnyEgress string false", []string{"--set-string", "networkPolicy.allowAnyEgress=false"}, "networkPolicy.allowAnyEgress must be a boolean"},
		{"allowAnyApiserverIngress string", []string{"--set-string", "networkPolicy.allowAnyApiserverIngress=true"}, "networkPolicy.allowAnyApiserverIngress must be a boolean"},
		{"webhook.enabled string", []string{"--set-string", "webhook.enabled=true"}, "webhook.enabled must be a boolean"},
	}
	for _, tc := range nonBool {
		t.Run("non-bool "+tc.name, func(t *testing.T) {
			out := expectRenderError(t, tc.setArgs...)
			if !strings.Contains(out, tc.wantErr) {
				t.Fatalf("render error missing %q:\n%s", tc.wantErr, out)
			}
		})
	}
}

// TestChartImageDigest pins the optional digest fields for every chart image:
// a valid sha256:<64 hex> digest renders repository@digest (tag stripped and
// tag ignored), empty keeps the existing behavior, and malformed digests fail
// the render.
func TestChartImageDigest(t *testing.T) {
	pin := "sha256:" + strings.Repeat("b", 64)

	def := renderRaw(t)
	if !strings.Contains(def, `image: "ghcr.io/weftplane/weftplane-operator:v`) {
		t.Fatal("default render must keep the tag-based operator image")
	}

	out := renderRaw(t, "--set", "image.digest="+pin, "--set", "image.tag=v9.9.9")
	if got := strings.Count(out, `image: "ghcr.io/weftplane/weftplane-operator@`+pin+`"`); got != 2 {
		t.Fatalf("want operator@digest in Deployment and crddiff hook (2), got %d", got)
	}
	if strings.Contains(out, "weftplane-operator:v9.9.9") {
		t.Fatal("image.digest must win over image.tag")
	}

	// Adapter images: repository (+ optional tag) + digest field compose
	// repository@digest, stripping any tag; the inline pinned-ref behavior
	// remains when the digest field is empty.
	custom := renderRaw(t,
		"--set", "adapters.customAgent.enabled=true",
		"--set", "adapters.customAgent.pullerImage=ghcr.io/weftplane/bundle-puller",
		"--set", "adapters.customAgent.pullerImageDigest="+pin,
		"--set", "adapters.customAgent.runtimeImage=ghcr.io/weftplane/agent-runtime:v1.0.5",
		"--set", "adapters.customAgent.runtimeImageDigest="+pin,
	)
	for _, want := range []string{
		"--custom-agent-puller-image=ghcr.io/weftplane/bundle-puller@" + pin,
		"--custom-agent-runtime-image=ghcr.io/weftplane/agent-runtime@" + pin,
	} {
		if !strings.Contains(custom, want) {
			t.Errorf("custom-agent digest render missing %q", want)
		}
	}

	kagent := renderRaw(t,
		"--set", "adapters.customAgent.runtimeImage=ghcr.io/weftplane/agent-runtime",
		"--set", "adapters.customAgent.runtimeImageDigest="+pin,
		"--set", "adapters.kagent.enabled=true",
		"--set-string", "adapters.kagent.harness.workloadCommand[0]=/app",
		"--set", "adapters.kagent.workerPool.workerImage=ghcr.io/kagent-dev/substrate/ateworker-gvisor",
		"--set", "adapters.kagent.workerPool.workerImageDigest="+pin,
	)
	for _, want := range []string{
		`image: "ghcr.io/weftplane/agent-runtime@` + pin + `"`,
		`workerImage: "ghcr.io/kagent-dev/substrate/ateworker-gvisor@` + pin + `"`,
	} {
		if !strings.Contains(kagent, want) {
			t.Errorf("kagent digest render missing %q", want)
		}
	}

	inlinePin := "ghcr.io/weftplane/agent-runtime@" + pin
	inline := renderRaw(t,
		"--set", "adapters.customAgent.enabled=true",
		"--set", "adapters.customAgent.pullerImage=ghcr.io/weftplane/bundle-puller@"+pin,
		"--set", "adapters.customAgent.runtimeImage="+inlinePin,
	)
	if !strings.Contains(inline, "--custom-agent-runtime-image="+inlinePin) {
		t.Error("inline digest-pinned refs must still render unchanged when the digest fields are empty")
	}

	invalid := []struct {
		name    string
		set     []string
		wantErr string
	}{
		{"operator digest malformed", []string{"--set", "image.digest=sha256:abc"}, "image digest must be sha256:<64 hex>"},
		{"puller digest malformed", []string{
			"--set", "adapters.customAgent.enabled=true",
			"--set", "adapters.customAgent.pullerImage=ghcr.io/weftplane/bundle-puller",
			"--set", "adapters.customAgent.pullerImageDigest=notadigest",
		}, "adapters.customAgent.pullerImage digest must be sha256:<64 hex>"},
		{"runtime digest malformed", []string{
			"--set", "adapters.customAgent.enabled=true",
			"--set", "adapters.customAgent.pullerImage=ghcr.io/weftplane/bundle-puller@" + pin,
			"--set", "adapters.customAgent.runtimeImage=ghcr.io/weftplane/agent-runtime",
			"--set", "adapters.customAgent.runtimeImageDigest=sha256:" + strings.Repeat("g", 64),
		}, "adapters.customAgent.runtimeImage digest must be sha256:<64 hex>"},
		{"worker digest malformed", []string{
			"--set", "adapters.customAgent.runtimeImage=ghcr.io/weftplane/agent-runtime@" + pin,
			"--set", "adapters.kagent.enabled=true",
			"--set-string", "adapters.kagent.harness.workloadCommand[0]=/app",
			"--set", "adapters.kagent.workerPool.workerImage=ghcr.io/kagent-dev/substrate/ateworker-gvisor",
			"--set", "adapters.kagent.workerPool.workerImageDigest=sha256:deadbeef",
		}, "adapters.kagent.workerPool.workerImage digest must be sha256:<64 hex>"},
		{"digest without repository", []string{
			"--set", "adapters.customAgent.enabled=true",
			"--set", "adapters.customAgent.pullerImageDigest=" + pin,
			"--set", "adapters.customAgent.runtimeImage=" + inlinePin,
		}, "image repository must be non-empty"},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			out := expectRenderError(t, tc.set...)
			if !strings.Contains(out, tc.wantErr) {
				t.Fatalf("render error missing %q:\n%s", tc.wantErr, out)
			}
		})
	}
}
