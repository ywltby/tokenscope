#Requires -Version 7
# GitHub-hosted 一次性 Runner 内，被动观测合成数据的文件内容读取。
# Windows Security 4663 是权限实际使用，不把 4656 打开句柄请求或路径快照当读取。

function Stop-UpgradeFileAudit {
    param($Audit)
    if ($null -eq $Audit) { return }
    $errors = [Collections.Generic.List[string]]::new()
    foreach ($entry in $Audit.Files.GetEnumerator()) {
        try {
            if (-not (Test-Path -LiteralPath $entry.Key)) { continue }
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
    $expectedData = [IO.Path]::GetFullPath((Join-Path $env:USERPROFILE '.tokenscope'))
    $expectedDb = [IO.Path]::GetFullPath((Join-Path $env:LOCALAPPDATA 'io.github.ywltby.tokenscope/EBWebView/Default/Local Storage/leveldb'))
    $expectedSource = [IO.Path]::GetFullPath((Join-Path $env:RUNNER_TEMP ('tokenscope-upgrade-sources-' + $Case.SourceState)))
    if ($Case.DataDir -ine $expectedData -or $Case.LegacyDb -ine $expectedDb -or $Case.SourcesRoot -ine $expectedSource) {
        throw '读取审计拒绝合成 .tokenscope、来源与精确 LevelDB 路径以外的对象'
    }
    $required = @(@('CURRENT','MANIFEST-000007','000005.log') | ForEach-Object { Join-Path $expectedDb $_ })
    # 同一已安装进程也必须在点击后正常读取旧版已经产出的正式历史库。
    $required += Join-Path $expectedData 'history.db'
    $paths = @($expectedDb,$expectedSource) + @($required)
    $paths += @(Get-ChildItem -LiteralPath $expectedDb -File | Select-Object -ExpandProperty FullName)
    $paths += @(Get-ChildItem -LiteralPath $expectedSource -Recurse | Select-Object -ExpandProperty FullName)
    foreach ($file in @('history.db','history.db-wal','history.db-shm','cache.db','cache.db-wal','cache.db-shm',
            'pricing.toml','pricing-modelsdev.json','pricing-openrouter.json','view-cache.json')) {
        $path = Join-Path $expectedData $file
        if (Test-Path -LiteralPath $path -PathType Leaf) { $paths += $path }
    }
    $backup = Join-Path $env:RUNNER_TEMP ("tokenscope-audit-$([Guid]::NewGuid().ToString('N')).csv")
    $audit = @{ Files=[ordered]@{}; Required=$required; Backup=$backup; PolicyBackedUp=$false }
    try {
        & auditpol.exe /backup ("/file:" + $backup) | Out-Null
        if ($LASTEXITCODE -ne 0) { throw "无法备份 hosted 审计策略（退出码 $LASTEXITCODE）" }
        $audit.PolicyBackedUp = $true
        # Audit File System 子类 GUID，不依赖 Runner 语言。
        & auditpol.exe /set '/subcategory:{0cce921d-69ae-11d9-bed3-505054503030}' /success:enable | Out-Null
        if ($LASTEXITCODE -ne 0) { throw "无法启用 hosted 文件读取审计（退出码 $LASTEXITCODE）" }
        $sid = [Security.Principal.WindowsIdentity]::GetCurrent().User
        $rule = [Security.AccessControl.FileSystemAuditRule]::new($sid,
            [Security.AccessControl.FileSystemRights]::ReadData,[Security.AccessControl.AuditFlags]::Success)
        foreach ($path in ($paths | Sort-Object -Unique)) {
            $item = Get-Item -LiteralPath $path -Force
            if ($item.Attributes -band [IO.FileAttributes]::ReparsePoint) { throw "读取审计拒绝重解析项：$path" }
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

function Read-UpgradeAccessEvents {
    param($Context,[DateTime]$Start,[DateTime]$End)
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
        if ($data.ObjectType -cne 'File' -or $data.ProcessName -ine $Context.ExePath -or
            $data.ProcessId -notmatch '^0x[0-9a-fA-F]+$') { continue }
        $pidValue = [Convert]::ToInt64($data.ProcessId.Substring(2),16)
        if ($pidValue -ne $Context.Pid) { continue }
        [ordered]@{ pid=$pidValue; tick=$event.TimeCreated.ToUniversalTime().Ticks; path=$data.ObjectName;
            mask=$data.AccessMask; record_id=$event.RecordId }
    }
}

function Confirm-UpgradeFileAudit {
    param($Audit,$Case,$Context,[DateTime]$Start)
    $end = [DateTime]::UtcNow
    $consentRecord = Join-Path $Context.EvidenceDir 'native-consent.json'
    $consent = Get-Content -LiteralPath $consentRecord -Raw -Encoding utf8 | ConvertFrom-Json
    if ($consent.pid -ne $Context.Pid -or $consent.method -cne 'UIA.InvokePattern') {
        throw '审计时间戳必须来自同一个已安装 PID 的原生同意动作'
    }
    $scope = @{ pid=$Context.Pid; start=$Start.Ticks; click=$consent.invoked_utc_ticks; end=$end.Ticks;
        objects=@($Audit.Files.Keys); required_after=@($Audit.Required) }
    $path = Join-Path $Context.EvidenceDir 'file-read-audit-input.json'
    $receiptPath = Join-Path $Context.EvidenceDir 'file-read-audit.json'
    $timer = [Diagnostics.Stopwatch]::StartNew()
    do {
        Require-ProcessAlive -Context $Context
        @{ scope=$scope; events=@(Read-UpgradeAccessEvents -Context $Context -Start $Start -End $end) } |
            ConvertTo-Json -Depth 6 | Set-Content -LiteralPath $path -Encoding utf8NoBOM
        $receipt = Invoke-UpgradePython -Arguments @((Join-Path $Case.RepoRoot 'scripts/hosted_upgrade_evidence.py'),
            'audit','--input',$path) -EvidencePath $receiptPath
        if ($receipt.before_click_reads.Count -gt 0) { throw '原生同意前被测进程读取了已布控的合成业务或旧 LevelDB 文件' }
        if ($receipt.pass -and $timer.Elapsed.TotalMilliseconds -ge 500) { return }
        Start-Sleep -Milliseconds 250
    } while ($timer.Elapsed.TotalSeconds -lt 12)
    throw ('同意后未取得同 PID/精确路径的读取阳性对照，不能核销同意前无读取：' + ($receipt.missing_positive_paths -join ', '))
}
