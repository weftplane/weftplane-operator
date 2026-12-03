// Package contract pins the agents.weftplane.io/v1alpha1 CRD contract (design-operator.md §8, C4):
// schema round-trip through the generated Go types, CEL rule accept/reject through the real
// apiextensions-apiserver validators, printer columns, and CRD self-validation plus chart drift.
package contract

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	v1alpha1 "github.com/weftplane/weftplane-operator/api/v1alpha1"
	apiextensions "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	internalvalidation "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/validation"
	structuralschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel"
	apiservervalidation "k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	"k8s.io/apimachinery/pkg/util/json"
	"k8s.io/apimachinery/pkg/util/validation/field"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	sigsyaml "sigs.k8s.io/yaml"
)

const (
	crdBasesDir  = "../../config/crd/bases"
	chartCrdsDir = "../../chart/crds"
	fixturesDir  = "fixtures"
)

var kindPlurals = []string{
	"agentdefinitions", "agentfleets", "agentpolicies", "agentprompts",
	"agentreleases", "agentskills", "agentworkflows", "mcpartifacts",
}

var kindToFile = map[string]string{
	"AgentDefinition": "agents.weftplane.io_agentdefinitions.yaml",
	"AgentFleet":      "agents.weftplane.io_agentfleets.yaml",
	"AgentPolicy":     "agents.weftplane.io_agentpolicies.yaml",
	"AgentPrompt":     "agents.weftplane.io_agentprompts.yaml",
	"AgentRelease":    "agents.weftplane.io_agentreleases.yaml",
	"AgentSkill":      "agents.weftplane.io_agentskills.yaml",
	"AgentWorkflow":   "agents.weftplane.io_agentworkflows.yaml",
	"MCPArtifact":     "agents.weftplane.io_mcpartifacts.yaml",
}

func crdPath(plural string) string {
	return filepath.Join(crdBasesDir, "agents.weftplane.io_"+plural+".yaml")
}

func fixturePath(plural, name string) string {
	return filepath.Join(fixturesDir, plural, name)
}

func readTestFile(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return raw
}

func loadV1CRD(t *testing.T, path string) *apiextensionsv1.CustomResourceDefinition {
	t.Helper()
	var crd apiextensionsv1.CustomResourceDefinition
	if err := sigsyaml.Unmarshal(readTestFile(t, path), &crd); err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
	return &crd
}

func loadInternalCRD(t *testing.T, path string) *apiextensions.CustomResourceDefinition {
	t.Helper()
	crd := loadV1CRD(t, path)
	apiextensionsv1.SetDefaults_CustomResourceDefinition(crd)
	internal := &apiextensions.CustomResourceDefinition{}
	if err := apiextensionsv1.Convert_v1_CustomResourceDefinition_To_apiextensions_CustomResourceDefinition(crd, internal, nil); err != nil {
		t.Fatalf("convert %s: %v", path, err)
	}
	return internal
}

func v1alpha1Schema(t *testing.T, path string, crd *apiextensions.CustomResourceDefinition) *apiextensions.JSONSchemaProps {
	t.Helper()
	for i := range crd.Spec.Versions {
		v := &crd.Spec.Versions[i]
		if v.Name == "v1alpha1" && v.Served {
			// The internal conversion hoists an identical per-version schema to
			// spec.Validation and clears versions[].Schema.
			if v.Schema != nil && v.Schema.OpenAPIV3Schema != nil {
				return v.Schema.OpenAPIV3Schema
			}
			if crd.Spec.Validation != nil && crd.Spec.Validation.OpenAPIV3Schema != nil {
				return crd.Spec.Validation.OpenAPIV3Schema
			}
		}
	}
	t.Fatalf("%s: v1alpha1 version not found or has no openAPIV3Schema", path)
	return nil
}

// decodeObject mirrors the apiserver decode path: YAML -> JSON -> Go with int64 semantics,
// which the CEL validator requires for integer fields.
func decodeObject(t *testing.T, path string) map[string]interface{} {
	t.Helper()
	jsonBytes, err := utilyaml.ToJSON(readTestFile(t, path))
	if err != nil {
		t.Fatalf("YAMLToJSON %s: %v", path, err)
	}
	var obj map[string]interface{}
	if err := json.Unmarshal(jsonBytes, &obj); err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
	return obj
}

