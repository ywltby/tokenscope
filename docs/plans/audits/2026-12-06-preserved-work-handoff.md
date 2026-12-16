# 保留分支与工作树整合：暂停交接

记录日期：2026-12-06。第 1–7 节保留暂停时的现场与未决事项，第 8 节是首次恢复记录，最新复核见第 9 节。**P1 仍阻断原生验证与交付，未提交、未推送、未合并、未发布。**

## 1. 目标与当前现场

用户先要求核对本地/远程分支并清理完全过时的分支，随后要求：将工作树和分支中的有效内容整合到主工作树的新分支。最后明确要求停止执行，整理进度、记录问题并提供交接提示词。

- 仓库与主工作树：`C:\Users\admin\Desktop\项目\tokenscope`。
- 当前分支：`fix/integrate-preserved-work`。
- 建分支基线：`main` / `origin/main` 的 `c0a7083851b4a1de606891a51b60054357fa745f`。
- 当前分支没有本轮新提交，改动留在工作树和暂存区。部分文档已暂存，部分暂存后又修改；代码主要未暂存，若干新增测试和平台文件仍未跟踪。恢复时先检查差异，不要 reset、checkout 覆盖或批量清理。
- `mygo.json` 已由版本工具从 `0.12.0` 递增到 `0.12.1`，`release-change.json` 同步；不代表发布，也不要无故再次加版本号。
- 原工作树未修改。此前对五个有未提交内容的原工作树做过哈希复核，确认与备份一致。新分支没有推送。
- 暂停时已停止仍工作的两个协作代理。第三个代理已完成。没有继续运行测试或实现指纹顺序修复。

执行计划：[本轮整合计划](../active/2026-12-06-preserved-work-integration.md)。逐文件来源映射：[来源台账](2026-12-06-preserved-work-sources.md)。

## 2. 前一阶段已完成的清理与备份

此前按授权删除了 7 个本地分支、44 个远程分支，核对主分支和标签未变。保留有差异的 `docs/roadmap-v071`、`fix/collect-interval-refresh`、`fix/test-temp-cleanup` 及 `main`；本轮另建整合分支。此处是先前阶段记录，不要求恢复工作时重复删除。

- 清理前备份：`.git/branch-cleanup/20261206-222412/`，含已验证的 `before-cleanup.bundle`、清单、删除记录和验证结果。
- 整合前备份：`.git/integration-backup/20261206-222934/`，含已验证的 `before-integration.bundle`、`manifest.json`、各工作树补丁、未跟踪文件副本与 SHA-256。
- `target/ss` 已保留在 detached HEAD `6d5db75`，文件未改。
- `tokenscope-ag05-30aa195510/repo` 已不存在，仅有过期 worktree 登记；其提交 `a7081ea` 已在主线。不存在的未提交文件无法声称已恢复。

## 3. 已写入当前工作树的内容

