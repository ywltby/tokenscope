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
    [DllImport("user32.dll")] public static extern bool PostMessage(IntPtr hwnd, uint msg, IntPtr w, IntPtr l);
    [DllImport("user32.dll")] public static extern IntPtr SendMessage(IntPtr hwnd, uint msg, IntPtr w, IntPtr l);
}
"@
function Invoke-WizardButton {
    param($Button)
    $hwnd = $Button.Element.Current.NativeWindowHandle
    if (-not $Button.Enabled -or -not $hwnd -or -not [WizardControl]::PostMessage($hwnd,0xF5,0,0)) {
        throw "无法操作安装向导按钮 $($Button.Name)"
    }
}

function Invoke-NativeButton {
    param($Button)
    $Button.Element.GetCurrentPattern([System.Windows.Automation.InvokePattern]::Pattern).Invoke()
}

function Wait-WizardPage {
    param($Wizard, [string]$Page)
    $deadline = [DateTime]::UtcNow.AddSeconds(60)
    do {
        $nodes = @(Get-InstalledNativeNodes -Context $Wizard)
        $next = $nodes | Where-Object { $_.Element.Current.AutomationId -eq '1' -and $_.Enabled }
        if ($next -and $next.Name -match $Page) { return $nodes }
        Start-Sleep -Milliseconds 200
    } while ([DateTime]::UtcNow -lt $deadline)
    throw "没有出现向导页 $Page，当前控件 $($nodes.Name -join ', ')"
}

function Confirm-WizardDocuments {
    param($Child, [switch]$Decline)
    $deadline = [DateTime]::UtcNow.AddSeconds(45)
    $context = [pscustomobject]@{ Process=$Child; Pid=$Child.Id }
    do {
        $nodes = @(Get-InstalledNativeNodes -Context $context)
        $tab = $nodes | Where-Object Name -CIn @('用户许可协议','License Agreement') | Select-Object -First 1
        if ($tab -and $nodes.Name -ccontains 'TokenScope 隐私政策' -and
            ($nodes.Name -cmatch "(?:revision |修订 )$revision(?![0-9])")) { break }
        Start-Sleep -Milliseconds 200
    } while ([DateTime]::UtcNow -lt $deadline)
    if ([DateTime]::UtcNow -ge $deadline) { throw '未显示当前修订和隐私政策' }
    $tab.Element.GetCurrentPattern([System.Windows.Automation.SelectionItemPattern]::Pattern).Select()
    $labels = if ($Decline) { @('不同意并退出','Decline and exit') } else {
        @('同意并继续安装','Agree and continue installation')
    }
    do {
        $nodes = @(Get-InstalledNativeNodes -Context $context)
        $buttons = @($nodes | Where-Object { $_.Name -cin $labels -and $_.Enabled -and $_.ControlType -eq 'ControlType.Button' })
        if ($nodes.Name -ccontains 'TokenScope 最终用户许可与免责协议' -and $buttons.Count -eq 1) {
            Invoke-NativeButton $buttons[0]
            return
        }
        Start-Sleep -Milliseconds 200
    } while ([DateTime]::UtcNow -lt $deadline)
    throw '没有读到用户许可协议或明确操作按钮'
}

function Complete-Wizard {
    param($Wizard)
    $nodes = @(Wait-WizardPage $Wizard '^(Finish|完成)')
    # MUI 的运行和桌面快捷方式复选框。按真实控件取消勾选，随后单独观察首次启动。
    foreach ($id in '1203','1204') {
        $box = $nodes | Where-Object { $_.Element.Current.AutomationId -eq $id }
        $handle = $box.Element.Current.NativeWindowHandle
        if (-not $handle) { throw "缺少完成页选项 $id" }
        if ([WizardControl]::SendMessage($handle,0xF0,0,0).ToInt32() -ne 0) {
            Invoke-WizardButton $box
            Start-Sleep -Milliseconds 200
            if ([WizardControl]::SendMessage($handle,0xF0,0,0).ToInt32() -ne 0) { throw '无法取消完成页选项' }
        }
    }
    Invoke-WizardButton ($nodes | Where-Object { $_.Element.Current.AutomationId -eq '1' })
}

function Get-SetupSnapshot {
    $entry = Get-UninstallEntry
    $legacy = Get-TokenScopeUninstallKey legacy
    "native=$($entry.DisplayVersion) legacy=$($legacy.DisplayVersion)"
    Get-InstalledGateSnapshot -Paths @($dataDir,(Join-Path $env:LOCALAPPDATA 'Programs\TokenScope'))
}

function Invoke-InteractiveSetup {
    param([ValidateSet('decline','cancel','install','reuse')][string]$Action)
    Assert-HostedInstallRunner
    $before = @(Get-SetupSnapshot)
    $beforeHash = if (Test-Path -LiteralPath $settings) { Get-LiteralSha256 $settings }
    $setup = [Diagnostics.Process]::Start($InstallerPath)
    $wizard = [pscustomobject]@{Process=$setup; Pid=$setup.Id}
    $deadline = [DateTime]::UtcNow.AddSeconds(45)
    do {
        Require-ProcessAlive $wizard
        $helper = Get-CimInstance Win32_Process -Filter "ParentProcessId=$($setup.Id) AND Name='ts-consent.exe'"
        if ($helper) { break }
        Start-Sleep -Milliseconds 200
    } while ([DateTime]::UtcNow -lt $deadline)
    if (-not $helper) { throw '安装器未启动本次协议进程' }
    $child = Get-Process -Id $helper.ProcessId
    if ($Action -ne 'reuse') {
        Confirm-WizardDocuments $child -Decline:($Action -eq 'decline')
    }
    if ($Action -ne 'decline') {
        $nodes = @(Wait-WizardPage $wizard '^(Install|安装)')
        if (($before -join "`n") -cne ((Get-SetupSnapshot) -join "`n")) { throw '目录页之前安装或用户数据已变化' }
        $id = if ($Action -eq 'cancel') { '2' } else { '1' }
        Invoke-WizardButton ($nodes | Where-Object { $_.Element.Current.AutomationId -eq $id })
        if ($Action -ne 'cancel') { Complete-Wizard $wizard }
    }
    $expected = if ($Action -in 'decline','cancel') { 1 } else { 0 }
    if (-not $setup.WaitForExit(30000) -or $setup.ExitCode -ne $expected -or -not $child.WaitForExit(5000)) {
        throw "$Action 安装器或协议进程未按预期退出，退出码 $($setup.ExitCode)"
    }
    Assert-NoAliveTokenScope
    $afterHash = if (Test-Path -LiteralPath $settings) { Get-LiteralSha256 $settings }
    $result.operations += [ordered]@{
        action=$Action; pid=$setup.Id; exit=$setup.ExitCode; child_pid=$child.Id; child_exited=$child.HasExited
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
            Invoke-InstalledNativeConsent -Context $app -DataDir $dataDir -ExpectedRevision 12 `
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
        $old = Invoke-UpgradePython @($assets,'download-baseline','--origin','0.19.1','--directory',(Join-Path $env:RUNNER_TEMP 'prior'))
        if ((Get-LiteralSha256 $old.installer) -cne $old.installer_sha256) { throw '旧包校验失败' }
        Invoke-SilentInstall -Path $old.installer -EvidenceRoot $evidence
        Assert-NativeUninstallRegistration -AppVersion '0.19.1' -Entry (Get-UninstallEntry)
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
