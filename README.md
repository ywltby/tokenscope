# TokenScope

TokenScope 是一个本地用量统计桌面应用。它只读扫描 AI 编程工具的会话日志和请求账本，将精简用量保存在本地，按日、模型、项目和应用统计 token、请求数与估算费用。

本分支以 `0.13.0` 为目标版本，采用 Go 1.27+、MyGo Native UI 与 SQLite，无需 WebView2 运行时。迁移与验收状态见[计划总账](docs/plans/README.md)，统计和计费的完整口径见[统计语义](docs/stats-semantics.md)。

## 功能

- **多 agent 统计**：默认合并全部已启用的应用，也可单独查看 Claude Code、Codex、WorkBuddy 国内版、WorkBuddy AI、Antigravity CLI、Antigravity IDE 1.16.5（默认关闭、单独授权）、CodeBuddy CLI、ZCode、DeepSeek Harness、Xiaomi MiMo、Qoder、Qoder CN 或 OpenCode。
- **多维度聚合**：按日 / 模型 / 项目 / 应用分组；时间支持预设（近 N 天，统计时区下 `[起始自然日, 今天]` 闭区间）与**自定义区间**（日期区间选择器）
- **下钻明细**：点击汇总行可查看去重后的请求明细与实际纳入统计的 CCS 日汇总。按模型时，已确认的同版本渠道及计费档（如 Hy3 普通/免费档）合为一行，明细仍可追溯原始模型 ID
- **Dashboard**：概览卡片、按日堆叠趋势图、明细表、来源采集统计
- **明暗双模式**：默认跟随系统，可手动切换并记忆
- **托盘常驻**：关闭窗口三态——未配置默认动作时弹窗询问「最小化到托盘 / 直接退出」并记忆选择（设置页可改回每次询问）；托盘菜单恢复或退出
- **桌面体验**：单实例互斥（二次启动唤起已有窗口）、窗口尺寸/位置记忆、开机自启（设置页开关）
- **统一用量历史库**：`~/.tokenscope/history.db` 保存精简 token、cwd、请求身份和来源元数据，不保存完整 JSONL。删除原日志不会清空历史。关闭应用后，汇总页隐藏其图标，统计和明细排除其用量。重新启用即可查看原有记录。旧 `cache.db` 只读迁移，重扫日志不清历史
- **CCS 手动导入**：设置页手动预览、确认后导入一次；与已有历史去重求并集，不自动读取或同步 CCS。日汇总保留日粒度，不伪造请求明细
- **三来源计价（无内置表）**：外置 `pricing.toml`、models.dev 主源与 OpenRouter 补充源保留独立候选，优先使用已确认的官方渠道；找不到官方或无法确认时，按请求选最高估算费用。未收录模型显示「未知」。设置页可同步双源，离线使用本地快照
- **时区可配**：存储一律 UTC，展示按解析链（显式指定 > 本机 > 默认 Asia/Shanghai）一次转换
- **价格同步代理**：在「设置 → 代理」选择跟随系统、直连或手动指定，保存后从下次同步生效。跟随系统时优先采用对应协议的 `HTTPS_PROXY` 或 `HTTP_PROXY`，命中 `NO_PROXY` 时直连，否则使用 Windows 当前用户的代理设置，包括自动配置脚本与绕过列表。两个价格源都使用 HTTPS。页面提示应用检测到的变量名，不显示其值。调整环境变量后请重启应用。
- **手动代理地址**：例如 `http://127.0.0.1:7897`、`https://proxy.example:8443` 或 `socks5://127.0.0.1:1080`。需填写协议、主机和端口，不支持内嵌账号密码。直连和手动模式均忽略系统代理与环境变量。手动代理连接失败不会改走直连，仍可使用本地价格快照。
- **界面双语**：简体中文（默认）与英语，可在设置页切换并记忆；语言与统计时区相互独立，隐私政策与用户许可协议正文仍以简体中文为准据版本。安装器（NSIS）按系统语言自动显示中文或英文，不弹语言选择框

## 当前支持

