# 旧版 Antigravity IDE 的 token 读取实施计划

**2026-12-23 修订，已确认，执行中。** 基于 `feat/antigravity-ide-usage`，起点 `62ad0ab` 已含启动时隐藏已同意协议和界面数字分组。用户确认升级共同同意修订至 11。开发分支先完成合成验收，真实会话在另一台电脑上验证。读取器验证前不注册产品来源、不发布。保留 [2026-12-20 格式研究](../../research/2026-12-20-antigravity-ide-usage.md) 作为证据。

**目标**　在 Windows 上读取旧版 Google Antigravity IDE 1.16.5 的历史请求，按应用、模型、项目、日期汇总，能下钻到响应。与上述两项修复一起准备下一个小版本，用户确认发布前不合并、不打标签。

**架构**　独立来源 `antigravity-ide`，与 CLI 共用采集队列、历史库和查询界面。先验证能否直接取出文件内的用量，再选定一种读取器。两条路线都要输出同一种仅含用量和来源证据的中间数据，后续使用同一套校验和入账逻辑。

**技术栈**　Go、MyGo Native UI、SQLite / sqlc。只在隔离试验通过且用户同意后考虑使用指定版本的本机语言服务。没有通过验证的读取器就不开放此入口。

## 已确认的产品选择

**当前进度（2026-12-24）。** 已完成用量结构、分页检查、重试核对、跨会话去重、开发验证命令和修订 11 的重新授权验证。合成样例的 3 个组得到 4 个响应、125 token。按[核对步骤](../../research/2026-12-23-antigravity-ide-validation.md)检查的 5 份文件外层均未识别。路线 B 在一次性隔离环境中通过了[逐响应核对](../../research/2026-12-24-antigravity-ide-reconciliation.md)。本次提交包含服务分页读取器与合成回归。生产进程隔离与授权入口、来源注册、写库和查询联调仍待完成。下方清单只在对应场景的所有条件通过后勾选。

| 项目 | 建议 |
| --- | --- |
| 入口 | 在「设置 → 数据源」增设「Antigravity IDE（旧版）」，默认关闭。首次开启前解释读取范围、可能接触正文的环节和所选读取器；取消则保持关闭。应用筛选中与 CLI 分列，不能靠同一图标区分两者。 |
| 触发 | 纯文件路线通过后，开启时采集一次，此后随常规增量刷新。若只能使用语言服务，改为用户在该来源行点击「读取旧版会话」并确认本次操作。启动、定时、全局刷新、重扫、查询、查看设置均不得隐式启动第三方进程。产品只呈现最终选定的路线。 |
| 统计 | 每个有非零用量且身份可信的响应计一次，包括失败时已返回的用量。保留主生成、上下文摘要和浏览器子代理；不估算图片张数、图片 token、积分或账单。 |
| 授权 | 现行[隐私政策](../../privacy.md)明文排除了这个目录。建议共同修订从 10 升至 11，同时更新[用户协议](../../terms.md)。从 v0.16.0 升级时所有用户需要重新同意一次；这次同意不会自动打开 IDE 来源。之后同一修订重启沿用已修复的启动逻辑。 |
| 发版 | 读取器和升级验收都过关后，在同一分支上合并交付。若解码或隔离验证失败，先报告具体缺口，不单独发布界面改动，也不交付空开关。 |

## 一、先证明能读

旧版会话在 `~/.gemini/antigravity/conversations/<cascadeId>.pb`。现有 CLI 从 `~/.gemini/antigravity-cli/brain/<id>/.system_generated/logs/transcript.jsonl` 发现文件。研究中的旧版会话没有这种转写或对应 SQLite。目录名还可能与其他产品共用，禁止仅凭路径、安装名或扩展名确认版本。

