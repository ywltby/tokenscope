# 旧版 Antigravity IDE 的 token 读取实施计划

**2026-12-24 修订，已确认并执行中。** 基于 `feat/antigravity-ide-usage`，起点 `62ad0ab` 已含启动时隐藏已同意协议和界面数字分组。用户确认升级共同同意修订至 11；2026-12-24 确认采用**纯 Go 解密直读**作为产品读取方式，并将该来源正式接入。开发分支先完成合成验收，真实会话在另一台电脑上验证。读取格式与验证见[直读研究](../../research/2026-12-24-antigravity-ide-direct-read.md)。

**目标**　在 Windows 上读取旧版 Google Antigravity IDE 1.16.5 的历史请求，按应用、模型、项目、日期汇总，能下钻到响应。来源独立于 Antigravity CLI，默认关闭，单独授权。

**架构**　独立来源 `antigravity-ide`，与 CLI 共用采集队列、历史库和查询界面。产品只在 TokenScope 进程内读取经授权的 `.pb` 文件，不启动外部程序。来源输出仅含用量和来源证据的中间数据。

**技术栈**　Go、MyGo Native UI、SQLite / sqlc。读取 1.16.5 的固定密钥仅适用于该构建，不作为其他版本的授权依据。

## 已确认的产品选择

**当前进度（2026-12-24）。** 已完成用量结构、重试核对、跨会话去重、开发验证命令和修订 11 的重新授权验证。1.16.5 的 `.pb` 外层由 12 字节 nonce 和 AES-256-GCM 密文及标签组成，密钥是构建内固定常量，明文为 `gemini_coder.Trajectory`。纯 Go 路线在 5 份经授权的本机会话上直接解出 `5` 个会话、`6,142` 步、`1,662` 条生成记录、`1,672` 个组、`1,789` 个唯一响应和 `196,598,800` token。

本分支已接入 `internal/core/source/antigravityide` 直读、来源注册、默认关闭的授权开关、发现与采集、历史库 v10 的组与响应证据、去重冲突隔离、应用筛选与设置界面、独立图标、法律正文、统计口径说明和合成测试。原生窗口场景 `ui-antigravity-ide` 已通过；下方清单只在对应条件通过后勾选。

| 项目 | 已确认选择 |
| --- | --- |
| 入口 | 在「设置 → 数据源」增设「Antigravity IDE（旧版）」，默认关闭。应用筛选中与 CLI 分列，使用不同图标。首次开启即单独授权本来源。 |
| 触发 | 开启时明确启动一次采集（设置变更写入后的手动查询采集），此后随常规增量刷新；启动、定时、全局刷新、查询和查看设置均不启动第三方进程。 |
| 统计 | 每个有非零用量且身份可信的响应计一次，包括失败时已返回的用量。保留主生成、上下文摘要和浏览器子代理；不估算图片张数、图片 token、积分或账单。 |
| 授权 | 共同同意修订从 10 升至 11，同时更新[隐私政策](../../privacy.md)与[用户协议](../../terms.md)。修订 11 只允许本进程直接解密。从 v0.16.0 升级时所有用户需要重新同意一次；同意不会自动打开 IDE 来源。 |
| 发版 | 最终测试、构建输入和窗口验收通过后，在同一分支交付；用户明确要求发布前不合并、不打标签、不递增版本。 |

## 一、读取方式与证据

旧版会话在 `~/.gemini/antigravity/conversations/<cascadeId>.pb`。现有 CLI 从 `~/.gemini/antigravity-cli/brain/<id>/.system_generated/logs/transcript.jsonl` 发现文件；这些旧版会话没有这种转写或对应 SQLite。目录名可能与其他产品共用，不能仅凭路径、安装名或扩展名确认版本。

