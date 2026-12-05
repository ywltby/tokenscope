#Requires -Version 7
# GitHub-hosted 的真实安装验收：首次修订同意、cache.db 迁移、重复安装和卸载数据保留。
param(
    [Parameter(Mandatory=$true)][string]$InstallerPath,
    [Parameter(Mandatory=$true)][string]$AppVersion,
    [Parameter(Mandatory=$true)][string]$ExpectedCommit
)

$ErrorActionPreference = 'Stop'
. (Join-Path $PSScriptRoot 'install_test_helpers.ps1')
. (Join-Path $PSScriptRoot 'installer_helpers.ps1')
. (Join-Path $PSScriptRoot 'installed_native_uia.ps1')
. (Join-Path $PSScriptRoot 'installer_version_evidence.ps1')
Assert-HostedInstallRunner

$tempRoot = $env:RUNNER_TEMP
$dataDir = Join-Path $env:USERPROFILE '.tokenscope'
$evidenceRoot = Join-Path $tempRoot 'tokenscope-install-evidence'
$expectedManifest = Join-Path $PSScriptRoot 'fixtures/install_history_expected.json'
$expectedRequests = (Get-Content -LiteralPath $expectedManifest -Raw -Encoding utf8 | ConvertFrom-Json).events.Count
$historyDb = Join-Path $dataDir 'history.db'
$logsDir = Join-Path $dataDir 'logs'
$sourceClaude = Join-Path $tempRoot 'tokenscope-empty-source-claude'
$sourceCodex = Join-Path $tempRoot 'tokenscope-empty-source-codex'
$legacyCache = Join-Path $dataDir 'cache.db'

function Read-JsonTool {
    param([string[]]$Arguments)
    $result = python -B @Arguments
    if ($LASTEXITCODE -ne 0) { throw "Python 工具失败：$($Arguments[0])" }
    return ($result | ConvertFrom-Json)
}