| 范围 | 已实施内容 | 当前边界 |
|---|---|---|
| 采集间隔设置 | 保存后允许新读取刷新基线；失败后独立补读并保留错误；过期基线下最终选择仍可保存；空闲同值重选不清错；修正跳过保存决策的锁边界 | 产品改动在 `internal/app/controller/settings.go`，回归在新增 `collect_interval_test.go`；定向测试通过，完整门禁未跑 |
| 回收身份 | 创建时捕获 64 位卷标识、128 位文件标识及创建时间；跨 Go/Python 用三个十进制字符串交接；锁前后、长路径检查和 Shell 交接复核身份 | 目录句柄保护到 Shell 入队，释放后进入 `PerformOperations`；不能声称已证明整个执行期无竞态。没有移植旧改名暂存方案 |
| 验收证据 | 失败、待验、中断及回收前证据写入失败时保留夹具；证据独占创建并同步；回收前预留并同步 `cleanup.json`，同一句柄更新最终状态 | 回收后的最终记录写入失败只能记为未确认，不能声称夹具仍在原处。另有第 5 节顺序缺口尚未修复 |
| 独立证据判定器 | 新协议要求从证据源同目录读取 `cleanup.json`，核对夹具、三段身份、状态和错误；拒绝缺失、伪造来源、路径逃逸和未确认状态；保留旧协议兼容 | 定向 Python 测试通过；独立代码审查暂停中断 |
| 历史模型回归 | 五类历史污染模型热重播；文件移位后保留历史模型并由新证据纠正；模型/根登记失败事务回滚、关闭重开及幂等 | 新增 `internal/core/history/antigravity_preserved_work_test.go`；未改生产历史逻辑 |
| 五来源身份与设置验收 | 总请求 21、共享项目 14、五应用、AG 四桶 110/38/5/26、未知费用 nil、精确金额；来源设置重启前后确认 AG 开关及隔离生效目录 | `internal/e2e/scenarios_identity*`、`scenarios_ui_sources*`；来源场景断言通过但 suite 失败 |
| CCS 精度回归 | 精确→旧舍入文本→原位修复；覆盖边界不移动；中间请求保留；汇总 11 请求与四桶 1200/120/240/360；再导入不增 generation，来源字节不变 | `internal/core/integration_test/port_ccs_decimal_rounds_test.go`；定向包测试通过 |
| 文档 | 恢复 1585 行 Go/MyGo 迁移历史及固定历史链接；补 v0.7.1 历史运行记录；修复 BEL/CR 损坏；恢复纠错备份自动清理待办 | 备份清理只是未排期待办，没有新增自动删除行为；历史成功记录不替代当前验收 |

旧 Rust/JS 产品逻辑已在主线祖先中存在，Go 实现已有等价部分不重复搬入。本轮补的是缺少的组合回归和仍有效的行为。临时补丁副本、构建产物、真实会话和旧栈没有作为产品重新引入。

主要回收相关文件：`scripts/windows_recycle_target.py`、`run_go_tests.py` 及对应测试，`internal/e2e/harness.go`、`harness_test.go`、`evidence.go`、`recycle.go`，新增 `recycle_identity_windows.go` / `recycle_identity_other.go`、`scripts/test_recycle_identity.py`。完整清单以 `git status --short` 为准。

## 4. 已有验证证据及未执行项

本机证据目录：`qa-artifacts/preserved-work-20261206/`，被 Git 忽略，保留原记录。

| 验证 | 已取得结果 |
|---|---|
| 最终定向 Go 三包包装器运行 | `affected-tests.log`：controller 0.518s、e2e 13.961s、integration_test 102.383s 全通过；本轮隔离临时根回收站收据已核对 |
| 历史库回归 | 此前 history 包测试通过，21.280s；首轮合成时间戳错误已修正，不能将首轮失败算成通过 |
| Python 定向回归 | 回收身份 5 项、runner 5 项、Windows 回收 21 项通过；证据判定器先出现 37 个预期断言失败，修复后 25 项通过 |
| 文档与静态检查 | 暂停前的文档检查、版本工具 `--check`、build inputs 检查及 diff 空白检查通过；本次暂停文档仅 UTF-8 回读，未重新执行门禁 |
| 受控原生构建 | `build/build-record.json` 已登记本地脏工作树构建；二进制为 `build/acceptance/tokenscope.exe` |
| 原生来源场景 | 场景断言通过、两次进程退出码 0；suite 因真实目录指纹不一致失败，详见下节 |
| 完整门禁 | **未运行**：完整普通/acceptance、race 两模式、完整脚本和 PowerShell 契约等不能写成通过 |
| 原生身份场景及全套原生场景 | 本轮新增断言的 `ui-identity` 原生执行尚未完成，未跑本轮全部 19 场景 |
| 提交与推送 | **未执行**；有未解决验证失败，且用户已要求停止 |

构建 SHA-256：`5176fdf9769024c116adccb093cc8992c35218c7adfc492d9a28210f9bf9b159`。构建记录 `source_commit` 是基线 `c0a7083`，`tree_clean: false`，只代表本地工作树验收，不能冒称最终提交或 CI 构建证明。

