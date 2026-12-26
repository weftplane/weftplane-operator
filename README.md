# weftplane-operator

Schema and reconciliation core of the Weftplane platform: the `agents.weftplane.io/v1alpha1` CRD set, the controllers that reconcile them into runtime resources, and the runtime-adapter seam that keeps kagent replaceable.

Part of the Weftplane platform.

## What it does

- **9-kind CRD set** (`AgentRelease`, `AgentDefinition`, `MCPArtifact`, `AgentSkill`, `AgentPrompt`, `AgentPolicy`, `AgentFleet`, `AgentWorkflow`, `SandboxRun`) with structural schemas, CEL validation, and digest-pinned artifact references. `AgentPolicy` and `AgentFleet` are schema-only here (reconciled by Gate and Fleet); `AgentWorkflow` is specified but not implemented.
- **Controllers** for `AgentRelease`, `AgentDefinition`, `AgentSkill`, `AgentPrompt`, `MCPArtifact`, and the opt-in `SandboxRun` controller. Rendered children are applied with server-side apply, tracked with the `agents.weftplane.io/cleanup` finalizer and ordered drain, reported through conditions, and recorded with a deterministic digest-set annotation (`AgentRelease`). `SandboxRun` is cluster-scoped only, provisions and deletes `wp-sbx-*` namespaces, and enforces a wall-clock TTL under a teardown finalizer.
- **Runtime adapters**, selected per release via `spec.runtime.adapter`:
  - `kagent` — renders kagent `Agent`, `AgentTemplate`, `ModelConfig`, and `RemoteMCPServer` CRs plus a prompt `ConfigMap`.
  - `custom-agent` — renders a plain `Deployment` + `Service` + `ConfigMap` (one set per unit, including sub-agents) with the published `bundle-puller` init container pulling bundle layers by digest.
- **Validating admission webhook** (opt-in) for cross-resource and referential checks, plus a policy-gated render path (`policy.source: gate`) that requires `PolicyCompliant=True` before rendering; an explicit `PolicyCompliant=False` blocks regardless.
- **Operations**: Prometheus metrics for render duration and sandbox teardown/orphan sweeps, a pre-upgrade CRD schema-diff gate (`crdUpgrade.enabled`), and optional namespace-scoped watch mode.

## Documentation

| Document | Contents |
|---|---|
| [`docs/design-operator.md`](docs/design-operator.md) | Design: CRDs (§4), controllers (§3), adapters (§5), webhooks (§3.4) |

## Install

```sh
helm install weftplane-operator oci://ghcr.io/weftplane/weftplane-operator --version 1.0.4 --namespace weftplane-system --create-namespace
```

See the [chart README](chart/README.md) for values and adapter configuration. On post-DNAT CNIs (Calico/Canal), pin `networkPolicy.allowEgressCIDR` to the node/pod destination IPs — not just the apiserver Service VIP — so the default `networkPolicy.apiserverPodPorts: [6443]` egress rule matches.

## Development

```sh
make build   # build the manager binary
make test    # go test ./... -race -cover
make run     # run the manager locally
```

`go build ./... && go vet ./... && go test ./...` must pass before pushing (enforced by CI). CI also runs the envtest integration suite (`make test-envtest`) and DCO/Conventional Commits checks.

## License

Apache-2.0 — see [LICENSE](LICENSE).
