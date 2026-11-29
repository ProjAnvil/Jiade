# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [0.6.0] - 2026-11-29

### Added

- **`harness`: English-only code and console.** All Go source, comments, log
  lines, test messages, commit messages and web console strings are in English.
  Chinese appears only in `README.zh-CN.md` and `ARCHITECTURE.md`.
- **`harness`: bilingual architecture documentation.** `ARCHITECTURE.en.md`
  mirrors the Chinese `ARCHITECTURE.md`. Both are linked from the template and
  root READMEs.
- **`harness`: release notes template.** `.github/RELEASE_NOTES_TEMPLATE.md`
  defines the categorized format used for GitHub releases.
- **`harness`: long-running sandbox commands.** Commands now run as background
  jobs. `POST /v1/exec` with `async=true` returns a `job_id` immediately.
  `GET /v1/exec/{job_id}?cursor=N` reads output through a byte cursor.
  `POST /v1/exec/{job_id}/kill` cancels the process. The creating HTTP request
  does not stay open. `HARNESS_EXEC_TIMEOUT_MS` defaults to 300000 ms, matching
  E2B and Vercel. `HARNESS_SANDBOX_LEASE_SECONDS` defaults to 3600.
- **`harness`: persistent session workspace.** The three sandbox units share
  a `sandbox-work` volume and a GID. Each session gets a setgid directory.
  `release` keeps the workspace by default; `recycle=true` removes only that
  session's directory. `write_stdout_to` stores stdout as a workspace file.
  Claims can be renewed with `POST /v1/claims/{id}/renew`. A finished async job
  releases its claim so the pool does not starve.
- **`harness`: `run_command_async`, `exec_status` and `exec_kill` tools.** Brain
  registers all three. Policy decides them with `allow-exec-status`,
  `allow-exec-kill` and the existing argv allowlist. Console exposes
  `/api/v1/exec` and `/api/v1/exec/{id}`.
- **`harness`: `make long-exec-test`.** Verifies a 20-second command, sub-100ms
  polling, stable log cursors, cross-call workspace persistence and kill.


- **`harness`: prompt and response evidence.** `brain` emits `agent.prompt`
  with the system prompt, user prompt, model name and session id. `model-router`
  emits `model.response` with the provider status and body. `brain` emits
  `tool.result` with the tool name, rule and output. All three land in the
  PostgreSQL `spans` table and the console decision feed.


- **`harness`: configurable provider model name.** `HARNESS_MODEL_NAME` feeds
  `modelconfig.WithModel` in the brain. The hardcoded `harness-dev` was
  rejected by real providers with `invalid_request_error`.
- **`harness`: local credentials stay out of the repository.** Added root and
  template `.gitignore` rules for `.env` and `.env.*`. `pack.go` and
  `render_test.go` now exclude real env files from `templates.tar`, so a filled
  `.env` cannot be embedded in the generated template archive.
- **`harness`: `api.deepseek.com` added to the egress allowlist and credential
  injection list.**


- **`harness`: configurable model provider.** `HARNESS_MODEL_MODE=proxy`,
  `HARNESS_UPSTREAM_URL` and `HARNESS_PROVIDER_KEY` now drive a real
  OpenAI-compatible provider. `secrets-broker` exposes `/v1/inject`, which
  returns the exact `Bearer <key>` value; the previous `/v1/token` value
  (`key.sessionid`) produced 401 from real providers. The egress gateway
  supports `HARNESS_UPSTREAM_PROXY` for lab hosts without direct internet,
  covering both absolute-form HTTP forwarding and TLS-intercepted CONNECT.
  `mock-upstream` now serves `/v1/chat/completions` for offline verification.
- **`harness`: span columns fixed.** `Store.Append` round-trips typed structs
  through JSON before indexing, so `spans.name`, `trace_id`, `span_id` and
  `service` are populated instead of `<nil>`.


- **`harness`: HITL approval via langchain-golang.** The `publish_artifact`
  tool calls `graphpkg.Interrupt`. Brain records a pending approval in
  PostgreSQL and returns `approval_required`. The console lists approvals and
  calls `Agent.Resume` with a scalar JSON resume value. Policy verifies the
  approved row before it converts `approval-publish` into
  `allow-approved-publish`. A `map[string]any` resume is treated as an
  interrupt-ID map by langgraph, so brain passes a JSON string.
