# ZCode 原生用量接入实施计划

**状态：已在独立分支实现、修复真实大库采集并完成本机只读对账。现纳入 `dev/zcode-codebuddy` 同版整合，待审查。** Windows 桌面端的设置、汇总和请求明细接入 ZCode。设计依据为 CC Switch v4.0.51、ZCode 请求表的写入源码和 TokenScope 当前 Go 实现。[前置研究与合成实验](../../research/2026-12-09-cc-switch-zcode-usage.md)

## 1. 首版的范围

采用 ZCode 自己的 `model_usage` 请求账本。默认发现 `~/.zcode/cli/db/db.sqlite`，同机桌面端、CLI 和子代理写入同一账本时共用一个来源。现有价格表按请求估算，汇总复用按日、模型、项目和应用的查询。CCS 的手动导入继续服务于 Claude Code 历史补充。[统计口径](../../stats-semantics.md)

首版选择请求账本有一个已知代价。仓库的旧版脱敏样本中有两个会话只有消息 token，合计约 9,600 万原始输入。首版在来源说明中披露「仅统计请求账本，早期会话可能缺失」。旧消息回补另行设计，需要证明消息与多次尝试的关系，并验证后续出现账本时如何消除重叠。扫描消息正文来估数、按会话合加两种总量都会影响历史可信度。[旧版覆盖核验 §5](../../research/2026-10-11-zcode-session-storage.md)

## 2. 请求进入历史库的条件

| 项目 | 首版规则 |
| --- | --- |
| 粒度和身份 | `app=zcode`，强别名 `(zcode, zcode-usage, model_usage.id)`。ID 取原值，空白或无效 ID 计坏行。不同 ID 各自计数，包括同毫秒、同模型、同四桶的尝试。会话、消息、轮次、路径和模型名均不参与该身份。 |
| 状态 | `completed`、`error`、`cancelled` 且四桶有正值时纳入。`running` 留给下一轮，终态全零计入跳过数。缺失或未识别的状态计坏行。CCS 为错误日志保留的零用量错误会让两边的请求数不同。主调用、标题、压缩、子代理使用同一规则。 |
| 四桶 | 普通输入 = `input_tokens − cache_read_input_tokens − cache_creation_input_tokens`。输出取 `output_tokens`，缓存读、写各取原列，写入分档未知。读取 SQLite 整数原值，先检查非负和减法边界，再调用 `ValidateBuckets`。NULL、非整数、缓存和超出输入、合计溢出均计坏行。推理量已含在输出。 |
| 时间与模型 | `started_at` 使用 Unix 毫秒，验证为正且可表示为项目的 UTC 时间，原样保留毫秒。使用行级原始 `model_id`，空模型转 `unknown` 并计为未知价格。扩展现有 `IsUnknownModel` 的应用范围，测试显式存在名为 `unknown` 的价格时也不会误计价。 |
| 会话与项目 | 保存 `session_id`。在可验证为普通表且 `session.id` 唯一时，用它左连接 `session.directory`。缺少目录表、列、匹配行或可用绝对路径，仍保留请求，项目记未知。目录只证明采集时的会话归属，`session_initial_cwd`、`event_cwd` 留空。已归属的历史请求不因会话迁移而改挂，新请求可使用新目录；同一来源后续可补齐未知项目。 |

最小 SQL 投影为 `m.id, m.session_id, m.model_id, m.started_at, m.status, m.input_tokens, m.output_tokens, m.cache_read_input_tokens, m.cache_creation_input_tokens`，有项目表时再取 `s.directory`。只准备固定 SQL，验证必需表列和普通表身份。缺少 `model_usage` 显示「此库没有请求账本」，已有表缺必需列或查询失败显示结构异常。完整表内的单条畸形记录可跳过，表级错误丢弃这一库尚未提交的整批。错误消息、原始 JSON、`message`、`part`、`turn_usage`、任务索引均不在查询清单中。

## 3. 发现、冻结与采集

