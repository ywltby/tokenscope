# 用量采集、历史纠正与原生界面修复计划

> **2026-12-13 归档复核**　12 项修复和本地验收已完成。下方执行记录列出每项反例、对应提交、复验结果和限制。发布、安装与真实跨系统验收单独跟踪。

**目标**　修复 12 项审查发现，让相同来源在增量读取、重启、强制重扫和新库冷扫后给出一致的请求、四桶、项目和费用。让汇总、明细、设置与实际入库状态能够互相核对。

**架构**　适配器判断来源语义，历史层按证据裁决冲突并在事务内写入。采集服务协调刷新与诊断，查询层提供费用和互斥四桶，界面只转换展示口径。Windows 标题栏与客户区绘制分开验收。

**技术栈**　Go、SQLite / sqlc、MyGo Native UI、Windows DWM、Python 隔离测试入口。依据[项目约定](../../../../CLAUDE.md)、[统计口径](../../../stats-semantics.md)、[界面设计](../../../../DESIGN.md)和[上轮验收](../../active/2026-12-11-source-read-followup.md)。

---

## 执行记录

**结论**　`06a5671` 完成本地复验。七个指定场景分别通过，`all` 的 20 个常规场景通过，39 项交互契约均有实窗证据。两次整合中发现的设置保存错误与行费用取证超时分别留存。旧库证据不足时保留原值，单实例 AC10 与 N12 仍开放。

