# TokenScope 全栈迁移至纯 Go + MyGo Native UI 实施计划

> **执行指引：** REQUIRED SUB-SKILL: Use superpowers:executing-plans to implement this plan task-by-task.
>
> **状态：** 架构路线已拍板（**一步到位纯 Go Native UI** + **`sqlc` 与 `ncruces/go-sqlite3` 分层混用**），尚待确认剩余 2 项边界（D3 旧包原地升级矩阵、D4 基线与工作树）后动工；未分配发行版本。正式实施须基于最新 `origin/main`（`v0.10.2`）创建独立 worktree 与分支（如 `feat/migrate-go-mygo`），不与 `fix/test-temp-cleanup` 混用。

**Goal:** 将 TokenScope 的全部 Rust 核心库（44.2k 行）、Tauri 2 桌面壳（6.4k 行）与 Vue 3 Web 前端（14.8k 行 + 19.9k 行测试 + 35.1k 行 Playwright 验收架）一步到位迁移为**零 WebView2、零 Node/pnpm、零 CGO** 的纯 Go（`Go 1.27.3+`）原生桌面应用，基于 [egoist/mygo](https://github.com/egoist/mygo)（`v0.11.1`）的 GPU 原生 UI（`mygo/ui` + `plugins/glass` + `ui/chart` + `plugins/automation`）与 `sqlc` + `ncruces/go-sqlite3` 数据层，在统计、计价、去重、只读边界与隐私门禁零漂移的前提下完成全栈替换与发布验收。

**Architecture:** 采用「双轨并行 + 黄金差分对账 + 纯 Go 原生重建」架构。数据与业务层按 `source → model → aggregate → report` 严格分层，所有 SQLite 业务 CRUD 通过 `sqlc` 编译期生成强类型 Go 代码运行在 `ncruces/go-sqlite3`（`database/sql` 驱动）上，仅对 `PRAGMA`、`VACUUM INTO`、跨版本结构迁移、外部变体只读库探测与 Antigravity 内存反序列化直调底层驱动 API。界面层彻底去除 WebView2 与 JSON IPC 序列化，由 `internal/app` 在进程内直接协调核心状态与隐私硬门禁（未同意前无法取得业务服务句柄），`internal/ui` 基于 `mygo/ui` + `plugins/glass` 复刻 [DESIGN.md](../../../DESIGN.md) 的苹果风玻璃拟态视觉与全部交互，通过 `ui.NewTester` 替代前端单测、通过 `-tags acceptance` 嵌入 `plugins/automation`（Unix socket 协议）替代 Playwright/CDP 原生验收。

**Tech Stack:** Go `1.27.3+`（本机 `1.27.4`，`CGO_ENABLED=0` + `-tags mygo_nowebview`）、`github.com/egoist/mygo@v0.11.1`（`mygo/ui`、`mygo/ui/chart`、`mygo/i18n`、`plugins/glass`、`plugins/automation`）、`github.com/sqlc-dev/sqlc`（经 `go.mod` `tool` 指令锁定版本，`go tool sqlc generate`）、`github.com/ncruces/go-sqlite3`（纯 Go 完整 SQLite C API 与 `database/sql` 驱动）、`golang.org/x/sys/windows`、`time/tzdata`、`github.com/BurntSushi/toml`、NSIS 3.13、Python（安装/升级/契约脚本）、GitHub Actions。

---

## 0. 架构拍板结论、SQLite/sqlc 边界与遗留确认项

### 0.1 已拍板架构决定

1. **D1 · GUI 路线：一步到位纯 Go Native UI（已确认）**
   - 彻底移除 `frontend/`（Vue 3 / Naive UI / ECharts / Vite / pnpm / Node.js / Playwright）、`src-tauri/` 与 WebView2 Runtime 依赖。
   - 桌面界面全部采用 `github.com/egoist/mygo/ui`（Windows Direct3D 11 渲染 + 无 GPU 软件光栅自动回退）+ `github.com/egoist/mygo/plugins/glass`（跨平台 GPU 模糊/玻璃材质）+ `github.com/egoist/mygo/ui/chart` + `github.com/egoist/mygo/i18n`。
   - 编译配置带 `mygo_nowebview` 标签：最终二进制**零 WebView2 链接、零外部浏览器运行时依赖、毫秒级启动、低常驻内存**；同时彻底消除 WebView2 CSP 注入、Origin 迁移与 39 个 JSON-RPC 序列化层。
2. **D2 · SQLite + `sqlc` 分层混用策略（已确认方案）**
   - `sqlc` 是编译期 SQL→Go 代码生成器（面向标准 `database/sql` `DBTX` 接口），不是 SQLite 驱动；底层驱动采用纯 Go 无 CGO 的 **`github.com/ncruces/go-sqlite3`**（同时提供标准 `database/sql` 驱动 `ncruces/go-sqlite3/driver` 与底层 `*sqlite3.Conn`），并设 Phase 0 10 万行读写与内存门禁（不达标则评估 `modernc.org/sqlite` 或 `mattn/go-sqlite3`）。
   - **明确 `sqlc` 适用与禁用边界**（杜绝硬套 `sqlc` 踩坑）：

   | SQLite 访问场景 | 实现方式 | 理由与约束 |
   | --- | --- | --- |
   | `history.db` 当前 v6 全部固定表 CRUD（`history_meta`、`source_files`、`usage_events`、`event_aliases`、`event_origins`、`event_file_observations`、`ccs_daily_usage`、`import_runs`） | **`sqlc` 生成**（`internal/core/history/sqlcgen`） | 表结构固定、字段多（`usage_events` 17+ 列），`sqlc` 在编译期消除列错位与类型漂移，且 `Queries.WithTx(tx)` 天然支持 `BEGIN IMMEDIATE` 写事务与 `BEGIN DEFERRED` 冻结只读事务 |
   | 连接级 `PRAGMA`（`journal_mode=WAL`、`busy_timeout`、`foreign_keys=ON`、`query_only=ON`、`user_version`） | **驱动连接钩子 / 手写初始化** | `database/sql` 存在连接池，单独 `db.Exec("PRAGMA ...")` 只作用于单条连接；必须经 `ncruces/go-sqlite3/driver` 连接回调统一作用于每条新建连接 |
   | `VACUUM INTO`（升级前备份与纠错备份） | **手写封装**（`db.ExecContext` 内联转义路径） | SQLite 语法不允许路径占位符且 `sqlc` 不建模行政命令 |
   | `history.db` 跨版本结构迁移（v1→v2→…→v6） | **手写迁移事务**（`internal/core/history/migrate.go`） | 依赖运行时 `PRAGMA table_info` 探测、条件 `ALTER TABLE` 与旧表搬迁；`sqlc` 只消费权威 v6 `schema.sql` |
   | 外部历史变体库只读探测（`cache.db` v3–v12、`cc-switch.db` 多版本） | **手写 `database/sql` 参数化查询** | 启动前需按 `PRAGMA table_info` 动态兼容缺失列（如动态补 `NULL AS ...`），`sqlc` 不支持动态拼列 |
   | Antigravity CLI 只读内存快照（`conversation_summaries.db`、`conversations/*.db`） | **直调底层 `*sqlite3.Conn`** | 必须调用 `Config(DBCONFIG_TRUSTED_SCHEMA, false)`、`Config(DBCONFIG_ENABLE_VIEW, false)` 与 `Deserialize("main", image, DESERIALIZE_READONLY)`，且仅 3 条极简只读 `SELECT`，零连接池、用完即关 |

   - **额外注意**：`sqlc` 不支持复杂动态 `WHERE` 组合，因此 `history.db` 的筛选查询采取「按固定索引条件由 `sqlc` 批量流式读取（如按时间范围/应用可选参数 `sqlc.narg`）+ Go 内存精确过滤/聚合」，与现有 Rust `history.rs` 分批读库架构完全一致；CI 与 pre-commit 校验 `go tool sqlc generate` 无未提交漂移。

### 0.2 现状资产对照（基线 `origin/main` `v0.10.2`）

| 现有组件 | 规模 | 迁移后归宿 |
| --- | --- | --- |
| `crates/tokenscope-core/src` | 44,200 行 | `internal/core/**`（纯 Go + `sqlc` + `ncruces/go-sqlite3`） |
| `crates/tokenscope-core/tests` | 47,514 行（86 文件） | `internal/core/**/*_test.go` + `internal/core/integration_test/` |
| [model_display_catalog.json](../../../crates/tokenscope-core/data/model_display_catalog.json) | 37,394 行 | `internal/core/catalog/` 经 `//go:embed` 嵌入 |
| `src-tauri/src` | 6,418 行 | `cmd/tokenscope/` + `internal/app/` + `internal/shell/` |
| `frontend/src`（源码 + 单测） | 14,807 + 19,926 行 | `internal/ui/**`（`mygo/ui` + `plugins/glass` + `ui/chart` + `ui.NewTester`） |
| `frontend/scripts`（Playwright/CDP） | 35,118 行 | `cmd/native-acceptance/` + `internal/e2e/`（`plugins/automation` Unix socket + 像素对比度检测） |
| `scripts/` & `.github/` | 18,872 行 | 保留并适配 Go / `sqlc` / MyGo NSIS（移除 Node/pnpm/Playwright 依赖） |

> **与未合并草稿的基线关系**：工作区未跟踪草稿 `docs/plans/active/2026-12-01-simplify-source-settings.md`（数据源设置精简 + 全链路十进制精确计费、`PRIVACY_POLICY_REVISION` 5→6）尚未合入 `main`。本计划以已发布 `origin/main`（`v0.10.2`，`HISTORY_SCHEMA_VERSION=6`、`PARSER_REVISION=3`、`IDENTITY_REVISION=1`、`SETTINGS_FORMAT_REVISION=4`、`PRIVACY_POLICY_REVISION=5`）为准；若该草稿先合入或决定直接采用其数据源极简 UI 与十进制精确计费，可在动工前合并进本计划基线。

### 0.3 `egoist/mygo` v0.11.1 纯 Go Native UI 专项硬约束

1. **禁止使用 `mygo/plugins/sqlite`**：原因见 0.1 节；统一采用 `sqlc` + `ncruces/go-sqlite3`。
2. **Tauri NSIS → MyGo NSIS 原地升级四重分叉**：MyGo 默认安装至 `%LOCALAPPDATA%\Programs\<Name>`、卸载键为 `HKCU\...\Uninstall\<identifier>`、自启键为 `Run\<identifier>`（附 `--mygo-opened-at-login`）、无内置禁止降级。须配 `name: "tokenscope"` + `windows.displayName: "TokenScope"` 并在 `build/installer.nsh` 中处理禁降级与旧 Tauri 痕迹清理（绝不碰 `~/.tokenscope`）。
3. **MyGo 0.x Windows Native UI 现存边界问题（源码与 Issue 实证）**：
   - `#2713`：Windows DirectWrite 对带缩放变换（transform scale）的文本按整像素步进渲染 → **规避**：界面文字字号直接使用明确布局字号，不对正文/数字容器做动画缩放变换；
   - `#2511`：Windows 双指触控板滚动偏快 → Phase 0 实测 `ui.Scroll` / `ui.Table` 滚轮步幅并在必要时包装平滑系数；
   - `#2634`：同一锚点挂载两个 `ui.Popover` 会 panic → **强制规范**：任意锚点最多只挂一个 `ui.Popover`（复杂说明浮层与点击固定统一走单一状态机容器，绝不并列双 Popover）；
   - `#2123`：Windows `NewTray` 异步添加失败不返错 → 增加托盘添加后状态诊断复核；
   - `#2297`：Windows 原生 `Vibrancy` 模糊弱于 macOS → **使用 `github.com/egoist/mygo/plugins/glass`（`glass.Blur` / `glass.Glass`）自定义 GPU 着色器模糊**，不依赖 Windows DWM 窗口级 vibrancy，在 Windows 10 与 Windows 11 上呈现一致的玻璃拟态。
4. **单实例与验收隔离**：MyGo 单实例锁落在 `os.TempDir()`，且前实例退出中第二实例会持续等待锁释放；`-tags acceptance` 需设独立 `identifier`（`io.github.ywltby.tokenscope.acceptance`）并由验收驱动隔离 `TMP`/`TEMP`；且 `plugins/automation` 仅在 `-tags acceptance`（且编译保留 inspector、`MYGO_AUTOMATION` 环境变量显式设置）时启用，发布构建强制带 `-tags mygo_noinspector,mygo_nowebview` 彻底剔除自动化监听与 WebView 代码。
5. **时间、受检算术与 Win32 文件保护**：嵌入 `import _ "time/tzdata"` 实现 `jiff compatible` DST 消歧；封装 `CheckedAddU64` 防 Go 静默回绕；Antigravity 快照用 `golang.org/x/sys/windows` 实现 `FILE_SHARE_READ` + `FILE_FLAG_OPEN_REPARSE_POINT` + `GetFileInformationByHandle`（`NumberOfLinks == 1`）。

### 0.4 动工前仅剩 2 项待确认边界

| 编号 | 决策项 | 默认计划方案 | 可选调整 |
| --- | --- | --- | --- |
| D3 | 旧 Tauri NSIS 原地升级兼容 | 通过 `build/installer.nsh` 清理旧 Tauri 目录/卸载键/自启键，保持 `v0.1.0–v0.10.2` 覆盖升级矩阵与双链全绿 | 若允许切断旧 Tauri NSIS 覆盖升级矩阵，仅保留 `~/.tokenscope` 数据无损兼容，可精简安装器钩子与旧包矩阵 |
| D4 | 迁移起点与工作树 | 基于最新 `origin/main`（`v0.10.2`）建独立 worktree `feat/migrate-go-mygo` | 若希望先合并或直接并入 `2026-12-01-simplify-source-settings.md`（精简数据源 UI + 全链路十进制计费），可直接以该设计作为纯 Go UI 与计价目标（减少一次重复画旧版多目录 UI） |

---

## 1. 必须保持的核心不变量

1. **严格只读边界**：绝不向 `.claude`、`.codex`、`.cc-switch`、`.workbuddy`、`.workbuddy-ai`、`.gemini/antigravity-cli` 执行任何写入、移动或删除；Antigravity SQLite 永远经 Win32 独占共享读 + 内存 WAL 回放 + `sqlite3_deserialize` 读取。
2. **持久数据原地兼容**：`~/.tokenscope/history.db`（`HISTORY_SCHEMA_VERSION = 6`，文本型四桶）、`settings.toml`（`SETTINGS_FORMAT_REVISION = 4`）、`pricing.toml`、双价格快照 JSON、`pricing-index.json`、`window-state.json`、`view-cache.json` 与 `history.db.backup-v*` 命名 100% 兼容；[persistent_format.rs](../../../crates/tokenscope-core/src/persistent_format.rs) 六项指纹键名与顺序逐字节一致。
3. **隐私门禁零副作用（进程内类型级防绕过）**：未同意当前修订 5（[privacy.md](../../privacy.md) + [terms.md](../../terms.md)）前，零 `logs/` 目录创建、零数据库打开、零来源扫描、零设置/窗口状态落盘；所有业务视图与操作仅在 `app.Controller.ReadyBusiness()` 返回非空句柄后可达，未同意点关窗强制弹退出确认（忽略已记忆 `close_action`）。
4. **统计、去重与计价零漂移**：严格遵守 [stats-semantics.md](../../stats-semantics.md)——未收录模型与 Antigravity `unknown` 永远未知（不按 0 吞掉）；三来源独立候选按最高费用裁决；`model_stats_key` 严禁传入计价、请求身份或 CCS 覆盖判定；来源删文件/停用不删历史（仅 Antigravity 稳定全零终值显式退选）。
5. **时间与冻结查询会话**：存储一律 UTC RFC3339；一次查询在入口冻结 `as_of`、价格修订与只读 SQLite 事务；四组互斥时间参数按 `jiff compatible` 换算并截断晚于 `as_of` 的记录；时刻模式排除日汇总并提示；游标 v2 过期结构化返回 `query_expired`。
6. **受检算术与任意精度**：单条四桶受检校验（异常行计 `bad_lines` 跳过），累计溢出显式报错不回绕；汇总计数统一用 `BigUint`（零 `uint64` 溢出）。
7. **视觉、无障碍与双语一致**：完整落实现有 [DESIGN.md](../../../DESIGN.md) 的玻璃拟态（`plugins/glass`）、明暗双主题与 Windows 原生标题栏同步、WCAG AA 对比度（正文 ≥ 4.5:1、静止控件描边 ≥ 3:1）、画布缓慢柔光（响应 `ReduceMotion` 静止）、四类 token 语义色与自定义颜色、中英双语（默认简中，隐私政策正文保持简中准据版本并注明）与全键盘可达路径（Tab / 方向键 / Enter / Space / Escape）。
8. **验收密闭性与发布隔离**：`-tags acceptance` 入口在解析任何路径前强校验 `TOKENSCOPE_ACCEPTANCE_ROOT`（拒真实 7 目录、祖先/子目录、重解析点与硬链接 `nlink > 1`，非法即退出码 `2`）；发布构建强制带 `-tags mygo_nowebview,mygo_noinspector`，不含任何自动化 socket 监听或验收入口。

---

## 2. 目标仓库结构（100% 纯 Go）

```text
tokenscope/
├── go.mod / go.sum                         # Go 1.27.3+（含 tool 指令锁定 mygo 与 sqlc）
├── mygo.json                               # 纯 Go Native UI 配置（无 frontendDist / devUrl / Bun）
├── sqlc.yaml                               # sqlc 配置（engine: sqlite, sql_package: database/sql）
├── build/installer.nsh                     # NSIS 钩子：禁降级 + 清理旧 Tauri 卸载项/目录 + 迁移自启
├── locales/                                # MyGo i18n 目录（zh-Hans.json / en.json → 生成 Go 强类型词条包）
├── resources/                              # 应用图标、托盘图标、应用品牌 SVG 图标、docs/terms.md
├── testdata/fixtures/                      # 从 crates/tokenscope-core/tests/fixtures 迁入的合成夹具
├── cmd/
│   ├── tokenscope/                         # 唯一 GUI 主程序（main.go + acceptance_on/off.go）
│   ├── print-persistent-formats/           # 输出六项持久格式紧凑 JSON
│   ├── diff-harness/                       # 迁移期 Rust vs Go 黄金差分对账 CLI
│   └── native-acceptance/                  # 纯 Go 原生验收驱动（经 plugins/automation Unix socket 驱动真窗口）
├── internal/
│   ├── core/
│   │   ├── sqliteengine/                   # ncruces/go-sqlite3 封装：DSN 连接钩子、VACUUM INTO、Deserialize RO
│   │   ├── model/ & bigint/ & timeutil/    # 统一事件、受检算术、math/big.Int、time/tzdata + compatible DST
│   │   ├── fsutil/ & acceptance/ & logging/
│   │   ├── settings/ & persistentformat/   # settings.toml v4 事务锁（含主题与四桶颜色偏好）
│   │   ├── cache/                          # 旧 cache.db 一次性只读迁移（动态列探测手写 SQL）
│   │   ├── history/
│   │   │   ├── sql/schema.sql              # history.db v6 权威 DDL（sqlc 单一输入）
│   │   │   ├── sql/queries.sql             # 全部静态业务 CRUD / 查询（sqlc 输入）
│   │   │   ├── sqlcgen/                    # go tool sqlc generate 生成的强类型查询代码
│   │   │   ├── migrate.go                  # v1→v6 结构升级事务与备份（手写）
│   │   │   ├── correction.go               # VACUUM INTO 纠错备份与跨会话/Codex 身份升级
│   │   │   └── history.go                  # 统一历史库门面与冻结只读事务管理
│   │   ├── source/
│   │   │   ├── discovery/ & projectpath/
│   │   │   ├── claude/ & codex/ & workbuddy/ & antigravity/
│   │   ├── dedupe/ & modelid/ & catalog/   # //go:embed model_display_catalog.json
│   │   ├── openrouter/ & modelsdev/ & pricing/（含 pricing/rollup）
│   │   ├── ccsimport/                      # cc-switch.db 只读三步导入（动态列探测手写 SQL）
│   │   ├── aggregate/ & query/ & collectionstatus/ & report/
│   ├── app/
│   │   ├── privacy/                        # 隐私同意状态机（修订 5、嵌入 privacy.md/terms.md）与类型级门禁
│   │   ├── controller/                     # 进程内应用状态机（查询会话、KeepAlive 页状态、滚动锚点、后台轮询）
│   │   └── format/                         # 纯十进制/金额精度（formatMoney）与 token 紧凑刻度（万/亿 vs K/M/B）
│   ├── shell/
│   │   ├── tray/                           # 托盘常驻、点击恢复、双语菜单重建与状态核查
│   │   ├── windowstate/                    # window-state.json 物理像素读写与多显示器相交校验
│   │   └── autostart/                      # mygo.App.SetOpenAtLogin（旧 Run 键迁移）+ acceptance JSON shim
│   └── ui/
│       ├── theme/                          # DESIGN.md 浅/深双语义 Token、画布柔光渲染、WCAG 对比度常量
│       ├── components/                     # 玻璃卡片、四形态按钮、Segmented、NoticeBar、CostBreakdownPopover、ScrollTable
│       ├── charts/                         # 基于 ui/chart 自研：按日纵柱 + 非时间横柱 + 标签测量 + 缩放滑块
│       ├── dialogs/                        # 隐私政策弹窗、未同意退出确认、关窗三态确认、CCS 导入预览确认
│       └── views/                          # RootView（引导壳 + 主界面）、DashboardView、SettingsView、AboutPanel
└── scripts/ & .github/                     # 纯 Go + Python 验收/打包/升级矩阵流水线（零 Node/Rust）
```

---

## 3. 分步实施任务（Phase 0 – Phase 7，共 24 项）

> **执行纪律（全任务通用）**：
> - 严格 TDD：每项先写红测试并确认失败，再写最小实现跑绿，随后独立提交；
> - 联网拉取 Go 依赖前设置代理：`$env:HTTP_PROXY = "http://127.0.0.1:7897"; $env:HTTPS_PROXY = "http://127.0.0.1:7897"`；
> - Windows PowerShell 多条命令分开执行或使用 `;`，禁用 `&&`；
> - 严禁任何测试触碰真实 `~/.tokenscope` 与真实 agent 目录；严禁 `git commit --no-verify`。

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

```go
// internal/core/persistentformat/format_test.go
package persistentformat_test

import (
	"testing"

	"github.com/ywltby/tokenscope/internal/core/persistentformat"
)

func TestPersistentFormatJSONKeysAndOrder(t *testing.T) {
	got := persistentformat.Current().ToJSON()
	want := `{"cache_schema":"12","history_schema":"6","parser_revision":"3","identity_revision":"1","pricing_index":"11","settings_format":"4"}`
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

1. 锁定依赖与工具（无需全局安装）：
   ```powershell
   $env:HTTP_PROXY = "http://127.0.0.1:7897"; $env:HTTPS_PROXY = "http://127.0.0.1:7897"
   go get github.com/egoist/mygo@v0.11.1
   go get -tool github.com/egoist/mygo/cmd/mygo@v0.11.1
   go get -tool github.com/sqlc-dev/sqlc/cmd/sqlc@latest
   ```
2. 创建纯 Go 原生应用配置 `mygo.json`（无 `frontendDist` / `devUrl` / `buildCommand`，彻底脱离 Node/Bun）：
   ```json
   {
     "name": "tokenscope",
     "identifier": "io.github.ywltby.tokenscope",
     "version": "0.10.2",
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
3. 创建 `sqlc.yaml`：
   ```yaml
   version: "2"
   sql:
     - engine: "sqlite"
       schema: "internal/core/history/sql/schema.sql"
       queries: "internal/core/history/sql/queries.sql"
       gen:
         go:
           package: "sqlcgen"
           out: "internal/core/history/sqlcgen"
           sql_package: "database/sql"
           emit_json_tags: false
           emit_empty_slices: true
           emit_pointers_for_null_types: true
   ```
4. 创建 `locales/zh-Hans.json`、`locales/en.json` 与 `internal/core/persistentformat/format.go`。

**Step 4: Run test to verify it passes**

Run:
```powershell
go test ./internal/core/persistentformat -v
go tool sqlc version
```
Expected: PASS 且打印锁定的 `sqlc` 版本号。

**Step 5: Commit**

```powershell
git add go.mod go.sum mygo.json sqlc.yaml locales/zh-Hans.json locales/en.json internal/core/persistentformat/
git commit -m "chore(go): 初始化纯 Go Native UI 模块、mygo.json 与 sqlc 配置" -m "锁定 Go 1.27+、egoist/mygo v0.11.1 与 sqlc 工具链，建立纯 Go 原生应用打包配置与六项持久格式指纹基础包。"
```

---

#### Task 2: `ncruces/go-sqlite3` + `sqlc` 联动能力与性能 PoC 门禁

**Files:**
- Create: `internal/core/sqliteengine/engine.go`
- Create: `internal/core/history/sql/schema.sql`（先建最小探针表，Task 7 补全 v6 全表）
- Create: `internal/core/history/sql/queries.sql`
- Generated: `internal/core/history/sqlcgen/*.go`
- Test: `internal/core/sqliteengine/engine_test.go`
- Ref: [sqlite_snapshot.rs](../../../crates/tokenscope-core/src/source/antigravity_cli/sqlite_snapshot.rs)

**Step 1: Write the failing test**

同时验证 5 项硬需求：① `database/sql` 连接钩子保证连接池中每条连接均生效 `WAL` / `busy_timeout` / `foreign_keys=ON`；② `sqlc` 生成的 `Queries.WithTx(tx)` 在 `BEGIN DEFERRED` 冻结只读事务下不受并发写提交影响；③ `VACUUM INTO` 热备份；④ 底层 `*sqlite3.Conn` 的 `Deserialize(READONLY)` + `DBCONFIG_TRUSTED_SCHEMA=false` + `DBCONFIG_ENABLE_VIEW=false`；⑤ 10 万行写入与聚合基准：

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

	// 1) 冻结只读事务 + sqlc WithTx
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
		t.Fatalf("frozen after write leaked new generation = %q, err=%v", v, err)
	}

	// 2) VACUUM INTO 备份
	bak := filepath.Join(dir, "history.db.backup-v6")
	if err := sqliteengine.VacuumInto(ctx, rw, bak); err != nil {
		t.Fatalf("vacuum into: %v", err)
	}

	// 3) 纯内存只读反序列化 + 禁用 TRUSTED_SCHEMA / ENABLE_VIEW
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

1. 引入 `github.com/ncruces/go-sqlite3`、`github.com/ncruces/go-sqlite3/driver`、`github.com/ncruces/go-sqlite3/embed`。
2. 编写 `internal/core/history/sql/{schema,queries}.sql` 最小探针并执行 `go tool sqlc generate`。
3. 实现 `internal/core/sqliteengine/engine.go`：
   - 写连接通过 `driver.Open(dsn, initHook)` 为每条新建物理连接配置 `busy_timeout`、`foreign_keys=ON`、`journal_mode=WAL`、`synchronous=NORMAL`，且 `SetMaxOpenConns(1)` 避免 SQLite 同进程写锁竞争；
   - 只读连接使用 `file:<uri>?mode=ro` + 连接钩子设 `PRAGMA query_only=ON` + `busy_timeout`；
   - `BeginFrozenReadTx` 开启 `sql.TxOptions{ReadOnly: true}` 事务后立即执行 `SELECT 1 FROM sqlite_master LIMIT 1` 强制绑定 WAL 快照；
   - `VacuumInto` 对路径做 SQL 单引号双写转义执行 `VACUUM INTO '...'`；
   - `OpenDeserializedReadOnly` 直接使用 `sqlite3.Open(":memory:")` + `Config(DBCONFIG_TRUSTED_SCHEMA, false)` + `Config(DBCONFIG_ENABLE_VIEW, false)` + `Deserialize("main", image, DESERIALIZE_READONLY)`。
4. 补充 `BenchmarkHistory100kRows` 实测 10 万行插入、扫描耗时与内存。

**Step 4: Run test and benchmark gate**

Run:
```powershell
$env:CGO_ENABLED = "0"
go tool sqlc generate
go test -race -v ./internal/core/sqliteengine
go test -bench=BenchmarkHistory100kRows -benchmem ./internal/core/sqliteengine
```
Expected: PASS；10 万行扫描 `< 500ms`，峰值内存受控。若实测不达标，立即以同一套 `engine_test.go` 对比 `modernc.org/sqlite` 或 `mattn/go-sqlite3`（`CGO_ENABLED=1`）定型后再进入 Task 3。

**Step 5: Commit**

```powershell
git add go.mod go.sum internal/core/sqliteengine/ internal/core/history/sql/ internal/core/history/sqlcgen/
git commit -m "feat(storage): 打通 ncruces/go-sqlite3 与 sqlc 联动并通过能力与性能门禁" -m "验证 CGO_ENABLED=0 下连接池 PRAGMA 钩子、sqlc 冻结只读事务、VACUUM INTO 备份、安全内存反序列化与 10 万行读写基准。"
```

---

#### Task 3: MyGo Native UI + `plugins/glass` + `plugins/automation` Windows 渲染 PoC 门禁

**Files:**
- Create: `internal/ui/theme/tokens.go`
- Create: `cmd/tokenscope/main.go`（最小 Native UI + 玻璃卡片 + 中文排版 + 暗黑标题栏 PoC）
- Create: `cmd/tokenscope/automation_on.go`（`//go:build acceptance` 引入 `_ "github.com/egoist/mygo/plugins/automation"`）
- Test: `internal/ui/theme/tokens_test.go`
- Ref: [DESIGN.md](../../../DESIGN.md)

**Step 1: Write the failing test**

用 `ui.NewTester` 与 `ui.NewTesterWith` 编写红测试验证：① 无头渲染一张带 `glass.Blur` 的浅/深双主题玻璃卡片；② 中文文本、等宽数字与无障碍角色（`RoleHeading`、`RoleButton`）可被 `tt.AccessByRole` 准确读取；③ 明暗双主题下所有设计 Token 静态满足 WCAG AA（主文字 ≥ 4.5:1、静止控件描边 ≥ 3.0:1）：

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

- 实现 `internal/ui/theme/tokens.go`：1:1 录入 [DESIGN.md](../../../DESIGN.md) §2 全部浅/深语义色、控件材质、四类 token 语义色、`ContrastRatio` 数学核验函数以及无 transform 文本缩放的字体栈配置（避开 `#2713` DirectWrite 缩放步进）。
- 在 `cmd/tokenscope/main.go` 启动最小 Native UI 窗口（`mygo.NewWindow(WindowOptions{Title: "TokenScope", Width: 1280, Height: 820, MinWidth: 980, MinHeight: 620, Content: ui.View(...)})`），在 `-tags acceptance` 下验证 `MYGO_AUTOMATION=<tmp>\app.sock` 连接 `windows` / `tree` / `capture` / `idle` 正常返回，同时验证发布标签 `-tags mygo_nowebview,mygo_noinspector` 彻底移除 WebView2 与自动化监听。

**Step 4: Run test and native smoke verification**

Run:
```powershell
$env:CGO_ENABLED = "0"
go test -race -v ./internal/ui/theme
go build -tags "mygo_nowebview,mygo_noinspector" -o build/poc/tokenscope.exe ./cmd/tokenscope
go build -tags "mygo_nowebview,acceptance" -o build/poc/tokenscope-acceptance.exe ./cmd/tokenscope
```
Expected: PASS，双二进制无警告编译成功，确认 Windows 下 D3D11 + `glass.Blur` + 中文渲染 + `automation` socket 截图均正常。

**Step 5: Commit**

```powershell
git add internal/ui/theme/ cmd/tokenscope/
git commit -m "feat(ui): 建立 DESIGN.md 原生主题 Token 并通过 MyGo Native UI 渲染门禁" -m "验证 CGO_ENABLED=0 + mygo_nowebview 下 Direct3D 11、plugins/glass、中文排版、ui.NewTester 无障碍树与 plugins/automation 验收通道。"
```

---

### Phase 1：核心基础层与 `sqlc` 统一历史库

#### Task 4: 核心数据模型、`BigUint` 与受检算术（SF08）

**Files:**
- Create: `internal/core/bigint/biguint.go`, `internal/core/model/model.go`
- Test: `internal/core/bigint/biguint_test.go`, `internal/core/model/model_test.go`
- Ref: `crates/tokenscope-core/src/{bigint,model}.rs`, `crates/tokenscope-core/tests/token_overflow_contract.rs`

**Step 1: Write the failing test**

验证：① `BigUint` 支持 `Small(uint64)` 零堆分配快路径 + `*big.Int` 任意精度升级、十进制文本双向无损解析与 `HeapBytes()` 记账；② `CheckedAddU64` 溢出显式报错绝不回绕；③ 五应用枚举 `AgentKind`（`claude-code`、`codex`、`workbuddy`、`workbuddy-ai`、`antigravity-cli`）与 `UsageEvent.ValidateBuckets()`：

```go
// internal/core/bigint/biguint_test.go
package bigint_test

import (
	"math"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/bigint"
)

func TestBigUintOverflowFreeAdditionAndHeapBytes(t *testing.T) {
	small := bigint.FromUint64(math.MaxUint64)
	if small.HeapBytes() != 0 {
		t.Fatalf("small fast path allocated heap: %d", small.HeapBytes())
	}
	big := small.AddUint64(42)
	if got, want := big.String(), "18446744073709551657"; got != want {
		t.Fatalf("big = %s, want %s", got, want)
	}
	if big.HeapBytes() == 0 {
		t.Fatalf("big representation should report non-zero heap bytes")
	}
}
```

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/core/bigint ./internal/core/model -v
```
Expected: FAIL with package not found

**Step 3: Write minimal implementation**

实现 `internal/core/bigint/biguint.go`（仍保留 JSON 安全整数编解码供黄金差分测试比对）与 `internal/core/model/model.go`（五应用枚举、`CheckedAddU64`、`TokenCounts`、`BigTokenCounts`、`UsageEvent`、`NativeIdentity`）。

**Step 4: Run test to verify it passes**

Run:
```powershell
go test -race ./internal/core/bigint ./internal/core/model -v
```
Expected: PASS

**Step 5: Commit**

```powershell
git add internal/core/bigint/ internal/core/model/
git commit -m "feat(core): 实现 BigUint 任意精度计数、受检算术与统一事件模型" -m "移植五应用枚举、四桶受检溢出保护与 Small/Big 双形态 BigUint，严格满足 SF08 不回绕不饱和契约。"
```

---

#### Task 5: 时区（`time/tzdata`）、`jiff compatible` DST 消歧与四组互斥时间范围

**Files:**
- Create: `internal/core/timeutil/timeutil.go`
- Test: `internal/core/timeutil/timeutil_test.go`
- Ref: `crates/tokenscope-core/src/aggregate.rs`, `crates/tokenscope-core/tests/query_time_range.rs`

**Step 1: Write the failing test**

```go
// internal/core/timeutil/timeutil_test.go
package timeutil_test

import (
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/timeutil"
)

func TestResolveLocalCompatibleDST(t *testing.T) {
	loc, err := timeutil.LoadLocation("America/New_York")
	if err != nil {
		t.Fatalf("load tz: %v", err)
	}
	gap, err := timeutil.ResolveLocalCompatible(loc, 2026, 3, 8, 2, 30)
	if err != nil || gap.Format(time.RFC3339) != "2026-03-08T03:30:00-04:00" {
		t.Fatalf("gap = %v, err=%v", gap, err)
	}
	fold, err := timeutil.ResolveLocalCompatible(loc, 2026, 11, 1, 1, 30)
	if err != nil || fold.Format(time.RFC3339) != "2026-11-01T01:30:00-04:00" {
		t.Fatalf("fold = %v, err=%v", fold, err)
	}
}
```

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/core/timeutil -v
```
Expected: FAIL with package not found

**Step 3: Write minimal implementation**

在 `internal/core/timeutil/timeutil.go` 中嵌入 `import _ "time/tzdata"`，实现 `LoadLocation`（支持 `"local"` / IANA 名 / 默认 `"Asia/Shanghai"`）、`ResolveLocalCompatible`（精确对齐 `jiff compatible` 春季缺口前推与秋季重叠取首次）与四组互斥时间范围解析（`days`、`from/to`、`rolling_hours=24`、`start_at + end_at/until_now`、整日对齐归自然日、截断晚于 `as_of`）。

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

#### Task 6: 原子文件、验收隔离根预检、滚动日志与 `settings.toml` v4 事务锁

**Files:**
- Create: `internal/core/fsutil/fsutil.go`, `internal/core/fsutil/fsutil_windows.go`
- Create: `internal/core/acceptance/acceptance.go`, `internal/core/acceptance/trace.go`
- Create: `internal/core/logging/logging.go`
- Create: `internal/core/settings/settings.go`
- Test: `internal/core/acceptance/acceptance_test.go`, `internal/core/settings/settings_test.go`, `internal/core/logging/logging_test.go`
- Ref: `crates/tokenscope-core/src/{fsutil,acceptance,acceptance_trace,logging,settings}.rs`, `crates/tokenscope-core/tests/settings_transactions.rs`

**Step 1: Write the failing test**

编写并发 `settings.Update` 不丢字段红测试、验收根拦截 7 个真实目录（含联接与硬链接 `nlink > 1`）红测试、以及日志目录只读时降级 `stderr` 不阻断红测试：

```go
// internal/core/settings/settings_test.go
package settings_test

import (
	"path/filepath"
	"sync"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/settings"
)

func TestSettingsUpdateConcurrentFieldsPreserved(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.toml")
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = settings.Update(path, func(s *settings.Settings) error { s.Timezone = "UTC"; return nil })
	}()
	go func() {
		defer wg.Done()
		_, _ = settings.Update(path, func(s *settings.Settings) error { s.Language = "en-US"; return nil })
	}()
	wg.Wait()
	got, err := settings.Load(path)
	if err != nil || got.Timezone != "UTC" || got.Language != "en-US" {
		t.Fatalf("settings = %+v, err = %v", got, err)
	}
}
```

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/core/fsutil ./internal/core/acceptance ./internal/core/logging ./internal/core/settings -v
```
Expected: FAIL with package not found

**Step 3: Write minimal implementation**

- `fsutil`：同目录临时文件 + `Sync` + Windows `MoveFileExW` 原子替换、`IsReparsePoint`、`FileLinkCount`；
- `acceptance`：7 个真实目录全路径预检（相等/祖先/子目录/联接别名）+ 已有树不跟随链接遍历拒重解析点与 `nlink > 1` + `acceptance-trace.jsonl` + opener/autostart 拦截记录；
- `logging`：每日滚动 `~/.tokenscope/logs/` + 降级 `stderr` 状态暴露；
- `settings`：使用 `github.com/BurntSushi/toml` 对齐 `SETTINGS_FORMAT_REVISION = 4`、`PRIVACY_POLICY_REVISION = 5`、v1 `dir` 自动迁移、按路径互斥锁事务更新，同时以向后兼容可选字段持久化 `theme`（`system`/`light`/`dark`）与 `token_colors`（原生 UI 彻底告别 `localStorage`，且未同意前零读写）。

**Step 4: Run test to verify it passes**

Run:
```powershell
go test -race ./internal/core/fsutil ./internal/core/acceptance ./internal/core/logging ./internal/core/settings -v
```
Expected: PASS

**Step 5: Commit**

```powershell
git add internal/core/fsutil/ internal/core/acceptance/ internal/core/logging/ internal/core/settings/ go.mod go.sum
git commit -m "feat(core): 实现原子写、验收隔离根预检、滚动日志与 settings v4 事务" -m "移植 fsutil、acceptance 写前保护、每日滚动降级日志与 settings.toml v4 读改写事务锁（新增可选主题与配色字段）。"
```

---

#### Task 7: `sqlc` 全量 `history.db`（v1→v6）、旧 `cache.db` 只读迁移与格式指纹工具

**Files:**
- Modify: `internal/core/history/sql/schema.sql`（补全完整 v6 DDL：8 张表 + 索引）
- Modify: `internal/core/history/sql/queries.sql`（补全全部静态 CRUD 与批量读取查询）
- Generated: `internal/core/history/sqlcgen/*.go`
- Create: `internal/core/history/history.go`, `internal/core/history/migrate.go`, `internal/core/history/correction.go`
- Create: `internal/core/cache/legacy.go`
- Create: `cmd/print-persistent-formats/main.go`
- Modify: `internal/core/persistentformat/format.go`（直接引用真实常量）
- Test: `internal/core/history/history_test.go`, `internal/core/history/migrate_test.go`, `internal/core/cache/legacy_test.go`
- Ref: `crates/tokenscope-core/src/{history,cache,retry}.rs`, [inspect_history.py](../../../scripts/inspect_history.py)

**Step 1: Write the failing test**

编写覆盖以下全部历史库红线的测试：① 加载 `scripts/make_legacy_cache.py` 产出的 v10 `cache.db`，验证首次只读迁移并经 [inspect_history.py](../../../scripts/inspect_history.py) `--verify-manifest` 校验通过；② v1/v2/v5 旧库自动生成 `history.db.backup-v<old>` 并升级至 v6（同版本重复打开零新备份）；③ 未知未来版本（`user_version = 99`）报错且保留文件原样；④ Antigravity 显式全零退选 + 删除最大 `id` 后 `max_event_id` 高水位永不重分配 `row_id`；⑤ 纠错合并前必先成功 `VACUUM INTO` 备份，失败整批回滚。

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/core/cache ./internal/core/history ./cmd/print-persistent-formats -v
```
Expected: FAIL with missing types/queries

**Step 3: Write minimal implementation**

1. 在 `internal/core/history/sql/schema.sql` 完整定义 v6 八张表（`history_meta`、`source_files`、`usage_events`、`event_aliases`、`event_origins`、`import_runs`、`ccs_daily_usage`、`event_file_observations`）与全部唯一约束/索引；在 `queries.sql` 编写全部强类型静态查询并运行 `go tool sqlc generate`。
2. 在 `migrate.go` 实现 v1→v2→v3→v4→v5→v6 原子升级事务与升级前备份；在 `correction.go` 实现 `VACUUM INTO` 纠错备份、Claude 跨会话重复合并与 Codex 弱事实升级；在 `history.go` 经 `sqlcgen.New(db).WithTx(tx)` 实现 `WriteCollectedBatchWithRetractions`、三层项目防降级、高水位 `max_event_id` 分配与冻结只读事务。
3. 在 `internal/core/cache/legacy.go` 以动态列探测只读查询迁移旧 `cache.db`（v3–v12）；在 `cmd/print-persistent-formats/main.go` 输出六项持久格式指纹。

**Step 4: Run test and verify against Rust fingerprint**

Run:
```powershell
go tool sqlc generate
go test -race ./internal/core/cache ./internal/core/history -v
go run ./cmd/print-persistent-formats
```
Expected: PASS，且 `print-persistent-formats` 输出与 Rust 版逐字节一致。

**Step 5: Commit**

```powershell
git add internal/core/history/ internal/core/cache/ internal/core/persistentformat/ cmd/print-persistent-formats/
git commit -m "feat(history): 基于 sqlc 实现统一历史库 v1-v6、旧缓存迁移与格式指纹工具" -m "将 history.db v6 全部静态表读写交由 sqlc 生成强类型代码，手写 v1-v6 迁移、纠错备份与冻结只读事务，对齐既有历史校验器。"
```

---

### Phase 2：来源发现与五大 Agent 适配器

#### Task 8: 跨工具项目路径规范化与多根来源发现层

**Files:**
- Create: `internal/core/source/projectpath/normalize.go`, `internal/core/source/discovery/discovery.go`
- Test: `internal/core/source/projectpath/normalize_test.go`, `internal/core/source/discovery/discovery_test.go`
- Ref: `crates/tokenscope-core/src/source/{project_path,discovery,mod}.rs`, `crates/tokenscope-core/tests/{project_path_normalization,source_discovery,source_overlap}.rs`

**Step 1: Write the failing test**

验证 Windows 盘符/UNC/`file://` 一次百分号解码同 key、项目根按分量前缀归并状态机（`/test` → `/test/123` 保持 `/test`，`/test` → `/test2` 切换 `/test2`）、同应用嵌套最小根认领以及**跨应用相等或父子根双方标冲突且本轮均不读取**。

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/core/source/projectpath ./internal/core/source/discovery -v
```
Expected: FAIL with package not found

**Step 3: Write minimal implementation**

实现 `projectpath.Normalize`、`projectpath.RootTracker`、`discovery.ResolveSources` 与 `discovery.DirVisitLedger`（含启动期环境快照 `CODEX_HOME`/`CLAUDE_CONFIG_DIR`、相对环境路径忽略并诊断、主目录拒绝）。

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
- Create: `internal/core/source/claude/claude.go`, `internal/core/source/claude/projects.go`, `internal/core/source/codex/codex.go`
- Test: `internal/core/source/claude/claude_test.go`, `internal/core/source/codex/codex_test.go`
- Ref: `crates/tokenscope-core/src/source/{claude,claude_projects,codex}.rs`, `crates/tokenscope-core/tests/{e2e_claude,e2e_codex,claude_cross_session_dedupe,codex_request_identity}.rs`

**Step 1: Write the failing test**

复用 `crates/tokenscope-core/tests/fixtures/{claude,codex,project-path}/` 编写三件套测试（路径发现、典型日志、畸形行跳过计 `bad_lines`）以及 Claude 5m/1h 分档、`claude-copy` 跨会话证据、手动根禁用 `~/.claude.json` 映射、Codex v7 `(thread_id, response_id)` 强身份、压缩补计与弱指纹回退测试。

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/core/source/claude ./internal/core/source/codex -v
```
Expected: FAIL with package not found

**Step 3: Write minimal implementation**

采用无行长截断的流式 `bufio.Reader` + `encoding/json` 严格解析，完整移植 Claude Code 与 Codex 适配器。

**Step 4: Run test to verify it passes**

Run:
```powershell
go test -race ./internal/core/source/claude ./internal/core/source/codex -v
```
Expected: PASS

**Step 5: Commit**

```powershell
git add internal/core/source/claude/ internal/core/source/codex/
git commit -m "feat(source): 移植 Claude Code 与 Codex 日志适配器" -m "覆盖 5m/1h 缓存写分档、跨会话复制证据、~/.claude.json 正向映射及 Codex v7 强响应身份与压缩补计。"
```

---

#### Task 10: WorkBuddy（国内版 & 国际版）适配器

**Files:**
- Create: `internal/core/source/workbuddy/workbuddy.go`
- Test: `internal/core/source/workbuddy/workbuddy_test.go`
- Ref: `crates/tokenscope-core/src/source/workbuddy.rs`, `crates/tokenscope-core/tests/{workbuddy_source,workbuddy_app_identity}.rs`

**Step 1: Write the failing test**

复用 `crates/tokenscope-core/tests/fixtures/workbuddy/` 编写三件套测试，断言只读 `projects/**/*.jsonl`、仅取 `rawUsage`、`input = prompt - cached`、输出不叠加 reasoning、`status: incomplete` 跳过、两版本应用身份独立。

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/core/source/workbuddy -v
```
Expected: FAIL with package not found

**Step 3: Write minimal implementation**

实现 `internal/core/source/workbuddy/workbuddy.go` 服务国内版（`~/.workbuddy`）与国际版（`~/.workbuddy-ai`）。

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
- Ref: [sqlite_snapshot.rs](../../../crates/tokenscope-core/src/source/antigravity_cli/sqlite_snapshot.rs), `crates/tokenscope-core/src/source/antigravity_cli.rs`, `crates/tokenscope-core/tests/antigravity_cli_source.rs`

**Step 1: Write the failing test**

覆盖：① 仅发现 `brain/<conv_id>/.system_generated/logs/transcript.jsonl`；② `<USER_REQUEST>` 内伪造 `<USER_SETTINGS_CHANGE>` 不误切换模型；③ 写者退出留 `-wal` 无 `-shm` 时 Win32 `FILE_SHARE_READ` 读出最新工作区且源目录零写入；④ 活跃写者持柄、硬链接 `nlink > 1` 或同代 WAL 校验失败立即返 `Unusable`；⑤ 同 `step_index` 合法全零终值产出显式退选标记；⑥ 会话库只为转写缺模型的候选步骤按受保护内存快照补值。

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/core/source/antigravity -v
```
Expected: FAIL with package not found

**Step 3: Write minimal implementation**

在 `sqlite_snapshot_windows.go` 用 `golang.org/x/sys/windows` 实现 `FILE_SHARE_READ` + `FILE_FLAG_OPEN_REPARSE_POINT` + `GetFileInformationByHandle` 与共享冲突 `[50ms, 150ms]` 探测退避；在 `sqlite_snapshot.go` 复刻官方 WAL 三分类字节回放与双重 64 MiB 上限，直接交由 `sqliteengine.OpenDeserializedReadOnly` 查询受限两列（不走 `sqlc` 与连接池）。

**Step 4: Run test to verify it passes**

Run:
```powershell
go test -race ./internal/core/source/antigravity -v
```
Expected: PASS

**Step 5: Commit**

```powershell
git add internal/core/source/antigravity/
git commit -m "feat(source): 移植 Antigravity CLI 适配器与 Win32 受保护内存快照" -m "复刻 transcript 解析、内容 SHA-256 指纹、全零终值退选、FILE_SHARE_READ 写保护、WAL 回放与内存只读 SQLite 查询。"
```

---

### Phase 3：模型身份、三来源计价、CCS 导入与查询管线

#### Task 12: 模型结构身份、跨渠道别名与内嵌规范展示名目录

**Files:**
- Create: `internal/core/modelid/identity.go`, `internal/core/catalog/catalog.go`, `internal/core/catalog/model_display_catalog.json`
- Test: `internal/core/modelid/identity_test.go`, `internal/core/catalog/catalog_test.go`
- Ref: `crates/tokenscope-core/src/{model_identity,model_display}.rs`, `crates/tokenscope-core/src/pricing/model_stats.rs`, `crates/tokenscope-core/tests/model_display_name_catalog.rs`

**Step 1: Write the failing test**

覆盖等价键归一、保留 `/` 与 `:`、`CONFIRMED_MODEL_ALIASES` 优先、隐式同末段自 ID 不误判冲突（`DN-C18`）、`model_stats_key` 与 `canonical_identity_key` 严格分离及 Antigravity `unknown` 不借名。

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/core/modelid ./internal/core/catalog -v
```
Expected: FAIL with package not found

**Step 3: Write minimal implementation**

使用 `//go:embed model_display_catalog.json` 嵌入规范目录并完整复刻双源可信选名规则。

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

#### Task 13: 双线上价格源、三来源独立候选计价与日汇总凸包择价

**Files:**
- Create: `internal/core/openrouter/openrouter.go`, `internal/core/modelsdev/modelsdev.go`
- Create: `internal/core/pricing/{pricing,external_toml,rollup,index}.go`
- Test: `internal/core/openrouter/openrouter_test.go`, `internal/core/modelsdev/modelsdev_test.go`, `internal/core/pricing/{pricing,rollup}_test.go`
- Ref: `crates/tokenscope-core/src/{openrouter,modelsdev,pricing,sync_diag}.rs`, `crates/tokenscope-core/src/pricing/rollup.rs`, `crates/tokenscope-core/tests/rollup_applicability_round6..11.rs`

**Step 1: Write the failing test**

覆盖无编译期内置价格、分隔符边界前缀回退（`opus550` 不命中 `opus55`）、三来源独立候选最高费用择优、分段/峰谷/5m & 1h 缓存写派生、`pricing-index.json`（v11）与日汇总 `rollup.go` 全部 12 轮复核反例（DST 切分 + 凸包线性可行性择价）。

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/core/openrouter ./internal/core/modelsdev ./internal/core/pricing -v
```
Expected: FAIL with package not found

**Step 3: Write minimal implementation**

实现基于 `net/http`（尊重 `HTTP_PROXY`/`HTTPS_PROXY`）的双源同步、外置 `pricing.toml` 逐条校验、完整计价与请求级 `CostBreakdown` 同源生成、`RetainedBytes` 记账与日汇总 `rollup` 线性可行性求解器。

**Step 4: Run test to verify it passes**

Run:
```powershell
go test -race ./internal/core/openrouter ./internal/core/modelsdev ./internal/core/pricing -v
```
Expected: PASS

**Step 5: Commit**

```powershell
git add internal/core/openrouter/ internal/core/modelsdev/ internal/core/pricing/
git commit -m "feat(pricing): 移植三来源独立候选计价引擎与日汇总凸包择价" -m "实现 OpenRouter/models.dev 同步、外置 pricing.toml、分段/峰谷/5m-1h 分档计价与 12 轮日汇总可证明费率择价。"
```

---

#### Task 14: 全局去重与 CCS 只读手动导入三步流

**Files:**
- Create: `internal/core/dedupe/dedupe.go`, `internal/core/ccsimport/ccs.go`
- Test: `internal/core/dedupe/dedupe_test.go`, `internal/core/ccsimport/ccs_test.go`
- Ref: `crates/tokenscope-core/src/{dedupe,import/ccs}.rs`, `crates/tokenscope-core/tests/{ccs_import,ccs_rollup_coverage,ccs_rollup_source_selection}.rs`

**Step 1: Write the failing test**

构造合成 `cc-switch.db`，验证只读一致事务读取（源库零修改）、`Preview` → `Commit`（单批次并集 + 转移原生别名 + 重复导入零增量 + A/B/C 类日汇总覆盖判定）→ `Discard`。

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/core/dedupe ./internal/core/ccsimport -v
```
Expected: FAIL with package not found

**Step 3: Write minimal implementation**

实现 `dedupe.DedupeEvents` 与 `ccsimport`（外部 `cc-switch.db` 采用动态列探测只读手写 SQL，写入 `history.db` 走 Task 7 的 `sqlc` 事务封装）。

**Step 4: Run test to verify it passes**

Run:
```powershell
go test -race ./internal/core/dedupe ./internal/core/ccsimport -v
```
Expected: PASS

**Step 5: Commit**

```powershell
git add internal/core/dedupe/ internal/core/ccsimport/
git commit -m "feat(import): 移植全局去重器与 CCS 只读手动导入三步流" -m "实现 cc-switch.db 动态列只读探测、预览/确认/丢弃流程以及日汇总重叠覆盖边界。"
```

---

#### Task 15: 四维度聚合、不可变查询会话与串行采集管线

**Files:**
- Create: `internal/core/aggregate/aggregate.go`, `internal/core/collectionstatus/status.go`, `internal/core/query/query.go`, `internal/core/report/report.go`
- Test: `internal/core/aggregate/aggregate_test.go`, `internal/core/query/query_test.go`, `internal/core/report/report_test.go`
- Ref: `crates/tokenscope-core/src/{aggregate,collection_status,query,report}.rs`, `crates/tokenscope-core/tests/{query_snapshot_contract,query_memory_budget}.rs`

**Step 1: Write the failing test**

验证四维度聚合与合并费用构成、`query_begin` 128 位命名空间与冻结只读事务、游标 v2 过期结构化返回 `query_expired`、256 MiB 保留预算驱逐/拒绝与释放归零、串行采集与 `Trigger::Auto` 日志降级。

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/core/aggregate ./internal/core/collectionstatus ./internal/core/query ./internal/core/report -v
```
Expected: FAIL with package not found

**Step 3: Write minimal implementation**

完整实现 `aggregate`、`collectionstatus`、`query` 与 `report`（含 `SourceStatus` 统一故障判定、Antigravity 冻结映射贯穿、`view-cache.json` 存取与 `collect_all` 阶段耗时日志）。

**Step 4: Run test to verify it passes**

Run:
```powershell
go test -race ./internal/core/aggregate ./internal/core/collectionstatus ./internal/core/query ./internal/core/report -v
```
Expected: PASS

**Step 5: Commit**

```powershell
git add internal/core/aggregate/ internal/core/collectionstatus/ internal/core/query/ internal/core/report/
git commit -m "feat(query): 实现四维度聚合、冻结查询快照与串行采集管线" -m "移植不可变查询会话、游标 v2、256 MiB 保留内存预算、采集状态观测器与串行采集编排。"
```

---

### Phase 4：Rust vs Go 黄金差分对账门禁

#### Task 16: 全量 86 套核心集成测试移植与双引擎黄金差分对账

**Files:**
- Create: `cmd/diff-harness/main.go`
- Create: `internal/core/integration_test/`（覆盖原 86 个 Rust 集成测试的全部核心回归）
- Test: `internal/core/integration_test/golden_differential_test.go`
- Ref: `crates/tokenscope-core/tests/{golden_reconciliation,review_regressions}.rs`

**Step 1: Write the failing test**

编写双引擎差分测试 `golden_differential_test.go`：对同一批覆盖五应用、多根重叠与冲突、CCS 导入、三来源分段/峰谷/分档价格、跨日 DST 与旧库 v1→v6 迁移的合成工作区，分别执行现存 Rust 引擎与新 Go 引擎，递归逐字段比对 `SummaryReport`、`EventsPage`、`PricingView`、`SourceStatus`、`SourcePathRow` 与最终 `history.db` 内容。

**Step 2: Run test to capture diffs**

Run:
```powershell
go test ./internal/core/integration_test -run TestGoldenDifferential -v
```
Expected: 暴露全部舍入、排序、空值或边界差异（初期 FAIL）。

**Step 3: Eliminate every diff and complete 86-suite port**

逐项修齐双引擎差异并完成全部 86 套核心边界回归移植。

**Step 4: Run full core suite and verify `sqlc` sync**

Run:
```powershell
go tool sqlc diff
go test -race ./internal/core/...
go test -tags acceptance -race ./internal/core/...
```
Expected: `sqlc` 零漂移、全部核心单测/集成测试/黄金差分测试 **0 失败、0 偏差**；隔离性能基准达标。

**Step 5: Commit**

```powershell
git add cmd/diff-harness/ internal/core/integration_test/
git commit -m "test(core): 完成 86 套核心回归移植与 Rust/Go 黄金差分零偏差对账" -m "建立双引擎差分测试验证五应用采集、历史库迁移、三来源计价与查询分页逐字段一致。"
```

---

### Phase 5：进程内应用层与纯 Go `mygo/ui` 原生界面

#### Task 17: 隐私同意状态机（类型级门禁）、进程内 Controller 与金额/Token 格式化器

**Files:**
- Create: `internal/app/privacy/privacy.go`, `internal/app/privacy/docs_embed.go`
- Create: `internal/app/format/money.go`, `internal/app/format/tokens.go`
- Create: `internal/app/controller/controller.go`
- Test: `internal/app/privacy/privacy_test.go`, `internal/app/format/format_test.go`, `internal/app/controller/controller_test.go`
- Ref: `src-tauri/src/privacy.rs`, `frontend/src/lib/{formatMoney,formatTokens,costBreakdown,costDisplay,rangePreset}.ts`, `frontend/src/composables/useUsageQuery.ts`

**Step 1: Write the failing test**

验证：① `privacy.Gate` 未同意修订 5 前 `ReadyBusiness()` 恒返回 `(nil, ErrConsentRequired)` 且零文件写入；损坏 `settings.toml` 进 `BlockedError` 且原文件字节不变；并发双击 `Accept()` 只初始化一次业务运行时；② `format.Money` 严格满足 RC07（`$0.00`、`< $1` 四位/六位、极小非零科学记数法绝不显示 `$0.00`、单价最短可往返十进制）与双语 token 刻度（中文「万/亿」、英文 `K/M/B`）；③ `controller` 正确维护汇总页/设置页 KeepAlive 状态、隐藏期刷新合并与翻页保护（翻页后自动刷新让位为「有新数据 · 刷新」提示）。

```go
// internal/app/privacy/privacy_test.go
package privacy_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ywltby/tokenscope/internal/app/privacy"
)