- 文件以 12 字节随机 nonce 开头，后接 AES-256-GCM 密文和标签；无版本头、魔数或压缩。构建内固定密钥为 32 字节 ASCII `safeCodeiumworldKeYsecretBalloon`，由 `internal/core/source/antigravityide/direct.go` 的 `conversationKey` 持有。密钥是构建常量，不是账号凭据。
- 解密后是 `gemini_coder.Trajectory`。只投影用量、时间、已知模型、项目归属、响应标识、分组与重试证据；提示词、回复正文、工具定义和媒体不离开内存、不落库、不输出。字段见[直读研究](../../research/2026-12-24-antigravity-ide-direct-read.md)。
- 读取器接受单文件上限 256 MiB、步/生成记录上限 100,000、尝试总数上限 200,000，拒绝截断、认证标签失败、未知线型、错误字段类型、非法时间或来源引用，超限不返回部分结果。解密后的明文只在内存中解析，并在返回前清零。

## 二、从文件到完整会话

1. **发现**　只枚举已授权根下 `conversations` 的直接 `.pb` 子文件，校验文件名为合法的单段 ID。支持根直接指向 `conversations`；跳过重解析点、多链接文件、嵌套目录及不明文件，不遍历 `brain`、媒体、注释、录屏、账号或浏览器配置。来源关闭时不探测该根。根由 `internal/core/source/discovery`, 验收根为 `sources/antigravity-ide`。
2. **冻结**　用受保护的只读句柄核对文件身份、大小、修改时间和内容摘要。先读取内容摘要用于判断未变文件，解析时再以稳定句柄重新核对；读取前后复核源文件和轨迹头。变化、替换、截断或取消均放弃该会话，不登记成功指纹。普通文件读取使用 `antigravityide.WithStableFile`，拒绝非常规路径、重解析点、多链接和越界输入。
3. **取头**　核对 `cascadeId` 与文件名一致，读取 `trajectoryId`、`numTotalSteps`、`numTotalGeneratorMetadata`、`metadata.workspaces` 并校验范围。直接遍历完整文件结构，不依赖内嵌首批记录。
4. **取全**　解析所有步骤和生成记录，执行总量及引用检查。每条生成记录的 `stepIndices[]` 与步骤 `metadata.sourceTrajectoryStepInfo` 的会话、轨迹、步骤及生成索引相符；区分缺失的父消息与合法的默认索引 0，允许一条生成记录引用多步。检查重复、缺口、越界和变化，规划器响应必须双向相符。实测另有 389 步只有来源上下文，限已验证的 8 类，仍核对身份与索引；不能按 `PLANNER_RESPONSE` 数请求。
5. **隐私边界**　每条会话的完整文件都在内存中解密，只有用量与证据投影进入后续流程。关闭来源、文件消失或不兼容版本不会删除已保存历史。

## 三、从生成组到请求

| 来源 | 组汇总 | 尝试明细 | UTC 时间依据 |
| --- | --- | --- | --- |
| 主模型 | `generatorMetadata[].chatModel.usage` | `chatModel.retryInfos[].usage` | 所属生成的 `chatStartMetadata.createdAt` |
| 上下文摘要 `CHECKPOINT` | `step.metadata.modelUsage` | `metadata.retryInfos[].usage` | 该步 `metadata.createdAt` |
| 浏览器子代理 `BROWSER_SUBAGENT` | 同上 | 仅在有可信用量时采用 | 该步 `metadata.createdAt` |

- **计数**　精确解析十进制整数，拒绝负数、小数、溢出、类型错误和重复冲突字段。只对已知协议的缺省标量补零，缺失用量对象不能当成成功的零请求。单位响应沿用 `uint64` 四桶，跨响应使用任意精度求和。输入直接取 `inputTokens`，输出取 `outputTokens`，缓存读写单列。缓存读可大于输入；思考、正文和工具输出都不另加。未给出写入时长分档时保持未知。
- **先核对后展开**　有正用量尝试时，先对同一响应的完全相同副本去重，再与组汇总逐桶核对，思考和正文分量在两侧均有证据时也比对。相符只取尝试，允许组汇总没有 ID 或复用一个尝试 ID。完全没有正用量明细才可使用带可信 ID 的正用量汇总。缺 ID 的正明细、计数非法或总分冲突一律不能伪装成“没有明细”。把无法验证的会话整体留待重试，其他完整会话可正常入账。
- **错误与时间**　尝试错误与父组错误在读取阶段分开保留；正用量仍入账，纯错误和全零不造请求。没有独立重试时间时沿用组时间，标明跨日局限。缺合法时间不借文件修改时间。项目取唯一可确认的 `workspaceFolderAbsoluteUri`，按现有绝对路径规则归一；多工作区或不明时用未知项目。
- **模型与费用**　仅映射由当前响应证据确认的真实型号。未核实的占位枚举设置 `ModelMissing` 并保持缺价，不把 `plannerConfig.modelName`、默认模型或当前配置套到旧请求。明细、按模型分组和费用浮层一致，未知与真实零价格分开。页面输入列仍为非缓存输入加缓存读写，图表四桶互斥。

