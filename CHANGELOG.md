# weftplane-operator — Changelog

Kubernetes operator: 9-kind CRD set, kagent adapter, admission webhook.

## v1.0.6 (2026-12-31)

Release train: removed no-op pass-through validators for AgentPolicy and AgentFleet (ValidatingWebhookConfiguration serves six kinds — AgentRelease, AgentDefinition, AgentSkill, AgentPrompt, MCPArtifact, AgentWorkflow — 6 webhooks/12 rules including /status UPDATE; agentpolicies, agentfleets, sandboxruns unserved), fail-closed NetworkPolicy defaults and strict CIDR validation (allowEgressCIDRs/apiserverIngressCIDRs lists, allowAnyEgress/allowAnyApiserverIngress opt-ins, apiserverPodPorts default []), optional digest fields (image.digest, adapters.customAgent.pullerImageDigest/runtimeImageDigest, adapters.kagent.workerPool.workerImageDigest), docs updates, and migration to the shared component-release.yml workflow.

### Changed

- **Removed no-op pass-through validators for `AgentPolicy` and `AgentFleet`.** The operator webhook registered validating handlers for both kinds that validated nothing (Gate's VWC covers only `agentreleases`/`agentdefinitions`/`mcpartifacts`); the handlers are gone. The chart's ValidatingWebhookConfiguration now serves the 6 validated kinds (`AgentRelease`, `AgentDefinition`, `AgentSkill`, `AgentPrompt`, `MCPArtifact`, `AgentWorkflow` — 6 webhooks / 12 rules including `/status` UPDATE) and classifies `agentpolicies`, `agentfleets`, and `sandboxruns` as unserved, preserving the CRD accounting guards. `AgentPolicy` and `AgentFleet` CRDs still ship and remain schema-only in the operator; Gate/Fleet own their semantics. Design §3.4 updated.
- **Fail-closed operator NetworkPolicy defaults and strict validation (chart).** Removed the `0.0.0.0/0` defaults. `networkPolicy.allowEgressCIDR` → `networkPolicy.allowEgressCIDRs` (list, default `[]`), `networkPolicy.apiserverIngressCIDR` → `networkPolicy.apiserverIngressCIDRs` (list, default `[]`), added explicit opt-ins `networkPolicy.allowAnyEgress` and `networkPolicy.allowAnyApiserverIngress` (booleans, default `false`), and `networkPolicy.apiserverPodPorts` now defaults to `[]`. Empty/false renders no rule for that peer (fail-closed for egress and webhook ingress): by default only cluster DNS egress and a metrics/health-port ingress rule render. That metrics/health ingress rule has no `from` selector and is intentionally open to any source so kubelet probes (from node IPs) and Prometheus scrapes work (the chart has no metrics-ingress CIDR knob; restrict externally at cluster level if needed) — docs now state this instead of claiming all ingress is fail-closed. CIDR entries are strictly validated: `<ip>/<prefix>`, IPv4 four decimal octets 0–255 with prefix 0–32; IPv6 1–4-hex-digit groups, at most one `::`, exactly 8 groups without `::` and fewer than 8 with `::`, prefix 0–128; no whitespace or zone. Malformed entries fail the render; duplicates collapse. Catch-all entries (prefix `/0` of either family — any `<addr>/0`, not only `0.0.0.0/0`/`::/0`) are rejected unless the matching `allowAny*` opt-in is `true` (the error names the flag); `allowAny*` renders `0.0.0.0/0` (development only) and accepts catch-all entries. `allowAnyEgress`, `allowAnyApiserverIngress`, and `webhook.enabled` are type-checked as booleans (string `"true"` fails the render). Apiserver pod-port rules render only when ports AND at least one egress destination (`allowEgressCIDRs` non-empty or `allowAnyEgress=true`) are present. Webhook ingress renders only when `webhook.enabled` and `apiserverIngressCIDRs`/`allowAnyApiserverIngress` are set.
- **Optional chart image digest fields.** `image.digest`, `adapters.customAgent.pullerImageDigest`, `adapters.customAgent.runtimeImageDigest`, and `adapters.kagent.workerPool.workerImageDigest` accept `sha256:<64 hex>`. When set, the chart renders `repository@digest` (tag stripped/ignored; the operator image digest applies to both the Deployment and the crddiff hook; the runtime digest is shared with the default Harness `workload.image`; the worker digest applies to the WorkerPool `workerImage`). A malformed digest fails the render. When empty, existing behavior is unchanged: operator image renders `repository:tag` (tag defaults to `v<appVersion>`), and adapter images keep the inline digest-pinned `name@sha256:<64 hex>` requirement.
- **Release workflow:** `.github/workflows/release.yml` is now a thin caller of
  the shared `component-release.yml` reusable workflow in `weftplane/weftplane`
  (pinned to `release-actions-v1`). Each release first waits for a successful
  `ci.yml` push run on `main` for the tagged commit, then guards the tag
  against the chart version and keyless cosign-sign the `weftplane-operator`,
  `agent-runtime`, and `bundle-puller` images with SPDX JSON SBOM and
  SLSA-lite provenance attestations (verified in-workflow), keyless cosign-sign
  the OCI chart, and create a GitHub release with the chart package attached.
  The previous workflow comment claimed cosign/SBOM without implementing them; design-operator §7.8
  now matches the workflow. Previously published artifacts are not retroactively
  signed.

### Documentation

- Updated `README.md`, `chart/README.md`, `chart/values.yaml`, and `docs/design-operator.md` (§3.4 six served webhook rules, §4.6/§4.7 policy/fleet not webhook-validated by the operator, §7.5 NetworkPolicy defaults/strict CIDR validation/catch-all opt-in/bool checks and truthful metrics-ingress posture, §9.1 chart values) to match the changes above.

## v1.0.5 (2026-12-30)

### Added

- **Gateway lease-refresh loop and agent-runtime token reader** (design-operator.md §7.5). When `gatewayLease.enabled` (chart default `false`), `AgentReleaseReconciler` refreshes per-release leases every 10 minutes for releases using a Gateway provider (main or sub-definition) by calling the Gateway internal mTLS Connect JSON surface `POST /weftplane.gateway.v1.LeaseService/Refresh` (`release_ref`, `release_digest`, `audiences: []`). It SSA-applies the Opaque `Secret wp-gw-lease-<release>` (key `token`, annotation `weftplane.io/runtime-maintained: "true"`, controller ownerRef), never logs or reads tokens back, and sets `LeaseRefreshFailed` condition/event on failure while rendered children still apply. Runtime-maintained Secrets are excluded from the rendered-children digest-set; children carrying the annotation or a `wp-gw-lease-` name fail `SyncFailed` (`RuntimeMaintainedSecret`).
- New operator flags `--gateway-lease-endpoint`, `--gateway-lease-cluster`, `--gateway-lease-client-cert`, `--gateway-lease-client-key`, `--gateway-lease-ca` (all-or-none, validated at startup) and `--custom-agent-gateway-endpoint`.
- Chart values `gatewayLease.*`, `adapters.customAgent.gatewayEndpoint`, `adapters.kagent.gatewayEndpoint`, and `sandbox.gatewayEndpoint`. When `gatewayLease.enabled`, the chart mounts the externally provisioned operator SPIFFE client cert/key and Gateway internal CA read-only and grants write-only Secret RBAC (`create`/`update`/`patch`, never `get`/`list`/`watch`). Enabling requires those external Secrets; the chart does not mint them.
- Adapters consume the lease Secret: custom-agent mounts it read-only at `/var/run/wfp/lease` and sets `WFP_GATEWAY_TOKEN_FILE` for every unit (Gateway profiles reject `apiKeySecretRef`/`baseUrl`); kagent binds it via `ModelConfig.apiKeySecret`/`apiKeySecretKey` with `baseUrl` from `adapters.kagent.gatewayEndpoint` and uses release-scoped `ModelConfig` names. Missing Gateway endpoints fail closed.
- Agent-runtime `message/send` now reads the token file (`WFP_GATEWAY_TOKEN_FILE`, then `WP_LEASE_FILE`, default `/var/run/wfp/lease/token`) and calls Gateway `/v1/infer` with a Bearer token and the camelCase request contract, extracting text from OpenAI, Anthropic, Responses, and fallback response shapes. Streaming, missing/malformed tokens, and non-Gateway providers fail closed; the previous “lease loop pending” placeholder is removed.
- **Agent-runtime `eval/invoke` JSON-RPC method** (design-operator.md §4.12). Stateless eval sessions call Gateway `/v1/infer` through the same lease-token reader and wire contract as `message/send`, never touching stored A2A tasks. Responses carry `finalOutput` (always present), decoded OpenAI `tool_calls` / Anthropic `tool_use` entries in `toolCalls` (`[]` when none), and `inputTokens`/`outputTokens` usage. Invalid params return `-32602`; Gateway RFC 9457 problems map HTTP 402 or `budget-exceeded`/`cost-exceeded` slugs to a `budget denied` error with `data.reason=budget-denied`, while `budget-unavailable` is a distinct retryable error and `audience-not-granted`/`model-not-allowed`/`rate-limited`/`policy-unavailable` are never treated as budget denials; missing/malformed tokens, unset endpoints, non-Gateway providers, and other upstream/malformed-response failures fail closed with sanitized errors. Eval responses are capped at 16 MiB.
- **SandboxRun `weftplane.release.digest` carrier (C9)** (design-operator.md §4.12): optional annotation validated as `^sha256:[a-f0-9]{64}$` (invalid refuses `DefinitionInvalid`), materialized as `WP_RELEASE_DIGEST` on the agent container and copied to the pod-template annotation for telemetry revision stamping; omitted when absent.

### Fixed

- **Sandbox NetworkPolicy Studio ingress selector** (design-operator.md §4.12). The sandbox `egress-allowlist` policy now admits ingress only on TCP 8080 from Studio-labeled pods in any namespace (`podSelector: {matchLabels: {weftplane.io/studio: "true"}}` with an empty `namespaceSelector: {}`) instead of selecting a Studio-listed namespace, matching Studio's pod labels and the umbrella chart's additive policy while closing all other ports.
- **Operator `/metrics` readable after authn/authz delegation** (D6). In addition to `tokenreviews`/`subjectaccessreviews` `create` (cluster-scoped mode on the operator `ClusterRole`, namespace-scoped mode on `<fullname>-metrics-auth`), the chart now grants `get` on non-resource URL `/metrics` to the operator ServiceAccount so the endpoint returns metrics instead of 403 once authenticated.
- **Validating webhook status-subresource coverage** (design-operator.md §3.4). Each of the 8 served webhook entries now also matches `<plural>/status` `UPDATE` operations alongside the bare-resource rules, closing the v1.0.2 known gap where `*/status` writes bypassed admission. Status-write handlers skip external reads (ServiceAccount lookup, full definition checks) and release digest/annotation validation (legacy stale/malformed/missing pins can still persist controller status), while retaining fleet-revision checks and pure DAG/secret-shape validation.

### Documentation

- Corrected stale design documentation to match chart 1.0.2+: webhook cert/VWC are regular chart resources (no chart-owned CronJob, no readiness-gated post-install hook), SandboxRun appears in controller/CRD inventories, §3.4 reflects current webhook rules, and §2.1/§7.1 secret-access statements are reconciled with the §4.12 sandbox exception and gateway-lease write-only exception.
- README and chart README: clarified SandboxRun is a namespaced CRD with a cluster-scoped controller watch, added OCI install/upgrade instructions, and documented Gateway lease values/RBAC prerequisites and status-subresource webhook rules.
- Explicitly documented intentional deferrals: `AgentWorkflow` execution (post-v1), kagent stdio MCP (unsupported; use custom-agent), `v1beta1` conversion webhook (not in v1alpha1), and mutating webhook/defaults (deferred to v1beta1 if needed).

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
