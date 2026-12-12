# 用量采集、历史纠正与原生界面修复计划

> **执行说明**　待确认。确认后按 @executing-plans 逐项实施，先记录失败用例，再提交修复和验证结果。本文只登记方案，审查时的观察值不能作为修复后的通过记录。

**目标**　修复 12 项审查发现，让相同来源在增量读取、重启、强制重扫和新库冷扫后给出一致的请求、四桶、项目和费用。让汇总、明细、设置与实际入库状态能够互相核对。

**架构**　适配器判断来源语义，历史层按证据裁决冲突并在事务内写入。采集服务协调刷新与诊断，查询层提供费用和互斥四桶，界面只转换展示口径。Windows 标题栏与客户区绘制分开验收。

**技术栈**　Go、SQLite / sqlc、MyGo Native UI、Windows DWM、Python 隔离测试入口。依据[项目约定](../../../CLAUDE.md)、[统计口径](../../stats-semantics.md)、[界面设计](../../../DESIGN.md)和[上轮验收](2026-12-11-source-read-followup.md)。

---

## 交付顺序与基线

| 次序 | 审查编号 | 交付条件 |
|---|---|---|
| 第一阶段 · 采集与历史 | 1–4，P1 | Codex 两个反例均为 1 次、105 token。CodeBuddy CLI 还原 2 次、17 token。ZCode 保住 100 token 的独立请求，跨会话更正不再覆盖 15 token。Claude Code 同时刻平手的费用和归属收敛。 |
| 第二阶段 · 归属与刷新 | 5–7，P2 | 复制会话选定同一项目。停留在设置页可完成刷新。来源恢复后两个页面都清除旧提示。 |
| 第三阶段 · 表格与图表 | 8–10，P2 | 两张表输入一致。未知、零价、空范围可区分。图表、页脚与下钻只各处理一次对应数据。 |
| 第四阶段 · 实窗 | 11，P2 和 12，P3 | 查清浅色标题栏失败原因，处理背景接缝，复验两种主题和两种窗口尺寸。 |

- **双来源工作树**　`tokenscope-zcode-codebuddy` 的 `dev/zcode-codebuddy`，审查基线 `3812c3a`，当前开发批次 `0.13.0`。1–10 的实现和集成验证以这里为准，保留七个应用、隐私修订 8、设置格式 5。先执行 `git merge-base --is-ancestor 3812c3a HEAD`，确认返回 0。
- **界面工作树**　`tokenscope` 的 `fix/integrate-preserved-work`，基线 `054c01d` 加已有未提交改动。先用 `git status --short`、`git diff`、`git diff --cached` 列出现场。这里已有部分第 10 项修复、外框代码和独立 `ui-visual` 场景。第 8–10 项用相同样本交叉验证，第 11–12 项在此定位。保留原有暂存项和未提交工作。整合时逐项移植已验收的改动，避免用五应用旧文件覆盖七应用实现。
- **证据**　两树本地 `qa-artifacts/review-01a2680d-c053-7bcb-bcda-b709b6427f1f/` 中有上一轮探针、日志和截图。探针曾捕获重复键异常并记录，移到正式测试后必须直接断言，渲染异常应让测试失败。下文列出的合成输入可脱离本地目录重建。
- **依赖关系**　编号对应审查报告。第 2、3 项一起验证 ZCode 检查点。第 4 项先定会话内终值，第 5 项再选跨会话代表，两项完成后一起启用 Claude Code 文件重读。第 8 项独立，第 10 项先提供真实分组，第 9 项再据此判断空范围。第 11 项可提前取证，第 12 项在标题栏检查通过后补齐实窗矩阵。

## 动手前固定的规则

1. 只读来源。使用手写合成夹具和隔离历史库，禁止操作真实会话、真实历史库或价格文件。删除来源、停用、换根、重扫都不能作为删历史的依据。
2. 一次请求的总量等于普通输入、输出、缓存写、缓存命中四个互斥桶之和。表格总输入包含两类缓存。单价只作用于对应桶，金额按十进制精确比较。
3. 原生请求身份、行 ID、固定来源键、实际胜出观察和项目证据分别处理。稳定来源键不随更正改写。合并或改写历史须先核实证据，沿用现有纠错备份和事务保护。旧数据证据不足时保留原值，给出可区分的诊断。
4. 手动采集与定时采集共用串行入口。诊断变化不推进用量代际，不替换已冻结的查询或分页。打开设置页本身不能触发 CCS 导入。
5. 每个编号独立记录“基线失败 → 最小改动 → 同一输入通过 → 相邻反例通过”。先执行文末对应测试组，确认命中目标差异，再实施。按根因拆分提交，关联测试与修复同批交付，不混入已有工作区改动。

