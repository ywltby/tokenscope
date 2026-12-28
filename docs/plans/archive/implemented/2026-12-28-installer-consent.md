# 安装前确认隐私政策与用户许可协议实施计划

2026-12-28 · 基线 v0.19.1（`1bd2d9f`）· 已确认并实施 · 目标 v0.20.0，未发布

## 实施记录

- 安装器在版本检查之后、安装目录页之前运行临时协议窗口，复用应用的离线正文和中英文界面。父子进程通过匿名事件传递就绪、提交、取消和保存失败。完成时同时校验退出码与回读成功信号。辅助程序只存放在安装器临时目录。
- Windows 设置写入按用户配置路径互斥。安装期间保留决定，安装成功后按最新配置核对原同意字段并保存。已有有效记录只读复核，配置被撤销时不会覆盖。静默安装保留部署行为。
- 两份文档同升至修订 13，设置格式仍为 9，历史库仍为 15。已登记 v0.19.1，选点为 12 个起点、24 个基础单跳。
- 本机通过设置、隐私、安装会话、Windows 父子进程、界面和升级契约测试。仅包含协议逻辑的隔离向导验证了关窗、拒绝、同意后取消、成功保存和复用。禁写测试验证原文件不变并可重试。原生修订 12 升级场景通过，真实数据指纹不变。v0.20.0 打包和隔离解包启动验证通过。
- 正式包交互新装与 v0.19.1 升级由新增的两项 `installer-consent` 作业验收。以对应提交的托管工作流结果为准，真实安装只在一次性 Runner 执行。

## 经确认的原计划

**目标**　用户在 Windows 安装器中明确同意两份文档后才能继续安装。安装成功并保存同意后，首次打开和后续启动都直接进入应用。现有启动同意页保留为兜底。

**方案**　安装器负责展示和获取决定。安装成功时，由同一用户下的 Go 进程保存决定。桌面端仍通过现有 `privacy.Gate` 检查 `settings.toml`，没有第二份授权记录。

**技术栈**　Windows x64、MyGo v0.11.1、NSIS、Go、TOML。实施时按 `executing-plans` 的任务顺序逐项验证。

## 1. 用户看到的流程

1. 双击安装包。先检查版本，禁止降级时直接说明原因。首次安装、协议更新或没有有效同意时，在选择安装目录前展示「隐私政策」「用户许可协议」两个页签。正文支持离线阅读、滚动和键盘切换。
2. 明示「点击『同意并继续安装』表示同时同意《隐私政策》和《用户许可协议》」。提供「不同意并退出」和「同意并继续安装」。关闭、Esc、拒绝都取消本次安装，不能靠默认焦点或超时自动同意。沿用安装器系统语言，英文界面注明中文正文为准。
3. 需要确认时，只有同意后才进入原有安装向导。此时仅记住本次选择。用户取消选目录、安装前检查失败或安装中途失败，都不写入新同意，也不清除原有记录。
4. 安装成功后先保存并回读同意，再允许完成页启动 TokenScope。正常首启不闪现协议页。设置中的「关于」继续提供两份文档。
5. 同一 Windows 用户已同意当前修订时，建议覆盖安装或重装直接复用。回到安装器上一步不重复询问。其他 Windows 账户各自确认。

| 情况 | 安装阶段 | 下次启动 |
|---|---|---|
| 新装、缺少记录、任一标志为 `false`、旧修订或两份修订不一致 | 展示两份文档，明确同意后才安装，成功才写入 | 保存且回读成功则直达主页 |
| 当前两份同意均有效 | 不再询问，不重写配置 | 直达主页 |
| 直接运行解压版、Debug 版，或安装后配置被删除、改成不同意 | 不依赖安装器或注册表 | 没有有效同意时回到现有同意页，拒绝退出 |
| 静默 `/S` | 建议保留无界面部署，只部署程序，不创建、补齐或修改同意，不自动启动 | 有效则进入，否则在首次交互启动时确认 |
| 配置无法读取、语法损坏、字段类型错误 | 保留原文件，显示可重试的错误，不覆盖损坏配置 | 使用现有错误与重试页，修复后重新判断 |
| 程序文件已装好但同意写入或回读失败 | 明示「已安装，未能确认协议已保存」，可重试，允许退出，不自动打开程序 | 重新读盘，只有有效记录才放行 |

