#Requires -Version 7
# 共享安装器操作；仅定义函数，导入不执行安装或清理。
function Assert-HostedInstallRunner {
    param([string]$Actions=$env:GITHUB_ACTIONS, [string]$Environment=$env:RUNNER_ENVIRONMENT,
        [string]$TempRoot=$env:RUNNER_TEMP)
    if ($Actions -ne 'true' -or $Environment -ne 'github-hosted' -or
        -not $TempRoot -or -not (Test-Path -LiteralPath $TempRoot -PathType Container)) {
        throw '真实安装/升级验收仅允许一次性 GitHub-hosted Runner；拒绝修改本机或持久用户目录'
    }
}

function Get-TokenScopeUninstallKey {
    param([ValidateSet('native','legacy')][string]$Kind)
    $name = if ($Kind -eq 'native') { 'io.github.ywltby.tokenscope' } else { 'TokenScope' }
    return Get-ItemProperty -LiteralPath (Join-Path 'HKCU:\Software\Microsoft\Windows\CurrentVersion\Uninstall' $name) -ErrorAction SilentlyContinue
}

function Get-UninstallEntry {
    $keyRoot = 'HKCU:\Software\Microsoft\Windows\CurrentVersion\Uninstall'
    $visible = @(foreach ($key in Get-ChildItem -LiteralPath $keyRoot -ErrorAction SilentlyContinue) {
        $entry = Get-ItemProperty -LiteralPath $key.PSPath -ErrorAction SilentlyContinue
        if ($entry.DisplayName -like 'TokenScope*' -and $entry.SystemComponent -ne 1) {
            $entry.InstallLocation = ([string]$entry.InstallLocation).Trim().Trim('"')
            $entry
        }
    })
    if ($visible.Count -gt 1) { throw '存在多个可见 TokenScope 卸载项' }
    if ($visible.Count -eq 1) { return $visible[0] }
}

function Get-LiteralSha256 {
    param([Parameter(Mandatory=$true)][string]$Path)
    return (Get-FileHash -LiteralPath $Path -Algorithm SHA256).Hash.ToLowerInvariant()
}

function Assert-CurrentInstallerIdentity {
    param([Parameter(Mandatory=$true)][string]$Path,[string]$AppVersion,[string]$ExpectedCommit,$Metadata)
    $name = "tokenscope-setup-$AppVersion-amd64.exe"
    if ($Metadata.commit -cne $ExpectedCommit -or $Metadata.version -cne $AppVersion -or
        $Metadata.installer_name -cne $name -or [IO.Path]::GetFileName($Path) -cne $name -or
        $Metadata.installer_sha256 -cnotmatch '^[a-f0-9]{64}$' -or
        (Get-LiteralSha256 -Path $Path) -cne $Metadata.installer_sha256) {
        throw '调用的安装包与已验证构建提交、版本或 SHA-256 不一致'
    }
}

function Get-InstallerFailureStage {
    param([int]$ExitCode)
    # 对应 build/installer.nsh。旧包、NSIS 及 MyGo 都可能返回 2，不能据此推断防降级。
    switch ($ExitCode) {
        2101 { 'target-initial' }
        2102 { 'target-final' }
        2103 { 'legacy-directory' }
        2104 { 'legacy-process-setup' }
        2105 { 'legacy-process-launch' }
        2106 { 'legacy-process-timeout' }
        2107 { 'legacy-process-running' }
        2108 { 'legacy-process-check' }
        2109 { 'startup-migration' }
        2110 { 'legacy-cleanup' }
        2111 { 'legacy-registration' }
        2112 { 'native-process-restarted' }
        2113 { 'native-process-timeout' }
        2114 { 'native-process-check' }
        default { 'unclassified' }
    }
}

function Invoke-SilentInstall {
    param([Parameter(Mandatory=$true)][string]$Path,
        [Parameter(Mandatory=$true)][string]$EvidenceRoot,[string]$InstallDirectory,
        [switch]$ExpectRejected)
    Assert-HostedInstallRunner
    if (-not (Test-Path -LiteralPath $Path -PathType Leaf)) { throw "安装包不存在：$Path" }
    $argsText = '/S'
    if ($InstallDirectory) {
        $target = [IO.Path]::GetFullPath($InstallDirectory)
        $allowed = [IO.Path]::GetFullPath((Join-Path $env:RUNNER_TEMP 'custom-dir\TokenScope'))
        if ($target -ine $allowed) { throw "拒绝使用非合成的安装目录：$target" }
        # NSIS 要求 /D 最后、路径不可另加双引号。单一参数串保留路径内部空格。
        $argsText += " /D=$target"
    }
    $timer = [Diagnostics.Stopwatch]::StartNew()
    $process = Start-Process -FilePath $Path -ArgumentList $argsText -Wait -PassThru -WindowStyle Hidden
    $timer.Stop()
    $code = $process.ExitCode
    $expected = if (-not $ExpectRejected) { $code -eq 0 }
        elseif ($InstallDirectory) { $code -in 2101,2102 }
        else { $code -eq 2 }
    if (-not $expected) {
        $stage = Get-InstallerFailureStage -ExitCode $code
        New-Item -ItemType Directory -Path $EvidenceRoot -Force | Out-Null
        @(
            "installer=$([IO.Path]::GetFileName($Path))"
            "exit_code=$code"
            "stage=$stage"
            "elapsed_ms=$($timer.ElapsedMilliseconds)"
            "expected_rejection=$ExpectRejected"
            "utc=$([DateTime]::UtcNow.ToString('o'))"
        ) | Set-Content -LiteralPath (Join-Path $EvidenceRoot 'install-failure.txt') -Encoding utf8NoBOM
        throw "安装器退出码不符合预期，退出码=$code，阶段=$stage，耗时=$($timer.ElapsedMilliseconds)ms，预期主动拒绝=$ExpectRejected"
    }
    if ($ExpectRejected) { return [int]$code }
}

