# weftplane-operator

Schema and reconciliation core of the Weftplane platform: the `agents.weftplane.io/v1alpha1` CRD set, the controllers that reconcile them into runtime resources, and the runtime-adapter seam that keeps kagent replaceable.

Part of the Weftplane platform.

## What it does

- **9-kind CRD set** (`AgentRelease`, `AgentDefinition`, `MCPArtifact`, `AgentSkill`, `AgentPrompt`, `AgentPolicy`, `AgentFleet`, `AgentWorkflow`, `SandboxRun`) with structural schemas, CEL validation, and digest-pinned artifact references.
- **Controllers** that reconcile releases and MCP artifacts into runtime resources via server-side apply, with finalizer-based drain, condition-based status, and digest-set verification of rendered output.
- **Runtime adapters**: `kagent` (renders kagent `Agent`/`ModelConfig`/`RemoteMCPServer`) and `custom-agent` (plain `Deployment` + `Service` + `ConfigMap`), selected per release via `spec.runtime.adapter`.
- **Validating admission webhook** (opt-in) for referential checks, plus a policy-gated render path that waits on `PolicyCompliant` when the platform Gate is installed.

## Documentation

| Document | Contents |
|---|---|
| [`docs/design-operator.md`](docs/design-operator.md) | Design: CRDs (§4), controllers (§3), adapters (§5), webhooks (§3.4) |

## Install

```sh
helm install weftplane-operator oci://ghcr.io/weftplane/weftplane-operator --version 1.0.1 --namespace weftplane-system --create-namespace
```

See the [chart README](chart/README.md) for values and adapter configuration.

## Development

```sh
make build   # build the manager binary
make test    # go test ./... -race
make run     # run the manager locally
```

`go build ./... && go vet ./... && go test ./...` must pass before pushing (enforced by CI).

## License

Apache-2.0 — see [LICENSE](LICENSE).
