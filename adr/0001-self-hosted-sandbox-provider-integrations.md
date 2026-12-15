# ADR-0001: Self-Hosted Sandbox Provider Integrations (CubeSandbox, OpenSandbox, Kubernetes agent-sandbox)

- Status: Proposed
- Date: 2026-12-14
- Deciders: <to be assigned>
- Related: `internal/machinepool/providers/provider.go`, `internal/machinepool/catalog.go`, `docs/machines/providers/overview.mdx`

## Context

Omnara manages agent machines through a uniform `providers.Provider` /
`providers.Definition` abstraction (`internal/machinepool/providers`). Fourteen
providers are implemented today. Every provider follows the same shape:

1. Provision an external resource idempotently (retries must never create a
   duplicate sandbox), tagged with Omnara ownership metadata.
2. Bootstrap the `omnarad` daemon inside it via the shared managed-launcher
   shell prelude; the daemon then dials the control plane over WebSocket and
   the machine becomes a generic Omnara machine regardless of provider.
3. Support inspect, delete (404 treated as success), connection checks, and
   optionally runtime-state observation (`RuntimeStateObserver`) and wake
   (`MachineWaker`, which gates `sleep_after_ms`).

Demand is increasing for **self-hosted** sandboxes that run inside the
customer's own infrastructure. Three open-source candidates were evaluated
against the provider contract. All external facts below were verified against
upstream documentation, OpenAPI/proto specs, and source on 2026-12-14.

### Candidates

| | CubeSandbox | OpenSandbox | agent-sandbox |
| --- | --- | --- | --- |
| Repository | `TencentCloud/CubeSandbox` | `opensandbox-group/OpenSandbox` | `kubernetes-sigs/agent-sandbox` |
| Version observed | v0.9.0 | release-1.3.0 | v1.0.x, API `agents.x-k8s.io/v1beta1` |
| Governance | Tencent open source | LF Projects / AAIF (Alibaba-origin) | Kubernetes SIG Apps (official) |
| Control plane | Self-hosted REST server | Self-hosted REST server | **None — the Kubernetes API is the control plane** |
| Wire protocol | E2B-compatible REST + envd Connect-RPC | Proprietary v1 REST + `execd` SSE/REST | Sandbox CRDs + `sandboxd` gRPC/REST |
| Isolation | Firecracker microVM only | gVisor / Kata / Firecracker (three backends) | Any RuntimeClass (gVisor, Kata, Firecracker examples) |
| Warm start | CoW snapshot fork, <60 ms | Warm pools; Fast Sandbox Firecracker P50 64 ms | `SandboxWarmPool` CRD, millisecond claim |
| Auth model | Optional static key or webhook callback | Optional static `OPEN-SANDBOX-API-KEY` | Kubernetes RBAC / kubeconfig |
| License | Apache-2.0 | Apache-2.0 | Apache-2.0 |

### Verified protocol fit against the provider contract

**CubeSandbox** is wire-compatible with E2B and already has two precedents in
this repository: `novita` and `superserve` are independent forks of the `e2b`
provider adapted to E2B-family APIs. Its OpenAPI accepts the E2B
host-keyed network transform map (machine-token header injection), the
`/v2/sandboxes` lifecycle, metadata filtering, and Connect-RPC envd process
calls. Known gaps versus our `e2b` client: no `/v2/templates` or
`/default-templates` routes (use v1 `GET /templates/{id}`), no E2B-shaped
`egress_proxy`, and hard-coded `https://api.<domain>` addressing that requires
an explicit `api_base_url` configuration (same pattern as the `docker`
provider). One unverified call, envd `Process/List`, has an existing fallback:
the symfile-lock launcher guard already prevents duplicate daemons.

