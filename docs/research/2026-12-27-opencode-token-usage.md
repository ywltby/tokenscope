# OpenCode 用量采集与 TokenScope 接入建议

2026-12-27 · 预研 · TokenScope 基线 `03e87bf`

**建议把 OpenCode 作为独立的原生来源，直接只读采集本机 SQLite。** 一条有正用量的已结束助手记录通常对应一条明细。V2 还要核对独立的压缩、标题和生成用量事件。同一次用量可能同时出现在消息、事件和会话合计中，只能记一次。沿用[项目的请求单位、四桶和计价规则](../stats-semantics.md)。[CCS 导入](../../internal/core/ccsimport/request.go)继续只补充 Claude Code。

本机命令对应的安装包清单为 `@opencode/cli 2.3.2`。本次核对 [OpenCode v2.3.2](https://github.com/anomalyco/opencode/tree/v2.3.2)、[v2.6.7](https://github.com/anomalyco/opencode/releases/tag/v2.6.7) 和 [CC Switch `8bd49eb5`](https://github.com/farion1231/cc-switch/blob/8bd49eb5993e3e291353d111dc171e35b515ff4c/src-tauri/src/services/session_usage_opencode.rs)。仅读取安装包版本、仓库资料和公开源码，使用内存合成库。没有启动 OpenCode 或打开用户的会话库、CCS 库和 TokenScope 历史库。下文为接入建议，尚未改动采集端。

## 1. 旧预研有哪些变化

[10 月 CCS 拆解 §12.5](2026-10-11-cc-switch-usage-statistics.md)记录了按会话增量、消息去重和正费用优先。[跨工具审计 §7](2026-10-27-usage-semantics-cross-tool-audit.md)确认输入已剔除缓存，并提醒 SQLite 和旧 JSON 可能重复。[ccusage 拆解 §3.10](2026-10-14-ccusage-usage-statistics.md)还记录了 fork 副本和旧文件。重新核对后的差异如下。

| 问题 | 当前 CCS | TokenScope 建议 |
| --- | --- | --- |
| 新旧库表并存 | [同时读两套完整布局](https://github.com/farion1231/cc-switch/blob/8bd49eb5993e3e291353d111dc171e35b515ff4c/src-tauri/src/services/session_usage_opencode.rs#L68-L79)，同会话、同消息先选较新副本，同时间优先 V2，再判终态 | 保留此顺序。首次扫描覆盖全部可读历史。不同物理库的矛盾副本不能只凭更新时间覆盖已采信数据 |
| 增量 | [主库和 WAL 修改时间、混合库起算点](https://github.com/farion1231/cc-switch/blob/8bd49eb5993e3e291353d111dc171e35b515ff4c/src-tauri/src/services/session_usage_opencode.rs#L126-L184)，[会话和消息的最大更新时间](https://github.com/farion1231/cc-switch/blob/8bd49eb5993e3e291353d111dc171e35b515ff4c/src-tauri/src/services/session_usage_opencode.rs#L317-L360) | 增加事件进度、未闭合请求复查与同时间戳修正。复用本项目的历史并集，不能把 CCS 的首次导入截止点带过来 |
| 压缩 | [V2 读已完成或失败的压缩消息](https://github.com/farion1231/cc-switch/blob/8bd49eb5993e3e291353d111dc171e35b515ff4c/src-tauri/src/services/session_usage_opencode.rs#L362-L463) | 有明细事件时优先逐笔核算，压缩消息只作核对。独立事件可能早于压缩消息或没有对应消息 |
| 费用 | [来源正费用优先，缺失则估算](https://github.com/farion1231/cc-switch/blob/8bd49eb5993e3e291353d111dc171e35b515ff4c/src-tauri/src/services/session_usage_opencode.rs#L634-L664) | 统一按 TokenScope 当前费率估算，缺价显示「未知」。OpenCode 的 `cost` 可能是服务端报告或客户端估价，不足以证明实际付款 |
| 模型与档位 | [读取模型、供应商和部分变体](https://github.com/farion1231/cc-switch/blob/8bd49eb5993e3e291353d111dc171e35b515ff4c/src-tauri/src/services/session_usage_opencode.rs#L471-L494) | 模型列和复制保留请求记录的原始 ID。只在有证据时用现有悬浮提示显示思考等级，不添加常驻列 |

## 2. 文件发现和最小读取范围

[数据根](https://github.com/anomalyco/opencode/blob/v2.3.2/packages/util/src/global-roots.ts#L4-L15)默认是 `~/.local/share/opencode`。设置了 `XDG_DATA_HOME` 时使用其下的 `opencode`。[库文件解析](https://github.com/anomalyco/opencode/blob/v2.3.2/packages/cli/src/database-path.ts#L4-L13)通常取 `opencode.db`，部分渠道取 `opencode-<channel>.db`。`OPENCODE_DB` 可指定文件，相对值以数据根解析，`:memory:` 没有可读的磁盘历史。官方提供 [`opencode debug paths db`](https://opencode.ai/docs/cli/providers/#storage) 供人工核对；采集器无需启动 CLI。

- 默认发现限定在已授权的数据根及明确的文件名。允许手动添加具体库，按文件身份合并重复路径。禁止按相似表名把 MiMo、ZCode 或其他派生应用的库识别为 OpenCode。CLI 和桌面端共用同一库时只采一次。
- V2 凭据与会话可同库保存。沿用 [MiMo 的受保护快照](../../internal/core/source/mimo/adapter.go) 和 [ZCode 的结构检查](../../internal/core/source/zcode/adapter.go)，统一读取主库与已提交 WAL。只投影明确列和 JSON 子字段，禁止整行导出或保存正文、工具内容、凭据、模型配置。异常诊断只记分类与计数。
- 先校验普通表、列和外键归属，再选择读取方式。损坏 JSON、缺列、读取忙和真正的零用量分别处理。只有快照完整、入库成功后才提交进度。按项目规范同步隐私告知与同意流程。
- 旧版 `storage/message/<会话>/<消息>.json` 可作为第二阶段。优先补 SQLite 缺失的可靠消息身份，禁止把两份历史相加。早期 `opencode-next.db` 还存在 [`session + session_message` 布局](https://github.com/anomalyco/opencode/blob/v2.3.2/packages/core/src/database/v1-migration.bun.ts#L936-L957)，须单独识别。

## 3. 一条请求如何入账

| 来源 | 选择条件 | 身份与时间 |
| --- | --- | --- |
| V1 `session + message` | `data.role=assistant`，有效的 `time.completed`，用量为正。工具分片与 [`step-finish`](https://github.com/anomalyco/opencode/blob/v1.17.0/packages/opencode/src/session/processor.ts#L693-L727) 不重复入账 | 应用、`session_id`、消息 `id`。优先保留原始 `data.time.created`，缺失时核对列时间 |
| V2 [`session_v2 + session_message`](https://github.com/anomalyco/opencode/blob/v2.3.2/packages/core/src/session/sql.ts#L29-L48) | `type=assistant`，有效完成时间和正用量。带错误但有有效用量的终态也纳入 | 与 V1 共用消息身份。按 `time_created` 的毫秒时间入账，`time_updated` 仅作版本依据 |
| V2 [`event`](https://github.com/anomalyco/opencode/blob/v2.3.2/packages/core/src/event/sql.ts#L10-L26) | [`session.usage.recorded.1`](https://github.com/anomalyco/opencode/blob/v2.3.2/packages/schema/src/session-event.ts#L160-L169) 的 `source` 为 `compaction`、`title` 或 `generate`，有独立正用量 | 事件身份与消息分开，取 `aggregate_id`、事件 `id`，校验 `data.sessionID`。按 `created` 毫秒入账，事件版本按[上游命名](https://github.com/anomalyco/opencode/blob/v2.3.2/packages/schema/src/event.ts#L174-L176)明确识别 |

请求数按去重后的用量事件计算。用户消息、工具执行次数、纯占位、全零、未完成、会话累计不增加请求。普通助手的 [`step.ended / step.failed`](https://github.com/anomalyco/opencode/blob/v2.3.2/packages/schema/src/session-event.ts#L371-L403) 与[消息终态](https://github.com/anomalyco/opencode/blob/v2.3.2/packages/core/src/session/message-updater.ts#L274-L297)是同一用量的两份证据，不并排累计。若同一个助手 ID 被[重试复用](https://github.com/anomalyco/opencode/blob/v2.3.2/packages/core/src/session/message-updater.ts#L220-L240)，须以可核实的独立终态事件区分多次实际消耗，只有一条最终消息时不能反推尝试次数。已有记录遇到暂时不完整的更新先保留，后续读取到可信更正时原位更新。

### 压缩、标题和生成

[2.3.2 官方统计](https://github.com/anomalyco/opencode/blob/v2.3.2/packages/core/src/session/stats.ts#L310-L346)和[2.6.7 官方统计](https://github.com/anomalyco/opencode/blob/v2.6.7/packages/core/src/session/stats.ts#L310-L347)在助手消息之外，另取 `source=compaction` 的用量事件。[压缩实现](https://github.com/anomalyco/opencode/blob/v2.3.2/packages/core/src/session/compaction.ts#L882-L928)逐笔发送用量，随后把合计写入压缩结果。[预先计算的压缩](https://github.com/anomalyco/opencode/blob/v2.3.2/packages/core/src/session/compaction.ts#L425-L427)还可能先有消耗，稍后才被采用。一个压缩结果不能一概视为一次请求。

1. 有逐笔事件时按事件计，`compaction.ended`、`compaction.failed`、`session_message.type=compaction` 和 `session_v2.tokens_*` 均不再叠加。事件没有模型字段时，只有唯一可验证的对应关系才能从消息补齐，不能取当前会话所选模型。
2. 老库缺少事件链时，完整终态的正用量压缩消息可作候选。若一部分事件仍在、一部分丢失，缺少一一对应证据时保留已核实记录，并诊断覆盖缺口。不要用会话总量减明细虚构一次请求。回退记录以后遇到事件明细时须原子替换，防止重扫双计。
3. [标题](https://github.com/anomalyco/opencode/blob/v2.3.2/packages/core/src/session/title.ts#L64-L72)和[辅助生成](https://github.com/anomalyco/opencode/blob/v2.3.2/packages/core/src/session/generate.ts#L70-L77)也会单独发用量事件。建议按 TokenScope「全部可核实的有效用量」纳入。OpenCode 自带统计只将压缩事件加进 Token 合计，`steps` 仅数助手行，故其数字与本项目请求数、总量可能不同。[上游测试](https://github.com/anomalyco/opencode/blob/v2.3.2/packages/core/test/session-stats.test.ts#L182-L219)覆盖了这一区别。

## 4. 用量、模型和项目

| TokenScope 字段 | OpenCode `data.tokens` |
| --- | --- |
| 非缓存输入 | `input`，直接读取 |
| 输出 | `output + reasoning`，分别为可见输出和推理消耗 |
| 缓存写入 | `cache.write` |
| 缓存命中 | `cache.read` |
| 界面输入 | `input + cache.write + cache.read` |
| 总 Token | 界面输入 + 输出。缓存不重复加，`total` 不作为额外用量 |

[1.17.0](https://github.com/anomalyco/opencode/blob/v1.17.0/packages/opencode/src/session/session.ts#L409-L424) 写入前已经扣除了缓存和输出中的推理，[2.3.2](https://github.com/anomalyco/opencode/blob/v2.3.2/packages/core/src/session/usage.ts#L11-L34)直接保存分项。[2.6.7](https://github.com/anomalyco/opencode/blob/v2.6.7/packages/core/src/session/usage.ts#L43-L66)在上游提供 `contextTokens` 时还会按上下文调整输入分布，计算费用用的分项可能与持久化值不同。建议按落库分项统计，用量并非供应商账单。更早的 [1.3.0](https://github.com/anomalyco/opencode/blob/v1.3.0/packages/opencode/src/session/index.ts#L799-L846)直接保存 SDK 输出和推理，未显式扣减推理。应单独验证早期 SDK 与提供方的含义，尤其是从 V1 迁来的旧记录。不能把所有版本的 `total` 差值补进输出。

例如输入 100、可见输出 20、推理 5、缓存写 7、命中 50，界面显示输入 157、输出 25、缓存写 7、命中 50，总量 182。实现时校验非负整数、溢出和重复键，损坏值不归零。缺字段只在对应版本明确约定默认值时补零。

- **模型**取 V1 的 `modelID`、V2 的 [`model.id`](https://github.com/anomalyco/opencode/blob/v2.3.2/packages/schema/src/model.ts#L20-L24)。可兼容 CCS 已覆盖的字符串 `model`。另存 `providerID` 作来源证据，不擅自拼接、翻译或改写模型 ID。无法确定时保留用量，显示「未指定模型」，费用未知。
- **思考等级**可参考 CCS 对 `model.variant` 和 `variant` 的白名单。迁移时[缺失变体会变成 `default`](https://github.com/anomalyco/opencode/blob/v2.3.2/packages/core/src/database/v1-migration.bun.ts#L410-L441)。默认值、自定义配置名和推理 Token 数均不能证明实际等级。保守起见，仅对能确认语义的值显示悬浮提示。未找到适用于所有模型的逐请求 Fast 证据。
- **项目**优先使用有效的会话 `directory`，结合 V1 的 `path.cwd` 和 [项目工作树](https://github.com/anomalyco/opencode/blob/v2.3.2/packages/core/src/project/sql.ts#L12-L15) 校验，沿用项目路径归一化。全局项目、无效目录和跨库相同的会话 ID 不能用来猜测目录。
- **时间**按原始毫秒时间转换到 UTC，查询时再按项目时区切日。创建时间不可核实时诊断缺口，禁止使用采集时间代替。

## 5. 历史扫描和去重的关键顺序

1. 发现每个受信任的物理库，确认布局及快照一致性。首次扫描不按界面日期裁剪。可参考 [CCS 的消息排序](https://github.com/farion1231/cc-switch/blob/8bd49eb5993e3e291353d111dc171e35b515ff4c/src-tauri/src/services/session_usage_opencode.rs#L385-L424) 和 [OpenCode 的迁移投影](https://github.com/anomalyco/opencode/blob/v2.3.2/packages/core/src/database/v1-migration.bun.ts#L704-L722)。同库同会话同消息优先最新 `time_updated`，同时间优先 V2。先选版本再判断完成状态，避免 V2 尚未结束却记入旧 V1。
2. V2 的 `parent_id` 表示子代理关系。子代理自己产生的请求计入。分支复制由 `fork_session_id`、`fork_boundary` 标识，[复制时会改写 ID 并保留原时间和序号](https://github.com/anomalyco/opencode/blob/v2.3.2/packages/core/src/session/projector.ts#L198-L233)。能核实父会话时优先按[边界和序号](https://github.com/anomalyco/opencode/blob/v2.3.2/packages/core/src/session/projector.ts#L137-L160)识别复制段。降级可参考[官方的时间条件](https://github.com/anomalyco/opencode/blob/v2.3.2/packages/core/src/session/stats.ts#L125-L144)，仅对明确的 fork 排除早于其创建时刻的消息。毫秒相同的复制需额外证据。[旧 V1 fork](https://github.com/anomalyco/opencode/blob/v1.17.0/packages/opencode/src/session/session.ts#L733-L759)也会更换 ID，缺少可靠边界时单独记录覆盖风险，不能靠标题、同模型和相同用量合并。
3. 来源键保留物理库身份，逻辑身份不绑路径。相同请求的等值副本合并；冲突副本保留已核实值并报告。同一时间、同一模型、同一用量但 ID 不同的请求分别计入。历史迁移、导入和压缩回退切换需保存归属证据。
4. 首版建议采用受保护快照下的全量字段投影与幂等入库，测量耗时后再加增量。仅依赖 `session.time_updated` 可能漏掉事件或原地更正。增量实现至少覆盖消息更新、独立事件序号、在途回查、同毫秒变化和库替换。停用来源或文件消失保留已保存历史。
5. 模型、项目、应用、按日汇总和分页都从同一批已去重事实读取。每条有数据的请求显示一行，沿用现有图标悬停、模型 ID 复制和费用下钻。仅有会话累计的数据不填入最后一条请求。

## 6. 内存合成库复核

使用 Python 标准库和 SQLite 3.50.4，在 `:memory:` 创建上述两组表和事件表，投影必要字段。用窗口函数按会话和消息分组，按更新时间、布局代次降序取第一名，随后筛选完成时间、正用量及 fork 条件。独立事件只取三类已知来源。下表是原型查询实测，不代表已完成 Go 适配、真实库覆盖率或性能验收。

| 操作 | 请求 | 非缓存输入 | 输出含推理 | 缓存写 | 缓存读 | 界面输入 | 总 Token |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 首次查询与立即重读 | 8 | 163 | 41 | 12 | 62 | 237 | 278 |
| 较新的进行中副本写入完成时间 | 9 | 263 | 66 | 19 | 112 | 394 | 460 |
| 同一消息可见输出由 20 更正为 24 | 9 | 263 | 70 | 19 | 112 | 394 | 464 |
| 再加入两个用量相同、ID 不同的终态 | 11 | 277 | 78 | 19 | 116 | 412 | 490 |

首次结果由四条助手消息、两次压缩消耗、一次标题和一次辅助生成组成。标题和辅助生成合计 12 Token，仅比较助手与压缩时为 266 Token。两次压缩事件合计 35 Token，同时存在同额压缩消息与结束事件，多加其中一份就高估 35。另有全零、用户、fork 复制、助手事件镜像、同时间迁移副本和较新的未完成副本，均未重复计入。

**实施前还需验证**实际库各版本占比、事件保留与裁剪、辅助调用的模型覆盖率、同 ID 重试、早期 V1 推理口径、仅有压缩消息的旧档、跨日、热 WAL、库重建和大库开销。真实库核对须另获明确授权，仅统计脱敏数量与分项差额，不导出消息或会话内容。
