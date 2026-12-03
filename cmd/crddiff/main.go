// Command crddiff is the §9.5 pre-upgrade gate: it diffs the chart's pinned
// CRD schemas against the live cluster and refuses the upgrade when fields
// would be removed or re-typed — an unsafe downgrade must go through the
// documented migration-note path, not a silent apply. CRDs carry
// helm.sh/resource-policy: keep, so the chart never applies them itself.
// The gate also flags populated AgentWorkflow CRs as inert but present
// (§4.8 — the future controller's workflow-ack requirement).
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextensionsclient "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	yamlutil "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

const (
	workflowCRDDefault = "agentworkflows.agents.weftplane.io"
	workflowGVRDefault = "agents.weftplane.io/v1alpha1/agentworkflows"
)

type problem struct {
	crd     string
	version string
	kind    string // "REMOVED" | "RETYPED"
	path    string
	detail  string
}

func main() {
	crdsDir := flag.String("crds-dir", "/crds", "directory of the NEW pinned CRD manifests")
	kubeconfig := flag.String("kubeconfig", "", "kubeconfig path (defaults to in-cluster config)")
	workflowCRD := flag.String("workflow-crd", workflowCRDDefault, "AgentWorkflow CRD name for the §4.8 inert-but-present check")
	workflowGVR := flag.String("workflow-gvr", workflowGVRDefault, "group/resource of AgentWorkflow for the same check")
	flag.Parse()

	fail := func(err error) {
		fmt.Fprintf(os.Stderr, "[crddiff] %v\n", err)
		os.Exit(1)
	}

	newCRDs, err := loadCRDs(*crdsDir)
	if err != nil {
		fail(err)
	}
	if len(newCRDs) == 0 {
		fail(fmt.Errorf("no CRD manifests found in %s — mount the chart's crddiff ConfigMap", *crdsDir))
	}

	config, err := restConfig(*kubeconfig)
	if err != nil {
		fail(err)
	}
	client, err := apiextensionsclient.NewForConfig(config)
	if err != nil {
		fail(err)
	}

	ctx := context.Background()
	var problems []problem
	for _, crd := range newCRDs {
		probs, err := diffCRD(ctx, client, crd)
		if err != nil {
			fail(fmt.Errorf("cannot verify %s: %w (refusing the upgrade unverifiable, not unverified)", crd.Name, err))
		}
		problems = append(problems, probs...)
	}

	dyn, err := dynamic.NewForConfig(config)
	if err == nil {
		noteAgentWorkflows(ctx, dyn, client, *workflowCRD, *workflowGVR)
	} else {
		fmt.Println("[crddiff] NOTE: no dynamic client; skipped the §4.8 AgentWorkflow inert-but-present check")
	}

	if len(problems) > 0 {
		sort.Slice(problems, func(i, j int) bool {
			return problems[i].crd+problems[i].version+problems[i].path < problems[j].crd+problems[j].version+problems[j].path
		})
		for _, p := range problems {
			if p.kind == "RETYPED" {
				fmt.Printf("[crddiff] REFUSING %s (%s): RETYPED %s (%s)\n", p.crd, p.version, p.path, p.detail)
			} else {
				fmt.Printf("[crddiff] REFUSING %s (%s): REMOVED %s\n", p.crd, p.version, p.path)
			}
		}
		fmt.Println("[crddiff] Unsafe CRD downgrade: fields are removed or re-typed. Restore the fields, or run the migration documented in the release notes (D13) before upgrading. CRDs carry helm.sh/resource-policy: keep and are applied explicitly (§9.5).")
		os.Exit(1)
	}
	fmt.Printf("[crddiff] OK: %d CRD(s) checked, no removed or re-typed fields\n", len(newCRDs))
}

// loadCRDs decodes every YAML document in dir as a CRD. Multi-doc files are
// supported; documents that decode to nothing are skipped.
func loadCRDs(dir string) ([]*apiextensionsv1.CustomResourceDefinition, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("reading CRD dir: %w", err)
	}
	var crds []*apiextensionsv1.CustomResourceDefinition
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		if ext := filepath.Ext(entry.Name()); ext != ".yaml" && ext != ".yml" {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			return nil, err
		}
		dec := yamlutil.NewYAMLOrJSONDecoder(strings.NewReader(string(data)), 4096)
		for {
			var crd apiextensionsv1.CustomResourceDefinition
			err = dec.Decode(&crd)
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, fmt.Errorf("decoding %s: %w", entry.Name(), err)
			}
			if crd.Name != "" || crd.Spec.Group != "" {
				crds = append(crds, &crd)
			}
		}
	}
	return crds, nil
}

func restConfig(kubeconfig string) (*rest.Config, error) {
	if kubeconfig != "" {
		return clientcmd.BuildConfigFromFlags("", kubeconfig)
	}
	return rest.InClusterConfig()
}

