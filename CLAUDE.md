# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

> **面向用户一律用简体中文回复。**

## 项目目标

**TokenScope** 是 Windows 本地 AI 编程工具用量统计应用。产品形态是 Go + MyGo Native UI 桌面窗口，支持 Claude Code、Codex、WorkBuddy 国内版、WorkBuddy AI 国际版、Antigravity CLI、Antigravity IDE 1.16.5（默认关闭）、CodeBuddy CLI、ZCode、DeepSeek Harness、Xiaomi MiMo、Qoder、Qoder CN 与 OpenCode。只读发现与解析来源，统一保存精简用量，按日、模型、项目和应用查看 token、请求数及估算费用。

布局与操作见 [DESIGN.md](DESIGN.md)，统计语义见 [docs/stats-semantics.md](docs/stats-semantics.md)，进度与尚待取证事项见 [计划总账](docs/plans/README.md)。CCS 数据只在用户从设置页明确开始导入后读取，不作为默认发现源。本机 Claude Code 可以经 cc-switch 路由到任意模型（如 `grok-4.5-build`），解析与计价不得假定模型名格式。

## 设计与业务不变量

**界面实现前必须阅读根目录 `DESIGN.md`**。其中的玻璃质感、明暗主题、颜色语义、布局、可访问性和费用明细展示规则是 GUI 的统一约束；若与用户明确的产品需求冲突，以用户需求为准，并同步更新该文档。

