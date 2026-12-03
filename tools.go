//go:build tools

package tools

// Pins codegen tooling in go.mod; excluded from normal builds by the build tag.
import (
	_ "sigs.k8s.io/controller-tools/cmd/controller-gen"
)
