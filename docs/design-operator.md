# Weftplane Operator — Design

> Design record for weftplane-operator. Platform-wide context: [design-platform.md](https://github.com/weftplane/weftplane/blob/main/docs/design-platform.md). Sibling records: [design-core.md](https://github.com/weftplane/weftplane-core/blob/main/docs/design-core.md), [design-registry.md](https://github.com/weftplane/weftplane-registry/blob/main/docs/design-registry.md), [design-gate.md](https://github.com/weftplane/weftplane-gate/blob/main/docs/design-gate.md), [design-fleet.md](https://github.com/weftplane/weftplane-fleet/blob/main/docs/design-fleet.md), [design-gateway.md](https://github.com/weftplane/weftplane-gateway/blob/main/docs/design-gateway.md), [design-lens.md](https://github.com/weftplane/weftplane-lens/blob/main/docs/design.md), [design-cli.md](https://github.com/weftplane/weftplane-cli/blob/main/docs/design-cli.md).

---

## 1. Purpose

The Operator (`weftplane-operator` repo) is the **schema and reconciliation core** of Weftplane's Kubernetes-native surface. It owns three things:

1. **The CRD schemas** — all 9 custom resources in API group `agents.weftplane.io`, version `v1alpha1`. This document is their single source of truth; Core, CLI, Console, Gate, and GitOps users consume these schemas but never redefine them.
2. **The controllers** — reconcile `AgentRelease`, `AgentDefinition`, `MCPArtifact`, `AgentSkill`, and `AgentPrompt` into runtime resources (kagent CRs or plain Kubernetes workloads), plus the opt-in `SandboxRun` controller that materializes ephemeral sandbox namespaces (§4.12).
3. **The runtime-adapter interface** (§5.2) — the Go seam that makes kagent replaceable: `kagent` is the first adapter, a `custom-agent` (plain Deployment) adapter is the fallback, and new runtimes slot in without CRD schema changes.

It deliberately does **not** do:

| Concern | Owner | Interface |
|---|---|---|
| Policy evaluation / admission (signatures, allowlists, budgets, approvals) | Gate | `ValidatingWebhookConfiguration` on `agents.weftplane.io` CRs, `failurePolicy: Fail` |
| Multi-cluster placement, rollout, per-cluster revision assignment | Fleet | `AgentFleet` CR + control stream; Operator receives final manifests |
| Artifact storage, search, bundle layout | Registry | OCI registry API; Operator pulls manifests/configs **by digest only** |
| Agent execution | Runtime (kagent / custom-agent pods) | Rendered child resources |

Standalone installability is a binding requirement: `helm install weftplane-operator …` on a cluster with kagent — or with nothing at all — must be a complete, working product for single-cluster users, without Core, Gate, or Fleet.

## 2. Goals and Non-Goals

### 2.1 Goals

| Goal |
|---|
| Publish complete, structural, CEL-validated `v1alpha1` schemas for all 9 kinds; every artifact reference allows digest pinning (§5.4). |
| Reconcile CR → runtime resources with p95 < 5 s (deploy reconcile latency), measured warm-cache. |
| Runtime-agnostic rendering via a compiled-in adapter registry (§5.2); adapters are pure functions where possible. |
| Fail-closed validation: Operator webhooks `failurePolicy: Fail` (§3.4); CEL rules reject secret-shaped fields (§7.4); no mutating webhook in v1alpha1 (deferred to v1beta1; §11, §12). |
| Least privilege: no user Secret reads except the sanctioned sandbox run-lease/ingest copy; gateway lease refresh writes lease Secrets without reading them back; no cluster-scoped writes except sandbox namespace lifecycle; exact verb table published (§7.1). |
| GitOps-native: every flow works when CRs arrive via Argo/Flux/`kubectl apply`/Weft Agent — no webhook-only or Core-only defaults. |
| Deterministic rendered output (stable ordering, no timestamps) so renders are diffable, cacheable, and verifiable by digest (§5.5). |

### 2.2 Non-Goals

| Non-goal | Reason |
|---|---|
| Evaluating policy or approving deploys | Gate owns it; Operator only *waits on* the `PolicyCompliant` condition (§5.7). |
| Executing agents | The Operator renders; runtimes run. |
| Placement / fleet rollout | Fleet's; Operator only honors final placement manifests (§4.7). |
| Hosting artifacts or being a registry | The Operator is an OCI *client*. |
| Implementing `AgentWorkflow` | Specified here (§4.8), not implemented in v1. |
| Conversion webhooks | None in v1alpha1; the `v1beta1` design is sketched in §12 (deferred). |
| Mutating webhooks / cluster-state defaults | No mutating webhook in v1alpha1; all defaults are structural-schema defaults. Deferred to v1beta1 if computed defaults become necessary (§3.4, §12). |
| Operator-owned UI/CLI | Console/CLI consume the §4 schemas; `wftctl render` lives in the CLI repo. |

## 3. Architecture

### 3.1 Component decomposition

```
                ┌────────────────────────────────────────────────────────────┐
                │                        kube-apiserver                       │
                │  agents.weftplane.io CRs   CEL rules (in-schema, no webhook)│
                └───┬───────────────┬──────────────────────┬────────────────┘
                    │ watch (get/list/watch) │ validate │ apply/patch
        ┌───────────▼──────────┐  ┌──────────▼──────────────┐  │
        │ ValidatingWebhook    │  │ weftplane-operator       │  │
        │ weftplane-operator-  │  │ ┌────────────────────┐  │  │
        │ validation           │  │ │ agentrelease  ctrl │──┼──┤ SSA: children
        │ failurePolicy: Fail  │  │ │ agentdefinition    │  │  │ (ownerRef, finalizer)
        │ (cross-resource      │  │ │ mcpartifact   ctrl │──┤  ▼
        │  referential checks) │  │ │ agentskill/  ctrl  │  │  ┌──────────────────┐
        └──────────────────────┘  │ │ agentprompt        │  │  │ ADAPTER REGISTRY │
                                  │ └─────────┬──────────┘  │  │ ┌──────────────┐ │
                ┌─────────────────┘           │             │  │ │ kagent       │ │ (compiled-in)
                │ OCI pull (digest only)      │             │  │ │ custom-agent │ │
                ▼                             ▼             │  │ └──────┬───────┘ │
        ┌──────────────┐  ┌──────────────────────┐        │  └────────┼─────────┘
        │ OCI registry │  │ Bundle metadata cache│        │           ▼
        │ (client)     │  │ (LRU by digest, 5m)  │        │  api.kagent.dev CRs /
        └──────────────┘  └──────────────────────┘        │  Deployment+Service+CM
                                                          │  (+ events, /metrics, leader lease)
```

### 3.2 Controller inventory

| Controller | Kind(s) | Reconciles to | Notes |
|---|---|---|---|
| `agentrelease-controller` | `AgentRelease` | via adapter: kagent `Agent`/`ModelConfig`/`RemoteMCPServer`/`Harness` **or** custom-agent `Deployment`+`Service`+`ConfigMap` | The central controller; owns finalizer + status aggregation. Waits on `PolicyCompliant` when Gate is present (§5.7). |
| `agentdefinition-controller` | `AgentDefinition` | none (validation + status only) | Sets `Ready` when the definition is structurally complete and all in-namespace refs resolve. Consumed by `agentrelease-controller`. |
| `mcpartifact-controller` | `MCPArtifact` | `Deployment` + `Service` for `source.image`; nothing for `remote`/`stdio` (referenced, not deployed) | Owns finalizer; status exposes resolved endpoint. |
| `agentskill-controller` | `AgentSkill` | none (validation + status) | Verifies artifact digest resolvability (best-effort probe); sets `Ready`. |
| `agentprompt-controller` | `AgentPrompt` | none (validation + status) | Same pattern as skills. |
| `sandboxrun-controller` (opt-in, `sandbox.enabled`) | `SandboxRun` (namespaced CRD; controller watch is cluster-scoped and requires `watchNamespaces` empty) | ephemeral `wp-sbx-{runId}` namespace + quota/limitrange/netpol/run-definition/lease-Secret copies/Deployment/Service; teardown deletes namespace and CR | Writes `Provisioned`/`Ready`/`TeardownComplete`; wall-clock TTL; teardown finalizer and orphan sweeper (§4.12). |
| *(schema only)* `AgentPolicy` | — | Gate reconciles/evaluates | Operator ships the schema; **no Operator controller**. |
| *(schema only)* `AgentFleet` | — | Fleet reconciles | Operator ships the schema; no Operator controller. |
| *(schema only)* `AgentWorkflow` | — | post-v1 | Specified §4.8, not implemented in v1; accepted and inert. |

### 3.3 Reconciliation mechanics

- **Framework:** controller-runtime (Kubebuilder layout). All child resources are written with **server-side apply** (`client.ApplyConfiguration`, field manager `weftplane-operator`) so Weft Agent, GitOps, and the Operator can share field ownership predictably; the Operator claims only the fields it renders. SSA conflicts are surfaced as `SyncFailed` conditions, not silent overwrites.
- **Ownership:** every rendered child gets an `OwnerReference` (controller ref) to its `AgentRelease`/`MCPArtifact`; garbage collection is therefore automatic, and the finalizer handles ordered *drain* (§6.4).
- **Finalizers:** `agents.weftplane.io/cleanup` on `AgentRelease` and `MCPArtifact` (the two kinds with rendered children); `SandboxRun` uses `agents.weftplane.io/teardown` (§4.12). Drain = wait for children deleted (or annotation-override `agents.weftplane.io/force-delete: "true"` for broken-cluster recovery) before removing the finalizer. Schema-only kinds get no finalizer.
- **Status aggregation:** child `Deployment` availability, kagent `Agent.status.conditions` (`Ready`, `EgressPoliciesApplied`), and Gate decision annotations are aggregated into CR conditions (§4.11 matrix) with `observedGeneration` set on every status write. Gateway-provider releases also report `LeaseRefreshFailed` (§7.5).
- **Gateway lease refresh:** Gateway-provider releases refresh `wp-gw-lease-{name}` every 10 minutes through the Gateway internal mTLS surface and requeue on that interval; failures set `LeaseRefreshFailed=True` and emit a warning without blocking child reconciliation (§7.5).
- **Backoff and isolation:** per-item rate limiting (`workqueue.DefaultTypedControllerRateLimiter` — exponential 5 ms→1000 s per *item*, not per controller), so one poisoned release cannot stall the shared queue (§6.5). `MaxConcurrentReconciles: 4`. A global render semaphore (default 16) caps concurrent OCI pulls.
- **Events:** `EventRecorder` with reasons `Reconciled`, `RenderFailed`, `ChildrenUnhealthy`, `PolicyBlocked`, `Drained`, `LeaseRefreshFailed`, `RuntimeMaintainedSecret` — Console/Lens consume these.
- **Resync:** default 10 h resync + watches on owned children (`Owns()`) so drift is corrected both directions; Gateway lease refreshes requeue every 10 minutes independent of resync.
- **Leader election:** enabled by default (`coordination.k8s.io` Lease in the operator namespace). HA: 2 replicas recommended when webhooks are enabled (§9.2).

### 3.4 Webhook inventory

Every `*WebhookConfiguration` created by a full platform install, with failure policies. The Operator owns exactly one row; Gate's row is listed for completeness because readers must be able to see the whole picture in one place.

| WebhookConfiguration (generated name) | Owner | Type | Rules | failurePolicy | Side effects | Timeout |
|---|---|---|---|---|---|---|
| `<fullname>-validation.agents.weftplane.io` | **Operator** | Validating | 6 webhooks / 12 rules: for each of the 6 served kinds (`AgentRelease`, `AgentDefinition`, `AgentSkill`, `AgentPrompt`, `MCPArtifact`, `AgentWorkflow`), bare-resource CREATE/UPDATE plus `/status` UPDATE. `AgentPolicy` and `AgentFleet` are schema-only in the Operator and are **not** webhook-validated by the Operator (Gate/Fleet own their semantics); `SandboxRun` has no Operator validator. All three are unserved and get no rule (a rule for an unserved path rejects every matched write under `failurePolicy: Fail`) | **`Fail`** | None | 5 s |
| `weftplane-gate-policy.weftplane.io` | Gate | Validating | CREATE/UPDATE on `AgentRelease`, `AgentDefinition`, `MCPArtifact` | **`Fail`** — deny with problem+json naming unevaluated rules | None | 10 s |

Rules that hold:

1. **No mutating webhook in v1alpha1.** All defaults are structural-schema defaults (`default:` in the OpenAPI v3 schema) — computed from the object alone, never from cluster state; a mutating webhook is deferred to v1beta1 if computed defaults become necessary (§11, §12).
2. **CEL rules need no webhook.** Invariants expressible in `x-kubernetes-validations` run in the apiserver and cannot fail-closed on Operator availability; the validating webhook does only what CEL cannot: cross-resource referential checks (does the referenced `MCPArtifact`/`AgentDefinition` exist in the namespace?) and secret-shape defense-in-depth on free-form maps (§4.1). The webhook does **not** check Secret existence: `secretKeyRef` targets are resolved by kubelet at pod start (an absent secret ⇒ pod failure, visible in events) — the operator holds no read verbs for user Secrets (§7.1). On `*/status` subresource UPDATE requests the handler skips external referential reads and release digest/annotation validation (`validateRelease` skips the ServiceAccount lookup and the digest-annotation check — a legacy object with a stale, malformed, or missing pin must still persist controller status — while retaining fleet-revision checks; `validateDefinition` skips external MCP/skill/prompt/sub-agent lookups because status writes cannot change spec), while pure skill/prompt/MCP/workflow checks still run. This closes the historical bare-resource-only rule gap so status writers cannot bypass admission.
3. **Ordering is undefined.** Kubernetes does not order calls across distinct webhook configurations, so the Operator's webhook and Gate's must be independent: the Operator's webhook must not depend on Gate's decision, and Gate's must not depend on Operator-side defaulting.
4. **Self-install deadlock avoidance:** the Operator webhook's `namespaceSelector` excludes the operator's own namespace (chart value `webhook.namespaceExclude`, default `weftplane-system`), so the operator Deployment itself can be created/updated while its webhook is unreachable. Since chart 1.0.2 the VWC and its cert Secret ship as regular chart resources (no readiness-gated post-install hook/job); the apiserver retries transient connection errors during pod startup, and cert rotation is the explicit delete-Secret-then-upgrade procedure in §7.2/§9.2.
5. **Enforcement topology:** deploy-time policy *enforcement* is the management-cluster Gate pre-flight (via Fleet) plus the workload-cluster webhook where present (defense-in-depth). The Operator is delivery-agnostic and enforces nothing.
6. **Webhook identity:** the Operator chart stamps `weftplane.io/webhook-owner: operator` on its `<fullname>-validation.agents.weftplane.io` ValidatingWebhookConfiguration; Gate's webhook is identified by name `weftplane-gate-policy.weftplane.io` or by owner annotation `weftplane.io/webhook-owner: gate`. Consumers must identify Gate's webhook by these markers — never by "any VWC on the group", which this webhook also satisfies.

### 3.5 Delivery modes (CRs in, children out)

The Operator reconciles whatever is in the API server; it is **deliberately blind to the writer**:

| Mode | How CRs arrive | Operator behavior | Reference |
|---|---|---|---|
| Core/CLI | Core writes `AgentRelease` | Standard reconcile | §6.1 |
| GitOps | Argo CD / Flux applies CRs from Git | Standard reconcile; **no webhook-only defaults**, so a fresh GitOps apply works even before the Operator pod is ready (only validation is then enforced by schema CEL, not the webhook — documented fail-open-on-bootstrap, §12) | §2.1 |
| Weft Agent | Fleet renders per-cluster manifests (CRs incl. `AgentRelease`), agent SSA-applies them, stamped `agents.weftplane.io/fleet-revision` | Standard reconcile; preserves and mirrors the revision (§5.6) | §5.6 |
| Pre-rendered | Fleet renders *children* for verification purposes | Not applied to clusters directly; used for digest-set verification (§5.5) | §5.5 |

## 4. Data model

All kinds: group `agents.weftplane.io`, version `v1alpha1`, **namespaced**, structural schemas, `status` subresource, `x-kubernetes-validations` CEL rules, printer columns, no conversion webhook.

### 4.0 Conventions (all kinds)

**Labels:**

| Label | Meaning |
|---|---|
| `app.kubernetes.io/part-of: weftplane` | Tooling selector; set on every CR. |
| `weftplane.io/managed-by` | `core` \| `cli` \| `gitops` \| `fleet` \| `manual` — provenance of the writer (informational; authorization is Gate's business). |
| `weftplane.io/workspace` | Owning workspace name (multi-tenancy reporting; plain name, not sensitive). |
| `weftplane.io/artifact-type` | `agent` \| `mcp` \| `skill` \| `prompt` — on kinds referencing artifacts. |

**Annotations:**

| Annotation | Meaning |
|---|---|
| `annotations.weftplane.io/digest` | **The digest pin** (§5.4): `sha256:<64 hex>` of the artifact this object references or embodies. Required on `AgentRelease`, `AgentSkill`, `AgentPrompt`, `MCPArtifact` (image/remote source); validated by CEL. |
| `agents.weftplane.io/channel` | The channel tag that *was* resolved at write time (lineage only; never re-resolved). |
| `agents.weftplane.io/decision-id` | Gate decision ID, written by Gate's controller **post-admission** (a validating webhook cannot mutate) and mirrored into status by the Operator — never "attached at admission". |
| `agents.weftplane.io/fleet-revision` | Monotonic per-cluster revision stamped by Fleet/Weft Agent (§5.6). |
| `agents.weftplane.io/digest-set` | Digest-set of rendered children (§5.5) — written to status, not to the spec. |
| `weftplane.release.digest` | Optional SandboxRun carrier for the release revision content hash (`^sha256:[a-f0-9]{64}$`; invalid refuses `DefinitionInvalid`). Materialized as `WP_RELEASE_DIGEST` and a pod-template annotation on the sandbox agent Deployment; omitted when absent (§4.12 C9). |

**Status conditions** — `metav1.Condition` list; `observedGeneration` set on every status write. Condition *types* are drawn from a fixed platform-wide vocabulary: `Ready`, `Verified`, `PolicyCompliant`, `Placed`, plus per-kind extras. The per-kind condition **matrix** (which conditions exist on which kind, and who sets them) is §4.11 — the vocabulary is applied per-kind, not blindly to all 9.

### 4.1 `AgentDefinition` (plural `agentdefinitions`)

**Purpose:** the declarative shape of an agent — model profile, instructions, tool/MCP references, skills, prompts, sub-agents, I/O schemas. It is the *identity* half; `AgentRelease` (§4.2) is the *deployment* half. An `AgentRelease` either references a registry bundle that embeds this shape, or references an `AgentDefinition` as an overlay.

```yaml
apiVersion: agents.weftplane.io/v1alpha1
kind: AgentDefinition
metadata: { name: sre-assistant, namespace: ai-agents }
spec:
  description: string                         # optional
  modelProfile:
    provider: string                          # OpenAI|Anthropic|AzureOpenAI|Gemini|Bedrock|Ollama|Gateway
                                              #   (open string; adapter-validated, no CEL enum — §12)
    model: string                             # required, e.g. claude-sonnet-5-5
    baseUrl: string                           # optional (self-hosted / gateway); never a secret
    parameters:                               # plain data only; e.g. {temperature: "0.2", maxTokens: "4096"}
      <string>: string
    apiKeySecretRef: { name: string, key: string }   # required unless provider=Gateway (key held by Gateway)
  instructions:                               # exactly one of:
    inline: string                            #   (a) literal system prompt
    configMapRef: { name: string, key: string }      #   (b) same-namespace ConfigMap
    artifactRef:                              #   (c) registry artifact
      repository: string                      #     e.g. ghcr.io/acme/prompts/sre-base
      digest: string                          #     REQUIRED, sha256:… (§5.4); version: informational
      path: string                            #     layer-relative path
  tools:                                      # max 50 (kagent parity)
    - mcpRef: { name: string }                # MCPArtifact in same namespace
      tools: [string]                         # optional allowlist (must ⊆ MCPArtifact.spec.tools names; CEL)
  skills:                                     # max 50 (kagent parity)
    - ref: { name: string, digest: string }   # AgentSkill name + its pinned digest (CEL cross-checked)
  prompts:                                    # max 20
    - ref: { name: string, digest: string }   # AgentPrompt name + pinned digest
  subAgents:                                  # max 20
    - name: string                            # AgentDefinition in same namespace; cycles rejected (CEL graph check
                                              #   is 1-level: A may not reference itself; deeper cycles → controller-level
                                              #   validation in the webhook, §12)
  inputSchema: {}                             # JSON Schema; x-kubernetes-preserve-unknown-fields: true
  outputSchema: {}                            # JSON Schema; same
  runtime:
    adapter: kagent                           # default "kagent"; "custom-agent" selects the fallback adapter
status:
  observedGeneration: int64
  conditions: []                              # Ready, Verified, PolicyCompliant (§4.11)
  resolvedRefs: []                            # [{kind, name, digest}] — every ref resolved at last reconcile
```

**CEL rules (`x-kubernetes-validations`):**

| Rule | Expression (sketch) |
|---|---|
| Secret-shape rejection | `!has(self.modelProfile.parameters) \|\| !self.modelProfile.parameters.exists(k, k.lowerAscii().matches('(^|[_-])(password\|passwd\|secret\|token\|api[_-]?key\|private[_-]?key\|credential\|access[_-]?key)([_-]\|$)'))` — the same predicate is enforced defense-in-depth in the validating webhook over *all* string maps. |
| Instructions exactly-one | `[(has(self.instructions.inline)), (has(self.instructions.configMapRef)), (has(self.instructions.artifactRef))].filter(e, e).size() == 1` |
| Digest format | `!has(self.instructions.artifactRef) \|\| self.instructions.artifactRef.digest.matches('^sha256:[a-f0-9]{64}$')` |
| Secret ref required | `self.modelProfile.provider == 'Gateway' \|\| has(self.modelProfile.apiKeySecretRef)` |
| List caps | `size(self.tools) <= 50 && size(self.skills) <= 50 && size(self.prompts) <= 20 && size(self.subAgents) <= 20` |

**Printer columns:** `Adapter` (`.spec.runtime.adapter`), `Model` (`.spec.modelProfile.model`), `Ready`, `Age`.

### 4.2 `AgentRelease` (plural `agentreleases`)

**Purpose:** bind an immutable artifact (by digest) to a target environment with configuration values; the CR that drives all reconciliation and carries deployment status. This is the CR written by Core, CLI, GitOps, and Weft Agent, and the unit of `wftctl deploy / scale / rollback`.

```yaml
apiVersion: agents.weftplane.io/v1alpha1
kind: AgentRelease
metadata:
  name: sre-assistant-prod                    # release name; rollback creates a NEW release (§6.3)
  namespace: ai-agents
  annotations:
    annotations.weftplane.io/digest: "sha256:…"   # == spec.artifact.digest (CEL-enforced equality)
    agents.weftplane.io/channel: "stable"          # write-time lineage only (§5.4)
    agents.weftplane.io/decision-id: "gate-…"      # written by Gate's controller post-admission (§4.0)
    agents.weftplane.io/fleet-revision: "42"       # stamped by Fleet/Weft Agent (§5.6)
spec:
  artifact:                                   # THE reference: by digest, always (§5.4)
    repository: string                        # e.g. ghcr.io/acme/agents/sre-assistant
    digest: string                            # REQUIRED sha256:… — write-time resolution of any channel/version
    version: string                           # optional, informational (human-readable; not authoritative)
  definitionRef: { name: string }             # optional AgentDefinition overlay in same namespace
  runtime:
    adapter: kagent                           # kagent | custom-agent
    replicas: int                             # default 1 (structural default); range 0..99
    resources: { requests: {cpu,memory}, limits: {cpu,memory} }   # standard ResourceRequirements shape
    imagePullSecrets: [ { name: string } ]    # secret *references* only
    serviceAccountName: string                # default "default"; must resolve to an existing SA in-namespace (webhook check, §7.1)
  values:                                     # per-release config, plain data or secretKeyRef (§7.4)
    <string>:
      value: string                           # exactly one of value | secretKeyRef (CEL)
      secretKeyRef: { name: string, key: string }
status:
  observedGeneration: int64
  conditions: []                              # Ready, Verified, PolicyCompliant, Placed, SyncFailed (§4.11)
  revision: int64                             # monotonic rendered-state revision (§5.6)
  appliedFleetRevision: int64                 # last observed agents.weftplane.io/fleet-revision (0 = none)
  children: []                                # [{kind, name, digest}] — rendered set w/ digests (§5.5 evidence)
  endpoint: string                            # Service DNS / kagent endpoint, adapter-reported
  adapter: string                             # adapter that rendered (== spec.runtime.adapter)
```

**CEL rules:**

| Rule | Expression (sketch) |
|---|---|
| Digest required + format | `has(self.artifact) && self.artifact.digest.matches('^sha256:[a-f0-9]{64}$')` |
| Annotation equality | digest annotation, when present, must equal `spec.artifact.digest` (prevents drift between pin and annotation) |
| Values secret-safety | for every key `k` in `spec.values`: if `has(self.values[k].secretKeyRef)` then `!has(self.values[k].value)`, and vice versa; plus the §4.1 secret-shape predicate over keys of any free-form string map |
| Replicas range | `self.runtime.replicas >= 0 && self.runtime.replicas <= 99` |

**ServiceAccount resolution:** `spec.runtime.serviceAccountName` must resolve to an existing ServiceAccount in the release's namespace — enforced as a webhook referential check — so rendered pods can never reference an SA outside the release's namespace (namespaced by construction). ServiceAccount and RoleBinding *creation* in `wp-*` namespaces is platform-controlled (§7.1).

**Write-time channel resolution (binding, §12):** a caller may *submit* `artifact: {repository, version}` or a `channel` in the request body to Core/CLI; the **writer resolves channel → version → digest at write time** (querying the Registry) and stores the **digest**. A stored CR **must** contain `spec.artifact.digest` — a hand-written GitOps CR with only a version/channel is rejected by CEL. Channels are never re-resolved at runtime; `agents.weftplane.io/channel` is lineage only. This makes every release reproducible and makes rollback = re-apply a known digest.

**Printer columns:** `Artifact` (repo@short-digest), `Version`, `Adapter`, `Ready`, `Age`.

### 4.3 `MCPArtifact` (plural `mcpartifacts`)

**Purpose:** register an MCP server: its source (in-cluster container image, remote URL, or stdio command), transport, capabilities, and tool list. The `mcpartifact-controller` renders a `Deployment`+`Service` for `source.image` only; `remote` and `stdio` MCP servers are **referenced, not deployed** — the kagent adapter renders `RemoteMCPServer` CRs pointing at them, and runtime egress allowlisting is enforced by the Gateway, not here.

```yaml
apiVersion: agents.weftplane.io/v1alpha1
kind: MCPArtifact
metadata: { name: github-mcp, namespace: ai-agents,
            annotations: { annotations.weftplane.io/digest: "sha256:…" } }
spec:
  source:                                     # exactly one of (CEL):
    image:                                    #   (a) containerized MCP, deployed in-cluster
      repository: string                      #     e.g. ghcr.io/acme/mcp/github
      digest: string                          #     REQUIRED sha256:…
      command: [string]                       # optional
      args: [string]
      port: int                               # default 8080; the MCP server's HTTP port
      args_from:                              # optional; plain-data args injected from ConfigMap
        configMapRef: { name: string, key: string }
    remote:                                   #   (b) remote MCP over HTTPS — referenced only
      url: string                             #     https://… (CEL: https scheme)
    stdio:                                    #   (c) local-process MCP — referenced only
      command: [string]                       #     resolved inside the agent's pod by the runtime
      args: [string]
  transport: streamable-http                  # stdio | sse | streamable-http
                                              # CEL: image → stdio|streamable-http|sse; remote → sse|streamable-http; stdio → stdio
  description: string
  capabilities: [string]                      # tools | resources | prompts | sampling | roots
  tools:                                      # informational tool list; allowlist source for AgentDefinition.tools
    - { name: string, description: string }
  headersFrom:                                # auth headers; secrets ONLY via secretKeyRef (§7.4)
    - name: string                            # e.g. Authorization
      secretKeyRef: { name: string, key: string }
  resources: { … }                            # ResourceRequirements for deployed image MCP
  expose:
    service: bool                             # default true for image source; renders ClusterIP Service
status:
  observedGeneration: int64
  conditions: []                              # Ready, Verified, PolicyCompliant (§4.11)
  endpoint: string                            # remote: spec.source.remote.url; image: <name>.<ns>.svc:<port>;
                                              #   stdio: "" (n/a — resolved inside agent pod)
  workload: { kind: string, name: string }    # Deployment name when deployed, else absent
```

**CEL rules:** exactly-one source; digest format for `image`; `remote.url` must be `https://`; secret-shape predicate over any free-form string maps; `transport`/`source` compatibility (table above); `tools[].name` non-empty and unique.

**Printer columns:** `Source` (image@short / remote / stdio), `Transport`, `Tools` (count), `Ready`, `Age`.

### 4.4 `AgentSkill` (plural `agentskills`)

**Purpose:** a reusable skill (procedure + examples + required tools) attachable to agents. Content is either inline or a registry artifact pinned by digest — which maps 1:1 to kagent's digest-pinned `ArtifactSource.oci` (§5.3). Skills are never deployed standalone; they are compiled into agents.

```yaml
apiVersion: agents.weftplane.io/v1alpha1
kind: AgentSkill
metadata: { name: incident-analysis, annotations: { annotations.weftplane.io/digest: "sha256:…" } }
spec:
  description: string
  source:                                     # exactly one of (CEL):
    inline:
      procedure: string
      examples: [string]                      # max 20
    artifact:
      repository: string
      digest: string                          # REQUIRED sha256:…
      path: string                            # layer-relative, no `..` (CEL)
  requiredTools: [string]                     # tool names or MCPArtifact names
  parameters:                                 # declared inputs (plain metadata, never values)
    - { name: string, type: string, description: string, required: bool }
status:
  observedGeneration: int64
  conditions: []                              # Ready, Verified, PolicyCompliant
  resolvedDigest: string                      # == spec.source.artifact.digest when applicable
```

**Printer columns:** `Source` (inline / repo@short), `Tools` (count), `Ready`, `Age`.

### 4.5 `AgentPrompt` (plural `agentprompts`)

**Purpose:** version-controlled prompt templates with declared variables. Referenced by `AgentDefinition` (digest-pinned) and rendered into agent configuration — never into ConfigMaps containing secret material (§7.4).

```yaml
apiVersion: agents.weftplane.io/v1alpha1
kind: AgentPrompt
metadata: { name: triage-system, annotations: { annotations.weftplane.io/digest: "sha256:…" } }
spec:
  description: string
  source:                                     # exactly one of (CEL):
    inline:
      templates:                              # 1..20 named templates (system, user, few-shot…)
        - { name: string, template: string }  #   Go-style {{.var}} placeholders (adapter-rendered)
    artifact: { repository: string, digest: string, path: string }
  variables:                                  # declared placeholders; CEL: template placeholders ⊆ declared
    - { name: string, type: string, description: string, required: bool }
  modelHints: { provider: string, contextWindow: int }   # advisory only
status:
  observedGeneration: int64
  conditions: []                              # Ready, Verified, PolicyCompliant
```

**Printer columns:** `Templates` (count), `Source`, `Ready`, `Age`.

### 4.6 `AgentPolicy` (plural `agentpolicies`) — schema only

**Purpose:** governance constraints. **The Operator defines the schema; Gate owns semantics, evaluation, and the policy webhook** — a reader must not conclude the Operator evaluates policy, and the Operator's validating webhook registers no handler for `AgentPolicy` (it is classified unserved in the chart VWC). The schema below is the storage shape; the rule DSL (CEL built-ins, Rego bundles) is specified in the Gate design. Gate's controller writes status.

```yaml
apiVersion: agents.weftplane.io/v1alpha1
kind: AgentPolicy
metadata: { name: require-signature-prod }
spec:
  scope:
    workspaces: [string]                      # empty = all
    kinds: [string]                           # publish | promotion | deploy | runtime
    selector: {}                              # metav1.LabelSelector over target CRs
  rules:                                      # rule DSL owned by Gate; shape sketched for storage only
    - id: string
      type: cel                               # cel | rego
      cel: { expression: string }             # CEL built-ins, versioned set
      rego: { bundleRef: { repository: string, digest: string } }   # bundles pinned by digest (cosign-verified by Gate)
      action: allow                           # allow | deny | require-approval
      message: string
  enforcement: { mode: hard }                 # hard | audit
status:                                       # WRITTEN BY GATE, not the Operator
  observedGeneration: int64
  conditions: []                              # Gate-defined
```

### 4.7 `AgentFleet` (plural `agentfleets`) — schema only

**Purpose:** placement across clusters. **Schema defined here; placement logic, rollout, and status are Fleet's.** The Operator merely honors the *final* per-cluster manifests Fleet produces (§3.5); it never computes placement. The Operator's validating webhook registers no handler for `AgentFleet` (classified unserved in the chart VWC); Fleet validates it.

```yaml
apiVersion: agents.weftplane.io/v1alpha1
kind: AgentFleet
metadata:
  name: sre-fleet
  annotations:
    weftplane.io/release-namespace: wp-project  # optional Fleet override; DNS-1123 label, invalid fails closed
spec:
  releaseRef: { name: string }                # source AgentRelease: same namespace by default, or the annotated namespace when present/non-empty (AgentFleet does not validate; Fleet validates the DNS-1123 label and fails closed)
  placement:
    clusterSelector: {}                       # label selector over Fleet-registered clusters
    overrides:                                # per-cluster values patch
      - clusterName: string
        values: { … }                         # same ValueSource shape as AgentRelease.spec.values
    strategy:
      type: rolling                           # all-at-once | rolling | canary
      steps: [ { targetPercent: int, pauseDuration: string } ]
status:                                       # WRITTEN BY FLEET
  observedGeneration: int64
  conditions: []                              # Ready, Placed
  perCluster: [ { cluster: string, revision: int64, conditions: [] } ]
```

### 4.8 `AgentWorkflow` (plural `agentworkflows`) — specified, **not implemented in v1**

**Purpose:** multi-agent coordination (DAG of agent steps). The schema is specified so Core/Console can model against it, but **no controller exists in v1**; CRs of this kind are *accepted and inert*: the apiserver stores them, no controller reconciles them, no status or warning event is emitted, and any consumer must treat absence of status as "not implemented". Execution is explicitly deferred to post-v1. Pre-existing AgentWorkflow CRs are **inert but present**: the pre-upgrade CRD-diff job flags them (§9.5), and any *future* controller must not auto-execute pre-existing CRs — execution requires an explicit `agents.weftplane.io/workflow-ack: "true"` annotation set post-upgrade by a human (a CR planted while the kind had no controller must not come alive).

```yaml
apiVersion: agents.weftplane.io/v1alpha1
kind: AgentWorkflow
metadata: { name: incident-swarm }
spec:
  steps:                                      # DAG; CEL: dependsOn refs resolve to earlier steps only
    - name: string
      agentRef: { name: string }              # AgentDefinition in same namespace
      dependsOn: [string]
      inputMapping: { <string>: string }      # step-input ← upstream output path (plain data)
      retry: { maxAttempts: int, backoff: string }
  triggers: [ { type: manual | event, event: string } ]
  timeout: string
status: []                                    # intentionally empty in v1 (a future controller adds step conditions, DAG state)
```

### 4.9 Go type sketches

Spec structs mirror the YAML 1:1 (Kubebuilder markers generate the schemas above; the YAML is the normative text). Shared types:

```go
// api/v1alpha1/common.go
type ArtifactRef struct {                    // digest-pinned (§5.4)
    Repository string `json:"repository"`
    Digest     string `json:"digest"`        // sha256:… (CEL-validated)
    Version    string `json:"version,omitempty"`  // informational
    Path       string `json:"path,omitempty"`
}
type ValueSource struct {                    // plain data or secret ref — never literal secrets
    Value        string        `json:"value,omitempty"`
    SecretKeyRef *SecretKeyRef `json:"secretKeyRef,omitempty"`  // {Name, Key}
}
type SecretKeyRef struct{ Name, Key string }
const (
    ConditionReady = "Ready"; ConditionVerified = "Verified"
    ConditionPolicyCompliant = "PolicyCompliant"; ConditionPlaced = "Placed"
    ConditionSyncFailed = "SyncFailed"; ConditionLeaseRefreshFailed = "LeaseRefreshFailed"
    FinalizerCleanup = "agents.weftplane.io/cleanup"
    FinalizerTeardown = "agents.weftplane.io/teardown"
    AnnDigest = "annotations.weftplane.io/digest"; AnnChannel = "agents.weftplane.io/channel"
    AnnDecisionID = "agents.weftplane.io/decision-id"
    AnnFleetRevision = "agents.weftplane.io/fleet-revision"
    AnnDigestSet = "agents.weftplane.io/digest-set"
    AnnRuntimeMaintained = "weftplane.io/runtime-maintained"
)
type AgentReleaseSpec struct {
    Artifact      ArtifactRef    `json:"artifact"`
    DefinitionRef *LocalObjectRef `json:"definitionRef,omitempty"`
    Runtime       RuntimeSpec    `json:"runtime"`
    Values        map[string]ValueSource `json:"values,omitempty"`
}
type AgentReleaseStatus struct {
    ObservedGeneration int64 `json:"observedGeneration"`
    Conditions []metav1.Condition `json:"conditions"`
    Revision int64 `json:"revision"`          // §5.6 monotonic
    AppliedFleetRevision int64 `json:"appliedFleetRevision"`
    Children []ChildRef `json:"children"`      // {Kind, Name, Digest}
    Endpoint string `json:"endpoint"`
    Adapter  string `json:"adapter"`
}
```

### 4.10 Rendered-target mapping (CR → children, per adapter)

| Source CR | kagent adapter (`spec.runtime.adapter: kagent`) | custom-agent adapter |
|---|---|---|
| `AgentRelease` | kagent `Agent` (`api.kagent.dev/v1alpha3`), named `wp-<release>` | `Deployment` `wp-<release>` + `ConfigMap` `wp-<release>-cfg` (instructions, schemas, plain values — **never secret material**, §7.4) |
| — (from `modelProfile`) | kagent `ModelConfig` `wp-mc-<hash8>` (deterministic name from provider+model+digest; Gateway profiles add the release name because `apiKeySecret` is the per-release lease Secret); `provider: Gateway` maps to OpenAI with `baseUrl: adapters.kagent.gatewayEndpoint`, `apiKeySecret: wp-gw-lease-<release>`, `apiKeySecretKey: token` | env vars on the Deployment container; secret values via `valueFrom.secretKeyRef`; `provider: Gateway` uses `BaseURL: adapters.customAgent.gatewayEndpoint`, sets `WFP_GATEWAY_TOKEN_FILE=/var/run/wfp/lease/token`, rejects `apiKeySecretRef`/`baseUrl`, and fails closed when the endpoint is unset |
| — (Gateway lease) | same per-release `Secret wp-gw-lease-<release>` (`token`) written by the operator lease loop (§7.5) | same Secret mounted read-only at `/var/run/wfp/lease` (key `token`), one mount per unit (main and sub-agents) |
| `AgentDefinition.instructions` | `Agent.spec.template.inline.systemPrompt` | ConfigMap key `instructions` |
| `AgentDefinition.modelProfile` | `ModelConfig` (provider/model/apiKeySecret/stream/baseUrl) | env + config |
| `AgentDefinition.outputSchema` | `Agent.spec.template.inline.outputSchema` | ConfigMap key `output-schema.json` |
| `AgentDefinition.tools[].mcpRef` | `Agent.spec.template.inline.tools[].mcp.server` → rendered `RemoteMCPServer` | config section `mcp_servers` |
| `AgentDefinition.skills[]` | `Agent.spec.template.inline.skills[].source.oci` (digest-pinned — direct fit) | init-container bundle layers |
| `AgentDefinition.subAgents[]` | kagent `AgentTemplate` (one per sub-agent) + `subAgent.templateRef` | sidecar Deployment per sub-agent, wired via config |
| `MCPArtifact` (image) | kagent `RemoteMCPServer` (url = rendered Service DNS) + the `Deployment`+`Service` itself | Service DNS |
| `MCPArtifact` (remote) | kagent `RemoteMCPServer` (url, protocol, headersFrom) | config section |
| `MCPArtifact` (stdio) | not supported — the adapter fails closed with the `StdioUnsupported` render-refusal reason (documented deferral, §11) | config section (command/args) |
| `AgentPrompt` | `systemPrompt`/`promptTemplate.dataSources` | ConfigMap keys |

*Init-container pinning (custom-agent adapter):* the crane init-container image is itself referenced **by digest**, cosign-verified at render, and its digest is included in the children digest-set (§5.5) — a tagged puller cannot be swapped in under digest-pinned bundle layers.

### 4.11 Condition matrix (who sets which condition, when)

| Condition | Set by | When | Kinds |
|---|---|---|---|
| `Ready` | Operator (owning controller) | Children rendered and healthy (Deployment available / kagent `Agent` Ready) — or, for non-deployed kinds, all refs resolved and structurally valid | AgentRelease, AgentDefinition, MCPArtifact, AgentSkill, AgentPrompt |
| `Verified` | **Gate** (status writer) — Operator mirrors only the annotation | Artifact signature/SBOM/provenance verification per policy | AgentRelease, MCPArtifact, AgentSkill, AgentPrompt (AgentDefinition inherits via release) |
| `PolicyCompliant` | **Gate** (status writer) | Deploy-time decision recorded: `True` = allowed (decision-id annotation set); `False` = denied or approval pending | AgentRelease, AgentDefinition, MCPArtifact |
| `Placed` | Operator (standalone: local placement) / **Fleet** (per-cluster ack) | Children created in the target cluster / Fleet ack received | AgentRelease |
| `SyncFailed` | Operator | SSA conflict, render error, adapter failure, or a rendered child using reserved `weftplane.io/runtime-maintained` annotation / `wp-gw-lease-*` Secret prefix (reason carries the cause) | AgentRelease, MCPArtifact |
| `LeaseRefreshFailed` | Operator | Gateway-provider release lease refresh failed (refresher unconfigured, Gateway error, empty token); `True`/`LeaseRefreshFailed` with a sanitized message, `False`/`LeaseRefreshed` after a successful refresh; removed for non-Gateway releases | AgentRelease |

`SandboxRun` is outside this matrix: its three conditions (`Provisioned`, `Ready`, `TeardownComplete`) are all written by the single `sandboxrun-controller` — see §4.12 (OQ-studio-02).

**Policy-gated rendering:** when Gate is installed (chart value `policy.source=gate`), the `agentrelease-controller` **waits**: it renders children only when `PolicyCompliant=True`. `False`/absent-with-gate ⇒ `PolicyBlocked` event, no render, no error requeue storm (requeue on condition change via Gate status watch). When `policy.source=none` (standalone installs), rendering proceeds immediately — deny-by-default is Gate's to enforce, and `none` is an explicit operator choice (§12). On the platform deploy path, policy-pending artifacts are refused upstream (`422 policy-pending`); the Operator-side contract above is stable because it reads only the condition, which Gate's controller writes **post-admission** (§4.0).

### 4.12 `SandboxRun` (plural `sandboxruns`) and the adapter eval-invocation contract — adopted from design-studio.md §5 (OQ-studio-02)

`SandboxRun` (`agents.weftplane.io/v1alpha1`, namespaced, CRs file in `weftplane-system`) is an **ephemeral single-run sandbox**: Studio composes the CR, Core's service account writes it, and the Operator owns reconciliation and the entire status. The schema mirrors the studio composer (`weftplane-studio` `internal/sandbox/compose.go`) field-for-field: `spec.{workspace, project, definitionDigest, definition, ttl, resources{cpu,memory,pods}, budget, gatewayLease{secretName}, egressProfile, redaction{ruleset}, telemetry{ingest}}`. `spec.budget` is a **ratified addition** (§5.5): Studio submits the *clamped* caps and the Operator stamps them verbatim into `status.appliedBudget` at Provisioned, so the run view shows the caps actually enforced — status stays Operator-owned. `spec.definition` is the AgentDefinition JSON in the `v1alpha1` spec shape, ≤ 256 KiB, hash-verified against `spec.definitionDigest` before anything is created.

**Controller ownership and conditions.** The `sandboxrun-controller` (chart `sandbox.enabled`, default off; the `SandboxRun` CRD is namespaced, while the controller watch is cluster-scoped and the chart requires `watchNamespaces` empty) writes all three conditions — `Provisioned`, `Ready`, `TeardownComplete` — each with `observedGeneration` and a reason that carries the cause (§4.11 style). `Provisioned=True` lands once the namespace `wp-sbx-{runId}` and its §5.7 children exist (ResourceQuota + LimitRange from `spec.resources`; the `egress-allowlist` NetworkPolicy — egress to `weftplane.io/gateway=true` always and `weftplane.io/lens-ingest=true` only when `spec.telemetry.ingest`, ingress only on TCP 8080 from pods labeled `weftplane.io/studio=true` in any namespace (`podSelector` with an empty `namespaceSelector`; label trust is the cross-namespace boundary, matching Studio's reference manifest), no IP blocks, no DNS wildcards; the agent Deployment from the embedded definition in the custom-adapter shape with `automountServiceAccountToken: false` and the lease mounted read-only at the §7.5 path; the ClusterIP Service eval endpoint). A missing lease/ingest Secret is a `LeasePending` wait, not a failure. `Ready` tracks the agent Deployment's availability. `TeardownComplete` is stamped only after teardown finished (below). Anything that fails validation is a named `Provisioned=False` refusal — `DigestMismatch`, `DefinitionInvalid`, `InvalidTTL`, `InvalidResources` — and no child is ever created from an invalid spec (the C1 backstop pattern, every reconcile). Definition content is fail-closed at materialization: `provider: Gateway` only (D10 — keys stay in the Gateway; the lease is the only credential), inline instructions only, and no skills/prompts/sub-agents (their content lives in same-namespace objects §5.7 excludes from the sandbox). Tools route through the Gateway MCP proxy with the run lease (`--sandbox-gateway-endpoint`; empty fail-closes — §5.3 rule 1). The §5.7 materializer also applies the run's digest-verified `spec.definition` as an `AgentDefinition` CR named `run-def` inside `wp-sbx-{runId}` (same SSA reconcile as the other children; the admitting digest rides the `annotations.weftplane.io/sandbox-digest` annotation), giving Gate a cluster-state subject for its §6.4 stamp — and the validating webhook's cross-resource checks skip `wp-sbx-*` namespaces, since the referenced objects intentionally do not exist there.
**TTL (wall-clock).** `status.provisionedAt` and `status.expiresAt = provisionedAt + ttl` are stamped **once** at provision and never extended; a later `spec.ttl` edit cannot move the deadline. Expiry is enforced against the wall clock — requeues schedule to the absolute `expiresAt`, and a controller that restarts (or was paused) re-derives the deadline from durable CR state and reaps immediately if it is past. At expiry the Operator deletes the namespace **and** the CR, so the finalizer teardown always runs: §5.6's invariant is that no namespace, lease, or budget survives the deadline.

**Teardown and the no-orphan invariant.** The `agents.weftplane.io/teardown` finalizer orders teardown: namespace deleted → lease-revocation issued (event `LeaseRevokeIssued` + annotation `agents.weftplane.io/lease-revoked` for Core to act on) → budget-close event (`BudgetClosed`) → only then is the CR removed. A namespace stuck `Terminating` beyond 10 minutes emits `TeardownStuck` (event + `weftplane_operator_sandbox_teardown_stuck_total`) and keeps polling — it alarms rather than blocking forever, and never releases early. The orphan sweep (5-minute runnable) deletes namespaces labeled `weftplane.io/sandbox=true` with no live SandboxRun CR, covering the "CR deleted, ns left" half-orphan; the inverse is impossible because the finalizer only releases after the namespace is gone.

**Secrets exceptions (§7.1 amendment).** The Operator's "no user Secret reads" rule has two sanctioned exceptions: (1) when `sandbox.enabled`, the sandbox controller reads and copies the run-scoped `wp-sbx-{runId}-lease` Secret (and, when `telemetry.ingest`, the `wp-sbx-{runId}-ingest` Secret) from the CR namespace into the sandbox namespace — applied server-side (SSA: a patch request even on first create), contents never logged, both run-scoped and revoked at teardown (§5.3; RBAC `get/list/watch/create/patch`, no update/delete); (2) when `gatewayLease.enabled`, the lease-refresh loop writes per-release `wp-gw-lease-<release>` Secrets with write-only RBAC (`create/update/patch`, never `get/list/watch`) and never reads tokens back (§7.5). No other Secret surface changes; chart-mounted infra TLS material (webhook serving cert, registry CA, operator SPIFFE identity, Gateway internal CA) is not user Secret content.

**Adapter eval-invocation endpoint contract (OQ-studio-02).** Both adapters' materialized agents expose one eval endpoint: the unit's ClusterIP Service (port 80 → container 8080), serving the A2A JSON-RPC surface with an additional method. Studio drives the eval (design-studio.md §4.5/§5.4): one fresh session per case attempt, within the manifest's `caseTimeout`.

```
JSON-RPC 2.0, POST to the unit Service, Content-Type: application/json

method:  "eval/invoke"
params:  {
  "session": { "runId": "...", "workspaceId": "...", "caseId": "...", "attempt": 1 },
  "inputs":  [ { "role": "user", "content": "..." }, ... ]     # the case's conversation inputs, in order
}
result:  {
  "finalOutput": "...",                 # the session's final agent output
  "toolCalls":  [ { "name": "...", "args": {…} }, ... ],   # observed MCP tool calls, in order (§4.5: graded as observed)
  "usage":      { "inputTokens": 0, "outputTokens": 0 }    # metered usage for the attempt
}
```

- Errors are JSON-RPC errors; a transport failure or timeout past `caseTimeout` fails the case attempt studio-side — the endpoint never returns partial `finalOutput`.
- `session` is advisory identity for attribution (the `weftplane.sandbox.run_id` telemetry stamp rides the pod env); the endpoint holds no cross-session state — each invocation is a fresh session.
- The contract is the wire shape of the studio-side `EvalClient` seam (`EvalRequest` → `EvalResult`); the kagent adapter surfaces it from harness state, the custom-adapter runtime implements it natively. Neither adapter may widen the surface (no streaming, no extra methods) in v1alpha1.
- **Custom-adapter runtime implementation (`eval/invoke`).** The agent-runtime dispatch handles `eval/invoke` as a stateless call that never reads or mutates stored A2A tasks: it validates non-empty `session.runId` and non-empty `inputs` (else `-32602`), maps non-blank inputs to Gateway messages (`assistant` → `assistant`; `user`, `system`, and unknown roles → `user`), and reuses the `message/send` lease-token reader, `inferURL`, wire schema, and model/instructions/sampling settings for a single Gateway `/v1/infer` call with no prior history. It parses assistant text into `finalOutput` (always present, possibly `""`), OpenAI `choice.message.tool_calls` / Anthropic `tool_use` blocks into `toolCalls` with arguments decoded to objects (`[]` when none), and OpenAI/Anthropic/camelCase usage fields into `inputTokens`/`outputTokens` (`0` when absent). Request bodies stay under the 1 MiB JSON-RPC cap and eval responses are capped at 16 MiB. Gateway failures follow its RFC 9457 problem contract: HTTP 402 or a parsed `type` slug of `budget-exceeded`/`cost-exceeded` returns a JSON-RPC error whose message starts `budget denied` with `data.reason = "budget-denied"` so Studio maps `ErrBudgetDenied`. `budget-unavailable` is surfaced as a distinct retryable error and never as budget-denied; `audience-not-granted`, `model-not-allowed`, `rate-limited`, `policy-unavailable`, unknown problems, and malformed bodies never map to budget-denied and expose only a sanitized status and known slug. Raw response bodies, detail text, credentials, and endpoint values never reach the client; missing/malformed lease tokens, unset/invalid Gateway endpoints, non-Gateway providers, and malformed payloads fail closed with sanitized JSON-RPC errors.
- **Release digest carrier (C9).** A SandboxRun may carry the optional `weftplane.release.digest` annotation (`^sha256:[a-f0-9]{64}$`); an invalid value refuses provisioning with `DefinitionInvalid`. When present, the materializer sets `WP_RELEASE_DIGEST` on the agent container and copies the annotation onto the pod template so emitted telemetry can stamp the revision content hash; when absent, both are omitted.

## 5. Interfaces and APIs

### 5.1 What the schema contract covers

The contract is the 9 CRD schemas of §4 (incl. §4.12) **plus** the annotations/condition conventions (§4.0), the CEL rule set, and the digest-pinning semantics (§5.4). Consumers: Core (writes CRs), CLI (renders/applies), Console (reads status), Gate (validates + writes conditions), GitOps users (hand-authored CRs), Fleet (renders per-cluster manifests). The adapter interface (§5.2) is a *code* contract internal to the Operator repo (a `v1alpha1` interface, changes allowed until `v1beta1`), published for adapter authors.

### 5.2 Runtime-adapter interface

Adapters are **compiled-in** (a registry, not plugins) and must be **pure where possible**: `Define` is a pure function of inputs (no I/O), so rendering is testable, cacheable, and deterministic (§2.1).

```go
// adapter/adapter.go — v1alpha1 interface; changes allowed until v1beta1.
type RuntimeAdapter interface {
    // Name is the adapter identifier, equal to the AgentRelease runtime adapter string.
    Name() string
    // For reports whether this adapter handles the given runtime value.
    For(runtime string) bool

    // Define renders the child objects for one release. Pure: same inputs ⇒
    // byte-identical output (canonical YAML ordering, no timestamps). No I/O —
    // bundle content is resolved by the caller into BundleMeta.
    Define(ctx context.Context, in RenderInput) ([]client.Object, error)

    // Observe maps observed child state (typed or unstructured) to an Observation.
    Observe(ctx context.Context, in ObserveInput) (Observation, error)

    // Health maps an Observation to the standard health of the release.
    Health(obs Observation) Health // HealthHealthy | HealthProgressing | HealthDegraded | HealthUnknown
}

type RenderInput struct {
    Release     *agentv1alpha1.AgentRelease
    Definition  *agentv1alpha1.AgentDefinition  // resolved overlay (may be nil)
    Bundle      *BundleMeta                     // resolved artifact descriptor (manifest config)
    MCPServers  []agentv1alpha1.MCPArtifact     // referenced MCPArtifacts, pre-fetched
    Values      map[string]ValueSource          // release values (secrets remain refs)
}
```

**BundleMeta resolution:** the Operator pulls **only the OCI manifest + config blob** (small JSON: instructions ref, tool/skill/prompt refs, schemas) for digest validation and kagent rendering — never full payload layers on the hot path. Payload layers are pulled at *runtime* by the rendered pod (custom-agent, §5.3) or referenced by digest (kagent `ArtifactSource.oci`). Metadata is cached LRU-by-digest (5 min TTL); a registry outage degrades to cached metadata with a `SyncFailed`/degraded condition, never to re-resolution by tag (there are no tags — digests only). Fetched bytes are hash-verified against the requested digest **before** caching or use; a mismatch ⇒ `SyncFailed reason=DigestMismatch` (misbehaving-mirror defense).

### 5.3 kagent adapter — mapping against the real kagent API

**Verified against the kagent upstream repo** (`github.com/kagent-dev/kagent`) and re-checked against the pinned release; the API is `v1alpha3` and still moving, so a nightly drift job (§8) guards the mapping.

Findings (cited):

| kagent kind (group `api.kagent.dev`, storage `v1alpha3`) | Spec fields (exact) | Weftplane source |
|---|---|---|
| `Agent` | `spec.harnessRef.name` (required); `spec.template.inline` \| `spec.template.ref`; inline: `systemPrompt`, `systemPromptFrom`, `description`, `modelConfig` {group,kind,name,namespace}, `tools[]` (max 50; each `mcp{server,tools,requireApproval}` \| `subAgent{name,description,templateRef.name}`), `skills[]` (max 50; `name` + immutable `source`), `plugins[]` (max 20), `promptTemplate`, `outputSchema`/`outputSchemaFrom`/`outputSchemaStrict`, `egressPolicyRefs[]` (max 16) | rendered by the adapter (§4.10) |
| `ModelConfig` | `provider` enum: OpenAI, Anthropic, AzureOpenAI, Ollama, Gemini, GeminiVertexAI, AnthropicVertexAI, Bedrock, SAPAICore, Foundry, Mistral; `model` (required); `apiKeySecret`, `apiKeySecretKey`; per-provider blocks with `baseUrl`; `stream` (default true); `tls`; `tokenPassthrough`; `defaultHeaders` | from `AgentDefinition.modelProfile` |
| `RemoteMCPServer` | `url` (required), `description` (required), `protocol` enum SSE\|STREAMABLE_HTTP (default STREAMABLE_HTTP), `headersFrom[]` {name, value \| valueFrom{Secret\|ConfigMap}}, `timeout` (default 30s), `sseReadTimeout`, `tls.disableVerify`, `tokenPassthrough`, `terminateOnClose` | from `MCPArtifact` |
| `Harness` | exactly one of `byo` \| `claude` \| `codex` \| `kagent`; required `substrate` {`snapshotPolicy.location`, `workerPoolRef.name`}; `env[]` (max 100); `workload` {image (digest-pinned), command, args} | rendered from the chart's default WorkerPool + Harness (§9.1) |
| also present | `AgentTemplate`, `EgressPolicy`, `ModelProviderConfig`, `SandboxTemplate` | sub-agents → `AgentTemplate`; egress intent → `EgressPolicy` (§7.5) |

**Mapping rules:**

1. `AgentDefinition.modelProfile.provider` must map to a kagent `ModelConfig` provider enum value; unmapped providers ⇒ render error (not silent mapping). Direct providers: `apiKeySecretRef` → `apiKeySecret`/`apiKeySecretKey` (kubelet-side resolution; the Operator never reads the Secret). `provider: Gateway` maps to kagent provider `OpenAI` with `openAI.baseUrl: adapters.kagent.gatewayEndpoint`, `apiKeySecret: wp-gw-lease-<release>`, `apiKeySecretKey: token`; an unset endpoint, a set `apiKeySecretRef`, or a set `baseUrl` fails closed with `ReasonProviderUnsupported`. Gateway `ModelConfig` names include the release name so each release binds its own lease Secret.
2. `MCPArtifact` transport `streamable-http` → `protocol: STREAMABLE_HTTP`; `sse` → `SSE`. `headersFrom[].secretKeyRef` → `headersFrom[].valueFrom` (Secret type only — the Operator never renders ConfigMap-typed auth).
3. Skills/prompts pinned `ArtifactRef`s → kagent `ArtifactSource.oci` (kagent natively supports digest-pinned OCI sources — a direct fit, cited from the `agents.yaml` CRD).
4. Sub-agents → one kagent `AgentTemplate` per referenced `AgentDefinition` + `subAgent.templateRef.name` (kagent requires templates for sub-agents).
5. `outputSchema` → `inline.outputSchema`; the Operator never sets kagent's `outputSchemaStrict` (strict mode stays off).
6. kagent's `substrate.workerPoolRef`/`snapshotPolicy.location` are **platform-managed prerequisites**: the adapter requires a Helm-provided default Harness (the chart ships one, §9.1) and fails closed with a clear event if absent.
7. `tls.disableVerify` is always rendered `false` (or omitted): `MCPArtifact` deliberately exposes no TLS-bypass field, and the adapter never injects one.

### 5.4 Digest pinning and channel resolution (binding rule)

- Every artifact reference in every CR **allows** and `AgentRelease`/`MCPArtifact.image`/skill/prompt `artifact` sources **require** `digest` (CEL-enforced, §4).
- **Channels resolve at write time, never at runtime** (§12): `wftctl deploy … --channel stable` → CLI/Core resolves `stable` → version → digest via the Registry and stores the digest. Runtime components see only digests. Rollback is re-apply of a known digest — no mutable-tag lookups anywhere in the reconcile path.
- The `annotations.weftplane.io/digest` pin and `spec.…digest` must be equal (CEL) — the annotation exists so `kubectl`, Console, and policy engines can read the pin without schema awareness.

### 5.5 Rendered-manifest verification (GitOps delivery)

Rendered output is deterministic (§5.2), so it can be verified by digest:

1. Every render computes a **digest-set**: SHA-256 over the canonical serialization of each child, sorted by GVK+name, joined — stored in `AgentRelease.status.children[].digest` and the `agents.weftplane.io/digest-set` annotation. Secrets stamped `weftplane.io/runtime-maintained: "true"` by the gateway lease loop (§7.5) are excluded from the digest-set and from `status.children`.
2. **Fleet** renders per-cluster bundles, **cosign-signs them with a platform key**, and Weft Agent verifies the signature before SSA-apply (exact signing machinery owned by Fleet). The Operator's contribution is determinism + the digest-set, so the agent can confirm the applied set matches the signed set; mismatches ⇒ agent rejects and the Operator surfaces `SyncFailed reason=DigestSetMismatch` if it observes a drifted apply.
3. GitOps users (Argo/Flux) applying *CRs* (not pre-rendered children) need no signature — the CRs are desired state; admission (Gate, fail-closed) and in-cluster reconcile apply the normal path.

### 5.6 Revision monotonicity (desired-state regressions)

- `AgentRelease.status.revision` is a **monotonically increasing** integer maintained by the `agentrelease-controller`: `revision = max(previous, metadata.generation)`; it never decreases even across controller restarts (persisted in status; status subresource writes are atomic).
- Fleet/Weft Agent stamp `agents.weftplane.io/fleet-revision` (monotonic per cluster, Fleet-owned). The Operator copies the max observed value to `status.appliedFleetRevision` and **rejects regressions**: an apply with a lower fleet-revision than `appliedFleetRevision` is denied in the validating webhook (`reason=FleetRevisionRegression`). Once `status.appliedFleetRevision > 0`, *removing* the annotation is likewise denied (`reason=FleetRevisionStripped`) — strip-then-regress must not bypass the regression rule; absence remains allowed only on never-fleeted releases (`appliedFleetRevision == 0`).
- In pure-GitOps standalone mode (no Fleet), `metadata.generation` ordering is the monotonic source and the annotation is absent — the webhook rule is a no-op when the annotation is absent (§12).

### 5.7 Gate boundary — explicit non-ownership

The Operator **does not evaluate policy**. It consumes two Gate outputs and nothing else: (a) the admission verdict (fail-closed webhook) — a deny means the CR never reaches the reconcile path; (b) the `PolicyCompliant`/`Verified` status conditions and `agents.weftplane.io/decision-id` annotation, which Gate's controller writes **post-admission** (§4.11 — a validating webhook cannot mutate) and the Operator *waits on* / mirrors. The Operator's webhook performs structural and referential validation only; it has no policy code, no Registry verification calls, no allowlists. If both webhooks are installed, each must remain independently correct (§3.4 rule 3).

## 6. Key flows

### 6.1 Deploy (the central scenario)

```
Writer(Core/CLI/GitOps)   apiserver        Op.webhook      Op.controller          kagent/K8s
   │ CREATE AgentRelease     │                 │                │                    │
   ├────────────────────────▶│ CEL in-schema   │                │                    │
   │                         ├─validate───────▶│ referential    │                    │
   │                         │                 │ checks (Fail)  │                    │
   │                         ├─validate───────▶ Gate.policy.webhook (Fail) ──▶ verdict+decision-id
   │                         │◀─── stored ─────┤                │                    │
   │                         │                 │  (deny ⇒ 4xx problem+json, no reconcile) │
   │                         │   watch ─────────────────────────▶ │                    │
   │                         │                                  │ 1 resolve bundle manifest+config
   │                         │                                  │   BY DIGEST (cache)
   │                         │                                  │ 2 if policy.source=gate: wait
   │                         │                                  │   PolicyCompliant=True (§4.11)
   │                         │                                  │ 3 adapter.Define(...) → []client.Object
   │                         │                                  ├─SSA children──────────────────────▶
   │                         │                                  │ 4 watch children health            │
   │                         │◀── status: Ready/Placed=True, observedGeneration, children[], ────┤
   │                         │    revision, digest-set; events Reconciled
```

Latency budget (SLO p95 < 5 s, warm): webhook ~5 ms + CEL ~1 ms + cache hit ~1 ms + `Define` ~10 ms + SSA ~200 ms + child watch ~500 ms. Cold-cache first render adds one registry round-trip (manifest+config) — the SLO is measured warm; cold renders are tracked as a separate metric (§9.3) and bounded by the 10 s webhook-independent reconcile timeout.

### 6.2 Scale

`wftctl scale agent … --replicas 3` → Core/CLI patches `AgentRelease.spec.runtime.replicas` → generation bumps → controller re-renders → adapter emits the child patch (kagent: harness workload; custom-agent: `Deployment.spec.replicas`) via SSA → status re-aggregated. No new release object is created for scale (it is not a spec-identity change — unlike deploy/rollback).

### 6.3 Rollback (new revision, never in-place mutation)

Rollback = **create a new `AgentRelease`** with the *previous digest* (CLI keeps history; Core resolves from the release timeline). The new release reconciles to Ready; the old release is then deleted by the caller (or retained for re-rollback — both releases coexist safely because children are owner-scoped per release name: `wp-<release>-*`). Channel move (`--channel stable` re-pointed) is the bulk variant: it is still write-time digest resolution (§5.4) per release.

### 6.4 Deletion / finalizer drain

```
kubectl/GitOps DELETE AgentRelease
   ├─▶ apiserver sets deletionTimestamp; finalizer agents.weftplane.io/cleanup present
        controller: 1 mark Draining; 2 DELETE children (ownerRef would also GC them,
                    but drain is ordered: adapter-reported dependents last — e.g. ModelConfig after Agents)
                    3 wait until children absent (or force-delete annotation set)
        controller: 4 PATCH remove finalizer → object gone
```
`MCPArtifact` drain is identical for its `Deployment`+`Service`. GitOps users deleting from Git get the same behavior; a stuck drain (e.g. webhook deadlock) is recoverable via `agents.weftplane.io/force-delete: "true"` (documented). Force-delete grants no privilege beyond CR update — an updater can always remove the finalizer directly — and the controller emits a `ForceDeleted` warning event on the CR; durable audit of force-delete is Gate/Core's, not the Operator's.

### 6.5 Adapter failure isolation (one bad agent must not stall the queue)

```
releases A(ok) B(bad render) C(ok) D(bad) …
   controller workqueue: per-ITEM rate limiter → B,D back off exponentially (5ms→1000s) per item,
   while A,C keep reconciling at normal rate (shared controller, item-scoped limits)
   B,D get SyncFailed reason=RenderFailed + event + warning; conditions never block other CRs
   global render semaphore (16) bounds concurrent OCI pulls so a bad-digest storm cannot exhaust workers
   adapter PANIC recovery: controller recovers, marks SyncFailed reason=AdapterCrash, never crashes the manager
```
An adapter that is entirely missing (not registered) ⇒ immediate `SyncFailed reason=AdapterMissing` — no retry loop (deterministic failure).

### 6.6 Touchpoints on the other scenarios

- **Publish/discover:** Operator is an OCI *reader* only (manifest+config by digest). No publish path, no catalog writes.
- **Fleet rollout:** Operator instances in each workload cluster reconcile the per-cluster CRs Fleet delivers (§3.5); per-cluster status flows back via Weft Agent *and* remains visible as CR conditions for Console.
- **Air-gapped:** Operator needs egress only to the OCI registry (in-mirror), the kube-apiserver, and — when `gatewayLease.enabled` — the Gateway internal mTLS endpoint on 9443 — no Fulcio/Rekor/operator-side verification calls (verification is Gate's, using bundled roots). Custom-agent init-container pulls go to the mirrored registry by digest.

## 7. Security considerations

### 7.1 RBAC (exact verbs)

| Resource(s) | Verbs | Why |
|---|---|---|
| `agents.weftplane.io/agentreleases, mcpartifacts` | get, list, watch, update, patch | reconcile + finalizer + status |
| `agents.weftplane.io/agentreleases/status, mcpartifacts/status` | get, update, patch | status subresource writes |
| `agents.weftplane.io/agentdefinitions, agentskills, agentsprompts` | get, list, watch, update, patch | reconcile status only; update needed for finalizer-less object status writes |
| `agents.weftplane.io/agentdefinitions/status, agentskills/status, agentprompts/status` | get, update, patch | status subresource writes |
| `agents.weftplane.io/agentpolicies, agentfleets, agentworkflows` | get, list, watch | referential reads; **no writes** (Gate/Fleet own status) |
| `agents.weftplane.io/sandboxruns` (when `sandbox.enabled`) | get, list, watch, update, patch | SandboxRun reconcile + teardown finalizer |
| `agents.weftplane.io/sandboxruns/status` (when `sandbox.enabled`) | get, update, patch | SandboxRun condition writes |
| `agents.weftplane.io/agentdefinitions` (when `sandbox.enabled`) | create, patch | SSA-apply the run's `run-def` AgentDefinition into `wp-sbx-{runId}` |
| `apps/deployments`, `services`, `configmaps` (namespaced) | get, list, watch, create, update, patch, delete | custom-agent + MCP rendering (SSA + cleanup) |
| `api.kagent.dev/agents, agenttemplates, modelconfigs, remotemcpservers, harnesses, egresspolicies` | get, list, watch, create, update, patch, delete | **only when the kagent adapter is enabled** (split `ClusterRole`, chart-gated) |
| `events.k8s.io/events` | create, patch, update | event recording |
| `""/events` (core group) | create, patch, update | controller-runtime's leader-election EventRecorder writes core-group events — required alongside the leases rule |
| `coordination.k8s.io/leases` | get, create, update | leader election |
| `""/serviceaccounts` | get | validating webhook ServiceAccount-existence check (§3.4) |
| `authentication.k8s.io/tokenreviews`, `authorization.k8s.io/subjectaccessreviews` | create | `/metrics` authentication and authorization (`filters.WithAuthenticationAndAuthorization`); both are cluster-scoped APIs, so cluster-scoped mode carries the rules on the operator `ClusterRole` and namespace-scoped mode renders a dedicated `<fullname>-metrics-auth` `ClusterRole` + `ClusterRoleBinding` |
| non-resource URL `/metrics` | get | Lets the operator ServiceAccount scrape its own `/metrics` after the TokenReview/SubjectAccessReview delegation allows it; any other scraper still needs its own `nonResourceURLs: ["/metrics"]` `get` grant |
| `secrets` | **none** | No user Secret reads/writes by the Operator. Secret values are resolved by kubelet (`secretKeyRef` → env/volume) or by the runtime (kagent `ModelConfig.apiKeySecret`); chart-mounted infra TLS material (webhook serving cert, registry CA, operator SPIFFE identity, Gateway internal CA) is not API Secret access. |
| `""/secrets` (when `gatewayLease.enabled`) | create, update, patch | **write-only** lease refresh for `wp-gw-lease-*` Secrets stamped `weftplane.io/runtime-maintained=true`; no `get`/`list`/`watch`, never reads tokens back (§7.5) |
| `""/secrets` (when `sandbox.enabled`) | get, list, watch, create, patch | sanctioned sandbox copy exception (§4.12): copy run-scoped `wp-sbx-{runId}-lease`/`-ingest` Secrets into `wp-sbx-{runId}`; no update/delete, contents never logged |
| `""/namespaces` (when `sandbox.enabled`) | get, list, watch, create, delete, patch | SandboxRun provision, TTL expiry, teardown, orphan sweep |
| `networking.k8s.io/networkpolicies` (when `sandbox.enabled`) | get, list, watch, create, update, patch, delete | sandbox `egress-allowlist` NetworkPolicy |
| `""/resourcequotas, limitranges` (when `sandbox.enabled`) | get, list, watch, create, update, patch, delete | sandbox quota/limit children |

RBAC scope is chart-gated and mode-dependent: cluster-scoped installs (`watchNamespaces` empty) render `ClusterRole` + `ClusterRoleBinding` for the resources above (the split kagent `ClusterRole` is separate); namespace-scoped installs render per-namespace `Role` + `RoleBinding` for each watched namespace (with the gateway lease write-only rule folded in; `sandbox.enabled` requires cluster-scoped mode), plus the dedicated `<fullname>-metrics-auth` `ClusterRole` + `ClusterRoleBinding` for the cluster-scoped TokenReview/SubjectAccessReview calls. There are no cluster-scoped writes except the sandbox namespace lifecycle and its namespaced children (plus the create-only `TokenReview`/`SubjectAccessReview` calls for `/metrics` authn/authz). ServiceAccount and RoleBinding *creation* in `wp-*` namespaces is platform-controlled (Core-owned namespace lifecycle; Gate policy denies cluster-admin-flavored RoleBindings to namespace-local ServiceAccounts), so a release writer cannot mint privileges via `serviceAccountName`.

### 7.2 Webhooks: TLS, certs, fail-closed operation

- Serving cert: chart-generated self-signed CA + leaf cert stored in the `<fullname>-webhook-cert` `Secret` as a regular chart resource. The pair is minted once on first install and reused verbatim on upgrades; rotation is explicit — delete the Secret and upgrade/apply, and the next render mints a fresh pair atomically (certwatcher reloads the leaf from the mounted Secret). There is no rotation CronJob and no cert-manager requirement. CA pinning in the `WebhookConfiguration` via `caBundle` matches the Secret pair.
- **failurePolicy: Fail on both Operator and Gate webhook configurations** — write-path availability is therefore part of Operator availability: HA (≥2 replicas, `PodDisruptionBudget` minAvailable 1) is the recommended posture *whenever webhooks are enabled*. Documented tradeoff: standalone users who cannot afford write-path coupling may disable the validating webhook (chart value), leaving CEL-only validation — this **fail-open on bootstrap** is explicit and recorded in the compatibility matrix (§9.6). Gate's webhook is never disableable (it is the enforcement point).
- The Operator webhook validates **only** structure and in-namespace referential integrity — the response can leak no policy or registry information, so the TLS endpoint is safe for any writer.
- **Webhook ships with the release (since chart 1.0.2):** the `ValidatingWebhookConfiguration` and cert Secret are regular chart resources rendered together; no readiness-gated post-install/post-upgrade hook or job exists. The operator namespace is always excluded from `namespaceSelector` (§3.4 rule 4), the install creates no `agents.weftplane.io` children, and the apiserver retries transient webhook connection errors while the pod starts. `helm template` without cluster access renders a throwaway cert; `install/upgrade --dry-run` against the cluster previews the stored pair.

### 7.3 Image and bundle pulls: digest-only

All OCI pulls (manifest, config, bundle layers) are **by digest, never by tag** (CEL-guaranteed references). Policy pre-verified digests are Gate's concern (allowlists); the Operator's contribution is that *no code path can resolve a mutable tag*. Pull credentials come only from `imagePullSecrets` references resolved by kubelet / containerd — the Operator process itself needs no registry credentials for public mirrors, and bundle pulls ride the same `imagePullSecrets` (§9.1).

### 7.4 No secret material in rendered output

- `ConfigMap`s rendered by the custom-agent adapter contain instructions, schemas, and **plain-data values only**; every secret path is `valueFrom.secretKeyRef` on the pod spec (kubelet-resolved).
- CEL (in-schema) + the validating webhook (defense-in-depth) reject secret-shaped keys in free-form string maps (§4.1 rule 1). The predicate list is a published constant; additions are additive (no breakage).
- The Operator never logs values; events carry names and digests, never rendered content.
- Gateway lease tokens live only in runtime-maintained `wp-gw-lease-<release>` Secrets (§7.5); they are never placed in rendered child specs, ConfigMaps, status, events, or logs, and are excluded from the rendered digest-set. Rendered children carrying `weftplane.io/runtime-maintained=true` or a Secret named `wp-gw-lease-*` are rejected as `SyncFailed reason=RuntimeMaintainedSecret`.

### 7.5 Network policy and internal transport

The chart ships a **default-deny NetworkPolicy** for the operator pod whose egress and webhook ingress are **fail-closed by default**: the CIDR knobs are explicit lists defaulting to `[]` (`networkPolicy.allowEgressCIDRs`, `networkPolicy.apiserverIngressCIDRs`) with explicit `allowAny` opt-in booleans defaulting to `false` (`networkPolicy.allowAnyEgress`, `networkPolicy.allowAnyApiserverIngress`), and `networkPolicy.apiserverPodPorts` defaults to `[]`. Empty/false renders no rule for that peer, leaving only cluster DNS egress (UDP/TCP 53 to `kube-dns` pods in `kube-system`) and a metrics/health-port ingress rule; that ingress rule has no `from` selector and is **intentionally open to any source** so kubelet probes (from node IPs) and Prometheus scrapes work — the chart has no metrics-ingress CIDR knob, so narrower source restriction is external cluster policy. When configured, explicit allows cover kube-apiserver (8443/443), the OCI registry (443, plus `networkPolicy.registryPodPort`, default 5000; `0` omits it), the Gateway internal mTLS port (9443, for lease refresh), and the webhook port (from the configured source CIDRs, typically `kube-apiserver`, rendered only when `webhook.enabled` and `apiserverIngressCIDRs`/`allowAnyApiserverIngress` are set). Each CIDR list entry must be a strict `<ip>/<prefix>` string: IPv4 four decimal octets 0–255 with prefix 0–32; IPv6 1–4-hex-digit groups, at most one `::`, exactly 8 groups without `::` and fewer than 8 with `::`, prefix 0–128; no whitespace or zone. Malformed entries fail the render; duplicates collapse. Catch-all entries (prefix length 0 for either family — any `<addr>/0`, not only `0.0.0.0/0`/`::/0`) are rejected unless the corresponding `allowAny*` opt-in is `true` (the error names the flag); `allowAnyEgress`/`allowAnyApiserverIngress` opt into rendering `0.0.0.0/0` (development only) and accept catch-all entries. `allowAnyEgress`, `allowAnyApiserverIngress`, and `webhook.enabled` must be booleans — a string `"true"` fails the render. Because NetworkPolicies match **POST-DNAT** destinations, `networkPolicy.apiserverPodPorts` (default `[]`, render-time validated integers 1..65535) additionally renders TCP egress rules for the kube-apiserver **pod/node** port for each egress destination CIDR, only when ports AND an egress destination (`allowEgressCIDRs` non-empty or `allowAnyEgress=true`) are present: on CNIs that DNAT the apiserver Service (`:443`) to `nodeIP:6443` (e.g. Calico/Canal), an allow-443-only policy never matches and leader-election/watch traffic stalls — configure `[6443]` there and pin `allowEgressCIDRs` to the node/pod destination IPs, not just the Service VIP; leave `[]` on CNIs that preserve destination port 443. The Operator participates in internal mTLS with a per-component identity (SPIFFE-style, platform CA) whenever it calls sibling services: the kube-apiserver, the OCI registry, and — for lease refresh — the Gateway on 9443 (mTLS identity `sa/operator`). The operator pod runs with the hardened securityContext of §9.2.

**Gateway lease refresh (implemented; chart default off).** When `gatewayLease.enabled`, the chart mounts the operator SPIFFE client cert/key (`gatewayLease.clientSecret`) and Gateway internal CA (`gatewayLease.caSecret`) read-only under `/etc/wp-gateway-lease/{client,ca}` and passes `--gateway-lease-endpoint`, `--gateway-lease-cluster`, `--gateway-lease-client-cert`, `--gateway-lease-client-key`, and `--gateway-lease-ca`; the flags are all-or-none and fail-fast at startup. For each Gateway-provider release (main definition or sub-definition), `AgentReleaseReconciler` calls the Gateway internal mTLS Connect JSON surface `POST /weftplane.gateway.v1.LeaseService/Refresh` (`Connect-Protocol-Version: 1`, `Content-Type: application/json`, `Accept: application/json`) with `release_ref` `{cluster}/{namespace}/{name}`, `release_digest` (`sha256:<64 hex>`), and `audiences: []`, then SSA-applies the per-release Opaque `Secret wp-gw-lease-<release>` in the release namespace with key `token`, annotation `weftplane.io/runtime-maintained: "true"`, and a controller ownerRef to the release. The controller requeues every 10 minutes for Gateway-provider releases; the Gateway owns token validity (`expires_at` is not trusted by the operator). Tokens are never logged or returned in errors and never read back by the operator. A refresh failure (refresher unconfigured, Gateway error, or empty token) sets `AgentRelease` condition `LeaseRefreshFailed=True` (`reason=LeaseRefreshFailed`, Warning event, sanitized message) while rendered children still apply; a successful refresh sets `LeaseRefreshFailed=False` (`reason=LeaseRefreshed`) and non-Gateway releases remove the condition. Only the lease loop may write runtime-maintained Secrets: rendered children carrying `weftplane.io/runtime-maintained=true` or named `wp-gw-lease-*` fail `SyncFailed reason=RuntimeMaintainedSecret`, and the rendered-children digest-set (§5.5) excludes runtime-maintained Secrets. The chart grants write-only Secret RBAC (`create`/`update`/`patch`, never `get`/`list`/`watch`) only when enabled (§7.1). Adapters consume the Secret: custom-agent mounts it read-only at `/var/run/wfp/lease` (key `token`) and sets `WFP_GATEWAY_TOKEN_FILE=/var/run/wfp/lease/token` for every unit; kagent binds it as `ModelConfig.apiKeySecret`/`apiKeySecretKey` with `baseUrl` set to `adapters.kagent.gatewayEndpoint`. The agent-runtime's `message/send` and `eval/invoke` read the token file (`WFP_GATEWAY_TOKEN_FILE`, then `WP_LEASE_FILE`, default `/var/run/wfp/lease/token`), call Gateway `/v1/infer` with a Bearer token and the camelCase request contract (`model`, `system`, `messages`, `maxTokens`, optional `temperature`/`topP`), extract text from the common OpenAI/Anthropic/Responses response shapes, and fail closed for non-Gateway providers, missing/malformed tokens, or unsupported streaming. Platform enablement requires externally provisioned operator SPIFFE identity (`sa/operator`) and Gateway internal CA Secrets — this chart does not mint them.

**Egress for rendered agents.** Every rendered agent path ends with exactly one named egress enforcer: kagent-path agents use kagent `EgressPolicy` objects (`egressPolicyRefs[]`), and custom-path agents gain egress to the Gateway; `MCPArtifact` egress intent maps onto these (§4.3).

**Routing hints.** `modelProfile` routing hints compile into Gate's runtime-policy document.

### 7.6 Agent-side constraints on rendered manifests (binding)

Rendered manifests (and the CRs that produce them) must respect the Weft Agent's restricted ServiceAccount:

1. The Weft Agent SA is restricted to `wp-*` namespaces, **no secret reads, no cluster-scoped writes** — the Operator therefore renders nothing that would require the agent to read a Secret or write outside `wp-*` namespaces: children are always namespaced, and secret material only ever appears as `secretKeyRef` or as a kubelet-mounted Secret volume (e.g. the gateway lease Secret), never in rendered manifests.
2. Rendered manifests are **validated against the published CRD schemas before SSA-apply** (by Weft Agent). The Operator keeps CRD schemas the single source and publishes them as chart artifacts for exactly this pre-validation.
3. Desired-state revisions are **monotonic per cluster** (§5.6): the agent rejects regressions; the Operator exposes `status.revision` and `appliedFleetRevision` to make that check possible.

### 7.7 GitOps render verification

Digest-set determinism (§5.5) + Fleet's cosign signature over rendered bundles + Weft Agent verification before apply. The Operator's own reconciliation is *not* a trust boundary (it renders from CRs that already passed admission); the trust boundary is admission (Gate, fail-closed) and the delivery channel (Fleet signature verification).

### 7.8 Supply chain

The Operator image (`ghcr.io/weftplane/weftplane-operator`), agent-runtime (`ghcr.io/weftplane/agent-runtime`), and bundle-puller (`ghcr.io/weftplane/bundle-puller`) images are multi-arch, **keyless cosign-signed, with SPDX JSON SBOM and SLSA-lite provenance attestations (verified in-workflow)**; the OCI chart is keyless cosign-signed and each release creates a GitHub release with the chart package attached (shared `component-release.yml` workflow in `weftplane/weftplane`, invoked by `.github/workflows/release.yml`). The chart records the expected digest, and the installer verifies before install. Dependencies are vendored Go modules with `govulncheck` in CI. The Operator itself pulls *its* runtime inputs only from the API server and the OCI registry — it has no other egress (§7.5).

## 8. Testing strategy

| Suite | Tooling | Covers |
|---|---|---|
| **Schema contract tests** | pure Go + YAML fixtures | Schema round-trip (YAML → Go → YAML byte-identical, proving generated types match this document); every CEL rule exercised (accept + reject fixtures per rule, incl. secret-shape rejection and digest format); printer columns present; structural-schema validation passes `kubeconform`. |
| **envtest per controller** | controller-runtime `envtest` (opt-in `-tags envtest`; requires `make test-envtest` / `KUBEBUILDER_ASSETS`, not part of default `go test ./...`) | Full reconcile loops for the controllers (5 core + opt-in `SandboxRun`): create → SSA children → status; scale; rollback; finalizer drain incl. stuck-drain force-delete; ownerRef/GC; `observedGeneration` + condition matrix assertions; SSA conflict injection (pre-applied conflicting field manager ⇒ `SyncFailed`, no silent overwrite); SandboxRun provisioning (quota/limit/netpol/definition/lease-Secret copies), wall-clock TTL expiry, teardown drain, and orphan sweep. |
| **Webhook tests** | envtest + real HTTPS server | fail-closed behavior (webhook down ⇒ create denied); referential checks; self-exclusion namespaceSelector; cert rotation without downtime; status-subresource UPDATE handling skipping external reads and release digest/annotation checks while retaining fleet-revision and pure DAG/secret-shape checks. |
| **Adapter unit tests** | pure Go | `Define` determinism (render twice ⇒ identical bytes); kagent mapping table (§4.10) fixture-per-row; custom-agent pod spec correctness (secretKeyRef only, securityContext, no timestamps); Gateway lease mounts/`ModelConfig` binding and fail-closed unset-endpoint/`apiKeySecretRef`/`baseUrl` refusals. |
| **Gateway lease + runtime tests** | pure Go + TLS/`httptest` | mTLS Connect client path/headers/body and sanitized failures; lease Secret apply/requeue/condition/event, digest-set exclusion, and reserved-child rejection; runtime token reader, `/v1/infer` camelCase request, provider response shapes, redirect refusal, and fail-closed non-Gateway providers. |
| **kagent e2e (pinned)** | kind + pinned kagent release | Release → kagent `Agent`/`ModelConfig`/`RemoteMCPServer` exist and are Ready; sub-agent → `AgentTemplate`; skills via `ArtifactSource.oci`. **Nightly drift job** runs the same suite against kagent `main` and files a diff (mitigation for the §10 kagent-churn risk). |
| **Chaos** | envtest + fault injection | adapter missing (`AdapterMissing`); CRD absent (operator must log + degrade, not crash-loop); registry unreachable (cache-hit render OK, cache-miss ⇒ degraded, never tag re-resolution); apiserver partition mid-SSA. |
| **Performance** | kind + prometheus | p95 CR→child < 5 s warm (100 releases, 4 workers); cold-cache distribution; queue-stall test: 1 poisoned + 99 good releases ⇒ good p95 unaffected (§6.5). |
| **GitOps compat** | Argo CD + Flux test apps on kind | CR-only apply flow end-to-end; pre-rendered digest-set verification dry-run. |

Contract-test gate: a release may not cut if a consumer's contract tests fail — the schema fixtures live in this repo and are consumed by Core/CLI/Gate test suites.

The envtest suites are guarded by the `envtest` build tag and skip unless `KUBEBUILDER_ASSETS` is set; run `make test-envtest` (which downloads the binaries and sets the variable) or pass `KUBEBUILDER_ASSETS=... go test -tags envtest ./internal/controller/...` explicitly.

## 9. Deployment and operations

### 9.1 Helm chart (standalone-first)

```yaml
# chart values (abridged; full contract in chart/values.yaml)
replicaCount: 1
image: { repository: ghcr.io/weftplane/weftplane-operator, tag: "", digest: "" }   # "" tag ⇒ chart appVersion; non-empty digest ⇒ repository@digest
adapters:
  customAgent:
    enabled: false
    pullerImage: ""                       # inline digest-pinned name@sha256:<64 hex>, or repository + pullerImageDigest
    pullerImageDigest: ""                 # optional sha256:<64 hex>; renders repository@digest
    runtimeImage: ""
    runtimeImageDigest: ""                # optional sha256:<64 hex>; shared by custom-agent, Harness, and SandboxRun
    gatewayEndpoint: ""                   # Gateway endpoint for provider: Gateway profiles (empty fails closed)
  kagent:
    enabled: false
    harnessName: weftplane-default        # default Harness rendered into the release namespace
    workerPool: { enabled: true, name: weftplane-workers, sandboxClass: gvisor, workerImageDigest: "" }
    gatewayEndpoint: ""                   # Gateway endpoint for provider: Gateway profiles (empty fails closed)
gatewayLease:
  enabled: false                          # §7.5 lease-refresh loop; requires external operator SPIFFE + Gateway CA Secrets
  endpoint: ""                            # https URL of Gateway internal mTLS Connect surface (:9443)
  clusterName: ""                         # cluster segment of release_ref {cluster}/{namespace}/{name}
  clientSecret: ""                        # external operator SPIFFE identity Secret (sa/operator)
  clientCertKey: tls.crt
  clientKeyKey: tls.key
  caSecret: ""                            # external Gateway internal CA Secret
  caKey: ca.crt
sandbox:
  enabled: false                          # opt-in SandboxRun controller (Cluster-scoped mode only)
  gatewayEndpoint: ""                     # empty fail-closes sandboxes at provision
registry:
  allowedHosts: []                        # bundle-pull host allowlist; any other host fails closed
  caSecret: ""                            # TLS trust for private-registry bundle pulls
policy:
  source: none      # gate | none — gate requires PolicyCompliant=True before rendering (§4.11)
webhook:
  enabled: false    # full platform installs should enable; failurePolicy: Fail is binding (§3.4)
  failurePolicy: Fail
  namespaceExclude: weftplane-system
  certValidityDays: 365
networkPolicy:        # default-deny; egress/webhook ingress fail-closed, metrics/health ingress intentionally open to any source
  enabled: true
  allowEgressCIDRs: []          # strict <ip>/<prefix> list; [] renders no egress ipBlock rule; prefix-/0 entries need allowAnyEgress
  allowAnyEgress: false         # boolean opt-in: 0.0.0.0/0 egress + catch-all entries (development only; string "true" fails)
  apiserverIngressCIDRs: []     # strict <ip>/<prefix> list for webhook ingress; [] renders no apiserver ingress rule; prefix-/0 needs allowAnyApiserverIngress
  allowAnyApiserverIngress: false  # boolean opt-in: 0.0.0.0/0 webhook ingress + catch-all entries (development only; string "true" fails)
  registryPodPort: 5000
  apiserverPodPorts: []         # e.g. [6443] on post-DNAT CNIs (Calico/Canal)
watchNamespaces: [] # empty ⇒ cluster-scoped; set ⇒ namespaced RBAC only for these namespaces
crdUpgrade:
  enabled: true     # pre-upgrade CRD schema-diff gate (§9.5)
resources: { requests: {cpu: 100m, memory: 128Mi}, limits: {cpu: "1", memory: 512Mi} }
```

Install: `helm install weftplane-operator oci://ghcr.io/weftplane/weftplane-operator --namespace weftplane-system`. The CRDs ship in the same chart (CRD lifecycle annotations so upgrades are explicit). Since chart 1.0.2 the `ValidatingWebhookConfiguration` and its `<fullname>-webhook-cert` Secret ship as regular chart resources created with the release (no readiness-gated post-install/post-upgrade hook or job); the pair is minted once and reused on upgrades, and rotation is the explicit delete-Secret-then-upgrade procedure (§7.2). `gatewayLease.enabled` requires externally provisioned operator SPIFFE identity (`sa/operator`) and Gateway internal CA Secrets; the chart mounts them read-only and grants write-only lease-Secret RBAC (§7.5). Standalone installability: this single install is the whole Operator product.

### 9.2 SecurityContext, certs, HA

- Pod: `runAsNonRoot: true, runAsUser: 65532, readOnlyRootFilesystem: true, allowPrivilegeEscalation: false, capabilities.drop: [ALL], seccompProfile.type: RuntimeDefault`; tmpMount at `/tmp`. No user-Secret volumes: chart mounts only infra TLS material read-only (webhook serving cert, registry CA when configured, and operator SPIFFE client cert/key + Gateway internal CA when `gatewayLease.enabled`).
- Certs: §7.2 — chart CA + leaf stored in `<fullname>-webhook-cert`, regular chart resources; explicit rotation by deleting that Secret and upgrading (certwatcher reloads the leaf); no CronJob; cert-manager optional.
- HA: 2 replicas, leader-elected controllers, both webhook replicas serving; `PodDisruptionBudget` minAvailable 1. Webhook latency budget 5 s timeout, so a single replica loss is a non-event.

### 9.3 Metrics, alerts, SLOs

- `/metrics` (controller-runtime + Go runtime + per-adapter render histograms `weftplane_operator_render_duration_seconds{adapter,reason}`).
- SLO: p95 < 5 s CR-accepted→child-created, warm. Alert rules shipped: `SyncFailed` ratio, render-duration p95 breach, webhook error rate, queue depth.
- Reconcile-error budget burn maps to `SyncFailed{reason}` labels so ops can distinguish policy blocks (`PolicyBlocked` — expected) from render failures (bugs).

### 9.4 Resource footprint

Operator: per replica 100m/128Mi requests (1 CPU / 512Mi limits) — negligible even at the recommended 2 replicas. **Multi-cluster note:** where a workload cluster *also* runs Gate for defense-in-depth admission, that adds a Gate deployment per cluster — the enforcement point remains the management-cluster pre-flight, so per-cluster Gate is **optional** and its cost (≈ 2 × 250m/256Mi) is booked to the Gate chart, not the Operator's. The Operator chart must not assume Gate is present.

### 9.5 Upgrade / downgrade

v1alpha1 has no conversion webhook: schema changes within v1alpha1 may break between minors and are called out in release notes. The chart's CRD apply is explicit (`helm.sh/resource-policy: keep` on CRDs + pre-upgrade job that diffs schemas and refuses unsafe downgrades: fields removed or re-typed ⇒ operator must run a migration note path). The pre-upgrade diff also flags populated `AgentWorkflow` CRs as *inert but present* (§4.8 — the future-controller `workflow-ack` requirement). Status is forward-compatible: unknown conditions are ignored by readers (metav1.Condition semantics).

### 9.6 GitOps compatibility matrix

Tested and documented per release: Argo CD (Server-Side Apply on/off), Flux (kustomize SSA), plain `kubectl apply`, Weft Agent SSA — each against the webhook-enabled and webhook-disabled chart modes. No flow may require a webhook-only default (§2.1). The matrix documents the startup window inherent in the regular-resource VWC shipping with the release (no hook-based readiness gate; apiserver retries absorb transient pod-start connection failures, and the operator namespace is excluded, §7.2), the explicit delete-Secret-then-upgrade cert rotation procedure (§7.2/§9.2), and the tested webhook-disabled CEL-only degradation.

## 10. Risks

| # | Risk | Impact | Mitigation |
|---|---|---|---|
| 1 | **kagent API churn** (v1alpha3, fast-moving) | Adapter rework | Adapter interface isolation (§5.2); pin per release; nightly drift job (§8); custom-agent adapter as permanent fallback. |
| 2 | kagent `Harness`/`substrate` prerequisites (workerPool, snapshotPolicy) complicate the standalone story | Standalone demo blocked | Chart supplies a default Harness; adapter fails closed with actionable event (§5.3). |
| 3 | Cold-cache OCI pulls breach the 5 s SLO on first render | SLO miss | SLO scoped warm; cold path separately measured; metadata cache; async pull with `Progressing` condition. |
| 4 | `failurePolicy: Fail` couples CR write availability to Operator availability | Write-path outages | HA + PDB; documented opt-out (§7.2) for standalone CEL-only mode; self-namespace exclusion prevents self-lock. |
| 5 | SSA field-ownership conflicts with GitOps tools / Weft Agent | Flapping children | Field-manager hygiene (claim only rendered fields); conflict tests in CI; digest-set mismatch surfacing (§5.5). |
| 6 | Secret-shape CEL predicate bypassed by novel key names | Secret leakage into CRs | Defense-in-depth webhook check; review in Gate admission; documented predicate constants. |
| 7 | Multi-writer status conditions (Gate writes PolicyCompliant on Operator-owned kinds) | Clobbering | Strict ownership: each condition type has exactly one writer (§4.11); status patches are condition-scoped. |
| 8 | `stdio` MCP servers unsupported on the kagent adapter | Feature gap | Referenced-not-deployed seam (§4.3); the kagent adapter fails closed with the `StdioUnsupported` render-refusal reason; the custom-agent adapter renders stdio command/args config (§4.10). |

## 11. Limitations and deferred work

| Item | Status |
|---|---|
| `stdio` MCP servers on the kagent adapter | Unsupported — the adapter fails closed with the `StdioUnsupported` render-refusal reason (§4.10). Use the custom-agent adapter, which renders stdio command/args config. |
| `AgentWorkflow` execution | No controller in v1; CRs are accepted and inert (§4.8). An execution engine is post-v1 work. |
| Gateway lease-refresh loop | Implemented (§7.5): operator mTLS Connect client, per-release lease Secret apply/requeue/condition/event and reserved-child rejection, adapter lease mounts/`ModelConfig` binding, and agent-runtime token reader + `/v1/infer`. Chart default `gatewayLease.enabled=false`; enabling requires externally provisioned operator SPIFFE identity (`sa/operator`) and Gateway internal CA Secrets, which this chart does not mint. |
| Mutating webhook / cluster-state defaults | Deferred — not implemented in v1alpha1; all defaults are structural-schema defaults (§3.4). A mutating webhook is deferred to v1beta1 if computed defaults become necessary (§12). |
| `v1beta1` conversion webhook | Deferred — not implemented in v1alpha1; sketched in §12 for a future `v1beta1` conversion. |

## 12. Design decisions

| Decision | Rationale | Alternatives |
|---|---|---|
| **Digest-mandatory references; channels resolve at write time only** | Reproducibility; rollback-by-digest; no runtime tag re-resolution (§5.4) | Tag-with-runtime-resolution (rejected: non-reproducible, breaks §5.5 digest-set) |
| **No mutating webhook in v1alpha1; defaults via structural schema defaulting** | One less write-path dependency; CEL + structural schemas cover the need | Mutating webhook for computed defaults (deferred to v1beta1 if needed) |
| **Single Operator validating webhook, `failurePolicy: Fail`, independent of Gate's** | Fail-closed admission is binding; independence because Kubernetes does not order webhook configurations | Merging into Gate's webhook (rejected: breaks standalone installability and Gate ownership of policy) |
| **GitOps bootstrap may be CEL-only (webhook optional)** | GitOps must not depend on a not-yet-ready pod; explicit opt-out (§3.4) | Mandatory webhook (rejected: bootstrap deadlock without extra machinery) |
| **`provider` is an open string validated by adapters, not a CEL enum** | v1alpha1 extensibility (new providers without schema break); adapters fail closed on unmapped | CEL enum (rejected: schema churn per provider) |
| **`v1beta1` conversion webhook: `storage v1beta1`, `v1alpha1` served via conversion; status-only migration (conditions/fields 1:1) — deferred; not implemented in v1alpha1** | Preserves the declared `v1alpha1` → `v1beta1` path | Direct v1 with no beta (rejected: the declared path requires a conversion step) |
| **Policy-gating via condition-wait + explicit `policy.source=gate\|none`** | "Operator waits, does not interpret" + standalone installability | Operator calls Gate API (rejected: new dependency, violates hub-and-spoke) |
| **Condition matrix is per-kind (Placed/Verified not on all kinds)** | The condition set is a vocabulary, not a per-kind mandate; meaningless conditions erode trust (§4.11) | All-4-on-all (rejected: permanent-noise conditions) |
| **Operator pulls only OCI manifest+config on hot path; payload layers at runtime** | 5 s SLO; kagent skills natively digest-pinned (§5.2) | Full pull at reconcile (rejected: latency, memory) |
| **Webhook optional for standalone CEL-only mode** | Write-path availability tradeoff, explicit | — |
| **Sub-agent cycle detection: CEL 1-level + webhook-level graph check** | CEL can't do transitive graphs cheaply | Controller-only check (weaker feedback) |
| **Monotonic `status.revision` + `appliedFleetRevision`; regression denial via webhook when fleet-revision present** | Desired-state regressions must be impossible (§5.6) | Trust generation alone (insufficient: status-only updates and multi-writer applies) |

**`v1beta1` conversion sketch (deferred; not implemented in v1alpha1):** at `v1beta1`, storage moves to `v1beta1`; `v1alpha1` remains served via a conversion webhook (deployment in the operator chart, `failurePolicy: Fail`, same cert machinery as §7.2). Conversion is mechanical: spec fields are name-preserving; status conditions migrate 1:1; removed/renamed `v1alpha1` fields get explicit deprecated shims at `v1alpha1` EOL, with the changes called out in release notes. The webhook is horizontal-ready (no per-namespace state) and shares the operator's HA posture. Nothing in the `v1alpha1` schemas above may assume conversion exists — round-trip tests must keep `v1alpha1` self-consistent. No conversion webhook is deployed or configured in v1alpha1.
