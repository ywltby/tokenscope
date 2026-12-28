#Requires -Version 7
# 正式安装包的原生 UIA 取证。导入只定义函数，不启动窗口或改动数据。

function Get-InstalledNativeNodes {
    param($Context)
    Require-ProcessAlive -Context $Context
    Add-Type -AssemblyName UIAutomationClient,UIAutomationTypes
    $Context.Process.Refresh()
    $handle = $Context.Process.MainWindowHandle
    if ($handle -eq [IntPtr]::Zero) { return }
    try {
        $window = [System.Windows.Automation.AutomationElement]::FromHandle($handle)
        if ($null -eq $window -or $window.Current.ProcessId -ne $Context.Pid) { return }
        $nodes = $window.FindAll([System.Windows.Automation.TreeScope]::Descendants,
            [System.Windows.Automation.Condition]::TrueCondition)
        foreach ($node in $nodes) {
            try {
                $current = $node.Current
                if ($current.ProcessId -ne $Context.Pid -or $current.IsOffscreen -or -not $current.Name) { continue }
                [pscustomobject]@{ Element=$node; Window=$handle.ToInt64(); Name=$current.Name;
                    AutomationId=$current.AutomationId; Handle=$current.NativeWindowHandle;
                    ControlType=$current.ControlType.ProgrammaticName; Enabled=$current.IsEnabled;
                    X=$current.BoundingRectangle.X; Y=$current.BoundingRectangle.Y;
                    Width=$current.BoundingRectangle.Width; Height=$current.BoundingRectangle.Height }
            } catch [System.Windows.Automation.ElementNotAvailableException] { }
        }
    } catch [System.Windows.Automation.ElementNotAvailableException] { }
}

function Get-NativeSummaryCount {
    param([object[]]$Nodes)
    $texts = @($Nodes | Where-Object { $_.ControlType -eq 'ControlType.Text' -and $_.Width -gt 0 -and $_.Height -gt 0 })
    $caption = $texts | Where-Object { $_.Name -cin @('Requests','请求数') } | Sort-Object Y | Select-Object -First 1
    if ($null -eq $caption) { return $null }
    # 汇总查询完成前也会显示占位符，只有空结果提示同时出现才能认定为零。
    $empty = $texts.Name -ccontains '当前范围没有用量' -or $texts.Name -ccontains 'No usage in this range'
    $value = $texts | Where-Object {
        ($_.Name -match '^[0-9][0-9,]*$' -or ($empty -and $_.Name -ceq '—')) -and
        [Math]::Abs($_.X - $caption.X) -lt 10 -and
        $_.Y -gt $caption.Y -and $_.Y -lt $caption.Y + [Math]::Max(75,$caption.Height * 4)
    } | Sort-Object Y | Select-Object -First 1
    if ($null -eq $value) { return $null }
    if ($value.Name -ceq '—') { return [long]0 }
    return [long]($value.Name.Replace(',',''))
}

function Wait-NativeSummary {
    param($Context,[long]$ExpectedRequests,[int]$TimeoutSeconds=180)
    $Context.Stage = 'waiting-native-summary'
    $wait = [Diagnostics.Stopwatch]::StartNew()
    $count = $null
    do {
        $nodes = @(Get-InstalledNativeNodes -Context $Context)
        if (@($nodes | Where-Object { $_.Name -cin @('同意并继续','Accept and continue') }).Count -gt 0) {
            throw '预期已有当前同意，实际仍出现原生隐私弹窗'
        }
        $count = Get-NativeSummaryCount -Nodes $nodes
        if ($null -ne $count -and $count -eq $ExpectedRequests) {
            $Context.Stage = 'native-summary'
            $Context.Requests = $count
            [ordered]@{ pid=$Context.Pid; hwnd=@($nodes)[0].Window; requests=$count;
                observation='UIA.Text'; expected_requests=$ExpectedRequests } | ConvertTo-Json |
                Set-Content -LiteralPath (Join-Path $Context.EvidenceDir 'native-summary.json') -Encoding utf8NoBOM
            return
        }
        Start-Sleep -Milliseconds 200
    } while ($wait.Elapsed.TotalSeconds -lt $TimeoutSeconds)
    throw "本次进程未显示预期原生汇总（PID $($Context.Pid)，期望 $ExpectedRequests，最后读到 $count）"
}

