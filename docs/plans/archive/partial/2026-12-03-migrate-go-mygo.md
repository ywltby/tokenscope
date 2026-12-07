> 2026-12-06 归档复核：Go + MyGo 迁移的产品主干已随 PR #91 合入 `main`（`c0a7083`）；本文件从 `fix/test-temp-cleanup` 的 `7ba2024` 恢复，保留原始决策与多轮审查记录。归入 partial，不表示下文逐项验收和发布条件全部通过。
>
> 下方“待启动”、版本、命令、文件路径和数量均属于 2026-12-03 定稿时点，不作为当前执行状态。原相对链接已固定到原提交，避免把旧 Rust/Vue 路径解释为现行代码。现行工具链与入口以 [CLAUDE.md](../../../../CLAUDE.md) 为准；本轮发现的遗漏和实际验证由[整合计划](../../active/2026-12-06-preserved-work-integration.md)承接，真实系统验收继续见[系统验收待办](../../system-acceptance-todo.md)。本次恢复不补造任何运行证据。

---

# TokenScope 全栈迁移至纯 Go + MyGo Native UI 实施计划（`v0.11.0 → v0.12.0`）

> **执行指引：** REQUIRED SUB-SKILL: Use superpowers:executing-plans to implement this plan task-by-task.
>
> **状态：** 全部核心架构与发布边界已由用户拍板定稿，待选择执行方式后启动。**迁移基线锁定为已发布 `v0.11.0`（`origin/main` `566b266`），迁移完成后发版 `v0.12.0`**。正式实施须基于 `v0.11.0`（最新 `origin/main`）创建独立 worktree 与分支（如 `feat/migrate-go-mygo`），不与 `fix/test-temp-cleanup` 混用。