- **`harness`: checkpoint recovery and time travel.** `GET /v1/checkpoints/{thread}`
  lists the Postgres saver history. `POST /v1/resume` accepts `checkpoint_id`.
- **`harness`: SVID revocation.** `identity` records issued serials. Revoke
  blocks new issuance and publishes a CRL on the Workload API Unix socket.
  Every workload polls it every 5 seconds and `verifyWorkloadPeer` rejects
  revoked serials. `unrevoke` restores the identity.
- **`harness`: tenant isolation.** `gateway` requires `X-Harness-Tenant`.
  `tenant_budget` tracks per-tenant usage. `session_tenants` binds sessions.
  A cross-tenant session read returns 403.
- **`harness`: sandbox suspend/resume.** Idle warm units freeze child
  processes with `SIGSTOP` and restore them with `SIGCONT`. Suspended units
  are excluded from claims.
- **`harness`: 69 pairwise networks.** Added `hp_console_brain`,
  `hp_policy_pg` and `hp_identity_pg`. Smoke now covers the full HITL loop,
  checkpoint history, tenant 403, suspend/resume and revocation. Topology
  probes grew from 22 to 24 with revoke/unrevoke enforcement.


- **`harness`: durable state.** `postgres:17-alpine` is now the source of truth
  for session events, audit evidence, spans, artifacts and the token budget.
  `audit_events` carries a SHA-256 hash chain. Budget reservation is an atomic
  guarded upsert. Brain uses
  `github.com/projanvil/langchain-golang/langgraph/checkpoint/postgres v0.3.9`
  with `serde.NewJSONSerializer()` and a per-session `ThreadID`. JSONL remains
  only for offline unit tests.
- **`harness`: WORM audit.** `worm-store` exposes PUT and GET only. Repeated
  keys return 409, objects are chmod 0444, and the chain is
  `sha256(prev_hash || content)`. The console shows the chain head and object
  count. MinIO object lock is not used because the image is unavailable in
  this lab; the architecture only requires an immutable centralized store.
- **`harness`: MCP.** `mcp-server` implements JSON-RPC `initialize`,
  `tools/list` and `tools/call` with explicit `X-MCP-Client` and
  `X-MCP-Consent` headers. Brain exposes `mcp_call`, policy owns the decision
  and proxies the call, and `mcp.usage` evidence completes the five event
  classes from chapter 17 of the reference design.
- **`harness`: HTTPS credential injection.** `identity` signs a five-minute
  host certificate for `egress-gateway`. The gateway terminates TLS inside the
  CONNECT tunnel, injects a short-lived credential and forwards the plaintext
  request. `mock-upstream` proves the header reaches the upstream without
  internet access.
- **`harness`: Cilium parity and sandbox hardening.** `policygen` now renders
  `deploy/k8s/ciliumnetworkpolicy.yaml` alongside the Kubernetes manifest.
  Sandbox units use a seccomp deny-list, `pids_limit`, `mem_limit` and `cpus`
  caps. Lab subnets moved to `198.18.x.y/29` so they do not fall inside the
  denied `10.0.0.0/8` CIDR.
- **`harness`: 21 containers and 66 pairwise networks.** Smoke covers
  PostgreSQL replay, the audit chain, WORM objects and MCP evidence. Topology
  probes grew from 20 to 22 with WORM overwrite refusal and HTTPS injection.


- **`harness`: workload identity and mTLS.** OpenBao holds the root CA key and
  the long-lived provider credential. The `identity` service attests each
  container's UID with `SO_PEERCRED` on a shared Unix socket and issues a
  five-minute X.509 SVID with a `spiffe://harness.local/<class>/<role>` URI SAN.
  Every peer call presents an SVID; every server verifies the chain and URI.
  The shared `X-Service-Token` is gone. The langchain-golang OpenAI-compatible
  model now uses `modelconfig.WithHTTPClient` so it cannot bypass the mesh.
- **`harness`: warm sandbox pool.** `sandbox-manager` plus three pre-started
  units implement claim, 90-second lease, release, workspace recycle, expired
  lease recovery and fail-closed removal on reset failure. Policy dispatches
  through claims instead of a fixed sandbox address.
