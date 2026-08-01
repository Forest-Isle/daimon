# 21 · CLI 参考 — daimon 子命令

> 入口 `cmd/daimon` · cobra root `daimon`

主二进制 `daimon` 既是常驻运行时（`start`）也是治理运维工具。运维命令对 `~/.daimon` 只读或确定性操作——变更/不可逆动作保留人签（宪法第 4 条）。

## 顶层命令

```
daimon <command> [flags]
```

| 命令 | 职责 | 文件 |
|---|---|---|
| `start` | 启动常驻运行时（首次交互触发 setup 向导）| `main.go`/`setup.go` |
| `version` | 版本 | `main.go` |
| `tui` | 启动 TUI 控制台 | `tui.go` |
| `skill` | 技能管理（list/install/remove/drafts/promote/demote/update）| `skill_promote.go` |
| `memory` | 迁移、状态、Trace、向量、GC、候选/冲突人工闭环、召回基准与质量门禁 | `memory.go`/`memory_quality.go`/`bench.go` |
| `mcp serve` | 作为 owner-bound MCP server 暴露能力 | `mcp_serve.go` |
| `soul` | 加密导出/导入整个状态目录 | `soul.go` |
| `replay` | 离线回放评测（重打分/回归/金丝雀）| `replay.go` |
| `correct <session-id>` | 标记回放 session 为已纠正（回归门控）| `correct.go` |
| `proposals` | 提案队列查看 | `proposals.go` |
| `costs` | 成本/ROI 月报 | `costs.go` |
| `undo` | 撤销可逆行动 | `undo.go` |
| `holds` | 补偿性 hold 队列（list/recall）| `holds.go` |
| `world` | 世界模型（history/revert 身份）| `world.go` |
| `attention` | 路由规则（history/revert）| `attention.go` |
| `trust` | 信任等级（list/correct）| `trust.go` |

## start — 运行时

```bash
daimon start [-c <config>] [-d|--dev]
```

- `-c, --config`：配置路径（空则自动发现 `FindConfigPath`）。
- `-d, --dev`：dev 模式用 `configs/daimon.yaml`。
- 首次交互运行触发 `runSetupWizard`（`setup.go`）生成配置。

## replay — 回放评测（[11-replay.md](11-replay.md)）

```bash
daimon replay [--replays <dir>] [--session <id>]              # 离线分析录制
daimon replay --against <config> [--judge-model M] [--max-exchanges N]  # 重打分
daimon replay --against <config> --canary [-c <config>] [--dev]         # 金丝雀门控
```

| flag | 作用 |
|---|---|
| `--replays` | 录制目录（默认 `~/.daimon/replays`）|
| `--session` | 限单 session |
| `--against` | 候选配置重跑录制 exchange（耗 token）|
| `--canary` | 对 must-pass 回归集（corrected ∪ salvaged）门控，**fail 退出码非零**；需 `--against` |
| `-c, --config` | 回归纠正的主配置（自动发现）|
| `--judge-model` | judge 模型（默认候选配置 model）|
| `--max-exchanges` | 重打分 exchange 上限（默认 20，0=无上限）|

## 治理运维命令

### trust（[08-action.md](08-action.md)）
```bash
daimon trust list                       # 列自治/信任等级
daimon trust correct <class> <context-key>  # 经纠正撤销自治（冻结升级）
```

### holds（[08-action.md](08-action.md)）
```bash
daimon holds list        # 列待执行补偿性 hold
daimon holds recall <id> # 撤回（<1s）
```

### undo（[08-action.md](08-action.md)）
```bash
daimon undo list             # 列可撤销回执
daimon undo <receipt-id>     # 撤销单个
daimon undo --episode <id>   # 撤销整个情节的全部可逆动作（LIFO）
```
三者互斥。预览路径 + 人签确认（宪法第 4 条）。

### world / attention（自我修改回滚，[13-selfops.md](13-selfops.md)）
```bash
daimon world history [file]      # 身份文件 git 历史
daimon world revert <file>       # 回滚身份到上一版本
daimon attention history [file]  # 路由规则 git 历史
daimon attention revert <file>   # 回滚 rules.yaml
```

### skill（[17-skills-workflow.md](17-skills-workflow.md)）
```bash
daimon skill list / install <slug> / remove <name> / update [slug]
daimon skill drafts              # 列 staging 蒸馏草稿
daimon skill promote <slug>      # 草稿转正（staging→active，人签）
daimon skill demote <slug>       # 活跃技能降级（active→staging，可逆）
```

### costs（[12-economy.md](12-economy.md)）
```bash
daimon costs [...]   # 成本/ROI 月报：by-class $ + value_created + 节流建议
```

