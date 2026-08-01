# Daimon

**铁打的代理，流水的脑。** Daimon 是一个用 Go 编写的本地优先、单用户主权个人 Agent 运行时。

Agent 的身份、价值观、技能、信任、世界模型和审计历史都保存在本地磁盘；LLM 只是可替换的认知 Provider，而不是身份本身。因此更换模型、做回归评测时，不需要丢弃 Agent 的连续性。

> **Alpha（`0.2.0`）**：面向单用户、本地优先场景。自治 Heart、Sleep 和 SelfOps 路径默认关闭；运行中断后，目前还不能从 Episode 的精确中间位置持久化续跑。

> 模块：`github.com/Forest-Isle/daimon` · Go 1.25.11 · 主二进制：`cmd/daimon`

[English](README.md)

## 功能特性

- **事件驱动自治** — 消息、定时器、文件、邮件和日历事件进入持久化 heart，再由 attention 路由。
- **认知必须交账** — 每个有界 episode 都以结构化 Outcome 收尾，并写入 world journal。
- **行动受控** — 工具副作用统一经过价值检查、信任等级、可逆性分类、hold 窗口、undo、验证和审计。
- **本地持久状态** — `~/.daimon` 下的 canonical Markdown 记忆文件与 SQLite 运维状态共同保存身份、承诺、技能、行动回执和运行历史。
- **长期记忆写入治理** — 确定性写策略把已验证事实与模型推断分开；证据、待确认候选、typed proposal、冲突关系、revision CAS 与变更事件都在同一 World 事务内可审计。
- **可度量混合召回** — intent planner 对 owner 过滤后的 lexical/semantic 候选做 RRF、确定性特征重排、有界 Feedback 权重、结构化当前轮 claim 抑制、MMR 式多样化、source/kind 配额和 token packing，并持久化隐私安全的逐结果分数轨迹。
- **策略化隐私存储** — 精确 owner 分区与 `public`/`private`/`secret` 策略统一约束 prompt、embedding、replay、训练和导出；secret 正文使用 AES-256-GCM envelope，绝不进入 FTS/向量索引。
- **Episode 记忆原子化** — memory 文件 intent、commitment、journal、proposal、identity 写入与 Outcome 在同一 SQLite 事务提交；CAS outbox 幂等落盘且不会覆盖人工修改。
- **有界生命周期与维护** — TTL/配额/grace-period GC、批量遗忘、永久删除审计、候选与 30 天 Recall Trace 过期、持久化 cursor/lease/backoff 与原子向量 generation 切换，让长期运行状态可运维。
- **离线持续改进** — sleep 作业整固状态、蒸馏重复工作流、生成提案并维护运行时。
- **模型回归门控** — replay 与确定性 canary 套件在模型晋升前比较行为变化。

## 架构

```mermaid
flowchart LR
    Sources[消息 · 邮件 · 文件 · 日历 · 定时器] --> Heart[heart]
    Heart --> Attention[attention]
    Attention -->|认知| Episode[episode]
    Attention -->|唤醒| User((用户))
    Chat[Telegram · TUI] --> Agent[agent]
    Agent --> Episode
    Episode --> Mind[mind.Provider]
    Episode --> Tools[受 action 治理的工具]
    Episode --> World[(world + SQLite + memory files)]
    World --> Sleep[sleep · proposals · replay · economy · selfops]
```

`internal/gateway` 是组合根。交互渠道与自治事件最终汇入 episode 内核，共用同一条工具治理链。包边界和端到端数据流见 [as-built 架构文档](docs/architecture/README.md)。

## 快速开始

环境要求：Go 1.25.11、CGO，以及用于 SQLite FTS5 的 C 编译器。

### 从源码构建

```bash
cp configs/daimon.example.yaml configs/daimon.yaml
# 在 configs/daimon.yaml 中配置 LLM Provider/API key，或通过环境变量注入。

make build
./bin/daimon version
./bin/daimon tui -c configs/daimon.yaml
# 或启动常驻运行时：
./bin/daimon start -c configs/daimon.yaml
```