| 路线 | 已知证据 | 通过条件 |
| --- | --- | --- |
| A　Go 直接只读，首选 | 文件能用于发现；现有研究没有给出可直接解析的文件布局。服务返回的轨迹结构不能直接当成磁盘格式。 | 先识别封装、版本特征及长度边界。以同版本生成且已授权的脱敏对照结果验证会话身份、完整性、分组、响应集合和每个桶。只识别出部分数字或只通过自制序列化往返，均不算读通。 |
| B　同版本服务读取副本，候选 | 旧研究用安装包自带的服务读取过 5 个副本。关闭遥测、设置不可用代理只用于当时研究，无法证明生产隔离。 | A 无法验证时，先单独证明进程来源、拒绝外联、工作目录边界、连接归属、退出回收。任何一项未通过都保持不支持。不得因单个文件失败自动从 A 转 B。 |

**试验顺序**

1. 在 `internal/core/source/antigravityide/` 新建 `reader.go`、`reader_test.go`。先用虚构会话构造确定性假读取器，覆盖读取上限、截断、不同版本和取消。后续的真实读取器与假读取器共用契约。普通测试和 CI 均不依赖本机 IDE。
2. 验证 A。没有兼容布局证据时保存失败类别，停止猜测。不得通过搜索字节中的数字、字符串或扫描其他文件来填补缺页。历史报告只给出了汇总，没有足以重新比对每条响应的样本。需要访问本机实际会话或执行本机服务时另行获得专项授权，输出仅为脱敏计数、差异类型和清单摘要。
3. 如需 B，在独立试验中确认 `resources/app/product.json` 的 `ideVersion`、安装程序身份、扩展和语言服务的完整构建摘要。旧报告两个摘要前缀只供定位。只接受经过核验的安装位置及版本，不搜索 PATH、不从数据目录启动程序、不分发第三方程序、不连接正在使用的 IDE。
4. B 必须在读副本前验证隔离有效。仅向一次性受限工作进程提供本轮副本和所需只读运行文件，隔离用户目录、临时目录与日志，不继承账户信息、代理、凭据或 IDE 配置。系统级限制外部网络和宿主文件访问，只允许与本次进程相互核实的本地通信。验证拒绝外联、错误端点、超时、子进程、异常退出和残留回收，不能靠应用代理设置保证隔离。未验证这些能力前不把 B 放进产品。
5. 两条路线都要为单文件大小、单页字节数、条数、总耗时、临时空间设上限，用合成大样本校准后将具体阈值和峰值写入验收记录。超限拒绝该会话并保留上次历史。全程不调用账号、模型或生成接口。

## 二、从文件到完整会话

1. **发现**　只枚举已授权根下 `conversations` 的直接子文件，校验文件名为合法的单段 ID。跳过重解析点、越界路径及不明文件。不要遍历 `brain`、媒体、注释、录屏、账号或浏览器配置。研究中 `GetAllCascadeTrajectories` 只列出 4/5 份，不能用作清单。
2. **冻结**　用受保护的只读句柄核对文件身份、大小、修改时间和内容摘要。A 从同一稳定输入读取，B 仅复制本次所需文件并验证副本摘要。读取前后复核源文件和轨迹头。复制中变化、替换、截断或取消均放弃该会话，不登记成功指纹。临时文件只在已校验的隔离根内创建，按仓库回收规则处理，异常时清楚告知残留。
3. **取头**　核对 `cascadeId` 与文件名一致，读取 `trajectoryId`、`numTotalSteps`、`numTotalGeneratorMetadata`、`metadata.workspaces`。B 用 `GetCascadeTrajectory`，返回的内嵌首批记录不能再次累加。最长样本只内嵌了 312/3,990 步。
4. **取全**　B 分别调用 `GetCascadeTrajectorySteps(stepOffset)` 与 `GetCascadeTrajectoryGeneratorMetadata(generatorMetadataOffset, includeMessages=false)`，两个游标各自从 0 开始，按实收条数推进。A 遍历已验证的完整文件结构，执行相同的总量及引用检查，无须伪造 RPC 分页。
5. **交叉校验**　每条生成记录的 `stepIndices[]` 与步骤 `metadata.sourceTrajectoryStepInfo` 的会话、轨迹、步骤及生成索引相符。区分缺失的父消息与合法的默认索引 0，允许一条生成记录引用多步。检查重复、缺口、越界和变化。规划器响应必须双向相符。实测另有 389 步只有来源上下文，限已验证的 8 类，仍核对身份与索引。已观察到 99 个生成组关联多个规划器响应步骤，不能按 `PLANNER_RESPONSE` 数请求。

