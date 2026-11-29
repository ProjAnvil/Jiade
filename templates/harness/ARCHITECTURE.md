# harness 网络架构（不降级版）

[中文](ARCHITECTURE.md) · [English](ARCHITECTURE.en.md) · [README](README.md)

本文对应资料库《Harness Agent 企业级架构：从模型循环到执行边界》。这一版修复了此前两处降级：共享服务令牌、单个临时沙箱。操作命令见 [README.md](README.md)。

## 1. 四层与容器

| 层 | 容器 | 状态 | 对应章节 |
|---|---|---|---|
| 接入 | `gateway`、`console` | 无状态 | 第 2、11 章 |
| 控制 | `brain`、`model-router`、`session` | 脑无状态，会话有状态 | 第 3、5、6 章 |
| 执行 | `policy`、`sandbox-manager`、`sandbox-1..3`、`artifact`、`mcp-server` | 有状态 | 第 7、8、9、12 章 |
| 出口 | `egress-gateway`、`mock-upstream` | 无状态 | 第 11 章 |
| 治理 | `openbao`、`identity`、`postgres`、`worm-store`、`secrets-broker`、`audit`、`telemetry` | 独立故障域 | 第 10、17 章 |

关键不变量不变：Harness 不在沙箱里。控制层与执行层分离。治理层单独成域。

## 2. 网络策略

Compose 没有 CNI，也没有 NetworkPolicy 对象。本模板用「每条流一个双成员 `internal: true` 网络」等价表达。共享网络是全互联，三个服务挂同一网络就会绕过策略网关。

`policy/network-policy.yaml` 声明 21 个工作负载、69 条 flow、3 个特殊网段。`cmd/policygen` 做四件事：

1. 校验 `compose.yaml` 的网络集合、`internal` 标记、每个服务的网络集合、发布端口声明。
2. 校验入口网段关闭 `com.docker.network.bridge.enable_ip_masquerade`。
3. 生成 `deploy/egress/*.conf` 与 `deploy/k8s/networkpolicy.yaml`。
4. 校验生成文件没有漂移。

每条 pairwise 网络都配了独立的 `198.18.x.y/29` 子网。这样绕开 Docker 默认地址池的上限，也避开 `10.0.0.0/8` 禁用段。

三个特殊网段：

- `hp_edge`：`gateway` 发布 `18080:8080`。
- `hp_console`：`console` 发布 `18081:8080`。
- `hp_wan`：只有 `egress-gateway` 一个成员，是唯一出外网的路径。

三者都关闭 IP masquerade。入站由宿主机转发，容器没有出外网路由。

## 3. 身份与零信任

此前所有对等调用共享一个 `X-Service-Token`。现在换成 SPIFFE 风格的工作负载身份。

| 组件 | 职责 |
|---|---|
| `openbao` | file backend 的 KV v2。持有根 CA 私钥、根证书、长期供应商密钥 |
| `identity` | 初始化并解封 OpenBao。签发 SVID。提供 Workload API 与治理 API |
| 共享 Unix socket | 所有 Go 容器挂载 `/run/identity/workload.sock` |
| 各容器唯一 UID | `identity` 用 `SO_PEERCRED` 证明调用者的 UID |

流程：

1. `identity` 启动。它初始化 OpenBao、解封、挂载 KV v2。
2. 它生成 EC P-256 根 CA，把私钥与证书写进 OpenBao。
3. 每个容器用不同 UID 运行。启动时连 Workload API。
4. `identity` 读取内核给出的 UID，查 `HARNESS_IDENTITY_MAP`，签发 SVID。
5. SVID 带 `spiffe://harness.local/<类别>/<角色>` URI SAN。TTL 300 秒。
6. 客户端 240 秒续期。服务端验链并检查 URI SAN。

四类身份落到 URI 的 `<类别>`：`access`、`control`、`execution`、`egress`、`governance`、`operator`。人类身份是 gateway 的 `X-Harness-Token`。租户身份是 `session_id`。

