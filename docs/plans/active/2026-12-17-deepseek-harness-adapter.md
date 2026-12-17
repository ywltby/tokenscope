# DeepSeek Harness（`dsh`）原生用量接入实施计划

**状态：已按首轮技术审阅修订（修订稿 v2），待最终确认后实施。** 本计划仅登记调研结论、核心不变量、实施步骤与验收契约，提交本计划不代表产品功能已生效。

**设计依据**：仓库既有的 [dsh 会话存储与 token 用量前置研究（2026-10-11，基于本机 `0.2.0-rc.2`）](../../research/2026-10-11-dsh-session-storage.md)、上游 [`deepseek-ai/deepseek-harness`](https://github.com/deepseek-ai/deepseek-harness) `master`（截至 `dsh-v0.3.0-rc.4`，2026-12-17）的会话格式编解码、迁移与持久化源码，以及 TokenScope 现行 Go + MyGo Native UI 架构（基线 `0.13.1`、7 应用、设置格式 `5`、共同同意修订 `8`、历史库 schema `6`）。

---

## 1. 上游 `v0.3.0-rc.4` 源码核查关键发现

对照 `2026-10-11` 研究记录与上游 `master` 源码，以下 **5 项关键事实**直接决定协议边界与防双计设计：

1. **`(session_id, seq)` 不可作为持久请求身份**：`dsh-session-format-v1-to-v2` 在把 `v0`/`v1` 迁到 `v2`–`v4` 时，会把顶层 `assistant/chunk`（及打包分片）折叠进 `assistant/message.data.stream` / `assistant/attempt.data.stream` 并稠密重排 `seq`。
2. **`assistant/attempt` 与 `assistant/message` 共享槽位替换语义**：`dsh-token-meter` 的 `tokenUsageProjectionDefinition` 在同一 `(turn, step)` 且未出现 `llm/retry-started` 时，用后续样本**原位替换**前一样本（`totals - prev + next`），包含**变大、变小与显式归零**；仅在收到同 `(turn, step)` 的 `llm/retry-started` 后才开启新重试槽位并累加。因此 `attempt` 与 `message` 必须共享同一跨轮持久请求身份，才能防止首轮采到 `attempt`、次轮追加 `message` 时双计。
3. **旧版（`v0`/`v1`）与新版（`v2`–`v4`）的 Fork 继承切点及打包行格式不同**：
   - `v0`/`v1` 物理头字段是可选非负整数 **`seedLength`**（`inheritedEventCount` 是解码后的内部字段）；且 `v0`/`v1` 物理行包含打包分片（`text-chunks` / `reasoning-chunks` / `tool-call-chunks`，带 `seq0` 与数组长度），一行承载多个逻辑事件，切点必须按**逻辑 `seq`**（`seq < seedLength`）而非物理行号判定。
   - `v2`–`v4` 物理头字段是 `isSeeded: boolean`，继承切点由会话内**最后一个** `type == "session/end-seed"` 且 `data.inherited === true` 的事件确定（支持 `A → B → C` 多层连续 fork；普通无 `inherited: true` 的 `session/end-seed` 不作为 fork 切点；`isSeeded: true` 却缺标记或 `isSeeded: false` 却带标记均按上游校验器规则拒收）。
4. **旧版（`v0`/`v1`）顶层分片与早期形态需先做逻辑事件归并**：
   - `v0`/`v1` 的 `assistant/message` 可以缺少 `data.usage`，其用量位于被 `sourceEventSeqs`（支持单个整数和闭区间 `[start, end]` 范围编码 `seq-ranges.ts`）引用的顶层 `assistant/chunk` 中；上游迁移器会将这些分片合入 `message.stream`。
   - 上游关闭未结 `assistant/chunk` 尝试的边界事件完整集合为 **`turn/end`、`step/end`、`llm/retry`、`llm/retry-started`**（另含 `session/end-seed`、换 `(turn, step)`、已终结后新 chunk 与 EOF）。
   - 极早期 `v0` 存在旧压缩事件名（`compact/start` / `compact/summary` / `compact/end` / `compact/prune`，缺失 `compactionId` 时合成 `legacy-compaction:<sessionId>:<startSeq>`）以及无 `data.message` 包装的 `assistant/message`（模型来源在 `data.provenance.{provider, model}`）。
5. **可选 SQLite 持久化后端现状与撕裂尾帧行为**：
   - `v0.3.0-rc` 新增了可选的 `@deepseek-ai/dsh-session-persistence-sqlite`（`<sessions_root>/.segments/sessions.sqlite`），全部官方发行 profile 仍默认 `@deepseek-ai/dsh-session-persistence-jsonl`；其 `derivations.ts` 的 `llm_calls` 视图同时纳入 `assistant/message` 与 `compaction/summary`。
   - 上游对撕裂尾帧会尝试 `ZSTD_e_flush` 解压无校验前缀并在下次追加时重写；TokenScope 作为严格只读观测器保持完整帧校验策略，并显式披露差异（见 §2.2）。

---

## 2. 必须保持的核心不变量

### 2.1 只读与零新依赖

- 全程只读打开 `~/.dsh/sessions`（或显式派生/手动配置的 sessions 根），绝不写入、截断、移动或删除原日志、低世代残留文件、`session.lock` 或 `storages/`。`dsh` 在 Windows 上使用命名信号量（`CreateSemaphoreW`）互斥写者，不阻塞只读打开。
- 保持 `CGO_ENABLED=0`，直接复用 `go.mod` 已锁定的纯 Go `github.com/klauspost/compress/zstd`（`v1.18.6`），不引入新依赖或外部二进制。

### 2.2 物理帧边界、撕裂尾帧与 JSON 校验

- **逐帧流式校验解码（`.jsonl.zstd`）**：按 RFC 8878 帧边界扫描标准帧与 skippable 帧，禁止 `read_to_end` 整文件解压入内存；每个完整帧 `[start, end)` 通过 `io.SectionReader` 与复用 `zstd.Decoder` 流式逐行读取并校验内容 checksum，仅在整帧无误读至 EOF 后提交该帧解析结果。
- **撕裂尾帧策略与显式口径披露**：尾部未写完的 zstd 帧（活跃写盘中途或崩溃遗留）一律丢弃该残帧，保留前面所有完整帧事件，并置 `FileParse.PendingTail = true`（不登记可复用成功指纹、置 `RetryRequired = true`），待后续写完或由 `dsh` 修复后下一轮自动补齐。
  - **与上游差异披露**：上游 `dsh` 会用 `ZSTD_e_flush`（关闭帧尾与校验和检查）尝试从撕裂尾帧中恢复完整换行记录；TokenScope 为避免采信未通过帧校验和的半截压缩流，**刻意不采纳残帧内记录**。若 `dsh` 崩溃后用户再未打开该会话触发上游修复，残帧内已落盘的完整事件将保持未计入状态，该边界将写入 `docs/stats-semantics.md`。
- **完整帧损坏**：非法 magic、保留位非零、校验和不符或解压错误视为文件级读取失败，丢弃本轮该文件结果、计 `IOErrors = 1` 并置 `RetryRequired = true`，不覆盖既有成功指纹。
- **明文 `.jsonl`（`compression: 'none'`）**：仅提交带完整 LF/CRLF 换行的记录；末尾非空无换行残段置 `PendingTail = true`。
- **轻量 JSON 信封校验（取代不安全的纯字节预筛）**：对每一条非空 JSONL 行统一做轻量 `json.Unmarshal` 到固定信封结构（`type`、`seq`、`seq0`、`time`、`sourceEventSeqs`、`data json.RawMessage`）：
  - 保证**任意行**（无论是否含目标事件名）的畸形 JSON 都能准确触发 `bad_lines` 并跳过，同时正确处理合法的 JSON 字符串转义事件名（如 `"\u0061ssistant/message"`）；
  - `data` 保持 `json.RawMessage`，不对无关事件类型分配正文对象；仅相关事件类型按需解码最小字段，对 `assistant/message` 仅在缺失 `data.usage` 时才解码 `data.stream`。

### 2.3 单会话多世代选择与 Fork 继承前缀防双计

- **单会话目录仅取最高世代**：同一 `<session_dir>` 内可能并存多个世代文件（如 `session.jsonl.zstd` 与 `session.v3.jsonl.zstd` / `session.v4.jsonl.zstd`），发现阶段仅选取最高世代的规范文件（`vN > ... > v1 > v0`），避免同目录多世代双计。
- **Fork 继承前缀严格跳过（按世代精确切点）**：
  - **`v0`/`v1`**：读取物理头可选字段 `seedLength`（非负精确整数；非法值整文件拒收）。打包分片行（`text-chunks` / `reasoning-chunks` / `tool-call-chunks`）按其数组长度推进**逻辑 `seq`**（`[seq0, seq0 + len - 1]`）。所有逻辑 `seq < seedLength` 的事件均属继承前缀，不计用量；同一 `assistant/chunk` 尝试不得跨越 `seedLength` 边界。
  - **`v2`–`v4`**：读取物理头 `isSeeded: boolean`。当 `isSeeded == true` 时，必须扫描完整已提交事件流并取**最后一个** `type == "session/end-seed"` 且 `data.inherited === true` 的事件作为切点 `cutSeq`（覆盖 `A → B → C` 多层连续 fork；普通无 `inherited: true` 的 `session/end-seed` 不确立切点），所有 `seq <= cutSeq` 的事件均属继承前缀，不计用量。
  - **缺失/矛盾切点拒收**：在 `v2`–`v4` 中，若 `isSeeded == true` 且整文件无 `inherited: true` 标记：文件处于 `PendingTail` 时本轮产出 0 事件并保持 `PendingTail`/`RetryRequired`；文件完整时按上游规则整文件拒收（`IOErrors = 1`、丢弃结果并诊断），绝不误把整份 fork 当成非继承会话入账。若 `isSeeded == false` 却出现 `inherited: true` 标记，同样整文件拒收。
  - **模型上下文跨切点延续**：继承前缀中的 `request/header` 与 `request/context` 仍推进会话活跃模型上下文，供切点后的 `assistant/attempt` / 缺失模型事件继承；切点处清空任何未关闭的旧 `compaction/start` 与旧 `(turn, step)` 挂起尝试状态。

### 2.4 四桶语义、旧版逻辑归并与统一用量状态机

- **四桶互斥语义（FRESH / Anthropic 语义，与 OpenAI 相反）**：
  - `InputTokens = usage.inputTokens`（已是未缓存输入，**禁止再减 `cacheReadTokens` / `cacheWriteTokens`**）；
  - `OutputTokens = usage.outputTokens`（已含 `reasoningTokens`，**禁止叠加 `reasoningTokens`**）；
  - `CacheReadTokens = usage.cacheReadTokens`（缺失或 `null` 为 `0`）；
  - `CacheWriteTokens = usage.cacheWriteTokens`（缺失或 `null` 为 `0`，`CacheWriteSplitKnown = false`）；
  - `inputTokens` 与 `outputTokens` 必填且为非负精确整数；任何已出现的可选数字段若为负数、小数、非数值或溢出，该事件计 `bad_lines` 并跳过，不以回退掩盖损坏；四桶全零不作为正用量入账（见 §2.5 归零撤回规则；若从未产生正用量则计 `skipped_zero_usage`）。每条输出事件均经 `UsageEvent.ValidateBuckets()` 校验。
- **两阶段解析管线（先旧版归并，再统一状态机）**：
  1. **阶段 A（`v0`/`v1` 逻辑事件归并）**：
     - 标准化 `compact/* → compaction/*`、`v0` `compactionId` 合成（`legacy-compaction:<sessionId>:<startSeq>`）与 pre-react-loop `v0` `data.provenance`；
     - 维护挂起中的顶层分片尝试组 `pending`（含普通 `assistant/chunk` 与打包分片 `text-chunks` / `reasoning-chunks` / `tool-call-chunks` 的连续逻辑 `seq` 区间，并记录该组最后一个 `chunk.type == "usage"` 样本）；
     - 遇到 `assistant/message` 时解码其 `sourceEventSeqs`（支持单整数与 `[start, end]` 闭区间范围）：若与当前 `pending` 的 `(turn, step)` 及全部逻辑 `seq` 区间完全匹配，则把 `pending` 捕获的最后 `usage` 样本作为该 `assistant/message` 的 `stream` 回退用量并清空 `pending`（解决 `v0`/`v1` `assistant/message` 缺 `data.usage`、用量只在顶层 chunk 中的回退路径）；
     - 遇到上游全部闭尝试条件——`turn/end`、`step/end`、`llm/retry`、`llm/retry-started`、`session/end-seed`、新 `(turn, step)` 的 chunk、前组已见 `finish` 后再来新 chunk、非匹配 `assistant/message` 或 EOF——均先将 `pending` 结算为一条逻辑 `assistant/attempt` 事件（携带捕获到的最后 `usage` 样本）再处理当前事件。
  2. **阶段 B（全世代统一的用量与重试三态状态机）**：
     - 在继承切点之后，按 `(turn, step)` 维护槽位状态 `(retryIndex, currentObservation)`：
     - 遇到匹配 `(turn, step)` 的 `llm/retry-started`：锁定并提交当前槽位终态（若有），随后 `retryIndex++` 开启新重试槽位（后续样本累加为独立请求）；
     - 遇到 `assistant/attempt`：从 `stream`（或阶段 A 归并结果）取最后一个 `usage` 样本；若有合法用量对象（正值或显式全零），以结算等级 **`provisional_attempt`（等级 1）** 替换当前 `(turn, step, retryIndex)` 槽位；
     - 遇到 `assistant/message`：优先取 `data.usage`，缺失时回退到 `stream`（或阶段 A 归并结果）最后一个 `usage` 样本；若有合法用量对象（正值或显式全零），以结算等级 **`settled_message`（等级 2）** 替换当前 `(turn, step, retryIndex)` 槽位；
     - 遇到 `compaction/summary`（含 `v0` `compact/summary`）：按 D1 纳入，提取 `data.usage`、`data.model` 与 `compactionId` 作为独立压缩调用观察。

### 2.5 共享跨轮身份、原位替换、归零撤回与副本顺序无关性

这是保障长期历史库不双计、不残存脏数据的核心契约（**沿用历史库 schema v6 的 `usage_events`、`event_aliases`、`event_origins`、`event_file_observations`、`history_meta`，不升表结构版本**）：

1. **两类跨世代不变的强身份（均采用紧凑 JSON 数组编码，不依赖文件路径与 `seq`）**：
   - **对话调用槽位（`assistant/attempt` 与 `assistant/message` 共享）**：
     - 方案 **`dsh-slot`**，别名值 `[sessionId, turn, step, retryIndex]`，`UsageEvent.RecordID` 为 `["slot", turn, step, retryIndex]`。
     - `sessionId`、`turn`、`step`、`retryIndex` 在 `v0 → v1 → v2 → v3 → v4` 迁移链中全部 100% 守恒；同一步内未发生 `llm/retry-started` 的 `attempt` 与后续 `message` 精确命中**同一别名与同一 `usage_events` 行**。
   - **压缩摘要调用（`compaction/summary` / `v0` `compact/summary`）**：
     - 方案 **`dsh-compaction`**，别名值 `[sessionId, compactionId]`，`UsageEvent.RecordID` 为 `["compact", compactionId]`（`v0` 缺 `compactionId` 时按上游规则合成 `legacy-compaction:<sessionId>:<startSeq>`，缺 `start` 时兜底 `legacy-compaction-seq:<sessionId>:<seq>`）。
2. **观察排序全序（内存 `dedupe.Events()` 与历史库 `applyDSHObservations` 共用同一函数）**：
   对同一 `dsh-slot` 来自不同来源文件的观察，按严格全序决胜，完全与到达顺序、拆分轮次无关：
   1. **结算等级优先**：`settled_message`（等级 2，含正值与显式全零终值） **>** `provisional_attempt`（等级 1）；
   2. **事件时间戳较晚者优先**（同等级内）；
   3. **四桶总量较大者优先**（同等级、同毫秒时，其中正值 > 零值）；
   4. **稳定来源键（`EventKey`）字典序较大者优先**（最终确定性决胜）。
   其中 `NativeSourceKey()` 对 DeepSeek Harness 显式编码类别前缀（`native|deepseek-harness|msg|...`、`native|deepseek-harness|att|...`、`native|deepseek-harness|cmp|...`），使 `event_file_observations` 无需新增列即可持久保留每份来源文件的结算等级。
3. **跨轮原位替换、数值下调、归零撤回与逆序副本收敛规则**：
   - **同文件跨轮更新（含变大与变小）**：首轮文件 F 写入 `attempt(100)` 或 `attempt(150)` 到 `event_file_observations` 与 `usage_events`；次轮文件 F 追加同槽位 `message(120)`（或新 `attempt(80)`）后，原位覆盖 `(event_id, source_file=F)` 观察行并重新按全序重算该槽位赢家 → `usage_events` **保留原 `id` 原位更新**为 120（或 80），请求数恒为 1。
   - **跨轮显式归零撤回**：若文件 F 在某槽位观测到合法的显式全零终值（`{0,0,0,0}`），解析器产出带结算等级（`settled_message` 或 `provisional_attempt`）的显式撤回指令（扩展 `FileParse` / `history.EventRetraction`）：
     - 先移除文件 F 在 `event_file_observations` 中的旧观察；
     - 若该全零终值为 `settled_message`（等级 2），在 `history_meta` 记录轻量墓碑 `dsh_settled_zero:<slotAlias>` 并清除同槽位所有过时的 `provisional_attempt`（等级 1）观察；
     - 若移除/清除后该槽位已无任何存活正值观察，则在事务内删除该 `usage_events` 行及其别名与来源证据（不复用最高 rowid，遵循 Antigravity 既有退选事务规范），最终呈 **0 请求、0 token**；
     - 若后续任一来源出现合法正值 `settled_message`（等级 2 正值 > 等级 2 零值），自动清除墓碑并入账。
   - **逆序多副本收敛**：无论先读到新版副本 A（`message(80)` 或 `message(0)`）再读到旧版副本 B（`attempt(100)`），还是先读 B 再读 A，或是同轮以 `[A, B]` / `[B, A]` 顺序同时读入，按上述全序与 `dsh_settled_zero` 墓碑裁决后，最终历史库均精确收敛到 A 的终值（`1 请求 / 80` 或 `0 请求 / 0`）。
   - **来源删除或停用保留历史**：文件消失或来源关闭**绝不**发出撤回指令，已保存的 `usage_events` 与观察记录保持不变。

### 2.6 项目、模型、时间与隐私门禁

- **项目身份仅取头行 `cwd`**：规范化 `header.cwd`（走既有 `projectpath.Normalize`），绝不反解有损目录 slug；缺失或不可规范化时归 `model.UnknownProject`（`(未知)`）。主会话与任意深度子代理均独立入账。
- **模型回退与未知模型哨兵**：
  - `assistant/message`：`data.message.source.model` → `data.provenance.model` → 最近 `request/context.data.model` / `request/header.data.header.config.model` → `model.UnknownModel`（`"unknown"`）；
  - `assistant/attempt`：最近 `request/context` / `request/header` 模型 → `"unknown"`；
  - `compaction/summary`（含 `compact/summary`）：`data.model` → 最近 `request/context` / `request/header` 模型 → `"unknown"`；
  - 扩展 `AgentKind.IsUnknownModel` 纳入 `model.DeepSeekHarness`，确保缺模型时保留用量但计价与展示名保持未知（即使外置 `pricing.toml` 含 `unknown` 也不误计价）；有效模型保留原始字符串，交由既有等价键与官方渠道优先计价。
- **时间口径**：事件 `time` 为非负精确整数 Unix 毫秒，UTC 入库；统计日按查询冻结时区换算。
- **隐私门禁与设置版本**：共同同意修订 `8 → 9`，设置格式 `5 → 6`，未经修订 9 同意前零业务读取。

---

## 3. 已定稿的产品与边界决策

| 决策 | 定稿结论 | 实施与披露要求 |
| --- | --- | --- |
| **D1 压缩摘要** | **纳入** `compaction/summary`（含 `v0` `compact/summary`） | 在 `docs/stats-semantics.md` 明确披露：TokenScope 包含压缩摘要真实用量，因而总用量可能高于 `dsh` 自身 `tokenUsage` 投影汇总（差额即压缩摘要消耗）；同时说明 `session/title-llm-request` 与 web 搜索辅助调用本地不记录 usage、无法补计。 |
| **D2 可选 SQLite 后端** | **首期仅支持默认 JSONL（`.jsonl.zstd` / `.jsonl`）**，并探测 `.segments/sessions.sqlite` 给出未覆盖提示 | 目录发现阶段跳过 `.segments/`；若在已启用的 sessions 根下检测到 `.segments/sessions.sqlite` 存在，输出结构化诊断 `FaultDeepSeekHarnessSQLiteUnsupported`（通过 `SourceStatus.Diagnostics` 在汇总与设置页展示），明确提示当前仅统计 JSONL 日志、未覆盖可选 SQLite 持久化后端，且不影响同根既有 JSONL 采集。二期再复用统一 `sqliteengine` 只读活库 WAL 抽象层接入。 |
| **D3 `DSH_HOME` 路径规则与隔离** | **支持绝对路径及 `~` / `~/` / `~\`**，空白视为未设置，其余相对路径忽略并给诊断 | 非验收隔离模式下按上游 `dsh-home-paths` 规则将 `~` / `~/` / `~\` 展开为 `ctx.Home` 并拼接 `sessions`；其余相对路径输出 `FaultDeepSeekHarnessEnvIgnored`。验收隔离模式下不采纳宿主 `DSH_HOME`；同时 `internal/core/acceptance/preflight.go`、`scripts/run_go_tests.py`、`scripts/prepare-native-acceptance.ps1` 的隔离守卫对宿主 `DSH_HOME` **执行相同的 `~` 展开后**纳入受保护物理路径，防止 `DSH_HOME=~/.dsh-custom` 等配置绕过隔离保护。 |

---

## 4. 详细模块改动规划

### 4.1 注册、设置、发现与隔离

- `internal/core/model/model.go` & `fingerprint.go`：新增 `DeepSeekHarness AgentKind = "deepseek-harness"`，扩展 `ParseAgentKind`、`IsUnknownModel`、`NativeIdentity()`（`dsh-slot` / `dsh-compaction`）与 `NativeSourceKey()`（编码 `msg`/`att`/`cmp` 类别）。
- `internal/core/settings/`：新增 `AgentSources.DeepSeekHarness`、`[sources.deepseek_harness]`，`SettingsFormatRevision` `5 → 6`，`PrivacyPolicyRevision` `8 → 9`；同步 `settings_template.go`、`internal/core/persistentformat/format_test.go` 与 `scripts/fixtures/settings_migrations.json`（补齐 `1->6` .. `6->6`）。
- `internal/core/source/discovery/discovery.go`：
  - `orderedApps` 末尾追加 `model.DeepSeekHarness`；
  - `StartupEnv` 捕获 `DSH_HOME`；按 D3 规则展开 `~` / `~/` / `~\`（非隔离模式）并校验绝对路径，生成 `DeepSeekHarnessIgnoredEnv` 诊断字段；
  - 默认根 `~/.dsh/sessions`，验收根 `<acceptanceRoot>/sources/deepseek-harness/sessions`；手动根直接指向 `sessions` 层。
- `internal/core/acceptance/preflight.go`、`scripts/run_go_tests.py`、`scripts/prepare-native-acceptance.ps1`、`internal/e2e/session.go`：保护 `~/.dsh` 与经 `~` 展开后的 `$DSH_HOME`，测试与验收子进程剥离宿主 `DSH_HOME`。

### 4.2 适配器包 `internal/core/source/deepseekharness/`

- `discover.go`：
  - 锚定 `os.Root` + `discovery.OpenScopedRoot` + `discovery.OpenScopedRegularFile`，只遍历固定两级 `<sessions_root>/<project_slug>/<session_dir>/<generation_file>`；
  - 顶层跳过 `.segments` 并探测 `.segments/sessions.sqlite` 存在性，以结构化结果上报 D2 未覆盖提示；
  - 按上游 `parseGenerationLogFilename` 识别规范 `.jsonl.zstd` / `.jsonl` 文件，忽略 `session.lock` 与非规范文件名，每会话目录仅取最高世代（同世代双编码冲突优先 `.jsonl.zstd` 并诊断）。
- `zstd_frames.go`：RFC 8878 流式帧边界扫描器（标准帧 + skippable 帧）、`io.SectionReader` + 复用 `klauspost/compress/zstd.Decoder` 逐帧校验解压，区分完整帧、尾部撕裂帧（`PendingTail`）与完整帧损坏（`IOErrors`）。
- `parse.go`：
  - 轻量 JSON 信封解码与全行合法性校验（P2 #5）；
  - 两阶段解析：阶段 A（`v0`/`v1` `seedLength`、打包分片逻辑 `seq`、`seq-ranges.ts` 区间展开、`sourceEventSeqs` 回退折叠、全量 `closesAttempt` 边界、`compact/*` 与 `provenance` 归并）→ 阶段 B（全世代统一 `(turn, step)` 重试三态状态机、按 `isSeeded` 取最后 `inherited: true` 切点、`compaction/summary` 纳入、正值事件与显式归零撤回输出）；
  - 私有解析修订 `const ParseRevision = "dsh-v1"`。

### 4.3 去重、历史、采集、状态与界面

- `internal/core/dedupe/dedupe.go`：按 `dsh-slot` / `dsh-compaction` 分组，使用共享结算全序决胜（同时保留每份来源文件的观察供历史层落盘 `event_file_observations`），启用 `validateBeforeDedupe`。
- `internal/core/history/`：新增 `deepseekharness.go`（参照 `observations.go` 的 `event_file_observations` 事务模型，零新表），实现 `applyDSHObservations`：支持同文件跨轮增/减原位更新、显式全零撤回与 `dsh_settled_zero:<slotAlias>` 墓碑、逆序多副本收敛、来源删除保留历史，并在纠错前保持事务原子性。
- `internal/core/report/{collect,native,source_status,source_diagnostics}.go`：
  - 接线 `Discover` / `OpenInput` / `Parse`、亚毫秒 `stampFile`、`requiresStable` 与 `PendingTail`；
  - 新增 `FaultDeepSeekHarnessEnvIgnored` 与 `FaultDeepSeekHarnessSQLiteUnsupported` 故障枚举及来源状态透传。
- `resources/icons/`、`internal/app/controller/settings.go`、`internal/ui/views/{dashboard,settings,notices}.go`、`locales/`、`docs/{privacy,terms,stats-semantics}.md`、`DESIGN.md`、`CLAUDE.md`、`README.md`、`scripts/build-inputs.json`、`internal/ui/views/interaction-contracts.tsv`：
  - 新增项目自绘可合法分发的 `resources/icons/deepseek-harness.svg`；
  - 汇总第一行扩为 **9 个纯图标**（全部 + 8 应用），设置页「数据源」展示 **8 个应用总开关**，验证 `980×620` 中英文与浅深主题布局；
  - 同步修订 9 隐私政策、使用条款、双语翻译（`go tool mygo generate` / `i18n check`）和构建输入清单（`build_inputs.py --update` / `--check`）。
- `internal/core/golden/`、`internal/core/integration_test/`、`internal/e2e/`、`scripts/inspect_history.py`：
  - v0.11 归档金标过滤 `DeepSeekHarness`（沿用 ZCode 先例），新增独立金标导出/witness 测试；
  - 更新原生验收场景（修订 8→9 重新同意、9 图标 `ui-visual`、来源开关与诊断）及 `inspect_history.py`。

---

## 5. 分步实施顺序（TDD：每步先红后绿）

| 步骤 | 改动范围 | 完成标准（可验收条件） |
| --- | --- | --- |
| **DH1　注册、设置升级、隔离与隐私门禁** | `model`、`settings`、`discovery`、`acceptance/preflight`、`persistentformat`、`docs/{privacy,terms}.md`、`locales`、`scripts/{run_go_tests.py,prepare-native-acceptance.ps1,fixtures/settings_migrations.json}`、`e2e/session.go` | `SettingsFormatRevision == 6`、`PrivacyPolicyRevision == 9`；修订 1–8 升级与新装同意前零读取；`DSH_HOME` 绝对路径与 `~/`、`~\` 展开及相对路径诊断全部通过；隔离守卫覆盖 `~/.dsh` 与展开后的 `$DSH_HOME`。 |
| **DH2　发现、多帧 Zstd 与两阶段解析器** | 新增 `internal/core/source/deepseekharness/{discover,zstd_frames,parse}.go`、单测及 `testdata/fixtures/deepseekharness/` | 通过 §6 中 T1–T7 的全部解析与发现断言：多帧 zstd、skippable 帧、撕裂尾帧内含完整事件不采信并置 `PendingTail`、完整帧损坏拒收、`v0`/`v1` `seedLength` + 打包分片 + `sourceEventSeqs` 区间归并 + 全部 4 类 `closesAttempt`、`v2`–`v4` 连续 `A→B→C` fork 与缺切点拒收、轻量信封全行 JSON 校验与转义事件名、`.segments/sessions.sqlite` 未覆盖诊断。 |
| **DH3　共享身份、跨轮替换与历史/计价接线** | `dedupe`、`history/deepseekharness.go`、`report/{collect,native,source_status}.go`、`pricing`、`catalog` | 跨轮 `attempt → message` 增/减/归零、逆序多副本、`v0 → v4` 世代迁移、撕裂帧补全、来源删除/停用全部严格收敛；`unknown` 模型不误计价。 |
| **DH4　桌面入口、图标与文档同步** | `resources/icons/`、`controller/settings.go`、`ui/views/`、`scripts/build-inputs.json`、`DESIGN.md`、`docs/stats-semantics.md`、`CLAUDE.md`、`README.md`、`interaction-contracts.tsv` | 设置 8 开关、汇总 9 纯图标在 `980×620` 单行不溢出；`go tool mygo i18n check` 与 `build_inputs.py --check` 通过；`stats-semantics.md` 完整披露 D1（压缩摘要差额）、D2（SQLite 边界）与撕裂尾帧策略。 |
| **DH5　全链路集成、原生 E2E 与发版准备** | `golden`、`integration_test`、`e2e`、`scripts/inspect_history.py` | 四组 Go 全量测试（普通、`--acceptance`、`--race`、`--race --acceptance`）与受控原生实窗 E2E 全绿；若获用户单独授权再执行隔离的本机 `~/.dsh/sessions` 只读脱敏对账。提 PR 前按 `CLAUDE.md` 发版清单先登记 `v0.13.1` 基线并执行 `bump_version.py --bump minor`。 |

---

## 6. 定向验收场景矩阵（全部使用手工合成夹具）

| 编号 | 合成场景 | 期望结果 |
| --- | --- | --- |
| **T1** | 双帧 `.jsonl.zstd`（第 1 帧仅头行，第 2 帧含 2 条 `assistant/message`：四键 + 五键混用；另含转义事件名 `"\u0061ssistant/message"`） | 解出 3 次请求；`inputTokens` 直接入非缓存输入（不减 `cacheReadTokens`），`reasoningTokens` 不叠加输出，四桶守恒。 |
| **T2** | 多世代与旧版 chunk 回退：同目录并存 `v0` 与 `v4`；分轮测试第 1 轮读 `v0`（含打包 `text-chunks`、`assistant/chunk` 携带唯一 usage 且 `assistant/message` 缺 `data.usage`、通过 `sourceEventSeqs` 范围 `[2, 5]` 引用，以及 `turn/end`/`step/end`/`llm/retry` 关闭未落消息的 chunk 尝试），第 2 轮迁为 `v4`（`seq` 已重排） | 单轮仅读 v4；`v0` 正确从引用 chunk 还原 `message` 用量与被 `turn/end`/`step/end`/`llm/retry` 关闭的 `attempt` 用量；分轮从 `v0` 过渡到 `v4` 后历史请求数与四桶净增为 **0**。 |
| **T3** | 重试状态机与跨轮原位替换/下调/归零/逆序副本：① 同轮内 `attempt(100) → message(120)`（无 retry）与 `attempt(100) → llm/retry-started → message(120)`；② **分轮持久化**：第 1 轮仅落盘 `attempt(100)`，第 2 轮同文件追加 `message(120)`（变大）、另一槽位 `attempt(150) → message(120)`（变小）、第三槽位 `attempt(100) → message(0)`（显式归零）；③ **多副本逆序**：先采新版副本 A（`message(80)` 及另一槽 `message(0)`），后采旧版副本 B（`attempt(100)`），以及反序 `[B, A]` | ① 同轮分别为 1 条/120 与 2 条/220；② 分轮后分别为 1 条/120（原 rowid 更新）、1 条/120（下调成功）、0 条/0（撤回成功）；③ 无论先 A 后 B、先 B 后 A 或同轮逆序，结果均严格收敛到 1 条/80 与 0 条/0。 |
| **T4** | 压缩摘要：`v4` `compaction/summary`（带 `compactionId`）与 `v0` `compact/start` + `compact/summary`（缺 `compactionId`）各一条，且跨 `v0 → v4` 迁移 | 均正常入账（D1）；`v0` 合成 `legacy-compaction:<sessionId>:<startSeq>` 与 `v4` 一致，迁移零双计。 |
| **T5** | Fork 切点与多层子代理：① 非 seeded 子代理链 `depth 0 → 1 → 2`；② 旧版 `v0`/`v1` 物理头 `seedLength` + 打包分片（验证按逻辑 `seq` 而非物理行号截断）；③ `v4` 连续三级 fork `A → B → C`（含两次 `session/end-seed {inherited:true}` 及一次普通 `session/end-seed {}`，验证取最后 `inherited:true` 切点）；④ `v4` 缺失切点（`isSeeded: true` 但无 `inherited:true`，分别测完整文件与 `PendingTail`） | ① A+B+C 各自全量入账不双计；② 旧版仅计逻辑 `seq >= seedLength` 的事件；③ 连续 fork 仅计最后 `inherited:true` 之后的事件，普通 `session/end-seed` 不误切且模型上下文延续；④ 完整缺切点整文件拒收并诊断，`PendingTail` 暂不出数等重试。 |
| **T6** | 活跃撕裂帧、校验损坏与全行坏 JSON：① 完整帧后追加**内含一条完整换行 `assistant/message` 的未闭合撕裂 zstd 帧** → 首次采集 → 补全该帧后次轮常规查询；② 完整帧校验和损坏；③ 不含目标事件名的畸形 JSON 行（如 `{bad json`）与 `tool/result` 行的畸形 JSON | ① 首次仅提交完整帧前缀、**不采信残帧内事件**并置 `PendingTail`/`RetryRequired`，补全后次轮常规查询自动补齐且不重计；② 整文件拒收并诊断，修复后恢复；③ 任意行的畸形 JSON 均精确计入 `bad_lines` 并跳过后续正常行照常入账。 |
| **T7** | 环境路径、SQLite 未覆盖提示、时区与隐私隔离：`DSH_HOME` 绝对路径、`~/`、`~\`、非法相对路径；启用根下存在 `.segments/sessions.sqlite`（无 JSONL 与有 JSONL 两种情形）；北京时间午夜两侧各一条；无 `cwd`（`_no-cwd`）；缺模型（同测 `pricing.toml` 含 `unknown`）；跨应用根冲突；修订 8→9 重同意；停用/删除来源 | 绝对与 `~` 展开均命中且隔离守卫保护展开后路径，其余相对路径诊断忽略；检测到 `.segments/sessions.sqlite` 展示 `FaultDeepSeekHarnessSQLiteUnsupported` 且不阻断既有 JSONL；午夜分日、`(未知)` 项目、未知模型不计价、同意前零读取及历史保留全部成立。 |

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
