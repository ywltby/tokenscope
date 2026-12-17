#Requires -Version 7
# GitHub-hosted 一次性 Runner 内，被动观测合成数据的文件内容读取。
# Windows Security 4663 是权限实际使用，不把 4656 打开句柄请求或路径快照当读取。

function Initialize-UpgradeAuditNative {
    if ('TokenScope.UpgradeAuditNative' -as [type]) { return }
    Add-Type -TypeDefinition @'
using System;
using System.ComponentModel;
using System.Runtime.InteropServices;
using Microsoft.Win32.SafeHandles;

namespace TokenScope
{
    public static class UpgradeAuditNative
    {
        [DllImport("kernel32.dll", CharSet = CharSet.Unicode, ExactSpelling = true, SetLastError = true)]
        private static extern uint QueryDosDeviceW(string deviceName, [Out] char[] targets, uint count);

        [StructLayout(LayoutKind.Sequential)]
        private struct PolicyInformation
        {
            public Guid Subcategory;
            public uint Flags;
            public Guid Category;
        }

        [DllImport("advapi32.dll", ExactSpelling = true, SetLastError = true)]
        [return: MarshalAs(UnmanagedType.U1)]
        private static extern bool AuditQuerySystemPolicy(ref Guid subcategory, uint count, out IntPtr policy);

        [DllImport("advapi32.dll", ExactSpelling = true)]
        private static extern void AuditFree(IntPtr policy);

        [StructLayout(LayoutKind.Sequential)]
        public struct FileEntry
        {
            public uint Attributes;
            public uint CreatedLow, CreatedHigh, AccessedLow, AccessedHigh, WrittenLow, WrittenHigh;
            public uint VolumeSerial, SizeHigh, SizeLow, LinkCount, IndexHigh, IndexLow;
        }

        [DllImport("kernel32.dll", CharSet = CharSet.Unicode, ExactSpelling = true, SetLastError = true)]
        private static extern SafeFileHandle CreateFileW(string path, uint access, uint sharing,
            IntPtr security, uint disposition, uint flags, IntPtr template);

        [DllImport("kernel32.dll", ExactSpelling = true, SetLastError = true)]
        [return: MarshalAs(UnmanagedType.Bool)]
        private static extern bool GetFileInformationByHandle(SafeFileHandle file, out FileEntry info);

        public static FileEntry? InspectPath(string path)
        {
            const uint OpenExisting = 3, ShareAll = 7;
            const uint OpenReparsePoint = 0x00200000, BackupSemantics = 0x02000000;
            // Metadata only. Inspect the final entry itself, not a reparse target.
            using (var handle = CreateFileW(path, 0, ShareAll, IntPtr.Zero, OpenExisting,
                OpenReparsePoint | BackupSemantics, IntPtr.Zero))
            {
                if (handle.IsInvalid)
                {
                    int error = Marshal.GetLastWin32Error();
                    if (error == 2 || error == 3)
                        return null;
                    throw new Win32Exception(error);
                }
                FileEntry info;
                if (!GetFileInformationByHandle(handle, out info))
                    throw new Win32Exception(Marshal.GetLastWin32Error());
                return info;
            }
        }

        public static string DosDeviceTarget(string drive)
        {
            var targets = new char[32768];
            uint count = QueryDosDeviceW(drive, targets, (uint)targets.Length);
            if (count == 0)
                throw new Win32Exception(Marshal.GetLastWin32Error(), "QueryDosDeviceW failed for " + drive);
            // The first MULTI_SZ entry is current, any following entries are obsolete mappings.
            int end = Array.IndexOf(targets, '\0', 0, (int)count);
            if (end <= 0)
                throw new InvalidOperationException("Empty QueryDosDeviceW mapping for " + drive);
            return new string(targets, 0, end);
        }

        public static uint SystemAuditFlags(Guid subcategory)
        {
            IntPtr policy;
            if (!AuditQuerySystemPolicy(ref subcategory, 1, out policy))
                throw new Win32Exception(Marshal.GetLastWin32Error(), "AuditQuerySystemPolicy failed");
            if (policy == IntPtr.Zero)
                throw new InvalidOperationException("AuditQuerySystemPolicy returned no policy");
            try
            {
                var information = Marshal.PtrToStructure<PolicyInformation>(policy);
                if (information.Subcategory != subcategory)
                    throw new InvalidOperationException("AuditQuerySystemPolicy returned a different subcategory");
                return information.Flags;
            }
            finally
            {
                AuditFree(policy);
            }
        }
    }
}
'@
}

