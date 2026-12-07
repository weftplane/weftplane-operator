# weftplane-operator — Changelog

Kubernetes operator: 9-kind CRD set, kagent adapter, admission webhook.

## v1.0.1 (2026-12-05)

Re-cut from the consolidated post-GA main; republishes the component's
image and chart from current source.

- Adds the `SandboxRun` CRD (`agents.weftplane.io_sandboxruns.yaml`) —
  the chart now ships a 9-kind CRD set (§4.12 of the design).

Install: `helm pull oci://ghcr.io/weftplane/weftplane-operator --version
1.0.1` (image tag `v1.0.1`).

## v1.0.0

## Added

- 8-kind `agents.weftplane.io` v1alpha1 CRD set with server-side
  validation hardening (capabilities enums, unique tools, dependsOn
  ordering).
- Controllers for AgentRelease (C1 pin backstop), definitions, skills,
  prompts, and MCP artifacts, plus a runtime-shape guard with named
  render-refusal reasons.
- kagent adapter: AgentTemplate rendering, kagent WorkerPool + BYO
  Harness, observe/status-watch legs, provider Gateway blocks mapped to
  the chart gateway endpoint, and the A2A v0.3.0 agent-runtime image
  skeleton.
- C2 validating admission webhook for all six agent kinds.
- Digest-pinned bundle resolver for bundle-consuming adapters.
- Namespaced watch mode with per-namespace RBAC.
- Pre-upgrade CRD schema-diff gate (§9.5) and a nightly kagent CRD-diff
  drift workflow with issue signaling.
- Gate decision-id mirrored into release status with contract tests.
- Multi-arch (amd64/arm64) release images for the operator and
  agent-runtime; envtest integration suite against a real apiserver.

## Fixed

- AgentDefinition and MCPArtifact are gated on PolicyCompliant before
  reconciling.
- Fleet-revision monotonicity is enforced on release status; oversized
  decision-id annotations are skipped, never clamped.
- Sub-definition prompts and required descriptions render correctly;
  provider blocks are typed and fail closed.
- Registry host allowlist and redacted condition messages for bundles;
  serviceaccounts can resolve the webhook SA.
