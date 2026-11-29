# harness — 持久化、不降级的个人版 Harness Agent 生态

[English README](README.md) · [网络架构详解](ARCHITECTURE.md) · [Architecture (English)](ARCHITECTURE.en.md)

可修复的降级已全部补齐：共享令牌、临时沙箱、易失状态、内存 checkpoint、无 MCP 证据、HTTPS 无凭证注入、无 HITL 审批闭环、无 SVID 撤销、无租户隔离、无沙箱暂停恢复。

由 `jiade init --template harness` 生成。需要 Docker 与 Go 1.26+。依赖已 vendor，镜像离线构建。

## 0.6.0 新增

- **后台作业**。长命令不再占住 HTTP 请求。`POST /api/v1/exec` 立即返回 `job_id`。`GET /api/v1/exec/{id}` 用字节游标读输出。`POST /api/v1/exec/{id}/kill` 取消作业。
- **长超时**。`HARNESS_EXEC_TIMEOUT_MS` 默认 300000 毫秒，与 E2B、Vercel 一致。`HARNESS_SANDBOX_LEASE_SECONDS` 默认 3600。租约可续期。
- **工作区持久**。三个沙箱单元共享 `sandbox-work` 卷与 GID 10212。同一 session 跨调用保留文件。
- **provider 可配**。`HARNESS_MODEL_NAME`、`HARNESS_UPSTREAM_URL`、`HARNESS_PROVIDER_KEY`、`HARNESS_UPSTREAM_PROXY` 让真实 OpenAI 兼容 provider 经出口网关工作。
- **prompt 证据**。`agent.prompt`、`model.response`、`tool.result` span 落 PostgreSQL `spans`。导出证据对密钥打码。
- **代码与界面全英文**。Go 源码、注释、日志、测试文案、Web 控制台文案均为英文。中文只保留在中文文档。
- **中英架构文档**。[ARCHITECTURE.en.md](ARCHITECTURE.en.md) 与 [ARCHITECTURE.md](ARCHITECTURE.md) 覆盖同一套设计。
- **本地密钥不入库**。`.env` 被 git 忽略，也不进 `templates.tar`。仓库只带 `.env.example`。

## 架构

21 个容器。69 条双成员 `internal: true` 网络。三个特殊网段：`hp_edge` 与 `hp_console` 发布主机端口并关闭 IP masquerade，`hp_wan` 是唯一可出外网的网络。

| 层 | 容器 |
|---|---|
| 接入 | `gateway`、`console` |
| 控制 | `brain`、`session`、`model-router` |
| 执行 | `policy`、`sandbox-manager`、`sandbox-1..3`、`artifact`、`mcp-server` |
| 出口 | `egress-gateway`、`mock-upstream` |
| 治理 | `openbao`、`identity`、`postgres`、`worm-store`、`telemetry`、`audit`、`secrets-broker` |

`policy/network-policy.yaml` 是唯一事实来源。`cmd/policygen` 校验 `compose.yaml`，生成出口白名单、Kubernetes `NetworkPolicy` 对照清单与 `CiliumNetworkPolicy` 对照清单。

## 工作负载身份

每个容器用不同 UID 运行。`identity` 通过 `SO_PEERCRED` 证明 UID，签发 5 分钟 EC P-256 SVID，带 `spiffe://harness.local/<类别>/<角色>` URI SAN。OpenBao 持有根 CA 私钥与长期供应商密钥。

每次对等调用都出示 SVID。`/healthz` 允许无客户端证书。浏览器没有 SVID，只能访问 `http://localhost:18081` 的 `console`。

## 持久化状态

`postgres:17-alpine` 是真源。表：`session_events`、`audit_events`、`spans`、`artifacts`、`budget`，以及 `langgraph/checkpoint/postgres` 的四张表。`audit_events` 带 SHA-256 哈希链。token 预算用带上限的原子 `INSERT ... ON CONFLICT`。

Brain 用 `langgraph/checkpoint/postgres v0.3.9` 配 `serde.NewJSONSerializer()`，并用 `InvokeWithOptions(Options{ThreadID: sessionID})`。checkpoint 跨 brain 重启保留。JSONL 只留给离线单测。

## WORM 审计

`worm-store` 只暴露 PUT 与 GET。没有更新、删除、覆盖；重复 key 返回 409。对象 chmod 0444，用 `sha256(prev_hash || content)` 串成链。`audit` 把每条事件镜像进去。`test/topology.sh` 验证 409。

