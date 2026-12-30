package controller

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	agentsv1alpha1 "github.com/weftplane/weftplane-operator/api/v1alpha1"
	"k8s.io/apimachinery/pkg/api/resource"
)

// Sandbox runtime constants (design-studio.md §5.1/§5.6/§5.7). The CRD-level
// shape lives in api/v1alpha1; these are the controller's derived-name and
// bound constants, mirrored from the studio composer.
const (
	// SandboxCRNamespace is where SandboxRun objects file (§5.1); the
	// sandbox namespace is created by the controller.
	SandboxCRNamespace = "weftplane-system"

	// SandboxCRPrefix derives the CR name sbx-<runId> from the runId.
	SandboxCRPrefix = "sbx-"

	// SandboxNamespacePrefix derives wp-sbx-<runId> (§5.2).
	SandboxNamespacePrefix = "wp-sbx-"

	// SandboxLabel keys the sandbox namespace carries (§5.7): the orphan
	// sweep keys on the first; Lens queries and cost attribution on the
	// others.
	SandboxLabelSandbox   = "weftplane.io/sandbox"
	SandboxLabelWorkspace = "weftplane.io/workspace"
	SandboxLabelRunID     = "weftplane.io/run-id"

	// Egress profile values (§5.3): gateway always; lens-ingest only when
	// telemetry.ingest. No other profile exists.
	SandboxEgressGateway     = "gateway"
	SandboxEgressGatewayLens = "gateway+lens"

	// SandboxMaxDefinitionBytes is the hard inline limit (§5.1); larger
	// definitions are refused, never truncated.
	SandboxMaxDefinitionBytes = 256 << 10

	// SandboxMaxTTL is the hard ceiling (§5.6: default 2h, max 8h).
	SandboxMaxTTL = 8 * time.Hour

	// SandboxIngestSecretSuffix derives the operator-injected ingest Secret
	// name wp-sbx-<runId>-ingest (§5.3), present only when
	// spec.telemetry.ingest.
	SandboxIngestSecretSuffix = "-ingest"

	// SandboxLeaseMountPath is the §7.5 lease mount the agent runtime reads.
	SandboxLeaseMountPath = "/var/run/wfp/lease"

	// SandboxLeaseTokenKey is the lease Secret data key copied into the
	// sandbox namespace.
	SandboxLeaseTokenKey = "token"

	// SandboxLeaseFileEnv names the env var pointing the runtime at the
	// lease file; SandboxRunIDEnv stamps §4.6's weftplane.sandbox.run_id
	// identity on emitted telemetry; SandboxReleaseDigestEnv carries the
	// optional release revision content hash for telemetry stamping.
	SandboxLeaseFileEnv     = "WP_LEASE_FILE"
	SandboxRunIDEnv         = "WP_SANDBOX_RUN_ID"
	SandboxReleaseDigestEnv = "WP_RELEASE_DIGEST"
)

// runIDShape is the RFC 1123 DNS-label bound: the runId becomes wp-sbx-<runId>
// and sbx-<runId>, and derived names must stay DNS-label clean (studio
// composer bounds them to the 63-char label length).
var runIDShape = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

// releaseDigestShape is the optional C9 release digest annotation carrier.
var releaseDigestShape = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)

// sandboxRunID extracts the runId from the CR name (sbx-<runId>).
func sandboxRunID(crName string) (string, error) {
	runID, ok := strings.CutPrefix(crName, SandboxCRPrefix)
	if !ok || !validRunID(runID) {
		return "", fmt.Errorf("CR name %q is not sbx-<runId>", crName)
	}
	return runID, nil
}

func validRunID(runID string) bool {
	// "wp-sbx-" (7) is the longest derived prefix, so the runId must leave
	// room for it inside the 63-char DNS-label bound.
	return runID != "" && len(runID) <= 63-len(SandboxNamespacePrefix) && runIDShape.MatchString(runID)
}

// sandboxNamespaceName is the ephemeral namespace for the run (§5.2).
func sandboxNamespaceName(runID string) string {
	return SandboxNamespacePrefix + runID
}

// sandboxIngestSecretName is the run-scoped Lens ingest Secret (§5.3).
func sandboxIngestSecretName(runID string) string {
	return SandboxNamespacePrefix + runID + SandboxIngestSecretSuffix
}

// Sandbox validation refusals — fail-closed backstops run on EVERY reconcile
// before any write (the C1 pattern: the schema admits broadly, the controller
// refuses narrowly). The reason constants double as condition reasons and
// event reasons for exact greppability (§4.11).
const (
	ReasonSandboxDefinitionInvalid = "DefinitionInvalid"
	ReasonSandboxInvalidTTL        = "InvalidTTL"
	ReasonSandboxInvalidResources  = "InvalidResources"
	ReasonSandboxLeasePending      = "LeasePending"
	ReasonSandboxAgentProgressing  = "AgentProgressing"
	ReasonSandboxAgentAvailable    = "AgentAvailable"
	ReasonSandboxTeardownPending   = "TeardownPending"
	ReasonSandboxTeardownStuck     = "TeardownStuck"
	ReasonSandboxExpired           = "Expired"
)

