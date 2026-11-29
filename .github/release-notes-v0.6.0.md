# v0.6.0

**Release date:** 2026-11-29
**Compare:** https://github.com/ProjAnvil/Jiade/compare/v0.5.0...v0.6.0
**Changelog:** https://github.com/ProjAnvil/Jiade/blob/main/CHANGELOG.md

## Highlights

The `harness` template reaches parity with mainstream agent sandboxes. Long
commands now run as background jobs with log cursors and persistent session
workspaces, and a real OpenAI-compatible provider can be configured without
handing the model layer a long-lived key. The release also adds a complete
English architecture document and enforces English across code, comments and
the operator console.

## Breaking Changes

- None. The default `HARNESS_MODEL_MODE=stub` still produces the deterministic
  offline responses used by `make smoke`.
- `POST /v1/claims/{id}/release` no longer wipes the workspace by default.
  Pass `{"recycle": true}` to remove a session directory.
- The sandbox lease changed from 90 seconds to 3600 seconds.

## Features

- **`harness`: background sandbox jobs.** `POST /v1/exec` with `async=true`
  returns a `job_id` immediately. `GET /v1/exec/{job_id}?cursor=N` reads output
  through a byte cursor. `POST /v1/exec/{job_id}/kill` cancels the process. The
  creating HTTP request does not stay open.
- **`harness`: long timeouts and leases.** `HARNESS_EXEC_TIMEOUT_MS` defaults to
  300000 ms, matching E2B and Vercel. `HARNESS_SANDBOX_LEASE_SECONDS` defaults
  to 3600. `POST /v1/claims/{id}/renew` extends a claim.
- **`harness`: persistent session workspaces.** Three sandbox units share the
  `sandbox-work` volume and GID 10212. Session directories carry the setgid
  bit. `write_stdout_to` stores stdout as a workspace file.
- **`harness`: `run_command_async`, `exec_status` and `exec_kill`.** Brain
  registers all three. Policy decides them. Console exposes `/api/v1/exec`.
- **`harness`: configurable model provider.** `HARNESS_MODEL_MODE`,
  `HARNESS_UPSTREAM_URL`, `HARNESS_MODEL_NAME`, `HARNESS_PROVIDER_KEY` and
  `HARNESS_UPSTREAM_PROXY` drive a real provider through the egress gateway.
  `secrets-broker` serves the exact `Bearer <key>` through `/v1/inject`.
- **`harness`: prompt and response evidence.** `agent.prompt`,
  `model.response` and `tool.result` spans land in PostgreSQL `spans`.
- **`harness`: HITL, checkpoints, SVID revocation, tenant isolation and
  suspend/resume.** The complete control-plane feature set from the 0.4 and 0.5
  development iterations is now published.

## Bug Fixes

- **`harness`: claim leaks.** A finished background job releases its claim, so
  the warm pool no longer starves.
- **`harness`: workspace permissions.** Only the creating process chmods a
  session directory; shared GID lets every unit read and write it.
- **`harness`: span columns.** `Store.Append` round-trips typed structs through
  JSON, so `spans.name`, `trace_id`, `span_id` and `service` are populated.
- **`harness`: provider credentials.** `/v1/inject` replaces the derived
  `key.sessionid` token that real providers rejected with 401.

## Documentation

- Added `templates/harness/ARCHITECTURE.en.md` and kept the Chinese
  `ARCHITECTURE.md` in sync. Both are linked from the template and root READMEs.
- Added `## What's new in 0.6.0` / `## 0.6.0 新增` to the English and Chinese
  READMEs.
- Documented provider configuration, long-running commands, persistent
  workspaces and local credential handling.
- Added `.github/RELEASE_NOTES_TEMPLATE.md` with the categorized release format.

## Chores

- All Go source, comments, log lines, test messages and web console strings are
  in English. Chinese lives only in the Chinese documentation.
- `.env` and `.env.*` are ignored by git and excluded from `templates.tar`.
- `make long-exec-test` added to the Makefile.
- `templates/harness/template.yaml` bumped to 0.6.0.

## Verification

```text
go test ./...                    PASS (root module and harness module)
go vet ./...                     PASS
make policy-check                21 workloads, 69 pairwise networks, 11 allowlist entries
make smoke                       PASS (HITL, checkpoints, tenant 403, CRL, suspend/resume)
make topology-test               24/24 probes passed
make long-exec-test              PASS (sleep 20 -> 20003 ms, poll 0.05 s, cursor, kill)
node --check web/app.js          PASS
docker compose config --quiet    PASS
```

## Upgrade Notes

1. Copy `.env.example` to `.env`. Set `HARNESS_MODEL_MODE=proxy`, a full
   chat-completions URL, `HARNESS_MODEL_NAME` and `HARNESS_PROVIDER_KEY` to use
   a real provider.
2. Add custom provider domains to `policy/network-policy.yaml` under both
   `egress.allow_domains` and `egress.inject_credentials_for`. Run
   `make generate && make up`. Restart `egress-gateway` after the change.
3. If the host needs an HTTP proxy, set `HARNESS_UPSTREAM_PROXY`.
4. Run `make long-exec-test` after `make up` to verify background jobs.

## Known Limitations

- Compose has no CNI; pairwise bridge networks model L3 and the Cilium manifest
  is a migration artifact.
- Sandboxes use `runc` with seccomp, not gVisor or a MicroVM.
- The warm pool is fixed at three units. A long job holds one unit.
- Workspaces persist on a shared volume; RAM snapshots are not supported.
- WORM objects use `chmod 0444`; the hash chain head is not externally locked.
- Single host, no HA.

## Full Changelog

https://github.com/ProjAnvil/Jiade/compare/v0.5.0...v0.6.0

## Contributors

- @HoweChen