## 5. 未解决问题

### P1：真实目录前后指纹不一致，根因未知

执行过的命令：

```powershell
go run ./cmd/native-acceptance --scenario ui-source-paths --build-record qa-artifacts/preserved-work-20261206/build/build-record.json --out qa-artifacts/preserved-work-20261206/native-sources
```

- 套件证据：`native-sources/evidence.json`；日志：`native-sources.log`。
- 场景证据：`native-sources/ui-source-paths/evidence.json` 与同目录 `cleanup.json`。
- 套件 `status: failed`，场景 `ui-source-paths: passed`，错误 `real TokenScope data fingerprint changed`，`real_data_untouched: false`。
- 前摘要：`191361393ac66f9a06ea042670b96d4fbe3b031500f0d90ec9a9358fabf27102`。
- 后摘要：`797a6079b874de9a3f28c16774b79e35ed83037ca11ce45285e1e5842f01abae`。
- 运行约北京时间 2026-12-06 22:48:15–22:48:24，清理记录为 `2026-12-06T14:48:24.2537485Z`；两个启动进程退出码均为 0，启动日志为空。
- 用户明确回复：**当时没有使用 TokenScope**。不得归因于用户同时操作。
- 运行期间并行执行了定向 Go 三包测试，但目前没有证据表明并行测试导致了变化。

已经检查：测试包装器注入合成 HOME/USERPROFILE/LOCALAPPDATA/APPDATA；普通测试未带 acceptance 标签；新增测试写入来自隔离临时根；controller 使用内存替身；native childEnv 清除并重设用户路径，产品 `cfg != nil` 时业务路径及 MyGo 用户数据/缓存/临时目录由隔离根派生。事后未发现仍运行的 `tokenscope.exe`。

`Fingerprint` 含相对路径、mode、size、mtime 和文件内容摘要，**不含 atime**。普通读取改变访问时间不能解释失败。现有证据仅保存整树前后摘要，没有条目差异，无法定位变动文件或写入者。暂停前只进一步查看了真实目录文件元数据，未读取业务库/日志正文、未改动真实目录，尚未得出根因。

必须保留首次失败证据；不得绕过真实数据指纹保护或用复跑成功代替解释。如需增加诊断，应先明确最小方案、脱敏范围及真实数据访问边界，不将业务正文或真实 agent 日志入库。

### P2：保护检查晚于夹具回收

多数场景的真实目录指纹复核位于 `Run` 的延迟收尾中，晚于 `c.run` 的回收。只有 `ui-single-instance` 在场景内另做检查。因此本次 suite 检查失败时，场景夹具已回收，`cleanup.json` 为 `recycled`。

这是独立的证据保留缺口，不能解释 P1，也不能用于改判 P1 通过。暂停前刚安排在 `harness.go` / `harness_test.go` 中先补合成失败回归，再将检查安排在子进程退出后、回收前，同时保留最终 suite 检查。用户随即要求停止，代理已中断；暂停核对的差异中尚无该修复或对应回归，**不要当作已完成**。

### P3：审查与完整验证未结束

新清理证据判定器的独立审查在暂停时中断，未收到完整审查结论。整套提交门禁还没执行。回收实现仍有明确边界：保护句柄在 Shell 执行前释放，不能声称已证明后续整个窗口无目录替换竞态。旧分支改名暂存方案与现行禁止改名搬运约束冲突，未照搬。

## 6. 恢复后的建议顺序（当前不要执行）