本环境拉不到 MinIO 镜像，因此未用 MinIO Object Lock。架构只要求「不可篡改的集中系统」，协议与后端可换。

## MCP

`mcp-server` 实现 JSON-RPC `initialize`、`tools/list`、`tools/call`。每个客户端必须给出 `X-MCP-Client` 与 `X-MCP-Consent`，两者写入 `mcp.usage` 证据。Brain 暴露 `mcp_call` 工具。策略由 policy 判定并代理调用。控制台提供 `POST /api/v1/mcp`。

## HTTPS 凭证注入

`identity` 给 `egress-gateway` 签发短期主机证书。网关在被拦截的 CONNECT 隧道上终止 TLS，从 `secrets-broker` 取短期凭证注入 `Authorization`，再转发真实上游。客户端信任工作负载根证书，叶证书通过 SVID 校验。`mock-upstream` 让 `test/topology.sh` 在无外网时也能验证头部到达上游。

## 预热池

`sandbox-manager` 维护 3 个已启动单元，支持申领、90 秒租约、释放、工作区清空、租约到期回收与重置失败退出池。单元带 seccomp 拒绝表、`pids_limit`、`mem_limit` 与 `cpus` 上限。

## HITL 审批（langchain-golang）

`brain.go` 在 `publish_artifact` 工具里调用 `graphpkg.Interrupt(ctx, request)`。`InvokeWithOptions` 返回 `Result.Interrupts`。Brain 把待审记录写进 PostgreSQL，返回 `approval_required` 与 `approval_id`。

控制台列出待审项。操作员调用 `POST /api/v1/approvals/{id}/decision`。Brain 更新记录，再调 `Agent.Resume(ctx, Options{ThreadID, Resume: jsonString})`。工具从头重跑，`Interrupt` 返回决定，工具带 `approval_id` 发给 policy。Policy 查到 PostgreSQL 里的 approved 记录，才把 `approval-publish` 改成 `allow-approved-publish`。

Resume 值必须是标量。langgraph 把 `map[string]any` 当作 interrupt-ID 映射；JSON 字符串才能到达 `Interrupt`。`POST /v1/resume` 还接受 `checkpoint_id` 做 time-travel。`GET /v1/checkpoints/{thread}` 列出持久化历史。

## checkpoint 恢复

`GET /api/v1/checkpoints/{thread}` 返回 PG 里的 checkpoint 列表。`POST /v1/resume` 带 `checkpoint_id` 可从固定快照继续。中断的 run 用同一个 `ThreadID` 续跑。

## SVID 撤销

`identity` 把每个签发的 serial 记入 `svid_issuance`。`POST /api/v1/revoke` 撤销一个 SPIFFE ID：阻止新签发，把未过期 serial 写入 `svid_revocations`，通过 Unix socket 上的 `GET /v1/workload/crl` 发布。每个工作负载每 5 秒拉一次 CRL。`verifyWorkloadPeer` 拒绝被撤销的 serial。`POST /api/v1/unrevoke` 清除撤销。`test/topology.sh` 验证撤销后工作负载无法访问 telemetry，解除后恢复。

## 租户隔离

`gateway` 要求 `X-Harness-Tenant`，并把会话绑定到该租户。预算按租户存在 `tenant_budget`。`session` 对跨租户会话读取返回 403。`GET /api/v1/tenants` 报告用量。

## 沙箱暂停与恢复

`sandbox-manager` 对空闲预热单元提供 `POST /v1/sandboxes/{id}/suspend` 与 `/resume`。单元用 `SIGSTOP` 冻结运行中的子进程，用 `SIGCONT` 恢复。suspended 单元不参与申领。

## 配置模型 provider

`.env` 里三个变量控制模型后端：

```bash
HARNESS_MODEL_MODE=proxy
HARNESS_UPSTREAM_URL=https://api.openai.com/v1/chat/completions
HARNESS_MODEL_NAME=gpt-4o-mini
HARNESS_PROVIDER_KEY=sk-真实密钥
```

`HARNESS_UPSTREAM_URL` 要写完整的 chat-completions 路径。只写域名会返回 404。`HARNESS_MODEL_NAME` 必须是 provider 接受的模型名。`harness-dev` 只适用于 stub 模式。

