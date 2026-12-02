# TokenScope 全栈迁移至纯 Go + MyGo Native UI 实施计划（`v0.11.0 → v0.12.0`）

> **执行指引：** REQUIRED SUB-SKILL: Use superpowers:executing-plans to implement this plan task-by-task.
>
> **状态：** 全部核心架构与发布边界已由用户拍板定稿，待选择执行方式后启动。**迁移基线锁定为已发布 `v0.11.0`（`origin/main` `566b266`），迁移完成后发版 `v0.12.0`**。正式实施须基于 `v0.11.0`（最新 `origin/main`）创建独立 worktree 与分支（如 `feat/migrate-go-mygo`），不与 `fix/test-temp-cleanup` 混用。

**Goal:** 基于已发布的 `v0.11.0` 基线，将 TokenScope 的全部 Rust 核心库（50.4k 行，含全链路十进制精确计费 `decimal.rs` 与精简数据源口径）、Tauri 2 桌面壳（7.1k 行）与 Vue 3 前端及 Playwright 验收架（73.3k 行）一步到位迁移为**零 WebView2、零 Node/pnpm、零 CGO** 的纯 Go（`Go 1.27.3+`）原生桌面应用，采用 [egoist/mygo](https://github.com/egoist/mygo)（`v0.11.1`）GPU 原生 UI 与 **`sqlc` + `ncruces/go-sqlite3` 分层混用**数据层，**完整兼容从 `v0.1.0–v0.11.0` 旧 Tauri NSIS 安装包静默原地覆盖升级**，最终交付并发布 **`v0.12.0`**。

**Architecture:** 采用「双轨并行 + 精确十进制黄金差分对账 + 纯 Go 原生重建」架构。数据与业务层按 `source → model → aggregate → report` 严格分层：所有 `history.db` v6 固定表 CRUD 通过 `sqlc` 编译期生成强类型 Go 代码运行在 `ncruces/go-sqlite3@v0.38.2`（`database/sql` 驱动）上（大表读取强制键集游标与 `SQL LIMIT` 批上限），仅对连接级 `PRAGMA`（含写连接 `WAL + FULL`）、`VACUUM INTO` 备份、v1→v6 结构迁移、外部变体只读库探测（`cache.db` / `cc-switch.db`）与 Antigravity 内存只读快照（经 `vfs/readervfs` + `OPEN_READONLY`）直调底层驱动 API。费用全链路延续 `v0.11.0` 的零 `f64` 精确十进制（`Decimal` + `math/big.Rat`），使 Rust `v0.11.0` 基准导出器 vs Go 黄金差分测试升级为**金额与计数逐字符精确相等（零浮点容差）**并固化离线金标。界面层彻底移除 WebView2 与 JSON IPC，由 `internal/app` 在进程内通过类型级隐私门禁（修订 6）直接驱动 `internal/ui`（`mygo/ui` + `plugins/glass` + `ui/chart` + `mygo/i18n`），以 `ui.NewTester` 核销原有全部 37 项前端交互契约，以受控延迟启动的 `plugins/automation`（隔离根预检严格先于 socket 监听）替代 Playwright/CDP 全部 18 项原生验收场景，并通过 `build/installer.nsh` 与一次性只读偏好迁移保障从旧 Tauri NSIS（含自选目录与防旧包降级）到 `v0.12.0` 的无残留无损原地升级。

**Tech Stack:** Go `1.27.3+`（本机 `1.27.4`，产品构建与测试强制 `CGO_ENABLED=0` + `GOFLAGS=-tags=mygo_nowebview`；竞态检测独立使用 `CGO_ENABLED=1` + Windows `gcc`）、`github.com/egoist/mygo@v0.11.1`（`mygo/ui`、`mygo/ui/chart`、`mygo/i18n`、`plugins/glass`、`plugins/automation`）、`github.com/sqlc-dev/sqlc`（经 `go.mod` `tool` 指令锁定版本，`go tool sqlc generate`）、`github.com/ncruces/go-sqlite3@v0.38.2`（纯 Go 完整 SQLite C API、`database/sql` 驱动与 `vfs/readervfs`）、`golang.org/x/sys/windows`、`time/tzdata` + 内嵌 CLDR `windowsZones` 映射、`github.com/BurntSushi/toml`、NSIS 3.13、Python（安装/升级/契约脚本）、GitHub Actions。

---

## 0. 已拍板架构决定、基线盘点与框架硬约束

### 0.1 全部四项核心决策（已拍板锁定）

| 编号 | 决策项 | 定稿结论 |
| --- | --- | --- |
| D1 | GUI 路线 | **一步到位纯 Go Native UI**：采用 `mygo/ui` + `plugins/glass` + `ui/chart` + `mygo/i18n` + `plugins/automation`，正式构建与打包均带 `mygo_nowebview`，彻底移除 `frontend/`、`src-tauri/`、WebView2 Runtime 与 Node/pnpm/Playwright 依赖 |
| D2 | SQLite + `sqlc` | **采用「`sqlc` + 底层驱动分层混用」**：`history.db` v6 固定表 CRUD 由 `sqlc` 编译期生成强类型代码（写库保留 `WAL + synchronous=FULL`，大表遍历强制 `(ts_seconds, ts_nanos, id)` 键集游标与 `LIMIT` 批上限）；连接级 `PRAGMA`、`VACUUM INTO`、v1→v6 结构迁移、外部变体只读库探测与 Antigravity 内存只读快照直调 `ncruces/go-sqlite3@v0.38.2`（Phase 0 按 `WAL + FULL` 跑 10 万行性能与内存门禁） |
| D3 | 旧 Tauri NSIS 原地升级 | **必须完整兼容**：通过 `mygo.json`（`main: "./cmd/tokenscope"`、`out: "build"`、`name: "tokenscope"`、`windows.displayName: "TokenScope"`）与 `build/installer.nsh` 实现禁止降级、继承/安全清理旧 Tauri 目录（含用户自选目录）、保留防旧包降级护栏键（`Uninstall\TokenScope` 设 `SystemComponent=1` 且无 `DisplayName`，既不重复显示又阻止已发布旧 Tauri 安装包降级）、迁移 `Run\TokenScope`，并在同意修订 6 后一次性只读迁移旧 WebView2 `localStorage` 偏好，维持 `v0.1.0–v0.11.0` 全矩阵与双链全绿 |
| D4 | 迁移基线与发行版本 | **基于已发布 `v0.11.0`（`origin/main` `566b266`）拉独立 worktree `feat/migrate-go-mygo` 迁移，完成后登记 `v0.11.0` 基线并发版 `v0.12.0`**（把已发布的 `v0.11.0` 安装包纳入升级验证，不改六项持久格式指纹，不超出 `MAX_ORIGINS = 7`，保持共同同意修订号 `6` 不变） |

### 0.2 `sqlc` + `ncruces/go-sqlite3@v0.38.2` 分层混用边界

| SQLite 访问场景 | 实现方式 | 理由与约束 |
| --- | --- | --- |
| `history.db` v6 全部 8 张固定表 CRUD（`history_meta`、`source_files`、`usage_events`、`event_aliases`、`event_origins`、`event_file_observations`、`ccs_daily_usage`、`import_runs`） | **`sqlc` 生成**（`internal/core/history/sqlcgen`） | 字段多（`usage_events` 17+ 列），编译期杜绝 `Scan` 错位与类型漂移；`Queries.WithTx(tx)` 原生支持 `BEGIN IMMEDIATE` 写事务与 `BEGIN DEFERRED` 冻结只读事务；大表遍历禁止无界 `:many`，强制 `(ts_seconds, ts_nanos, id) > (?, ?, ?)` 键集游标 + `LIMIT ?` |
| 连接级 `PRAGMA`（写连接 `journal_mode=WAL` + **`synchronous=FULL`** + `foreign_keys=ON` + `busy_timeout=5000`；只读连接 `mode=ro` + `query_only=ON`） | **`ncruces/go-sqlite3/driver.Open` 连接钩子** | `database/sql` 连接池内每条物理连接独立持有 PRAGMA，必须经驱动新建连接回调统一注入；与现有 Rust `history.rs:1373` 一致保留 `FULL`（绝不降至 `NORMAL`），并保留 WAL 切换并发初始化 deadline 重试与进程内迁移串行互斥锁 |
| `VACUUM INTO`（升级前备份与纠错备份） | **手写封装**（`db.ExecContext` 内联转义路径） | SQLite 语法不支持路径占位符且 `sqlc` 不建模行政命令 |
| `history.db` 跨版本结构迁移（v1→v2→…→v6） | **手写迁移事务**（`internal/core/history/migrate.go`） | 依赖运行时 `PRAGMA table_info` 探测、条件 `ALTER TABLE` 与旧表重建；`sqlc` 只消费权威 v6 `schema.sql` |
| 外部历史变体库只读探测（`cache.db` v3–v12、`cc-switch.db`） | **手写 `database/sql` 参数化查询** | 启动前需按 `PRAGMA table_info` 动态兼容缺失列（动态拼 `NULL AS ...`），`sqlc` 不支持动态拼列 |
| Antigravity CLI 只读内存快照（`conversation_summaries.db`、`conversations/*.db`） | **直调底层 `*sqlite3.Conn` + `vfs/readervfs`** | 上游 `ncruces/go-sqlite3@v0.38.2` 无 `Conn.Deserialize(..., DESERIALIZE_READONLY)`，且 `ext/serdes.Deserialize` 经 `Restore` 拷贝至可写内存库；必须先在内存拷贝重置 WAL 头字节 `[18:20]=[1,1]`，经 **`vfs/readervfs`（`IOCAP_IMMUTABLE` + `OPEN_READONLY`）** 注册唯一临时名并调用 `sqlite3.OpenFlags("file:<unique>?vfs=reader&immutable=1", sqlite3.OPEN_READONLY|sqlite3.OPEN_URI)`，配合 `Config(DBCONFIG_TRUSTED_SCHEMA, false)`、`Config(DBCONFIG_ENABLE_VIEW, false)`、`PRAGMA query_only=ON`、`PRAGMA temp_store=MEMORY`，零连接池、关闭即注销 |

> `sqlc` `:many` 会把单次查询结果一次性装入切片。为防止「全部时间」查询一次加载整库突破 256 MiB 预算，所有 `usage_events` 等大表扫描必须延续 Rust `history.rs:903` 的固定索引条件 + **`(ts_seconds, ts_nanos, id) > (?, ?, ?)` 键集游标 + `SQL LIMIT ?`** 单批上限流式分批读库，在 Go 内存侧精确过滤与聚合；CI 与提交钩子强制跑 `go tool sqlc diff` 防生成漂移。

### 0.3 `v0.11.0`（`566b266`）基线资产与权威常量

| 现有组件（`v0.11.0`） | 规模 | 迁移后归宿（`v0.12.0`） |
| --- | --- | --- |
| `crates/tokenscope-core/src` | 50,433 行（41 文件，含 `decimal.rs` 946 行） | `internal/core/**`（纯 Go + `sqlc` + `ncruces/go-sqlite3`） |
| `crates/tokenscope-core/tests` | 51,502 行（88 文件） | `internal/core/**/*_test.go` + `internal/core/integration_test/` |
| [model_display_catalog.json](../../../crates/tokenscope-core/data/model_display_catalog.json) | 37,394 行 | `internal/core/catalog/` 经 `//go:embed` 嵌入 |
| `src-tauri/src` | 7,140 行（6 文件） | `cmd/tokenscope/` + `internal/app/` + `internal/shell/` |
| `frontend/src`（源码 + 单测） | 36,662 行（124 文件） | `internal/ui/**`（`mygo/ui` + `plugins/glass` + `ui/chart` + `ui.NewTester`） |
| `frontend/scripts`（Playwright/CDP） | 36,594 行（70 文件，18 原生场景 + DPI） | `cmd/native-acceptance/` + `internal/e2e/`（`plugins/automation` + PNG WCAG 检测） |
| `scripts/` & `.github/` | ~19k 行 | 保留并适配 Go / `sqlc` / MyGo NSIS（移除 Rust/Node/pnpm/Playwright） |

**`v0.11.0` 权威持久格式与协议常量（`v0.12.0` 逐项保持一致，不触发不必要迁移与重同意）：**
- `cache_schema = "12"`、`history_schema = "6"`、`parser_revision = "3"`、`identity_revision = "1"`、**`pricing_index = "12"`**、`settings_format = "4"`
- **`PRIVACY_POLICY_REVISION = 6`**（`v0.11.0` 已同步精简数据源设置合规正文；`v0.11.0 → v0.12.0` 升级老用户免重复询问，修订 1–5 旧同意照常触发重同意）
- `MAX_ORIGINS = 7`（`v0.12.0` 不新增格式分组，直接满足上限）

### 0.4 `egoist/mygo` v0.11.1 纯 Go Native UI 专项硬约束

1. **禁止使用 `mygo/plugins/sqlite`**：其禁止 `BEGIN`/`VACUUM INTO` 且无只读内存 VFS；统一采用 0.2 节的 `sqlc` + `ncruces/go-sqlite3@v0.38.2`（含 `vfs/readervfs`）方案。
2. **Tauri NSIS → MyGo NSIS 原地升级四重分叉与防降级护栏**：MyGo 默认安装路径 `%LOCALAPPDATA%\Programs\<Name>`、卸载键 `HKCU\...\Uninstall\<identifier>`、自启键 `Run\<identifier>`（附 `--mygo-opened-at-login`）、且无内置降级检查；必须在 `mygo.json` 显式配置 `main: "./cmd/tokenscope"`、`out: "build"`、`name: "tokenscope"`、`windows.displayName: "TokenScope"`，并通过 `build/installer.nsh` 处理：① `customInit` 同时比较新旧两个卸载键 `DisplayVersion` 禁止降级，并在首次从旧 Tauri 升级时从 `Uninstall\TokenScope\InstallLocation`（及 `HKCU\Software\TokenScope`）读取真实旧目录（支持用户自选目录，绝不硬编码默认路径）以继承 `$INSTDIR` 或记录待清理目录；② `customInstall` 温和关闭并仅清理旧目录内旧 Tauri 程序文件/旧卸载器、迁移 `Run\TokenScope`，并将 `HKCU\...\Uninstall\TokenScope` 改写为**防旧包降级护栏键**（设 `SystemComponent = DWORD 1`、`DisplayVersion = "${VERSION}"`、`UninstallString = "\"$INSTDIR\Uninstall.exe\""`、`InstallLocation = "$INSTDIR"`，**不写 `DisplayName`**——Windows「设置 → 应用」与 `Get-UninstallEntry` 仅见唯一新版项，而已发布的旧 Tauri `v0.1.0–v0.11.0` 安装器无论静默 `/S` 或交互式运行均可识别 `v0.12.0` 并按 `allowDowngrades: false` 拦截降级）；③ `customUnInstall` 同步清除两个注册表键且**严禁触碰 `~/.tokenscope`**。
3. **MyGo 0.x Windows Native UI 已知边界与规避规范**：
   - `#2713`（Windows DirectWrite 缩放变换步进）→ 所有正文与数字均使用明确字号布局，不对文字容器施加动画缩放 transform；
   - `#2511`（Windows 双指触控板滚动偏快）→ Phase 0 实测 `ui.Scroll` / `ui.Table` 步幅并按需平滑；
   - `#2634`（同锚点双 `ui.Popover` panic）→ 强制单锚点最多一个 `ui.Popover`，hover/focus/click 固定浮层统一走单一状态机容器；
   - `#2123`（Windows `NewTray` 异步失败不返错）→ 增加托盘创建后状态复核并接入 `startup_diagnostics`；
   - `#2297`（Windows 原生 DWM vibrancy 模糊偏弱）→ 玻璃卡片与导航模糊统一用 `github.com/egoist/mygo/plugins/glass`（`glass.Blur` / `glass.Glass`）自定义 GPU 着色器，在 Windows 10 与 Windows 11 上一致呈现。
4. **单实例、自动化启动顺序隔离与构建标签**：
   - **正式打包标签**：`mygo build` 在 Windows 上默认只加 `mygo_nodownload,mygo_noinspector`，**不会自动加 `mygo_nowebview`**；正式打包必须显式设置 **`CGO_ENABLED=0`** 与 **`GOFLAGS=-tags=mygo_nowebview`**（经 `mygo build` 的 `productionTags()` 合并为 `mygo_nowebview,mygo_nodownload,mygo_noinspector`），并在打包后校验最终二进制不含 WebView2 符号串且忽略 `MYGO_AUTOMATION`；
   - **验收插件监听顺序防泄露**：`egoist/mygo@v0.11.1` 的 `plugins/automation` 在 Windows 的包 `init()` 中直接读取 `MYGO_AUTOMATION` 并创建监听 socket，早于 `main()` 执行（且 Go 按包路径排序初始化，`"github.com/egoist/..."` 早于本仓包）。**禁止**在验收二进制中匿名导入自动监听的 `plugins/automation`；必须采用受控延迟启动接法（在 `plugins/automation` 增加 `mygo_automation_manual` 构建标签抑制 `init()` 自动监听并导出 `automation.Listen(path string) error`——提上游 PR，合入前以最小跟踪补丁/模块 `replace` 固定），验收构建带 `-tags "mygo_nowebview,acceptance,mygo_automation_manual"`，在 `main()` 严格校验 `TOKENSCOPE_ACCEPTANCE_ROOT` 与 socket 路径归属隔离根**全部通过后**才启动监听；任一非法即退出码 `2`、零端点创建、零目录副作用。
5. **时间（含 Windows 本地时区 IANA 映射）、精确十进制与 Win32 文件安全**：内嵌 `import _ "time/tzdata"` 实现 `jiff compatible` DST 消歧；**特别约束**：Windows 上 Go 的 `time.Local.String()` 恒返 `"Local"` 而非 IANA 名称，导致 CCS 日汇总按 `source_tz == tz_label` 匹配漏算，必须通过 `golang.org/x/sys/windows` 读取 `GetDynamicTimeZoneInformation` 的 `TimeZoneKeyName` 并经内嵌 CLDR `windowsZones` 映射为权威 IANA ID（如 `China Standard Time` → `Asia/Shanghai`）；token 累计用 `CheckedAddU64` + `BigUint`；费用全链路用 `Decimal`（三层单调上限 + 原始文本直解析，零 `float64`）与 `math/big.Rat`；Antigravity SQLite 快照通过 `golang.org/x/sys/windows` 实现 `FILE_SHARE_READ` + `FILE_FLAG_OPEN_REPARSE_POINT` + `GetFileInformationByHandle`（`NumberOfLinks == 1`）+ 非空 `-journal` 立即判不可用。
6. **无 CGO 产品门禁与 `-race` 竞态检测分离**：Go 的 `-race` 在 Windows 上强依赖 CGO 与 C 编译器（设置 `CGO_ENABLED=0` 运行 `go test -race` 必然失败）。产品构建与常规单测保持 `CGO_ENABLED=0`，竞态检测拆分为独立步骤设置 `CGO_ENABLED=1`（使用 Windows `gcc` 并在 CI 中显式核查工具链）。

---

## 1. 必须保持的核心不变量

1. **严格只读边界**：绝不向 `.claude`、`.codex`、`.cc-switch`、`.workbuddy`、`.workbuddy-ai`、`.gemini/antigravity-cli` 执行任何写入、移动或删除；Antigravity SQLite 永远经 Win32 独占共享读 + 非空 `-journal` 拒读 + 内存 WAL 回放 + `vfs/readervfs`（`OPEN_READONLY`）读取，源目录零副作用。
2. **持久数据原地兼容与无损升级**：`~/.tokenscope/history.db`（v6，文本型四桶，`WAL + synchronous=FULL`）、`settings.toml`（格式 v4）、`pricing.toml`、双快照 JSON、`pricing-index.json`（v12）、`window-state.json`、`view-cache.json`、`history.db.backup-v*` 命名以及 `v0.1.0–v0.11.0` 旧 Tauri NSIS 覆盖升级全链（含用户自选目录升级与防旧包降级）100% 兼容；六项持久格式指纹逐字节一致；同意修订 6 后首次升级须**一次性纯只读迁移**旧 WebView2 `localStorage` 偏好（`tokenscope-theme`、`tokenscope-token-colors`、`tokenscope-view-filters` 含 `rollupsMode`/`detail_only`），升级后首屏主题、配色与总览统计口径零跳变。
3. **隐私门禁零副作用（修订 6，类型级隔离）**：未同意修订 6（[privacy.md](../../privacy.md) + [terms.md](../../terms.md)）前，零 `logs/` 目录创建、零数据库打开、零来源扫描、零旧 `EBWebView` / 偏好读取、零设置/窗口状态落盘；所有业务视图与操作仅在 `privacy.Gate.RequireBusiness()` 返回非空句柄后可达；未同意关窗强制弹退出确认（忽略已记忆 `close_action`）。
4. **全链路精确十进制与零漂移口径**：遵循 `v0.11.0` [stats-semantics.md](../../stats-semantics.md)——JSON（`json.RawMessage`）与外置 `pricing.toml` 原始数字文本直入 `Decimal` 绝不经过 `float64`；三层单调上限（输入 `±308`/128 位、旧历史兼容 `-451`、中间 `±1024`/2049 位、输出 `±1000`/2001 位）确保非负费用顺序无关与分组无关；日汇总用 `math/big.Rat` 精确线性可行性求解（零容差）；CCS 旧 `f64` 截断金额重导按 `Unchanged` 静默原位补齐且**严禁改动 `import_run_id` 与 `revision`**；256 MiB 保留预算覆盖全部 `Decimal` 系数与首次翻页按需费用。
5. **模型身份、去重与未知口径**：未收录模型与 Antigravity `unknown` 永远未知（不按 0 吞掉）；三来源独立候选按精确 `Decimal` 取最高费用；`model_stats_key` 严禁传入计价、请求身份或 CCS 覆盖判定；来源删文件/停用不删历史（仅 Antigravity 稳定全零终值显式退选）。
6. **时间与冻结查询会话**：存储一律 UTC RFC3339；Windows 本地时区必须解析为真实 IANA 标签以正确匹配 CCS `source_tz`；一次查询冻结一次 `as_of`、价格修订与只读 SQLite 事务；四组互斥时间参数按 `jiff compatible` 换算并截断晚于 `as_of` 的记录；时刻模式排除日汇总并提示；游标 v2 过期结构化返回 `query_expired`。
7. **视觉、精简数据源 UI、无障碍与双语一致**：完整复刻 `v0.11.0` [DESIGN.md](../../../DESIGN.md)——玻璃拟态（`plugins/glass`）、明暗双主题与 Windows 原生标题栏同步、WCAG AA 对比度（正文 ≥ 4.5:1、静止控件描边 ≥ 3:1）、画布缓慢柔光（`ReduceMotion` 静止）；主界面采用纯十进制字符串 half-up 四舍五入，悬浮详情原样去尾零展示精确十进制（总览卡首行标签「当前范围费用」/ `"Current scope"`，表格行「本行费用」/ `"Row cost"`）；设置页「数据源」为 `v0.11.0` 极简形态（「自动读取间隔」置顶 + 5 应用名与总开关 + 旧自定义配置按需弹窗「重置为默认」+ 复用后端 `SourceStatus.Diagnostics`）；删前端前须逐项核销 `interaction-contracts.mjs` 全部 37 项行为契约。
8. **验收密闭性与发布隔离**：`-tags "mygo_nowebview,acceptance,mygo_automation_manual"` 在解析任何路径**及创建任何自动化 socket 端点之前**强校验 `TOKENSCOPE_ACCEPTANCE_ROOT`（拒真实 7 目录、祖先/子目录、重解析点与硬链接 `nlink > 1`）与自动化端点归属隔离根，非法即退出码 `2` 且零副作用；发布构建强制带 `GOFLAGS=-tags=mygo_nowebview`（合并 `mygo_nodownload,mygo_noinspector`）。

---

## 2. 目标仓库结构（100% 纯 Go）

```text
tokenscope/
├── go.mod / go.sum                         # Go 1.27.3+（含 tool 指令锁定 mygo 与 sqlc）
├── mygo.json                               # 纯 Go Native UI 配置（v0.11.0 起步，发布递增至 0.12.0）
├── sqlc.yaml                               # sqlc 配置（engine: sqlite, sql_package: database/sql）
├── build/installer.nsh                     # NSIS 钩子：禁降级 + 清理旧 Tauri 目录/卸载键/自启键
├── locales/                                # MyGo i18n 目录（zh-Hans.json / en.json → 强类型 Go 词条包）
├── resources/                              # 应用图标、托盘图标、应用品牌 SVG 图标、docs/terms.md
├── testdata/
│   ├── fixtures/                           # 从 crates/tokenscope-core/tests/fixtures 迁入的合成夹具
│   └── golden/                             # 从 v0.11.0（566b266）Rust 基准导出固化的脱敏金标与输入夹具
├── cmd/
│   ├── tokenscope/                         # 唯一 GUI 主程序（main.go + acceptance_on/off.go）
│   ├── print-persistent-formats/           # 输出六项持久格式紧凑 JSON（pricing_index="12"）
│   ├── diff-harness/                       # 迁移期 Rust v0.11.0 基准 vs Go 精确十进制黄金差分 CLI
│   └── native-acceptance/                  # 纯 Go 原生验收驱动（经受控 plugins/automation 驱动 18 场景）
├── internal/
│   ├── core/
│   │   ├── sqliteengine/                   # ncruces/go-sqlite3@v0.38.2：WAL+FULL 钩子、VACUUM INTO、readervfs RO
│   │   ├── bigint/ & decimal/ & model/     # BigUint、任意精度 Decimal + math/big.Rat、受检算术、UsageEvent
│   │   ├── timeutil/ & fsutil/ & acceptance/ & logging/  # timeutil 含 Windows IANA 映射
│   │   ├── settings/ & persistentformat/   # settings.toml v4 事务锁（含旧 WebView2 偏好一次性只读迁移）+ 修订 6 同意校验
│   │   ├── cache/                          # 旧 cache.db 只读一次性迁移（动态列手写 SQL）
│   │   ├── history/
│   │   │   ├── sql/schema.sql              # history.db v6 权威 DDL（sqlc 输入）
│   │   │   ├── sql/queries.sql             # 全部固定表 CRUD 与批量查询（sqlc 输入）
│   │   │   ├── sqlcgen/                    # go tool sqlc generate 生成代码
│   │   │   ├── migrate.go                  # v1→v6 原子升级与升级前备份（手写）
│   │   │   ├── correction.go               # VACUUM INTO 纠错备份与跨会话/Codex 身份升级
│   │   │   └── history.go                  # 历史库门面、CCS 旧 f64 静默补齐、高水位与冻结只读事务
│   │   ├── source/
│   │   │   ├── discovery/ & projectpath/
│   │   │   ├── claude/ & codex/ & workbuddy/ & antigravity/
│   │   ├── dedupe/ & modelid/ & catalog/   # //go:embed model_display_catalog.json
│   │   ├── openrouter/ & modelsdev/ & pricing/（含 pricing/rollup 精确 BigRat 求解器）
│   │   ├── ccsimport/                      # cc-switch.db 只读三步导入（动态列手写 SQL）
│   │   ├── aggregate/ & query/ & collectionstatus/ & report/
│   ├── app/
│   │   ├── privacy/                        # 隐私修订 6 状态机（嵌入 privacy.md/terms.md）与类型级门禁
│   │   ├── controller/                     # 进程内应用状态机（查询会话、KeepAlive、翻页保护、后台轮询）
│   │   └── format/                         # 纯十进制 half-up / exact 金额格式化与双语 token 刻度
│   ├── shell/
│   │   ├── tray/                           # 托盘常驻、左键恢复、双语菜单重建与状态诊断
│   │   ├── windowstate/                    # window-state.json 物理像素与多显示器相交校验
│   │   └── autostart/                      # mygo.App.SetOpenAtLogin（旧 Run\TokenScope 迁移）+ acceptance shim
│   └── ui/
│       ├── theme/                          # DESIGN.md 浅/深双语义 Token、画布柔光渲染、WCAG 常量
│       ├── components/                     # 玻璃卡片、四形态按钮、Segmented、NoticeBar、单锚点费用浮层、滚动表
│       ├── charts/                         # 基于 ui/chart：按日纵柱 + 三维度逐行自适应横柱 + 缩放滑块
│       ├── dialogs/                        # 隐私政策弹窗、未同意退出、关窗三态、重置数据源二次确认、CCS 导入确认
│       └── views/                          # RootView、DashboardView、SettingsView（极简数据源）、AboutPanel
└── scripts/ & .github/                     # 纯 Go + Python 验收/NSIS 升级矩阵/Release 流水线
```

---

## 3. 分步实施任务（Phase 0 – Phase 7，共 24 项）

> **执行纪律（全任务通用）**：
> - 先基于 `v0.11.0`（`origin/main` `566b266`）创建独立 worktree：`git worktree add ../tokenscope-go -b feat/migrate-go-mygo origin/main`；
> - 严格 TDD：每项先写红测试并确认失败，再写最小实现跑绿，随后独立提交；
> - 联网拉取 Go 依赖前在 PowerShell 设置代理：`$env:HTTP_PROXY = "http://127.0.0.1:7897"; $env:HTTPS_PROXY = "http://127.0.0.1:7897"`；
> - PowerShell 多条命令分开或用 `;`，禁用 `&&`；严禁 `git commit --no-verify`；所有测试严禁触碰真实 `~/.tokenscope` 与真实 agent 目录。

---

### Phase 0：纯 Go 工具链、`sqlc` + SQLite 与 Native UI 渲染 PoC 门禁

#### Task 1: 初始化 Go 模块、锁定 `mygo`/`sqlc` 工具链与纯 Go `mygo.json`

**Files:**
- Create: `go.mod`, `sqlc.yaml`, `mygo.json`
- Create: `locales/zh-Hans.json`, `locales/en.json`
- Create: `internal/core/persistentformat/format.go`
- Test: `internal/core/persistentformat/format_test.go`
- Ref: [persistent_format.rs](../../../crates/tokenscope-core/src/persistent_format.rs), [tauri.conf.json](../../../src-tauri/tauri.conf.json)

**Step 1: Write the failing test**

对齐 `v0.11.0` 六项持久格式指纹（注意 `pricing_index` 已为 `"12"`）：

```go
// internal/core/persistentformat/format_test.go
package persistentformat_test

import (
	"testing"

	"github.com/ywltby/tokenscope/internal/core/persistentformat"
)

func TestPersistentFormatJSONKeysAndOrder(t *testing.T) {
	got := persistentformat.Current().ToJSON()
	want := `{"cache_schema":"12","history_schema":"6","parser_revision":"3","identity_revision":"1","pricing_index":"12","settings_format":"4"}`
	if got != want {
		t.Fatalf("persistent format mismatch:\n got: %s\nwant: %s", got, want)
	}
}
```

**Step 2: Run test to verify it fails**

Run:
```powershell
$env:HTTP_PROXY = "http://127.0.0.1:7897"; $env:HTTPS_PROXY = "http://127.0.0.1:7897"
go mod init github.com/ywltby/tokenscope
go test ./internal/core/persistentformat -v
```
Expected: FAIL with `undefined: persistentformat.Current`

**Step 3: Write minimal implementation**

1. 锁定依赖与工具（写入 `go.mod` `tool` 指令，零全局漂移）：
   ```powershell
   $env:HTTP_PROXY = "http://127.0.0.1:7897"; $env:HTTPS_PROXY = "http://127.0.0.1:7897"
   go get github.com/egoist/mygo@v0.11.1
   go get -tool github.com/egoist/mygo/cmd/mygo@v0.11.1
   go get -tool github.com/sqlc-dev/sqlc/cmd/sqlc@latest
   ```
2. 创建 `mygo.json`（显式配置 `"main": "./cmd/tokenscope"` 与 `"out": "build"`，避免 `mygo build` 默认编仓库根 `.` 并输出到 `dist`；迁移期版本号先保持基线 `"0.11.0"`，Task 24 发版前统一由 `bump_version.py` 递增至 `"0.12.0"`）：
   ```json
   {
     "name": "tokenscope",
     "identifier": "io.github.ywltby.tokenscope",
     "version": "0.11.0",
     "main": "./cmd/tokenscope",
     "out": "build",
     "icon": "resources/icon.png",
     "resources": ["docs/terms.md"],
     "i18n": { "dir": "locales", "source": "zh-Hans" },
     "linux": { "webview": false },
     "windows": {
       "displayName": "TokenScope",
       "installDirName": "TokenScope",
       "installerInclude": "build/installer.nsh"
     }
   }
   ```
3. 创建 `sqlc.yaml`（`engine: "sqlite"`, `sql_package: "database/sql"`, `emit_empty_slices: true`, `emit_pointers_for_null_types: true`）、`locales/{zh-Hans,en}.json` 与 `internal/core/persistentformat/format.go`（`PricingIndex: "12"`）。

**Step 4: Run test to verify it passes**

Run:
```powershell
go test ./internal/core/persistentformat -v
go tool sqlc version
```
Expected: PASS 且输出 `sqlc` 锁定版本号。

**Step 5: Commit**

```powershell
git add go.mod go.sum mygo.json sqlc.yaml locales/zh-Hans.json locales/en.json internal/core/persistentformat/
git commit -m "chore(go): 基于 v0.11.0 初始化纯 Go 模块、mygo.json 与 sqlc 配置" -m "锁定 Go 1.27+、egoist/mygo v0.11.1 与 sqlc 工具链，对齐 v0.11.0 六项持久格式指纹（pricing_index=12）与纯 Go 打包元数据。"
```

---

#### Task 2: `ncruces/go-sqlite3@v0.38.2` + `sqlc` 分层能力与 `WAL + FULL` 10 万行性能 PoC 门禁

**Files:**
- Create: `internal/core/sqliteengine/engine.go`
- Create: `internal/core/history/sql/{schema,queries}.sql`（最小探针表，Task 7 补全 v6 全表）
- Generated: `internal/core/history/sqlcgen/*.go`
- Test: `internal/core/sqliteengine/engine_test.go`
- Ref: [sqlite_snapshot.rs](../../../crates/tokenscope-core/src/source/antigravity_cli/sqlite_snapshot.rs), [history.rs](../../../crates/tokenscope-core/src/history.rs)

**Step 1: Write the failing test**

验证 5 项硬需求：① `ncruces/go-sqlite3/driver.Open` 连接钩子为连接池内每条新建物理写连接注入 `journal_mode=WAL` + **`synchronous=FULL`（`2`）** + `foreign_keys=ON`（`1`）+ `busy_timeout=5000`，并显式读回验证；② `sqlcgen.New(ro).WithTx(snapTx)` 在 `BEGIN DEFERRED` 冻结只读事务下与并发写严格隔离；③ `VACUUM INTO` 热备份；④ 真实只读内存快照（`vfs/readervfs` + `sqlite3.OpenFlags("file:<unique>?vfs=reader&immutable=1", sqlite3.OPEN_READONLY|sqlite3.OPEN_URI)` + `Config(DBCONFIG_TRUSTED_SCHEMA/ENABLE_VIEW, false)` + `PRAGMA query_only=ON`）：**先读回预置 `generation == "2"` 证明真实载入表数据**，再断言 `INSERT` 精确返回 `sqlite3.READONLY`、预置 `VIEW` 被 `DBCONFIG_ENABLE_VIEW=false` 拒绝、源目录零写入；⑤ 在同一 **`WAL + FULL`** 配置下跑 10 万行写入/扫描与 `runtime.MemStats` 基准：

```go
// internal/core/sqliteengine/engine_test.go
package sqliteengine_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ncruces/go-sqlite3"
	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
)

func TestSQLiteEngineWithSqlcFullSyncFrozenTxVacuumAndReadOnlySnapshot(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "history.db")

	rw, err := sqliteengine.OpenReadWrite(dbPath, 5*time.Second)
	if err != nil {
		t.Fatalf("open rw: %v", err)
	}
	defer rw.Close()

	// 1) 在新建物理写连接上读回 WAL + FULL + foreign_keys，防止降至 NORMAL。
	var journalMode string
	var syncMode, foreignKeys int
	if err := rw.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&journalMode); err != nil || journalMode != "wal" {
		t.Fatalf("journal_mode = %q, err=%v, want wal", journalMode, err)
	}
	if err := rw.QueryRowContext(ctx, `PRAGMA synchronous`).Scan(&syncMode); err != nil || syncMode != 2 {
		t.Fatalf("synchronous = %d, err=%v, want 2 (FULL)", syncMode, err)
	}
	if err := rw.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&foreignKeys); err != nil || foreignKeys != 1 {
		t.Fatalf("foreign_keys = %d, err=%v, want 1", foreignKeys, err)
	}

	if _, err := rw.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS history_meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);
		CREATE VIEW IF NOT EXISTS v_meta AS SELECT key, value FROM history_meta;
	`); err != nil {
		t.Fatalf("ddl: %v", err)
	}
	q := sqlcgen.New(rw)
	if err := q.UpsertMeta(ctx, sqlcgen.UpsertMetaParams{Key: "generation", Value: "1"}); err != nil {
		t.Fatalf("sqlc upsert: %v", err)
	}

	ro, err := sqliteengine.OpenReadOnly(dbPath, 5*time.Second)
	if err != nil {
		t.Fatalf("open ro: %v", err)
	}
	defer ro.Close()
	snapTx, err := sqliteengine.BeginFrozenReadTx(ctx, ro)
	if err != nil {
		t.Fatalf("begin frozen tx: %v", err)
	}
	defer snapTx.Rollback()
	snapQ := sqlcgen.New(ro).WithTx(snapTx)

	if v, err := snapQ.GetMeta(ctx, "generation"); err != nil || v != "1" {
		t.Fatalf("frozen before write = %q, err=%v", v, err)
	}
	if err := q.UpsertMeta(ctx, sqlcgen.UpsertMetaParams{Key: "generation", Value: "2"}); err != nil {
		t.Fatalf("concurrent write: %v", err)
	}
	if v, err := snapQ.GetMeta(ctx, "generation"); err != nil || v != "1" {
		t.Fatalf("frozen snapshot leaked new value = %q, err=%v", v, err)
	}

	srcDir := t.TempDir()
	bak := filepath.Join(srcDir, "history.db.backup-v6")
	if err := sqliteengine.VacuumInto(ctx, rw, bak); err != nil {
		t.Fatalf("vacuum into: %v", err)
	}
	beforeSnap := snapshotDirFingerprint(t, srcDir)
	raw, err := os.ReadFile(bak)
	if err != nil {
		t.Fatalf("read backup: %v", err)
	}
	mem, err := sqliteengine.OpenSnapshotReadOnly(raw)
	if err != nil {
		t.Fatalf("open readonly snapshot: %v", err)
	}
	defer mem.Close()

	// 4a) 先读回预置 generation，杜绝“空库表不存在导致 INSERT 报错误绿”。
	gotGen, err := mem.QueryString(`SELECT value FROM history_meta WHERE key = 'generation'`)
	if err != nil || gotGen != "2" {
		t.Fatalf("snapshot generation = %q, err=%v, want \"2\"", gotGen, err)
	}
	// 4b) 写入必须精确返回 SQLITE_READONLY。
	if err := mem.Exec(`INSERT INTO history_meta VALUES ('x', 'y')`); !errors.Is(err, sqlite3.READONLY) {
		t.Fatalf("readonly snapshot write err = %v, want sqlite3.READONLY", err)
	}
	// 4c) 禁用视图后查询预置视图必须被拒绝。
	if _, err := mem.QueryString(`SELECT value FROM v_meta WHERE key = 'generation'`); err == nil {
		t.Fatalf("disabled view unexpectedly succeeded")
	}
	// 4d) 源目录零写入、零 sidecar 副作用。
	if afterSnap := snapshotDirFingerprint(t, srcDir); afterSnap != beforeSnap {
		t.Fatalf("source dir mutated:\nbefore=%s\nafter=%s", beforeSnap, afterSnap)
	}
}
```

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/core/sqliteengine -v
```
Expected: FAIL with package not found