- **`harness`: telemetry and operator console.** All workloads emit OTel-shaped
  spans to a telemetry receiver that accepts both native spans and an OTLP/HTTP
  JSON subset. A dark-theme web client shows topology, metrics, warm pool,
  trace waterfall, decision feed and session replay. The console proxies all
  upstream calls with its own SVID.
- **`harness`: 17 containers and 51 pairwise networks.** `policygen` now checks
  published-port declarations, generates explicit `/29` subnets to avoid the
  Docker address-pool limit, and verifies the full topology. Runtime probes
  cover reachability, SVID enforcement and egress denial.
- **`harness`: vendored Go dependencies** so the image builds offline.

- **`harness` template: personal/dev harness-agent ecosystem on Docker Compose.**
  The four-layer reference architecture from
  `harness-agent-enterprise-architecture.md`. The current topology has 17
  containers; the original scaffold started with ten Go workloads.
- **Declarative network policy as the source of truth.** `policy/network-policy.yaml`
  declares pairwise isolated `internal: true` bridge networks plus the
  ingress/egress segments. `cmd/policygen` verifies that `compose.yaml` still
  matches the policy and renders the egress allowlist, denied CIDRs, credential
  injection hosts, and a Kubernetes `NetworkPolicy` parity manifest.
- **Default-deny egress.** Go forward proxy with domain allowlist, cloud metadata
  and private-range blocking, fail-closed DNS resolution, no redirect following,
  short-lived credential injection from a single-peer secrets broker, and an
  audited decision per request.
- **Brain built on `github.com/projanvil/langchain-golang` v0.14.4.**
  `agents.CreateAgent` with an OpenAI-compatible provider pointed at the local
  model router, reflection-derived tools, an in-memory checkpointer, and a
  recursion limit. All tool calls are dispatched through the policy gateway.
- **Append-only session and audit logs**, an argv-allowlisted sandbox, explicit
  human-gated artifact publishing, and offline deterministic smoke/topology tests.
- Registered the template in the embedded archive, root READMEs, `make harness-ci`,
  and CI with Go 1.26.

### Changed

- Sandbox lease changed from 90 seconds to 3600 seconds. Claims support renewal.
- The command timeout changed from a 10-second cap to `HARNESS_EXEC_TIMEOUT_MS`
  with a 300000 ms default.
- `release` keeps the session workspace by default; `recycle=true` removes it.
- `secrets-broker` serves the exact provider `Bearer <key>` through
  `/v1/inject` instead of the derived `key.sessionid` token.

### Fixed

- Async jobs no longer leak claims and starve the warm pool. A finished job
  releases its claim.
- `Store.Append` round-trips typed structs through JSON so span columns are
  populated instead of `<nil>`.
- Session workspace directories use a shared GID and setgid mode, so any
  sandbox unit can resume a session. A chmod is issued only by the creating
  process.

### Documentation

- Added the English architecture document and language-policy section.
- Documented provider configuration, long-running commands, workspaces and
  local credential handling in both READMEs.
- Added `.github/workflows/release.yml`, which publishes version tags with `gh`
  using the categorized release notes.

## [0.5.0] - 2026-11-21

### Added

- **bank_dcn: AWS Terraform layer** (`deploy/terraform`) with two ready-made plans:
  Plan A (`terraform.tfvars.example`) — same-city active-active across two AZs;
  Plan B (`terraform.dr.tfvars.example`) — Plan A plus a second-city region with
  one asynchronous cross-region read replica per database (unit DBs and the
  global-zone gns/rmb/adm/batch DBs). Plans are data-driven by a single
  `resource_plan` variable; adding a DCN unit is a purely additive apply.
- **bank_dcn: DB middleware layer** (self-managed control plane, the open-source
  counterpart of a TDSQL-style gateway):
  - `db-keeper` x3 — raft quorum (`hashicorp/raft`) for arbitration; probes
    backends, bootstraps GTID replication, auto-fails over after three failed
    primary probes with a caught-up candidate; the switch procedure is
    fence-then-promote (super_read_only -> promote -> re-attach the old primary
    -> repoint routing). On managed backends (RDS) sets run in probe-and-route
    mode and failover belongs to the managed service.
  - `db-proxy` x2 — stateless L4 connection layer (port-per-set); routing is
    pushed by the keeper, connections snapshot their backend, and
    `/admin/drain` acts as the network-side fence.
  - `db-admin` — Vue 3 + DaisyUI console: topology, health/replication lag,
    manual switch with confirmation, event timeline.