### Docker

Docker Compose 需要本地配置文件，并通过 `daimon-data` volume 将用户状态持久化到 `/home/daimon/.daimon`：

```bash
cp configs/daimon.example.yaml configs/daimon.yaml
# 在 configs/daimon.yaml 中设置 telegram.allowed_user_ids，然后导出其中引用的密钥。
export ANTHROPIC_API_KEY="..."
export TELEGRAM_BOT_TOKEN="..."
docker compose up --build
```

容器以非 root 的 `daimon` 用户运行。除非将 `server.enabled` 设为 `true`，否则管理端仍保持关闭；若要在 Docker 中启用，还需把 `DAIMON_ADMIN_TOKEN` 传入容器，并根据预期的 Docker 网络策略选择可访问的监听地址。

### Release 压缩包

GitHub Releases 为 Linux 和 macOS 的 amd64、arm64 发布原生 CGO 压缩包：

```text
daimon_linux_amd64.tar.gz
daimon_linux_arm64.tar.gz
daimon_darwin_amd64.tar.gz
daimon_darwin_arm64.tar.gz
```

每个压缩包都包含 `daimon`、`LICENSE` 和 `README.md`，并同时发布 `checksums.txt`。

安装发布压缩包（按机器设置 `OS` 和 `ARCH`）：

```bash
VERSION=v0.1.0 OS=darwin ARCH=arm64
archive="daimon_${OS}_${ARCH}.tar.gz"
base="https://github.com/Forest-Isle/daimon/releases/download/${VERSION}"
curl -LO "$base/$archive"
curl -LO "$base/checksums.txt"
grep " $archive$" checksums.txt | shasum -a 256 -c -
tar -xzf "$archive"
./daimon version
```

核心验证命令：

```bash
make build-bin
make vet
make test-short
make test        # 完整 CGO + fts5 + race 测试
```

## CLI

主程序提供 `start`、`tui`、`skill`、`memory`、`mcp`、`replay`、`canary`、`proposals`、`costs`、`correct`、`undo`、`holds`、`world`、`attention`、`trust` 和 `soul` 命令。

```bash
daimon canary run --config candidate.yaml   # 确定性模型门控
daimon trust list                           # 查看自治信任等级
daimon holds list                           # 查看延迟执行的行动
daimon undo list                            # 查看可撤销行动回执
daimon world history identity.md            # 查看自我修改历史
daimon soul export                          # 导出可迁移的身份状态
daimon memory migrate-sqlite                # 将现有 SQLite 记忆导出为 canonical 文件
daimon memory migrate-legacy --source <dir> # 显式导入旧版 Markdown 记忆
daimon memory rebuild-index                 # 从文件重建 SQLite 检索 projection
daimon memory verify                        # 校验文件、projection 与 outbox 投递
daimon memory bench                         # 运行召回基准
daimon memory eval --details                # 离线运行质量/隐私门禁并输出逐 query 证据
daimon memory trace <id> --user <id>        # 查看 exact-owner、无正文的排序 Trace
daimon memory status                        # 查看存储、Trace、向量 generation 与维护 cursor
daimon memory gc                            # 默认预演保留策略；加 --apply 才执行
daimon memory candidates --user <id>        # 查看等待审核的治理候选
daimon memory conflicts --user <id>         # 查看未解决的记忆关系
daimon mcp serve --user-id <id>              # 暴露 owner-scoped MCP 记忆工具
```

精确参数以 `daimon <command> --help` 为准，完整命令地图见 [CLI 参考](docs/architecture/21-cli-reference.md)。

## 配置与状态

[configs/daimon.example.yaml](configs/daimon.example.yaml) 是权威配置地图。配置依次来自内置默认值、显式 `-c` 文件或自动发现文件、环境变量展开，以及持久化 feature 覆盖。