**Step 3: Write minimal implementation**

锁定依赖 `go get github.com/ncruces/go-sqlite3@v0.38.2`（含 `driver`、`embed` 与 `vfs/readervfs`），编写最小 `schema.sql` / `queries.sql` 并生成 `sqlcgen`，实现 `internal/core/sqliteengine/engine.go` 与 `BenchmarkHistory100kRows`：
- 写连接：`SetMaxOpenConns(1)` + `driver.Open` 物理连接钩子注入 `journal_mode=WAL`（含并发首次初始化对 `SQLITE_BUSY`/`SQLITE_READONLY` 的 deadline 小步重试，对齐 `history.rs:1360-1370`）、**`synchronous=FULL`**、`foreign_keys=ON`、`busy_timeout=5000`；
- 只读连接：`mode=ro` + 连接钩子注 `PRAGMA query_only=ON` + `busy_timeout=5000`，`BeginFrozenReadTx` 立刻查 `sqlite_master` 锁定 WAL 快照；
- `OpenSnapshotReadOnly(raw []byte)`：复制字节并把头字节 `[18:20]` 设为 `[1, 1]`（回滚模式防探测 WAL），以原子递增唯一名调用 `readervfs.Create(name, bytes.NewReader(img))`，使用 `sqlite3.OpenFlags("file:"+name+"?vfs=reader&immutable=1", sqlite3.OPEN_READONLY|sqlite3.OPEN_URI)` 打开后立刻设置 `Config(DBCONFIG_TRUSTED_SCHEMA, false)`、`Config(DBCONFIG_ENABLE_VIEW, false)`、`PRAGMA query_only=ON`、`PRAGMA temp_store=MEMORY`，并在封装 `Close()` 中释放连接并调用 `readervfs.Delete(name)`。

