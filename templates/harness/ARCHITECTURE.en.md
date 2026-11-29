# Harness Architecture (Full-Fidelity Edition)

[中文版](ARCHITECTURE.md) · [English](ARCHITECTURE.en.md) · [README](README.md)

This document describes the runnable reference architecture for a personal
Harness Agent. It covers network isolation, workload identity, the execution
sandbox, egress governance, observability, and the audit trail. Operation
commands live in [README.md](README.md).

## 1. Five layers and 21 containers

| Layer | Containers | State | Reference chapters |
|---|---|---|---|
| Access | `gateway`, `console` | stateless | 2, 11 |
| Control | `brain`, `model-router`, `session` | brain stateless; session stateful | 3, 5, 6 |
| Execution | `policy`, `sandbox-manager`, `sandbox-1..3`, `artifact`, `mcp-server` | stateful | 7, 8, 9, 12 |
| Egress | `egress-gateway`, `mock-upstream` | stateless | 11 |
| Governance | `openbao`, `identity`, `postgres`, `worm-store`, `secrets-broker`, `audit`, `telemetry` | independent failure domain | 10, 17 |

Three invariants hold. The Harness never runs inside the sandbox. The control
layer and the execution layer are separate. Governance forms its own domain.

## 2. Network policy

Compose has no CNI and no NetworkPolicy objects. This template represents the
same intent with one two-member `internal: true` network per declared flow. A
shared network is full mesh; three services on one network can bypass the
policy gateway.

`policy/network-policy.yaml` declares 21 workloads, 69 flows, 3 special
segments and 11 egress allowlist entries. `cmd/policygen` does four things:

1. Validate the network set in `compose.yaml`, the `internal` flags, the
   per-service network sets, and the published-port declarations.
2. Validate that ingress segments disable
   `com.docker.network.bridge.enable_ip_masquerade`.
3. Generate `deploy/egress/*.conf` and `deploy/k8s/networkpolicy.yaml`.
4. Verify that generated files have not drifted.

Each pairwise network uses a dedicated `198.18.x.y/29` subnet. This avoids the
Docker default address pool limit. The `198.18.0.0/15` range is outside the
deny CIDRs; the earlier `10.240.x.y` scheme fell inside `10.0.0.0/8` and caused
`mock-upstream` to be rejected by the DNS decision.

Three special segments:

- `hp_edge`: `gateway` publishes `18080:8080`.
- `hp_console`: `console` publishes `18081:8080`.
- `hp_wan`: `egress-gateway` is the only member and the only internet path.

All three disable IP masquerade. The host forwards inbound traffic. Containers
have no outbound internet route.

## 3. Identity and zero trust

Peer calls no longer share one `X-Service-Token`. Every call presents a
SPIFFE-style workload identity.

| Component | Responsibility |
|---|---|
| `openbao` | KV v2 on a file backend. Holds the root CA key, root certificate and long-lived provider key |
| `identity` | Initializes and unseals OpenBao. Issues SVIDs. Serves the Workload API and governance API |
| Shared Unix socket | Every Go container mounts `/run/identity/workload.sock` |
| Per-container UID | `identity` attests the caller UID with `SO_PEERCRED` |

Flow:

1. `identity` starts. It initializes OpenBao, unseals it and mounts KV v2.
2. It generates an EC P-256 root CA and writes the key and certificate to OpenBao.
3. Each container runs under a distinct UID and connects to the Workload API at startup.
4. `identity` reads the kernel-supplied UID, looks up `HARNESS_IDENTITY_MAP` and issues an SVID.
5. The SVID carries a `spiffe://harness.local/<class>/<role>` URI SAN. TTL is 300 seconds.
6. Clients renew at 240 seconds. Servers verify the chain and the URI SAN.

Identity classes in the URI are `access`, `control`, `execution`, `egress`,
`governance` and `operator`. The human identity is the gateway's
`X-Harness-Token`. The tenant identity is `X-Harness-Tenant`.