## 第一阶段　优先修正入库

### 1　Codex 额度通知与历史重放

修改 `internal/core/source/codex/codex.go`、`internal/core/report/collect.go`。旧库纠错检查 `internal/core/report/native.go`、`internal/core/history/codex_correction.go` 和 `internal/core/history/event_correction.go`。测试放在 `internal/core/source/codex/codex_test.go`、`internal/core/integration_test/port_codex_identity_test.go` 和 `internal/core/history/codex_correction_test.go`。

- [ ] 用 `codexPortStart`、`codexPortRecord`、`codexPortCount` 生成同一轮数据。原始输入 100，缓存读 20、写 10，输出 5，归一化四桶按普通输入、输出、写、读依次为 70、5、10、20。下面一行分别插在强响应与同量计数之间、无身份压缩记录与全零计数之间。跑 A 组，记录当前 2 次 / 210 和 0 次 / 0。

```json
{"type":"event_msg","timestamp":"2026-07-17T15:02:00Z","payload":{"type":"token_count","info":null,"rate_limits":{"primary":{"used_percent":12}}}}
```

- [ ] 在 `ingestCount` 消费强弱配对状态前识别纯额度通知。时间不合法仍记坏行。保留真实计数不匹配、会话重置、新 turn 和弱记录 EOF 的现有规则。`advanceMirror` 只模拟旧解析行为，不把旧镜像位置单独当成相同请求的证据。
- [ ] 仅给 Codex 的文件上下文加入本次解析修订。用原 `7|` 检查点建旧库，分别模拟漏掉压缩记录和“已有强记录 + 误写弱记录”。前者正常重读补回。后者只有在同一文件稳定、原行键和内容能精确重建、同一强响应可定位、弱行全部来源均能解释且没有独立弱请求或 CCS 证据时，才允许备份后纠正。确保旧弱别名不会吞掉之后合法的同量请求。不能证明的保留并披露，不按时间窗口或四桶相等批量合并。
- [ ] 重跑 A 组。两种插入各为 1 次 / 105。不同响应 ID、新 turn 后同量计数仍为 2 次 / 210。另测连续通知、缺失或非法 last、不同四桶、强记录后多一条无身份重复计数。最后一种保留证据边界，单凭数值不能认定重复。验证修订后第一次普通增量、第二次命中和重启不漂移。

### 2　CodeBuddy CLI 和 ZCode 的模型占位值

修改 `internal/core/source/codebuddy/parse.go`、`internal/core/source/zcode/adapter.go`、`internal/core/report/native.go`、`internal/core/report/collect.go`。测试放在 `internal/core/source/codebuddy/codebuddy_test.go`、`internal/core/source/zcode/adapter_test.go`、`internal/core/integration_test/codebuddy_cli_test.go`、`internal/core/report/zcode_native_test.go`。

- [ ] CodeBuddy CLI 同一会话、消息、步骤先写有效模型 7 入 3 出，晚 1 毫秒写相同用量且模型为 `-`，再加独立的 7 token 请求。ZCode 单独写一条模型为 `-` 的已完成请求，输入 100。跑 B 组，分别观察到只剩 7 和独立请求消失。
- [ ] 在来源构造事件时判定 `modelid.IdentityKey` 为空的候选。CodeBuddy CLI 依次选可用的 `requestModelId`、`model`，均不可用时与 ZCode 一样走 `model.UnknownModel`。有用量仍保留，价格未知。保留合法短名、含标点的真实名称和现有供应商规则，保持全局模型归一化与历史校验严格。针对同一身份有合法候选但选中记录不可写的场景，先校验再裁决，确保被拒原因不会因检查点命中而无声消失。
- [ ] 更新 `codebuddy-v3` 对应的私有修订，ZCode 与第 3 项共用一次账本修订。验证旧版本已登记成功的文件会重新参与，仍按时间、总量、稳定来源键选取整条观察，不能拼接旧模型和新费用。
- [ ] 重跑 B 组。分别得到 2 次 / 17 和 1 次 / 100。覆盖空串、缺字段、`-._`、合法备用模型、顺逆序、两轮、重启和未完成行。保留 `codebuddy_legacy_winner_test.go` 对旧修订样本的升级覆盖。