**Step 4: Run test and benchmark gate（拆分无 CGO 构建与 CGO 竞态检测）**

Run:
```powershell
go tool sqlc generate
# 1) 无 CGO 产品单测与 WAL+FULL 性能门禁
$env:CGO_ENABLED = "0"
go test -v ./internal/core/sqliteengine
go test -bench=BenchmarkHistory100kRows -benchmem ./internal/core/sqliteengine
# 2) 独立竞态检测（Go -race 需要 CGO_ENABLED=1 与 Windows gcc）
$env:CGO_ENABLED = "1"
go test -race -v ./internal/core/sqliteengine
```
Expected: 无 CGO 单测与 `-race` 均 PASS，在 **`WAL + FULL`** 下 10 万行扫描 `< 500ms` 且单连接内存受控。若实测未达标，立即以同一测试（保留 `FULL` 与只读快照契约）对比 `modernc.org/sqlite` 或 `mattn/go-sqlite3`（`CGO_ENABLED=1`）后再进 Task 3。

**Step 5: Commit**

```powershell
git add go.mod go.sum internal/core/sqliteengine/ internal/core/history/sql/ internal/core/history/sqlcgen/
git commit -m "feat(storage): 验证 ncruces/go-sqlite3 与 sqlc 分层能力及 WAL+FULL 门禁" -m "锁定 ncruces/go-sqlite3 v0.38.2，验证连接池 WAL+FULL 钩子、sqlc 冻结只读事务、VACUUM INTO、readervfs 只读内存快照与 10 万行性能基线。"
```

---

#### Task 3: MyGo Native UI + `plugins/glass` + 受控 `plugins/automation` 预检与正式打包 PoC 门禁

**Files:**
- Create: `internal/ui/theme/tokens.go`
- Create: `internal/core/acceptance/preflight.go`（最小隔离根与自动化端点归属预检，Task 6 扩展全量规则）
- Create: `cmd/tokenscope/main.go`（最小 Native UI 窗口 + 玻璃卡片 + 中文排版 + 暗黑标题栏 PoC）
- Create: `cmd/tokenscope/automation_on.go`（`//go:build acceptance && mygo_automation_manual`，导出 `startAutomation(path string) error`——**绝不在 `init()` 监听**）
- Create: `cmd/tokenscope/automation_off.go`（`//go:build !acceptance`）
- Create: `cmd/tokenscope/preflight_test.go`（直接拉起验收二进制验证非法根拒绝早于监听端点创建）
- Test: `internal/ui/theme/tokens_test.go`
- Ref: [DESIGN.md](../../../DESIGN.md)

**Step 1: Write the failing test**

1. 用 `ui.NewTester` 验证浅/深双主题 Token 全部满足 WCAG AA（正文 ≥ 4.5:1、静止控件描边 ≥ 3.0:1），并验证中文标题与带 `Key` 的按钮在无头渲染的无障碍树中可见；
2. 编写 `cmd/tokenscope/preflight_test.go`：给已编译的验收二进制设置**非法 `TOKENSCOPE_ACCEPTANCE_ROOT`**（如真实 `~/.tokenscope` 或缺失）并同时设置 `MYGO_AUTOMATION=<temp>\should-not-exist.sock` 直接启动，断言：**退出码严格为 `2`、`<temp>\should-not-exist.sock` 未创建、真实用户目录与临时目标目录零变化**：

```go
// internal/ui/theme/tokens_test.go
package theme_test

import (
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/ui/theme"
)

func TestDesignTokensMeetWCAGContrast(t *testing.T) {
	for _, dark := range []bool{false, true} {
		p := theme.Palette(dark)
		if ratio := theme.ContrastRatio(p.Text, p.SurfaceSolid); ratio < 4.5 {
			t.Fatalf("dark=%v text/surface contrast = %.2f, want >= 4.5", dark, ratio)
		}
		if ratio := theme.ContrastRatio(p.OnAccent, p.AccentFill); ratio < 4.5 {
			t.Fatalf("dark=%v onAccent/accentFill contrast = %.2f, want >= 4.5", dark, ratio)
		}
		if ratio := theme.ContrastRatio(p.ControlStroke, p.Canvas); ratio < 3.0 {
			t.Fatalf("dark=%v controlStroke/canvas contrast = %.2f, want >= 3.0", dark, ratio)
		}
	}
}

func TestHeadlessTesterRendersChineseGlassCard(t *testing.T) {
	view := func(c *ui.Context) {
		theme.Apply(c, false)
		ui.Column(c).Fill().Padding(20).Children(func() {
			ui.Text(c, "用量汇总").Heading(1)
			ui.PrimaryButton(c, "刷新").Key("refresh-btn")
		})
	}
	tt := ui.NewTester(view, 980, 620)
	if !tt.HasText("用量汇总") {
		t.Fatalf("missing Chinese heading in texts: %q", tt.Texts())
	}
	if btn, ok := tt.AccessByRole(ui.RoleButton, "刷新"); !ok || btn.Bounds.W <= 0 {
		t.Fatalf("refresh button missing from accessibility tree: %+v", btn)
	}
}
```

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/ui/theme ./cmd/tokenscope -v
```
Expected: FAIL with package not found

**Step 3: Write minimal implementation**

1. 实现 `internal/ui/theme/tokens.go`（1:1 录入 [DESIGN.md](../../../DESIGN.md) §2 语义色与控件材质，不使用 transform 文字缩放避开 `#2713`）；
2. 解决 `plugins/automation` 启动顺序漏洞：在 `plugins/automation` 通过受控延迟启动接法（`mygo_automation_manual` 抑制包 `init()` 自动监听并导出 `automation.Listen(path string) error`，向 `egoist/mygo` 提上游 PR，合入前以最小跟踪补丁固定），在 `cmd/tokenscope/main.go` 入口强制顺序执行：① `acceptance.ValidateRoot()` 校验隔离根 → ② 校验 `MYGO_AUTOMATION` 端点父目录经规范化后位于已校验隔离根内且无重解析点 → ③ 任一失败即刻 `os.Exit(2)`（零端点、零目录改动）→ ④ 全部通过后才调用 `startAutomation(validatedPath)`；
3. 补齐最小 `build/installer.nsh` 占位文件使 `mygo.json` 可通过正式打包命令编译，并在 Windows 下实测 Direct3D 11 + `plugins/glass`（`glass.Blur`）+ 中文排版 + `c.SetZoom(1.5/2.0)` + 受控 `MYGO_AUTOMATION` socket `windows`/`tree`/`capture`/`idle` 通道。

**Step 4: Run test, preflight negative check, and official packaging gate**