### memory：治理运维
```bash
daimon memory migrate-legacy [-c <config>] [--source <dir>]
daimon memory migrate-sqlite [-c <config>] [--dev]
daimon memory rebuild-index [-c <config>] [--dev]
daimon memory verify [-c <config>] [--dev]
daimon memory bench
daimon memory eval [--details]
daimon memory trace <trace-id> [-c <config>] [--dev] [--user U] [--session S]
daimon memory status [-c <config>] [--dev] [--maintenance-limit 500]
daimon memory vector-rebuild [-c <config>] [--dev] [--model M] [--dimension D]
daimon memory gc [-c <config>] [--dev] [--apply]
  [--grace-days 30] [--max-active-per-owner-kind 10000] [--limit 1000]

daimon memory candidates [--user U] [--session S] [--include-secret] [--limit 50]
daimon memory accept-candidate <id> [owner flags]
daimon memory reject-candidate <id> [owner flags]
daimon memory conflicts [owner flags] [--limit 50]
daimon memory resolve <relation-id> <left|right|keep-both>
  [owner flags] [--reason TEXT]

daimon proposals list
daimon correct <session-id>      # 标记 session 已纠正 → 入回归 must-pass 集
```

- `migrate-legacy`：从显式 `--source` 或 `memory.legacy_storage_dir` 幂等导入旧 Markdown；源目录不得与 canonical `memory.storage_dir` 重叠。损坏文件逐个报错，源文件保留。
- `migrate-sqlite`：在 `storage_type=file` 下将既有 SQLite 记忆完整导出到 canonical 文件，并校验文件、projection 与未决 outbox。
- `rebuild-index`：丢弃并从 canonical 文件重建 `memory_file_projection` 与 `memories_fts`；治理与审计表不变。
- `verify`：校验文件路径/格式/hash、projection checkpoint 与未决 outbox，发现缺失、不一致或冲突时返回非零。
- `bench`：在临时 SQLite 中运行 lexical 与 semantic paraphrase 召回基准，输出 Recall/Precision/F1/MRR/Tokens-per-query/Store size，不修改用户数据。
- `eval`：在隔离临时 SQLite 中运行 canonical、robustness、中英文 semantic 与 prompt safety corpus，输出 Recall/Precision/F1/MRR/nDCG、p50/p95、stale injection、owner/secret leak 与 prompt boundary；任一门禁失败返回非零。`--details` 增加逐 query hit ID 证据；不读取用户 DB、不调用远程 LLM。
- `trace`：按 exact owner 读取一条未过期 Trace，只显示 query hash/byte count、source count/latency、aggregate ID、rank/drop reason 和 score breakdown。无 `--user/--session` 表示精确 global owner，不是 maintenance all-owner 视图。
- `status`：读取 canonical 文件/root/bytes、projection 与 outbox 状态，以及 hot/warm、sensitivity、DB、Trace、vector generation、maintenance cursor/lease/backoff。只读。
- `vector-rebuild`：从 canonical memory/journal embedding 构建 exact generation 并原子激活；没有 active generation 时必须显式给 model/dimension。它不会调用 embedding provider 补向量。
- `gc`：默认 dry-run；只有 `--apply` 执行 TTL/quota forget、grace purge 与 candidate expiry。每项 mutation 仍做 revision CAS。
- `candidates`/`accept-candidate`/`reject-candidate`：处理 policy 产生的 pending candidate。无 owner flags 的本地 CLI 使用显式 maintenance/admin view；生产按用户处理时应给 `--user`，secret 还必须给 `--include-secret`。
- `conflicts`/`resolve`：列 needs-review relation；left 选择新事实、right 选择既有事实、keep-both 保留两条。
- owner flags：`--user`、`--session`、`--include-secret`、`--config/-c`、`--dev`；`--include-secret` 要求 `--user`。

### MCP owner binding

```bash
daimon mcp serve [-c config] [--http :8089]
daimon mcp serve --user-id U [--session-id S]
```

- 不传 owner：memory tool 只能看 global public。
- `--user-id`：可见 global public + 精确 user partition。
- `--session-id`：再加入匹配 session partition，且必须同时传 `--user-id`。
- owner 是 server process 的固定信任边界，不从单次 MCP tool payload 接受伪造覆盖。

### Soul export/import

```bash
daimon soul export [-o archive.dsoul] [--dir ~/.daimon]
daimon soul import <archive.dsoul> [--target ~/.daimon] [--force]
```

- 非交互环境用 `DAIMON_SOUL_PASSPHRASE`；否则 TTY 隐藏输入。
- export 前必须停止 runtime，当前没有 SQLite + key 在线一致 snapshot。
- manifest 标记是否包含 `world/memory.key`。若使用 `DAIMON_MEMORY_SECRET_KEY`，archive 不包含环境 key，必须另行保管。

## 全局约定

- 配置自动发现 `FindConfigPath`；`--dev` 全 CLI 齐备用 `configs/daimon.yaml`。
- 运维命令对 `~/.daimon` 只读或确定性文件操作，不触认知路径（零远程 LLM，除 `replay --against` 显式重跑；`memory eval` 仅使用本地确定性 fixture embedder）。
- 不可逆/核心操作（undo/revert/promote）走预览 + 人签确认。

## 典型运维流程

```bash
# 评估换模型是否回归
daimon correct <bad-session-id>            # 标记问题 session
daimon replay --against candidate.yaml --canary   # 金丝雀门控，非零退出=回归

# 撤销一个坏自治情节
daimon holds list                          # 看待执行
daimon undo --episode <episode-id>         # 整情节回滚

# 回滚自我修改的身份
daimon world history identity.md
daimon world revert identity.md
```

下一篇：[22-glossary.md](22-glossary.md) — 术语表与北极星指标。