function Invoke-HostedRecycle {
    param([string]$Path,[string]$Parent)
    Assert-HostedInstallRunner
    python -B (Join-Path $PSScriptRoot 'windows_recycle_target.py') $Path $Parent
    if ($LASTEXITCODE -ne 0) { throw "合成目录未确认送入回收站：$Path" }
}

function Reset-InstallData {
    param([Parameter(Mandatory=$true)][string]$DataDir,
        [Parameter(Mandatory=$true)][string]$UserRoot)
    $resolved = [IO.Path]::GetFullPath($DataDir)
    $expected = [IO.Path]::GetFullPath((Join-Path $UserRoot '.tokenscope'))
    if ($resolved -ine $expected) { throw "拒绝清理非指定用户 .tokenscope：$resolved" }
    Assert-HostedInstallRunner
    if ([IO.Path]::GetFullPath($UserRoot) -ine [IO.Path]::GetFullPath($env:USERPROFILE)) {
        throw '仅允许一次性 Runner 的合成用户数据目录'
    }
    if (Test-Path -LiteralPath $resolved) { Invoke-HostedRecycle -Path $resolved -Parent $UserRoot }
}

function Remove-UpgradeFixtureSources {
    param([Parameter(Mandatory=$true)][string]$SourcesRoot,
        [Parameter(Mandatory=$true)][string]$TempRoot,
        [Parameter(Mandatory=$true)][ValidateSet('present','deleted')][string]$SourceState)
    $resolved = [IO.Path]::GetFullPath($SourcesRoot)
    $expected = [IO.Path]::GetFullPath((Join-Path $TempRoot ('tokenscope-upgrade-sources-'+$SourceState)))
    if ($resolved -ine $expected) { throw "拒绝清理固定升级夹具之外的来源目录：$resolved" }
    if (Test-Path -LiteralPath $resolved) { Invoke-HostedRecycle -Path $resolved -Parent $TempRoot }
    foreach ($name in @('claude','codex')) {
        New-Item -ItemType Directory -Path (Join-Path $resolved $name) -Force | Out-Null
    }
}

function Assert-NativeUninstallRegistration {
    param([string]$AppVersion,$Entry)
    $native = Get-TokenScopeUninstallKey -Kind native
    $legacy = Get-TokenScopeUninstallKey -Kind legacy
    if ($null -eq $Entry -or $null -eq $native -or $Entry.PSChildName -ine 'io.github.ywltby.tokenscope' -or
        $Entry.DisplayVersion -cne $AppVersion -or $native.DisplayVersion -cne $AppVersion -or
        $native.DisplayName -notlike 'TokenScope*' -or $native.SystemComponent -eq 1 -or
        $Entry.InstallLocation -ine $native.InstallLocation -or $null -eq $legacy -or
        $null -ne $legacy.PSObject.Properties['DisplayName'] -or $legacy.SystemComponent -ne 1 -or $legacy.DisplayVersion -cne $AppVersion -or
        $legacy.InstallLocation -ine $Entry.InstallLocation -or
        $legacy.UninstallString -ine ('"' + (Join-Path $Entry.InstallLocation 'Uninstall.exe') + '"')) {
        throw '新版可见项或旧版隐藏护栏注册项不完整'
    }
}

function Invoke-OwnedNativeUninstall {
    param([string]$AppVersion)
    Assert-HostedInstallRunner
    $entry = Get-UninstallEntry
    Assert-NativeUninstallRegistration -AppVersion $AppVersion -Entry $entry
    Assert-NoAliveTokenScope
    $directory = Get-Item -LiteralPath $entry.InstallLocation -ErrorAction Stop
    if (-not $directory.PSIsContainer -or $directory.Attributes -band [IO.FileAttributes]::ReparsePoint) {
        throw '新版卸载根必须是原生安装器注册的普通目录'
    }
    $uninstaller = Join-Path $directory.FullName 'Uninstall.exe'
    $process = Start-Process -FilePath $uninstaller -ArgumentList '/S' -Wait -PassThru -WindowStyle Hidden
    if ($process.ExitCode -ne 0) { throw "新版卸载器退出码：$($process.ExitCode)" }
    $deadline = [DateTime]::UtcNow.AddSeconds(30)
    do {
        if (-not (Test-Path -LiteralPath $directory.FullName) -and
            $null -eq (Get-TokenScopeUninstallKey -Kind native) -and
            $null -eq (Get-TokenScopeUninstallKey -Kind legacy) -and $null -eq (Get-UninstallEntry)) { return }
        Start-Sleep -Milliseconds 250
    } while ([DateTime]::UtcNow -lt $deadline)
    throw '新版卸载后仍有安装目录或任一卸载键残留'
}