1. **精确到文件。** 给 `discovery` 的候选增加文件类型，保留现有目录候选的判断。ZCode 默认库和显式绝对路径可以并存。启动时捕获 `ZCODE_SESSION_DB_PATH`，未设置时采用兼容名 `ZCODE_SESSION_DB`。两者不同时说明采用哪一个。空值、相对路径、目录或非法目标给出诊断，绝不拼接当前目录。沿用已有手动来源配置时，将 ZCode 手动目录解释为含有 `cli/db/db.sqlite` 的配置根，文件覆盖保留精确文件名。设备路径、重解析点、多硬链接及指向 TokenScope 自身数据或其他已认领来源的冲突依现有保护检查处理。两个文件位于同一父目录不自动冲突。总开关关闭时跳过用量文件读取。[候选发现](../../../internal/core/source/discovery/discovery.go) · [冲突认领与采集](../../../internal/core/report/collect.go)
2. **在后台读取同一份受保护视图。** `sqliteengine.WithProtectedSnapshot` 持有只读句柄，保护主库和 WAL，检查热回滚日志。SQLite 从虚拟只读路径按需读主库页，WAL 顺序校验所有当前代完整帧，只将已提交的页位置覆盖到视图，不复制整库、不读取源 SHM。始终用同一份视图查询结构和用量，响应取消，及时释放句柄。只暂存上述投影。Windows 持续有人持写句柄时显示「来源占用，稍后补采」，下一正常采集周期或手动刷新再试。其他来源照常完成。普通 SQLite 只读连接可能触碰 SHM，直接拷贝主库会遗漏已提交的 WAL，均不作为忙库降级路径。[按页快照](../../../internal/core/sqliteengine/paged_snapshot.go) · [Windows 共享模式](../../../internal/core/sqliteengine/capture_windows.go)
3. **两层缓存都检查。** 新建查询或正常采集，在已选且有可读候选的 ZCode 来源上进入快照检查，避免 `recentCollection` 先行返回。文件缓存比较规范文件标识、用量投影摘要及 ZCode 私有解析修订。每次从受保护视图复核请求标识、时间、模型、项目、四桶和诊断计数，避免用修改时间或文件大小漏掉更正，命中时跳过重复历史写入。强制重扫绕过命中。看到 `running` 时允许提交同一快照中的合法终态，但本轮不登记可复用的成功指纹，并使旧指纹失效。忙库、热日志、损坏、超限、取消都不能以空结果覆盖上次成功。旧查询的后续分页继续用原来的冻结历史。[整轮缓存](../../../internal/core/report/report.go) · [文件登记](../../../internal/core/history/source_files.go)
4. **资源预算约束实际暂存请求。** 串行处理候选库，数据库与 WAL 不设整文件体积上限。校验 WAL 使用固定大小读缓冲，索引只保留页号和帧位置，大小随 WAL 中被修改的页数增长。主库不全量读取无关表。保留每库和整轮的待写请求数量与字节预算，超出时整库暂缓并报告限额。摘要命中仍要复核请求投影，持续持锁时仍是释放后补采。

## 4. 同一请求更新与副本冲突

现有通用 `classifyRow` 在来源等级、时间相同的情况下偏向较大的 token 总量。ZCode 对同一行用 upsert 更新，合法的向下更正会被这个规则拒绝。计划给 ZCode 一条独立裁决路径，其他应用继续按各自的规则入账。[现有比较逻辑](../../../internal/core/history/event.go) · [事务写入入口](../../../internal/core/history/event_correction.go)

| 情况 | 事务内的动作 |
| --- | --- |
| 新 ID | 插入一条 `usage_events`，登记强别名和来源证据。ZCode 的来源键由规范库文件标识与原始请求 ID 做有边界的编码，排除行号、返回顺序和四桶内容。该键同时标识首个采信来源。 |
| 同一来源重读该 ID | 字段一致时幂等。同一会话的合法正终值有变化时更新原行，允许四桶增减，保持 `usage_events.id`。同 ID 会话身份矛盾计冲突。只有 `running`、全零、坏行或行消失时保留已采的正终值。 |
| 不同来源读到同一 ID | 核对会话、请求时间、原始模型及四桶。相同只追加独立来源证据；不同保留已采信来源并报告冲突。首次同轮碰到多个副本时，按显式环境库、默认库、手动根的顺序选来源，同级按规范路径排序。批内去重须保留各库证据。 |
| 原来源消失或改路径 | 相同内容的新副本可以补证，新的 ID 继续入账。仅有另一份彼此矛盾的副本时保留已知历史并披露，避免旧备份反向改写已确认的请求。 |

