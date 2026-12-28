#Requires -Version 7
# 只在一次性托管 Windows Runner 操作真实向导。每种起点使用单独的机器。
param(
    [Parameter(Mandatory)][string]$InstallerPath,
    [Parameter(Mandatory)][string]$AppVersion,
    [Parameter(Mandatory)][string]$ExpectedCommit,
    [Parameter(Mandatory)][ValidateSet('fresh','upgrade')][string]$Scenario
)
$ErrorActionPreference = 'Stop'
. (Join-Path $PSScriptRoot 'install_test_helpers.ps1')
. (Join-Path $PSScriptRoot 'installer_helpers.ps1')
. (Join-Path $PSScriptRoot 'upgrade_test_helpers.ps1')
Assert-HostedInstallRunner
Assert-NoAliveTokenScope
$dataDir = Join-Path $env:USERPROFILE '.tokenscope'
$settings = Join-Path $dataDir 'settings.toml'
$evidence = Join-Path $env:RUNNER_TEMP 'tokenscope-install-evidence'
New-Item -ItemType Directory -Path $evidence -Force | Out-Null
if ((Get-UninstallEntry) -or (Get-TokenScopeUninstallKey legacy) -or (Test-Path -LiteralPath $dataDir)) {
    throw '交互安装必须从干净的托管 Runner 开始'
}
$assets = Join-Path $PSScriptRoot 'release_assets.py'
$metadata = Invoke-UpgradePython @($assets,'verify','--directory',(Split-Path -Parent $InstallerPath),
    '--commit',$ExpectedCommit,'--version',$AppVersion)
Assert-CurrentInstallerIdentity -Path $InstallerPath -AppVersion $AppVersion -ExpectedCommit $ExpectedCommit -Metadata $metadata
$revision = [int](Invoke-UpgradePython @((Join-Path $PSScriptRoot 'upgrade_baselines.py'),'privacy-revision')).privacy_revision
$result = [ordered]@{
    pass=$false; scenario=$Scenario; current_commit=$ExpectedCommit; current_version=$AppVersion
    revision=$revision; installer_sha256=$metadata.installer_sha256; operations=@()
}

Add-Type -TypeDefinition @"
using System;
using System.Runtime.InteropServices;
public static class WizardControl {
    [StructLayout(LayoutKind.Sequential)] public struct Bounds { public int Left, Top, Right, Bottom; }
    [DllImport("user32.dll")] public static extern bool GetWindowRect(IntPtr hwnd, out Bounds rect);
    [DllImport("user32.dll")] public static extern bool PrintWindow(IntPtr hwnd, IntPtr hdc, uint flags);
    [DllImport("user32.dll")] public static extern bool PostMessage(IntPtr hwnd, uint msg, IntPtr w, IntPtr l);
    [DllImport("user32.dll")] public static extern IntPtr SendMessage(IntPtr hwnd, uint msg, IntPtr w, IntPtr l);
}
"@
function Invoke-WizardButton {
    param($Button)
    $hwnd = $Button.Handle
    if (-not $Button.Enabled -or -not $hwnd -or -not [WizardControl]::PostMessage($hwnd,0xF5,0,0)) {
        throw "无法操作安装向导按钮 $($Button.Name)"
    }
}

function Invoke-NativeButton {
    param($Button)
    $Button.Element.GetCurrentPattern([System.Windows.Automation.InvokePattern]::Pattern).Invoke()
}

function Save-WizardPage {
    param($Wizard,[string]$Name)
    $hwnd = [IntPtr]$Wizard.Hwnd
    $bounds = [WizardControl+Bounds]::new()
    if (-not [WizardControl]::GetWindowRect($hwnd,[ref]$bounds)) { throw '无法读取向导尺寸' }
    $image = [Drawing.Bitmap]::new(($bounds.Right - $bounds.Left),($bounds.Bottom - $bounds.Top))
    try {
        $graphics = [Drawing.Graphics]::FromImage($image)
        try {
            $dc = $graphics.GetHdc()
            try {
                if (-not [WizardControl]::PrintWindow($hwnd,$dc,2)) { throw '无法截取安装向导' }
            } finally { $graphics.ReleaseHdc($dc) }
        } finally { $graphics.Dispose() }
        $image.Save((Join-Path $evidence "$Name.png"),[Drawing.Imaging.ImageFormat]::Png)
    } finally { $image.Dispose() }
}

