package main

import (
	"reflect"
	"strings"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
)

// schemaWith builds an object schema from dot-paths: schemaWith("spec.a:string",
// "spec.b:integer", "spec.list[]:string"). ":int-or-string" sets XIntOrString;
// a trailing "[]" sets an array of that scalar type.
func schemaWith(paths ...string) *apiextensionsv1.JSONSchemaProps {
	root := &apiextensionsv1.JSONSchemaProps{Type: "object"}
	for _, p := range paths {
		bits := strings.SplitN(p, ":", 2)
		setSchema(root, strings.Split(bits[0], "."), strings.TrimSpace(bits[1]))
	}
	return root
}

func setSchema(s *apiextensionsv1.JSONSchemaProps, parts []string, typ string) {
	part := parts[0]
	array := false
	if end := len(part) - 2; end > 0 && part[end:] == "[]" {
		array = true
		part = part[:end]
	}
	if s.Properties == nil {
		s.Properties = map[string]apiextensionsv1.JSONSchemaProps{}
	}
	child, ok := s.Properties[part]
	if !ok {
		child = apiextensionsv1.JSONSchemaProps{}
	}
	if len(parts) == 1 {
		if array {
			child.Type = "array"
			item := apiextensionsv1.JSONSchemaProps{}
			if typ == "int-or-string" {
				item.XIntOrString = true
			} else {
				item.Type = typ
			}
			child.Items = &apiextensionsv1.JSONSchemaPropsOrArray{Schema: &item}
		} else if typ == "int-or-string" {
			child.Type = ""
			child.XIntOrString = true
		} else {
			child.Type = typ
		}
	} else if !array {
		setSchema(&child, parts[1:], typ)
	}
	s.Properties[part] = child
}

func crdSpec(versions map[string]*apiextensionsv1.JSONSchemaProps) *apiextensionsv1.CustomResourceDefinitionSpec {
	spec := &apiextensionsv1.CustomResourceDefinitionSpec{}
	for name, sch := range versions {
		spec.Versions = append(spec.Versions, apiextensionsv1.CustomResourceDefinitionVersion{
			Name:    name,
			Served:  true,
			Storage: true,
			Schema:  &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: sch},
		})
	}
	return spec
}

func TestDiffSchemaRemovedField(t *testing.T) {
	live := schemaWith("spec.adapter:string", "spec.name:string")
	new := schemaWith("spec.name:string")
	probs := diffSchema("agents.weftplane.io/x", "v1alpha1", live, new)
	want := []problem{{crd: "agents.weftplane.io/x", version: "v1alpha1", kind: "REMOVED", path: "spec.adapter"}}
	if !reflect.DeepEqual(probs, want) {
		t.Fatalf("got %+v, want %+v", probs, want)
	}
}

func TestDiffSchemaRetypedField(t *testing.T) {
	live := schemaWith("spec.digest:string")
	new := schemaWith("spec.digest:integer")
	probs := diffSchema("x", "v1alpha1", live, new)
	if len(probs) != 1 || probs[0].kind != "RETYPED" || probs[0].detail != "string -> integer" {
		t.Fatalf("unexpected: %+v", probs)
	}
}

func TestDiffSchemaIntOrStringNarrowing(t *testing.T) {
	live := schemaWith("spec.port:int-or-string")
	new := schemaWith("spec.port:string")
	probs := diffSchema("x", "v1alpha1", live, new)
	if len(probs) != 1 || probs[0].detail != "int-or-string -> string" {
		t.Fatalf("unexpected: %+v", probs)
	}
}

func TestDiffSchemaAdditiveIsSafe(t *testing.T) {
	live := schemaWith("spec.name:string", "spec.items[]:string")
	new := schemaWith("spec.name:string", "spec.items[]:string", "spec.extra:boolean", "spec.sub.deep:string")
	if probs := diffSchema("x", "v1alpha1", live, new); len(probs) != 0 {
		t.Fatalf("additions must be safe, got %+v", probs)
	}
}

func TestDiffSchemaArrayItemRetype(t *testing.T) {
	live := schemaWith("spec.hosts[]:string")
	new := schemaWith("spec.hosts[]:integer")
	probs := diffSchema("x", "v1alpha1", live, new)
	if len(probs) != 1 || probs[0].path != "spec.hosts[]" {
		t.Fatalf("unexpected: %+v", probs)
	}
}

func TestDiffSchemaIdentical(t *testing.T) {
	live := schemaWith("spec.name:string", "status.conditions[]:object")
	if probs := diffSchema("x", "v1alpha1", live, live); len(probs) != 0 {
		t.Fatalf("identical schemas must be safe, got %+v", probs)
	}
}

func TestDiffCRDSpecVersionRemoved(t *testing.T) {
	live := crdSpec(map[string]*apiextensionsv1.JSONSchemaProps{
		"v1alpha1": schemaWith("spec.name:string"),
		"v1alpha2": schemaWith("spec.name:string"),
	})
	new := crdSpec(map[string]*apiextensionsv1.JSONSchemaProps{"v1alpha1": schemaWith("spec.name:string")})
	probs := diffCRDSpec("agents.weftplane.io/x", live, new)
	if len(probs) != 1 || probs[0].kind != "REMOVED" || probs[0].version != "v1alpha2" {
		t.Fatalf("unexpected: %+v", probs)
	}
}

func TestDiffCRDSpecUnservedNewVersionIsRemoval(t *testing.T) {
	live := crdSpec(map[string]*apiextensionsv1.JSONSchemaProps{"v1alpha1": schemaWith("spec.name:string")})
	spec := crdSpec(map[string]*apiextensionsv1.JSONSchemaProps{"v1alpha1": schemaWith("spec.name:string")})
	spec.Versions[0].Served = false
	if probs := diffCRDSpec("agents.weftplane.io/x", live, spec); len(probs) != 1 {
		t.Fatalf("de-serving a live version is a removal, got %+v", probs)
	}
}
