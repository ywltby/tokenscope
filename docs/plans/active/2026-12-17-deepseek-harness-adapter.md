# DeepSeek Harness（`dsh`）原生用量接入实施计划

**状态：草案待用户确认。** 本计划仅登记调研结论、核心不变量、实施步骤与验收契约，提交本计划不代表产品功能已生效。

**设计依据**：仓库既有的 [dsh 会话存储与 token 用量前置研究（2026-10-11，基于本机 `0.2.0-rc.2`）](../../research/2026-10-11-dsh-session-storage.md)、上游 [`deepseek-ai/deepseek-harness`](https://github.com/deepseek-ai/deepseek-harness) `master`（截至 `dsh-v0.3.0-rc.4`，2026-12-17）的会话格式迁移与持久化源码，以及 TokenScope 现行 Go + MyGo Native UI 架构（基线 `0.13.1`、7 应用、设置格式 `5`、共同同意修订 `8`）。

---

## 1. 2026-12-17 上游增量调研关键发现

对照 `2026-10-11` 的研究记录，本轮核查上游 `master`（`dsh-v0.3.0-rc.4`）和本机已安装源码，发现 **4 项必须前置锁定的高风险细节**，若沿用朴素解析方案会导致跨版本双计或漏计：

1. **`(session_id, seq)` 不能作为持久请求身份（跨世代迁移会重排 `seq`）**。上游 `dsh-session-format-v1-to-v2` 在把 `v0`/`v1` 会话迁到 `v2`–`v4` 时，会将顶层 `assistant/chunk` 折叠进 `assistant/message.data.stream` 与 `assistant/attempt.data.stream` 并**稠密重排所有存活事件的 `seq`**。如果以 `(session_id, seq)` 入账，用户后续在 `dsh` 重新打开旧 `v0` 会话触发迁移生成 `session.v4.jsonl.zstd` 后，TokenScope 会把整份会话精确双计。
2. **Fork / Rewind / Side / Seeded Subagent 会话包含完整继承前缀（`isSeeded: true`）**。上游 `buildForkSeed` 会把父会话 `[0 .. boundary]` 的事件**原样拷贝**到子会话文件开头，并在切点写入 `{ "type": "session/end-seed", "data": { "inherited": true } }`（`v0`/`v1` 则记录在头行 `inheritedEventCount`）。若直接从头统计子会话，父会话的历史用量会被精确双计，且 `v0→v1` 对无 `message.id` 的旧消息会用子会话 ID 重新生成 `legacy-message:<childId>:<seq>`。
3. **极早期 `v0` 日志存在历史事件名与字段形态**。上游 `dsh-session-format-v0-to-v1` 证实：
   - 压缩事件旧名为 `compact/start`、`compact/summary`、`compact/end`、`compact/prune`（新名为 `compaction/*`），且 `v0` 可缺 `compactionId`（迁移时固定合成为 `legacy-compaction:<sessionId>:<startSeq>`）。
   - pre-react-loop `v0` 的 `assistant/message` 可缺少 `data.message` 包装，模型来源位于 `data.provenance.{provider, model}`，迁移时固定合成为 `legacy-message:<sessionId>:<seq>`。
4. **`v0.3.0-rc` 新增了可选的 SQLite 持久化后端，但官方发行配置仍默认 JSONL**。`packages/session/session-persistence-sqlite` 将数据存放在 `<sessions_root>/.segments/sessions.sqlite`，由用户通过 profile patch 显式开启；`packages/bundle/base/cordis.patch.yml` 等全部官方内置 profile 仍默认启用 `@deepseek-ai/dsh-session-persistence-jsonl`（`<DSH_HOME>/sessions/<project_slug>/<session_id>/session[.vN].jsonl[.zstd]`）。另外，上游 `dsh-session-persistence-sqlite/src/derivations.ts` 的 `llm_calls` 视图明确将 `assistant/message` 与 `compaction/summary` 共同作为模型调用用量源。

---

## 2. 必须保持的核心不变量

1. **只读零触碰**：全程只读打开 `~/.dsh/sessions`（或显式派生/手动配置的 sessions 根），绝不写入、截断、移动、删除原日志、低世代残留文件、`session.lock` 或 `storages/`。`dsh` 在 Windows 上使用命名信号量（`CreateSemaphoreW`）做写者互斥，不阻塞只读并发打开。
2. **纯 Go 零新依赖**：继续保持 `CGO_ENABLED=0`，直接复用 `go.mod` 已锁定的 `github.com/klauspost/compress/zstd`（`v1.18.6`）实现多帧 Zstandard 流式解码，不引入 CGO 或外部 `zstd` 可执行文件。
3. **多帧 Zstd 完整性与撕裂尾帧边界**：
   - `.jsonl.zstd` 由多个串联的带校验和 RFC 8878 独立帧构成（首帧仅含头行，后续每批追加一帧；实测单文件 2 至 97,421 帧，解压后可达 150 MB+）。
   - 禁止 `read_to_end` 整文件解压入内存；必须按 RFC 8878 帧边界流式定位并逐帧校验解压（`io.SectionReader` + 复用 `zstd.Decoder`），仅在一帧完整读至 EOF 且校验和通过后才提交该帧事件。
   - **尾部未写完的撕裂帧**（活跃会话写盘中途遇 EOF）按上游崩溃恢复语义丢弃该残帧，保留前面所有完整帧事件，并置 `FileParse.PendingTail = true`（不登记可复用成功指纹、置 `RetryRequired = true`），下一轮正常刷新自动补齐。
   - 完整帧内部损坏（非法 magic、保留位非零、校验和不符或解压错误）按文件读取失败处理：丢弃本轮该文件结果、计 `IOErrors` 并置 `RetryRequired`，不以半截数据覆盖既有成功指纹。
4. **单会话多世代严格去重**：同一 `<session_dir>` 内可能并存 `session.jsonl.zstd`、`session.v3.jsonl.zstd`、`session.v4.jsonl.zstd` 等多个世代文件。发现阶段按规范文件名解析世代号，每个会话目录**仅选取最高世代文件**（`vN > ... > v1 > v0`），禁止同目录多世代累加。
5. **四桶互斥语义（FRESH / Anthropic 语义，与 OpenAI 相反）**：
   - 上游 `TokenUsage` 明确定义四桶互斥：`inputTokens` 已是**未缓存输入**，**禁止再减去 `cacheReadTokens` 或 `cacheWriteTokens`**。
   - `outputTokens` 已包含 `reasoningTokens`，**禁止重复叠加 `reasoningTokens`**。
   - `cacheReadTokens` 与 `cacheWriteTokens` 可选（不同世代乃至同一文件内可出现 2/3/4/5 键混用），缺失或 `null` 记为 `0`；`CacheWriteSplitKnown = false`（不猜 5m/1h 分档）。
   - 必填字段 `inputTokens`、`outputTokens` 及已出现的可选计数字段必须为非负精确整数；负值、小数、非数值或溢出计 `bad_lines` 并跳过，不得回退掩盖损坏。四桶全零计 `skipped_zero_usage`。全部事件经 `UsageEvent.ValidateBuckets()` 检验。
6. **重试三态状态机闭合**：复刻上游 `dsh-token-meter` `tokenUsageProjectionDefinition`：
   - `assistant/message` 优先取 `data.usage`，缺失时回退到 `data.stream` 中最后一个 `type == "chunk"` 且 `chunk.type == "usage"` 的块；
   - `assistant/attempt` 取其 `data.stream` 中最后一个 `usage` 块；`v0`/`v1` 的顶层 `assistant/chunk` 若在未落 `assistant/message` 时被 `llm/retry-started` / 步结束 / 文件结束关闭，则按等价 `assistant/attempt` 结算；
   - 同 `(turn, step)` 内未出现 `llm/retry-started` 的后续样本**替换**前一样本；出现匹配 `(turn, step)` 的 `llm/retry-started` 时关闭当前槽位并开启新重试槽（`retryIndex++`），后续样本**累加**为独立请求。
7. **Fork 继承前缀防双计**：当 `header.isSeeded == true`（或 `v0`/`v1` `header.inheritedEventCount > 0`）时，严格跳过继承切点之前的所有事件，避免与父会话双计；但继承前缀中的 `request/header` 与 `request/context` 仍推进会话模型上下文，供 fork 后首个 `assistant/attempt` 使用。
8. **跨世代不变的持久请求身份**：所有身份均不依赖文件路径和 `seq`，全部采用紧凑 JSON 数组编码防止分隔符碰撞，复用现有 `event_aliases` / `event_origins`（历史库 schema 维持 **v6**）：
   - `assistant/message`：取 `data.message.id`（极早期无 `data.message` 的 `v0` 按上游规则合成 `legacy-message:<sessionId>:<seq>`），方案 `dsh-message`，别名 `[sessionId, messageId]`，`RecordID` 为 `["msg", messageId]`。
   - `assistant/attempt`：方案 `dsh-attempt`，别名 `[sessionId, turn, step, retryIndex]`，`RecordID` 为 `["attempt", turn, step, retryIndex]`。
   - `compaction/summary`（含 `v0` `compact/summary`）：取 `data.compactionId`（缺失时按上游 `v0-to-v1` 规则从配对 `compaction/start`/`compact/start` 合成 `legacy-compaction:<sessionId>:<startSeq>`），方案 `dsh-compaction`，别名 `[sessionId, compactionId]`，`RecordID` 为 `["compact", compactionId]`。
9. **项目身份仅取头行 `cwd`**：规范化 `header.cwd`（走既有 `projectpath.Normalize`），绝不反解有损目录 slug；缺失或不可规范化时归入 `model.UnknownProject`（`(未知)`）。主会话与任意嵌套深度子代理均独立入账、不建主子层级产品。
10. **历史保留与前置隐私门禁**：来源文件删除、停用或换根不删已保存历史；共同同意修订由 `8` 升为 `9`，设置格式由 `5` 升为 `6`，未经修订 9 同意前零业务读取。测试与原生验收严格隔离 `~/.dsh` 与 `$DSH_HOME`。

---

## 3. 待用户确认的产品与边界决策

以下 3 项已给出推荐方案，实现前请确认是否认可：

| 编号 | 决策点 | 推荐方案 | 备注 / 备选 |
| --- | --- | --- | --- |
| **D1** | `compaction/summary`（及 `v0` `compact/summary`）压缩摘要用量是否纳入 | **纳入**（推荐） | 与 Codex 远程压缩、Antigravity CLI Checkpoint、ZCode 压缩调用及上游 `dsh` `session_llm_calls` 视图保持一致；本机样本单次压缩可达 52 万输入 token。标题生成与搜索辅助调用本地无 usage 字段，在口径文档披露无法补计。 |
| **D2** | `v0.3.0-rc` 可选 SQLite 后端（`<sessions_root>/.segments/sessions.sqlite`）范围 | **首期仅接默认 JSONL（`.jsonl.zstd` / `.jsonl`）**，发现阶段跳过 `.segments/`（推荐） | 上游官方 profile 目前仍默认 JSONL，SQLite 为显式 opt-in；后续若上游转正或用户启用，二期可直接复用刚落地的统一 `sqliteengine` 只读活库 WAL 抽象层读取 `sessions.sqlite`。若希望首期检测到 `.segments/sessions.sqlite` 时额外给出提示，也可一并加入。 |
| **D3** | `DSH_HOME` 的 `~` 前缀展开与路径规则 | **沿用 TokenScope 既有绝对路径规则**（与 `CODEX_HOME`/`CODEBUDDY_CONFIG_DIR` 一致）：仅接受绝对路径，相对路径忽略并给诊断；空白 `DSH_HOME` 视为未设置（推荐） | 上游 Node 端支持 `DSH_HOME=~/...`；若需要也可在非验收隔离模式下仅展开 `~/` 与 `~\` 为 `ctx.Home`（验收隔离模式下禁用）。 |

---

## 4. 详细技术设计

### 4.1 标识、设置与目录发现

- **持久标识**：`model.DeepSeekHarness AgentKind = "deepseek-harness"`，界面显示名 `DeepSeek Harness`，TOML 配置节 `[sources.deepseek_harness]`。
- **固定候选根**：
  - 默认根：`~/.dsh/sessions`（验收根 `<acceptanceRoot>/sources/deepseek-harness/sessions`）。
  - 启动环境派生根：`DSH_HOME`（在 `discovery.CaptureStartupEnv()` 捕获一次），非空绝对路径时追加 `<DSH_HOME>/sessions` 为额外候选根（与 `~/.dsh/sessions` 并存、规范化相同则自动合并去重）；相对或非法路径忽略并输出结构化诊断 `FaultDeepSeekHarnessEnvIgnored`。
  - 既有手动根（`AdditionalPaths`）：直接指向 `sessions` 层，兼容通过 `cordis.patch.yml` / `--patch` 覆写 `session-persistence-jsonl.config.root` 的部署，不调用外部 `dsh` 二进制。
- **受保护目录遍历（`internal/core/source/deepseekharness/discover.go`）**：
  - 仿照 [CodeBuddy 发现实现](../../../internal/core/source/codebuddy/discover.go)，使用 `os.Root` + `discovery.OpenScopedRoot` + `discovery.OpenScopedRegularFile` 锚定固定两级布局：`<sessions_root>/<project_slug>/<session_dir>/<generation_file>`。
  - 顶层跳过非目录与 `.segments` 保留目录；逐会话目录按上游 `parseGenerationLogFilename` 规则识别规范文件名：
    - 压缩：`session.jsonl.zstd`（v0）、`session.v<N>.jsonl.zstd`（`N >= 1`，无前导零、小写 `v`）；
    - 明文：`session.jsonl`（v0）、`session.v<N>.jsonl`（`N >= 1`）；
    - 忽略 `session.lock`、临时/暂存文件及非规范文件名。
  - 每个 `<session_dir>` 只选最高世代的单个规范文件进入认领；若异常目录在同最高世代同时存在 `.jsonl.zstd` 与 `.jsonl`，固定优先 `.jsonl.zstd` 并附一条诊断。
  - 保留 `DirVisitLedger` 根级防重、同应用嵌套最小根认领与跨应用根目录/文件级冲突双边隔离。

### 4.2 解码、解析与性能控制

- **包结构**：`internal/core/source/deepseekharness/`：
  - `discover.go`：`Discover`、`OpenInput`、规范世代文件名解析。
  - `zstd_frames.go`：基于 RFC 8878 的流式帧边界扫描器（支持标准 zstd 帧与 skippable 帧，区分完整帧、尾部撕裂帧与结构损坏），配合 `io.SectionReader` 和复用 `github.com/klauspost/compress/zstd.Decoder` 逐帧流式行读与校验和验证。
  - `parse.go`：`Parse`（同时支持 `.jsonl.zstd` 与 `.jsonl`）、私有解析修订 `const ParseRevision = "dsh-v1"`。
- **廉价行预筛（性能关键）**：
  - 逐帧读出每行原始字节，第 0 行强制校验 `{"type":"session", ...}` 会话头并提取 `id`、`version`、`cwd`、`isSeeded`、`inheritedEventCount`（若有）。
  - 后续事件行先以字节级预检筛选相关事件类型（`"assistant/message"`、`"assistant/attempt"`、`"assistant/chunk"`、`"llm/retry-started"`、`"compaction/summary"`、`"compact/summary"`、`"compaction/start"`、`"compact/start"`、`"compaction/end"`、`"compact/end"`、`"request/header"`、`"request/context"`、`"session/end-seed"`），跳过占 85%+ 的工具调用、用户消息、步/轮边界与收件箱事件，不分配 `content` 正文。
  - 对 `assistant/message` 优先解码 `data.usage` 与 `data.message.{id, source}`（及极早期 `v0` `data.provenance`）；仅在 `data.usage` 缺失时才扫描 `data.stream` 提取最后一个 `usage` chunk，避免为每条消息反序列化庞大的流分片数组。
- **模型回退与未知模型哨兵**：
  - `assistant/message`：`data.message.source.model` → `data.provenance.model` → 最近 `request/context.data.model` / `request/header.data.header.config.model` → `model.UnknownModel`（`"unknown"`）。
  - `assistant/attempt`：最近 `request/context` / `request/header` 模型 → `"unknown"`。
  - `compaction/summary`（及 `compact/summary`）：`data.model` → 最近 `request/context` / `request/header` 模型 → `"unknown"`。
  - 扩展 `AgentKind.IsUnknownModel` 纳入 `model.DeepSeekHarness`，确保缺模型时保留用量但计价与展示名保持未知（即使外置 `pricing.toml` 含 `unknown` 条目也不误计价）。
  - 原始模型 ID 保留原文（含渠道前缀，如 `deepseek/deepseek-v4.1-flash`），交由现有 `pricing` / `catalog` 的末段等价键与官方渠道优先规则统一处理。

### 4.3 去重、历史、缓存与采集协同

- **`internal/core/model/model.go`**：新增 `DeepSeekHarness`，完善 `ParseAgentKind`、`IsUnknownModel` 与 `NativeIdentity()`（解码 `dsh-message` / `dsh-attempt` / `dsh-compaction` 三类 JSON 数组别名）。
- **`internal/core/dedupe/dedupe.go` 与 `internal/core/report/native.go`**：
  - `DeepSeekHarness` 启用 `validateBeforeDedupe`（不可写观察不能淘汰可写观察），同身份采用与 CodeBuddy CLI 一致的确定性裁决 `latestSourceKeyWins`（时间较晚 → 四桶总数较大 → 稳定来源键较大），并纳入 `Dropped` 统计数组。
  - **跨世代缓存切换验证**：当 `session.jsonl.zstd`（v0）升级并出现 `session.v4.jsonl.zstd`（v4）时，发现层只产出 v4 文件；旧 v0 文件因不再处于 `seen` 集合被标记为 `missing`（保留已入账事实），新 v4 文件产出的所有事件因 `dsh-message` / `dsh-attempt` / `dsh-compaction` 别名完全相同而与既有历史幂等命中，**请求数与四桶零增量**。
- **`internal/core/report/collect.go`**：
  - `stampFile` 经 `deepseekharness.OpenInput` 取样并保留亚毫秒修改时间（与 CodeBuddy CLI / Codex 一致）。
  - `requiresStable` 纳入 `DeepSeekHarness`：读取期文件变化或帧校验/IO 失败丢弃本轮该文件结果并置 `RetryRequired = true`；仅末尾撕裂帧/未换行尾段走 `PendingTail = true`，提交完整前缀且不缓存成功指纹，下一轮刷新自动补采。
- **CCS 导入边界**：`internal/core/ccsimport` 维持仅导入 Claude / Codex 历史，不把 DeepSeek Harness 混入 CCS 导入范围。

### 4.4 界面、图标、双语、同意与隔离

- **桌面界面（遵守 [DESIGN.md](../../../DESIGN.md)）**：
  - 汇总页第一行筛选图标从 8 个扩为 **9 个纯图标**（全部 + 8 应用：Claude Code、Codex、WorkBuddy、WorkBuddy AI、Antigravity CLI、CodeBuddy CLI、ZCode、DeepSeek Harness），在最小窗口 `980×620` 下单行不折行、不溢出，方向键与 Tab 顺序一致。
  - 设置页「数据源」按同一顺序展示 **8 个应用总开关**，仅对已有历史自定义配置的应用显示「重置为默认」。
  - 新增项目自绘、可合法分发的 SVG 图标 `resources/icons/deepseek-harness.svg`，注册至 `resources/icons/icons.go`、`internal/ui/views/dashboard.go`（`agentIDs` / `agentSVG` / `appName`）、`scripts/build-inputs.json` 及 `internal/e2e/scenarios_ui_visual.go`。
- **隐私与协议（共同同意修订 `8 → 9`）**：
  - 同步更新 `docs/privacy.md` 与 `docs/terms.md`，逐项披露 DeepSeek Harness 的读取范围（`~/.dsh/sessions`、`$DSH_HOME/sessions`、既有手动根下的规范会话日志，仅提取会话头 `cwd`/`id` 与事件中的时间、模型、身份及四桶用量，不保存对话正文/工具输出，不读凭据 `.credentials.yaml`、`settings.yaml`、`attachments/` 或 `profiles/`）。
  - 更新 `locales/zh-Hans.json`、`locales/en.json` 的 `pairedConsent`（修订 9）与 `dshEnvIgnored` 等诊断文案，并通过 `go tool mygo generate` 重新生成 `locales/catalog_gen.go`。
- **设置升级与隔离**：
  - `settings.SettingsFormatRevision` 由 `5` 升为 `6`，在 `scripts/fixtures/settings_migrations.json` 增加 `1->6`、`2->6`、`3->6`、`4->6`、`5->6`、`6->6`（`sources.deepseek_harness.enabled = true`, `allow_missing: true`），同步 `internal/core/persistentformat/format_test.go`。
  - 在 `internal/core/acceptance/preflight.go`、`scripts/run_go_tests.py`、`scripts/prepare-native-acceptance.ps1`、`internal/e2e/session.go` 中全面保护 `~/.dsh` 与 `$DSH_HOME` 并从测试/验收子进程剥离宿主 `DSH_HOME`。
- **离线金标**：遵循 ZCode 在 `internal/core/golden/export.go` 的先例，在 v0.11 归档金标对比出口过滤 `DeepSeekHarness` 保持既有 7 组离线金标不漂移，并新增独立的 DeepSeek Harness 金标导出/witness 定向测试。

---

## 5. 分步实施顺序（TDD：每步先红后绿）

每一步先编写能区分新旧行为的失败测试，再接入实现与回归。

| 步骤 | 改动范围 | 完成标准（可验收条件） |
| --- | --- | --- |
| **DH1　注册、设置升级与隐私门禁** | `internal/core/model/`、`internal/core/settings/`、`internal/core/source/discovery/`、`internal/core/acceptance/preflight.go`、`internal/core/persistentformat/`、`docs/{privacy,terms}.md`、`locales/`、`scripts/{run_go_tests.py,prepare-native-acceptance.ps1,fixtures/settings_migrations.json}`、`internal/e2e/session.go` | `SettingsFormatRevision == 6`、`PrivacyPolicyRevision == 9`；修订 1–8 升级与新装均在同意前零读取；同意后默认启用第 8 来源并保留原 7 个开关和历史；`~/.dsh` 与 `$DSH_HOME` 纳入全部测试与验收隔离守卫。 |
| **DH2　发现、多帧 Zstd 与解析器** | 新增 `internal/core/source/deepseekharness/{discover,zstd_frames,parse}.go`、单测及 `testdata/fixtures/deepseekharness/` | 覆盖全部合成夹具：多帧 zstd（≥2 帧且首帧仅头行）、skippable 帧、尾部撕裂帧（`PendingTail`）、完整帧损坏报错、明文 `.jsonl` 与未换行尾段、多世代同目录择最高代、`v0`/`v3`/`v4` 2/3/4/5 键混用、极早期 `v0` `provenance` 与 `compact/summary`、重试三态状态机、`isSeeded` fork 继承前缀过滤、深度 ≥2 子代理、缺 `cwd` 归 `(未知)`、缺模型归 `unknown`、畸形行跳过计数、越界链接拒绝。 |
| **DH3　采集、去重、历史与计价接线** | `internal/core/dedupe/`、`internal/core/report/{collect,native,source_status}.go`、`internal/core/history/`、`internal/core/pricing/`、`internal/core/catalog/` | 跨轮、多根副本、目录移动、`v0 → v4` 世代迁移后重扫、撕裂帧补全、删除/停用来源均保持相同请求数与四桶；`unknown` 哨兵在汇总与明细均按未知计价；常规模型沿既有等价键与官方优先规则计价。 |
| **DH4　桌面入口、图标与文档同步** | `resources/icons/{deepseek-harness.svg,icons.go}`、`internal/app/controller/settings.go`、`internal/ui/views/{dashboard,settings,notices}.go`、`scripts/build-inputs.json`、`DESIGN.md`、`docs/stats-semantics.md`、`CLAUDE.md`、`README.md`、`internal/ui/views/interaction-contracts.tsv` | 设置 8 个开关、汇总「全部＋8 应用」9 个纯图标；`980×620` 中英文与浅深主题不折行、不溢出、键盘顺序正确；`go tool mygo i18n check` 与 `python -B scripts/build_inputs.py --check` 通过。 |
| **DH5　全链路集成、E2E 与发版准备** | `internal/core/golden/`、`internal/core/integration_test/`、`internal/e2e/`（含 `privacy-revision8-consent`、9 图标视觉校验与来源开关/隔离场景）、`scripts/inspect_history.py` | 4 组 Go 全量门禁（普通、`--acceptance`、`--race`、`--race --acceptance`）与受控原生实窗 E2E 全绿；若获用户单独授权，再执行隔离的本机 `~/.dsh/sessions` 只读脱敏对账。提 PR 前按 `CLAUDE.md` 发版清单先登记 `v0.13.1` 升级基线并执行 `bump_version.py --bump minor`。 |

---

## 6. 定向验收场景矩阵（全部使用手工合成夹具）

| 编号 | 合成场景 | 期望结果 |
| --- | --- | --- |
| **T1** | 双帧 `.jsonl.zstd`（第 1 帧仅头行，第 2 帧含 2 条 `assistant/message`：四键 + 五键混用） | 解出 2 次请求；`inputTokens` 直接入非缓存输入（不减 `cacheReadTokens`），`reasoningTokens` 不叠加输出，四桶守恒。 |
| **T2** | 同会话目录并存 `session.jsonl.zstd`（v0）与 `session.v4.jsonl.zstd`（v4）；另做分轮测试：第 1 轮只有 v0，第 2 轮新增迁移后的 v4（`seq` 已因折叠 `assistant/chunk` 发生重排） | 单轮仅读 v4 不双计；分轮从 v0 过渡到 v4 后历史请求数与四桶净增为 **0**（验证 `dsh-message` / `dsh-attempt` / `dsh-compaction` 跨代不变性）。 |
| **T3** | 重试状态机：同 `(turn, step)` 内 `assistant/attempt`(带 usage) → `assistant/message`(带 usage，无 retry)；另一 `(turn, step)` 内 `assistant/attempt`(带 usage) → `llm/retry-started` → `assistant/message`(带 usage)；另有 `assistant/attempt`(stream 无 usage) → `llm/retry-started` → `assistant/message` | 第 1 组替换计 1 条；第 2 组累加计 2 条（`attempt` 取最近 `request/context` 模型）；第 3 组计 1 条；总量与上游 `tokenUsageProjectionDefinition` 逐位一致。 |
| **T4** | 压缩摘要：`v4` `compaction/summary`（带 `compactionId`）与 `v0` `compact/start` + `compact/summary`（缺 `compactionId`）各一条，且跨 `v0 → v4` 迁移 | 均正常入账（若 D1 确认纳入）；`v0` 合成的 `legacy-compaction:<sessionId>:<startSeq>` 与 `v4` 一致，迁移零双计。 |
| **T5** | Fork 与多层子代理：主会话 A（depth 0）→ 非 seeded 子代理 B（depth 1）→ 二层子代理 C（depth 2）；另建从 A fork 的 `isSeeded: true` 会话 D（含拷贝自 A 的 2 条 `assistant/message` + `session/end-seed {inherited:true}` + 1 条新 `assistant/message`） | A + B + C 全量入账无双计；D 仅入账切点后的 1 条新请求（前 2 条继承事件不双计）；所有会话按头行 `cwd` 归入同一项目。 |
| **T6** | 活跃写入与故障恢复：完整帧后追加半个撕裂 zstd 帧 → 首次采集 → 补全该帧后二次常规查询；另测完整帧校验和损坏与畸形 JSON 行 | 撕裂帧首次提交完整前缀并置 `PendingTail`/`RetryRequired`，补全后常规刷新自动增量补齐且不重计；校验和损坏整文件拒收并在修复后恢复；畸形 JSON 行计 `bad_lines` 并跳过。 |
| **T7** | 跨时区、缺字段与隐私隔离：北京时间午夜两侧各一条、无 `cwd`（`_no-cwd`）、缺模型（与外置 `pricing.toml` 含 `unknown` 条目同测）、相对 `DSH_HOME`、跨应用根冲突、修订 8→9 重新同意、停用后历史可查 | 按冻结统计时区准确分日；无 `cwd` 归 `(未知)`；缺模型不误计价；相对 `DSH_HOME` 给诊断且不影响默认根；同意前零业务读取；停用后历史保留。 |

---

## 7. 验证命令入口（实施阶段执行）

```powershell
# 定向包测试（实施过程）
$env:GOMAXPROCS = '4'
python -B scripts/run_go_tests.py ./internal/core/source/deepseekharness ./internal/core/source/discovery ./internal/core/acceptance
python -B scripts/run_go_tests.py ./internal/core/model ./internal/core/dedupe ./internal/core/history ./internal/core/report ./internal/core/pricing
python -B scripts/run_go_tests.py ./internal/core/settings ./internal/app/privacy ./internal/ui/views ./internal/core/integration_test
go run ./cmd/print-persistent-formats

# 全量本地门禁与资源校验（收口阶段，竞态需 C:\msys64\ucrt64\bin）
$env:PATH = "C:\msys64\ucrt64\bin;$env:PATH"
$env:CGO_ENABLED = '0'
$env:GOFLAGS = '-tags=mygo_nowebview'
go vet ./...
go vet -tags 'mygo_nowebview,acceptance' ./...
go tool sqlc diff
go tool mygo i18n check
python -B scripts/build_inputs.py --check
python -B scripts/run_go_tests.py
python -B scripts/run_go_tests.py --acceptance
python -B scripts/run_go_tests.py --race
python -B scripts/run_go_tests.py --race --acceptance
```

受控原生验收按 [CLAUDE.md](../../../CLAUDE.md) 流程用 `scripts/record-acceptance-build.ps1` 构建并执行 `go run ./cmd/native-acceptance --scenario <场景> --out <唯一证据目录>`，覆盖修订 8→9 隐私重同意、`ui-source-paths`、`ui-identity`、`ui-system` 与 `ui-visual`。