1. 阅读 `AGENTS.md`、`CLAUDE.md`、本记录、实施计划和来源台账，核对当前分支与工作树差异，保留现有改动和证据。
2. 从 P1 的首次失败证据继续定位，避免无解释重跑；核对用户已确认未同时使用。调查过程中保持真实数据保护，不改真实数据目录。
3. 为 P2 写最小合成红灯回归，再修复回收顺序；完成独立代码审查，核对 P3 边界和清理证据消费者。
4. 根因解释及必要修复具备后，再按隔离驱动安排受控原生验证，使用新的唯一证据目录；保留首次失败。
5. 按 CLAUDE.md 执行所需完整门禁，更新文档状态。Go 测试必须经 `python -B scripts/run_go_tests.py` 包装器；禁止裸 `go test`。
6. 只有用户恢复执行、全部必要验证通过且阻断解除，才按问题类别串行暂存明确路径、提交并推送当前分支。不要跳过钩子，不推 main，不自动合并或发布。

## 7. 可复制的交接提示词

```text
请继续 C:\Users\admin\Desktop\项目\tokenscope 的保留分支/工作树内容整合任务。

先读 AGENTS.md、CLAUDE.md，以及：
- docs/plans/audits/2026-12-06-preserved-work-handoff.md
- docs/plans/active/2026-12-06-preserved-work-integration.md
- docs/plans/audits/2026-12-06-preserved-work-sources.md

目标是在主工作树的新分支 fix/integrate-preserved-work 中整合有效内容，不合并到 main。当前基线 c0a7083，工作树版本已升至 0.12.1；已有代码、回归和文档改动，部分暂存、部分未暂存及未跟踪，没有本轮提交或推送。请承接现场，不重做已完成整合，不覆盖改动，不清理原工作树。原分支及未提交内容备份在 .git/integration-backup/20261206-222934/。

优先处理交接记录的 P1/P2/P3。P1：ui-source-paths 场景断言通过，但套件真实目录前后指纹不同；用户确认当时没有使用 TokenScope。原因未知，不能归因于并行测试或用复跑碰绿替代解释，首次证据在 qa-artifacts/preserved-work-20261206/native-sources/。P2：指纹检查晚于场景夹具回收，尚未修复；先补合成失败回归，再让保护检查在进程退出后、回收前完成，保留 suite 最终检查。P3：清理证据校验器独立审查未结束，完整提交门禁尚未运行。

真实业务与 agent 数据不得被测试写入，不读业务正文作测试；保留首次失败证据。所有文件用 UTF-8，清理只能进 Windows 回收站，Go 测试必须使用 scripts/run_go_tests.py。完成必要调查、修复、审查和验证后再按项目规则串行提交并推送当前分支，不跳过钩子，不推 main，不擅自合并或发布。请先简要汇报接手核对结果，再继续处理最先阻断的问题。
```

## 8. 恢复后的调查与修复