type kindValidator struct {
	shape      apiservervalidation.SchemaValidator
	structural *structuralschema.Structural
	cel        *cel.Validator
}

func newKindValidator(t *testing.T, plural string) *kindValidator {
	t.Helper()
	path := crdPath(plural)
	internal := loadInternalCRD(t, path)
	schema := v1alpha1Schema(t, path, internal)
	shape, _, err := apiservervalidation.NewSchemaValidator(schema)
	if err != nil {
		t.Fatalf("%s: NewSchemaValidator: %v", path, err)
	}
	structural, err := structuralschema.NewStructural(schema)
	if err != nil {
		t.Fatalf("%s: NewStructural: %v", path, err)
	}
	return &kindValidator{
		shape:      shape,
		structural: structural,
		cel:        cel.NewValidator(structural, true, celconfig.PerCallLimit),
	}
}

func (kv *kindValidator) validate(t *testing.T, obj, oldObj map[string]interface{}) []string {
	t.Helper()
	var errs []string
	result := kv.shape.Validate(obj)
	for _, e := range result.Errors {
		errs = append(errs, fmt.Sprintf("%v", e))
	}
	if oldObj != nil {
		for _, e := range apiservervalidation.ValidateCustomResourceUpdate(field.NewPath("object"), obj, oldObj, kv.shape) {
			errs = append(errs, e.Error())
		}
	}
	if kv.cel != nil {
		celErrs, _ := kv.cel.Validate(context.Background(), nil, kv.structural, obj, oldObj, celconfig.RuntimeCELCostBudget)
		for _, e := range celErrs {
			errs = append(errs, e.Error())
		}
	}
	return errs
}

func errsContain(errs []string, substr string) bool {
	for _, e := range errs {
		if strings.Contains(e, substr) {
			return true
		}
	}
	return false
}

// TestC4StructuralSchemaValid runs the apiserver own CRD validation (the kubecheck
// kubeconform would do, and stronger) over each canonical CRD.
func TestC4StructuralSchemaValid(t *testing.T) {
	for _, plural := range kindPlurals {
		t.Run(plural, func(t *testing.T) {
			path := crdPath(plural)
			internal := loadInternalCRD(t, path)
			if errs := internalvalidation.ValidateCustomResourceDefinition(context.Background(), internal); len(errs) > 0 {
				t.Errorf("%s failed ValidateCustomResourceDefinition: %v", path, errs.ToAggregate().Error())
			}
		})
	}
}

func schemaSubtreeJSON(t *testing.T, path string) []byte {
	t.Helper()
	crd := loadV1CRD(t, path)
	for i := range crd.Spec.Versions {
		if crd.Spec.Versions[i].Name == "v1alpha1" {
			out, err := json.Marshal(crd.Spec.Versions[i].Schema.OpenAPIV3Schema)
			if err != nil {
				t.Fatalf("%s: marshal schema: %v", path, err)
			}
			return out
		}
	}
	t.Fatalf("%s: v1alpha1 version not found", path)
	return nil
}

// TestC4ChartCRDsMirrorBases asserts the chart CRDs differ from config/crd/bases only outside
// the schema subtree (the helm.sh/resource-policy annotation).
func TestC4ChartCRDsMirrorBases(t *testing.T) {
	for _, plural := range kindPlurals {
		t.Run(plural, func(t *testing.T) {
			base := schemaSubtreeJSON(t, crdPath(plural))
			chart := schemaSubtreeJSON(t, filepath.Join(chartCrdsDir, "agents.weftplane.io_"+plural+".yaml"))
			if !bytes.Equal(base, chart) {
				t.Errorf("chart schema subtree drifted from config/crd/bases for %s", plural)
			}
		})
	}
}

type printerColumn struct {
	name, typ, jsonPath string
}