**OpenSandbox** exposes a proprietary but regular lifecycle API
(`/v1/sandboxes`, async `Pending → Running` with eight explicit states,
`renew-expiration` using an absolute timestamp, `pause`/`resume`, metadata
filters, endpoint descriptors with per-sandbox dynamic headers). Its data
plane is `execd`: `POST /command` with SSE event streams, `background: true`
detached execution, and per-command `envs`. Endpoints must be re-resolved
after every resume because addresses and tokens change. Fast Sandbox template
mode rejects create-time `env`/`entrypoint`/`resourceLimits`, so daemon
bootstrap must go through `execd`, not the create request. Its lifecycle
server is currently single-active.

**agent-sandbox** is not a service: machines are `SandboxClaim` resources
adopting pre-warmed Sandboxes from a `SandboxWarmPool`, with
`SandboxTemplate` fixing the PodSpec. Deterministic claim names make
idempotent provisioning a natural Kubernetes create-or-get. Daemon injection
must use the `sandboxd` gRPC `ProcessService.Start` (`ProcessConfig.env_vars`)
because claim-level `env` forces cold starts and forfeits warm-pool
allocation. Suspension (`operatingMode: Suspended`) deletes the Pod while
keeping the Sandbox object and PVCs; processes do not survive, so the daemon
must be re-launched by reconciliation after wake. There is no REST control
plane: even the official Go SDK requires a kubeconfig in every connectivity
mode, which means adding `k8s.io/client-go` to a module that currently has
**zero** `k8s.io/*` dependencies.

### Self-hosting and Kubernetes deployment topologies

Deployment details below were verified against upstream install guides on
2026-12-15. All three targets are self-hosted; none offers a managed SaaS, so
none can back an Omnara Cloud default pool — all are custom-pool integrations.

**CubeSandbox** ships its own full control-plane stack (CubeAPI, CubeMaster,
Cubelet, CubeShim, CubeProxy plus MySQL and Redis) and supports two paths:

- *Bare metal / VM (mature, non-Kubernetes)*: a one-click installer on a
  Linux host with `/dev/kvm` (kernel >= 5.4, root, Docker, >= 8 GB RAM,
  >= 50 GB disk). Ordinary cloud VMs without hardware virtualization use the
  PVM kernel mode. `/data/cubelet` must be XFS (reflink-based CoW snapshots);
  the installer falls back to a loopback XFS image. Produces the E2B-compatible
  REST API on port 3000 and wildcard DNS/TLS via CubeProxy (`*.cube.app`).
- *Kubernetes Helm (preview since v0.6)*: K8s >= 1.24, Helm >= 3.10, a usable
  StorageClass. Control and compute nodes are split by labels
  (`cube.tencent.com/cube-control` / `cube-node`) with a required NoSchedule
  taint on compute nodes; each compute node runs one `cube-node` StatefulSet
  and still requires KVM and an XFS data disk. MySQL/Redis may be built-in or
  external; Cubestor cross-node storage is on by default. Verified on TKE,
  stock Kubernetes, and K3s. Documented preview limitations: pressure-driven
  pod eviction and sandbox interruptions when compute nodes upgrade.

**OpenSandbox** also supports two paths:

- *Single-host Docker (development)*: `uvx opensandbox-server` runs the
  FastAPI lifecycle server locally and provisions sandbox containers through
  the Docker Engine API; no Kubernetes required (Docker Engine 20.10+,
  Python 3.10+).
- *Kubernetes Helm (production)*: K8s >= 1.22, charts versioned with release
  tags. Mandatory install order is `base` (CRDs/RBAC) -> `controller`
  (BatchSandbox/Pool/SandboxSnapshot reconciliation) -> optional
  `fast-sandbox` (Firecracker FastPath DaemonSet, KVM-requiring) ->
  `ingress-gateway` -> `server` -> optional `node-agent`. The server defaults
  to a single active replica (Recreate strategy); general HA is not yet
  available. Persistence defaults to SQLite, with PostgreSQL recommended for
  durable snapshot/template metadata. An API key secret is mandatory for
  non-interactive containers.

