# DeepSeek Harness（`dsh`）原生用量接入实施计划

**修订稿 v4 已根据第三轮审阅意见更新，待最终确认后实施。** 本计划仅登记调研结论、核心不变量、实施步骤与验收契约，提交本计划不代表产品功能已生效。

**设计依据**：仓库既有的 [dsh 会话存储与 token 用量前置研究（2026-10-11，基于本机 `0.2.0-rc.2`）](../../research/2026-10-11-dsh-session-storage.md)、上游 [`deepseek-ai/deepseek-harness`](https://github.com/deepseek-ai/deepseek-harness) `master`（截至 `dsh-v0.3.0-rc.4`，2026-12-17）的会话格式编解码、迁移与持久化源码，以及 TokenScope 现行 Go + MyGo Native UI 架构（基线 `0.13.1`、7 应用、设置格式 `5`、共同同意修订 `8`、历史库 schema `6`）。

---

## 1. 上游 `v0.3.0-rc.4` 源码核查关键发现

对照 `2026-10-11` 研究记录与上游 `master` 源码，以下 **5 项关键事实**直接决定协议边界与防双计设计：

1. **`(session_id, seq)` 不可作为持久请求身份**：`dsh-session-format-v1-to-v2` 在把 `v0`/`v1` 迁到 `v2`–`v4` 时，会把顶层 `assistant/chunk`（及打包分片）折叠进 `assistant/message.data.stream` / `assistant/attempt.data.stream` 并稠密重排 `seq`。
2. **`assistant/attempt` 与 `assistant/message` 共享槽位替换语义**：`dsh-token-meter` 的 `tokenUsageProjectionDefinition` 在同一 `(turn, step)` 且未出现 `llm/retry-started` 时，用后续样本**原位替换**前一样本（`totals - prev + next`），包含**变大、变小与显式归零**；仅在收到同 `(turn, step)` 的 `llm/retry-started` 后才开启新重试槽位并累加。因此 `attempt` 与 `message` 必须共享同一跨轮持久请求身份，且正值观察与显式全零观察必须参与同一套全序裁决。
3. **旧版（`v0`/`v1`）与新版（`v2`–`v4`）的 Fork 继承切点及打包行格式不同**：
   - `v0`/`v1` 物理头字段是可选非负整数 **`seedLength`**（`inheritedEventCount` 是解码后的内部字段）；且 `v0`/`v1` 物理行包含打包分片（`text-chunks` / `reasoning-chunks` / `tool-call-chunks`，带 `seq0` 与数组长度），一行承载多个逻辑事件，切点必须按**逻辑 `seq`**（`seq < seedLength`）而非物理行号判定。
   - `v2`–`v4` 物理头字段是 `isSeeded: boolean`，继承切点由会话内**最后一个** `type == "session/end-seed"` 且 `data.inherited === true` 的事件确定（支持 `A → B → C` 多层连续 fork；普通无 `inherited: true` 的 `session/end-seed` 不作为 fork 切点；`isSeeded: true` 却缺标记或 `isSeeded: false` 却带标记均按上游校验器规则拒收）。
4. **旧版（`v0`/`v1`）顶层分片与早期形态需先做逻辑事件归并**：
   - `v0`/`v1` 的 `assistant/message` 可以缺少 `data.usage`，其用量位于被 `sourceEventSeqs`（按上游 `seq-ranges.ts`：`[2, 5]` 表示两个独立序号，`[[2, 5]]` 才表示 2 至 5 的闭区间）引用的顶层 `assistant/chunk` 中；上游迁移器会将这些分片合入 `message.stream`。
   - 上游关闭未结 `assistant/chunk` 尝试的边界事件完整集合为 **`turn/end`、`step/end`、`llm/retry`、`llm/retry-started`**（另含 `session/end-seed`、换 `(turn, step)`、已终结后新 chunk 与 EOF）。
   - 极早期 `v0` 存在旧压缩事件名（`compact/start` / `compact/summary` / `compact/end` / `compact/prune`，摘要缺 `compactionId` 时沿用配对 `start` 的真实 ID，二者均缺 ID 时才合成 `legacy-compaction:<sessionId>:<startSeq>`）以及无 `data.message` 包装的 `assistant/message`（模型来源在 `data.provenance.{provider, model}`）。
5. **可选 SQLite 持久化后端现状与撕裂尾帧行为**：
   - `v0.3.0-rc` 新增了可选的 `@deepseek-ai/dsh-session-persistence-sqlite`（`<sessions_root>/.segments/sessions.sqlite`），全部官方发行 profile 仍默认 `@deepseek-ai/dsh-session-persistence-jsonl`；其 `derivations.ts` 的 `llm_calls` 视图同时纳入 `assistant/message` 与 `compaction/summary`。
   - 上游对撕裂尾帧会尝试 `ZSTD_e_flush` 解压无校验前缀并在下次追加时重写；TokenScope 作为严格只读观测器保持完整帧校验策略，并显式披露差异（见 §2.2）。

---

## 2. 必须保持的核心不变量

### 2.1 只读与零新依赖

- 全程只读打开 `~/.dsh/sessions`（或显式派生/手动配置的 sessions 根），绝不写入、截断、移动或删除原日志、低世代残留文件、`session.lock` 或 `storages/`。`dsh` 在 Windows 上使用命名信号量（`CreateSemaphoreW`）互斥写者，不阻塞只读打开。
- 保持 `CGO_ENABLED=0`，直接复用 `go.mod` 已锁定的纯 Go `github.com/klauspost/compress/zstd`（`v1.18.6`），不引入新依赖或外部二进制。

### 2.2 物理帧边界、撕裂尾帧、JSON 校验与异常损坏隔离

- **逐帧流式校验解码（`.jsonl.zstd`）**：按 RFC 8878 帧边界扫描标准帧与 skippable 帧，禁止 `read_to_end` 整文件解压入内存；每个完整帧 `[start, end)` 通过 `io.SectionReader` 与复用 `zstd.Decoder` 流式逐行读取并校验内容 checksum，仅在整帧无误读至 EOF 后将该帧事件交给文件级解析器，待确认继承切点和槽位终态后再输出。
- **撕裂尾帧策略与显式口径披露**：尾部未写完的 zstd 帧（活跃写盘中途或崩溃遗留）一律丢弃该残帧，前面的完整帧仍须通过 §2.3 的继承切点检查，并置 `FileParse.PendingTail = true`（不登记可复用成功指纹、置 `RetryRequired = true`），待后续写完或由 `dsh` 修复后下一轮自动补齐。
  - **与上游差异披露**：上游 `dsh` 会用 `ZSTD_e_flush`（关闭帧尾与校验和检查）尝试从撕裂尾帧中恢复完整换行记录；TokenScope 为避免采信未通过帧校验和的半截压缩流，**刻意不采纳残帧内记录**。若 `dsh` 崩溃后用户再未打开该会话触发上游修复，残帧内已落盘的完整事件将保持未计入状态，该边界将写入 `docs/stats-semantics.md`。
- **完整帧损坏**：非法 magic、保留位非零、校验和不符或解压错误视为文件级读取失败，丢弃本轮该文件结果、计 `IOErrors = 1` 并置 `RetryRequired = true`，不覆盖既有成功指纹。
- **明文 `.jsonl`（`compression: 'none'`）**：仅解析带完整 LF/CRLF 换行的记录；末尾非空无换行残段置 `PendingTail = true`，与撕裂尾帧执行相同的提交和重试规则。
- **轻量 JSON 信封校验（取代纯字节预筛）**：对每一条非空 JSONL 行统一做轻量 `json.Unmarshal` 到固定信封结构（`type`、`seq`、`seq0`、`time json.RawMessage`、`sourceEventSeqs json.RawMessage`、`data json.RawMessage`）：
  - 保证任意行（无论是否含目标事件名）的畸形 JSON 都能准确触发 `bad_lines`，同时正确处理合法的 JSON 字符串转义事件名（如 `"\u0061ssistant/message"`）；
  - `data` 保持 `json.RawMessage`，不对无关事件类型分配正文对象；仅相关事件类型按需解码最小字段，对 `assistant/message` 仅在缺失 `data.usage` 时才解码 `data.stream`。
- **两类坏行的严格边界（防止损坏的控制/状态事件误撤回或误归槽）**：
  - **第 1 类（负载损坏，槽位身份和控制边界可信）**。JSON 信封、事件类型和连续逻辑序号有效，能确定 §2.5 的强身份，但用量样本的 `usage`、`time` 等字段非法，或无挂起分片时 `sourceEventSeqs` 非法。计 `bad_lines`，保留该样本在事件流中的位置，将**该文件的该槽位**标记为终值损坏。
    - 到槽位结算时若终值仍损坏，丢弃该槽位本轮所有候选，包括较早的正值或全零 `attempt`。不输出写入或撤回，不改变该文件已保存的正值观察、暂存观察或零值墓碑。首次遇到也不补造观察。
    - 继续处理边界和其他槽位。只有同槽更靠后的合法用量样本可替换损坏状态。`llm/retry-started` 照常推进重试序号。若结算时仍有损坏槽位，附诊断、不登记可复用的成功指纹并置 `RetryRequired`，单纯负载损坏不置 `PendingTail`。
  - **第 2 类（控制/状态边界不可信：语法坏行或逻辑序号断裂）**：包含无法解析的畸形 JSON（如 `{bad json`）、非 JSON 对象、缺失/非法 `type` 或 `seq` / `seq0`、逻辑 `seq` 跳号/倒退/重复、无法确定 `attempt` 或 `message` 所属的 `(turn, step)`、`v0`/`v1` 存在挂起 `pending` 分片时 `assistant/message.sourceEventSeqs` 非法，或控制事件自身（`llm/retry-started`、`session/end-seed`、`compaction/start`/`compact/start`）负载损坏导致无法判定其归属的 `(turn, step)` / `inherited` / `compactionId`。一旦在位置 `firstBadSeq` 命中第 2 类损坏：
    1. 记入 `bad_lines`（继续扫描剩余行仅用于统计 `lines_seen` / `bad_lines`，不再推进受污染区状态）；
    2. **受污染后缀（`seq >= firstBadSeq`）完全禁止产出任何写入、更新或撤回**（杜绝损坏的 `llm/retry-started` 把后续 `message(0)` 误归入旧槽位并撤回真实请求）；
    3. **对 `v2`–`v4` 且 `header.isSeeded == true` 的会话**：由于任何后续损坏行都可能是多层 fork 的最后一个 `session/end-seed { inherited: true }`，整份文件的继承边界不可证明，本轮**产出 0 写入、0 撤回**；
    4. **非破坏性保护**：任何带第 2 类污染的文件，其未污染前缀（`seq < firstBadSeq`，仅限 `isSeeded == false` 或已有受验头 `seedLength` 的 `v0`/`v1`）**禁止产出任何归零撤回，也禁止在历史层覆盖/下调同一来源文件此前已落盘的更高等级或更高值观察**（仅允许纯新增尚未入账的已闭合正值事实）；
    5. **保留补采机会**：置 `FileParse.PendingTail = true`（不登记可复用成功指纹、置 `RetryRequired = true` 并附带诊断警告），待文件修复或获得完整副本后，下一轮干净解析自动完整收敛。

### 2.3 单会话多世代选择与 Fork 继承前缀防双计

- **单会话目录仅取最高世代**：同一 `<session_dir>` 内可能并存多个世代文件（如 `session.jsonl.zstd` 与 `session.v3.jsonl.zstd` / `session.v4.jsonl.zstd`），发现阶段仅选取最高世代的规范文件（`vN > ... > v1 > v0`），避免同目录多世代双计。
- **Fork 继承前缀严格跳过（按世代精确切点）**：
  - **`v0`/`v1`**：读取物理头可选字段 `seedLength`（非负精确整数；非法值整文件拒收）。打包分片行（`text-chunks` / `reasoning-chunks` / `tool-call-chunks`）按其数组长度推进**逻辑 `seq`**（`[seq0, seq0 + len - 1]`）。所有逻辑 `seq < seedLength` 的事件均属继承前缀，不计用量；同一 `assistant/chunk` 尝试不得跨越 `seedLength` 边界。
  - **`v2`–`v4`** 读取物理头 `isSeeded: boolean`。若 `isSeeded == true`，先检查整文件是否读完，再判定切点。
    1. **只要 `PendingTail == true`，整文件暂缓提交**。明文尾段、撕裂尾帧或第 2 类污染都可能遮住最后一个继承标记。即使完整前缀已有一个或多个合法标记，也不能据此提交前缀。解析器返回空的 `Events` 和 `Retractions`，保留既有历史，不登记成功指纹，置 `RetryRequired`。补全后从头重读。
    2. 文件完整且控制边界可信时，取**最后一个** `type == "session/end-seed"` 且 `data.inherited === true` 的事件为 `cutSeq`。忽略普通 `session/end-seed {}`，仅统计 `seq > cutSeq` 的用量。连续 fork `A → B → C` 中，两个继承标记之间的 B 用量不计入 C。
  - **缺失或矛盾的切点**。完整文件 `isSeeded == true` 却无 `inherited:true` 标记，或 `isSeeded == false` 却出现这种标记，均整文件拒收，计 `IOErrors = 1` 并诊断。
  - **模型上下文跨切点延续**：继承前缀中的 `request/header` 与 `request/context` 仍推进会话活跃模型上下文，供切点后的 `assistant/attempt` / 缺失模型事件继承；切点处清空任何未关闭的旧 `compaction/start` 与旧 `(turn, step)` 挂起尝试状态。

### 2.4 四桶语义、旧版逻辑归并与统一用量状态机

- **四桶互斥语义（FRESH / Anthropic 语义，与 OpenAI 相反）**：
  - `InputTokens = usage.inputTokens`（已是未缓存输入，**禁止再减 `cacheReadTokens` / `cacheWriteTokens`**）；
  - `OutputTokens = usage.outputTokens`（已含 `reasoningTokens`，**禁止叠加 `reasoningTokens`**）；
  - `CacheReadTokens = usage.cacheReadTokens`（缺失或 `null` 为 `0`）；
  - `CacheWriteTokens = usage.cacheWriteTokens`（缺失或 `null` 为 `0`，`CacheWriteSplitKnown = false`）；
  - `inputTokens` 与 `outputTokens` 必填且为非负精确整数；任何已出现的可选数字段若为负数、小数、非数值或溢出，按 §2.2 标记该槽位的损坏样本，禁止回退到较早用量；四桶全零不作为正用量入账（见 §2.5 统一排序与归零规则；若从未产生正用量则计 `skipped_zero_usage`）。每条输出事件均经 `UsageEvent.ValidateBuckets()` 校验。
- **两阶段解析管线（先旧版归并，再统一状态机）**：
  1. **阶段 A（`v0`/`v1` 逻辑事件归并）**：
     - 将 `compact/*` 规范化为 `compaction/*`，保留 `v0` 配对 `start` 的原始 `compactionId` 和 `startSeq`，兼容早期 `v0` 的 `data.provenance`。
     - 维护挂起中的顶层分片尝试组 `pending`（含普通 `assistant/chunk` 与打包分片 `text-chunks` / `reasoning-chunks` / `tool-call-chunks` 的连续逻辑 `seq` 区间，并记录该组最后一个 `chunk.type == "usage"` 样本及其校验结果，末样本损坏时不得回退到前一条）；
     - 遇到 `assistant/message` 时按上游 `seq-ranges.ts` 解码其 `sourceEventSeqs`（区分独立序号 `[2, 5]` 与闭区间 `[[2, 5]]`，严格校验非负安全整数、`start <= end`、含范围时严格递增且总长度不超过所属事件的 `seq`，超限或非法计入 `bad_lines`，若当时存在挂起 `pending` 分片则按第 2 类损坏处理以防分片误归属）：若与当前 `pending` 的 `(turn, step)` 及全部逻辑 `seq` 区间完全匹配，则把 `pending` 捕获的最后 `usage` 样本作为该 `assistant/message` 的 `stream` 回退用量并清空 `pending`；
     - 遇到上游全部闭尝试条件——`turn/end`、`step/end`、`llm/retry`、`llm/retry-started`、`session/end-seed`、新 `(turn, step)` 的 chunk、前组已见 `finish` 后再来新 chunk、非匹配 `assistant/message` 或 EOF——均先将 `pending` 结算为一条逻辑 `assistant/attempt` 事件（携带捕获到的最后 `usage` 样本）再处理当前事件。
  2. **阶段 B（全世代统一的用量与重试状态机）**
     - 在继承切点之后、进入第 2 类污染后缀之前，按 `(turn, step)` 维护 `(retryIndex, currentObservation)`。按逻辑事件顺序用最新样本替换当前候选，合法正值、显式全零和第 1 类损坏标记都参与替换。只有合法终值才进入 §2.5 的跨文件裁决。
     - 仅在匹配的 `llm/retry-started` 或文件解析结束时结算当前槽位，按 §2.2 和 §2.3 过滤后输出。重试时 `retryIndex++` 并清空当前候选，即使旧槽损坏也不影响新槽。
     - `assistant/attempt` 取 `stream` 或阶段 A 归并结果中的最后一个 `usage` 样本。合法样本的结算等级为 **`provisional_attempt`（等级 1）**。
     - `assistant/message` 优先取 `data.usage`，仅在缺失时回退到 `stream` 或阶段 A 归并结果中的最后一个 `usage` 样本。合法样本的结算等级为 **`settled_message`（等级 2）**。字段存在但非法时按 §2.2 处理，禁止回退。
     - `compaction/summary`（含 `v0` 的 `compact/summary`）按 D1 纳入。优先使用摘要自身非空的 `data.compactionId`。`v0` 摘要缺 ID 时，**直接继承配对 `compact/start` 或 `compaction/start` 的真实 ID**。只有已配对且两者均缺 ID 时，才按上游迁移器规则合成 `legacy-compaction:<sessionId>:<startSeq>`。
     - 缺 ID 且无有效配对 `start` 时禁止合成兜底键。跳过该摘要，计 `bad_lines` 并诊断，置 `PendingTail` 和 `RetryRequired` 等待修复。损坏的控制事件仍按 §2.2 第 2 类处理。

### 2.5 共享跨轮身份、统一正/零值全序裁决与历史持久化

沿用历史库 schema **v6** 既有表（`usage_events`、`event_aliases`、`event_origins`、`event_file_observations`、`history_meta`），不升表结构版本：

1. **两类跨世代不变的强身份（紧凑 JSON 数组编码，不依赖文件路径与 `seq`）**：
   - **对话调用槽位（`assistant/attempt` 与 `assistant/message` 共享）**：
     - 方案 **`dsh-slot`**，别名值 `[sessionId, turn, step, retryIndex]`，`UsageEvent.RecordID` 为 `["slot", turn, step, retryIndex]`。
     - `sessionId`、`turn`、`step`、`retryIndex` 在 `v0 → v1 → v2 → v3 → v4` 迁移链中全部 100% 守恒；同一步内未发生 `llm/retry-started` 的 `attempt` 与后续 `message` 精确命中**同一别名与同一 `usage_events` 行**。
   - **压缩摘要调用（`compaction/summary` / `v0` `compact/summary`）**：
     - 方案 **`dsh-compaction`**，别名值 `[sessionId, compactionId]`，`UsageEvent.RecordID` 为 `["compact", compactionId]`（仅接受摘要自身或配对 `start` 的真实 ID，或两者均缺 ID 时按 §2.4 合成的 `legacy-compaction:<sessionId>:<startSeq>`，绝不使用缺 `start` 兜底键）。
2. **正值与零值共用唯一全序（内存 `dedupe.Events()` 与历史库 `applyDSHObservations` 共用同一比较函数）**：
   对同一 `dsh-slot` 的任意观察（**无论正值还是显式全零**），均绑定 4 元比较键 `(rank, ts, totalTokens, eventKey)` 并严格按以下全序比较，确保各文件终值相同时，结果与文件到达顺序、拆分轮次、重启重扫无关：
   1. **结算等级优先**：`settled_message`（等级 2，含正值与显式全零终值） **>** `provisional_attempt`（等级 1，含正值与显式全零）；
   2. **事件时间戳较晚者优先**（同等级内：`ts_seconds`、`ts_nanos` 严格比较）；
   3. **四桶总量较大者优先**（同等级、同毫秒时，因此同毫秒内正值 `total > 0` 严格胜过显式零值 `total == 0`）；
   4. **稳定来源键（`EventKey`）字典序较大者优先**（最终确定性决胜）。
   `NativeSourceKey()` 对 DeepSeek Harness 显式编码类别前缀（`native|deepseek-harness|msg|...`、`native|deepseek-harness|att|...`、`native|deepseek-harness|cmp|...`），使 `event_file_observations` 无需新增列即可持久保留每份文件的结算等级。
3. **逐文件保留最新观察，按槽位物化胜者**
   同一个 `dsh-slot` 下，每个 `sourceFile` 只保留一条最新合法观察。按文件替换后再跨文件比较。即使胜者为零，其他文件的正值仍参与以后每一轮裁决。
   - 显式零值始终存入 `history_meta` 的 `dsh_zero_obs:<slotAlias>`，按文件保存 `{rank, ts_sec, ts_nano, event_key}`，包括落败的零值。
   - 正值胜出时，**全部**正值观察存入 `event_file_observations`。零值胜出时，**全部**正值观察改存到 `history_meta` 的 `dsh_positive_obs:<slotAlias>`。该映射以文件为键，保存除 `event_id` 外的完整观察列（含原始时间、来源键、模型与身份、项目与 cwd、四桶及拆分、解析修订）。等级由来源键恢复，会话与记录身份由强别名还原。只存精简用量和身份元数据，不存会话正文。
4. **在 `applyDSHObservations` 的同一写事务内按槽位执行以下步骤**
   1. 按强别名读取已有事实及逐文件观察。无论是否有 `usage_events` 行，都按别名读取并校验上述两个映射。以本批每个文件的合法终值替换它自己的旧观察，即使新样本时间更早也要替换。正值替换旧零值，零值替换旧正值，同一文件不能同时占两处。对合并后的全部观察按 §2.5 第 2 项决胜一次。
   2. **零值胜出**时，先写回零值映射并暂存所有剩余正值，包括本轮新到但落败的正值。若已有事实，调用 `preserveHighWater`，再依次执行 `RemoveEventObservations(id)` → `RemoveEventAliases(id)` → `RemoveEventOrigins(id)` → `RemoveEvent(id)`。没有事实时只更新映射。两种情况均为 0 请求、0 token。
   3. **正值胜出**时，按胜者原位更新既有事实，或新建事实并恢复强别名。按当前 `id` 写回全部正值观察及其原生来源证据，使用参数化的 `RemoveOneObservation(event_id, source_file, app)` 移除已转零文件的旧观察行。确认恢复成功后清空正值暂存，按合并结果更新零值映射，保留所有仍有效的零值。空映射删键，任一步骤失败整批回滚。
   4. **没有新观察不等于归零**。命中缓存、文件删除、来源停用或 §2.2 终值损坏均不替换对应文件的已存观察。第 2 类污染文件仍禁止撤回或覆盖，仅可新增没有任何历史观察的已闭合正值槽位。检查时须包含两个映射，不能只查事实行。
5. **收敛验证**
   - `A = message(80) @ t=1000` 与 `B = message(0) @ t=2000`，无论 A→B、B→A、同轮逆序、重启重扫，均收敛为 **0 请求 / 0 token**，A 的观察仍可恢复。
   - `A = message(80) @ t=2000` 与 `B = message(0) @ t=1000`，或二者同毫秒，任意顺序均收敛为 **1 请求 / 80 token**。
   - `t1 < t2 < t3` 时，先采 `A = message(80)@t2`，再采 `B = message(0)@t3`，最后仅将 B 替换为 `message(60)@t1`。第三轮必须从暂存恢复 A，普通刷新和全量重扫均为 **1 请求 / 80 token**，即使 A 已删除也无需回读。
   - 单文件 `attempt(100) → message(120)`、`attempt(150) → message(120)`、`attempt(100) → message(0)` 分别原位上调、下调或撤回。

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
  - 按 §2.2 区分第 1 类终值损坏与第 2 类控制边界损坏。前者仅抑制对应槽位输出，后者隔离受污染后缀并保护前缀。对 `v2`–`v4` 的 `isSeeded == true` 文件，只要有 `PendingTail` 就暂缓整个文件的写入和撤回。
  - 阶段 A 处理 `v0`/`v1` 的 `seedLength`、打包分片逻辑 `seq`、`seq-ranges.ts` 独立序号与闭区间、`sourceEventSeqs` 回退折叠、全部 `closesAttempt` 边界、`compact/*` 配对及 `provenance` 归并。阶段 B 按 §2.3 确认切点，执行 §2.4 的重试状态机与摘要 ID 继承规则，输出正值事件与带 `(rank, ts, eventKey)` 的显式零值撤回。
  - 私有解析修订 `const ParseRevision = "dsh-v1"`。

### 4.3 去重、历史 SQL/事务改造、采集、状态与界面

- `internal/core/source/source.go` & `internal/core/history/event.go`：
  - 扩展 `EventRetraction` 增加 `App model.AgentKind` 及 DeepSeek Harness 零值比较元信息（`Scheme`、`Rank`、`TS`、`EventKey`），保持现有 Antigravity CLI 撤回构造完全兼容；`FileParse` 支持输出带元信息的撤回列表、未恢复的第 1 类损坏标记和第 2 类非破坏性污染标记。
- `internal/core/history/sql/queries.sql` & `sqlcgen/`（**历史库 schema 维持 v6**）：
  - 修改 `RemoveOneObservation`（第 278–280 行），将硬编码的 `AND app='antigravity-cli'` 参数化为 `AND app=sqlc.arg(app)`；
  - 新增 `RemoveEventObservations`（`DELETE FROM event_file_observations WHERE event_id = ?;`），在零值胜出且已保存其余正值观察后、删除 `usage_events` 行前清理关联观察行，确保 `PRAGMA foreign_keys = ON` 零外键报错；
  - 运行 `go tool sqlc generate` 更新 `internal/core/history/sqlcgen/`，并以 `go tool sqlc diff` 与 `python -B scripts/build_inputs.py --check` 校验。
- `internal/core/history/event_correction.go` & `deepseekharness.go`（新增）& `observations.go`：
  - `WriteCollectedWithRegistrations` 按 `App` 将 `writes` 与 `retractions` 分别分流至 `applyObservations`（Antigravity CLI，传入 `app = 'antigravity-cli'`）与 `applyDSHObservations`（DeepSeek Harness，传入 `app = 'deepseek-harness'`），并将 `dshChanged` 纳入 `bumpGeneration`；
  - `applyDSHObservations` 按 §2.5 统一裁决正值与零值，使用 `GetMeta`、`UpsertMeta`、`DeleteMeta` 维护 `dsh_zero_obs` 和 `dsh_positive_obs` 两个逐文件映射。在同一事务内完成暂存、外键安全删行或恢复，保护受损槽位，并隔离混合批次的两种应用。
- `internal/core/dedupe/dedupe.go`：按 `dsh-slot` / `dsh-compaction` 分组，正值与零值共用同一 4 元全序决胜（同时向历史层保留逐文件观察与零值元信息），启用 `validateBeforeDedupe`。
- `internal/core/report/{collect,native,source_status,source_diagnostics}.go`：
  - 接线 `Discover` / `OpenInput` / `Parse`、亚毫秒 `stampFile`、`requiresStable` 与 `PendingTail`。有未恢复的第 1 类损坏时保留其他槽位的输出，跳过成功指纹登记并置 `RetryRequired`。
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
| **DH2　发现、多帧 Zstd 与两阶段解析器** | 新增 `internal/core/source/deepseekharness/{discover,zstd_frames,parse}.go`、单测及 `testdata/fixtures/deepseekharness/` | 通过 §6 中 T1–T7 的全部解析与发现断言：多帧 zstd、skippable 帧、撕裂尾帧内含完整事件不采信并置 `PendingTail`、完整帧损坏拒收、`v0`/`v1` `seedLength` + 打包分片 + `sourceEventSeqs` 独立序号与闭区间及超长区间拒绝 + 全部 4 类 `closesAttempt`、`v2`–`v4` 连续 `A→B→C` fork 与缺切点拒收、无 `start` 压缩摘要跳过且不造兜底键、第 1/2 类坏行严格分层、`.segments/sessions.sqlite` 未覆盖诊断。 |
| **DH3　共享身份、SQL/事务分流与历史/计价接线** | `history/sql/queries.sql`、`history/sqlcgen/`、`history/{event,event_correction,observations,deepseekharness}.go`、`dedupe`、`report/{collect,native,source_status}.go`、`pricing`、`catalog` | `go tool sqlc diff` 零差异；历史 schema 保持 v6 且 `PRAGMA foreign_key_check` 通过；Antigravity + DSH 混合批次撤回互不干扰；跨轮 `attempt → message` 增/减/归零、正/零 `message` 双向到达与同毫秒及重启重扫、损坏控制行后修复重扫、`v0 → v4` 世代迁移、撕裂帧补全、来源删除/停用全部严格收敛；`unknown` 模型不误计价。 |
| **DH4　桌面入口、图标与文档同步** | `resources/icons/`、`controller/settings.go`、`ui/views/`、`scripts/build-inputs.json`、`DESIGN.md`、`docs/stats-semantics.md`、`CLAUDE.md`、`README.md`、`interaction-contracts.tsv` | 设置 8 开关、汇总 9 纯图标在 `980×620` 单行不溢出；`go tool mygo i18n check` 与 `build_inputs.py --check` 通过；`stats-semantics.md` 完整披露 D1（压缩摘要差额）、D2（SQLite 边界）与撕裂尾帧策略。 |
| **DH5　全链路集成、原生 E2E 与发版准备** | `golden`、`integration_test`、`e2e`、`scripts/inspect_history.py` | 四组 Go 全量测试（普通、`--acceptance`、`--race`、`--race --acceptance`）与受控原生实窗 E2E 全绿；若获用户单独授权再执行隔离的本机 `~/.dsh/sessions` 只读脱敏对账。提 PR 前按 `CLAUDE.md` 发版清单先登记 `v0.13.1` 基线并执行 `bump_version.py --bump minor`。 |

---

## 6. 定向验收场景矩阵（全部使用手工合成夹具）

| 编号 | 合成场景 | 期望结果 |
| --- | --- | --- |
| **T1** | 双帧 `.jsonl.zstd`（第 1 帧仅头行，第 2 帧含 2 条 `assistant/message`：四键 + 五键混用；另含转义事件名 `"\u0061ssistant/message"`） | 解出 3 次请求；`inputTokens` 直接入非缓存输入（不减 `cacheReadTokens`），`reasoningTokens` 不叠加输出，四桶守恒。 |
| **T2** | 多世代与旧版 chunk 回退：同目录并存 `v0` 与 `v4`；`v0` 覆盖 `assistant/message` 缺 `data.usage` 且用量仅在顶层 `assistant/chunk` 中，分别测试独立序号 `"sourceEventSeqs": [2, 5]`、闭区间 `"sourceEventSeqs": [[2, 5]]`、混合 `[1, [3, 5]]` 及非法/超长区间拒绝（如 `[[5, 2]]`、超出事件 `seq` 的范围）；同测打包 `text-chunks` 与 `turn/end`、`step/end`、`llm/retry` 关闭未落消息的 chunk 尝试；第 2 轮迁为 `v4`（`seq` 已重排） | 单轮仅读 v4；三种合法 `sourceEventSeqs` 均精确还原 `message` 用量，非法/超长区间计 `bad_lines` 拒绝；被 `turn/end`/`step/end`/`llm/retry` 关闭的 chunk 尝试正确入账；分轮从 `v0` 过渡到 `v4` 后历史请求数与四桶净增为 **0**。 |
| **T3** | 重试状态机、统一正/零全序与跨轮/多副本持久化：① 同轮 `attempt(100) → message(120)`（无 retry）与 `attempt(100) → llm/retry-started → message(120)`；② 单文件分轮：`attempt(100) → message(120)`（变大）、`attempt(150) → message(120)`（变小）、`attempt(100) → message(0)`（归零）；③ **正/零 `message` 双向到达与同毫秒及重启重扫**：`A=message(80)@t1` 与 `B=message(0)@t2`（`t1 < t2`）的 A→B、B→A、同轮逆序及重启重扫；`A=message(80)@t2` 与 `B=message(0)@t1`（`t1 < t2`）双向到达；同毫秒 `A=message(80)@t1` 与 `B=message(0)@t1` 双向到达及重启重扫；④ 跨等级逆序副本：`A=message(80)`/`message(0)` 与 `B=attempt(100)` 双向到达；⑤ **混合批次**：单事务同时提交 Antigravity CLI 与 DeepSeek Harness 的写入与撤回 | ① 分别为 1 条/120 与 2 条/220；② 分别为 1 条/120（原 rowid 更新）、1 条/120（下调）、0 条/0（撤回）；③ `t1 < t2` 且零值较晚时双向与重启重扫均收敛为 **0 条/0**（旧正值无法清除墓碑），正值较晚或同毫秒时均收敛为 **1 条/80**；④ 均收敛到 `message` 终值；⑤ 混合批次中 DSH 撤回仅删 DSH 观察且 `PRAGMA foreign_key_check` 通过，Antigravity 记录完好保留。 |
| **T3⑥** | 同槽三轮，`t1 < t2 < t3`。先采 `A=message(80)@t2`，再加 `B=message(0)@t3`，重启后仅将 B 替换为 `message(60)@t1`。分别在 A 命中缓存、已删除或来源停用时普通刷新，并与从第二轮相同库快照开始的全量重扫对照。另测 B 先到、A 后到。 | 正序为 **1 条/80 → 0 条/0 → 1 条/80**，逆序为 **0 条/0 → 0 条/0 → 1 条/80**。两组第二轮均无事实行，仍能读回 A 的完整观察。恢复后 A、B 各有一条正值观察，胜者的四桶、时间、模型、项目与来源证据均来自 A，零值映射与正值暂存均已清空。重复刷新不增量，`PRAGMA foreign_key_check` 通过。 |
| **T4** | 压缩摘要与缺 `start` 防双计：① `v4` `compaction/summary`（带 `compactionId`）与 `v0` `compact/start` + `compact/summary`（两者均缺 `compactionId`）跨 `v0 → v4` 迁移；② 第 1 轮 `v0` `compact/start` 损坏/缺失但 `compact/summary` 缺 `compactionId`，第 2 轮文件修复补齐无 ID 的 `compact/start` | ① 均正常入账（D1）且迁移零双计；② 第 1 轮跳过无法配对的摘要并计 `bad_lines`/诊断且不缓存成功指纹（0 条入账），第 2 轮修复后以 `legacy-compaction:<sessionId>:<startSeq>` 准确入账 **1 条**，绝无双计。 |
| **T4③** | `v0` 的 `compact/start` 带真实 `compactionId = "c1"`，配对的 `compact/summary` 缺 ID。随后迁为 `v4`，摘要显式携带 `"c1"`。 | 两轮都使用 `dsh-compaction` 别名 `[sessionId,"c1"]`，仅 1 条请求，四桶无增量，无 `legacy-compaction` 别名。 |
| **T5** | Fork 切点与多层子代理：① 非 seeded 子代理链 `depth 0 → 1 → 2`；② 旧版 `v0`/`v1` 物理头 `seedLength` + 打包分片（验证按逻辑 `seq` 而非物理行号截断）；③ `v4` 连续三级 fork `A → B → C`（含两次 `session/end-seed {inherited:true}` 及一次普通 `session/end-seed {}`，验证取最后 `inherited:true` 切点）；④ `v4` 缺失切点（`isSeeded: true` 但无 `inherited:true`，分别测完整文件与 `PendingTail`） | ① A+B+C 各自全量入账不双计；② 旧版仅计逻辑 `seq >= seedLength` 的事件；③ 连续 fork 仅计最后 `inherited:true` 之后的事件，普通 `session/end-seed` 不误切且模型上下文延续；④ 完整缺切点整文件拒收并诊断，`PendingTail` 暂不出数等重试。 |
| **T5⑤** | `v4` 连续 fork `A → B → C`，A、B 已各自入账。C 的完整前缀已有第一个 `inherited:true` 标记和 B 的用量，第二个继承标记截在未换行的明文尾段或未闭合的 zstd 尾帧内。补全第二个标记并追加 C 的调用后普通刷新。 | 残缺轮 C 整文件 **0 写入、0 撤回**，保留旧历史，不登记成功指纹，置 `PendingTail` 和 `RetryRequired`。补全后从头确定最后切点，C 只新增自己的 1 条，B 的用量全局仍只计 1 次。重启重扫结果相同。 |
| **T6** | 活跃撕裂帧、校验损坏与两类坏行修复重扫：① 完整帧后追加**内含完整换行 `assistant/message` 的未闭合撕裂 zstd 帧** → 首次采集 → 补全后次轮常规查询；② 完整帧校验和损坏；③ **第 1 类负载坏行**：合法信封+连续 `seq` 但 `usage.inputTokens = -1`，后接另一槽位的正常事件；④ **第 2 类损坏状态事件与修复重扫**：首轮已入账 `attempt(100)`，次轮文件含 `attempt(100) → {损坏的 retry-started → message(0)`，第三轮文件修复为完整 `retry-started` 后重扫；⑤ **嵌套 fork 损坏切点与修复重扫**：`v4` `isSeeded: true` 且第二个 `session/end-seed {inherited:true}` 损坏，次轮修复后重扫 | ① 首次不采信残帧内事件并置 `PendingTail`/`RetryRequired`，补全后次轮常规查询补齐且不重计；② 整文件拒收并诊断，修复后恢复；③ 该行计 `bad_lines`，受损槽位不输出，其他正常槽位照常入账；④ 次轮计 `bad_lines`、**禁止撤回已有 `attempt(100)`** 且不缓存指纹，第三轮修复后收敛为 1 条/100（新槽 `message(0)` 不冲掉旧槽）；⑤ 损坏轮 0 写入 0 撤回且不缓存指纹，修复后仅入账真正切点后的新事件。 |
| **T6⑥** | 同一文件首轮 `attempt(0) → message(120)` 入库。重启后仅将该 `message` 改为 `inputTokens = -1`，第三轮修复为 90 并普通刷新。分别测试坏行后直接到 EOF，或从第二轮起同一步经 `llm/retry-started` 新开槽并写入 `message(30)`。另测前置 `attempt(60)` 及首次即损坏。 | 第二轮坏行计 1，原槽无写入、无撤回，原观察和事实仍为 **1 条/120**。不登记成功指纹，修复后原槽为 **1 条/90**。带重试时新槽正常入账，第二、三轮合计分别为 **2 条/150、2 条/120**。较早正值也不能覆盖原槽，首次即损坏时该槽无事实、无零值墓碑。 |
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