Run:
```powershell
# 1) 无 CGO 单测与双标签编译
$env:CGO_ENABLED = "0"
go test -v ./internal/ui/theme
go build -tags "mygo_nowebview,mygo_noinspector" -o build/poc/tokenscope.exe ./cmd/tokenscope
go build -tags "mygo_nowebview,acceptance,mygo_automation_manual" -o build/poc/tokenscope-acceptance.exe ./cmd/tokenscope
# 2) 非法根启动验收二进制预检测试（断言退出码 2、未创建端点、两端目录零变化）
go test -tags "mygo_nowebview,acceptance,mygo_automation_manual" -v ./cmd/tokenscope -run TestAcceptancePreflightBlocksBeforeAutomationListen
# 3) 独立竞态检测（CGO_ENABLED=1 + gcc）
$env:CGO_ENABLED = "1"
go test -race -v ./internal/ui/theme
# 4) 正式打包命令实测（显式带 mygo_nowebview，验证产物可启动且无 WebView2 符号）
$env:CGO_ENABLED = "0"
$env:GOFLAGS = "-tags=mygo_nowebview"
go tool mygo build -platform windows/amd64
```
Expected: 全部测试 PASS；非法根测试断言退出码 `2` 且零 socket 创建；正式命令产出 `build/windows-amd64/tokenscope.exe` 与 `build/windows-amd64/tokenscope-setup-0.11.0-amd64.exe`，验证产出的 `tokenscope.exe` 可正常启动并渲染原生窗口、二进制中不含 `WebView2Loader.dll` / `CreateCoreWebView2EnvironmentWithOptions`、且忽略 `MYGO_AUTOMATION`。

**Step 5: Commit**

```powershell
git add internal/ui/theme/ internal/core/acceptance/preflight.go cmd/tokenscope/ build/installer.nsh
git commit -m "feat(ui): 建立原生主题、受控自动化预检并验证正式打包门禁" -m "验证无 CGO + mygo_nowebview 渲染、隔离根预检严格先于自动化监听及正式 mygo build 产物可启动。"
```

> **Phase 0 退出门禁（全部三项实证通过后，方可进入 Phase 1 全量移植）：**
> 1. **真实驱动读回快照与 `WAL + FULL` 实证**：`ncruces/go-sqlite3@v0.38.2` 新建写连接读回 `journal_mode=wal` 与 `synchronous=2`，`vfs/readervfs` 只读快照读回 `generation`、写入返 `sqlite3.READONLY`、禁用视图被拒、源目录零写入，且 `WAL + FULL` 下 10 万行基准达标；
> 2. **隔离根预检先于监听实证**：非法 `TOKENSCOPE_ACCEPTANCE_ROOT` + 携带 `MYGO_AUTOMATION` 直接启动验收二进制，实证退出码 `2`、未创建端点文件、两端目录零变化；
> 3. **正式打包产出可启动原生程序实证**：`CGO_ENABLED=0` + `GOFLAGS=-tags=mygo_nowebview` + `go tool mygo build -platform windows/amd64` 产出安装包与可执行文件，实证原生窗口可启动、无 WebView2 符号串、忽略 `MYGO_AUTOMATION`。

---

### Phase 1：核心基础层（`BigUint`、`Decimal`/`BigRat`、时区、设置）与 `sqlc` 统一历史库

#### Task 4: 核心数据模型、`BigUint`、`Decimal`/`BigRat`（`v0.11.0` 全链路十进制）与受检算术

**Files:**
- Create: `internal/core/bigint/biguint.go`
- Create: `internal/core/decimal/decimal.go`, `internal/core/decimal/rat.go`
- Create: `internal/core/model/model.go`
- Test: `internal/core/bigint/biguint_test.go`, `internal/core/decimal/decimal_test.go`, `internal/core/model/model_test.go`
- Ref: `crates/tokenscope-core/src/{bigint,decimal,model}.rs`, `crates/tokenscope-core/tests/token_overflow_contract.rs`

**Step 1: Write the failing test**

严格覆盖 `v0.11.0` `decimal.rs` 与 `bigint.rs` 全部契约：① `BigUint` `Small(uint64)` 零堆快路径 + `HeapBytes()` + `2^53 - 1` JSON 安全整数边界；② `Decimal` 四层单调数量级边界（`INPUT` msb 308/lsb -308/128 位、`LEGACY_INPUT` lsb -451、`INTERMEDIATE` ±1024/2049 位、`OUTPUT` ±1000/2001 位、`MAX_TEXT_BYTES = 4096`）；③ 顺序无关校验（`[5e999, 5e999, 1e999]` 与 `[5e1000, 5e1000, 1e1000]` 任意排列成败与结果逐位一致）；④ `ParseRawJSONNumber` / `ParseRawTOMLNumber`（含下划线 `1_000.5`）完整保真 19 位相邻小数不坍缩；⑤ `ToLegacyF64String()` 精确识别历史 `f64` 截断串（如 `"12144.004567890123456789"` → `"12144.004567890124"`）；⑥ `CheckedAddU64` 溢出显式报错：

```go
// internal/core/decimal/decimal_test.go
package decimal_test

import (
	"testing"

	"github.com/ywltby/tokenscope/internal/core/decimal"
)

func TestDecimalPreserves19DigitPrecisionAndOrderIndependence(t *testing.T) {
	a, err := decimal.ParseRawJSONNumber("0.1234567890123456789")
	if err != nil {
		t.Fatalf("parse a: %v", err)
	}
	b, err := decimal.ParseRawJSONNumber("0.1234567890123456790")
	if err != nil {
		t.Fatalf("parse b: %v", err)
	}
	if a.Cmp(b) >= 0 {
		t.Fatalf("expected a < b without f64 collapse: a=%s b=%s", a, b)
	}
	orRate, err := decimal.ParseRawJSONNumber("0.00000014")
	if err != nil {
		t.Fatalf("parse orRate: %v", err)
	}
	perM, err := orRate.CheckedMulPow10(6)
	if err != nil || perM.String() != "0.14" {
		t.Fatalf("0.00000014 * 1e6 = %s, err=%v", perM, err)
	}
	legacy, err := decimal.ParseInput("12144.004567890123456789")
	if err != nil {
		t.Fatalf("parse legacy: %v", err)
	}
	if got, ok := legacy.ToLegacyF64String(); !ok || got != "12144.004567890124" {
		t.Fatalf("ToLegacyF64String = (%q, %v)", got, ok)
	}
}
```

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/core/bigint ./internal/core/decimal ./internal/core/model -v
```
Expected: FAIL with package not found

**Step 3: Write minimal implementation**

- `internal/core/bigint/biguint.go`：`small uint64` 快路径 + `*big.Int` 慢路径 + `HeapBytes()`。
- `internal/core/decimal/decimal.go`：规范化任意精度有符号十进制 `{neg bool, coeff bigint.BigUint, exp10 int32}`（零唯一表示、非零无尾随十进制 0），完整复刻 `v0.11.0` `decimal.rs` 的四层 `Bounds`、`ParseRawJSONNumber`、`ParseRawTOMLNumber`、`CheckedAdd`/`Sub`/`Mul`/`MulPow10`、`ValidateOutputBounds`、`ToLegacyF64String`、`HeapBytes()` 与规范去尾零字符串输出；`rat.go` 封装 Go 标准库 `math/big.Rat` 供 `pricing/rollup` 使用。
- `internal/core/model/model.go`：五应用枚举、`CheckedAddU64`、`TokenCounts`、`BigTokenCounts`、`UsageEvent`、`ValidateBuckets()`、`NativeIdentity()`。

**Step 4: Run test to verify it passes**

Run:
```powershell
go test -race ./internal/core/bigint ./internal/core/decimal ./internal/core/model -v
```
Expected: PASS

**Step 5: Commit**

```powershell
git add internal/core/bigint/ internal/core/decimal/ internal/core/model/
git commit -m "feat(core): 实现 BigUint、全链路精确 Decimal/BigRat 与统一事件模型" -m "完整对齐 v0.11.0 decimal.rs 四层单调数量级边界、原始文本直解析与旧 f64 识别，覆盖五应用枚举与 SF08 受检算术。"
```

---

#### Task 5: 时区（`time/tzdata` + Windows IANA 映射）、`jiff compatible` DST 消歧与四组互斥时间范围

**Files:**
- Create: `internal/core/timeutil/{timeutil,local_tz_windows,local_tz_other,windows_zones}.go`
- Test: `internal/core/timeutil/timeutil_test.go`
- Ref: `crates/tokenscope-core/src/aggregate.rs`, `crates/tokenscope-core/src/report.rs`, `crates/tokenscope-core/tests/query_time_range.rs`

**Step 1: Write the failing test**

验证：① `America/New_York` 春季缺口（`2026-03-08 02:30` → `03:30-04:00`）与秋季重叠（`2026-11-01 01:30` → 首次 `01:30-04:00`）；② 四组互斥时间参数、整日对齐归入自然日与 `as_of` 截断；③ **Windows 本地时区 IANA 标签映射**：注入系统北京时间（`TimeZoneKeyName = "China Standard Time"`），断言 `ResolveTZ("local")` 返回的 `tz_label` 严格等于 `"Asia/Shanghai"`（而非 Go 默认的 `"Local"`），未知 Windows 键才安全回退 `"local"`。

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/core/timeutil -v
```
Expected: FAIL with package not found

**Step 3: Write minimal implementation**

内嵌 `import _ "time/tzdata"` 与 CLDR `windowsZones` 映射表（地区码优先 + `001` 默认回退），在 `local_tz_windows.go` 中通过 `golang.org/x/sys/windows` 调用 `GetDynamicTimeZoneInformation` 读取系统 `TimeZoneKeyName` 并经 `time.LoadLocation` 核验后输出权威 IANA `tz_label`；实现 `ResolveTZ`、`ResolveLocalCompatible` 与 `ResolveQueryRange`。

**Step 4: Run test to verify it passes**

Run:
```powershell
go test -race ./internal/core/timeutil -v
```
Expected: PASS

**Step 5: Commit**

```powershell
git add internal/core/timeutil/
git commit -m "feat(core): 实现内嵌 tzdata、Windows IANA 映射、DST 消歧与时间范围解析" -m "内嵌 IANA 时区库与 CLDR windowsZones 映射确保 Windows 本地时区解析为真实 IANA 标签，精确还原 jiff compatible 消歧与时间边界规则。"
```

---

#### Task 6: 原子文件、验收隔离根预检、滚动日志与 `settings.toml` v4 事务锁（修订 6 + 旧 WebView2 偏好迁移）

**Files:**
- Create: `internal/core/fsutil/{fsutil,fsutil_windows}.go`
- Create: `internal/core/acceptance/{acceptance,trace}.go`
- Create: `internal/core/logging/logging.go`
- Create: `internal/core/settings/{settings,legacy_webview_prefs}.go`
- Test: `internal/core/acceptance/acceptance_test.go`, `internal/core/settings/{settings,legacy_webview_prefs}_test.go`, `internal/core/logging/logging_test.go`
- Ref: `crates/tokenscope-core/src/{fsutil,acceptance,acceptance_trace,logging,settings}.rs`, `crates/tokenscope-core/tests/settings_transactions.rs`, `frontend/src/lib/viewFilters.ts`

**Step 1: Write the failing test**

验证：① 验收隔离根预检拒绝 7 个真实目录（含祖先、子目录、Windows 联接与硬链接 `nlink > 1`）并校验自动化端点路径归属隔离根；② `settings.Update` 并发读改写不丢字段（对齐 `v0.11.0` 并发字段合并修复 `6d5db75`）、`SETTINGS_FORMAT_REVISION = 4`、**`PRIVACY_POLICY_REVISION = 6`**（修订 1–5 均触发 `StaleRevision`）、`ResetSourceToDefault(agent)` 仅重置目标应用目录配置并保留当前 `enabled`；③ **旧 WebView2 `localStorage` 偏好一次性纯只读迁移**：构造合成 `EBWebView\Default\Local Storage\leveldb`（含 `tokenscope-theme="dark"`、`tokenscope-token-colors`、`tokenscope-view-filters` 含 `by`/`agent`/`preset`/`rollupsMode="detail_only"`/`drill`/`modelKeyVersion`），断言未同意修订 6 前**零读取**、同意后首次启动一次性只读解析并原子落盘至 `settings.toml` `[ui]` 区段（含 `legacy_ui_prefs_migrated = true`）、源 LevelDB 目录零写入零锁文件、损坏记录安全降级默认不阻断启动；④ 日志目录只读时降级 `stderr` 不阻断启动。

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/core/fsutil ./internal/core/acceptance ./internal/core/logging ./internal/core/settings -v
```
Expected: FAIL with package not found

**Step 3: Write minimal implementation**

实现 `fsutil`（原子写 + Win32 重解析点/链接数）、`acceptance`、`logging` 与 `settings`（使用 `github.com/BurntSushi/toml`，增加向后兼容的可选 `[ui]` 区段保存 `theme`、`token_colors` 与 `view_filters` 含 `rollups_mode`/`detail_only`、`drill`、`model_key_version`）；在 `legacy_webview_prefs.go` 中实现纯内存只读扫描旧 Tauri `%LOCALAPPDATA%\io.github.ywltby.tokenscope\EBWebView\Default\Local Storage\leveldb`（解析 `*.ldb`/`*.sst` 与 `*.log` 中 `tauri.localhost` 键，绝不写入 `LOCK` 或修改原目录），仅在隐私门禁放行后执行一次并幂等记位。

**Step 4: Run test to verify it passes**

Run:
```powershell
go test -race ./internal/core/fsutil ./internal/core/acceptance ./internal/core/logging ./internal/core/settings -v
```
Expected: PASS

**Step 5: Commit**

```powershell
git add internal/core/fsutil/ internal/core/acceptance/ internal/core/logging/ internal/core/settings/ go.mod go.sum
git commit -m "feat(core): 实现原子写、隔离根预检、滚动日志与 settings v4 及旧偏好迁移" -m "对齐 v0.11.0 共同同意修订 6、并发字段合并与来源重置默认事务，并补充同意后一次性纯只读迁移旧 WebView2 主题、四桶配色与筛选偏好。"
```

---

#### Task 7: `sqlc` 全量 `history.db`（v1→v6、`WAL + FULL`、键集分批）、CCS 旧精度静默补齐、旧 `cache.db` 迁移与格式指纹工具

**Files:**
- Modify: `internal/core/history/sql/{schema,queries}.sql`（补全 v6 全 8 张表 DDL 与静态 CRUD 查询；大表扫描强制键集游标 + `LIMIT`）
- Generated: `internal/core/history/sqlcgen/*.go`
- Create: `internal/core/history/{history,migrate,correction}.go`
- Create: `internal/core/cache/legacy.go`
- Create: `cmd/print-persistent-formats/main.go`
- Modify: `internal/core/persistentformat/format.go`（直接引用真实常量）
- Test: `internal/core/history/{history,migrate}_test.go`, `internal/core/cache/legacy_test.go`
- Ref: [history.rs](../../../crates/tokenscope-core/src/history.rs), `crates/tokenscope-core/src/{cache,retry}.rs`, [inspect_history.py](../../../scripts/inspect_history.py)

**Step 1: Write the failing test**

覆盖全部历史库红线：① `scripts/make_legacy_cache.py` 产出的 v10 `cache.db` 只读一次性迁移并经 [inspect_history.py](../../../scripts/inspect_history.py) `--verify-manifest` 通过；② v1/v2/v5 旧库升级至 v6 并生成 `history.db.backup-v<old>`（进程内迁移锁保护多并发首次打开不撞车），同版本重开不建新备份；③ 写连接打开后校验 `journal_mode=wal` 与 **`synchronous=2 (FULL)`**；④ 未知未来版本 `user_version = 99` 拒开且保留原文件；⑤ Antigravity 全零退选 + 删除最大 `id` 后 `max_event_id` 高水位永不重分配 `row_id`；⑥ `VACUUM INTO` 纠错备份先成再合并；⑦ **`sqlc` 键集分批上限不变量**：构造跨多批、含大量**完全相同 `(ts_seconds, ts_nanos)` 仅 `id` 递增**的记录集，经 `ForEachRowBatchWindow`（底层调 `sqlc` 带 `(ts_seconds, ts_nanos, id) > (?, ?, ?)` 与 `LIMIT ?` 的查询）全量遍历，断言**零漏行、零重复、严格有序**，并用 `runtime.MemStats` 断言大库全时间扫描峰值内存受单批上限约束（非整库加载）；⑧ **`v0.11.0` CCS 旧 `f64` 精度静默补齐不变量**：旧库 `source_cost_usd = "12144.004567890124"`（`import_run_id = run_1`）重导精确值 `"12144.004567890123456789"` 时，预览判 `Unchanged`（不报冲突）、提交仅原位更新金额并**保持 `import_run_id = run_1` 与 `revision` 不变**、不吞两批间新增原生请求、再次重导幂等。

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/core/cache ./internal/core/history ./cmd/print-persistent-formats -v
```
Expected: FAIL

**Step 3: Write minimal implementation**

补全 `schema.sql` 与 `queries.sql`（**禁止**对 `usage_events` 定义无 `LIMIT` 的 `:many` 查询；所有扫描查询强制保留 `(ts_seconds, ts_nanos, id) > (?, ?, ?)` 键集游标与显式 `LIMIT ?`）并执行 `go tool sqlc generate`；在 `history.go`、`migrate.go`、`correction.go` 中保留 `WAL + FULL`、进程内迁移互斥锁、经 `sqlcgen.New(db).WithTx(tx)` 实现全套历史库读写、`Option<Decimal>` 精确金额读写、旧 `f64` 截断补齐判定、高水位分配与冻结只读事务；在 `cache/legacy.go` 用动态列探测只读查询实现旧 `cache.db` 一次性迁移；在 `cmd/print-persistent-formats` 输出与 `v0.11.0` 逐字节一致的六项指纹 JSON。

**Step 4: Run test and verify against `v0.11.0` fingerprint**

Run:
```powershell
go tool sqlc generate
go tool sqlc diff
go test -race ./internal/core/cache ./internal/core/history -v
go run ./cmd/print-persistent-formats
```
Expected: PASS，且 `print-persistent-formats` 输出与 `v0.11.0` 的 `cargo run --locked -p tokenscope --example print_persistent_formats` 逐字节一致。

**Step 5: Commit**

```powershell
git add internal/core/history/ internal/core/cache/ internal/core/persistentformat/ cmd/print-persistent-formats/
git commit -m "feat(history): 基于 sqlc 实现统一历史库 v1-v6、键集分批、旧精度补齐与指纹工具" -m "将 history.db v6 固定表 CRUD 交由 sqlc 生成，保持 WAL+FULL、键集游标 LIMIT 分批、迁移并发锁、纠错备份与 CCS 旧 f64 静默补齐。"
```

---

### Phase 2：来源发现与五大 Agent 适配器

#### Task 8: 跨工具项目路径规范化与多根来源发现层

**Files:**
- Create: `internal/core/source/projectpath/normalize.go`, `internal/core/source/discovery/discovery.go`
- Test: `internal/core/source/projectpath/normalize_test.go`, `internal/core/source/discovery/discovery_test.go`
- Ref: `crates/tokenscope-core/src/source/{project_path,discovery,mod}.rs`

**Step 1: Write the failing test**

覆盖 Windows 盘符/UNC/`file://` 一次百分号解码归一、`RootTracker` 按分量前缀归并、同应用最小根认领与跨应用相等/父子冲突双方拒读。

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/core/source/projectpath ./internal/core/source/discovery -v
```
Expected: FAIL

**Step 3: Write minimal implementation**

实现 `projectpath` 与 `discovery`（含启动期环境快照 `CODEX_HOME`/`CLAUDE_CONFIG_DIR` 与 `DirVisitLedger` 防环/防联接越界）。

**Step 4: Run test to verify it passes**

Run:
```powershell
go test -race ./internal/core/source/projectpath ./internal/core/source/discovery -v
```
Expected: PASS

**Step 5: Commit**

```powershell
git add internal/core/source/projectpath/ internal/core/source/discovery/
git commit -m "feat(source): 实现项目路径规范化与多根来源发现层" -m "复刻跨工具绝对路径归一、分量前缀根归并状态机及同应用重叠/跨应用冲突判定。"
```

---

#### Task 9: Claude Code 与 Codex 适配器

**Files:**
- Create: `internal/core/source/claude/{claude,projects}.go`, `internal/core/source/codex/codex.go`
- Test: `internal/core/source/claude/claude_test.go`, `internal/core/source/codex/codex_test.go`
- Ref: `crates/tokenscope-core/src/source/{claude,claude_projects,codex}.rs`

**Step 1: Write the failing test**

复用 `crates/tokenscope-core/tests/fixtures/{claude,codex,project-path}/` 编写三件套测试与 Claude 5m/1h 分档、`claude-copy` 证据、`~/.claude.json` 正向映射、Codex v7 `(thread_id, response_id)` 强响应身份与压缩补计回归。

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/core/source/claude ./internal/core/source/codex -v
```
Expected: FAIL

**Step 3: Write minimal implementation**

流式 `bufio.Reader` + `encoding/json` 严格解析，完整移植 Claude Code 与 Codex 适配器。

**Step 4: Run test to verify it passes**

Run:
```powershell
go test -race ./internal/core/source/claude ./internal/core/source/codex -v
```
Expected: PASS

**Step 5: Commit**

```powershell
git add internal/core/source/claude/ internal/core/source/codex/
git commit -m "feat(source): 移植 Claude Code 与 Codex 日志适配器" -m "覆盖 5m/1h 缓存写分档、跨会话复制证据、~/.claude.json 正向映射与 Codex v7 强响应身份及压缩补计。"
```

---

#### Task 10: WorkBuddy（国内版 & 国际版）适配器

**Files:**
- Create: `internal/core/source/workbuddy/workbuddy.go`
- Test: `internal/core/source/workbuddy/workbuddy_test.go`
- Ref: `crates/tokenscope-core/src/source/workbuddy.rs`

**Step 1: Write the failing test**

复用 `crates/tokenscope-core/tests/fixtures/workbuddy/` 编写三件套测试，严格验证只读 `projects/**/*.jsonl`、`rawUsage` 唯一容器、`input = prompt - cached`、`status: incomplete` 跳过、两版本应用身份独立。

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/core/source/workbuddy -v
```
Expected: FAIL