静默部署是本计划唯一建议保留的无界面例外。现有安装、升级链和降级保护用 `/S` 运行。它本身不表达用户意愿，不新增 `/ACCEPT`、环境变量或默认勾选。若产品要求无同意连静默部署也禁止，应改为缺少有效同意时拒绝静默安装，同时重设计首次安装和跨修订升级验收。

## 2. 现有能力和不变量

- 唯一依据为当前用户 `~/.tokenscope/settings.toml` 的四个顶层字段。下例为计划中的修订 13。实际代码一律取 `settings.PrivacyPolicyRevision`，NSIS 不维护数字。

```toml
privacy_policy_accepted = true
privacy_policy_revision = 13
user_agreement_accepted = true
user_agreement_revision = 13
```

- `internal/core/settings/settings.go` 已有 `ReadConsent`、`consentState` 和 `AcceptPrivacyPolicy`。两个布尔量必须都为真，两个修订号必须都精确等于当前值。缺字段、未来修订、只接受一份、仅有旧 `settings.json`，均不能推定同意。未知的更高修订不能被旧安装器静默改写。
- `internal/app/privacy/privacy.go` 的 `Gate.Bootstrap` 在 `ConsentGranted` 时已直接初始化。保留 `NeedsConsent`、`BlockedError`、重试、退出和防重复启动逻辑。拒绝只结束本次操作，不在磁盘上写 `false` 或改写既有记录。
- 同意前只做必要的安装前检查、显示离线正文和核验记录。不得初始化业务日志、历史库、价格、来源探测、旧 WebView2 偏好迁移、后台任务、托盘或业务网络。安装器不调用 `initializeRuntime`。现有 Antigravity IDE 单项授权、CCS 手动导入等独立开关保持原样。
- 复用同一用户目录解析规则，不接受命令行传入配置路径。无论安装位置、启动方式、是否携带完成页参数，都重新核验当前用户自己的记录。

## 3. 实施任务

### A. 先锁定同意判断和写入边界

涉及 `internal/core/settings/settings.go`、`internal/core/settings/settings_wire.go`、`internal/core/settings/settings_test.go`、`internal/app/privacy/privacy.go`、`internal/app/privacy/privacy_test.go`、`cmd/tokenscope/runtime.go`。

- [x] 先写表驱动测试覆盖四字段组合、缺失、大小写错拼、重复键、错误类型、未来版本、旧 JSON、损坏和拒绝写入。运行设置和隐私测试，记录新增失败用例。
- [x] 当前 `ReadConsent` 经 `loadTOML` 解码整份设置。保留它的严格校验契约。提取四字段解码函数，新增只读预检 `PeekConsent`，共用 `readTOML`、`fieldTable.readAll` 和 `consentState`。预检解析 TOML 语法，只解码四字段，不导入旧 JSON，不提前初始化其他设置。安装器和桌面 `Gate` 均用它决定是否展示协议，预检通过本身不能启动业务。
- [x] `initializeRuntime` 在启动日志和迁移前已经加载完整配置。将此处的 `settings.Load` 换成只读当前 TOML 的严格加载，校验同一份快照中的完整配置和同意状态，不得在文件消失时回读 JSON 或默认值。状态变化时返回重新检查，其他配置错误进入可恢复错误页。保留 `timezone=7` 即使四项齐全也不得挂载业务树的回归用例。
- [x] 复用应用的原子写入和路径校验。已有 TOML 用保留其他键的更新方式一次提交四项，覆盖时重新读取最新配置，测试未知键、来源目录、代理、时区、筛选及主题均不丢失。禁止 NSIS 文本替换或直接用默认配置覆盖。若只有旧 JSON，在明确同意且安装成功后才走既有设置迁移，避免空 TOML 遮住旧偏好。旧 WebView2 偏好仍留给应用启动处理。
- [x] 现有 `writeMu` 只保护单个进程。写入前核实旧实例已退出，对安装与启动竞争使用同一用户的短时互斥与最新文件校验。若同意记录在交互期间被撤销或更改，禁止旧决定覆盖新选择，回到确认流程。完成写入后用 `ReadConsent` 回读。测试并发、半写、目录不可写和重复提交。

### B. 先验证安装入口，再复用原生协议界面

涉及 `build/installer.nsh`、拟新增的 `cmd/installer-consent/`、`internal/ui/dialogs/privacy_consent.go`、`locales/zh-Hans.json`、`locales/en.json`、`scripts/test_installer_nsh.py`、`scripts/test_build_paths.py`。