`secrets-broker` 不再从环境变量拿长期密钥。它用自己的 SVID 向 `identity` 的 `/v1/secrets/provider` 取密钥。`GET /v1/token` 给内部派生凭证。`GET /v1/inject` 给真实 provider 返回原始 `Bearer <key>`，只有 egress 调用。`identity` 只允许 `secrets-broker` 的 SPIFFE ID 访问该端点。

`egress-gateway` 在放行前替换 `Authorization` 头。长期密钥不进 brain、policy、sandbox、gateway、console、telemetry。

`Run` 在启用 mesh 时切换到 `RunSecure`。`NewClient` 切换到 mTLS 客户端。langchain-golang 的模型用 `modelconfig.WithHTTPClient(NewClient())` 显式构造。`WithAgentModel` 会自建 HTTP 客户端，绕过 SVID，因此不用。

`/healthz` 允许无客户端证书，供 Compose 探活。其余业务端点由 `ServiceAuth` 要求 SVID。`test/topology.sh` 用无证书探针验证返回 401。

## 4. 预热池与申领

资料库第 8.3 节给出四个动作：定模板、做预热、认领实例、回收实例。本模板对应：

| 动作 | 实现 |
|---|---|
| 定模板 | `sandbox-1..3` 由 compose 声明，各有稳定 hostname。三个单元共享 `sandbox-work` 卷 |
| 做预热 | 三个容器随栈启动。`sandbox-manager` 每 3 秒探活并发布 `sandbox.pool` span |
| 认领实例 | `POST /v1/claims` 原子选一个 ready 单元，标记 busy。租约默认 3600 秒 |
| 回收实例 | `POST /v1/claims/{id}/release` 默认保留工作区。传 `recycle=true` 才删该 session 的目录 |

同一 session 的申领优先复用已绑定单元。工作区路径是 `/workspace/<session_id>`。三个单元共享 GID 10212，目录带 setgid，任何单元都能续用同一工作区。租约过期由后台循环回收并清空该 session 目录。重置失败时单元置为 `offline`。这是 fail-closed。

`policy` 的 `run_command` 不再直连固定沙箱。它先申领，再向申领到的 endpoint 派发，最后释放。长命令走 `run_command_async`：unit 立即返回 `job_id`，命令在后台跑。unit 在作业结束时释放 claim。`GET /v1/exec/{job_id}?cursor=N` 用字节游标读输出。`POST /v1/exec/{job_id}/kill` 取消作业。`HARNESS_EXEC_TIMEOUT_MS` 默认 300000 毫秒，与 E2B、Vercel 默认一致。

暂停与恢复已实现在进程级：单元用 `SIGSTOP` / `SIGCONT` 冻结运行中的子进程，manager 把单元置为 `suspended` 并排除出申领。容器整体暂停仍需 docker socket 或 Kubernetes CRD。单元带 seccomp 拒绝表（禁 `ptrace`、`bpf`、`init_module`、`mount` 等）、`pids_limit=128`、`mem_limit=256m`、`cpus=0.5`，再加 argv 白名单。OrbStack 只有 `runc`，因此仍不是 MicroVM。

## 5. 出口决策

`egress-gateway` 监听 `https://egress-gateway:3128`。调用方必须出示 SVID。

```text
1. CONNECT 或绝对形式请求到达
2. 无 SVID                     -> 401
3. 域名不在白名单              -> 403 + egress.decision span
4. 目标落入禁用 CIDR           -> 403（DNS 解析失败同样拒绝）
5. 命中 inject_credentials_for -> 向 secrets-broker 换短期凭证并替换 Authorization
6. 不接受重定向的直连客户端转发 -> 防止 302 跳出白名单
7. 记录 egress.decision
```

禁用段包含云元数据、环回、私网、运营商级 NAT 与 IPv6 本地段。它们只作用于被代理的目的地。egress 访问 audit、secrets、telemetry 是内部直连。

HTTPS CONNECT 现在做 TLS 拦截。`identity` 签发 5 分钟主机证书，带 `spiffe://harness.local/egress/mitm` URI SAN。网关在 CONNECT 隧道内终止客户端 TLS，读取明文请求，注入 `Authorization`，再用系统根证书连真实上游。客户端信任工作负载根证书，因此叶证书通过 SVID 校验。`mock-upstream` 是本地明文上游，`test/topology.sh` 用它验证头部确实到达上游。