### 3　ZCode 可空会话的完整往返

修改 `internal/core/model/model.go`、`internal/core/source/zcode/adapter.go`、`internal/core/report/native.go`、`internal/core/report/zcode_collection.go`、`internal/core/history/zcode.go`。核对 `internal/core/history/query_read.go` 的展示转换。测试放在 `internal/core/report/zcode_collection_test.go` 和 `internal/core/integration_test/zcode_manifest_windows_test.go`。

- [ ] 用相同请求 ID `r` 写 `session_id=''`、输入 12、输出 3。首次入库查询 `quote(session_id)` 应为 `''`。再将来源改成 SQL NULL、输入 1、输出 3。跑 B 组，复现历史从 15 变为 4 且没有冲突。
- [ ] 从 `optionalText` 到原生写入携带会话值是否存在的信息，账本摘要编码存在位。空串应写入非空指针指向的空文本，SQL NULL 才写 nil。保留 `model_usage.id`、库路径与请求 ID 构成的所有者键。只调整 ZCode 的会话处理，不改变其他代理的空字符串规则。
- [ ] 将 `zcode-ledger-v2` 更新到下一私有修订，保留 `|history:` 代际校验。旧库 NULL 可能已丢失空串信息，不能用后来变化的 token 推断原会话。有独立证据才补齐，来源不足时记录无法还原的范围。
- [ ] 重跑 B 组。正反两个方向均应保留最先采信的 15 并报告冲突。同会话 15 → 4 仍可合法下调。用三条独立 ID 对比 SQL NULL、空串和字面 `"NULL"`，核对原库、历史表与清单。只改存在位而数值不变也必须复核。多库、重启、相同账本再次扫描均不能双计。

### 4　Claude Code 同一消息的平手裁决

修改 `internal/core/dedupe/dedupe.go`、`internal/core/report/native.go`、`internal/core/history/event.go`、`internal/core/history/event_correction.go`。新增 `internal/core/history/claude_winner.go` 和 `internal/core/integration_test/claude_winner_test.go`，补 `internal/core/dedupe/dedupe_test.go`。

- [ ] 保留所有文件，依次加入 `a.jsonl → z.jsonl → m.jsonl`。同一会话、消息 ID、时间、模型，总量均为 10。三个项目与文件名对应，输入/输出分别为 2/8、7/3、5/5。输入和输出每百万 token 价格分别为 1、2 USD。跑 C 组，先看分轮取 `C:/m`、0.000015 USD，冷扫取 `C:/z`、0.000013 USD。
- [ ] 让同批与跨轮共用一个排序规则。先比较时间，再比较四桶总量，再按来源路径和**数值行号**取大。增加同文件第 9 行与第 10 行的反例。禁止按拼接后的十进制行号字符串定序。原生规则仅在同级来源之间生效，保留 CCS 优先级语义。
- [ ] 固定 `event_key` 继续用于定位原行。参考 `internal/core/history/codebuddy_winner.go` 的元数据与证据复核方式，为 Claude Code 单独保存本次实际胜出的来源键，在 `classifyStoredRow` 写入路径核实后比较。即使四桶没变，更强的来源证据也要登记。元数据、来源、别名、文件登记和事实在同一事务中生效。
- [ ] 对旧库依次核实已有来源和本次可读观察。`internal/core/model/fingerprint.go` 的历史摘要没有目录和缓存写分档，不能据此合成缺失字段。优先用实际读到的完整候选。没有证明时保留旧值并披露分歧。在 `internal/core/report/collect.go` 为第 4、5 项准备同一个 Claude Code 私有修订，保留原有项目映射修订。
- [ ] 重跑 C 组。三文件 6 种排列、同批、分轮、重新打开、重扫与冷扫都应为 1 次、7/3、`C:/z`、0.000013 USD，项目筛选恰好 1 条。验证更新时刻更晚但总量下降仍能胜出，较旧候选不能覆盖。

