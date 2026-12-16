#Requires -Version 7
# 实际判定链使用合成 4663 XML，不动本机 SACL、Security 日志或审计策略。
$ErrorActionPreference = 'Stop'
. (Join-Path $PSScriptRoot 'install_test_helpers.ps1')
. (Join-Path $PSScriptRoot 'installer_helpers.ps1')
. (Join-Path $PSScriptRoot 'upgrade_test_helpers.ps1')

$parent = (Resolve-Path -LiteralPath ([IO.Path]::GetTempPath())).Path
$contractRoot = Join-Path $parent ('tokenscope-audit-contract-' + [Guid]::NewGuid().ToString('N'))
[void](New-Item -ItemType Directory -Path $contractRoot)
$failures = [Collections.Generic.List[string]]::new()

function Assert-AuditContract([bool]$Value, [string]$Message) {
    if (-not $Value) { throw $Message }
}

function Test-AuditContract([string]$Name, [scriptblock]$Body) {
    try { & $Body; Write-Host "PASS $Name" }
    catch { $failures.Add("$($Name)：$($_.Exception.Message)"); Write-Host "FAIL $($failures[-1])" }
}

function New-AuditEvent([DateTime]$When, [long]$Id, [string]$PidHex, [string]$Exe,
        [string]$Object, [string]$Mask='0x1', [string]$Kind='File') {
    $safeExe = [Security.SecurityElement]::Escape($Exe)
    $safeObject = [Security.SecurityElement]::Escape($Object)
    $event = [pscustomobject]@{ TimeCreated=$When; RecordId=$Id; Xml=@"
<Event xmlns="http://schemas.microsoft.com/win/2004/08/events/event"><EventData>
<Data Name="ProcessId">$PidHex</Data><Data Name="ProcessName">$safeExe</Data>
<Data Name="ObjectType">$Kind</Data><Data Name="ObjectName">$safeObject</Data>
<Data Name="AccessMask">$Mask</Data>
</EventData></Event>
"@ }
    $event | Add-Member ScriptMethod ToXml { $this.Xml } -PassThru
}

function New-AuditPathFixture([string]$Fault) {
    $root = Join-Path $contractRoot $Fault
    $profile = Join-Path $root 'profile'
    $local = Join-Path $root 'local'
    $runner = Join-Path $root 'runner'
    $outside = Join-Path $root 'outside'
    $data = Join-Path $profile '.tokenscope'
    $webView = Join-Path $local 'io.github.ywltby.tokenscope'
    $dbSuffix = 'EBWebView\Default\Local Storage\leveldb'
    $db = Join-Path $webView $dbSuffix
    $source = Join-Path $runner 'tokenscope-upgrade-sources-present'
    [void](New-Item -ItemType Directory -Path $profile,$local,$runner,$outside -Force)
    $actualData = if ($Fault -eq 'data-root') { $outside } else { $data }
    $actualDb = if ($Fault -eq 'leveldb-parent') { Join-Path $outside $dbSuffix } else { $db }
    $actualSource = if ($Fault -eq 'source-root') { $outside } else { $source }
    [void](New-Item -ItemType Directory -Path $actualData,$actualDb,$actualSource -Force)
    foreach ($path in @((Join-Path $actualData 'history.db'),(Join-Path $actualDb 'CURRENT'),
            (Join-Path $actualDb 'MANIFEST-000007'),(Join-Path $actualDb '000005.log'))) {
        [IO.File]::WriteAllText($path, 'synthetic', [Text.UTF8Encoding]::new($false))
    }
    $sentinel = Join-Path $outside 'sentinel.txt'
    [IO.File]::WriteAllText($sentinel, 'must not change', [Text.UTF8Encoding]::new($false))
    switch ($Fault) {
        'data-root' { [void](New-Item -ItemType Junction -Path $data -Target $outside) }
        'leveldb-parent' { [void](New-Item -ItemType Junction -Path $webView -Target $outside) }
        'source-root' { [void](New-Item -ItemType Junction -Path $source -Target $outside) }
        'source-descendant' {
            $nested = Join-Path $source 'claude'
            [void](New-Item -ItemType Directory -Path $nested)
            [void](New-Item -ItemType Junction -Path (Join-Path $nested 'redirect') -Target $outside)
        }
        'hardlink' { [void](New-Item -ItemType HardLink -Path (Join-Path $data 'pricing.toml') -Target $sentinel) }
    }
    @{ Profile=$profile; Local=$local; Runner=$runner; Sentinel=$sentinel
        Case=@{ DataDir=$data; LegacyDb=$db; SourcesRoot=$source; SourceState='present' } }
}

try {
    Test-AuditContract '所有合成根、祖先、子目录和文件先通过边界预检，再允许设置策略或 ACL' {
        $oldEnvironment = @{ USERPROFILE=$env:USERPROFILE; LOCALAPPDATA=$env:LOCALAPPDATA; RUNNER_TEMP=$env:RUNNER_TEMP }
        $calls = [Collections.Generic.List[string]]::new()
        function Assert-HostedInstallRunner { }
        function auditpol.exe { $calls.Add(('auditpol ' + ($args -join ' '))); throw 'synthetic auditpol stop' }
        function Get-Acl { $calls.Add('Get-Acl'); throw 'synthetic Get-Acl stop' }
        function Set-Acl { $calls.Add('Set-Acl'); throw 'synthetic Set-Acl stop' }
        foreach ($command in @('auditpol.exe','Get-Acl','Set-Acl')) {
            Assert-AuditContract ((Get-Command $command).CommandType -eq 'Function') "测试禁止执行真实 $command"
        }
        $defects = [Collections.Generic.List[string]]::new()
        try {
            foreach ($fault in @('data-root','leveldb-parent','source-root','source-descendant','hardlink','ordinary')) {
                $fixture = New-AuditPathFixture -Fault $fault
                $env:USERPROFILE = $fixture.Profile
                $env:LOCALAPPDATA = $fixture.Local
                $env:RUNNER_TEMP = $fixture.Runner
                $calls.Clear()
                $errorText = ''
                try { Start-UpgradeFileAudit -Case $fixture.Case | Out-Null }
                catch { $errorText = $_.Exception.Message }
                if ($fault -eq 'ordinary') {
                    if ($calls.Count -ne 1 -or $calls[0] -notlike 'auditpol /backup*') {
                        $defects.Add("普通合成树没进入策略替身：$errorText")
                    }
                } else {
                    $wanted = if ($fault -eq 'hardlink') { '硬链接' } else { '重解析' }
                    if ($calls.Count -ne 0 -or $errorText -notmatch $wanted) {
                        $defects.Add("$($fault)：错误=$errorText；外部调用=$($calls -join ',')")
                    }
                }
                Assert-AuditContract ((Get-Content -LiteralPath $fixture.Sentinel -Raw -Encoding utf8) -ceq 'must not change') '合成外部哨兵发生变化'
            }
        } finally {
            foreach ($entry in $oldEnvironment.GetEnumerator()) {
                [Environment]::SetEnvironmentVariable($entry.Key, $entry.Value, 'Process')
            }
        }
        Assert-AuditContract ($defects.Count -eq 0) ($defects -join '；')
    }

    Test-AuditContract '目录候选枚举遇重解析项异常或管道提前停止后立即释放目录句柄，不阻塞同树回收' {
        $recycler = Join-Path $PSScriptRoot 'windows_recycle_target.py'

        # 场景 1：递归枚举子目录遇到重解析点抛错，未触发 GC 时立即回收整棵目录树必须成功。
        $throwRoot = Join-Path $contractRoot ('enum-throw-' + [Guid]::NewGuid().ToString('N'))
        $throwSource = Join-Path $throwRoot 'source'
        $throwNested = Join-Path $throwSource 'claude'
        $throwOutside = Join-Path $throwRoot 'outside'
        [void](New-Item -ItemType Directory -Path $throwNested,$throwOutside -Force)
        [void](New-Item -ItemType Junction -Path (Join-Path $throwNested 'redirect') -Target $throwOutside)
        $caught = ''
        try { [void](Get-UpgradeAuditDirectoryCandidates -Path $throwSource -Recurse) }
        catch { $caught = $_.Exception.Message }
        Assert-AuditContract ($caught -match '重解析') "未按预期拒绝嵌套重解析点：$caught"
        python -B $recycler $throwRoot $contractRoot | Out-Null
        $throwRecycleExit = $LASTEXITCODE
        if ($throwRecycleExit -ne 0) {
            [GC]::Collect(); [GC]::WaitForPendingFinalizers(); [GC]::Collect()
            python -B $recycler $throwRoot $contractRoot | Out-Null
        }
        Assert-AuditContract ($throwRecycleExit -eq 0) '枚举遇重解析项异常后残留目录句柄，阻塞未经 GC 的立即回收'

        # 场景 2：下游管道提前截断枚举，未触发 GC 时立即回收整棵目录树必须成功。
        $pipeRoot = Join-Path $contractRoot ('enum-pipe-' + [Guid]::NewGuid().ToString('N'))
        $pipeSource = Join-Path $pipeRoot 'source'
        [void](New-Item -ItemType Directory -Path $pipeSource -Force)
        foreach ($name in @('first.txt','second.txt')) {
            [IO.File]::WriteAllText((Join-Path $pipeSource $name), 'synthetic', [Text.UTF8Encoding]::new($false))
        }
        $first = @(Get-UpgradeAuditDirectoryCandidates -Path $pipeSource -Recurse | Select-Object -First 1)
        Assert-AuditContract ($first.Count -eq 1) "管道截断未返回首条候选：$($first.Count)"
        python -B $recycler $pipeRoot $contractRoot | Out-Null
        $pipeRecycleExit = $LASTEXITCODE
        if ($pipeRecycleExit -ne 0) {
            [GC]::Collect(); [GC]::WaitForPendingFinalizers(); [GC]::Collect()
            python -B $recycler $pipeRoot $contractRoot | Out-Null
        }
        Assert-AuditContract ($pipeRecycleExit -eq 0) '枚举管道提前停止后残留目录句柄，阻塞未经 GC 的立即回收'
    }

    Test-AuditContract '同 PID 和真实设备等价路径命中，拒绝相邻卷、文件后缀和同名不同进程' {
        $now = [DateTime]::UtcNow
        $exe = 'C:\installed\tokenscope.exe'
        $watched = 'D:\a\_temp\leveldb\CURRENT'
        $mapping = @{ 'C:'='\Device\HarddiskVolume30'; 'D:'='\Device\HarddiskVolume5' }
        $source = @(
            (New-AuditEvent $now 11 '0x2a' '\Device\HarddiskVolume30\installed\tokenscope.exe' '\Device\HarddiskVolume5\a\_temp\leveldb\CURRENT')
            (New-AuditEvent $now 12 '0x2a' 'c:\installed\TokenScope.exe' $watched)
            (New-AuditEvent $now 13 '0x31' $exe $watched)
            (New-AuditEvent $now 14 '0x2a' 'C:\other\tokenscope.exe' $watched)
            (New-AuditEvent $now 15 '0x2a' $exe '\Device\HarddiskVolume50\a\_temp\leveldb\CURRENT')
            (New-AuditEvent $now 16 '0x2a' $exe 'D:\a\_temp\leveldb\CURRENT.backup')
            (New-AuditEvent $now 17 '0x2a' $exe 'D:\a\_temp\leveldb-else\CURRENT')
            (New-AuditEvent $now 18 '0x2a' $exe $watched '0x1' 'Key')
            (New-AuditEvent $now.AddSeconds(-3) 19 '0x2a' $exe $watched)
        )
        function Get-WinEvent {
            [CmdletBinding()] param([hashtable]$FilterHashtable)
            Assert-AuditContract ($FilterHashtable.LogName -eq 'Security' -and $FilterHashtable.Id -eq 4663 -and
                $FilterHashtable.ProviderName -eq 'Microsoft-Windows-Security-Auditing') '查询不再严格使用 Security 4663'
            $source
        }
        $raw = @{ total=0; records=[Collections.Generic.List[object]]::new() }
        $subject = [pscustomobject]@{ Pid=42; ExePath=$exe }
        $read = @{ Context=$subject; Start=$now.AddSeconds(-1); End=$now.AddSeconds(1)
            Objects=@($watched); DeviceMap=$mapping; Raw=$raw }
        $hits = @(Read-UpgradeAccessEvents @read)
        Assert-AuditContract (($hits.record_id -join ',') -ceq '11,12') (
            '真实设备路径未精确转成被布控 DOS 路径，或 (PID/进程/对象) 筛选放宽，实际 ID=' + ($hits.record_id -join ','))
        Assert-AuditContract (($hits | Where-Object path -cne $watched).Count -eq 0) 'Python 接收的不是精确布控路径'
        Assert-AuditContract (($raw.records.record_id -join ',') -ceq '11,12,14,15,16,17,18') '原始摘要丢了同 PID 或混入其他 PID/窗外记录'
        Assert-AuditContract ($raw.records[0].process_name -ceq '\Device\HarddiskVolume30\installed\tokenscope.exe' -and
            $raw.records[0].object_name -ceq '\Device\HarddiskVolume5\a\_temp\leveldb\CURRENT') '摘要没有保留原始 NT 进程名与对象名'
    }

    Test-AuditContract '同 PID 原始 4663 诊断有界且不截断证据判定所需的有效事件' {
        $now = [DateTime]::UtcNow
        $exe = 'C:\installed\tokenscope.exe'
        $watched = 'D:\a\_temp\leveldb\CURRENT'
        $mapping = @{ 'C:'='\Device\HarddiskVolume30'; 'D:'='\Device\HarddiskVolume5' }
        function Get-WinEvent {
            [CmdletBinding()] param([hashtable]$FilterHashtable)
            foreach ($id in 1..90) { New-AuditEvent $now $id '0x2a' $exe $watched }
            New-AuditEvent $now 99 '0x31' $exe $watched
        }
        $raw = @{ total=0; records=[Collections.Generic.List[object]]::new() }
        $subject = [pscustomobject]@{ Pid=42; ExePath=$exe }
        $read = @{ Context=$subject; Start=$now.AddSeconds(-1); End=$now.AddSeconds(1)
            Objects=@($watched); DeviceMap=$mapping; Raw=$raw }
        $hits = @(Read-UpgradeAccessEvents @read)
        Assert-AuditContract ($raw.total -eq 90 -and $raw.records.Count -eq 64 -and
            $raw.records.pid -notcontains 49 -and $hits.Count -eq 90) '诊断没有限制为 64 条同 PID 原始摘要，或判定也被截断'
    }

    Test-AuditContract '重试只推进 EndTime，补收第一轮端点后出现的读取阳性' {
        $starting = [DateTime]::UtcNow.AddSeconds(-2)
        $clicked = $starting.AddSeconds(1)
        $folder = Join-Path $contractRoot 'late-positive'
        [void](New-Item -ItemType Directory -Path $folder)
        @{ pid=42; method='UIA.InvokePattern'; invoked_utc_ticks=$clicked.Ticks } |
            ConvertTo-Json | Set-Content -LiteralPath (Join-Path $folder 'native-consent.json') -Encoding utf8NoBOM
        $watched = 'D:\a\_temp\leveldb\CURRENT'
        $paths = [ordered]@{}; $paths[$watched] = $true
        $audit = @{ Files=$paths; Required=@($watched); Policy=@{ flags=1 } }
        $subject = [pscustomobject]@{ Pid=42; ExePath='C:\installed\tokenscope.exe'; EvidenceDir=$folder }
        $case = @{ RepoRoot=(Split-Path -Parent $PSScriptRoot) }
        $queries = [Collections.Generic.List[object]]::new()
        function Get-UpgradeAuditDeviceMap { @{ 'C:'='\Device\HarddiskVolume30'; 'D:'='\Device\HarddiskVolume5' } }
        function Require-ProcessAlive { param($Context) }
        function Read-UpgradeAccessEvents {
            param($Context,[DateTime]$Start,[DateTime]$End,$Objects,$DeviceMap,$Raw)
            $queries.Add(@{ start=$Start; end=$End })
            if ($queries.Count -eq 1) { return }
            Assert-AuditContract ($Start -eq $starting -and $End -gt $queries[0].end) 'EndTime 停在首次查询，无法补收后续 4663'
            $Raw.total = 1
            $Raw.records.Add(@{ pid=$Context.Pid; record_id=108; object_name=$watched })
            @{ pid=$Context.Pid; tick=$End.AddTicks(-1).Ticks; path=$watched; mask='0x1'; record_id=108 }
        }
        Confirm-UpgradeFileAudit -Audit $audit -Case $case -Context $subject -Start $starting
        $auditInput = Get-Content -LiteralPath (Join-Path $folder 'file-read-audit-input.json') -Raw -Encoding utf8 | ConvertFrom-Json
        $receipt = Get-Content -LiteralPath (Join-Path $folder 'file-read-audit.json') -Raw -Encoding utf8 | ConvertFrom-Json
        Assert-AuditContract ($queries.Count -ge 2 -and $auditInput.scope.end -eq $queries[-1].end.Ticks -and $receipt.pass) '同一轮查询与保存的结束时间不一致'
        Assert-AuditContract ($auditInput.raw_4663_same_pid.total -eq 1 -and $auditInput.raw_4663_same_pid.records[0].record_id -eq 108 -and
            $auditInput.audit_policy.flags -eq 1) '审计输入缺少原始 PID 诊断或启用策略证明'
    }

    Test-AuditContract '同意前相同 PID 与设备等价的 FILE_READ_DATA 仍阻断，有阳性也不放行' {
        $starting = [DateTime]::UtcNow.AddSeconds(-3)
        $clicked = $starting.AddSeconds(1)
        $folder = Join-Path $contractRoot 'before-read'
        [void](New-Item -ItemType Directory -Path $folder)
        @{ pid=42; method='UIA.InvokePattern'; invoked_utc_ticks=$clicked.Ticks } |
            ConvertTo-Json | Set-Content -LiteralPath (Join-Path $folder 'native-consent.json') -Encoding utf8NoBOM
        $watched = 'D:\a\_temp\leveldb\CURRENT'
        $devicePath = '\Device\HarddiskVolume5\a\_temp\leveldb\CURRENT'
        $paths = [ordered]@{}; $paths[$watched] = $true
        $audit = @{ Files=$paths; Required=@($watched); Policy=@{ flags=1 } }
        $subject = [pscustomobject]@{ Pid=42; ExePath='C:\installed\tokenscope.exe'; EvidenceDir=$folder }
        $case = @{ RepoRoot=(Split-Path -Parent $PSScriptRoot) }
        function Get-UpgradeAuditDeviceMap { @{ 'C:'='\Device\HarddiskVolume30'; 'D:'='\Device\HarddiskVolume5' } }
        function Require-ProcessAlive { param($Context) }
        function Get-WinEvent {
            [CmdletBinding()] param([hashtable]$FilterHashtable)
            New-AuditEvent $clicked.AddTicks(-2) 121 '0x2a' $subject.ExePath $devicePath '0x80'
            New-AuditEvent $clicked.AddTicks(-1) 122 '0x2a' $subject.ExePath $devicePath
            New-AuditEvent $clicked.AddTicks(1) 123 '0x2a' $subject.ExePath $devicePath
        }
        $failure = ''
        try { Confirm-UpgradeFileAudit -Audit $audit -Case $case -Context $subject -Start $starting }
        catch { $failure = $_.Exception.Message }
        Assert-AuditContract ($failure -match '同意前被测进程读取') '同意前实际读取未阻断'
        $receipt = Get-Content -LiteralPath (Join-Path $folder 'file-read-audit.json') -Raw -Encoding utf8 | ConvertFrom-Json
        Assert-AuditContract (-not $receipt.pass -and $receipt.positive_control -and
            ($receipt.before_click_reads.record_id -join ',') -eq '122' -and
            ($receipt.after_click_reads.record_id -join ',') -eq '123') '同意前误计元数据掩码，或没有保留后窗阳性'
    }

    Test-AuditContract 'auditpol 查询不依赖本地化行文，设置、查询及成功位必须同时通过' {
        $commands = [Collections.Generic.List[string]]::new()
        $control = @{ Flags=3; SetExit=0; GetExit=0 }
        function auditpol.exe {
            $commands.Add(($args -join ' '))
            if ($args[0] -eq '/set') { $global:LASTEXITCODE = $control.SetExit }
            elseif ($args[0] -eq '/get') {
                $global:LASTEXITCODE = $control.GetExit
                '计算机,策略目标,子类,子类 GUID,包含设置,排除设置,设置值'
                '托管机,系统,文件系统,{0cce921d-69ae-11d9-bed3-505054503030},成功和失败,,3'
            } else { throw "意外 auditpol 调用 $args" }
        }
        Assert-AuditContract ((Get-Command auditpol.exe).CommandType -eq 'Function') '测试禁止执行真实 auditpol.exe'
        function Assert-HostedInstallRunner { }  # auditpol 已确认仅为测试替身
        function Get-UpgradeFileAuditFlags { [uint32]$control.Flags }
        $policy = Enable-UpgradeFileAuditSuccess
        Assert-AuditContract ($policy.flags -eq 3 -and $policy.query_line -like '*成功和失败*') '未保留 auditpol /get 原始行或数字成功位'
        Assert-AuditContract ($commands.Count -eq 2 -and $commands[0] -like '/set */success:enable' -and
            $commands[1] -like '/get */r') '必须用同一 GUID 设置及只读查询'
        foreach ($fault in @('SetExit','GetExit','Flags')) {
            $control.SetExit = 0; $control.GetExit = 0; $control.Flags = 3
            $control[$fault] = if ($fault -eq 'Flags') { 2 } else { 7 }
            $failure = ''
            try { Enable-UpgradeFileAuditSuccess | Out-Null } catch { $failure = $_.Exception.Message }
            Assert-AuditContract ($failure -match 'auditpol|成功.*未启用') "审计未启用也被允许：$fault"
        }
    }
} finally {
    python -B (Join-Path $PSScriptRoot 'windows_recycle_target.py') --diagnose-audit-source-denial $contractRoot $parent
    if ($LASTEXITCODE -ne 0) { throw '无法核对审计契约临时根已送入回收站' }
}
if ($failures.Count -gt 0) { throw "文件审计契约失败 $($failures.Count) 项" }