自定义 OpenAI 兼容域名要写进 `policy/network-policy.yaml` 的 `egress.allow_domains` 与 `egress.inject_credentials_for`。然后执行 `make generate && make up`。改完要重启 `egress-gateway`。它在启动时读入白名单。

宿主机需要代理才能出外网时，设置 `HARNESS_UPSTREAM_PROXY=http://host.docker.internal:PORT`。出口网关在明文转发和 TLS 拦截的 CONNECT 上都用它。

密钥不进入 brain、policy、sandbox、gateway、console、telemetry。`secrets-broker` 只通过 `/v1/inject` 把 `Bearer <key>` 交给出口网关。网关在出站请求上替换 `Authorization`。

无外网也能验证。用自带的本地 provider：

```bash
HARNESS_MODEL_MODE=proxy \
HARNESS_UPSTREAM_URL=http://mock-upstream:443/v1/chat/completions \
docker compose -f compose.yaml up -d --wait
curl -sS -X POST http://localhost:18081/api/v1/tasks \
  -H 'Content-Type: application/json' -d '{"input":"run echo harness-ok"}'
```

`mock-upstream` 提供 `/v1/chat/completions`。在 `/api/v1/overview` 看 `provider.request` span 里的 `Authorization`。

## 长命令

`POST /api/v1/exec` 启动后台作业，立即返回 `job_id`。`GET /api/v1/exec/{job_id}?unit_id=...&cursor=N` 用字节游标读输出。`POST /api/v1/exec/{job_id}/kill?unit_id=...` 取消作业。创建作业的 HTTP 请求不会一直占着连接。

```bash
curl -sS -X POST http://localhost:18081/api/v1/exec \
  -H 'Content-Type: application/json' \
  -d '{"argv":["sleep","20"],"session_id":"my-session"}'
```

`HARNESS_EXEC_TIMEOUT_MS` 是命令上限，默认 300000 毫秒。与 E2B、Vercel 默认一致。`HARNESS_SANDBOX_LEASE_SECONDS` 默认 3600。同一 session 的工作区放在共享卷 `sandbox-work`，跨调用保留。`write_stdout_to` 把 stdout 存成工作区文件。`POST /v1/claims/{id}/renew` 续租。

Brain 提供 `run_command_async`、`exec_status`、`exec_kill` 工具。策略由 policy 判定。`make long-exec-test` 验证 20 秒命令、日志游标、工作区持久与 kill。

## 快速开始

```bash
cp .env.example .env
make build
make policy-check
make up
make smoke
make topology-test
make down
```

打开 `http://localhost:18081`。控制台显示 21 个服务、指标、预热池、trace 瀑布图、决策流、会话回放，以及带审计哈希链、WORM 对象与 MCP 按钮的治理面板。

```bash
jiade init --template harness --dir ./myharness
cd myharness && jiade up --build && jiade seed
curl -sS -X POST http://localhost:18081/api/v1/tasks \
  -H 'Content-Type: application/json' \
  -d '{"input":"run echo harness-ok"}'
```

18080 是 `gateway`，走双向 TLS 的 HTTPS。浏览器与命令行用 18081。

## 校验

```bash
make build test policy-check config-check
make up && make smoke && make topology-test
```

`make smoke` 检查任务、来自 PostgreSQL 的会话回放、审计事件类型、21 个受监控服务、指标、PostgreSQL 哈希链、WORM 对象、MCP 证据、完整 HITL 审批/恢复/发布链路、checkpoint 历史、跨租户 403、沙箱暂停恢复、SVID 撤销与工作负载身份。`make topology-test` 共 24 项，含 SVID 强制、WORM 覆盖拒绝、撤销阻断与解除恢复、HTTPS 凭证注入与出口拒绝。

## 已知限制

- Compose 没有 CNI。双成员内部网络建模 L3 可达性。生成的 `CiliumNetworkPolicy` 清单是迁移到真实 CNI 的产物。方向与身份靠 SVID 在 L7 兜底。
- 沙箱是带 seccomp 拒绝表的容器，不是 MicroVM。OrbStack 只注册了 `runc`，没有 `runsc` 或 KVM 运行时。容器暂停与原地恢复未实现。
- 单机运行。无独立故障域，无真实 HA。这与既定「不考虑高可用」的约束一致。
- 本环境未跑真实公网 HTTPS 上游。MITM 路径用 `mock-upstream` 验证。
- 预热池固定 3 个单元。生产用弹性 WorkerPool。长命令会占住一个单元直到结束。