- 基线、版本与暂停记录相符。原暂存区和原工作树未被覆盖。首次失败的套件和清理证据没有改写，SHA-256 分别为 `9f627fa8097a182c9ba0e3406e8c446900acf985166ca315233359d6ebed32b9`、`4ec46aafb13e8249a07fe82fa038e50fe6d69f821b69303ca5ca5948bfaa4838`。
- **P1 未归因。** Windows 进程创建记录对应北京时间 22:48:15 与 22:48:21 的两次验收启动。场景证据写于 22:48:23，清理收据写于 22:48:24，套件证据写于 22:48:43。22:48:10–22:48:30 的文件访问审计查询没有记录可用于归因。只读 NTFS USN 取证覆盖 22:47–22:50，对真实业务目录及其当前 125 个条目按文件 ID 匹配窗口内 30,115 条记录，没有匹配。未记录的变更、当时不可重建的观察差异不能据此排除。
- 同一次只读流式哈希分别使用逐路径 `Lstat`、目录枚举及直接句柄的元数据，不解析、不落盘业务正文，不输出路径或逐项内容摘要。逐路径与句柄快照均精确重建首次验收的后摘要。目录枚举只在一个条目的元数据上不同，但三个结果都不等于首个前摘要。本次没有查到造成首次前摘要差异的具体条目或写入者，不能以目录枚举差异代替根因。脱敏输出在本机 `qa-artifacts/preserved-work-20261206/p1-usn-readonly.log` 与 `p1-fingerprint-readonly.log`。
- P1 仍阻断原生验证与交付。若需再捕获故障，先为受控运行记录各检查边界的脱敏变化类型和同轮可关联的条目标识（不输出路径、正文或可跨轮反查的逐项摘要），并收集同窗口的系统级文件变更证据。一次正常观测不能改判首次失败。
- **P2 修复。** 主场景、子场景和独立的负向预检在管理的子进程停止后验证真实目录基线；检查失败纳入场景失败证据，夹具留在原处，套件最终复核保留。合成场景与子场景先因提前回收而报错，再通过。负向预检的门禁接线也有独立先红后绿的契约回归。
- **P3 审查。** 现行 Go 与 CI 门禁强制新清理收据。兼容读取只接受未带新协议字段的旧证据，不能靠删除单个引用降级；收据必须是同目录固定文件，状态与待验项和保留路径同时一致。覆核了非布尔托盘观测和非法状态的反例。清理目录保护仍只到 Shell 交接，不能声称覆盖整个回收窗口。
- 本地完整提交门禁通过（退出码 0），包括 438 项 Python 测试、PowerShell 契约、Go 普通与验收两种构建、普通与验收两种测试及对应竞态测试、静态检查、SQL、翻译和构建输入清单。四轮 Go 测试的隔离临时根均有已核实的回收站条目。日志在本机 `qa-artifacts/preserved-work-20261206/resume-full-gate-final.log`。使用独立 Git 索引取证，原暂存区未改动。此门禁不等同于原生实窗验收，P1 阻断仍在，未提交或推送。

## 9. 2026-12-07 复核补强

本节新日志均在本机 `qa-artifacts/preserved-work-20261206/`，不覆盖前次日志和 `native-sources/` 的原始证据。

- **P1 仍未归因。** `p1-usn-full-20261207.py` 从本次查询首 USN `0x796000000` 开始，对全部留存记录按条目与父目录 ID 匹配，并用内存中的父子关系纳入历史后代。解析 318,800 条，无损坏行。本次北京时间实际覆盖 **2026-12-06 23:33:30 至 2026-12-07 01:08:05**，匹配 0 条。日志已卷绕，不覆盖 12 月 6 日 21:45–23:25，不能排除长持句柄在窄窗外产生的合并写入。此结果不改变首次失败结论。见 `p1-usn-full-20261207.log`。
- `internal/e2e/fingerprint.go`、`fingerprint_diagnostics.go` 与 `harness.go` 在原有一次只读散列中收集快照差异，继续比对整树摘要，仅在不一致时输出边界、`added` / `removed` / `metadata` / `content` 和同轮随机密钥派生的匿名条目标识。路径、正文、逐项哈希和密钥均不落盘，读错只报非敏感诊断。某边界失败后，即使终审读回原摘要，也不会宣称整轮数据未变。定向日志为 `20261207-p1-red.log`、`20261207-p1-green.log` 与 `20261207-review-edge-red.log`、`20261207-review-edge-green.log`。
- **P2**：`internal/e2e/scene_budget.go`、`harness.go`、`session.go`、`preflight.go`、`recycle.go` 和 `cmd/native-acceptance/main.go` 分离执行与保护阶段。父场景暂停自己的预算等待子场景，返回后恢复剩余时间；每个子场景都有独立的 `--timeout` 限额。保护哈希使用外层上下文，取消或超时不放行回收。进程退出确认后才取退出状态或核对保护指纹；无法确认则记录失败并保留夹具。若回收助手已启动后才收到取消，不能保证 Shell 未接手，按未确认记录。负向预检的合成运行时回归只证明实际夹具处理接线，不替代真实验收程序的三次拒绝启动。见 `20261207-p2-red.log`、`20261207-p2-green.log` 和上述复审边界红绿日志。
- **P3**：`scripts/check_native_single_instance_evidence.py` 与定向测试新增残留 `retained_fixture` 标记和畸形数组的阻断，`harness.go` 将空证据列表编码为 JSON 空数组。部分历史 Go 产物只有 `retained_fixture` 或把空集合写成 `null`，按本轮规则也拒绝放行，不改写旧产物。Go 与 CI 现行入口的 `--require-cleanup` 未放宽。红灯见 `20261207-p3-red.log`、`20261207-p3-shape-red.log` 和 `20261207-p3-wire-red.log`。Python 3.12.13 的证据与回收相关契约 76 项通过，见 `20261207-p3-green-py312-final.log`；Go 生产者绿灯见 `20261207-p3-wire-green.log`。
- **交付仍阻断**。不重新运行原生场景来替代归因。后续若做受控复现，须用新证据目录并同步采集系统级只读变更记录，不将一次正常结果计作首次故障解释。
- 首次全门禁在既有原生构建契约的源码断言处红灯，见 `20261207-full-gate.log`。该断言绑定了已移除的局部上下文变量名。修正 `scripts/test_record_acceptance_build.py` 后，仍断言 `Run` 先核对构建身份再创建场景，不降低验证要求。
- 新一轮完整提交门禁退出码 0，见 `20261207-full-gate-final.log`。441 项 Python 测试、6 组 PowerShell 检查、Go 两种构建与 vet、格式、SQL、翻译和构建输入清单均通过。普通、验收、竞态、验收竞态四轮隔离根 `tokenscope-go-kooe4zr3`、`tokenscope-go-t7fmfgzo`、`tokenscope-go-prpbz60l`、`tokenscope-go-iq7utmua` 均有已核实的 Windows 回收站收据。构建顺序契约另在 Python 3.12.13 通过，见 `20261207-p2-build-contract-py312.log`。
- 最终文档检查与首次三份证据的 SHA-256 复核分别见 `20261207-final-docs-check.log`、`20261207-preservation.log`。当前分支保持 `c0a7083`，工作树候选版本仍为 `0.12.1`。原暂存区未改动，没有提交或推送。