var printerColumnsByKind = map[string][]printerColumn{
	"AgentDefinition": {
		{"Adapter", "string", ".spec.runtime.adapter"},
		{"Model", "string", ".spec.modelProfile.model"},
		{"Ready", "string", `.status.conditions[?(@.type=="Ready")].status`},
		{"Age", "date", ".metadata.creationTimestamp"},
	},
	"AgentPrompt": {
		{"Templates", "string", ".spec.source.inline.templates[*].name"},
		{"Source", "string", ".spec.source.artifact.digest"},
		{"Ready", "string", `.status.conditions[?(@.type=="Ready")].status`},
		{"Age", "date", ".metadata.creationTimestamp"},
	},
	"AgentRelease": {
		{"Artifact", "string", ".spec.artifact.repository"},
		{"Version", "string", ".spec.artifact.version"},
		{"Adapter", "string", ".spec.runtime.adapter"},
		{"Ready", "string", `.status.conditions[?(@.type=="Ready")].status`},
		{"Age", "date", ".metadata.creationTimestamp"},
	},
	"AgentSkill": {
		{"Source", "string", ".status.resolvedDigest"},
		{"Tools", "string", ".spec.requiredTools[*]"},
		{"Ready", "string", `.status.conditions[?(@.type=="Ready")].status`},
		{"Age", "date", ".metadata.creationTimestamp"},
	},
	"MCPArtifact": {
		{"Source", "string", ".spec.source.remote.url"},
		{"Transport", "string", ".spec.transport"},
		{"Tools", "string", ".spec.tools[*].name"},
		{"Ready", "string", `.status.conditions[?(@.type=="Ready")].status`},
		{"Age", "date", ".metadata.creationTimestamp"},
	},
}

func TestC4PrinterColumns(t *testing.T) {
	for _, plural := range kindPlurals {
		t.Run(plural, func(t *testing.T) {
			path := crdPath(plural)
			crd := loadV1CRD(t, path)
			var cols []apiextensionsv1.CustomResourceColumnDefinition
			for i := range crd.Spec.Versions {
				if crd.Spec.Versions[i].Name == "v1alpha1" {
					cols = crd.Spec.Versions[i].AdditionalPrinterColumns
					break
				}
			}
			expected := printerColumnsByKind[kindFromPlural(plural)]
			if len(cols) != len(expected) {
				t.Errorf("%s: got %d printer columns, want %d (%v)", path, len(cols), len(expected), cols)
				return
			}
			for i, c := range cols {
				e := expected[i]
				if c.Name != e.name || c.Type != e.typ || c.JSONPath != e.jsonPath {
					t.Errorf("%s: printer column %d = {%s %s %s}, want {%s %s %s}", path, i, c.Name, c.Type, c.JSONPath, e.name, e.typ, e.jsonPath)
				}
			}
		})
	}
}

func kindFromPlural(plural string) string {
	for kind, file := range kindToFile {
		if strings.TrimSuffix(strings.TrimPrefix(file, "agents.weftplane.io_"), ".yaml") == plural {
			return kind
		}
	}
	return ""
}

func typedObject(t *testing.T, plural string, raw []byte) interface{} {
	t.Helper()
	switch plural {
	case "agentdefinitions":
		var o v1alpha1.AgentDefinition
		mustUnmarshal(t, plural, raw, &o)
		return &o
	case "agentfleets":
		var o v1alpha1.AgentFleet
		mustUnmarshal(t, plural, raw, &o)
		return &o
	case "agentpolicies":
		var o v1alpha1.AgentPolicy
		mustUnmarshal(t, plural, raw, &o)
		return &o
	case "agentprompts":
		var o v1alpha1.AgentPrompt
		mustUnmarshal(t, plural, raw, &o)
		return &o
	case "agentreleases":
		var o v1alpha1.AgentRelease
		mustUnmarshal(t, plural, raw, &o)
		return &o
	case "agentskills":
		var o v1alpha1.AgentSkill
		mustUnmarshal(t, plural, raw, &o)
		return &o
	case "agentworkflows":
		var o v1alpha1.AgentWorkflow
		mustUnmarshal(t, plural, raw, &o)
		return &o
	case "mcpartifacts":
		var o v1alpha1.MCPArtifact
		mustUnmarshal(t, plural, raw, &o)
		return &o
	}
	t.Fatalf("unknown plural %q", plural)
	return nil
}

func mustUnmarshal(t *testing.T, plural string, raw []byte, obj interface{}) {
	t.Helper()
	if err := sigsyaml.Unmarshal(raw, obj); err != nil {
		t.Fatalf("%s: unmarshal fixture: %v", plural, err)
	}
}