**Step 3: Write minimal implementation**

实现 `internal/core/source/workbuddy/workbuddy.go` 服务 `~/.workbuddy` 与 `~/.workbuddy-ai`。

**Step 4: Run test to verify it passes**

Run:
```powershell
go test -race ./internal/core/source/workbuddy -v
```
Expected: PASS

**Step 5: Commit**

```powershell
git add internal/core/source/workbuddy/
git commit -m "feat(source): 移植 WorkBuddy 国内版与国际版适配器" -m "按 WB03/WB09 规范只读 projects JSONL 与 rawUsage 容器，保持两版本独立身份与 OpenAI 桶语义。"
```

---

#### Task 11: Antigravity CLI 适配器（Win32 只读共享锁 + 回滚日志保护 + 内存 WAL 回放 + `readervfs` 只读快照）

**Files:**
- Create: `internal/core/source/antigravity/{adapter,sqlite_snapshot,sqlite_snapshot_windows,sqlite_snapshot_other,workspace,native_models}.go`
- Test: `internal/core/source/antigravity/{adapter,sqlite_snapshot,workspace,native_models}_test.go`
- Ref: [sqlite_snapshot.rs](../../../crates/tokenscope-core/src/source/antigravity_cli/sqlite_snapshot.rs), `crates/tokenscope-core/src/source/antigravity_cli/{workspace,native_models}.rs`, `crates/tokenscope-core/src/source/antigravity_cli.rs`

**Step 1: Write the failing test**

严格对齐现有 Rust 两条契约并分别用合成库验收：① 仅发现 `transcript.jsonl`、`</USER_REQUEST>` 后 `<USER_SETTINGS_CHANGE>` 窄匹配；② 写者留 `-wal` 无 `-shm` 时 Win32 `FILE_SHARE_READ` 零写入读最新工作区；③ **非空回滚日志立即判不可用**：合成库存在非空 `<db>-journal`（无论有无 `-wal`）时，即使主库只读句柄可打开也必须立即返回 `Unusable`，杜绝读出写者异常退出遗留的未回滚脏页；④ **硬链接 `nlink > 1` / 重解析点 / 损坏 WAL 帧**立即返 `Unusable`；⑤ **分层重试契约（双合成库分别验收）**：
- 合成工作区索引库（`workspace.go` / `conversation_summaries.db`）：遇活跃写者共享冲突时，底层 `sqlite_snapshot.Capture` 立即释放全部 OS 句柄后返回 `ErrSharingViolation`，仅 `workspace.go` 在释放全部句柄后执行 `[50ms, 150ms]` 两轮短退避（分别验证重试期间释放锁恢复成功与重试耗尽返回占有提示）；
- 合成逐会话模型库（`native_models.go` / `conversations/*.db`）：遇活跃写者共享冲突时**只试一次**、绝不退避重试、立即返回 `Unusable`；
⑥ 全零终值显式退选及候选步骤会话库补模型。

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/core/source/antigravity -v
```
Expected: FAIL

**Step 3: Write minimal implementation**

- `sqlite_snapshot` 共用快照层：**绝不内置 sleep 重试**；经 `golang.org/x/sys/windows` 以 `FILE_SHARE_READ` + `FILE_FLAG_OPEN_REPARSE_POINT` + `GetFileInformationByHandle` 依次打开主库、检查 `<db>-journal`（非空立即返回 `ErrUnusable`）、打开可选 `-wal`（若无 `-wal` 且首次无 `-journal` 再二次确认 `<db>-journal` 仍不存在或为空，完全对齐 `sqlite_snapshot.rs:375-380`），读入内存并校验 64 MiB 双重上限后立即释放全部 OS 句柄；纯内存执行 WAL 三分类回放，重置头字节 `[18:20]=[1,1]` 后直调 `sqliteengine.OpenSnapshotReadOnly`（`vfs/readervfs` + `OPEN_READONLY` + 禁 `TRUSTED_SCHEMA`/`ENABLE_VIEW`）查询受限列；遇共享冲突时释放全部句柄并按 `parent == nil` 区分返回 `ErrSharingViolation`（仅工作区索引）或 `ErrUnusable`（逐会话模型库）。
- `workspace.go`：仅在此层对 `ErrSharingViolation` 在全部句柄释放后执行 `[50ms, 150ms]` 短退避（对齐 `workspace.rs:125`）。
- `native_models.go`：单次尝试 `Capture`（对齐 `native_models.rs`），不重试。

**Step 4: Run test to verify it passes**

Run:
```powershell
go test -race ./internal/core/source/antigravity -v
```
Expected: PASS

**Step 5: Commit**

```powershell
git add internal/core/source/antigravity/
git commit -m "feat(source): 移植 Antigravity CLI 适配器与 Win32 受保护内存快照" -m "复刻非空回滚日志拒读、仅工作区索引释放句柄后短重试与逐会话单次尝试契约、WAL 回放及 readervfs 只读快照。"
```

---

### Phase 3：模型身份、精确十进制三来源计价、CCS 导入与查询管线

#### Task 12: 模型结构身份、跨渠道别名与内嵌规范展示名目录

**Files:**
- Create: `internal/core/modelid/identity.go`, `internal/core/catalog/catalog.go`, `internal/core/catalog/model_display_catalog.json`
- Test: `internal/core/modelid/identity_test.go`, `internal/core/catalog/catalog_test.go`
- Ref: `crates/tokenscope-core/src/{model_identity,model_display}.rs`, `crates/tokenscope-core/src/pricing/model_stats.rs`

**Step 1: Write the failing test**

覆盖等价键归一、`CONFIRMED_MODEL_ALIASES`、`DN-C18` 隐式同末段自 ID 不误判冲突、`model_stats_key` 与 `canonical_identity_key` 严格隔离、Antigravity `unknown` 不借名。

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/core/modelid ./internal/core/catalog -v
```
Expected: FAIL

**Step 3: Write minimal implementation**

用 `//go:embed model_display_catalog.json` 嵌入规范目录并实现双源可信选名。

**Step 4: Run test to verify it passes**

Run:
```powershell
go test -race ./internal/core/modelid ./internal/core/catalog -v
```
Expected: PASS

**Step 5: Commit**

```powershell
git add internal/core/modelid/ internal/core/catalog/
git commit -m "feat(model): 实现模型等价身份、统计分组键与内嵌展示名目录" -m "使用 go:embed 嵌入规范目录并复刻双源可信选名，严格隔离统计分组键与计价/覆盖身份键。"
```

---

#### Task 13: 精确十进制双线上价格源、三来源计价与 `BigRat` 日汇总凸包择价

**Files:**
- Create: `internal/core/openrouter/openrouter.go`, `internal/core/modelsdev/modelsdev.go`
- Create: `internal/core/pricing/{pricing,external_toml,rollup,index}.go`
- Test: `internal/core/openrouter/openrouter_test.go`, `internal/core/modelsdev/modelsdev_test.go`, `internal/core/pricing/{pricing,rollup}_test.go`
- Ref: `crates/tokenscope-core/src/{openrouter,modelsdev,pricing,sync_diag}.rs`, `crates/tokenscope-core/src/pricing/rollup.rs`

**Step 1: Write the failing test**

覆盖 `v0.11.0` 全链路十进制计价全部硬要求：① OpenRouter、models.dev（`json.RawMessage`）与外置 `pricing.toml`（原始 TOML 字节原文提取，**绝不经过 `float64`**）加载裸数字 `0.1234567890123456789` 与字符串完全等价、相邻 19 位长小数精确比价；② OpenRouter `"0.00000014"` 精确换算为 `"0.14"`；③ `pricing.toml` 单条 `nan`/`inf`/负值逐条拒绝不拖垮整文件；④ 分隔符边界前缀回退、分段/峰谷/5m & 1h 派生（精确 `Decimal` 算术，零容差）、`INDEX_VERSION = 12`（旧 `v11` 索引拒读重建）与 `Pricing.RetainedBytes()` 记账全部 `Decimal` 系数；⑤ `pricing/rollup.go` 经 Go 标准库 `math/big.Rat` 执行精确高斯消元（含 `1/3` 顶点与 round6–round11 全部 12 轮复核反例）。

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/core/openrouter ./internal/core/modelsdev ./internal/core/pricing -v
```
Expected: FAIL

**Step 3: Write minimal implementation**

- `openrouter` / `modelsdev`：全部价格输入先解为 `json.RawMessage` 直入 `decimal.ParseRawJSONNumber` / `ParseInput`；快照写出规范十进制字符串并兼容读取旧版裸 JSON 数字快照。
- `pricing/external_toml.go`：对 `pricing.toml` 采用原生词法/区间提取原始数值字面量直入 `decimal.ParseRawTOMLNumber`（杜绝 TOML 解析库隐式走 `float64`）。
- `pricing/pricing.go` & `pricing/rollup.go`：全程 `Decimal` + `math/big.Rat`，实现 `EstimateForAgent`、`INDEX_VERSION = 12` 与完整保留字节记账。

**Step 4: Run test to verify it passes**

Run:
```powershell
go test -race ./internal/core/openrouter ./internal/core/modelsdev ./internal/core/pricing -v
```
Expected: PASS

**Step 5: Commit**

```powershell
git add internal/core/openrouter/ internal/core/modelsdev/ internal/core/pricing/
git commit -m "feat(pricing): 实现零 f64 精确十进制三来源计价与 BigRat 日汇总择价" -m "对齐 v0.11.0 原始文本直解析、INDEX_VERSION=12、Decimal 保留字节记账与标准库 math/big.Rat 精确线性可行性求解。"
```

---

#### Task 14: 全局去重与 CCS 只读手动导入三步流（精确十进制金额）

**Files:**
- Create: `internal/core/dedupe/dedupe.go`, `internal/core/ccsimport/ccs.go`
- Test: `internal/core/dedupe/dedupe_test.go`, `internal/core/ccsimport/ccs_test.go`
- Ref: `crates/tokenscope-core/src/{dedupe,import/ccs}.rs`

**Step 1: Write the failing test**

验证 `cc-switch.db` 只读动态列查询直接把 `total_cost_usd` 原文解析为 `Decimal`（零 `f64` 绕道）、`Preview` → `Commit`（并集写入 + 别名转移 + 旧 `f64` 精度静默补齐不动 `import_run_id` + A/B/C 类日汇总覆盖判定）→ `Discard`。

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/core/dedupe ./internal/core/ccsimport -v
```
Expected: FAIL

**Step 3: Write minimal implementation**

实现 `dedupe` 与 `ccsimport`（外部 `cc-switch.db` 动态列探测手写只读 SQL，入库走 Task 7 的 `sqlc` 事务封装）。

**Step 4: Run test to verify it passes**

Run:
```powershell
go test -race ./internal/core/dedupe ./internal/core/ccsimport -v
```
Expected: PASS

**Step 5: Commit**

```powershell
git add internal/core/dedupe/ internal/core/ccsimport/
git commit -m "feat(import): 移植全局去重器与精确十进制 CCS 只读手动导入" -m "实现 cc-switch.db 只读三步导入与原文本 Decimal 解析，保持别名转移与日汇总覆盖不变量。"
```

---

#### Task 15: 四维度聚合、不可变查询会话、256 MiB 保留预算与统一故障诊断