**Goal:** 基于已发布的 `v0.11.0` 基线，将 TokenScope 的全部 Rust 核心库（50.4k 行，含全链路十进制精确计费 `decimal.rs` 与精简数据源口径）、Tauri 2 桌面壳（7.1k 行）与 Vue 3 前端及 Playwright 验收架（73.3k 行）一步到位迁移为**零 WebView2、零 Node/pnpm、零 CGO** 的纯 Go（`Go 1.27.3+`）原生桌面应用，采用 [egoist/mygo](https://github.com/egoist/mygo)（`v0.11.1`）GPU 原生 UI 与 **`sqlc` + `ncruces/go-sqlite3` 分层混用**数据层，**完整兼容从 `v0.1.0–v0.11.0` 旧 Tauri NSIS 安装包静默原地覆盖升级**，最终交付并发布 **`v0.12.0`**。

**Architecture:** 采用「双轨并行 + 精确十进制黄金差分对账 + 纯 Go 原生重建」架构。数据与业务层按 `source → model → aggregate → report` 严格分层：所有 `history.db` v6 固定表 CRUD 通过 `sqlc` 编译期生成强类型 Go 代码运行在 `ncruces/go-sqlite3@v0.38.2`（`database/sql` 驱动）上（大表读取强制键集游标与 `SQL LIMIT` 批上限），仅对连接级 `PRAGMA`（含写连接 `WAL + FULL`）、`VACUUM INTO` 备份、v1→v6 结构迁移、外部变体只读库探测（`cache.db` / `cc-switch.db`）与 Antigravity 内存只读快照（经 `vfs/readervfs` + `util/ioutil.NewSizeReaderAt` + `OPEN_READONLY` + `PREPARE_NO_VTAB`）直调底层驱动 API。费用全链路延续 `v0.11.0` 的零 `f64` 精确十进制（`Decimal` + `math/big.Rat`），使 Rust `v0.11.0` 基准导出器 vs Go 黄金差分测试升级为**金额与计数逐字符精确相等（零浮点容差）**并固化离线金标。界面层彻底移除 WebView2 与 JSON IPC，同步修订隐私政策与许可协议（**共同同意修订号升至 `7`**，删除 WebView2 失实描述并披露升级后一次性只读迁移旧偏好范围与时机），由 `internal/app` 在进程内通过类型级隐私门禁（修订 7）直接驱动 `internal/ui`（`mygo/ui` + `plugins/glass` + `ui/chart` + `mygo/i18n`），以 `ui.NewTester` 核销原有全部 37 项前端交互契约，以原版上游 `plugins/automation`（不改上游、不维护 fork；验收驱动先预检隔离根并计算根内 socket 路径再拉起进程，验收程序 `main()` 入口复验隔离根与旧偏好隔离）替代 Playwright/CDP 全部 19 项原生验收场景，并通过独占安装目录 + 清单清理旧 Tauri 目录（`build/installer.nsh`）与一次性只读偏好迁移保障从旧 Tauri NSIS 到 `v0.12.0` 的安全升级与零误删卸载。

**Tech Stack:** Go `1.27.3+`（本机 `1.27.4`，产品构建与测试强制 `CGO_ENABLED=0` + `GOFLAGS=-tags=mygo_nowebview`；竞态检测独立使用 `CGO_ENABLED=1` + Windows `gcc`）、`github.com/egoist/mygo@v0.11.1`（`mygo/ui`、`mygo/ui/chart`、`mygo/i18n`、`plugins/glass`、`plugins/automation`）、`github.com/sqlc-dev/sqlc`（经 `go.mod` `tool` 指令锁定版本，`go tool sqlc generate`）、`github.com/ncruces/go-sqlite3@v0.38.2`（纯 Go 完整 SQLite C API、`database/sql` 驱动、`vfs/readervfs` 与 `util/ioutil`）、`golang.org/x/sys/windows`、`time/tzdata` + 内嵌 CLDR `windowsZones` 单值默认映射（对齐 `jiff 0.2.37`）、`github.com/BurntSushi/toml`、NSIS 3.13、Python（安装/升级/契约脚本）、GitHub Actions。

---

## 0. 已拍板架构决定、基线盘点与框架硬约束

### 0.1 全部四项核心决策（已拍板锁定）

| 编号 | 决策项 | 定稿结论 |
| --- | --- | --- |
| D1 | GUI 路线 | **一步到位纯 Go Native UI**：采用 `mygo/ui` + `plugins/glass` + `ui/chart` + `mygo/i18n` + `plugins/automation`，正式构建与打包均带 `mygo_nowebview`，彻底移除 `frontend/`、`src-tauri/`、WebView2 Runtime 与 Node/pnpm/Playwright 依赖 |
| D2 | SQLite + `sqlc` | **采用「`sqlc` + 底层驱动分层混用」**：`history.db` v6 固定表 CRUD 由 `sqlc` 编译期生成强类型代码（写库保留 `WAL + synchronous=FULL`，大表遍历强制 `(ts_seconds, ts_nanos, id)` 键集游标与 `LIMIT` 批上限）；连接级 `PRAGMA`、`VACUUM INTO`、v1→v6 结构迁移、外部变体只读库探测与 Antigravity 内存只读快照直调 `ncruces/go-sqlite3@v0.38.2`（Phase 0 按 `WAL + FULL` 跑 10 万行性能与内存门禁） |
| D3 | 旧 Tauri NSIS 原地升级 | **必须完整兼容且保障卸载零误删**：`mygo.json` 配 `main: "./cmd/tokenscope"`、`out: "build"`、`icon: "assets/app-icon.png"`、`name: "tokenscope"`、`windows.displayName: "TokenScope"`；`build/installer.nsh` 使 Go 新版始终装入可证明由应用独占的目录（绝不继承旧自选目录，防 MyGo 卸载器 `RMDir /r "$INSTDIR"` 误删用户文件），仅按精确白名单清理旧 Tauri 目录内程序文件并保留其中无关文件；保留隐藏护栏键 `Uninstall\TokenScope`（`SystemComponent=1` 且无 `DisplayName`，覆盖 `v0.2.0–v0.11.0` 已启用 `allowDowngrades: false` 的旧包防倒装，同时如实注明 `v0.1.0` 因未设该项而无法由护栏改变旧包自身策略）；迁移 `Run\TokenScope`；并在**同意修订 7 后**按 LevelDB 权威状态一次性只读迁移旧 WebView2 偏好（含 `tokenscope-tz`），维持 `v0.1.0–v0.11.0` 向前覆盖升级全矩阵与双链全绿 |
| D4 | 迁移基线与发行版本 | **基于已发布 `v0.11.0`（`origin/main` `566b266`）拉独立 worktree `feat/migrate-go-mygo` 迁移，完成后登记 `v0.11.0` 基线并发版 `v0.12.0`**（把已发布的 `v0.11.0` 安装包纳入升级验证，保持六项持久格式指纹不变、不超出 `MAX_ORIGINS = 7`；因移除 WebView2 并新增旧偏好一次性只读迁移，同步更新 `docs/privacy.md` 与 `docs/terms.md` 并按仓库门禁将**共同同意修订号由 `6` 升至 `7`**） |

### 0.2 `sqlc` + `ncruces/go-sqlite3@v0.38.2` 分层混用边界

| SQLite 访问场景 | 实现方式 | 理由与约束 |
| --- | --- | --- |
| `history.db` v6 全部 8 张固定表 CRUD（`history_meta`、`source_files`、`usage_events`、`event_aliases`、`event_origins`、`event_file_observations`、`ccs_daily_usage`、`import_runs`） | **`sqlc` 生成**（`internal/core/history/sqlcgen`） | 字段多（`usage_events` 17+ 列），编译期杜绝 `Scan` 错位与类型漂移；`Queries.WithTx(tx)` 原生支持 `BEGIN IMMEDIATE` 写事务与 `BEGIN DEFERRED` 冻结只读事务；大表遍历禁止无界 `:many`，强制 `(ts_seconds, ts_nanos, id) > (?, ?, ?)` 键集游标 + `LIMIT ?` |
| 连接级 `PRAGMA`（写连接 `journal_mode=WAL` + **`synchronous=FULL`** + `foreign_keys=ON` + `busy_timeout=5000`；只读连接 `mode=ro` + `query_only=ON`） | **`ncruces/go-sqlite3/driver.Open` 连接钩子** | `database/sql` 连接池内每条物理连接独立持有 PRAGMA，必须经驱动新建连接回调统一注入；与现有 Rust `history.rs:1373` 一致保留 `FULL`（绝不降至 `NORMAL`），并保留 WAL 切换并发初始化 deadline 重试与进程内迁移串行互斥锁 |
| `VACUUM INTO`（升级前备份与纠错备份） | **手写封装**（`db.ExecContext` 内联转义路径） | SQLite 语法不支持路径占位符且 `sqlc` 不建模行政命令 |
| `history.db` 跨版本结构迁移（v1→v2→…→v6） | **手写迁移事务**（`internal/core/history/migrate.go`） | 依赖运行时 `PRAGMA table_info` 探测、条件 `ALTER TABLE` 与旧表重建；`sqlc` 只消费权威 v6 `schema.sql` |
| 外部历史变体库只读探测（`cache.db` v3–v12、`cc-switch.db`） | **手写 `database/sql` 参数化查询** | 启动前需按 `PRAGMA table_info` 动态兼容缺失列（动态拼 `NULL AS ...`），`sqlc` 不支持动态拼列 |
| Antigravity CLI 只读内存快照（`conversation_summaries.db`、`conversations/*.db`） | **直调底层 `*sqlite3.Conn` + `vfs/readervfs`** | 上游 `ncruces/go-sqlite3@v0.38.2` 无 `Conn.Deserialize(..., DESERIALIZE_READONLY)`，且 `ext/serdes.Deserialize` 经 `Restore` 拷贝至可写内存库；必须先在内存拷贝重置 WAL 头字节 `[18:20]=[1,1]`，经 **`readervfs.Create(name, sqliteioutil.NewSizeReaderAt(bytes.NewReader(img)))`**（`sqliteioutil` 为 `github.com/ncruces/go-sqlite3/util/ioutil`）注册唯一临时名并调用 `sqlite3.OpenFlags("file:"+name+"?vfs=reader&immutable=1", sqlite3.OPEN_READONLY\|sqlite3.OPEN_URI)`（打开或配置失败立即注销 `name` 防泄漏），配合 `Config(DBCONFIG_TRUSTED_SCHEMA, false)`、`Config(DBCONFIG_ENABLE_VIEW, false)`、`PRAGMA query_only=ON`、`PRAGMA temp_store=MEMORY` 与全查询 **`PrepareFlags(sql, sqlite3.PREPARE_NO_VTAB)`**，零连接池、关闭即注销 |

> `sqlc` `:many` 会把单次查询结果一次性装入切片。为防止「全部时间」查询一次加载整库突破 256 MiB 预算，所有 `usage_events` 等大表扫描必须延续 Rust `history.rs:903` 的固定索引条件 + **`(ts_seconds, ts_nanos, id) > (?, ?, ?)` 键集游标 + `SQL LIMIT ?`** 单批上限流式分批读库，在 Go 内存侧精确过滤与聚合；CI 与提交钩子强制跑 `go tool sqlc diff` 防生成漂移。

### 0.3 `v0.11.0`（`566b266`）基线资产与权威常量

| 现有组件（`v0.11.0`） | 规模 | 迁移后归宿（`v0.12.0`） |
| --- | --- | --- |
| `crates/tokenscope-core/src` | 50,433 行（41 文件，含 `decimal.rs` 946 行） | `internal/core/**`（纯 Go + `sqlc` + `ncruces/go-sqlite3`） |
| `crates/tokenscope-core/tests` | 51,502 行（88 文件） | `internal/core/**/*_test.go` + `internal/core/integration_test/` |
| [model_display_catalog.json](https://github.com/ywltby/tokenscope/blob/7ba2024fcf3db6b89c2b379c25b9a1d270ec0425/crates/tokenscope-core/data/model_display_catalog.json) | 37,394 行 | `internal/core/catalog/` 经 `//go:embed` 嵌入 |
| `src-tauri/src` | 7,140 行（6 文件） | `cmd/tokenscope/` + `internal/app/` + `internal/shell/` |
| `frontend/src`（源码 + 单测） | 36,662 行（124 文件） | `internal/ui/**`（`mygo/ui` + `plugins/glass` + `ui/chart` + `ui.NewTester`） |
| `frontend/scripts`（Playwright/CDP） | 36,594 行（70 文件，18 原生场景 + DPI） | `cmd/native-acceptance/` + `internal/e2e/`（原版 `plugins/automation` + PNG WCAG 检测，19 场景含修订 6→7 重签） |
| `scripts/` & `.github/` | ~19k 行 | 保留并适配 Go / `sqlc` / MyGo NSIS（移除 Rust/Node/pnpm/Playwright） |

**`v0.11.0` 权威持久格式与 `v0.12.0` 协议常量：**
- 六项持久格式指纹逐项保持不变（不触发历史库或索引重建）：`cache_schema = "12"`、`history_schema = "6"`、`parser_revision = "3"`、`identity_revision = "1"`、**`pricing_index = "12"`**、`settings_format = "4"`
- **`PRIVACY_POLICY_REVISION = 7`（由 `v0.11.0` 的 `6` 递增）**：`v0.11.0` 正文仍声明 Windows 界面基于 Microsoft WebView2 渲染且未披露旧偏好库读取；`v0.12.0` 同步修订 [privacy.md](https://github.com/ywltby/tokenscope/blob/7ba2024fcf3db6b89c2b379c25b9a1d270ec0425/docs/privacy.md) 与 [terms.md](https://github.com/ywltby/tokenscope/blob/7ba2024fcf3db6b89c2b379c25b9a1d270ec0425/docs/terms.md) 移除 WebView2 失实描述并写明旧 WebView2 偏好一次性只读迁移的范围与时机，按 `scripts/bump_version.py:277-295` 门禁将共同同意修订号升至 **`7`**（`v0.11.0` 的修订 6 及更早修订 1–5 均触发重同意，重签前零业务读取、零旧偏好读取）
- `MAX_ORIGINS = 7`（`v0.12.0` 不新增格式分组，直接满足上限）

### 0.4 `egoist/mygo` v0.11.1 纯 Go Native UI 专项硬约束

1. **禁止使用 `mygo/plugins/sqlite`**：其禁止 `BEGIN`/`VACUUM INTO` 且无只读内存 VFS；统一采用 0.2 节的 `sqlc` + `ncruces/go-sqlite3@v0.38.2`（含 `vfs/readervfs` + `util/ioutil.NewSizeReaderAt` + `PREPARE_NO_VTAB`）方案。
2. **Tauri NSIS → MyGo NSIS 安全原地升级、卸载零误删与历史防降级边界**：MyGo 默认安装路径 `%LOCALAPPDATA%\Programs\<Name>`、卸载键 `HKCU\...\Uninstall\<identifier>`、自启键 `Run\<identifier>`（附 `--mygo-opened-at-login`）、且 `cmd/mygo/nsis.go` 中 `OwnFolder` 会对任何末级名为 `TokenScope` 的目录直接放行而卸载段无条件执行 `RMDir /r "$INSTDIR"`，并且无内置降级检查；因此 `mygo.json` 必须配置 `main: "./cmd/tokenscope"`、`out: "build"`、`icon: "assets/app-icon.png"`、`name: "tokenscope"`、`windows.displayName: "TokenScope"`，并在 `build/installer.nsh` 严格执行四项规则：
   - **绝不继承旧 Tauri 自选目录，新版强制装入可证明独占的目录**：`customInit` 读取旧 `Uninstall\TokenScope\InstallLocation`（及 `HKCU\Software\TokenScope` 回退）仅记入 `$OldTauriDir`，**不把 `$OldTauriDir` 赋给 `$INSTDIR`**；新版默认装入 `%LOCALAPPDATA%\Programs\TokenScope`；同时在 `customInit` 拦截“非本新版既有 `InstallLocation` 且非空”的任何目标 `$INSTDIR`（即便末级目录名恰好是 `TokenScope`），将其转入空独占子目录或拒绝覆盖共享目录，确保 MyGo 卸载器 `RMDir /r "$INSTDIR"` 绝不误删用户无关文件（若未来需保护安装后手动放入 `$INSTDIR` 的用户文件，则进一步切换为按安装清单卸载）；
   - **旧 Tauri 目录仅按精确文件清单清理**：`customInstall` 对 `$OldTauriDir` 温和关闭运行中 `tokenscope.exe` 后，**仅删除旧 Tauri 程序文件清单**（`tokenscope.exe`、`uninstall.exe`、`resources\terms.md`）并仅用非递归 `RMDir` 删除空目录，旧自选目录内任何用户文件原样保留；同步迁移旧 `Run\TokenScope`；
   - **如实区分历史旧包向前升级与倒装拦截边界**：`customInit` 同时比较新旧两键 `DisplayVersion` 禁止 Go 安装包自身降级；`customInstall` 将 `HKCU\...\Uninstall\TokenScope` 改写为隐藏护栏键（`SystemComponent = DWORD 1`、`DisplayVersion = "${VERSION}"`、`UninstallString = "\"$INSTDIR\Uninstall.exe\""`、`InstallLocation = "$INSTDIR"`，**不写 `DisplayName`**，Windows 应用列表与 `Get-UninstallEntry` 仅见唯一新版项）。经核查全部历史 tag 的 `tauri.conf.json`：**`v0.1.0–v0.11.0` 全部支持向前原地升级到 `v0.12.0`**；而在「已装 `v0.12.0` 后再运行旧安装包」方向，**`v0.2.0–v0.11.0`**（均显式设 `"allowDowngrades": false`）会识别护栏键主动拒绝倒装，但 **`v0.1.0`** 未设 `allowDowngrades`（Tauri 默认 `true`），护栏键无法改变已发布 `v0.1.0` 安装器自身策略；
   - **卸载干净且不碰数据**：`customUnInstall` 同步清除两个卸载注册表键（及空 `HKCU\Software\TokenScope`），**严禁触碰 `~/.tokenscope`**。
3. **MyGo 0.x Windows Native UI 已知边界与规避规范**：
   - `#2713`（Windows DirectWrite 缩放变换步进）→ 所有正文与数字均使用明确字号布局，不对文字容器施加动画缩放 transform；
   - `#2511`（Windows 双指触控板滚动偏快）→ Phase 0 实测 `ui.Scroll` / `ui.Table` 步幅并按需平滑；
   - `#2634`（同锚点双 `ui.Popover` panic）→ 强制单锚点最多一个 `ui.Popover`，hover/focus/click 固定浮层统一走单一状态机容器；
   - `#2123`（Windows `NewTray` 异步失败不返错）→ 增加托盘创建后状态复核并接入 `startup_diagnostics`；
   - `#2297`（Windows 原生 DWM vibrancy 模糊偏弱）→ 玻璃卡片与导航模糊统一用 `github.com/egoist/mygo/plugins/glass`（`glass.Blur` / `glass.Glass`）自定义 GPU 着色器，在 Windows 10 与 Windows 11 上一致呈现。
4. **单实例、自动化启动顺序与验收旧偏好隔离**：
   - **正式打包标签**：`mygo build` 在 Windows 上默认只加 `mygo_nodownload,mygo_noinspector`，**不会自动加 `mygo_nowebview`**；正式打包必须显式设置 **`CGO_ENABLED=0`** 与 **`GOFLAGS=-tags=mygo_nowebview`**（经 `mygo build` 的 `productionTags()` 合并为 `mygo_nowebview,mygo_nodownload,mygo_noinspector`），并在打包后校验最终二进制不含 WebView2 符号串且忽略 `MYGO_AUTOMATION`；
   - **验收插件采用原版上游（已拍板取舍）**：`egoist/mygo@v0.11.1` 原版 `plugins/automation` 在 Windows 的包 `init()` 中读取 `MYGO_AUTOMATION` 并创建监听 socket（早于 `main()`）。为保持 `go.mod` 100% 指向原版上游、不维护临时 fork 或本地补丁副本，验收构建直接以 `-tags "mygo_nowebview,acceptance"` 匿名导入原版 `plugins/automation`，隔离防线分两层落地：① **驱动层硬前置**：`cmd/native-acceptance` 必须在拉起验收子进程之前校验 `TOKENSCOPE_ACCEPTANCE_ROOT`，并自行计算严格位于已校验隔离根内的 `MYGO_AUTOMATION` 路径（非法根或越界路径在 spawn 前直接拒绝，零 socket 创建）；② **二进制 `main()` 入口复验**：`cmd/tokenscope/main.go` 入口第一时间校验 `TOKENSCOPE_ACCEPTANCE_ROOT` 与 `MYGO_AUTOMATION` 归属隔离根，任一非法即刻 `os.Exit(2)`（绝不创建窗口、单实例锁、日志或读写任何业务/用户目录）。明确接受原版上游的已知边界：脱离驱动人工同时携带非法根与 `MYGO_AUTOMATION` 直接硬拉验收二进制时，上游 `init()` 会先建 `.sock` 再由 `main()` 退出 `2`；正式发布构建带 `mygo_noinspector` 剔除该插件，不受影响；
   - **验收模式旧偏好路径严格隔离**：在 `-tags acceptance` 构建中，旧 WebView2 偏好迁移入口**禁止访问宿主 `%LOCALAPPDATA%`**，只能从已通过校验的 `TOKENSCOPE_ACCEPTANCE_ROOT` 派生 `<root>\webview\EBWebView\Default\Local Storage\leveldb`（缺失直接按无旧数据处理，越界联接/重解析点/硬链接一律拒绝）。
5. **时间（含 Windows 本地时区单值 IANA 映射）、精确十进制与 Win32 文件安全**：内嵌 `import _ "time/tzdata"` 实现 `jiff compatible` DST 消歧；**特别约束**：Windows 上 Go 的 `time.Local.String()` 恒返 `"Local"` 而非 IANA 名称，导致 CCS 日汇总按 `source_tz == tz_label` 匹配漏算，必须通过 `golang.org/x/sys/windows` 读取 `GetDynamicTimeZoneInformation` 的 `TimeZoneKeyName` 并严格沿用 `v0.11.0`（`jiff 0.2.37`）的 **CLDR `territory="001"` 单值默认映射**（绝不按地区码分流，例如香港地区的 `China Standard Time` 仍固定映射为 `Asia/Shanghai` 而非 `Asia/Hong_Kong`，保证既有 CCS 日汇总统计不漂移）；token 累计用 `CheckedAddU64` + `BigUint`；费用全链路用 `Decimal`（三层单调上限 + 原始文本直解析，零 `float64`）与 `math/big.Rat`；Antigravity SQLite 快照通过 `golang.org/x/sys/windows` 实现 `FILE_SHARE_READ` + `FILE_FLAG_OPEN_REPARSE_POINT` + `GetFileInformationByHandle`（`NumberOfLinks == 1`）+ 非空 `-journal` 立即判不可用 + `PREPARE_NO_VTAB`。
6. **无 CGO 产品门禁与 `-race` 竞态检测分离**：Go 的 `-race` 在 Windows 上强依赖 CGO 与 C 编译器（设置 `CGO_ENABLED=0` 运行 `go test -race` 必然失败）。产品构建与常规单测保持 `CGO_ENABLED=0`，竞态检测拆分为独立步骤设置 `CGO_ENABLED=1`（使用 Windows `gcc` 并在 CI 中显式核查工具链）。

---

## 1. 必须保持的核心不变量

1. **严格只读边界**：绝不向 `.claude`、`.codex`、`.cc-switch`、`.workbuddy`、`.workbuddy-ai`、`.gemini/antigravity-cli` 执行任何写入、移动或删除；Antigravity SQLite 永远经 Win32 独占共享读 + 非空 `-journal` 拒读 + 内存 WAL 回放 + `vfs/readervfs`（`OPEN_READONLY` + `PREPARE_NO_VTAB`）读取，源目录零副作用。
2. **持久数据原地兼容、卸载零误删与无损升级**：`~/.tokenscope/history.db`（v6，文本型四桶，`WAL + synchronous=FULL`）、`settings.toml`（格式 v4）、`pricing.toml`、双快照 JSON、`pricing-index.json`（v12）、`window-state.json`、`view-cache.json`、`history.db.backup-v*` 命名以及 `v0.1.0–v0.11.0` 向前原地升级全链 100% 兼容；六项持久格式指纹逐字节一致；新版仅装入可证明独占目录且旧自选目录仅按白名单清理程序文件，升级与卸载绝不删除用户无关文件；用户**同意修订 7 后**首次升级须按 LevelDB 权威状态（`CURRENT`/`MANIFEST`/序列号/删除标记）**一次性纯只读迁移**旧 WebView2 `localStorage` 偏好（`tokenscope-theme`、`tokenscope-token-colors`、`tokenscope-view-filters` 含 `rollupsMode`/`detail_only`，以及 `v0.1.0` 遗留的 `tokenscope-tz` 且保持 TOML 已有 `timezone` 优先），暂时无法取得一致视图时不写完成标记，升级重签后首屏主题、配色、时区与总览统计口径零跳变。
3. **隐私门禁零副作用（修订 7，类型级隔离）**：更新后的 [privacy.md](https://github.com/ywltby/tokenscope/blob/7ba2024fcf3db6b89c2b379c25b9a1d270ec0425/docs/privacy.md) 与 [terms.md](https://github.com/ywltby/tokenscope/blob/7ba2024fcf3db6b89c2b379c25b9a1d270ec0425/docs/terms.md) 如实说明纯 Go 原生渲染（无 WebView2 运行时）及升级后旧偏好一次性只读读取范围；未同意修订 7 前（含 `v0.11.0` 升级而来的修订 6 旧同意），零 `logs/` 目录创建、零数据库打开、零来源扫描、零旧 `EBWebView` / 偏好读取、零设置/窗口状态落盘（`settings.toml` 原字节与 `privacy_policy_revision = 6` 不变）；所有业务视图与操作仅在 `privacy.Gate.RequireBusiness()` 返回非空句柄后可达；未同意关窗强制弹退出确认（忽略已记忆 `close_action`）。
4. **全链路精确十进制与零漂移口径**：遵循 `v0.11.0` [stats-semantics.md](https://github.com/ywltby/tokenscope/blob/7ba2024fcf3db6b89c2b379c25b9a1d270ec0425/docs/stats-semantics.md)——JSON（`json.RawMessage`）与外置 `pricing.toml` 原始数字文本直入 `Decimal` 绝不经过 `float64`；三层单调上限（输入 `±308`/128 位、旧历史兼容 `-451`、中间 `±1024`/2049 位、输出 `±1000`/2001 位）确保非负费用顺序无关与分组无关；日汇总用 `math/big.Rat` 精确线性可行性求解（零容差）；CCS 旧 `f64` 截断金额重导按 `Unchanged` 静默原位补齐且**严禁改动 `import_run_id` 与 `revision`**；256 MiB 保留预算覆盖全部 `Decimal` 系数与首次翻页按需费用。
5. **模型身份、去重与未知口径**：未收录模型与 Antigravity `unknown` 永远未知（不按 0 吞掉）；三来源独立候选按精确 `Decimal` 取最高费用；`model_stats_key` 严禁传入计价、请求身份或 CCS 覆盖判定；来源删文件/停用不删历史（仅 Antigravity 稳定全零终值显式退选）。
6. **时间与冻结查询会话**：存储一律 UTC RFC3339；Windows 本地时区按 `jiff 0.2.37` 单值默认映射解析为权威 IANA 标签（含香港地区 `China Standard Time` → `Asia/Shanghai`）以正确匹配 CCS `source_tz`；一次查询冻结一次 `as_of`、价格修订与只读 SQLite 事务；四组互斥时间参数按 `jiff compatible` 换算并截断晚于 `as_of` 的记录；时刻模式排除日汇总并提示；游标 v2 过期结构化返回 `query_expired`。
7. **视觉、精简数据源 UI、无障碍与双语一致**：完整复刻 `v0.11.0` [DESIGN.md](https://github.com/ywltby/tokenscope/blob/7ba2024fcf3db6b89c2b379c25b9a1d270ec0425/DESIGN.md)——玻璃拟态（`plugins/glass`）、明暗双主题与 Windows 原生标题栏同步、WCAG AA 对比度（正文 ≥ 4.5:1、静止控件描边 ≥ 3:1）、画布缓慢柔光（`ReduceMotion` 静止）；主界面采用纯十进制字符串 half-up 四舍五入，悬浮详情原样去尾零展示精确十进制（总览卡首行标签「当前范围费用」/ `"Current scope"`，表格行「本行费用」/ `"Row cost"`）；设置页「数据源」为 `v0.11.0` 极简形态（「自动读取间隔」置顶 + 5 应用名与总开关 + 旧自定义配置按需弹窗「重置为默认」+ 复用后端 `SourceStatus.Diagnostics`）；删前端前须逐项核销 `interaction-contracts.mjs` 全部 37 项行为契约。
8. **验收密闭性与发布隔离**：保持 `go.mod` 100% 指向原版 `egoist/mygo@v0.11.1`，验收构建使用 `-tags "mygo_nowebview,acceptance"`：`cmd/native-acceptance` 驱动在拉起子进程前校验 `TOKENSCOPE_ACCEPTANCE_ROOT` 并把 `MYGO_AUTOMATION` 限定在已校验隔离根内（非法输入 spawn 前拒绝、零端点创建），`cmd/tokenscope/main.go` 入口在打开任何窗口/锁/日志/数据文件前再次强校验 `TOKENSCOPE_ACCEPTANCE_ROOT`（拒真实 7 目录、祖先/子目录、重解析点与硬链接 `nlink > 1`）与 `MYGO_AUTOMATION` 归属隔离根，非法即退出码 `2` 且零业务与用户目录副作用；同意后验收模式的旧 WebView2 偏好路径也严格只从已校验隔离根派生（严禁读宿主 `%LOCALAPPDATA%`，缺失按无旧数据、越界联接拒读）；发布构建强制带 `GOFLAGS=-tags=mygo_nowebview`（合并 `mygo_nodownload,mygo_noinspector`）。

---

## 2. 目标仓库结构（100% 纯 Go）

```text
tokenscope/
├── go.mod / go.sum                         # Go 1.27.3+（含 tool 指令锁定 mygo 与 sqlc）
├── mygo.json                               # 纯 Go Native UI 配置（icon: assets/app-icon.png，发布递增至 0.12.0）
├── sqlc.yaml                               # sqlc 配置（engine: sqlite, sql_package: database/sql）
├── assets/app-icon.png                     # 沿用仓库现有应用图标（永久保留，不随 src-tauri 清理）
├── build/installer.nsh                     # NSIS 钩子：禁降级 + 独占安装目录 + 旧 Tauri 清单清理/护栏键/自启迁移
├── locales/                                # MyGo i18n 目录（zh-Hans.json / en.json → 强类型 Go 词条包）
├── resources/                              # 托盘图标、应用品牌 SVG 图标、docs/terms.md
├── testdata/
│   ├── fixtures/                           # 从 crates/tokenscope-core/tests/fixtures 迁入的合成夹具
│   └── golden/                             # 从 v0.11.0（566b266）Rust 基准导出固化的脱敏金标与输入夹具
├── cmd/
│   ├── tokenscope/                         # 唯一 GUI 主程序（main.go + acceptance_on/off.go）
│   ├── print-persistent-formats/           # 输出六项持久格式紧凑 JSON（pricing_index="12"）
│   ├── diff-harness/                       # 迁移期 Rust v0.11.0 基准 vs Go 精确十进制黄金差分 CLI
│   └── native-acceptance/                  # 纯 Go 原生验收驱动（经原版 plugins/automation 驱动 19 场景）
├── internal/
│   ├── core/
│   │   ├── sqliteengine/                   # ncruces/go-sqlite3@v0.38.2：WAL+FULL 钩子、VACUUM INTO、readervfs+NO_VTAB
│   │   ├── bigint/ & decimal/ & model/     # BigUint、任意精度 Decimal + math/big.Rat、受检算术、UsageEvent
│   │   ├── timeutil/ & fsutil/ & acceptance/ & logging/  # timeutil 含 Windows 单值 IANA 映射
│   │   ├── settings/ & persistentformat/   # settings.toml v4 事务锁（含 LevelDB 权威旧偏好迁移）+ 修订 7 同意校验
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
│   │   ├── privacy/                        # 隐私修订 7 状态机（嵌入修订 7 privacy.md/terms.md）与类型级门禁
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
- Ref: [persistent_format.rs](https://github.com/ywltby/tokenscope/blob/7ba2024fcf3db6b89c2b379c25b9a1d270ec0425/crates/tokenscope-core/src/persistent_format.rs), [tauri.conf.json](https://github.com/ywltby/tokenscope/blob/7ba2024fcf3db6b89c2b379c25b9a1d270ec0425/src-tauri/tauri.conf.json)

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
2. 创建 `mygo.json`（显式配置 `"main": "./cmd/tokenscope"`、`"out": "build"`，并直接引用 `v0.11.0` 中真实存在且会永久保留的 `"icon": "assets/app-icon.png"`，避免 `mygo build` 默认编仓库根 `.`、输出到 `dist` 或读取不存在的 `resources/icon.png` 失败；迁移期版本号先保持基线 `"0.11.0"`，Task 24 发版前统一由 `bump_version.py` 递增至 `"0.12.0"`）：
   ```json
   {
     "name": "tokenscope",
     "identifier": "io.github.ywltby.tokenscope",
     "version": "0.11.0",
     "main": "./cmd/tokenscope",
     "out": "build",
     "icon": "assets/app-icon.png",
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
- Ref: [sqlite_snapshot.rs](https://github.com/ywltby/tokenscope/blob/7ba2024fcf3db6b89c2b379c25b9a1d270ec0425/crates/tokenscope-core/src/source/antigravity_cli/sqlite_snapshot.rs), [history.rs](https://github.com/ywltby/tokenscope/blob/7ba2024fcf3db6b89c2b379c25b9a1d270ec0425/crates/tokenscope-core/src/history.rs)

**Step 1: Write the failing test**

验证 5 项硬需求：① `ncruces/go-sqlite3/driver.Open` 连接钩子为连接池内每条新建物理写连接注入 `journal_mode=WAL` + **`synchronous=FULL`（`2`）** + `foreign_keys=ON`（`1`）+ `busy_timeout=5000`，并显式读回验证；② `sqlcgen.New(ro).WithTx(snapTx)` 在 `BEGIN DEFERRED` 冻结只读事务下与并发写严格隔离；③ `VACUUM INTO` 热备份；④ 真实只读内存快照（`readervfs.Create(name, sqliteioutil.NewSizeReaderAt(bytes.NewReader(img)))` + `sqlite3.OpenFlags("file:"+name+"?vfs=reader&immutable=1", sqlite3.OPEN_READONLY|sqlite3.OPEN_URI)` + `Config(DBCONFIG_TRUSTED_SCHEMA/ENABLE_VIEW, false)` + `PRAGMA query_only=ON` + 全查询 **`PrepareFlags(sql, sqlite3.PREPARE_NO_VTAB)`**）：**先读回预置 `generation == "2"` 证明真实载入表数据**，再断言 `INSERT` 精确返回 `sqlite3.READONLY`、预置 `VIEW` 被 `DBCONFIG_ENABLE_VIEW=false` 拒绝、**同名虚拟表查询被 `PREPARE_NO_VTAB` 拒绝**、打开/配置失败路径同样自动注销临时 VFS 名（无泄漏）、源目录零写入；⑤ 在同一 **`WAL + FULL`** 配置下跑 10 万行写入/扫描与 `runtime.MemStats` 基准：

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
	// 4d) 强制 SQLITE_PREPARE_NO_VTAB：查询虚拟表（含同名虚拟表替换场景）必须被拒绝。
	if _, err := mem.QueryString(`SELECT value FROM json_each('[1]')`); err == nil {
		t.Fatalf("virtual table query unexpectedly succeeded despite PREPARE_NO_VTAB")
	}
	// 4e) 源目录零写入、零 sidecar 副作用。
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

锁定依赖 `go get github.com/ncruces/go-sqlite3@v0.38.2`（含 `driver`、`embed`、`vfs/readervfs` 与 `util/ioutil`），编写最小 `schema.sql` / `queries.sql` 并生成 `sqlcgen`，实现 `internal/core/sqliteengine/engine.go` 与 `BenchmarkHistory100kRows`：
- 写连接：`SetMaxOpenConns(1)` + `driver.Open` 物理连接钩子注入 `journal_mode=WAL`（含并发首次初始化对 `SQLITE_BUSY`/`SQLITE_READONLY` 的 deadline 小步重试，对齐 `history.rs:1360-1370`）、**`synchronous=FULL`**、`foreign_keys=ON`、`busy_timeout=5000`；
- 只读连接：`mode=ro` + 连接钩子注 `PRAGMA query_only=ON` + `busy_timeout=5000`，`BeginFrozenReadTx` 立刻查 `sqlite_master` 锁定 WAL 快照；
- `OpenSnapshotReadOnly(raw []byte)`：复制字节并把头字节 `[18:20]` 设为 `[1, 1]`（回滚模式防探测 WAL），以原子递增唯一名调用 **`readervfs.Create(name, sqliteioutil.NewSizeReaderAt(bytes.NewReader(img)))`**（其中 `sqliteioutil` 为 `github.com/ncruces/go-sqlite3/util/ioutil`，因驱动 `SizeReaderAt` 要求 `Size() (int64, error)` 而标准库 `bytes.Reader.Size()` 仅返回 `int64`），使用 `sqlite3.OpenFlags("file:"+name+"?vfs=reader&immutable=1", sqlite3.OPEN_READONLY|sqlite3.OPEN_URI)` 打开后立刻设置 `Config(DBCONFIG_TRUSTED_SCHEMA, false)`、`Config(DBCONFIG_ENABLE_VIEW, false)`、`PRAGMA query_only=ON`、`PRAGMA temp_store=MEMORY`；**若打开或任一配置步骤失败，必须立即关闭连接并调用 `readervfs.Delete(name)` 防 VFS 注册表泄漏**；封装的 `PrepareReadOnly(sql)` / `Query*` 方法一律使用 **`conn.PrepareFlags(sql, sqlite3.PREPARE_NO_VTAB)`**，并在 `Close()` 中释放连接并调用 `readervfs.Delete(name)`。补充 `TestOpenSnapshotReadOnlyCleansUpOnError` 验证失败路径零注册残留与合成同名虚拟表被 `PREPARE_NO_VTAB` 拒绝。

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

#### Task 3: MyGo Native UI + `plugins/glass` + 原版 `plugins/automation` 预检与正式打包 PoC 门禁

**Files:**
- Create: `internal/ui/theme/tokens.go`
- Create: `internal/core/acceptance/preflight.go`（最小隔离根与自动化端点归属预检，Task 6 扩展全量规则）
- Create: `cmd/tokenscope/main.go`（最小 Native UI 窗口 + 玻璃卡片 + 中文排版 + 暗黑标题栏 PoC）
- Create: `cmd/tokenscope/automation_on.go`（`//go:build acceptance`，直接匿名导入原版 `_ "github.com/egoist/mygo/plugins/automation"`）
- Create: `cmd/tokenscope/preflight_test.go`（验证非法隔离根/越界端点拒绝退出码 2 且两端业务/用户目录零变化）
- Test: `internal/ui/theme/tokens_test.go`
- Ref: [DESIGN.md](https://github.com/ywltby/tokenscope/blob/7ba2024fcf3db6b89c2b379c25b9a1d270ec0425/DESIGN.md)

**Step 1: Write the failing test**

1. 用 `ui.NewTester` 验证浅/深双主题 Token 全部满足 WCAG AA（正文 ≥ 4.5:1、静止控件描边 ≥ 3.0:1），并验证中文标题与带 `Key` 的按钮在无头渲染的无障碍树中可见；
2. 编写 `cmd/tokenscope/preflight_test.go`：① 给验收二进制设置**非法 `TOKENSCOPE_ACCEPTANCE_ROOT`**（如真实 `~/.tokenscope` 或缺失，且未设 `MYGO_AUTOMATION`）直接启动，断言**退出码严格为 `2`、零窗口/日志/锁创建、真实用户目录零变化**；② 验证 `acceptance.ValidateAcceptanceEnv` 预检函数对非法根或越界 `MYGO_AUTOMATION`（指向隔离根之外或含重解析点）在拉起进程前直接报错拦截（零 socket 创建）；③ 给验收二进制传入合法隔离根但越界 `MYGO_AUTOMATION`（在受控临时目录内模拟），断言 `main()` 立即返回退出码 `2` 且不打开窗口、不触碰业务目录：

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

1. 实现 `internal/ui/theme/tokens.go`（1:1 录入 [DESIGN.md](https://github.com/ywltby/tokenscope/blob/7ba2024fcf3db6b89c2b379c25b9a1d270ec0425/DESIGN.md) §2 语义色与控件材质，不使用 transform 文字缩放避开 `#2713`）；
2. 采用原版上游 `egoist/mygo@v0.11.1`（不建 fork、不打补丁）：在 `cmd/tokenscope/automation_on.go`（`//go:build acceptance`）匿名导入 `_ "github.com/egoist/mygo/plugins/automation"`；在 `internal/core/acceptance/preflight.go` 提供共享预检逻辑（供驱动层 spawn 前与 `cmd/tokenscope/main.go` 入口复用），在 `main()` 最早期校验：① `TOKENSCOPE_ACCEPTANCE_ROOT` 合法（拒真实 7 目录、祖先/子目录、重解析点与硬链接 `nlink > 1`）→ ② 若设置了 `MYGO_AUTOMATION`，其父目录经规范化后必须位于已校验隔离根内且无重解析点 → ③ 任一失败即刻 `os.Exit(2)`（绝不创建窗口、单实例锁、日志或读写数据目录）；
3. 补齐最小 `build/installer.nsh` 占位文件使 `mygo.json` 可通过正式打包命令编译，并在 Windows 下实测 Direct3D 11 + `plugins/glass`（`glass.Blur`）+ 中文排版 + `c.SetZoom(1.5/2.0)` + 原版 `MYGO_AUTOMATION` socket `windows`/`tree`/`capture`/`idle` 通道。

**Step 4: Run test, preflight negative check, and official packaging gate**

Run:
```powershell
# 1) 无 CGO 单测与双标签编译
$env:CGO_ENABLED = "0"
go test -v ./internal/ui/theme
go build -tags "mygo_nowebview,mygo_noinspector" -o build/poc/tokenscope.exe ./cmd/tokenscope
go build -tags "mygo_nowebview,acceptance" -o build/poc/tokenscope-acceptance.exe ./cmd/tokenscope
# 2) 非法隔离根与越界端点预检测试（断言退出码 2、驱动侧预检零端点创建、业务/用户目录零变化）
go test -tags "mygo_nowebview,acceptance" -v ./cmd/tokenscope -run TestAcceptancePreflight
# 3) 独立竞态检测（CGO_ENABLED=1 + gcc）
$env:CGO_ENABLED = "1"
go test -race -v ./internal/ui/theme
```

**Step 5: Commit and verify official packaging from a clean checkout**

先提交 Task 3，再从干净检出实测正式打包命令（显式带 `mygo_nowebview`，验证无未提交资源依赖且产物可启动、无 WebView2 符号）：

```powershell
git add internal/ui/theme/ internal/core/acceptance/preflight.go cmd/tokenscope/ build/installer.nsh
git commit -m "feat(ui): 建立原生主题、验收隔离根预检并验证正式打包门禁" -m "基于原版上游 mygo v0.11.1 验证无 CGO + mygo_nowebview 渲染、隔离根与端点归属预检及干净检出正式打包产物可启动。"
git worktree add ../tokenscope-poc-clean HEAD
Push-Location ../tokenscope-poc-clean
$env:CGO_ENABLED = "0"
$env:GOFLAGS = "-tags=mygo_nowebview"
go tool mygo build -platform windows/amd64
Pop-Location
git worktree remove ../tokenscope-poc-clean
```
Expected: 全部测试 PASS；非法根测试断言退出码 `2` 且真实用户目录零变化、驱动预检层阻断越界端点不建 socket；合法隔离根下原版 `MYGO_AUTOMATION` socket 实测返回有效 PNG 与无障碍树；干净检出中正式命令（使用 `assets/app-icon.png`）产出 `build/windows-amd64/tokenscope.exe` 与 `build/windows-amd64/tokenscope-setup-0.11.0-amd64.exe`，验证产出的 `tokenscope.exe` 可正常启动并渲染原生窗口、二进制中不含 `WebView2Loader.dll` / `CreateCoreWebView2EnvironmentWithOptions`、且忽略 `MYGO_AUTOMATION`。

> **Phase 0 退出门禁（全部三项实证通过后，方可进入 Phase 1 全量移植）：**
> 1. **真实驱动读回快照与 `WAL + FULL` 实证**：`ncruces/go-sqlite3@v0.38.2` 新建写连接读回 `journal_mode=wal` 与 `synchronous=2`，`vfs/readervfs`（经 `util/ioutil.NewSizeReaderAt` 适配，失败路径自动注销临时名）只读快照读回 `generation`、写入返 `sqlite3.READONLY`、禁用视图与 `PREPARE_NO_VTAB` 同名虚拟表均被拒、源目录零写入，且 `WAL + FULL` 下 10 万行基准达标；
> 2. **原版 `mygo` 隔离根预检与原生渲染/自动化通道实证**：基于未修改原版 `egoist/mygo@v0.11.1`，非法 `TOKENSCOPE_ACCEPTANCE_ROOT` 直接启动验收二进制实证退出码 `2` 且无窗口/锁/日志/目录副作用，驱动预检拒绝非法根与越界 `MYGO_AUTOMATION`；合法隔离根下实证 D3D11 + `plugins/glass` + 中文排版及 `MYGO_AUTOMATION` socket 通道正常返回无障碍树与 PNG 截图；
> 3. **干净检出正式打包产出可启动原生程序实证**：基于真实图标 `assets/app-icon.png`，在干净检出中以 `CGO_ENABLED=0` + `GOFLAGS=-tags=mygo_nowebview` + `go tool mygo build -platform windows/amd64` 产出安装包与可执行文件，实证原生窗口可启动、无 WebView2 符号串、忽略 `MYGO_AUTOMATION`。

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

#### Task 5: 时区（`time/tzdata` + Windows 单值 IANA 映射）、`jiff compatible` DST 消歧与四组互斥时间范围

**Files:**
- Create: `internal/core/timeutil/{timeutil,local_tz_windows,local_tz_other,windows_zones}.go`
- Test: `internal/core/timeutil/timeutil_test.go`
- Ref: `crates/tokenscope-core/src/aggregate.rs`, `crates/tokenscope-core/src/report.rs`, `crates/tokenscope-core/tests/query_time_range.rs`

**Step 1: Write the failing test**

验证：① `America/New_York` 春季缺口（`2026-03-08 02:30` → `03:30-04:00`）与秋季重叠（`2026-11-01 01:30` → 首次 `01:30-04:00`）；② 四组互斥时间参数、整日对齐归入自然日与 `as_of` 截断；③ **Windows 本地时区单值 IANA 标签映射（严格对齐 `jiff 0.2.37`）**：注入系统北京时间（`TimeZoneKeyName = "China Standard Time"`），断言无论系统区域为中国内地（CN）还是**香港地区（HK，显式反例）**，`ResolveTZ("local")` 返回的 `tz_label` 均恒为 `"Asia/Shanghai"`（绝不返 Go 默认的 `"Local"`，也绝不按地区码漂移为 `"Asia/Hong_Kong"`），未知 Windows 键才安全回退 `"local"`。

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/core/timeutil -v
```
Expected: FAIL with package not found

**Step 3: Write minimal implementation**

内嵌 `import _ "time/tzdata"` 与严格对齐 `v0.11.0`（`jiff 0.2.37`）的 **CLDR `territory="001"` 单值默认映射表**（不按地区码分流），在 `local_tz_windows.go` 中通过 `golang.org/x/sys/windows` 调用 `GetDynamicTimeZoneInformation` 读取系统 `TimeZoneKeyName` 并经 `time.LoadLocation` 核验后输出权威 IANA `tz_label`；实现 `ResolveTZ`、`ResolveLocalCompatible` 与 `ResolveQueryRange`。

**Step 4: Run test to verify it passes**

Run:
```powershell
go test -race ./internal/core/timeutil -v
```
Expected: PASS

**Step 5: Commit**

```powershell
git add internal/core/timeutil/
git commit -m "feat(core): 实现内嵌 tzdata、Windows 单值 IANA 映射、DST 消歧与时间范围解析" -m "内嵌 IANA 时区库与对齐 jiff 0.2.37 的 CLDR 单值默认映射确保 Windows 本地时区解析不漂移，精确还原 jiff compatible 消歧与时间边界规则。"
```

---

#### Task 6: 原子文件、验收隔离根预检、滚动日志与 `settings.toml` v4 事务锁（修订 7 + LevelDB 权威旧偏好迁移）

**Files:**
- Create: `internal/core/fsutil/{fsutil,fsutil_windows}.go`
- Create: `internal/core/acceptance/{acceptance,trace}.go`
- Create: `internal/core/logging/logging.go`
- Create: `internal/core/settings/{settings,legacy_webview_prefs}.go`
- Test: `internal/core/acceptance/acceptance_test.go`, `internal/core/settings/{settings,legacy_webview_prefs}_test.go`, `internal/core/logging/logging_test.go`
- Ref: `crates/tokenscope-core/src/{fsutil,acceptance,acceptance_trace,logging,settings}.rs`, `crates/tokenscope-core/tests/settings_transactions.rs`, `frontend/src/lib/viewFilters.ts`, `frontend/src/composables/timezone.ts`

**Step 1: Write the failing test**

验证：① 验收隔离根预检拒绝 7 个真实目录（含祖先、子目录、Windows 联接与硬链接 `nlink > 1`）并校验自动化端点路径归属隔离根；② `settings.Update` 并发读改写不丢字段（对齐 `v0.11.0` 并发字段合并修复 `6d5db75`）、`SETTINGS_FORMAT_REVISION = 4`、**`PRIVACY_POLICY_REVISION = 7`**（修订 1–6，含 `v0.11.0` 的修订 6 均触发 `StaleRevision`）、`ResetSourceToDefault(agent)` 仅重置目标应用目录配置并保留当前 `enabled`；③ **旧 WebView2 `localStorage` 偏好一次性纯只读迁移（严格 LevelDB 权威语义 + 含 `tokenscope-tz` + 验收隔离）**：
- 构造合成 `EBWebView\Default\Local Storage\leveldb`（含 `CURRENT`、`MANIFEST-*`、有效 `.ldb` + WAL `.log` 以及**旧版本覆盖记录、已删除键墓碑与被 MANIFEST 淘汰的孤儿 `.ldb`**），写入 `tokenscope-theme="dark"`、`tokenscope-token-colors`、`tokenscope-view-filters`（含 `by`/`agent`/`preset`/`rollupsMode="detail_only"`/`drill`/`modelKeyVersion`）以及 `v0.1.0` 遗留的 **`tokenscope-tz="UTC"`**；
- 断言：① 未同意修订 7 前（含仅有修订 6 时）**零读取、零写入**；② 同意修订 7 后首次启动按 `CURRENT` → `MANIFEST` → 序列号与删除标记折叠还原有效状态（**绝不复活被覆盖旧值、已删除键或孤儿 `.ldb` 内容**），原子落盘至 `settings.toml` `[ui]` 区段与 `timezone`（仅在 TOML 缺失 `timezone` 时迁入 `tokenscope-tz="UTC"`；当 TOML 已有合法 `timezone` 时**严格保留 TOML 优先**）并写入 `legacy_ui_prefs_migrated = true`；③ 源 LevelDB 目录零写入零锁文件；④ 模拟并发占用/损坏导致暂时无法取得一致视图时安全降级默认且**不写入 `legacy_ui_prefs_migrated = true`**（保证下次启动可重试）；
- **验收模式双目录防串读测试**：构造两个合成目录分别模拟宿主 `%LOCALAPPDATA%`（注入 `theme=dark`、`rollupsMode=detail_only`、`tz=UTC`）与验收隔离根 `<root>\webview`（分别测试注入相反偏好 `theme=light` / `rollupsMode=auto` / `tz=Asia/Tokyo`、目录缺失、以及指向宿主的 Windows 目录联接），断言 `-tags acceptance` 构建同意后**只读验收根、缺失按无旧数据处理绝不回退宿主、越界联接被拒**；
④ 日志目录只读时降级 `stderr` 不阻断启动。

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/core/fsutil ./internal/core/acceptance ./internal/core/logging ./internal/core/settings -v
```
Expected: FAIL with package not found

**Step 3: Write minimal implementation**

实现 `fsutil`（原子写 + Win32 重解析点/链接数）、`acceptance`（提供 `LegacyWebViewDir(validatedRoot)` 供验收构建唯一使用）、`logging` 与 `settings`（使用 `github.com/BurntSushi/toml`，`PrivacyPolicyRevision = 7`，增加向后兼容的可选 `[ui]` 区段保存 `theme`、`token_colors` 与 `view_filters` 含 `rollups_mode`/`detail_only`、`drill`、`model_key_version`）；在 `legacy_webview_prefs.go` 中实现严格只读 LevelDB 状态恢复器（从 `CURRENT` 读取 `MANIFEST-*` 还原活跃 SSTable 集合与有效 `*.log`，按 `InternalKey` 序列号与删除标记折叠有效键值，覆盖四键 `tokenscope-theme`/`tokenscope-token-colors`/`tokenscope-view-filters`/`tokenscope-tz`，绝不写入 `LOCK` 或修改原目录，无法取得一致快照时不记完成标记）；普通模式定位 `%LOCALAPPDATA%\io.github.ywltby.tokenscope\EBWebView\Default\Local Storage\leveldb`，`-tags acceptance` 仅允许使用已校验隔离根派生的 `<root>\webview\EBWebView\Default\Local Storage\leveldb` 并拒绝越界重解析点/硬链接，仅在修订 7 隐私门禁放行后执行一次并幂等记位。

**Step 4: Run test to verify it passes**

Run:
```powershell
go test -race ./internal/core/fsutil ./internal/core/acceptance ./internal/core/logging ./internal/core/settings -v
go test -tags acceptance -race ./internal/core/acceptance ./internal/core/settings -v
```
Expected: PASS

**Step 5: Commit**

```powershell
git add internal/core/fsutil/ internal/core/acceptance/ internal/core/logging/ internal/core/settings/ go.mod go.sum
git commit -m "feat(core): 实现原子写、隔离根预检、滚动日志与 settings v4（修订 7 与旧偏好迁移）" -m "将共同同意修订号升至 7，按 LevelDB 权威状态实现同意后一次性只读迁移（含 tokenscope-tz 与验收隔离根防宿主串读）。"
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
- Ref: [history.rs](https://github.com/ywltby/tokenscope/blob/7ba2024fcf3db6b89c2b379c25b9a1d270ec0425/crates/tokenscope-core/src/history.rs), `crates/tokenscope-core/src/{cache,retry}.rs`, [inspect_history.py](https://github.com/ywltby/tokenscope/blob/7ba2024fcf3db6b89c2b379c25b9a1d270ec0425/scripts/inspect_history.py)

**Step 1: Write the failing test**

覆盖全部历史库红线：① `scripts/make_legacy_cache.py` 产出的 v10 `cache.db` 只读一次性迁移并经 [inspect_history.py](https://github.com/ywltby/tokenscope/blob/7ba2024fcf3db6b89c2b379c25b9a1d270ec0425/scripts/inspect_history.py) `--verify-manifest` 通过；② v1/v2/v5 旧库升级至 v6 并生成 `history.db.backup-v<old>`（进程内迁移锁保护多并发首次打开不撞车），同版本重开不建新备份；③ 写连接打开后校验 `journal_mode=wal` 与 **`synchronous=2 (FULL)`**；④ 未知未来版本 `user_version = 99` 拒开且保留原文件；⑤ Antigravity 全零退选 + 删除最大 `id` 后 `max_event_id` 高水位永不重分配 `row_id`；⑥ `VACUUM INTO` 纠错备份先成再合并；⑦ **`sqlc` 键集分批上限不变量**：构造跨多批、含大量**完全相同 `(ts_seconds, ts_nanos)` 仅 `id` 递增**的记录集，经 `ForEachRowBatchWindow`（底层调 `sqlc` 带 `(ts_seconds, ts_nanos, id) > (?, ?, ?)` 与 `LIMIT ?` 的查询）全量遍历，断言**零漏行、零重复、严格有序**，并用 `runtime.MemStats` 断言大库全时间扫描峰值内存受单批上限约束（非整库加载）；⑧ **`v0.11.0` CCS 旧 `f64` 精度静默补齐不变量**：旧库 `source_cost_usd = "12144.004567890124"`（`import_run_id = run_1`）重导精确值 `"12144.004567890123456789"` 时，预览判 `Unchanged`（不报冲突）、提交仅原位更新金额并**保持 `import_run_id = run_1` 与 `revision` 不变**、不吞两批间新增原生请求、再次重导幂等。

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
- Ref: [sqlite_snapshot.rs](https://github.com/ywltby/tokenscope/blob/7ba2024fcf3db6b89c2b379c25b9a1d270ec0425/crates/tokenscope-core/src/source/antigravity_cli/sqlite_snapshot.rs), `crates/tokenscope-core/src/source/antigravity_cli/{workspace,native_models}.rs`, `crates/tokenscope-core/src/source/antigravity_cli.rs`

**Step 1: Write the failing test**

严格对齐现有 Rust 两条契约并分别用合成库验收：① 仅发现 `transcript.jsonl`、`</USER_REQUEST>` 后 `<USER_SETTINGS_CHANGE>` 窄匹配；② 写者留 `-wal` 无 `-shm` 时 Win32 `FILE_SHARE_READ` 零写入读最新工作区；③ **非空回滚日志立即判不可用**：合成库存在非空 `<db>-journal`（无论有无 `-wal`）时，即使主库只读句柄可打开也必须立即返回 `Unusable`，杜绝读出写者异常退出遗留的未回滚脏页；④ **硬链接 `nlink > 1` / 重解析点 / 损坏 WAL 帧**立即返 `Unusable`；⑤ **分层重试契约（双合成库分别验收）**：
- 合成工作区索引库（`workspace.go` / `conversation_summaries.db`）：遇活跃写者共享冲突时，底层 `sqlite_snapshot.Capture` 立即释放全部 OS 句柄后返回 `ErrSharingViolation`，仅 `workspace.go` 在释放全部句柄后执行 `[50ms, 150ms]` 两轮短退避（分别验证重试期间释放锁恢复成功与重试耗尽返回占有提示）；
- 合成逐会话模型库（`native_models.go` / `conversations/*.db`）：遇活跃写者共享冲突时**只试一次**、绝不退避重试、立即返回 `Unusable`；
⑥ **保留全部三条外部库查询的 `SQLITE_PREPARE_NO_VTAB` 保护**（对应 `workspace.rs:199` 与 `native_models.rs:155,159`），补充「目标表被替换为同名虚拟表时被 `PREPARE_NO_VTAB` 拒绝并判 `Unusable`」回归测试；⑦ 全零终值显式退选及候选步骤会话库补模型。

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/core/source/antigravity -v
```
Expected: FAIL

**Step 3: Write minimal implementation**

- `sqlite_snapshot` 共用快照层：**绝不内置 sleep 重试**；经 `golang.org/x/sys/windows` 以 `FILE_SHARE_READ` + `FILE_FLAG_OPEN_REPARSE_POINT` + `GetFileInformationByHandle` 依次打开主库、检查 `<db>-journal`（非空立即返回 `ErrUnusable`）、打开可选 `-wal`（若无 `-wal` 且首次无 `-journal` 再二次确认 `<db>-journal` 仍不存在或为空，完全对齐 `sqlite_snapshot.rs:375-380`），读入内存并校验 64 MiB 双重上限后立即释放全部 OS 句柄；纯内存执行 WAL 三分类回放，重置头字节 `[18:20]=[1,1]` 后直调 `sqliteengine.OpenSnapshotReadOnly`（`vfs/readervfs` + `util/ioutil.NewSizeReaderAt` + `OPEN_READONLY` + 禁 `TRUSTED_SCHEMA`/`ENABLE_VIEW` + 全查询 `PREPARE_NO_VTAB`）查询受限列；遇共享冲突时释放全部句柄并按 `parent == nil` 区分返回 `ErrSharingViolation`（仅工作区索引）或 `ErrUnusable`（逐会话模型库）。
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

覆盖：① 聚合 `Decimal` 中间护栏累加 + 落定前统一 `ValidateOutputBounds()`（保证任意排序与维度分组结果逐位一致）；② `query_begin` 128 位命名空间、冻结只读事务与游标 v2 `query_expired`；③ **Windows 本地时区 CCS 日汇总对齐回归（含香港地区反例）**：以系统北京时间（`China Standard Time`，覆盖内地 CN 与香港 HK 两种区域配置）、CCS 来源时区 `Asia/Shanghai` 为夹具，分别以 `tz = "local"` 与显式 `tz = "Asia/Shanghai"` 执行按日汇总查询，断言两者的 `tz_label` 均为 `"Asia/Shanghai"`（不漂移为 `"Asia/Hong_Kong"`），且请求数、四桶、费用与 `mismatched`（均为空）**完全一致**；④ **256 MiB 保留预算全覆盖**（`Pricing`、`RollupSelection`、`RollupDrillIndex` 与首次翻页按需生成的 `DrillRollupRow.cost` 原子追记，小预算注入超限显式报错且释放后归零）；⑤ 统一后端 `SourceStatus.Diagnostics`（含文件级联接冲突、旧显式缺失目录、`CODEX_HOME` 成对不误报与代表路径告警标题，对齐 `v0.11.0` `4ad4f6a`）。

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

编写具备**双引擎实时差分**、**Rust 跨根自检**与**离线金标重放**模式的测试套件：
1. **固定 Rust 基准程序**：新增 `crates/tokenscope-core/examples/export_golden_oracle.rs`（直接链接 `v0.11.0` `tokenscope-core`，接收 `--workspace <dir> --now <RFC3339> --tz <tz> --out <json>`），与 `cmd/diff-harness` 各自运行在**两份字节完全相同的独立临时目录副本**和**同一冻结时钟**下；
2. **去会话化 + 夹具根前缀映射的精确比较契约**：
   - 因 `query_id` 按查询会话生成且分页游标绑定 `query_id`（见 `report.rs:6462`），双引擎**各自使用自己的游标完整翻完所有明细页与下钻页**（绝不交叉复传游标），比较前剥离会话专属字段（`query_id`、不透明 `cursor`、`generated_at` 与表征本轮解析行为的 `duplicates_dropped`）；
   - 因两份独立临时目录带有不同绝对根目录前缀，直接影响 `PricingView` 的三条价格文件路径（`pricing.toml` / `pricing-openrouter.json` / `pricing-modelsdev.json`）及 `SourceStatus.Diagnostics` 中的冲突/故障路径，比较器**仅将各自夹具根前缀替换为统一占位符 `<WORKSPACE_ROOT>`，完整保留相对路径结构与全部冲突对象**（绝不清零或忽略路径字段）；
   - **先验自证（Rust 对 Rust 跨根零差异）**：先用同一套规范化规则对「Rust `v0.11.0` 在临时根 A」与「Rust `v0.11.0` 在临时根 B」跑一次跨根自检，断言零差异通过后，再用该规则正式裁决 Go 实现，对以下全部业务事实断言**逐字段、逐字符 100% 精确相等（十进制金额字符串零容差）**：
     - `SummaryReport`（四桶、请求数、总费用字符串、分组键与顺序、覆盖提示与 `SourceStatus.Diagnostics` 相对路径及冲突对象）；
     - 完整翻页展开后的明细序列（每行 `row_id` 如 `event:<id>` / `rollup:...`、精确顺序、四桶、精确十进制费用、模型与项目归属）；
     - `PricingView`（含映射后的三条价格文件相对路径）与规范化 `history.db` 事实转储（覆盖五应用、多根重叠/联接冲突、CCS 导入与旧 `f64` 重导补齐、三来源 19 位长小数/分段/峰谷/分档价格、跨日 DST 与旧库 v1→v6 迁移）。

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

#### Task 17: 隐私政策/协议修订 7 更新、类型级门禁、进程内 Controller 与纯十进制金额格式化器

**Files:**
- Modify: [docs/privacy.md](https://github.com/ywltby/tokenscope/blob/7ba2024fcf3db6b89c2b379c25b9a1d270ec0425/docs/privacy.md), [docs/terms.md](https://github.com/ywltby/tokenscope/blob/7ba2024fcf3db6b89c2b379c25b9a1d270ec0425/docs/terms.md)（同步移除 WebView2 渲染运行时失实表述，明确说明纯 Go 原生渲染与升级后旧 WebView2 偏好一次性只读迁移范围及触发时机，追加共同同意修订 7 记录）
- Create: `internal/app/privacy/{privacy,docs_embed}.go`
- Create: `internal/app/format/{money,tokens}.go`
- Create: `internal/app/controller/controller.go`
- Test: `internal/app/privacy/privacy_test.go`, `internal/app/format/format_test.go`, `internal/app/controller/controller_test.go`
- Ref: `src-tauri/src/privacy.rs`, `frontend/src/lib/{formatMoney,formatTokens,costBreakdown,costDisplay,rangePreset}.ts`, `frontend/src/composables/useUsageQuery.ts`

**Step 1: Write the failing test**

验证：① `privacy.Gate`（**`PRIVACY_POLICY_REVISION = 7`**）未同意或仅有修订 1–6 旧同意（**特别验证 `v0.11.0` 的修订 6 旧同意**）前 `RequireBusiness()` 拒绝且零磁盘 IO（零 `logs/`、零业务读库、**零旧 `EBWebView` 偏好读取**、`settings.toml` 字节与 `privacy_policy_revision = 6` 未被改动）；嵌入正文与仓库 `docs/privacy.md`/`docs/terms.md` 逐字一致且不含「Windows 基于 WebView2 渲染」等失实表述、明确披露旧偏好一次性只读读取范围；损坏 `settings.toml` 进 `BlockedError` 且原文件字节不变；并发双击 `Accept()` 只初始化一次业务运行时；② `format.Money` 纯十进制字符串四场景（`"summary"`/`"request"` half-up 四舍五入修正 `"1.005"` → `"$1.01"`，`"exact"`/`"unit"` 零舍入去尾零 `"12144"` → `"$12144"`、`"12144.5"` → `"$12144.5"`、`"45232.998"` → `"$45232.998"`、19 位长小数完整保留、极小非零清晰科学记数法、零值 `"$0.00"`）与双语 token 刻度；③ `controller` 维护汇总页/设置页 KeepAlive 状态、隐藏期合并刷新、翻页保护、设置并发保存合并，并**逐项映射核销原有浏览器状态机契约**（`saved_settings_survive_delayed_read` 迟到读取不覆盖刚保存设置、`late_failed_settings_read_does_not_downgrade_saved` 迟到失败读不降级已保存值、`expired_query_recovers_as_one_new_batch` 查询过期只重建一批、`close_action_write_failure_rolls_back_to_confirmed` 写失败回滚已确认值、`source_status_failure_recovers_without_losing_summary`、`partial_sync_exposes_actionable_retry`、`boot_stall_recovery` 代次保护丢弃迟到响应）。

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/app/... -v
```
Expected: FAIL

**Step 3: Write minimal implementation**

同步修订 [privacy.md](https://github.com/ywltby/tokenscope/blob/7ba2024fcf3db6b89c2b379c25b9a1d270ec0425/docs/privacy.md) 与 [terms.md](https://github.com/ywltby/tokenscope/blob/7ba2024fcf3db6b89c2b379c25b9a1d270ec0425/docs/terms.md)（删除 Microsoft WebView2 作为当前渲染运行时的失实说明，如实披露纯原生 GPU 渲染及同意修订 7 后仅执行一次的旧 WebView2 本地偏好只读迁移范围，修订历史追加共同同意修订 7），实现 `internal/app/privacy`（`//go:embed` 嵌入修订 7 正文并保持逐字一致测试）、`internal/app/format`（纯十进制字符串引擎，绝不转 `float64`）与 `internal/app/controller`（后台 goroutine 执行采集/查询/同步并调用 `win.Invalidate()` 触发重绘，主线程零阻塞）。

**Step 4: Run test to verify it passes**

Run:
```powershell
go test -race ./internal/app/... -v
```
Expected: PASS

**Step 5: Commit**

```powershell
git add docs/privacy.md docs/terms.md internal/app/
git commit -m "feat(app): 更新修订 7 合规正文并实现类型级门禁、业务协调器与格式化器" -m "移除隐私政策与许可协议中过时的 WebView2 渲染说明并披露旧偏好一次性只读迁移，将共同同意修订号升至 7，落地零副作用门禁与状态机。"
```

---

#### Task 18: 原生设计系统组件族（玻璃卡片、画布柔光、四形态按钮、Segmented、单锚点费用浮层与滚动表）

**Files:**
- Create: `internal/ui/theme/ambient.go`
- Create: `internal/ui/components/{card,button,segmented,notice,cost_popover,scroll_table}.go`
- Test: `internal/ui/components/components_test.go`
- Ref: [DESIGN.md](https://github.com/ywltby/tokenscope/blob/7ba2024fcf3db6b89c2b379c25b9a1d270ec0425/DESIGN.md)

**Step 1: Write the failing test**

用 `ui.NewTester` / `ui.NewTesterWith` 编写红测试：① `Segmented` 首帧高亮无闪烁、左右方向键切换；② `CostPopover` 严格单锚点单 Popover（规避 `#2634`），主触发器展示 half-up 金额（如 `$45233.00`），悬浮/聚焦/点击固定浮层内部展示 `"exact"` 精确十进制（`$45232.998` / `$33088.994` / `$12144.004`），支持区分总览卡「当前范围费用」与表格行「本行费用」，按钮点击绝不冒泡触发所在行下钻、Escape 与外点关闭；③ `NoticeBar` 卡外玻璃合并折叠 + 卡内 `.ts-notice-inline` 变体；④ `ReduceMotion=true` 时画布柔光静止（`!tt.FramePending()`）。

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/ui/components -v
```
Expected: FAIL

**Step 3: Write minimal implementation**

按 [DESIGN.md](https://github.com/ywltby/tokenscope/blob/7ba2024fcf3db6b89c2b379c25b9a1d270ec0425/DESIGN.md) §2–§5 实现全部原生组件，玻璃材质走 `plugins/glass`（`glass.Blur`），全部色值取自 `internal/ui/theme`。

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
- Ref: [DESIGN.md](https://github.com/ywltby/tokenscope/blob/7ba2024fcf3db6b89c2b379c25b9a1d270ec0425/DESIGN.md)（§5「筛选栏」「图表」）, `frontend/src/lib/chartLabelLayout.ts`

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
- Ref: [DESIGN.md](https://github.com/ywltby/tokenscope/blob/7ba2024fcf3db6b89c2b379c25b9a1d270ec0425/DESIGN.md), `frontend/src/views/{Dashboard,Settings}.vue`（`v0.11.0` 精简版）

**Step 1: Write the failing test**

用 `ui.NewTester` 编写覆盖全套 `v0.11.0` 产品交互的无头红测试：
1. **隐私引导壳**：未同意 / 修订 1–6 旧同意（含 `v0.11.0` 的修订 6） / 损坏配置仅展示修订 7 隐私政策弹窗与退出确认，绝不挂载业务主界面；英文界面显式标注法律文本以简中为准；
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
- Ref: [lib.rs](https://github.com/ywltby/tokenscope/blob/7ba2024fcf3db6b89c2b379c25b9a1d270ec0425/src-tauri/src/lib.rs), `src-tauri/src/window_state.rs`, [acceptance.rs](https://github.com/ywltby/tokenscope/blob/7ba2024fcf3db6b89c2b379c25b9a1d270ec0425/src-tauri/src/acceptance.rs)

**Step 1: Write the failing test**

覆盖：① `windowstate.RestorableOnAnyMonitor`（屏外拒恢与 `1e300` 防溢出）；② `autostart` 兼容读取并无缝迁移旧 Tauri `HKCU\...\Run\TokenScope` 注册表项，`-tags acceptance` 走 `autostart-state.json` shim 不碰真实注册表；③ `-tags "mygo_nowebview,acceptance"` 缺失/非法 `TOKENSCOPE_ACCEPTANCE_ROOT` 或越界 `MYGO_AUTOMATION` 端点路径在 `main()` 入口直接拒启（退出码 `2`、无窗口/锁/日志与数据目录变化）；④ 关窗三态单飞协调（未同意强制走隐私退出确认）。

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/shell/... ./cmd/tokenscope -v
go test -tags "mygo_nowebview,acceptance" ./internal/shell/... ./cmd/tokenscope -v
```
Expected: FAIL

**Step 3: Write minimal implementation**

完成 `cmd/tokenscope/main.go` 全量装配：验收根与 `MYGO_AUTOMATION` 端点归属最早期预检（失败即 `os.Exit(2)`，严格早于单实例锁、日志、窗口与业务初始化）、单实例锁与 `OnSecondInstance` 唤起窗口、**同意修订 7 后**单次幂等业务初始化（日志、旧 WebView2 `localStorage` 偏好一次性纯只读迁移——验收构建严格限定从已校验隔离根派生 `<root>\webview\EBWebView\Default\Local Storage\leveldb` 绝不访问宿主 `%LOCALAPPDATA%`、环境快照、恢复窗口位置、托盘创建与双语动态重建 + `#2123` 诊断核查、自适应后台采集循环、价格自动同步、`mygo.Theme.SetSource` 同步 Windows 原生标题栏明暗、`mygo.Shell.OpenPath` 外部打开）。

**Step 4: Run test and build both release and acceptance binaries（拆分无 CGO 构建与 CGO 竞态检测）**

Run:
```powershell
# 1) 无 CGO 单测与双模式产物构建
$env:CGO_ENABLED = "0"
go test ./internal/shell/... ./cmd/tokenscope -v
go test -tags "mygo_nowebview,acceptance" ./internal/shell/... ./cmd/tokenscope -v
go build -tags "mygo_nowebview,mygo_noinspector" -o build/dev/tokenscope.exe ./cmd/tokenscope
go build -tags "mygo_nowebview,acceptance" -o build/acceptance/tokenscope.exe ./cmd/tokenscope
# 2) 独立竞态检测（CGO_ENABLED=1 + Windows gcc）
$env:CGO_ENABLED = "1"
go test -race ./internal/shell/... ./cmd/tokenscope -v
go test -tags "mygo_nowebview,acceptance" -race ./internal/shell/... ./cmd/tokenscope -v
```
Expected: PASS（含非法根直接启动 `build/acceptance/tokenscope.exe` 退出码 `2` 且零业务与目录副作用实证）。

**Step 5: Commit**

```powershell
git add internal/shell/ cmd/tokenscope/
git commit -m "feat(shell): 完成纯 Go 桌面壳生命周期、托盘、单实例、自启迁移与验收入口" -m "打通修订 7 同意后业务初始化、验收旧偏好隔离、关窗三态、窗口状态恢复、旧 Tauri 自启迁移与双模式编译标签。"
```

---

### Phase 6：纯 Go 原生验收驱动（19 场景）、旧 Tauri NSIS 安全升级与 CI/Release 切换

#### Task 22: 基于原版 `plugins/automation` 构建纯 Go 真窗口原生验收驱动（全量 19 场景 + 真实 DPI / 原生缩放探查 + 37 项契约核销）

**Files:**
- Create: `internal/e2e/client.go`（Unix domain socket 客户端：`windows`/`tree`/`act`/`input`/`capture`/`idle`）
- Create: `internal/e2e/contrast.go`（PNG 截图像素 WCAG 对比度实测器）
- Create: `internal/e2e/scenarios_{ui,privacy,identity,pricing,ccs,single_instance}.go`
- Create: `cmd/native-acceptance/main.go`
- Modify: `scripts/record-acceptance-build.ps1`（改调 `CGO_ENABLED=0` + `go build -tags "mygo_nowebview,acceptance"` 并登记哈希与 HEAD）
- Test: `internal/e2e/{client,contrast}_test.go`
- Ref: [native-acceptance.mjs](https://github.com/ywltby/tokenscope/blob/7ba2024fcf3db6b89c2b379c25b9a1d270ec0425/frontend/scripts/native-acceptance.mjs), `frontend/scripts/contracts/interaction-contracts.mjs`, `.github/workflows/ui-e2e.yml`

**Step 1: Write the failing test**

编写 `client_test.go`（模拟 Unix socket 验证超时、错误码与 `evidence.json` 落盘）与 `contrast_test.go`（合成 PNG 实测明暗主题 3:1 与 4.5:1 对比度）。

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/e2e -v
```
Expected: FAIL

**Step 3: Write minimal implementation**

实现 `cmd/native-acceptance`，完整覆盖 `v0.11.0` `.github/workflows/ui-e2e.yml` 的全部 18 个原有原生场景并新增 **`privacy-revision6-consent`（共 19 场景）**、**真实窗口 DPI + 原生 1.5x/2.0x 缩放探查**，以及 **Task 20 契约台账实窗断言**（隔离根 + 位于隔离根内的独立 `MYGO_AUTOMATION` socket + 隔离 `TMP`/`TEMP` + 隔离旧 WebView2 偏好根 `<root>\webview` + 回收站清理 + 真实 `~/.tokenscope` 前后指纹比对）：
- `ui-refresh`、`ui-system`（**DPI 诚实分层口径**：旧 WebView `--force-device-scale-factor` 在纯 Go 原生 D3D11 窗口上已不再生效；无缩放参数轮继续经 `GetDpiForWindow` / `window-action.ps1 -Action dpi` 读取并落盘**真实 OS 窗口 DPI** 与渲染像素/逻辑尺寸比；1.5x / 2.0x 轮改为验收构建下调用 MyGo 原生 `c.SetZoom(1.5)` / `c.SetZoom(2.0)` 搭配 `ui.NewTesterWith` 进行高密度渲染与布局探查，并在 `evidence.json` 中与真实 OS DPI 字段严格区分；同时执行像素 WCAG 对比度、窗口恢复与重启断言）、`ui-collection-status`；
- `ui-source-paths`（对齐 `v0.11.0` 精简数据源：自动读取间隔置顶、默认零多余控件、旧自定义配置按需显示「重置为默认」→ 二次确认取消不落盘/确认落盘保留 `enabled` 且重启持久）；
- `ui-identity`、`ui-ccs-import`、`ui-pricing`（精确十进制字符串浮层公式断言）、`ui-cache-tiers`；
- **隐私 10 场景**：`privacy-preseeded`、`privacy-denied-business`（未同意态业务不可达 + 零业务文件/旧 `EBWebView` 读取/注册表变更）、`privacy-accept-order`、`privacy-variants-corrupt`、`privacy-variants-close`、`privacy-revision2-consent`、`privacy-revision3-consent`、`privacy-revision4-consent`、`privacy-revision5-consent`、**`privacy-revision6-consent`（验证 `v0.11.0` 修订 6 旧同意触发修订 7 重同意，重签前零业务读取、零旧偏好读取、`settings.toml` 原字节与 `privacy_policy_revision = 6` 未改写；同意后才迁移隔离根内旧偏好并加载业务）**；
- **验收旧偏好防宿主串读实窗验证**：在验收场景中用两个独立合成目录分别模拟宿主 `%LOCALAPPDATA%`（注入相反偏好）与验收根 `<root>\webview`（覆盖相反偏好、目录缺失及指向宿主的越界联接三种形态），实证同意修订 7 后只读验收根、空验收根不回退宿主、越界联接被拒；
- `ui-single-instance`（AC10：第二实例限时退出、第一窗口恢复前置、托盘归属按既有 PowerShell 脚本观测并交 `scripts/check_native_single_instance_evidence.py` 裁决）；
- **非法隔离根负向验收**：① `cmd/native-acceptance` 驱动面对非法隔离根或越界端点路径在拉起子进程前直接拒绝、零 socket 创建；② 直接以非法 `TOKENSCOPE_ACCEPTANCE_ROOT`（未设 `MYGO_AUTOMATION`）启动验收二进制，断言退出码 `2`、无窗口/锁/日志、真实用户目录零变化。

**Step 4: Run native acceptance suite**

Run:
```powershell
$env:CGO_ENABLED = "1"
go test -race ./internal/e2e -v
$env:CGO_ENABLED = "0"
./scripts/record-acceptance-build.ps1
go run ./cmd/native-acceptance --scenario all --out qa-artifacts/go-native-e2e
```
Expected: 全部 19 项场景、旧偏好隔离验证、真实 DPI 记录、1.5x/2.0x 原生缩放探查、负向预检及 37 项契约核销台账全部通过，真实 `~/.tokenscope` 零改动。

**Step 5: Commit**

```powershell
git add internal/e2e/ cmd/native-acceptance/ scripts/record-acceptance-build.ps1
git commit -m "test(e2e): 基于原版 plugins/automation 实现纯 Go 19 场景原生验收套件" -m "以驱动前置隔离校验、Unix socket、隔离旧偏好根、真实窗口 DPI 观测、原生 SetZoom 探查与 PNG WCAG 实测重建 19 项原生验收场景并核销 37 项契约。"
```

---

#### Task 23: 旧 Tauri NSIS 安全升级钩子（`build/installer.nsh`）、构建脚本与纯 Go CI/Release 全切换

**Files:**
- Modify: `build/installer.nsh`（从 Phase 0 占位补全为完整升级与防降级钩子）
- Create: `scripts/run_go_tests.py`（复用 `scripts/windows_recycle_target.py` 实现独立 Temp 根与测试后送 Windows 回收站核对，显式分离 `CGO_ENABLED=0` 产品测试与 `CGO_ENABLED=1` `-race` 检测）
- Modify: [bump_version.py](https://github.com/ywltby/tokenscope/blob/7ba2024fcf3db6b89c2b379c25b9a1d270ec0425/scripts/bump_version.py), `scripts/upgrade_baselines.py`（支持从 Go 源码提取 `PrivacyPolicyRevision = 7`，同时保留对历史 Rust tag 提取兼容）, `scripts/release_metadata.py`, [release_assets.py](https://github.com/ywltby/tokenscope/blob/7ba2024fcf3db6b89c2b379c25b9a1d270ec0425/scripts/release_assets.py), [build_inputs.py](https://github.com/ywltby/tokenscope/blob/7ba2024fcf3db6b89c2b379c25b9a1d270ec0425/scripts/build_inputs.py), [pre_commit_checks.py](https://github.com/ywltby/tokenscope/blob/7ba2024fcf3db6b89c2b379c25b9a1d270ec0425/scripts/pre_commit_checks.py)
- Modify: [test_install.ps1](https://github.com/ywltby/tokenscope/blob/7ba2024fcf3db6b89c2b379c25b9a1d270ec0425/scripts/test_install.ps1), [test_upgrade.ps1](https://github.com/ywltby/tokenscope/blob/7ba2024fcf3db6b89c2b379c25b9a1d270ec0425/scripts/test_upgrade.ps1), `scripts/upgrade_test_helpers.ps1`
- Modify: `.github/actions/setup/action.yml`, `.github/actions/checks/action.yml`, `.github/workflows/{ci,ui-e2e,install-test,release}.yml`
- Test: `scripts/test_*.py`

**Step 1: Write the failing test**

先更新 Python 契约红测试：① `bump_version.py` 与 `upgrade_baselines.py` 跨架构基线校验（历史 Rust ref 读 `crates/tokenscope-core/Cargo.toml` 与 `settings.rs`，新 Go ref 读唯一版本文件 `mygo.json` 与 Go `PrivacyPolicyRevision = 7`，且改动 `docs/privacy.md`/`docs/terms.md` 校验修订号严格高于基线 `6`）；② `build_inputs.py` 基于 `go list -json` 校验内嵌文件（含 `assets/app-icon.png`、`docs/privacy.md`、`docs/terms.md`）与 `sqlc` 输入；③ `release_assets.py` 识别 `tokenscope-setup-<ver>-amd64.exe` 并调用 `go run ./cmd/print-persistent-formats`；④ `pre_commit_checks.py` 选中 `gofmt`、`go vet`、`go tool sqlc diff`、`go tool mygo i18n check`、`run_go_tests.py`；⑤ 静态与模拟验证 `build/installer.nsh` 的禁止降级、新版独占目录保护（绝不继承旧自选目录，且拒绝直接覆盖含无关文件的非自有目录）、旧 Tauri 目录按精确文件清单清理与非递归 `RMDir`、隐藏护栏键（`Uninstall\TokenScope` 设 `SystemComponent=1` 且无 `DisplayName`）、旧 `Run\TokenScope` 迁移及卸载双键清理逻辑。

**Step 2: Run test to verify it fails**

Run:
```powershell
python -B -m unittest scripts/test_bump_version.py scripts/test_upgrade_baselines.py scripts/test_build_inputs.py scripts/test_release_assets.py scripts/test_pre_commit_checks.py
```
Expected: FAIL

**Step 3: Write minimal implementation**

1. 编写 `build/installer.nsh`（覆盖从 `v0.1.0–v0.11.0` 任意旧 Tauri NSIS 包向前升级到 `v0.12.0`，同时**彻底杜绝卸载误删用户无关文件**并如实界定历史旧包防倒装范围）：
   - `!macro customInit`：
     - 同时读取 `HKCU\Software\Microsoft\Windows\CurrentVersion\Uninstall\io.github.ywltby.tokenscope` 与旧 Tauri 键 `HKCU\Software\Microsoft\Windows\CurrentVersion\Uninstall\TokenScope` 的 `DisplayVersion`，按语义化版本比较，任一键高于当前安装包版本时中止安装（静默与交互模式均严格禁止 Go 安装包自身降级）；
     - 若新键不存在而旧键存在，读取旧键真实 `InstallLocation`（去首尾双引号，辅以 `HKCU\Software\TokenScope` 默认值回退）**仅记入 `$OldTauriDir`（严禁赋给新版 `$INSTDIR`！）**；
     - **新版独占目录强制校验（防 MyGo `OwnFolder` 放行末级名为 `TokenScope` 的非空目录后被 `RMDir /r "$INSTDIR"` 误删用户文件）**：若目标 `$INSTDIR`（无论默认 `%LOCALAPPDATA%\Programs\TokenScope` 或命令行 `/D=`）不等于本新版既有 `Uninstall\io.github.ywltby.tokenscope\InstallLocation` 且目录已存在且非空，则**绝不直接装入该共享目录**（改为重定向至其下新建的空独占子目录或中止报错，使 Go 新版 `$INSTDIR` 始终可证明完全由本应用独占；若未来需进一步允许用户往 `$INSTDIR` 存放自定义文件，则切换为按安装清单卸载替代 `RMDir /r "$INSTDIR"`）；
   - `!macro customInstall`：
     - 若存在旧安装目录 `$OldTauriDir` 且不同于最终 `$INSTDIR`，先校验 `$OldTauriDir` 非盘符根/用户根且确含旧程序特征（`tokenscope.exe` 或 `uninstall.exe`），温和关闭该目录内运行中的 `tokenscope.exe`，**仅按精确白名单删除旧 Tauri 程序文件**（`tokenscope.exe`、`uninstall.exe`、`resources\terms.md`），随后仅用**非递归 `RMDir`** 删除已空的 `resources` 与 `$OldTauriDir`（若目录内含有用户无关文件，目录与用户文件 100% 完整保留！）；
     - 清理重复快捷方式；若存在旧 `HKCU\...\Run\TokenScope` 且新自启键不存在，则迁移为新自启项并删除旧键；
     - **改写 `HKCU\Software\Microsoft\Windows\CurrentVersion\Uninstall\TokenScope` 为隐藏护栏键**：设 `SystemComponent = DWORD 1`、`DisplayVersion = "${VERSION}"`、`UninstallString = "\"$INSTDIR\Uninstall.exe\""`、`InstallLocation = "$INSTDIR"`，**删除/不写 `DisplayName`**（Windows「设置 → 应用」与 `Get-UninstallEntry` 仅显示唯一新版项；对于已显式启用 `"allowDowngrades": false` 的 **`v0.2.0–v0.11.0`** 旧 Tauri 安装包，无论 `/S` `.onInit` 或交互 `PageReinstall` 均可识别 `v0.12.0` 并主动拒绝倒装；对于 **`v0.1.0`**，因历史发布配置未设置 `allowDowngrades` 且 Tauri 默认为 `true`，护栏键无法改变已发布 `v0.1.0` 安装器自身策略，文档与证据中明确记录该边界）；**全过程绝不触碰 `$PROFILE\.tokenscope`**；
   - `!macro customUnInstall`：删除隐藏护栏键 `HKCU\Software\Microsoft\Windows\CurrentVersion\Uninstall\TokenScope`（及空的 `HKCU\Software\TokenScope`），确保卸载后注册表零残留，同时完整保留 `~/.tokenscope` 全部历史与设置（且因 Go `$INSTDIR` 与旧自选目录隔离，卸载绝不影响旧自选目录内的用户文件）。
2. 适配全部 Python/PowerShell 脚本（`test_upgrade.ps1` / `upgrade_test_helpers.ps1`）：
   - 验证升级后**仅存在唯一的可见 TokenScope 卸载项**、版本等于目标版、历史事实与 `settings.toml` 逐条保留、重启幂等；因 `v0.12.0` 共同同意修订号由 `6` 升至 `7`，**显式验证 `v0.11.0 → v0.12.0` 升级后首次启动进入修订 7 重同意闸门，重签前零业务读取、零旧偏好读取且 `settings.toml` 原字节与 `privacy_policy_revision = 6` 未改写，重签后才正常迁移旧偏好与加载历史**；
   - **新增三项一次性 GitHub-hosted Runner 真实安装包硬验收场景**：
     - **旧自选目录含无关文件 + 升级 + 卸载零误删 + 防倒装闭环（覆盖最早与最后一版边界）**：
       1. **`v0.11.0`（及含 `allowDowngrades: false` 的早期版本如 `v0.2.0`）**：以 `/S /D=<temp>\custom-dir\TokenScope` 装至末级名为 `TokenScope` 的自选目录，在目录内预放无关用户文件 `user-backup.txt` → 静默升级到 Go `v0.12.0` → 断言旧 `tokenscope.exe`/`uninstall.exe` 已清理、**`user-backup.txt` 内容字节完好**、可见卸载项唯一 → 再次运行该旧包（`/S`）→ 断言主动拒绝倒装且已装 `v0.12.0` 版本与可执行文件哈希不变 → 卸载 Go `v0.12.0` → 再次断言 **`user-backup.txt` 依然字节完好**、Go 安装目录与双卸载键清零且 `~/.tokenscope` 完好；
       2. **最早发布包 `v0.1.0`**：验证 `v0.1.0 → Go v0.12.0` 向前覆盖升级（含旧 `cache.db` 迁移、`tokenscope-tz = "UTC"` 且 TOML 无 `timezone` 直升迁入、旧自选目录无关文件升级与卸载后均完好），并在证据中如实记录 `v0.1.0` 安装器自身未开启 `allowDowngrades: false` 的历史边界；
     - **旧 WebView2 偏好无损直升（含 `tokenscope-tz` 优先级与 LevelDB 覆盖/删除语义）**：在 `v0.11.0` 预置非默认主题（`dark`）、自定义四桶颜色、`tokenscope-view-filters`（含 `rollupsMode = "detail_only"`、非默认 `agent`/`by`/`preset`）及 `tokenscope-tz`（分别测试「TOML 无 `timezone` + 旧键 `UTC`」与「TOML 已有 `timezone` + 旧键 `UTC`」两种优先级）→ 升级到 Go `v0.12.0` 并重签修订 7 → 逐项核验首屏总览数字与 `settings.toml` 完全继承（特别是 `detail_only` 未静默回退 `auto`，且 TOML 已有 `timezone` 未被旧键覆盖）。
3. 切换四个 GitHub Actions 工作流：`.github/actions/setup` 安装 Go `1.27.x` + Python `3.12` 并确保 Windows `gcc`（MSYS2/MinGW）在 `PATH` 中可供独立 `-race` 步使用（彻底移除 Rustup / Node / pnpm / Playwright）；`.github/actions/checks` 显式拆分 `CGO_ENABLED=0` 构建/单测与 `CGO_ENABLED=1` `-race` 竞态检查；保持必需检查名 `gate` 与 `native-ui` 不变；`install-test.yml` 与 `release.yml` 统一以 `$env:CGO_ENABLED="0"; $env:GOFLAGS="-tags=mygo_nowebview"; go tool mygo build -platform windows/amd64` 产出安装包、将安装包 SHA-256 与构建提交写入 `build-metadata.json` 并核验包内最终 `tokenscope.exe`（可启动、无 WebView2 符号串、忽略 `MYGO_AUTOMATION`），且在 `workflow_dispatch` 运行中复用同一 `install-build-<run_id>` 产物同时执行 `upgrade-test` 与 `upgrade-chain`（两份证据均落盘安装包 SHA-256 与构建提交）。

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
git commit -m "build(release): 实现旧 Tauri NSIS 安全升级钩子并切换纯 Go CI/Release 流水线" -m "确保 Go 新版使用独占目录并按清单清理旧目录杜绝卸载误删用户文件，如实界定 v0.1.0 与 v0.2.0-v0.11.0 防倒装边界，适配修订 7 与同产物升级链取证。"
```

---

### Phase 7：正式切流、清理旧栈与 `v0.12.0` 发布验收

#### Task 24: 核销契约、回收站清理 Rust/前端旧栈、登记 `v0.11.0` 基线并递增发布 `v0.12.0`

**Files:**
- Move: `crates/tokenscope-core/tests/fixtures/` → `testdata/fixtures/`
- Retain（永久保留）: `assets/app-icon.png`（`mygo.json` 图标来源）、`testdata/golden/`（Task 16 固化，无 Rust 依赖常驻 CI）
- Recycle（经 Windows 回收站清理，严禁永久删除）: `crates/`, `src-tauri/`, `frontend/`, `Cargo.toml`, `Cargo.lock`, `rustfmt.toml`
- Modify: [CLAUDE.md](https://github.com/ywltby/tokenscope/blob/7ba2024fcf3db6b89c2b379c25b9a1d270ec0425/CLAUDE.md), [DESIGN.md](https://github.com/ywltby/tokenscope/blob/7ba2024fcf3db6b89c2b379c25b9a1d270ec0425/DESIGN.md), [docs/plans/README.md](https://github.com/ywltby/tokenscope/blob/7ba2024fcf3db6b89c2b379c25b9a1d270ec0425/docs/plans/README.md), `scripts/build-inputs.json`
- Modify（发版递增）: `mygo.json`（`0.11.0 → 0.12.0`）, `release-change.json`, `scripts/fixtures/upgrade_baselines.json`（登记 `v0.11.0`）

**Step 1: Verify contract burn-down, relocate fixtures, and recycle legacy Rust + Web directories**

1. 删除 `frontend/` 与 `crates/` 前先确认两项硬前提：① Task 20/22 的 37 项 `REQUIRED_CONTRACTS` 核销台账 100% 闭环；② `testdata/golden/` 离线金标重放测试在不依赖任何 Rust 工具链下全绿；
2. 将核心合成夹具迁至 `testdata/fixtures/` 并确认全仓 `go test` 指向新路径；确认 `assets/app-icon.png` 完好保留；按 `CLAUDE.md` 规定经 Windows 回收站移除 `crates/`、`src-tauri/`、`frontend/`、`Cargo.toml`、`Cargo.lock`、`rustfmt.toml`。

**Step 2: Synchronize repository guidance and build inputs**

更新 [CLAUDE.md](https://github.com/ywltby/tokenscope/blob/7ba2024fcf3db6b89c2b379c25b9a1d270ec0425/CLAUDE.md)（纯 Go 1.27+ / MyGo Native UI / `sqlc` / `run_go_tests.py` / `GOFLAGS=-tags=mygo_nowebview` 规范）、[DESIGN.md](https://github.com/ywltby/tokenscope/blob/7ba2024fcf3db6b89c2b379c25b9a1d270ec0425/DESIGN.md)（原生玻璃实现说明）与 [docs/plans/README.md](https://github.com/ywltby/tokenscope/blob/7ba2024fcf3db6b89c2b379c25b9a1d270ec0425/docs/plans/README.md)，运行 `python -B scripts/build_inputs.py --update`。

**Step 3: Register `v0.11.0` baseline and bump version to `0.12.0`**

Run:
```powershell
git fetch origin main --tags
python -B scripts/upgrade_baselines.py add --tag v0.11.0
python -B scripts/bump_version.py --bump minor --summary "全栈迁移至纯 Go 1.27 + MyGo Native UI 与 sqlc 分层存储"
python -B scripts/bump_version.py --check --base-ref origin/main
```
Expected: `v0.11.0` 资产逐项下载核对哈希后入表；`bump_version.py` 通过修订 7 合规校验并输出 `release: true`，版本递增至 **`0.12.0`**，`upgrade_baselines.py select --current-version 0.12.0` 起点包含已发布的 `v0.11.0` 且总数 `≤ 7`。

**Step 4: Commit cleanly (including all deletions) and verify from a clean checkout**

Run:
```powershell
git add -A -- crates src-tauri frontend Cargo.toml Cargo.lock rustfmt.toml testdata CLAUDE.md DESIGN.md docs mygo.json release-change.json scripts
git status --short
git commit -m "refactor(arch): 完成全栈切换至纯 Go + MyGo Native UI 并准备 v0.12.0 发布" -m "迁出合成夹具并保留离线金标与 app-icon，经回收站清理并暂存移除 Rust 与前端旧栈，登记 v0.11.0 升级基线并递增版本至 0.12.0。"
# 从干净检出核对最终文件清单、正式打包与全套本地门禁（严禁依赖工作区残留文件）
git worktree add ../tokenscope-clean-verify HEAD
Push-Location ../tokenscope-clean-verify
git ls-files crates src-tauri frontend Cargo.toml Cargo.lock rustfmt.toml
$env:TOKENSCOPE_PRECOMMIT_MODE = "full"
python -B scripts/pre_commit_checks.py
Pop-Location
git worktree remove ../tokenscope-clean-verify
```
Expected: `git status --short` 无遗漏未暂存删除；干净检出中 `git ls-files crates src-tauri frontend Cargo.toml Cargo.lock rustfmt.toml` 输出为空；`pre_commit_checks.py`（full 模式，含 `sqlc diff`、`CGO_ENABLED=0` 构建/单测、`testdata/golden/` 离线金标重放、`CGO_ENABLED=1` `-race`）全绿。

**Step 5: Verify PR CI + same-artifact `upgrade-test` & `upgrade-chain` evidence, then release `v0.12.0`**

因 GitHub Actions 中 PR 事件默认检出临时合并提交（`refs/pull/<n>/merge`），而 `workflow_dispatch --ref feat/migrate-go-mygo` 检出的是分支头提交，单靠比对两个 run 的 `headSha` 不能证明单跳矩阵与连续升级链测的是同一安装包。合并前严格按以下取证流程执行：
1. 先将 `feat/migrate-go-mygo` 同步至最新 `origin/main` 且确认不再追加提交，推送后等待 PR 上 `gate` 与 `native-ui`（19 场景含 `privacy-revision6-consent` + 旧偏好隔离 + 真实 DPI 记录 + 原生缩放探查）全绿；
2. 显式经 `workflow_dispatch` 触发一次完整的 `install-test.yml`：
   ```powershell
   gh workflow run install-test.yml --ref feat/migrate-go-mygo
   ```
   该单次运行内由 `install-test` 产出唯一的 `install-build-<run_id>` 安装包，并由同一 run 内的 **`upgrade-test`（全矩阵 + 自选目录含无关文件升级/卸载 + `v0.1.0` 与 `v0.2.0`/`v0.11.0` 边界 + 旧偏好与 `tokenscope-tz` 直升）** 与 **`upgrade-chain`（`present` 与 `deleted` 双链）** 共同下载复用该唯一产物；
3. 下载两份证据（`upgrade-evidence-*` 与 `upgrade-chain-evidence-*`），**显式核对两组证据中记录的安装包 SHA-256 哈希与构建提交 SHA 完全一致**，确认 `upgrade-test` 与 `upgrade-chain` 双双通过且分支代码树与待合并 PR 完全一致后记录 run ID、安装包 SHA-256 与构建提交至 PR 验收证据；
4. 合入 `main` 触发 Release 后公开 **`v0.12.0`** 并完成三方资产 SHA-256 与 `build-metadata.json`（`pricing_index: "12"`）核验一致。

---

## 4. 风险矩阵与止损门禁

| 风险 | 严重度 | 止损/缓解措施 |
| --- | --- | --- |
| 50.4k 行核心逻辑（含精确十进制计价与 Windows 本地时区）移植出现口径漂移 | 极高 | Phase 4 固定 Rust `v0.11.0` 基准导出器 + 夹具根前缀映射，**先跑通 Rust 对 Rust 跨根零差异自检**再用其裁决 Go 实现（十进制字符串逐字符零容差），并固化 `testdata/golden/` 供删 Rust 后 CI 永久重放；Task 5/15 沿用 `jiff 0.2.37` 单值映射并专项验证香港区域 `China Standard Time` 仍映射 `Asia/Shanghai` 不漏算 CCS 日汇总 |
| `ncruces/go-sqlite3@v0.38.2` 在 `WAL + FULL` 下性能或内存超标，或只读内存快照漏写/漏注/遭虚拟表绕过 | 高 | Phase 0 Task 2 在真实物理连接读回 `WAL + synchronous=2 (FULL)` 下跑 10 万行与内存硬门禁；只读快照经 `readervfs` + `util/ioutil.NewSizeReaderAt` + 失败路径清理 + `PREPARE_NO_VTAB`，实证读回预置值 + `sqlite3.READONLY` + 禁用视图与同名虚拟表被拒 + 源目录零写入 |
| `plugins/automation` 在原版 `init()` 提前监听，或验收模式误读宿主 `%LOCALAPPDATA%` 旧偏好 | 高 | 坚持原版上游 `egoist/mygo@v0.11.1`（零 fork / 零补丁）：由 `cmd/native-acceptance` 驱动在 spawn 前强校验隔离根并限定 `MYGO_AUTOMATION` 位于隔离根内，同时 `cmd/tokenscope/main.go` 入口复验并在非法根/越界端点时即刻退出码 `2`（仅接受“人工脱离驱动同时带非法根与 `MYGO_AUTOMATION` 直启验收二进制会先建 `.sock`”的已知边界，正式发布包由 `mygo_noinspector` 剔除）；Task 6/22 强制验收构建仅从已校验隔离根派生旧偏好目录并做宿主/验收根双目录相反偏好及越界联接拒读测试 |
| 隐私说明失实或旧修订同意放行业务/旧偏好读取 | 高 | Task 17 同步更新 `docs/privacy.md` 与 `docs/terms.md` 移除 WebView2 失实描述、写清旧偏好一次性只读迁移范围与时机，并按 `bump_version.py` 门禁将共同同意修订号升至 `7`；Task 22/23 实测 `v0.11.0`（修订 6）升级用户重签前零业务读取、零旧偏好读取 |
| 旧 Tauri NSIS 升级后卸载误删用户自选目录文件、偏好复活/丢时区或误判旧包防降级能力 | 高 | Task 23 `build/installer.nsh` 强制新版使用可证明独占目录（绝不继承旧自选目录）且旧目录仅按白名单清理并用非递归 `RMDir` 保留无关文件；如实区分 `v0.1.0`（未设 `allowDowngrades: false`）与 `v0.2.0–v0.11.0` 的倒装拦截边界；Task 6 按 LevelDB `CURRENT`/`MANIFEST`/seqno/删除标记还原四键（含 `tokenscope-tz` 且 TOML 已有时区优先），无法取得一致视图时不写完成标记；在 GitHub-hosted Runner 同一次 `workflow_dispatch` 中复用同一构建产物验证 `upgrade-test` 与 `upgrade-chain` 并核对安装包 SHA-256 与构建提交 |
| `mygo/ui` 0.x 在 Windows 下出现字体/滚动/弹窗边缘缺陷或旧交互契约遗漏 | 高 | Phase 0 Task 3 从干净检出使用真实图标 `assets/app-icon.png` 跑正式打包门禁（`GOFLAGS=-tags=mygo_nowebview`）并实测可启动；规范规避 `#2713`/`#2634`/`#2123`；删前端前强制核销 `interaction-contracts.mjs` 全部 37 项行为契约并区分真实 OS DPI 观测与原生 `SetZoom` 探查 |
| `sqlc` 无界 `:many` 导致全时间查询内存暴涨，或 TOML 解析偏离原始十进制语义 | 中 | `sqlc` 锁定在 `go.mod` 并纳入 `go tool sqlc diff` 门禁；大表查询强制 `(ts_seconds, ts_nanos, id)` 键集游标 + `LIMIT` 单批上限并用同时间戳多批测试核验；外置 `pricing.toml` 走原始字节解析测试 19 位相邻小数不坍缩 |

---

## 5. 执行交接（Execution Handoff）

全部架构与发布边界已锁定（`v0.11.0` 基线 → 纯 Go Native UI + `sqlc` 分层存储 + 旧 Tauri NSIS 原地升级兼容 → 发版 `v0.12.0`），计划已落盘至 `docs/plans/active/2026-12-03-migrate-go-mygo.md`。准备开工时可选两种执行方式：

1. **Subagent-Driven（当前会话，推荐）**：配合 `superpowers:subagent-driven-development`，先基于 `origin/main`（`v0.11.0`）新建独立 worktree `feat/migrate-go-mygo`，按 Task 1 → Task 24 逐任务派发独立子代理实现并交叉复核。
2. **Parallel Session（独立新会话）**：在 `feat/migrate-go-mygo` worktree 开启新会话，配合 `superpowers:executing-plans` 按 Phase 0–7 分批执行并设阶段核查点。