// TestC4SchemaRoundTrip proves the generated api/v1alpha1 types and the CRD schema agree:
// canonical fixture -> Go type -> YAML is byte-identical, and the canonical fixture passes
// the real shape + CEL validators.
func TestC4SchemaRoundTrip(t *testing.T) {
	for _, plural := range kindPlurals {
		t.Run(plural, func(t *testing.T) {
			files, err := filepath.Glob(filepath.Join(fixturesDir, plural, "ok-*.yaml"))
			if err != nil {
				t.Fatal(err)
			}
			if len(files) == 0 {
				t.Fatalf("no canonical fixtures under %s", filepath.Join(fixturesDir, plural))
			}
			kv := newKindValidator(t, plural)
			for _, f := range files {
				raw := readTestFile(t, f)
				obj := typedObject(t, plural, raw)
				out, err := sigsyaml.Marshal(obj)
				if err != nil {
					t.Fatalf("%s: marshal: %v", f, err)
				}
				if !bytes.Equal(out, raw) {
					t.Errorf("%s: round-trip mismatch\n--- fixture ---\n%s\n--- re-marshaled ---\n%s", f, raw, out)
				}
				if errs := kv.validate(t, decodeObject(t, f), nil); len(errs) > 0 {
					t.Errorf("%s: canonical fixture must pass shape+CEL validation: %v", f, errs)
				}
			}
		})
	}
}

type celCase struct {
	plural   string
	file     string
	oldFile  string   // update case: fixture for oldObj
	accept   bool     // expect the object to pass shape+CEL
	wantErrs []string // required substrings when accept is false
}

