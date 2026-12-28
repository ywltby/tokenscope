# TokenScope 计划与完成状态总账

> **用户明确要求 > 较新计划 > 较旧计划 > 未确认的设计建议。**
> 常设待办见[剩余任务整合与验收计划](active/2026-10-11-consolidated-remaining-work.md)。其中旧栈命令和路径只代表原计划执行环境；当前开发和验收用 [CLAUDE.md](../../CLAUDE.md) 的纯 Go 入口。真实跨午夜、长时间休眠、跨显示器仍在[独立系统验收待办](system-acceptance-todo.md)跟踪，未排期或未测不写为通过。[审计索引](audits/README.md)保留历史时点结论。

## 已修复 · 待发布

- **2026-12-28 原生安装向导许可页（v0.20.1）。** 双协议在安装向导内勾选，未勾选无法进入目录页，安装成功后保存。共同修订 14，旧版用户重新确认一次。新装、升级和原生界面验收已通过。见[实施与验收记录](archive/implemented/2026-12-28-native-installer-license.md)。

- **2026-12-28 安装前确认双协议（v0.20.0）。** 首次交互安装和修订更新时提前确认，安装成功才保存。启动时独立核验，静默安装不代写同意。见[实施与验收记录](archive/implemented/2026-12-28-installer-consent.md)。

- **2026-12-28 模型分组修复（v0.19.1）。** Hy4 flash 的免费档和基础型号在汇总、图表和下钻中共用一组。原始 ID、逐笔计价和不同版本保持独立。已登记 v0.19.0 并按评审保留 12 个升级起点。见[实施与升级起点评审记录](archive/implemented/2026-12-28-confirmed-free-model-grouping.md)。

- **2026-12-27 OpenCode 会话用量核对（v0.19.0）。** 历史库 v15 在全部时间汇总中计入可核实的会话差额。缺失模型只按同一压缩记录的证据补齐，请求数和明细保持原口径。见[实施与验收记录](archive/implemented/2026-12-27-opencode-coverage.md)。

- **2026-12-27 OpenCode 原生用量（v0.19.0）。** 支持本地 SQLite 历史、逐次用量、原始模型 ID 和思考等级悬浮提示。只统计可核实的请求，会话合计不重复累加。见[实施与验收记录](archive/implemented/2026-12-27-opencode-usage.md)。

- **2026-12-26 Claude Code、DeepSeek Harness 和 CCS 请求设置（v0.19.0）。** 请求模型悬浮提示支持 Claude Code 的速度档位、思考等级和 DeepSeek Harness 的思考等级。原生会话自动重扫，CCS 手动重导可补充 Claude Code 等级。见[实施与验收记录](archive/implemented/2026-12-26-claude-dsh-ccs-request-settings.md)。

- **2026-12-26 Codex 请求设置与历史补全（v0.19.0）。** 在请求明细的模型 ID 上悬停，查看速度档位和思考等级。升级后自动重扫可访问的 Codex 会话，保持原有请求、用量和计价口径。见[实施与验收记录](archive/implemented/2026-12-26-codex-request-settings.md)。

- **2026-12-26 Qoder 双版请求数、原始 ID 与用量（v0.19.0）。** 汇总保留全部去重请求，明细只列有用量的请求，每次一行，按时间倒序显示原始 ID 和用量，图标与时间列沿用通用样式。见[请求数接入](archive/implemented/2026-12-26-qoder-request-evidence.md)、[用量核对](archive/implemented/2026-12-26-qoder-raw-usage.md)、[明细修正](archive/implemented/2026-12-26-qoder-request-rows.md)、[明细过滤](archive/implemented/2026-12-26-qoder-detail-visibility.md)和[模型用量提示](archive/implemented/2026-12-26-qoder-usage-tooltip.md)。

- **2026-12-26 Qoder 与 Qoder CN 采集规范对齐（v0.19.0）。** 修复同毫秒等长改写漏采、转写读取范围、异常计数、测试隔离与副本冲突。四种全仓 Go 测试和两项定向原生验收通过。见[实施与验收记录](archive/implemented/2026-12-26-qoder-integration-followup.md)。
- **2026-12-26 Qoder 与 Qoder CN 用量接入（v0.19.0）。** 完成 `qoder` / `qoder-cn` 受控发现与解密适配器、去重/历史/诊断接入、图标与双语、设置格式 9 / 共同同意修订 12 与迁移矩阵。单测与四种 Go 测试模式通过；隔离原生 E2E 隐私及来源路径等 24 场景通过，单实例前台校验受本地会话无前台窗口限制，由交互桌面或 CI `native-ui` 继续复核。见[实施计划](archive/implemented/2026-12-26-qoder-usage.md)。
- **2026-12-25 v0.18.0 升级测试。** 保留全部历史库和设置格式代表，升级起点上限调至 11。上一版的协议修订从登记表读取。见[起点评审及本地验证](archive/implemented/2026-12-25-upgrade-origins-018.md)。

- **2026-12-25 数据源开关与汇总。** 停用应用后隐藏图标并排除其用量，重新启用即可查看已保存的历史。见[实施与验收记录](archive/implemented/2026-12-25-source-visibility.md)。