## 10. 2026-12-07 P1 受控原生捕获

本轮目录为 `qa-artifacts/p1-capture-20261207-101047/`。运行前没有 TokenScope 进程，且已提示取证期间不人工使用。用户允许仅重建固定验收 EXE，旧产物已在新目录中备份并核哈。受控重建的 SHA-256 仍为 `5176fdf9769024c116adccb093cc8992c35218c7adfc492d9a28210f9bf9b159`，登记和新日志均在新目录。只读基线有 125 个条目（含根），USN Journal ID 为 `0x1dca7fb81cbdf29`，First Usn 为 `0x799000000`，Next Usn 为 `0x79b1f6600`。

```powershell
$run = 'qa-artifacts/p1-capture-20261207-101047'
pwsh -NoProfile -File scripts/record-acceptance-build.ps1 -OutDir "$run/build"
go run ./cmd/native-acceptance --list
# capture.py 在每次原生调用前后采集 USN 游标；Pass 2 并行运行三包包装器。
python -B -X utf8 "$run/capture.py"
go run ./cmd/native-acceptance --scenario $scenario --build-record "$run/build/build-record.json" --out "$run/$pass"
python -B scripts/run_go_tests.py ./internal/app/controller ./internal/e2e ./internal/core/integration_test
```

后两行是捕获脚本调用的入口，不是另跑一轮。运行前后 USN 游标、实际读区间、进程名前快照与脱敏的 4688 事件保存在各轮 `*-usn.log` 和 `*-processes.json`。下表的时间为 12 月 7 日北京时间，USN 区间为左闭右开。

