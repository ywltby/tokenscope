# CodeBuddy CLI 原生用量接入实施计划

**状态**　2026-12-09 已按授权在独立分支 `feat/codebuddy-cli` 实施，现纳入 `dev/zcode-codebuddy` 同版整合，待审查。TokenScope 增加来源 **CodeBuddy CLI**。用户同意采集后，能在设置里启停它，在汇总、请求明细和项目下钻里查看其本地调用。主会话和子代理都计入，一次模型调用记一次请求。

**验收基准**　cc-switch v4.0.51 的五行合成转写中，同一条消息的两个步骤合计 **2 次请求、1,747 token**。上轮用 TokenScope 的 WorkBuddy 链路回放得到 1 次、1,240 token；再把两步都改为原始用量，虽解析出两条，历史库仍只留一条。这两个反例分别约束字段读取和请求身份。[研究与上游源码](../../research/2026-12-09-codebuddy-token-usage.md)

**范围选择**　CLI 提供逐调用数据，直接接入现有 Go 采集、SQLite 历史库与 MyGo 界面。CodeBuddy IDE、VS Code 和 JetBrains 插件的源记录是完成的用户轮次，一轮可含多次调用，留待单独定义轮次指标。CCS 明细在本方案中是对照依据，现行设置页 CCS 导入的产品用途是补充 Claude Code 被清理的历史。[统计语义 §5](../../stats-semantics.md)

## 1. 从目录到请求

1. **来源与发现。** 持久标识取 `codebuddy-cli`，设置节取 `[sources.codebuddy_cli]`。每轮冻结候选根，包括默认 `~/.codebuddy/projects`、启动时绝对路径环境变量 `CODEBUDDY_CONFIG_DIR` 下的 `projects`，以及设置中已有并启用的手动根。手动根直接指向 `projects` 层。沿用自动发现、排除项、同应用重叠根认领和跨应用双方拒读的规则。环境根为追加候选，相对路径给出诊断。
2. **只走两种布局。** 在每个项目目录枚举直接子文件 `<session>.jsonl`；只对已发现的主文件进入同名目录，枚举 `<session>/subagents/*.jsonl` 的直接子文件，文件名允许无 `agent-` 前缀。主文件缺失时，该目录下的孤立子文件首期不采。来源状态只枚举，不打开转写。遍历保留目录台账、物理根边界和文件归属检查，打开时复核，避免用全目录递归后过滤来发现候选。[来源发现](../../../internal/core/source/discovery/discovery.go) · [受保护目录枚举](../../../internal/core/source/discovery/scope_operations.go) · [采集分派](../../../internal/core/report/collect.go)
3. **整文件解析。** 新增 `internal/core/source/codebuddy`，入口为 `Discover` 和读取 `io.Reader` 的 `Parse`，产出已有 `source.FileParse`。普通采集、手动重扫和来源状态共用发现逻辑。逐行只解码类型、角色、身份、时间、模型、用量、cwd。完整 LF/CRLF 行才提交，末尾未换行的片段留到下轮，补全后只出一次。现有 `source.ForEachLine` 会把无换行的 EOF 段交给回调，需给新适配器保留行结束信息。整行畸形计 `bad_lines` 并继续。沿用文件指纹与变更后全文件重解析。采集期间文件变化或发生 I/O 错误时丢弃该文件本轮结果，置 `CollectionSnapshot.RetryRequired`，下一次普通请求即可重试。只在稳定读取后提交该文件的新事实与指纹。[现有行读取边界](../../../internal/core/source/source.go) · [采集缓存](../../../internal/core/report/report.go) · [事实与指纹事务](../../../internal/core/history/event_correction.go)
4. **有效调用。** 接受带用量的 `type=message, role=assistant` 和 `type=function_call`。工具结果、推理或用户行可推进可信 cwd，本身不产生请求。无用量只跳过。有效用量要求整数 Unix 毫秒时间戳、可用身份且四桶至少一项非零。合法全零计跳过，缺少必要身份或时间的非零候选计坏行；诊断只含计数。按 UTC 入库，统计日通过已有查询时区确定。

### 四桶解码

| 优先容器 | 普通输入 | 输出 | 缓存读 | 缓存写 |
| --- | --- | --- | --- | --- |
| `providerData.rawUsage` | `prompt_tokens − 读 − 写` | `completion_tokens` | `prompt_cache_hit_tokens`、`cache_read_input_tokens`、`cached_tokens`、`prompt_tokens_details.cached_tokens` 取最大值 | `prompt_cache_write_tokens`、`cache_creation_input_tokens` 取最大值 |
| `providerData.usage` | `inputTokens − 读` | `outputTokens` | 各 `inputTokensDetails[].cached_tokens` 的受检和 | 0 |