**agent-sandbox has no non-Kubernetes path**: it is a CRD controller, so the
Kubernetes API server is its control plane. Installation on K8s >= 1.25
(1.29+ recommended; Gateway API v1.5 needs 1.31) applies `sandbox.yaml`
(core CRDs + controller in `agent-sandbox-system`), `extensions.yaml`
(`SandboxTemplate`/`SandboxClaim`/`SandboxWarmPool`), and the separately
deployed `sandbox-router` (gRPC/REST data-plane proxy). Isolation is not
bundled: gVisor or Kata must be pre-installed and selected via
`runtimeClassName`. It is stateless beyond Kubernetes objects and PVCs and
inherits cluster HA, backup, and RBAC natively. Clients connect via Tunnel
(kubectl port-forward), Gateway API, Direct URL, or in-cluster
ServiceAccount.

| Deployment dimension | CubeSandbox | OpenSandbox | agent-sandbox |
| --- | --- | --- | --- |
| Non-Kubernetes install | One-click bare-metal/PVM script, mature | Single-host `uvx` + Docker | Not possible |
| Kubernetes maturity | Helm, **preview** | Helm, supported, long component chain | Native Kubernetes resource, most mature |
| Control-plane state | Built-in/external MySQL + Redis | SQLite or external PostgreSQL | None (Kubernetes objects + PVCs) |
| Compute node hard gate | KVM + XFS (PVM relaxes the KVM gate) | None for container backends; KVM for Fast Sandbox | None; isolation delegated to RuntimeClass |
| Ingress/data path | CubeProxy wildcard domain + TLS | Ingress Gateway to ClusterIP-only pods | sandbox-router + Gateway API / tunnels |
| Ops profile | Many proprietary components, specialized upgrade flow | Standard Helm but single-active server | Standard Deployment/CRD, reuses existing cluster tooling |

**Worker reachability differs by topology and constrains pool configuration.**
CubeSandbox and OpenSandbox need only outbound HTTPS from the Omnara worker to
one REST endpoint (authenticated by a static API key), matching the existing
`docker` provider's `api_base_url` pattern; the endpoint can be an Ingress or
in-cluster Service. agent-sandbox requires the worker to reach both the
Kubernetes API server (claim lifecycle via kubeconfig or ServiceAccount) and
the sandbox-router (gRPC daemon bootstrap); in-cluster Omnara deployments use
the ServiceAccount path, cross-cluster deployments need a least-privilege
kubeconfig and an exposed router Gateway. In all three, the sandbox's own
egress policy must explicitly allow HTTPS and WebSocket access to
`OMNARA_PUBLIC_API_URL` so `omnarad` can dial home.

## Decision

Adopt a staged, demand-driven integration sequence and invest once in shared
self-hosted provider groundwork before implementing any candidate.

### Sequencing

1. **CubeSandbox — first, schedule proactively.**
2. **OpenSandbox — second, build when the multi-backend or credential-vault
   use case is requested.**
3. **agent-sandbox — opportunistic only; require an explicit customer
   commitment before starting.**

### Shared groundwork (build once, all three benefit)

- Extract a self-hosted provider configuration pattern from the existing
  `docker` provider: explicit `api_base_url`, SSRF endpoint allowlist,
  optional static API key, no hard-coded scheme/host assumptions.
- Generalize the "start a process after sandbox creation" idempotency pattern:
  symfile-lock launcher guard plus reconcile-based relaunch after suspend /
  resume. All three data planes (envd, execd, sandboxd) need it.
- Keep the published custom-image requirements documented once: writable
  `HOME`, POSIX shell with `base64`/`curl`/`sha256sum`, outbound HTTPS and
  WebSocket access to `OMNARA_PUBLIC_API_URL`.

### Per-provider decisions

- **CubeSandbox**: implement as a new `cubesandbox` package forked from `e2b`
  (mirroring `novita`/`superserve`), hand-written REST only, v1 template
  lookup, E2B transform-map token injection, lock-guard fallback for process
  listing. Sleep/wake (`pause`/`resume`) is explicitly phase two.
- **OpenSandbox**: hand-written lifecycle REST plus an `execd` SSE client;
  one bootstrap path through `execd /command` covering all three backends;
  map the eight lifecycle states onto `RuntimeStateObserver`; implement
  `MachineWaker` in the first release since pause/resume is a first-class API.
