# weftplane-operator chart

Helm chart for the Weftplane Operator: the `agents.weftplane.io` CRDs, the controllers, the validating webhook (opt-in), and the runtime-adapter toggles. See the [repo README](../README.md) and [`docs/design-operator.md`](../docs/design-operator.md).

## Install

```sh
helm install weftplane-operator oci://ghcr.io/weftplane/weftplane-operator --namespace weftplane-system --create-namespace
```

## Values

See [`values.yaml`](values.yaml). Key knobs:

- `adapters.kagent.enabled` / `adapters.customAgent.enabled` — runtime adapters. The kagent adapter renders a default WorkerPool + Harness that releases point at; the custom-agent adapter requires both its images digest-pinned.
- `webhook.enabled` — validating admission webhook (`failurePolicy: Fail`). Disabled installs run CEL-only schema validation plus the reconcile backstops; full platform installs should enable it.
- `policy.source` — `gate` requires `PolicyCompliant=True` before rendering; `none` for standalone installs.
- `registry.allowedHosts` / `registry.caSecret` — bundle-pull host allowlist (any other host fails closed) and TLS trust for private registries.
- `watchNamespaces` — namespace-scoped install with per-namespace RBAC; empty runs cluster-scoped.
- `image.repository`, `replicaCount`, `resources`, `healthProbe.bindAddress`.
