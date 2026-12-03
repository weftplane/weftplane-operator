// Package v1alpha1 contains API Schema definitions for the agents.weftplane.io v1alpha1 API group.
// +kubebuilder:object:generate=true
// +groupName=agents.weftplane.io
package v1alpha1

import (
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/scheme"
)

var (
	// GroupVersion identifies the agents.weftplane.io v1alpha1 API group (contract C4).
	GroupVersion = schema.GroupVersion{Group: "agents.weftplane.io", Version: "v1alpha1"}

	// SchemeBuilder registers this group's types with a runtime scheme.
	SchemeBuilder = &scheme.Builder{GroupVersion: GroupVersion}

	// AddToScheme adds all v1alpha1 types to a runtime scheme.
	AddToScheme = SchemeBuilder.AddToScheme
)