function Get-UpgradeFileAuditFlags {
    param([Guid]$Subcategory)
    Initialize-UpgradeAuditNative
    [TokenScope.UpgradeAuditNative]::SystemAuditFlags($Subcategory)
}

function Enable-UpgradeFileAuditSuccess {
    Assert-HostedInstallRunner
    $guid = [Guid]'0cce921d-69ae-11d9-bed3-505054503030'
    $guidText = $guid.ToString('B')
    $subcategory = "/subcategory:$guidText"
    & auditpol.exe /set $subcategory /success:enable | Out-Null
    if ($LASTEXITCODE -ne 0) { throw "无法启用 hosted 文件读取审计（auditpol /set 退出码 $LASTEXITCODE）" }
    $lines = @(& auditpol.exe /get $subcategory /r)
    if ($LASTEXITCODE -ne 0) { throw "无法读取 hosted 文件审计策略（auditpol /get 退出码 $LASTEXITCODE）" }
    $queryLine = @($lines | Where-Object { ([string]$_).IndexOf($guidText, [StringComparison]::OrdinalIgnoreCase) -ge 0 })
    if ($queryLine.Count -ne 1) { throw "auditpol /get 未返回唯一的文件系统审计 GUID $guidText" }
    try { $flags = Get-UpgradeFileAuditFlags -Subcategory $guid }
    catch { throw "无法验证文件系统审计位（auditpol /get：$($queryLine[0])）：$($_.Exception.Message)" }
    if (($flags -band 1) -eq 0) {
        throw "文件系统成功审计未启用（flags=$flags；auditpol /get：$($queryLine[0])）"
    }
    return [ordered]@{ subcategory=$guidText; flags=$flags; query_line=$queryLine[0] }
}