- [x] 先加安装顺序契约。锁定的 MyGo 源码 `cmd/mygo/nsis.go` 中，`MUI_PAGE_DIRECTORY`、`MUI_PAGE_INSTFILES`、`MUI_PAGE_FINISH` 先于项目 `installerInclude` 展开。直接在 `build/installer.nsh` 追加 `Page` 无法前置；`customUnPage` 仅属于卸载器。保持原版 MyGo，先验证 `customInit` 能在目录页之前完成确认。
- [x] 用安装器专用的短生命周期 Go 程序承载确认窗口。建议在打包时用 `go build -tags mygo_nowebview,mygo_noinspector` 构建到独立临时路径，通过 `build/installer.nsh` 的编译期指令调用构建脚本并用 `File` 内嵌，运行时只释放到 `$PLUGINSDIR`。保留 `go tool mygo build -platform windows/amd64` 单入口，验证干净检出、中文与空格路径、缺失或陈旧程序阻断打包、退出清理、NSIS 根目录仍只有一个 `tokenscope.exe`。不启动已安装的旧程序，不改变应用资源目录。
- [x] 从现有 `dialogs.PrivacyConsent` 提取可传入操作文案的展示部分。复用 `LegalBody`、`docs/embed.go` 和相同双语目录。安装器只负责本次选择，桌面兜底页保留「同意并继续」。辅助程序不占用桌面单实例锁，不读取持久化主题，不写日志、窗口状态或业务文件。
- [x] 首先用最小原型验证「显示、拒绝退出、同意后回到向导、取消向导不落盘、安装尾部提交」五个动作，再做界面细节。若打包工具无法在合适时点提供辅助程序，先解决打包入口，不把协议页挪到安装完成后。

### C. 把一次选择和一次安装绑定

涉及 `build/installer.nsh`、`cmd/installer-consent/`，拟新增 `internal/app/installerconsent/` 的会话逻辑和测试。

- [x] `customInit` 保留 `TSReadInstallState → TSPreventDowngrade`。静默分支保持现有目录检查，不启动确认程序。交互分支在目录页前启动确认程序，等待「已有有效记录」「本次同意」「取消」「错误」之一。只允许前两种继续。确认前不关闭旧应用、不写安装目录或安装注册项。
- [x] 推荐由同一个辅助进程在内存中持有用户决定。采用本次安装专属的 Windows 进程句柄与事件传递「允许继续」「提交」「完成」信号，限制为本用户和本次会话。父进程同时等待子进程退出，子进程也监视父进程退出。单纯等待进程结束的 `ExecWait` 无法跨安装阶段保存这次决定。禁止持久化待同意文件、公开无需交互的授权命令或在安装阶段直接调用桌面 `Gate.Accept`。
- [x] 保留 `Section "-TokenScopeGuard"` 对最终目录、版本、旧目录及进程退出的复核。交互路径在执行关闭旧版等操作前检查本次确认仍然有效。取消、窗口关闭、父进程中止、安装失败和辅助程序异常退出时丢弃未提交决定，释放句柄。等待用户阅读不设自动确认时限，进程故障及提交等待有明确超时。
- [x] 在 `customInstall` 末尾 `ts_install_done` 的成功路径，所有可能中止的安装操作完成后、完成页运行应用之前发出提交信号。只有本次明确同意才允许保存，已有有效记录仅复核。提交期间禁用提前启动。写入或回读出错时区分「文件已安装」与「同意尚未确认」，不删除新文件或原始配置，不谎报保存成功。
- [x] 增加状态转换测试。没有点击就收到提交、上次安装留下的信号、重复提交、用户同意后取消、旧进程拒绝退出、写入期间另一个实例启动，都不能绕过确认或覆盖更新后的配置。

```text
安装器    检查版本 → 核验有效同意或展示协议 → 选择目录 → 最终检查 → 执行安装 → 确认保存 → 完成
辅助程序  只读检查 → 等待用户决定 → 在内存中保留决定 → 收到本次安装成功信号 → 必要时写入并回读
应用      检查四字段 → 有效则加载完整配置并复核 → 启动业务
                     → 缺失、不同意或修订不符 → 原有同意页
                     → 配置不可读 → 错误与重试
```

### D. 同步两份正文、修订号和发布说明