- **agent-sandbox**: if accepted, isolate `client-go` (and generated CRD
  clients) behind a separate Go module so the main module and shipped
  binaries do not inherit the Kubernetes dependency tree by default. Reuse
  the `process.proto` gRPC contract with our existing gRPC dependencies; do
  not add controller-runtime. Pin `v1beta1` and verify API-group availability
  in `CheckConnection`.

### Cross-cutting rules

- No OpenAPI specification changes are required: pool `provider` is a free
  string and `provider_config` is an open object. Registration is limited to
  the Go catalog/constants, the three frontend registry files, provider
  documentation pages, and `live_test.go` contract tests gated on
  provider-specific environment variables.
- Continue the repository convention of hand-written provider clients.
  Third-party SDKs (including the official agent-sandbox Go SDK and the
  OpenSandbox SDK) are rejected for the core integration; the existing
  `modal-client` dependency remains the sole documented exception.
- Each integration must ship with a `providercontract` live smoke test and a
  documented minimal-RBAC / network-connectivity prerequisite section, since
  all three targets are self-hosted.

## Options Considered

### Option A: Point the existing `e2b` provider at CubeSandbox with no code

Rejected outside temporary validation. It only works behind a specific
gateway/TLS topology (`api.<domain>`, wildcard envd domain), fails template
lookups (`/v2/templates` does not exist), cannot express Cube-specific
configuration, and blocks sleep/wake support.

### Option B: Integrate all three in parallel

Rejected. Fixed registration overhead (catalog, frontend, docs, tests) is
shared, but the data-plane clients are three unrelated protocols, and only
CubeSandbox reuses an existing, twice-proven implementation pattern. Parallel
work would also commit us to the `client-go` dependency decision before any
self-hosted demand validates it.

### Option C: Integrate none; keep BYO machine install as the self-hosted path

Rejected as the sole strategy. The `omnarad` BYO flow requires per-machine
setup and gives no elastic pool, snapshot, or warm-start story, which is the
capability gap these projects address. Remains supported and unaffected.

### Option D: Use the vendors' official SDKs

Rejected by default for consistency and dependency control; specifically
problematic for agent-sandbox, whose SDK pulls client-go v0.37 plus
controller-runtime and `k8s.io/streaming`. Revisit only if hand-written
`execd` SSE or gRPC stream handling proves unreliable in live testing.

## Consequences

- Positive: CubeSandbox delivers a self-hosted microVM option at the lowest
  marginal cost in the codebase (estimated 700–1,000 lines, largely adapted
  from `e2b`/`novita`) with zero new dependency classes. The shared
  groundwork makes the second and third integrations progressively cheaper.
- Positive: the provider catalog gains coverage of the three dominant
  open-source sandbox architectures (E2B-compatible microVM, multi-backend
  sandbox platform, Kubernetes-native CRD) without changing any public API.
- Negative: three new self-hosted configuration surfaces increase support
  burden around cluster networking, TLS domains, and image prerequisites;
  each needs deployment documentation beyond the standard provider page.
- Negative: if agent-sandbox is eventually accepted, even a separate-module
  design adds release, testing, and CVE-maintenance overhead for a Kubernetes
  dependency tree.
- Neutral: none of the three is a hosted SaaS, so none joins the Omnara Cloud
  default-pool path; all are custom-pool, customer-credential integrations.

## Risks and Mitigations