func TestGatePreventsBusinessAccessAndDiskWritesBeforeConsent(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "tokenscope")
	gate := privacy.NewGate(dataDir)
	snap := gate.Bootstrap()
	if snap.Phase != privacy.PhaseNeedsConsent {
		t.Fatalf("phase = %v, want NeedsConsent", snap.Phase)
	}
	if biz, err := gate.RequireBusiness(); err == nil || biz != nil {
		t.Fatalf("business handle leaked before consent: biz=%v err=%v", biz, err)
	}
	if _, err := os.Stat(dataDir); !os.IsNotExist(err) {
		t.Fatalf("dataDir was created before consent: err=%v", err)
	}
}
```

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/app/... -v
```
Expected: FAIL with package not found

**Step 3: Write minimal implementation**

- `internal/app/privacy/`：嵌入 [privacy.md](../../privacy.md) 与 [terms.md](../../terms.md)，实现类型级隐私门禁——只有同意成立并完成单次 `InitializeBusinessRuntime` 后，才向 `Controller` 注入 `*BusinessRuntime`；
- `internal/app/format/`：复刻 `formatMoney.ts`、`formatTokens.ts`、`costDisplay.ts`、`costBreakdown.ts`；
- `internal/app/controller/`：替代原前端 `useUsageQuery.ts`、`collectionStatus.ts`、`settingsPreload.ts`，用 goroutine 执行全部采集/查询/同步并经 `win.Invalidate()` 通知原生 UI 重绘（主线程零阻塞）。

