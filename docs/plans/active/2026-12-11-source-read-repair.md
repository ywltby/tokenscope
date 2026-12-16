# ZCode 与 CodeBuddy CLI 数据读取复核修复方案

**状态　五项已修复并通过本地验收。** 分支 `dev/zcode-codebuddy`，代码基线 `e54390c`，修复提交 `62000ad`，同一 `0.13.0` 开发批次。证据使用隔离合成数据。上一轮九个定向反例及其通过记录已归档，作为本轮回归清单。[上一轮验证记录](../archive/partial/2026-12-11-source-review-fixes.md)

| 优先级 | 工作项 | 基线上的错误 | 修复验收 |
| --- | --- | --- | --- |
| P1 | 1. ZCode 双回滚 WAL | SQLite 能读主库，适配器报 `invalid WAL` | 2 次请求、1,143 token，逐条与 SQLite 一致 |
| P1 | 2. ZCode 未生效的回滚日志 | 写者已退出，首字节为零的日志仍被报为占用 | PERSIST、DELETE 两种模式都读出 2 次、1,143 token，热日志仍延后 |
| P1 | 3. CodeBuddy CLI 旧库换根 | 五份观察冷扫为 7 入、3 出，旧库升级分轮后为 5 入、5 出 | 同轮、分轮、重启均为 1 次、7 入、3 出、0.000013 USD |
| P2 | 4. ZCode 恢复通知 | 诊断已恢复，用量没变，汇总或设置仍显示占用 | 定时采集和手动刷新都能更新两个页面，后台恢复时原分页可继续 |
| P2 | 5. ZCode 空会话对账 | 正式采集接受的记录被 `--verify-manifest` 判为非法输入 | 同一历史库和含 `session_id: null` 的清单核对成功，错误会话仍可检出 |

## 实施顺序

1. 用 `git worktree list` 找到已检出 `dev/zcode-codebuddy` 的工作树，在其中用 `git merge-base --is-ancestor e54390c HEAD` 确认基线。先为每项写能在 `e54390c` 上失败的定向用例。记录错误值、预期值及夹具生成条件。用仓库隔离测试入口，显式注入来源、历史、设置、价格和临时目录。测试文件由 `testutil.RecycledTempDir` 或仓库已有的隔离驱动管理。[项目约定](../../../CLAUDE.md)
2. 工作项 1、2 共用 Windows 快照与 SQLite 夹具，按顺序交付。工作项 3 可独立实施。工作项 4 可用“同一账本持写、释放”的既有行为独立开发，合入 1、2 后再走一次无新用量的界面恢复。工作项 5 只依赖现有 ZCode 历史写入。
3. 每项从生产入口重放原反例，记录首次通过的提交及结果。最后一起复跑本文末尾的九项回归和完整门禁，再回填总账与统计口径。

## 1. ZCode 在本代 WAL 没有提交时读取可信主库

**复现。** 用 `ledger.sql` 建立已提交账本，启用 `journal_mode=WAL`、`wal_autocheckpoint=0`，执行 `wal_checkpoint(TRUNCATE)`。设小页缓存（例如 `cache_size=8`）和 `cache_spill=ON`。在两个独立事务中修改请求并向 `message` 写入不同的合成内容，先约 1 MB，后约 100 KB，各自 `ROLLBACK`。保留 WAL（例如 `DBCONFIG_NO_CKPT_ON_CLOSE`），分别制作用于适配器和原生 SQLite 的主库、WAL 副本。审查样本有 22 个连续、校验有效且提交页数为零的本代帧，下一完整帧同盐但滚动校验不符。原生只读返回 A、C 两条，共 1,143 token。`pageView.indexWAL` 此时 `r.frames == nil`，直接返回 `ErrInvalidWAL`。[合成账本](../../../testdata/fixtures/zcode/ledger.sql) · [分页读取](../../../internal/core/sqliteengine/paged_snapshot.go)

