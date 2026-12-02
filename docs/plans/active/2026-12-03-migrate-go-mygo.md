# TokenScope 全栈迁移至纯 Go + MyGo Native UI 实施计划（`v0.11.0 → v0.12.0`）

> **执行指引：** REQUIRED SUB-SKILL: Use superpowers:executing-plans to implement this plan task-by-task.
>
> **状态：** 全部核心架构与发布边界已由用户拍板定稿，待选择执行方式后启动。**迁移基线锁定为已发布 `v0.11.0`（`origin/main` `566b266`），迁移完成后发版 `v0.12.0`**。正式实施须基于 `v0.11.0`（最新 `origin/main`）创建独立 worktree 与分支（如 `feat/migrate-go-mygo`），不与 `fix/test-temp-cleanup` 混用。

**Goal:** 基于已发布的 `v0.11.0` 基线，将 TokenScope 的全部 Rust 核心库（50.4k 行，含全链路十进制精确计费 `decimal.rs` 与精简数据源口径）、Tauri 2 桌面壳（7.1k 行）与 Vue 3 前端及 Playwright 验收架（73.3k 行）一步到位迁移为**零 WebView2、零 Node/pnpm、零 CGO** 的纯 Go（`Go 1.27.3+`）原生桌面应用，采用 [egoist/mygo](https://github.com/egoist/mygo)（`v0.11.1`）GPU 原生 UI 与 **`sqlc` + `ncruces/go-sqlite3` 分层混用**数据层，**完整兼容从 `v0.1.0–v0.11.0` 旧 Tauri NSIS 安装包静默原地覆盖升级**，最终交付并发布 **`v0.12.0`**。

**Architecture:** 采用「双轨并行 + 精确十进制黄金差分对账 + 纯 Go 原生重建」架构。数据与业务层按 `source → model → aggregate → report` 严格分层：所有 `history.db` v6 固定表 CRUD 通过 `sqlc` 编译期生成强类型 Go 代码运行在 `ncruces/go-sqlite3`（`database/sql` 驱动）上，仅对连接级 `PRAGMA`、`VACUUM INTO` 备份、v1→v6 结构迁移、外部变体只读库探测（`cache.db` / `cc-switch.db`）与 Antigravity 内存只读反序列化直调底层驱动 API。费用全链路延续 `v0.11.0` 的零 `f64` 精确十进制（`Decimal` + `math/big.Rat`），使 Rust `v0.11.0` vs Go 黄金差分测试升级为**金额与计数逐字符精确相等（零浮点容差）**。界面层彻底移除 WebView2 与 JSON IPC，由 `internal/app` 在进程内通过类型级隐私门禁（修订 6）直接驱动 `internal/ui`（`mygo/ui` + `plugins/glass` + `ui/chart` + `mygo/i18n`），以 `ui.NewTester` 替代前端单测，以 `-tags acceptance` 嵌入 `plugins/automation` 替代 Playwright/CDP 全部 18 项原生验收场景，并通过 `build/installer.nsh` 保障从旧 Tauri NSIS 到 `v0.12.0` 的无残留原地升级。

**Tech Stack:** Go `1.27.3+`（本机 `1.27.4`，`CGO_ENABLED=0` + `-tags mygo_nowebview`）、`github.com/egoist/mygo@v0.11.1`（`mygo/ui`、`mygo/ui/chart`、`mygo/i18n`、`plugins/glass`、`plugins/automation`）、`github.com/sqlc-dev/sqlc`（经 `go.mod` `tool` 指令锁定版本，`go tool sqlc generate`）、`github.com/ncruces/go-sqlite3`（纯 Go 完整 SQLite C API 与 `database/sql` 驱动）、`golang.org/x/sys/windows`、`time/tzdata`、`github.com/BurntSushi/toml`、NSIS 3.13、Python（安装/升级/契约脚本）、GitHub Actions。

---

## 0. 已拍板架构决定、基线盘点与框架硬约束

### 0.1 全部四项核心决策（已拍板锁定）

| 编号 | 决策项 | 定稿结论 |
| --- | --- | --- |
| D1 | GUI 路线 | **一步到位纯 Go Native UI**：采用 `mygo/ui` + `plugins/glass` + `ui/chart` + `mygo/i18n` + `plugins/automation`，编译带 `-tags mygo_nowebview`，彻底移除 `frontend/`、`src-tauri/`、WebView2 Runtime 与 Node/pnpm/Playwright 依赖 |
| D2 | SQLite + `sqlc` | **采用「`sqlc` + 底层驱动分层混用」**：`history.db` v6 固定表 CRUD 由 `sqlc` 编译期生成强类型代码；连接级 `PRAGMA`、`VACUUM INTO`、v1→v6 结构迁移、外部变体只读库探测与 Antigravity 内存反序列化直调 `ncruces/go-sqlite3`（Phase 0 跑 10 万行性能与内存门禁） |
| D3 | 旧 Tauri NSIS 原地升级 | **必须完整兼容**：通过 `mygo.json`（`name: "tokenscope"` + `windows.displayName: "TokenScope"`）与 `build/installer.nsh` 实现禁止降级、静默清理旧 Tauri 目录/卸载键（`Uninstall\TokenScope`）与自启键迁移（`Run\TokenScope`），维持 `v0.1.0–v0.11.0` 全部单跳覆盖升级矩阵与双链全绿 |
| D4 | 迁移基线与发行版本 | **基于 `v0.11.0`（`origin/main` `566b266`）拉独立 worktree `feat/migrate-go-mygo` 迁移，完成后登记 `v0.11.0` 基线并发版 `v0.12.0`**（不改六项持久格式指纹，不超出 `MAX_ORIGINS = 7`，保持共同同意修订号 `6` 不变） |

### 0.2 `sqlc` + `ncruces/go-sqlite3` 分层混用边界

| SQLite 访问场景 | 实现方式 | 理由与约束 |
| --- | --- | --- |
| `history.db` v6 全部 8 张固定表 CRUD（`history_meta`、`source_files`、`usage_events`、`event_aliases`、`event_origins`、`event_file_observations`、`ccs_daily_usage`、`import_runs`） | **`sqlc` 生成**（`internal/core/history/sqlcgen`） | 字段多（`usage_events` 17+ 列），编译期杜绝 `Scan` 错位与类型漂移；`Queries.WithTx(tx)` 原生支持 `BEGIN IMMEDIATE` 写事务与 `BEGIN DEFERRED` 冻结只读事务 |
| 连接级 `PRAGMA`（`journal_mode=WAL`、`busy_timeout`、`foreign_keys=ON`、`query_only=ON`、`user_version`） | **`ncruces/go-sqlite3/driver` 连接钩子** | `database/sql` 连接池内每条物理连接独立持有 PRAGMA，必须经驱动新建连接回调统一注入 |
| `VACUUM INTO`（升级前备份与纠错备份） | **手写封装**（`db.ExecContext` 内联转义路径） | SQLite 语法不支持路径占位符且 `sqlc` 不建模行政命令 |
| `history.db` 跨版本结构迁移（v1→v2→…→v6） | **手写迁移事务**（`internal/core/history/migrate.go`） | 依赖运行时 `PRAGMA table_info` 探测、条件 `ALTER TABLE` 与旧表重建；`sqlc` 只消费权威 v6 `schema.sql` |
| 外部历史变体库只读探测（`cache.db` v3–v12、`cc-switch.db`） | **手写 `database/sql` 参数化查询** | 启动前需按 `PRAGMA table_info` 动态兼容缺失列（动态拼 `NULL AS ...`），`sqlc` 不支持动态拼列 |
| Antigravity CLI 只读内存快照（`conversation_summaries.db`、`conversations/*.db`） | **直调底层 `*sqlite3.Conn`** | 必须调用 `Config(DBCONFIG_TRUSTED_SCHEMA, false)`、`Config(DBCONFIG_ENABLE_VIEW, false)` 与 `Deserialize("main", image, DESERIALIZE_READONLY)`，零连接池、用完即关 |

> `sqlc` 不支持动态 `WHERE` 拼装，因此 `history.db` 的筛选读取延续 Rust 现有架构：由 `sqlc` 按固定索引条件（含 `sqlc.narg` 可选参数）批量流式读库，在 Go 内存侧做精确过滤与聚合；CI 与提交钩子强制跑 `go tool sqlc diff` 防生成漂移。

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

1. **禁止使用 `mygo/plugins/sqlite`**：其禁止 `BEGIN`/`VACUUM INTO` 且无 `sqlite3_deserialize`；统一采用 0.2 节的 `sqlc` + `ncruces/go-sqlite3` 方案。
2. **Tauri NSIS → MyGo NSIS 原地升级四重分叉**：MyGo 默认安装路径 `%LOCALAPPDATA%\Programs\<Name>`、卸载键 `HKCU\...\Uninstall\<identifier>`、自启键 `Run\<identifier>`（附 `--mygo-opened-at-login`）、且无内置降级检查；必须在 `mygo.json` 配 `name: "tokenscope"` + `windows.displayName: "TokenScope"`，并通过 `build/installer.nsh` 的 `customInit` / `customInstall` 拦截降级并清理旧 Tauri 目录、卸载键与自启键（严禁触碰 `~/.tokenscope`）。
3. **MyGo 0.x Windows Native UI 已知边界与规避规范**：
   - `#2713`（Windows DirectWrite 缩放变换步进）→ 所有正文与数字均使用明确字号布局，不对文字容器施加动画缩放 transform；
   - `#2511`（Windows 双指触控板滚动偏快）→ Phase 0 实测 `ui.Scroll` / `ui.Table` 步幅并按需平滑；
   - `#2634`（同锚点双 `ui.Popover` panic）→ 强制单锚点最多一个 `ui.Popover`，hover/focus/click 固定浮层统一走单一状态机容器；
   - `#2123`（Windows `NewTray` 异步失败不返错）→ 增加托盘创建后状态复核并接入 `startup_diagnostics`；
   - `#2297`（Windows 原生 DWM vibrancy 模糊偏弱）→ 玻璃卡片与导航模糊统一用 `github.com/egoist/mygo/plugins/glass`（`glass.Blur` / `glass.Glass`）自定义 GPU 着色器，在 Windows 10 与 Windows 11 上一致呈现。
4. **单实例、自动化隔离与构建标签**：发布构建强制 `-tags mygo_nowebview,mygo_noinspector`（零 WebView、零自动化 socket）；验收构建使用 `-tags mygo_nowebview,acceptance`（设独立 identifier `io.github.ywltby.tokenscope.acceptance`，由验收驱动把 `TMP`/`TEMP` 隔离到受控根，避免 MyGo 单实例 `.sock`/`.lock` 落在宿主临时目录）。
5. **时间、精确十进制与 Win32 文件安全**：内嵌 `import _ "time/tzdata"` 实现 `jiff compatible` DST 消歧；token 累计用 `CheckedAddU64` + `BigUint`；费用全链路用 `Decimal`（三层单调上限 + 原始文本直解析，零 `float64`）与 `math/big.Rat`；Antigravity SQLite 快照通过 `golang.org/x/sys/windows` 实现 `FILE_SHARE_READ` + `FILE_FLAG_OPEN_REPARSE_POINT` + `GetFileInformationByHandle`（`NumberOfLinks == 1`）。

---

## 1. 必须保持的核心不变量

1. **严格只读边界**：绝不向 `.claude`、`.codex`、`.cc-switch`、`.workbuddy`、`.workbuddy-ai`、`.gemini/antigravity-cli` 执行任何写入、移动或删除；Antigravity SQLite 永远经 Win32 独占共享读 + 内存 WAL 回放 + `sqlite3_deserialize` 读取。
2. **持久数据原地兼容与无损升级**：`~/.tokenscope/history.db`（v6，文本型四桶）、`settings.toml`（格式 v4）、`pricing.toml`、双快照 JSON、`pricing-index.json`（v12）、`window-state.json`、`view-cache.json`、`history.db.backup-v*` 命名以及 `v0.1.0–v0.11.0` 旧 Tauri NSIS 覆盖升级全链 100% 兼容；六项持久格式指纹逐字节一致。
3. **隐私门禁零副作用（修订 6，类型级隔离）**：未同意修订 6（[privacy.md](../../privacy.md) + [terms.md](../../terms.md)）前，零 `logs/` 目录创建、零数据库打开、零来源扫描、零设置/窗口状态落盘；所有业务视图与操作仅在 `privacy.Gate.RequireBusiness()` 返回非空句柄后可达；未同意关窗强制弹退出确认（忽略已记忆 `close_action`）。
4. **全链路精确十进制与零漂移口径**：遵循 `v0.11.0` [stats-semantics.md](../../stats-semantics.md)——JSON（`json.RawMessage`）与外置 `pricing.toml` 原始数字文本直入 `Decimal` 绝不经过 `float64`；三层单调上限（输入 `±308`/128 位、旧历史兼容 `-451`、中间 `±1024`/2049 位、输出 `±1000`/2001 位）确保非负费用顺序无关与分组无关；日汇总用 `math/big.Rat` 精确线性可行性求解（零容差）；CCS 旧 `f64` 截断金额重导按 `Unchanged` 静默原位补齐且**严禁改动 `import_run_id` 与 `revision`**；256 MiB 保留预算覆盖全部 `Decimal` 系数与首次翻页按需费用。
5. **模型身份、去重与未知口径**：未收录模型与 Antigravity `unknown` 永远未知（不按 0 吞掉）；三来源独立候选按精确 `Decimal` 取最高费用；`model_stats_key` 严禁传入计价、请求身份或 CCS 覆盖判定；来源删文件/停用不删历史（仅 Antigravity 稳定全零终值显式退选）。
6. **时间与冻结查询会话**：存储一律 UTC RFC3339；一次查询冻结一次 `as_of`、价格修订与只读 SQLite 事务；四组互斥时间参数按 `jiff compatible` 换算并截断晚于 `as_of` 的记录；时刻模式排除日汇总并提示；游标 v2 过期结构化返回 `query_expired`。
7. **视觉、精简数据源 UI、无障碍与双语一致**：完整复刻 `v0.11.0` [DESIGN.md](../../../DESIGN.md)——玻璃拟态（`plugins/glass`）、明暗双主题与 Windows 原生标题栏同步、WCAG AA 对比度（正文 ≥ 4.5:1、静止控件描边 ≥ 3:1）、画布缓慢柔光（`ReduceMotion` 静止）；主界面采用纯十进制字符串 half-up 四舍五入，悬浮详情原样去尾零展示精确十进制（总览卡首行标签「当前范围费用」/ `"Current scope"`，表格行「本行费用」/ `"Row cost"`）；设置页「数据源」为 `v0.11.0` 极简形态（「自动读取间隔」置顶 + 5 应用名与总开关 + 旧自定义配置按需弹窗「重置为默认」+ 复用后端 `SourceStatus.Diagnostics`）。
8. **验收密闭性与发布隔离**：`-tags acceptance` 在解析任何路径前强校验 `TOKENSCOPE_ACCEPTANCE_ROOT`（拒真实 7 目录、祖先/子目录、重解析点与硬链接 `nlink > 1`，非法即退出码 `2`）；发布构建强制带 `-tags mygo_nowebview,mygo_noinspector`。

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
├── testdata/fixtures/                      # 从 crates/tokenscope-core/tests/fixtures 迁入的合成夹具
├── cmd/
│   ├── tokenscope/                         # 唯一 GUI 主程序（main.go + acceptance_on/off.go）
│   ├── print-persistent-formats/           # 输出六项持久格式紧凑 JSON（pricing_index="12"）
│   ├── diff-harness/                       # 迁移期 Rust v0.11.0 vs Go 精确十进制黄金差分 CLI
│   └── native-acceptance/                  # 纯 Go 原生验收驱动（经 plugins/automation 驱动 18 场景）
├── internal/
│   ├── core/
│   │   ├── sqliteengine/                   # ncruces/go-sqlite3：连接 PRAGMA 钩子、VACUUM INTO、Deserialize RO
│   │   ├── bigint/ & decimal/ & model/     # BigUint、任意精度 Decimal + math/big.Rat、受检算术、UsageEvent
│   │   ├── timeutil/ & fsutil/ & acceptance/ & logging/
│   │   ├── settings/ & persistentformat/   # settings.toml v4 事务锁（含可选主题/配色）+ 修订 6 同意校验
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
2. 创建 `mygo.json`（迁移期版本号先保持基线 `"0.11.0"`，Task 24 发版前统一由 `bump_version.py` 递增至 `"0.12.0"`）：
   ```json
   {
     "name": "tokenscope",
     "identifier": "io.github.ywltby.tokenscope",
     "version": "0.11.0",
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

#### Task 2: `ncruces/go-sqlite3` + `sqlc` 分层能力与 10 万行性能 PoC 门禁

**Files:**
- Create: `internal/core/sqliteengine/engine.go`
- Create: `internal/core/history/sql/{schema,queries}.sql`（最小探针表，Task 7 补全 v6 全表）
- Generated: `internal/core/history/sqlcgen/*.go`
- Test: `internal/core/sqliteengine/engine_test.go`
- Ref: [sqlite_snapshot.rs](../../../crates/tokenscope-core/src/source/antigravity_cli/sqlite_snapshot.rs)

**Step 1: Write the failing test**

验证 5 项硬需求：① `ncruces/go-sqlite3/driver` 连接钩子为连接池内每条连接注入 `WAL` / `busy_timeout` / `foreign_keys=ON`；② `sqlcgen.New(ro).WithTx(snapTx)` 在 `BEGIN DEFERRED` 冻结只读事务下与并发写严格隔离；③ `VACUUM INTO` 热备份；④ 底层 `*sqlite3.Conn` 的 `Config(DBCONFIG_TRUSTED_SCHEMA/ENABLE_VIEW, false)` + `Deserialize("main", raw, DESERIALIZE_READONLY)`；⑤ 10 万行写入/聚合与 `runtime.MemStats` 基准：

```go
// internal/core/sqliteengine/engine_test.go
package sqliteengine_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/history/sqlcgen"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
)

func TestSQLiteEngineWithSqlcFrozenTxVacuumAndDeserialize(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "history.db")

	rw, err := sqliteengine.OpenReadWrite(dbPath, 5*time.Second)
	if err != nil {
		t.Fatalf("open rw: %v", err)
	}
	defer rw.Close()

	if _, err := rw.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS history_meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);`); err != nil {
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

	bak := filepath.Join(dir, "history.db.backup-v6")
	if err := sqliteengine.VacuumInto(ctx, rw, bak); err != nil {
		t.Fatalf("vacuum into: %v", err)
	}
	raw, err := os.ReadFile(bak)
	if err != nil {
		t.Fatalf("read backup: %v", err)
	}
	mem, err := sqliteengine.OpenDeserializedReadOnly(raw)
	if err != nil {
		t.Fatalf("deserialize ro: %v", err)
	}
	defer mem.Close()
	if err := mem.Exec(`INSERT INTO history_meta VALUES ('x', 'y')`); err == nil {
		t.Fatalf("deserialized readonly db allowed write")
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

引入 `github.com/ncruces/go-sqlite3`（含 `driver` 与 `embed`），编写最小 `schema.sql` / `queries.sql` 并生成 `sqlcgen`，实现 `internal/core/sqliteengine/engine.go` 与 `BenchmarkHistory100kRows`（写连接 `SetMaxOpenConns(1)` + 连接钩子注 PRAGMA，只读连接 `mode=ro` + `PRAGMA query_only=ON`，`BeginFrozenReadTx` 立刻查 `sqlite_master` 锁定 WAL 快照）。

**Step 4: Run test and benchmark gate**

Run:
```powershell
$env:CGO_ENABLED = "0"
go tool sqlc generate
go test -race -v ./internal/core/sqliteengine
go test -bench=BenchmarkHistory100kRows -benchmem ./internal/core/sqliteengine
```
Expected: PASS，10 万行扫描 `< 500ms` 且单连接内存受控。若实测未达标，立即以同一测试对比 `modernc.org/sqlite` 或 `mattn/go-sqlite3`（`CGO_ENABLED=1`）后再进 Task 3。

**Step 5: Commit**

```powershell
git add go.mod go.sum internal/core/sqliteengine/ internal/core/history/sql/ internal/core/history/sqlcgen/
git commit -m "feat(storage): 验证 ncruces/go-sqlite3 与 sqlc 分层能力与性能门禁" -m "验证 CGO_ENABLED=0 下连接池 PRAGMA 钩子、sqlc 冻结只读事务、VACUUM INTO、安全内存反序列化与 10 万行性能基线。"
```

---

#### Task 3: MyGo Native UI + `plugins/glass` + `plugins/automation` Windows 渲染 PoC 门禁

**Files:**
- Create: `internal/ui/theme/tokens.go`
- Create: `cmd/tokenscope/main.go`（最小 Native UI 窗口 + 玻璃卡片 + 中文排版 + 暗黑标题栏 PoC）
- Create: `cmd/tokenscope/automation_on.go`（`//go:build acceptance` 引入 `_ "github.com/egoist/mygo/plugins/automation"`）
- Test: `internal/ui/theme/tokens_test.go`
- Ref: [DESIGN.md](../../../DESIGN.md)

**Step 1: Write the failing test**

用 `ui.NewTester` 验证浅/深双主题 Token 全部满足 WCAG AA（正文 ≥ 4.5:1、静止控件描边 ≥ 3.0:1），并验证中文标题与带 `Key` 的按钮在无头渲染的无障碍树中可见：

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
go test ./internal/ui/theme -v
```
Expected: FAIL with package not found

**Step 3: Write minimal implementation**

实现 `internal/ui/theme/tokens.go`（1:1 录入 [DESIGN.md](../../../DESIGN.md) §2 语义色与控件材质，不使用 transform 文字缩放避开 `#2713`）与最小 `cmd/tokenscope/main.go`，实测 Windows 下 Direct3D 11 + `plugins/glass`（`glass.Blur`）+ 中文排版 + 150%/200% DPI + `MYGO_AUTOMATION` Unix socket `windows`/`tree`/`capture`/`idle` 通道。

**Step 4: Run test and dual-tag build gate**

Run:
```powershell
$env:CGO_ENABLED = "0"
go test -race -v ./internal/ui/theme
go build -tags "mygo_nowebview,mygo_noinspector" -o build/poc/tokenscope.exe ./cmd/tokenscope
go build -tags "mygo_nowebview,acceptance" -o build/poc/tokenscope-acceptance.exe ./cmd/tokenscope
```
Expected: PASS，双标签产物零警告编译且自动化 socket 实测返回有效 PNG 与无障碍树。

**Step 5: Commit**

```powershell
git add internal/ui/theme/ cmd/tokenscope/
git commit -m "feat(ui): 建立 DESIGN.md 原生主题 Token 并通过 MyGo Native UI 渲染门禁" -m "验证 CGO_ENABLED=0 + mygo_nowebview 下 Direct3D 11、plugins/glass、中文排版、ui.NewTester 与 plugins/automation 通道。"
```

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

#### Task 5: 时区（`time/tzdata`）、`jiff compatible` DST 消歧与四组互斥时间范围

**Files:**
- Create: `internal/core/timeutil/timeutil.go`
- Test: `internal/core/timeutil/timeutil_test.go`
- Ref: `crates/tokenscope-core/src/aggregate.rs`, `crates/tokenscope-core/tests/query_time_range.rs`

**Step 1: Write the failing test**

验证 `America/New_York` 春季缺口（`2026-03-08 02:30` → `03:30-04:00`）与秋季重叠（`2026-11-01 01:30` → 首次 `01:30-04:00`）、四组互斥时间参数、整日对齐归入自然日与 `as_of` 截断。

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/core/timeutil -v
```
Expected: FAIL with package not found

**Step 3: Write minimal implementation**

内嵌 `import _ "time/tzdata"`，实现 `LoadLocation`、`ResolveLocalCompatible` 与 `ResolveQueryRange`。

**Step 4: Run test to verify it passes**

Run:
```powershell
go test -race ./internal/core/timeutil -v
```
Expected: PASS

**Step 5: Commit**

```powershell
git add internal/core/timeutil/
git commit -m "feat(core): 实现内嵌 tzdata、compatible DST 消歧与时间范围解析" -m "内嵌 IANA 时区库，精确还原 jiff compatible 本地时间消歧与四组互斥时间边界规则。"
```

---

#### Task 6: 原子文件、验收隔离根预检、滚动日志与 `settings.toml` v4 事务锁（修订 6）

**Files:**
- Create: `internal/core/fsutil/{fsutil,fsutil_windows}.go`
- Create: `internal/core/acceptance/{acceptance,trace}.go`
- Create: `internal/core/logging/logging.go`
- Create: `internal/core/settings/settings.go`
- Test: `internal/core/acceptance/acceptance_test.go`, `internal/core/settings/settings_test.go`, `internal/core/logging/logging_test.go`
- Ref: `crates/tokenscope-core/src/{fsutil,acceptance,acceptance_trace,logging,settings}.rs`, `crates/tokenscope-core/tests/settings_transactions.rs`

**Step 1: Write the failing test**

验证：① 验收隔离根预检拒绝 7 个真实目录（含祖先、子目录、Windows 联接与硬链接 `nlink > 1`）；② `settings.Update` 并发读改写不丢字段（对齐 `v0.11.0` 并发字段合并修复 `6d5db75`）、`SETTINGS_FORMAT_REVISION = 4`、**`PRIVACY_POLICY_REVISION = 6`**（修订 1–5 均触发 `StaleRevision`）、`ResetSourceToDefault(agent)` 仅重置目标应用目录配置并保留当前 `enabled`；③ 日志目录只读时降级 `stderr` 不阻断启动。

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/core/fsutil ./internal/core/acceptance ./internal/core/logging ./internal/core/settings -v
```
Expected: FAIL with package not found

**Step 3: Write minimal implementation**

实现 `fsutil`（原子写 + Win32 重解析点/链接数）、`acceptance`、`logging` 与 `settings`（使用 `github.com/BurntSushi/toml`，增加向后兼容的可选 `theme` 与 `token_colors` 字段替代原前端 `localStorage`，同意前零读取）。

**Step 4: Run test to verify it passes**

Run:
```powershell
go test -race ./internal/core/fsutil ./internal/core/acceptance ./internal/core/logging ./internal/core/settings -v
```
Expected: PASS

**Step 5: Commit**

```powershell
git add internal/core/fsutil/ internal/core/acceptance/ internal/core/logging/ internal/core/settings/ go.mod go.sum
git commit -m "feat(core): 实现原子写、验收隔离根预检、滚动日志与 settings v4（修订 6）" -m "对齐 v0.11.0 共同同意修订 6、并发字段合并与来源重置默认事务，补充可选主题与四桶颜色持久化。"
```

---

#### Task 7: `sqlc` 全量 `history.db`（v1→v6）、CCS 旧精度静默补齐、旧 `cache.db` 迁移与格式指纹工具

**Files:**
- Modify: `internal/core/history/sql/{schema,queries}.sql`（补全 v6 全 8 张表 DDL 与静态 CRUD 查询）
- Generated: `internal/core/history/sqlcgen/*.go`
- Create: `internal/core/history/{history,migrate,correction}.go`
- Create: `internal/core/cache/legacy.go`
- Create: `cmd/print-persistent-formats/main.go`
- Modify: `internal/core/persistentformat/format.go`（直接引用真实常量）
- Test: `internal/core/history/{history,migrate}_test.go`, `internal/core/cache/legacy_test.go`
- Ref: `crates/tokenscope-core/src/{history,cache,retry}.rs`, [inspect_history.py](../../../scripts/inspect_history.py)

**Step 1: Write the failing test**

覆盖全部历史库红线：① `scripts/make_legacy_cache.py` 产出的 v10 `cache.db` 只读一次性迁移并经 [inspect_history.py](../../../scripts/inspect_history.py) `--verify-manifest` 通过；② v1/v2/v5 旧库升级至 v6 并生成 `history.db.backup-v<old>`，同版本重开不建新备份；③ 未知未来版本 `user_version = 99` 拒开且保留原文件；④ Antigravity 全零退选 + 删除最大 `id` 后 `max_event_id` 高水位永不重分配 `row_id`；⑤ `VACUUM INTO` 纠错备份先成再合并；⑥ **`v0.11.0` CCS 旧 `f64` 精度静默补齐不变量**：旧库 `source_cost_usd = "12144.004567890124"`（`import_run_id = run_1`）重导精确值 `"12144.004567890123456789"` 时，预览判 `Unchanged`（不报冲突）、提交仅原位更新金额并**保持 `import_run_id = run_1` 与 `revision` 不变**、不吞两批间新增原生请求、再次重导幂等。

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/core/cache ./internal/core/history ./cmd/print-persistent-formats -v
```
Expected: FAIL

**Step 3: Write minimal implementation**

补全 `schema.sql` 与 `queries.sql` 并执行 `go tool sqlc generate`；在 `history.go`、`migrate.go`、`correction.go` 中经 `sqlcgen.New(db).WithTx(tx)` 实现全套历史库读写、`Option<Decimal>` 精确金额读写、旧 `f64` 截断补齐判定、高水位分配与冻结只读事务；在 `cache/legacy.go` 用动态列探测只读查询实现旧 `cache.db` 一次性迁移；在 `cmd/print-persistent-formats` 输出与 `v0.11.0` 逐字节一致的六项指纹 JSON。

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
git commit -m "feat(history): 基于 sqlc 实现统一历史库 v1-v6、旧精度补齐与格式指纹工具" -m "将 history.db v6 全部固定表 CRUD 交由 sqlc 生成，完整移植 v1-v6 迁移、纠错备份、CCS 旧 f64 静默补齐与高水位行标识。"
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

#### Task 11: Antigravity CLI 适配器（Win32 只读共享锁 + 内存 WAL 回放 + 底层反序列化）

**Files:**
- Create: `internal/core/source/antigravity/{adapter,sqlite_snapshot,sqlite_snapshot_windows,sqlite_snapshot_other,workspace,native_models}.go`
- Test: `internal/core/source/antigravity/{adapter,sqlite_snapshot}_test.go`
- Ref: [sqlite_snapshot.rs](../../../crates/tokenscope-core/src/source/antigravity_cli/sqlite_snapshot.rs), `crates/tokenscope-core/src/source/antigravity_cli.rs`

**Step 1: Write the failing test**

覆盖仅发现 `transcript.jsonl`、`</USER_REQUEST>` 后 `<USER_SETTINGS_CHANGE>` 窄匹配、写者留 `-wal` 无 `-shm` 时 Win32 `FILE_SHARE_READ` 零写入读最新工作区、活跃写者/硬链接 `nlink > 1`/损坏 WAL 帧立即返 `Unusable`、全零终值显式退选及候选步骤会话库补模型。

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/core/source/antigravity -v
```
Expected: FAIL

**Step 3: Write minimal implementation**

经 `golang.org/x/sys/windows` 实现 `FILE_SHARE_READ` + `FILE_FLAG_OPEN_REPARSE_POINT` + `GetFileInformationByHandle` 与 `[50ms, 150ms]` 共享冲突探测退避；纯内存实现 WAL 三分类回放与双重 64 MiB 上限，直调 `sqliteengine.OpenDeserializedReadOnly` 查询受限列。

**Step 4: Run test to verify it passes**

Run:
```powershell
go test -race ./internal/core/source/antigravity -v
```
Expected: PASS

**Step 5: Commit**

```powershell
git add internal/core/source/antigravity/
git commit -m "feat(source): 移植 Antigravity CLI 适配器与 Win32 受保护内存快照" -m "复刻 transcript 内容指纹、全零终值退选、FILE_SHARE_READ 写保护、WAL 回放与内存只读反序列化查询。"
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

覆盖：① 聚合 `Decimal` 中间护栏累加 + 落定前统一 `ValidateOutputBounds()`（保证任意排序与维度分组结果逐位一致）；② `query_begin` 128 位命名空间、冻结只读事务与游标 v2 `query_expired`；③ **256 MiB 保留预算全覆盖**（`Pricing`、`RollupSelection`、`RollupDrillIndex` 与首次翻页按需生成的 `DrillRollupRow.cost` 原子追记，小预算注入超限显式报错且释放后归零）；④ 统一后端 `SourceStatus.Diagnostics`（含文件级联接冲突、旧显式缺失目录、`CODEX_HOME` 成对不误报与代表路径告警标题，对齐 `v0.11.0` `4ad4f6a`）。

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

### Phase 4：Rust `v0.11.0` vs Go 精确十进制黄金差分对账门禁

#### Task 16: 全量 88 套核心集成测试移植与零容差黄金差分对账

**Files:**
- Create: `cmd/diff-harness/main.go`
- Create: `internal/core/integration_test/`（按领域移植 `v0.11.0` 全部 88 个核心集成测试）
- Test: `internal/core/integration_test/golden_differential_test.go`
- Ref: `crates/tokenscope-core/tests/{golden_reconciliation,review_regressions,query_memory_budget}.rs`

**Step 1: Write the failing test**

编写双引擎差分测试：对同一批覆盖五应用、多根重叠/联接冲突、CCS 导入与旧 `f64` 重导补齐、三来源 19 位长小数/分段/峰谷/分档价格、跨日 DST 与旧库 v1→v6 迁移的合成工作区，分别执行 `v0.11.0` Rust 引擎与新 Go 引擎，断言输出的 `SummaryReport`、`EventsPage`、`PricingView`、`SourceStatus` 与 `history.db` 事实**逐字段、逐字符 100% 精确相等（十进制金额字符串零容差！）**。

**Step 2: Run test to expose any diff**

Run:
```powershell
go test ./internal/core/integration_test -run TestGoldenDifferential -v
```
Expected: 捕获所有序列化、排序、诊断键或边界差异（初期 FAIL）。

**Step 3: Eliminate every discrepancy and finish 88-suite port**

逐项修齐双引擎差异，补全全部 88 套核心回归用例。

**Step 4: Run full core verification gate**

Run:
```powershell
go tool sqlc diff
go test -race ./internal/core/...
go test -tags acceptance -race ./internal/core/...
```
Expected: `sqlc` 零漂移、全部核心单测/集成测试/黄金差分测试 **0 失败、0 偏差**；隔离真实规模压测热查询与内存达标。

**Step 5: Commit**

```powershell
git add cmd/diff-harness/ internal/core/integration_test/
git commit -m "test(core): 完成 88 套核心回归移植与 v0.11.0 零容差黄金差分对账" -m "验证 Rust v0.11.0 与 Go 核心引擎在五应用采集、历史迁移、精确十进制计价与查询分页上逐字符零偏差。"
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

验证：① `privacy.Gate`（`PRIVACY_POLICY_REVISION = 6`）未同意或仅有修订 1–5 旧同意前 `RequireBusiness()` 拒绝且零磁盘 IO；损坏 `settings.toml` 进 `BlockedError` 且原文件字节不变；并发双击 `Accept()` 只初始化一次业务运行时；② `format.Money` 纯十进制字符串四场景（`"summary"`/`"request"` half-up 四舍五入修正 `"1.005"` → `"$1.01"`，`"exact"`/`"unit"` 零舍入去尾零 `"12144"` → `"$12144"`、`"12144.5"` → `"$12144.5"`、`"45232.998"` → `"$45232.998"`、19 位长小数完整保留、极小非零清晰科学记数法、零值 `"$0.00"`）与双语 token 刻度；③ `controller` 维护汇总页/设置页 KeepAlive 状态、隐藏期合并刷新、翻页保护与设置并发保存合并。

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

覆盖：① `windowstate.RestorableOnAnyMonitor`（屏外拒恢与 `1e300` 防溢出）；② `autostart` 兼容读取并无缝迁移旧 Tauri `HKCU\...\Run\TokenScope` 注册表项，`-tags acceptance` 走 `autostart-state.json` shim 不碰真实注册表；③ `-tags acceptance` 缺失/非法 `TOKENSCOPE_ACCEPTANCE_ROOT` 直接拒启；④ 关窗三态单飞协调（未同意强制走隐私退出确认）。

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/shell/... ./cmd/tokenscope -v
go test -tags acceptance ./internal/shell/... ./cmd/tokenscope -v
```
Expected: FAIL

**Step 3: Write minimal implementation**

完成 `cmd/tokenscope/main.go` 全量装配：验收根最早期校验（失败 `os.Exit(2)`）、单实例锁与 `OnSecondInstance` 唤起窗口、同意后单次幂等业务初始化（日志、环境快照、恢复窗口位置、托盘创建与双语动态重建 + `#2123` 诊断核查、自适应后台采集循环、价格自动同步、`mygo.Theme.SetSource` 同步 Windows 原生标题栏明暗、`mygo.Shell.OpenPath` 外部打开）。

**Step 4: Run test and build both release and acceptance binaries**

Run:
```powershell
$env:CGO_ENABLED = "0"
go test -race ./internal/shell/... ./cmd/tokenscope -v
go test -tags acceptance -race ./internal/shell/... ./cmd/tokenscope -v
go build -tags "mygo_nowebview,mygo_noinspector" -o build/dev/tokenscope.exe ./cmd/tokenscope
go build -tags "mygo_nowebview,acceptance" -o build/acceptance/tokenscope.exe ./cmd/tokenscope
```
Expected: PASS。

**Step 5: Commit**

```powershell
git add internal/shell/ cmd/tokenscope/
git commit -m "feat(shell): 完成纯 Go 桌面壳生命周期、托盘、单实例、自启迁移与验收入口" -m "打通修订 6 同意后业务初始化、关窗三态、窗口状态恢复、旧 Tauri 自启迁移与双模式编译标签。"
```

---

### Phase 6：纯 Go 原生验收驱动（18 场景）、旧 Tauri NSIS 原地升级与 CI/Release 切换

#### Task 22: 基于 `plugins/automation` 构建纯 Go 真窗口原生验收驱动（全量 18 场景 + DPI）

**Files:**
- Create: `internal/e2e/client.go`（Unix domain socket 客户端：`windows`/`tree`/`act`/`input`/`capture`/`idle`）
- Create: `internal/e2e/contrast.go`（PNG 截图像素 WCAG 对比度实测器）
- Create: `internal/e2e/scenarios_{ui,privacy,identity,pricing,ccs,single_instance}.go`
- Create: `cmd/native-acceptance/main.go`
- Modify: `scripts/record-acceptance-build.ps1`（改调 `go build -tags "mygo_nowebview,acceptance"` 并登记哈希与 HEAD）
- Test: `internal/e2e/{client,contrast}_test.go`
- Ref: [native-acceptance.mjs](../../../frontend/scripts/native-acceptance.mjs), `.github/workflows/ui-e2e.yml`

**Step 1: Write the failing test**

编写 `client_test.go`（模拟 Unix socket 验证超时、错误码与 `evidence.json` 落盘）与 `contrast_test.go`（合成 PNG 实测明暗主题 3:1 与 4.5:1 对比度）。

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/e2e -v
```
Expected: FAIL

**Step 3: Write minimal implementation**

实现 `cmd/native-acceptance`，完整覆盖 `v0.11.0` `.github/workflows/ui-e2e.yml` 的全部 **18 个原生场景 + DPI 1.5x/2.0x**（隔离根 + 独立 `MYGO_AUTOMATION` socket + 隔离 `TMP`/`TEMP` + 回收站清理 + 真实 `~/.tokenscope` 前后指纹比对）：
- `ui-refresh`、`ui-system`（含 1.5x/2.0x DPI、像素 WCAG 对比度、窗口恢复与重启）、`ui-collection-status`；
- `ui-source-paths`（对齐 `v0.11.0` 精简数据源：自动读取间隔置顶、默认零多余控件、旧自定义配置按需显示「重置为默认」→ 二次确认取消不落盘/确认落盘保留 `enabled` 且重启持久）；
- `ui-identity`、`ui-ccs-import`、`ui-pricing`（精确十进制字符串浮层公式断言）、`ui-cache-tiers`；
- **隐私 9 场景**：`privacy-preseeded`、`privacy-denied-business`（未同意态业务不可达 + 零业务文件/注册表变更）、`privacy-accept-order`、`privacy-variants-corrupt`、`privacy-variants-close`、`privacy-revision2-consent`、`privacy-revision3-consent`、`privacy-revision4-consent`、`privacy-revision5-consent`（旧修订 5 触发修订 6 重同意）；
- `ui-single-instance`（AC10：第二实例限时退出、第一窗口恢复前置、托盘归属按既有 PowerShell 脚本观测并交 `scripts/check_native_single_instance_evidence.py` 裁决）。

**Step 4: Run native acceptance suite**

Run:
```powershell
go test -race ./internal/e2e -v
./scripts/record-acceptance-build.ps1
go run ./cmd/native-acceptance --scenario all --out qa-artifacts/go-native-e2e
```
Expected: 全部 18 项场景与 DPI 轮通过，真实 `~/.tokenscope` 零改动。

**Step 5: Commit**

```powershell
git add internal/e2e/ cmd/native-acceptance/ scripts/record-acceptance-build.ps1
git commit -m "test(e2e): 基于 plugins/automation 实现纯 Go 18 场景原生验收套件" -m "以 Unix socket 协议与 PNG WCAG 对比度实测完整重建 v0.11.0 全部 18 项原生验收场景（含修订 5→6 重同意与精简数据源重置）。"
```

---

#### Task 23: 旧 Tauri NSIS 原地升级钩子（`build/installer.nsh`）、构建脚本与纯 Go CI/Release 全切换

**Files:**
- Create: `build/installer.nsh`
- Create: `scripts/run_go_tests.py`（复用 `scripts/windows_recycle_target.py` 实现独立 Temp 根与测试后送 Windows 回收站核对）
- Modify: [bump_version.py](../../../scripts/bump_version.py), `scripts/release_metadata.py`, [release_assets.py](../../../scripts/release_assets.py), [build_inputs.py](../../../scripts/build_inputs.py), [pre_commit_checks.py](../../../scripts/pre_commit_checks.py)
- Modify: [test_install.ps1](../../../scripts/test_install.ps1), [test_upgrade.ps1](../../../scripts/test_upgrade.ps1), `scripts/upgrade_test_helpers.ps1`
- Modify: `.github/actions/setup/action.yml`, `.github/actions/checks/action.yml`, `.github/workflows/{ci,ui-e2e,install-test,release}.yml`
- Test: `scripts/test_*.py`

**Step 1: Write the failing test**

先更新 Python 契约红测试：① `bump_version.py` 跨架构基线校验（历史 Rust ref 读 `crates/tokenscope-core/Cargo.toml`，新 Go ref 读唯一版本文件 `mygo.json`）；② `build_inputs.py` 基于 `go list -json` 校验内嵌文件与 `sqlc` 输入；③ `release_assets.py` 识别 `tokenscope-setup-<ver>-amd64.exe` 并调用 `go run ./cmd/print-persistent-formats`；④ `pre_commit_checks.py` 选中 `gofmt`、`go vet`、`go tool sqlc diff`、`go tool mygo i18n check`、`run_go_tests.py`；⑤ 静态与模拟验证 `build/installer.nsh` 的禁止降级、旧 Tauri 目录与 `Uninstall\TokenScope` 清理、以及旧 `Run\TokenScope` 迁移逻辑。

**Step 2: Run test to verify it fails**

Run:
```powershell
python -B -m unittest scripts/test_bump_version.py scripts/test_build_inputs.py scripts/test_release_assets.py scripts/test_pre_commit_checks.py
```
Expected: FAIL

**Step 3: Write minimal implementation**

1. 编写 `build/installer.nsh`（覆盖从 `v0.1.0–v0.11.0` 任意旧 Tauri NSIS 包静默 `/S` 或交互式原地升级到 `v0.12.0`）：
   - `!macro customInit`：同时读取 `HKCU\Software\Microsoft\Windows\CurrentVersion\Uninstall\io.github.ywltby.tokenscope` 与旧 Tauri 键 `HKCU\Software\Microsoft\Windows\CurrentVersion\Uninstall\TokenScope` 的 `DisplayVersion`，版本高于当前安装包时中止安装（严格实现 `allowDowngrades: false`）；
   - `!macro customInstall`：若存在旧 Tauri 键 `Uninstall\TokenScope`，读取旧 `InstallLocation`（默认 `%LOCALAPPDATA%\TokenScope`），温和关闭旧目录内运行中的 `tokenscope.exe`，删除旧 Tauri 程序文件、旧卸载器、`Uninstall\TokenScope` 注册键与旧重复快捷方式；若存在旧 `HKCU\...\Run\TokenScope` 且新键尚不存在，则迁移为新自启项并删除旧键；**全过程绝不触碰 `$PROFILE\.tokenscope`**；
   - `!macro customUnInstall`：保留 `~/.tokenscope` 全部历史与设置。
2. 适配全部 Python/PowerShell 脚本（`test_upgrade.ps1` / `upgrade_test_helpers.ps1` 验证升级后**仅存在唯一的 TokenScope 卸载项**、版本等于目标版、历史事实与 `settings.toml` 逐条保留、重启幂等，且 `v0.11.0 → v0.12.0` 免重复弹隐私同意窗）。
3. 切换四个 GitHub Actions 工作流：`.github/actions/setup` 仅安装 Go `1.27.x` + Python `3.12`（彻底移除 Rustup / Node / pnpm / Playwright）；保持必需检查名 `gate` 与 `native-ui` 不变；`install-test.yml` 与 `release.yml` 使用 `go tool mygo build -platform windows/amd64` 产出安装包并跑全套五场景安装 + `v0.1.0–v0.11.0` 单跳升级矩阵 + 双连续升级链。

**Step 4: Run script contract tests and local NSIS build**

Run:
```powershell
python -B scripts/build_inputs.py --update
python -B scripts/build_inputs.py --check
python -B -m unittest discover -s scripts -p "test_*.py"
$env:HTTP_PROXY = "http://127.0.0.1:7897"; $env:HTTPS_PROXY = "http://127.0.0.1:7897"
go tool mygo build -platform windows/amd64
```
Expected: 全部 Python 契约测试通过，并产出 `build/windows-amd64/tokenscope-setup-0.11.0-amd64.exe`。

**Step 5: Commit**

```powershell
git add build/installer.nsh scripts/ .github/
git commit -m "build(release): 实现旧 Tauri NSIS 原地升级钩子并切换纯 Go CI/Release 流水线" -m "编写 installer.nsh 处理禁止降级与旧 Tauri 目录/卸载项/自启键无缝清理，移除 Rust 与 Node CI 依赖并接入 sqlc/mygo 门禁。"
```

---

### Phase 7：正式切流、清理旧栈与 `v0.12.0` 发布验收

#### Task 24: 回收站清理 Rust/前端旧栈、登记 `v0.11.0` 基线并递增发布 `v0.12.0`

**Files:**
- Move: `crates/tokenscope-core/tests/fixtures/` → `testdata/fixtures/`
- Recycle（经 Windows 回收站清理，严禁永久删除）: `crates/`, `src-tauri/`, `frontend/`, `Cargo.toml`, `Cargo.lock`, `rustfmt.toml`
- Modify: [CLAUDE.md](../../../CLAUDE.md), [DESIGN.md](../../../DESIGN.md), [docs/plans/README.md](../README.md), `scripts/build-inputs.json`
- Modify（发版递增）: `mygo.json`（`0.11.0 → 0.12.0`）, `release-change.json`, `scripts/fixtures/upgrade_baselines.json`（登记 `v0.11.0`）

**Step 1: Relocate fixtures and recycle legacy Rust + Web directories**

将核心合成夹具迁至 `testdata/fixtures/` 并确认全仓 `go test` 指向新路径；按 `CLAUDE.md` 规定经 Windows 回收站移除 `crates/`、`src-tauri/`、`frontend/`、`Cargo.toml`、`Cargo.lock`、`rustfmt.toml`。

**Step 2: Synchronize repository guidance and build inputs**

更新 [CLAUDE.md](../../../CLAUDE.md)（纯 Go 1.27+ / MyGo Native UI / `sqlc` / `run_go_tests.py` 规范）、[DESIGN.md](../../../DESIGN.md)（原生玻璃实现说明）与 [docs/plans/README.md](../README.md)，运行 `python -B scripts/build_inputs.py --update`。

**Step 3: Register `v0.11.0` baseline and bump version to `0.12.0`**

Run:
```powershell
git fetch origin main --tags
python -B scripts/upgrade_baselines.py add --tag v0.11.0
python -B scripts/bump_version.py --bump minor --summary "全栈迁移至纯 Go 1.27 + MyGo Native UI 与 sqlc 分层存储"
python -B scripts/bump_version.py --check --base-ref origin/main
```
Expected: `v0.11.0` 资产逐项下载核对哈希后入表；`bump_version.py` 输出 `release: true`，版本递增至 **`0.12.0`**，`upgrade_baselines.py select --current-version 0.12.0` 起点包含 `v0.11.0` 且总数 `≤ 7`。

**Step 4: Run full local gate and verify PR CI + Release `v0.12.0`**

Run:
```powershell
$env:TOKENSCOPE_PRECOMMIT_MODE = "full"
python -B scripts/pre_commit_checks.py
```
Expected: 本地 full 模式全绿；PR 上 `gate`、`native-ui`（18 场景 + DPI）、`install-test`（五场景）、`upgrade-test`（含 `v0.1.0` 至 `v0.11.0` 全部 Rust/Tauri 历史包覆盖升级到 `0.12.0`）与 `upgrade-chain`（`present`/`deleted` 双链）全绿；合入 `main` 触发 Release 后公开 **`v0.12.0`** 并完成三方资产 SHA-256 与 `build-metadata.json`（`pricing_index: "12"`）核验一致。

**Step 5: Commit**

```powershell
git add testdata/ CLAUDE.md DESIGN.md docs/ mygo.json release-change.json scripts/
git commit -m "refactor(arch): 完成全栈切换至纯 Go + MyGo Native UI 并准备 v0.12.0 发布" -m "迁出合成夹具至 testdata，经回收站清理 Rust 与前端旧栈，登记 v0.11.0 升级基线并递增版本至 0.12.0。"
```

---

## 4. 风险矩阵与止损门禁

| 风险 | 严重度 | 止损/缓解措施 |
| --- | --- | --- |
| 50.4k 行核心逻辑（含精确十进制计价）移植出现口径漂移 | 极高 | Phase 4 双引擎黄金差分测试（Task 16）以**十进制字符串逐字符零容差**作为硬门禁，未清零禁止进入 UI 阶段 |
| `ncruces/go-sqlite3` 在大规模历史库上性能或单连接内存超标 | 高 | Task 2 设 10 万行与内存硬门禁；不达标即以同一套 `engine_test.go` 切测 `modernc.org/sqlite` 或 `mattn/go-sqlite3`（`CGO_ENABLED=1`） |
| `mygo/ui` 0.x 在 Windows 下出现字体/滚动/弹窗边缘缺陷 | 高 | Task 3 设 Windows 10/11 + 150%/200% DPI 渲染 PoC 门禁；规范规避 `#2713`/`#2634`/`#2123`，模糊走 `plugins/glass` 不依赖 DWM vibrancy |
| 旧 Tauri NSIS（`v0.1.0–v0.11.0`）原地升级到 `v0.12.0` 残留双份程序/卸载项/自启项 | 高 | Task 23 `build/installer.nsh` 清理旧 Tauri 目录、卸载键与自启键并禁降级，经 GitHub-hosted Runner `upgrade-test` 全矩阵与 `upgrade-chain` 双链实跑验证 |
| `sqlc` 生成代码或 TOML 价格解析偏离原始十进制语义 | 中 | `sqlc` 锁定在 `go.mod` 并纳入 `go tool sqlc diff` 门禁；外置 `pricing.toml` 走原始字节解析测试 19 位相邻小数不坍缩 |

---

## 5. 执行交接（Execution Handoff）

全部架构与发布边界已锁定（`v0.11.0` 基线 → 纯 Go Native UI + `sqlc` 分层存储 + 旧 Tauri NSIS 原地升级兼容 → 发版 `v0.12.0`），计划已落盘至 `docs/plans/active/2026-12-03-migrate-go-mygo.md`。准备开工时可选两种执行方式：

1. **Subagent-Driven（当前会话，推荐）**：配合 `superpowers:subagent-driven-development`，先基于 `origin/main`（`v0.11.0`）新建独立 worktree `feat/migrate-go-mygo`，按 Task 1 → Task 24 逐任务派发独立子代理实现并交叉复核。
2. **Parallel Session（独立新会话）**：在 `feat/migrate-go-mygo` worktree 开启新会话，配合 `superpowers:executing-plans` 按 Phase 0–7 分批执行并设阶段核查点。