**Step 4: Run test to verify it passes**

Run:
```powershell
go test -race ./internal/app/... -v
```
Expected: PASS

**Step 5: Commit**

```powershell
git add internal/app/
git commit -m "feat(app): 实现进程内隐私门禁、业务状态协调器与双语数值格式化器" -m "以类型级句柄隔离未同意前的全部业务操作，复刻查询/翻页保护、隐藏期合并刷新与金额/token 展示口径。"
```

---

#### Task 18: 原生设计系统组件族（玻璃卡片、画布柔光、四形态按钮、Segmented、单锚点费用浮层与滚动表格）

**Files:**
- Create: `internal/ui/theme/ambient.go`（画布三团缓慢柔光背景，响应 `ReduceMotion` 静止）
- Create: `internal/ui/components/card.go`（`.ts-card` 玻璃卡片 `glass.Blur` + 顶部 1px 受光 + `.ts-card-solid` 实色数据区）
- Create: `internal/ui/components/button.go`（主/次/危险/文字四形态白名单，静止边界 ≥ 3:1）
- Create: `internal/ui/components/segmented.go`（基于 `ui.SegmentedBase`，冷启动首帧无闪烁）
- Create: `internal/ui/components/notice.go`（卡外玻璃合并通知条 + 卡内 `.ts-notice-inline` 变体）
- Create: `internal/ui/components/cost_popover.go`（单一状态机承载 hover/focus/click 固定、Escape/外点关闭、实色公式区与内部滚动，绝不同锚点挂双 Popover 避开 `#2634`）
- Create: `internal/ui/components/scroll_table.go`（基于 `ui.Table`/`ui.List` 实现 200 行增量滚动加载、自动列宽居中、行下钻与键盘 Enter/Space/Escape）
- Test: `internal/ui/components/components_test.go`
- Ref: [DESIGN.md](../../../DESIGN.md)