// diffCRD fetches the live CRD and reports every served-version schema
// downgrade. A CRD absent from the cluster is a fresh apply, not a downgrade.
func diffCRD(ctx context.Context, client apiextensionsclient.Interface, new *apiextensionsv1.CustomResourceDefinition) ([]problem, error) {
	live, err := client.ApiextensionsV1().CustomResourceDefinitions().Get(ctx, new.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		fmt.Printf("[crddiff] NOTE: %s absent from the cluster; nothing to diff (fresh apply expected)\n", new.Name)
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	probs := diffCRDSpec(new.Name, &live.Spec, &new.Spec)
	if len(probs) == 0 {
		fmt.Printf("[crddiff] %s: safe (additive or unchanged)\n", new.Name)
	}
	return probs, nil
}

// diffCRDSpec is the pure comparison core: served-version set shrinkage and
// per-version schema walks (field removal, type change).
func diffCRDSpec(crdName string, live, new *apiextensionsv1.CustomResourceDefinitionSpec) []problem {
	liveServed := servedSchemas(live)
	newServed := servedSchemas(new)
	var probs []problem
	for _, version := range sortedKeys(liveServed) {
		if _, ok := newServed[version]; !ok {
			probs = append(probs, problem{crd: crdName, version: version, kind: "REMOVED", path: "<whole version no longer served>"})
			continue
		}
		probs = append(probs, diffSchema(crdName, version, liveServed[version], newServed[version])...)
	}
	return probs
}

func servedSchemas(spec *apiextensionsv1.CustomResourceDefinitionSpec) map[string]*apiextensionsv1.JSONSchemaProps {
	out := map[string]*apiextensionsv1.JSONSchemaProps{}
	for i := range spec.Versions {
		v := &spec.Versions[i]
		if v.Served && v.Schema != nil {
			out[v.Name] = v.Schema.OpenAPIV3Schema
		}
	}
	return out
}

// diffSchema walks both schemas into path->declared-type maps and reports
// every live path that vanished (REMOVED) or changed declaration (RETYPED).
// Additions are safe within v1alpha1; the type includes the
// x-kubernetes-int-or-string marker so a narrowing to plain string flags.
func diffSchema(crd, version string, live, new *apiextensionsv1.JSONSchemaProps) []problem {
	liveTypes := map[string]string{}
	newTypes := map[string]string{}
	collectTypes("", live, liveTypes)
	collectTypes("", new, newTypes)
	var probs []problem
	for _, path := range sortedKeys(liveTypes) {
		liveType := liveTypes[path]
		newType, ok := newTypes[path]
		if !ok {
			probs = append(probs, problem{crd: crd, version: version, kind: "REMOVED", path: strings.TrimPrefix(path, ".")})
			continue
		}
		if liveType != newType {
			probs = append(probs, problem{crd: crd, version: version, kind: "RETYPED", path: strings.TrimPrefix(path, "."), detail: liveType + " -> " + newType})
		}
	}
	return probs
}

func collectTypes(prefix string, s *apiextensionsv1.JSONSchemaProps, out map[string]string) {
	if s == nil {
		return
	}
	declared := s.Type
	if s.XIntOrString {
		declared = "int-or-string"
	}
	if prefix != "" {
		out[prefix] = declared
	}
	for name, p := range s.Properties {
		collectTypes(prefix+"."+name, &p, out)
	}
	if s.Items != nil && s.Items.Schema != nil {
		collectTypes(prefix+"[]", s.Items.Schema, out)
	}
	if s.AdditionalProperties != nil && s.AdditionalProperties.Schema != nil {
		collectTypes(prefix+"{}", s.AdditionalProperties.Schema, out)
	}
}

// noteAgentWorkflows flags populated AgentWorkflow CRs. Their presence is
// never an upgrade blocker: v1alpha1 has no controller for them (§4.8), so
// they are inert but present — the future controller owns the workflow-ack.
func noteAgentWorkflows(ctx context.Context, dyn dynamic.Interface, client apiextensionsclient.Interface, crdName, gvrText string) {
	_, err := client.ApiextensionsV1().CustomResourceDefinitions().Get(ctx, crdName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		fmt.Printf("[crddiff] NOTE: %s not installed; AgentWorkflow check skipped\n", crdName)
		return
	}
	gvr, err := parseGVR(gvrText)
	if err != nil {
		fmt.Printf("[crddiff] NOTE: bad -workflow-gvr %q; AgentWorkflow check skipped\n", gvrText)
		return
	}
	list, err := dyn.Resource(gvr).Namespace(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		fmt.Printf("[crddiff] NOTE: listing AgentWorkflows failed (%v); check skipped\n", err)
		return
	}
	if len(list.Items) > 0 {
		fmt.Printf("[crddiff] NOTE: %d populated AgentWorkflow CR(s) present — inert but not removed (§4.8 workflow-ack): the v1alpha1 controller does not reconcile them\n", len(list.Items))
	}
}

func parseGVR(text string) (schema.GroupVersionResource, error) {
	parts := strings.SplitN(text, "/", 3)
	if len(parts) != 3 {
		return schema.GroupVersionResource{}, fmt.Errorf("expected group/version/resource, got %q", text)
	}
	return schema.GroupVersionResource{Group: parts[0], Version: parts[1], Resource: parts[2]}, nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
