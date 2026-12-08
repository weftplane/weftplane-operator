// Chart render tests: helm template against the packaged chart and assert
// which RBAC kinds each mode produces. Requires helm on PATH — CI installs it
// (go-build-test job); skipped where helm is absent.
package chartrender

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	yamlutil "k8s.io/apimachinery/pkg/util/yaml"
)

type renderedDoc struct {
	APIVersion string `yaml:"apiVersion"`
	Kind       string `yaml:"kind"`
	Metadata   struct {
		Name string `yaml:"name"`
	} `yaml:"metadata"`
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

// TestChartRBACModes pins the RBAC mode split: cluster-scoped mode
// renders the ClusterRole + ClusterRoleBinding; namespaced mode renders NO
// cluster-scoped RBAC at all (a dangling ClusterRoleBinding whose
// roleRef names a deliberately-unrendered ClusterRole is pre-authorized RBAC —
// roleRef is immutable, so it arms itself the moment a same-named role
// exists). The §9.5 crddiff-hook ClusterRole is mode-independent by design.
func TestChartRBACModes(t *testing.T) {
	cluster := render(t)
	if n := len(find(cluster, "ClusterRoleBinding")); n != 2 { // operator + crddiff hook
		t.Fatalf("cluster mode: want exactly 2 ClusterRoleBindings, got %d", n)
	}
	if clusterRoles := find(cluster, "ClusterRole"); len(clusterRoles) != 2 { // operator + crddiff hook (kagent disabled)
		t.Fatalf("cluster mode: want 2 ClusterRoles, got %v", clusterRoles)
	}

	// Namespaced mode: the ONLY cluster-scoped RBAC allowed is the §9.5
	// crddiff hook set (mode-independent, self-deleting, role rendered
	// alongside the binding — never dangling). Everything else must be
	// namespaced.
	namespaced := render(t, "--set", "watchNamespaces={weftplane-system,team-a}")
	for _, name := range find(namespaced, "ClusterRoleBinding") {
		if !strings.HasSuffix(name, "-crddiff-hook") {
			t.Fatalf("namespaced mode renders unexpected cluster-scoped RBAC: ClusterRoleBinding %q", name)
		}
	}
	for _, name := range find(namespaced, "ClusterRole") {
		if !strings.HasSuffix(name, "-crddiff-hook") {
			t.Fatalf("namespaced mode renders unexpected cluster-scoped RBAC: ClusterRole %q", name)
		}
	}
	if got := find(namespaced, "Role"); len(got) != 3 { // two managed namespaces + leases
		t.Fatalf("namespaced mode: want 3 Roles, got %v", got)
	}
	if got := find(namespaced, "RoleBinding"); len(got) != 3 {
		t.Fatalf("namespaced mode: want 3 RoleBindings, got %v", got)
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
		if !strings.HasSuffix(name, "-crddiff-hook") {
			t.Fatalf("namespaced+kagent renders unexpected ClusterRoleBinding %q", name)
		}
	}
	for _, name := range find(docs, "ClusterRole") {
		if !strings.HasSuffix(name, "-crddiff-hook") {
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
	if !strings.Contains(def, "port: 5000") {
		t.Fatal("default NP must allow registry pod port 5000 (post-DNAT egress)")
	}
	if strings.Contains(def, "SSL_CERT_FILE") {
		t.Fatal("default render must not set SSL_CERT_FILE")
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

	noPort := renderRaw(t, "--set", "networkPolicy.registryPodPort=0")
	if strings.Contains(noPort, "port: 5000") {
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

// TestChartWebhookResource pins the 1.0.2 install-hardening fix: with
// webhook.enabled the VWC ships as a REGULAR chart resource — one webhook
// entry per served path (8; SandboxRun registers no validator and must get
// no rule), each carrying a same-render caBundle and the values-driven
// failurePolicy — and NO hook machinery (the 1.0.1 post-install Job ran
// /bin/sh on a distroless kubectl image and could never start, wedging the
// release as `failed`; its ConfigMap VWC was pathless and 404'd every
// admission call under failurePolicy=Fail).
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
		"agentdefinition": false, "agentfleet": false, "agentpolicy": false,
		"agentprompt": false, "agentrelease": false, "agentskill": false,
		"agentworkflow": false, "mcpartifact": false,
	}
	if len(paths) != len(want) {
		t.Fatalf("want exactly 8 served webhook paths, got %d: %v", len(paths), paths)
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
	if got := strings.Count(out, "failurePolicy: Fail"); got != 8 {
		t.Fatalf("want 8 failurePolicy: Fail entries, got %d", got)
	}
	if got := strings.Count(out, "caBundle: "); got != 8 {
		t.Fatalf("want 8 caBundle entries (one per webhook), got %d", got)
	}
	if ig := renderRaw(t, "--set", "webhook.enabled=true", "--set", "webhook.failurePolicy=Ignore"); strings.Count(ig, "failurePolicy: Ignore") != 8 {
		t.Fatal("webhook.failurePolicy=Ignore must render 8 failurePolicy: Ignore entries")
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
}