`secrets-broker` does not read the long-lived key from its environment. It uses
its own SVID to fetch the key from `identity` at `/v1/secrets/provider`.
`GET /v1/token` returns a short-lived derived token for internal use.
`GET /v1/inject` returns the exact `Bearer <key>` value for real OpenAI-compatible
providers. Only the egress gateway calls `/v1/inject`. The long-lived key never
enters brain, policy, sandbox, gateway, console or telemetry.

`Run` switches to `RunSecure` when the mesh is enabled. `NewClient` becomes an
mTLS client. The langchain-golang model is built explicitly with
`modelconfig.WithHTTPClient(NewClient())`. `WithAgentModel` creates its own HTTP
client and would bypass the SVID, so the template does not use it.

`/healthz` accepts requests without a client certificate so Compose health
checks work. All other business endpoints require an SVID through
`ServiceAuth`. `test/topology.sh` proves a certificate-free probe returns 401.

SVID revocation is immediate. `identity` records each issued serial in
`svid_issuance`. `POST /v1/revoke` blocks new issuance for a SPIFFE ID, adds
unexpired serials to `svid_revocations`, and publishes them through
`GET /v1/workload/crl` on the shared Unix socket. Every workload polls that CRL
every 5 seconds. `verifyWorkloadPeer` rejects revoked serials.
`POST /v1/unrevoke` clears the revocation.

## 4. Warm pool, claims and long commands

The reference material defines four actions: define the template, pre-warm,
claim an instance, recycle an instance. This template maps them as follows.

| Action | Implementation |
|---|---|
| Define | `sandbox-1..3` are declared in compose with stable hostnames. All three share the `sandbox-work` volume |
| Pre-warm | Three containers start with the stack. `sandbox-manager` probes them every 3 seconds and publishes `sandbox.pool` |
| Claim | `POST /v1/claims` atomically selects a ready unit and marks it busy. Lease defaults to 3600 seconds |
| Recycle | `POST /v1/claims/{id}/release` keeps the workspace by default. `recycle=true` removes only that session's directory |

Claims from the same session prefer a unit already bound to that session. The
workspace path is `/workspace/<session_id>`. The three units share GID 10212.
Session directories carry the setgid bit, so any unit can resume a session's
workspace. All sandbox units use `user: "<uid>:10212"`. A background job
releases its claim when the process ends, so the pool does not starve.
`POST /v1/claims/{id}/renew` extends the lease. Expired leases are recycled
fail-closed: a unit that cannot be reset leaves the pool.

`policy` never calls a fixed sandbox. It claims first, dispatches to the
claimed endpoint, then releases. Long commands use `run_command_async`:

- `POST /v1/exec` with `async=true` returns a `job_id` immediately. The process
  runs under `context.Background()`; the creating HTTP request does not stay open.
- `GET /v1/exec/{job_id}?cursor=N` reads stdout through a byte cursor and returns
  `status`, `exit_code`, `duration_ms`, `cursor` and `next_cursor`.
- `POST /v1/exec/{job_id}/kill` cancels the process.
- `write_stdout_to` stores stdout as a file in the session workspace, so state
  survives across calls.
- `HARNESS_EXEC_TIMEOUT_MS` defaults to 300000 ms, matching E2B and Vercel.
  `HARNESS_SANDBOX_LEASE_SECONDS` defaults to 3600.

Brain registers `run_command_async`, `exec_status` and `exec_kill`. Policy
decides all three. `make long-exec-test` verifies a 20-second `sleep`,
sub-100ms polling, stable log cursors, cross-call workspace persistence and kill.

Suspend and resume work at process level. A unit freezes running child processes
with `SIGSTOP` and restores them with `SIGCONT`. The manager marks the unit
`suspended` and excludes it from claims. Freezing the whole container still
requires a docker socket or a Kubernetes CRD. Each unit carries a seccomp deny
profile (no `ptrace`, `bpf`, `init_module`, `mount`, etc.), `pids_limit=128`,
`mem_limit=256m`, `cpus=0.5`, and an argv allowlist. OrbStack registers only
`runc`, so this is not a MicroVM.

## 5. Egress decisions

`egress-gateway` listens on `https://egress-gateway:3128`. Callers must present
an SVID.