function Wait-WizardPage {
    param($Wizard,[ValidateSet('license','directory','finish')][string]$Page)
    $deadline = [DateTime]::UtcNow.AddSeconds(60)
    do {
        $child = $Wizard.Child
        $child.Refresh()
        if (-not $child.HasExited -and $child.MainWindowHandle -ne [IntPtr]::Zero) { throw '协议辅助进程创建了独立窗口' }
        $nodes = @(Get-InstalledNativeNodes -Context $Wizard)
        if ($nodes.Count -gt 0) {
            if (-not $Wizard.Hwnd) { $Wizard.Hwnd = $nodes[0].Window }
            if ($nodes[0].Window -ne $Wizard.Hwnd) { throw '安装向导更换了顶层窗口' }
        }
        # Finish can be painted while the previous page's controls are disappearing.
        # Require all controls from one enumeration, including the two finish options.
        $controls = @{}
        foreach ($node in $nodes) {
            if ($node.AutomationId -and $node.Handle) { $controls[$node.AutomationId] = $node }
        }
        $next = $controls['1']
        switch ($Page) {
            'license' {
                if ($next.Name -match '^(Next|下一步)' -and $controls['1000'] -and
                    $controls['1034'].Enabled -and $controls['2'].Enabled) { return $controls }
            }
            'directory' {
                if ($next.Enabled -and $next.Name -match '^(Install|安装)' -and
                    $controls['1019'] -and $controls['2'].Enabled) { return $controls }
            }
            'finish' {
                if ($next.Enabled -and $next.Name -match '^(Finish|完成)' -and
                    $controls['1203'].Enabled -and $controls['1204'].Enabled) { return $controls }
            }
        }
        Start-Sleep -Milliseconds 150
    } while ([DateTime]::UtcNow -lt $deadline)
    $nodes | Select-Object Window,AutomationId,ControlType,Enabled,Handle,Name | ConvertTo-Json |
        Set-Content -LiteralPath (Join-Path $evidence "$Page-timeout.json") -Encoding utf8NoBOM
    throw "没有出现完整向导页 $Page，当前控件 $($controls.Keys -join ', ')"
}

function Assert-LicenseState {
    param($Wizard,[bool]$Checked)
    $deadline = [DateTime]::UtcNow.AddSeconds(5)
    do {
        $controls = Wait-WizardPage $Wizard license
        $value = [WizardControl]::SendMessage($controls['1034'].Handle,0xF0,0,0).ToInt32()
        if ($value -eq [int]$Checked -and $controls['1'].Enabled -eq $Checked) {
            $Wizard.States += [ordered]@{ checked=$Checked; next=$controls['1'].Enabled; hwnd=$Wizard.Hwnd }
            return $controls
        }
        Start-Sleep -Milliseconds 100
    } while ([DateTime]::UtcNow -lt $deadline)
    throw "许可页应勾选=$Checked，实测勾选值=$value，下一步可用=$($controls['1'].Enabled)"
}

function Confirm-WizardDocuments {
    param($Wizard,[string]$Action)
    $controls = Assert-LicenseState $Wizard $false
    $body = $controls['1000'].Name
    $choices = @('我已阅读并同意《隐私政策》和《用户许可协议》',
                  'I have read and agree to the Privacy Policy and License Agreement.')
    $lastLine = (Get-Content -LiteralPath (Join-Path $PSScriptRoot '../docs/terms.md') -Encoding utf8 -Tail 1).Trim()
    if ($controls['1034'].Name -cnotin $choices -or
        $body -cnotmatch '(?s)^TokenScope 隐私政策.*TokenScope 最终用户许可与免责协议' -or
        [regex]::Matches($body,"共同同意修订号：$revision(?![0-9])").Count -ne 2 -or
        -not $lastLine -or -not $body.TrimEnd().EndsWith($lastLine)) { throw '许可页正文、修订号或复选框不完整' }
    if ($Action -eq 'decline') { Invoke-WizardButton $controls['2']; return }
    if ($Action -eq 'close') {
        if (-not $Wizard.Process.CloseMainWindow()) { throw '无法关闭协议页' }
        return
    }
    Save-WizardPage $Wizard "$Action-license"
    Invoke-WizardButton $controls['1034']
    $controls = Assert-LicenseState $Wizard $true
    Save-WizardPage $Wizard "$Action-checked"
    Invoke-WizardButton $controls['1']
    $directory = Wait-WizardPage $Wizard directory
    Save-WizardPage $Wizard "$Action-directory"
    Invoke-WizardButton $directory['3']
    $controls = Assert-LicenseState $Wizard $true
    Invoke-WizardButton $controls['1034']
    $controls = Assert-LicenseState $Wizard $false
    Invoke-WizardButton $controls['1034']
    $controls = Assert-LicenseState $Wizard $true
    Invoke-WizardButton $controls['1']
}

