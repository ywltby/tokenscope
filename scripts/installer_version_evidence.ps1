#Requires -Version 7
# 仅供一次性 GitHub-hosted 的真实安装/升级证据。导入不读写注册表。

function Get-InstallerGuardKeyPath {
    param([ValidateSet('native','legacy')][string]$Kind)
    $leaf = if ($Kind -eq 'native') { 'io.github.ywltby.tokenscope' } else { 'TokenScope' }
    return "Software\Microsoft\Windows\CurrentVersion\Uninstall\$leaf"
}

function Get-InstallerRegistryTree {
    param([Microsoft.Win32.RegistryKey]$Key,[string[]]$OnlyValues)
    $values = [ordered]@{}
    foreach ($name in ($Key.GetValueNames() | Sort-Object -CaseSensitive)) {
        if ($OnlyValues -and $name -notin $OnlyValues) { continue }
        $values[$name] = [ordered]@{
            kind=$Key.GetValueKind($name).ToString()
            data=$Key.GetValue($name,$null,[Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames)
        }
    }
    $children = [ordered]@{}
    if (-not $OnlyValues) {
        foreach ($name in ($Key.GetSubKeyNames() | Sort-Object -CaseSensitive)) {
            $child = $Key.OpenSubKey($name,$false)
            if ($null -eq $child) { throw "取证时卸载子键消失：$name" }
            try { $children[$name] = Get-InstallerRegistryTree -Key $child } finally { $child.Dispose() }
        }
    }
    return [ordered]@{ present=$true; values=$values; children=$children }
}

function Get-InstallerRegistryScope {
    $startupNames = @('io.github.ywltby.tokenscope','TokenScope')
    return [ordered]@{
        (Get-InstallerGuardKeyPath -Kind native)=$null
        (Get-InstallerGuardKeyPath -Kind legacy)=$null
        'Software\TokenScope'=$null
        'Software\io.github.ywltby.tokenscope'=$null
        'Software\Microsoft\Windows\CurrentVersion\Run'=$startupNames
        'Software\Microsoft\Windows\CurrentVersion\Explorer\StartupApproved\Run'=$startupNames
    }
}

function Get-InstallerRegistrySnapshot {
    $scope = Get-InstallerRegistryScope
    $data = [ordered]@{}
    foreach ($path in $scope.Keys) {
        $key = [Microsoft.Win32.Registry]::CurrentUser.OpenSubKey($path,$false)
        if ($null -eq $key) { $data[$path] = @{ present=$false }; continue }
        try { $data[$path] = Get-InstallerRegistryTree -Key $key -OnlyValues $scope[$path] } finally { $key.Dispose() }
    }
    return $data
}

function Get-InstallerEvidenceHash {
    param([object]$Value)
    $json = ConvertTo-Json -InputObject $Value -Depth 30 -Compress -WarningAction Stop
    return [Convert]::ToHexString([Security.Cryptography.SHA256]::HashData([Text.Encoding]::UTF8.GetBytes($json))).ToLowerInvariant()
}

function Get-InstallerFileRecords {
    param([string[]]$Paths)
    foreach ($path in $Paths) {
        try { $first = Get-Item -LiteralPath $path -Force -ErrorAction Stop }
        catch [Management.Automation.ItemNotFoundException] {
            [ordered]@{ path=$path; kind='absent' }
            continue
        }
        $pending = [Collections.Generic.Stack[IO.FileSystemInfo]]::new()
        $pending.Push($first)
        while ($pending.Count) {
            $item = $pending.Pop()
            if ($item.Attributes -band [IO.FileAttributes]::ReparsePoint) {
                throw "安装取证拒绝遍历重解析项：$($item.FullName)"
            }
            if ($item.PSIsContainer) {
                [ordered]@{ path=$item.FullName; kind='directory'; attributes=[int]$item.Attributes }
                foreach ($child in (Get-ChildItem -LiteralPath $item.FullName -Force -ErrorAction Stop | Sort-Object FullName -CaseSensitive -Descending)) {
                    $pending.Push($child)
                }
            } else {
                [ordered]@{ path=$item.FullName; kind='file'; attributes=[int]$item.Attributes
                    length=$item.Length; last_write_ticks=$item.LastWriteTimeUtc.Ticks
                    sha256=(Get-LiteralSha256 -Path $item.FullName) }
            }
        }
    }
}

function Get-InstallerGuardSnapshot {
    param([string]$InstallDirectory,[string[]]$AdditionalPaths)
    Assert-HostedInstallRunner
    $desktop = [Environment]::GetFolderPath([Environment+SpecialFolder]::DesktopDirectory,[Environment+SpecialFolderOption]::DoNotVerify)
    if (-not [IO.Path]::IsPathFullyQualified($desktop)) { throw '无法定位受监测的桌面快捷方式' }
    $programs = Join-Path $env:APPDATA 'Microsoft/Windows/Start Menu/Programs'
    $paths = @($InstallDirectory
        (Join-Path $env:LOCALAPPDATA 'Programs/TokenScope')
        (Join-Path $env:LOCALAPPDATA 'TokenScope')
        (Join-Path $env:USERPROFILE '.tokenscope')
        (Join-Path $programs 'TokenScope.lnk')
        (Join-Path $programs 'TokenScope/TokenScope.lnk')
        (Join-Path $desktop 'TokenScope.lnk')
    ) + @($AdditionalPaths | Where-Object { $_ })
    $files = @(Get-InstallerFileRecords -Paths @($paths | Sort-Object -Unique))
    $registry = Get-InstallerRegistrySnapshot
    return [pscustomobject]@{
        files_sha256=(Get-InstallerEvidenceHash -Value $files)
        registry_sha256=(Get-InstallerEvidenceHash -Value $registry)
        installed_executable_sha256=(Get-LiteralSha256 -Path (Join-Path $InstallDirectory 'tokenscope.exe'))
    }
}

function Assert-InstallerGuardUnchanged {
    param($Before,$After)
    if ($Before.files_sha256 -cne $After.files_sha256 -or
        $Before.installed_executable_sha256 -cne $After.installed_executable_sha256) {
        throw '安装向导或拒绝路径修改了受保护的文件'
    }
    if ($Before.registry_sha256 -cne $After.registry_sha256) {
        throw '安装向导或拒绝路径修改了 TokenScope 注册状态'
    }
}

function Set-InstallerGuardDisplayVersion {
    param([ValidateSet('native','legacy')][string]$Kind,[string]$Version)
    Assert-HostedInstallRunner
    $path = 'HKCU:\' + (Get-InstallerGuardKeyPath -Kind $Kind)
    $entry = Get-ItemProperty -LiteralPath $path -Name DisplayVersion -ErrorAction Stop
    if ($entry.DisplayVersion -cne $Version) {
        Set-ItemProperty -LiteralPath $path -Name DisplayVersion -Value $Version -ErrorAction Stop
    }
}

function Assert-GoInstallerRejectsDowngrade {
    param([string]$InstallerPath,[string]$AppVersion,[string]$ExpectedCommit,[string]$EvidenceRoot,
        $Metadata,[string[]]$AdditionalPaths)
    Assert-HostedInstallRunner
    Assert-NoAliveTokenScope
    Assert-CurrentInstallerIdentity -Path $InstallerPath -AppVersion $AppVersion -ExpectedCommit $ExpectedCommit -Metadata $Metadata
    $entry = Get-UninstallEntry
    Assert-NativeUninstallRegistration -AppVersion $AppVersion -Entry $entry
    $directory = $entry.InstallLocation
    $version = [Version]$AppVersion
    $future = '{0}.{1}.0' -f $version.Major,($version.Minor + 1)
    $baseline = Get-InstallerGuardSnapshot -InstallDirectory $directory -AdditionalPaths $AdditionalPaths
    if ($baseline.installed_executable_sha256 -cne $Metadata.executable_sha256) {
        throw '防降级验证不是已核验的包内主程序'
    }
    $receipt = [ordered]@{
        pass=$false; mode='silent'; current_version=$AppVersion; current_commit=$ExpectedCommit
        installer_sha256=$Metadata.installer_sha256; executable_sha256=$Metadata.executable_sha256
        original=$baseline; cases=[Collections.Generic.List[object]]::new(); restored=$null
    }
    $rejectionError = $null
    $restoreError = $null
    try {
        foreach ($spec in @(
            @{ name='native-newer'; native=$future; legacy=$AppVersion }
            @{ name='legacy-newer'; native=$AppVersion; legacy=$future }
            @{ name='both-newer'; native=$future; legacy=$future }
        )) {
            Set-InstallerGuardDisplayVersion -Kind native -Version $spec.native
            Set-InstallerGuardDisplayVersion -Kind legacy -Version $spec.legacy
            if ((Get-TokenScopeUninstallKey -Kind native).DisplayVersion -cne $spec.native -or
                (Get-TokenScopeUninstallKey -Kind legacy).DisplayVersion -cne $spec.legacy) {
                throw '未能建立所要求的较新版本注册夹具'
            }
            $before = Get-InstallerGuardSnapshot -InstallDirectory $directory -AdditionalPaths $AdditionalPaths
            $proof = [ordered]@{ case=$spec.name; native_display_version=$spec.native; legacy_display_version=$spec.legacy;
                before=$before; after=$null; exit_code=$null; files_unchanged=$false; registry_unchanged=$false }
            $receipt.cases.Add($proof)
            try {
                $proof.exit_code = Invoke-SilentInstall -Path $InstallerPath -EvidenceRoot $EvidenceRoot -ExpectRejected
            } finally {
                $proof.after = Get-InstallerGuardSnapshot -InstallDirectory $directory -AdditionalPaths $AdditionalPaths
                $proof.files_unchanged = $before.files_sha256 -ceq $proof.after.files_sha256 -and
                    $before.installed_executable_sha256 -ceq $proof.after.installed_executable_sha256
                $proof.registry_unchanged = $before.registry_sha256 -ceq $proof.after.registry_sha256
            }
            Assert-InstallerGuardUnchanged -Before $before -After $proof.after
            if ($proof.exit_code -ne 2) { throw "Go 安装器未返回防降级拒绝码 2（$($spec.name) / $($proof.exit_code)）" }
        }
        $receipt.pass = $true
    } catch {
        $rejectionError = $_
        $receipt.detail = $_.Exception.Message
    } finally {
        try {
            try { Set-InstallerGuardDisplayVersion -Kind native -Version $AppVersion }
            finally { Set-InstallerGuardDisplayVersion -Kind legacy -Version $AppVersion }
            $receipt.restored = Get-InstallerGuardSnapshot -InstallDirectory $directory -AdditionalPaths $AdditionalPaths
            Assert-InstallerGuardUnchanged -Before $baseline -After $receipt.restored
            Assert-NativeUninstallRegistration -AppVersion $AppVersion -Entry (Get-UninstallEntry)
        } catch {
            $restoreError = $_
            $receipt.pass = $false
            $receipt.restore_error = $_.Exception.Message
        }
        $receipt | ConvertTo-Json -Depth 8 | Set-Content -LiteralPath (Join-Path $EvidenceRoot 'native-downgrade-refusal.json') -Encoding utf8NoBOM
    }
    if ($null -ne $rejectionError) { throw $rejectionError }
    if ($null -ne $restoreError) { throw $restoreError }
}