- **2026-12-24 旧版 Antigravity IDE 用量。** Windows 1.16.5 默认关闭，修订 11 与来源单独授权各自生效。设置中确认开启后独立采集，不受应用筛选影响。已补安装核对、会话缓存、去重冲突保护和双语提示。[实施计划](archive/implemented/2026-12-20-antigravity-ide-usage.md)记录合成验收。原设备已在 `6a77a02` 完成[实机复验](../research/2026-12-24-antigravity-ide-direct-read.md#安装校验后的实机复验)，5 份会话、1,789 个唯一响应和 196,598,800 token 均与原基准一致。

- **2026-12-23 数字分组。** 汇总、明细、图表、费用和设置统一显示千位分隔符，双击数字选中完整数值。见[数字显示规则](../../DESIGN.md)。

- **2026-12-23 启动时不再闪现已同意的协议。** 当前修订已获同意时只显示启动状态，初始化失败可直接重试。见[启动界面与回归验证](archive/implemented/2026-12-23-consent-startup.md)。

## 已发布 · 0.16.0

- **2026-12-23 图表完整展示。** 删除图表范围选择，所有分组随页面滚动，保留键盘与悬停明细。见[实现与真窗口验收](archive/implemented/2026-12-23-remove-chart-range.md)。
- **2026-12-23 聚合表表头排序。** 七列可切换升降序，名称忽略大小写，未知费用置底。见[交互规则与验证结果](archive/implemented/2026-12-23-aggregation-sort.md)。
- 图表浮层显示总 token，费用浮层金额保留四位小数。隐私政策和用户许可协议改用原生 Markdown 渲染，数据源页移除两条常驻说明。

## 已发布 · 0.15.6

- **2026-12-22 正式型号优先与渠道统计归组补修。** 清理覆盖正式型号的错误别名，将可唯一确认的完整型号归入同一组，保留日期与独立变体。见[目录约束、回归和窗口验证](archive/implemented/2026-12-22-model-stats-identities.md)。

## 已发布 · 0.15.5

- **2026-12-22 多层渠道模型的名称与统计归组。** 已确认的同一型号合并统计，缺名时显示原始末段，单条请求保留完整 ID。见[归组条件与验证结果](archive/implemented/2026-12-22-model-route-labels.md)。

## 已发布 · 0.15.4

- **2026-12-21 重启后先显示汇总和首批明细。** 全部时间查询命中后可直接切换四种分组和连续翻页，后台完成明细索引。见[查询边界、合成计时与真窗口验收](archive/implemented/2026-12-21-dashboard-first-page.md)。

## 已发布 · 0.15.3

- **2026-12-21 首次完整查询与分组预计算。** 合并读取索引和汇总，后台准备其他分组。只改分组时复用有效采集，保留手动和定时采集。见[实现、合成计时与真窗口验收](archive/implemented/2026-12-21-dashboard-group-precompute.md)。

- **2026-12-21 汇总刷新提速。** 复用未变的排序索引、分段统计和下钻位置，缩小日汇总去重的扫描范围。见[实现与合成计时](archive/implemented/2026-12-21-dashboard-refresh-performance.md)。

- **2026-12-21 退出后重启的汇总首屏。** 统一有效时区，先展示匹配的上次合计和已有历史，后台核对新增用量。见[启动修复与实窗计时](archive/implemented/2026-12-21-dashboard-startup.md)。

- **2026-12-20 Windows 安装时退出。** 安装确认后等待目标进程正常退出，保留日常关窗偏好。运行中升级的真实安装待托管验收。见[安装退出与升级起点评审](archive/implemented/2026-12-20-installer-exit.md)。

- **2026-12-20 Windows 代理与安装诊断。** 修复显式 PAC 指定 SOCKS5 时误选直连的问题，细分安装器失败阶段。0.4.0 升级失败的具体原因仍待托管验收核实。见[失败证据与本地验证](archive/implemented/2026-12-20-pr96-windows-ci.md)。

- **2026-12-20 表格文字复制。** 汇总、明细和模型价格表支持在单元格内拖选文字后复制。见[交互边界与验证](archive/implemented/2026-12-20-table-copy.md)。

- **2026-12-20 分页失败与刷新。** 首次续页失败时保留原查询和重试入口，核对手动刷新实际发出的查询次数。见[复现与验证](archive/implemented/2026-12-20-paging-refresh-review.md)。

- **2026-12-20 汇总刷新。** 有新数据或时间范围变化时，左侧仅显示状态，右侧保留唯一的刷新按钮。见[交互规则与验证](archive/implemented/2026-12-20-dashboard-refresh.md)。

- **2026-12-20 应用图标。** 汇总筛选栏已采用指定的 ZCode、DeepSeek Harness 和 Xiaomi MiMo 图标。见[图标来源与验证](archive/implemented/2026-12-20-source-app-icons.md)。

- **2026-12-19 总费用颜色。** 部分缺价时顶部预估费用和表底合计保持普通文字色，浮层保留未计价用量。见[显示规则与验证](archive/implemented/2026-12-19-total-cost-color.md)。

- **2026-12-19 请求明细筛选。** 按模型、日期和项目下钻时就地显示等待与重试状态，复用冻结汇总并按页读取命中记录。见[实现与合成数据验证](archive/implemented/2026-12-19-dashboard-drilldown.md)。

- **2026-12-19 价格同步代理。** 设置页新增独立的「代理」选项卡。手动和自动同步使用相同的连接策略，支持 Windows 系统代理、直连和手动代理。设置格式为 8，见[实施与验收记录](archive/implemented/2026-12-19-pricing-proxy.md)。

- **2026-12-19 Xiaomi MiMo 原生用量已接入。** 通过现有 SQLite 保护层读取主库和已提交 WAL，按请求保留原始模型、项目根及工作目录。授权样本共 1,432 次有效请求、433,935,453 Token。逐条核对无差异，连续两次复扫零增量。跨轮修复补充了旧镜像排除、步骤冲突和已清理消息的目录重放。历史库结构为 9，共同同意修订 10。详见[接入计划、脱敏对账与覆盖边界](archive/implemented/2026-12-18-mimo-native-usage.md)。安装升级、远端门禁和发布另行取证。

## 历史开发记录 · 0.13.0

- **2026-12-13 原生请求身份与同刻裁决，4 项本地验证通过。** 基线 `4133735`，修复提交 `aa892fd`。两版 WorkBuddy 恢复模型回退，Codex 与 WorkBuddy 统一同刻裁决，界面区分占位模型。含竖线的身份边界一并覆盖。见[升级与复验记录](archive/implemented/2026-12-13-native-request-identity.md)。

- **2026-12-13 用量历史与原生界面复审，10 项本地验证通过。** 基线 `62dcdfd`，代码提交 `10b700a`。修复 Claude Code 副本分组、Codex 响应配对和旧库纠错，核对首次刷新、实时提示与费用说明。完整门禁、8 个独立实窗场景和整套 39 项交互契约通过。单实例 AC10 和 N12 保持开放。[修复、复验命令与验收记录](archive/implemented/2026-12-13-usage-history-recheck.md)
- **2026-12-12 用量采集、历史纠正与原生界面修复，12 项本地验证通过。** 整合提交 `06a5671`。核对新旧库、历史回滚、来源恢复、刷新计数、输入与费用、图表与页脚。完整门禁及 Windows 10 受控实窗通过。整套 20 个场景覆盖 39 项交互契约，独立验收标题栏与柔光。单实例 AC10 和 N12 保持开放。[分项修复、验收证据与限制](archive/implemented/2026-12-12-usage-history-ui-repair.md)
- **2026-12-11 双来源读取与项目归属再复核，本地验证通过。** 基线 `62000ad`，修复提交 `df6725f`。首帧回滚、项目归属、缺失提示、冲突重读、排队刷新和清单文本均完成回归，完整门禁与原生场景通过。[本轮修复与证据](active/2026-12-11-source-read-followup.md)
- **2026-12-11 双来源数据读取复核，五项本地验证通过。** 基线 `e54390c`，修复提交 `62000ad`。双回滚 WAL、未生效回滚日志、CodeBuddy CLI 旧库换根计费、ZCode 恢复通知和空会话对账均已复核，完整门禁和原生场景通过。[修复、回归和验收记录](active/2026-12-11-source-read-repair.md)
- **2026-12-11 双来源首轮审查，九个定向反例已修复。** `e54390c` 已通过这些反例的本地验证，记录作为本轮回归基线。[首轮修复与定向证据](archive/partial/2026-12-11-source-review-fixes.md)
- **2026-12-09 CodeBuddy CLI 原生用量接入（0.13.0 整合分支）**。合成整链验证 2 次请求、1,747 token。经授权的本机对账确认真实 CLI 日志、TokenScope 和 CC Switch 逐条吻合，均为 60 次请求、2,057,118 token。[实施计划、脱敏对账与同版合并交接](active/2026-12-09-codebuddy-cli-adapter.md)
- **2026-12-09 ZCode 原生用量接入（0.13.0 整合分支）**。[实施计划](active/2026-12-09-zcode-native-usage.md)列出请求账本的四桶映射、Windows 活库读取、同一请求更正与副本去重、设置升级和隔离验收。
- **2026-12-07 官方渠道优先计价**：已实现“官方优先；官方缺失或无法确认时最高费用回退”，请求与日汇总共用择价，费用明细显示依据，价格索引 v13。[实施与验证记录](active/2026-12-07-official-pricing-priority.md)登记全量本地门禁和修复验收驱动后的独立原生价格场景结果。原运行因 Windows 目录大小误报仍记失败，详见[指纹审计](audits/2026-12-08-native-fingerprint-directory-size.md)。本地结果不替代待核对的远端门禁与安装升级验收。
- 当前整合批次已获[用户授权](audits/2026-12-06-preserved-work-handoff.md#12-2026-12-07-用户裁决与分支交付授权)，可串行提交并推送同名分支。P1 首次指纹不一致与单实例首次提前恢复永久保留为历史未归因失败，不改判为通过，不替代远端 `gate` 和 `native-ui`。该批次的版本为 `0.12.1`，见[整合计划](active/2026-12-06-preserved-work-integration.md)。原 Go + MyGo [迁移定稿与审查记录](archive/partial/2026-12-03-migrate-go-mygo.md)已恢复归档。
- 现行实现为 Go 1.27+、原版 MyGo v0.11.1 Native UI、sqlc v1.31.1 与 ncruces/go-sqlite3 v0.38.2。`0.13.0` 以修订 8 做前置共同同意，设置格式 5 一次加入 CodeBuddy CLI 与 ZCode。七个应用各有总开关，按需单应用重置，计价继续用精确十进制。
- 旧栈基准为 [v0.11.0 源码](https://github.com/ywltby/tokenscope/tree/566b2664c9d74dfe6bc06589093fb8c46b76c0e5)。[七组离线金标](../../testdata/golden/README.md)以该基线裁决，不依赖旧工具链；合成夹具在 `testdata/fixtures/`。实际交互契约为 39 项，以[逐项核销台账](../../internal/ui/views/interaction-contracts.tsv)和 `internal/e2e` 的原生场景为准，原样保留真实系统 DPI 与原生缩放探查的证据边界。
- 发布与升级的证据单独核对。PR 必需检查为 `gate` 和 `native-ui`；正式进入合入判断前，取同一 Install test 运行的 `upgrade-test` 与 `upgrade-chain`，核对安装包 SHA-256 与构建提交一致。远端验收、合入和发布只有取得相应证据后才登记。旧候选路径、验收编号和当时记录均不代表新版本已通过。
- 新版安装目录不继承旧自选目录。旧版清理以白名单为限、升级及卸载保留用户数据；Go 包在静默和交互模式均拒绝自身降级。已发布的 Tauri CLI ≤ 2.12.1 原包只在交互维护页读取护栏版本，不能用来证明静默拒绝，详见[发布指南](../releasing.md)。`v0.1.0` 未启用禁止降级，不应声称可以阻止它反装。

## 依赖升级待办

### MyGo v1.0.0 正式发布后择期评估

**2026-12-12 决定，暂缓升级。** TokenScope 继续使用 [MyGo v0.11.1](../../go.mod) 和 [Native UI](../../cmd/tokenscope/main.go)，Windows 构建保留 `mygo_nowebview`。跳过预发布版本。等上游发布 `v1.0.0` 正式版后，再单独评估兼容性与升级时间。本轮用量和界面修复沿用现有依赖。

[上游 Issue #2741](https://github.com/egoist/mygo/issues/2741) 记录了验收插件在 `init()` 中提前创建自动化套接字的问题，导致 `main()` 无法先校验隔离目录和端点。[PR #2723](https://github.com/egoist/mygo/pull/2723) 已将桌面端监听推迟到 `App.WhenReady`，修复随 [v1.0.0-beta.11](https://github.com/egoist/mygo/releases/tag/v1.0.0-beta.11) 发布。TokenScope 当前锁定的版本仍有这一限制，正式包不启用该验收插件。

届时先核对正式版的监听时机，再调整[验收入口](../../cmd/tokenscope/automation_on.go)和[预检](../../internal/core/acceptance/preflight.go)。首次启动先验证隔离路径，应用就绪后再检查连接。复验非法路径退出码为 2 且不留下套接字、[第二实例](../../internal/e2e/scenarios_single_instance.go)不抢占主实例端点。同步更新验收与正式包的版本校验，重跑原生界面和打包回归。

## 历史交付记录

以下结论和指令保留当时语境。旧栈构建命令、壳接口、原生验收场景和测试数量不作为当前执行入口。

**v0.7.1 历史运行记录补录（2026-12-06）**。从 `docs/roadmap-v071` 的 `e389dfd` 恢复当时记录：[Release 42345987483](https://github.com/ywltby/tokenscope/actions/runs/42345987483) 的构建、安装五场景、12 组单跳、present/deleted 两条连续链与 publish 成功；[main CI 42345987465](https://github.com/ywltby/tokenscope/actions/runs/42345987465) 成功。[main Native 42345987384](https://github.com/ywltby/tokenscope/actions/runs/42345987384) 第二次运行成功，PR 原生作业 [42344497470](https://github.com/ywltby/tokenscope/actions/runs/42344497470) 也在一次受控重跑后恢复；两轮首次分别在 collection-status/source-paths 启动阶段停于 `about:blank`，根因未定位。本条仅恢复原分支的历史记录，未重新执行这些运行，也不作为当前 Go 版本的验收证明。

**2026-12-02 数据源设置精简与精确计费（0.11.0）**。五应用总开关、旧配置单应用重置、统一故障诊断和共同同意修订 6 已实现。精确十进制金额贯通解析、计费、CCS、汇总与界面，设置及历史表格式不变。见[实施计划与本地证据](active/2026-12-01-simplify-source-settings.md)。该版是 0.12.0 迁移的旧栈参照。

**2026-11-29 功能分支 · Antigravity CLI 历史请求模型补齐（0.10.0）**。共同同意修订 5 后，只为转写缺模型的候选步骤读取同根会话库。真实双边对账 15,867 条请求，明确档位 2,389 条、仅基础模型 483 条、仍未知 0 条，来源零写入。见[实施与脱敏证据](active/2026-11-29-antigravity-cli-native-model-backfill.md)。未合并、未发布。

**2026-11-29 功能分支交付：Antigravity CLI 第五来源（0.10.0）**。见 [AG01–AG08 实施计划与本地证据](active/2026-11-28-antigravity-cli-adapter.md)。只读采集、精确更正、历史库 v6、设置格式 v4、隐私修订 4 和五应用界面已实现。实际数据双边对账零偏差。原生验收记录保留首次退出超时的复验结果与单实例托盘待验项。未合并、未发布。

**2026-11-27 v0.9.10 已发布：任意精度 token 汇总、双源展示名、刷新稳定滚动锚点与图表长标签布局**：[实施计划](active/2026-11-27-v0910-bigint-dualname-chart.md)。`BigUint`/`BigTokenCounts` 让分组/历史合计/导入净增/费用明细不再受 u64 回绕，超过 2^53−1 的 IPC 计数改走十进制字符串并以原生 `BigInt` 展示；OpenRouter 快照补名但发布方规范名优先；`row_id` 稳定刷新滚动位置、快照 v25→v26；非时间三维度的长标签逐行测量预留轴宽。PR [#83](https://github.com/ywltby/tokenscope/pull/83) 以 `--match-head-commit` 绑定复核 HEAD `53c47c0` 合并为 `79ba722`；首轮 `native-ui` 暴露的真实展示名回归（隐式同末段 ID 被误判跨源冲突）先写 DN-C18 红测试再修复，最终 HEAD 的 `ui-identity` 22/22 通过。[Release 46047024474](https://github.com/ywltby/tokenscope/actions/runs/46047024474) 19 作业全成功无跳过（构建、安装、12 组单跳含 0.9.9、present/deleted 两条连续升级链、publish），[同提交 CI 46047024242](https://github.com/ywltby/tokenscope/actions/runs/46047024242) 五作业全绿、[Native UI E2E 46047024240](https://github.com/ywltby/tokenscope/actions/runs/46047024240) 通过。[v0.9.10](https://github.com/ywltby/tokenscope/releases/tag/v0.9.10) 预发布已公开，标签解引用与 `build-metadata.json` 均指向 `79ba722`，持久格式与 v0.9.9 一致；安装包 SHA256 `a8a44824…6692f` 下载后与 `SHA256SUMS.txt` 及 GitHub digest 三方一致，四项资产齐全，哈希核对与签名验证分别报告（未做密码学签名验证）。v0.9.10 已在本记录 PR 登记升级基线（`select --current-version 0.9.11` 起点含 0.9.10）。本机未安装、未触碰真实数据。

**2026-11-25 v0.9.9 已发布：独立规范目录解析裸模型 ID**：[实施计划](active/2026-11-24-model-display-name-independent-catalog.md)，PR [#82](https://github.com/ywltby/tokenscope/pull/82) 合并为 `33b8686`。随包 models.json 规范名目录 + 无价名称保留，视图快照 v24→v25；发布与基线登记记录以该计划与上方 v0.9.10 计划为准。

**2026-11-24 v0.9.8 已发布：模型展示名候选逐条核对身份**：[实施计划](active/2026-11-24-model-display-name-trusted.md)。同末段只作检索键；渠道须以自身完整 ID 或目录 `canonical_model_id` 明确证明属于同一基础模型才能参与选名。官方 name 只是原始 ID 时回落到已确认渠道的 `Claude Opus 4.7`，指向其它模型的同末段条目保留自己的名称（`Independent Model`），整组没有合格名称时界面保留原始 ID。PR #80 以 `--match-head-commit` 绑定复核 HEAD `fe91311` 合并为 `fe07171`；[Release 45351451294](https://github.com/ywltby/tokenscope/actions/runs/45351451294) 19 作业全成功无跳过（gate、plan-upgrades、构建、安装测试、6 个基线的 12 组单跳、present/deleted 两条连续升级链、publish），[同提交 main CI](https://github.com/ywltby/tokenscope/actions/runs/45351451323) 与 [Native UI E2E](https://github.com/ywltby/tokenscope/actions/runs/45351451299) 全绿。[v0.9.8](https://github.com/ywltby/tokenscope/releases/tag/v0.9.8) 预发布已公开，标签解引用与 `build-metadata.json` 均指向 `fe07171`，安装包 SHA256 `079054ad…8eeb49` 下载后与 `SHA256SUMS.txt` 及 GitHub 资产 digest 三方一致，四项资产齐全；v0.9.8 已登记升级基线（`select --current-version 0.9.9` 起点含 0.9.8）。安装与升级验证在 GitHub Runner 隔离环境完成，本机未安装、未触碰真实数据。

**2026-11-23 v0.9.7 已发布：已确认的模型渠道与计费档合并展示、旧模型下钻偏好自动迁移、拒绝损坏价格快照的别名**：[实施计划](active/2026-11-20-confirmed-model-stats-grouping.md)。WorkBuddy `hy3` 与 CCS `tencent/hy3:free` 合并为一行一柱 Hy3（请求明细保留原始 ID、仍逐条计价），旧 Space Bunny 下钻偏好首次查询按冻结关系唯一映射自动迁移（缺失/歧义只清模型键），损坏的 models.dev 快照不再提供目录别名（明确映射保留）。PR #78 以 `--match-head-commit` 绑定复核 HEAD `3925771` 合并为 `9647ca1`；[Release 45190806275](https://github.com/ywltby/tokenscope/actions/runs/45190806275) 19 作业全成功无跳过（构建、安装测试、12 组单跳、present/deleted 两条连续升级链、publish），[同提交 main CI](https://github.com/ywltby/tokenscope/actions/runs/45190806151) 全绿；[Native UI E2E](https://github.com/ywltby/tokenscope/actions/runs/45190806223) 的 ui-refresh 在启动阶段 CDP 预算 45000ms 用尽（45012ms）失败、后续 13 场景跳过，根因未确认、保留未确认状态。[v0.9.7](https://github.com/ywltby/tokenscope/releases/tag/v0.9.7) 预发布已公开，标签解引用与 `build-metadata.json` 均指向 `9647ca1`，安装包 SHA256 `62019335…1fb69` 下载后与 `SHA256SUMS.txt` 及 GitHub 资产 digest 三方一致，四项资产齐全；v0.9.7 已登记升级基线（`select --current-version 0.9.8` 起点含 0.9.7）。安装与升级验证在 GitHub Runner 隔离环境完成，本机未安装、未触碰真实数据。

**2026-11-21 本地验收通过、准备审查：已确认的模型渠道与计费档合并展示**：[实施计划](active/2026-11-20-confirmed-model-stats-grouping.md)。从 main `f0fc12e` 独立分支，以合成 WorkBuddy `hy3` + CCS `tencent/hy3:free` 先复现两行，再分离统计展示键与既有覆盖证据；只按明确映射或目录基础 ID 合并，逐条计价不变，快照 v22→v23。Rust 1047、前端 1212、16 个具名浏览器契约通过；版本工具取号 0.9.7、登记 v0.9.6 基线。正常钩子、PR 最新 HEAD 门禁以计划交付记录为准，不承接前一 PR 的合并/发布授权。

**2026-11-23 已推送审查：PR [#78](https://github.com/ywltby/tokenscope/pull/78)**，代码 HEAD `7b9ba12` 的必需 CI、12 组升级矩阵与 Native UI 全绿；仍不合并、不发布、不安装（该条为合并前审查时点状态，最终结果见上条）。

同批复核补修（沿用 0.9.7）见计划 §6：旧 Space Bunny 下钻偏好首次打开 0→1 行，唯一关系迁移、缺失/歧义只清模型、空日期不清有效键；目录别名只从通过现有校验的快照加载，冷加载与索引恢复同口径。两处均先红后绿，原 Hy3/费用/CCS 覆盖及分页保留；最终以本批最新 HEAD 的正常钩子与必需 CI 为准。

**2026-11-20 已合并发布 v0.9.6：分段控件冷启动首帧高亮修复**：[实施计划](active/2026-11-20-segmented-control-cold-start.md)，[PR #77](https://github.com/ywltby/tokenscope/pull/77)。用户独立授权后合并为 `f0fc12e`；[Release](https://github.com/ywltby/tokenscope/actions/runs/44730666373) 与 [Native UI](https://github.com/ywltby/tokenscope/actions/runs/44730666171) 成功，[同提交 main CI](https://github.com/ywltby/tokenscope/actions/runs/44730666163) 的 frontend/gate 因两条切换动画末帧偏差约 0.253px 超过 0.25px 失败（冷启动首帧均过），不记为全绿基线；本机未安装。旧首帧 2px/32px、2px/63px；修复后未测量时按钮材质保底，有效测量后滑动层无动画接管，真正切换才滑动。本轮 Hy3 独立验证、不承接历史合并/发布授权。

**2026-11-20 已合并发布 v0.9.5：模型聚合名称与模型图逐行标签修复**：[实施计划](active/2026-11-20-model-chart-readable-rows.md)，[PR #76](https://github.com/ywltby/tokenscope/pull/76)。移除模型行尾随 `›`，模型图按缩放内可见模型数预留至少 24px 行高并保留全部标签；5/20/40 模型实测高度 320/560/1040px，40→21 模型收短至 584px，显示全部恢复 40/40，行筛选/费用隔离/动画/隐藏恢复保留。前端 1201 例、模型图 121 条浏览器断言与正常完整钩子通过；验收架的强调色插值漏计、SmartScreen 精确缓存枚举竞态、托盘自测容量已先红后绿补修。用户后续明确授权合并并允许自动发布：以已审查 HEAD `51542cc` 普通合并为 `bd7c569`；[v0.9.5](https://github.com/ywltby/tokenscope/releases/tag/v0.9.5) 预发布公开，main CI/Native 与 Release [44693173944](https://github.com/ywltby/tokenscope/actions/runs/44693173944) 全成功（19 作业含 12 组单跳与两条连续升级链）。标签解引用/metadata 绑定合并提交，安装包 SHA256 `88e2459a…7c22c` 下载后与校验文件/GitHub digest 三方一致；[发布核验记录](https://github.com/ywltby/tokenscope/pull/76#issuecomment-7033516679)。本机安装未授权、未执行；当前分段控件 PR #77 不承接该历史合并/发布授权。

**2026-11-20 v0.9.4 已发布：模型跨渠道别名合并、CCS 日汇总下钻行与快照 v22 升级回归**：[实施计划](active/2026-11-19-v094-model-alias-rollup-drilldown.md)。三个用户可见变化：① 同一模型跨渠道写法（如 `anthropic/claude-fable-5.2` 与 `claude-fable-5-2`）归并为一个分组，表格/图表/下钻共用同一规范身份，请求明细保留原始 ID，已导入数据升级后直接生效（零迁移）；② CCS 日汇总接入下钻——纯汇总模型（如 `claude-opus-4-7`）下钻可见按 CCS 统计日的日粒度行（请求数/四桶/费用与聚合贡献逐项一致），「未知项目」组同样可下钻，被覆盖请求带「已计入日汇总」标记，混合分页游标稳定；③ 升级时忽略 v0.9.3 写下的 v21 视图快照并重建 v22，避免旧快照把已合并的分组/空下钻当首帧恢复。独立复核补修三项（确认别名映射优先于价格目录唯一候选、未知项目下钻纳入日汇总、日行分组与计价索引绑定冻结快照按需计价）与快照 v22 升级回归均红→绿。PR #74 以 `--match-head-commit` 绑定复核 HEAD `74fbf04` 合并为 `9d755e3`，[v0.9.4](https://github.com/ywltby/tokenscope/releases/tag/v0.9.4) 预发布已发布（Release [44560616086](https://github.com/ywltby/tokenscope/actions/runs/44560616086) 19 作业全成功无跳过，含 present/deleted 两条连续升级链与 12 组单跳矩阵；main CI 与 Native UI E2E 同提交全绿），安装包 SHA256 `2bb583c3…3d6a` 下载后重算，与 `SHA256SUMS.txt` 及 GitHub 资产 digest 三方核对一致，`build-metadata.json` 确认 commit/版本（persistent_format 与 v0.9.3 相同）；v0.9.4 已登记升级基线（`select --current-version 0.9.5` 起点含 0.9.4）。

**2026-11-19 v0.9.3 已发布：汇总页费用显示与说明入口收口**：[实施计划](active/2026-11-18-v092-cost-display-consolidation.md)。移除 `†` 与独立未知列，费用完备性改用金额色态（全部未定价橙色「未知」、部分未定价橙色已计价小计、无未定价普通文字色，`lib/costDisplay.ts` 单一来源）；「来源采集统计」与「统计说明」移入「聚合」标题同一说明型浮层（宽 ≤ 480px、内部滚动），表后不再重复。三轮用户独立复核反例全部红→绿：hover/focus 状态隔离（鼠标离开与键盘失焦互不清除）、费用按钮 Enter/Space/点击与行下钻隔离（行处理器只响应行自身激活，金额按钮保留原生一次 click）、焦点不再取消鼠标离开定时器（关闭延迟内聚焦、随后失焦必须关闭）。PR #72 以 `--match-head-commit` 绑定复核 HEAD `33efbb2` 合并为 `bc92783`，[v0.9.3](https://github.com/ywltby/tokenscope/releases/tag/v0.9.3) 预发布已发布（Release 19 作业全成功无跳过，含 present/deleted 两条连续升级链与 12 组单跳矩阵），安装包 SHA256 `874a0021…a4ce` 下载后与 `SHA256SUMS.txt` 及 GitHub 资产 digest 三方核对一致，`build-metadata.json` 确认 commit/版本（persistent_format 与 v0.9.2 相同）；v0.9.3 已登记升级基线（`select --current-version 0.9.4` 起点含 0.9.3）。

**2026-11-18 v0.9.2 已发布：费用列单金额加悬浮详情、日汇总只采用可证明费率**：[实施计划](active/2026-11-15-v092-fee-display-unknown.md)。费用列只显示一个合并金额（`total_cost_usd`），构成（请求估算 / 来源费用 / 汇总估算 / 缺失依据）全部进悬浮详情；日汇总费率经十二轮独立复核反例全部红→绿：来源日按真实绝对时间边界切分（DST 前拨/回拨、跨时区、半开边界）、逐分项可证明判定（部分定价规则的已知分项与交叉优势规则的公共不变分项保留）、任意正配比线性可行性择价（凸包支配，非等权采样）、价格候选 × 适用规则同池竞争（跨候选配比不按日总量猜）、语义完整性（缺价 / 按 0 估算 / 分档估算不冒充完整）、按 0 估算与 N18 分档估算标记保留并传到 Group 与浮层；测试临时根改为显式回收站清理（IFileOperation 强制回收、失败保留现场、COM 配对修正）。PR #70 合并 `fe9db2c`，[v0.9.2](https://github.com/ywltby/tokenscope/releases/tag/v0.9.2) 预发布已发布（Release 19 作业全成功，含 present/deleted 两条连续升级链与 12 组单跳矩阵），安装包 SHA256 `f03e7f74…ad78` 下载后与 `SHA256SUMS.txt` 及 GitHub 资产 digest 三方核对一致，`build-metadata.json` 确认 commit/版本（persistent_format 与 v0.9.1 相同）；v0.9.2 已登记升级基线（`select --current-version 0.9.3` 起点含 0.9.2）。

**2026-11-15 v0.9.1 已发布：图表隐藏重建、费用列排版与费用状态三项缺陷修复**：[实施计划](active/2026-11-14-v090-chart-cost-fee.md)。修复 KeepAlive 隐藏页切主题/语言后图表缩成 100px（隐藏期只记 pending、回页按真实容器尺寸显式 init + 实际输出核对校正）；费用列抽成独立组件 CostCell（NDataTable render 节点 scope 失配的粘行根因）；聚合新增 `cost_detail`（rollup_only/mixed）与 `source_cost_state`（full/partial/absent）——跨组合计以实际贡献判定、来源费用部分缺失以警告色「部分来源记录」披露，纯明细组 JSON 逐字节兼容。三轮用户独立复核的反例（跨组合计、覆盖披露、总览卡接线、图表尺寸校正）全部红→绿。PR #68 合并 `0b9094d`，[v0.9.1](https://github.com/ywltby/tokenscope/releases/tag/v0.9.1) 预发布已发布（Release 19 作业全成功，含两条连续升级链与 0.9.0 起点矩阵），安装包 SHA256 `0c6180d2…fc5e` 下载后与 SHA256SUMS 核对一致，`build-metadata.json` 确认 commit/版本；v0.9.1 已登记升级基线（`select --current-version 0.9.2` 起点含 0.9.1）。升级起点分组键按用户批准的方案 A 排除 pricing_index（UP 计划 G2 追加修订块，`MAX_ORIGINS=6` 不变）。

**2026-11-14 v0.9.0 已发布：模型定价、CCS 来源费用与价格列表滚动修复**：[实施计划](active/2026-11-13-pricing-ccs-cost-scroll.md)。T1 OpenRouter 官方渠道自证派生缓存写 5m/1h（Fable 5.2 全桶 $74.20 合成回归）；T2 日汇总只对被采用的桶展示「CCS 来源记录费用」并落到**每个分组行/合计行费用列与总览卡**（A/C 类不叠加、缺失不按零）；T3 线上缺失缓存价按 0 估算（独立标志、不冒充完整官方价，价格索引 v11 自动重建）；T4 价格列表相同内容刷新保留滚动锚点与已展开批次、980×620 单层滚动。用户两轮复核的补修（构建输入强制核验 + Cargo 1.100 布局、行级/总览卡来源费用展示）均已落地。PR #66 合并 `873471c`，[v0.9.0](https://github.com/ywltby/tokenscope/releases/tag/v0.9.0) 预发布已发布（Release 19 作业全成功，含两条连续升级链），`build-metadata.json` 确认 `pricing_index: 11`，安装包 SHA256 `86f8edfd…9321` 下载后与 SHA256SUMS 核对一致。AC10 的 ENOENT 保持独立未闭合（有证据、重跑恢复、根因未确认）。

**2026-11-12 v0.8.0 已发布：设置页「关于」与当前安装版本**：[实施计划](active/2026-11-12-settings-about.md)。设置导航末尾新增「关于 / About」，首次进入时经 Tauri 只读 `getVersion()` 显示正在运行的版本，覆盖加载、失败重试、中英文和宽窄窗口；PR #65 合并 `033178b`，[v0.8.0](https://github.com/ywltby/tokenscope/releases/tag/v0.8.0) 预发布已发布（Release 19 作业全成功：安装测试、12 组单跳与两条连续升级链），安装包 SHA256 `7d7679a5…4d36f5` 已三方核验一致。Native 首轮曾出现 `privacy-denied-ipc` 启动未就绪、重跑恢复，具体原因未确认，已作为独立问题记入启动诊断计划（不归因为环境抖动）。

**2026-11-10 当前优先：筛选等待、图表动画与重复纠错备份（已发布 v0.7.5）**：[修复计划](active/2026-11-10-filter-query-chart-performance.md)。F01 收窄纠错备份触发，F02 合并尺寸/数据更新以保留柱形动画，F03 减少筛选查询的重复扫描与等待。定向回归与真实 ECharts 中间帧已通过；同规模合成基准暖态 p50：全部时间按日 1079→485 ms、按项目 1159→469 ms、按应用 1060→477 ms、按模型 1114→489 ms、7d 645→144 ms、24h 635→36 ms（计划 §9）。保持统计/计价/CCS/冻结分页语义；PR #61 已合并（`aa134a1`），v0.7.5 预发布已发布，Release 安装与两条连续升级链全通过，安装包 SHA256 `b8be9c1c…648b9` 已核对。

**2026-11-10 原生启动空白取证（已随 v0.7.4 发布，根因未闭合）**：[启动诊断计划](active/2026-11-10-native-startup-diagnostics.md)。PR #60 已合并（`46f0dc7`），Release 构建、安装、12 组单跳与双链通过；补验收宿主阶段标记、独立 HTTP/CDP 状态与失败前最小线程转储，保持 45/20/65 秒启动预算及原失败判定。尚未取得本项目同次故障栈，不把运行成功记为根因已修复；不改统计口径。

**2026-11-09 交付遗漏修正（已随 v0.7.3 发布）**：[CCS 历史补充与来源选择交付修复](active/2026-11-09-ccs-history-delivery-repair.md)。PR #56 已合并（merge commit `58487a4`）并发布 **v0.7.3**：build、install-test、12 个单跳升级矩阵、present/deleted 连续升级链与 publish 全绿；标签/资产/SHA256 逐项核验一致（计划 §6）。真实一致副本对账：61 个无明细桶（24,100 请求 / 4,337,748,027 token）全部计入，三个重叠桶全部 A 类不再误报，冻结 CCS 副本重复导入第二次零增量（整体净增 71 请求 / 19,345,530 token；6 条新汇总涉及的 5 桶计入 249 请求，不直接相加），65 条已导入日汇总与来源四桶 0 差异（计划 §5）。升级后已导入 CCS 历史按新规则统计，无需清库重导；用户安装状态独立，不得提前宣称。

**2026-11-08 专项（已实施并随 v0.7.2 发布）**：[Codex 正常请求身份与漏计修复](active/2026-11-08-codex-request-identity.md) K01–K05 交付。新格式 `token_usage_record` 的 `(thread_id, response_id)` 建立强响应身份：普通会话/工具循环/回退/legacy fork 中不同响应同用量分别计入，同一响应副本只计一次，record/count 两观察合计一条事实；旧库误合并的弱事实经镜像来源键在纠错备份+事务内原行升级，无法映射的保持原值并披露。Codex `/btw` 用量获取按用户决定只登记为 **TODO / 暂缓**（见专项 §4），不实现遥测接入、不作为本批交付阻断；与既有 N01–N18 责任编号的历史计数分开记录。**2026-11-09 追加修正**：新 turn 边界后的同用量 count-only 不再经镜像来源键误合并（2200/2），旧库同形态升级为 A+B 两条；无新 turn 边界且无其他身份证据的歧义仍保留限制（见专项 §7）。**同日合并并发布**：PR #57 merge commit `39f4478`，Release `v0.7.2`；12 个单跳升级矩阵与 present/deleted 两条连续升级链全绿（专项 §8）。

已关闭任务不重做；CCS 来源选择修复已随 v0.7.3 发布（见上）。2026-11-04 复核：N13 按 AC09 原验收口径判定关闭、N18 随 [v0.6.1](https://github.com/ywltby/tokenscope/releases/tag/v0.6.1) 预发布关闭；用户协议重新同意专项（PR #52/#53，v0.6.1）归档 implemented。当前责任状态如下，N14 已随 B1 关闭：

| 责任 | 当前状态与下一步 |
| --- | --- |
| N10 隐私强验收 | P01–P05 已实现；P06 未闭合。2026-10-25 分批实施：AC06 + AC08 已实施（提交 `0191f78`/`17fb37e`/`af784bf`，0.6.1，已随 PR #52/#53 合并），AC07 整项暂缓（进程内恢复保留待验），N10 不关闭 |
| N11 原生统一验收 | B2 / PR #31 自动化通过，合并 `c9de40e` / v0.5.9，PR/main 门禁及发布验收全成功。安装后手动同步 OpenRouter 的人工尾项仍待验（最少操作清单见整合计划 §4 末尾），N11 不关闭 |
| N12 系统与发布签字 | 最新 [v0.6.1](https://github.com/ywltby/tokenscope/releases/tag/v0.6.1) 的安装五场景、八组单跳（含 0.6.0→0.6.1 history v5 迁移）、两条连续链与发布成功（[Release run 41651288318](https://github.com/ywltby/tokenscope/actions/runs/41651288318)）；AC10 已接入 CI 并在 main 通过（`ui-single-instance` 19/19 + 3 项托盘展示层 pending，检查器「部分验证（放行）」，[run 41651288477](https://github.com/ywltby/tokenscope/actions/runs/41651288477)）；其余系统验收与人工签字待验（操作清单见整合计划 §4 末尾），N12 不关闭 |
| N13 真实性能 | **已关闭（2026-11-04 按 AC09 原验收口径判定）**：真实测量（只读 `~/.claude`/`~/.codex`，写入全部隔离临时目录）111 文件 / 33240–33409 请求，冷/热四桶一致、重叠根不重复计数（第 1、2 轮来源未变化干净成立）、热查询 230–289 ms 远低于 1 秒参考值（不触发登记优化项）；三轮汇总数字均记录于计划，脱敏证据文件仅第三轮留存 `qa-artifacts/n13-real-perf/`（该轮重叠段受来源变化影响已标注，前两轮只有汇总数字）；测量边界如实保留为限度说明，不是未满足的验收条件；未设新门槛、未补测 |
| N14 来源目录遗留 | 已完成；第 4 项共享冲突读取失败 fixture 随 PR #27 合并 `4198051`，PR/main 门禁通过，四项全部关闭 |
| N17 WorkBuddy 双来源 | 开放（仅剩人工验证）：已合并发布（2026-10-25），PR #49 合并 `44c026d`，[v0.6.0](https://github.com/ywltby/tokenscope/releases/tag/v0.6.0) 预发布，main CI/原生/Release 与八组单跳+两条链全过；用户手动安装验证待执行（对账数字按当次样本基线比对；最少操作清单见整合计划 §4 末尾） |
| N18 Claude 缓存写分档计价 | **已关闭（2026-11-04），随 [v0.6.1](https://github.com/ywltby/tokenscope/releases/tag/v0.6.1) 预发布交付**：PR #53 合并 `3d11fa5`，main CI/原生/Release 全成功；约定验收全部满足——定向测试、隔离端到端三用例（`n18_e2e_tiers.rs`）、真实界面验收（`ui-cache-tiers` 17/17 含汇总「分档估算」pill 截图）、旧库迁移由真实升级路径（0.6.0→0.6.1 单跳 + 两条连续链）覆盖；分档计价另由 pricing.rs 单测与 ui-pricing 场景覆盖。原缺陷（1h 写费低估 37.5%）已修复 |

N01–N09、N14–N16、N13、N18 已关闭；18 个责任编号中为 **14 项完成、4 项开放（N10–N12、N17）**：N10 的 AC07 继续暂缓，N11 剩安装后手动同步 OpenRouter 尾项，N12 剩其余系统验收与人工签字（AC10 自动化部分已接 CI 通过），N17 已合并发布 v0.6.0 但仅剩用户手动安装验证。

## 2026-11-04 用户协议重新同意专项归档（随 v0.6.1 交付）

[用户协议更新后的重新同意实施计划](archive/implemented/2026-10-28-consent-updates.md) 四个任务全部交付：共同同意修订 3（隐私政策 + 用户许可协议精确匹配、协议同意字段）、协议变更版本守卫、升级编排按目标版本能力装配与原生验收（含 `privacy-revision2-consent` 场景）随 [PR #52](https://github.com/ywltby/tokenscope/pull/52) 与 [PR #53](https://github.com/ywltby/tokenscope/pull/53) 合并 `3d11fa5`，并经 main Release 实跑发布 [v0.6.1](https://github.com/ywltby/tokenscope/releases/tag/v0.6.1)（预发布，2026-11-03，安装五场景、八组单跳、两条连续升级链、publish 全过）。AC07 暂缓、N10 开放与真实自启 D5 3.4 人工签字等边界由整合计划与收口计划承接。

## 2026-11-04 界面双语（i18n）与 AC10 豁免范围修正（PR #54）

[界面双语实施计划](active/2026-11-04-i18n.md) 的 I01–I08 已交付：`vue-i18n` 集中资源 + `lib/translate.ts`（纯函数库安全复用）、`settings.toml` 新增 `language` 与受闸门保护的 `settings_set_language`、界面/无障碍名称/Naive 组件语言/`html[lang]` 全量接入、托盘菜单双语且保存后重建。默认简体中文；同意前只允许内存切换（零持久化 IO，既有 `consent_screen_*` 断言不变），同意成功后先写后读权威值；语言与统计时区严格分离。隐私政策与用户许可协议正文仍是简体中文准据版本，英文界面显式标注，不声称已完成法律文本翻译。安装器改为**自动跟随系统语言**（`SimpChinese` + `English`，不弹选择框；静默 `/S` 的生效语言仍未取证）。前端 1079 例、Rust workspace、clippy 双模式与 PR 必需检查（`gate`/`contracts`/`frontend`/`rust`/`rust-acceptance`/`native-ui`/`install-test`/`upgrade-test` 矩阵）通过；第二轮定向修复（重新同意保留弹窗最后选择、语言保存串行顺序、政策更新提示/费用浮层单位与无障碍名称英文化）已验证，前端全量 1079 例；`upgrade-chain` 按设计跳过。一次 `upgrade-test (0.4.0, present)` 因历史库 `VACUUM INTO` 备份目标已存在而失败、重跑通过，根因未定位，如实记录为竞态观察。

AC10 验收脚本的 SQLite 瞬时文件豁免同时收窄：只在**受控历史库**（`<隔离根>/tokenscope/history.db`）的 `-journal` / `-wal` / `-shm` 且 `ENOENT` 时豁免，两个检查阶段行为一致；其他路径、其他错误、存在时的链接/硬链接仍按原规则检查，并由定向回归区分范围（见 `frontend/scripts/lib/native-single-instance.test.mjs`）。

## 2026-10-24/25 WorkBuddy 双来源（N17 已合并发布 v0.6.0）

[WorkBuddy 国内版与 WorkBuddy AI 国际版接入计划](active/2026-10-21-workbuddy-adapters.md) 经用户 2026-10-24 确认修订并解除验收收口的串行依赖后，已在分支 `feat/workbuddy-adapters` 完成 WB01–WB09 实施（提交表、红绿摘要、十条不变量自审与对账结果见计划 §6.3）：现有来源等价泛化以冻结测试与变异证明行为不变；两版 WorkBuddy 以独立身份接入（设置格式 v3、隐私政策修订 2 与重新同意）；WB08 真实对账 Rust 与独立 Python 逐应用逐字段一致（国内版 2,881 条 / 国际版 656 条、坏行 0）；`ui-identity`、`ui-source-paths` 与新增 `privacy-policy-update` 原生场景本地通过。取号 minor 0.6.0。2026-10-25 用户经三轮外部评审后授权合并：**PR #49 普通合并 `44c026d`，main 的 CI / Native UI E2E / Release（构建、八组单跳、两条连续升级链、publish）全部实际成功，[v0.6.0](https://github.com/ywltby/tokenscope/releases/tag/v0.6.0) 已发布（预发布，4 资产）；运行链接见专项计划 §6.4。用户手动安装验证保留待验。** 原验收收口 B3 待修订、B4 / B5 未执行的状态保留，不改变 N01–N16 的历史结论。

## 2026-10-23 测试临时目录清理（已完成归档）

[测试临时目录清理实施计划](archive/implemented/2026-10-23-test-temp-cleanup.md) 两个批次均已交付并经用户逐轮复核：B1（Vitest 用例遗漏修复 + 六条外层契约回归 + CI 接线）随 [PR #44](https://github.com/ywltby/tokenscope/pull/44) 合并 `fde7762`（三轮复审补修：失败证据保留、超时进程树收尾、挂起创建消除作业竞态、原预算内统一截止、日志直写文件）；前置 [PR #42](https://github.com/ywltby/tokenscope/pull/42)（Rust 独立临时根与进程级收尾）经用户批准合并 `4fc46c6`；B2（锁等待用例先 `drop(holder)` 再严格核实删除）随 [PR #46](https://github.com/ywltby/tokenscope/pull/46) 合并 `58d0d15`，发布 [v0.5.13](https://github.com/ywltby/tokenscope/releases/tag/v0.5.13)（构建、五场景安装、八组单跳（0.1.0 / 0.4.0 / 0.5.9 / 0.5.12 × present/deleted）、两条连续升级链全过）。两类历史失败（native-ui 页面 target 未出现、`latest_history_opens_without_writer_lock` 超限）根因未定位、仅记录；其余夹具的治理为后续候选，见归档计划 §6.2。本专项不占 N 编号，不改变 N09 等已完成项的历史状态。

## 2026-11-07 Claude 跨会话复制去重与旧库纠错（0.7.2）

[专项计划](active/2026-11-07-claude-cross-session-dedupe.md) 的 C01–C05 已交付：复制/分支会话把同一次模型调用抄进另一会话时，副本的 `message.id`、`requestId`、`uuid`、事件时间、模型与四桶完全一致，旧身份 `(session_id, message.id)` 让副本各成一条事实。现追加 `claude-copy` 证据身份作为第二个别名（不删除会话内身份、不按时间或 token 猜测），内存去重与历史写入共用同一判定；`PARSE_RULES_REVISION` 5 → 6 让未变化的文件重解析补证据，旧库中证据充分的重复事实在写入事务内按固定代表规则合并（先迁全部别名与来源，再删重复行），合并前生成 `history.db.correction-backup-<UTC>` 可恢复备份，无备份整批回滚、证据不足的旧行保留。定向测试 12 例（`claude_cross_session_dedupe.rs` 4 + `claude_cross_session_migration.rs` 8）加 `dedupe.rs` 三条单测；口径见 `docs/stats-semantics.md` §3.1、§3.3.1、§6、§6.5.4。**边界**：只抄到流式中间观察的副本、来源已删除的一侧不合并；不涉及 `/btw`、Codex fork 或 CCS 日汇总规则；代码修复不等于安装版已更新。

## 已交付与证据边界

- PR #7–#13 已分别合入并发布 v0.3.0–v0.4.0，计划见下方第二批归档。
- PR #14 来源目录功能已合入；v0.5.0 因发布测试架失败未公开，其功能由 PR #15 的 v0.5.1 首次公开。PR #15 合并 `9ea0c584`，[Release 39291272967](https://github.com/ywltby/tokenscope/actions/runs/39291272967) 的两条连续升级链成功，N14 第 1 项关闭。
- PR #16 启动取证与恢复、SQLite 并发打开修复合并 `0ffab19`，v0.5.2 已发布；main 的 [CI](https://github.com/ywltby/tokenscope/actions/runs/39353860584)、[Native UI E2E](https://github.com/ywltby/tokenscope/actions/runs/39353860657)、[Release](https://github.com/ywltby/tokenscope/actions/runs/39353860618) 全成功。N14 第 3 项按原验收条件关闭，旧超时根因仍未证实。
- PR #17（`89aec76`）仅收录研究资料及版本/基线文件，不改变产品行为，也不自动增加开发任务。本次计划收尾以已核验的 v0.5.2 发布证据为基准，不借用其他版本结果补记未执行验收。
- PR #19 打开锁等待回归修复合并 `1156385`，v0.5.5 已发布；main 的 [CI](https://github.com/ywltby/tokenscope/actions/runs/39452749833)、[Native UI E2E](https://github.com/ywltby/tokenscope/actions/runs/39452749860)、[Release](https://github.com/ywltby/tokenscope/actions/runs/39452749887) 全成功，N15 关闭。
- PR #21 / #22 已验证版本不变时 Release 只跑 gate、六个下游全部 skipped；PR #23 产品修复合并 `d064f98` 并发布 v0.5.6，main 的 [CI](https://github.com/ywltby/tokenscope/actions/runs/39568790001)、[Native UI E2E](https://github.com/ywltby/tokenscope/actions/runs/39568789964)、[Release](https://github.com/ywltby/tokenscope/actions/runs/39568789984) 全成功（安装、六个单跳、两条连续链）。N14 第 2 项及 N16 关闭，版本与发布解耦两条路径均有实跑证据。
- B1 / AC01 的 `69ce2f4` 随 [PR #27](https://github.com/ywltby/tokenscope/pull/27) 普通合并 `4198051`；两环境共享冲突探针、两个变异、普通/acceptance 采集各 17/17 与完整钩子通过，PR 的 CI/原生/安装/六组升级全成功。main 的 [CI](https://github.com/ywltby/tokenscope/actions/runs/39633188944)、[Native UI E2E](https://github.com/ywltby/tokenscope/actions/runs/39633188991)、[Release](https://github.com/ywltby/tokenscope/actions/runs/39633189036) 全成功，Release 六个下游 skipped，最新发布仍为 v0.5.6；N14 第 4 项及 N14 全部关闭。
- B2 / AC02–AC05 随 [PR #31](https://github.com/ywltby/tokenscope/pull/31) 普通合并 `c9de40e`，[v0.5.9](https://github.com/ywltby/tokenscope/releases/tag/v0.5.9) 已公开并下载核对四项原资产后登记基线。三个场景本地各三连跑与 29 条具名业务断言先红后绿，最终 PR 的 [CI](https://github.com/ywltby/tokenscope/actions/runs/39756585501)、[Native UI E2E](https://github.com/ywltby/tokenscope/actions/runs/39756585449)、[Install test](https://github.com/ywltby/tokenscope/actions/runs/39756585577) 全成功。main 的 [CI](https://github.com/ywltby/tokenscope/actions/runs/39758431511)、[原生](https://github.com/ywltby/tokenscope/actions/runs/39758431422)、[Release](https://github.com/ywltby/tokenscope/actions/runs/39758431613) 全成功（安装五场景、六组单跳、两条连续链）；新增 CI 为 PR 116 秒 / main 68 秒。N11 人工尾项保留，B3 待修订，B4、B5 未执行。

`active/` 保留整合计划与已确认的[剩余验收收口计划](active/2026-10-21-acceptance-closure.md)（AC01–AC12，B1 已关闭 N14；B2 自动化已合并，N11 人工尾项待验；B3 修订稿待用户确认（§4b），B4、B5 未执行），以及上述已确认、独立推进的 WorkBuddy 双来源计划（N17）；[合入与发布解耦](archive/implemented/2026-10-21-release-on-version-change.md)（N16）与测试临时目录清理专项（B1/B2 均交付）已完成并归档。归档共 **54 份：24 份已实现、28 份部分完成、2 份已被取代**。部分完成通常表示实现存在但自身验收有尾项；归档表示不再独立执行，不表示所有验收通过。

必须保持用户定稿：一个 `~/.tokenscope/history.db`，只保存精简 token/cwd 元数据；全部代理有效用量纳入；源日志删除或停用仍查得到历史；CCS 设置页只手动单次导入，导入与已有事实求并集。较新规则优先于旧“现存日志是唯一事实”等历史设计。

## 2026-10-22 Codex 用量修复归档

| 计划 | 交付 | 当前状态 |
| --- | --- | --- |
| [Codex 压缩用量补计与线程设置模型归属](archive/implemented/2026-10-22-codex-compaction-usage.md) | PR #35 / v0.5.10，合并 `a31540f` | 对照 cc-switch v4.0.18 发现；CP01–CP05 与 §5 验收闭合，main CI、原生、Release 全成功；v0.5.10 基线随归档登记；不占整合计划责任编号 |

## 2026-10-22 价格同步修复归档

| 计划 | 交付 | 当前状态 |
| --- | --- | --- |
| [价格同步 TLS 信任修复](archive/implemented/2026-10-22-emudhra-tls-trust-fix.md) | PR #29 / v0.5.7；组合复验在 PR #30 合并后完成 | TF01–TF03 自身验收闭合；包含 TLS 更新与解析修复的 main `cb35f83` 上两价格源完整同步通过 |
| [OpenRouter 时间条件解析修复](archive/partial/2026-10-22-openrouter-override-conditions.md) | PR #30 / v0.5.8，合并 `cb35f83` | main CI、原生、Release 全成功，六组单跳与两条连续链通过；安装后设置页手动同步按用户决定保留待验，转 N11 |
| [价格同步告警汇总](archive/implemented/2026-10-22-sync-log-aggregation.md) | PR #37 / v0.5.11，合并 `0fabf24` | LA01–LA04 与 §5 验收闭合；隔离程序取证 models.dev WARN 0 / 明细 415、OpenRouter WARN 2 / 明细 23；汇总行措辞随 v0.5.12 修正；不占整合计划责任编号 |

原生计时误报由独立 [PR #32](https://github.com/ywltby/tokenscope/pull/32) 修复（合并 `1f00c9e`）：两条 2300ms 阈值保留，精确状态切换与真实回调取代两端 DOM 轮询判定；main 的 CI、原生成功，Release 只跑 gate、六个下游 skipped。v0.5.7、v0.5.8 均已按原资产核对并登记升级基线，v0.5.8 登记随本次归档交付；不提前关闭 N11 或其他开放编号。

## 2026-10-20 第三批归档

| 计划 | 交付 | 当前状态 |
| --- | --- | --- |
| [启动卡死取证补强与引导期恢复](archive/implemented/2026-10-19-boot-stall-recovery.md) | PR #16 / v0.5.2 | BS01–BS06 完成，已复核、合并、发布；N14 第 3 项关闭 |
| [SQLite 并发打开失败调查](archive/implemented/2026-10-19-sqlite-concurrent-open-investigation.md) | 随 PR #16 / v0.5.2 | HistoryDb/Cache 修复、类型化错误、绝对 deadline 与定向回归完成；推断与实证分开保留；锁等待语义由下一行修正 |
| [SQLite 打开锁等待回归修复](archive/implemented/2026-10-20-sqlite-open-lock-wait.md)（2026-10-21 补入） | PR #19 / v0.5.5 | LW01–LW05 及复核补修完成，已合并、发布；N15 关闭 |
| [合入 main 与发布解耦](archive/implemented/2026-10-21-release-on-version-change.md)（2026-10-21 补入） | PR #21 / #22 / #23 | RV01–RV05 完成，不发布与产品正常发布两条路径均通过，N16 关闭 |

历史执行命令、测试数量和“等待 PR/发布”等语句仅代表当时状态。当前执行以整合计划及仓库现行工具为准；准备合入 main 的批次仍按 CLAUDE.md 登记上一发布基线，只有产品输入改动才递增一次版本，纯文档、CI、脚本与测试的合入不递增、不发布。

## 原 active 计划：逐份归档

| 历史计划 | 状态 | 当前剩余责任 |
| --- | --- | --- |
| [定价来源策略](archive/partial/2026-10-05-pricing-source-policy.md) | 部分完成 | N11；N08/N09 已完成 |
| [产品审查与路线图](archive/partial/2026-10-05-product-review-and-roadmap.md) | 部分完成 | N12、N13 |
| [发布阻断问题修复](archive/partial/2026-10-05-release-blockers-remediation.md) | 部分完成 | N12；N09 已完成 |
| [Apple 视觉刷新剩余任务](archive/partial/2026-10-06-apple-refresh-remaining-tasks.md) | 部分完成 | N11、N12 |
| [Apple 视觉刷新早期方案](archive/superseded/2026-10-06-apple-visual-refresh.md) | 已被取代 | N11、N12 |
| [缓存读取价格语义](archive/partial/2026-10-06-cache-read-pricing-resolution.md) | 部分完成 | N11 |
| [关闭确认与设置文件](archive/implemented/2026-10-06-close-confirm-and-settings-file.md) | 已实现 | 无独立待办 |
| [设计系统实施](archive/partial/2026-10-06-design-system-implementation.md) | 部分完成 | N11、N12 |
| [设计系统视觉差异基线](archive/superseded/2026-10-06-design-system-visual-gap.md) | 已被取代 | N12 |
| [设计系统视觉 QA 历史记录](archive/partial/2026-10-06-design-system-visual-qa.md) | 部分完成 | N11、N12 |
| [实现后审计修复](archive/partial/2026-10-06-post-implementation-audit-remediation.md) | 部分完成 | N12 |
| [审查发现问题修复](archive/partial/2026-10-06-review-findings-remediation.md) | 部分完成 | N12；N09 已完成 |
| [分段计价与请求费用明细](archive/partial/2026-10-06-tiered-pricing-and-request-breakdown.md) | 部分完成 | N11、N12；N08 已完成 |
| [全计划审计修复 R01–R10](archive/implemented/2026-10-07-all-plans-audit-remediation.md) | 已实现 | 无独立待办 |
| [修复后复核 F01–F08](archive/implemented/2026-10-07-post-remediation-recheck-fixes.md) | 已实现 | 无独立待办 |
| [UI/UX 与统计基础修复](archive/partial/2026-10-07-ui-ux-review-remediation.md) | 部分完成 | N10、N11、N12 |
| [原生复核 QA 记录](archive/partial/2026-10-08-native-recheck-qa.md) | 部分完成 | N10、N11、N12 |
| [RC01–RC11 复核修复](archive/partial/2026-10-08-recheck-remediation.md) | 部分完成 | N10、N11、N12 |
| [AP01–AP09 全计划终态复核](archive/partial/2026-10-09-all-plans-final-recheck.md) | 部分完成 | N10、N11、N12 |
| [AP08 补齐验收记录](archive/partial/2026-10-09-ap08-completion-qa.md) | 部分完成 | N10、N11、N12 |
| [CI 与发布自动化](archive/implemented/2026-10-09-ci-release-automation.md) | 已实现 | N12 |
| [首次启动隐私同意](archive/partial/2026-10-09-first-launch-privacy-consent.md) | 部分完成 | N10、N12 |
| [跨工具项目路径统一](archive/partial/2026-10-09-project-path-unification.md) | 部分完成 | N11 |
| [模型名称等价分组与计价](archive/partial/2026-10-10-model-pricing-name-equivalence.md) | 部分完成 | N11；N08 已完成 |
| [用量历史库与 CCS 手动导入](archive/partial/2026-10-10-usage-history-and-ccs-import.md) | 部分完成 | N11、N13；N01–N09 已完成 |

## 2026-10-17 第二批归档

以下 8 份计划均已合入 main。前 7 份已发布并归档到 archive/implemented（CI 并行化与 PR2 于 2026-10-17/18 补入）；PR3 于 2026-10-19 归档到 archive/partial，其改动随 0.5.1 首次公开；各文件头部的“2026-10-17 归档复核”说明原文中过时状态的实际结果。

| 历史计划 | PR / 版本 | 状态 | 当前剩余责任 |
| --- | --- | --- | --- |
| [UI 调整：时间筛选、自动读取、汇总页状态与设置页](archive/implemented/2026-10-13-ui-adjustment.md) | #7 / v0.3.0 | 已实现 | U06 常驻更新时间由 PR2 取代；系统验收见独立待办 |
| [控件材质与浮层可读性](archive/implemented/2026-10-13-control-material.md) | #8 / v0.3.1 | 已实现 | 真实跨显示器见独立待办 |
| [PR1：虚拟 Cargo Workspace、目录迁移与提交检查](archive/implemented/2026-10-15-workspace-layout.md) | #9 / v0.3.2 | 已实现 | 无；旧 `src-tauri/target` 核实已不存在 |
| [升级测试补测：起点矩阵、连续升级链与原生验收重启修复](archive/implemented/2026-10-16-upgrade-matrix.md) | #10 / v0.3.3 | 已实现 | 无 |
| [发布流程去掉重复的完整测试](archive/implemented/2026-10-17-release-gate-dedup.md) | #11 / v0.3.4 | 已实现 | 无；发布从约 31 分钟降到 6 分 44 秒 |
| [CI 拆成并行作业与原生 E2E 精简](archive/implemented/2026-10-17-ci-parallel-checks.md) | #12 / v0.3.5 | 已实现 | 无；热缓存下 CI 约 5m53s、原生 E2E 约 7m39s |
| [PR2：真实扫描状态与读取动画](archive/implemented/2026-10-15-collection-status.md) | #13 / v0.4.0 | 已实现 | main 上原生 E2E 一次卡死：PR3 S00 加固后 main 首次运行通过、未复现；系统验收见独立待办 |
| [PR3：当前用户日志目录发现与追加路径管理](archive/partial/2026-10-14-source-discovery-and-additional-paths.md) | #14 / v0.5.0（未发布，由 0.5.1 公开） | 部分完成 | N13（真实性能）；N14 四项均已关闭 |

## M1–M11：自身验收复核

| 里程碑 | 状态 | 当前剩余责任 |
| --- | --- | --- |
| [M1 Claude Code 适配器](archive/implemented/2026-10-03-m1-claude-code-adapter.md) | 已实现 | 无独立待办 |
| [M2 Codex 适配器与计价](archive/implemented/2026-10-03-m2-codex-adapter-pricing.md) | 已实现 | 无独立待办 |
| [M3 Tauri + Vue GUI](archive/partial/2026-10-03-m3-tauri-vue-gui.md) | 部分完成 | N12 |
| [M4 缓存、外置价格与设置](archive/partial/2026-10-03-m4-cache-pricing-settings.md) | 部分完成 | N11 |
| [M5 OpenRouter 价格同步](archive/partial/2026-10-04-m5-openrouter-pricing-sync.md) | 部分完成 | N11 |
| [M6 时区解析](archive/implemented/2026-10-04-m6-timezone-resolution.md) | 已实现 | N11 |
| [M7 请求明细下钻](archive/partial/2026-10-04-m7-event-drilldown.md) | 部分完成 | N11 |
| [M8 桌面体验](archive/partial/2026-10-04-m8-desktop-experience.md) | 部分完成 | N12 |
| [M9 models.dev 价格主源](archive/partial/2026-10-04-m9-modelsdev-source.md) | 部分完成 | N11 |
| [M10 日期区间](archive/implemented/2026-10-04-m10-date-range.md) | 已实现 | N11 |
| [M11 价格索引与自动同步](archive/partial/2026-10-04-m11-pricing-cache-autosync.md) | 部分完成 | N10、N12、N13 |

M1/M2/M6/M10 不因全产品 D5 未签字反向变成未实现。M3/M4/M5/M7/M8/M9/M11 的 partial 来自原计划自己的安装/操作/运行条件，不是泛泛要求每份计划重跑 D5；已合并成安装托盘、Settings 同步、下钻点击、窗口/单实例/自启、自动同步五组。

## 归档规则与维护

- [archive/implemented](archive/README.md)：原工程及自身验收已闭合，公共产品验收另记。
- [archive/partial](archive/README.md)：实现或验收有未闭合项，旧记录保留，责任转入唯一新计划。
- [archive/superseded](archive/README.md)：被较新用户需求/方案取代，不按旧设计重新实现。
- [D5 清单](d5-acceptance-checklist.md) 是 N12 的发布附属清单，保留旧产物结果，不是另一份 active 计划。
- 后续只更新新计划的任务与证据，并回填对应历史头部。不得把历史“待验/active/完成”直接当当前状态。

其他工具适配器、自动更新、DuckDB、多设备 CCS 等没有本期实施排期；研究文档不自动变成开发任务。旧截图补造、旧 CLI/内置价、代理关系、项目拆库和自动 CCS 同步不再执行。
