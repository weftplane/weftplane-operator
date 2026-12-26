# weftplane-operator chart

Helm chart for the Weftplane Operator: the `agents.weftplane.io` CRDs (9 kinds, including `SandboxRun` — see `crds/`), the controllers, the validating webhook (opt-in), and the runtime-adapter toggles. See the [repo README](../README.md) and [`docs/design-operator.md`](../docs/design-operator.md).

## Install

```sh
helm install weftplane-operator oci://ghcr.io/weftplane/weftplane-operator --version 1.0.4 --namespace weftplane-system --create-namespace
```

## Values

See [`values.yaml`](values.yaml). Key knobs:

- `adapters.kagent.enabled` / `adapters.customAgent.enabled` — runtime adapters. **Both default to `false`: a fresh install renders no adapter, so every release fails `AdapterMissing` until an adapter is enabled.** Enabling custom-agent requires both its images digest-pinned (`name@sha256:<64 hex>` — the operator fail-fasts at startup otherwise). Enabling the kagent adapter requires: `adapters.customAgent.runtimeImage` digest-pinned (the default Harness `workload.image` shares that one runtime pin), `adapters.kagent.harness.workloadCommand` a non-empty list, and `adapters.kagent.harness.snapshotLocation` a non-empty location without whitespace — each is a chart-render-time refusal otherwise.
- `sandbox.enabled` — the SandboxRun controller. **Fail-fast pairing (chart-render-time):** `sandbox.enabled: true` requires `watchNamespaces` to be empty (cluster-scoped mode — the sandbox controller creates and deletes `wp-sbx-*` namespaces) and requires `adapters.customAgent.runtimeImage` to be digest-pinned **even when the custom-agent adapter itself is disabled** (the sandbox agent shares that ONE runtime pin). `sandbox.gatewayEndpoint` empty fail-closes every sandbox at provision.
- `webhook.enabled` — validating admission webhook. Disabled installs run CEL-only schema validation plus the reconcile backstops; full platform installs should enable it. Since chart 1.0.2 the `ValidatingWebhookConfiguration` ships as a regular chart resource — one webhook per served path (`/validate-agents-weftplane-io-v1alpha1-<kind>` for the 8 served kinds: 6 validated kinds plus pass-through `AgentPolicy` and `AgentFleet`; `SandboxRun` has no admission path) — so `helm install` alone yields working admission, no post-install steps. The serving cert/CA pair is minted on first install into `<fullname>-webhook-cert` and reused verbatim on upgrades (an upgrade never rotates the caBundle out from under the running pod); to rotate, delete that Secret and upgrade again. Related knobs: `webhook.port` (9443), `webhook.failurePolicy` (default `Fail`), `webhook.namespaceExclude` (release namespace is always excluded in addition), `webhook.certValidityDays`. Note: `helm template` (no cluster access) renders a throwaway cert that never lands — the reuse lookup only sees a live cluster; `install/upgrade --dry-run` against the cluster previews the real pair.
- `policy.source` — `gate` requires `PolicyCompliant=True` before rendering; `none` for standalone installs.
- `registry.allowedHosts` / `registry.caSecret` — bundle-pull host allowlist and TLS trust for private registries. Empty `allowedHosts` (the default) imposes no host policy; a non-empty list is a strict allowlist that rejects any other host before any request, including a different bearer-token realm host when the registry serves one.
- `watchNamespaces` — namespace-scoped install with per-namespace RBAC; empty runs cluster-scoped.
- `metrics.port` — metrics listener port (default `8080`) and the target port of the metrics Service (which listens on port `8080`; the endpoint is authn/authz-protected).
- `crdUpgrade.enabled` — §9.5 pre-upgrade CRD schema-diff gate: refuses the upgrade when fields are removed or re-typed (not executed on first install).
- `networkPolicy.*` — §7.5 default-deny for the operator pod; `apiserverPodPorts` (default `[6443]`, integer ports 1..65535, render-time validated) allows TCP egress to the apiserver POD port for post-DNAT CNIs where the apiserver Service (:443) DNATs to node port :6443 (Calico/Canal; `[]` or `{}` omits the rules for CNIs that preserve port 443). On post-DNAT CNIs `allowEgressCIDR` must cover the node/pod destination IPs, not just the Service VIP, for the 6443 rule to match; `0.0.0.0/0` defaults are the permissive development posture — pin `apiserverIngressCIDR`/`allowEgressCIDR` (and the registry pod port) per cluster in production.
- `image.repository`, `replicaCount`, `resources`, `healthProbe.bindAddress`.
