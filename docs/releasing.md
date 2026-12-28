# Windows 构建与发布

## 准备版本

1. 获取最新 `origin/main` 和标签。从已公开的原始资产登记上一版，登记器下载附件并核验 SHA-256，不重建历史安装包。
2. 用 `bump_version.py` 更新唯一版本源 `mygo.json` 与 `release-change.json`。产品改动必须递增版本；版本不变时，发布声明应与基线逐字节相同。
3. 对最新 main 检查版本、升级起点和共同同意修订。隐私政策或用户许可协议正文变更时，修订号必须高于基线。只用 Go 工具验证当前源码，历史 Rust 布局由版本工具对 Git 标签只读兼容。

```powershell
git fetch origin main --tags
python -B scripts/upgrade_baselines.py add --tag v0.11.0
python -B scripts/bump_version.py --bump minor --summary "本轮变更说明"
python -B scripts/bump_version.py --check --base-ref origin/main
```

## 从干净检出复验安装包

```powershell
$env:TOKENSCOPE_PRECOMMIT_MODE = 'full'
python -B scripts/pre_commit_checks.py
$env:CGO_ENABLED = '0'
$env:GOFLAGS = '-tags=mygo_nowebview'
pwsh -NoProfile -File scripts/build_installer.ps1
pwsh -NoProfile -File scripts/verify_go_package.ps1 -InstallerPath build/windows-amd64/tokenscope-setup-0.12.0-amd64.exe -OutDir qa-artifacts/package-smoke
```

上面的登记以 v0.11.0 为升级起点示例。复验时按当前版本替换安装包文件名。生产包不带 `acceptance`。打包脚本调用 `go.mod` 锁定的原版 MyGo，在本次构建的临时 NSIS 脚本中，将项目许可页插在目录页之前。编译器适配器只在打包进程生效，缺少许可页或模板顺序变化会阻止构建。校验器在隔离目录解包，验证内嵌版本、干净的源码提交、零 WebView2 加载符号、忽略 `MYGO_AUTOMATION`、真实原生窗口渲染及 SHA-256。不在开发机执行实际安装、卸载或跨版本升级，不触碰本机真实数据。

## 远端工作流

- `CI` 和 `Native UI E2E` 在 PR 与 main 运行。CI 分开执行无 CGO 和竞态检查。原生端到端验收运行注册表中的全部场景。
- `Install test` 在涉及产物的 PR 运行，可通过 `workflow_dispatch` 实跑；`Native UI E2E` 也有独立手动入口。两者都不发布。
- `Release` 监听 main 与版本标签。main 版本不变时只跑发布门禁。版本递增后，同一份生产安装包依次通过包内程序实测、五个静默安装场景、交互安装确认、按登记起点的升级矩阵及两条连续升级链，再创建标签和 GitHub Release；0.x 产物标为预发布。同一 SHA 的重跑互相替换，不取消其他 SHA 的发布。
- 验证通过后由发布作业创建版本标签，不提前手推标签。已公开的标签和附件不能覆盖或指向另一个提交。

## 交互安装确认

`install-test.yml` 和 `release.yml` 的 `installer-consent` 在独立的 GitHub 托管 Windows Runner 上分别验收新装与从 v0.20.0 升级。使用同一份构建产物，核对提交、版本和 SHA-256。通过 UIA 校验同一向导窗口中的两份正文、初始禁用、勾选后前进、返回取消勾选、关闭、取消、保存、首次启动和同修订重装。旧版通过自己的界面确认修订 13，保留历史和自定义设置。下载 `installer-consent-evidence-*` 查看向导截图、勾选与按钮状态、进程退出、设置指纹和首启汇总。两项均通过才可发布。

`/S` 不运行确认程序、不代写同意、不自动打开应用。保留原静默升级矩阵、连续升级链和直接解包时的启动同意检查。不得在开发机执行真实安装验收。

## 防降级与修订 7 取证

- Go 安装器在静默和交互模式下都拒绝自身降级。Hosted 验收用同一正式安装包以 /S 分别面对更高版本的原生键、历史护栏键及双键，要求退出码 2。回执记录受保护文件、已安装主程序与注册状态的前后指纹，以及还原合成版本后的复核。
- Go 安装保留无 DisplayName 的历史护栏键，记录 SystemComponent=1、当前 DisplayVersion、InstallLocation 与 UninstallString。v0.2.0–v0.11.0 的交互维护页据此识别已安装较新版本并禁用「不卸载继续安装」。v0.2.0 和 v0.11.0 使用原版真实安装包做 UIA 复核，只进入维护页并取消，不执行安装或卸载。若 Runner 的 UIA 将标准控件报告为 Pane，仍按 PID、窗口句柄、文案和状态绑定控件，并用原生辅助功能核对其真实角色；回执记录实际执行的辅助功能动作。回执将界面的「已安装较新版本」与同一场景的护栏版本及前后指纹对应。
- v0.1.0 未启用禁止降级。已发布的 Tauri CLI ≤ 2.12.1 二进制在 /S 跳过版本比较，护栏不保证旧包静默拒绝，也不以旧包的静默退出码核销防降级。[Tauri 上游 #16221](https://github.com/tauri-apps/tauri/issues/16221)
- 对 v0.11.0 的修订 6→7 重同意，Windows Security 4663 必须在同一正式包 PID 上证明点击前零内容读取、点击后精确读取历史库和三份 LevelDB 文件。审计校验已生效，轮询更新查询截止时刻，按真实卷映射统一设备路径和盘符。缺失阳性对照仍阻断。

## 附件与来源证明

发布附件包括 Windows amd64 NSIS 安装包、`SHA256SUMS.txt`、`build-metadata.json` 与 `provenance.sigstore.json`。核对安装包 SHA-256，也可验证 GitHub 构建来源证明。

```powershell
Get-FileHash .\tokenscope-setup-0.12.0-amd64.exe -Algorithm SHA256
gh attestation verify .\tokenscope-setup-0.12.0-amd64.exe --repo ywltby/tokenscope
```

GitHub 来源证明不是 Windows Authenticode 代码签名。构建作业只增加来源证明所需权限，发布作业单独获得写权限；工作流核对身份后才创建或补齐同一 SHA 的草稿并公开。