| 轮次与场景 | 退出码与耗时 | USN 实际记录时段与游标区间 | 记录 / 匹配 / 4688 | 场景与夹具 |
|---|---|---|---|---|
| Pass 1 `ui-source-paths` 静默 | 0 / 66.835 秒 | 10:15:00–10:16:06，`[0x79b1f6708, 0x79b22d1b0)` | 1,808 / 0 / 65 | `passed`，`recycled` |
| Pass 2 `ui-source-paths` 并发 | 原生 0 / 70.514 秒，三包 0 / 215.996 秒 | 10:16:09–10:19:45，`[0x79b231340, 0x79b534d30)` | 30,318 / 0 / 516 | 场景 `passed`，`recycled`；三包临时根 `tokenscope-go-q6rn8i0l` 的回收站收据已核实 |
| Pass 3 `ui-identity` | 0 / 104.681 秒 | 10:19:50–10:21:34，`[0x79b5365a0, 0x79b5902a8)` | 3,151 / 0 / 83 | 主场景与 `legacy-model-drill` 子场景均 `passed`、`recycled` |
| Pass 3 `ui-single-instance` | 1 / 67.249 秒 | 10:21:36–10:22:44，`[0x79b590d90, 0x79b5a72b8)` | 731 / 0 / 27 | 主窗口未进入最小化状态，第二实例未启动；`failed`，收据 `retained`，夹具确认仍在原位 |

四轮 USN 读取均覆盖请求区间，未卷绕，没有损坏行。可读的 4688 中，8 条 TokenScope 创建事件全部与原生驱动记录的 PID 对应，没有额外的 TokenScope 创建事件。4688 是进程启动证据，不能证明文件写入者。

**P1 未复现，仍未归因。** 四次套件的 `real_data_before` 和 `real_data_after` 均为 `797a6079b874de9a3f28c16774b79e35ed83037ca11ce45285e1e5842f01abae`，精确等于首次失败的后摘要。四次 `real_data_untouched` 均为 `true`，均无 `real_data_difference`。本次未观测到指纹变化，不改变首次失败结论，也不是全套原生验收。

单实例是本轮另一个失败。单独运行 `check_native_single_instance_evidence.py --require-cleanup --json` 返回 1，`verdict=blocked`、`ac10_conclusion=none`，不是允许的部分验证。原始场景证据、夹具和 `pass3-single-instance-adjudication.log` 保留，未重跑或清理。后续可先调查最小化失败，或经确认安排同窗口的进程级文件 I/O 跟踪后再尝试 P1 受控捕获。

本轮只新增取证产物和文档，未改业务或测试代码，未提交、推送、合并或发布。最终独立索引文档校验和首次证据、原索引的复核分别记录在 `final-docs-check.log` 和 `preservation.log`。

## 11. 2026-12-07 ui-single-instance 受控观测

本轮目录为 `qa-artifacts/single-instance-diag-20261207-110416/`。针对 §10 中 `ui-single-instance`（PID `19928`、`HWND 94444660`）在第二实例尚未启动时即从最小化恢复的失败，使用外部高频只读采样（2,363 个样本，中位间隔 30.65ms，最大间隔 64.98ms）与 WinEvent 钩子做了受控观测；按用户决定**暂不继续深挖，原失败与本轮观测一并记录保留**。

| UTC 时刻 | 观测 |
|---|---|
| `03:05:50.194Z` | 主进程 PID `20656`（`0x50b0`）启动；可见主窗口为 `HWND 10553904`（类 `MyGoWindow`，标题为 `TokenScope`）；隐藏辅助窗口 `MyGoApp`（`219159350`）标题非 `TokenScope` |
| `03:05:55.870Z` | `HWND 10553904` 进入最小化（`iconic=true`），前台切至 `WindowsTerminal.exe`；`03:05:55.880Z` WinEvent 捕获同一句柄 `minimize-start` |
| `03:05:56.029Z`–`03:05:57.181Z` | `state` 助手（`pwsh.exe` `0x8bb0`）运行期间 38 个样本中，`Find` 与 `FindAny` 均仅选中 `10553904`，且始终保持最小化 |
| `03:05:57.209Z`–`03:05:57.275Z` | 第二实例 PID `17880`（`0x45d8`）启动并以退出码 `0` 退出 |
| `03:05:57.282Z` | 同一 `HWND 10553904` 恢复并回到前台（`03:05:57.326Z` WinEvent 捕获 `minimize-end`） |