// canonicalSandboxDefinition renders the canonical JSON form the definition
// digest is taken over — the studio composer's canonicalization
// (internal/composition/canon.go): object keys sorted, compact, number
// spelling preserved (json.Number), no HTML escaping. The pin hashes the
// canonical form rather than the served bytes so client/apiserver key
// reordering (not content) cannot false-refuse; an honest studio write is
// already canonical, making this a no-op there.
func canonicalSandboxDefinition(def []byte) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(def))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("spec.definition is not valid JSON: %w", err)
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, fmt.Errorf("spec.definition canonicalization: %w", err)
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// validateSandboxSpec mirrors the studio composer's invariants
// (internal/sandbox/compose.go) as controller-side backstops: digest shape
// and match (over the canonical JSON form), 256 KiB inline bound,
// well-formedness, TTL range, positive resources, lease presence. Returns
// the reason constant for the refusal.
func validateSandboxSpec(cr *agentsv1alpha1.SandboxRun) (string, error) {
	if _, err := sandboxRunID(cr.Name); err != nil {
		return ReasonSandboxDefinitionInvalid, err
	}
	if cr.Spec.Workspace == "" {
		return ReasonSandboxDefinitionInvalid, fmt.Errorf("spec.workspace is required")
	}
	if !runIDShape.MatchString(cr.Spec.Workspace) {
		return ReasonSandboxDefinitionInvalid, fmt.Errorf("spec.workspace %q is not a valid label value", cr.Spec.Workspace)
	}
	if cr.Spec.GatewayLease.SecretName == "" {
		return ReasonSandboxLeasePending, fmt.Errorf("spec.gatewayLease.secretName is required")
	}
	if cr.Annotations[agentsv1alpha1.AnnSandbox] != "true" {
		return ReasonSandboxDefinitionInvalid, fmt.Errorf("annotation %s must be \"true\"", agentsv1alpha1.AnnSandbox)
	}
	if digest, ok := cr.Annotations[agentsv1alpha1.AnnReleaseDigest]; ok && !releaseDigestShape.MatchString(digest) {
		return ReasonSandboxDefinitionInvalid, fmt.Errorf("annotation %s must match ^sha256:[a-f0-9]{64}$", agentsv1alpha1.AnnReleaseDigest)
	}
	def, err := canonicalSandboxDefinition(cr.Spec.Definition.Raw)
	if err != nil {
		return ReasonSandboxDefinitionInvalid, err
	}
	if len(def) == 0 {
		return ReasonSandboxDefinitionInvalid, fmt.Errorf("spec.definition is empty")
	}
	if len(def) > SandboxMaxDefinitionBytes {
		return ReasonSandboxDefinitionInvalid, fmt.Errorf("spec.definition is %d bytes, over the %d byte limit", len(def), SandboxMaxDefinitionBytes)
	}
	sum := sha256.Sum256(def)
	if "sha256:"+hex.EncodeToString(sum[:]) != cr.Spec.DefinitionDigest {
		return "DigestMismatch", fmt.Errorf("spec.definition does not hash to spec.definitionDigest")
	}
	ttl, err := time.ParseDuration(cr.Spec.TTL)
	if err != nil {
		return ReasonSandboxInvalidTTL, fmt.Errorf("spec.ttl %q: %w", cr.Spec.TTL, err)
	}
	if ttl <= 0 || ttl > SandboxMaxTTL {
		return ReasonSandboxInvalidTTL, fmt.Errorf("spec.ttl %q is outside (0, 8h]", cr.Spec.TTL)
	}
	if _, err := resource.ParseQuantity(cr.Spec.Resources.CPU); err != nil {
		return ReasonSandboxInvalidResources, fmt.Errorf("spec.resources.cpu %q: %w", cr.Spec.Resources.CPU, err)
	}
	if _, err := resource.ParseQuantity(cr.Spec.Resources.Memory); err != nil {
		return ReasonSandboxInvalidResources, fmt.Errorf("spec.resources.memory %q: %w", cr.Spec.Resources.Memory, err)
	}
	if cr.Spec.Resources.Pods <= 0 {
		return ReasonSandboxInvalidResources, fmt.Errorf("spec.resources.pods must be positive")
	}
	switch cr.Spec.EgressProfile {
	case SandboxEgressGateway:
		if cr.Spec.Telemetry.Ingest {
			return ReasonSandboxDefinitionInvalid, fmt.Errorf("egressProfile gateway forbids telemetry.ingest")
		}
	case SandboxEgressGatewayLens:
		if !cr.Spec.Telemetry.Ingest {
			return ReasonSandboxDefinitionInvalid, fmt.Errorf("egressProfile gateway+lens requires telemetry.ingest")
		}
	default:
		return ReasonSandboxDefinitionInvalid, fmt.Errorf("egressProfile %q is not an allowed profile", cr.Spec.EgressProfile)
	}
	if err := validateSandboxDefinition(def); err != nil {
		return ReasonSandboxDefinitionInvalid, err
	}
	return "", nil
}
