# weftplane-operator — Changelog

Kubernetes operator: 9-kind CRD set, kagent adapter, admission webhook.

## v1.0.4 (2026-12-27) (chart only — no image code change)

### Added

- **`networkPolicy.apiserverPodPorts`** (default `[6443]`). NetworkPolicies
  match POST-DNAT destinations, so on CNIs that DNAT the kube-apiserver
  Service (:443) to the pod/node port (:6443 — e.g. Calico/Canal) the
  previous 443/8443/9443 egress allow never matched and controller
  leader-election/watch traffic stalled. The operator NetworkPolicy now
  renders a TCP egress rule to `networkPolicy.allowEgressCIDR` for each
  listed apiserver pod port. Set `[]` or `{}` to omit the rules (CNIs that
  preserve destination port 443), or supply a custom port list (scalar,
  list, bracket/brace/CSV string accepted). Ports are validated at render
  time as integers in 1..65535; null, malformed, non-numeric, fractional,
  negative, and out-of-range values fail the render. On post-DNAT CNIs
  `networkPolicy.allowEgressCIDR` must cover the node/pod destination IPs,
  not just the Service VIP, for the 6443 rule to match. Existing
  443/8443/9443 and `networkPolicy.registryPodPort` behavior is unchanged.

Install: `helm pull oci://ghcr.io/weftplane/weftplane-operator --version
1.0.4` (image tag `v1.0.4`).

## v1.0.3 (2026-12-16)

### Added

- **`bundle-puller` image.** The custom-agent adapter's init container is
  now a published multi-arch image (`ghcr.io/weftplane/bundle-puller`,
  `v1.0.3` + `latest`), built from `cmd/bundle-puller` by a dedicated
  release job alongside the operator and agent-runtime images. Previously
  the adapter required an externally built puller, so
  `adapters.customAgent.enabled` could not be satisfied from the project's
  own artifacts.
- The puller is hardened for untrusted registry content: every manifest,
  config blob and layer is verified against its sha256 pin; blobs stream to
  a temp file under the bundle mount (no layer held in memory); manifests,
  configs, layers and extracted output are size-capped; tar extraction
  refuses absolute paths, `..` escapes, symlinks, hardlinks and device
  nodes; a multi-arch index resolves to the pod's architecture. It runs as
  distroless non-root with a read-only root filesystem, and all scratch
  space lives under the writable `/bundle` emptyDir.
- Unit tests cover digest validation, containment, tar refusal semantics,
  gzip/plain/raw layer extraction, multi-arch resolution, and an
  end-to-end pull against an in-memory registry (including a corrupt-layer
  refusal).

Install: `helm pull oci://ghcr.io/weftplane/weftplane-operator --version
1.0.3` (image tag `v1.0.3`; puller tag `v1.0.3`).

## v1.0.2 (2026-12-09) (chart only — no image code change)

### Fixed

- The validating webhook now ships as a **regular chart resource** with one
  webhook entry per served path (`/validate-agents-weftplane-io-v1alpha1-<kind>`
  for the 8 validated kinds — release, definition, skill, prompt, mcpartifact,
  workflow, plus pass-through policy + fleet; `SandboxRun` registers no
  validator and gets no rule). `helm install` alone yields working admission;
  `helm uninstall` removes the VWC with the release.
- The webhook CA pair is generated once on first install and **reused on every
  later upgrade** (looked up from the `<release>-webhook-cert` Secret), so an
  upgrade never rotates the caBundle out from under a running pod. To rotate
  deliberately: delete the Secret, then upgrade — the next render mints a
  fresh pair atomically (certwatcher reloads the leaf from the mounted
  Secret).
- **Upgrading from a wedged 1.0.1 release:** the 1.0.1 pre-delete hook Job can
  never succeed, so a plain `helm uninstall` of the old release blocks on it.
  Use `helm uninstall --no-hooks` (or delete the leftover hook Job first)
  before/instead of uninstalling; `helm upgrade` to 1.0.2 proceeds normally
  and any orphaned 1.0.1 hook ServiceAccount/ClusterRole/Binding/Job/ConfigMap
  can be deleted manually afterward (they are not release-managed by 1.0.2).
- Known gap (pre-existing in 1.0.1, unchanged here): the VWC matches bare
  resources only, so `*/status` subresource writes bypass the webhook. This
  becomes reachable hardening once the webhook serves status validation;
  tracked for a future release.
- Removed the 1.0.1 post-install/post-upgrade hook Job: it ran `/bin/sh` on a
  distroless `registry.k8s.io/kubectl` image and could never start, wedging
  the release as `failed`. The hook's ConfigMap VWC also carried a pathless
  `clientConfig`, which 404s every admission call under
  `failurePolicy: Fail`. The hook ServiceAccount/ClusterRole/ClusterRoleBinding
  and the pre-delete hook Job are gone with it; `webhook.kubectlImage` is no
  longer consumed (setting it is harmless but inert).
- The VWC mapping is derived from the shipped CRDs at render time: every
  served kind must have its `chart/crds/` file, every shipped CRD must be
  classified served-or-unserved (a new CRD fails the render until mapped),
  and each rule's `scope` is read from the CRD itself. New value
  `webhook.failurePolicy` (default `Fail`); chart version 1.0.2. `Chart.yaml`'s
  `appVersion` is unchanged — the fix is chart-only against the same image code
  (the release tag also builds a `v1.0.2` image from this same source, and the
  published chart stamps `appVersion` from the tag, so the chart's default
  image tag resolves to that identical build).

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