**Step 1: Write the failing test**

用 `ui.NewTester` / `ui.NewTesterWith` 编写组件行为红测试：① `Segmented` 支持左右方向键切换且首帧即具选中态；② `CostPopover` 验证 hover 打开、点击固定后 hover 移出不关闭、Escape 关闭、且按钮点击不冒泡触发所在表格行下钻；③ `NoticeBar` 多条折叠显示最高级别与条数，展开后每条保留独立动作按钮；④ `ReduceMotion=true` 时画布柔光不申请连续动画帧（`!tt.FramePending()`）：

```go
// internal/ui/components/components_test.go
package components_test

import (
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/ui/components"
	"github.com/ywltby/tokenscope/internal/ui/theme"
)

func TestCostPopoverPinAndRowDrillIsolation(t *testing.T) {
	rowDrilled := false
	state := &components.CostPopoverState{}
	view := func(c *ui.Context) {
		theme.Apply(c, false)
		components.UsageRow(c, "claude-opus-4-7", func() { rowDrilled = true }, func() {
			components.CostTrigger(c, state, "$12.84", components.CostDetail{TotalText: "$12.84", FormulaLines: []string{"输入 12,000 × $0.15 / 1M = $0.0018"}})
		})
	}
	tt := ui.NewTester(view, 980, 620)
	if err := tt.Click("$12.84"); err != nil {
		t.Fatalf("click cost trigger: %v", err)
	}
	if rowDrilled {
		t.Fatalf("clicking cost trigger must not trigger row drilldown")
	}
	if !tt.HasText("输入 12,000 × $0.15 / 1M = $0.0018") {
		t.Fatalf("pinned cost popover did not show formula")
	}
	tt.Key(0, ui.KeyEscape)
	if tt.HasText("输入 12,000 × $0.15 / 1M = $0.0018") {
		t.Fatalf("Escape must close pinned cost popover")
	}
}
```

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/ui/components -v
```
Expected: FAIL with package not found

**Step 3: Write minimal implementation**

按 [DESIGN.md](../../../DESIGN.md) §2–§5 精确实现上述全部原生组件，所有颜色取自 `internal/ui/theme` 语义 Token，不使用未授权硬编码十六进制色值。

**Step 4: Run test to verify it passes**

Run:
```powershell
go test -race ./internal/ui/components -v
```
Expected: PASS

**Step 5: Commit**

```powershell
git add internal/ui/theme/ambient.go internal/ui/components/
git commit -m "feat(ui): 实现 DESIGN.md 原生组件族、玻璃卡片与费用明细浮层" -m "基于 mygo/ui 与 plugins/glass 实现画布柔光、四形态按钮、分段控件、合并通知条、单锚点费用浮层与增量滚动表格。"
```

---

#### Task 19: 基于 `ui/chart` 自研堆叠柱趋势/分类图表与四组互斥日期时刻选择器

**Files:**
- Create: `internal/ui/charts/trend_chart.go`
- Create: `internal/ui/charts/label_layout.go`
- Create: `internal/ui/components/date_range_picker.go`
- Test: `internal/ui/charts/trend_chart_test.go`, `internal/ui/components/date_range_picker_test.go`
- Ref: [DESIGN.md](../../../DESIGN.md)（§5「筛选栏」「图表」）, `frontend/src/components/{TrendChart,DateRangeSelect}.vue`, `frontend/src/lib/chartLabelLayout.ts`

**Step 1: Write the failing test**

编写核心红测试：① 非时间三维度（模型/项目/应用）画布高度精确遵循 `max(320, 可见类别数 × 24 + 80)`，40 个模型全部保留标签不跳行、按当前缩放逐一测量预留左宽、长名仅在末尾加 `…` 绝不左裁；② 普通滚轮不吞页面滚动、`Ctrl+滚轮` 与范围滑块缩放可见区间、「显示全部」恢复 `0–100%`；③ 日期选择器中快捷预设（当日/24h/7d/14d/30d/全部时间）点击即生效并关闭，自定义区组合 `ui.DateInput` + `ui.TimeInput` + 「结束于现在」勾选框，仅点「确定」提交、取消/Escape 丢弃草稿。

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/ui/charts ./internal/ui/components -run "TestTrendChart|TestDateRangePicker" -v
```
Expected: FAIL with package not found