服务分页的判定示意，分别应用于两个集合。短页不代表结束。

```text
offset = 0
while offset < total:
    page = read(cascadeId, offset)
    require 0 < len(page) <= total - offset
    require page 属于同一快照，索引连续，不与前页重叠
    project_allowed_fields(page, offset)
    offset += len(page)
require read(cascadeId, total) 为空
require 再次读取的身份、总数和文件摘要不变
```

即使 `includeMessages=false` 也可能收到提示词和工具定义。使用有界解码，只投影需要的字段，随页丢弃原始内容。禁止保存、打印或用错误信息回显页面、响应头、提示词、对话、媒体、原始错误文本及进程输出。只报告来源、阶段、数量和可恢复原因。

## 三、从生成组到请求

| 来源 | 组汇总 | 尝试明细 | UTC 时间依据 |
| --- | --- | --- | --- |
| 主模型 | `generatorMetadata[].chatModel.usage` | `chatModel.retryInfos[].usage` | 所属生成的 `chatStartMetadata.createdAt` |
| 上下文摘要 `CHECKPOINT` | `step.metadata.modelUsage` | `metadata.retryInfos[].usage` | 该步 `metadata.createdAt` |
| 浏览器子代理 `BROWSER_SUBAGENT` | 同上 | 仅在有可信用量时采用 | 该步 `metadata.createdAt` |

- **计数**　精确解析十进制整数，拒绝负数、小数、溢出、类型错误和重复冲突字段。只对已知协议的缺省标量补零，缺失用量对象不能当成成功的零请求。单位响应沿用 `uint64` 四桶，跨响应使用任意精度求和。输入直接取 `inputTokens`，输出取 `outputTokens`，缓存读写单列。缓存读可大于输入；思考、正文和工具输出都不另加。未给出写入时长分档时保持未知。
- **先核对后展开**　有正用量尝试时，先对同一响应的完全相同副本去重，再与组汇总逐桶核对，思考和正文分量在两侧均有证据时也比对。相符只取尝试，允许组汇总没有 ID 或复用一个尝试 ID。完全没有正用量明细才可使用带可信 ID 的正用量汇总。缺 ID 的正明细、计数非法或总分冲突一律不能伪装成“没有明细”。首版把无法验证的会话整体留待重试，其他完整会话可正常入账。
- **错误与时间**　尝试错误与父组错误分开保留布尔证据。正用量仍入账，纯错误和全零不造请求。没有独立重试时间时沿用组时间，标明跨日局限。缺合法时间不借文件修改时间。项目取唯一可确认的 `workspaceFolderAbsoluteUri`，按现有绝对路径规则归一；多工作区或不明时用未知项目。
- **模型与费用**　仅映射由当前响应证据确认的真实型号。占位枚举只作精简证据，设置 `ModelMissing` 并保持缺价，不把 `plannerConfig.modelName`、默认模型或当前配置套到旧请求。明细、按模型分组和费用浮层一致，未知与真实零价格分开。页面输入列仍为非缓存输入加缓存读写，图表四桶互斥。
- **非目标**　只识别以上三类经过取证的组。附件、浏览器录制、图片文件和工具声明都不产生用量。旧计划中的图片判定留在[研究记录第 4 节](../../research/2026-12-20-antigravity-ide-usage.md)，不作为 token 交付的前置条件。