- [x] `docs/privacy.md`、`docs/terms.md` 当前明确写着首次运行或更新后在应用内点击同意。改为安装前确认、启动核验、无有效记录时回退。保留「仅下载、安装或保留程序不构成同意」，写清静默安装和拒绝后的行为。
- [x] 正文发生变化，按 `scripts/bump_version.py` 的规则，计划将共同修订从 12 升至 13。旧修订 1–12 均需重新确认一次。四字段结构不变，`SettingsFormatRevision` 保持 9，历史库不升级。版本号与修订号分别管理。
- [x] 同步 `internal/app/privacy/docs_embed_test.go`、`internal/core/settings/settings_test.go`、`internal/e2e/harness.go`、`internal/e2e/scenarios_privacy.go` 和相关修订夹具。校验安装器、启动页、关于页引用同一正文和修订。保留所有历史修订用例，不能把历史版本的原始修订统一改成 13。
- [x] 更新 `README.md`、`DESIGN.md`、`CLAUDE.md`、`docs/releasing.md` 以及中英文文案。翻译入口用 `go tool mygo generate` 生成。按需更新 `scripts/build-inputs.json`，确保安装器辅助程序或相关资源变动会触发构建和安装验收。

### E. 正式包验收和交付

- [x] 新增 `scripts/test_installer_consent.ps1`，复用 `scripts/test_install.ps1` 和 `scripts/installed_native_uia.ps1` 的安装与窗口检查。通过实际安装器控件阅读、拒绝、同意和取消，验证同意前未安装、到达目录页仍未写同意、安装完成后首次启动直达主页且只初始化一次。不得通过预填 TOML 模拟安装器点击。
- [x] 保留 `scripts/test_upgrade.ps1`、`scripts/test_upgrade_chain.ps1`、`scripts/upgrade_test_helpers.ps1` 原有静默升级和同意前零业务验证。新增 v0.19.1 → 目标版交互升级，核实修订 12 在安装阶段确认一次，后续首启不再弹窗，既有历史、偏好与自定义配置保留。再覆盖同修订重装、删除配置、手动改成 `false`、拒写、损坏及直接启动。
- [x] 在 `.github/workflows/install-test.yml` 和 `.github/workflows/release.yml` 用独立干净 Runner 验证交互安装，避免污染现有静默测试。记录安装前后设置变化、程序和安装包哈希、正文修订、进程退出及首次启动行为。保留 `scripts/verify_go_package.ps1` 对直接解包运行且没有记录时必须出现同意页的检查。更新工作流契约测试。
- [x] 只在一次性 GitHub 托管 Windows Runner 进行真实安装、卸载和升级。本机测试使用合成目录和隔离验收入口。不能用关闭同意检查、代填配置、删减升级起点或放宽原验收条件换取通过。

## 4. 实施时的验证命令

先在每个任务中新增失败用例，再实现并重跑对应测试。以下命令在仓库根目录的 PowerShell 执行，完整门禁仍按 `CLAUDE.md` 运行。

```powershell
$env:CGO_ENABLED = '0'
$env:GOFLAGS = '-tags=mygo_nowebview'
python -B scripts/run_go_tests.py ./internal/core/settings ./internal/app/privacy ./cmd/tokenscope
python -B scripts/run_go_tests.py ./internal/app/installerconsent ./cmd/installer-consent ./internal/ui/dialogs ./internal/e2e
python -B -m unittest discover -s scripts -p 'test_build_paths.py'
python -B -m unittest discover -s scripts -p 'test_*install*.py'
python -B -m unittest discover -s scripts -p 'test_*upgrade*.py'
pwsh -NoProfile -File scripts/test_install_helpers.ps1
pwsh -NoProfile -File scripts/test_upgrade_helpers.ps1
go tool mygo i18n check
python -B scripts/build_inputs.py --check
pwsh -NoProfile -File scripts/record-acceptance-build.ps1
go run ./cmd/native-acceptance --list
go run ./cmd/native-acceptance --scenario all --out "qa-artifacts/installer-consent-$(Get-Date -Format yyyyMMddHHmmss)"
```

**完成标准**　首次交互安装只确认一次。拒绝或安装取消没有新增持久授权。安装成功且配置有效时启动没有协议弹窗。任一标志失效时启动仍能确认或退出。损坏配置不被覆盖。所有路径均有同意前零业务、保存成功后才初始化的证据。

**发布边界**　本轮从 v0.19.1 递增到 v0.20.0。登记 v0.19.1 原始资产后重新选点。按已发布元数据只读预演，v0.19.1 与 v0.19.0 持久格式相同，选点仍为 12 个、24 个基础单跳，另保留四项补充和两条连续升级链。实施完成后按项目规范验证、分项提交与推送，发布另行决定。