两种容器同时出现时只取原始对象；原始容器缺失或为 null 才取标准化对象。已出现的容器类型错误、已填数值为负数、小数、非数值或溢出均计坏行，避免以回退掩盖损坏。缺省计数按 0 解释，仍需满足缓存读写之和不超过 prompt。用整数原文解码、受检加减和 `ValidateBuckets`。同一桶的别名取最大，推理 token 已含在输出内。原始事件保留缓存写总量，未提供分档时沿用现有“分档未知”计价语义。[事件校验](../../../internal/core/model/model.go)

## 2. 身份、历史和模型

**请求身份以产生调用的会话为准。** `UsageEvent.SessionID` 保存行内非空 `sessionId`，子代理保留自己的会话 ID。只用于找到子文件的父目录名不进入身份或展示会话。缺会话的用量行单独诊断，避免所有缺失值共用一个会话。主、子请求仍可通过可信 cwd 归入同一项目。[事件模型](../../../internal/core/model/model.go)

| 可用身份 | 持久别名及合并规则 |
| --- | --- |
| 有非空 `messageId` 和整数 `stepSeq`（含 0） | 使用步骤别名 `codebuddy-step`，值编码为 `[sessionId, messageId, stepSeq]`。同一消息的两个步骤各算一次，即使时间和四桶完全相同。 |
| 步骤身份不齐，有非空的顶层 `id` | 使用行别名 `codebuddy-record`，值编码为 `[sessionId, id]`。同一回退记录的复制和重扫仍是一条。 |

每条记录按上表只选一个别名，使用现有 `event_aliases` 和 `event_origins`。对定型数组用 Go 生成紧凑 JSON，标识中的 `:`、`|`、引号、Unicode 均可区分。`RecordID` 持久保存带类型的局部标识，例如 `["step","m1",2]` 或 `["record","r1"]`，内存键由应用、行内会话和该标识组成。来源路径和物理行号用于追踪观察。

**跨身份的已知边界。** 完整步骤仅登记步骤别名。若上游先写带用量的回退行，后来又给同一次调用补齐步骤字段，两个键会各留一条，可能多计一次。CCS 也分别为两种形态开收据。目前没有真实样本证明顶层行 ID 在所有步骤之间唯一或这种补写的发生频率。首期采纳此边界，避免相同行 ID 把两个已知不同的步骤误并。未来若有可复现证据，再设计可追溯的补写关联。

**同一身份出现不同数值时只选一条完整观察。** 建议按事件时间较晚、同刻四桶合计较大、再按稳定来源键决胜。内存去重和历史命中同一别名都使用这一顺序，用同包测试锁定比较规则。在相同证据上反转文件顺序、拆成两轮或重启，四桶和请求数必须相同。沿用常规原生历史写入事务，文件删除、停用或换根后仍保留既有用量。[内存去重](../../../internal/core/dedupe/dedupe.go) · [原生写入](../../../internal/core/report/native.go) · [历史命中与裁决](../../../internal/core/history/event.go)

**项目。** 按文件行序、按行内会话维护 `ProjectRootTracker`。第一个可信绝对 cwd 是会话初始目录，子目录留在当前项目，越出项目根才切换。事件保存项目根、初始 cwd 和事件 cwd。缺少可信 cwd 时，使用带 CodeBuddy 来源命名空间的项目目录 slug 作兜底，避免按显示名与其他应用的绝对路径合并。编码项目名不反解为绝对路径。[项目路径规则](../../../internal/core/source/projectpath/normalize.go)

**模型和费用。** 首选非空 `providerData.requestModelId`，回退到非空 `providerData.model`，两者都缺时保留请求并标 `unknown`。明细持久保存选中的原始模型 ID。首期对已验证的 `custom-local:<非空模型>` 仅在 CodeBuddy 的 `EstimateForAgent` 查价入口解包一层，例如明细保留 `custom-local:deepseek-flash`，用 `deepseek-flash` 查价。其他包装、渠道和 `:free` 变体沿既有价格规则；统计分组继续使用既有可信映射。缺模型即使外置表含 `unknown` 也显示费用未知；Antigravity 的补模型逻辑只处理其自身事件。汇总与明细必须使用同一估值入口。CCS 对一般 `custom-*:` 的处理更宽，本计划只采用有用例证明的包装。[计价入口](../../../internal/core/pricing/pricing.go) · [查询明细](../../../internal/core/query/page.go) · [显示目录](../../../internal/core/catalog/catalog.go)