- **结论：未复现提前恢复；§10 原失败仍属「证据不足，未能唯一归因」。** 本轮窗口一直最小化到第二实例启动后才正常唤醒，与 §10（第二实例未启动即恢复）明显不同；本次排除了本轮的句柄歧义，但不能倒推解释原失败，也不改判 §10 失败为通过。
- 本轮场景退出码 `0`，耗时 `72.075` 秒，收据 `recycled`（夹具已回收）。严格收据裁决（`adjudication.json`）返回 `allowed=true`、`verdict=partial`、`ac10_conclusion=none`（`failed=[]`、`pending=[]`、`primary_icon_positive_observation=true`、`verification_complete=false`），**不代表完整 AC10 通过**。
- 同窗口 USN 完整覆盖北京时间 `2026-12-07 11:05:29`–`11:06:41`（`[0x79bd29918, 0x79bd4b438)`，Journal ID `0x1dca7fb81cbdf29`，未卷绕，无损坏行），共 `1,114` 条记录，保护目录（125 项）匹配 `0` 条；`real_data_before` 与 `real_data_after` 均为 `797a6079b874de9a3f28c16774b79e35ed83037ca11ce45285e1e5842f01abae`（`real_data_untouched=true`）。P1 仍未归因。
- **暂不修改产品代码，也不添加重试或额外等待。** 若后续再次出现“第二实例未启动即恢复”，优先捕获恢复消息来源；若证实助手命中不同同名 `HWND`，再补双同名窗口红灯回归修正脚本并保留真实最小化失败断言。
- 关键证据：`state-transitions.jsonl`、`timing-check.json`、`relevant-process-lifetimes.json`、`adjudication.json`、`usn.log`、`summary.json`、`preservation.log`。原留存夹具（原路径 `target/_g/e-2370345909`，2026-12-09 已同盘归档至 `qa-artifacts/retained/e-2370345909`，NTFS 身份不变、原始 `cleanup.json` 与日志未改写）、首次三份 P1 证据与原 `.git/index` 均保持原样；未改业务或测试代码，未提交或推送。

## 12. 2026-12-07 用户裁决与分支交付授权

- 用户确认将 **2026-12-06 P1 首次指纹不一致**与 **2026-12-07 §10 的 `ui-single-instance` 首次提前恢复失败**作为历史未归因记录永久保留。此裁决只解除本地提交推送的阻断，授权按问题类别串行提交并推送 `fix/integrate-preserved-work`，不授权自动合并 `main`、打标签或发布。
- 两次历史失败都不改判为通过或已解释。后续未复现只代表对应观测窗口的结果，不替代远端 CI 的 `gate` 和 `native-ui` 必需检查，也不宣布完整 AC10 已通过。
- §10 的静默来源、并发来源、身份和单实例四次调用，加上 §11 的单实例定向观测，共五次受控 USN 夹心抓包。五次请求区间均完整覆盖、未卷绕，保护目录匹配均为 0。每次前后整树指纹都为 `797a6079b874de9a3f28c16774b79e35ed83037ca11ce45285e1e5842f01abae`，等于 P1 首次失败的后摘要。§10 的单实例仍保留失败，§11 的严格裁决仍为 `partial`、`ac10_conclusion=none`。
- 两处本地受控取证目录为 `qa-artifacts/p1-capture-20261207-101047/` 与 `qa-artifacts/single-instance-diag-20261207-110416/`。P1 首次证据仍在 `qa-artifacts/preserved-work-20261206/native-sources/`，单实例首次失败的隔离夹具现位于 `qa-artifacts/retained/e-2370345909`（原路径 `target/_g/e-2370345909`，2026-12-09 同盘归档，原始 `cleanup.json` 未改写）。证据和夹具不纳入 Git 提交。