**2026-12-24 已确认的型号修复。** 1.16.5 按每条入账用量的 `(model, api_provider)` 识别 M8、M12、M18、M26，供应商缺失或不符时保留未知。提升本来源解析修订，原文件重读时仅对相同响应、相同时刻且四桶一致的既有未知记录原位补全型号，保留原事件、会话和项目归属。已知型号冲突、层级变化与本轮副本冲突仍拒绝。先用合成轨迹和历史重扫测试验证，再用隔离库对账请求、四桶、分组和型号。
- **非目标**　只识别以上三类经过取证的组。附件、浏览器录制、图片文件和工具声明都不产生用量。图片判定不作为 token 交付的前置条件。

### 身份、重扫和历史

- 以应用命名空间和 `responseId` 建立强身份，方案名 `antigravity-ide-response`。研究能证明样本内响应 ID 唯一，尚未证明所有记录有稳定的提供方字段。首版不把可变的模型、渠道、目录、会话或页号拼进响应 ID。若两个已知提供方对同一 ID 给出不同证据，按冲突隔离。与 CLI 的 `antigravity-cli-step`、步骤身份和零值退选完全分开。
- `SessionID` 记录会话，`RecordID` 记录响应。历史库 v10 新增 `antigravity_ide_groups`（会话、轨迹、组类型、全局组索引、本次采用的 `summary`/`detail` 层级）和 `antigravity_ide_group_responses`（组与响应 ID 关联）。层级和集合均持久化；字符串和索引按原值核对。重复扫描、文件复制或记录顺序不改变事实；不同响应即便四桶和时刻完全相同也不能合并。
- **防止后续双计**　同组第一次只有汇总 A，下一次出现明细 A+B 或 B+C，不能在旧汇总上再插入明细。首版对无法证明一一对应的层级切换保留旧事实、显示冲突并拒绝本次会话；汇总组的响应 ID 不得换名，明细组只允许在旧集合上增加，不允许删减。不自动拆分、删除或覆盖历史。相同 ID 的桶、时间或已确认模型冲突按同一规则处理。无历史时先检查本轮全部候选，不能用文件遍历顺序决定赢家。
- 逐会话暂存精简结果，完成校验后再交给采集队列。事务内复核强身份与组证据，事实、别名、组证据、成功指纹和统计代次一起提交。失败不发布半个会话，不能先写指纹后补事实。关闭来源、文件消失、全零或旧版本不兼容均不撤销旧记录。指纹包含文件 SHA-256、解析修订和读取器版本；不变时跳过解析。只读状态查询不启动外部程序；切换分组沿用现有查询快照，不重新读取会话。文件损坏或证据冲突的会话留待重试并提示，其他会话照常入账。

## 四、实施顺序与代码落点

每步先写能失败的最小测试，用隔离入口复现后再实现，测试转绿并自查后按职责分别提交。