var celCases = []celCase{
	// agentdefinitions
	{plural: "agentdefinitions", file: "ok-gateway.yaml", accept: true},
	{plural: "agentdefinitions", file: "ok-full.yaml", accept: true},
	{plural: "agentdefinitions", file: "reject-instructions-none.yaml",
		wantErrs: []string{"exactly one of inline, configMapRef, artifactRef is required"}},
	{plural: "agentdefinitions", file: "reject-instructions-two.yaml",
		wantErrs: []string{"exactly one of inline, configMapRef, artifactRef is required"}},
	{plural: "agentdefinitions", file: "reject-secretref-missing.yaml",
		wantErrs: []string{"apiKeySecretRef is required unless provider is Gateway"}},
	{plural: "agentdefinitions", file: "reject-secret-shape.yaml",
		wantErrs: []string{"parameters must not contain secret-shaped keys (D10)"}},
	{plural: "agentdefinitions", file: "reject-selfref.yaml",
		wantErrs: []string{"an AgentDefinition may not reference itself"}},
	{plural: "agentdefinitions", file: "reject-bad-digest.yaml",
		wantErrs: []string{"spec.instructions.artifactRef.digest", "should match", "^sha256:[a-f0-9]{64}$"}},

	// agentreleases
	{plural: "agentreleases", file: "ok-minimal.yaml", accept: true},
	{plural: "agentreleases", file: "ok-full.yaml", accept: true},
	// C4-GAP(agentrelease-annotation-equality): design-operator.md section 4.2 mandates
	// annotation == spec.artifact.digest; today the mismatched annotation is ACCEPTED.
	{plural: "agentreleases", file: "ok-annotation-mismatch-gap.yaml", accept: true},
	{plural: "agentreleases", file: "reject-digest-format.yaml",
		wantErrs: []string{"spec.artifact.digest is required and must be a sha256 digest"}},
	{plural: "agentreleases", file: "reject-digest-missing.yaml",
		wantErrs: []string{"spec.artifact.digest in body should match", "spec.artifact.digest is required and must be a sha256 digest"}},
	{plural: "agentreleases", file: "reject-values-both.yaml",
		wantErrs: []string{"exactly one of value or secretKeyRef is required (D10)"}},
	{plural: "agentreleases", file: "reject-values-neither.yaml",
		wantErrs: []string{"exactly one of value or secretKeyRef is required (D10)"}},
	{plural: "agentreleases", file: "reject-secret-literal.yaml",
		wantErrs: []string{"secret-shaped keys must use secretKeyRef, not a literal value (D10)"}},
	{plural: "agentreleases", file: "reject-replicas.yaml",
		wantErrs: []string{"spec.runtime.replicas", "should be less than or equal to 99"}},
	{plural: "agentreleases", file: "reject-artifact-immutability.yaml", oldFile: "old-artifact-d1.yaml",
		wantErrs: []string{"spec.artifact is immutable"}},
	{plural: "agentreleases", file: "reject-status-regression.yaml", oldFile: "old-status-rev3.yaml",
		wantErrs: []string{"status.revision and status.appliedFleetRevision are monotonic"}},

	// mcpartifacts
	{plural: "mcpartifacts", file: "ok-image.yaml", accept: true},
	{plural: "mcpartifacts", file: "ok-remote.yaml", accept: true},
	{plural: "mcpartifacts", file: "ok-stdio.yaml", accept: true},
	// The capabilities enum sits on items (controller-gen items: prefix); a bare Enum
	// marker on a slice lands on the array schema and rejects every element.
	{plural: "mcpartifacts", file: "ok-capabilities.yaml", accept: true},
	{plural: "mcpartifacts", file: "reject-capability-value.yaml",
		wantErrs: []string{"spec.capabilities[0] in body should be one of"}},
	{plural: "mcpartifacts", file: "reject-tools-dup-name.yaml",
		wantErrs: []string{"tools[].name must be unique (design-operator.md §4.3)"}},
	{plural: "mcpartifacts", file: "reject-source-none.yaml",
		wantErrs: []string{"exactly one of image, remote, stdio is required"}},
	{plural: "mcpartifacts", file: "reject-source-two.yaml",
		wantErrs: []string{"exactly one of image, remote, stdio is required"}},
	{plural: "mcpartifacts", file: "reject-transport-incompatible.yaml",
		wantErrs: []string{"transport must be compatible with the source"}},
	{plural: "mcpartifacts", file: "reject-remote-http.yaml",
		wantErrs: []string{"spec.source.remote.url", "should match", "^https://"}},
	{plural: "mcpartifacts", file: "reject-image-digest.yaml",
		wantErrs: []string{"spec.source.image.digest", "should match"}},
	{plural: "mcpartifacts", file: "reject-port.yaml",
		wantErrs: []string{"spec.source.image.port", "should be less than or equal to 65535"}},

	// agentskills
	{plural: "agentskills", file: "ok-inline.yaml", accept: true},
	{plural: "agentskills", file: "ok-artifact.yaml", accept: true},
	{plural: "agentskills", file: "reject-source-none.yaml",
		wantErrs: []string{"exactly one of inline, artifact is required"}},
	{plural: "agentskills", file: "reject-source-two.yaml",
		wantErrs: []string{"exactly one of inline, artifact is required"}},
	{plural: "agentskills", file: "reject-path-dotdot.yaml",
		wantErrs: []string{"spec.source.artifact.path", "should match"}},
	{plural: "agentskills", file: "reject-examples-cap.yaml",
		wantErrs: []string{"should have at most 20 items"}},
	{plural: "agentskills", file: "reject-bad-digest.yaml",
		wantErrs: []string{"spec.source.artifact.digest", "should match"}},

	// agentprompts
	{plural: "agentprompts", file: "ok-inline.yaml", accept: true},
	{plural: "agentprompts", file: "ok-artifact.yaml", accept: true},
	{plural: "agentprompts", file: "reject-source-none.yaml",
		wantErrs: []string{"exactly one of inline, artifact is required"}},
	{plural: "agentprompts", file: "reject-source-two.yaml",
		wantErrs: []string{"exactly one of inline, artifact is required"}},
	{plural: "agentprompts", file: "reject-templates-cap.yaml",
		wantErrs: []string{"should have at most 20 items"}},

	// agentpolicies
	{plural: "agentpolicies", file: "ok-cel.yaml", accept: true},
	{plural: "agentpolicies", file: "ok-rego.yaml", accept: true},
	{plural: "agentpolicies", file: "reject-type-mismatch.yaml",
		wantErrs: []string{"type must match payload: cel requires cel and forbids rego; rego requires rego and forbids cel"}},

	// agentfleets
	{plural: "agentfleets", file: "ok-minimal.yaml", accept: true},
	{plural: "agentfleets", file: "reject-override-values-both.yaml",
		wantErrs: []string{"exactly one of value or secretKeyRef is required (D10)"}},
	{plural: "agentfleets", file: "reject-override-values-neither.yaml",
		wantErrs: []string{"exactly one of value or secretKeyRef is required (D10)"}},

	// agentworkflows: the dependsOn rule resolves refs to earlier steps via indexOf.
	{plural: "agentworkflows", file: "ok-minimal.yaml", accept: true},
	{plural: "agentworkflows", file: "ok-inert.yaml", accept: true},
	{plural: "agentworkflows", file: "reject-depends-on-later.yaml",
		wantErrs: []string{"dependsOn must reference earlier steps only (design-operator.md §4.8)"}},
}