**Step 3: Write minimal implementation**

- `internal/ui/charts/`：基于 `github.com/egoist/mygo/ui/chart`（`NewBand`、`NewLinear`、`Stack`、`Plot`、`Rect`）构建：
  - 按日维度：固定 360px 纵向互斥四桶堆叠柱（仅顶段 4px 圆角）；
  - 非时间三维度：横向互斥四桶堆叠柱 + `label_layout.go` 逐标签测量字宽预留左轴宽 + 范围滑块 + `Ctrl+滚轮` 缩放 + 悬浮/键盘 Tooltip 显示完整名称/路径与四桶分项；
  - 实时消费 `settings.TokenColors` 且切色不重置缩放范围。
- `internal/ui/components/date_range_picker.go`：实色操作浮层（单层材质），集成快捷预设按钮组与 `ui.DateInput` + `ui.TimeInput` 分钟级自定义区。

**Step 4: Run test to verify it passes**

Run:
```powershell
go test -race ./internal/ui/charts ./internal/ui/components -v
```
Expected: PASS

**Step 5: Commit**

```powershell
git add internal/ui/charts/ internal/ui/components/date_range_picker.go internal/ui/components/date_range_picker_test.go
git commit -m "feat(ui): 基于 ui/chart 实现四桶堆叠图表与四组互斥日期时刻选择器" -m "实现按日纵柱、三维度逐行自适应横柱（含标签测量与缩放滑块）及快捷/分钟级自定义日期范围浮层。"
```