## 3. 实施顺序

每项先跑能区分新旧行为的失败用例，再接实现和回归。CB1–CB5 为同一功能的实施顺序，提交本计划不代表产品功能已生效。

表中的来源数和版本号以当前五个来源、设置格式 4、共同同意修订 7 为基线。同期 ZCode 也在设计来源接入。若两者进入同一版本，两份协议一次披露全部新增读取范围，新设置格式一次登记两个来源，界面验收按“全部＋七应用”。若分版本交付，后合入的功能以当时已发布的同意修订和设置格式为起点，单独验证升级，避免同一同意修订对应两套读取范围。

| 步骤 | 改动位置与动作 | 可验收结果 |
| --- | --- | --- |
| **CB1　注册与同意** | 在 `internal/core/model/model.go`、`internal/core/settings/`、`internal/core/source/discovery/discovery.go` 注册应用、设置节、启动环境和验收根。设置格式由 4 升 5，旧设置缺节按默认启用且自动发现。共同同意修订由 7 升 8，两份协议精确匹配；更新 `docs/privacy.md`、`docs/terms.md`、设置模板和升级契约。 | 干净安装和修订 7 升级都先展示同意；拒绝、部分同意和损坏设置均零业务读取。重新同意后才发现第六来源，保留其他五个开关和原有历史。 |
| **CB2　发现与解析** | 新增 `internal/core/source/codebuddy/{discover,parse}.go`、相应单测及 `testdata/fixtures/codebuddy/`。实现第 1 节并接入 `internal/core/report/collect.go` 的认领与解析两个分派。 | 合成主文件与子文件能命中；空根、缺根、环境根、根重叠、链接越界、孤立子目录、无关 JSONL 均有确定结果。记录类型、两容器、缓存别名、UTC 毫秒和尾行重试通过单测。 |
| **CB3　去重、历史与价格** | 在 `internal/core/{model,dedupe,report,history,pricing}` 接通第 2 节。扩展原生别名构造和跨轮比较，查询沿用已有事实表与价格表。涉及 SQL 时编辑 `internal/core/history/sql/`，通过 sqlc 生成。 | 同一套日志一次全读、拆成两轮、复制路径、重启或重扫，历史和查询具有相同请求数与四桶。原始模型可见，包装模型计价可对照，缺价进入未知。 |
| **CB4　桌面入口与隔离** | 补全 `internal/core/report/source_status.go`、`internal/app/controller/settings.go`、`internal/ui/views/{dashboard,settings}.go` 的来源顺序、开关、显示名、状态和筛选；补随包图标、双语资源、`DESIGN.md` 的六应用布局。给 `internal/core/acceptance/preflight.go`、`internal/e2e/session.go`、`scripts/{run_go_tests.py,prepare-native-acceptance.ps1}` 增加真实默认根与环境根的隔离，清除子进程宿主环境值。 | 设置六个开关，汇总“全部＋六应用”七个筛选项。980×620 下中英文都能用键盘选中 CodeBuddy；关闭只停止后续采集。验收 trace 的业务读取全部位于测试根。 |
| **CB5　全链路与交付** | 扩展 `internal/core/golden/{export,witness}.go`、`internal/core/integration_test/`、`internal/e2e/`、`scripts/inspect_history.py` 的应用登记与证据。补 `docs/stats-semantics.md` 和支持列表。升级规则在 `scripts/fixtures/settings_migrations.json` 增加 1/2/3/4→5 及 5→5，历史版本的迁移步骤继续可验；核对持久格式输出测试。 | 金标、原生界面和“修订 7→8、同意后采集”的新旧版验收分别有证据。新增来源沿用现有历史表及别名表，设置格式与共同同意修订单独登记。实现 PR 按合入时最新 main 用版本工具取 minor。 |

## 4. 定向验收