**改动。** 在 `indexWAL` 将“已验证过本代完整帧”与“有已提交页映射”分开记录。主库先通过 `newPageView` 的格式和长度检查。只在帧校验成功且提交页数非零时合并 `pending`、更新逻辑库长。其余边界按下表处理。需要细分校验和错误时由 `validateWALFrame` 返回可识别的错误，保留 `errors.Is(err, ErrInvalidWAL)` 兼容性。整库捕获的 `replaySnapshotWAL` 继续使用自己的错误策略。[WAL 校验与整库回放](../../../internal/core/sqliteengine/wal.go) · [SQLite WAL 格式](https://sqlite.org/fileformat2.html#walformat) · [SQLite WAL 恢复实现](https://sqlite.org/src/file/src/wal.c)

| 受保护句柄上的输入 | 分页视图应返回的结果 |
| --- | --- |
| 主库头或长度非法，或完整 WAL 头的 magic、版本、页大小、校验和非法 | 返回对应格式错误，采集层保留历史并记录本次失败 |
| WAL 不存在、头部不足 32 字节，或有效头后没有完整帧 | 使用已校验主库 |
| 首个本代完整帧即损坏，包括首个声称提交的帧校验失败 | 保持 `ErrInvalidWAL`。继续覆盖 `TestPagedSnapshotRefusesCorruptionAndCancellation` |
| 已有有效未提交前缀，本代没有可信提交，下一同盐帧校验和失败 | 停在该帧，丢弃全部 `pending`，保留主库页和主库长度。无提交时页号零等其他结构错误沿用拒读 |
| 已有可信提交，再遇失效帧 | 返回最后可信提交的页映射与库长，丢弃其后的全部 `pending` |
| 遇盐变化、文件结尾或按已知文件长度可判定的不完整尾帧 | 停止扫描，返回最后可信提交，没有提交时返回主库 |
| 已知应完整的读取却短读、底层 I/O 报错或上下文取消 | 将相应错误向上传递，丢弃本次读取结果 |

**验收。** 在分页单测中以大小端两种 WAL 构造“有效未提交前缀、同盐坏尾、之后另有貌似有效的提交”，检查逻辑库长和每页内容，除现有 VFS 对第一页读写格式标志的转换外，视图应等于已提交的主库。未提交的第一页内容不可见。另测已有提交、坏首帧、盐变化、截短和真实读错。Windows 适配器测试用 SQLite 自己制造双回滚，先断言夹具确实有上述帧序列，再逐条比较 ID 和四桶。A 的普通输入、输出、缓存写、缓存读依次为 500、100、200、300，C 为 40、3、0、0。22 是一次实测帧数，跨 SQLite 版本以帧结构为验收条件。保留此前已提交前缀的 3 次、2,244 token，以及超过 256 MiB 的主库按页读取和读取量预算。[分页单测](../../../internal/core/sqliteengine/paged_snapshot_test.go) · [适配器与资源预算测试](../../../internal/core/source/zcode/adapter_windows_test.go) · [大库测试](../../../internal/core/source/zcode/large_windows_test.go)

## 2. ZCode 识别尚未生效的回滚日志

**复现。** 分别用 PERSIST 和 DELETE 模式建好同一账本。在隔离子进程中开启事务，只修改 A 的一页，在提交和脏页刷入主库之前直接退出进程，等待所有写句柄释放。保留现场的 `db.sqlite` 与 `db.sqlite-journal`。实测日志长 4,616 B，前 12 字节为零，后面仍有头部元数据。原生 SQLite 只读得到旧的 A、C 两条，共 1,143 token。`inactiveSnapshotJournal` 比较可读的前 28 字节是否全零，返回 `ErrHotJournal`，界面因而显示占用。[Windows 侧车读取](../../../internal/core/sqliteengine/capture_windows.go)

**改动。** 在 `withFrozenSnapshotFiles` 的内部调用边界传入明确的回滚日志判定策略。`withProtectedPages` 只在已成功锁定祖先、主库和相应侧车并通过现有规范路径及链接检查时，采用 SQLite `hasHotJournal` 的首字节判据。缺失或零长的日志沿用当前路径。非空日志从当前句柄可靠读取一个字节，零表示未生效，可继续读主库，非零按可能需要恢复处理。保留活写者的共享冲突、读取/关闭失败和统计。首次探测与“首次无 journal 且无 WAL”后的复查用同一策略，持有取得的句柄直到读取完成。通用 `CaptureReadOnly`、其他整库捕获和版本探测仍用现有严格头部检查。产品只读路径从不执行回滚或 checkpoint。[SQLite 回滚日志判定条件](https://sqlite.org/lockingv3.html#hot_journal) · [SQLite pager 的 hasHotJournal](https://sqlite.org/src/file/src/pager.c) · [通用捕获契约](../../../internal/core/sqliteengine/capture_windows_test.go)

**验收。** 两种未生效日志都恢复 2 次、1,143 token。另做小缓存溢写后中断的正例，先确认非零热日志头、写者已退出、主库确需恢复，再断言分页读取延后。分别持有主库、WAL、journal 写句柄，验证同一轮仍报告占用，释放后下次普通查询补采。重复正常关闭的 PERSIST、`journal_size_limit=13` 和通用捕获拒绝 13/28 字节部分清零伪头的既有测试。对工作项 1、2 的每个适配器样本，均在读取前后核对文件清单、长度、mtime、SHA-256 以及未新增 `-shm`。原生对照在**独立合成副本**上用 `mode=ro` 读，核对 `integrity_check`、请求 ID 与四桶，允许 SQLite 在对照目录建立自己的 WAL 索引。`immutable=1` 会改变 WAL 可见性，不能承担这项对照。[Windows 适配器夹具与对照入口](../../../internal/core/source/zcode/adapter_windows_test.go)

## 3. CodeBuddy CLI 在旧库换根后按可核实的来源裁决

**复现。** 生成五个带换行的单步 JSONL，固定 `sessionId`、`messageId`、`stepSeq`、毫秒时间、原始模型及项目，缓存两桶为零。使用同一隔离父目录下的 `a/projects/p`、`m/projects/p`、`n/projects/p`、`y/projects/p`、`z/projects/p` 放置同名文件。用 `NativeSourceKey()` 验证完整键的字节序为 `a < m < n < y < z`。五份文件的总量都是 10。

| 来源 | a | z | m | n | y |
| --- | --- | --- | --- | --- | --- |
| 普通输入 / 输出 | 2 / 8 | 7 / 3 | 4 / 6 | 7 / 3 | 5 / 5 |

1. 从空历史用 `7cd23a3` 按 `a → z → m` 三轮采集，最后留下 4/6。检查同一事实的 ID、锚定 `event_key`、步骤别名以及 `a、z、m` 三条 `native_file` 来源。把这个历史库保留作升级输入。自动回归可用现有历史夹具构造相同持久状态，同时保留一次真实旧写入路径的对照。
2. 换到只含新根的配置，旧文件不可见。用 `e54390c` 先读 `n`，再重启读 `y`。`n` 的完整计量能够重算已登记的 `z` 键，更新逻辑却只保存 `n`。随后的 `y` 赢过 `n`，计为 1 次、5/5、0.000015 USD。在独立空库一次读取五份文件得到 1 次、7/3、0.000013 USD。合成单价为每百万输入 1 USD、输出 2 USD。[历史写入](../../../internal/core/history/event_correction.go) · [历史来源裁决](../../../internal/core/history/codebuddy_winner.go)

**改动。**

1. **让同轮候选进入事务。** `dedupe.Events` 当前只把 CodeBuddy 按时间、总量、来源键选中的一条观察留在 `Result.Events`。在 CodeBuddy 同一强身份的组内保留所有不同原生观察所需的字段，沿用既有代表和 `Dropped` 计数。由 `buildNativeBatchWithModels` 把同组候选随同一条事件写入传给历史层。保留每个候选的时间、模型、会话/记录、四桶、项目/cwd 和实际原生键，仅合并完全相同的重放。在事务内每个身份选择一次、写一次事实，失选观察仍可登记来源。这样同轮的 `n` 能用来核实历史 `z`，也不会因先插入临时赢家使请求数、更新数或新库的首个锚键随遍历顺序变化。`codebuddy-step` 和 `codebuddy-record` 继续各用其原有身份。[批内去重](../../../internal/core/dedupe/dedupe.go) · [原生写入投影](../../../internal/core/report/native.go)
2. **对保存的计量和每个传入计量做同一种核实。** 先按时间、四桶精确总量选大。平手时，用每个候选的 UTC 时间、原始模型、会话、记录 ID 和每一桶，结合来源键中的原始路径、行号，按 `codeBuddyOriginMatches` 重算 `NativeSourceKey`。每种计量各取能证明它的最大键，包括本轮实际观察的键、属于该事实且匹配的锚键/已存赢家元数据，以及该事实的原生来源记录。缓存键只给出下界，即使它匹配也须检查有无更大的匹配键。复用 `ListCodeBuddyOriginKeysBefore` 按事件 ID、应用和来源类型降序每页取 64 条，一页内对相关候选核实。所有候选已有下界且余下键均不可能超过各自下界时才提前结束。无元数据或已存元数据失配时同样可从来源恢复。范围只涉及当前事实。[来源键字段](../../../internal/core/model/fingerprint.go) · [分页查询](../../../internal/core/history/sql/queries.sql)
3. **裁决并原位写回。** 同时间、同总量的不同计量按各自已核实的最大键比较。若不能核实旧行的来源，同时间、同总量且四桶不同的候选不得覆盖旧行。时间更晚或同时间总量更大的观察仍可更正旧行，写入前也要核实胜出计量的最大键。把选中的计量及其最大键一并交给写入层，覆盖 `Update`、`Unchanged` 的键升格，以及旧计量胜出但元数据下界落后的路径。元数据仅在赢家与锚键不同时保存。使用原 `usage_events.id` 和 `event_key`，保全已有别名与来源。单条 `DB.ClassifyWrite` 在同一快照、相同证据上走同一比较函数，并保持只读。事实、键、来源、别名和成功文件登记属于同一个事务。只校正赢家元数据且没有新增来源时不推进用量代际，新来源沿用原有代际和来源计数规则。[分类入口](../../../internal/core/history/event.go) · [写入事务](../../../internal/core/history/event_correction.go)
4. **区分计量与目录证据。** 来源指纹未编码项目或 cwd。如果本轮实际读到了最终胜出键，采用该观察的目录字段，包括同键、同计量、仅目录变化的重放。若较低键副本只证明更高的历史键与其计量相同，按证据更新计量排名，保留原行已知的目录，无法核实的字段维持未知。首次插入沿用冷扫赢家的目录。用不同的合成 cwd 分别测试“胜出键重读更新项目”和“低键同桶副本不能替旧赢家改项目”。
5. **让已运行过错误版本的库也能恢复。** 将 CodeBuddy 私有的 `ParseRevision` 从 `codebuddy-v2` 递增到 `codebuddy-v3`，经 `collect.go` 的 `ContextRevision` 使可用根在升级后的首次普通采集重新解析。只在该文件本轮稳定、写入成功后登记新修订。即使 `n、y` 在 v2 已有成功指纹，v3 也会重新得到 `n` 的完整计量来核实 `z`。旧根和所有能提供缺失计量的副本都消失时，单凭来源摘要无法还原四桶，保留现存事实。沿用现有历史表、全局解析修订和其他应用的文件指纹。[CodeBuddy 修订](../../../internal/core/source/codebuddy/parse.go) · [文件指纹判定](../../../internal/core/report/collect.go)

**验收。**

- 在上述旧库副本上分别走 `n → y`、`y → n`、每轮重启、同轮读 `n+y`（反转文件顺序再做一次）。另取 `e54390c` 已保存较低元数据的库，以及已经错误计为 5/5 且两文件已登记 v2 指纹的库。修正版均从普通 `QueryBegin` 得到 1 次、7/3、缓存 0/0、精确 `0.000013` USD，校验分项、明细和汇总。重复采集不双计。原根不可见时也应通过。
- 在来源表中加入超过一页的高排序干扰键，把真正的 `z` 放到第二页。未匹配的计量不得提高任一方排名。加入无证据旧行、严格更高时间/总量、同载荷目录更新、新库六种分轮顺序和一次冷扫。新库按同一计量顺序给出相同四桶与费用，已有事实保持各自最初 ID 和锚键。
- 在事实写入与文件登记之间注入失败，检查事实、赢家元数据、来源、别名、修订和代际一起回滚，下一轮重试成功。更正前已打开的查询和下一页游标仍读自己的冻结结果。历史单测覆盖证明与分类，报告集成测试走真实文件、换根、重启和计价。[既有历史用例](../../../internal/core/history/codebuddy_winner_test.go) · [分轮计费用例](../../../internal/core/report/codebuddy_winner_test.go) · [端到端采集入口](../../../internal/core/integration_test/codebuddy_cli_test.go)

## 4. 将 ZCode 诊断变化送达汇总和设置

**复现。** 在隔离 `businessRuntime` 先采入有效账本，再用写句柄占住它。普通采集后等汇总和设置显示占用，再释放句柄，保持请求与用量不变。定时 `collectLoop → CollectOnly` 恢复后，审查时服务为修订 3、故障 0，两页仍为修订 2、占用。手动刷新若旧的来源状态先读完，汇总能从新查询清掉占用，设置仍旧。当前 `status.Changed` 仅通知用量代际，设置只读 `Resources.SourceSnapshot()`，单独让窗口重绘不会取得新状态。[定时采集](../../../cmd/tokenscope/runtime_background.go) · [运行时观察者](../../../cmd/tokenscope/runtime.go) · [设置视图](../../../internal/ui/views/settings.go)

**改动。**

1. 在 `pinCollectionAlone` 比较 `zcodeFaults` 的现有临界区复用 `zcodeRuntimeRevision`。仅当成功一轮覆盖 ZCode 且诊断集合或作用域真的改变时，把本轮的数据目录和新修订附在成功完成通知中。使用可空的进程内字段，随 `Status.clone` 安全复制，开始、失败、取消及无关应用轮次不带上一次的变化。用量 `Changed`、`LatestGeneration`、冻结汇总和公开状态协议继续保持原语义。状态读取零修订代表该范围没有可比较的 ZCode 采集。[采集完成位置](../../../internal/core/report/report.go) · [完成通知与锁边界](../../../internal/core/collectionstatus/status.go)
2. `businessRuntime` 对本运行时同一数据目录的新诊断修订发起一次 `Resources.ReadSourceStatus()`。这个入口已异步启动读取。观察者发起请求后立即返回，因为此时采集线程仍持有串行门，同步等待或重入采集会有死锁风险。用量真的变化时继续走 `Dashboard.NotifyUsageUpdated`。重复同一修订、未覆盖 ZCode 的应用筛选和其他数据目录不触发补读。关闭沿用运行时上下文取消和观察者注销。[共享来源状态](../../../internal/app/controller/resources.go)
3. 使用 `startResourceRead(..., again=true)` 已有的合并补读。若旧读取在途，丢弃旧结果，再读一次最新状态。若旧读取先完成，直接发起新读取。保留 `Service.SourceStatuses` 对当前启用根的过滤和 `dashboardSourceNotices` 对可比修订的选择，两页共用同一份来源结果，发现诊断与其他应用告警继续显示。[诊断读取](../../../internal/core/report/zcode_collection.go) · [汇总选择规则](../../../internal/ui/views/notices.go)

**验收。** 用真实 runtime 接线和两个 MyGo 页面渲染做断言。定时场景打开已分页的请求列表，记录 `query_id`、游标、当前行与滚动位置，释放写者后触发生产定时入口。无需用户按键，两页占用均消失，旧页可以继续翻，代际和计量不变。手动场景分别让旧状态先完成和跨过新修订延迟返回，等待异步任务安定后两页都为新修订。用可控制的通道或时钟制造顺序。另测故障出现、重复占用、其他应用/数据目录、保留发现告警、同时有新增用量、补读失败后正常重试，以及关闭时取消在途读。统计同状态重复采集的读取次数以排除刷新循环。保留通知单测，同时从原生组件节点断言提示文字、实际分页与设置状态。[已有通知测试](../../../internal/ui/views/notices_test.go) · [控制器异步测试](../../../internal/app/controller/resources_test.go) · [原生来源页面验收](../../../internal/e2e/scenarios_ui_sources.go)

## 5. 历史对账按 ZCode 请求 ID 匹配，逐字段比较会话

**复现。** 用合成账本的表结构建一个空库，只插入一条 `model_usage`，设 `id='r-null'`、`session_id=NULL`、`model_id='sample-model'`、`started_at=1700000000123`、`status='completed'`、输入 12、输出 3、缓存两桶零。由 `report.Service.QueryBegin` 采入隔离 `history.db`，核对 1 次、15 token。如下版本 1 清单在基线上退出 2。同样的记录换成非空会话并对应修改清单，退出 0。ZCode 的原生别名 `zcode-usage` 来自 `model_usage.id`，而脚本在 `load_expected` 和 `index_events` 对所有应用使用三段非空字符串身份。[生产身份](../../../internal/core/model/model.go) · [对账脚本](../../../scripts/inspect_history.py)

```json
{
  "schema_version": 1,
  "events": [{
    "app": "zcode", "record_id": "r-null", "session_id": null,
    "model_raw": "sample-model", "project_key": null,
    "session_initial_cwd": null, "event_cwd": null,
    "input_tokens": 12, "output_tokens": 3, "cache_write_tokens": 0, "cache_read_tokens": 0
  }]
}
```

**改动。** 分开定义 SQL 读取列和各应用的身份字段。期望载入、实际行索引、逐字段比较、错误定位与成功汇总共用同一业务身份函数。ZCode 键取 `(app, record_id)`，`record_id` 为合法非空文本，`session_id` 必须显式给出，允许 JSON `null` 或字符串，把它加入该应用的比较字段。SQL NULL、空串和字面 `"NULL"` 分别保留原值。其他已支持应用继续用 `(app, session_id, record_id)` 三个非空字符串。用于排序的身份分量均为字符串，混合应用和空会话清单可稳定输出。保留 schema 1 的既有汇总结构及只读事务，成功时直接复用已校验的索引计数。[现有脚本测试](../../../scripts/test_inspect_history.py)

| 输入/差异 | 预期 CLI 行为 |
| --- | --- |
| 上述清单或带非空会话的合法清单与历史一致 | 退出 0，`ok=true`，汇总 1 次、输入 12、输出 3 |
| 同一 ZCode ID，期望会话由 `null` 改为空串、`"NULL"` 或另一会话 | 退出 1，问题定位为该请求的 `session_id` 字段。不同 ID 的混合记录可任意排序 |
| 两条 ZCode 行有同一 ID、不同会话 | 实际或期望的重复记录沿用现有 `compare_events` 分类，退出 1，`duplicate_identity` |
| 缺失或额外的事实，模型、路径或任一合法 token 桶值不符 | 退出 1，列出缺失、额外或具体字段。其他应用同记录 ID、不同有效会话继续是两个身份 |
| 实际行的身份非法，或 ZCode 实际会话的类型既非 SQL NULL 也非文本 | 退出 1，定位该事实的身份或字段错误，避免把它序列化成字符串掩盖差异 |
| 期望清单中 ZCode 缺 `session_id`、会话为数字、记录 ID 缺失/空/非字符串，或 `app` 未知 | 退出 2，报告输入错误。其他应用空会话仍按现有校验拒绝 |
| 损坏的库、缺表/列、实际 token 非合法十进制 TEXT 或超出 u64 | 沿用读取失败退出 2。历史 token 继续以精确整数解析 |

**验收。** 扩展 Python 单测覆盖表中每一行，以及同一份清单含 ZCode 和其他应用、旧清单、乱序、重复和 UTF-8 管道输出。至少一组 CLI 正反例直接使用上面由 Go 正式采集产出的历史库，在同一输出上改变期望会话或单个桶，核实退出码和 JSON 的 `problems`。不要用手工插入 `usage_events` 代替这项整链验证。

手工核对时，把隔离夹具返回的历史库与清单的绝对路径分别赋给 `$caseHistory`、`$caseManifest`。在仓库根执行下列命令，对照上表检查 JSON 与退出码。

```powershell
python -B -X utf8 scripts/inspect_history.py $caseHistory --verify-manifest $caseManifest
$LASTEXITCODE
```

## 上一轮九项回归

下表是 `e54390c` 已通过的定向基线。下一次实施须在新提交上记录结果。[原始验证记录](../archive/partial/2026-12-11-source-review-fixes.md)

| 场景 | 复验断言 |
| --- | --- |
| ZCode 已提交 WAL 后还有无效旧尾 | 与 SQLite 同为 3 次、2,244 token，失效帧之后的提交不可见 |
| ZCode 正常关闭的 PERSIST 日志 | 完整清零头及截短到 13 字节均可读，2 次、1,143 token |
| CodeBuddy 直接嵌套 projects | 父子根都被发现，3 个物理文件各一次，共 6 次请求 |
| CodeBuddy 新库平手裁决 | 三份观察全部六种分轮重启顺序与冷扫均为 7/3，费用精确为 0.000013 USD |
| CodeBuddy 不完整末行 | 首查保留完整前缀，补换行后下次普通查询补采一次 |
| ZCode 同库更正、旧副本未变 | 普通刷新重新检查冲突，保留已采信的更正 |
| ZCode 查询与状态返回顺序 | 新的空运行诊断能清除旧占用，其他发现诊断仍展示 |
| CodeBuddy 相对 `CODEBUDDY_CONFIG_DIR` | 汇总和设置均说明忽略原因，默认发现按配置工作 |
| 对账应用白名单 | 合法 ZCode 清单可用，未知应用的期望清单退出 2 |

普通 JSONL 文件若大小和修改时间都未变，仍沿用强制重扫入口。工作项 3 的私有修订只处理本次升级重新核实可用 CodeBuddy 来源的需要。真实会话复读、正式安装升级、远端 CI 和发布各按其实际证据登记。

## 验证命令与交接

在目标工作树根目录运行。定向阶段用下列包级入口，包装器只接受 `./` 开头的包路径。先记录基线失败的用例名及实际值，实现后重复同一组命令。普通、验收与竞态模式各自使用隔离临时根。

```powershell
python -B scripts/run_go_tests.py ./internal/core/sqliteengine ./internal/core/source/zcode ./internal/core/report
python -B scripts/run_go_tests.py ./internal/core/source/codebuddy ./internal/core/dedupe ./internal/core/history ./internal/core/integration_test
python -B scripts/run_go_tests.py ./internal/core/collectionstatus ./internal/app/controller ./internal/ui/views ./cmd/tokenscope
python -B scripts/run_go_tests.py --acceptance ./cmd/tokenscope ./internal/e2e
python -B -X utf8 -m unittest discover -s scripts -p test_inspect_history.py
```

工作项 4 将定时和手动恢复断言接入现有 `ui-source-paths` 场景。Windows 上登记此次验收构建，用原生驱动从两个页面取证，每次运行使用独立输出目录。[原生验收约定](../../../CLAUDE.md) · [来源场景](../../../internal/e2e/scenarios_ui_sources.go)

```powershell
pwsh -NoProfile -File scripts/record-acceptance-build.ps1
$repairEvidence = Join-Path 'qa-artifacts' ('source-read-repair-' + [guid]::NewGuid().ToString('N'))
go run ./cmd/native-acceptance --scenario ui-source-paths --out $repairEvidence
```

整批实现后在 Windows 复验两组 vet、两组构建、四种 Go 测试模式和脚本契约。以下命令对应仓库现有门禁。竞态模式由包装器开启 CGO。[提交门禁定义](../../../scripts/pre_commit_checks.py)

```powershell
$env:CGO_ENABLED = '0'
$env:GOFLAGS = '-tags=mygo_nowebview'
go vet ./...
go vet -tags 'mygo_nowebview,acceptance' ./...
go build ./...
go build -tags 'mygo_nowebview,acceptance' ./...
go tool sqlc diff
go tool mygo i18n check
python -B scripts/build_inputs.py --check
python -B scripts/run_go_tests.py
python -B scripts/run_go_tests.py --acceptance
python -B scripts/run_go_tests.py --race
python -B scripts/run_go_tests.py --race --acceptance
python -B -X utf8 -m unittest discover -s scripts -p 'test_*.py'
```

## 本地实施证据

- **ZCode 快照。** 在 `e54390c` 上先跑出拒读。双回滚有 24 个有效未提交帧，随后同盐校验和失败。PERSIST 和 DELETE 子进程中断各留下 4,616 B、首字节为零的未生效日志。修复后这三个合成输入都与独立 `mode=ro` 原生 SQLite 对照一致，A 为 500/100/200/300，C 为 40/3/0/0，合计 2 次、1,143 token。文件清单、大小、mtime 和 SHA-256 不变，没有新增 SHM。已提交前缀仍为 3 次、2,244 token，正常及截短 PERSIST 仍为 2 次、1,143 token。真实热日志延后，通用捕获及版本探测仍拒绝部分清零头。主库、WAL 和 journal 持写时保持占用，释放后下一次普通查询补采。[适配器夹具](../../../internal/core/source/zcode/read_repair_windows_test.go) · [读锁回归](../../../internal/core/report/zcode_read_repair_test.go)
- **CodeBuddy CLI 换根。** 在隔离检出中以 `7cd23a3` 实际写入 `a → z → m`，旧库 SHA-256 前缀为 `e6139a76105b`，留下行 1、`a` 锚键、三个原生来源，四桶为 4/6/0/0。用 `e54390c` 重启换根 `n → y` 得到 5/5/0/0、`0.000015 USD`，`n、y` 都登记成功的 v2 指纹。修正版在该库副本只读取 `n、y`，找回 `z` 证据，保留锚键、别名、行 ID 和五个来源，恢复 7/3/0/0、`0.000013 USD` 并登记 v3。分轮重启、反序同轮、冷扫和六种新库分轮顺序一致。跨 64 条干扰证据、目录证据、文件登记失败的事务回滚与旧游标冻结均通过定向回归。实采证据见 `qa-artifacts/source-repair-old-a7e8768983/old-writer.json`。[端到端用例](../../../internal/core/integration_test/codebuddy_legacy_winner_test.go)
- **运行通知。** 基线上的真实运行时与 MyGo 组件反例都保留旧的修订 2 占用。修复后定时同量恢复更新两个页面并保留查询、行、游标，手动刷新覆盖旧读取先完成及仍在途两种顺序。重复修订、无关应用/目录不补读，原有静态诊断保留。补读失败可重试，关闭可取消在途读取。[运行时用例](../../../cmd/tokenscope/runtime_source_diagnostics_windows_test.go)
- **原生界面。** `ui-source-paths` 和 `zcode-diagnostic-recovery` 子场景通过。设置页在未按刷新时随定时采集清除占用，返回汇总后也无占用。前后均为 405 次请求，同一行在同一虚拟列表内的偏移均为 360 px，旧页能继续读后续页。受控本地构建及证据在 `qa-artifacts/source-read-repair-mxisd17d`，构建应用 SHA-256 前缀为 `10f20e4fa934`，记录为带修复变更的 `a480281` 工作树。前两次证据保留，分别定位为技术详情节点在视口外、滚轮动画期间跨帧取坐标。改为真实滚动揭示和稳定同帧测量，仍拒绝真实的列表锚点偏移。[原生场景](../../../internal/e2e/scenarios_ui_sources.go)
- **历史清单。** 在基线上正式采入 1 次、15 token 后，合法空会话清单仍退出 2。同一已生成历史库的 SHA-256 前缀 `2f25455693e8`，修正版清单版本 1 的退出码为 0，输入 12、输出 3。把会话改为空串或输入桶改为 13 分别退出 1，准确定位 `(zcode, r-null)` 的 `session_id` 和 `input_tokens`。结构化结果见 `qa-artifacts/source-repair-old-a7e8768983/manifest.json`。[正式采集后运行 CLI 的用例](../../../internal/core/integration_test/zcode_manifest_windows_test.go)

## 整体验证

- 修复提交 `62000ad` 的 Windows 完整提交门禁退出 0。普通、验收标签、竞态和验收标签竞态四组 Go 测试各有 51 个测试包通过，九项此前的定向回归均复跑。两组构建、两组 vet、SQLC、语言目录、构建输入和 460 项脚本契约通过。
- 从干净的 `62000ad` 再构建并运行 `ui-source-paths`，退出 0，两个交互契约及 ZCode 恢复子场景均通过。实窗回到汇总时仍为第 2 页同一请求行，列表内偏移前后均为 360 px，且能继续读后续页。前后同为 405 次请求。受控构建 SHA-256 前缀 `fc79c437b525`，原生证据在 `qa-artifacts/source-read-repair-62000ad-mxitle83`。驱动核对的真实数据目录指纹未变。

统计口径同步到 §2.5–2.6，历史表结构、全局解析修订及候选版本不变。真实会话复读、正式安装升级与远端检查不作为本轮本地通过项。[统计语义](../../stats-semantics.md) · [计划总账](../README.md)