### 身份、重扫和历史

- 以应用命名空间和 `responseId` 建立强身份，方案名 `antigravity-ide-response`。研究能证明样本内响应 ID 唯一，尚未证明所有记录有稳定提供方字段。首版不把可变的模型、渠道、目录、会话或页号拼进响应 ID。若两个已知提供方对同一 ID 给出不同证据，按冲突隔离。与 CLI 的 `antigravity-cli-step` 完全分开。
- `SessionID` 记录会话，`RecordID` 记录响应。另存由会话、轨迹、组类型和全局组索引组成的组证据及本次采用的层级；字符串按长度分帧，避免分隔符碰撞。重复扫描、文件复制或换页顺序不改变事实。不同响应即便四桶和时刻完全相同也不能合并。
- **防止后续双计**　同组第一次只有汇总 A，下一次出现明细 A+B 或 B+C，不能在旧汇总上再插入明细。首版对无法证明一一对应的层级切换保留旧事实、显示冲突并拒绝本次会话；不自动拆分、删除或覆盖历史。相同 ID 的桶、时间或已确认模型冲突按同一规则处理。无历史时先检查本轮全部候选，不能用文件遍历顺序决定赢家。
- 逐会话暂存精简结果，完成校验后再交给采集队列。事务内复核强身份与组证据，事实、别名、组证据、成功指纹和统计代次一起提交。失败不发布半个会话，不能先写指纹后补事实。关闭来源、文件消失、全零或旧版本不兼容均不撤销旧记录。指纹包含文件摘要、解析修订和读取器版本；不变时跳过解析。只读状态查询不启动服务。切换分组沿用现有查询快照，不重新读取会话。

## 四、实施顺序与代码落点

每步先写能失败的最小测试，用隔离入口复现后再实现，测试转绿并自查后按职责分别提交。下列文件为现有入口或明确标为新增的文件。

| 步骤 | 实现与回归 |
| --- | --- |
| 1　读取契约 | 新增 `internal/core/source/antigravityide/{reader,usage,adapter}.go` 及同名测试，合成夹具放 `testdata/fixtures/antigravity-ide/`。先验证纯函数和假分页，再完成前述 A/B 试验。通过前不接来源注册表。按用户确认在开发分支准备修订 11，未收到真实验证结果前不发布。专项验证必须显式授权，普通测试和桌面应用不能借此读取旧版会话。 |
| 2　来源与授权 | 在 `internal/core/model/model.go` 加 `AntigravityIDE`。更新 `internal/core/settings/{settings,settings_template}.go`、`internal/app/controller/settings.go` 及两份法律正文。当前 `DefaultSourceConfig()` 默认启用，IDE 缺项、重置、旧设置迁移和手工改配置都要测试，不能借 CLI 的开关授权。共同同意前零业务访问；IDE 关闭时不探测实际根、安装和服务。 |
| 3　发现与采集 | 更新 `internal/core/source/discovery/discovery.go` 的正式与验收根、`internal/core/report/{collect,source_status,report}.go`、新增 `antigravity_ide_collection.go`。复用路径归属、串行队列和缓存失效。B 的一次性请求从 `cmd/tokenscope/runtime.go` 显式传到独立一轮，不能仅以通用 `Manual` 判断，不能被已有刷新吞掉；退出和撤销授权时取消。 |
| 4　写入与查询 | 核对 `internal/core/model/fingerprint.go`、`dedupe/dedupe.go`、`report/native.go` 和 `history/{event,event_correction,query_read}.go`（均在 `internal/core/`）。接入 `WriteCollectedWithRegistrations`，在通用去重丢弃冲突前先核对 IDE 组与响应。不要复用 CLI 零值退选。现有 `usage_events` 复用四桶和缺型号位；建议新增 IDE 专属组与响应关联证据，按需更新 `history/sql/{schema,queries}.sql` 与 `history/migrate.go`，先备份再迁移，使用 `go tool sqlc generate`。验证原有九个来源历史、价格和分页不变。 |
| 5　交互与隔离 | 更新 `internal/ui/views/{dashboard,settings,notices}.go`、`locales/{zh-Hans,en}.json`、`DESIGN.md` 和 `docs/stats-semantics.md`。按最终路线提供授权、进度、上次成功、跳过数和重试。所有数值沿用千分位。补 `internal/core/acceptance/preflight.go`、`scripts/prepare-native-acceptance.ps1` 的旧版数据根保护，新增 `internal/e2e/scenarios_antigravity_ide.go`。旧 CLI 图标、选择与下钻保持独立，最小窗宽验证。 |
| 6　一次交付 | 同步支持列表、隐私修订测试、设置和历史格式声明、升级夹具与构建输入。核对 `v0.16.0` 上一版基线和最多 10 个升级起点，超限先评审。待用户明确要求发布时，按最新主线一次递增 minor，走同一 PR、安装、连续升级、跨版本升级和发布验收。 |