function Complete-Wizard {
    param($Wizard)
    $controls = Wait-WizardPage $Wizard finish
    # 取消运行和桌面快捷方式，随后单独观察首次启动。
    foreach ($id in '1203','1204') {
        $box = $controls[$id]
        if ([WizardControl]::SendMessage($box.Handle,0xF0,0,0).ToInt32() -ne 0) {
            Invoke-WizardButton $box
            Start-Sleep -Milliseconds 200
            if ([WizardControl]::SendMessage($box.Handle,0xF0,0,0).ToInt32() -ne 0) { throw '无法取消完成页选项' }
        }
    }
    Invoke-WizardButton $controls['1']
}

function Get-SetupSnapshot {
    $entry = Get-UninstallEntry
    $legacy = Get-TokenScopeUninstallKey legacy
    "native=$($entry.DisplayVersion) legacy=$($legacy.DisplayVersion)"
    Get-InstalledGateSnapshot -Paths @($dataDir,(Join-Path $env:LOCALAPPDATA 'Programs\TokenScope'))
}

function Invoke-InteractiveSetup {
    param([ValidateSet('decline','close','cancel','install','reuse')][string]$Action)
    Assert-HostedInstallRunner
    $before = @(Get-SetupSnapshot)
    $beforeHash = if (Test-Path -LiteralPath $settings) { Get-LiteralSha256 $settings }
    $setup = [Diagnostics.Process]::Start($InstallerPath)
    $wizard = [pscustomobject]@{Process=$setup; Pid=$setup.Id; Hwnd=0; Child=$null; States=@()}
    $deadline = [DateTime]::UtcNow.AddSeconds(45)
    do {
        Require-ProcessAlive $wizard
        $helper = Get-CimInstance Win32_Process -Filter "ParentProcessId=$($setup.Id) AND Name='ts-consent.exe'"
        if ($helper) { break }
        Start-Sleep -Milliseconds 200
    } while ([DateTime]::UtcNow -lt $deadline)
    if (-not $helper) { throw '安装器未启动本次协议进程' }
    $child = Get-Process -Id $helper.ProcessId
    $wizard.Child = $child
    if ($Action -ne 'reuse') { Confirm-WizardDocuments $wizard $Action }
    if ($Action -notin 'decline','close') {
        $controls = Wait-WizardPage $wizard directory
        if (($before -join "`n") -cne ((Get-SetupSnapshot) -join "`n")) { throw '目录页之前安装或用户数据已变化' }
        $id = if ($Action -eq 'cancel') { '2' } else { '1' }
        Invoke-WizardButton $controls[$id]
        if ($Action -ne 'cancel') { Complete-Wizard $wizard }
    }
    $expected = if ($Action -in 'decline','close','cancel') { 1 } else { 0 }
    if (-not $setup.WaitForExit(30000) -or $setup.ExitCode -ne $expected -or -not $child.WaitForExit(5000)) {
        throw "$Action 安装器或协议进程未按预期退出，退出码 $($setup.ExitCode)"
    }
    Assert-NoAliveTokenScope
    $afterHash = if (Test-Path -LiteralPath $settings) { Get-LiteralSha256 $settings }
    $result.operations += [ordered]@{
        action=$Action; pid=$setup.Id; hwnd=$wizard.Hwnd; states=$wizard.States; exit=$setup.ExitCode; child_pid=$child.Id; child_exited=$child.HasExited
        settings_before=$beforeHash; settings_after=$afterHash
    }
    if ($expected -eq 1) {
        if (($before -join "`n") -cne ((Get-SetupSnapshot) -join "`n")) { throw '取消安装改动了用户数据或程序' }
        return
    }
    $entry = Get-UninstallEntry
    Assert-NativeUninstallRegistration -AppVersion $AppVersion -Entry $entry
    $result.executable_sha256 = Get-LiteralSha256 (Join-Path $entry.InstallLocation 'tokenscope.exe')
    if ($result.executable_sha256 -cne $metadata.executable_sha256 -or
        (Test-Path -LiteralPath (Join-Path $entry.InstallLocation 'ts-consent.exe'))) { throw '安装文件与构建不符' }
    if (-not (Test-ExactNativeConsent (Get-NativeConsentRecord $dataDir) $revision)) { throw '安装后记录无效' }
    if ($Action -eq 'reuse' -and $beforeHash -cne $afterHash) { throw '同修订重装改写配置' }
}

