#Requires -Version 7
# 只为一次性 hosted Runner 提供真实旧包目录与浏览器偏好夹具。
. (Join-Path $PSScriptRoot 'installer_version_evidence.ps1')

function Move-DirectoryWaitingForTransientLock {
    param(
        [Parameter(Mandatory=$true)][string]$Source,
        [Parameter(Mandatory=$true)][string]$Destination,
        [int]$TimeoutSeconds = 15,
        [int]$PollMilliseconds = 200
    )
    # 旧版 Tauri 退出后，msedgewebview2 子进程可能短暂持有 leveldb\LOCK。
    # 仅对 Win32 共享/字节锁冲突（0x80070020 / 0x80070021）在有限时窗内重试，
    # 其余错误立即抛出，超时仍抛原始异常。
    $watch = [Diagnostics.Stopwatch]::StartNew()
    while ($true) {
        try {
            Move-Item -LiteralPath $Source -Destination $Destination -ErrorAction Stop
            return
        } catch {
            $ex = $_.Exception
            if ($ex -is [System.Management.Automation.ActionPreferenceStopException] -and $null -ne $ex.ErrorRecord) {
                $ex = $ex.ErrorRecord.Exception
            }
            $transient = $ex -is [IO.IOException] -and ($ex.HResult -eq -2147024864 -or $ex.HResult -eq -2147024863)
            if (-not $transient -or $watch.Elapsed.TotalSeconds -ge $TimeoutSeconds) {
                throw
            }
            Start-Sleep -Milliseconds $PollMilliseconds
        }
    }
}

function Prepare-LegacyUpgradePreferences {
    param($Case,[string]$PreviousVersion)
    if ($PreviousVersion -notin @('0.1.0','0.11.0')) { return }
    Assert-HostedInstallRunner
    if ($PreviousVersion -eq '0.11.0') {
        $record = Get-ConsentRecord -Case $Case
        if (-not (Test-ExactNativeConsent -Record $record -Revision 6)) {
            throw '0.11.0 闭环必须以真实旧程序已保留的双文档修订 6 为起点'
        }
        $Case.NativePriorRevision = 6
    }
    $mode = if ($Case.LegacyPreferencesMode -eq 'tombstone') { 'tombstone' }
        elseif ($PreviousVersion -eq '0.11.0' -and $Case.SourceState -eq 'deleted') { 'toml-wins' }
        else { 'legacy-wins' }
    if ($mode -eq 'tombstone' -and $PreviousVersion -ne '0.11.0') { throw '删除语义必须有 0.11.0 起点' }

    # 旧程序已经退出，不改写真实浏览器数据。将 Runner 旧程序自己的目录留存，
    # 在正式入口实际读取的精确路径上以新目录构造物理 LevelDB。
    $directory = [IO.Path]::GetFullPath($env:LOCALAPPDATA)
    foreach ($segment in @('io.github.ywltby.tokenscope','EBWebView','Default','Local Storage','leveldb')) {
        $directory = Join-Path $directory $segment
        $item = Get-Item -LiteralPath $directory -Force -ErrorAction SilentlyContinue
        if ($null -ne $item -and (-not $item.PSIsContainer -or $item.Attributes -band [IO.FileAttributes]::ReparsePoint)) {
            throw "旧 WebView2 夹具路径不是普通目录：$directory"
        }
    }
    if (Test-Path -LiteralPath $directory) {
        $saved = "$directory.before-$([Guid]::NewGuid().ToString('N'))"
        Move-DirectoryWaitingForTransientLock -Source $directory -Destination $saved
    }
    $Case.LegacyDb = $directory
    $Case.LegacyMode = $mode
    $Case.LegacySeed = Invoke-UpgradePython -Arguments @((Join-Path $Case.RepoRoot 'scripts/hosted_upgrade_evidence.py'),
        'seed','--directory',$directory,'--mode',$mode) -EvidencePath (Join-Path $Case.EvidenceRoot 'legacy-webview-seed.json')
    $settings = Join-Path $Case.DataDir 'settings.toml'
    $raw = [IO.File]::ReadAllText($settings, [Text.Encoding]::UTF8)
    $withoutTimezone = [regex]::Replace($raw, '(?m)^[ \t]*timezone[ \t]*=[^\r\n]*\r?\n?', '')
    if ($mode -eq 'toml-wins') {
        $withoutTimezone = 'timezone = "Asia/Shanghai"' + "`n" + $withoutTimezone
    }
    if ($withoutTimezone -cne $raw) {
        [IO.File]::WriteAllText($settings,$withoutTimezone,[Text.UTF8Encoding]::new($false))
    }
}