[来源和历史](#来源和历史) · [设置与诊断](#刷新和来源状态) · [费用和图表](#表格费用和图表) · [标题栏和背景](#windows-桌面与客户区) · [设置保存错误](#首轮整合验收失败与补修) · [行费用取证](#第二轮整合的行费用浮层) · [最终回归](#补修后整合提交的回归验证) · [本地门禁](#本地门禁与版本) · [实窗结果](#同版受控实窗)

**范围**　双来源工作树从计划提交 `ce57a3b` 开始，确认 `3812c3a` 是祖先。界面工作树以 `054c01d` 加原有修改为基线，保存开始时 33 个文件的副本和暂存差异。标题栏两次诊断和界面树最终验收的构建记录均指向 `054c01d`。此后该分支另有 `19c96c5`，只更新 `docs/plans/README.md`，未带入本次整合。第 8–10 项在两棵树用相同样本验证，界面树以 Go 覆盖文件加载测试与候选改动。第 11–12 项先在界面树定位，再按文件和功能移植。交付分支保留七个应用、隐私修订 8、设置格式 5 和开发版本 0.13.0。

**复核方法**　常规和竞态测试均通过隔离入口。使用手写日志、独立 SQLite 历史库及受控验收目录。第 2、3 项共用 ZCode 修订，第 4、5 项共用 Claude Code 修订。每组分别保留失败样本，按共同的修复原因合并提交。下列日志名相对于双来源树的本地 `qa-artifacts/usage-ui-cc719cd2110b474194f47878441b5e49/`。该目录的 `evidence-index.md` 提供关键截图、日志和失败现场的本机链接。本地截图、数据库和构建产物不随代码提交。

### 来源和历史

| 编号 | 首次失败 | 修复与同样本复验 |
| --- | --- | --- |
| 1 · `551caa8` | `A-red.log` 中新库和带旧检查点的库都出现两个反例。强响应重复计为 2 次 / 210，压缩请求漏计为 0 次 | `A-green-2.log` 和 `quota-2.log` 中两例都是 1 次 / 105，普通输入、输出、写、读为 70、5、10、20。新响应或新 turn 仍为 2 次 / 210。重启、强扫、连续通知、非法时间、非匹配计数、额外同量请求及旧弱来源转移均复验。 |
| 2 · `f74127f` | `B-red.log` 和 `B-red-upgrade.log` 中 CodeBuddy CLI 只剩 7，ZCode 丢失独立请求 | `B-green-1.log` 中正逆序、旧修订、二次采集和重启分别收敛到 2 次 / 17 和 1 次 / 100。不可用的主模型回退到有效备用，否则保留未知模型。无效候选在排序前拒绝，未完成行仍可续读。 |
| 3 · `f74127f` | 空串写成 NULL，变更会话后 15 误降为 4。`B-legacy-revision-red-2.log` 还复现等量冲突漏报 | 空串、NULL 和字面 `"NULL"` 在账本、历史和清单中分别核对。两种互换顺序均保留 15 并报冲突，同会话允许降至 4。仅存在位变化、多库和重启通过。旧 NULL 需要原始项目与完整观察佐证。`B-legacy-notice-red.log` 对应的双语提示由 `B-ui.log` 验证，清单脚本 51 例通过。 |
| 4 · `dc0623a` | `C-red.log` 中 a→z→m 分轮取 `C:/m`、5/5、0.000015 USD，冷扫取 z。数值行 9→10 仍取 9 | `C-green-1.log` 验证 6 种顺序，同批、分轮、重启、强扫和冷扫均为 1 次、`C:/z`、7/3、0.000013 USD。第 10 行胜出。较新观察可下调，旧观察不覆盖。项目筛选恰好 1 条。原行键稳定，胜出来源与事实同时提交。 |
| 5 · `dc0623a` 和 `03f68c3` | `C-red.log` 中先 z 后 a 的强扫仍归 z。仅共享流式中间值也会误合并。`C-fork-extended-red.log` 和 `C-late-rep-red.log` 分别复现多行分叉漏计和新代表与终值同时到达时沿用旧费用 | 正逆序和冷扫都归 a、`C:/a`、1 次 / 10。无 UUID、不同分档、独立请求及终值不同均分开。三会话中部分分叉后有 2 次 / 20、0.000028 USD，共同推进且新代表 a 到达则为 1 次、5/5、0.000015 USD。`C-fork-extended-3.log` 中 6 个顺序样本逐库核对有效副本别名数。 |

**纠错边界**　`C-legacy-red.log` 记录了旧库纠错和备份未按预期生效的失败。`B-atomic.log`、`C-both-4.log`、`C-extended-green.log`、`C-fork-atomic-1.log`、`C-fork-links-1.log` 及 A–C 组覆盖备份拒绝、中断回滚、重新打开、重试和冻结查询。备份失败时无破坏性写入，回滚不推进事实、来源、别名、胜出证据和检查点。重试后旧查询继续读旧快照。原始记录缺失、来源停用或不稳定都不能用来删除历史。Codex 的旧弱行无法穷尽来源时保留并在文件登记中留痕。ZCode 旧 NULL 缺少独立证明时无法反推空串。Claude Code 的旧摘要无法证明项目和缓存写分档，旧会话矛盾或 CCS 关联无法分派时保持原值并提示。

**修订范围**　Codex、CodeBuddy CLI、ZCode 分别使用 `codex-quota-v1`、`codebuddy-v4` 和 `zcode-ledger-v3`。Claude Code 在项目映射修订后追加 `claude-terminal-v1`，第 4、5 项只重读一次。ZCode 保留历史代际复核。全局解析修订 7、历史解析修订 3 不变。A、C 组首次修复后仍有金标上下文差异，逐条核对并登记 1 处 Codex 和 7 处 Claude Code 修订，保留原始输入和 Rust 对照哈希。按查询源重新生成 sqlc 并核对差异。

### 刷新和来源状态

| 编号 | 首次失败 | 修复与复验 |
| --- | --- | --- |
| 6 · `598e2c8` | `D-red.log` 中采集轮次 2→2，设置页仍为 1 文件 / 6 请求，隐藏的汇总查询处于等待状态 | 当前启用来源按手动触发排入串行采集。完成后从同一只读快照读取 2 文件 / 7 请求。启动、定时、重扫和导入后异步更新。重扫成功但计数读取失败时只重试读取。验证在途点击、合并、停用和重新启用、应用筛选、取消及关闭，打开设置未启动 CCS。无定时循环的运行时夹具验证纯手动动作，另在实窗首次 60 秒定时前完成同一操作。 |
| 7 · `58722a6` | `D-red.log` 中恢复目录后请求 6→7 或维持 6，当前警告清空而两页仍报路径错误。`D-7-async-red.log` 和 `D-7-overlap-red.log` 复现独立检查穿插及迟到覆盖 | 逐个数据目录及实际检查的应用核对来源，只在变化时通知。没有新通知的同一应用检查重叠且结论冲突时最多补查一次。恢复后两页均显示 1 个可读 CodeBuddy CLI 文件。其他应用告警、ZCode 运行诊断、同量情况下的查询 ID、代际、翻页与滚动锚点分别核对。 |

`D-counts-red.log` 还复现了启动和定时采集后设置页计数过期。第 6、7 项均重跑 D 组常规和竞态，记录见 `D-6-green.log`、`Dr-6-green.log`、`D-7-green.log` 和 `Dr-7-green.log`。第 6 项中间构建 `b9f2c5810b82388099e0f3a7e1d1913c3de9b382f4130756597fc9223566dba3` 的 `ui-refresh` 从启动到看到 2 文件 / 7 请求为 1,654 ms。滚动 24 小时的请求数随真实时钟从 2 降至 1，切回全部时间恢复为 2。

第 7 项的 `ui-source-paths` 首次构建 `da686ae7…` 在 `qa-artifacts/usage-ui-81b20576ed5e43cca601a68aa33c9d32/` 保留失败树、截图和日志。设置已恢复，汇总已有 7 条请求，驱动却等待折叠通知消失而超时。展开后两项分别是独立的 ZCode 缺库和缺价。另在 `D-7-frozen-notices-red.log` 复现了无用量变化时查询中两条旧路径告警仍被显示。修复后按警告所对应的来源和过滤后序号确定显示归属，保留原始查询、其他根下的错误和文字恰好相同的独立告警。`D-7-frozen-notices-1.log`、`D-7-frozen-green.log` 和 `Dr-7-frozen-green.log` 均通过。

构建 `b585b5cdacbacdfc9e0607d66e3b38a1f5e2b54f41ec6d3a0424d4908e683bea` 在 `qa-artifacts/usage-ui-c8c718918aeb4563af6110aab352ab14/` 的 `ui-source-paths` 中展开两页通知，逐项核对。6→7、405→405 两组的 CodeBuddy CLI 告警均清除，仍保留 ZCode 缺库和缺价。第二页同一行在表内的纵坐标为 86.7886 和 86.7891，后续页可继续读取。含 ZCode 反向恢复在内的 5 个主子案例和 2 个交互契约通过，6 次应用退出码均为 0。

### 表格、费用和图表

| 编号 | 首次失败 | 修复与复验 |
| --- | --- | --- |
| 8 · `555953a` | 两树 `E8-column-red.log`、`E8-column-red-base.log`、`E8-red-group.log` 和 `E8-red-group-base.log` 中汇总为 1200 或 1260，明细和日汇总仅为 200 | 200 普通输入、1000 命中、40 输出，两表输入均为 1200，总量 1240，命中率 83.3%。加 60 分档写入，两表输入均为 1260，总量 1300。无缓存、超过 uint64 的 18446744073709551618、复制、可访问文本和行下钻均复验。查询与计费仍用互斥四桶。 |
| 10 · `604c074` | `E10-red.log` 复现空图、重复数据行及真实「合计」导致同父键冲突。`E10-red-base.log` 复现按文字删除真实模型 | 通过内存中的结构标记区分尾合计，原始 Groups、Totals 和 JSON 形状保留。四维度核对空、单组、多组。真实模型「合计」与本地化页脚共存。键盘、鼠标、滚动、缩放、深浅主题和语言切换均保持筛选语义，渲染错误直接令测试失败。 |
| 9 · `92574c1` | 两树 `E9-query-red.log`、`E9-query-red-base.log`、`E9-red.log` 和 `E9-red-base.log` 中只有输出单价时，7 个未定价输入的请求及无贡献的卡片均误示 `$0.00`。日行在前的混合费用和缓存零价披露另有反例 | 空范围显示「—」。全无价显示「未知」及缺项 7。明确免费显示 `$0.00`。有 3 个已定价输出时显示 0.000006 USD 小计并保留 7 个缺项。复核卡片、两表、日行和费用浮层，区分仅 CCS 日汇总、混合来源、来源零值、缓存按零估算及极小非零金额。 |

第 8 项在两树的 `E-8-green.log` 和 `E8-green-base.log` 各通过 7 个包。开发树中间构建 `463974d2a8167c4f962a23c91b6c4a6fb119330c68f5892e4042d446abc93fa6` 的 `privacy-revision7-consent` 通过。重新授权和重启后，ZCode 账本请求 A 在明细中显示 1000、100、200、300，隔离历史库仍为 500、100、200、300。

第 10 项的 `E10-footer-red.log` 还记录了旧页脚文案。中英文标题的字体度量使整张表在窗口内移动约 0.06 DIP，按表内坐标和行号精确核对。205 个模型中最后一项名为「合计」，翻过第一批再切换语言和主题，真实模型仍能下钻，页脚不可选。两树 `E10-green-base.log`、`E-10-green.log` 均通过。构建 `487c5ddd1a45b60761a539314d96ab4a53be9d037ba5f6c513e834f2e145076f` 的 `ui-system` 通过 14 项交互契约。Home 选中最大项目，四桶为 710、17、19、23。按下方向键选中次大项目。范围从 0–100 缩至 15.1549–84.8451，切页、更改主题和窗口大小后保留，点「显示全部」复位。

第 10 项首次提交检查在 `commit-groups.log` 中阻止了独立合计的 JSON 往返回归。`E10-roundtrip-red.log` 又复现空范围被解释为 1 行、单日范围被解释为 2 行。改为仅标记列表页脚，反序列化时与独立合计逐字段核对，一致才恢复标记。保留原合计精确比较，并对整个列表和真实分组增加往返比较。`E10-roundtrip-1.log` 及界面树对应记录、两树 E 组和 `C-10-wire-green.log` 均通过。按新实现构建 `f3b220cc741f31da1e006436448959fa4f7f85d266da2cd22f69e95b6ef79e6f` 再验 `ui-system`，原 14 项契约全部通过。

第 9 项的 `E9-green-base.log` 和 `E-9-green.log` 均通过。构建 `6bc6eac5ce4240a082d19fea20dfb935f95865ed89b0117424d5f838ba460b01` 在 `qa-artifacts/usage-ui-e0f63d2578ce4cc99382c09a7b8f4cf9/` 的 `ui-pricing` 中逐行打开未定价、免费和部分计价浮层，核对缺项数及精确公式。另跑 `content-states` 定向契约、`ui-cache-tiers` 和 `ui-ccs-import`，核对空范围、缓存分档、预览与取消、重复导入、时区和已覆盖的原生请求。共 9 次应用退出 0，真实目录指纹未变。

### Windows 桌面与客户区

- **11 · `e1b00b0`**　原审查现场位于界面树的 `qa-artifacts/review-01a2680d-c053-7bcb-bcda-b709b6427f1f/visual-run/ui-visual/`。首组浅色标题栏中段为 RGB(0,0,0)，应用退出 0，验收退出 1，后三组未执行。诊断构建 `12a86903…` 在 Windows 10 build 19045、系统 DPI 144、同一 HWND 记录首显及系统深 → 浅 → 深 → 浅 → 跟随系统。DWM 属性 20 成功，34–36 返回 0x80070057，重复原激活状态后每轮 7 帧仍为黑底，按钮对比也有缺失。桌面取色和整窗捕获一致，客户区已切换。仅改变旧系统可见外框的非客户区重绘顺序，先发送相反状态再同步恢复真实状态，构建 `56ba00e1…` 四组通过。保留原亮度门槛，新增标题和最小化、最大化、关闭各自的对比像素检查。旧浅色和按钮缺失的深色图片回放均被拒绝。
- **12 · `4dce948`**　`F12-past-header-red.log` 在原图 y=230 的浅色整窗 x=1202 和深色客户区 x=786 检测到相邻最大通道差 4、7，两侧平滑区分别为 0/0 与 1/0。固定相位和减少动态效果下的组件测试均复现。将半径限定为较短边一半减 1 DIP，保留 24/32 秒周期、颜色与透明度。修复后同一检测、同一 y 坐标、对应两张新图最大差均为 1，两侧分别 0/0 和 1/1。背景不截获点击。
- **界面树**　构建 `d5ee73b7d96a1a6e767167d1d91a48dd917d1db90145f0c7bc35ea65d5c7fc9f` 的证据位于 `qa-artifacts/usage-ui-b0c66df791a74ed1a52cdfd9ed0706da/`。独立 `ui-visual` 实测浅深色 × 980×620 与 1280×820。浅色标题背景 RGB(255,255,255)，标题及三个按钮的对比像素为 334、15、56、29。深色 RGB(0,0,0)，依次为 441、15、56、81。客户区实窗 y=222 四组色差均不超过 1，独立减少动态效果的静止帧 y=148 均为 1。另跑 `ui-system` 的 14 项交互。两次真实目录指纹均未变。

**七应用分支**　`D-11-merged.log`、`E-11-merged.log`、`F11-support.log` 和 `F11-filter-controls.log` 均通过。`commit-frame.log` 记录常规和验收两组 vet 通过。先在隔离工作副本、再在集成的界面测试中，点击首个应用后依次用方向键选中其余六个应用，核对每次提交给查询的筛选值，最后返回「所有应用」。`ui-visual` 独立运行，`all` 保留原 20 个场景。

第 11 项中间构建 `88d47d6f66d94c559472d38970cf1209b2d89f5ecc154ac3dbe4479cc6ae5403` 在 `qa-artifacts/usage-ui-be0bc5c56f364eccad0e983d959810ac/` 留存整窗、客户区、应用日志和逐帧记录。Windows 10 上同一窗口的五次观测各 7 帧，DWM 属性 20 为 1、0、1、0、1。两种尺寸的浅深色标题和按钮均达到界面树的相同读数。七个应用图标都有实测像素，CodeBuddy CLI 为 399，ZCode 为 123。另跑 `ui-system`，14 项交互契约均通过。两轮合计 6 次应用退出 0，真实目录指纹不变。

在七应用分支的同一批截图上，`F12-window-red.log` 记录了修复前的边界。固定相位的 `E12-red-dev.log` 中，980×620 的浅深色最大通道差为 11 和 15，1280×820 为 11 和 14，动画和静止帧均可复现。保持测试与检测代码逐字节不变，重跑 `E-12-green.log`、`F12-e2e.log` 和界面树未加载覆盖文件的 `E12-direct-base.log`，均通过。

第 12 项中间构建 `38312d2275a2ddeb36302e43141c93288106541c8cc9b15d66d9511be9d6e589` 的 `ui-visual` 证据在 `qa-artifacts/usage-ui-7a26af54e9d2447ead05a281e08325a4/`。下表为 `F12-window-red.log` 和 `F12-window-green.log` 的同一检测。按实窗客户区 x 轴的 48%–72% 找移动边缘，取相邻像素最大通道差在九行中的中位数，再取整段最大值。y=222 和 y=230 两处结果一致。

| 窗口与主题 | 旧边缘 x | 修复前 | 修复后 | 修复后两侧平滑区 | 减少动态效果的独立静止帧 |
| --- | ---: | ---: | ---: | ---: | ---: |
| 1280×820 浅色 | 1033 | 5 | 0 | 0 / 0 | 1 |
| 1280×820 深色 | 1162 | 5 | 1 | 0 / 0 | 1 |
| 980×620 浅色 | 895 | 5 | 1 | 1 / 1 | 1 |
| 980×620 深色 | 770 | 8 | 0 | 1 / 0 | 1 |

### 首轮整合验收失败与补修

首轮整合提交 `4dce948` 上的定向回归和完整本地门禁通过，保留 `F-previous-regressions.log`、`F-scaling.log`、`F-39-witnesses.log` 和 `F-full.log`。同一提交受控构建，SHA-256 为 `0731bdceb86cbfae3f224eb1c5751b8f431ea46a782f2ba5b7ab01a2437a5da3`，证据位于 `qa-artifacts/usage-ui-af02354ae4e34fd99b39522d3cc1d077/`。7 个独立实窗场景均通过。随后 `all` 的 20 个常规场景中 19 个通过，`ui-refresh` 在核对间隔和时区落盘时超时，致使该场景及附属检查的 5 项证据缺失，合计仅 34 项。真实数据目录指纹不变。此轮未通过。

- **现场**　保留 `all/ui-refresh/evidence.json` 的窗口树、`launches[]`、`failure-window-1.png`、空的 `launch-1.log` 和隔离夹具 `.tmp/e-2549075307`。应用 PID 38672 运行 8,303 ms 后退出 0，验收退出 1。设置文件中间隔为 5 秒、时区为 UTC。窗口也回到 UTC，显示原子替换被拒绝访问。跟踪文件在 1,231 ms 只有一条更新收据。
- **复现**　界面会先显示选择、再由后台保存。旧驱动看到新值即打开设置文件。Windows 下持有普通读句柄或允许删除共享的读句柄时，原子替换均返回 `Access is denied`，旧文件字节不变。释放后可保存。每组连续写 64 次，无读者时全部成功，模拟驱动持续读取时有 3 次被拒，应用内并发读取也可产生共享错误。首轮现场没有记录冲突句柄所属进程，两条路径分别复现和处理。见 `F-reader-probe.log`、`F-reader-stress.log` 和 `F-window-red-confirm.log`。
- **修复**　`df8e5a4` 在原有写事务内协调 TOML 读取和原子替换。验收程序核实选项，并等待本次操作后同一路径的更新收据，再独立读取文件和检查重启。导入预览的临时时区无持久化要求。保留真实拒写、回滚、严格解析和超时检查。进程内压力复验各 64 次写入均成功，两组并发读分别得到 125 和 131 份完整快照。9 个定向用例在验收与竞态标签下各跑 3 次，见 `F-reader-stress-green.log` 和 `F-settings-race.log`。
- **定向实窗**　提交前两次受控构建的应用 SHA-256 均为 `99f361f3da1566024f1095a7a5718a77582a3848075a1e6d10ec2050a6fa17c1`。在 `qa-artifacts/usage-ui-16e46633172341538e1983c64a793442/` 复核 `ui-refresh` 与首次缺失的 5 项契约。外部锁定写入失败时文件逐字节未变，窗口仍询问关闭动作。旧读取成功或失败均未覆盖较新的时区。重试场景遍历了 7 个应用，但取证文案仍写 6 个，`F-count-fix.log` 抓住差异。改成按实际控件清单计数，`F-count-fix2.log` 与 `qa-artifacts/usage-ui-a6c54aa415464ff883664c4bcc1b76c7/` 复核 7 个应用。另跑来源路径、身份与筛选、CCS 导入和系统界面。两次共 21 个主子案例、55 项检查和 25 次应用退出 0，真实数据目录指纹未变。

### 第二轮整合的行费用浮层

`df8e5a4` 上的 `F2-previous-regressions.log`、`F2-39-witnesses.log`、`F2-scaling.log` 和 `F2-full.log` 均通过。受控构建 SHA-256 为 `e829b6efef2ca0f773ca81e92b46e0ec26107536271604a7bda1540c1a52e411`，证据位于 `qa-artifacts/usage-ui-2d3055be3ef74bad824ae069517529df/`。七个独立实窗场景通过。`all` 中的刷新和上次缺少的 5 项契约均通过，重启后间隔 5 秒、时区 `Asia/Shanghai`，`F-count-final2.log` 核实读取失败后恢复七个应用开关。定向 `ui-visual` 的 `F12-window-final2.log` 在两处取样的四组最大通道差均为 0、1、1、0。

`all` 仍有 1 个主场景失败，主场景通过 19/20，契约覆盖 34/39。失败的是 `ui-pricing` 的官方渠道费用浮层，缺少该场景及后续子案例的 5 项契约。原目录指纹未变。保留 `all/ui-pricing/` 的两张失败截图、应用日志、窗口树、`launches[]` 和隔离夹具 `.tmp/e-657425401`。进程 26492 运行 12,216 ms 后退出 0，验收退出 1。两份 528 节点树均有目标行的 `$0.0241` 按钮，没有费用浮层。前两条分档公式已通过。首次失败没有保存实际派发点，见 `F2-price-first.log`。

保持应用二进制不变，用 Go 覆盖文件为验收驱动添加观察点和对照输入，逐次记录行、按钮 ID、中心位置和命中结果。虚拟表格滚动时，查到按钮和派发点击之间位置仍可变化。下表是独立隔离窗口的定位结果，`F2-price-motion-proof.log` 记录各次目录和取样，不计入正式场景通过数。

| 实窗输入 | 观察 |
| --- | --- |
| 位置未变化，按原坐标点击 | 中心 y 为 616.4647，正确显示官方价 0.024125 USD |
| 无额外滚轮输入，保留最初坐标，观察到列表停稳 | y 从 619.981 移至 600.350。原点未命中按钮，6 秒后仍无浮层，复现原报错 |
| 列表继续移动时叠加滚动 | y 从 621.5347 移至 578.350。旧点误开相邻行，浮层为 140 个 token 未定价 |
| 稳定后只移动 22，再点旧位置 | 600.350→578.350，未命中按钮，6 秒后仍无浮层 |
| 同一位移，点击新位置 | 展开正确官方价，6 项价格契约通过 |
| 同一位移，按目标按钮 ID 触发 | 旧点仍为空，正确浮层和 6 项价格契约通过 |
| 无额外滚轮输入，按目标按钮 ID 触发 | 622.282→600.350。旧点为空，正确显示 0.024125 USD。见 `qa-artifacts/usage-ui-d24434b1acda4707abd334f70a87ee37/ui-pricing/ui-pricing/evidence.json` |

`F2-costpress-red.log` 用相邻同金额按钮、滚动 22 的原生协议夹具复现请求与 CCS 日行漏点。`F2-costpress-blocked-red.log` 还复现屏幕外按钮被选中。补修 `06a5671` 将操作限制在指定行内可见、可用且支持按下动作的原生按钮上，按 ID 触发，不依赖旧坐标。保留金额、逐桶公式、渠道、未定价项目、排除候选及超时断言。应用的计价和鼠标交互实现不变。

`F2-costpress-2.log` 复验同一输入，`F2-costpress-race.log` 中行选择、不可用状态、精确分段和缓存分档 4 例在验收与竞态标签下各通过 3 次。`F2-costpress-packages.log` 的验收、组件和视图包均通过。提交前构建 `589a4e92b53916865b9509ece1c291e88fe79cf62bd95e1275e52bd6fb13d07f` 的正式驱动证据在 `qa-artifacts/usage-ui-4f394eb705104be494dff382d5cf3e17/`。价格及 CCS 导入合计 6 个主子案例、29 项检查、7 项契约，应用 7 次退出 0，六个请求浮层的全部文本与前一版独立场景一致。

### 补修后整合提交的回归验证

在干净的 `06a56711fd36fa3b6974f7479ed23c2d70574340` 上复跑上轮五项反例和后续回归。`F3-previous-regressions.log` 中 14 个包的 140 个顶层用例、225 个子用例执行完毕，无跳过。

- **ZCode 账本**　双回滚样本有 24 个有效未提交帧，偏移 98,912 处同盐校验失败。首帧覆写的异常退出及保留 WAL 的正常退出均留下 16,512 字节，偏移 32 处校验失败。三组与独立的原生只读 SQLite 副本逐行一致。A 为 500 / 100 / 200 / 300，C 为 40 / 3 / 0 / 0，合计 2 次、1,143 token。提交迹象、真实短读、后段 I/O 错误与取消继续拒读。未生效的 DELETE、PERSIST 日志与真实热日志分别复核。定时恢复、手动恢复和首查在途排队直到实际完成均通过。
- **CodeBuddy CLI 旧库**　换根 n→y、y→n、同批以及冷扫均为 `C:/original`，1 次、7 / 3 / 0 / 0、0.000013 USD。原项目筛选、原 ID、来源、目录证据回滚与冻结游标通过。
- **清单**　`F3-manifest.log` 中 51 例通过。`F3-utfcombined.log` 通过仅用于测试的 Go 覆盖文件，复用正式采集得到的同一 U+001C 请求 ID 隔离库。会话为 NULL 时匹配，预期为空串时报告差异，预期含孤立高、低代理码时分别报告输入错误。退出码为 0、1、2，均输出可解码的 UTF-8 JSON，保留 schema 1。
- **应用与交互**　七个应用的筛选值、设置开关、来源顺序和诊断分别断言。`F3-39-witnesses.log` 按交互契约台账逐项选取 10 个包的 58 个不同测试，覆盖 39 项契约的 70 处引用。逐项核对通过，无跳过。`F3-settings-race.log` 另在验收与竞态组合下复核了 9 个设置并发、旧收据、外部拒写和回滚用例。`F3-cost-race.log` 以相同标签复验 4 个价格与操作用例。真实窗口的契约覆盖另见下表。

`F3-scaling.log` 使用 1,024 条同刻同总量的不同分桶，合成日志约 209 KiB。追加非用量行再读，三轮均为 1 条事实、1,024 份来源、9,500 token，项目和明细费用一致。分配上限仍为 64 MiB。耗时只作本机记录。

| 轮次 | 首次采集耗时 | 首次分配 | 再读耗时 | 再读分配 |
| --- | ---: | ---: | ---: | ---: |
| 1 | 135.8009 ms | 15.5 MiB | 141.645 ms | 11.0 MiB |
| 2 | 125.2907 ms | 11.3 MiB | 106.0712 ms | 11.0 MiB |
| 3 | 110.384 ms | 11.4 MiB | 89.7734 ms | 11.0 MiB |

### 本地门禁与版本

在 `06a5671` 设 `TOKENSCOPE_PRECOMMIT_MODE=full`，运行 `python -X utf8 -B scripts/pre_commit_checks.py`，`F3-full.log` 退出 0。Windows 上为减少隔离夹具回收竞争，将这次调用的 `GOMAXPROCS` 设为 2。检查清单、超时、阈值和回收策略不变。四组 Go 测试各 51 个包通过，另各有 7 个包未设置测试。常规与验收各跑一次 vet 和构建。格式、SQLC、198 条中英文消息、19 项构建输入、463 个 Python 测试和 6 组 PowerShell 脚本通过。三次完整门禁均有 3 条 `ResourceWarning`，对应 `scripts/test_upgrade_baselines.py` 用于验证重试策略的模拟 HTTP 403、503、504 异常，脚本内容与计划基线相同。

| Go 模式 | CGO | 整链测试包耗时 |
| --- | ---: | ---: |
| 常规 | 0 | 123.624 s |
| 验收 | 0 | 147.700 s |
| 竞态 | 1 | 295.725 s |
| 验收与竞态 | 1 | 302.872 s |

`F3-version.log` 按拉取的 `origin/main`（`27b5ca3`，0.12.1）执行版本检查，已有候选批次 0.13.0 通过。`mygo.json`、`release-change.json`、`go.mod` 和 `go.sum` 与本轮计划提交相同。`F3-formats.log` 核实历史表结构修订 6、解析修订 3 和设置格式 5。隐私修订 8 不变。

**门禁失败留存**　除第 10 项的 JSON 回归外，Windows 回收站四次在测试清理时返回 `PerformOperations 0x80070050`。原失败夹具及临时根按约定保留。分别检查出错位置，并在新夹具上复核同一用例和回收记录。逐次重新执行原清单的全部提交检查。第三次提交设置补修时，仅对本次命令设 `GOMAXPROCS=1`，使包串行执行。`commit-sharing-3.log` 中四组各 51 个包、两组 vet 与构建均通过，四个临时根均已回收。检查项与验收阈值不变，未改用永久删除。

| 时点 | 受影响用例 | 失败日志 | 独立复核 |
| --- | --- | --- | --- |
| 第 1 项 | `TestLedgerReadsCheckedMainWithOverwrittenFirstWALFrame/abrupt_default` | `commit-codex.log` | `codex-gate-wal-isolated.log` |
| 第 10 项 | `TestClaudeProjectMappingFingerprintsAndFailures` | `commit-groups-2.log` | `E10-claude-fixture-isolated.log` |
| 首次整合补修 | `TestQuarantinedFirstFrameUsesSystemCanvas` | `commit-sharing.log` | `F-settings-frame-isolated.log` 中 3 次首帧像素和回收检查均通过 |
| 首次整合补修 | `TestPortHistoryQueryScale` | `commit-sharing-2.log` | `F-settings-scale-isolated.log` 中验收与竞态标签下的 40,000 行汇总、分页、释放及回收通过 |

### 同版受控实窗

从干净的整合提交 `06a56711fd36fa3b6974f7479ed23c2d70574340` 重新构建。证据根为双来源工作树的 `qa-artifacts/usage-ui-7a978dc2c63b47bdb586488c3772d401/`。构建记录在 `build/build-record.json`，SHA-256 为 `6df9cfbcd432dde05f30e392be97a00b961b2b3018c0fbbbe829bce148445afa`。每次在下表同名子目录记录 `evidence.json`、应用日志、截图和回收结果。逐一复核构建来源、二进制哈希、退出码、检查项与真实数据目录指纹。

| 运行目标 | 案例数（含子案例） | 记录检查数 | 交互契约数 | 正常退出次数 | 入口预期拒绝次数 |
| --- | ---: | ---: | ---: | ---: | ---: |
| `ui-refresh` | 3 | 4 | 1 | 4 | 0 |
| `ui-collection-status` | 2 | 2 | 1 | 2 | 0 |
| `ui-source-paths` | 5 | 12 | 2 | 6 | 0 |
| `ui-pricing` | 4 | 17 | 6 | 5 | 0 |
| `ui-cache-tiers` | 1 | 2 | 0 | 1 | 0 |
| `ui-system` | 4 | 4 | 14 | 5 | 0 |
| `ui-visual` | 1 | 2 | 0 | 1 | 0 |
| `all` | 49 | 115 | 39 | 69 | 3 |

`all` 的 20 个常规场景均通过。台账 39 个契约 ID 与 39 条实窗观察逐一对应，所有观察均能在产生它的子场景中找到。另有 3 次隔离入口负向检查按约定退出 2，未显示窗口，隔离树指纹未变。检查数按各案例的 `checks[]` 计，契约数按该入口的唯一 ID 计。独立场景与 `all` 各自取证，契约数有重叠。所有案例清理记录均为已回收，真实目录指纹前后一致。

**独立场景读数**　从启动到「用量数据」显示 2 个文件、7 条请求用时 1,022 ms。自动采集间隔 5 秒与时区 `Asia/Shanghai` 在退出前、重启后均通过读取设置文件核实。新增请求 83 ms 后可见，接下来 30 秒空闲期间 INFO 日志行数保持为 4。随真实时钟推进，滚动 24 小时内的请求数从 2 降至 1，切换到全部时间后仍有 2 次。一次正常读取中「正在读取」可见 1,050 ms。窗口最小化后仍能采集。SQLite 持续写占用 9,903 ms 后显示失败，保留原有 1 次，释放后恢复为 2 次。

CodeBuddy CLI 路径恢复和 ZCode 第二库恢复均为 6→7。两页清除对应提示，保留另一应用的独立告警。仅诊断状态改变的两组样本均维持 405 条。第二页同一行相对可见区域上沿的位置，CodeBuddy CLI 为 150→150，ZCode 为 360→360，均可继续翻页。

未定价、免费及部分计价的浮层分别列出 7 个未计价输入、零价依据及 0.000006 USD 小计。缓存写入分档已知时合计 9.7695 USD，分档未知时合计 7.5195 USD 并披露按统一费率估算。

**整套复核**　`all/ui-refresh` 的 7 个主子案例通过，设置页在启动后 1,183 ms 显示 2 文件 / 7 请求。间隔与时区通过重启校验。较早的读取无论成功或失败，均未覆盖新的保存。拒写时保留原文件及关闭偏好。读取失败后重试恢复了全部 7 个来源开关，见 `F-count-final3.log`。CodeBuddy CLI 同量恢复的表内偏移为 85.49872→85.49902，ZCode 为 360→360。

逐项对照独立场景及整套中的价格明细。分段边界、官方优先、完整候选最高价与峰谷时段共 6 个请求浮层的文本及逐桶公式相同。曾经超时的官方价为 0.024125 USD。全无价、免费、部分计价与两种缓存分档均一致。

`all/ui-ccs-import` 中，点击前未访问 CCS，预览后取消未写库。首次确认将请求事实由 16 增至 17，并新增 1 行包含 3 次请求的日汇总。重复导入和来源时区改为 UTC 后仍为 17 条请求事实与 1 行日汇总，日费用保持 1.5 USD，已覆盖的原生请求单独标注。

**实窗与缩放**　Windows 10 build 19045，系统 DPI 144，即系统缩放 150%。应用内请求值与实测值分别是 100%、150%、200%，对应有效内容倍率 1.5、2.25、3。`ui-system` 的最大项目四桶为 710 / 17 / 19 / 23，范围从 0–100 缩到 15.1549–84.8451，切页、换主题及调整窗口后保持，能复位。

独立 `ui-visual` 在同一 HWND 986322882 上记录首显及四次切换，每次 7 帧。系统深色、浅色、深色、浅色、跟随系统的 DWM 属性 20 依次为 1、0、1、0、1。对照四张整窗图与客户区截图。两种尺寸下浅色标题背景均为 RGB(255,255,255)，深色均为 RGB(0,0,0)。标题文字、三个按钮各自的对比像素与第 11 项一致。两种尺寸、两种主题均能辨认七个应用图标。用 `F12-window-final3.log` 重放原始客户区图。按 1280×820 浅、深及 980×620 浅、深的顺序，y=222 和 y=230 的最大色差均为 0、1、1、0。减少动态效果的独立静止画布在 y=148 四组均为 1，未修改系统偏好。

逐行相加 `tables-dark-1280x820.png` 的 6 条明细，三个模型的输入为 8,514,876、8,534,876、8,524,876。页脚只出现一次。总输入 25,574,628 中含 24,929,628 命中和 645,000 普通输入，加上 852 输出，与 `window-dark-1280x820.png` 的 25,575,480 及命中率 97.5% 一致。按截图逐行转录，使用合成价格和十进制数分别核对 6 条请求与 3 个模型。未舍入总额 9.4266684 USD 显示为 9.43 USD。先将各行舍入至分再相加会得到 9.42 USD，这解释了相差的 1 美分。见 `F3-visual-balance.log`。

**单实例限制**　`ui-single-instance` 达到当前脚本的放行条件。探测范围内两次都只看到 1 个主进程托盘图标，`failed=0`、`pending=0`。脚本结论仍为部分验证（`ac10_conclusion=none`），AC10 与 N12 保持开放。

**覆盖边界**　未读取真实会话作对账，未在 Windows 11 或其他系统 DPI 下测试，未做专门的跨显示器、跨午夜、长期休眠或正式安装升级验收。本地验证不代表远端合并和发布检查。界面工作树保留原有 33 个文件的工作现场及第 11、12 项修改，原暂存差异的 SHA-256 仍为 `8e1e498e53d2e615afa6164b1744e5f328b56e0a27d9e210acf5b3fa739de641`。提交和推送只涉及 `dev/zcode-codebuddy`。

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

- [x] 用 `codexPortStart`、`codexPortRecord`、`codexPortCount` 生成同一轮数据。原始输入 100，缓存读 20、写 10，输出 5，归一化四桶按普通输入、输出、写、读依次为 70、5、10、20。下面一行分别插在强响应与同量计数之间、无身份压缩记录与全零计数之间。跑 A 组，记录当前 2 次 / 210 和 0 次 / 0。

```json
{"type":"event_msg","timestamp":"2026-07-17T15:02:00Z","payload":{"type":"token_count","info":null,"rate_limits":{"primary":{"used_percent":12}}}}
```

- [x] 在 `ingestCount` 消费强弱配对状态前识别纯额度通知。时间不合法仍记坏行。保留真实计数不匹配、会话重置、新 turn 和弱记录 EOF 的现有规则。`advanceMirror` 只模拟旧解析行为，不把旧镜像位置单独当成相同请求的证据。
- [x] 仅给 Codex 的文件上下文加入本次解析修订。用原 `7|` 检查点建旧库，分别模拟漏掉压缩记录和“已有强记录 + 误写弱记录”。前者正常重读补回。后者只有在同一文件稳定、原行键和内容能精确重建、同一强响应可定位、弱行全部来源均能解释且没有独立弱请求或 CCS 证据时，才允许备份后纠正。确保旧弱别名不会吞掉之后合法的同量请求。不能证明的保留并披露，不按时间窗口或四桶相等批量合并。
- [x] 重跑 A 组。两种插入各为 1 次 / 105。不同响应 ID、新 turn 后同量计数仍为 2 次 / 210。另测连续通知、缺失或非法 last、不同四桶、强记录后多一条无身份重复计数。最后一种保留证据边界，单凭数值不能认定重复。验证修订后第一次普通增量、第二次命中和重启不漂移。

### 2　CodeBuddy CLI 和 ZCode 的模型占位值

修改 `internal/core/source/codebuddy/parse.go`、`internal/core/source/zcode/adapter.go`、`internal/core/report/native.go`、`internal/core/report/collect.go`。测试放在 `internal/core/source/codebuddy/codebuddy_test.go`、`internal/core/source/zcode/adapter_test.go`、`internal/core/integration_test/codebuddy_cli_test.go`、`internal/core/report/zcode_native_test.go`。

- [x] CodeBuddy CLI 同一会话、消息、步骤先写有效模型 7 入 3 出，晚 1 毫秒写相同用量且模型为 `-`，再加独立的 7 token 请求。ZCode 单独写一条模型为 `-` 的已完成请求，输入 100。跑 B 组，分别观察到只剩 7 和独立请求消失。
- [x] 在来源构造事件时判定 `modelid.IdentityKey` 为空的候选。CodeBuddy CLI 依次选可用的 `requestModelId`、`model`，均不可用时与 ZCode 一样走 `model.UnknownModel`。有用量仍保留，价格未知。保留合法短名、含标点的真实名称和现有供应商规则，保持全局模型归一化与历史校验严格。针对同一身份有合法候选但选中记录不可写的场景，先校验再裁决，确保被拒原因不会因检查点命中而无声消失。
- [x] 更新 `codebuddy-v3` 对应的私有修订，ZCode 与第 3 项共用一次账本修订。验证旧版本已登记成功的文件会重新参与，仍按时间、总量、稳定来源键选取整条观察，不能拼接旧模型和新费用。
- [x] 重跑 B 组。分别得到 2 次 / 17 和 1 次 / 100。覆盖空串、缺字段、`-._`、合法备用模型、顺逆序、两轮、重启和未完成行。保留 `codebuddy_legacy_winner_test.go` 对旧修订样本的升级覆盖。

### 3　ZCode 可空会话的完整往返

修改 `internal/core/model/model.go`、`internal/core/source/zcode/adapter.go`、`internal/core/report/native.go`、`internal/core/report/zcode_collection.go`、`internal/core/history/zcode.go`。核对 `internal/core/history/query_read.go` 的展示转换。测试放在 `internal/core/report/zcode_collection_test.go` 和 `internal/core/integration_test/zcode_manifest_windows_test.go`。

- [x] 用相同请求 ID `r` 写 `session_id=''`、输入 12、输出 3。首次入库查询 `quote(session_id)` 应为 `''`。再将来源改成 SQL NULL、输入 1、输出 3。跑 B 组，复现历史从 15 变为 4 且没有冲突。
- [x] 从 `optionalText` 到原生写入携带会话值是否存在的信息，账本摘要编码存在位。空串应写入非空指针指向的空文本，SQL NULL 才写 nil。保留 `model_usage.id`、库路径与请求 ID 构成的所有者键。只调整 ZCode 的会话处理，不改变其他代理的空字符串规则。
- [x] 将 `zcode-ledger-v2` 更新到下一私有修订，保留 `|history:` 代际校验。旧库 NULL 可能已丢失空串信息，不能用后来变化的 token 推断原会话。有独立证据才补齐，来源不足时记录无法还原的范围。
- [x] 重跑 B 组。正反两个方向均应保留最先采信的 15 并报告冲突。同会话 15 → 4 仍可合法下调。用三条独立 ID 对比 SQL NULL、空串和字面 `"NULL"`，核对原库、历史表与清单。只改存在位而数值不变也必须复核。多库、重启、相同账本再次扫描均不能双计。

### 4　Claude Code 同一消息的平手裁决

修改 `internal/core/dedupe/dedupe.go`、`internal/core/report/native.go`、`internal/core/history/event.go`、`internal/core/history/event_correction.go`。新增 `internal/core/history/claude_winner.go` 和 `internal/core/integration_test/claude_winner_test.go`，补 `internal/core/dedupe/dedupe_test.go`。

- [x] 保留所有文件，依次加入 `a.jsonl → z.jsonl → m.jsonl`。同一会话、消息 ID、时间、模型，总量均为 10。三个项目与文件名对应，输入/输出分别为 2/8、7/3、5/5。输入和输出每百万 token 价格分别为 1、2 USD。跑 C 组，先看分轮取 `C:/m`、0.000015 USD，冷扫取 `C:/z`、0.000013 USD。
- [x] 让同批与跨轮共用一个排序规则。先比较时间，再比较四桶总量，再按来源路径和**数值行号**取大。增加同文件第 9 行与第 10 行的反例。禁止按拼接后的十进制行号字符串定序。原生规则仅在同级来源之间生效，保留 CCS 优先级语义。
- [x] 固定 `event_key` 继续用于定位原行。参考 `internal/core/history/codebuddy_winner.go` 的元数据与证据复核方式，为 Claude Code 单独保存本次实际胜出的来源键，在 `classifyStoredRow` 写入路径核实后比较。即使四桶没变，更强的来源证据也要登记。元数据、来源、别名、文件登记和事实在同一事务中生效。
- [x] 对旧库依次核实已有来源和本次可读观察。`internal/core/model/fingerprint.go` 的历史摘要没有目录和缓存写分档，不能据此合成缺失字段。优先用实际读到的完整候选。没有证明时保留旧值并披露分歧。在 `internal/core/report/collect.go` 为第 4、5 项准备同一个 Claude Code 私有修订，保留原有项目映射修订。
- [x] 重跑 C 组。三文件 6 种排列、同批、分轮、重新打开、重扫与冷扫都应为 1 次、7/3、`C:/z`、0.000013 USD，项目筛选恰好 1 条。验证更新时刻更晚但总量下降仍能胜出，较旧候选不能覆盖。

### 旧库纠正检查　第一阶段跑一遍，第 5 项启用重读后复验

- [x] 以旧行为生成隔离历史库，保存事实 ID、来源与别名、文件指纹、代际、项目、精确金额和覆盖关系。对比正常增量、再读、重启、强扫及冷扫。证据齐全的样本必须收敛。缺失、禁用、未稳定或证据矛盾的来源须保留历史，逐类写明差异和诊断。
- [x] 在 `internal/core/history/event_correction_test.go`、`internal/core/history/codex_backup_port_test.go` 注入备份失败、事务中断和重新打开。备份失败时不得进行破坏性纠正。事务回滚后事实、来源、别名、胜出证据和指纹均不前进，下次能安全重试。旧查询继续读旧快照，新查询只看到完整结果。
- [x] 保持 `ParseRulesRevision`、`history.ParserRevision` 与代理私有修订的职责独立。只使受影响来源的旧检查点失效。ZCode 账本仍按历史代际复核。不改动其他代理的解析证据。若需新增查询，修改 `internal/core/history/sql/queries.sql` 后执行 `go tool sqlc generate`，再执行 `go tool sqlc diff`，不手改生成文件。

## 第二阶段　归属与刷新

### 5　Claude Code 跨会话副本

修改 `internal/core/dedupe/dedupe.go`、`internal/core/history/event.go`、`internal/core/history/event_correction.go`。测试放在 `internal/core/integration_test/port_claude_copy_test.go`。

- [x] 先加入 `z` 再加入 `a`，分别指向 `C:/z` 和 `C:/a`。两份观察的消息 ID、requestId、UUID、时间、模型、四桶和缓存写分档完全相同。跑 C 组，复现旧库强扫仍归 `z`、冷扫归 `a`。
- [x] 先按第 4 项确定会话内终值，只有完整 `claude-copy` 证据相等才选跨会话代表。修改 `byCopy` 提前返回的分支，使单行命中、多行归并与 `earlierCopyRepresentative` 一致，选择字典序最小的会话及其配套项目。保留全部有效原生别名、CCS 关联和来源。与第 4 项共用一次文件重读。
- [x] 正序、逆序和新库均为 `a`、`C:/a`、1 次、10 token。新增独立请求、缺 UUID、分档不同、只复制流式中间值均不得误合并。重跑 C 组并检查项目过滤、旧分页和 CCS 再导入。

### 6　设置页主动刷新和历史计数

修改 `internal/ui/views/settings_data.go`、`internal/ui/views/auxiliary.go`、`cmd/tokenscope/runtime.go`。参考 `cmd/tokenscope/runtime_background.go`、`internal/core/report/cache_stats.go`。在 `cmd/tokenscope/runtime_source_diagnostics_windows_test.go` 和 `internal/ui/views/settings_test.go` 补回归。

- [x] 启动 6 条 ZCode 请求的运行时，进入“设置 → 用量数据”，新增含 1 条请求的 CodeBuddy 文件并点击刷新。跑 D 组。基线采集轮次不变且 `RefreshPending=true`，回到汇总才有 7 条。
- [x] 为 `AuxiliaryOptions` 增加手动刷新动作。由运行时从 `r.options(r.base)` 解析当前启用来源，使用 `report.Manual` 和 `CollectOnly`，成功后再调用 `CacheStats`。通过现有异步状态显示忙碌和错误。保留“重新扫描”单独清理指纹的行为。汇总页隐藏时继续合并查询请求，移除设置按钮对隐藏汇总查询的依赖。
- [x] 启动、定时采集、重扫或导入成功后使已显示的旧计数失效。处理旧读取迟到和合并请求，必要时完成后补读一次。采集在途时新增的文件必须由覆盖点击时刻的那一轮读取，不能仅等待较早一轮返回。禁止在持有采集锁的回调中同步等另一轮。
- [x] 重跑 D 组。留在设置页即见 2 文件、7 请求。切页后两处仍为 7。另测关闭自动读取、连续点击、首轮在途、采集失败后重试、已有应用筛选和关闭窗口。按完成事件、轮次和库内计数同步，禁止用固定休眠判断完成。

### 7　CodeBuddy CLI 来源恢复与共享诊断

修改 `internal/core/report/collect.go`、`internal/core/report/report.go`、`internal/core/report/source_status.go`、`internal/core/collectionstatus/status.go` 和 `cmd/tokenscope/runtime.go`。测试放在 `internal/core/report/source_status_test.go`、`cmd/tokenscope/runtime_source_diagnostics_windows_test.go` 和 `internal/e2e/scenarios_ui_sources.go`。

- [x] 令 CodeBuddy 附加路径先为普通文件，后改为可读取目录并加入 1 条请求。基线为汇总 6 → 7、当前采集警告已空、两页仍提示“路径不是目录”。另做仅恢复路径、请求数不变的样本。
- [x] 在采集结果中按数据目录和本轮实际检查的应用比较发现状态、文件数及诊断。复用 `sameDiscovery` 和已有通知修订机制，处理独立来源读取在两轮之间发现异常的情况。保留 ZCode 运行诊断和发现状态的分离。只在状态变化时异步请求 `Resources.ReadSourceStatus`，过滤掉迟到的旧结果和不相关应用。
- [x] 重跑 D 组和原生 `ui-source-paths`。两个页面均恢复为 1 个可用 CodeBuddy 文件，无需再点刷新。其他应用独立告警保留。同量恢复时查询 ID、代际、翻页、滚动位置不变，稳定轮次无循环补读。

## 第三阶段　统一展示与交互

### 8　两张表的输入列

修改 `internal/ui/views/dashboard_tables.go`，补 `internal/ui/views/dashboard_test.go`。查询模型参考 `internal/core/query/page.go`。

- [x] 用真实 `aggregate.Aggregate` 输出和相同事件的查询明细，构造普通输入 200、缓存命中 1,000、输出 40。跑 E 组，复现汇总 1,200、明细 200。
- [x] 让聚合、请求和日汇总的输入单元格共用大整数加法 `Input.Add(CacheWrite).Add(CacheRead)`。可见文本、复制和可访问名称使用相同值。保持查询原始桶、单价计算、比例条及柱图不变。
- [x] 断言两表输入均为 1,200，总量 1,240，命中率 83.3%。再加 60 缓存写，输入应为 1,260，总量 1,300。覆盖零缓存、分档写和超过 uint64 的聚合。两树重跑 E 组。

### 9　费用覆盖与空范围

修改 `internal/core/query/page.go`、`internal/ui/views/dashboard_tables.go`、`internal/ui/views/dashboard.go`。补 `internal/core/query/query_test.go`、`internal/ui/views/dashboard_empty_test.go` 和 `internal/ui/views/dashboard_test.go`。

- [x] 价格表只设置 `partial` 的 `output=2`，实际用量仅输入 7。跑 E 组，观察汇总“未知”、明细 `$0.00`。再用真实空聚合确认英雄卡错误地显示零价。
- [x] 明细沿用 `internal/core/pricing/pricing.go` 的 `estimate.CoversUsedTokens(e.TokenCounts())` 判断是否给 `CostUSD` 赋值，保留未定价桶、单价和费用分解。检查现有查询消费者。UI 结合第 10 项的有效分组识别空范围，不能仅凭 `QueryID`、请求数或金额是否等于零判断。
- [x] 验证下表的卡片、聚合、明细及浮层。覆盖仅有 CCS 日行、来源记账零值、假定缓存零价、极小非零金额。重跑 E 组与 `ui-pricing`。

| 输入 | 应看到的结果 |
|---|---|
| 无任何贡献 | 卡片“—”，空图表，无可下钻的数据行 |
| 只有未定价的 7 输入 | 汇总和明细均“未知”，浮层解释 7 个未计价 token |
| 输入明确零价 | `$0.00`，能查到明确零价依据 |
| 7 输入无价、3 输出有价 | 已计价小计 0.000006 USD，标出部分未知并保留 7 输入的缺项 |

### 10　图表、页脚和真实同名分组

修改 `internal/core/aggregate/aggregate.go`、`internal/core/report/report.go`、`internal/ui/views/dashboard.go`、`internal/ui/views/dashboard_tables.go` 和 `internal/ui/charts/trend_chart.go`。测试放在 `internal/core/aggregate/aggregate_test.go`、`internal/ui/views/dashboard_empty_test.go`、`internal/ui/views/dashboard_test.go` 和 `internal/ui/charts/trend_chart_test.go`。

- [x] 用实际聚合结果依次渲染空范围、单模型、名称恰为“合计”的模型。双来源分支记录重复行、错误筛选与同父节点键冲突。界面工作树记录真实“合计”被过滤且不能下钻。
- [x] 保留现有 `Groups` 末尾附加合计及独立 `Totals` 的对外契约。在生成合计时添加仅供内部使用的结构标识，保留 JSON 形状。由汇总结果统一提供真实分组切片，供空态、图表、缩放、表格、迁移筛选和下钻使用。单独绘制不可选页脚，不再用 `Key == "合计"` 排除数据，行键和页脚键互相独立。
- [x] 两树跑 E 组。四维度各验 0、1、多组。1 个真实模型只画 1 个类别、1 条数据行、1 个页脚。名为“合计”的模型可点击且传出的筛选键准确。切换中英文、主题、分页后维持滚动与缩放。

## 第四阶段　实窗取证与修复

### 11　Windows 浅色标题栏

在界面工作树检查 `cmd/tokenscope/appearance_windows.go`、`cmd/tokenscope/main.go`、`internal/e2e/scenarios_ui_visual.go` 和 `scripts/native-window-action.ps1`。测试入口为 `cmd/tokenscope/appearance_windows_test.go` 与 `ui-visual`。

- [x] 保留 `visual-run/ui-visual/evidence.json`、`launches[]`、原始窗口图和应用日志。已知 Windows 10 build 19045、系统 DPI 144、1280×820 浅色，DWM 标志回读浅色，桌面截图标题栏中段 RGB(0,0,0)，应用退出 0，验收退出 1。其余三组未执行。
- [x] 记录主题来源、窗口可见与激活状态、DWM 调用结果和实际捕获方式。在首显、切换、激活、稳定后分别采集同一窗口的像素与时间，复核浅 → 深 → 浅和跟随系统。对照客户区与桌面整窗图，区分非客户区未重绘、回调覆盖和捕获时机。
- [x] 按证据修复对应路径。实际画面错误时修正主题应用或重绘顺序。已证明是捕获时机问题时等待明确的窗口稳定条件并设超时。不得降阈值、改成只看标志或重跑挑选通过结果。不能解释时保留未解决状态。
- [x] 用 F 组验收。浅深两色 × 980×620、1280×820 四组都检查标题栏背景、文字可读性及窗口按钮。独立 `ui-system` 通过也不能替代此检查。

### 12　背景柔光接缝

修改 `internal/ui/theme/ambient.go`，补 `internal/ui/theme/ambient_test.go` 与界面工作树的 `internal/e2e/scenarios_ui_visual.go`。

- [x] 固定动画相位并启用减少动态效果，在不被卡片遮挡的背景取样。旧浅色整窗图 y=230、x=1200–1203，深色 980×620 客户区图 y=230、x=785–787 出现矩形边缘的阶跃。其他尺寸按实际光斑边缘定位。
- [x] 核对渐变半径、绘制矩形和裁剪范围，让光斑在裁剪边界前衰减到透明。保留 24/32 秒周期、颜色和透明度上限，减少动态效果时静止。
- [x] 先让原图上的异常边缘检测失败，再用相同取样方法对比修复前后边界与相邻平滑区域的色差。复核两种主题、窗口大小、动画和静止帧，无可见矩形接缝，背景不拦截输入。跑 E、F 组。

## 验收命令与退出条件

各组在对应工作树根目录执行。首次运行须能指出具体失败断言，修复后同一命令退出 0。测试数据统一使用 `testutil.RecycledTempDir` 或现有原生隔离驱动。本次使用的命令如下。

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

- [x] 复跑[上一轮五项反例](../../active/2026-12-11-source-read-repair.md)与[后续回归](../../active/2026-12-11-source-read-followup.md)。两种首帧覆盖 WAL 各 2 次、1,143 token，与原生 SQLite 逐行相同。保留提交迹象与真实读错的拒读测试。CodeBuddy 旧库换根保持 `C:/original`、1 次、7/3、0.000013 USD。重复 1,024 条冲突的分配测试，记录耗时，不用单次耗时作硬阈值。
- [x] 保留 ZCode 恢复后双页清提示、排队刷新真正完成、U+001C 请求 ID 与非法代理码的 UTF-8 JSON 回归。核对七个应用的筛选、设置和来源状态，以及 39 项[交互契约](../../../../internal/ui/views/interaction-contracts.tsv)。
- [x] 运行完整本地门禁，四组 Go 用例、两组 vet 和构建、SQLC、语言目录、构建输入和全部脚本测试均通过。在干净的整合提交重新受控构建，执行 `--scenario all` 和独立 `ui-visual`，核对真实数据指纹不变。应用内缩放与系统 DPI 分开登记。

```powershell
$env:TOKENSCOPE_PRECOMMIT_MODE = 'full'
python -X utf8 -B scripts/pre_commit_checks.py
```

- [x] 更新 [统计口径](../../../stats-semantics.md)、[界面设计](../../../../DESIGN.md)与[计划总账](../../README.md)。逐项记录新库、旧库、重启、回滚和实窗结果。不能可靠还原的旧数据列入限制。产品版本按既有开发批次与发布工具校验，本文档不递增版本。