- **只读原则**：TokenScope 只读取各 agent 的本地数据目录，绝不写入、移动或清理它们；**统一用量历史库**（SQLite `~/.tokenscope/history.db`，事实源：用量事件、跨来源身份别名、来源证据、CCS 日汇总与导入批次）、外置价格表（`~/.tokenscope/pricing.toml`）、OpenRouter 价格快照（`~/.tokenscope/pricing-openrouter.json`）、models.dev 价格快照（`~/.tokenscope/pricing-modelsdev.json`）与价格索引/settings/窗口状态等派生文件只写 TokenScope 自己的数据目录 `~/.tokenscope/`。旧 `~/.tokenscope/cache.db` 只在首次升级时被**只读**迁移一次（`cache.MigrateLegacy`），之后不再参与运行时查询。
- **用量历史与导入（用户定稿，2026-10-10）**：一个 `history.db` 保存精简 token/cwd 与身份元数据，不保存完整 JSONL、不按项目拆库；来源文件删除、来源停用、改采集目录、重扫都不删除已保存用量。Antigravity CLI 在成功且稳定的文件中读到同一步骤的合法全零终值时，可以显式撤销该文件的旧观察，见 `docs/stats-semantics.md` §3.3.2。全部代理有效用量纳入，不增加主子关系产品。原生身份不含路径：Claude `(session_id, message.id)`；Codex 新格式（v7，2026-11-08）用 `token_usage_record` 的 `(thread_id, response_id)` 建立强响应身份（`codex-response` 别名，record/count 两观察合计一条事实，不同响应同用量分别计入，不按 turn_id 去重），缺身份旧格式退回 `(session_id, 原始模型, 四桶)` 保守重播指纹——强/弱是两个键空间，旧库误合并的弱事实经镜像来源键（旧出数行的来源键精确重建）在纠错备份+事务内原行升级，无映射的保持原值并披露。CCS **只在设置页手动触发一次**（预览→确认→一个批次），来源库只读一致事务，不自动同步/重试；目标是与已有事实求并集，重复导入不增加用量。会话/proxy 去重时转移原生别名；日汇总单独保存并披露日粒度未知，`detail_only` 可只看请求。查询持有冻结只读事务，事件分批读取，但完整行索引仍随命中请求数增长；保留预算与百万规模由整合计划 N05 验证。采集统一串行；迁移整批原子、升级前备份。旧污染事实、非法迁移、弱身份、暂存容量、退出等待和当前交付尚有 N01–N09，不把 H01–H08 一概标完成。
- **适配器架构**：每个 agent 一个 source 适配器，职责是「发现日志文件 → 解析为统一用量事件」。agent 特有的 JSONL / JSON / SQLite 细节全部封在适配器内；对外只产出统一的 `UsageEvent`（时间戳、agent、模型、输入 / 输出 / 缓存 token、会话与项目标识）。
- **Xiaomi MiMo** 必须走 `sqliteengine.WithProtectedSnapshot` 读取主库与已提交 WAL。以 `(session_id,message.id)` 统计 assistant 用量，`step-finish` 只用于核对。模型缺失单独标记，工作目录按会话和代理分别跟踪。见[统计口径 §2.8](docs/stats-semantics.md#28-xiaomi-mimo)。
- **OpenCode** 通过 `sqliteengine.WithProtectedSnapshot` 读取 V1 和 V2 的已提交请求。以会话、消息或独立用量事件的身份去重。输出含推理，缓存单列。分支复制和会话合计不计为请求。可信会话差额仅计入全部时间总量及应用合计。测试只用合成库。见[统计口径 §2.11](docs/stats-semantics.md#211-opencode)。
- **Qoder 与 Qoder CN**：只读扫描 `~/.qoder/projects` 与 `~/.qoder-cn/projects` 下的 `*/*/state.json` 和对应主转写中的请求、时间、模型、用量及上下文窗口元数据（仅在缺失 `workspaceDirectories` 时用转写目录推导 `projectHash`），按需从本机已安装运行时只读恢复 AES-256-GCM 主密钥；测试及验收严禁探测宿主注册表或真实安装目录，只使用注入密钥或验收根下合成运行时。主链累计 `Total` 按 `qoder-session`（`SessionID`, `SegmentKey`）记 1 条会话事件并随 `UpdatedAt` 增长原地更新，请求数按同会话转写身份去重。汇总保留全部去重请求，明细只列有可核实用量的请求，每次一行，按时间倒序显示原始模型 ID 和用量。会话累计只计一次，模式、内部路由及无法确定单一计价模型的累计保留 `ModelMissing` 禁止计价。见[统计口径 §2.10](docs/stats-semantics.md#210-qoder-与-qoder-cn)。
- **DeepSeek Harness** 只读默认及 `DSH_HOME` 下的 `sessions`，支持 v0–v4 JSONL 和多帧 Zstd。跳过 fork 继承前缀，子代理独立统计，纳入压缩摘要。共享重试槽位的正值与显式零值按同一规则裁决，零值胜出后保留其他文件的正值观察。仅探测可选 SQLite 后端。见[统计口径 §2.7](docs/stats-semantics.md#27-deepseek-harness)。
- **ZCode 请求账本**：只读默认库 `~/.zcode/cli/db/db.sqlite` 与启动时显式指定的绝对库路径。使用同一组受保护句柄按需读取主库页，合并 WAL 中已提交的修改，不以整库体积决定能否采集，再按 `model_usage.id` 入账；同库可修正数值，不同副本冲突保留已采信结果。只保留精简请求及会话项目目录对应的项目身份。Windows 下冷库优先走不触碰 `-shm` 的冻结快照，活跃 WAL 写者持库时经统一 `sqliteengine` 只读 WAL 钉住协议并发读取，仅非 WAL / 独占锁或热日志时释放后补采；早期仅有消息的会话可能缺失。[统计口径 §2.6](docs/stats-semantics.md#26-zcode-请求账本)
- **分层**：`source`（发现与解析）→ `model` / `history`（归一化与持久化）→ `query` / `aggregate` / `pricing`（冻结读取与计算）→ `internal/app` / `internal/ui`（协调与呈现）。新增 agent 是独立适配器加合成 fixture，源格式不得渗入聚合或界面。
- **时间口径（M6；SF05，U01 扩展为两种边界模式）**：存储层（SQLite）一律 UTC RFC3339 原样持有，全链路只做一次时区转换；聚合/展示时区按解析链取值——显式 IANA 时区 > 本机 > 默认 Asia/Shanghai，跨日界与去重规则属于必须先写成不变量的部分。时区的**唯一权威来源**是 `settings.toml` 的 `timezone`（仅在当前修订同意后一次性只读迁移旧 WebView2 的 `tokenscope-tz`，不能覆盖有效的 TOML 值；视图快照不携带时区）。一次查询（汇总/明细/分页）只在入口解析一次「今天」并冻结。时间范围是**四组互斥参数**——自然日预设 `days`、自然日区间 `from`/`to`、滚动窗口 `rolling_hours`（只接受 24）、自定义时刻 `start_at` +（`end_at` 或 `until_now`）：自然日模式按统计时区闭区间，时刻模式（24h 与分钟级自定义）按 `[start, end_exclusive)`，其中 `end_at` = 用户选中的最后一分钟（含）、本地时刻换算由 `timeutil` 保持历史兼容的重复/缺失时刻规则；**两种受限模式都排除晚于 `as_of` 的记录**，「全部时间」不设范围也不截断；自定义整日对齐（00:00 起、23:59 或至今止）归入自然日模式；时刻模式下日汇总不参与，所涉自然日确有日汇总时回传提示键 `rollups_excluded_for_instant_range`。界面显示的范围取自后端冻结回传的 `range`（`QueryHandle`/`SummaryReport`），界面只提交选项、不自行计算边界。
- **费用估算**：三来源（外置 `pricing.toml`、models.dev 主源、OpenRouter 补充）保持独立候选，来源等级不作无条件价格覆盖；**无编译期内置价格**——未收录模型始终"未知"，不得按 0 静默吞掉；首次启动无快照时全局横幅提示联网同步。匹配键取模型标识末段（最后一个 `/` 之后），**先按等价规则归一**——ASCII 转小写并删除 `-` `.` `_`（`claude-opus-5-5` / `claude-opus-5.5` / `Claude_Opus_5_5` 同为 `claudeopus55`；`/` 渠道与 `:` 变体结构保留语义）；**完整等价匹配优先，前缀回退只能在查询基名的分隔符边界截断**（`opus55-20261010` 可回退 `opus55`；`opus550`、`gpt-500` 不得命中更短条目）。同等价键的多渠道条目保持独立，**同一匹配阶段先选已确认的官方渠道；找不到官方或无法确认时才回退全部候选**（用户定稿，2026-12-07）。选定池内完整候选优先，再按请求的 prompt token 与事件时间逐一计价取最高费用（来源等级仅同价决胜）。官方身份由独立计价规则核实 models.dev 原厂渠道与模型族，不借用展示目录或统计键；OpenRouter 作者前缀不证明官方。官方有缺价时保留未知/估算披露，不借用第三方单价。请求与日汇总共用筛选，`matched.official` 区分官方参考价与最高费用回退，候选计数仅指选定池。估算的是候选渠道而非实际路由，不承诺所有渠道费用上界。单价三态（数字/显式 0/未知）与外置 `model_policy`（显式补充缺失的缓存读价语义，非用户账单覆盖模式）贯穿展示与估算。支持上下文分段（models.dev tiers / OpenRouter overrides / 外置 `[[model.segment]]`）与外置峰谷时间规则（按事件时间换算）；请求级明细（命中候选、档位、四类分项单价/小计）随 `cost_usd` 同源输出，界面不重算。权威口径见 `docs/stats-semantics.md` §4。
- **模型身份边界**：模型表、图和下钻共用 `model_stats_key`，只合并可信目录或明确映射确认的同版本渠道及计费档；`Group.label` 仅展示，请求明细保留原始 ID。**不把统计分组键传入计价、请求身份或 CCS 覆盖判定**（覆盖保留原 `canonical_identity_key`）。解析、价格索引、视图快照是独立版本轴，各按自身变更失效。口径与证据见 `docs/stats-semantics.md` §4、§5.1。
- **查询会话（SF04）**：`query.Manager` 建短生命周期不可变快照（冻结事件/价格修订/as_of），汇总与事件分页携带 query_id 读取；游标 v2 绑定 query_id/主指纹/下钻指纹/行位置，过期或错会话结构化拒绝（`query_expired`），不静默换页。
- **来源目录（SF09）**：来源按**固定候选集**解析——默认根、启动环境派生根（`CODEX_HOME` 追加为 Codex 额外根、`CODEBUDDY_CONFIG_DIR` 的 `projects` 追加为 CodeBuddy CLI 额外根、`CLAUDE_CONFIG_DIR` 追加为 Claude 额外根且映射禁用）与已有手动目录；不枚举磁盘、不扫描主目录。总开关、自动发现、自动根排除项和手动行启停仍由原配置解释。每轮采集先冻结根集合再整轮遍历：同应用嵌套/重复/别名只解析一次（最小规范化根认领，子根行带"与 X 重叠"诊断）；**跨应用根相同或互为父子 → 发现层双方标记冲突、本轮都不读取**（无"先扫描者得"；冲突判定集中在 `internal/core/source/discovery`，采集层台账留作文件归属兜底诊断）。旧 v1 自定义 `dir` 在启动时迁移为追加目录并开启自动发现，默认目录用量随之纳入，**统计总量可能增加**；相对环境路径不读取（忽略并诊断）。
- **项目身份（2026-10-09，阶段 A + 阶段 B）**：同一**规范化绝对路径**跨工具得到同一项目 key（Windows 分隔符/盘符、根与 UNC 语义、`file://` URI 一次百分号解码在 source 层统一；不可安全解释的输入走兜底）。归属按**项目根**归并、两侧一致：进入当前根的**子目录**仍归该根（`/test` → `/test/123/456` 都是 `/test`），**越出当前根**才算切换项目（`/test` → `/bee`，其子目录归 `/bee`）；判定按分量边界前缀，不做文件系统访问、不推断仓库根。Claude 按行序推进根（sidechain 不参与身份；无可信 cwd 时按 `~/.claude.json` 的 projects 正向编码唯一命中，冲突/缺失保持 slug 身份；映射按根绑定——手动追加根与 `CLAUDE_CONFIG_DIR` 根不读映射），Codex 由 `session_meta` 重置、`turn_context` 推进。事件另带 `session_initial_cwd` 与 `event_cwd`（保留子目录细节）。展示名（路径末段）不是身份；仅同名不合并。权威口径见 `docs/stats-semantics.md` §3.4。
- **异常 token（SF08）**：适配器与缓存恢复受检，异常行计 `bad_lines` 并跳过。聚合用任意精度 token 合计；有界字段仍检查失败，不回绕、不饱和。
- **设置事务（SF02）**：全部应用内设置写者走 `settings.Update` 读改写锁（原子替换保留）；外部编辑器不受锁约束，勿与 GUI 同时写。日志初始化可失败（SF06）：降级 stderr 不阻断启动。
- **桌面壳**：MyGo Native UI 是唯一产品界面。关窗三态仍是每次询问、最小化到托盘、直接退出，记忆值为 `settings.toml` 的 `close_action`。同意前强制走隐私退出确认、不读记忆动作、不写窗口状态；同意后才启动托盘、自启、窗口恢复、后台采集与价格同步。
- **GUI 主线程纪律**：扫描、解析、缓存、SQL、价格联网移出渲染线程。状态由应用控制器协调，界面经 MyGo 线程安全的失效通知刷新；不在 painter 或点击事件里同步跑重活。JSONL/JSON 用真正的解析器，不用字符串替换推导业务字段。
- **候选 agent**：当前支持 Claude Code、Codex、WorkBuddy（`~/.workbuddy`）、WorkBuddy AI（`~/.workbuddy-ai`）、Antigravity CLI（`~/.gemini/antigravity-cli`）、Antigravity IDE 1.16.5（`~/.gemini/antigravity/conversations`，默认关闭、单独授权）、CodeBuddy CLI（`~/.codebuddy/projects`）、ZCode（`~/.zcode/cli/db/db.sqlite`）、DeepSeek Harness（`~/.dsh/sessions`）、Xiaomi MiMo（`~/.local/share/mimocode/mimocode.db`）、Qoder（`~/.qoder/projects`）、Qoder CN（`~/.qoder-cn/projects`）、OpenCode（`~/.local/share/opencode/opencode.db`）。Antigravity 桌面版/ACP、Gemini CLI 等尚未接入。其余候选按 `docs/plans/README.md` 中用户确认的排期推进。

## Go 工具链与常用命令

- Go **1.27+**，最低精确版本以 `go.mod` 为准。`github.com/egoist/mygo@v0.11.1` 原版上游、`sqlc v1.31.1` 和 `ncruces/go-sqlite3 v0.38.2` 都锁在模块中。提交 `go.mod` 与 `go.sum`，不使用 fork、`replace` 或 `-modfile`。应用版本只由 `mygo.json` 定义。
- 应用和普通测试保持 **CGO 关闭**。Windows 通用构建/检查环境设 `GOFLAGS=-tags=mygo_nowebview`；发布二进制另带 `mygo_noinspector`（MyGo 正式打包默认加入），验收二进制为 `mygo_nowebview,acceptance`，两类产物不混用。竞态测试单独开启 CGO，需 Windows GCC（本机 `C:\msys64\ucrt64\bin`）。
- 分层入口是 `cmd/tokenscope/`、`internal/shell/`、`internal/app/`、`internal/ui/` 与 `internal/core/`。SQLite 写连接读回 `WAL + synchronous=FULL` 与外键设置；核心 SQL 集中在 `internal/core/history/`，`sqlc.yaml` 管理生成，生成代码不要手编。大表读用冻结事务与有限批次键集游标，不一次拉全表。
- 构建输入清单 `scripts/build-inputs.json` 跟踪 Go 内嵌数据、sqlc 输入与 MyGo 打包资源，区分 default 和 acceptance 消费者。增删嵌入文件、资源或 SQL 时用 `--update` 更新，提交前用 `--check` 核对。`assets/app-icon.png` 是打包图标，须保留。语言目录由 MyGo 生成强类型入口，不手编生成文件。

仓库根下使用 PowerShell，分行或用 `;`，不使用 `&&`。需要联网时可先设 `HTTP_PROXY`、`HTTPS_PROXY` 为 `http://127.0.0.1:7897`。

```powershell
$env:CGO_ENABLED = '0'
$env:GOFLAGS = '-tags=mygo_nowebview'
go vet ./...
go vet -tags 'mygo_nowebview,acceptance' ./...
go tool sqlc diff
go tool mygo i18n check
python -B scripts/build_inputs.py --check

python -B scripts/run_go_tests.py
python -B scripts/run_go_tests.py --acceptance
python -B scripts/run_go_tests.py --race
python -B scripts/run_go_tests.py --race --acceptance
python -B scripts/run_go_tests.py ./internal/core/integration_test

go build -tags 'mygo_nowebview,mygo_noinspector' -o build/dev/tokenscope.exe ./cmd/tokenscope
pwsh -NoProfile -File scripts/build_installer.ps1
```

代码格式化用 `gofmt -w <显式路径>`；SQL 与翻译目录修改后分别用 `go tool sqlc generate` 与 `go tool mygo generate`。手工整套验收用 `pwsh -NoProfile -File scripts/record-acceptance-build.ps1` 受控构建并登记 SHA，接着用 `go run ./cmd/native-acceptance --scenario all --out qa-artifacts/go-native-e2e`，用唯一证据目录避免覆盖旧记录。只查某个场景先用 `--list` 查实际名称，不直接运行验收二进制以绕过隔离驱动。

- **提交钩子**：克隆后执行一次 `git config core.hooksPath .githooks`。`scripts/pre_commit_checks.py` 按暂存区选检查；纯文档只检查文档，Go 代码按受影响项检查，构建、钩子、工作流、未知路径或清单异常走完整兜底。`--explain` 查看选择，`TOKENSCOPE_PRECOMMIT_MODE=full` 本地强制完整。CI 不减门禁，`product`（无 CGO 两模式）、`race`（CGO 两模式）和 `contracts` 必须全部成功，合并必需检查名仍为 `gate` 与 `native-ui`。正式打包与安装属于发布验收。
- 测试及验收显式注入业务路径、历史库、价格与发现上下文；禁用真实 `~/.tokenscope` 和真实 agent 数据。验收根在任何写入前拒绝用户主目录及其祖先、真实业务根与来源根的祖先/后代或别名、内部重解析点与多链接文件。旧 WebView2 偏好只在同意后读，验收路径只从已校验的隔离根派生，禁止访问宿主真实偏好。真实数据专项对账须另有明确授权，仅记录脱敏证据。
- **临时根与回收**：Go 测试入口为本轮子进程设置独立临时根和合成用户目录，普通与竞态模式不可混用。成功退出且句柄释放才回收本轮根，并核对 Windows 回收站条目；失败、中断、回收超长路径或无法核对时保留现场，不降级为永久删除或改名搬运。裸 `go test` 不代替测试包装器，也不能放宽用例自身隔离。
- **日志**：同意后写入 `~/.tokenscope/logs/`（每日滚动）。默认 info，Go 日志保留 `RUST_LOG=debug` 兼容开关。info 记生命周期、业务决策与关键路径耗时，warn 记可恢复的降级，error 记命令/任务失败，debug 记高频轮询与细节，不按文件、行或窗口事件刷屏。后台自动采集的例行进度用 debug，确有历史写入才留 info 摘要。日志启动失败降级到 stderr，不阻断业务。

## 测试与 fixture 约定

- **真实 agent 日志永不入库**：会话日志含用户代码与对话内容，属敏感数据；`.gitignore` 已兜底，测试一律使用手工合成的最小 fixture。
- **先写失败测试，再写实现**：每个 bug 修复先有能红的最小回归测试；解析类改动必须带「样例日志 → 期望事件」的 fixture 用例。
- 新适配器测试三件套：路径发现（含目录不存在的情形）、典型日志解析、畸形行容错（坏行跳过并计数，不 panic）。
- **WorkBuddy 口径要点（WB03/WB09）**：只读 `projects/` 下的 `*.jsonl`（主文件与 `<sessionId>/subagents/agent-*.jsonl`），不打开 `workbuddy.db`、不读 `traces/`、`file-history/`、`models.json`；一次调用 = 一行 = 一个 `providerData.messageId`（跨文件全局唯一），三处用量容器只取 `rawUsage` 一处；缓存真值只在 `prompt_tokens_details.cached_tokens`（缺失回退 `prompt_cache_hit_tokens`），`input = prompt − cached`（OpenAI 语义）、输出不叠加 reasoning；失败调用（`status: incomplete`）与无 `messageId` 用量行不补造事件；模型取 `providerData.model`（缺失回退 `requestModelId`）；云端会话本机无用量记录，不在统计范围。权威口径见 `docs/stats-semantics.md` §2.3。
- **Antigravity CLI 口径要点**：请求与四桶只来自目标 `transcript.jsonl`。工作区摘要与候选步骤的会话库均取受保护的只读内存快照，分别限定两列及 `steps.metadata` / `gen_metadata.data`。后者只给转写仍缺模型的同一步补值，不覆写已知转写和 checkpoint，不为无候选会话读库。冻结映射、FRESH 四桶、同会话步骤强身份、哈希复核门控和显式退选见 `docs/stats-semantics.md` §2.4、§3.3.2。`unknown` 不借名、不计价。专项本机真实数据对账仅在明确授权时单独执行，全部历史库、缓存、价格与脚本输出隔离；不使用会写真实缓存的预热命令。只回填脱敏计数、采样时刻与一致输入清单摘要前 12 位，不保留真实正文或路径。
- **Antigravity IDE 1.16.5 口径要点**：与 CLI 分列，默认关闭。每次在界面开启需单独确认，保存成功后独立采集，不改变汇总筛选。关闭时不探测安装或会话。只枚举配置根或默认根下 `conversations` 的直接子文件。先核对 Windows 安装为 1.16.5，再逐份校验会话，仅在本进程内处理。不内置生产回退凭据，验收使用独立合成数据。响应 ID 是应用内强身份，`antigravity_ide_groups` 与 `antigravity_ide_group_responses` 保存分组层级和关联，汇总/明细切换等不可证明的层级变化保留旧事实并拒绝整个会话。详见 `docs/stats-semantics.md` §2.9。
- **数据源与隐私门禁**：设置页提供十三个应用总开关。汇总筛选仅列已启用的应用，停用后历史保留，重新启用后再参与统计与展示。仅遇已有旧自定义配置才显示重置，确认后用 `ResetSourceToDefault` 保留该应用最新总开关、其他应用配置和全部历史。设置和汇总页共用 `SourceStatus.Diagnostics`，技术详情展示完整生效目录。交互安装只在同一向导的原生许可页勾选双协议，未勾选时禁用下一步，安装成功才写入。静默安装不写同意。应用启动独立核验，修订 **14** 过闸前不读写业务数据、不迁移旧偏好；旧修订 1–13 和损坏设置都不挂载业务界面。
- **精确计费**：USD 单价、金额与累计均使用 `Decimal`，日汇总费率裁决用 `BigRat`，不以浮点容差判相等。JSON/TOML 从原文解析，金额以精确十进制值传递，序列化为字符串。CCS 原费用保存在既有 TEXT 列；重导旧批次若仅有浮点舍入差异，原位补齐精度但不改变原批次覆盖边界。官方优先规则使用 v13 价格索引，旧索引从本地来源重建，不迁移设置/历史表。
- 合成夹具在 `testdata/fixtures/`，离线金标在 `testdata/golden/`，`TestGoldenReplay` 不依赖旧工具链。已有测试通过不代表目标被覆盖，跨日、时区、去重及精确费用须有定向回归。原生界面以[39 项交互台账](internal/ui/views/interaction-contracts.tsv)核对，不能用编译结果代替交互。

## 协作约定

- **先计划后执行**：新增功能 / 跨文件改动，先在 `docs/plans/active/` 写计划并等用户确认再动手。可跳过 plan 直接修复的仅限：程序报错、测试红灯、文案拼写、格式化。用户说"直接改"则跳过。
- **计划优先级与归档（用户 2026-10-11 要求）**：用户明确要求 > 较新计划 > 较旧计划 > 未确认的设计建议。全部/部分完成的旧计划均归档并标明状态，剩余任务只维护在当前整合计划；历史“保持 active”要求不阻止此归档，归档也不把待验标成通过。
- **先写不变量，再写代码**：涉及聚合口径、时间边界、去重规则时，先列出必须保持的不变量再动手。
- **文件统一 UTF-8**；写中文文档/文案后回读校验，不要用 PowerShell 内联脚本写中文。
- **人工清理（用户 2026-11-10 要求）**：文件与文件夹的清理命令一律送入 Windows 回收站，不直接永久删除；回收站操作失败时保留现场，不换用永久删除命令。
- 若用户的问题基于错误前提，**明确指出**——你是协作者，不是执行机器。
- **不在代码 / commit / 注释 / 文档中声明或暗示由 AI 生成；commit message 无 AI 署名尾缀。**
- 先理解现有代码再改；定位实现先用搜索工具粗定位，再读文件精确核对；不为"整理"顺手重构无关内容。
- 终端输出表格用标准 markdown 表格（表头下一行分隔符）即可，**不要在数据行之间额外加分割线**。

## 提交流程

### 发版检查清单（向 `main` 合入新版本前必核对）

1. **先登记上一已发布版本基线（最易遗漏）**：先执行 `git fetch origin main --tags`，确认当前最新已发布标签是否已录入 `scripts/fixtures/upgrade_baselines.json`。未录入则先运行 `python -B scripts/upgrade_baselines.py add --tag v<上一已发布版本>`，并核对标签解引用、原安装包与哈希。按目标版本执行 `python -B scripts/upgrade_baselines.py select --current-version <目标版本>`，升级起点上限 12 个，超限先评审。
2. **递增版本并本地自查**：仅涉及安装包的产品改动才运行 `python -B scripts/bump_version.py --bump <patch|minor> --summary "本轮变更说明"`（同一 PR 补修不重复加号；纯文档/CI/脚本/测试改动不递增，且 `release-change.json` 须与 `origin/main` 逐字节一致），随后执行 `python -B scripts/bump_version.py --check --base-ref origin/main` 核验。
3. **合并 PR 前核对门禁与产物**：确认基于最新 `main` 的 `gate`、`native-ui` 通过；涉及产物时，用同一次 `Install test` 运行产物核对 `build-metadata.json`、`install-test`、`upgrade-test`（及 `upgrade-chain`）的安装包/可执行文件 SHA-256 与构建提交一致。
4. **合并后跟踪发布与收尾**：合入 `main` 后持续跟进 `Release`、`CI`、`Native UI E2E` 全部绿灯（不手推标签），核对 GitHub Release 四件套（安装包、`SHA256SUMS.txt`、`build-metadata.json`、`provenance.sigstore.json`）与同次 `Release` 证据一致；新版本发完后，下一轮向 `main` 合入新版本时第一时间重复第 1 步登记刚发布的版本。

- **版本递增**：只有进入安装包的产品改动才要求递增一次 `0.x.y`，修复/维护用 patch，新功能或不兼容变化用 minor，混合取高，暂不发 `1.x`。用 `scripts/build-inputs.json` 判定 default 资源（例如法律正文虽在文档目录仍属产品）。明确排除的纯文档、CI、脚本和测试不递增、不发布；未知路径按产品处理。同一个 PR 的补修不重复加号。不发布的改动保证 `release-change.json` 与基线逐字节一致，非产品改动可以按需主动递增。
- **版本工具**：先 fetch 最新 main，再执行 `python -B scripts/bump_version.py --bump minor --summary "本轮变更说明"`（修复换 patch）。工具只同步应用的 `mygo.json` 与发布声明；不手改版本、不捎带升级依赖。`--check --base-ref origin/main` 自查，不发布时输出 `release: false`。旧版版本与隐私修订按历史 Git ref 自身布局读取，不要求工作树保留旧栈。
- **发布与升级**：合并前要求最新 main 的 PR 必需检查 `gate`、`native-ui` 通过，并用 Install test 同一运行产物核对 `upgrade-test` / `upgrade-chain` 的安装包 SHA-256 和构建提交。main 的版本不变时 Release 只跑 gate，跳过打包、安装、升级和发布；有版本变化时门禁、五场景安装、真实旧包矩阵及 `present` / `deleted` 升级链通过才由流水线发布，历史不可覆盖。新 main 推送不取消另一个版本的发布。实际安装、卸载与升级只在一次性 GitHub-hosted Runner，本机只跑契约与隔离正式包冒烟，不触碰真实用户数据。细则见[发布指南](docs/releasing.md)。
- **升级起点**：准备合入前登记上一已发布版本 `python -B scripts/upgrade_baselines.py add --tag v<上一版>`，核对标签解引用、原安装包与哈希，矩阵从 `scripts/fixtures/upgrade_baselines.json` 选固定 v0.1.0、上一版、每种持久格式的代表，最多 12 个，超出重新评审。历史 v0.1.0 固定使用 `8d1d90de` 原资产。`go run ./cmd/print-persistent-formats` 从源码常量输出，构建时由 `release_assets.py print-persistent-format` 写入 `build-metadata.json`。设置格式版本变动同步 `scripts/fixtures/settings_migrations.json`。撤回先取消在途发布，再提交登记 `withdrawn`，合入后才删除发布页。
- **失败与压测**：Native UI E2E 失败用原 `evidence.json`、`launches[]` 与日志查清来源，不以复跑碰绿代替解释。20 轮重启、跨午夜、多显示器及长时间休眠取证仍单独跟踪，20 轮压测不进 CI。不要把本地探针、真实 DPI 观测或原生缩放互称替代。
- **默认自动提交推送**：完成任何文件修改后，除非用户明确说"不 commit / 暂不提交 / 先别提交 / 不要 push"等同义要求，或存在验证失败/未解决阻断，自动执行验证 → commit → push，不再等待用户额外提醒。文档修改也算一批文件修改。
- 完成修改后：先自查（本地按暂存区选择——提交钩子只跑选中检查；要一次跑全可用 `TOKENSCOPE_PRECOMMIT_MODE=full`，未知变更、清单缺失或损坏一律完整兜底；PR CI 的完整门禁不减）→ `git add`（优先具体文件名，避免目录级 add）→ `git commit` → `git push`，**严格串行执行，禁止并行**。验证失败不得提交；禁止 `--no-verify`，不得关闭 CI 或降低验收阈值。
- commit message 遵循 **Conventional Commits 且必须有中文正文**，说明改了什么、为什么、影响范围（例：`feat(解析): 接入 Claude Code 会话日志适配器`）。
- 一个 commit 只解决一类问题。
- **严禁 `--no-verify`**；严禁未授权 push 到非当前分支。