| Agent | 状态 | 数据来源 |
| --- | --- | --- |
| Claude Code | ✅ | `~/.claude/projects/**/*.jsonl`，含子代理日志 |
| Codex | ✅ | `~/.codex/sessions/**/*.jsonl` 与 `~/.codex/archived_sessions/**/*.jsonl` |
| WorkBuddy（国内版） | ✅ | `~/.workbuddy/projects/**/*.jsonl`，含子 agent 日志 |
| WorkBuddy AI（国际版） | ✅ | `~/.workbuddy-ai/projects/**/*.jsonl`，含子 agent 日志 |
| Antigravity CLI | ✅ | `~/.gemini/antigravity-cli/brain/<conv_id>/.system_generated/logs/transcript.jsonl`，含子代理日志，不读取桌面版、IDE 或 ACP 数据 |
| Antigravity IDE 1.16.5 | ✅ 默认关闭 | `~/.gemini/antigravity/conversations/<cascadeId>.pb`，仅在单独开启后于应用进程内直接解密解析，不启动其他程序 |
| CodeBuddy CLI | ✅ | `~/.codebuddy/projects/<项目>/<会话>.jsonl` 和同名会话目录下的 `subagents/*.jsonl`，按模型调用的步骤统计 |
| DeepSeek Harness | ✅ | `~/.dsh/sessions` 下的 JSONL 和 Zstd 压缩日志，含子代理和压缩摘要。可选 SQLite 后端暂未覆盖 |
| ZCode | ✅ | `~/.zcode/cli/db/db.sqlite` 的 `model_usage` 请求账本，早期仅有消息记录的会话可能缺失 |
| Xiaomi MiMo | ✅ | `~/.local/share/mimocode/mimocode.db` 及通道库，保留原始模型 ID 和请求工作目录。只统计本地记录，Max Mode 可能缺少额外候选及评判用量 |
| Qoder | ✅ | `~/.qoder/projects/*/*/state.json` 加密会话账本，仅在进程内只读恢复本地运行时主密钥并结合项目摘要解密 |
| Qoder CN | ✅ | `~/.qoder-cn/projects/*/*/state.json` 加密会话账本，仅在进程内只读恢复本地运行时主密钥并结合项目摘要解密 |
| OpenCode | ✅ | `~/.local/share/opencode/opencode.db` 及通道库。读取 SQLite 中已结束且有用量的请求，保留原始模型 ID |
| Gemini CLI 等 | 规划中 | — |