function Get-NativeExpectedRequests {
    param($Case,[switch]$OldStage)
    if ($OldStage) {
        $manifest = Get-Content -LiteralPath $Case.ExpectedOldManifest -Raw -Encoding utf8 | ConvertFrom-Json
        return $manifest.events.Count
    }
    if (-not $Case.LegacyMode) { return $Case.ExpectedRequests }
    $agent = $Case.LegacySeed.expected.ui.view_filters.agent
    $manifest = Get-Content -LiteralPath $Case.ExpectedManifest -Raw -Encoding utf8 | ConvertFrom-Json
    return @($manifest.events | Where-Object { $_.app -ceq $agent }).Count
}

function Check-LegacyUpgradePreferences {
    param($Case,[string]$Evidence,[string]$Stage)
    if (-not $Case.LegacyMode -or $Case.JumpOrigin -ne $Case.AppVersion) { return }
    $settings = Join-Path $Case.DataDir 'settings.toml'
    $result = Invoke-UpgradePython -Arguments @((Join-Path $Case.RepoRoot 'scripts/hosted_upgrade_evidence.py'),
        'verify','--directory',$Case.LegacyDb,'--mode',$Case.LegacyMode,'--settings',$settings,
        '--seed',(Join-Path $Case.EvidenceRoot 'legacy-webview-seed.json')) `
        -EvidencePath (Join-Path $Evidence "legacy-webview-$Stage.json")
    if ($Case.LegacySettingsHash -and $Case.LegacySettingsHash -cne $result.settings_sha256) {
        throw '已迁移设置在关闭或重启时被重写'
    }
    $Case.LegacySettingsHash = $result.settings_sha256
}

function New-OldCustomDirEvidence {
    param($Case,$Entry)
    Assert-HostedInstallRunner
    $path = [IO.Path]::GetFullPath((Join-Path $Case.TempRoot 'custom-dir/TokenScope'))
    if ($Entry.InstallLocation -ine $path) { throw '真实旧包没有装入指定的自选目录' }
    $Case.OldCustomDir = $path
    $resources = Join-Path $path 'resources'
    New-Item -ItemType Directory -Path $resources -Force | Out-Null
    foreach ($file in @((Join-Path $path 'user-backup.txt'),(Join-Path $resources 'untouched-note.txt'))) {
        if (Test-Path -LiteralPath $file) { throw '合成用户文件必须原先不存在' }
        [IO.File]::WriteAllBytes($file,[byte[]]@(0,84,0,255,10,33,91,0,13,10))
        $Case.OldCustomHashes[$file] = Get-LiteralSha256 -Path $file
    }
}

function Assert-GoInstallerRefusesOldCustomDir {
    param($Case)
    if (-not $Case.OldCustomDir) { return }
    Assert-NoAliveTokenScope
    $beforeFiles = @(Get-InstalledGateSnapshot -Paths @($Case.OldCustomDir,$Case.DataDir))
    $beforeKey = Get-UninstallEntry
    if ($beforeKey.DisplayVersion -cne $Case.Origin -or $beforeKey.InstallLocation -ine $Case.OldCustomDir) {
        throw '非空目标取证必须开始于真实旧程序仍持有该目录'
    }
    $exitCode = Invoke-SilentInstall -Path $Case.InstallerPath -EvidenceRoot $Case.EvidenceRoot `
        -InstallDirectory $Case.OldCustomDir -ExpectRejected
    $afterKey = Get-UninstallEntry
    $afterFiles = @(Get-InstalledGateSnapshot -Paths @($Case.OldCustomDir,$Case.DataDir))
    if ($afterKey.DisplayVersion -cne $beforeKey.DisplayVersion -or $afterKey.InstallLocation -ine $beforeKey.InstallLocation -or
        $null -ne (Get-TokenScopeUninstallKey -Kind native) -or
        ($beforeFiles -join "`n") -cne ($afterFiles -join "`n")) {
        throw '正式安装器拒绝共享目录后，旧注册或目录内容仍然被改动'
    }
    [ordered]@{ rejected_nonempty_install_directory=$true; requested_directory=$Case.OldCustomDir; exit_code=$exitCode;
        old_owner_executable_sha256=(Test-InstalledExecutable -Case $Case); old_version=$Case.Origin;
        current_commit=$Case.ExpectedCommit; installer_sha256=$Case.Metadata.installer_sha256; data_unchanged=$true } |
        ConvertTo-Json | Set-Content -LiteralPath (Join-Path $Case.EvidenceRoot 'shared-dir-refusal.json') -Encoding utf8NoBOM
}