---

#### Task 20: 引导壳（隐私弹窗）、汇总页、设置页、关于页与 `mygo/i18n` 双语目录

**Files:**
- Modify: `locales/zh-Hans.json`, `locales/en.json`（录入全部双语词条并由 `go tool mygo generate` 生成强类型 Go 词条包 `locales`）
- Create: `internal/ui/dialogs/{privacy_consent,privacy_exit,close_confirm,ccs_import}.go`
- Create: `internal/ui/views/{root,dashboard,settings,about}.go`
- Create: `resources/icons/{claude,openai,workbuddy,antigravity}.svg`（从 `frontend/src/assets/icons/` 迁入）
- Test: `internal/ui/views/{root,dashboard,settings,about}_test.go`, `locales/catalog_test.go`
- Ref: [DESIGN.md](../../../DESIGN.md), `frontend/src/{App,MainApp}.vue`, `frontend/src/views/{Dashboard,Settings}.vue`, `frontend/src/components/{SummaryCards,UsageTable,EventTable,PricingStatusBanner,AboutPanel}.vue`

**Step 1: Write the failing test**

用 `ui.NewTester` 编写覆盖全部产品核心用户流的无头端到端红测试：① 引导期（未同意 / 旧修订 / 损坏配置）仅展示隐私政策弹窗与退出确认，**绝不挂载业务视图**，英文界面下法律正文保持简中并显式展示语言效力说明；② 汇总页：吸顶 52px 玻璃导航 + 标题行状态胶囊（静态绿点「已更新」/ 最短 1 秒旋转「正在读取」/ 失败态）+ 两行筛选栏（6 个应用图标单行不溢出 + 日期按钮 + 四维度分段）+ 英雄卡（合并费用色态、无 `†` 脚注、四桶比例条、命中率 tooltip）+ 趋势/分类图 + 聚合表（「聚合」标题说明浮层、模型行无 `›`、行下钻）+ 混合请求明细与 CCS 日汇总下钻表；③ 设置页：宽窗左 168px 导航 + 窄窗（`≤ 1100`）切顶部分段，覆盖通用（时区/关闭动作/自动采集间隔/自启/双语切换实时刷新）、外观（明暗主题 + 四桶 `ui.ColorWell` 颜色选择器与恢复默认）、数据源（五应用开关与目录管理/诊断）、用量数据（缓存统计/手动刷新/CCS 三步导入）、价格（三来源状态、同步、打开 `pricing.toml`、滚动锚点保持价格表）、关于（显示 `mygo.App.Version()` 与隐私政策/许可协议入口）。