```text
1. CONNECT or absolute-form request arrives
2. No SVID                     -> 401
3. Domain not in allowlist     -> 403 + egress.decision span
4. Destination in deny CIDR    -> 403 (DNS failure is also a deny)
5. inject_credentials_for hit  -> replace Authorization via secrets-broker
6. Direct client without redirect following -> prevents a 302 leaving the allowlist
7. Record egress.decision
```

Deny CIDRs cover cloud metadata, loopback, private ranges, carrier-grade NAT and
IPv6 local ranges. They apply only to proxied destinations. Egress reaches
audit, secrets and telemetry over direct internal links.

HTTPS CONNECT performs TLS interception. `identity` issues a 5-minute host
certificate with a `spiffe://harness.local/egress/mitm` URI SAN. The gateway
terminates client TLS inside the CONNECT tunnel, reads the plaintext request,
injects `Authorization`, then connects to the real upstream with system roots.
The client trusts the workload root, so the leaf certificate passes SVID
verification. `mock-upstream` is a local plaintext upstream; `test/topology.sh`
uses it to prove the header reaches the upstream.

`Run` short-circuits `/healthz` only for origin-form requests. Absolute-form
proxy requests are never mistaken for health checks.

To configure a real provider, set `HARNESS_MODEL_MODE=proxy`, a full
chat-completions URL in `HARNESS_UPSTREAM_URL`, `HARNESS_MODEL_NAME` to a name
the provider accepts, and `HARNESS_PROVIDER_KEY`. Custom domains must be added
to both `allow_domains` and `inject_credentials_for`, then regenerated. If the
host needs an HTTP proxy, set `HARNESS_UPSTREAM_PROXY`; the egress gateway uses
it for both absolute-form HTTP forwarding and TLS-intercepted CONNECT.
`mock-upstream` serves `/v1/chat/completions` for offline verification.

## 6. Observability and the web console

Every service emits a `service.heartbeat` span every 10 seconds. `telemetry`
writes its own state directly to avoid self-send and self-receive. `openbao` has
no harness binary, so `identity` probes it and emits the heartbeat. `postgres`
is probed directly by telemetry. All 21 containers appear in the topology view.

`telemetry` accepts two shapes:

- `POST /v1/spans`: native span shape, single object or array.
- `POST /v1/traces`: an OTLP/HTTP JSON subset, compatible with real OTel SDKs.

It writes spans to the PostgreSQL `spans` table. It maintains metrics, the
decision feed, the session index and the trace index. It exposes
`/api/v1/overview`, `/api/v1/traces` and `/api/v1/metrics`.

`console` exposes `/api/v1/overview`, `/api/v1/traces`,
`/api/v1/sessions/{id}`, `/api/v1/pool`, `/api/v1/metrics`,
`/api/v1/audit-chain`, `/api/v1/worm`, `/api/v1/approvals`,
`/api/v1/checkpoints/{thread}`, `/api/v1/tenants`, `/api/v1/crl`,
`/api/v1/exec`, `POST /api/v1/tasks` and `POST /api/v1/mcp`. The browser talks
only to console. Every upstream call presents the console SVID.

The web client lives in `web/`. It is static HTML, CSS and JS. It polls
overview every 2 seconds and renders the 21-service topology, metric cards, the
warm pool, a trace waterfall, the decision feed and session replay. The Control
Plane panel shows approvals, tenant budgets, SVID revocation, sandbox
suspend/resume and background jobs.

Span coverage includes the five reference event classes: prompt, approval
decision, tool result, MCP usage, and network allow/deny. `agent.prompt`,
`model.call`, `model.response`, `policy.decision`, `tool.result`,
`sandbox.exec`, `mcp.usage` and `egress.decision` record them. Prompts and
model responses are stored in PostgreSQL `spans`; credentials are masked in
exported evidence.

## 7. One task end to end

Task: `run echo harness-ok`.

1. The browser POSTs `console:18081/api/v1/tasks`.
2. Console forwards to gateway with its SVID. Gateway validates the human token,
   tenant header and per-tenant token budget.