沿用 `usage_events`、`event_aliases`、`event_origins`、`source_files`，首版设计无需新建历史表。把稳定的首个来源键保存在 `usage_events.event_key`，其他副本只添 origin。先归并同一请求的各来源，再在现有采集写锁和事务内写事件、别名、证据及各库成功指纹。事务失败全部回滚，实际事实变化才推进对外可见的历史版本；冲突来源保留可见诊断，避免缓存命中后静默消失。已存在的列、唯一约束和读事务机制均可复用。[历史表结构](../../../internal/core/history/sql/schema.sql) · [批内写入准备](../../../internal/core/report/native.go)

## 5. 分步实施与验证

按表顺序推进，每步先添加能复现该行为的失败用例，再接入生产代码。测试使用合成库和隔离历史目录。

| 步骤 | 主要改动 | 可以进入下一步的条件 |
| --- | --- | --- |
| 1. 固定统计与隔离契约 | 更新 `docs/stats-semantics.md`，在 `testdata/fixtures/zcode/` 放最小建库 SQL，在 `internal/core/source/zcode/` 增加适配器测试。为 `discovery` 的生产和验收上下文、`internal/core/acceptance/preflight.go`、`scripts/run_go_tests.py`、`scripts/prepare-native-acceptance.ps1` 加精确来源保护。 | 默认、两个环境名、自定义文件名、同库别名、冲突、缺库及相对路径都有断言。宿主环境覆盖不进入验收，允许范围之外零打开。 |
| 2. 实现原生读取 | 在新适配器接入受保护快照、固定字段投影和校验，复用项目路径归一与 `model.UsageEvent.ValidateBuckets`。 | 合成库结果符合下表。覆盖仅 WAL 有提交、未提交帧、checkpoint、持写句柄与释放、热日志、结构漂移、预算和取消。对无写者夹具比对来源文件清单、内容和修改时间，确认没有新 SHM 或 journal。 |
| 3. 接入历史与缓存 | 修改 `model/model.go`（位于 `internal/core/`）、`dedupe/dedupe.go`、`report/native.go`、`report/collect.go`、`report/report.go`、`history/event_correction.go`。为 ZCode 新增来源键与同来源更新逻辑。 | 重启、热扫、强制重扫、反转候选顺序、并发启动采集均不双计；向下更正、不同副本冲突、事务故障注入和旧查询分页都符合 §4。 |
| 4. 上线第六个来源 | 在 `internal/core/settings/`、`internal/app/controller/settings.go`、`internal/core/report/source_status.go`、`internal/ui/views/` 及双语目录注册 `zcode`。新增设置开关和应用筛选，复用现有来源详情，区分库路径、缺账本、读取占用、超限和部分数据。更新 `DESIGN.md`、README、`CLAUDE.md`，登记合法可分发的图标资源与构建输入。 | 共同同意修订从 7 升为 8，隐私政策与用户协议同步披露新增范围。旧同意启动前零业务探测，双同意后才采。设置格式 4→5，为新 `[sources.zcode]` 提供默认启用与旧格式迁移规则，验证显式关闭跨重启有效、其他来源设置与历史保留。 |
| 5. 整体验收 | 补 `internal/core/integration_test/`、`internal/e2e/` 和 `internal/ui/views/interaction-contracts.tsv`，更新 `scripts/fixtures/settings_migrations.json`。确认新版本的来源数、共同同意修订和设置格式与同期其他功能使用同一基线。 | 验收涵盖首次与升级、关闭再打开来源、只选 ZCode 与全部来源、价格已知/未知、来源只读和旧历史保留。最小窗口检查「全部＋六应用」的键盘、读屏名和中英文布局。正式实施为新功能，按当时基线做一次 minor 版本递增。 |

### 可复算的验收样例

| 合成输入 | 应观察到的结果 |
| --- | --- |
| A 总输入 1,000、缓存读 300、缓存写 200、输出 100，含推理 40 | 1 请求，普通输入 500、输出 100、读 300、写 200，总计 1,100。 |
| 加入 B（不同 ID，同毫秒同模型同用量，尚在运行）、C（错误，输入 40、输出 3），另有全零错误和全零取消 | 首轮 2 请求 / 1,143 token。B 只在 WAL 中原位改成完成后，常规新查询得 3 / 2,243，重扫仍相同。 |
| 同一来源把 A 总输入从 1,000 修正为 950 | A 的历史行 ID 稳定，新增输入从 500 变为 450，总计从 1,100 变为 1,050。三请求合计 2,193。另一副本仍报 1,100 时展示冲突，总量保持 2,193。 |
| 同一会话切换模型，另含无项目目录、缓存之和大于输入、跨本地午夜的毫秒时间 | 两个模型分别计数，无项目行照常计入，坏行无贡献且可见。跨日归属取冻结统计时区，改时区不会改写历史。 |
| 只有旧 `message` 的库，或采集后来源丢失、停用、取消、写历史失败 | 旧库显示覆盖边界，已有历史可查。失败不登记新成功指纹，下一成功轮只补缺失事实。 |