function Write-SeedData {
    # 旧缓存三条请求；合成空来源；不写任何修订或同意字段。
    New-Item -ItemType Directory -Path $sourceClaude,$sourceCodex -Force | Out-Null
    python -B (Join-Path $PSScriptRoot 'make_legacy_cache.py') $legacyCache
    if ($LASTEXITCODE -ne 0) { throw '合成旧 cache.db 失败' }
    $claudeDir = $sourceClaude.Replace('\','/')
    $codexDir = $sourceCodex.Replace('\','/')
    @"
price_auto_sync = false
close_action = "quit"

[sources.claude]
enabled = true
dir = "$claudeDir"

[sources.codex]
enabled = true
dir = "$codexDir"
"@ | Set-Content -LiteralPath (Join-Path $dataDir 'settings.toml') -Encoding utf8NoBOM
    '' | Set-Content -LiteralPath (Join-Path $dataDir 'pricing.toml') -Encoding utf8NoBOM
}

function Verify-HistoryManifest {
    param([string]$EvidencePath)
    $result = Read-JsonTool -Arguments @((Join-Path $PSScriptRoot 'inspect_history.py'),
        $historyDb,'--verify-manifest',$expectedManifest)
    if (-not $result.ok) { throw '逐条核对历史事实失败' }
    $result | ConvertTo-Json -Depth 12 | Set-Content -LiteralPath $EvidencePath -Encoding utf8NoBOM
}

function Assert-AppInstalled {
    $entry = Get-UninstallEntry
    Assert-NativeUninstallRegistration -AppVersion $AppVersion -Entry $entry
    $exe = Join-Path $entry.InstallLocation 'tokenscope.exe'
    if ((Get-LiteralSha256 -Path $exe) -cne $metadata.executable_sha256) {
        throw '安装后的主程序不是同一安装包内已经核验的可执行文件'
    }
    return $exe
}

function Run-AppLifecycle {
    param([string]$Scenario,[switch]$FirstConsent)
    $runId = "$Scenario-1"
    $evidenceDir = Prepare-LaunchEvidence -DataDir $dataDir -EvidenceRoot $evidenceRoot -Scenario $Scenario -RunId $runId
    $paths = @($dataDir,$sourceClaude,$sourceCodex)
    $before = if ($FirstConsent) { @(Get-InstalledGateSnapshot -Paths $paths) }
    $context = $null
    try {
        $exe = Assert-AppInstalled
        $context = Launch-AppOnce -ExePath $exe -Scenario $Scenario -RunId $runId -EvidenceDir $evidenceDir -LiveLogsDir $logsDir
        if ($FirstConsent) {
            Invoke-InstalledNativeConsent -Context $context -DataDir $dataDir -ExpectedRevision $revision `
                -SnapshotPaths $paths -BeforeSnapshot $before
        }
        Wait-NativeSummary -Context $context -ExpectedRequests $expectedRequests
        Verify-HistoryManifest -EvidencePath (Join-Path $evidenceDir 'facts-before-close.json')
        Observe-ProcessAlive -Context $context -DurationSeconds 8 -PollMilliseconds 200
        Close-AppGracefully -Context $context -TimeoutSeconds 30
        Verify-HistoryManifest -EvidencePath (Join-Path $evidenceDir 'facts-after-close.json')
        Save-ScenarioResult -Context $context -Pass $true -Stage 'closed'
    } catch {
        $detail = $_.Exception.Message
        if ($null -ne $context) {
            Stop-ScenarioProcess -Context $context
            try {
                Copy-LiveLogsToEvidence -Context $context
                Save-ScenarioResult -Context $context -Pass $false -Stage $context.Stage -Detail $detail
            } catch { Write-Host "::warning::归档安装证据失败：$($_.Exception.Message)" }
        }
        throw
    }
}

New-Item -ItemType Directory -Path $evidenceRoot -Force | Out-Null
$identity = [ordered]@{ pass=$false; current_commit=$ExpectedCommit; current_version=$AppVersion }
try {
    $metadata = Read-JsonTool -Arguments @((Join-Path $PSScriptRoot 'release_assets.py'),'verify',
        '--directory',(Split-Path -Parent ([IO.Path]::GetFullPath($InstallerPath))),'--commit',$ExpectedCommit,'--version',$AppVersion)
    Assert-CurrentInstallerIdentity -Path $InstallerPath -AppVersion $AppVersion -ExpectedCommit $ExpectedCommit -Metadata $metadata
    $identity.installer_sha256 = $metadata.installer_sha256
    $revision = [int](Read-JsonTool -Arguments @((Join-Path $PSScriptRoot 'upgrade_baselines.py'),'privacy-revision')).privacy_revision
    Assert-NoAliveTokenScope
    if ($null -ne (Get-UninstallEntry) -or $null -ne (Get-TokenScopeUninstallKey -Kind legacy)) {
        throw '全新安装必须在无既有 TokenScope 安装的一次性 Runner 上执行'
    }
    Reset-InstallData -DataDir $dataDir -UserRoot $env:USERPROFILE
    Invoke-SilentInstall -Path $InstallerPath -EvidenceRoot $evidenceRoot
    $identity.installed_executable_sha256 = Get-LiteralSha256 -Path (Assert-AppInstalled)
    $startMenu = Join-Path $env:APPDATA 'Microsoft\Windows\Start Menu\Programs\TokenScope.lnk'
    if (-not (Test-Path -LiteralPath $startMenu -PathType Leaf)) { throw '开始菜单快捷方式缺失' }
    Assert-GoInstallerRejectsDowngrade -InstallerPath $InstallerPath -AppVersion $AppVersion -ExpectedCommit $ExpectedCommit `
        -Metadata $metadata -EvidenceRoot $evidenceRoot
    Write-SeedData
    Run-AppLifecycle -Scenario 'fresh-migrate' -FirstConsent

    Invoke-SilentInstall -Path $InstallerPath -EvidenceRoot $evidenceRoot
    Assert-AppInstalled | Out-Null
    Verify-HistoryManifest -EvidencePath (Join-Path $evidenceRoot 'facts-after-repeat-install.json')
    $beforeUninstall = @(Get-InstalledGateSnapshot -Paths @($dataDir))
    Invoke-OwnedNativeUninstall -AppVersion $AppVersion
    $afterUninstall = @(Get-InstalledGateSnapshot -Paths @($dataDir))
    if (($beforeUninstall -join "`n") -cne ($afterUninstall -join "`n")) { throw '卸载修改了用户数据' }
    Verify-HistoryManifest -EvidencePath (Join-Path $evidenceRoot 'facts-after-uninstall.json')

    Invoke-SilentInstall -Path $InstallerPath -EvidenceRoot $evidenceRoot
    Run-AppLifecycle -Scenario 'reinstall'
    $identity.pass = $true
    $message = '正式包安装、首次修订同意、迁移、重复安装、卸载与重装全部通过'
    Write-Host "PASS $message"
    if ($env:GITHUB_STEP_SUMMARY) { Add-Content -LiteralPath $env:GITHUB_STEP_SUMMARY -Value $message -Encoding utf8NoBOM }
} catch {
    $identity.detail = $_.Exception.Message
    Write-Host "FAIL 真实安装：$($identity.detail)"
} finally {
    $identity | ConvertTo-Json | Set-Content -LiteralPath (Join-Path $evidenceRoot 'install-result.json') -Encoding utf8NoBOM
}
if (-not $identity.pass) { exit 1 }
exit 0