function Assert-OldCustomDirPreserved {
    param($Case)
    if (-not $Case.OldCustomDir) { return }
    foreach ($name in @('tokenscope.exe','uninstall.exe','resources/terms.md')) {
        if (Test-Path -LiteralPath (Join-Path $Case.OldCustomDir $name)) { throw "旧程序文件没有清除：$name" }
    }
    foreach ($file in $Case.OldCustomHashes.Keys) {
        if ((Get-LiteralSha256 -Path $file) -cne $Case.OldCustomHashes[$file]) {
            throw "旧自选目录用户无关文件被改动：$file"
        }
    }
}

function Complete-NativeBaselineEvidence {
    # 真实旧 Go 安装器与 Tauri 向导不同：对已实际装好的当前版本必须静默拒绝（2）。
    param($Case)
    Assert-HostedInstallRunner
    Assert-NoAliveTokenScope
    $receipt = [ordered]@{ pass=$false; origin=$Case.Origin; current_version=$Case.AppVersion
        current_commit=$Case.ExpectedCommit; installer_sha256=$Case.Metadata.installer_sha256
        old_installer_sha256=$Case.OldInstallerHash }
    try {
        if ($Case.OldInstallerHash -cnotmatch '^[a-f0-9]{64}$' -or
            (Get-LiteralSha256 -Path $Case.OldInstallerPath) -cne $Case.OldInstallerHash) {
            throw '反向验证使用的旧 Go 安装包 SHA-256 不符'
        }
        $entry = Get-UninstallEntry
        Assert-NativeUninstallRegistration -AppVersion $Case.AppVersion -Entry $entry
        $receipt.before = Get-InstallerGuardSnapshot -InstallDirectory $entry.InstallLocation
        if ($receipt.before.installed_executable_sha256 -cne $Case.Metadata.executable_sha256) {
            throw '反向验证必须从已核验的当前包主程序开始'
        }
        try {
            $receipt.exit_code = Invoke-SilentInstall -Path $Case.OldInstallerPath -EvidenceRoot $Case.EvidenceRoot -ExpectRejected
        } finally {
            $receipt.after = Get-InstallerGuardSnapshot -InstallDirectory $entry.InstallLocation
            Assert-InstallerGuardUnchanged -Before $receipt.before -After $receipt.after
        }
        if ($receipt.exit_code -ne 2) { throw "旧 Go 安装器未返回防降级拒绝码 2：$($receipt.exit_code)" }
        $before = @(Get-InstalledGateSnapshot -Paths @($Case.DataDir))
        Invoke-OwnedNativeUninstall -AppVersion $Case.AppVersion
        $after = @(Get-InstalledGateSnapshot -Paths @($Case.DataDir))
        if (($before -join "`n") -cne ($after -join "`n")) { throw '卸载后用户数据快照发生变化' }
        $receipt.reverse_install = 'native_silent_rejected'
        $receipt.uninstalled_both_keys = $true
        $receipt.user_data_unchanged = $true
        $receipt.pass = $true
    } catch {
        $receipt.error = $_.Exception.Message
        throw
    } finally {
        $json = ConvertTo-Json -InputObject $receipt -Depth 8 -Compress
        [IO.File]::WriteAllText((Join-Path $Case.EvidenceRoot 'native-baseline-reverse.json'), $json + "`n",
            [Text.UTF8Encoding]::new($false))
    }
}