**Files:**
- Create: `internal/core/aggregate/aggregate.go`, `internal/core/collectionstatus/status.go`, `internal/core/query/query.go`, `internal/core/report/report.go`
- Test: `internal/core/aggregate/aggregate_test.go`, `internal/core/query/query_test.go`, `internal/core/report/report_test.go`
- Ref: `crates/tokenscope-core/src/{aggregate,collection_status,query,report}.rs`

**Step 1: Write the failing test**

覆盖：① 聚合 `Decimal` 中间护栏累加 + 落定前统一 `ValidateOutputBounds()`（保证任意排序与维度分组结果逐位一致）；② `query_begin` 128 位命名空间、冻结只读事务与游标 v2 `query_expired`；③ **Windows 本地时区 CCS 日汇总对齐回归**：以系统北京时间（`China Standard Time`）、CCS 来源时区 `Asia/Shanghai` 为夹具，分别以 `tz = "local"` 与显式 `tz = "Asia/Shanghai"` 执行按日汇总查询，断言两者的请求数、四桶、费用与 `mismatched`（均为空）**完全一致**；④ **256 MiB 保留预算全覆盖**（`Pricing`、`RollupSelection`、`RollupDrillIndex` 与首次翻页按需生成的 `DrillRollupRow.cost` 原子追记，小预算注入超限显式报错且释放后归零）；⑤ 统一后端 `SourceStatus.Diagnostics`（含文件级联接冲突、旧显式缺失目录、`CODEX_HOME` 成对不误报与代表路径告警标题，对齐 `v0.11.0` `4ad4f6a`）。

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/core/aggregate ./internal/core/collectionstatus ./internal/core/query ./internal/core/report -v
```
Expected: FAIL

**Step 3: Write minimal implementation**

完整移植 `aggregate`、`collectionstatus`、`query` 与 `report`（串行采集、去重、Antigravity 冻结映射、`Trigger::Auto` 日志降级与 `view-cache.json` 读写）。

**Step 4: Run test to verify it passes**

Run:
```powershell
go test -race ./internal/core/aggregate ./internal/core/collectionstatus ./internal/core/query ./internal/core/report -v
```
Expected: PASS

**Step 5: Commit**

```powershell
git add internal/core/aggregate/ internal/core/collectionstatus/ internal/core/query/ internal/core/report/
git commit -m "feat(query): 实现精确十进制聚合、256 MiB 保留预算与统一来源故障诊断" -m "完整移植不可变查询会话、首次翻页预算追记、统一 SourceStatus 诊断与串行采集编排。"
```

---

### Phase 4：Rust `v0.11.0` vs Go 精确十进制黄金差分对账门禁与离线金标固化

#### Task 16: 可重放 Rust `v0.11.0` 基准导出器、88 套核心回归移植与零容差黄金差分对账

**Files:**
- Create（迁移期基准工具，Task 24 随 `crates/` 一并清理）: `crates/tokenscope-core/examples/export_golden_oracle.rs`
- Create: `cmd/diff-harness/main.go`
- Create: `testdata/golden/`（固化脱敏输入夹具、冻结时钟参数与 `v0.11.0` `566b266` Rust 基准输出 JSON，供删 Rust 后 CI 永久重放）
- Create: `internal/core/integration_test/`（按领域移植 `v0.11.0` 全部 88 个核心集成测试）
- Test: `internal/core/integration_test/golden_differential_test.go`
- Ref: `crates/tokenscope-core/src/report.rs`（`normalize()` 对 `query_id`/`generated_at`/`duplicates_dropped` 的去会话化口径）, `crates/tokenscope-core/tests/{golden_reconciliation,review_regressions,query_memory_budget}.rs`

**Step 1: Write the failing test**

编写具备**双引擎实时差分**与**离线金标重放**双模式的测试套件：
1. **固定 Rust 基准程序**：新增 `crates/tokenscope-core/examples/export_golden_oracle.rs`（直接链接 `v0.11.0` `tokenscope-core`，接收 `--workspace <dir> --now <RFC3339> --tz <tz> --out <json>`），与 `cmd/diff-harness` 各自运行在**两份字节完全相同的隔离输入副本**和**同一冻结时钟**下；
2. **去会话化翻页与精确比较契约**：因 `query_id` 按查询会话生成且分页游标绑定 `query_id`（见 `report.rs:6462`），双引擎**各自使用自己的游标完整翻完所有明细页与下钻页**（绝不交叉复传游标），比较前仅剥离会话专属字段（`query_id`、不透明 `cursor`、`generated_at` 与表征本轮解析行为的 `duplicates_dropped`），对以下全部业务事实断言**逐字段、逐字符 100% 精确相等（十进制金额字符串零容差）**：
   - `SummaryReport`（四桶、请求数、总费用字符串、分组键与顺序、覆盖提示与 `SourceStatus.Diagnostics`）；
   - 完整翻页展开后的明细序列（每行 `row_id` 如 `event:<id>` / `rollup:...`、精确顺序、四桶、精确十进制费用、模型与项目归属）；
   - `PricingView` 与规范化 `history.db` 事实转储（覆盖五应用、多根重叠/联接冲突、CCS 导入与旧 `f64` 重导补齐、三来源 19 位长小数/分段/峰谷/分档价格、跨日 DST 与旧库 v1→v6 迁移）。

**Step 2: Run test to expose any diff**

Run:
```powershell
go test ./internal/core/integration_test -run TestGoldenDifferential -v
```
Expected: 捕获所有序列化、排序、`row_id`、诊断键或边界差异（初期 FAIL）。

**Step 3: Eliminate every discrepancy, freeze golden artifacts, and finish 88-suite port**

逐项修齐双引擎差异并补全全部 88 套核心回归用例；在实时差分清零后，用 `export_golden_oracle` 导出并冻结脱敏金标产物至 `testdata/golden/`（记录基线提交 SHA `566b266`、冻结时钟与输入夹具哈希），使 `TestGoldenReplay` 在 Task 24 删除 Rust 之后仍可作为无 Rust 依赖的常驻 CI 回归门禁运行。

**Step 4: Run full core verification gate**

Run:
```powershell
go tool sqlc diff
$env:CGO_ENABLED = "0"
go test ./internal/core/...
go test -tags acceptance ./internal/core/...
$env:CGO_ENABLED = "1"
go test -race ./internal/core/...
go test -tags acceptance -race ./internal/core/...
```
Expected: `sqlc` 零漂移、实时双引擎差分与 `testdata/golden/` 离线金标重放及全部 88 套核心回归测试 **0 失败、0 偏差**；隔离真实规模压测热查询与内存达标。

**Step 5: Commit**

```powershell
git add crates/tokenscope-core/examples/export_golden_oracle.rs cmd/diff-harness/ testdata/golden/ internal/core/integration_test/
git commit -m "test(core): 建立可重放 Rust 基准、固化离线金标并完成 88 套核心回归移植" -m "通过固定 Rust v0.11.0 基准导出器与去会话化独立翻页验证双引擎逐字符零偏差，并固化 testdata/golden 供删 Rust 后 CI 持续重放。"
```

---

### Phase 5：进程内应用层与纯 Go `mygo/ui` 原生界面（对齐 `v0.11.0` 精简交互）

#### Task 17: 隐私修订 6 状态机（类型级门禁）、进程内 Controller 与纯十进制金额格式化器

**Files:**
- Create: `internal/app/privacy/{privacy,docs_embed}.go`
- Create: `internal/app/format/{money,tokens}.go`
- Create: `internal/app/controller/controller.go`
- Test: `internal/app/privacy/privacy_test.go`, `internal/app/format/format_test.go`, `internal/app/controller/controller_test.go`
- Ref: `src-tauri/src/privacy.rs`, `frontend/src/lib/{formatMoney,formatTokens,costBreakdown,costDisplay,rangePreset}.ts`, `frontend/src/composables/useUsageQuery.ts`

**Step 1: Write the failing test**

验证：① `privacy.Gate`（`PRIVACY_POLICY_REVISION = 6`）未同意或仅有修订 1–5 旧同意前 `RequireBusiness()` 拒绝且零磁盘 IO（含零旧 `EBWebView` 偏好读取）；损坏 `settings.toml` 进 `BlockedError` 且原文件字节不变；并发双击 `Accept()` 只初始化一次业务运行时；② `format.Money` 纯十进制字符串四场景（`"summary"`/`"request"` half-up 四舍五入修正 `"1.005"` → `"$1.01"`，`"exact"`/`"unit"` 零舍入去尾零 `"12144"` → `"$12144"`、`"12144.5"` → `"$12144.5"`、`"45232.998"` → `"$45232.998"`、19 位长小数完整保留、极小非零清晰科学记数法、零值 `"$0.00"`）与双语 token 刻度；③ `controller` 维护汇总页/设置页 KeepAlive 状态、隐藏期合并刷新、翻页保护、设置并发保存合并，并**逐项映射核销原有浏览器状态机契约**（`saved_settings_survive_delayed_read` 迟到读取不覆盖刚保存设置、`late_failed_settings_read_does_not_downgrade_saved` 迟到失败读不降级已保存值、`expired_query_recovers_as_one_new_batch` 查询过期只重建一批、`close_action_write_failure_rolls_back_to_confirmed` 写失败回滚已确认值、`source_status_failure_recovers_without_losing_summary`、`partial_sync_exposes_actionable_retry`、`boot_stall_recovery` 代次保护丢弃迟到响应）。

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/app/... -v
```
Expected: FAIL

**Step 3: Write minimal implementation**

实现 `internal/app/privacy`（嵌入 `v0.11.0` 修订 6 的 [privacy.md](../../privacy.md) 与 [terms.md](../../terms.md)）、`internal/app/format`（纯十进制字符串引擎，绝不转 `float64`）与 `internal/app/controller`（后台 goroutine 执行采集/查询/同步并调用 `win.Invalidate()` 触发重绘，主线程零阻塞）。

**Step 4: Run test to verify it passes**

Run:
```powershell
go test -race ./internal/app/... -v
```
Expected: PASS

**Step 5: Commit**

```powershell
git add internal/app/
git commit -m "feat(app): 实现修订 6 隐私类型门禁、业务协调器与纯十进制格式化器" -m "落地进程内零副作用隐私门禁、纯十进制字符串 half-up/exact 金额格式化与 KeepAlive 查询状态机。"
```

---

#### Task 18: 原生设计系统组件族（玻璃卡片、画布柔光、四形态按钮、Segmented、单锚点费用浮层与滚动表）

**Files:**
- Create: `internal/ui/theme/ambient.go`
- Create: `internal/ui/components/{card,button,segmented,notice,cost_popover,scroll_table}.go`
- Test: `internal/ui/components/components_test.go`
- Ref: [DESIGN.md](../../../DESIGN.md)

**Step 1: Write the failing test**

用 `ui.NewTester` / `ui.NewTesterWith` 编写红测试：① `Segmented` 首帧高亮无闪烁、左右方向键切换；② `CostPopover` 严格单锚点单 Popover（规避 `#2634`），主触发器展示 half-up 金额（如 `$45233.00`），悬浮/聚焦/点击固定浮层内部展示 `"exact"` 精确十进制（`$45232.998` / `$33088.994` / `$12144.004`），支持区分总览卡「当前范围费用」与表格行「本行费用」，按钮点击绝不冒泡触发所在行下钻、Escape 与外点关闭；③ `NoticeBar` 卡外玻璃合并折叠 + 卡内 `.ts-notice-inline` 变体；④ `ReduceMotion=true` 时画布柔光静止（`!tt.FramePending()`）。

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/ui/components -v
```
Expected: FAIL

**Step 3: Write minimal implementation**

按 [DESIGN.md](../../../DESIGN.md) §2–§5 实现全部原生组件，玻璃材质走 `plugins/glass`（`glass.Blur`），全部色值取自 `internal/ui/theme`。

**Step 4: Run test to verify it passes**

Run:
```powershell
go test -race ./internal/ui/components -v
```
Expected: PASS

**Step 5: Commit**

```powershell
git add internal/ui/theme/ambient.go internal/ui/components/
git commit -m "feat(ui): 实现 DESIGN.md 原生组件族、玻璃卡片与精确十进制费用浮层" -m "基于 mygo/ui 与 plugins/glass 实现画布柔光、四形态按钮、分段控件、合并通知条、单锚点 exact 费用浮层与增量滚动表。"
```

---

#### Task 19: 基于 `ui/chart` 自研堆叠柱趋势/分类图表与四组互斥日期时刻选择器

**Files:**
- Create: `internal/ui/charts/{trend_chart,label_layout}.go`
- Create: `internal/ui/components/date_range_picker.go`
- Test: `internal/ui/charts/trend_chart_test.go`, `internal/ui/components/date_range_picker_test.go`
- Ref: [DESIGN.md](../../../DESIGN.md)（§5「筛选栏」「图表」）, `frontend/src/lib/chartLabelLayout.ts`

**Step 1: Write the failing test**

验证：① 非时间三维度画布高度精确为 `max(320, 可见类别数 × 24 + 80)`，40 个模型全部保留纵轴标签、按当前缩放逐一测量预留左宽、长名仅末尾省略绝不左裁；② 普通滚轮不吞页面滚动、`Ctrl+滚轮` 与范围滑块缩放、「显示全部」恢复 `0–100%`；③ 快捷时间预设点击即生效并关闭，自定义区组合 `ui.DateInput` + `ui.TimeInput` + 「结束于现在」，取消/Escape 丢弃草稿。

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/ui/charts ./internal/ui/components -run "TestTrendChart|TestDateRangePicker" -v
```
Expected: FAIL

**Step 3: Write minimal implementation**

基于 `github.com/egoist/mygo/ui/chart` 实现按日纵向堆叠柱、三维度逐行自适应横向堆叠柱与悬浮/键盘 Tooltip；基于 `ui.DateInput` + `ui.TimeInput` 实现单层实色操作浮层日期选择器。

**Step 4: Run test to verify it passes**

Run:
```powershell
go test -race ./internal/ui/charts ./internal/ui/components -v
```
Expected: PASS

**Step 5: Commit**

```powershell
git add internal/ui/charts/ internal/ui/components/date_range_picker.go internal/ui/components/date_range_picker_test.go
git commit -m "feat(ui): 基于 ui/chart 实现四桶堆叠图表与四组互斥日期时刻选择器" -m "实现按日纵柱、三维度逐行自适应横柱（标签测量与缩放滑块）及快捷/分钟级自定义日期范围浮层。"
```

---

#### Task 20: 隐私引导壳、汇总页、极简数据源设置页（`v0.11.0` 口径）、关于页与 `mygo/i18n` 双语目录

**Files:**
- Modify: `locales/{zh-Hans,en}.json`（录入全部双语词条并由 `go tool mygo generate` 生成强类型 `locales` 包）
- Create: `internal/ui/dialogs/{privacy_consent,privacy_exit,close_confirm,source_reset_confirm,ccs_import}.go`
- Create: `internal/ui/views/{root,dashboard,settings,about}.go`
- Create: `resources/icons/{claude,openai,workbuddy,antigravity}.svg`
- Test: `internal/ui/views/{root,dashboard,settings,about}_test.go`, `locales/catalog_test.go`
- Ref: [DESIGN.md](../../../DESIGN.md), `frontend/src/views/{Dashboard,Settings}.vue`（`v0.11.0` 精简版）

**Step 1: Write the failing test**