function Get-UpgradeAuditWin32Path {
    param([string]$Path)
    if ($Path.StartsWith('\\?\') -or $Path.StartsWith('\??\')) { return $Path.Substring(4) }
    return $Path
}

function Get-UpgradeAuditDeviceMap {
    param([string[]]$Paths)
    Initialize-UpgradeAuditNative
    $map = @{}
    foreach ($path in $Paths) {
        if ((Get-UpgradeAuditWin32Path $path) -inotmatch '^([a-z]:)\\') {
            throw "读取审计只能布控绝对 DOS 卷路径：$path"
        }
        $drive = $Matches[1].ToUpperInvariant()
        if ($map.ContainsKey($drive)) { continue }
        $device = [TokenScope.UpgradeAuditNative]::DosDeviceTarget($drive)
        if ($device -inotmatch '^\\Device\\HarddiskVolume[0-9]+$') {
            throw "无法确认 $drive 的本地 HarddiskVolume 映射：$device"
        }
        $map[$drive] = $device
    }
    return $map
}

function Get-UpgradeAuditPathKey {
    param([string]$Path,[Collections.IDictionary]$DeviceMap)
    $value = Get-UpgradeAuditWin32Path $Path
    if ($value -imatch '^([a-z]:)(\\.+)$') {
        $device = $DeviceMap[$Matches[1]]
        $tail = $Matches[2]
    } elseif ($value -imatch '^(\\Device\\HarddiskVolume[0-9]+)(\\.+)$') {
        $device = $Matches[1]
        $tail = $Matches[2]
    } else { return }
    # 仅归一表示同一卷的前缀，不接受相对分量、ADS、通配符或相邻目录。
    if (-not $device -or $tail.EndsWith('\') -or $tail.Contains('\\') -or
        $tail -match '[/:"<>*?|\x00-\x1f]|\\\.{1,2}(?:\\|$)') { return }
    return "$device$tail"
}

function Get-UpgradeAuditPathInfo {
    param([string]$Path,[ValidateSet('Any','Directory','File')][string]$Kind='Any',[switch]$AllowMissing)
    $full = [IO.Path]::GetFullPath($Path)
    if ($full -ine $Path -or [IO.Path]::GetPathRoot($full) -inotmatch '^[a-z]:\\$') {
        throw "读取审计拒绝非本地绝对路径：$Path"
    }
    # 先检查盘符和每个祖先，再打开下一段；此时不能把叶子的普通属性当成祖先安全。
    Initialize-UpgradeAuditNative
    $segments = [Collections.Generic.Stack[string]]::new()
    for ($cursor = $full; $cursor; $cursor = [IO.Path]::GetDirectoryName($cursor)) { $segments.Push($cursor) }
    while ($segments.Count -gt 0) {
        $cursor = $segments.Pop()
        $entry = [TokenScope.UpgradeAuditNative]::InspectPath($cursor)
        if ($null -eq $entry) {
            if ($AllowMissing) { return }
            throw "读取审计要求路径存在：$cursor"
        }
        if ($entry.Attributes -band [IO.FileAttributes]::ReparsePoint) { throw "读取审计拒绝重解析项：$cursor" }
        $directory = ($entry.Attributes -band [IO.FileAttributes]::Directory) -ne 0
        if (($segments.Count -gt 0 -or $Kind -eq 'Directory') -and -not $directory) {
            throw "读取审计要求普通目录：$cursor"
        }
        if (($Kind -eq 'File' -and $segments.Count -eq 0 -and $directory) -or
            ($entry.Attributes -band [IO.FileAttributes]::Device)) { throw "读取审计要求普通文件：$cursor" }
        if (-not $directory -and $entry.LinkCount -ne 1) {
            throw "读取审计拒绝多硬链接或链接数不可确认的文件：$cursor（$($entry.LinkCount)）"
        }
    }
    return $entry
}

function Get-UpgradeAuditDirectoryCandidates {
    param([string]$Path,[switch]$Recurse)
    $pending = [Collections.Generic.Stack[string]]::new()
    $pending.Push($Path)
    while ($pending.Count -gt 0) {
        $directory = $pending.Pop()
        [void](Get-UpgradeAuditPathInfo -Path $directory -Kind Directory)
        # PowerShell foreach 在异常或下游截断退出时不调用 IEnumerator.Dispose，
        # 残留的共享目录句柄会让后续 NTFS 目录重命名（送入回收站）返回 0x80270021。
        $enumerator = [IO.Directory]::EnumerateFileSystemEntries($directory).GetEnumerator()
        try {
            while ($enumerator.MoveNext()) {
                $child = $enumerator.Current
                $entry = Get-UpgradeAuditPathInfo -Path $child
                if ($entry.Attributes -band [IO.FileAttributes]::Directory) {
                    if ($Recurse) { $child; $pending.Push($child) }
                } else { $child }
            }
        } finally {
            $enumerator.Dispose()
        }
    }
}

function Stop-UpgradeFileAudit {
    param($Audit)
    if ($null -eq $Audit) { return }
    $errors = [Collections.Generic.List[string]]::new()
    foreach ($entry in $Audit.Files.GetEnumerator()) {
        try {
            if ($null -eq (Get-UpgradeAuditPathInfo -Path $entry.Key -AllowMissing)) { continue }
            $acl = Get-Acl -LiteralPath $entry.Key -Audit
            $acl.SetSecurityDescriptorBinaryForm($entry.Value,[Security.AccessControl.AccessControlSections]::Audit)
            Set-Acl -LiteralPath $entry.Key -AclObject $acl
        } catch { $errors.Add($_.Exception.Message) }
    }
    if ($Audit.PolicyBackedUp) {
        & auditpol.exe /restore ("/file:" + $Audit.Backup) | Out-Null
        if ($LASTEXITCODE -ne 0) { $errors.Add("auditpol 恢复失败：$LASTEXITCODE") }
    }
    if ($errors.Count -gt 0) { throw ('恢复临时审计失败：' + ($errors -join '；')) }
}

function Start-UpgradeFileAudit {
    param($Case)
    Assert-HostedInstallRunner
    if ($Case.SourceState -notin @('present','deleted')) { throw '读取审计的合成来源状态非法' }
    $expectedData = [IO.Path]::GetFullPath((Join-Path $env:USERPROFILE '.tokenscope'))
    $expectedDb = [IO.Path]::GetFullPath((Join-Path $env:LOCALAPPDATA 'io.github.ywltby.tokenscope/EBWebView/Default/Local Storage/leveldb'))
    $expectedSource = [IO.Path]::GetFullPath((Join-Path $env:RUNNER_TEMP ('tokenscope-upgrade-sources-' + $Case.SourceState)))
    if ($Case.DataDir -ine $expectedData -or $Case.LegacyDb -ine $expectedDb -or $Case.SourcesRoot -ine $expectedSource) {
        throw '读取审计拒绝合成 .tokenscope、来源与精确 LevelDB 路径以外的对象'
    }
    foreach ($root in @($expectedData,$expectedDb,$expectedSource)) {
        [void](Get-UpgradeAuditPathInfo -Path $root -Kind Directory)
    }
    $required = @(@('CURRENT','MANIFEST-000007','000005.log') | ForEach-Object { Join-Path $expectedDb $_ })
    # 同一已安装进程也必须在点击后正常读取旧版已经产出的正式历史库。
    $required += Join-Path $expectedData 'history.db'
    $paths = @($expectedDb,$expectedSource) + @($required)
    foreach ($path in $required) { [void](Get-UpgradeAuditPathInfo -Path $path -Kind File) }
    $paths += @(Get-UpgradeAuditDirectoryCandidates -Path $expectedDb)
    $paths += @(Get-UpgradeAuditDirectoryCandidates -Path $expectedSource -Recurse)
    foreach ($file in @('history.db','history.db-wal','history.db-shm','cache.db','cache.db-wal','cache.db-shm',
            'pricing.toml','pricing-modelsdev.json','pricing-openrouter.json','view-cache.json')) {
        $path = Join-Path $expectedData $file
        if ($null -ne (Get-UpgradeAuditPathInfo -Path $path -Kind File -AllowMissing)) { $paths += $path }
    }
    $backup = Join-Path $env:RUNNER_TEMP ("tokenscope-audit-$([Guid]::NewGuid().ToString('N')).csv")
    $audit = @{ Files=[ordered]@{}; Required=$required; Backup=$backup; PolicyBackedUp=$false }
    try {
        & auditpol.exe /backup ("/file:" + $backup) | Out-Null
        if ($LASTEXITCODE -ne 0) { throw "无法备份 hosted 审计策略（退出码 $LASTEXITCODE）" }
        $audit.PolicyBackedUp = $true
        $audit.Policy = Enable-UpgradeFileAuditSuccess
        $sid = [Security.Principal.WindowsIdentity]::GetCurrent().User
        $rule = [Security.AccessControl.FileSystemAuditRule]::new($sid,
            [Security.AccessControl.FileSystemRights]::ReadData,[Security.AccessControl.AuditFlags]::Success)
        foreach ($path in ($paths | Sort-Object -Unique)) {
            [void](Get-UpgradeAuditPathInfo -Path $path)
            $acl = Get-Acl -LiteralPath $path -Audit
            $audit.Files[$path] = $acl.GetSecurityDescriptorBinaryForm()
            $acl.AddAuditRule($rule)
            Set-Acl -LiteralPath $path -AclObject $acl
        }
        return $audit
    } catch {
        Stop-UpgradeFileAudit -Audit $audit
        throw
    }
}

function Limit-UpgradeAuditField {
    param([string]$Value)
    if ($Value.Length -gt 1024) { return $Value.Substring(0,1024) }
    return $Value
}

function Read-UpgradeAccessEvents {
    param($Context,[DateTime]$Start,[DateTime]$End,[string[]]$Objects,
        [Collections.IDictionary]$DeviceMap,[Collections.IDictionary]$Raw)
    $expectedExe = Get-UpgradeAuditPathKey -Path $Context.ExePath -DeviceMap $DeviceMap
    if (-not $expectedExe) { throw "未能验证被测进程的精确卷路径：$($Context.ExePath)" }
    $scopePaths = [Collections.Generic.Dictionary[string,string]]::new([StringComparer]::OrdinalIgnoreCase)
    foreach ($path in $Objects) {
        $key = Get-UpgradeAuditPathKey -Path $path -DeviceMap $DeviceMap
        if (-not $key) { throw "未能验证布控对象的精确卷路径：$path" }
        if ($scopePaths.ContainsKey($key) -and $scopePaths[$key] -ine $path) {
            throw "布控对象有多个 DOS 路径指向同一设备路径：$path"
        }
        $scopePaths[$key] = $path
    }
    $startTick = $Start.ToUniversalTime().Ticks
    $endTick = $End.ToUniversalTime().Ticks
    try {
        $events = Get-WinEvent -FilterHashtable @{ LogName='Security'; Id=4663; StartTime=$Start; EndTime=$End;
            ProviderName='Microsoft-Windows-Security-Auditing' } -ErrorAction Stop
    } catch {
        if ($_.FullyQualifiedErrorId -like 'NoMatchingEventsFound,*') { return }
        throw
    }
    foreach ($event in $events) {
        $xml = [xml]$event.ToXml()
        $data = @{}
        foreach ($value in $xml.Event.EventData.Data) { $data[$value.Name] = [string]$value.'#text' }
        if ($data.ProcessId -inotmatch '^0x[0-9a-f]{1,8}$' -or $null -eq $event.TimeCreated) { continue }
        $pidValue = [Convert]::ToUInt32($data.ProcessId.Substring(2),16)
        $tick = $event.TimeCreated.ToUniversalTime().Ticks
        if ($pidValue -ne $Context.Pid -or $tick -lt $startTick -or $tick -gt $endTick) { continue }
        $processKey = Get-UpgradeAuditPathKey -Path $data.ProcessName -DeviceMap $DeviceMap
        $objectKey = Get-UpgradeAuditPathKey -Path $data.ObjectName -DeviceMap $DeviceMap
        [string]$matchedPath = ''
        $disposition = if ($data.ObjectType -cne 'File') { 'object_type' }
            elseif (-not [string]::Equals($processKey, $expectedExe, [StringComparison]::OrdinalIgnoreCase)) { 'process_path' }
            elseif (-not $objectKey -or -not $scopePaths.TryGetValue($objectKey,[ref]$matchedPath)) { 'object_path' }
            else { 'exact_match' }
        if ($null -ne $Raw) {
            $Raw.total++
            if ($Raw.records.Count -lt 64) {
                $Raw.records.Add([ordered]@{ pid=$pidValue; raw_pid=$data.ProcessId; tick=$tick; record_id=$event.RecordId
                    process_name=(Limit-UpgradeAuditField $data.ProcessName)
                    object_name=(Limit-UpgradeAuditField $data.ObjectName)
                    object_type=(Limit-UpgradeAuditField $data.ObjectType)
                    mask=(Limit-UpgradeAuditField $data.AccessMask); disposition=$disposition })
            }
        }
        if ($disposition -ceq 'exact_match') {
            [ordered]@{ pid=$pidValue; tick=$tick; path=$matchedPath; mask=$data.AccessMask; record_id=$event.RecordId }
        }
    }
}

function Confirm-UpgradeFileAudit {
    param($Audit,$Case,$Context,[DateTime]$Start)
    $consentRecord = Join-Path $Context.EvidenceDir 'native-consent.json'
    $consent = Get-Content -LiteralPath $consentRecord -Raw -Encoding utf8 | ConvertFrom-Json
    if ($consent.pid -ne $Context.Pid -or $consent.method -cne 'UIA.InvokePattern') {
        throw '审计时间戳必须来自同一个已安装 PID 的原生同意动作'
    }
    $Start = $Start.ToUniversalTime()
    $objects = @($Audit.Files.Keys)
    $scope = @{ pid=$Context.Pid; start=$Start.Ticks; click=$consent.invoked_utc_ticks
        objects=$objects; required_after=@($Audit.Required) }
    $devices = Get-UpgradeAuditDeviceMap -Paths (@($Context.ExePath) + $objects)
    $path = Join-Path $Context.EvidenceDir 'file-read-audit-input.json'
    $receiptPath = Join-Path $Context.EvidenceDir 'file-read-audit.json'
    $timer = [Diagnostics.Stopwatch]::StartNew()
    do {
        Require-ProcessAlive -Context $Context
        # Security 可晚于应用信号提交事件。保留启动下界，只推进每轮查询上界。
        $end = [DateTime]::UtcNow
        $scope.end = $end.Ticks
        $raw = @{ total=0; records=[Collections.Generic.List[object]]::new() }
        $read = @{ Context=$Context; Start=$Start; End=$end; Objects=$objects; DeviceMap=$devices; Raw=$raw }
        $events = @(Read-UpgradeAccessEvents @read)
        @{ scope=$scope; events=$events; raw_4663_same_pid=$raw; dos_device_map=$devices; audit_policy=$Audit.Policy } |
            ConvertTo-Json -Depth 6 | Set-Content -LiteralPath $path -Encoding utf8NoBOM
        $receipt = Invoke-UpgradePython -Arguments @((Join-Path $Case.RepoRoot 'scripts/hosted_upgrade_evidence.py'),
            'audit','--input',$path) -EvidencePath $receiptPath
        if ($receipt.before_click_reads.Count -gt 0) { throw '原生同意前被测进程读取了已布控的合成业务或旧 LevelDB 文件' }
        if ($receipt.pass -and $timer.Elapsed.TotalMilliseconds -ge 500) { return }
        Start-Sleep -Milliseconds 250
    } while ($timer.Elapsed.TotalSeconds -lt 12)
    throw ('同意后未取得同 PID/精确路径的读取阳性对照，不能核销同意前无读取：' + ($receipt.missing_positive_paths -join ', '))
}