`Run` 的 `/healthz` 短路只处理 origin-form 请求。绝对形式的代理请求不会被误判为探活。

真实 provider 配置：`HARNESS_MODEL_MODE=proxy` 让 model-router 把 Chat Completions 发给 egress。自定义域名必须同时进 `allow_domains` 与 `inject_credentials_for`。`secrets-broker` 的 `/v1/inject` 返回原始 `Bearer <key>`；原先 `/v1/token` 返回 `key.sessionid`，真实 provider 会判 401。宿主需要代理时设置 `HARNESS_UPSTREAM_PROXY`，出口网关用它转发明文请求和 TLS 拦截后的请求。`mock-upstream` 提供 OpenAI 兼容端点，可在无外网时验证全链路。

双成员实验室子网改用 `198.18.x.y/29`。原先的 `10.240.x.y` 落在 `10.0.0.0/8` 禁用段内，会让 `mock-upstream` 被 DNS 决策拒绝。

## 6. 可观测与 Web 控制台

所有服务每 10 秒发 `service.heartbeat` span。`telemetry` 自己直接写状态，避免自发自收。`openbao` 没有 harness 二进制，由 `identity` 探活后代发心跳；`postgres` 由 telemetry 直连探活后代发心跳。21 个容器全部出现在拓扑视图。

`telemetry` 接收两类数据：

- `POST /v1/spans`：本栈的 span 形状，支持单个对象或数组。
- `POST /v1/traces`：OTLP/HTTP JSON 子集，兼容真实 OTel SDK。

它把 span 写进 PostgreSQL 的 `spans` 表，维护指标、决策流、会话索引与 trace 索引，暴露 `/api/v1/overview`、`/api/v1/traces`、`/api/v1/metrics`。

`console` 提供 `/api/v1/overview`、`/api/v1/traces`、`/api/v1/sessions/{id}`、`/api/v1/pool`、`/api/v1/metrics`、`/api/v1/audit-chain`、`/api/v1/worm`、`POST /api/v1/tasks` 与 `POST /api/v1/mcp`。浏览器只连 console。上游调用全部出示 console 的 SVID。

Web 客户端在 `web/`，是纯静态 HTML / CSS / JS。它每 2 秒轮询 overview，渲染 21 个服务的拓扑、指标卡、预热池、trace 瀑布图、决策流与会话回放。治理面板显示 PostgreSQL 审计哈希链、WORM 对象数与 MCP 调用按钮。

span 覆盖资料库第 17 章的五类事件：prompt、审批决定、工具结果、MCP 使用、网络放行/拒绝。分别由 `model.call`、`policy.decision`、`sandbox.exec`、`mcp.usage`、`egress.decision` 承担。五类齐全。

## 7. 一次任务全链路

任务：`run echo harness-ok`。

1. 浏览器 POST `console:18081/api/v1/tasks`。
2. console 用 SVID 转发到 gateway。gateway 校验人类令牌与 token 预算。
3. brain 开 `invoke_agent` span，用 langchain-golang 跑 model ↔ tool 循环。
4. model-router 返回确定性 tool call，发 `model.call` span。
5. brain 把动作发给 policy。policy 发 `policy.decision`，命中 `allow-echo`。
6. policy 向 sandbox-manager 申领单元，派发命令，释放单元。
7. sandbox 单元执行，发 `sandbox.exec`，stdout 回传。
8. brain 追加 `task.completed` 到 session。
9. 全部 span 进 telemetry。audit 写只增事件。
10. console 轮询到新数据，界面显示任务、trace、决策与指标。

## 8. 补齐记录与剩余限制

已修复：共享服务令牌、单沙箱、无预热池、无身份服务、无运维视图、易失状态、内存 checkpoint、无 WORM、无 MCP 证据、HTTPS 无凭证注入、无 HITL 审批闭环、无 checkpoint 恢复、无 SVID 撤销、无租户隔离、无沙箱暂停恢复、只支持短时同步命令。

