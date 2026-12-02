# TokenScope 后端与 GUI 迁移至 Go + MyGo 实施计划

> **执行指引：** REQUIRED SUB-SKILL: Use superpowers:executing-plans to implement this plan task-by-task.
>
> **状态：** 待确认方案（尚未分配发行版本）。正式动工前须基于最新 `origin/main`（`v0.10.2`）创建独立 worktree 与分支（如 `feat/migrate-go-mygo`），不与 `fix/test-temp-cleanup` 混用。

**Goal:** 将 TokenScope 的全部 Rust 核心库（44.2k 行）与 Tauri 2 桌面壳（6.4k 行）完整迁移至纯 Go（Go 1.27.3+）与 [egoist/mygo](https://github.com/egoist/mygo)（`v0.11.1`）框架，在零口径漂移、零数据损失且支持从既有 Rust/Tauri 历史包原地静默升级的前提下，完成桌面端、测试套件、原生验收与 CI/Release 体系切换。

**Architecture:** 采用「双轨并行 + 黄金差分对账 + 分阶段切壳」策略：先在 Go 模块内按 `source → model → aggregate → report` 分层 1:1 复刻全部核心业务（五大来源适配器、统一 SQLite 历史库 v1→v6、三来源独立候选计价与日汇总凸包择价、任意精度 `BigUint`、CCS 手动导入、隐私门禁与验收隔离），通过 Rust vs Go 黄金差分测试与 86 套核心回归验证零偏差；桌面壳使用 MyGo 的 `mygo.Bind`、`mygo.Intercept`（统一隐私门禁）、`mygo.Event[T]`、`mygo.Protocol.Handle`（严格 CSP）与原生托盘/单实例/自启/NSIS 能力。GUI 默认推荐**路线 A**（MyGo WebView2 壳 + 薄桥接层复用现有 14.8k 行 Vue 3 前端与 35.1k 行 Playwright/CDP 原生验收）；同时在附录提供**路线 B**（全量切换 `mygo/ui` + `plugins/glass` 纯 Go GPU 原生 UI）的对应替换任务，动工前由用户拍板。

**Tech Stack:** Go `1.27.3+`（本机 `1.27.4`，默认 `CGO_ENABLED=0`）、`github.com/egoist/mygo@v0.11.1`、`github.com/ncruces/go-sqlite3`（纯 Go 完整 SQLite C API，备选 `modernc.org/sqlite` / `mattn/go-sqlite3`）、`golang.org/x/sys/windows`、`time/tzdata`、`github.com/BurntSushi/toml`、Vue 3.5 + Naive UI + ECharts + `mygo-runtime`（路线 A）或 `mygo/ui` + `plugins/glass` + `plugins/automation`（路线 B）、NSIS 3.13、`pnpm`、Playwright、GitHub Actions。

---

## 0. 现状基线、框架硬约束与动工前决策项

### 0.1 仓库资产盘点（基线 `origin/main` `v0.10.2`）

| 层次 | 目录 | 规模 | 关键耦合与迁移重心 |
| --- | --- | --- | --- |
| Rust 核心源码 | `crates/tokenscope-core/src` | 44,200 行 | 24 个核心模块：五来源适配器、`history.rs`（5,298 行）、`pricing.rs`（6,429 行 + `rollup.rs` 845 行）、`report.rs`（8,205 行）、`settings.rs`（1,573 行）、`import/ccs.rs`（1,172 行）、`sqlite_snapshot.rs`（Win32 只读 + WAL 回放） |
| Rust 集成测试 | `crates/tokenscope-core/tests` | 47,514 行（86 文件） | 合成 fixture、12 轮日汇总择价回归、并发锁、内存预算、隐私/迁移回归 |
| 内嵌模型目录 | [model_display_catalog.json](../../../crates/tokenscope-core/data/model_display_catalog.json) | 37,394 行 | 改为 Go `//go:embed` 嵌入 |
| Tauri 桌面壳 | `src-tauri/src` | 6,418 行 | 39 个 IPC 命令（3 引导 + 36 业务）、6 个后端事件、隐私硬门禁、托盘/单实例/自启/关窗三态/窗口状态/验收隔离 |
| Vue 3 前端 | `frontend/src` | 14,807 行 + 19,926 行单测 | 仅 11 个业务文件直接引入 `@tauri-apps/api/*` 与 `__TAURI_INTERNALS__`，边界极干净 |
| 原生与浏览器验收 | `frontend/scripts` | 35,118 行 | Playwright 契约 + 真实 WebView2 CDP 驱动的 15+ 原生场景 |
| 构建/发布/升级脚本 | `scripts/` & `.github/` | 18,872 行 | NSIS 五场景安装、6–7 历史起点覆盖升级矩阵、两条连续升级链、版本/构建输入/基线校验 |

> **与未合并草稿的基线关系**：当前工作区存在未入库草稿 `docs/plans/active/2026-12-01-simplify-source-settings.md`（数据源设置精简 + 全链路十进制精确计费、`PRIVACY_POLICY_REVISION` 5→6、`INDEX_VERSION` 11→12）。本计划以已发布 `origin/main`（`v0.10.2`，`HISTORY_SCHEMA_VERSION=6`、`PARSER_REVISION=3`、`IDENTITY_REVISION=1`、`SETTINGS_FORMAT_REVISION=4`、`PRIVACY_POLICY_REVISION=5`）为准；若该草稿先合入 `main`，Go 侧直接用标准库 `math/big.Int` + `math/big.Rat` 承接对应十进制口径与修订 6 即可。

### 0.2 `egoist/mygo` v0.11.1 源码核实后的五个硬约束

1. **禁止使用 `mygo/plugins/sqlite`**：该插件明确拒绝 `BEGIN`/`COMMIT`/`ROLLBACK`/`SAVEPOINT`/`VACUUM INTO`/`ATTACH`，也不暴露 `sqlite3_deserialize` 与 `SQLITE_DBCONFIG_TRUSTED_SCHEMA`/`ENABLE_VIEW`。必须使用支持完整 SQLite 能力的驱动（首选纯 Go `github.com/ncruces/go-sqlite3`，Phase 0 实测性能与内存门禁）。
2. **Tauri NSIS → MyGo NSIS 原地升级四重分叉**：MyGo 默认安装路径为 `%LOCALAPPDATA%\Programs\<Name>`、卸载注册键为 `HKCU\...\Uninstall\<identifier>`、自启键为 `Run\<identifier>`（带 `--mygo-opened-at-login`）、且无内置禁止降级检查；均与现有 Tauri（`%LOCALAPPDATA%\TokenScope`、`Uninstall\TokenScope`、`Run\TokenScope`、`allowDowngrades: false`）不同。必须在 `mygo.json` 设 `name: "tokenscope"` + `windows.displayName: "TokenScope"`，并通过 `build/installer.nsh` 的 `customInit` / `customInstall` 拦截降级并清理旧 Tauri 痕迹（严禁触碰 `~/.tokenscope`）。
3. **Windows 托盘异步创建（MyGo 已知问题 `#2123`）与单实例等待**：`NewTray` 在 Windows 下通过 `postMessage` 异步调用 `Shell_NotifyIcon`，直接返回 `nil` 不报创建失败；需增加创建后状态复核并接入 `startup_diagnostics`。单实例锁落在 `os.TempDir()`，遇到前实例退出中会持续等待释放，验收模式须隔离 `TMP`/`TEMP` 与 identifier 并实测 AC10 第二实例超时退出契约。
4. **WebView2 Origin 变更（路线 A）**：Windows WebView2 下前端源从 `http://tauri.localhost` 变为 `http://mygo.localhost`。`~/.tokenscope/` 下的全部业务文件天然不受影响，但 `localStorage` 中的主题偏好与自定义四桶颜色会丢失；需在切壳前将其迁移为 `settings.toml` 持久化（保持未同意引导期零读取不变）。
5. **时间、整数与 Win32 文件语义精确对齐**：Go 必须内嵌 `import _ "time/tzdata"` 并实现与 `jiff compatible` 等价的 DST 消歧；所有 token/请求数加法封装 `CheckedAddU64` 防 Go 默认静默回绕；Antigravity SQLite 快照通过 `golang.org/x/sys/windows` 调用 `CreateFile`（`FILE_SHARE_READ` + `FILE_FLAG_OPEN_REPARSE_POINT`）与 `GetFileInformationByHandle`（`NumberOfLinks == 1`）。

### 0.3 动工前须确认的 4 项决策

| 编号 | 决策项 | 推荐选项 | 备选方案 |
| --- | --- | --- | --- |
| D1 | GUI 迁移路线 | **路线 A**：Go 后端 + MyGo WebView2 壳 + 复用 Vue 3 前端与 35k 行原生验收（稳定后再按需评估演进 Native UI） | **路线 B**：一步到位重写全部界面与验收为 `mygo/ui` + `plugins/glass` + `plugins/automation`（见附录 A） |
| D2 | SQLite 引擎 | 首选纯 Go `github.com/ncruces/go-sqlite3`（`CGO_ENABLED=0`），Phase 0 基准不达标则切备选 | 基准不达标时允许 `CGO_ENABLED=1` + `mattn/go-sqlite3` 或 `modernc.org/sqlite` |
| D3 | 旧包原地升级矩阵 | 通过 `build/installer.nsh` 保持从 v0.1.0–v0.10.2 Rust/Tauri 历史包**静默原地覆盖升级**与连续升级链全绿 | 宣布不兼容大迁移、切断旧 Tauri NSIS 覆盖升级矩阵（仅保留 `~/.tokenscope` 数据兼容） |
| D4 | 迁移分支与工作树 | 基于最新 `origin/main` 新建 `feat/migrate-go-mygo` 独立 worktree 执行，不混入 `fix/test-temp-cleanup` | 合并其他分支后再拉迁移分支 |

---

## 1. 必须保持的核心不变量

1. **严格只读边界**：绝不向 `.claude`、`.codex`、`.cc-switch`、`.workbuddy`、`.workbuddy-ai`、`.gemini/antigravity-cli` 执行任何写入、移动或删除；Antigravity SQLite 只走 Win32 独占共享读 + 纯内存 WAL 回放 + `sqlite3_deserialize`，SQLite 引擎永远不接触源文件路径。
2. **持久格式原地兼容**：`~/.tokenscope/history.db`（`HISTORY_SCHEMA_VERSION = 6`，文本型四桶）、`settings.toml`（`SETTINGS_FORMAT_REVISION = 4`）、`pricing.toml`、双价格快照 JSON、`pricing-index.json`、`window-state.json`、`view-cache.json` 与 `history.db.backup-v*` 命名保持 100% 兼容；[persistent_format.rs](../../../crates/tokenscope-core/src/persistent_format.rs) 定义的六项指纹键名与顺序逐字节一致。
3. **隐私门禁零副作用**：未同意当前修订 5（[privacy.md](../../privacy.md) + [terms.md](../../terms.md)）前，零 `logs/` 目录创建、零数据库打开、零来源扫描、零设置/窗口状态落盘；36 个业务 IPC 全部由 `mygo.Intercept` 统一拒绝；未同意关窗强制弹退出确认（忽略 `close_action`）。
4. **统计、去重与计价零漂移**：遵循 [stats-semantics.md](../../stats-semantics.md) 全部口径——未收录模型与 Antigravity `unknown` 永远未定价（绝不按 0 吞掉）；三来源独立候选按最高费用裁决，完整候选优先；`model_stats_key` 严禁传入计价、请求身份或 CCS 覆盖判定；来源删文件/停用不删已存历史（仅 Antigravity 稳定文件全零终值显式退选）。
5. **时间与冻结查询会话**：存储一律 UTC RFC3339；一次 `query_begin` 在入口冻结 `as_of`、价格修订与只读 SQLite 事务；四组互斥时间范围按 `jiff compatible` 换算并截断晚于 `as_of` 的记录；时刻模式排除日汇总并回传 `rollups_excluded_for_instant_range`；游标 v2 过期结构化返回 `query_expired`。
6. **受检算术与任意精度**：单条四桶受检校验（异常行计 `bad_lines` 跳过），累计溢出显式报错（绝不回绕/饱和）；`BigUint` 汇总 `≤ 2^53 - 1` 序列化为 JSON number，`> 2^53 - 1` 序列化为十进制字符串。
7. **测试与验收密闭性**：全部单测显式注入隔离临时目录；`-tags acceptance` 在解析任何路径前强校验 `TOKENSCOPE_ACCEPTANCE_ROOT`，拒绝真实受保护目录/祖先/子目录/联接/重解析点与硬链接 `nlink > 1`，非法则退出码 `2` 拒绝启动；普通构建不编译任何验收后门。
8. **视觉与交互保真（路线 A）**：完整维持 [DESIGN.md](../../../DESIGN.md) 的玻璃拟态、明暗双主题与 Windows 原生标题栏同步、WCAG 对比度、双语（默认简中）与无障碍键盘路径。

---

## 2. 目标仓库结构

```text
tokenscope/
├── go.mod / go.sum                         # Go 1.27.3+ 单模块（锁定依赖入库）
├── mygo.json                               # MyGo 打包与前端配置（纯 JSON，无 Bun 依赖）
├── build/installer.nsh                     # NSIS 钩子：禁降级 + 清理旧 Tauri 卸载项/目录 + 迁移自启
├── locales/{zh-Hans,en}.json               # MyGo 打包多语种元数据（供 NSIS 自动随系统选语）
├── resources/                              # 应用图标、托盘图标与随包资源
├── cmd/
│   ├── tokenscope/                         # 桌面主程序（main.go + acceptance_on.go / acceptance_off.go）
│   ├── print-persistent-formats/           # 打印六项持久格式紧凑 JSON（替代 cargo --example）
│   └── diff-harness/                       # 迁移期 Rust vs Go 黄金差分对账工具
├── internal/
│   ├── core/
│   │   ├── model/                          # UsageEvent, AgentKind, TokenCounts, CheckedAddU64
│   │   ├── bigint/                         # math/big.Int 封装 + 安全整数阈值 JSON 编解码
│   │   ├── timeutil/                       # time/tzdata + compatible DST 消歧 + 四组互斥时间范围
│   │   ├── fsutil/                         # 原子写、防重解析点、Win32 路径规范化
│   │   ├── acceptance/                     # 隔离根写前全路径预检、opener/autostart 记录、trace
│   │   ├── logging/                        # 按日滚动文件日志 + 降级 stderr 状态
│   │   ├── settings/                       # settings.toml v4 读改写事务锁、v1 迁移、同意校验
│   │   ├── persistentformat/               # 六项格式版本号聚合常量
│   │   ├── cache/                          # 旧 cache.db 一次性只读迁移器
│   │   ├── history/                        # history.db（v1→v6、纠错备份、冻结只读事务、高水位）
│   │   ├── source/
│   │   │   ├── discovery/                  # 固定候选集、最小根归并、跨应用冲突判定
│   │   │   ├── projectpath/                # 跨工具路径规范化与按根归并状态机
│   │   │   ├── claude/                     # Claude Code JSONL + ~/.claude.json 映射 + claude-copy
│   │   │   ├── codex/                      # Codex v7 强响应身份 + 弱指纹回退 + 压缩补计
│   │   │   ├── workbuddy/                  # WorkBuddy 国内版/国际版 projects/*.jsonl
│   │   │   └── antigravity/                # transcript.jsonl + Win32 只读锁 + WAL 回放 + Deserialize
│   │   ├── dedupe/                         # 内存去重、跨文件副观察透传与显式退选
│   │   ├── modelid/                        # 模型结构解析、等价键、CONFIRMED_MODEL_ALIASES
│   │   ├── catalog/                        # //go:embed model_display_catalog.json + 可信选名
│   │   ├── openrouter/ & modelsdev/        # 线上价格同步（走代理）、快照原子落盘与校验
│   │   ├── pricing/                        # 三来源独立候选计价 + pricing/rollup 凸包择价
│   │   ├── ccsimport/                      # cc-switch.db 只读预览→确认→单批次并集导入
│   │   ├── aggregate/                      # 四维度聚合、合并费用构成与来源费用状态
│   │   ├── query/                          # 不可变查询快照、256 MiB 保留预算、游标 v2
│   │   ├── collectionstatus/               # 真实扫描状态观测器与 Trigger 级别
│   │   └── report/                         # 串行采集编排、并发打开重试与诊断汇总
│   └── shell/
│       ├── privacy/                        # 同意状态机（修订 5）与 mygo.Intercept 门禁
│       ├── service/                        # 39 个 IPC 绑定方法（分域结构体）
│       ├── events/                         # 6 个 mygo.Event[T] 强类型事件
│       ├── tray/                           # 托盘常驻、左键恢复、双语菜单重建与状态核查
│       ├── windowstate/                    # window-state.json 物理像素与多屏相交校验
│       ├── autostart/                      # mygo.App.SetOpenAtLogin（旧 Run 键迁移）+ acceptance shim
│       ├── csp/                            # mygo://localhost 响应包装（生产 CSP + 验收探针）
│       └── runtime/                        # 同意后单次业务初始化、定时采集与优雅关闭协调
└── frontend/                               # （路线 A 保留）新增 src/lib/bridge.ts 替代 @tauri-apps/*
```

---

## 3. 分步实施任务（Phase 0 – Phase 7）

> **执行纪律（全任务通用）**：
> - 遵循 TDD：每项先写红测试并亲眼确认失败，再写最小实现跑绿，随后独立提交；
> - 联网拉取 Go 依赖前在 PowerShell 设置代理：`$env:HTTP_PROXY = "http://127.0.0.1:7897"; $env:HTTPS_PROXY = "http://127.0.0.1:7897"`；
> - Windows PowerShell 多条命令分开执行或使用 `;`，禁用 `&&`；
> - 所有测试强制使用 `t.TempDir()` 隔离路径，绝不触碰真实 `~/.tokenscope` 与真实 agent 数据目录；
> - 严禁 `git commit --no-verify`。

---

### Phase 0：环境初始化与高危技术 PoC 门禁

#### Task 1: 初始化 Go 模块与 `mygo.json` 骨架

**Files:**
- Create: `go.mod`
- Create: `mygo.json`
- Create: `locales/zh-Hans.json`
- Create: `locales/en.json`
- Create: `internal/core/persistentformat/format.go`
- Test: `internal/core/persistentformat/format_test.go`
- Ref: [persistent_format.rs](../../../crates/tokenscope-core/src/persistent_format.rs), [tauri.conf.json](../../../src-tauri/tauri.conf.json)

**Step 1: Write the failing test**

先创建 `go.mod` 并编写验证 `persistentformat` 键名与顺序的红测试：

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

1. 在 `go.mod` 固定 Go `1.27.3` 并引入 `github.com/egoist/mygo@v0.11.1`（`go get github.com/egoist/mygo@v0.11.1`）。
2. 创建 `mygo.json`（使用纯 JSON 避免引入 Bun 依赖，保留 `pnpm` 构建链；`name` 用 `"tokenscope"` 保持 `tokenscope.exe` 进程名，`windows.displayName` 用 `"TokenScope"` 保持界面与注册表展示名）：

```json
{
  "name": "tokenscope",
  "identifier": "io.github.ywltby.tokenscope",
  "version": "0.10.2",
  "devUrl": "http://localhost:1420",
  "devCommand": "pnpm --dir frontend dev",
  "buildCommand": "pnpm --dir frontend build",
  "frontendDist": "frontend/dist",
  "bindings": "frontend/src/lib/mygo.generated.ts",
  "icon": "resources/icon.png",
  "resources": ["docs/terms.md"],
  "i18n": { "dir": "locales", "source": "zh-Hans" },
  "windows": {
    "displayName": "TokenScope",
    "installDirName": "TokenScope",
    "installerInclude": "build/installer.nsh"
  }
}
```

3. 创建 `locales/zh-Hans.json` 与 `locales/en.json`（声明 `mygo.appName`、`mygo.appDescription`，驱动 MyGo NSIS 自动内置简中与英文）。
4. 创建 `internal/core/persistentformat/format.go`：

```go
package persistentformat

import "encoding/json"

type Format struct {
	CacheSchema      string `json:"cache_schema"`
	HistorySchema    string `json:"history_schema"`
	ParserRevision   string `json:"parser_revision"`
	IdentityRevision string `json:"identity_revision"`
	PricingIndex     string `json:"pricing_index"`
	SettingsFormat   string `json:"settings_format"`
}

func Current() Format {
	return Format{
		CacheSchema:      "12",
		HistorySchema:    "6",
		ParserRevision:   "3",
		IdentityRevision: "1",
		PricingIndex:     "11",
		SettingsFormat:   "4",
	}
}

func (f Format) ToJSON() string {
	b, err := json.Marshal(f)
	if err != nil {
		panic(err)
	}
	return string(b)
}
```
（后续 Task 7/Task 13 落地对应模块后，常量统一改由 `cache.SchemaVersion`、`history.SchemaVersion` 等真实常量直接引用，不复制字面量。）

**Step 4: Run test to verify it passes**

Run:
```powershell
go test ./internal/core/persistentformat -v
```
Expected: PASS (`TestPersistentFormatJSONKeysAndOrder`)

**Step 5: Commit**

```powershell
git add go.mod go.sum mygo.json locales/zh-Hans.json locales/en.json internal/core/persistentformat/format.go internal/core/persistentformat/format_test.go
git commit -m "chore(go): 初始化 Go 模块、mygo.json 与持久格式指纹包`n`n建立 Go 1.27+ 与 MyGo v0.11.1 基础模块结构，对齐六项持久格式指纹契约与双语打包元数据，不改动既有 Rust 构建。"
```

---

#### Task 2: SQLite 驱动能力与性能 PoC 门禁（`ncruces/go-sqlite3`）

**Files:**
- Create: `internal/core/sqliteengine/engine.go`
- Test: `internal/core/sqliteengine/engine_test.go`
- Ref: [sqlite_snapshot.rs](../../../crates/tokenscope-core/src/source/antigravity_cli/sqlite_snapshot.rs)

**Step 1: Write the failing test**

编写覆盖 TokenScope 全部 5 项高阶 SQLite 能力的红测试 + 10 万行写入/查询性能基准测试：

```go
// internal/core/sqliteengine/engine_test.go
package sqliteengine_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
)

func TestEngineCapabilities_DeserializeVacuumAndFrozenTx(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "history.db")
	db, err := sqliteengine.OpenReadWrite(dbPath, 5*time.Second)
	if err != nil {
		t.Fatalf("open rw: %v", err)
	}
	defer db.Close()

	if err := db.Exec(`CREATE TABLE t(id INTEGER PRIMARY KEY, v TEXT); INSERT INTO t VALUES (1, 'a');`); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// 1) VACUUM INTO 纠错备份能力
	backupPath := filepath.Join(dir, "history.db.correction-backup-test")
	if err := db.VacuumInto(backupPath); err != nil {
		t.Fatalf("vacuum into: %v", err)
	}

	// 2) 冻结只读事务隔离：写连接提交新行后，旧只读事务仍只能看到 1 行
	ro, err := sqliteengine.OpenReadOnly(dbPath, 5*time.Second)
	if err != nil {
		t.Fatalf("open ro: %v", err)
	}
	defer ro.Close()
	snap, err := ro.BeginFrozenRead()
	if err != nil {
		t.Fatalf("begin frozen read: %v", err)
	}
	defer snap.Close()
	if got := snap.MustCount(t, `SELECT COUNT(*) FROM t`); got != 1 {
		t.Fatalf("frozen count before write = %d, want 1", got)
	}
	if err := db.Exec(`INSERT INTO t VALUES (2, 'b');`); err != nil {
		t.Fatalf("concurrent insert: %v", err)
	}
	if got := snap.MustCount(t, `SELECT COUNT(*) FROM t`); got != 1 {
		t.Fatalf("frozen count after write = %d, want 1", got)
	}

	// 3) 纯内存只读反序列化 + 禁用 TRUSTED_SCHEMA / ENABLE_VIEW
	raw, err := os.ReadFile(backupPath)
	if err != nil {
		t.Fatalf("read backup bytes: %v", err)
	}
	mem, err := sqliteengine.OpenDeserializedReadOnly(raw)
	if err != nil {
		t.Fatalf("deserialize ro: %v", err)
	}
	defer mem.Close()
	if got := mem.MustCount(t, `SELECT COUNT(*) FROM t`); got != 1 {
		t.Fatalf("deserialized count = %d, want 1", got)
	}
	if err := mem.Exec(`INSERT INTO t VALUES (3, 'c')`); err == nil {
		t.Fatalf("deserialized readonly db unexpectedly allowed write")
	}
}
```

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/core/sqliteengine -v
```
Expected: FAIL with package not found / undefined symbols

**Step 3: Write minimal implementation**

引入 `github.com/ncruces/go-sqlite3` 与 `github.com/ncruces/go-sqlite3/embed`，在 `internal/core/sqliteengine/engine.go` 中实现：
- `OpenReadWrite(path, busyTimeout)`：设 `PRAGMA journal_mode=WAL`、`PRAGMA busy_timeout`、`PRAGMA foreign_keys=ON`；
- `OpenReadOnly(path, busyTimeout)`：`sqlite3.OPEN_READONLY` + `PRAGMA query_only=ON`；
- `BeginFrozenRead()`：执行 `BEGIN DEFERRED` + 立即执行一条轻量只读查询（`SELECT 1 FROM sqlite_master LIMIT 1`）强制锁定当前 WAL 读快照；
- `VacuumInto(dst)`：参数化执行 `VACUUM INTO ?`；
- `OpenDeserializedReadOnly(image []byte)`：打开 `:memory:`，调用 `conn.Config(sqlite3.DBCONFIG_TRUSTED_SCHEMA, false)`、`conn.Config(sqlite3.DBCONFIG_ENABLE_VIEW, false)`、`PRAGMA temp_store=MEMORY`，再调用 `conn.Deserialize("main", image, sqlite3.DESERIALIZE_READONLY)`。
- 同步补充 `BenchmarkHistory100kRows`（插入 100,000 行模拟请求 + 全表分组扫描 + 统计 `runtime.MemStats`）。

**Step 4: Run test and benchmark to verify gate**

Run:
```powershell
$env:CGO_ENABLED = "0"
go test -v ./internal/core/sqliteengine
go test -bench=BenchmarkHistory100kRows -benchmem ./internal/core/sqliteengine
```
Expected: PASS；且 10 万行热扫描 `< 500ms`、单连接额外内存 `< 32 MiB`。
> **门禁回退条件**：若 `ncruces/go-sqlite3` 无法满足上述耗时或内存预算，立即以同一套 `engine_test.go` 对比 `modernc.org/sqlite` 或 `mattn/go-sqlite3`（`CGO_ENABLED=1`），确认驱动选型后再进入 Task 3。

**Step 5: Commit**

```powershell
git add go.mod go.sum internal/core/sqliteengine/engine.go internal/core/sqliteengine/engine_test.go
git commit -m "feat(storage): 封装纯 Go SQLite 引擎并验证反序列化与冻结快照能力`n`n引入 ncruces/go-sqlite3 并在 CGO_ENABLED=0 下验证 VACUUM INTO、只读冻结事务、内存只读反序列化与安全 DBCONFIG 开关，完成 10 万行读写性能门禁。"
```

---

#### Task 3: MyGo Windows 桌面壳最小 PoC（WebView2 CDP、CSP 与暗黑标题栏）

**Files:**
- Create: `internal/shell/csp/handler.go`
- Test: `internal/shell/csp/handler_test.go`
- Create: `cmd/tokenscope/main.go`（最小可启动 PoC）
- Ref: [acceptance.rs](../../../src-tauri/src/acceptance.rs), [tauri.conf.json](../../../src-tauri/tauri.conf.json)

**Step 1: Write the failing test**

验证 `csp.Wrap` 对 `mygo://localhost` 的 HTML 响应严格附加生产 CSP 头，且验收探针模式下仅向同源 `/` 或 `/index.html` 注入 `/__acceptance_csp.js` 而不放宽 CSP：

```go
// internal/shell/csp/handler_test.go
package csp_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/ywltby/tokenscope/internal/shell/csp"
)

func TestWrapInjectsStrictProductionCSP(t *testing.T) {
	fsys := fstest.MapFS{
		"index.html": {Data: []byte("<!doctype html><html><body>app</body></html>")},
	}
	h := csp.Wrap(fsys, csp.Options{AcceptanceProbe: false})
	req := httptest.NewRequest(http.MethodGet, "http://mygo.localhost/", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	gotCSP := rec.Header().Get("Content-Security-Policy")
	if !strings.Contains(gotCSP, "script-src 'self'") || !strings.Contains(gotCSP, "object-src 'none'") {
		t.Fatalf("unexpected CSP header: %q", gotCSP)
	}
	if strings.Contains(rec.Body.String(), "__acceptance_csp.js") {
		t.Fatalf("production response must not include acceptance probe")
	}
}

func TestWrapAcceptanceProbePreservesCSP(t *testing.T) {
	fsys := fstest.MapFS{
		"index.html": {Data: []byte("<!doctype html><html><body>app</body></html>")},
	}
	h := csp.Wrap(fsys, csp.Options{AcceptanceProbe: true})
	req := httptest.NewRequest(http.MethodGet, "http://mygo.localhost/", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if !strings.Contains(rec.Body.String(), `<script src="/__acceptance_csp.js" defer></script>`) {
		t.Fatalf("expected acceptance probe script tag")
	}
	if !strings.Contains(rec.Header().Get("Content-Security-Policy"), "script-src 'self'") {
		t.Fatalf("probe must not relax CSP")
	}
}
```

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/shell/csp -v
```
Expected: FAIL with package not found

**Step 3: Write minimal implementation**

实现 `internal/shell/csp/handler.go`（与 [tauri.conf.json](../../../src-tauri/tauri.conf.json) 与 [acceptance.rs](../../../src-tauri/src/acceptance.rs) 完全等价的 CSP 策略与同源探针脚本），并编写最小 `cmd/tokenscope/main.go` 验证：
- `CGO_ENABLED=0 go build ./cmd/tokenscope` 编译通过；
- 设置 `WEBVIEW2_USER_DATA_FOLDER=<temp>` 与 `WEBVIEW2_ADDITIONAL_BROWSER_ARGUMENTS=--remote-debugging-port=9449` 启动后，通过 `http://127.0.0.1:9449/json/list` 能发现 `http://mygo.localhost/` 页面目标（确认 Playwright CDP 验收路径畅通）；
- `mygo.Theme.SetSource(mygo.ThemeDark)` / `ThemeLight` / `ThemeSystem` 正确联动 Windows 原生标题栏。

**Step 4: Run test to verify it passes**

Run:
```powershell
$env:CGO_ENABLED = "0"
go test -v ./internal/shell/csp
go build ./cmd/tokenscope
```
Expected: PASS 且生成零报错单文件可执行程序。

**Step 5: Commit**

```powershell
git add internal/shell/csp/handler.go internal/shell/csp/handler_test.go cmd/tokenscope/main.go
git commit -m "feat(shell): 验证 MyGo 协议 CSP 包装器与最小桌面入口`n`n完成 mygo://localhost 严格 CSP 响应头与验收探针单测，验证纯 Go 无 CGO 构建与 WebView2 CDP 调试参数可用性。"
```

---

### Phase 1：核心基础层与统一历史库

#### Task 4: 核心数据模型、`BigUint` 与受检算术（SF08）

**Files:**
- Create: `internal/core/bigint/biguint.go`
- Test: `internal/core/bigint/biguint_test.go`
- Create: `internal/core/model/model.go`
- Test: `internal/core/model/model_test.go`
- Ref: `crates/tokenscope-core/src/bigint.rs`, `crates/tokenscope-core/src/model.rs`, `crates/tokenscope-core/tests/token_overflow_contract.rs`

**Step 1: Write the failing test**

覆盖三项关键不变量：① `BigUint` `≤ 2^53 - 1` 序列化为 JSON 数字、`> 2^53 - 1` 为十进制字符串且双向往返无损；② `CheckedAddU64` 溢出返回显式错误而非静默回绕；③ 五个 `AgentKind` 字符串枚举（`claude-code`、`codex`、`workbuddy`、`workbuddy-ai`、`antigravity-cli`）与 `UsageEvent.ValidateBuckets()`：

```go
// internal/core/bigint/biguint_test.go
package bigint_test

import (
	"encoding/json"
	"math"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/bigint"
)

func TestBigUintJSONSafeIntBoundary(t *testing.T) {
	safe := bigint.FromUint64((1 << 53) - 1)
	b, err := json.Marshal(safe)
	if err != nil || string(b) != "9007199254740991" {
		t.Fatalf("safe int marshal = %s, err = %v", b, err)
	}
	unsafe := bigint.FromUint64(1 << 53)
	b, err = json.Marshal(unsafe)
	if err != nil || string(b) != `"9007199254740992"` {
		t.Fatalf("unsafe int marshal = %s, err = %v", b, err)
	}
	huge := bigint.FromUint64(math.MaxUint64).AddUint64(10)
	b, err = json.Marshal(huge)
	if err != nil || string(b) != `"18446744073709551625"` {
		t.Fatalf("huge marshal = %s, err = %v", b, err)
	}
	var roundtrip bigint.BigUint
	if err := json.Unmarshal(b, &roundtrip); err != nil || roundtrip.String() != huge.String() {
		t.Fatalf("roundtrip = %s, err = %v", roundtrip.String(), err)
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

- `internal/core/bigint/biguint.go`：封装 `small uint64` 快路径 + `*big.Int` 慢路径（对齐 Rust `Small(u64)` 零分配特性与 `HeapBytes()` 预算统计），实现 `MarshalJSON` / `UnmarshalJSON` / `ParseDecimal` / `Add` / `AddUint64` / `Cmp`。
- `internal/core/model/model.go`：定义 `AgentKind`（含 `AllAgents`、`ParseAgent`、`DisplayName`）、`UnknownModel = "unknown"`、`UnknownProject = "(未知)"`、`CheckedAddU64`、`TokenCounts`、`BigTokenCounts`、`UsageEvent`、`ValidateBuckets()` 与 `NativeIdentity()`。

**Step 4: Run test to verify it passes**

Run:
```powershell
go test -race ./internal/core/bigint ./internal/core/model -v
```
Expected: PASS

**Step 5: Commit**

```powershell
git add internal/core/bigint/ internal/core/model/
git commit -m "feat(core): 实现 BigUint 安全 JSON 编解码、受检算术与统一事件模型`n`n对齐 Rust bigint.rs 与 model.rs 契约，覆盖五应用枚举、四桶受检溢出保护与 2^53-1 安全整数序列化边界。"
```

---

#### Task 5: 时区（`time/tzdata`）、`jiff compatible` DST 消歧与四组互斥时间范围

**Files:**
- Create: `internal/core/timeutil/timeutil.go`
- Test: `internal/core/timeutil/timeutil_test.go`
- Ref: `crates/tokenscope-core/src/aggregate.rs`, `crates/tokenscope-core/tests/query_time_range.rs`

**Step 1: Write the failing test**

覆盖三组易错边界：① `America/New_York` 春季前拨缺口（`2026-03-08 02:30` 按 `jiff compatible` 前推至 `03:30 EDT`）与秋季回拨重叠（`2026-11-01 01:30` 取首次出现 `01:30 EDT`）；② 四组互斥参数（`days`、`from/to`、`rolling_hours=24`、`start_at + end_at/until_now`）的互斥校验与整日对齐归入自然日模式；③ 两种受限模式排除晚于 `as_of` 的记录，「全部时间」不截断：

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
	// 春季跳时 02:00 -> 03:00：02:30 缺口按 jiff compatible 推到 03:30-04:00
	gap, err := timeutil.ResolveLocalCompatible(loc, 2026, 3, 8, 2, 30)
	if err != nil {
		t.Fatalf("gap: %v", err)
	}
	if want := "2026-03-08T03:30:00-04:00"; gap.Format(time.RFC3339) != want {
		t.Fatalf("gap = %s, want %s", gap.Format(time.RFC3339), want)
	}
	// 秋季回拨 02:00 -> 01:00：01:30 重叠按 jiff compatible 取首次出现（-04:00）
	fold, err := timeutil.ResolveLocalCompatible(loc, 2026, 11, 1, 1, 30)
	if err != nil {
		t.Fatalf("fold: %v", err)
	}
	if want := "2026-11-01T01:30:00-04:00"; fold.Format(time.RFC3339) != want {
		t.Fatalf("fold = %s, want %s", fold.Format(time.RFC3339), want)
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

在 `internal/core/timeutil/timeutil.go` 中 `import _ "time/tzdata"`（Windows 零外部 tzdata 依赖），实现：
- `LoadLocation(name)`（支持 `"local"` 与 IANA 时区名，默认 `"Asia/Shanghai"`）；
- `ResolveLocalCompatible(loc, year, month, day, hour, minute)`：基于前后窗口偏移探测，精确还原 `jiff::tz::Disambiguation::Compatible`（缺口加回跳差值、重叠选早偏移）；
- `ResolveQueryRange(params, loc, asOf)`：严格校验四组互斥时间参数、自定义整日对齐归入自然日模式、输出闭区间自然日范围或半开 `[start, end_exclusive)` 时刻范围及前端冻结展示 `Range`。

**Step 4: Run test to verify it passes**

Run:
```powershell
go test -race ./internal/core/timeutil -v
```
Expected: PASS

**Step 5: Commit**

```powershell
git add internal/core/timeutil/
git commit -m "feat(core): 实现内嵌 tzdata、compatible DST 消歧与时间范围解析`n`n内嵌 IANA 时区库并精确复刻 jiff compatible 消歧规则，支持四组互斥时间参数与 as_of 冻结截断语义。"
```

---

#### Task 6: 原子文件、验收隔离根保护、滚动日志与 `settings.toml` v4 事务锁

**Files:**
- Create: `internal/core/fsutil/fsutil.go`, `internal/core/fsutil/fsutil_windows.go`
- Create: `internal/core/acceptance/acceptance.go`, `internal/core/acceptance/trace.go`
- Create: `internal/core/logging/logging.go`
- Create: `internal/core/settings/settings.go`
- Test: `internal/core/acceptance/acceptance_test.go`, `internal/core/settings/settings_test.go`, `internal/core/logging/logging_test.go`
- Ref: `crates/tokenscope-core/src/{fsutil,acceptance,acceptance_trace,logging,settings}.rs`, `crates/tokenscope-core/tests/settings_transactions.rs`, `crates/tokenscope-core/tests/logging_startup.rs`

**Step 1: Write the failing test**

编写三组核心红测试：① 验收隔离根校验拒绝真实 `.tokenscope` / `.claude` / `.codex` / `.cc-switch` / `.workbuddy` / `.workbuddy-ai` / `.gemini/antigravity-cli`（含祖先、子目录、Windows 联接与硬链接 `nlink > 1`）；② `settings.Update` 并发读改写互斥串行、原子替换不产生半写文件、旧 v1 `dir` 自动迁为 `additional_paths` 并开启 `auto_discover`；③ 日志目录不可写时降级 `stderr` 且返回可观测诊断状态不 panic。

```go
// internal/core/settings/settings_test.go
package settings_test

import (
	"path/filepath"
	"sync"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/settings"
)

func TestSettingsUpdateIsTransactionalAndPreservesConcurrentFields(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.toml")
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		if _, err := settings.Update(path, func(s *settings.Settings) error {
			s.Timezone = "UTC"
			return nil
		}); err != nil {
			t.Errorf("set tz: %v", err)
		}
	}()
	go func() {
		defer wg.Done()
		if _, err := settings.Update(path, func(s *settings.Settings) error {
			s.Language = "en-US"
			return nil
		}); err != nil {
			t.Errorf("set lang: %v", err)
		}
	}()
	wg.Wait()

	got, err := settings.Load(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if got.Timezone != "UTC" || got.Language != "en-US" {
		t.Fatalf("lost concurrent update: %+v", got)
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

- `fsutil`：同目录临时文件 + `Sync` + Windows `MoveFileExW(MOVEFILE_REPLACE_EXISTING|MOVEFILE_WRITE_THROUGH)` 原子替换；基于 `golang.org/x/sys/windows` 的 `IsReparsePoint` 与 `FileLinkCount`。
- `acceptance`：完整复刻 7 个受保护目录预检、不跟随链接遍历已有树拦截重解析点与 `nlink > 1`、延迟到通过校验后才创建目录与写 `acceptance-trace.jsonl`；普通构建提供零开销 no-op 路径。
- `logging`：每日滚动 `~/.tokenscope/logs/tokenscope-gui.YYYY-MM-DD.log`，失败降级 stderr 并保留 `LogInitStatus{State, Dir, Message}`。
- `settings`：使用 `github.com/BurntSushi/toml` 完整对齐 `SETTINGS_FORMAT_REVISION = 4`、`PRIVACY_POLICY_REVISION = 5`、五应用 `AgentSources`、`close_action`、`timezone`、`collect_interval_secs`、`language`、v1 `dir` 自动迁移与进程内按规范路径分片的互斥写锁。

**Step 4: Run test to verify it passes**

Run:
```powershell
go test -race ./internal/core/fsutil ./internal/core/acceptance ./internal/core/logging ./internal/core/settings -v
```
Expected: PASS

**Step 5: Commit**

```powershell
git add internal/core/fsutil/ internal/core/acceptance/ internal/core/logging/ internal/core/settings/ go.mod go.sum
git commit -m "feat(core): 实现原子写、验收根安全预检、滚动日志与设置事务`n`n移植 fsutil、acceptance 写前防逃逸与硬链接检查、按日滚动降级日志及 settings.toml v4 读改写事务锁。"
```

---

#### Task 7: 旧 `cache.db` 只读迁移、`history.db`（v1→v6）与 `cmd/print-persistent-formats`

**Files:**
- Create: `internal/core/cache/legacy.go`
- Create: `internal/core/history/schema.go`, `internal/core/history/history.go`, `internal/core/history/migrate.go`, `internal/core/history/correction.go`
- Create: `cmd/print-persistent-formats/main.go`
- Modify: `internal/core/persistentformat/format.go`（改为直接引用各包真实常量）
- Test: `internal/core/history/history_test.go`, `internal/core/history/migrate_test.go`, `internal/core/cache/legacy_test.go`
- Ref: `crates/tokenscope-core/src/{cache,history,retry}.rs`, `crates/tokenscope-core/tests/{history_migration,history_storage,correction_backup_policy}.rs`, [inspect_history.py](../../../scripts/inspect_history.py)

**Step 1: Write the failing test**

编写直接加载仓库既有真实升级夹具的红测试：① 用 `scripts/make_legacy_cache.py` 构造 v10 `cache.db`，验证首次迁移产出 3 条事实、源 `cache.db` 零修改且重复打开幂等；② 构造 v1、v2、v5 旧版 `history.db`，验证自动创建 `history.db.backup-v<old>`、升级至 `PRAGMA user_version = 6`、初始化 `event_file_observations` 与 `meta('max_event_id')`；③ 验证拒绝未知更高版本（`user_version = 99`）且保留原文件不被破坏；④ 验证删除最大 `id` 后再插入新事件不复用已发布 `row_id`：

```go
// internal/core/history/migrate_test.go
package history_test

import (
	"path/filepath"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/history"
)

func TestOpenRejectsUnknownFutureSchemaWithoutDestroyingFile(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "history.db")
	seedSchemaVersion(t, dbPath, 99)

	if _, err := history.Open(dbPath); err == nil {
		t.Fatalf("expected future schema version 99 to fail")
	}
	if got := readUserVersion(t, dbPath); got != 99 {
		t.Fatalf("file was altered: user_version = %d, want 99", got)
	}
}
```

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/core/cache ./internal/core/history ./cmd/print-persistent-formats -v
```
Expected: FAIL with package not found

**Step 3: Write minimal implementation**

- `internal/core/cache/legacy.go`：以 `OpenReadOnly` 读取旧 `~/.tokenscope/cache.db`（支持 schema v3–v12），按 `ORIGIN_KIND_LEGACY_CACHE` 写入一次后记录 `history_meta.legacy_cache_migration = "done"`。
- `internal/core/history/`：完整移植 `history.rs`（5,298 行核心逻辑）：
  - `SchemaVersion = 6`、`ParserRevision = 3`、`IdentityRevision = 1`；
  - 并发打开绝对 deadline 重试（`CONCURRENT_INIT_RETRY_BUDGET` + `HISTORY_BUSY_TIMEOUT`）；
  - v1→v6 原子升级事务 + 升级前创建可读备份 `history.db.backup-v<old>`（同版本打开绝不新建备份）；
  - `usage_events`（十进制文本四桶 + `cache_write_5m/1h`）、`event_aliases`、`event_origins`、`source_files`、`ccs_daily_usage`、`import_runs`、`event_file_observations`、`history_meta`；
  - `WriteCollectedBatchWithRetractions`：单 `BEGIN IMMEDIATE` 事务原子提交正用量、Antigravity 显式退选、跨文件代表重算、三层项目防降级、`max_event_id` 高水位、`meta.generation` 与 `source_files` 指纹；
  - 纠错备份（`VACUUM INTO history.db.correction-backup-<UTC>`）先备份成功再执行 Claude 跨会话去重合并与 Codex 弱事实升级，失败整批回滚。
- `cmd/print-persistent-formats/main.go`：一行输出 `persistentformat.Current().ToJSON()`。

**Step 4: Run test and cross-check with Python verifier**

Run:
```powershell
go test -race ./internal/core/cache ./internal/core/history -v
go run ./cmd/print-persistent-formats
```
Expected: PASS；并且 `print-persistent-formats` 输出与 `cargo run --locked -p tokenscope --example print_persistent_formats` 逐字节一致。

**Step 5: Commit**

```powershell
git add internal/core/cache/ internal/core/history/ internal/core/persistentformat/ cmd/print-persistent-formats/
git commit -m "feat(history): 移植统一 SQLite 历史库 v1-v6、旧缓存迁移与格式指纹工具`n`n完整实现 history.db 结构迁移、升级与纠错备份、单事务退选与高水位行标识，并与既有 Python 核验脚本对齐。"
```

---

### Phase 2：来源发现与五大 Agent 适配器

#### Task 8: 跨工具项目路径规范化与多根来源发现层

**Files:**
- Create: `internal/core/source/projectpath/normalize.go`
- Create: `internal/core/source/discovery/discovery.go`
- Test: `internal/core/source/projectpath/normalize_test.go`
- Test: `internal/core/source/discovery/discovery_test.go`
- Ref: `crates/tokenscope-core/src/source/{project_path,discovery,mod}.rs`, `crates/tokenscope-core/tests/{project_path_normalization,source_discovery,source_overlap}.rs`

**Step 1: Write the failing test**

编写红测试覆盖：① Windows 盘符大小写、`\`/`/`、UNC 路径、`file:///C:/Users/%E9%A1%B9%E7%9B%AE` 一次百分号解码跨工具归一为同一项目 key；② 项目根分量前缀归并（`/test` → `/test/123/456` 归 `/test`，`/test` → `/test2` 切到 `/test2`，不做磁盘 IO）；③ 同应用嵌套根归并到最小规范化根，**跨应用相同或互为父子根双方标记冲突且本轮均不读取**：

```go
// internal/core/source/projectpath/normalize_test.go
package projectpath_test

import (
	"testing"

	"github.com/ywltby/tokenscope/internal/core/source/projectpath"
)

func TestCrossToolProjectPathEquivalenceAndRootTracking(t *testing.T) {
	a, ok := projectpath.Normalize(`C:\Users\Admin\Desktop\项目\tokenscope\`)
	if !ok {
		t.Fatal("failed to normalize windows path")
	}
	b, ok := projectpath.Normalize(`file:///c:/Users/Admin/Desktop/%E9%A1%B9%E7%9B%AE/tokenscope`)
	if !ok {
		t.Fatal("failed to normalize file uri")
	}
	if a != b {
		t.Fatalf("cross-tool mismatch: %q vs %q", a, b)
	}
	var tracker projectpath.RootTracker
	if got := tracker.Advance("/test"); got != "/test" {
		t.Fatalf("root 1 = %q", got)
	}
	if got := tracker.Advance("/test/123/456"); got != "/test" {
		t.Fatalf("subdir should stay in root, got %q", got)
	}
	if got := tracker.Advance("/test2"); got != "/test2" {
		t.Fatalf("sibling prefix must switch root, got %q", got)
	}
}
```

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/core/source/projectpath ./internal/core/source/discovery -v
```
Expected: FAIL with package not found

**Step 3: Write minimal implementation**

- `projectpath`：完整复刻 `project_path.rs`（Windows/POSIX/UNC/`file://` 规范化、兜底规则与 `RootTracker`）。
- `discovery`：完整复刻 `discovery.rs` 与 `DirVisitLedger`（固定候选集、启动环境变量快照 `CODEX_HOME`/`CLAUDE_CONFIG_DIR`、同应用最小根归并、跨应用父子/相等冲突双方拒读、手动追加校验拒绝主目录/相对路径/重叠/冲突）。

**Step 4: Run test to verify it passes**

Run:
```powershell
go test -race ./internal/core/source/projectpath ./internal/core/source/discovery -v
```
Expected: PASS

**Step 5: Commit**

```powershell
git add internal/core/source/projectpath/ internal/core/source/discovery/
git commit -m "feat(source): 实现跨工具项目路径规范化与多根来源发现层`n`n复刻 Windows/UNC/file URI 路径归一、按分量前缀归并状态机以及同应用重叠与跨应用冲突判定规则。"
```

---

#### Task 9: Claude Code 与 Codex 适配器

**Files:**
- Create: `internal/core/source/claude/claude.go`, `internal/core/source/claude/projects.go`
- Create: `internal/core/source/codex/codex.go`
- Test: `internal/core/source/claude/claude_test.go`, `internal/core/source/codex/codex_test.go`
- Ref: `crates/tokenscope-core/src/source/{claude,claude_projects,codex}.rs`, `crates/tokenscope-core/tests/{e2e_claude,e2e_codex,claude_project_mapping,claude_cross_session_dedupe,codex_request_identity,codex_parse_revision}.rs`

**Step 1: Write the failing test**

复用 `crates/tokenscope-core/tests/fixtures/claude/`、`fixtures/codex/`、`fixtures/project-path/` 编写三件套测试（路径发现、典型日志解析、畸形行跳过计 `bad_lines` 不 panic），并补测：① Claude `cache_creation` 5m/1h 分档、`claude-copy` 跨会话证据、手动根/`CLAUDE_CONFIG_DIR` 禁用 `~/.claude.json` 映射；② Codex v7 `token_usage_record` `(thread_id, response_id)` 强身份、不同响应同用量分别计入、压缩用量补计与旧格式弱指纹回退。

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/core/source/claude ./internal/core/source/codex -v
```
Expected: FAIL with package not found

**Step 3: Write minimal implementation**

- `claude`：流式 `bufio.Reader` 读大行 JSONL（避免 `bufio.Scanner` 64KB 截断上限）、严格使用 `encoding/json` 解析、按行序推进 `RootTracker`（排除 sidechain）、提取 `(session_id, message.id)` 与 `claude-copy` 证据、`cache_creation` 5m/1h 分档。
- `codex`：支持 `sessions/` 与 `archived_sessions/` 成对发现、解析 `session_meta` / `turn_context` / `token_usage_record` / `token_count` / 压缩调用事件，生成 `codex-response` 强别名或保守弱重播指纹。

**Step 4: Run test to verify it passes**

Run:
```powershell
go test -race ./internal/core/source/claude ./internal/core/source/codex -v
```
Expected: PASS

**Step 5: Commit**

```powershell
git add internal/core/source/claude/ internal/core/source/codex/
git commit -m "feat(source): 移植 Claude Code 与 Codex 会话日志适配器`n`n覆盖 5m/1h 缓存写分档、跨会话复制证据、~/.claude.json 正向映射、Codex v7 强响应身份与压缩补计。"
```

---

#### Task 10: WorkBuddy（国内版 & 国际版）适配器

**Files:**
- Create: `internal/core/source/workbuddy/workbuddy.go`
- Test: `internal/core/source/workbuddy/workbuddy_test.go`
- Ref: `crates/tokenscope-core/src/source/workbuddy.rs`, `crates/tokenscope-core/tests/{workbuddy_source,workbuddy_app_identity}.rs`

**Step 1: Write the failing test**

复用 `crates/tokenscope-core/tests/fixtures/workbuddy/` 编写三件套测试，严格断言：只扫 `projects/**/*.jsonl`（忽略 `.file-rollback.ndjson`、`.meta.json`、`tool-results/`、`workbuddy.db`）；仅读 `rawUsage`；`input = prompt - cached`（`prompt_tokens_details.cached_tokens` 优先，缺失回退 `prompt_cache_hit_tokens`）；输出不叠加 reasoning；`status: incomplete` 与缺 `messageId` 行跳过；国内版（`workbuddy`）与国际版（`workbuddy-ai`）身份完全隔离。

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/core/source/workbuddy -v
```
Expected: FAIL with package not found

**Step 3: Write minimal implementation**

实现 `internal/core/source/workbuddy/workbuddy.go`（同时服务 `AgentWorkBuddy` 与 `AgentWorkBuddyAI`，分别绑定 `~/.workbuddy` 与 `~/.workbuddy-ai` 默认根）。

**Step 4: Run test to verify it passes**

Run:
```powershell
go test -race ./internal/core/source/workbuddy -v
```
Expected: PASS

**Step 5: Commit**

```powershell
git add internal/core/source/workbuddy/
git commit -m "feat(source): 移植 WorkBuddy 国内版与国际版适配器`n`n按 WB03/WB09 规范只读 projects JSONL 与 rawUsage 容器，保持两版本独立应用身份与 OpenAI 桶减法口径。"
```

---

#### Task 11: Antigravity CLI 适配器（含 Win32 只读共享锁与纯内存 WAL 回放）

**Files:**
- Create: `internal/core/source/antigravity/adapter.go`
- Create: `internal/core/source/antigravity/sqlite_snapshot.go`
- Create: `internal/core/source/antigravity/sqlite_snapshot_windows.go`
- Create: `internal/core/source/antigravity/sqlite_snapshot_other.go`
- Create: `internal/core/source/antigravity/workspace.go`
- Create: `internal/core/source/antigravity/native_models.go`
- Test: `internal/core/source/antigravity/adapter_test.go`, `internal/core/source/antigravity/sqlite_snapshot_test.go`
- Ref: [sqlite_snapshot.rs](../../../crates/tokenscope-core/src/source/antigravity_cli/sqlite_snapshot.rs), `crates/tokenscope-core/src/source/antigravity_cli.rs`, `crates/tokenscope-core/tests/antigravity_cli_source.rs`

**Step 1: Write the failing test**

编写专项红测试覆盖：① 只发现 `brain/<conv_id>/.system_generated/logs/transcript.jsonl`（排除 `transcript_full.jsonl`、`chunks/`）；② `<USER_REQUEST>` 内伪造 `<USER_SETTINGS_CHANGE>` 不误触发模型切换；③ 写者未 checkpoint 留 `-wal` 且无 `-shm` 时，Windows `FILE_SHARE_READ` 读取最新工作区且源目录零新增文件、字节与 mtime 零变化；④ 活跃写者持柄或损坏 WAL 帧立即返 `Unusable`；⑤ 同 `step_index` 合法全零终值产出显式退选标记；⑥ 会话库补模型只为转写缺模型的候选步骤按受保护只读内存快照补值。

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/core/source/antigravity -v
```
Expected: FAIL with package not found

**Step 3: Write minimal implementation**

- `sqlite_snapshot_windows.go`：经 `golang.org/x/sys/windows` 实现 `CreateFile(..., FILE_SHARE_READ, ..., FILE_FLAG_OPEN_REPARSE_POINT)`、`GetFileInformationByHandle` 校验常规单链接文件（`NumberOfLinks == 1`）、共享冲突 `[50ms, 150ms]` 退避探测（探测句柄 `DesiredAccess = 0` 不读字节）、双重 64 MiB 上限读取 `db` 与 `-wal` 并立即关闭全部句柄。
- `sqlite_snapshot.go`：纯内存实现 SQLite 官方 WAL 头校验与三分类帧重放（旧代残留截断 / 未提交尾帧忽略 / 同代帧校验和失败立即报 `Unusable`），改写头字节 18–19 后交由 `sqliteengine.OpenDeserializedReadOnly` 查询受限列。
- `adapter.go` / `workspace.go` / `native_models.go`：单次读入计算 `content_sha256`、`step_index` 文件内收敛、`PLANNER_RESPONSE|MODEL|DONE` 与带 token `CHECKPOINT|SYSTEM|DONE` 准入、FRESH 四桶、强身份 `antigravity-cli-step` 与冻结映射修订缓存。

**Step 4: Run test to verify it passes**

Run:
```powershell
go test -race ./internal/core/source/antigravity -v
```
Expected: PASS

**Step 5: Commit**

```powershell
git add internal/core/source/antigravity/
git commit -m "feat(source): 移植 Antigravity CLI 适配器与 Win32 受保护内存快照`n`n完整复刻 transcript 解析、内容指纹、全零终值退选、FILE_SHARE_READ 写保护、WAL 字节回放与内存只读 SQLite 反序列化。"
```

---

### Phase 3：模型身份、三来源计价、CCS 导入与查询管线

#### Task 12: 模型结构身份、跨渠道别名与内嵌规范展示名目录

**Files:**
- Create: `internal/core/modelid/identity.go`
- Create: `internal/core/catalog/catalog.go`
- Create: `internal/core/catalog/model_display_catalog.json`（从 `crates/tokenscope-core/data/model_display_catalog.json` 复制，迁移完成后由 Go 目录独占）
- Test: `internal/core/modelid/identity_test.go`, `internal/core/catalog/catalog_test.go`
- Ref: `crates/tokenscope-core/src/{model_identity,model_display}.rs`, `crates/tokenscope-core/src/pricing/model_stats.rs`, `crates/tokenscope-core/tests/{model_identity_contract,model_display_name_catalog,confirmed_model_stats}.rs`

**Step 1: Write the failing test**

覆盖：`claude-opus-5-5` / `claude-opus-5.5` / `Claude_Opus_5_5` 同归一为 `claudeopus55`；保留 `/` 渠道与 `:` 变体；`CONFIRMED_MODEL_ALIASES` 优先；隐式同末段自 ID 不构成跨源身份冲突（回归 `DN-C18`）；`model_stats_key` 与 `canonical_identity_key` 严格分离；Antigravity `unknown` 不借名。

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/core/modelid ./internal/core/catalog -v
```
Expected: FAIL with package not found

**Step 3: Write minimal implementation**

实现 `modelid.Parse` / `IdentityKey` / `MatchKey` / `ModelStatsKey`，使用 `//go:embed model_display_catalog.json` 嵌入规范目录并完整复刻 `model_display.rs` 的双源可信选名与 `OrBareMatch{Explicit}` 判定。

**Step 4: Run test to verify it passes**

Run:
```powershell
go test -race ./internal/core/modelid ./internal/core/catalog -v
```
Expected: PASS

**Step 5: Commit**

```powershell
git add internal/core/modelid/ internal/core/catalog/
git commit -m "feat(model): 实现模型等价身份、统计分组键与内嵌展示名目录`n`n使用 go:embed 嵌入规范展示名目录并复刻跨渠道可信选名规则，严格隔离统计分组键与计价/覆盖身份键。"
```

---

#### Task 13: 双线上价格源同步、三来源独立候选计价与日汇总凸包择价

**Files:**
- Create: `internal/core/openrouter/openrouter.go`
- Create: `internal/core/modelsdev/modelsdev.go`
- Create: `internal/core/pricing/pricing.go`
- Create: `internal/core/pricing/external_toml.go`
- Create: `internal/core/pricing/rollup.go`
- Create: `internal/core/pricing/index.go`
- Test: `internal/core/pricing/pricing_test.go`, `internal/core/pricing/rollup_test.go`, `internal/core/openrouter/openrouter_test.go`, `internal/core/modelsdev/modelsdev_test.go`
- Ref: `crates/tokenscope-core/src/{openrouter,modelsdev,pricing,sync_diag}.rs`, `crates/tokenscope-core/src/pricing/rollup.rs`, `crates/tokenscope-core/tests/{model_name_equivalence,n18_cache_tier_pricing,rollup_rate_applicability,rollup_applicability_round6..11}.rs`

**Step 1: Write the failing test**

编写针对最复杂计价逻辑的红测试：① 无编译期内置价格（未收录返回 `nil`）；② 边界前缀回退（`opus55-20261010` 命中 `opus55`，`opus550` 与 `gpt-500` 不得误命中）；③ 三来源独立候选同池按最高费用择优（来源等级仅同价决胜）；④ 上下文分段、外置峰谷时间、Claude 5m/1h 分档与 OpenRouter 官方自证派生；⑤ 日汇总 `rollup.go`：DST 跨日真实绝对时间切分、逐分项可证明性、任意正配比线性可行性凸包择价（完整移植 round6–round11 全部反例）。

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/core/openrouter ./internal/core/modelsdev ./internal/core/pricing -v
```
Expected: FAIL with package not found

**Step 3: Write minimal implementation**

- `openrouter` / `modelsdev`：基于 `net/http.Transport{Proxy: http.ProxyFromEnvironment}` 实现在线同步、告警汇总（`sync_diag`）与快照校验/原子落盘。
- `pricing`：完整复刻外置 `pricing.toml`（单条非法逐条拒绝不拖垮整文件）、`model_policy`、缺缓存价按 0 估算独立标记、`pricing-index.json`（`IndexVersion = 11`）离线重建、`EstimateForAgent`（拦截 Antigravity `unknown`）与 `RetainedBytes()` 记账。
- `pricing/rollup.go`：复刻 `UnitProbe`、`Ledger`、`could_win` 与 `lp_max` 线性可行性求解器（使用精确 `math/big.Rat` 或与 Rust 等价的矩阵消元并由差分测试核验）。

**Step 4: Run test to verify it passes**

Run:
```powershell
go test -race ./internal/core/openrouter ./internal/core/modelsdev ./internal/core/pricing -v
```
Expected: PASS

**Step 5: Commit**

```powershell
git add internal/core/openrouter/ internal/core/modelsdev/ internal/core/pricing/
git commit -m "feat(pricing): 移植三来源独立候选计价引擎与日汇总可证明费率择价`n`n实现 OpenRouter 与 models.dev 同步、外置 pricing.toml、分段/峰谷/5m-1h 分档计价及 12 轮复核验证的日汇总凸包择价。"
```

---

#### Task 14: CCS 手动导入与去重子系统

**Files:**
- Create: `internal/core/dedupe/dedupe.go`
- Create: `internal/core/ccsimport/ccs.go`
- Test: `internal/core/dedupe/dedupe_test.go`, `internal/core/ccsimport/ccs_test.go`
- Ref: `crates/tokenscope-core/src/{dedupe,import/ccs}.rs`, `crates/tokenscope-core/tests/{ccs_import,ccs_rollup_coverage,ccs_rollup_source_selection,ccs_rollup_source_cost}.rs`

**Step 1: Write the failing test**

构造合成 `cc-switch.db`（使用 `scripts/make_ccs_fixture.py` 同构结构），编写红测试验证：只读一致事务打开（绝不修改源库）、预览生成 `plan_id`、确认提交与已有原生事实求并集并转移原生别名、重复导入第二次零增量、日汇总 A/B/C 类重叠覆盖不双计、丢弃清理暂存计划。

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/core/dedupe ./internal/core/ccsimport -v
```
Expected: FAIL with package not found

**Step 3: Write minimal implementation**

实现 `dedupe.DedupeEvents`（覆盖五应用强/弱身份、`claude-copy`、Antigravity 跨文件副观察透传）与 `ccsimport` 三步流（`Defaults` / `Preview` / `Commit` / `Discard`）。

**Step 4: Run test to verify it passes**

Run:
```powershell
go test -race ./internal/core/dedupe ./internal/core/ccsimport -v
```
Expected: PASS

**Step 5: Commit**

```powershell
git add internal/core/dedupe/ internal/core/ccsimport/
git commit -m "feat(import): 移植全局去重器与 CCS 只读手动导入三步流`n`n支持 cc-switch.db 只读预览、确认单批次并集提交与丢弃，完整保留别名转移与日汇总重叠覆盖规则。"
```

---

#### Task 15: 四维度聚合、不可变查询会话与串行采集管线

**Files:**
- Create: `internal/core/aggregate/aggregate.go`
- Create: `internal/core/collectionstatus/status.go`
- Create: `internal/core/query/query.go`
- Create: `internal/core/report/report.go`
- Test: `internal/core/aggregate/aggregate_test.go`, `internal/core/query/query_test.go`, `internal/core/report/report_test.go`
- Ref: `crates/tokenscope-core/src/{aggregate,collection_status,query,report}.rs`, `crates/tokenscope-core/tests/{query_snapshot_contract,query_memory_budget,filter_query_performance,model_alias_rollup_drilldown}.rs`

**Step 1: Write the failing test**

编写核心红测试覆盖：① 四维度聚合与合并费用（`total_cost_usd`、`cost_detail`、`source_cost_state`、`has_estimated_cost`）；② `query_begin` 生成 128 位随机命名空间并持有冻结只读事务，错会话或过期游标 v2 返回结构化 `query_expired`；③ 256 MiB 保留字节配额（`QuotaReservation`）超限时驱逐空闲会话或明确拒绝，会话释放后配额归零；④ 混合请求明细 + CCS 日汇总下钻稳定分页与 `EventRow.RowID`；⑤ 采集串行互斥与 `Trigger::Auto` 进度日志降级 `debug`。

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/core/aggregate ./internal/core/collectionstatus ./internal/core/query ./internal/core/report -v
```
Expected: FAIL with package not found

**Step 3: Write minimal implementation**

完整移植 `aggregate.rs`、`collection_status.rs`、`query.rs` 与 `report.rs`（含 `SourceStatus` 故障判定、`recent_collection` 缓存键、Antigravity 冻结映射贯穿、`view-cache.json` 存取与 `collect_all` 阶段耗时日志）。

**Step 4: Run test to verify it passes**

Run:
```powershell
go test -race ./internal/core/aggregate ./internal/core/collectionstatus ./internal/core/query ./internal/core/report -v
```
Expected: PASS

**Step 5: Commit**

```powershell
git add internal/core/aggregate/ internal/core/collectionstatus/ internal/core/query/ internal/core/report/
git commit -m "feat(query): 实现四维度聚合、冻结查询快照、内存配额与串行采集管线`n`n完整移植 query_begin/summary/events 不可变会话、游标 v2、256 MiB 保留预算、采集状态观测与串行采集编排。"
```

---

### Phase 4：Rust vs Go 黄金差分对账门禁

#### Task 16: 全量 86 套集成测试移植与双引擎黄金差分对账

**Files:**
- Create: `cmd/diff-harness/main.go`
- Create: `internal/core/integration_test/`（按领域归组移植原 `crates/tokenscope-core/tests/*.rs` 全部 86 文件核心断言）
- Test: `internal/core/integration_test/golden_differential_test.go`
- Ref: `crates/tokenscope-core/tests/golden_reconciliation.rs`, `crates/tokenscope-core/tests/review_regressions.rs`

**Step 1: Write the failing test**

编写双引擎差分测试 `golden_differential_test.go`：对同一批覆盖五应用、多根重叠/冲突、CCS 导入、三来源分段/峰谷/分档价格、跨日 DST 与旧库 v1→v6 迁移的合成工作区，分别运行现存 Rust 二进制与 Go 引擎，递归比对输出的 `SummaryReport`、`EventsPage`、`PricingView`、`SourceStatus`、`SourcePathRow` 与最终 `history.db` 逐行事实（浮点费用容差 `≤ 1e-12`，整数/字符串/键顺序/诊断键 100% 全等）。

**Step 2: Run test to verify baseline diffs**

Run:
```powershell
go test ./internal/core/integration_test -run TestGoldenDifferential -v
```
Expected: 捕获所有字段名、舍入、排序、边界或空值序列化差异（初期为 FAIL，逐项暴露）。

**Step 3: Fix every discrepancy until zero diff**

逐项修正 Go DTO JSON tag（`omitempty`、`null` vs `[]` 精确与 serde 一致）、排序键、时间格式化、边界错误码，并补齐原 86 个 Rust 集成测试的全部回归断言。

**Step 4: Run full core suite and isolated performance check**

Run:
```powershell
go test -race ./...
go test -tags acceptance -race ./...
```
Expected: 全部 Go 核心单测、集成测试与 Rust vs Go 黄金差分测试 **0 失败、0 偏差**；在隔离临时目录执行真实规模基准验证热查询与内存达标。

**Step 5: Commit**

```powershell
git add cmd/diff-harness/ internal/core/integration_test/
git commit -m "test(core): 建立 Rust vs Go 黄金差分对账并完成核心集成测试移植`n`n补齐原 86 套核心回归并验证双引擎在五应用采集、历史迁移、三来源计价与查询分页上的逐字段零偏差。"
```

---

### Phase 5：MyGo 桌面壳与前端薄桥接（路线 A）

#### Task 17: 隐私同意状态机（修订 5）与 `mygo.Intercept` 统一门禁

**Files:**
- Create: `internal/shell/privacy/privacy.go`
- Create: `internal/shell/privacy/docs_embed.go`（`//go:embed` 嵌入 `docs/privacy.md` 与 `docs/terms.md`）
- Create: `internal/shell/privacy/middleware.go`
- Test: `internal/shell/privacy/privacy_test.go`
- Ref: `src-tauri/src/privacy.rs`

**Step 1: Write the failing test**

编写严格隐私门禁红测试：① 枚举全部 36 个业务绑定方法名，在未同意态调用 `privacy.Middleware` 全部返回结构化拒绝错误且 `next` 零执行、隔离目录零文件写入；② 仅白名单方法（`Privacy.Bootstrap`、`Privacy.Accept`、`Privacy.ExitResolve`、`mygo:window.*`）允许通过；③ 并发双击 `Privacy.Accept` 只执行一次保存与单次业务初始化；④ 损坏 `settings.toml` 进入 `blocked_error` 且原文件字节不变；⑤ 修订 1–4 旧同意进入 `stale_revision` 阻断业务。

```go
// internal/shell/privacy/privacy_test.go
package privacy_test

import (
	"context"
	"testing"

	"github.com/egoist/mygo"
	"github.com/ywltby/tokenscope/internal/shell/privacy"
)

func TestMiddlewareBlocksEveryProtectedMethodBeforeConsent(t *testing.T) {
	gate := privacy.NewState()
	mw := gate.Middleware()
	for _, method := range privacy.ProtectedMethods {
		called := false
		_, err := mw(context.Background(), mygo.CallInfo{Method: method}, func(context.Context) (any, error) {
			called = true
			return "ok", nil
		})
		if err == nil || called {
			t.Fatalf("method %s was not blocked before consent (called=%v, err=%v)", method, called, err)
		}
	}
}
```

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/shell/privacy -v
```
Expected: FAIL with package not found

**Step 3: Write minimal implementation**

实现 `privacy.State` 状态机（`checking` / `needs_consent` / `stale_revision` / `blocked_error` / `ready`）、`Bootstrap` / `Accept` / `ExitResolve`、`ProtectedMethods` 完整清单以及注册给 `mygo.Intercept` 的统一守卫中间件（同时保留静态/反射测试断言：凡注册到 `mygo.Bind` 的非白名单导出方法必在 `ProtectedMethods` 清单中，防止后续新增方法绕过门禁）。

**Step 4: Run test to verify it passes**

Run:
```powershell
go test -race ./internal/shell/privacy -v
```
Expected: PASS

**Step 5: Commit**

```powershell
git add internal/shell/privacy/
git commit -m "feat(shell): 实现隐私同意状态机与 mygo.Intercept 统一门禁`n`n嵌入隐私政策与用户许可协议（修订 5），在同意前于 IPC 中间件统一拦截全部 36 个业务方法并保证零副作用。"
```

---

#### Task 18: 39 个 IPC 绑定服务、6 个事件与桌面原生生命周期（托盘/单实例/自启/窗口状态/验收构建）

**Files:**
- Create: `internal/shell/events/events.go`
- Create: `internal/shell/windowstate/windowstate.go`
- Create: `internal/shell/autostart/autostart.go`, `internal/shell/autostart/autostart_windows.go`, `internal/shell/autostart/shim.go`
- Create: `internal/shell/tray/tray.go`
- Create: `internal/shell/runtime/runtime.go`
- Create: `internal/shell/service/service.go`（含 39 个 IPC 方法与主题同步方法）
- Create: `cmd/tokenscope/acceptance_on.go`（`//go:build acceptance`）
- Create: `cmd/tokenscope/acceptance_off.go`（`//go:build !acceptance`）
- Modify: `cmd/tokenscope/main.go`
- Test: `internal/shell/windowstate/windowstate_test.go`, `internal/shell/autostart/autostart_test.go`, `internal/shell/service/service_test.go`, `cmd/tokenscope/acceptance_test.go`
- Ref: [lib.rs](../../../src-tauri/src/lib.rs), `src-tauri/src/commands.rs`, `src-tauri/src/window_state.rs`, [acceptance.rs](../../../src-tauri/src/acceptance.rs)

**Step 1: Write the failing test**

覆盖 5 组关键壳行为红测试：① `windowstate.RestorableOnAnyMonitor`（含多屏拔除屏外拒恢与极大 `1e300` JSON 值不溢出）；② `autostart` 生产态兼容读取并迁移旧 Tauri `Run\TokenScope` 注册表值、`acceptance` 态走 `autostart-state.json` shim 不触碰真实注册表；③ 关窗三态单飞协调（未同意强制走 `privacy-exit-requested`，已同意按 `close_action` 最小化/退出/发 `close-requested`，失败发 `close-action-failed`）；④ `acceptance` 构建缺失或非法 `TOKENSCOPE_ACCEPTANCE_ROOT` 直接失败；⑤ 全部 39 个 IPC 命令在 `service` 中一一映射并满足 `privacy` 门禁覆盖率 100%。

**Step 2: Run test to verify it fails**

Run:
```powershell
go test ./internal/shell/... ./cmd/tokenscope -v
go test -tags acceptance ./internal/shell/... ./cmd/tokenscope -v
```
Expected: FAIL with undefined packages/symbols

**Step 3: Write minimal implementation**

- `events`：用 `mygo.NewEvent[T]` 定义 6 个事件（`collection-status`、`usage-updated`、`close-requested`、`close-action-failed`、`window-visibility`、`privacy-exit-requested`）及原生主题变化事件 `native-theme-changed`。
- `tray`：封装 `mygo.NewTray`（左键恢复聚焦主窗口，右键双语菜单「显示窗口 / 退出」，`settings_set_language` 后动态更新菜单，增加创建后状态复核并向 `startup_diagnostics` 报告失败以规避 `#2123`）。
- `runtime`：同意后单次幂等业务初始化（日志、环境变量快照、恢复窗口位置、创建托盘、启动 5 秒+ 自适应后台采集循环、价格自动同步线程与窗口状态每秒脏写线程）。
- `cmd/tokenscope/main.go` + `acceptance_on/off.go`：
  - `acceptance` 构建在启动最早期验证 `TOKENSCOPE_ACCEPTANCE_ROOT`（失败 `os.Exit(2)`），将 identifier 设为 `io.github.ywltby.tokenscope.acceptance`，把 `WEBVIEW2_USER_DATA_FOLDER` 指到 `<root>/webview`，并输出 `[tokenscope-startup]` 阶段标记到 `stderr`；
  - 调用 `mygo.App.RequestSingleInstanceLock()` + `OnSecondInstance` 唤起主窗口；
  - 注册 `mygo.Intercept(privacyState.Middleware())`、`mygo.Protocol.Handle("mygo", csp.Wrap(...))` 与全部服务。

**Step 4: Run test to verify it passes**

Run:
```powershell
$env:CGO_ENABLED = "0"
go test -race ./internal/shell/... ./cmd/tokenscope -v
go test -tags acceptance -race ./internal/shell/... ./cmd/tokenscope -v
go build ./cmd/tokenscope
go build -tags acceptance ./cmd/tokenscope
```
Expected: PASS（普通构建与验收构建双绿）。

**Step 5: Commit**

```powershell
git add internal/shell/ cmd/tokenscope/
git commit -m "feat(shell): 完成 MyGo 桌面壳 39 个 IPC、事件、托盘、单实例与验收构建`n`n实现全部桌面生命周期与业务服务绑定，支持旧 Tauri 自启键兼容迁移与 -tags acceptance 隔离构建。"
```

---

#### Task 19: 前端薄桥接层 `bridge.ts` 替换 `@tauri-apps/api/*`

**Files:**
- Create: `frontend/src/lib/bridge.ts`
- Test: `frontend/src/lib/bridge.test.ts`
- Modify: `frontend/package.json`（移除 `@tauri-apps/api` 与 `@tauri-apps/cli`，添加 `mygo-runtime`）
- Modify（仅替换 import 与窗口主题同步）:
  - `frontend/src/App.vue`
  - `frontend/src/MainApp.vue`
  - `frontend/src/components/AboutPanel.vue`
  - `frontend/src/components/PricingStatusBanner.vue`
  - `frontend/src/composables/collectInterval.ts`
  - `frontend/src/composables/collectionStatus.ts`
  - `frontend/src/composables/timezone.ts`
  - `frontend/src/composables/useUsageQuery.ts`
  - `frontend/src/lib/i18n.ts`
  - `frontend/src/lib/viewSnapshot.ts`
  - `frontend/src/views/Settings.vue`
  - 对应 `*.test.ts` 中的 `vi.mock("@tauri-apps/...")` 统一切换为 `vi.mock("../lib/bridge")`
- Optional Modify: `frontend/src/composables/theme.ts`, `frontend/src/composables/tokenColors.ts`（将主题偏好与四桶颜色持久化接入后端 `settings.toml`，消除 `http://tauri.localhost` → `http://mygo.localhost` Origin 变更导致的偏好丢失）

**Step 1: Write the failing test**

编写 `frontend/src/lib/bridge.test.ts`，验证：`bridge.invoke("query_begin", args)` 路由至 `window.mygo.call("API.QueryBegin", args)`、`bridge.listen("collection-status", cb)` 路由至 `window.mygo.on` 并返回清理函数、`isDesktopRuntime()` 检测 `window.mygo`、`getAppVersion()` 经 `mygo-runtime` 返回精确版本、`syncWindowTheme()` 调用绑定主题方法：

```ts
// frontend/src/lib/bridge.test.ts
import { describe, expect, it, vi, afterEach } from "vitest";
import { invoke, isDesktopRuntime, listen } from "./bridge";

describe("mygo desktop bridge", () => {
  afterEach(() => {
    delete (window as unknown as Record<string, unknown>).mygo;
  });

  it("detects desktop runtime via window.mygo and maps snake_case command", async () => {
    const call = vi.fn().mockResolvedValue({ ok: true });
    const off = vi.fn();
    const on = vi.fn().mockReturnValue(off);
    (window as unknown as Record<string, unknown>).mygo = { call, on };

    expect(isDesktopRuntime()).toBe(true);
    const res = await invoke("query_begin", { opts: { by: "day" } });
    expect(call).toHaveBeenCalledWith("API.QueryBegin", { opts: { by: "day" } });
    expect(res).toEqual({ ok: true });

    const unlisten = await listen("usage-updated", vi.fn());
    expect(on).toHaveBeenCalledWith("usage-updated", expect.any(Function));
    unlisten();
    expect(off).toHaveBeenCalledTimes(1);
  });
});
```

**Step 2: Run test to verify it fails**

Run:
```powershell
pnpm --dir frontend test -- src/lib/bridge.test.ts
```
Expected: FAIL with module `./bridge` not found

**Step 3: Write minimal implementation**

1. 创建 `frontend/src/lib/bridge.ts`（集中完成全部 39 个命令名到 Go 绑定方法的静态白名单映射、事件订阅封装、窗口可见性/主题同步封装与版本号读取）。
2. 将上述 11 个业务文件与单测文件切至 `bridge.ts`，确保全仓 `frontend/src` 零残留 `@tauri-apps` 与 `__TAURI_INTERNALS__`。
3. 如 D3 确认需无缝保留用户视觉偏好，将 `theme` 与 `token_colors` 作为可选字段落盘 `settings.toml`（同意后读写，引导期零持久化 IO）。

**Step 4: Run frontend full verification**

Run:
```powershell
pnpm --dir frontend typecheck
pnpm --dir frontend format:check
pnpm --dir frontend test
pnpm --dir frontend build
```
Expected: PASS（1,200+ 单测、类型检查、格式化与构建全部干净）。

**Step 5: Commit**

```powershell
git add frontend/package.json frontend/pnpm-lock.yaml frontend/src/
git commit -m "feat(frontend): 抽象 MyGo 桌面桥接层并移除 @tauri-apps 运行时依赖`n`n通过 frontend/src/lib/bridge.ts 统一承载 39 个 IPC 调用、6 个事件订阅与原生标题栏主题同步，保留既有 Vue 组件与全量单测。"
```

---

### Phase 6：原生验收架、NSIS 原地升级与 CI/Release 切换

#### Task 20: 浏览器 UI 契约与 15+ 原生 WebView2 验收场景适配

**Files:**
- Modify: [native-acceptance.mjs](../../../frontend/scripts/native-acceptance.mjs)
- Modify: `frontend/scripts/check-ui-contracts.mjs`
- Modify: `frontend/scripts/check-chart-tooltip-security.mjs`
- Modify: `frontend/scripts/contracts/native-collection-status.mjs`
- Modify: `frontend/scripts/contracts/native-ui-system.mjs`
- Modify: `frontend/scripts/lib/native-instance.mjs`
- Modify: `frontend/scripts/lib/native-startup-diagnostics.mjs`
- Modify: `frontend/scripts/lib/native-unified.mjs`
- Modify: `scripts/record-acceptance-build.ps1`
- Test: `frontend/scripts/lib/*.test.mjs`, `scripts/test_record_acceptance_build.py`

**Step 1: Write the failing test**

先更新 `frontend/scripts/lib/native-unified.test.mjs`、`native-instance.test.mjs` 与 `scripts/test_record_acceptance_build.py` 断言目标页面源为 `http://mygo.localhost`、运行时检测键为 `window.mygo`、验收构建产物为 Go `-tags acceptance` 二进制。

**Step 2: Run test to verify it fails**

Run:
```powershell
pnpm --dir frontend test -- scripts/lib/
python -B -m unittest scripts/test_record_acceptance_build.py
```
Expected: FAIL（旧实现仍断言 `tauri.localhost` / `__TAURI_INTERNALS__` / `cargo build`）

**Step 3: Write minimal implementation**

- 更新 `scripts/record-acceptance-build.ps1`：执行 `CGO_ENABLED=0 go build -tags acceptance -o build/acceptance/tokenscope.exe ./cmd/tokenscope` 并登记 SHA-256 与 HEAD commit。
- 更新 `frontend/scripts` 中 CDP 目标识别（`http://mygo.localhost`）、运行时就绪断言（`window.mygo !== undefined`）与回调探测探针；确保 `ui-single-instance` 将 `TMP`/`TEMP` 指向隔离根防止 MyGo 单实例锁文件污染宿主临时目录。

**Step 4: Run browser contracts and native WebView2 acceptance scenarios**

Run:
```powershell
pnpm --dir frontend test:e2e
./scripts/record-acceptance-build.ps1
node frontend/scripts/native-acceptance.mjs --scenario ui-refresh --events 4 --port 9451 --out qa-artifacts/go-migration/ui-refresh
node frontend/scripts/native-acceptance.mjs --scenario ui-system --events 4 --port 9460 --out qa-artifacts/go-migration/ui-system
node frontend/scripts/native-acceptance.mjs --scenario ui-collection-status --events 250 --port 9470 --out qa-artifacts/go-migration/ui-collection-status
node frontend/scripts/native-acceptance.mjs --scenario ui-identity --events 8 --port 9500 --out qa-artifacts/go-migration/ui-identity
node frontend/scripts/native-acceptance.mjs --scenario ui-ccs-import --events 8 --port 9510 --out qa-artifacts/go-migration/ui-ccs-import
node frontend/scripts/native-acceptance.mjs --scenario ui-pricing --events 8 --port 9520 --out qa-artifacts/go-migration/ui-pricing
node frontend/scripts/native-acceptance.mjs --scenario privacy-denied-ipc --events 8 --port 9533 --out qa-artifacts/go-migration/privacy-denied-ipc
node frontend/scripts/native-acceptance.mjs --scenario ui-single-instance --events 4 --port 9550 --out qa-artifacts/go-migration/ui-single-instance
```
Expected: 全部场景与剩余隐私场景（`privacy-preseeded`、`privacy-accept-order`、`privacy-variants-corrupt`、`privacy-variants-close`、`privacy-revision2/3/4-consent`、`ui-source-paths`、`ui-cache-tiers`、DPI 1.5x/2x）通过，真实 `~/.tokenscope` 零改动。

**Step 5: Commit**

```powershell
git add frontend/scripts/ scripts/record-acceptance-build.ps1 scripts/test_record_acceptance_build.py
git commit -m "test(e2e): 将浏览器契约与原生 WebView2 验收架切至 MyGo 运行时`n`n更新 CDP 页面源、window.mygo 探针与 Go acceptance 构建登记脚本，实跑验证全部 15+ 原生验收场景通过。"
```

---

#### Task 21: NSIS 原地升级钩子、发布/版本脚本与 GitHub Actions 全切换

**Files:**
- Create: `build/installer.nsh`
- Create: `scripts/run_go_tests.py`（复用现有 Windows 回收站临时目录清理机制 `windows_recycle_target.py`）
- Modify: [bump_version.py](../../../scripts/bump_version.py), `scripts/release_metadata.py`, [release_assets.py](../../../scripts/release_assets.py), [build_inputs.py](../../../scripts/build_inputs.py), [pre_commit_checks.py](../../../scripts/pre_commit_checks.py)
- Modify: [test_install.ps1](../../../scripts/test_install.ps1), [test_upgrade.ps1](../../../scripts/test_upgrade.ps1), `scripts/upgrade_test_helpers.ps1`
- Modify: `.github/actions/setup/action.yml`, `.github/actions/checks/action.yml`, `.github/workflows/ci.yml`, `.github/workflows/ui-e2e.yml`, `.github/workflows/install-test.yml`, `.github/workflows/release.yml`
- Test: `scripts/test_bump_version.py`, `scripts/test_build_inputs.py`, `scripts/test_release_assets.py`, `scripts/test_pre_commit_checks.py`, `scripts/test_install_workflow.py`, `scripts/test_upgrade_workflow.py`

**Step 1: Write the failing test**

先补充 Python/PowerShell 契约红测试：① `bump_version.py` 跨布局基线校验（旧 ref 读 `crates/tokenscope-core/Cargo.toml`，新 ref 读 `mygo.json` + `frontend/package.json`）；② `build_inputs.py` 从 `go list -json` 校验内嵌文件（`model_display_catalog.json`、`docs/privacy.md`、`docs/terms.md`）；③ `release_assets.py` 识别 MyGo 产物 `tokenscope-setup-<ver>-amd64.exe` 并调用 `go run ./cmd/print-persistent-formats`；④ `build/installer.nsh` 包含禁止降级与清理旧 `Uninstall\TokenScope` 逻辑。

**Step 2: Run test to verify it fails**

Run:
```powershell
python -B -m unittest scripts/test_bump_version.py scripts/test_build_inputs.py scripts/test_release_assets.py scripts/test_pre_commit_checks.py
```
Expected: FAIL

**Step 3: Write minimal implementation**

1. 编写 `build/installer.nsh`：
   - `!macro customInit`：分别检查 `HKCU\Software\Microsoft\Windows\CurrentVersion\Uninstall\io.github.ywltby.tokenscope` 与旧 Tauri 键 `HKCU\Software\Microsoft\Windows\CurrentVersion\Uninstall\TokenScope` 的 `DisplayVersion`，按语义版本拒绝降级安装（静默模式直接非零退出，交互模式弹窗后中止）；
   - `!macro customInstall`：若检测到旧 Tauri 键 `Uninstall\TokenScope`，先温和关闭旧目录进程，清理旧 `%LOCALAPPDATA%\TokenScope` 可执行文件、卸载器与旧卸载注册键，并将旧 `HKCU\...\Run\TokenScope` 迁移为新自启项（若新值尚不存在），**绝不触碰 `$PROFILE\.tokenscope`**；
   - `!macro customUnInstall`：显式留空不删 `~/.tokenscope`。
2. 适配 `bump_version.py`、`release_metadata.py`、`release_assets.py`、`build_inputs.py`、`pre_commit_checks.py` 与 `run_go_tests.py`（保持 Windows 回收站清理与失败保留现场规则）。
3. 适配 `.github/actions/setup`（安装 Go `1.27.x` + Node + pnpm + Python）及四个工作流（保留 `gate` 与 `native-ui` 作业名不变以兼容保护规则集；`release.yml` 与 `install-test.yml` 改调 `go run github.com/egoist/mygo/cmd/mygo build -platform windows/amd64`）。

**Step 4: Run script contract tests and local NSIS build**

Run:
```powershell
python -B scripts/build_inputs.py --update
python -B scripts/build_inputs.py --check
python -B -m unittest discover -s scripts -p "test_*.py"
$env:HTTP_PROXY = "http://127.0.0.1:7897"; $env:HTTPS_PROXY = "http://127.0.0.1:7897"
go run github.com/egoist/mygo/cmd/mygo build -platform windows/amd64
```
Expected: 全部 Python 契约测试通过，并成功产出 `build/windows-amd64/tokenscope-setup-0.10.2-amd64.exe`。

**Step 5: Commit**

```powershell
git add build/installer.nsh scripts/ .github/
git commit -m "build(release): 接入 MyGo NSIS 原地升级钩子并切换 CI/Release 流水线`n`n实现禁止降级与旧 Tauri 卸载项/自启键无缝清理迁移，完成版本工具、构建输入清单与全部 GitHub Actions 适配。"
```

---

### Phase 7：正式切流、清理 Rust 资产与发布验证

#### Task 22: 回收站清理 Rust 目录、同步仓库文档并执行完整发布验收

**Files:**
- Recycle（经 Windows 回收站移除，不永久删除）: `Cargo.toml`, `Cargo.lock`, `rustfmt.toml`, `crates/`, `src-tauri/`（先将仍在使用的 `crates/tokenscope-core/tests/fixtures/` 迁至 `testdata/fixtures/`）
- Modify: [CLAUDE.md](../../../CLAUDE.md), [DESIGN.md](../../../DESIGN.md), [docs/plans/README.md](../README.md), `scripts/build-inputs.json`
- Modify（合入前版本递增）: `mygo.json`, `frontend/package.json`, `release-change.json`, `scripts/fixtures/upgrade_baselines.json`

**Step 1: Move shared test fixtures and recycle Rust directories**

1. 将核心合成夹具迁至 `testdata/fixtures/` 并确认 `go test ./...` 全部指向新路径。
2. 按 `CLAUDE.md` 规定经 Windows 回收站清理 `crates/`、`src-tauri/`、`Cargo.toml`、`Cargo.lock`、`rustfmt.toml`。

**Step 2: Update repository guidance and build inputs**

同步更新 [CLAUDE.md](../../../CLAUDE.md)（Go 1.27+ 环境、常用命令、`run_go_tests.py`、MyGo 架构说明）、[DESIGN.md](../../../DESIGN.md)（原生标题栏同步表述）与 [docs/plans/README.md](../README.md)，重新运行 `python -B scripts/build_inputs.py --update`。

**Step 3: Bump minor version and register previous baseline**

Run:
```powershell
git fetch origin main
python -B scripts/upgrade_baselines.py add --tag v0.10.2
python -B scripts/bump_version.py --bump minor --summary "后端与桌面壳完整迁移至 Go 1.27 + MyGo 框架"
python -B scripts/bump_version.py --check --base-ref origin/main
```
Expected: 输出 `release: true`，版本递增至下一 minor（如 `0.11.0`），基线校验通过。

**Step 4: Run full local verification and PR CI matrix**

Run:
```powershell
$env:TOKENSCOPE_PRECOMMIT_MODE = "full"
python -B scripts/pre_commit_checks.py
```
Expected: 本地 full 模式全绿；推送 PR 后，GitHub Actions 上的 `gate`（Go 普通/acceptance 测试、`contracts`、`frontend`）、`native-ui`（15+ 场景）、`install-test`（五场景）、`upgrade-test`（v0.1.0–v0.10.2 全历史 Rust/Tauri 起点单跳覆盖升级）与 `upgrade-chain`（`present`/`deleted` 两条连续链）全部通过。

**Step 5: Commit and verify Release**

```powershell
git add -A -- testdata/ CLAUDE.md DESIGN.md docs/ mygo.json frontend/package.json release-change.json scripts/
git commit -m "refactor(arch): 完成 Rust 到 Go + MyGo 全量切换并移除旧 Rust 工作区`n`n迁移全部合成夹具至 testdata，同步项目规范文档与构建输入清单，并递增版本准备首版 Go + MyGo 发布验收。"
```
合入 `main` 后核验 Release 流水线三方资产哈希（`SHA256SUMS.txt`、GitHub digest、本地下载重算）及 `build-metadata.json` 持久格式指纹一致。

---

## 4. 风险矩阵与止损门禁

| 风险 | 严重度 | 止损/缓解措施 |
| --- | --- | --- |
| 44.2k 行核心业务逻辑重写出现隐蔽口径漂移 | 极高 | Phase 4 双引擎黄金差分测试（Task 16）作为硬门禁，未达到逐字段零偏差禁止进入 Phase 5 |
| `ncruces/go-sqlite3` 在大规模历史库上性能或单连接内存超标 | 高 | Task 2 设 10 万行与内存预算硬门禁；不达标即当场评估切换 `modernc.org/sqlite` 或 `mattn/go-sqlite3`（`CGO_ENABLED=1`） |
| Tauri NSIS → MyGo NSIS 覆盖升级残留双份应用/卸载项/自启项 | 高 | Task 21 编写 `build/installer.nsh` 迁移钩子，并经 `upgrade-test`（全历史起点）与 `upgrade-chain`（双链）实跑验证 |
| `egoist/mygo` v0.11.1 处于 0.x 活跃迭代期存在 Windows 边缘缺陷 | 中–高 | 锁定 `v0.11.1` tag 并把框架调用收口在 `internal/shell/`；优先路线 A 绕开 Native UI 0.x 风险面 |
| WebView2 Origin 变更导致 `localStorage` 视觉偏好丢失（路线 A） | 中 | Task 19 将主题与四桶颜色持久化迁入 `settings.toml`（同意后读写） |

---

## 5. 执行交接（Execution Handoff）

计划已按 `writing-plans` 规范定稿并落盘至 `docs/plans/active/2026-12-03-migrate-go-mygo.md`。待用户确认第 0.3 节的 4 项决策（尤其是 **D1：路线 A vs 路线 B** 与 **D3：旧 Tauri NSIS 原地升级兼容**）后，可选两种执行方式：

1. **Subagent-Driven（当前会话，推荐）**：配合 `superpowers:subagent-driven-development`，在独立 worktree 中按 Task 1 → Task 22 逐任务派发独立子代理实现并交叉复核，每任务一提交。
2. **Parallel Session（独立新会话）**：在新建的 `feat/migrate-go-mygo` worktree 中开启新会话，配合 `superpowers:executing-plans` 按里程碑分批执行并设人工核查点。

---

## 附录 A：若选择路线 B（纯 Go `mygo/ui` Native UI）的替换设计

若在决策项 D1 中选择**一步到位去除 WebView2 与 Vue 3 前端**，则 **Phase 0（Task 1–2）与 Phase 1–Phase 4（Task 4–16）100% 保持不变**；仅需将 Task 3、Task 18–20 替换为以下模块：

| 替换任务 | 目标包 | 核心实施与风险门禁 |
| --- | --- | --- |
| Task 3B: Native UI 渲染 PoC | `internal/ui/theme` | 在 Windows 10/11 验证 `mygo/ui` Direct3D 11 + `plugins/glass`（`glass.Blur`）、中文（微软雅黑 / CJK 回退字体）、150%/200% DPI 清晰度（核查 `#2713`）、双指滚动速率（核查 `#2511`）及无独显 CI Runner 软件光栅回退 |
| Task 18B: 原生设计系统与基础控件 | `internal/ui/components` | 复刻 [DESIGN.md](../../../DESIGN.md) 明暗语义 Token、画布柔光（`Painter`/Shader + `ReduceMotion` 静止）、`.ts-card` 玻璃卡片、四形态按钮白名单、冷启动无闪烁 `SegmentedControl`、实色操作浮层 vs 玻璃说明浮层、悬浮/聚焦/点击隔离的费用明细浮层（规避 `#2634` 同锚点双 popover panic） |
| Task 19B: 核心业务页面与自研图表 | `internal/ui/views` | ① 基于 `ui/chart` 自研按日纵向堆叠柱 + 非时间三维度横向堆叠柱（逐标签精确测量预留左宽、末尾省略、范围滑块 + `Ctrl+滚轮` 缩放 + “显示全部”恢复 + 悬浮 Tooltip）；② 基于 `ui/date` + `ui/calendar` + `ui/time` 实现四组互斥日期/时刻选择器；③ 基于 `ui/table`/`ui/list` 实现 200 行滚动加载与下钻；④ 设置页双列/窄窗单列、CCS 导入流、四桶颜色选择器（`ui/colorpicker`）、隐私政策纯文本弹窗与 `mygo/i18n` 双语实时切换 |
| Task 20B: 无头单测与 `plugins/automation` 验收 | `internal/ui/**/*_test.go`、`cmd/e2e-runner/` | 用 `ui.Tester` 重写原 19.9k 行前端单测；用 `-tags acceptance` 嵌入 `github.com/egoist/mygo/plugins/automation`（Unix socket 协议 `tree`/`act`/`input`/`capture`/`idle`），重写原 35.1k 行 Playwright/CDP 验收为纯 Go E2E 驱动（含截图像素 WCAG 对比度检测、1.5x/2x DPI、隐私 8 场景与 AC10 单实例） |