用 `ui.NewTester` 编写覆盖全套 `v0.11.0` 产品交互的无头红测试：
1. **隐私引导壳**：未同意 / 修订 1–5 旧同意 / 损坏配置仅展示修订 6 隐私政策弹窗与退出确认，绝不挂载业务主界面；英文界面显式标注法律文本以简中为准；
2. **汇总页**：52px 吸顶玻璃导航、状态胶囊（静态绿点「已更新」/ 最短 1 秒旋转「正在读取」/ 失败态）、两行筛选栏（6 应用图标单行不溢出 + 日期按钮 + 四维度分段）、英雄卡（合并费用色态、无 `†`、浮层首行「当前范围费用」与精确十进制、四桶比例条、命中率 tooltip）、趋势/分类图、聚合表（「聚合」标题说明浮层、模型行无 `›`、行下钻）、混合明细与 CCS 日汇总下钻表；
3. **设置页（严格对齐 `v0.11.0` 极简「数据源」设计）**：
   - 宽窗左 168px 导航、窄窗（`≤ 1100`）切顶部分段；
   - **「数据源」卡片**：顶部为「自动读取间隔」→ 发丝线 → 5 个应用紧凑行（**左侧仅应用名，右侧仅一个总开关**；默认配置零路径行、零自动发现开关、零追加输入框、零说明长文）；仅当存在旧版自定义配置（`!auto_discover` / `excluded_auto_paths` / `additional_paths` / 旧 `dir`）时，在对应应用下方按需展示「重置为默认」→ 点击先弹二次确认弹窗（取消不落盘，确认调用 `ResetSourceToDefault` 保留 `enabled` 且提示消失）；故障诊断统一消费后端 `SourceStatus.Diagnostics`（与汇总页「去设置 ›」100% 一致）；
   - **其余分区**：通用（时区/关闭动作/自启/双语实时切换）、外观（明暗主题 + 四桶 `ui.ColorWell` 颜色选择器与恢复默认）、用量数据（缓存统计/手动刷新/CCS 三步导入/「技术详情」内展开查看完整生效目录）、价格（三来源状态、同步、打开 `pricing.toml`、滚动锚点保持价格表）、关于（显示 `mygo.App.Version()` 与政策/协议入口）。
4. **既有 37 项独立浏览器交互契约（`interaction-contracts.mjs` `REQUIRED_CONTRACTS`）逐项核销台账**：建立测试映射表并在 Task 24 删除 `frontend/` 前全部核销为 PASS，至少显式覆盖：
   - 并发/状态机类（承接 Task 17）：`saved_settings_survive_delayed_read`、`late_failed_settings_read_does_not_downgrade_saved`、`expired_query_recovers_as_one_new_batch`、`close_action_write_failure_rolls_back_to_confirmed`、`settings_failure_retry_restores_all_controls`、`source_status_failure_recovers_without_losing_summary`、`partial_sync_exposes_actionable_retry`、`boot_stall_recovery`；
   - 视图/布局/键盘/图表类（承接 `ui.NewTester` / `ui.NewTesterWith`）：`ui_refresh_lifecycle`、`ui_refresh_clock`、`large_pricing_does_not_block_settings_navigation`、`pricing_scroll_refresh_preserves_position`、`token_colors_customize_persist_and_reset`、`empty_unknown_partial_have_correct_content`、`keyboard_triggers_expose_value_and_description`、`popover_stays_visible_at_four_viewport_edges`、`date_outer_surface_matches_contract`、`reduced_motion_preserves_controls_and_layout`、`chart_scroll_and_zoom_survive_supported_updates`、`ui_chart_transition_preserves_animation`、`model_chart_readable_rows`、`segmented_cold_start_highlight`、`real_app_scroll_keeps_navigation_visible`、`pricing_banner_distinguishes_dto_states`、`ui_adjustment_shapes`、`ui_date_keyboard_matrix`、`settings_about_contract`、`summary_chart_survives_hidden_rebuild`、`cost_cell_layout_not_concatenated`、`cost_display_consolidation`、`rollup_drilldown_rows`、`confirmed_model_stats_grouping`、`saved_model_drill_migration`、`ui_control_material`、`privacy_no_business_effects_before_acceptance`、`privacy_denied_ipc_has_no_filesystem_or_network_effect`；
   - 原生架构替代/版本演进项：`prepaint_theme_has_correct_canvas`（映射为原生窗口首帧背景与主题同步无白闪断言）、`source_save_rejected_error_is_row_scoped` 与旧版 `source_paths_management_contract`（对照 `v0.11.0` 精简数据源口径标注已退役旧编辑控件并保留单应用总开关失败行级提示与「重置为默认」断言）。

**Step 2: Run test to verify it fails**

Run:
```powershell
go tool mygo i18n check
go test ./internal/ui/dialogs ./internal/ui/views ./locales -v
```
Expected: FAIL

**Step 3: Write minimal implementation**

完成双语词条生成与全部视图/弹窗实现，`RootView` 保留汇总页与设置页实例（等价 KeepAlive，切页保持滚动位置与筛选草稿）。

**Step 4: Run test to verify it passes**

Run:
```powershell
go tool mygo i18n check
go test -race ./internal/ui/... ./locales/... -v
```
Expected: PASS（覆盖 980×620 / 1280×820、浅/深主题、中/英双语与全部精简数据源/精确浮层断言）。

**Step 5: Commit**

```powershell
git add locales/ resources/icons/ internal/ui/dialogs/ internal/ui/views/
git commit -m "feat(ui): 完成隐私引导壳、汇总页、v0.11.0 极简数据源设置页与双语目录" -m "按 v0.11.0 口径落地全部原生界面与弹窗，接入 mygo/i18n 双语校验并通过 ui.NewTester 全视图回归。"
```

---

#### Task 21: 原生桌面壳集成（托盘、单实例、自启迁移、窗口状态、关窗三态与验收入口）

**Files:**
- Create: `internal/shell/windowstate/windowstate.go`, `internal/shell/autostart/{autostart,autostart_windows,shim}.go`, `internal/shell/tray/tray.go`
- Create: `cmd/tokenscope/acceptance_on.go`（`//go:build acceptance`）, `cmd/tokenscope/acceptance_off.go`（`//go:build !acceptance`）
- Modify: `cmd/tokenscope/main.go`
- Test: `internal/shell/windowstate/windowstate_test.go`, `internal/shell/autostart/autostart_test.go`, `cmd/tokenscope/acceptance_test.go`
- Ref: [lib.rs](../../../src-tauri/src/lib.rs), `src-tauri/src/window_state.rs`, [acceptance.rs](../../../src-tauri/src/acceptance.rs)

**Step 1: Write the failing test**

覆盖：① `windowstate.RestorableOnAnyMonitor`（屏外拒恢与 `1e300` 防溢出）；② `autostart` 兼容读取并无缝迁移旧 Tauri `HKCU\...\Run\TokenScope` 注册表项，`-tags acceptance` 走 `autostart-state.json` shim 不碰真实注册表；③ `-tags "mygo_nowebview,acceptance,mygo_automation_manual"` 缺失/非法 `TOKENSCOPE_ACCEPTANCE_ROOT` 或非法 `MYGO_AUTOMATION` 端点路径直接拒启（退出码 `2`、未创建监听端点、两端目录零变化）；④ 关窗三态单飞协调（未同意强制走隐私退出确认）。

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/shell/... ./cmd/tokenscope -v
go test -tags "mygo_nowebview,acceptance,mygo_automation_manual" ./internal/shell/... ./cmd/tokenscope -v
```
Expected: FAIL

**Step 3: Write minimal implementation**

完成 `cmd/tokenscope/main.go` 全量装配：验收根与自动化端点归属最早期预检（失败即 `os.Exit(2)`，严格早于 `automation.Listen`、单实例锁与日志创建）、校验通过后才按需调用 `startAutomation(validatedPath)`、单实例锁与 `OnSecondInstance` 唤起窗口、同意修订 6 后单次幂等业务初始化（日志、旧 WebView2 `localStorage` 偏好一次性纯只读迁移、环境快照、恢复窗口位置、托盘创建与双语动态重建 + `#2123` 诊断核查、自适应后台采集循环、价格自动同步、`mygo.Theme.SetSource` 同步 Windows 原生标题栏明暗、`mygo.Shell.OpenPath` 外部打开）。

**Step 4: Run test and build both release and acceptance binaries（拆分无 CGO 构建与 CGO 竞态检测）**

Run:
```powershell
# 1) 无 CGO 单测与双模式产物构建
$env:CGO_ENABLED = "0"
go test ./internal/shell/... ./cmd/tokenscope -v
go test -tags "mygo_nowebview,acceptance,mygo_automation_manual" ./internal/shell/... ./cmd/tokenscope -v
go build -tags "mygo_nowebview,mygo_noinspector" -o build/dev/tokenscope.exe ./cmd/tokenscope
go build -tags "mygo_nowebview,acceptance,mygo_automation_manual" -o build/acceptance/tokenscope.exe ./cmd/tokenscope
# 2) 独立竞态检测（CGO_ENABLED=1 + Windows gcc）
$env:CGO_ENABLED = "1"
go test -race ./internal/shell/... ./cmd/tokenscope -v
go test -tags "mygo_nowebview,acceptance,mygo_automation_manual" -race ./internal/shell/... ./cmd/tokenscope -v
```
Expected: PASS（含非法根直接启动 `build/acceptance/tokenscope.exe` 退出码 `2` 与零端点实证）。

**Step 5: Commit**

```powershell
git add internal/shell/ cmd/tokenscope/
git commit -m "feat(shell): 完成纯 Go 桌面壳生命周期、托盘、单实例、自启迁移与验收入口" -m "打通修订 6 同意后业务初始化、关窗三态、窗口状态恢复、旧 Tauri 自启迁移与双模式编译标签。"
```

---

### Phase 6：纯 Go 原生验收驱动（18 场景）、旧 Tauri NSIS 原地升级与 CI/Release 切换

#### Task 22: 基于受控 `plugins/automation` 构建纯 Go 真窗口原生验收驱动（全量 18 场景 + 真实 DPI / 原生缩放探查 + 37 项契约核销）

**Files:**
- Create: `internal/e2e/client.go`（Unix domain socket 客户端：`windows`/`tree`/`act`/`input`/`capture`/`idle`）
- Create: `internal/e2e/contrast.go`（PNG 截图像素 WCAG 对比度实测器）
- Create: `internal/e2e/scenarios_{ui,privacy,identity,pricing,ccs,single_instance}.go`
- Create: `cmd/native-acceptance/main.go`
- Modify: `scripts/record-acceptance-build.ps1`（改调 `CGO_ENABLED=0` + `go build -tags "mygo_nowebview,acceptance,mygo_automation_manual"` 并登记哈希与 HEAD）
- Test: `internal/e2e/{client,contrast}_test.go`
- Ref: [native-acceptance.mjs](../../../frontend/scripts/native-acceptance.mjs), `frontend/scripts/contracts/interaction-contracts.mjs`, `.github/workflows/ui-e2e.yml`

**Step 1: Write the failing test**