function Test-ApplicationLaunch {
    param([string]$Name, [switch]$Previous)
    $dir = Prepare-LaunchEvidence -DataDir $dataDir -EvidenceRoot $evidence -Scenario $Name -RunId 'first'
    $snapshot = @(Get-InstalledGateSnapshot -Paths @($dataDir))
    $exe = Join-Path (Get-UninstallEntry).InstallLocation 'tokenscope.exe'
    $app = Launch-AppOnce -ExePath $exe -Scenario $Name -RunId 'first' -EvidenceDir $dir -LiveLogsDir (Join-Path $dataDir 'logs')
    try {
        if ($Previous) {
            Invoke-InstalledNativeConsent -Context $app -DataDir $dataDir -ExpectedRevision 13 `
                -SnapshotPaths @($dataDir) -BeforeSnapshot $snapshot
        }
        $expected = if ($Scenario -eq 'upgrade') { 3 } else { 0 }
        Wait-NativeSummary -Context $app -ExpectedRequests $expected
        if (@(Get-AliveTokenScopeProcesses).Count -ne 1) { throw '首启实例数量异常' }
        if ($Scenario -eq 'fresh') {
            if (-not $app.Process.CloseMainWindow()) { throw '无法请求退出' }
            $deadline = [DateTime]::UtcNow.AddSeconds(20)
            do {
                $exit = Get-InstalledNativeNodes $app | Where-Object { $_.Name -cin '退出','Exit' -and $_.ControlType -eq 'ControlType.Button' }
                if ($exit) { break }
                Start-Sleep -Milliseconds 200
            } while ([DateTime]::UtcNow -lt $deadline)
            Invoke-NativeButton $exit
            if (-not $app.Process.WaitForExit(30000) -or $app.Process.ExitCode -ne 0) { throw '首启后无法退出' }
            $totals = python -B (Join-Path $PSScriptRoot 'inspect_history.py') (Join-Path $dataDir 'history.db')
            if ($LASTEXITCODE -ne 0 -or $totals -cne '0 0 0 0') { throw '新装空界面与历史库不符' }
            $result.fresh_history = $totals
        } else {
            Close-AppGracefully -Context $app -TimeoutSeconds 30
            $null = Invoke-UpgradePython @((Join-Path $PSScriptRoot 'inspect_history.py'),
                (Join-Path $dataDir 'history.db'),'--verify-manifest',(Join-Path $PSScriptRoot 'fixtures/install_history_expected.json'))
        }
        Save-ScenarioResult -Context $app -Pass $true -Stage 'closed'
    } finally {
        if (-not $app.Process.HasExited) { Stop-ScenarioProcess $app }
    }
}

try {
    if ($Scenario -eq 'upgrade') {
        $old = Invoke-UpgradePython @($assets,'download-baseline','--origin','0.20.0','--directory',(Join-Path $env:RUNNER_TEMP 'prior'))
        if ((Get-LiteralSha256 $old.installer) -cne $old.installer_sha256) { throw '旧包校验失败' }
        Invoke-SilentInstall -Path $old.installer -EvidenceRoot $evidence
        Assert-NativeUninstallRegistration -AppVersion '0.20.0' -Entry (Get-UninstallEntry)
        New-Item -ItemType Directory -Path $dataDir -Force | Out-Null
        python -B (Join-Path $PSScriptRoot 'make_legacy_cache.py') (Join-Path $dataDir 'cache.db')
        if ($LASTEXITCODE) { throw '无法创建旧缓存' }
        @('close_action = "quit"','timezone = "UTC"','price_auto_sync = false') | Set-Content -LiteralPath $settings -Encoding utf8NoBOM
        '' | Set-Content -LiteralPath (Join-Path $dataDir 'pricing.toml') -Encoding utf8NoBOM
        Test-ApplicationLaunch 'previous' -Previous
        Add-Content -LiteralPath $settings -Value "`n[custom_future]`nkeep = 421" -Encoding utf8NoBOM
        $database = Join-Path $dataDir 'history.db'
        $historyHash = Get-LiteralSha256 $database
        $result.prior_installer_sha256 = $old.installer_sha256
    }
    Invoke-InteractiveSetup decline
    Invoke-InteractiveSetup close
    Invoke-InteractiveSetup cancel
    Invoke-InteractiveSetup install
    if ($Scenario -eq 'upgrade') {
        if ((Get-LiteralSha256 $database) -cne $historyHash) { throw '安装过程修改了历史库' }
        $config = Get-Content -LiteralPath $settings -Encoding utf8 -Raw
        foreach ($pref in 'timezone = "UTC"','close_action = "quit"','price_auto_sync = false','[custom_future]','keep = 421') {
            if (-not $config.Contains($pref)) { throw "丢失偏好 $pref" }
        }
    }
    Test-ApplicationLaunch 'current'
    Invoke-InteractiveSetup reuse
    Invoke-OwnedNativeUninstall -AppVersion $AppVersion
    $result.pass = $true
} catch {
    $result.detail = $_.Exception.Message
    throw
} finally {
    $result | ConvertTo-Json -Depth 6 | Set-Content -LiteralPath (Join-Path $evidence 'installer-consent.json') -Encoding utf8NoBOM
}