### 执行入口

先运行定向用例，逐步扩至集成、界面和验收。目录 `internal/core/source/zcode` 由步骤 1 创建。

```powershell
python -B scripts/run_go_tests.py ./internal/core/source/zcode ./internal/core/source/discovery ./internal/core/sqliteengine
python -B scripts/run_go_tests.py ./internal/core/history ./internal/core/report ./internal/core/integration_test
python -B scripts/run_go_tests.py ./internal/core/settings ./internal/app/privacy ./internal/ui/views
go tool mygo i18n check
python -B scripts/build_inputs.py --check
```

收口按仓库现行 Go 门禁跑普通、acceptance、race 及两者组合。再按隔离构建脚本登记验收二进制，运行含 ZCode 的原生来源与隐私场景，回填运行证据及 Windows 持写、大库测试结果。涉及生成的翻译入口或 sqlc 查询时，使用项目生成器。[构建与验收命令](../../../CLAUDE.md) · [设置升级规则](../../../scripts/fixtures/settings_migrations.json)

## 6. Windows 本地证据

合成主库保留字节和修改时间，仅更新已提交的 WAL 文件后，新查询的用量随之更新。模拟持续持写时显示占用，使用既有历史。写句柄释放后成功增采，停用仍可查历史，重新开启后补采。读取前后比对数据库文件清单、哈希与修改时间，未新增 SHM。跨副本冲突保留先前采信的事实，同一来源下调从 2,243 变为 2,193 token，已打开的查询仍保留此前快照。[整链用例](../../../internal/core/report/zcode_wal_test.go) · [请求更正用例](../../../internal/core/report/zcode_collection_test.go)

以下是**修复前整库快照实现**的合成量测，用于保留设计变更前的基线。热扫只复核原始字节摘要。保护时间覆盖持有只读保护句柄的阶段，进程峰值工作集包含夹具建库。

| 库大小与有效请求数 | 冷扫 / 保护时间 | 热扫 / 实读字节 | 峰值工作集 |
| --- | --- | --- | --- |
| 24,576 B / 2 条 | 2.54 ms / ≤0.99 ms | 1.00 ms / 24,576 B | 11.6 MiB |
| 34,340,864 B / 10,002 条，含 32 MiB 无关正文 | 113.55 ms / ≤35.56 ms | 57.77 ms / 34,340,864 B | 111.6 MiB |

修复前，大库的捕获缓冲峰值是 68,681,728 B。真实对账发现本机 ZCode 3.17.2 的主库为 404,271,104 B，初版因 256 MiB 整库上限拒绝了全部请求。修复后，同一输入摘要前缀 `6171b4e242f7` 的真实库用正式采集函数成功读取，3,295 条有效请求逐条与独立核算一致，坏行 0，四桶依次为 37,424,240、1,686,882、1,580,295,168、0，共 1,619,406,290 token。与本机 CC Switch 4.0.48 的 17 组日期与模型汇总也一致。CCS 的 3,322 条多出 27 条零用量失败请求。真实源库及侧车前后指纹一致。

合成回归使用超过旧上限的 275,562,496 B 库，修复前被拒、修复后读出预期的 2 条请求。含 32 MiB 无关正文的用例核对物理读取量低于文件大小四分之一。另验证 WAL 提交边界、校验和、分页读取、同体积同修改时间更正、取消与句柄回收。[大库回归](../../../internal/core/source/zcode/large_windows_test.go) · [读取量与 WAL 用例](../../../internal/core/source/zcode/adapter_windows_test.go)

首次本地受控构建运行了 `privacy-revision7-consent`、`ui-source-paths` 和 `ui-system`，三项通过。分别验证修订 7 停在同意门禁、重启不双计、ZCode 四桶与应用筛选、来源停用跨重启和实际库路径、最小窗口控件及中英文切换。驱动报告三项保护范围的指纹均未变。这些证据来自本地工作树构建。正式安装、旧包升级矩阵及合并后远端检查等待整合分支。