这里的 `~` 表示当前登录用户的主目录；`**/*.jsonl` 表示在该来源目录内递归查找日志。自动发现使用当前用户的默认目录，Claude Code、Codex 与 CodeBuddy CLI 分别按启动时的 `CLAUDE_CONFIG_DIR`、`CODEX_HOME` 与 `CODEBUDDY_CONFIG_DIR` 追加对应的日志目录。ZCode 在默认库之外也可读取启动时 `ZCODE_SESSION_DB_PATH` 指定的绝对文件路径，未设置时采用 `ZCODE_SESSION_DB`。已有手动 ZCode 目录按 `<目录>/cli/db/db.sqlite` 读取。DeepSeek Harness 还会读取启动时 `DSH_HOME` 下的 `sessions`，支持绝对路径和 `~` 展开。MiMo 还会按启动时的 `MIMOCODE_HOME/data` 或 `XDG_DATA_HOME/mimocode` 查找，并支持 `MIMOCODE_DB`。Qoder 与 Qoder CN 自动发现 `~/.qoder/projects` 与 `~/.qoder-cn/projects`。两版按主转写去重统计请求。明细只列有可核实用量的请求，每次一行，按时间倒序显示原始模型 ID 和用量。只有会话总量的部分仅计入汇总，模式、内部代号及无法确定单一计价模型的用量不估价。详见[统计口径](docs/stats-semantics.md#210-qoder-与-qoder-cn)。设置页提供十三个应用的采集总开关；Antigravity IDE 1.16.5 默认关闭，关闭时不探测其目录，开启前须单独授权。已有自定义目录仍然有效，可在对应应用下确认重置。实际生效目录见「用量数据 → 技术详情」。

在「请求明细」中，将鼠标悬停在模型 ID 上，可查看 **Claude Code** 和 **Codex** 的速度档位、思考等级，以及 **DeepSeek Harness** 和 **OpenCode** 的思考等级。只显示该次请求有记录的项。升级后首次采集会自动重扫已启用目录中仍保留的会话。要补充 cc-switch 中的 Claude Code 思考等级，请手动重新导入。已有用量保留，费用估算不变。

在「设置 → 数据源」开启「Antigravity IDE 1.16.5」并选择「开启并读取」后，应用会单独采集一次，保留汇总页的应用筛选。要只看这批请求，可在汇总页选择「Antigravity IDE 1.16.5」图标。每轮发现会话后先核对本机是否安装了 Windows 版 Antigravity 1.16.5，再逐份校验会话。无法确认安装、文件不兼容时跳过并提示。关闭来源、删除文件或升级 IDE 都不会删除已入库的用量。

ZCode 持续占用数据库时，TokenScope 会在写者释放后补采。采集按需读取主库页，并校验 WAL 中已提交的修改。数据库不会仅因文件大而被拒绝。每库待写请求上限为 10 万条或 64 MiB，整轮为 20 万条或 128 MiB。占用、暂存超限和副本冲突会在来源详情中显示，已采历史仍可查询。

**OpenCode** 还支持 `XDG_DATA_HOME/opencode` 和 `OPENCODE_DB`。首次采集会读取已启用数据库中仍可核实的历史。输入含缓存，输出含推理。「全部时间」的总量和应用合计包含可核实的会话差额。将鼠标悬停在总用量或合计行的用量数字上，可查看其中的差额。按日期、模型、项目查看时只列出能够归属的用量。旧版仅有 JSON 文件的历史暂未接入。详见[OpenCode 统计口径](docs/stats-semantics.md#211-opencode)。

选择 **Xiaomi MiMo** 后，在「请求明细」中可以核对原始模型 ID。点击或用键盘聚焦「项目」列的路径，就能查看实际工作目录、初始目录，以及目录来自本次请求、先前记录还是继承。子目录沿用当前项目根。输入已包含缓存写入和命中，输出已包含推理用量。详见[MiMo 统计口径与范围](docs/stats-semantics.md#28-xiaomi-mimo)。

## 使用

从 [GitHub Releases](https://github.com/ywltby/tokenscope/releases) 下载已公开的 Windows x64 安装包，核对同一发布页的 `SHA256SUMS.txt`。首次交互安装或两份文档更新时，请在安装向导中阅读隐私政策和用户许可协议，勾选同意后点击「下一步」选择安装目录。安装成功后保存选择，启动时核验通过即可直接使用。

从旧版升级时，新版不会复用旧自选安装目录。升级仅清理可识别的旧程序文件，保留目录中无关文件；升级和卸载不删除 `~/.tokenscope`。升级前同意过修订 1–13 的用户须重新确认修订 14。重同意前不读取历史、来源日志或旧偏好；同意后才从旧版 WebView2 偏好库一次性只读迁移主题、四桶颜色、筛选与时区。已有显式 TOML 时区优先。

## Code signing policy

TokenScope has applied to the SignPath Foundation for code signing. The [v0.20.1 Windows installer](https://github.com/ywltby/tokenscope/releases/tag/v0.20.1) has no Authenticode signature. If the application is approved, the following credit will apply to releases signed through the program.

**Free code signing provided by [SignPath.io](https://signpath.io/), certificate by [SignPath Foundation](https://signpath.org/)**

- **Committers and reviewers:** [YWLBTWTK (@ywltby)](https://github.com/ywltby). Contributions from other authors will be reviewed by the maintainer before merging.
- **Approvers:** [YWLBTWTK (@ywltby)](https://github.com/ywltby). Each release signing request requires manual approval. Maintainers must use multi-factor authentication for GitHub and SignPath.
- **Build and download:** release artifacts are built from this repository using [GitHub Actions](https://github.com/ywltby/tokenscope/actions) and distributed through [GitHub Releases](https://github.com/ywltby/tokenscope/releases). Only artifacts built from the project's own source will be submitted for signing.
- **Privacy policy:** [TokenScope Privacy Policy](docs/privacy.md). Usage data stays on the device. Price updates fetch public catalogs from [models.dev](https://models.dev/) and [OpenRouter](https://openrouter.ai/privacy/) without uploading usage data. Automatic price updates can be disabled in Settings.

## 统计口径

- **去重**：Claude 按 `(sessionId, message.id)` 更新有效终值；Codex 新格式使用 `(thread_id, response_id)` 强响应身份；Antigravity IDE 1.16.5 以应用内 `responseId` 为强身份并保留分组层级证据；其他旧格式无可证实标识时，仅用 `(session, 原始模型, 四桶)` 作保守重播指纹，在此模式下同会话、同模型、同桶数值的不同请求可能被合并。历史迁移与跨来源边界的未闭合项见整合计划 N01–N03。
- **归一化**：Codex 的 `input_tokens` 含缓存（`total = input + output`、`cached ⊆ input`），入账时拆为剔除缓存 input + cache_read，与 Claude 口径对齐。
- **时间**：缓存与存储一律 UTC（RFC3339）；聚合与展示按解析出的单一时区一次性转换——默认 Asia/Shanghai，GUI 下拉可选本机或任意 IANA 时区，避免多次转换。一次查询冻结一个「今天」，预设近 N 天为统计时区下 `[起始自然日, 今天]` 闭区间，不含未来日期。
- **全部代理用量**：有效主代理/子代理请求均纳入，不建立代理关系分类。`<synthetic>`、零分量占位与坏行跳过并计数；来源缺失不删除已保存历史。
- **计价**：无编译期内置表；模型末段按等价规则匹配，完整匹配优先、前缀回退只在分隔符边界，版本与 `:free` 等变体隔离。同名多渠道保持独立，同一匹配阶段**优先已确认的官方渠道**；找不到官方或无法确认时才回退全部候选。选定池内按完整候选优先、逐请求最高费用决胜，四桶单价来自同一候选；来源等级只在同价时决胜。官方候选缺价时保留缺价提示，不借用第三方价格。从读取单价、估算到合计均使用精确十进制，费用浮层的金额四舍五入到小数点后四位，单价保留原值。估算不等于供应商账单。单价三态：数字 / 显式 0 / 未知；外置 `model_policy` 可明确声明缓存读价「沿用输入价」。
- **来源目录**：两个启用的来源（含默认目录）不得相同或嵌套——保存与采集时都会拒绝并提示恢复方法；停用其一即可恢复。
- **设置**：`~/.tokenscope/settings.toml` 全部应用内写入走同一读改写事务（并发不丢字段）；外部编辑器不受此约束，请勿与 GUI 同时写入。字段包括隐私同意记录、`timezone`、`language`（`zh-CN` / `en-US`）、`collect_interval_secs`、`close_action` 与各来源开关；缺失 `language` 时按简体中文解释，不会被语言功能回写。

## 开发

Windows PowerShell，Go 1.27+（精确最低版本见 `go.mod`）、Python，`-race` 另需 GCC。应用与生成工具版本由 Go 模块固定，上游 MyGo v0.11.1 不打补丁。SQL 由 sqlc v1.31.1 生成，SQLite 使用 ncruces/go-sqlite3 v0.38.2。

| 路径 | 作用 |
| --- | --- |
| `cmd/tokenscope/`、`internal/shell/` | 桌面启动、窗口、托盘、自启 |
| `internal/app/`、`internal/ui/`、`locales/` | 隐私门禁、控制器、原生界面、双语资源 |
| `internal/core/`、`sqlc.yaml` | 发现、解析、历史库、查询与计价，生成 SQLite 查询 |
| `testdata/fixtures/`、`testdata/golden/` | 合成夹具与离线金标，不含真实日志 |
| `cmd/native-acceptance/`、`internal/e2e/` | 隔离的原生窗口验收驱动与场景 |
| `mygo.json`、`build/installer-license.nsh`、`build/installer.nsh` | 应用版本、打包设置、许可页及升级钩子 |

从仓库根运行。开发二进制可用于手动运行应用，自动化测试请使用隔离入口。

```powershell
git config core.hooksPath .githooks
$env:CGO_ENABLED = '0'
$env:GOFLAGS = '-tags=mygo_nowebview'
go build -tags 'mygo_nowebview,mygo_noinspector' -o build/dev/tokenscope.exe ./cmd/tokenscope
go tool sqlc diff
go tool mygo i18n check
python -B scripts/run_go_tests.py
python -B scripts/run_go_tests.py --acceptance
python -B scripts/run_go_tests.py --race
python -B scripts/run_go_tests.py --race --acceptance
```

打包使用同样的无 CGO 环境，执行 `pwsh -NoProfile -File scripts/build_installer.ps1`。MyGo 正式包移除 inspector，输出 `build/windows-amd64/tokenscope-setup-<version>-amd64.exe`。本机可按脚本契约验证正式包，真实安装、卸载和升级只在一次性 GitHub-hosted Runner 执行，见[发布指南](docs/releasing.md)。

原生验收请先执行 `pwsh -NoProfile -File scripts/record-acceptance-build.ps1`，再用 `go run ./cmd/native-acceptance --scenario all --out qa-artifacts/go-native-e2e`。仅测试不代表发布包已验证。程序化验收不触碰真实用户数据；覆盖率取证见[本地覆盖率](docs/coverage.md)。

## 版本与发布

只有会进入安装包的产品输入改动才要求递增 `0.x.y`。修复及维护通常用 patch，新功能或不兼容变化用 minor。纯文档、CI、脚本和测试等明确非产品改动不必递增或发布。同一个 PR 的补修不重复加号。版本由 `mygo.json` 唯一配置，版本工具同步 `release-change.json`，不升级依赖。入包的政策与许可正文虽在 `docs/`，仍属产品输入。

```powershell
git fetch origin main
python -B scripts/bump_version.py --bump minor --summary "本轮新增功能说明"
python -B scripts/bump_version.py --check --base-ref origin/main
```

合入前验证 `gate` 和 `native-ui`。安装验收以同一工作流内的安装包验证单跳升级矩阵和 `present` / `deleted` 两条升级链，并核对安装包 SHA-256 与构建提交。实际发布由通过发布门禁的版本变更触发，不覆盖已发布的标签或资产。基线在 `scripts/fixtures/upgrade_baselines.json`，历史 `v0.1.0` 始终复用原发布包。Go 安装器在静默与交互模式均拒绝自身降级。旧版 `v0.2.0–v0.11.0` 的交互向导识别隐藏护栏并禁用不卸载继续安装，已发布的 Tauri CLI ≤ 2.12.1 原包静默运行时跳过版本比较。历史 `v0.1.0` 未启用禁止降级。详见[发布指南](docs/releasing.md)。

## License 与法律免责声明

本项目遵循 [MIT License](LICENSE) 开源许可证授权。

### 许可接受与免责须知
**源代码使用遵循 [MIT License](LICENSE)**：您依 MIT 许可证获得复制、修改、合并、发布、分发、再许可与销售本项目源代码的权利，这些权利不以接受任何附加协议为前提，唯一条件是保留版权声明与许可证文本（详见 [LICENSE](LICENSE)）。

**使用官方构建的桌面应用程序**时，除 MIT 许可证对源代码的授权外，另需遵守 [TokenScope 最终用户许可与免责协议](docs/terms.md) 中关于该构建的使用行为、第三方服务合规与免责约定；协议与 MIT 许可证冲突时以 MIT 许可证为准。以下免责声明适用于两种使用方式：

下载或安装程序本身不视为同意。静默安装（`/S`）只部署程序。启动时若缺少当前用户的有效同意记录，应用会展示两份文档供确认或退出。
- **软件现状提供**：本项目按“现状（AS-IS）”和“现有（AS-AVAILABLE）”状态提供，项目开发者不提供任何明示或暗示的保证（包括但不限于适销性、特定用途适用性及不侵权保证），亦不承担提供技术支持、缺陷修复或功能更新的义务；
- **非商业凭证声明**：用量统计与费用测算结果仅供个人效能分析参考，不构成商业对账、财务或税务申报之正式凭证，开发者对用户依据该等数据所做出的任何商业或财务决策概不承担任何责任；
- **全方位责任豁免**：在适用法律允许的最大限度内，开发者不对因使用或无法使用本软件所引发的任何直接、间接、偶然、特殊、后果性或惩罚性损失承担法律责任；
- **反向补偿保护**：若用户的违规使用、修改或分发行为招致任何第三方对开发者提起诉讼或索赔，用户应当承担抗辩责任并赔偿开发者因此遭受的全部损失（包括诉讼费用与合理律师费用）。

### 隐私政策与授权说明
本软件秉持本地离线优先原则，相关数据处理受 [TokenScope 隐私政策](docs/privacy.md) 约束与保护。本软件在客户端内置前置知情同意机制：
- 安装器和启动确认页均可离线阅读两份文档，取消安装不会新增同意记录。
- 共同同意修订 14 改为在安装向导内勾选确认，采集范围不变。已同意修订 1–13 的用户需重新确认一次。确认前不读取业务数据或旧版偏好，也不联网同步价格。Antigravity IDE 1.16.5 仍默认关闭，启用需单独授权。

### 准据语言声明
本项目的所有法律文件（包括但不限于许可协议与隐私政策）均以简体中文版本为唯一权威依据并具有排他性法律效力；任何其他语言的翻译版本仅供用户阅读参考，若存在任何分歧或不一致，一律以简体中文版本为准。