function Get-InstalledGateSnapshot {
    param([string[]]$Paths)
    foreach ($path in $Paths) {
        $item = Get-Item -LiteralPath $path -Force -ErrorAction SilentlyContinue
        if ($null -eq $item) { "absent|$path"; continue }
        if ($item.Attributes -band [IO.FileAttributes]::ReparsePoint) { throw "合成快照拒绝重解析项：$path" }
        if ($item.PSIsContainer) {
            "directory|$path"
            $files = @(Get-ChildItem -LiteralPath $path -File -Recurse -Force | Sort-Object FullName)
        } else { $files = @($item) }
        foreach ($file in $files) {
            if ($file.Attributes -band [IO.FileAttributes]::ReparsePoint) { throw "合成快照拒绝重解析项：$($file.FullName)" }
            $sha = (Get-FileHash -LiteralPath $file.FullName -Algorithm SHA256).Hash.ToLowerInvariant()
            "$($file.FullName)|$($file.Length)|$($file.LastWriteTimeUtc.Ticks)|$sha"
        }
    }
}

function Get-NativeConsentRecord {
    param([string]$DataDir)
    $json = python -B (Join-Path $PSScriptRoot 'upgrade_fixture.py') consent-state --data-dir $DataDir
    if ($LASTEXITCODE -ne 0) { throw '读取原生程序同意记录失败' }
    return ($json | ConvertFrom-Json)
}

function Test-ExactNativeConsent {
    param($Record,[int]$Revision)
    return $Record.state -eq 'present' -and $Record.privacy_policy_accepted -eq $true -and
        $Record.privacy_policy_revision -eq $Revision -and $Record.user_agreement_accepted -eq $true -and
        $Record.user_agreement_revision -eq $Revision
}

function Test-TransientSettingsLock {
    param($ErrorRecord)
    $ex = $ErrorRecord.Exception
    if ($ex -is [System.Management.Automation.ActionPreferenceStopException] -and $null -ne $ex.ErrorRecord) {
        $ex = $ex.ErrorRecord.Exception
    }
    return $ex -is [IO.IOException] -and ($ex.HResult -eq -2147024864 -or $ex.HResult -eq -2147024863)
}