### 旧库纠正检查　第一阶段跑一遍，第 5 项启用重读后复验

- [ ] 以旧行为生成隔离历史库，保存事实 ID、来源与别名、文件指纹、代际、项目、精确金额和覆盖关系。对比正常增量、再读、重启、强扫及冷扫。证据齐全的样本必须收敛。缺失、禁用、未稳定或证据矛盾的来源须保留历史，逐类写明差异和诊断。
- [ ] 在 `internal/core/history/event_correction_test.go`、`internal/core/history/codex_backup_port_test.go` 注入备份失败、事务中断和重新打开。备份失败时不得进行破坏性纠正。事务回滚后事实、来源、别名、胜出证据和指纹均不前进，下次能安全重试。旧查询继续读旧快照，新查询只看到完整结果。
- [ ] 保持 `ParseRulesRevision`、`history.ParserRevision` 与代理私有修订的职责独立。只使受影响来源的旧检查点失效。ZCode 账本仍按历史代际复核。不改动其他代理的解析证据。若需新增查询，修改 `internal/core/history/sql/queries.sql` 后执行 `go tool sqlc generate`，再执行 `go tool sqlc diff`，不手改生成文件。

## 第二阶段　归属与刷新

### 5　Claude Code 跨会话副本

修改 `internal/core/dedupe/dedupe.go`、`internal/core/history/event.go`、`internal/core/history/event_correction.go`。测试放在 `internal/core/integration_test/port_claude_copy_test.go`。

- [ ] 先加入 `z` 再加入 `a`，分别指向 `C:/z` 和 `C:/a`。两份观察的消息 ID、requestId、UUID、时间、模型、四桶和缓存写分档完全相同。跑 C 组，复现旧库强扫仍归 `z`、冷扫归 `a`。
- [ ] 先按第 4 项确定会话内终值，只有完整 `claude-copy` 证据相等才选跨会话代表。修改 `byCopy` 提前返回的分支，使单行命中、多行归并与 `earlierCopyRepresentative` 一致，选择字典序最小的会话及其配套项目。保留全部有效原生别名、CCS 关联和来源。与第 4 项共用一次文件重读。
- [ ] 正序、逆序和新库均为 `a`、`C:/a`、1 次、10 token。新增独立请求、缺 UUID、分档不同、只复制流式中间值均不得误合并。重跑 C 组并检查项目过滤、旧分页和 CCS 再导入。

### 6　设置页主动刷新和历史计数

修改 `internal/ui/views/settings_data.go`、`internal/ui/views/auxiliary.go`、`cmd/tokenscope/runtime.go`。参考 `cmd/tokenscope/runtime_background.go`、`internal/core/report/cache_stats.go`。在 `cmd/tokenscope/runtime_source_diagnostics_windows_test.go` 和 `internal/ui/views/settings_test.go` 补回归。

- [ ] 启动 6 条 ZCode 请求的运行时，进入“设置 → 用量数据”，新增含 1 条请求的 CodeBuddy 文件并点击刷新。跑 D 组。基线采集轮次不变且 `RefreshPending=true`，回到汇总才有 7 条。
- [ ] 为 `AuxiliaryOptions` 增加手动刷新动作。由运行时从 `r.options(r.base)` 解析当前启用来源，使用 `report.Manual` 和 `CollectOnly`，成功后再调用 `CacheStats`。通过现有异步状态显示忙碌和错误。保留“重新扫描”单独清理指纹的行为。汇总页隐藏时继续合并查询请求，移除设置按钮对隐藏汇总查询的依赖。
- [ ] 启动、定时采集、重扫或导入成功后使已显示的旧计数失效。处理旧读取迟到和合并请求，必要时完成后补读一次。采集在途时新增的文件必须由覆盖点击时刻的那一轮读取，不能仅等待较早一轮返回。禁止在持有采集锁的回调中同步等另一轮。
- [ ] 重跑 D 组。留在设置页即见 2 文件、7 请求。切页后两处仍为 7。另测关闭自动读取、连续点击、首轮在途、采集失败后重试、已有应用筛选和关闭窗口。按完成事件、轮次和库内计数同步，禁止用固定休眠判断完成。

