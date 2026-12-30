# weftplane-operator

[![CI](https://github.com/weftplane/weftplane-operator/actions/workflows/ci.yml/badge.svg)](https://github.com/weftplane/weftplane-operator/actions/workflows/ci.yml)
[![Release](https://github.com/weftplane/weftplane-operator/actions/workflows/release.yml/badge.svg)](https://github.com/weftplane/weftplane-operator/actions/workflows/release.yml)
[![License](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](LICENSE)
[![Go](https://img.shields.io/badge/go-1.27-00ADD8.svg)](go.mod)
[![Helm chart](https://img.shields.io/badge/helm%20chart-1.0.5-0F1689.svg)](chart/README.md)

Kubernetes operator for Weftplane: it owns the `agents.weftplane.io/v1alpha1` CRD set and reconciles declarative agent releases into kagent or plain-Kubernetes runtime resources. One Helm chart installs the CRDs, controllers, opt-in admission webhook, and runtime adapters — a complete standalone product for single-cluster use and the schema/reconciliation core of the wider platform.

Part of the Weftplane platform.

## What it does

- **9-kind CRD set** (`AgentRelease`, `AgentDefinition`, `MCPArtifact`, `AgentSkill`, `AgentPrompt`, `AgentPolicy`, `AgentFleet`, `AgentWorkflow`, `SandboxRun`) with structural schemas, CEL validation, and digest-pinned artifact references. `AgentPolicy` and `AgentFleet` are schema-only here (reconciled by Gate and Fleet); `AgentWorkflow` is specified but not implemented.
- **Controllers** for `AgentRelease`, `AgentDefinition`, `AgentSkill`, `AgentPrompt`, `MCPArtifact`, and the opt-in `SandboxRun` controller. Rendered children are applied with server-side apply, tracked with the `agents.weftplane.io/cleanup` finalizer and ordered drain, reported through conditions, and recorded with a deterministic digest-set annotation (`AgentRelease`). `SandboxRun` is a namespaced CRD; its opt-in controller runs cluster-scoped (it creates and deletes `wp-sbx-*` namespaces), enforces a wall-clock TTL under a teardown finalizer, and sweeps orphaned sandbox namespaces.
- **Runtime adapters**, selected per release via `spec.runtime.adapter`:
  - `kagent` — renders kagent `Agent`, `AgentTemplate`, `ModelConfig`, and `RemoteMCPServer` CRs plus a prompt `ConfigMap`. Gateway model profiles render as an OpenAI `ModelConfig` pointed at the configured Gateway, authenticated by the release's lease Secret.
  - `custom-agent` — renders a plain `Deployment` + `Service` + `ConfigMap` (one set per unit, including sub-agents) with the published `bundle-puller` init container pulling bundle layers by digest. Gateway model profiles mount the release's lease Secret read-only at `/var/run/wfp/lease` and set `WFP_GATEWAY_TOKEN_FILE`.
- **Gateway lease refresh** (opt-in, `gatewayLease.enabled`): the operator refreshes per-release `wp-gw-lease-<release>` tokens over the Gateway's internal mTLS surface every 10 minutes, marking them `weftplane.io/runtime-maintained: "true"` and excluding them from the rendered digest-set. Failures surface `LeaseRefreshFailed` without blocking child reconciliation. The agent-runtime reads the mounted token and serves turns through Gateway `/v1/infer`; non-Gateway providers fail closed. SandboxRun agents additionally implement the stateless `eval/invoke` JSON-RPC method and propagate an optional validated `weftplane.release.digest` annotation as `WP_RELEASE_DIGEST` and a pod-template annotation.
- **Validating admission webhook** (opt-in) for cross-resource and referential checks, covering both bare resources and `/status` subresource updates, plus a policy-gated render path (`policy.source: gate`) that requires `PolicyCompliant=True` before rendering; an explicit `PolicyCompliant=False` blocks regardless.
- **Operations**: Prometheus metrics for render duration and sandbox teardown/orphan sweeps, a pre-upgrade CRD schema-diff gate (`crdUpgrade.enabled`), and optional namespace-scoped watch mode.

## Documentation

| Document | Contents |
|---|---|
| [`docs/design-operator.md`](docs/design-operator.md) | Design: CRDs (§4), controllers (§3), adapters (§5), webhooks (§3.4), security (§7) |
| [`chart/README.md`](chart/README.md) | Helm values, adapters, webhook, gateway lease, sandbox, and network policy |
| [`CHANGELOG.md`](CHANGELOG.md) | Release history and current changes |
| [`SECURITY.md`](SECURITY.md) | Vulnerability reporting and security scope |

## Install

```sh
helm install weftplane-operator oci://ghcr.io/weftplane/weftplane-operator --version 1.0.5 --namespace weftplane-system --create-namespace
```

See the [chart README](chart/README.md) for values and adapter configuration. Enabling `gatewayLease.enabled` requires externally provisioned operator SPIFFE identity (`sa/operator`) and Gateway internal CA Secrets (mounted read-only); the chart grants only write-only lease-Secret RBAC and never reads lease tokens back. On post-DNAT CNIs (Calico/Canal), pin `networkPolicy.allowEgressCIDR` to the node/pod destination IPs — not just the apiserver Service VIP — so the default `networkPolicy.apiserverPodPorts: [6443]` egress rule matches.

## Development

```sh
make build   # build the manager binary
make test    # go test ./... -race -cover
make run     # run the manager locally
```

`go build ./... && go vet ./... && go test ./...` must pass before pushing (enforced by CI). CI also runs the envtest integration suite (`make test-envtest`) and DCO/Conventional Commits checks.

## License

Apache-2.0 — see [LICENSE](LICENSE).