function Complete-OldCustomDirEvidence {
    param($Case)
    if (Test-GoNativeUpgradeVersion -Version $Case.Origin) {
        Complete-NativeBaselineEvidence -Case $Case
        return
    }
    if (-not $Case.OldCustomDir) { return }
    Assert-HostedInstallRunner
    $entry = Get-UninstallEntry
    Assert-NativeUninstallRegistration -AppVersion $Case.AppVersion -Entry $entry
    if ($entry.InstallLocation -ieq $Case.OldCustomDir) { throw '新版继承了旧自选目录' }
    Assert-OldCustomDirPreserved -Case $Case
    $receipt = [ordered]@{ pass=$false; origin=$Case.Origin; old_directory=$Case.OldCustomDir; native_directory=$entry.InstallLocation;
        current_commit=$Case.ExpectedCommit; installer_sha256=$Case.Metadata.installer_sha256;
        installed_executable_sha256=$Case.InstalledExeHash; user_file_hashes=$Case.OldCustomHashes;
        old_program_files_removed=$true; single_visible_uninstall_entry=$true }
    try {
        Assert-GoInstallerRejectsDowngrade -InstallerPath $Case.InstallerPath -AppVersion $Case.AppVersion -ExpectedCommit $Case.ExpectedCommit `
            -Metadata $Case.Metadata -EvidenceRoot $Case.EvidenceRoot -AdditionalPaths @($Case.OldCustomDir)
        if ($Case.Origin -eq '0.1.0') {
            $receipt.reverse_install = 'not_supported_by_legacy_policy'
            $receipt.historical_silent_guard = 'not_configured_in_original'
            $receipt.reverse_install_detail = '0.1.0 未配置 allowDowngrades:false；不尝试倒装，也不声称可拦截'
        } else {
            if ($Case.Origin -cnotin @('0.2.0','0.11.0')) { throw '该历史原包未登记为交互护栏取证起点' }
            if ((Get-LiteralSha256 -Path $Case.OldInstallerPath) -cne $Case.OldInstallerHash) { throw '反向验证使用的旧包 SHA 不符' }
            . (Join-Path $PSScriptRoot 'legacy_installer_uia.ps1')
            $receipt.historical_silent_guard = 'unsupported_tauri_16221'
            $receipt.historical_silent_detail = '已发布的 Tauri CLI ≤ 2.12.1 原包在 /S 跳过版本比较，隐藏键无法强制其静默拒绝'
            $legacy = Get-TokenScopeUninstallKey -Kind legacy
            $receipt.guard_registration = [ordered]@{ key=(Get-InstallerGuardKeyPath -Kind legacy);
                display_version=$legacy.DisplayVersion; system_component=$legacy.SystemComponent;
                install_location=$legacy.InstallLocation; uninstall_string=$legacy.UninstallString;
                display_name_absent=($null -eq $legacy.PSObject.Properties['DisplayName']) }
            $paths = @($Case.OldCustomDir,$Case.DataDir)
            $receipt.reverse_before = Get-InstallerGuardSnapshot -InstallDirectory $entry.InstallLocation -AdditionalPaths $paths
            try {
                $receipt.reverse_interaction = Invoke-LegacyInteractiveDowngradeProbe -Path $Case.OldInstallerPath `
                    -ExpectedVersion $Case.AppVersion -HistoricalVersion $Case.Origin
            } finally {
                $receipt.reverse_after = Get-InstallerGuardSnapshot -InstallDirectory $entry.InstallLocation -AdditionalPaths $paths
            }
            if (-not $receipt.reverse_interaction.pass -or $receipt.reverse_interaction.installer_sha256 -cne $Case.OldInstallerHash) {
                throw '旧安装向导未提供同一历史原包的交互阻断与取消证据'
            }
            Assert-InstallerGuardUnchanged -Before $receipt.reverse_before -After $receipt.reverse_after
            Assert-NativeUninstallRegistration -AppVersion $Case.AppVersion -Entry (Get-UninstallEntry)
            if ((Test-InstalledExecutable -Case $Case) -cne $Case.InstalledExeHash) { throw '旧安装器修改了新版可执行文件' }
            Assert-OldCustomDirPreserved -Case $Case
            $receipt.reverse_install = 'interactive_downgrade_option_disabled'
        }
        $before = @(Get-InstalledGateSnapshot -Paths @($Case.DataDir))
        Invoke-OwnedNativeUninstall -AppVersion $Case.AppVersion
        Assert-OldCustomDirPreserved -Case $Case
        $after = @(Get-InstalledGateSnapshot -Paths @($Case.DataDir))
        if (($before -join "`n") -cne ($after -join "`n")) { throw '卸载后用户数据快照发生变化' }
        $receipt.uninstalled_both_keys = $true
        $receipt.user_data_unchanged = $true
        $receipt.pass = $true
    } catch {
        $receipt.error = $_.Exception.Message
        if ($_.Exception.Data.Contains('legacy_interactive_observation')) {
            $receipt.reverse_interaction = $_.Exception.Data['legacy_interactive_observation']
        }
        throw
    } finally {
        $receipt | ConvertTo-Json -Depth 14 | Set-Content -LiteralPath (Join-Path $Case.EvidenceRoot 'custom-dir.json') -Encoding utf8NoBOM
    }
}