| 合成场景 | 预期结果 |
| --- | --- |
| 上游两步，第一步工具调用有 `rawUsage`，第二步助手只有 `usage` | 解析、首次入库、重开历史和查询均为 **2 次、普通输入 300 / 输出 47 / 缓存读 1,400 / 缓存写 0**。 |
| 同一会话和消息，步骤号不同，两步都带相同的原始四桶；另加其中一步的文件副本 | 保留 2 个步骤，副本增量为 0。主、子会话复用相同消息与步骤时各算一条。 |
| prompt 1000，读别名两处均 600，写 100，输出 50（含推理 20），同时有两个用量容器 | 四桶为 300 / 50 / 600 / 100，总量 1,050。把缓存读写之和改为 1,001 时该行计坏行，其后正常行仍可入库。 |
| 同一行 ID 先见回退记录后见完整步骤，交换批次顺序；两个已知不同步骤复用顶层行 ID；另造带分隔符的不同身份 | 首对按披露的两套键保留 2 条，各自重复重扫仍为 2 条；已知不同步骤始终分开。各场景单轮与多轮有相同的计数和别名。 |
| 文件在末尾半行暂停、补全、截短重写，或采集中读取失败；成功采集后再删除或禁用 | 半行等待换行，不计坏行；补全仅新增一次。文件恢复后，同一服务的下一次非强制刷新查询补录成功。删除和禁用后历史仍可查询。 |
| 相同项目在子目录继续后切到另一根；北京时间午夜两侧各一条；已知包装、缺模型、未知价格各一例 | 项目筛选、统计日、按模型下钻与分页结果一致。两处费用估值一致，缺价请求仍计入用量。 |
| 新装、旧修订、显式关闭、跨应用根冲突、从设置页预览合成 CCS CodeBuddy 行 | 验证同意前零读取、关闭后重启仍关闭、冲突双方不读。CCS 预览列为不支持该应用，原生历史无重复。 |

各步骤先运行对应包的定向测试，并核对持久格式输出。

```powershell
python -B scripts/run_go_tests.py ./internal/core/source/codebuddy
python -B scripts/run_go_tests.py ./internal/core/integration_test
go run ./cmd/print-persistent-formats
```

合并验收使用仓库的普通、acceptance、race、race+acceptance 四组测试入口及原生验收驱动。先用 `go run ./cmd/native-acceptance --list` 确认场景，覆盖 `ui-identity`、`ui-source-paths` 和新增的修订 7 重新同意场景。图标、翻译和内嵌正文随实现核对生成物及构建输入清单。上述验收使用合成数据。经明确授权的本机真实 CodeBuddy 会话与 CCS 明细对账单独记录于下节。[仓库验证命令](../../../CLAUDE.md) · [升级与发布约定](../../releasing.md)

## 5. 本地验收记录

- 合成两步回放得到 2 次请求、1,747 token。集成用例覆盖上海午夜分日、项目和模型分页、费用未知、复制及重开历史、停用、半行补全、Windows 文件锁解除后的普通查询恢复，以及 CCS 预览跳过 CodeBuddy 数据。
- 独立工作树的受控验收构建已运行 `privacy-revision7-consent`、`ui-source-paths` 和 `ui-identity`，三场景通过且验收前后的宿主数据指纹相同。隐私场景首轮因 Windows 无法为关窗助手分配内存而失败，退出证据保留，降低并发后复验通过。
- 版本工具将 `0.12.1` 递增为 `0.13.0`，升级登记包括原 `v0.12.1` 标签、安装包和哈希。版本矩阵选中七个起点。实现提交 `9b8aeeb` 通过完整本地门禁，包含普通、acceptance、race、race + acceptance 四组 Go 全量测试。分支待本地合并，未推送。

### 真实用量对账（2026-12-10）

- 经授权，于北京时间 2026-12-10 12:12:14 只读核对本机 5 份 CodeBuddy CLI 主会话文件（用量发生于 12 月 1–2 日，233 个完整非空行）。独立原始字段计算、TokenScope `9b8aeeb` 的真实日志解析及去重、本机 CC Switch `4.0.48` 的 `codebuddy_session` 明细三方逐请求吻合。输入清单摘要前 12 位为 `d92c1cdcb245`，CCS 只读快照摘要前 12 位为 `6d3e28e359b4`。
- 三方均为 **60 次请求、2,057,118 token**，四桶为普通输入 165,816、输出 27,686、缓存读 1,863,616、缓存写 0。没有缺行、重复、四桶差值或模型差异，CCS 时间戳按秒对齐。60 条原始日志的声明总量和输入拆分也逐条自洽。快照中没有 CodeBuddy IDE、代理明细或日汇总混入。
- 真实样本不含子代理、仅有标准化 `usage` 的记录或非零缓存写，这些边界保留合成验收证据。本次不核对提供商账单，不将真实转写、来源路径、请求身份或数据库副本纳入 Git。

### 与 ZCode 同版合并时

统一应用版本 `0.13.0`、设置格式 `5` 和共同同意修订 `8`。隐私政策与使用条款都须披露 CodeBuddy CLI 和 ZCode 的读取范围，两个来源一次登记在设置格式 5 中。用合并产物验收「全部＋七应用」、修订 7→8 重新同意及合并后远端门禁。