3. Brain opens an `invoke_agent` span and runs the model/tool loop with langchain-golang.
4. Model-router returns a deterministic tool call and emits `model.call`.
5. Brain sends the action to policy. Policy emits `policy.decision` and matches `allow-echo`.
6. Policy claims a unit from sandbox-manager, dispatches the command and releases it.
7. The sandbox unit executes, emits `sandbox.exec`, and returns stdout.
8. Brain appends `task.completed` to the session event log.
9. All spans reach telemetry. Audit writes append-only events and a WORM mirror.
10. Console polls the new data and shows the task, trace, decisions and metrics.

A publish action pauses at `graphpkg.Interrupt`. Brain records a pending
approval in PostgreSQL and returns `approval_required`. An operator resolves it;
brain calls `Agent.Resume` with a JSON string resume value. langgraph treats a
`map[string]any` resume as an interrupt-ID map, so a scalar string is required.
Policy converts `approval-publish` to `allow-approved-publish` only after it
reads the approved row.

## 8. Completed work and remaining limits

Fixed: shared service token, single sandbox, no warm pool, no identity service,
no operator view, volatile state, in-memory checkpoints, no WORM, no MCP
evidence, no HTTPS credential injection, no HITL approval loop, no checkpoint
recovery, no SVID revocation, no tenant isolation, no sandbox suspend/resume,
and short-only synchronous commands.

| Chapter | Implementation |
|---|---|
| 5, 12, 17 | PostgreSQL source of truth, append-only events, hash chain, atomic budget |
| 5 | `langgraph/checkpoint/postgres` durable checkpoints |
| 17 | `worm-store` write-once objects, PUT/GET, 409 on duplicate key |
| 7, 17 | `mcp-server`, `mcp.usage` evidence, per-client consent |
| 11 | CONNECT TLS interception and credential injection |
| 11 | `CiliumNetworkPolicy` parity manifest |
| 8 | seccomp deny profile and pids / memory / CPU limits |
| 3, 7 | langgraph `Interrupt` + `Agent.Resume`; approvals in PostgreSQL |
| 5 | `GET /v1/checkpoints/{thread}` and `checkpoint_id` time travel |
| 10 | `svid_issuance`, `svid_revocations`, `svid_revoked_identities`; 5-second CRL |
| 2, 11 | Required `X-Harness-Tenant`; `tenant_budget` and `session_tenants` |
| 8 | `SIGSTOP` / `SIGCONT`; suspended units excluded from claims |
| 8 | Background jobs, log cursors, persistent session workspaces |

Remaining limits:

| Item | Reason |
|---|---|
| No CNI in Compose | Pairwise networks model L3. The Cilium manifest is a migration artifact; this host cannot execute eBPF policy |
| No MicroVM | OrbStack registers only `runc`. Sandboxes are containers with seccomp and an argv allowlist |
| Single host | No independent failure domains and no HA, by design |
| Fixed pool of 3 units | No elastic WorkerPool; a long job holds one unit until it finishes |
| No RAM snapshot | Workspace persists on a shared volume; memory state does not |
| Self-hosted WORM | `chmod 0444` objects instead of S3 Object Lock; the chain head is not externally locked |

These are capacity and substrate limits, not missing responsibilities.

## 9. Verification

- `go test ./...`: offline checks for the langchain-golang tool loop, policy
  structure, generated K8s and Cilium YAML, and `compose.yaml` parity.
- `make policy-check`: policy drift check, no Docker daemon required.
- `make smoke`: task, PostgreSQL session replay, audit types, 21 services,
  metrics, hash chain, WORM objects, MCP evidence, HITL approval/resume/publish,
  checkpoint history, cross-tenant 403, sandbox suspend/resume, SVID revocation
  and workload identity.
- `make topology-test`: 24 runtime probes. 8 declared-reachable, 1 SVID
  enforcement, 8 undeclared-denied, 1 WORM overwrite refusal, 2 revoke/unrevoke,
  1 HTTPS credential injection, 3 egress denials.
- `make long-exec-test`: 20-second `sleep`, non-blocking polling, stable log
  cursors, cross-call workspace persistence and kill.

## 10. Language policy

All Go source, comments, log lines, test messages, commit messages and release
notes are in English. The web console UI is in English. Chinese appears only in
the Chinese documentation set: [README.zh-CN.md](README.zh-CN.md) and
[ARCHITECTURE.md](ARCHITECTURE.md).
