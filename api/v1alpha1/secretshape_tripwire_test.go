package v1alpha1

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestSecretShapeMarkerInSync tripwires drift between the published
// SecretShapePredicate constant and the regex literal inside the kubebuilder
// markers (markers cannot reference Go constants). Covers the files that carry
// the marker: agentfleet_types.go deliberately does not (its nested-values rule
// was dropped for CEL cost budget, deviation 13 — the §3.4 webhook covers it).
func TestSecretShapeMarkerInSync(t *testing.T) {
	for _, f := range []string{"agentdefinition_types.go", "agentrelease_types.go"} {
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		if !strings.Contains(string(src), SecretShapePredicate) {
			t.Errorf("%s: secret-shape marker literal drifted from SecretShapePredicate (common.go); keep the marker in sync with the constant", f)
		}
	}
}

// TestMarkerLinesHaveNoTypographicQuotes guards the gofmt hazard class:
// gofmt rewrites an adjacent pair of single quotes in doc comments to U+201D
// (verified across go1.24–1.27, darwin and linux), silently corrupting the CEL
// rule inside a kubebuilder marker. An empty single-quoted CEL string in a
// marker is banned outright — it is the trigger; restructure the CEL (see
// agentrelease_types.go transition rules) instead of planting a time bomb.
func TestMarkerLinesHaveNoTypographicQuotes(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatalf("glob: %v", err)
	}
	for _, f := range files {
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		for i, line := range strings.Split(string(src), "\n") {
			trimmed := strings.TrimSpace(line)
			if !strings.HasPrefix(trimmed, "// +kubebuilder:") {
				continue
			}
			for _, r := range "‘’“”" {
				if strings.ContainsRune(line, r) {
					t.Errorf("%s:%d: kubebuilder marker contains %U — gofmt quote normalization corrupts markers; rewrite without it", f, i+1, r)
				}
			}
			if strings.Contains(line, "''") {
				t.Errorf("%s:%d: kubebuilder marker contains an adjacent '' pair — gofmt rewrites it to U+201D on the next format pass; restructure the CEL to avoid an empty-string literal", f, i+1)
			}
		}
	}
}
