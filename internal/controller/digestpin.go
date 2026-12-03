package controller

import (
	"fmt"
	"regexp"

	agentsv1alpha1 "github.com/weftplane/weftplane-operator/api/v1alpha1"
	reconcilekit "github.com/weftplane/weftplane-operator/internal/reconcile"
)

var digestRE = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)

// digestPin evaluates the §4.0 digest-annotation convention at reconcile time
// (defense in depth with the C2 webhook, per the frozen-schema notes):
//   - expected != "": the annotation is required AND must equal the spec
//     digest (artifact-pinned sources: AgentRelease, artifact skills/prompts,
//     image MCPArtifacts).
//   - expected == "": the annotation is required and format-checked only
//     (embodied/remote sources: inline skills/prompts, remote MCPArtifacts —
//     C2a). Callers that exempt a source (e.g. stdio MCP) skip this entirely.
func digestPin(annotations map[string]string, expected string) (reason, msg string, ok bool) {
	v, present := annotations[agentsv1alpha1.AnnDigest]
	if !present {
		return reconcilekit.ReasonDigestUnpinned,
			fmt.Sprintf("annotation %s is required (§4.0)", agentsv1alpha1.AnnDigest), false
	}
	if !digestRE.MatchString(v) {
		return reconcilekit.ReasonDigestUnpinned,
			fmt.Sprintf("annotation %s must be sha256:<64 hex>, got %q", agentsv1alpha1.AnnDigest, v), false
	}
	if expected != "" && v != expected {
		return reconcilekit.ReasonDigestMismatch,
			fmt.Sprintf("%s annotation does not equal the spec digest", agentsv1alpha1.AnnDigest), false
	}
	return "", "", true
}