## 五、验收清单

- [ ] **分页**　总数 3,990，按 385、1,306、846、999、454、0 返回；同时测试生成记录独立切页、漏列会话、索引 0、空会话、提前空页、重复页、逆向引用错误、读取中替换文件与取消。
- [ ] **纯合成金标**　主组汇总四桶按输入、输出、缓存读、缓存写为 `(10,3,100,2)`，尝试 A 和 B 为 `(4,1,60,0)`、`(6,2,40,2)`，A 标错。摘要仅有汇总 C `(2,1,5,0)`，浏览器 D `(1,1,0,0)`。期望 4 个响应、四桶 `(13,5,105,2)`、125 token、表格输入 120。重读和跨会话副本净增 0；主组汇总即使复用 A 也不重复。
- [ ] **冲突与恢复**　同 ID 异值、不同 ID 同值、汇总切明细、非法整数、缺时间、未知模型、多工作区、崩溃重启、指纹回滚、关源和删源均有回归。未通过校验的会话无新增事实，历史不丢失。
- [ ] **原生窗口**　旧修订 10 拦截、修订 11 同意后 IDE 仍默认关闭、开启和取消、按应用筛选及下钻、CLI 并存、长计数复制、错误恢复。重启不闪现已同意的协议。B 额外验证进程和临时目录退出回收、无外联、无正文泄露。
- [ ] **可选真实对账**　只在另行授权且确认为同一历史样本时，比对 5 个文件、6,142 步、1,662 条生成记录、1,672 个非零组、1,789 个唯一响应（主模型 1,649、摘要 139、浏览器 1），四桶 `(29,737,388, 1,301,061, 165,560,351, 0)`、合计 196,598,800。旧研究只验证过相应版本服务读取副本；这些数不能写成解析常量，不能要求变化后的本机数据相等。

### 本地复验入口

以下命令在对应文件和场景实现后执行。普通、验收、竞态和竞态验收四轮都须通过；原生场景只使用受控合成数据。

```powershell
$env:CGO_ENABLED = '0'
$env:GOFLAGS = '-tags=mygo_nowebview'
python -B scripts/run_go_tests.py ./internal/core/source/antigravityide ./internal/core/report ./internal/core/history ./internal/ui/views
go tool sqlc diff
go tool mygo i18n check
python -B scripts/build_inputs.py --check
python -B scripts/run_go_tests.py
python -B scripts/run_go_tests.py --acceptance
python -B scripts/run_go_tests.py --race
python -B scripts/run_go_tests.py --race --acceptance
pwsh -NoProfile -File scripts/record-acceptance-build.ps1
go run ./cmd/native-acceptance --list
go run ./cmd/native-acceptance --scenario ui-antigravity-ide --out "qa-artifacts/ide-$(Get-Date -Format yyyyMMdd-HHmmssfff)"
```