func TestC4CELRules(t *testing.T) {
	for _, tc := range celCases {
		t.Run(tc.plural+"/"+tc.file, func(t *testing.T) {
			kv := newKindValidator(t, tc.plural)
			obj := decodeObject(t, fixturePath(tc.plural, tc.file))
			var oldObj map[string]interface{}
			if tc.oldFile != "" {
				oldObj = decodeObject(t, fixturePath(tc.plural, tc.oldFile))
			}
			errs := kv.validate(t, obj, oldObj)
			if tc.accept {
				if len(errs) > 0 {
					t.Errorf("expected accept, got errors: %v", errs)
				}
				return
			}
			if len(errs) == 0 {
				t.Fatalf("expected rejection, got none")
			}
			for _, want := range tc.wantErrs {
				if !errsContain(errs, want) {
					t.Errorf("expected an error containing %q, got: %v", want, errs)
				}
			}
		})
	}
}

type ruleExpectation struct {
	kind    string
	message string // substring that must appear in an x-kubernetes-validations message
}

var ruleExpectations = []ruleExpectation{
	{kind: "AgentDefinition", message: "may not reference itself"},
	{kind: "AgentDefinition", message: "exactly one of inline, configMapRef, artifactRef is required"},
	{kind: "AgentDefinition", message: "apiKeySecretRef is required unless provider is Gateway"},
	{kind: "AgentDefinition", message: "parameters must not contain secret-shaped keys (D10)"},
	{kind: "AgentFleet", message: "exactly one of value or secretKeyRef is required (D10)"},
	{kind: "AgentPolicy", message: "type must match payload"},
	{kind: "AgentPrompt", message: "exactly one of inline, artifact is required"},
	{kind: "AgentRelease", message: "spec.artifact.digest is required and must be a sha256 digest"},
	{kind: "AgentRelease", message: "spec.artifact is immutable"},
	{kind: "AgentRelease", message: "secret-shaped keys must use secretKeyRef, not a literal value (D10)"},
	{kind: "AgentRelease", message: "exactly one of value or secretKeyRef is required (D10)"},
	{kind: "AgentRelease", message: "status.revision and status.appliedFleetRevision are monotonic"},
	{kind: "AgentSkill", message: "exactly one of inline, artifact is required"},
	{kind: "MCPArtifact", message: "transport must be compatible with the source"},
	{kind: "MCPArtifact", message: "exactly one of image, remote, stdio is required"},
	{kind: "MCPArtifact", message: "tools[].name must be unique (design-operator.md §4.3)"},
	{kind: "AgentWorkflow", message: "dependsOn must reference earlier steps only (design-operator.md §4.8)"},
}

type celRule struct {
	rule, message string
}

func collectRules(s *apiextensionsv1.JSONSchemaProps, out *[]celRule) {
	for _, r := range s.XValidations {
		*out = append(*out, celRule{rule: r.Rule, message: r.Message})
	}
	if s.Items != nil && s.Items.Schema != nil {
		collectRules(s.Items.Schema, out)
	}
	if s.AdditionalProperties != nil && s.AdditionalProperties.Schema != nil {
		collectRules(s.AdditionalProperties.Schema, out)
	}
	for i := range s.AllOf {
		collectRules(&s.AllOf[i], out)
	}
	for i := range s.AnyOf {
		collectRules(&s.AnyOf[i], out)
	}
	for i := range s.OneOf {
		collectRules(&s.OneOf[i], out)
	}
	if s.Not != nil {
		collectRules(s.Not, out)
	}
	for k := range s.Properties {
		prop := s.Properties[k]
		collectRules(&prop, out)
	}
}