`memory.context_token_budget` 限制每个 episode prompt 中召回记忆段的估算 token 数，默认值为 `1200`；`memory.semantic_retrieval` 控制可选的 embedding 通道。每条向量都记录 model 与 dimension，切换 Provider 后通过可重建 generation 维护。生产后端当前仍是 exact `O(N)` cosine scan；`VectorIndex` 是未来替换 SQLite ANN 后端的稳定接缝。被 rollup 覆盖的原始 journal 行仍以低权重归档源参与召回，不会变成“存着但想不起来”。

每次绑定 exact owner 的在线检索都会 best-effort 保存 30 天 Trace，其中只有 query 的 SHA-256/字节数、aggregate ID、rank 与数值分解，不保存 query/title/content。Feedback 必须引用未过期 Trace；非 `missing` 标签还必须引用该 Trace 中真实出现的 memory。`helpful`、`irrelevant`、`stale`、`wrong` 在下次召回中分别施加 `1.05`、`0.80`、`0.55`、`0.35` 的确定性有界权重。Trace 写入失败不影响成功 hits；Sleep 会清理过期 Trace/Feedback 明细且不产生 canonical `world_changes`。

secret 记忆默认使用 `~/.daimon/world/memory.key`，也可通过 `DAIMON_MEMORY_SECRET_KEY` 注入 32-byte hex key。轮换期间必须保留旧 key，执行 `daimon soul export` 前应停止 runtime；若使用环境 key，还要单独保管它。`private` 表示仅 owner 可见且不可用于训练，本地 replay 文件仍可能保存其事件，并不等价于“只能由本地模型处理”；`secret` 还会被排除在 prompt injection、FTS、embedding、remote LLM 与普通 replay/DPO payload 之外，只保留脱敏运维元数据。

长期记忆默认使用 `memory.storage_type: file`：`memory.storage_dir` 下按 owner 分区的 Markdown 文件是 canonical truth，SQLite `memories`、FTS 与向量只是可重建的检索/兼容 projection。secret 记录使用加密 `.enc` envelope，明文不会进入文件或事务 outbox。Episode 写入在同一 SQLite 事务中追加不可变 CAS intent，由启动、Episode 收尾和周期 worker 通过原子 rename 与冲突检测落盘；召回前会刷新人工文件修改，人工删除则退役对应 projection。

`memory.storage_type: sqlite` 仅保留用于回滚兼容。已有安装切换到 file 模式前，先执行 `daimon memory migrate-sqlite`，再执行 `daimon memory verify`；需要恢复检索层时使用 `daimon memory rebuild-index`。旧版导入与 canonical 目录严格分离：配置 `memory.legacy_storage_dir` 或传入 `daimon memory migrate-legacy --source <dir>`，不能指向 `storage_dir`。

用户状态位于 `~/.daimon`，包括身份与价值文档、attention 规则、技能、Agent 定义、MCP 配置、feature 状态和 SQLite 数据库。密钥应通过 `${VAR}` 引用注入，不应直接提交到 YAML。详见 [数据层说明](docs/architecture/19-data-layer.md)与[安全模型](SECURITY.md)。

可选的管理 HTTP 端仅由 YAML `server` 配置控制，不属于运行时 Feature Registry。它默认关闭，默认监听 `127.0.0.1:8080`。启用时必须设置 `server.token: "${DAIMON_ADMIN_TOKEN}"`，且该环境变量必须解析为非空值；不要把 token 提交到版本库，访问 `/api/*` 路由时需发送 `Authorization: Bearer <token>`。`GET /health` 有意保持免认证；当前私有路由只有只读的 `GET /api/sessions`。

## 项目文档

- [架构索引](docs/architecture/README.md) — 当前实现的权威 as-built 文档。
- [架构导读](docs/ARCHITECTURE_GUIDE.md) — 面向新维护者的数据流和代码导览。
- [Daimon 蓝图](DAIMON_BLUEPRINT.md) — 设计意图与目标态不变量；当前行为以 as-built 文档为准。
- [贡献指南](CONTRIBUTING_zh.md) — worktree 流程和验证矩阵。
- [Soak Runbook](docs/SOAK_RUNBOOK.md) — 长时间运行验证手册。

## License

见 [LICENSE](LICENSE)。