编写 `client_test.go`（模拟 Unix socket 验证超时、错误码与 `evidence.json` 落盘）与 `contrast_test.go`（合成 PNG 实测明暗主题 3:1 与 4.5:1 对比度）。

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/e2e -v
```
Expected: FAIL

**Step 3: Write minimal implementation**

实现 `cmd/native-acceptance`，完整覆盖 `v0.11.0` `.github/workflows/ui-e2e.yml` 的全部 **18 个原生场景**、**真实窗口 DPI + 原生 1.5x/2.0x 缩放探查**，以及 **Task 20 契约台账实窗断言**（隔离根 + 位于隔离根内的独立 `MYGO_AUTOMATION` socket + 隔离 `TMP`/`TEMP` + 回收站清理 + 真实 `~/.tokenscope` 前后指纹比对）：
- `ui-refresh`、`ui-system`（**DPI 诚实分层口径**：旧 WebView `--force-device-scale-factor` 在纯 Go 原生 D3D11 窗口上已不再生效；无缩放参数轮继续经 `GetDpiForWindow` / `window-action.ps1 -Action dpi` 读取并落盘**真实 OS 窗口 DPI** 与渲染像素/逻辑尺寸比；1.5x / 2.0x 轮改为验收构建下调用 MyGo 原生 `c.SetZoom(1.5)` / `c.SetZoom(2.0)` 搭配 `ui.NewTesterWith` 进行高密度渲染与布局探查，并在 `evidence.json` 中与真实 OS DPI 字段严格区分；同时执行像素 WCAG 对比度、窗口恢复与重启断言）、`ui-collection-status`；
- `ui-source-paths`（对齐 `v0.11.0` 精简数据源：自动读取间隔置顶、默认零多余控件、旧自定义配置按需显示「重置为默认」→ 二次确认取消不落盘/确认落盘保留 `enabled` 且重启持久）；
- `ui-identity`、`ui-ccs-import`、`ui-pricing`（精确十进制字符串浮层公式断言）、`ui-cache-tiers`；
- **隐私 9 场景**：`privacy-preseeded`、`privacy-denied-business`（未同意态业务不可达 + 零业务文件/旧 `EBWebView` 读取/注册表变更）、`privacy-accept-order`、`privacy-variants-corrupt`、`privacy-variants-close`、`privacy-revision2-consent`、`privacy-revision3-consent`、`privacy-revision4-consent`、`privacy-revision5-consent`（旧修订 5 触发修订 6 重同意）；
- `ui-single-instance`（AC10：第二实例限时退出、第一窗口恢复前置、托盘归属按既有 PowerShell 脚本观测并交 `scripts/check_native_single_instance_evidence.py` 裁决）；
- **非法隔离根负向验收**：直接启动验收二进制并传入非法 `TOKENSCOPE_ACCEPTANCE_ROOT` 与 `MYGO_AUTOMATION`，断言退出码 `2`、未创建端点、两端目录零变化。

**Step 4: Run native acceptance suite**

Run:
```powershell
$env:CGO_ENABLED = "1"
go test -race ./internal/e2e -v
$env:CGO_ENABLED = "0"
./scripts/record-acceptance-build.ps1
go run ./cmd/native-acceptance --scenario all --out qa-artifacts/go-native-e2e
```
Expected: 全部 18 项场景、真实 DPI 记录、1.5x/2.0x 原生缩放探查、负向预检及 37 项契约核销台账全部通过，真实 `~/.tokenscope` 零改动。

**Step 5: Commit**

```powershell
git add internal/e2e/ cmd/native-acceptance/ scripts/record-acceptance-build.ps1
git commit -m "test(e2e): 基于受控 plugins/automation 实现纯 Go 18 场景原生验收套件" -m "以受控 Unix socket、真实窗口 DPI 观测、原生 SetZoom 探查与 PNG WCAG 实测重建 18 项原生验收场景并完成 37 项契约核销。"
```

---

#### Task 23: 旧 Tauri NSIS 原地升级钩子（`build/installer.nsh`）、构建脚本与纯 Go CI/Release 全切换

**Files:**
- Modify: `build/installer.nsh`（从 Phase 0 占位补全为完整升级与防降级钩子）
- Create: `scripts/run_go_tests.py`（复用 `scripts/windows_recycle_target.py` 实现独立 Temp 根与测试后送 Windows 回收站核对，显式分离 `CGO_ENABLED=0` 产品测试与 `CGO_ENABLED=1` `-race` 检测）
- Modify: [bump_version.py](../../../scripts/bump_version.py), `scripts/release_metadata.py`, [release_assets.py](../../../scripts/release_assets.py), [build_inputs.py](../../../scripts/build_inputs.py), [pre_commit_checks.py](../../../scripts/pre_commit_checks.py)
- Modify: [test_install.ps1](../../../scripts/test_install.ps1), [test_upgrade.ps1](../../../scripts/test_upgrade.ps1), `scripts/upgrade_test_helpers.ps1`
- Modify: `.github/actions/setup/action.yml`, `.github/actions/checks/action.yml`, `.github/workflows/{ci,ui-e2e,install-test,release}.yml`
- Test: `scripts/test_*.py`

**Step 1: Write the failing test**

先更新 Python 契约红测试：① `bump_version.py` 跨架构基线校验（历史 Rust ref 读 `crates/tokenscope-core/Cargo.toml`，新 Go ref 读唯一版本文件 `mygo.json`）；② `build_inputs.py` 基于 `go list -json` 校验内嵌文件与 `sqlc` 输入；③ `release_assets.py` 识别 `tokenscope-setup-<ver>-amd64.exe` 并调用 `go run ./cmd/print-persistent-formats`；④ `pre_commit_checks.py` 选中 `gofmt`、`go vet`、`go tool sqlc diff`、`go tool mygo i18n check`、`run_go_tests.py`；⑤ 静态与模拟验证 `build/installer.nsh` 的禁止降级、用户自选目录 `InstallLocation` 读取与安全清理、隐藏防旧包降级护栏键（`Uninstall\TokenScope` 设 `SystemComponent=1` 且无 `DisplayName`）、旧 `Run\TokenScope` 迁移及卸载双键清理逻辑。

**Step 2: Run test to verify it fails**

Run:
```powershell
python -B -m unittest scripts/test_bump_version.py scripts/test_build_inputs.py scripts/test_release_assets.py scripts/test_pre_commit_checks.py
```
Expected: FAIL

**Step 3: Write minimal implementation**

1. 编写 `build/installer.nsh`（覆盖从 `v0.1.0–v0.11.0` 任意旧 Tauri NSIS 包——含默认目录与用户自选目录——静默 `/S` 或交互式原地升级到 `v0.12.0`，且阻止事后误运行旧 Tauri 安装包降级）：
   - `!macro customInit`：同时读取 `HKCU\Software\Microsoft\Windows\CurrentVersion\Uninstall\io.github.ywltby.tokenscope` 与旧 Tauri 键 `HKCU\Software\Microsoft\Windows\CurrentVersion\Uninstall\TokenScope` 的 `DisplayVersion`，按语义化版本比较，任一键高于当前安装包版本时中止安装（静默与交互模式均严格实现 `allowDowngrades: false`）；若新键不存在而旧键存在，读取旧键真实 `InstallLocation`（去首尾双引号，辅以 `HKCU\Software\TokenScope` 默认值回退）记为 `$OldTauriDir`——若命令行未传 `/D=`，直接令 `$INSTDIR` 继承 `$OldTauriDir` 实现自选目录原地覆盖；
   - `!macro customInstall`：若存在旧安装目录 `$OldTauriDir` 且不同于最终 `$INSTDIR`，先校验 `$OldTauriDir` 非盘符根/用户根且确含旧程序特征（`tokenscope.exe` 或 `uninstall.exe`），温和关闭该目录内运行中的 `tokenscope.exe`，仅删除旧 Tauri 程序文件（`tokenscope.exe`、`uninstall.exe`、`resources\terms.md` 等，绝不删用户目录内无关文件），仅在目录已空时删空目录；清理重复快捷方式；若存在旧 `HKCU\...\Run\TokenScope` 且新自启键不存在，则迁移为新自启项并删除旧键；**最后将 `HKCU\Software\Microsoft\Windows\CurrentVersion\Uninstall\TokenScope` 改写为防旧包降级护栏键**：设 `SystemComponent = DWORD 1`、`DisplayVersion = "${VERSION}"`、`UninstallString = "\"$INSTDIR\Uninstall.exe\""`、`InstallLocation = "$INSTDIR"`，**删除/不写 `DisplayName`**（Windows「设置 → 应用」与 `Get-UninstallEntry` 仅显示唯一新版项，而已发布的旧 Tauri `v0.1.0–v0.11.0` 安装器无论 `/S` `.onInit` 或交互 `PageReinstall` 均可识别 `v0.12.0` 并拒绝降级，交互选择「先卸载再安装」时也能调起真实的 `$INSTDIR\Uninstall.exe`）；**全过程绝不触碰 `$PROFILE\.tokenscope`**；
   - `!macro customUnInstall`：删除防降级护栏键 `HKCU\Software\Microsoft\Windows\CurrentVersion\Uninstall\TokenScope`（及空的 `HKCU\Software\TokenScope`），确保卸载后注册表零残留，同时完整保留 `~/.tokenscope` 全部历史与设置。
2. 适配全部 Python/PowerShell 脚本（`test_upgrade.ps1` / `upgrade_test_helpers.ps1`）：
   - 验证升级后**仅存在唯一的可见 TokenScope 卸载项**、版本等于目标版、历史事实与 `settings.toml` 逐条保留、重启幂等，且 `v0.11.0 → v0.12.0` 免重复弹隐私同意窗；
   - **新增两项真实安装包硬验收场景**：
     - **「旧包自选目录 → Go 包 → 再运行旧包」闭环**：将已发布的 `v0.11.0` Tauri 安装包以 `/S /D=<custom>` 装至自选目录 → 覆盖安装 Go `v0.12.0` → 断言自选目录旧程序无孤儿残留、可见卸载项唯一 → 再次运行 `v0.11.0` Tauri 安装包（`/S`）→ 断言降级被拦截且已装 `v0.12.0` 版本与可执行文件哈希均未改变 → 卸载 Go `v0.12.0` → 断言双卸载键均已清除且 `~/.tokenscope` 完整保留；
     - **旧 WebView2 偏好无损直升**：在 `v0.11.0` 旧包运行时预置非默认主题（`dark`）、自定义四桶颜色与 `tokenscope-view-filters`（含 `rollupsMode = "detail_only"`、非默认 `agent`/`by`/`preset`）→ 直接覆盖升级到 Go `v0.12.0` → 逐项核验首屏总览数字与 `settings.toml` 完全继承（特别是 `detail_only` 未静默回退 `auto`）。
3. 切换四个 GitHub Actions 工作流：`.github/actions/setup` 安装 Go `1.27.x` + Python `3.12` 并确保 Windows `gcc`（MSYS2/MinGW）在 `PATH` 中可供独立 `-race` 步使用（彻底移除 Rustup / Node / pnpm / Playwright）；`.github/actions/checks` 显式拆分 `CGO_ENABLED=0` 构建/单测与 `CGO_ENABLED=1` `-race` 竞态检查；保持必需检查名 `gate` 与 `native-ui` 不变；`install-test.yml` 与 `release.yml` 统一以 `$env:CGO_ENABLED="0"; $env:GOFLAGS="-tags=mygo_nowebview"; go tool mygo build -platform windows/amd64` 产出安装包并核验包内最终 `tokenscope.exe`（可启动、无 WebView2 符号串、忽略 `MYGO_AUTOMATION`），再跑全套五场景安装 + `v0.1.0–v0.11.0` 单跳升级矩阵（含自定义目录/防降级/旧偏好迁移）+ 双连续升级链。

**Step 4: Run script contract tests and official local NSIS build verification**

Run:
```powershell
python -B scripts/build_inputs.py --update
python -B scripts/build_inputs.py --check
python -B -m unittest discover -s scripts -p "test_*.py"
$env:HTTP_PROXY = "http://127.0.0.1:7897"; $env:HTTPS_PROXY = "http://127.0.0.1:7897"
$env:CGO_ENABLED = "0"
$env:GOFLAGS = "-tags=mygo_nowebview"
go tool mygo build -platform windows/amd64
```
Expected: 全部 Python 契约测试通过，产出 `build/windows-amd64/tokenscope-setup-0.11.0-amd64.exe`，且安装/解包核验其中的 `tokenscope.exe` 可启动渲染原生窗口、无 WebView2 符号串且忽略 `MYGO_AUTOMATION`。

**Step 5: Commit**

```powershell
git add build/installer.nsh scripts/ .github/
git commit -m "build(release): 实现旧 Tauri NSIS 兼容升级钩子并切换纯 Go CI/Release 流水线" -m "编写 installer.nsh 支持自选目录升级、防旧包降级护栏与自启迁移，补充旧偏好升级验证，显式传递 mygo_nowebview 并拆分无 CGO 与 race 门禁。"
```

---

### Phase 7：正式切流、清理旧栈与 `v0.12.0` 发布验收

#### Task 24: 核销契约、回收站清理 Rust/前端旧栈、登记 `v0.11.0` 基线并递增发布 `v0.12.0`

**Files:**
- Move: `crates/tokenscope-core/tests/fixtures/` → `testdata/fixtures/`
- Retain（无 Rust 依赖常驻 CI）: `testdata/golden/`（Task 16 固化）
- Recycle（经 Windows 回收站清理，严禁永久删除）: `crates/`, `src-tauri/`, `frontend/`, `Cargo.toml`, `Cargo.lock`, `rustfmt.toml`
- Modify: [CLAUDE.md](../../../CLAUDE.md), [DESIGN.md](../../../DESIGN.md), [docs/plans/README.md](../README.md), `scripts/build-inputs.json`
- Modify（发版递增）: `mygo.json`（`0.11.0 → 0.12.0`）, `release-change.json`, `scripts/fixtures/upgrade_baselines.json`（登记 `v0.11.0`）

**Step 1: Verify contract burn-down, relocate fixtures, and recycle legacy Rust + Web directories**

1. 删除 `frontend/` 与 `crates/` 前先确认两项硬前提：① Task 20/22 的 37 项 `REQUIRED_CONTRACTS` 核销台账 100% 闭环；② `testdata/golden/` 离线金标重放测试在不依赖任何 Rust 工具链下全绿；
2. 将核心合成夹具迁至 `testdata/fixtures/` 并确认全仓 `go test` 指向新路径；按 `CLAUDE.md` 规定经 Windows 回收站移除 `crates/`、`src-tauri/`、`frontend/`、`Cargo.toml`、`Cargo.lock`、`rustfmt.toml`。

**Step 2: Synchronize repository guidance and build inputs**

更新 [CLAUDE.md](../../../CLAUDE.md)（纯 Go 1.27+ / MyGo Native UI / `sqlc` / `run_go_tests.py` / `GOFLAGS=-tags=mygo_nowebview` 规范）、[DESIGN.md](../../../DESIGN.md)（原生玻璃实现说明）与 [docs/plans/README.md](../README.md)，运行 `python -B scripts/build_inputs.py --update`。

**Step 3: Register `v0.11.0` baseline and bump version to `0.12.0`**

Run:
```powershell
git fetch origin main --tags
python -B scripts/upgrade_baselines.py add --tag v0.11.0
python -B scripts/bump_version.py --bump minor --summary "全栈迁移至纯 Go 1.27 + MyGo Native UI 与 sqlc 分层存储"
python -B scripts/bump_version.py --check --base-ref origin/main
```
Expected: `v0.11.0` 资产逐项下载核对哈希后入表；`bump_version.py` 输出 `release: true`，版本递增至 **`0.12.0`**，`upgrade_baselines.py select --current-version 0.12.0` 起点包含已发布的 `v0.11.0` 且总数 `≤ 7`。

**Step 4: Commit cleanly (including all deletions) and verify from a clean checkout**

Run:
```powershell
git add -A -- crates src-tauri frontend Cargo.toml Cargo.lock rustfmt.toml testdata CLAUDE.md DESIGN.md docs mygo.json release-change.json scripts
git status --short
git commit -m "refactor(arch): 完成全栈切换至纯 Go + MyGo Native UI 并准备 v0.12.0 发布" -m "迁出合成夹具并保留离线金标，经回收站清理并暂存移除 Rust 与前端旧栈，登记 v0.11.0 升级基线并递增版本至 0.12.0。"
# 从干净检出核对最终文件清单与全套本地门禁（严禁依赖工作区残留文件）
git worktree add ../tokenscope-clean-verify HEAD
Push-Location ../tokenscope-clean-verify
git ls-files crates src-tauri frontend Cargo.toml Cargo.lock rustfmt.toml
$env:TOKENSCOPE_PRECOMMIT_MODE = "full"
python -B scripts/pre_commit_checks.py
Pop-Location
git worktree remove ../tokenscope-clean-verify
```
Expected: `git status --short` 无遗漏未暂存删除；干净检出中 `git ls-files crates src-tauri frontend Cargo.toml Cargo.lock rustfmt.toml` 输出为空；`pre_commit_checks.py`（full 模式，含 `sqlc diff`、`CGO_ENABLED=0` 构建/单测、`testdata/golden/` 离线金标重放、`CGO_ENABLED=1` `-race`）全绿。

**Step 5: Verify PR CI + manual `upgrade-chain` on the exact candidate merge SHA, then release `v0.12.0`**

因 `.github/workflows/install-test.yml` 的 `upgrade-chain`（`present` / `deleted` 双链）仅在 `workflow_dispatch` 手动触发时运行，合并前必须在**最终待合并的同一 commit SHA（确认不再追加提交）**上完成双通道取证：
1. 推送分支并确认 PR 自动触发的 `gate`、`native-ui`（18 场景 + 真实 DPI 记录 + 原生缩放探查）、`install-test`（五场景）与 `upgrade-test`（含 `v0.1.0` 至已发布 `v0.11.0` 单跳覆盖矩阵、自选目录+防旧包降级、旧偏好无损迁移）全部在该 SHA 上通过；
2. 显式手动触发同一分支与同一 SHA 的连续升级链：
   ```powershell
   gh workflow run install-test.yml --ref feat/migrate-go-mygo
   ```
   核对触发的 `upgrade-chain`（`present` 与 `deleted` 两条链）运行对象 `headSha` 与 PR 待合并 SHA 完全一致且双双通过，将两条链的 run ID 与 SHA 记录至 PR 验收证据；
3. 合入 `main` 触发 Release 后公开 **`v0.12.0`** 并完成三方资产 SHA-256 与 `build-metadata.json`（`pricing_index: "12"`）核验一致。

---

## 4. 风险矩阵与止损门禁

| 风险 | 严重度 | 止损/缓解措施 |
| --- | --- | --- |
| 50.4k 行核心逻辑（含精确十进制计价与 Windows 本地时区）移植出现口径漂移 | 极高 | Phase 4 固定 Rust `v0.11.0` 基准导出器 + 独立翻页去会话化黄金差分测试（Task 16）以**十进制字符串逐字符零容差**作为硬门禁，未清零禁止进入 UI 阶段；同时固化 `testdata/golden/` 供删 Rust 后 CI 永久重放；Task 5/15 专项验证 Windows 北京时间 `"local"` 与 `"Asia/Shanghai"` 的 CCS 日汇总完全一致 |
| `ncruces/go-sqlite3@v0.38.2` 在 `WAL + FULL` 下性能或内存超标，或只读内存快照存在漏写 | 高 | Phase 0 Task 2 在真实物理连接读回 `WAL + synchronous=2 (FULL)` 下跑 10 万行与内存硬门禁，并以 `vfs/readervfs` + `OPEN_READONLY` 实证读回预置值 + `sqlite3.READONLY` + 禁用视图 + 零写入；不达标即以同一套契约切测备选驱动 |
| `plugins/automation` 在 `init()` 早于隔离根预检建端点导致隔离失效 | 高 | Phase 0 Task 3 强制采用受控延迟启动（`mygo_automation_manual` + `automation.Listen`）并直接拉起验收二进制实证「非法根 + 携带 `MYGO_AUTOMATION` → 退出码 2、未创建端点、两端目录零变化」后方可进入 Phase 1 |
| `mygo/ui` 0.x 在 Windows 下出现字体/滚动/弹窗边缘缺陷或旧交互契约遗漏 | 高 | Phase 0 Task 3 实测 D3D11/`plugins/glass`/正式 `mygo build`（`GOFLAGS=-tags=mygo_nowebview`）产物可启动；规范规避 `#2713`/`#2634`/`#2123`；删前端前强制核销 `interaction-contracts.mjs` 全部 37 项行为契约并区分真实 OS DPI 观测与原生 `SetZoom` 探查 |
| 旧 Tauri NSIS（`v0.1.0–v0.11.0`，含自选目录与旧偏好）升级到 `v0.12.0` 出现残留、偏好跳变或旧包绕过降级 | 高 | Task 6 实现同意修订 6 后一次性纯只读迁移旧 `EBWebView` LevelDB 偏好（含 `detail_only`）；Task 23 `build/installer.nsh` 读取真实 `InstallLocation`、清理旧目录并写入隐藏防降级护栏键（`SystemComponent=1` 无 `DisplayName`），在 GitHub-hosted Runner 上实跑「旧包自选目录 → Go 包 → 再运行旧包」、旧偏好预置升级、`upgrade-test` 全矩阵与同一 SHA 手动触发的 `upgrade-chain` 双链 |
| `sqlc` 无界 `:many` 导致全时间查询内存暴涨，或 TOML 解析偏离原始十进制语义 | 中 | `sqlc` 锁定在 `go.mod` 并纳入 `go tool sqlc diff` 门禁；大表查询强制 `(ts_seconds, ts_nanos, id)` 键集游标 + `LIMIT` 单批上限并用同时间戳多批测试核验；外置 `pricing.toml` 走原始字节解析测试 19 位相邻小数不坍缩 |

---

## 5. 执行交接（Execution Handoff）

全部架构与发布边界已锁定（`v0.11.0` 基线 → 纯 Go Native UI + `sqlc` 分层存储 + 旧 Tauri NSIS 原地升级兼容 → 发版 `v0.12.0`），计划已落盘至 `docs/plans/active/2026-12-03-migrate-go-mygo.md`。准备开工时可选两种执行方式：

1. **Subagent-Driven（当前会话，推荐）**：配合 `superpowers:subagent-driven-development`，先基于 `origin/main`（`v0.11.0`）新建独立 worktree `feat/migrate-go-mygo`，按 Task 1 → Task 24 逐任务派发独立子代理实现并交叉复核。
2. **Parallel Session（独立新会话）**：在 `feat/migrate-go-mygo` worktree 开启新会话，配合 `superpowers:executing-plans` 按 Phase 0–7 分批执行并设阶段核查点。
