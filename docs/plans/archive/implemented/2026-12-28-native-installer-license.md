# Windows 安装向导原生协议页实施计划

2026-12-28 · 基线 v0.20.0（`8682467e`）· 已确认并实施 · 目标 v0.20.1，未发布

## 实施与验收记录

- 产品提交 `a556f18a8052ecfe44e7de60829e7125abe1f4c6`。全新交互安装、记录缺失或修订不符时，同一个安装向导依次显示许可协议、安装目录、安装进度和完成页。原生复选框初始清空，勾选后才能点「下一步」。返回后取消勾选会再次禁用「下一步」。
- 通过 `pwsh -NoProfile -File scripts/build_installer.ps1` 调用原版 MyGo。编译适配器 `cmd/installer-nsis` 核对临时模板顺序，只在目录页前插入一次 `build/installer-license.nsh`。两份离线正文按顺序生成临时 UTF-8 文件 `agreements.txt`，带编码标记。启用原生强制勾选，离开许可页时复核控件。
- `ts-consent.exe` 不创建窗口。沿用 `installerconsent.Review` 的等待回调及现有提交、撤销检查。向导通过匿名事件区分免确认、需要确认和本次接受，只有成功安装后才提交。复用项目的应用内同意页做启动兜底。双协议修订 14，历史库 15 和设置格式 9 均未变化。
- 本地完整提交检查通过，包括 489 项 Python 测试、PowerShell 安装及升级契约、Go 普通与验收构建及相应竞态检测。中英文隔离向导验证了切页、回退、勾选、取消、成功与复用。中文隔离配置另测了未勾选时的回车与快捷键。干净检出重新打包并隔离解包，验证无记录启动出现应用内确认。
- [Install test 52324661378](https://github.com/ywltby/tokenscope/actions/runs/52324661378) 的 34 个作业均通过。新装和从 v0.20.0 升级在同一窗口核对两份正文、修订号、末段与往返操作。拒绝、关闭、勾选后取消、同修订重装均未改写配置。安装成功后首启直接进入汇总，旧版 3 条合成请求、历史库及自定义偏好保留。
- 托管安装包 SHA-256 为 `902c3edb68831ff74ab67bcb188eff86434df9634a18ef502bbef20707a50471`，主程序为 `d05bf7810b6402a1685ca3a98513a567fbe57c7f06f040e88d1a2a89389cbd29`。同次正式包检查、静默安装、2 项交互安装、28 项单次升级和 2 条连续升级链的提交与两项哈希均已核对。登记 v0.20.0 后升级链仍覆盖 12 个历史起点。
- [Native UI E2E 52324670143](https://github.com/ywltby/tokenscope/actions/runs/52324670143) 通过，包含修订 13 的旧同意记录启动回退。按用户要求保留分支，未合入主线，未发布。

## 经确认的原计划

**目标**　把两份协议放进现有 TokenScope 安装向导，在「选择安装位置」之前通过一个原生复选框控制「下一步」。取消独立的 MyGo 协议窗口。

**实现**　沿用 MyGo v0.11.1、NSIS Modern UI 2 和当前用户的 `settings.toml`。原生许可页显示两份完整离线文档，安装器负责交互。Go 只做无界面的状态核验及安装成功后的原子保存。按 `executing-plans` 分步实现和验证。

## 用户实际看到的流程

1. 双击安装包。版本检查通过并且当前用户没有有效同意时，在同一个「TokenScope 安装」窗口显示「许可协议」。保留原有标题栏、图标、尺寸、系统语言和底部按钮栏。
2. 上方是可滚动、可用键盘阅读的正文框。按顺序显示《隐私政策》和《用户许可协议》，两份文档均有标题和修订号。下方只有一个原生复选框「我已阅读并同意《隐私政策》和《用户许可协议》」。默认未勾选，「下一步」灰显。无需滚到底。按 Enter、快捷键或等待都不能自动同意。
3. 勾选后「下一步」启用，取消勾选再次禁用。点击「下一步」在原窗口进入用户截图中的「选择安装位置」，沿用「安装」和「取消」。从目录页点「上一步」能回到协议页，保留本次勾选，取消勾选即禁止再次前进。
4. 取消、关闭或安装失败均不新增同意记录。成功安装后才保存、回读并允许从完成页打开 TokenScope。有效记录直接进应用，同修订覆盖安装免重复确认。静默 `/S` 只部署，应用启动时保留现有核验、缺失时确认及损坏时重试逻辑。

## 一、让原生许可页排在目录页前

**涉及**　`build/installer.nsh`、拟新增 `build/installer-license.nsh`、打包入口及 `scripts/test_installer_nsh.py`、`scripts/test_build_paths.py`。

- [ ] 先写失败用例，要求实际送给 NSIS 的安装页依次为 `MUI_PAGE_LICENSE`、`MUI_PAGE_DIRECTORY`、`MUI_PAGE_INSTFILES`、`MUI_PAGE_FINISH`，各出现一次。卸载页不变。禁止另起顶层协议窗口。
- [ ] 原版 MyGo 的 `cmd/mygo/nsis.go` 在目录页、进度页、完成页之后才引入 `windows.installerInclude`。`customUnPage` 仅用于卸载。先用不写注册表、不安装程序的隔离向导验证前置页、回退及中英文控件。
- [ ] 在编译临时 `installer.nsi` 前引入项目的许可页定义。优先使用原版工具支持的前置入口。若锁定版本没有入口，使用仅本次打包生效的编译适配器，在唯一的 `!insertmacro MUI_PAGE_DIRECTORY` 前插入一行 `!include`。对输入路径、模板顺序和插入次数做断言，调用预先解析的真实 `makensis`，保留原参数、资源、签名与卸载逻辑。不得修改模块缓存、系统 NSIS 或全局 PATH。保证本地、安装验收和发布使用相同入口，无法插入时构建失败。
- [ ] 许可页声明使用 NSIS 自带的强制勾选能力。文案由安装器语言选择。验证简中和英文的下一步文字、复选框宽度和键盘焦点。

```nsis
!define MUI_PAGE_CUSTOMFUNCTION_PRE TSConsentPagePre
!define MUI_PAGE_CUSTOMFUNCTION_LEAVE TSConsentPageLeave
!define MUI_LICENSEPAGE_CHECKBOX
!define MUI_LICENSEPAGE_CHECKBOX_TEXT "$(TSConsentCheckbox)"
!define MUI_LICENSEPAGE_BUTTON "$(^NextBtn)"
!insertmacro MUI_PAGE_LICENSE "${TS_LICENSE_FILE}"
```

- [ ] 从 `docs/privacy.md` 和 `docs/terms.md` 构建临时离线正文，验证原文顺序、完整性、中文、换行、特殊字符和末段。避免将 Markdown 控制字符或不可用的链接作为交互控件。更新 `scripts/build_inputs.py` 和 `scripts/build-inputs.json` 所需输入，以及 `.github/workflows/install-test.yml` 和 `.github/workflows/release.yml` 中的构建路径与触发条件。

## 二、移除独立窗口并保持写入边界

**涉及**　`cmd/installer-consent/main_windows.go`、`internal/app/installerconsent/session.go`、`build/installer.nsh`、`internal/ui/dialogs/privacy_consent.go`、`locales/zh-Hans.json`、`locales/en.json` 及相应测试。

- [ ] 先补失败用例。覆盖未勾选、返回后取消勾选、未确认就收到提交、取消向导、旧程序拒绝退出、安装失败、写入失败重试和等待期间撤销同意。
- [ ] 删除安装专用的 MyGo 窗口创建、运行循环、独立按钮和对应翻译。保留应用内兜底同意页和关于页。无界面辅助程序不加载桌面 UI、不接受命令行授权、不写待确认文件。
- [ ] 在版本检查后通过匿名事件明确区分已有有效记录与需要勾选。已有记录跳过许可页，安装结束只复核。需要确认时，只有在许可页通过并进入最终安装检查后才通知辅助进程本次选择。中止、取回上一步、丢失父进程等情况不得利用旧信号放行。
- [ ] 保留降级保护、目录校验、旧进程退出、原有迁移和卸载保护。成功路径仍在 `ts_install_done` 后提交，复用四字段检查、并发保护、原子写入和回读，失败禁止自动启动。静默路径不启动协议辅助程序。

## 三、同步文档及修订

- [ ] 两份现行正文都明确写了「同意并继续安装」。将其更新为勾选后点击「下一步」，保留启动兜底行为。按仓库正文变更规则，共同修订由 13 升至 14，旧修订用户需重新确认一次。设置格式仍为 9，历史库仍为 15，采集和计价范围不变。
- [ ] 同步 `internal/core/settings/settings.go`、`internal/app/privacy/docs_embed_test.go`、`internal/e2e/scenarios_privacy.go` 及相关夹具。保留既有旧修订用例，新增修订 13 升级。同步 `README.md`、`DESIGN.md`、`CLAUDE.md`、`docs/releasing.md`。
- [ ] 从原始发布附件登记 v0.20.0，按安装交互修复递增 patch。基线不变时目标 v0.20.1。版本号只通过 `scripts/bump_version.py` 生成。

## 四、真实窗口验收与交付

- [ ] 修改 `scripts/test_installer_consent.ps1`、`scripts/installed_native_uia.ps1` 和相关契约测试，取消对独立窗口按钮的依赖。对同一安装器 PID 和顶层 HWND 验证正文、原生复选框、下一步禁用 → 启用 → 禁用 → 启用、前进和返回。记录许可页、目录页截图和控件状态。任一阶段弹出独立协议窗口即失败。
- [ ] 在操作前确认该页整组控件已就绪。尤其是完成页，须在同一轮读取到可用的完成按钮及两个复选框，不能仅凭按钮标题切换就使用上一页控件快照。超时保留原始控件证据。
- [ ] 分别验证新装、拒绝、关窗、勾选后取消、v0.20.0 交互升级、同修订重装、静默安装、直接解包和安装后撤销。确认到达目录页仍未写入，安装后两份记录一致，首启不闪协议页，历史与偏好保留。实际安装、卸载及升级只在一次性 GitHub 托管 Windows Runner 上执行。

```powershell
$env:CGO_ENABLED = '0'
$env:GOFLAGS = '-tags=mygo_nowebview'
python -B -m unittest discover -s scripts -p 'test_*install*.py'
python -B -m unittest discover -s scripts -p 'test_build_paths.py'
python -B -m unittest discover -s scripts -p 'test_*upgrade*.py'
pwsh -NoProfile -File scripts/test_install_helpers.ps1
pwsh -NoProfile -File scripts/test_upgrade_helpers.ps1
go tool mygo generate
go tool mygo i18n check
python -B scripts/run_go_tests.py ./cmd/installer-consent ./internal/app/installerconsent ./internal/core/settings ./internal/app/privacy ./internal/ui/dialogs ./internal/e2e ./cmd/tokenscope
python -B scripts/build_inputs.py --check
python -B scripts/bump_version.py --check --base-ref origin/main
```

**完成标准**　全新交互安装全程只有同一个安装向导。初始未勾选无法前进，勾选后进入目录页。安装完成并保存成功后直接进入应用。项目门禁及同提交的安装和原生界面验收通过后归档证据。实施时按仓库规范提交推送，发布另行决定。