| Risk | Impact | Mitigation |
| --- | --- | --- |
| CubeSandbox envd `Process/List` behaves differently from E2B Cloud | Daemon could be launched twice on retry | Rely on the existing symfile-lock launcher guard; make list failures non-fatal; verify in phase-zero live testing |
| CubeSandbox upstream moves quickly (monthly releases, v0.x) | Wire drift on undocumented endpoints | Depend only on the published E2B-compatibility matrix surface; pin and test against a declared minimum version in `live_test.go` |
| OpenSandbox `execd` detached process dies when the SSE connection closes | `omnarad` cannot stay resident | Phase-zero test of `background: true` survival; fallback to entrypoint injection where the backend allows it (documented backend limitation) |
| OpenSandbox endpoints/tokens rotate after resume | Reconciliation calls hit stale addresses | Never cache endpoint descriptors; re-resolve per operation and after every resume |
| OpenSandbox pause semantics differ per backend (FSB keeps memory; Kubernetes restarts processes; Docker freezes cgroups) | Daemon assumed alive after wake | Treat post-resume daemon state as unknown; reconcile and relaunch idempotently; document per-backend behavior |
| `client-go` dependency inflates binaries and CVE surface | Architecture-wide maintenance cost | Separate Go module; evaluate binary size and vulnerability scan impact before acceptance; minimum-RBAC kubeconfig documented and validated |
| agent-sandbox worker must reach both the Kubernetes API server and sandbox-router, unlike the single REST endpoint other providers need | Pool provisioning fails in networks that cannot expose either path | Document the dual-reachability prerequisite; prefer in-cluster ServiceAccount for co-located Omnara; gate cross-cluster setups behind a documented least-privilege kubeconfig and router Gateway |
| CubeSandbox Kubernetes path is a preview release (spurious pod eviction under pressure; compute-node upgrades interrupt sandboxes) | Instability for customers choosing the Helm deployment | Document the bare-metal/PVM path as the stable default; require pinned versions and the blue-green node upgrade procedure for Kubernetes deployments; track the preview caveats in provider release notes |
| agent-sandbox CRD breaking changes (v1alpha1 was removed in v1.0) | Provider breaks across cluster upgrades | Pin `v1beta1`, API-group discovery check in `CheckConnection`, compatibility note in provider docs |
| All three require outbound connectivity from sandboxes to the Omnara API | Pools appear healthy but daemons never connect | Document `OMNARA_PUBLIC_API_URL` reachability as a hard prerequisite; cover in live smoke tests |

## Effort Estimate

| Workstream | Estimate |
| --- | --- |
| Shared self-hosted groundwork | 2–3 days |
| CubeSandbox (core, tests, UI, docs) | 1–1.5 weeks; sleep/wake adds 2–3 days |
| OpenSandbox (two clients, three backends) | ~2 weeks |
| agent-sandbox (module isolation, CRD client, gRPC, RBAC) | 2–3 weeks |
| Each phase-zero live validation | 1–3 days against a local cluster (Docker/Kind) |

## References

- Provider contracts: `internal/machinepool/providers/provider.go`,
  `internal/machinepool/providers/runtime.go`,
  `internal/machinepool/providers/managed_daemon_launcher.go`
- Existing E2B-family implementations:
  `internal/machinepool/providers/{e2b,novita,superserve}`
- Self-hosted URL/config precedent: `internal/machinepool/providers/docker`
- User-facing provider catalog: `docs/machines/providers/overview.mdx`
- CubeSandbox: <https://cubesandbox.com>, E2B compatibility matrix
  <https://cubesandbox.com/guide/e2b-compatibility>, OpenAPI
  <https://github.com/TencentCloud/CubeSandbox/blob/master/openapi.yml>,
  [bare-metal deployment](https://cubesandbox.com/guide/bare-metal-deploy.md),
  [Kubernetes Helm install](https://cubesandbox.com/guide/kubernetes/install.md)
- OpenSandbox: <https://open-sandbox.ai>, API specs
  <https://github.com/opensandbox-group/OpenSandbox/tree/main/specs>,
  [Kubernetes deployment](https://open-sandbox.ai/deployment/)
- agent-sandbox: <https://agent-sandbox.sigs.k8s.io>, CRD types
  <https://github.com/kubernetes-sigs/agent-sandbox/tree/main/api/v1beta1>,
  process contract
  <https://github.com/kubernetes-sigs/agent-sandbox/blob/main/packages/sandboxd/spec/process/v1/process.proto>,
  [installation guide](https://agent-sandbox.sigs.k8s.io/docs/getting_started/install_prerequisites/)