### 7　CodeBuddy CLI 来源恢复与共享诊断

修改 `internal/core/report/collect.go`、`internal/core/report/report.go`、`internal/core/report/source_status.go`、`internal/core/collectionstatus/status.go` 和 `cmd/tokenscope/runtime.go`。测试放在 `internal/core/report/source_status_test.go`、`cmd/tokenscope/runtime_source_diagnostics_windows_test.go` 和 `internal/e2e/scenarios_ui_sources.go`。

- [ ] 令 CodeBuddy 附加路径先为普通文件，后改为可读取目录并加入 1 条请求。基线为汇总 6 → 7、当前采集警告已空、两页仍提示“路径不是目录”。另做仅恢复路径、请求数不变的样本。
- [ ] 在采集结果中按数据目录和本轮实际检查的应用比较发现状态、文件数及诊断。复用 `sameDiscovery` 和已有通知修订机制，处理独立来源读取在两轮之间发现异常的情况。保留 ZCode 运行诊断和发现状态的分离。只在状态变化时异步请求 `Resources.ReadSourceStatus`，过滤掉迟到的旧结果和不相关应用。
- [ ] 重跑 D 组和原生 `ui-source-paths`。两个页面均恢复为 1 个可用 CodeBuddy 文件，无需再点刷新。其他应用独立告警保留。同量恢复时查询 ID、代际、翻页、滚动位置不变，稳定轮次无循环补读。

## 第三阶段　统一展示与交互

### 8　两张表的输入列

修改 `internal/ui/views/dashboard_tables.go`，补 `internal/ui/views/dashboard_test.go`。查询模型参考 `internal/core/query/page.go`。

- [ ] 用真实 `aggregate.Aggregate` 输出和相同事件的查询明细，构造普通输入 200、缓存命中 1,000、输出 40。跑 E 组，复现汇总 1,200、明细 200。
- [ ] 让聚合、请求和日汇总的输入单元格共用大整数加法 `Input.Add(CacheWrite).Add(CacheRead)`。可见文本、复制和可访问名称使用相同值。保持查询原始桶、单价计算、比例条及柱图不变。
- [ ] 断言两表输入均为 1,200，总量 1,240，命中率 83.3%。再加 60 缓存写，输入应为 1,260，总量 1,300。覆盖零缓存、分档写和超过 uint64 的聚合。两树重跑 E 组。

### 9　费用覆盖与空范围

修改 `internal/core/query/page.go`、`internal/ui/views/dashboard_tables.go`、`internal/ui/views/dashboard.go`。补 `internal/core/query/query_test.go`、`internal/ui/views/dashboard_empty_test.go` 和 `internal/ui/views/dashboard_test.go`。

- [ ] 价格表只设置 `partial` 的 `output=2`，实际用量仅输入 7。跑 E 组，观察汇总“未知”、明细 `$0.00`。再用真实空聚合确认英雄卡错误地显示零价。
- [ ] 明细沿用 `internal/core/pricing/pricing.go` 的 `estimate.CoversUsedTokens(e.TokenCounts())` 判断是否给 `CostUSD` 赋值，保留未定价桶、单价和费用分解。检查现有查询消费者。UI 结合第 10 项的有效分组识别空范围，不能仅凭 `QueryID`、请求数或金额是否等于零判断。
- [ ] 验证下表的卡片、聚合、明细及浮层。覆盖仅有 CCS 日行、来源记账零值、假定缓存零价、极小非零金额。重跑 E 组与 `ui-pricing`。

| 输入 | 应看到的结果 |
|---|---|
| 无任何贡献 | 卡片“—”，空图表，无可下钻的数据行 |
| 只有未定价的 7 输入 | 汇总和明细均“未知”，浮层解释 7 个未计价 token |
| 输入明确零价 | `$0.00`，能查到明确零价依据 |
| 7 输入无价、3 输出有价 | 已计价小计 0.000006 USD，标出部分未知并保留 7 输入的缺项 |

### 10　图表、页脚和真实同名分组