// knownGap is a doc-mandated rule that cannot live in the CRD today. The tripwire
// in TestC4DocMandatedRulesPresent fails the moment a matching rule appears, so a
// closed gap can never hide: remove the entry and cover the rule in TestC4CELRules.
type knownGap struct {
	gapID    string
	kind     string
	closedBy string // case-insensitive substring in a rule message or body whose appearance closes the gap
	backlog  string
	note     string
}

var knownGaps = []knownGap{
	{
		gapID:    "agentrelease-annotation-equality",
		kind:     "AgentRelease",
		closedBy: "annotation",
		backlog:  "operator validating webhook (design-operator.md §4.2)",
		note:     "metadata.annotations is not exposed to CRD CEL (agentrelease_types.go NOTE), so the doc-mandated annotation == spec.artifact.digest rule lives in the webhook backlog; Gate admission already enforces pin-annotation == spec digest for pinned AgentReleases today (gate digestPinned).",
	},
}

// TestC4DocMandatedRulesPresent checks every doc-mandated CEL rule exists in the CRD
// YAML, and trips the known-gaps map: a gap whose rule appears is closed and must be
// removed from knownGaps (the rule itself is then covered by TestC4CELRules).
func TestC4DocMandatedRulesPresent(t *testing.T) {
	rules := map[string][]celRule{}
	for kind, file := range kindToFile {
		crd := loadV1CRD(t, filepath.Join(crdBasesDir, file))
		var rs []celRule
		for i := range crd.Spec.Versions {
			if crd.Spec.Versions[i].Name == "v1alpha1" {
				collectRules(crd.Spec.Versions[i].Schema.OpenAPIV3Schema, &rs)
			}
		}
		rules[kind] = rs
	}
	for _, exp := range ruleExpectations {
		found := false
		for _, r := range rules[exp.kind] {
			if strings.Contains(r.message, exp.message) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("%s: doc-mandated rule containing %q is missing", exp.kind, exp.message)
		}
	}
	for _, g := range knownGaps {
		for _, r := range rules[g.kind] {
			if strings.Contains(strings.ToLower(r.message), g.closedBy) || strings.Contains(strings.ToLower(r.rule), g.closedBy) {
				t.Errorf("C4-GAP(%s) closed — %s now carries a rule matching %q (message %q); remove it from the known-gaps map. Backlog: %s. Note: %s", g.gapID, g.kind, g.closedBy, r.message, g.backlog, g.note)
			}
		}
	}
}

// TestC4DependsOnCostEnvelope validates the dependsOn rule against the largest
// legal DAG: 30 steps (the cap) each depending on the 20 preceding steps (the
// dependsOn cap) — the maximum input the schema allows, which must still pass
// inside the CEL cost budget.
func TestC4DependsOnCostEnvelope(t *testing.T) {
	const steps, window = 30, 20
	objSteps := make([]interface{}, 0, steps)
	for i := 0; i < steps; i++ {
		lo := i - window
		if lo < 0 {
			lo = 0
		}
		deps := make([]interface{}, 0, i-lo)
		for j := lo; j < i; j++ {
			deps = append(deps, fmt.Sprintf("step-%d", j))
		}
		objSteps = append(objSteps, map[string]interface{}{
			"name":      fmt.Sprintf("step-%d", i),
			"agentRef":  map[string]interface{}{"name": "agent"},
			"dependsOn": deps,
		})
	}
	kv := newKindValidator(t, "agentworkflows")
	obj := map[string]interface{}{
		"apiVersion": "agents.weftplane.io/v1alpha1",
		"kind":       "AgentWorkflow",
		"metadata":   map[string]interface{}{"name": "cost-envelope", "namespace": "ai-agents"},
		"spec":       map[string]interface{}{"steps": objSteps},
	}
	if errs := kv.validate(t, obj, nil); len(errs) > 0 {
		t.Fatalf("largest legal DAG (30 steps, 20-dep windows) must pass within the CEL cost budget: %v", errs)
	}
}
