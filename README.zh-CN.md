# jiade

[English README](README.md)

**jiade**（假的）生成「现实世界大工程的缩影」——**可运行的行业 Go 工程**：微服务、数据库、确定性种子数据、可用 API，一个不少。小到能装进脑子，真到能跑起来。

它脚手架的不是代码片段，而是**整套系统**：一份生产风格架构的可运行微缩版，可用于学习、演示、集成测试，或作为工具实验的基座。

## 0.6.0 新增

`harness` 模板把长命令改成后台作业。提交后立即返回 `job_id`。输出用字节游标读。会话工作区落在共享卷，跨调用保留。`HARNESS_EXEC_TIMEOUT_MS` 默认 300000 毫秒。沙箱租约默认 3600 秒。真实 OpenAI 兼容 provider 可用 `HARNESS_MODEL_NAME`、`HARNESS_UPSTREAM_URL`、`HARNESS_PROVIDER_KEY`、`HARNESS_UPSTREAM_PROXY` 配置。

Go 源码、注释、日志、测试与 Web 控制台文案均为英文。中英架构文档见 [ARCHITECTURE.en.md](templates/harness/ARCHITECTURE.en.md) 与 [ARCHITECTURE.md](templates/harness/ARCHITECTURE.md)。本地 `.env` 被 git 忽略，也不进 `templates.tar`。

## 内置模板

每个模板都是独立的 Go module，自带 README 与 ARCHITECTURE.md，说明其服务、端口、数据库与操作方式。选一个模板，生成可运行副本：

| 模板 | 是什么 | 文档 |
|------|--------|------|
| `bank` | 银行核心系统缩影——7 个 Go 服务、7 个独立 PostgreSQL 库、内部 gRPC 读取、RabbitMQ 命令/事件、Traefik 网关（:18000）、复式记账总账、逐日滚存余额、**durable 支付 saga**（风控→冻结→过账 forward，逆序补偿，运营者 admin gRPC）、**全栈可观测性**（OTel/Jaeger/Prometheus/Grafana + 5 告警）、**dev/prod Kubernetes overlay**（dev = 状态化，prod = 外部状态 + SecretProviderClass）。 | [中文](templates/bank/README.zh-CN.md) · [English](templates/bank/README.md) · [ARCHITECTURE.md](templates/bank/ARCHITECTURE.md) |
| `commerce` | 电商后端缩影——6 个 Go 服务、6 个 PostgreSQL 库、RabbitMQ saga、Traefik 网关。 | [中文](templates/commerce/README.zh-CN.md) · [English](templates/commerce/README.md) · [ARCHITECTURE.md](templates/commerce/ARCHITECTURE.md) |
| `bank_dcn` | DCN 单元化架构仿真——GNS 全局路由（Redis+MySQL）、RMB 可靠消息总线与事务协调（RabbitMQ）、跨 2 个仿真 IDC 的 3 个自包含 DCN 单元、ADM 全局汇总核对、8 项验收用例（爆炸半径、崩溃恢复、幂等、在线扩容、日终批量）、Traefik 统一网关、Prometheus/Grafana/console 可观测体系。 | [中文](templates/bank_dcn/README.zh-CN.md) · [English](templates/bank_dcn/README.md) · [ARCHITECTURE.md](templates/bank_dcn/ARCHITECTURE.md) |
| `harness` | 持久化、不降级的个人版 Harness Agent 生态——21 个容器、PostgreSQL 状态与 langgraph checkpoint、基于 langgraph interrupt 的 HITL 审批/恢复与 time-travel、带哈希链的 WORM 审计、Unix socket CRL 驱动的 SVID 撤销、租户隔离、沙箱暂停恢复、OpenBao 持有的工作负载 SVID 与全链路双向 TLS、3 单元 seccomp 加固的沙箱预热池（后台作业、日志游标、会话工作区持久）、声明式网络策略生成的 69 条双成员隔离网络、默认拒绝出口与 HTTPS 凭证注入、带 per-client consent 的 MCP 代理、OTel 形状遥测、自动生成的 Kubernetes 与 Cilium NetworkPolicy 对照、运维 Web 控制台，控制面基于 `github.com/projanvil/langchain-golang`。模板自身需要 Go 1.26+。 | [中文](templates/harness/README.zh-CN.md) · [English](templates/harness/README.md) · [中文架构](templates/harness/ARCHITECTURE.md) · [English 架构](templates/harness/ARCHITECTURE.en.md) |

```bash
jiade init --template <bank|commerce|bank_dcn|harness> --dir ./myproj
cd myproj && make up
```

详细架构（服务/端口表、数据引擎说明、各模板操作指南）位于各模板目录内——根 README 只做简要总览。

## 环境要求

- **Docker**（含 compose）——跑 postgres 与各服务
- **Go 1.22+**——构建 jiade、运行 seed

## 安装

```bash
go install github.com/projanvil/jiade/cmd/jiade@latest
```

或从源码构建：

```bash
git clone https://github.com/ProjAnvil/Jiade.git
cd Jiade
go build -o jiade ./cmd/jiade
```

## 快速开始

```bash
# 1. 生成工程（模板逐字拷贝）。
jiade init --template bank --dir ./mybank     # 或：--template commerce --dir ./myshop

# 2. 起 postgres + 全部服务并灌入数据。
cd mybank
jiade up      # docker compose up -d
jiade seed    # go run ./cmd/seed --scale=dev --reset

# 3. 经网关探一下公开 REST 端点（端口因模板而异——见各模板 README）。
curl localhost:18000/api/v1/accounts/D0000000001  # bank：Traefik 网关
curl localhost:18100/api/v1/products?limit=1       # commerce：Traefik 网关

# 4. 拆除。
jiade down
```

生成物离开 jiade 也能跑：工程内 `make up` 一步到位（postgres → seed → 全服务），`make seed` 重新灌数。灌数规模与探查端点见各模板 README。

## 工作原理

- jiade 把所有内置模板打成 tar 内嵌（`internal/template/templates.tar`，改动后用 `go generate ./internal/template` 重打包），`init` 逐字拷出——零模板替换。
- `jiade up/down` 在目标目录包装 `docker compose up -d` / `down`（先探测 docker/compose/daemon）。
- `jiade seed` 运行生成物自带的灌数器：建库 → 跑迁移 → 按依赖序灌各域。各步骤幂等。

## 仓库结构

```
cmd/jiade/           CLI 入口（cobra）
internal/cli/        list / init / up / down / seed 命令
internal/template/   内嵌模板 registry（tar 方案）
internal/docker/     docker/compose/daemon 探测
templates/bank/      bank 模板——并排独立 Go project（每个模块目录一个 go.mod，lib/ 共享库，contracts/ gRPC 契约，根 go.work）
templates/commerce/  commerce 模板——并排独立 Go project（每个模块目录一个 go.mod，lib/ 共享库，根 go.work）
templates/bank_dcn/  bank_dcn 模板——并排独立 Go project（每个模块目录一个 go.mod，lib/ 共享库，根 go.work）
docs/superpowers/    设计 spec 与实施计划
```

## 开发

```bash
# jiade 本体
go build ./... && go test ./...

# 某个模板（独立 module，以 bank 为例）
cd templates/bank
go build ./... && go test ./...
go test -tags=integration -p 1 ./...   # 需本机 15432 有 postgres（可用 DB_PORT 覆盖）

# 改动任一模板后重新内嵌：
go generate ./internal/template
```

## License

[MIT](LICENSE)