修改 `internal/core/aggregate/aggregate.go`、`internal/core/report/report.go`、`internal/ui/views/dashboard.go`、`internal/ui/views/dashboard_tables.go` 和 `internal/ui/charts/trend_chart.go`。测试放在 `internal/core/aggregate/aggregate_test.go`、`internal/ui/views/dashboard_empty_test.go`、`internal/ui/views/dashboard_test.go` 和 `internal/ui/charts/trend_chart_test.go`。

- [ ] 用实际聚合结果依次渲染空范围、单模型、名称恰为“合计”的模型。双来源分支记录重复行、错误筛选与同父节点键冲突。界面工作树记录真实“合计”被过滤且不能下钻。
- [ ] 保留现有 `Groups` 末尾附加合计及独立 `Totals` 的对外契约。在生成合计时添加仅供内部使用的结构标识，保留 JSON 形状。由汇总结果统一提供真实分组切片，供空态、图表、缩放、表格、迁移筛选和下钻使用。单独绘制不可选页脚，不再用 `Key == "合计"` 排除数据，行键和页脚键互相独立。
- [ ] 两树跑 E 组。四维度各验 0、1、多组。1 个真实模型只画 1 个类别、1 条数据行、1 个页脚。名为“合计”的模型可点击且传出的筛选键准确。切换中英文、主题、分页后维持滚动与缩放。

## 第四阶段　实窗取证与修复

### 11　Windows 浅色标题栏

在界面工作树检查 `cmd/tokenscope/appearance_windows.go`、`cmd/tokenscope/main.go`、`internal/e2e/scenarios_ui_visual.go` 和 `scripts/native-window-action.ps1`。测试入口为 `cmd/tokenscope/appearance_windows_test.go` 与 `ui-visual`。

- [ ] 保留 `visual-run/ui-visual/evidence.json`、`launches[]`、原始窗口图和应用日志。已知 Windows 10 build 19045、系统 DPI 144、1280×820 浅色，DWM 标志回读浅色，桌面截图标题栏中段 RGB(0,0,0)，应用退出 0，验收退出 1。其余三组未执行。
- [ ] 记录主题来源、窗口可见与激活状态、DWM 调用结果和实际捕获方式。在首显、切换、激活、稳定后分别采集同一窗口的像素与时间，复核浅 → 深 → 浅和跟随系统。对照客户区与桌面整窗图，区分非客户区未重绘、回调覆盖和捕获时机。
- [ ] 按证据修复对应路径。实际画面错误时修正主题应用或重绘顺序。已证明是捕获时机问题时等待明确的窗口稳定条件并设超时。不得降阈值、改成只看标志或重跑挑选通过结果。不能解释时保留未解决状态。
- [ ] 用 F 组验收。浅深两色 × 980×620、1280×820 四组都检查标题栏背景、文字可读性及窗口按钮。独立 `ui-system` 通过也不能替代此检查。

### 12　背景柔光接缝

修改 `internal/ui/theme/ambient.go`，补 `internal/ui/theme/ambient_test.go` 与界面工作树的 `internal/e2e/scenarios_ui_visual.go`。

- [ ] 固定动画相位并启用减少动态效果，在不被卡片遮挡的背景取样。旧浅色整窗图 y=230、x=1200–1203，深色 980×620 客户区图 y=230、x=785–787 出现矩形边缘的阶跃。其他尺寸按实际光斑边缘定位。
- [ ] 核对渐变半径、绘制矩形和裁剪范围，让光斑在裁剪边界前衰减到透明。保留 24/32 秒周期、颜色和透明度上限，减少动态效果时静止。
- [ ] 先让原图上的异常边缘检测失败，再用相同取样方法对比修复前后边界与相邻平滑区域的色差。复核两种主题、窗口大小、动画和静止帧，无可见矩形接缝，背景不拦截输入。跑 E、F 组。

## 验收命令与退出条件

各组在对应工作树根目录执行。首次运行须能指出具体失败断言，修复后同一命令退出 0。测试数据统一使用 `testutil.RecycledTempDir` 或现有原生隔离驱动。以下是待执行的命令。