function Invoke-InstalledNativeConsent {
    param($Context,[string]$DataDir,[int]$ExpectedRevision,[Nullable[int]]$ExpectedPriorRevision,
        [string[]]$SnapshotPaths,[string[]]$BeforeSnapshot,[switch]$FileReadAudit,
        [int]$ObserveGateSeconds=2,[int]$TimeoutSeconds=60)
    $Context.Stage = 'waiting-native-consent'
    $settings = Join-Path $DataDir 'settings.toml'
    $shaBefore = (Get-FileHash -LiteralPath $settings -Algorithm SHA256).Hash.ToLowerInvariant()
    $recordBefore = Get-NativeConsentRecord -DataDir $DataDir
    if (Test-ExactNativeConsent -Record $recordBefore -Revision $ExpectedRevision) {
        throw '进入原生同意取证前已经写入当前修订，拒绝伪造重签'
    }
    if ($null -ne $ExpectedPriorRevision -and -not (Test-ExactNativeConsent -Record $recordBefore -Revision $ExpectedPriorRevision)) {
        throw "升级前没有原样保留双方修订 $ExpectedPriorRevision 的旧同意"
    }
    $wait = [Diagnostics.Stopwatch]::StartNew()
    $visibleGate = $null
    $button = $null
    do {
        $nodes = @(Get-InstalledNativeNodes -Context $Context)
        $consentButtons = @($nodes | Where-Object {
            $_.ControlType -eq 'ControlType.Button' -and $_.Enabled -and
            $_.Name -cin @('同意并继续','Accept and continue')
        })
        if ($consentButtons.Count -gt 1) { throw '正式包原生同意按钮不唯一' }
        if ($null -ne (Get-NativeSummaryCount -Nodes $nodes)) { throw '同意前已经挂载业务汇总' }
        $notice = @($nodes | Where-Object {
            $_.Name -cmatch ("(?:revision |修订 )" + $ExpectedRevision + '(?![0-9])') -and
            $_.Name -cmatch 'Read and accept both|请阅读并同意两份'
        })
        if ($consentButtons.Count -eq 1 -and $notice.Count -gt 0) {
            if ($null -eq $visibleGate) { $visibleGate = [Diagnostics.Stopwatch]::StartNew() }
            if ($visibleGate.Elapsed.TotalSeconds -ge $ObserveGateSeconds) { $button = $consentButtons[0]; break }
        } else { $visibleGate = $null }
        Start-Sleep -Milliseconds 200
    } while ($wait.Elapsed.TotalSeconds -lt $TimeoutSeconds)
    if ($null -eq $button) { throw "正式包未在目标 PID 显示修订 $ExpectedRevision 的同意按钮" }
    $afterSnapshot = @(Get-InstalledGateSnapshot -Paths $SnapshotPaths)
    if (($BeforeSnapshot -join "`n") -cne ($afterSnapshot -join "`n") -or
        (Get-FileHash -LiteralPath $settings -Algorithm SHA256).Hash.ToLowerInvariant() -cne $shaBefore) {
        throw '同意前设置、业务或旧 WebView2 来源的快照发生变化'
    }
    $pattern = $null
    if (-not $button.Element.TryGetCurrentPattern([System.Windows.Automation.InvokePattern]::Pattern,[ref]$pattern)) {
        throw '正式包原生按钮没有 InvokePattern，拒绝模拟授权'
    }
    $instant = [DateTime]::UtcNow
    $Context.Stage = 'invoking-native-consent'
    ([System.Windows.Automation.InvokePattern]$pattern).Invoke()
    $persist = [Diagnostics.Stopwatch]::StartNew()
    do {
        Require-ProcessAlive -Context $Context
        $record = Get-NativeConsentRecord -DataDir $DataDir
        if (Test-ExactNativeConsent -Record $record -Revision $ExpectedRevision) {
            try {
                $shaAfter = (Get-FileHash -LiteralPath $settings -Algorithm SHA256 -ErrorAction Stop).Hash.ToLowerInvariant()
            } catch {
                if (Test-TransientSettingsLock -ErrorRecord $_) {
                    Start-Sleep -Milliseconds 200
                    continue
                }
                throw
            }
            if ($shaAfter -ceq $shaBefore) { throw '原生同意后设置文件字节未变化' }
            [ordered]@{ method='UIA.InvokePattern'; pid=$Context.Pid; hwnd=$button.Window;
                button=$button.Name; invoked_utc=$instant.ToString('o'); invoked_utc_ticks=$instant.Ticks;
                revision=$ExpectedRevision;
                consent_before=$recordBefore; consent_after=$record;
                settings_sha256_before=$shaBefore; settings_sha256_after=$shaAfter;
                snapshot_unchanged_before_click=$true; snapshot_before=$BeforeSnapshot;
                business_panel_absent_before_click=$true;
                pre_click_file_reads=$(if ($FileReadAudit) { 'see_file_read_audit.json' } else { 'not_measured' });
                observed_gate_seconds=$visibleGate.Elapsed.TotalSeconds } | ConvertTo-Json -Depth 8 |
                Set-Content -LiteralPath (Join-Path $Context.EvidenceDir 'native-consent.json') -Encoding utf8NoBOM
            return
        }
        Start-Sleep -Milliseconds 200
    } while ($persist.Elapsed.TotalSeconds -lt $TimeoutSeconds)
    throw 'InvokePattern 后未观察到原生程序自行落盘的共同同意'
}