**Step 2: Run test to verify it fails**

Run:
```powershell
go tool mygo i18n check
go test ./internal/ui/dialogs ./internal/ui/views ./locales -v
```
Expected: FAIL with missing views/keys

**Step 3: Write minimal implementation**

完整编写双语词条目录（中英键集合与插值占位符由 `go tool mygo i18n check` 强制门禁）及全部视图与弹窗；在 `RootView` 中保留汇总页与设置页的状态实例（等价 Vue `KeepAlive`，切页不重建并保持各自滚动偏移）。

**Step 4: Run test to verify it passes**

Run:
```powershell
go tool mygo i18n check
go test -race ./internal/ui/... ./locales/... -v
```
Expected: PASS（含 980×620 与 1280×820 宽窄布局、明暗双主题与中英双语全覆盖）。

**Step 5: Commit**

```powershell
git add locales/ resources/icons/ internal/ui/dialogs/ internal/ui/views/
git commit -m "feat(ui): 完成隐私引导壳、汇总页、设置页、关于页与双语目录" -m "以纯 Go mygo/ui 完整落地全部业务界面与弹窗，接入 mygo/i18n 双语词条静态校验并通过 ui.NewTester 全视图回归。"
```

---

#### Task 21: 原生桌面壳集成（托盘、单实例、自启迁移、窗口状态、关窗三态与验收入口）

**Files:**
- Create: `internal/shell/windowstate/windowstate.go`
- Create: `internal/shell/autostart/{autostart,autostart_windows,shim}.go`
- Create: `internal/shell/tray/tray.go`
- Create: `cmd/tokenscope/acceptance_on.go`（`//go:build acceptance`）
- Create: `cmd/tokenscope/acceptance_off.go`（`//go:build !acceptance`）
- Modify: `cmd/tokenscope/main.go`
- Test: `internal/shell/windowstate/windowstate_test.go`, `internal/shell/autostart/autostart_test.go`, `cmd/tokenscope/acceptance_test.go`
- Ref: [lib.rs](../../../src-tauri/src/lib.rs), `src-tauri/src/window_state.rs`, [acceptance.rs](../../../src-tauri/src/acceptance.rs)

**Step 1: Write the failing test**

覆盖：① `windowstate.RestorableOnAnyMonitor`（多屏拔除屏外拒恢 + `1e300` 防溢出）；② `autostart` 兼容读取并迁移旧 Tauri `HKCU\...\Run\TokenScope` 项，`-tags acceptance` 走 `autostart-state.json` shim 不碰真实注册表；③ `-tags acceptance` 缺失/非法 `TOKENSCOPE_ACCEPTANCE_ROOT` 直接返错拒启；④ 关窗三态单飞协调（未同意弹隐私退出确认、已同意按 `close_action` 最小化/退出/弹关窗确认）。

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/shell/... ./cmd/tokenscope -v
go test -tags acceptance ./internal/shell/... ./cmd/tokenscope -v
```
Expected: FAIL

**Step 3: Write minimal implementation**

组装完整 `cmd/tokenscope/main.go`：
- 验收构建在最早期校验 `TOKENSCOPE_ACCEPTANCE_ROOT`（失败 `os.Exit(2)`）、切换验收 identifier（`io.github.ywltby.tokenscope.acceptance`）并引入 `plugins/automation`（监听 `MYGO_AUTOMATION` Unix socket）；
- 单实例锁 `mygo.App.RequestSingleInstanceLock()` + `OnSecondInstance` 恢复并聚焦主窗口；
- 同意后才执行单次业务初始化：初始化日志、捕获 `CODEX_HOME`/`CLAUDE_CONFIG_DIR` 启动快照、恢复窗口位置（`window-state.json`）、创建托盘（左键显示窗口、右键双语「显示窗口 / 退出」且语言变更后动态重建、增加状态诊断规避 `#2123`）、启动自适应后台采集与价格自动同步 goroutine、同步主题偏好到 `mygo.Theme.SetSource` 驱动 Windows 原生标题栏明暗；
- 外部打开 `settings.toml` / `pricing.toml` 走 `mygo.Shell.OpenPath`（验收模式走 opener 拦截记录）。

**Step 4: Run test and build both release and acceptance binaries**

Run:
```powershell
$env:CGO_ENABLED = "0"
go test -race ./internal/shell/... ./cmd/tokenscope -v
go test -tags acceptance -race ./internal/shell/... ./cmd/tokenscope -v
go build -tags "mygo_nowebview,mygo_noinspector" -o build/dev/tokenscope.exe ./cmd/tokenscope
go build -tags "mygo_nowebview,acceptance" -o build/acceptance/tokenscope.exe ./cmd/tokenscope
```
Expected: PASS，双构建产物零报错生成。

**Step 5: Commit**

```powershell
git add internal/shell/ cmd/tokenscope/
git commit -m "feat(shell): 完成纯 Go 桌面壳生命周期、托盘、单实例、自启与验收入口集成" -m "打通隐私同意后单次业务初始化、关窗三态、窗口位置恢复、旧 Tauri 自启迁移及 -tags acceptance/mygo_nowebview 双模式构建。"
```

---

### Phase 6：纯 Go 原生验收驱动、NSIS 原地升级与 CI/Release 切换

#### Task 22: 基于 `plugins/automation` 构建纯 Go 真窗口原生验收驱动（15+ 场景）

**Files:**
- Create: `internal/e2e/client.go`（Unix domain socket 客户端封装 `windows`/`tree`/`act`/`input`/`capture`/`idle`）
- Create: `internal/e2e/contrast.go`（PNG 截图像素 WCAG 对比度实测器，替代原 `frontend/scripts/lib/{png,contrast}.mjs`）
- Create: `internal/e2e/scenarios_{ui,privacy,identity,pricing,ccs,single_instance}.go`
- Create: `cmd/native-acceptance/main.go`
- Modify: `scripts/record-acceptance-build.ps1`（改调 `go build -tags "mygo_nowebview,acceptance"` 并登记哈希）
- Test: `internal/e2e/client_test.go`, `internal/e2e/contrast_test.go`
- Ref: [native-acceptance.mjs](../../../frontend/scripts/native-acceptance.mjs), `.github/workflows/ui-e2e.yml`

**Step 1: Write the failing test**

