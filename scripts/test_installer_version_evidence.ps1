#Requires -Version 7
# 合成注册项和启动器，不读取本机注册表，不启动实际安装包。
$ErrorActionPreference = 'Stop'
. (Join-Path $PSScriptRoot 'installer_version_evidence.ps1')

function Require([bool]$Condition,[string]$Message) {
    if (-not $Condition) { throw $Message }
}
& {
    . (Join-Path $PSScriptRoot 'installer_helpers.ps1')
    $directory = Join-Path ([IO.Path]::GetTempPath()) 'synthetic-registered-app'
    $native = [pscustomobject]@{ PSChildName='io.github.ywltby.tokenscope'; DisplayName='TokenScope'
        DisplayVersion='0.12.0'; InstallLocation=$directory }
    $oldKey = [pscustomobject]@{ SystemComponent=1; DisplayVersion='0.12.0'; InstallLocation=$directory
        UninstallString=('"' + (Join-Path $directory 'Uninstall.exe') + '"') }
    function Get-TokenScopeUninstallKey {
        param($Kind)
        if ($Kind -eq 'native') { return $native }
        return $oldKey
    }
    Assert-NativeUninstallRegistration -AppVersion '0.12.0' -Entry $native
    $impostor = [pscustomobject]@{ PSChildName='TokenScope-shadow'; DisplayName='TokenScope'; DisplayVersion='0.12.0'
        InstallLocation=$directory }
    $statuses = foreach ($entry in @($impostor,$native)) {
        if ($entry -eq $native) { $native | Add-Member -NotePropertyName SystemComponent -NotePropertyValue 1 }
        try { Assert-NativeUninstallRegistration -AppVersion '0.12.0' -Entry $entry; $false } catch { $true }
    }
    Require ($statuses[0] -and $statuses[1]) '可见卸载项不能由同路径的其他键冒充，也不能隐藏原生键'
}
$scope = Get-InstallerRegistryScope
foreach ($key in @('Software\Microsoft\Windows\CurrentVersion\Run','Software\Microsoft\Windows\CurrentVersion\Explorer\StartupApproved\Run')) {
    Require (($scope[$key] -join '|') -ceq 'io.github.ywltby.tokenscope|TokenScope') '自启及任务管理器状态必须同时涵盖新旧值名'
}

function Assert-HostedInstallRunner { }
function Assert-NoAliveTokenScope { }
function Assert-CurrentInstallerIdentity {
    param($Path,$AppVersion,$ExpectedCommit,$Metadata)
    Require ($Path -ceq 'X:\synthetic\tokenscope-setup-0.12.0-amd64.exe' -and $AppVersion -ceq '0.12.0') '未核对同一当前安装包'
}
function Get-UninstallEntry { [pscustomobject]@{ InstallLocation='X:\synthetic\TokenScope'; DisplayVersion=$script:versions.native } }
function Assert-NativeUninstallRegistration {
    param($AppVersion,$Entry)
    Require ($Entry.DisplayVersion -ceq $AppVersion -and $script:versions.legacy -ceq $AppVersion) '测试要求原版两个注册项'
}
function Get-TokenScopeUninstallKey {
    param($Kind)
    [pscustomobject]@{ DisplayVersion=$script:versions[$Kind] }
}
function Set-InstallerGuardDisplayVersion {
    param($Kind,$Version)
    $script:versions[$Kind] = $Version
}
function Get-InstallerGuardSnapshot {
    param($InstallDirectory,$AdditionalPaths)
    Require ($InstallDirectory -ceq 'X:\synthetic\TokenScope' -and $AdditionalPaths -contains 'X:\old\user-files') '需要对当前安装与旧自选目录取快照'
    [pscustomobject]@{ files_sha256=$script:files; registry_sha256=("$($script:versions.native)|$($script:versions.legacy)|$script:registry")
        installed_executable_sha256=('f'*64) }
}
function Invoke-SilentInstall {
    param($Path,$EvidenceRoot,[switch]$ExpectRejected)
    Require ($Path -ceq 'X:\synthetic\tokenscope-setup-0.12.0-amd64.exe' -and $ExpectRejected) '必须运行同一安装包 /S 并等待明确拒绝'
    $script:observed.Add("$($script:versions.native)|$($script:versions.legacy)")
    if ($script:mutation -eq 'files') { $script:files = 'changed' }
    if ($script:mutation -eq 'registry') { $script:registry = 'changed' }
    if ($script:mutation -eq 'exit') { return 0 }
    return 2
}

$parent = [IO.Path]::GetFullPath([IO.Path]::GetTempPath())
$sandbox = Join-Path $parent ('tokenscope-version-test-' + [Guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory -Path $sandbox | Out-Null
try {
    $dirs = Join-Path $sandbox 'directory-snapshot'
    New-Item -ItemType Directory -Path $dirs | Out-Null
    $before = @(Get-InstallerFileRecords -Paths @($dirs))
    New-Item -ItemType Directory -Path (Join-Path $dirs 'empty-subdir') | Out-Null
    $after = @(Get-InstallerFileRecords -Paths @($dirs))
    Require ($before.Count -eq 1 -and $after.Count -eq 2) '新增空子目录也必须出现在只读快照中'

    foreach ($kind in 'none','files','registry','exit') {
        $script:mutation=$kind
        $script:versions=@{native='0.12.0';legacy='0.12.0'}
        $script:observed=[Collections.Generic.List[string]]::new()
        $script:files='identical'
        $script:registry='identical'
        $out = Join-Path $sandbox $kind
        New-Item -ItemType Directory -Path $out | Out-Null
        $argsGuard=@{
            InstallerPath='X:\synthetic\tokenscope-setup-0.12.0-amd64.exe'
            AppVersion='0.12.0'; ExpectedCommit=('a'*40); EvidenceRoot=$out
            Metadata=@{ installer_sha256=('b'*64); executable_sha256=('f'*64) }
            AdditionalPaths=@('X:\old\user-files')
        }
        $failure = $null
        try { Assert-GoInstallerRejectsDowngrade @argsGuard } catch { $failure = $_ }
        Require (($kind -eq 'none') -eq ($null -eq $failure)) "防降级测试返回意外状态：$kind $failure"
        Require ($script:versions.native -ceq '0.12.0' -and $script:versions.legacy -ceq '0.12.0') '失败后也必须恢复测试写入的版本'
        $proof = Get-Content -LiteralPath (Join-Path $out 'native-downgrade-refusal.json') -Raw -Encoding utf8 | ConvertFrom-Json
        Require ($proof.pass -eq ($kind -eq 'none')) '证据不能将真实变化或退出码 0 标为通过'
        Require ($proof.installer_sha256 -ceq ('b'*64) -and $proof.current_commit -ceq ('a'*40)) '回执必须绑定同一构建'
        if ($kind -eq 'none') {
            Require (($script:observed -join ',') -ceq '0.13.0|0.12.0,0.12.0|0.13.0,0.13.0|0.13.0') '两个护栏键必须分别实测，再共同实测'
            Require (@($proof.cases).Count -eq 3 -and @($proof.cases | Where-Object { $_.exit_code -ne 2 -or -not $_.files_unchanged -or -not $_.registry_unchanged }).Count -eq 0) '必须记录三个非零拒绝及前后快照'
        }
        Write-Host "PASS Go 包防降级证据 $kind"
    }
}
finally {
    python -B -X utf8 (Join-Path $PSScriptRoot 'windows_recycle_target.py') $sandbox $parent
    if ($LASTEXITCODE -ne 0) { throw '防降级测试夹具缺回收站回执' }
}