| 步骤 | 实现与回归 |
| --- | --- |
| 1　读取契约 | 已完成：`internal/core/source/antigravityide/{reader,usage,adapter,direct,product}.go` 及测试、`testdata/fixtures/antigravity-ide/direct.pb`。直读读取器实现 `Pages` 接口并使用同一 `Read` 契约。 |
| 2　来源与授权 | 已完成：`model.AntigravityIDE`、设置默认关闭且单独开关、TOML 缺项/重置/手工开关测试、控制器默认状态、法律正文；`Discovery` 在关闭时不生成 IDE 根也不探测。 |
| 3　发现与采集 | 已完成：`discovery` 正式与验收根、`listSourceClaims` 的 `conversations` 枚举、`report/antigravity_ide_collection.go`、内容摘要预读与指纹/缓存、稳定文件读取、解析失败与变化不登记指纹、错误整会话隔离。来源开启时用设置变更后的采集刷新触发一次采集。 |
| 4　写入与查询 | 已完成：历史库 v10 迁移、`queries.sql` 与 sqlc 生成代码、组证据/响应证据、预检整会话隔离、事务内复核、同 `responseId` 不同事实整会话回滚、直接身份查询与重复文件合并。旧九个来源、价格和分页回归保持。 |
| 5　交互与隔离 | 已完成：`dashboard.go` 独立图标与筛选项、`settings.go` 来源行与重置、`notices` 沿用源诊断、法律正文、`DESIGN.md`、`stats-semantics.md` §2.9、验收预检与准备脚本的 `.gemini/antigravity` 根保护、原生场景 `internal/e2e/scenarios_antigravity_ide.go` 已注册并通过。构建输入清单与四轮完整测试待最后核对。 |
| 6　一次交付 | 待完成：运行四轮测试、`go tool sqlc diff`、i18n/构建输入检查，更新计划总账并提交。未得到发布请求时不递增版本、不合并、不发布。 |

## 五、验收清单

- [x] **合成读取**　`direct_test`、`product_test` 和 `reader_test` 使用合成轨迹覆盖有效用量、重试展开、组归属、总量/引用核对、限制、损坏密文、错误身份、取消与 `unknown` 映射；不启动 IDE 或外部程序。
- [x] **产品入库**　`report` 测试用合成 `direct.pb` 验证默认来源配置下开启后的 1 请求/117 token、独立来源统计、组与响应证据落库；第二轮不改写已采信用量和来源指纹。
- [x] **冲突保护**　历史测试覆盖同组明细增长、明细删减拒绝、汇/明细层级切换拒绝、同 ID 异桶事务回滚、本轮候选组证据或响应事实不一致时整会话拒绝且不按路径排序获胜；报告测试覆盖轮后组证据冲突提示并保留旧用量。
- [x] **授权与发现**　设置测试覆盖缺项默认关闭、手工开启、重置保留总开关；发现测试覆盖关闭时零探测、开启后才解析根。隐私与法律测试中的修订 11 断言仍通过或在最终门禁中复核。
- [x] **原生窗口（本来源）**　`ui-antigravity-ide` 已通过：来源存在合成 `.pb` 时默认关闭不产生历史；开启后直接读取 1 个请求、117 token，应用筛选与 CLI 分列；关闭来源并重启后 1 个请求仍在汇总且开关保持关闭，真实数据指纹未变。旧修订 1–10 拦截与修订 11 重新同意沿用现有隐私场景。
- [x] **受控真实样本（经授权）**　在同一批 5 份会话上完成的直读结果写入[直读研究](../../research/2026-12-24-antigravity-ide-direct-read.md)：6,142 步、1,662 条生成记录、1,672 个组、1,789 个唯一响应，主模型/摘要/浏览器 1,649/139/1，四桶 `(29,737,388, 1,301,061, 165,560,351, 0)`、合计 196,598,800。这些是一次样本结果，不是解析常量，也不要求变化后的本机数据相等。

### 本地复验入口

以下命令在最终核对时执行。普通、验收、竞态和竞态验收四轮都须通过；原生场景只使用受控合成数据。

```powershell
$env:CGO_ENABLED = '0'
$env:GOFLAGS = '-tags=mygo_nowebview'
python -B scripts/run_go_tests.py ./internal/core/source/antigravityide ./internal/core/report ./internal/core/history ./internal/ui/views ./internal/e2e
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

旧版路径和格式的验证记录见[直读研究](../../research/2026-12-24-antigravity-ide-direct-read.md)。