```powershell
$env:CGO_ENABLED = '0'
$env:GOFLAGS = '-tags=mygo_nowebview'

# A · Codex 配对与历史纠正
python -X utf8 -B scripts/run_go_tests.py ./internal/core/source/codex ./internal/core/history ./internal/core/integration_test

# B · 两个新来源与清单
python -X utf8 -B scripts/run_go_tests.py ./internal/core/source/codebuddy ./internal/core/source/zcode ./internal/core/sqliteengine ./internal/core/report ./internal/core/integration_test
python -X utf8 -B -m unittest discover -s scripts -p test_inspect_history.py

# C · Claude Code 去重与归属
python -X utf8 -B scripts/run_go_tests.py ./internal/core/dedupe ./internal/core/history ./internal/core/report ./internal/core/integration_test

# D · 刷新、状态和并发
python -X utf8 -B scripts/run_go_tests.py ./internal/core/collectionstatus ./internal/core/report ./internal/app/controller ./internal/ui/views ./cmd/tokenscope
python -X utf8 -B scripts/run_go_tests.py --race ./internal/core/report ./internal/app/controller ./cmd/tokenscope

# E · 查询、计价与呈现
python -X utf8 -B scripts/run_go_tests.py ./internal/core/aggregate ./internal/core/query ./internal/core/pricing ./internal/ui/views ./internal/ui/charts ./internal/ui/theme ./cmd/tokenscope
```

**F 组原生验收。** 用当次工作树受控构建，为每次尝试生成独立证据目录。应用层检查 `ui-refresh`、`ui-collection-status`、`ui-source-paths`、`ui-pricing`、`ui-cache-tiers` 和 `ui-system`。`ui-visual` 在包含该场景的界面工作树和最终整合版单独执行。某棵树未列出场景时记作未覆盖，不能算通过。历史对照为 `ui-system` 通过 14 项交互检查，`ui-visual` 首组失败。

```powershell
$env:CGO_ENABLED = '0'
$env:GOFLAGS = '-tags=mygo_nowebview'
$qa = 'qa-artifacts/usage-ui-' + [guid]::NewGuid().ToString('N')
pwsh -NoProfile -File scripts/record-acceptance-build.ps1 -OutDir "$qa/build"
if ($LASTEXITCODE -ne 0) { throw '受控构建失败' }
go run ./cmd/native-acceptance --list
# 每个已列出的目标场景分别运行一次，按上面的清单替换场景名
$scene = 'ui-system'
go run ./cmd/native-acceptance --scenario $scene --build-record "$qa/build/build-record.json" --out "$qa/$scene"
```

**合并检查。** 在整合后的同一版上完成以下检查，保留首次失败证据、修复提交、构建 SHA、测试结果和未覆盖范围。

- [ ] 复跑[上一轮五项反例](2026-12-11-source-read-repair.md)与[后续回归](2026-12-11-source-read-followup.md)。两种首帧覆盖 WAL 各 2 次、1,143 token，与原生 SQLite 逐行相同。保留提交迹象与真实读错的拒读测试。CodeBuddy 旧库换根保持 `C:/original`、1 次、7/3、0.000013 USD。重复 1,024 条冲突的分配测试，记录耗时，不用单次耗时作硬阈值。
- [ ] 保留 ZCode 恢复后双页清提示、排队刷新真正完成、U+001C 请求 ID 与非法代理码的 UTF-8 JSON 回归。核对七个应用的筛选、设置和来源状态，以及 39 项[交互契约](../../../internal/ui/views/interaction-contracts.tsv)。
- [ ] 运行完整本地门禁，四组 Go 用例、两组 vet 和构建、SQLC、语言目录、构建输入和全部脚本测试均通过。在干净的整合提交重新受控构建，执行 `--scenario all` 和独立 `ui-visual`，核对真实数据指纹不变。应用内缩放与系统 DPI 分开登记。

```powershell
$env:TOKENSCOPE_PRECOMMIT_MODE = 'full'
python -X utf8 -B scripts/pre_commit_checks.py
```

- [ ] 更新 [统计口径](../../stats-semantics.md)、[界面设计](../../../DESIGN.md)与[计划总账](../README.md)。逐项记录新库、旧库、重启、回滚和实窗结果。不能可靠还原的旧数据列入限制。产品版本按既有开发批次与发布工具校验，本文档不递增版本。