新增职责：

| 章节 | 实现 |
|---|---|
| 第 5、12、17 章 | PostgreSQL 真源 + 只增事件 + 哈希链 + 原子预算 |
| 第 5 章 | `langgraph/checkpoint/postgres` 持久化 checkpoint |
| 第 17 章 | `worm-store` 只写对象存储，PUT/GET，重复 key 409 |
| 第 7、17 章 | `mcp-server` + `mcp.usage` 证据 + per-client consent |
| 第 11 章 | CONNECT 隧道 TLS 拦截 + 短期凭证注入 |
| 第 11 章 | `CiliumNetworkPolicy` 对照清单 |
| 第 8 章 | seccomp 拒绝表 + pids / mem / cpu 上限 |
| 第 3、7 章 | langgraph `Interrupt` + `Agent.Resume`。待审记录落 PG，policy 查 approved 后才放行发布 |
| 第 5 章 | `GET /v1/checkpoints/{thread}` 与 `checkpoint_id` 恢复，time-travel 可用 |
| 第 10 章 | `svid_issuance` / `svid_revocations` / `svid_revoked_identities`。Unix socket CRL 每 5 秒推送 |
| 第 2、11 章 | `X-Harness-Tenant` 强制。`tenant_budget` 与 `session_tenants` 做隔离 |
| 第 8 章 | `SIGSTOP` / `SIGCONT` 冻结子进程，suspended 单元不参与申领 |
| 第 8 章 | 后台作业、日志游标、会话工作区持久。命令上限 5 分钟，租约 1 小时 |
| 第 6、17 章 | `agent.prompt` / `model.response` / `tool.result` span 落 PG，导出证据对密钥打码 |

HITL 关键点：langgraph 把 `map[string]any` 的 Resume 当作 interrupt-ID 映射。Brain 传 JSON 字符串，工具侧再解析。否则 `Interrupt` 会重新触发，审批无法完成。

仍存在：

| 项 | 原因 |
|---|---|
| Compose 无 CNI | 用 pairwise 网络建模 L3。Cilium 清单是迁移产物，当前底座不能执行 eBPF 策略 |
| 无 MicroVM | OrbStack 只注册 `runc`，无 `runsc` / KVM。沙箱是容器加 seccomp 与 argv 白名单 |
| 单机 | 无独立故障域，无 HA。符合既定「不考虑高可用」约束 |
| 公网 HTTPS 走宿主代理 | 已验证真实 DeepSeek 返回 401（开发密钥）。本地 provider 已验证完整应答 |
| 预热池固定 3 单元 | 无弹性 WorkerPool。长命令占住一个单元直到结束 |
| 无内存快照 | 工作区落在共享卷，RAM 状态不保留 |
| 自管 WORM | 对象用 `chmod 0444`，不是 S3 Object Lock。链头没有外部锁定 |

这些是底座与容量限制，不是职责缺失。

## 10. 语言规范

Go 源码、注释、日志、测试文案、commit message、release notes 一律英文。Web 控制台界面也是英文。中文只出现在中文文档：`README.zh-CN.md` 与本文。

## 9. 校验闭环

- `go test ./...`：离线验证 langchain-golang tool loop、策略结构、生成的 K8s 与 Cilium YAML、`compose.yaml` 与策略一致。
- `make policy-check`：策略漂移检查，不需要 Docker daemon。
- `make smoke`：任务、PostgreSQL 会话回放、审计类型、21 个服务、指标、哈希链、WORM 对象、MCP 证据、HITL 审批/恢复/发布、checkpoint 历史、跨租户 403、沙箱暂停恢复、SVID 撤销、工作负载身份。
- `make topology-test`：24 项运行期探针。8 项已声明可达、1 项 SVID 强制、8 项未声明阻断、1 项 WORM 覆盖拒绝、2 项撤销阻断与恢复、1 项 HTTPS 凭证注入、3 项出口拒绝。
- `make long-exec-test`：20 秒 `sleep` 后台作业、非阻塞轮询、日志游标、跨调用工作区持久、kill。