- **bank_dcn: WeBank-style security zones** in the compose topology:
  `dmz` / `sf` / `core` / `mgmt` zones crossed with `idc1` / `idc2` app fault
  domains and `idc1-db` / `idc2-db` DB networks. Applications never join a DB
  network — every MySQL connection goes through the proxy layer.
- **bank_dcn: deployment stage** codified as `deploy/terraform/scripts/deploy-aws.sh`
  (image build/push to ECR, SSM bootstrap, internet egress, SQL init with
  topology-derived GNS routes, traefik gateway, per-unit containers, MGMT
  observability stack, ALB listener) plus `verify-aws.sh`, a cloud smoke check.
- bank_dcn: verify gate 9 — DB-layer primary switch round-trip with exact
  balance conservation through the promoted replica; topology contract
  extended to 24 assertions.

### Changed

- bank_dcn: all application DSNs now resolve through `db-proxy`
  (units 23301-23304, global services 23310-23313) instead of direct
  database hosts.
- bank_dcn: `dcn01` runs as a self-managed replication demo set (primary +
  GTID replica) orchestrated by the keeper; other units remain single
  instances simulating the managed form.
- bank_dcn: template READMEs, `ARCHITECTURE.md`, and port tables updated for
  the zone model and the middleware layer; design credits reference WeBank's
  public DCN practice and `WeBankPartners/delivery-by-terraform` (Apache-2.0).

### Security

- bank_dcn (Terraform): network-enforced DB isolation — the core security
  group accepts 3306 only from the proxy/keeper/mgmt groups; per-unit app
  security groups are granted only the proxy port range (23300-23399).
- bank_dcn (Terraform): at-rest encryption for RDS storage and EBS root
  volumes, automated-backup retention knob (auto-raised to >= 1 day when DR
  replicas are enabled), optional in-region read replicas, resource tags,
  and a commented S3 remote-state backend template.

## [0.4.2] - 2026-11-13

### Changed

- bank & commerce templates: split into flat independent Go projects with
  per-project unit coverage; unified compose conventions; English-only code
  and commits.

## [0.4.1] - 2026-11-12

### Changed

- bank_dcn template: split into flat independent Go projects with per-project
  unit coverage.

## [0.4.0] - 2026-08-02

### Added

- New template: `bank_dcn` — DCN unitized architecture simulation
  (GNS routing, RMB reliable message bus, self-contained DCN units, ADM
  aggregation, verify gates).

## [0.3.1] - 2026-07-31

### Added

- Bank template: durable payment saga and operational closure.

## [0.3.0] - 2026-07-24

### Added

- Commerce template: a second industry microcosm.

## [0.2.0] - 2026-07-23

### Changed

- HTTP service boundaries; removed foreign-data-wrapper coupling.

## [0.1.1] - 2026-07-20

### Changed

- CLI defaults, port relocation, English-only artifacts.

## [0.1.0] - 2026-07-17

### Added

- Initial release: `jiade` — runnable industry-system microcosms.

[Unreleased]: https://github.com/ProjAnvil/Jiade/compare/v0.5.0...HEAD
[0.5.0]: https://github.com/ProjAnvil/Jiade/compare/v0.4.2...v0.5.0
[0.4.2]: https://github.com/ProjAnvil/Jiade/compare/v0.4.1...v0.4.2
[0.4.1]: https://github.com/ProjAnvil/Jiade/compare/v0.4.0...v0.4.1
[0.4.0]: https://github.com/ProjAnvil/Jiade/compare/v0.3.1...v0.4.0
[0.3.1]: https://github.com/ProjAnvil/Jiade/compare/v0.3.0...v0.3.1
[0.3.0]: https://github.com/ProjAnvil/Jiade/compare/v0.2.0...v0.3.0
[0.2.0]: https://github.com/ProjAnvil/Jiade/compare/v0.1.1...v0.2.0
[0.1.1]: https://github.com/ProjAnvil/Jiade/compare/v0.1.0...v0.1.1
[0.1.0]: https://github.com/ProjAnvil/Jiade/releases/tag/v0.1.0