编写 `client_test.go`（针对本地模拟 Unix socket 核验超时、断连、错误码处理与严格隔离证据输出 `evidence.json`）与 `contrast_test.go`（针对合成 PNG 图像核验明暗主题控件边界 3:1 与正文 4.5:1 实测逻辑）。

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/e2e -v
```
Expected: FAIL with package not found

**Step 3: Write minimal implementation**

实现 `cmd/native-acceptance`：启动真实 `-tags "mygo_nowebview,acceptance"` 可执行程序（`TOKENSCOPE_ACCEPTANCE_ROOT=<隔离根>`、`MYGO_AUTOMATION=<隔离根>\app.sock`、`TMP`/`TEMP` 同指向隔离根，复用现有回收站清理与受保护目录前后指纹校验），按原 15+ 个场景完整覆盖：
- `ui-refresh`、`ui-system`（含 980×620 / 1280×820 与 1.5x / 2.0x DPI 缩放、截图像素 WCAG 对比度、窗口记忆与重启恢复）；
- `ui-collection-status`（真实采集状态与 1 秒最短显示期、翻页保护）；
- `ui-source-paths`、`ui-identity`、`ui-ccs-import`、`ui-pricing`、`ui-cache-tiers`；
- 隐私 8 场景：`privacy-preseeded`、`privacy-denied-business`（替代原 `privacy-denied-ipc`，实测未同意态全部业务入口不可达 + 零业务文件/注册表写入）、`privacy-accept-order`、`privacy-variants-corrupt`、`privacy-variants-close`、`privacy-revision2/3/4-consent`；
- `ui-single-instance`（AC10：第二实例限时退出、第一窗口恢复前置、托盘归属按既有 PowerShell 脚本观测并交 [check_native_single_instance_evidence.py](../../../scripts/check_native_single_instance_evidence.py) 裁决）。

**Step 4: Run native acceptance end-to-end suite**

Run:
```powershell
go test -race ./internal/e2e -v
./scripts/record-acceptance-build.ps1
go run ./cmd/native-acceptance --scenario all --out qa-artifacts/go-native-e2e
```
Expected: 全部 15+ 真窗口原生场景通过，真实 `~/.tokenscope` 前后指纹完全一致，临时根经回收站清理干净。

**Step 5: Commit**

```powershell
git add internal/e2e/ cmd/native-acceptance/ scripts/record-acceptance-build.ps1
git commit -m "test(e2e): 基于 plugins/automation 实现纯 Go 真窗口原生验收套件" -m "以 Unix socket 自动化协议与 PNG 像素对比度检测重建全部 15+ 原生验收场景，完整覆盖隐私 8 场景、DPI 缩放与 AC10 单实例。"
```

---

#### Task 23: MyGo NSIS 原地升级钩子、构建/版本脚本与纯 Go GitHub Actions 切换

**Files:**
- Create: `build/installer.nsh`
- Create: `scripts/run_go_tests.py`（复用现有 `scripts/windows_recycle_target.py` 实现独立 Temp 根与测试后送 Windows 回收站核对）
- Modify: [bump_version.py](../../../scripts/bump_version.py), `scripts/release_metadata.py`, [release_assets.py](../../../scripts/release_assets.py), [build_inputs.py](../../../scripts/build_inputs.py), [pre_commit_checks.py](../../../scripts/pre_commit_checks.py)
- Modify: [test_install.ps1](../../../scripts/test_install.ps1), [test_upgrade.ps1](../../../scripts/test_upgrade.ps1), `scripts/upgrade_test_helpers.ps1`
- Modify: `.github/actions/setup/action.yml`, `.github/actions/checks/action.yml`, `.github/workflows/ci.yml`, `.github/workflows/ui-e2e.yml`, `.github/workflows/install-test.yml`, `.github/workflows/release.yml`
- Test: `scripts/test_*.py`

**Step 1: Write the failing test**

更新 Python 契约红测试：① `bump_version.py` 跨布局读取（历史 Cargo 提交读 `crates/tokenscope-core/Cargo.toml`，新提交仅同步单一版本真相 `mygo.json` + `release-change.json`）；② `build_inputs.py` 基于 `go list -json` 追踪 `EmbedFiles` 与 `sqlc` 生成输入；③ `release_assets.py` 适配 `tokenscope-setup-<ver>-amd64.exe` 与 `go run ./cmd/print-persistent-formats`；④ `pre_commit_checks.py` 选中 `gofmt`、`go vet`、`go tool sqlc diff`、`go tool mygo i18n check`、`run_go_tests.py`；⑤ `build/installer.nsh` 静态契约检查禁止降级与旧 Tauri 卸载键清理。

**Step 2: Run test to verify it fails**

Run:
```powershell
python -B -m unittest scripts/test_bump_version.py scripts/test_build_inputs.py scripts/test_release_assets.py scripts/test_pre_commit_checks.py
```
Expected: FAIL

**Step 3: Write minimal implementation**

1. 编写 `build/installer.nsh`：
   - `!macro customInit`：检查 `HKCU\...\Uninstall\io.github.ywltby.tokenscope` 与旧 Tauri `HKCU\...\Uninstall\TokenScope` 的 `DisplayVersion`，低于已安装版本则中止安装（实现 `allowDowngrades: false`）；
   - `!macro customInstall`：发现旧 Tauri `Uninstall\TokenScope` 时温和关闭旧目录进程、清理旧 `%LOCALAPPDATA%\TokenScope` 与旧卸载键、迁移旧 `Run\TokenScope` 自启项，**严禁触碰 `$PROFILE\.tokenscope`**；
   - `!macro customUnInstall`：保留 `~/.tokenscope`。
2. 适配全部 Python/PowerShell 脚本与四个 GitHub Actions 工作流：
   - `.github/actions/setup` 仅安装 **Go 1.27.x + Python 3.12**（彻底去掉 Rustup、Node.js、pnpm、Playwright）；
   - `ci.yml` 保持必需检查汇总作业名 `gate`，并行跑 `go`（`gofmt` / `go vet` / `sqlc diff` / `mygo i18n check` / `go test -race`）、`go-acceptance`（`-tags acceptance`）、`contracts`（脚本、版本与构建输入契约）；
   - `ui-e2e.yml` 保持作业名 `native-ui`，运行 `cmd/native-acceptance` 全场景；
   - `release.yml` 与 `install-test.yml` 使用 `go tool mygo build -platform windows/amd64` 产出 NSIS 安装包并实跑五场景安装 + `v0.1.0–v0.10.2` 真实原地升级矩阵与两条连续链。

**Step 4: Run script contract tests and local NSIS packaging**

Run:
```powershell
python -B scripts/build_inputs.py --update
python -B scripts/build_inputs.py --check
python -B -m unittest discover -s scripts -p "test_*.py"
$env:HTTP_PROXY = "http://127.0.0.1:7897"; $env:HTTPS_PROXY = "http://127.0.0.1:7897"
go tool mygo build -platform windows/amd64
```
Expected: 全部脚本单测通过，产出 `build/windows-amd64/tokenscope-setup-0.10.2-amd64.exe`（且内置中英文 NSIS 语言与升级钩子）。

**Step 5: Commit**

```powershell
git add build/installer.nsh scripts/ .github/
git commit -m "build(release): 完成纯 Go NSIS 原地升级钩子与全套 CI/Release 切换" -m "移除 Rust 与 Node/Playwright CI 依赖，新增 go/sqlc/mygo 门禁、Windows 回收站测试入口与旧 Tauri 覆盖升级清理钩子。"
```

---

### Phase 7：正式切流、清理旧栈与首版发布验收

#### Task 24: 回收站清理 Rust 与前端目录、同步文档并完成发布验收

**Files:**
- Move: `crates/tokenscope-core/tests/fixtures/` → `testdata/fixtures/`
- Recycle（经 Windows 回收站清理，不永久删除）: `crates/`, `src-tauri/`, `frontend/`, `Cargo.toml`, `Cargo.lock`, `rustfmt.toml`
- Modify: [CLAUDE.md](../../../CLAUDE.md), [DESIGN.md](../../../DESIGN.md), [docs/plans/README.md](../README.md), `scripts/build-inputs.json`
- Modify（合入前版本递增）: `mygo.json`, `release-change.json`, `scripts/fixtures/upgrade_baselines.json`

**Step 1: Relocate fixtures and recycle legacy Rust + Web directories**

将合成测试夹具迁至 `testdata/fixtures/` 并确保全仓测试路径更新完成；随后经 Windows 回收站清理 `crates/`、`src-tauri/`、`frontend/`、`Cargo.toml`、`Cargo.lock`、`rustfmt.toml`。

**Step 2: Synchronize repository documentation and build inputs**

同步更新 [CLAUDE.md](../../../CLAUDE.md)（纯 Go 1.27+ / MyGo Native UI / `sqlc` 环境、命令与规范）、[DESIGN.md](../../../DESIGN.md)（原生玻璃实现说明，去掉 Naive UI/ECharts/WebView 描述）与 [docs/plans/README.md](../README.md)，重新运行 `python -B scripts/build_inputs.py --update`。

**Step 3: Bump minor version and register previous release baseline**

Run:
```powershell
git fetch origin main
python -B scripts/upgrade_baselines.py add --tag v0.10.2
python -B scripts/bump_version.py --bump minor --summary "后端与桌面界面全栈迁移至纯 Go 1.27 + MyGo Native UI 与 sqlc"
python -B scripts/bump_version.py --check --base-ref origin/main
```
Expected: 输出 `release: true`，版本递增至 `0.11.0`，基线登记完整。

**Step 4: Run full pre-commit gate and PR CI + Release verification**

Run:
```powershell
$env:TOKENSCOPE_PRECOMMIT_MODE = "full"
python -B scripts/pre_commit_checks.py
```
Expected: 本地 full 门禁全绿；推送 PR 后，GitHub Actions 上的 `gate`、`native-ui`、`install-test`、`upgrade-test`（含从旧 Rust/Tauri 历史包覆盖升级到纯 Go 新包）与 `upgrade-chain` 双链全绿；合入 `main` 触发 Release 后完成三方资产 SHA-256 核验与 `build-metadata.json` 持久格式核对。

**Step 5: Commit**

```powershell
git add testdata/ CLAUDE.md DESIGN.md docs/ mygo.json release-change.json scripts/
git commit -m "refactor(arch): 完成全栈切换至纯 Go + MyGo Native UI 并清理旧栈" -m "迁出合成夹具至 testdata，经回收站清理 Rust 与 Web 前端目录，同步项目规范文档、构建输入清单与 0.11.0 发布基线。"
```

---

## 4. 风险矩阵与止损门禁

| 风险 | 严重度 | 止损/缓解措施 |
| --- | --- | --- |
| 44.2k 行核心业务逻辑重写出现隐蔽口径漂移 | 极高 | Phase 4 双引擎黄金差分测试（Task 16）作硬门禁，未达到逐字段零偏差禁止进入界面开发 |
| `ncruces/go-sqlite3` 在大规模历史库上性能或单连接内存超标 | 高 | Task 2 设 10 万行与内存预算硬门禁；不达标即当场切测 `modernc.org/sqlite` 或 `mattn/go-sqlite3`（`CGO_ENABLED=1`） |
| `mygo/ui` 0.x 在 Windows 下出现字体/滚动/弹窗边缘缺陷 | 高 | Task 3 设 Windows 10/11 + 150%/200% DPI 渲染 PoC 门禁；代码规范避开 `#2713`/`#2634`/`#2123`，模糊走 `plugins/glass` 不依赖 DWM vibrancy |
| Tauri NSIS → MyGo NSIS 覆盖升级残留双份程序/卸载项/自启项 | 高 | Task 23 `build/installer.nsh` 清理旧 Tauri 痕迹，经 `upgrade-test` 全历史起点与 `upgrade-chain` 双链在一次性 Runner 实跑验证 |
| `sqlc` 生成代码与手写 `.sql` 或迁移脚本漂移 | 中 | `sqlc` 工具版本锁定在 `go.mod`，将 `go tool sqlc diff` 纳入 `pre_commit_checks.py` 与 CI `gate` |

---

## 5. 执行交接（Execution Handoff）

本计划已按纯 Go Native UI + `sqlc` 分层方案更新至 `docs/plans/active/2026-12-03-migrate-go-mygo.md`。确认第 0.4 节仅剩的 2 项边界（**D3：保留旧包覆盖升级矩阵**、**D4：基线是否合并 `2026-12-01-simplify-source-settings.md` 的数据源精简与十进制精确计费**）后，可选两种执行方式：

1. **Subagent-Driven（当前会话，推荐）**：配合 `superpowers:subagent-driven-development`，在新建的 `feat/migrate-go-mygo` worktree 中按 Task 1 → Task 24 逐任务派发独立子代理实现并复核。
2. **Parallel Session（独立新会话）**：在 `feat/migrate-go-mygo` worktree 开启新会话，配合 `superpowers:executing-plans` 按 Phase 0–7 分批执行并设阶段核查点。
