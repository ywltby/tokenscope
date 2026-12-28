#Requires -Version 7
# 升级编排契约：外部安装/应用动作均替换；文件边界只用命名临时目录。
# 编排本身（登记表条目、按场景切换期望清单、备份规则、链路顺序）用真实实现。
$ErrorActionPreference = "Stop"
. (Join-Path $PSScriptRoot "install_test_helpers.ps1")
. (Join-Path $PSScriptRoot "installer_helpers.ps1")
. (Join-Path $PSScriptRoot "upgrade_test_helpers.ps1")

$script:Trace = [System.Collections.Generic.List[string]]::new()
$script:Assertions = 0
$script:FailAt = ""
$script:GoUpgradeFailures = [Collections.Generic.List[string]]::new()
function Check([bool]$Value, [string]$Message) {
    if (-not $Value) { throw "FAIL $Message" }
    $script:Assertions++
    Write-Host "PASS $Message"
}
function Expect-Failure([scriptblock]$Action, [string]$Message) {
    $failed = $false
    try { & $Action | Out-Null } catch { $failed = $true }
    Check $failed $Message
}

function Check-GoUpgrade([bool]$Value, [string]$Message) {
    if ($Value) { Check $true $Message }
    else { $script:GoUpgradeFailures.Add($Message); Write-Host "FAIL $Message" }
}

function New-HistoryDb {
    # 按期望清单造最小历史库：只用于契约测试，结构版本与事实都与真库同口径。
    param([string]$Path,[string]$Manifest)
    $script = Join-Path $contractRoot "make-history.py"
    [IO.File]::WriteAllText($script, @'
import json, sqlite3, sys
manifest, target = sys.argv[1], sys.argv[2]
events = json.load(open(manifest, encoding="utf-8"))["events"]
con = sqlite3.connect(target)
con.execute("PRAGMA user_version=4")
con.execute("CREATE TABLE usage_events(app TEXT, session_id TEXT, record_id TEXT, model_raw TEXT, "
            "project_key TEXT, session_initial_cwd TEXT, event_cwd TEXT, input_tokens TEXT, "
            "output_tokens TEXT, cache_write_tokens TEXT, cache_read_tokens TEXT)")
for e in events:
    con.execute("INSERT INTO usage_events VALUES(?,?,?,?,?,?,?,?,?,?,?)",
                (e["app"], e["session_id"], e["record_id"], e["model_raw"], e["project_key"],
                 e["session_initial_cwd"], e["event_cwd"], str(e["input_tokens"]),
                 str(e["output_tokens"]), str(e["cache_write_tokens"]), str(e["cache_read_tokens"])))
con.commit()
con.close()
print("ok")
'@, [Text.UTF8Encoding]::new($false))
    & python -B $script $Manifest $Path | Out-Null
    if ($LASTEXITCODE -ne 0) { throw "造历史库失败" }
}

$contractRoot = Join-Path ([System.IO.Path]::GetTempPath()) ("tokenscope-upgrade-contracts-" + [guid]::NewGuid())
New-Item -ItemType Directory -Path $contractRoot | Out-Null
# 真实实现先留底：后面替换外部动作时要能回到它们（避免递归替换自己）。
$script:RealPython = ${function:Invoke-UpgradePython}
$script:RealSetJump = ${function:Set-UpgradeJump}
$script:RealCaseResult = ${function:Save-UpgradeCaseResult}
$script:RealJumpResult = ${function:Save-JumpResult}
$script:RealConsentGate = ${function:Invoke-ConsentGateStage}
$script:RealGrantConsent = ${function:Grant-UpgradeConsent}
$script:RealUpgradeLifecycle = ${function:Invoke-UpgradeLifecycle}
try {
    Expect-Failure { Assert-HostedInstallRunner -Actions "false" -Environment "github-hosted" -TempRoot $contractRoot } "本机执行被拒绝"
    Expect-Failure { Assert-HostedInstallRunner -Actions "true" -Environment "self-hosted" -TempRoot $contractRoot } "持久自托管目录被拒绝"
    Expect-Failure { Assert-HostedInstallRunner -Actions "true" -Environment "github-hosted" -TempRoot "" } "缺少 Runner 临时目录被拒绝"
    Assert-HostedInstallRunner -Actions "true" -Environment "github-hosted" -TempRoot $contractRoot
    Check $true "一次性 Runner 前提通过"

    & {
        # 只模拟退出结果。使用现有的惰性脚本作为占位文件，不运行安装器。
        function Assert-HostedInstallRunner {}
        function Start-Process {
            param($FilePath,$ArgumentList,[switch]$Wait,[switch]$PassThru,$WindowStyle)
            $state.Calls++
            return [pscustomobject]@{ ExitCode=$state.Code }
        }
        $state = @{ Code=0; Calls=0 }
        $invoke = @{ Path=(Join-Path $PSScriptRoot 'installer_helpers.ps1'); EvidenceRoot=$contractRoot }
        $stages = @{
            2='unclassified'; 2101='target-initial'; 2102='target-final'; 2103='legacy-directory'
            2104='legacy-process-setup'; 2105='legacy-process-launch'; 2106='legacy-process-timeout'
            2107='legacy-process-running'; 2108='legacy-process-check'; 2109='startup-migration'
            2110='legacy-cleanup'; 2111='legacy-registration'; 2112='native-process-restarted'
            2113='native-process-timeout'; 2114='native-process-check'; 9999='unclassified'
        }
        foreach ($code in $stages.Keys) {
            $state.Code = $code
            $message = ''
            try { Invoke-SilentInstall @invoke } catch { $message = $_.Exception.Message }
            $report = Get-Content -LiteralPath (Join-Path $contractRoot 'install-failure.txt') -Encoding utf8
            $stage = $stages[$code]
            Check ($message.Contains($stage) -and $report -ccontains "exit_code=$code" -and
                $report -ccontains "stage=$stage" -and $report -cmatch '^elapsed_ms=[0-9]+$' -and
                $report -ccontains 'installer=installer_helpers.ps1') "失败回执保留退出码、阶段和耗时 $code"
        }
        Check ($state.Calls -eq $stages.Count) "安装失败不得自动重试"
        $state.Code = 2
        Check ((Invoke-SilentInstall @invoke -ExpectRejected) -eq 2) "预期防降级拒绝保留原退出码"
        $state.Code = 0
        Expect-Failure { Invoke-SilentInstall @invoke -ExpectRejected } "预期拒绝却返回成功必须失败"
        $previousTemp = $env:RUNNER_TEMP
        try {
            $env:RUNNER_TEMP = $contractRoot
            $target = Join-Path $contractRoot 'custom-dir\TokenScope'
            foreach ($code in 2101,2102) {
                $state.Code = $code
                Check ((Invoke-SilentInstall @invoke -InstallDirectory $target -ExpectRejected) -eq $code) "接受目录保护拒绝 $code"
            }
            $state.Code = 2106
            Expect-Failure { Invoke-SilentInstall @invoke -InstallDirectory $target -ExpectRejected } "进程检查超时不能冒充目录保护拒绝"
            Expect-Failure { Invoke-SilentInstall @invoke -ExpectRejected } "进程检查超时不能冒充防降级拒绝"
        } finally {
            $env:RUNNER_TEMP = $previousTemp
        }
    }

    & {
        # 原生表面指标按同列几何定位，不误认右侧其他数字或费用按钮。
        $nodes = @(
            [pscustomobject]@{ Name='请求数'; ControlType='ControlType.Text'; X=430; Y=322; Width=120; Height=16 },
            [pscustomobject]@{ Name='812'; ControlType='ControlType.Text'; X=75; Y=341; Width=90; Height=17 },
            [pscustomobject]@{ Name='2049'; ControlType='ControlType.Button'; X=430; Y=334; Width=50; Height=17 },
            [pscustomobject]@{ Name='1,200'; ControlType='ControlType.Text'; X=430; Y=342; Width=120; Height=17 }
        )
        Check ((Get-NativeSummaryCount -Nodes $nodes) -eq 1200) "托管正式包通过原生 UIA 的同列正文识别真实请求数"
        $nodes[3].Name = '—'
        Check ($null -eq (Get-NativeSummaryCount -Nodes $nodes)) "仅有占位符不能证明汇总查询已完成"
        $nodes += [pscustomobject]@{ Name='当前范围没有用量'; ControlType='ControlType.Text'; X=100; Y=500; Width=180; Height=18 }
        Check ((Get-NativeSummaryCount -Nodes $nodes) -eq 0) "同列占位符和已完成的空状态对应零请求"
        $nodes[0].Name = 'Requests'
        $nodes[4].Name = 'No usage in this range'
        Check ((Get-NativeSummaryCount -Nodes $nodes) -eq 0) "英文空状态也能识别"
        $nodes[3].X = 75
        Check ($null -eq (Get-NativeSummaryCount -Nodes $nodes)) "其他列占位符不得冒充请求数"
    }
    & {
        # 仅替换日志查询，不改变本机审计策略。XML 形态遵循 Security 4663。
        $baseTime = [DateTime]::UtcNow
        $fakeExe = [IO.Path]::GetFullPath((Join-Path $contractRoot 'installed/tokenscope.exe'))
        $fakePath = [IO.Path]::GetFullPath((Join-Path $contractRoot 'leveldb/CURRENT'))
        function Get-WinEvent {
            [CmdletBinding()] param([hashtable]$FilterHashtable)
            if ($FilterHashtable.Id -ne 4663 -or $FilterHashtable.LogName -ne 'Security') { throw '错误审计来源' }
            foreach ($readingPid in @('0x2a','0x31')) {
                $event = [pscustomobject]@{ TimeCreated=$baseTime; RecordId=95; Xml=@"
<Event>
<EventData>
<Data Name="ObjectType">File</Data><Data Name="ObjectName">$fakePath</Data>
<Data Name="ProcessId">$readingPid</Data><Data Name="ProcessName">$fakeExe</Data>
<Data Name="AccessMask">0x1</Data>
</EventData>
</Event>
"@ }
                $event | Add-Member ScriptMethod ToXml { $this.Xml } -PassThru
            }
        }
        $subject = [pscustomobject]@{ Pid=42; ExePath=$fakeExe }
        $devices = @{}
        $devices[[IO.Path]::GetPathRoot($fakeExe).TrimEnd('\')] = '\Device\HarddiskVolume1'
        $read = @{ Context=$subject; Start=$baseTime.AddSeconds(-1); End=$baseTime.AddSeconds(1)
            Objects=@($fakePath); DeviceMap=$devices }
        $events = @(Read-UpgradeAccessEvents @read)
        Check ($events.Count -eq 1 -and $events[0].path -eq $fakePath -and $events[0].mask -eq '0x1' -and
            $events[0].tick -eq $baseTime.Ticks -and $events[0].pid -eq 42) "审计适配器从原生 XML 稳定筛出同 PID 内容访问"
    }
    $probe = Join-Path $contractRoot "参数 probe.py"
    [IO.File]::WriteAllText($probe,@'
import json, sys
sys.stdout.reconfigure(encoding="utf-8")
print(json.dumps({"arguments":sys.argv[1:]},ensure_ascii=False))
sys.exit(37 if "--fail" in sys.argv else 0)
'@,[Text.UTF8Encoding]::new($false))
    $bound = Invoke-UpgradePython -Arguments @($probe,"中文 路径","--value","3")
    Check (($bound.arguments -join ",") -eq "中文 路径,--value,3") "实际 Python 调用保持参数数组与 UTF-8"
    $firstLaunchFacts = Join-Path $contractRoot "first-launch/no-old-logs/facts.json"
    Invoke-UpgradePython -Arguments @($probe,"首次启动") -EvidencePath $firstLaunchFacts | Out-Null
    Check ((Get-Content -LiteralPath $firstLaunchFacts -Raw -Encoding utf8 | ConvertFrom-Json).arguments[0] -eq "首次启动") "首次启动没有旧日志时也能保存事实证据"
    Expect-Failure { Invoke-UpgradePython -Arguments @($probe,"--fail") } "实际 Python 非零退出传递为失败"
    $failedPythonEvidence = Join-Path $contractRoot "failed-facts.json"
    Expect-Failure {
        Invoke-UpgradePython -Arguments @($probe,"--fail","具体字段差异") -EvidencePath $failedPythonEvidence
    } "事实差异保存后仍阻断验收"
    Check ((Test-Path -LiteralPath $failedPythonEvidence) -and
        (Get-Content -LiteralPath $failedPythonEvidence -Raw -Encoding utf8 | ConvertFrom-Json).arguments[-1] -eq "具体字段差异") "失败的 Python 原始 JSON 仍可取证"

    # 调用实际 Launch-AppOnce，仅替换启动动作；立即退出发生在上下文返回前。
    $instantEvidence = Join-Path $contractRoot "instant-exit"
    $instantLogs = Join-Path $contractRoot "instant-live-logs"
    New-Item -ItemType Directory -Path $instantEvidence,$instantLogs | Out-Null
    "本次启动失败日志" | Set-Content -LiteralPath (Join-Path $instantLogs "tokenscope.log") -Encoding utf8NoBOM
    function Assert-NoAliveTokenScope { }
    function Start-Process { param($FilePath,[switch]$PassThru)
        return [pscustomobject]@{ Id=84; HasExited=$true; ExitCode=23 } }
    Expect-Failure {
        Launch-AppOnce -ExePath "inert.exe" -Scenario "old" -RunId "old-1" `
            -EvidenceDir $instantEvidence -LiveLogsDir $instantLogs
    } "进程立即退出仍阻断验收"
    $instantResultPath = Join-Path $instantEvidence "result.json"
    Check ((Test-Path -LiteralPath $instantResultPath) -and
        (Get-Content -LiteralPath $instantResultPath -Raw -Encoding utf8 | ConvertFrom-Json).pid -eq 84) "上下文返回前失败也记录实际 PID"
    Check ((Test-Path -LiteralPath (Join-Path $instantEvidence "live-logs/tokenscope.log")) -and
        -not (Get-Content -LiteralPath $instantResultPath -Raw -Encoding utf8 | ConvertFrom-Json).pass) "启动即退出保留日志和失败结果"
    Remove-Item Function:Start-Process

    function Invoke-HostedRecycle {
        param([string]$Path,[string]$Parent)
        if ($Parent -ne $contractRoot) { throw "测试不允许清理约定目录之外" }
        python -B (Join-Path $PSScriptRoot "windows_recycle_target.py") $Path $Parent
        if ($LASTEXITCODE -ne 0) { throw "无法核实测试来源目录已进回收站" }
    }
    $source = Join-Path $contractRoot "tokenscope-upgrade-sources-deleted"
    New-Item -ItemType Directory -Path (Join-Path $source "claude") -Force | Out-Null
    "合成数据" | Set-Content (Join-Path $source "claude/session.jsonl") -Encoding utf8
    Remove-UpgradeFixtureSources -SourcesRoot $source -TempRoot $contractRoot -SourceState "deleted"
    Check (-not (Test-Path (Join-Path $source "claude/session.jsonl"))) "只删除合成来源"
    Check ((Test-Path (Join-Path $source "claude")) -and (Test-Path (Join-Path $source "codex"))) "删除日志后配置来源目录仍存在"
    Expect-Failure { Remove-UpgradeFixtureSources -SourcesRoot $contractRoot -TempRoot $contractRoot -SourceState "deleted" } "越出固定来源目录被拒绝"
    Expect-Failure { Reset-InstallData -DataDir $contractRoot -UserRoot $contractRoot } "越出 .tokenscope 数据目录被拒绝"

    # 登记表驱动的作业上下文：起点身份、夹具类型、期望清单与请求数都来自登记表。
    $repoRoot = Split-Path -Parent $PSScriptRoot
    $script:InstalledVersion = "0.1.0"
    function Get-UninstallEntry { return [pscustomobject]@{ InstallLocation=$contractRoot; DisplayVersion=$script:InstalledVersion } }
    $dataRoot = Join-Path $contractRoot "profile/.tokenscope"
    $tempRoot = Join-Path $contractRoot "runner-temp"
    New-Item -ItemType Directory -Path $dataRoot,$tempRoot -Force | Out-Null
    "price_auto_sync = false`n" | Set-Content -LiteralPath (Join-Path $dataRoot "settings.toml") -Encoding utf8NoBOM
    "[[model]]`nprefix = ""x""`n" | Set-Content -LiteralPath (Join-Path $dataRoot "pricing.toml") -Encoding utf8NoBOM
    $legacyCase = New-UpgradeCase -RepoRoot $repoRoot -InstallerPath (Join-Path $contractRoot "current-setup.exe") `
        -AppVersion "0.3.3" -ExpectedCommit ("a"*40) -SourceState "present" -Origin "0.1.0" `
        -EvidenceRoot (Join-Path $contractRoot "legacy-evidence") -Metadata ([pscustomobject]@{ executable_sha256=("b"*64) }) `
        -DataDir $dataRoot -TempRoot $tempRoot
    Check ($legacyCase.Profile -eq "legacy-cache") "0.1.0 起点使用旧缓存夹具类型"
    Check ($legacyCase.ExpectedRequests -eq 3) "期望请求数取自登记表缺省清单"
    Check ($legacyCase.ExpectedManifest -like "*upgrade-0.1.0*expected.json") "期望清单缺省指向 0.1.0 清单"
    $historyCase = New-UpgradeCase -RepoRoot $repoRoot -InstallerPath (Join-Path $contractRoot "current-setup.exe") `
        -AppVersion "0.3.3" -ExpectedCommit ("a"*40) -SourceState "deleted" -Origin "0.3.2" `
        -EvidenceRoot (Join-Path $contractRoot "history-evidence") -Metadata ([pscustomobject]@{ executable_sha256=("b"*64) }) `
        -DataDir $dataRoot -TempRoot $tempRoot
    Check ($historyCase.Profile -eq "history") "0.3.2 起点使用历史库夹具类型"
    Check ($historyCase.Baseline.commit -eq "19aae8b91eb61c0de2d0aaeea3016a4fef64e477") "登记提交与标签解引用一致"
    Expect-Failure { New-UpgradeCase -RepoRoot $repoRoot -InstallerPath "x" -AppVersion "0.3.3" `
        -ExpectedCommit ("a"*40) -SourceState "present" -Origin "9.9.9" `
        -EvidenceRoot $contractRoot -Metadata $null } "未登记的起点被拒绝"

    # 真实 Case 构造 + 真实旧事实核对：history 起点必须能从登记表拿到旧期望清单。
    Check ($historyCase.ExpectedOldManifest -eq $legacyCase.ExpectedOldManifest) "history 起点的旧期望清单来自登记表"
    Check ($historyCase.BackupsBefore.Count -eq 0) "作业上下文自带升级前备份清单"
    $historyData = Join-Path $contractRoot "history-case/.tokenscope"
    New-Item -ItemType Directory -Path $historyData -Force | Out-Null
    New-HistoryDb -Path (Join-Path $historyData "history.db") -Manifest $historyCase.ExpectedOldManifest
    $historyCase.DataDir = $historyData
    Check ((Get-HistorySchemaVersion -RepoRoot $repoRoot -Database (Join-Path $historyData "history.db")) -eq 4) "旧历史库结构版本读数"
    Check-OldUsage -Case $historyCase
    Check ((Get-Content -LiteralPath (Join-Path $historyCase.EvidenceRoot "old-facts.json") -Raw -Encoding utf8 |
        ConvertFrom-Json).ok) "真实 Case 与真实旧事实核对通过"

    # 备份规则按本跳实际的旧库状态判定，与起点夹具类型无关：0.1.0 起点的链路里
    # 也会出现历史库，Profile=legacy-cache 时同样必须核对（按 profile 判断会跳过）。
    $backupData = Join-Path $contractRoot "backup-case/.tokenscope"
    New-Item -ItemType Directory -Path $backupData -Force | Out-Null
    New-HistoryDb -Path (Join-Path $backupData "history.db") -Manifest $historyCase.ExpectedOldManifest
    "privacy_policy_accepted = true`nprice_auto_sync = false`nclose_action = ""quit""`n" |
        Set-Content -LiteralPath (Join-Path $backupData "settings.toml") -Encoding utf8NoBOM
    "[[model]]`nprefix = ""x""`n" | Set-Content -LiteralPath (Join-Path $backupData "pricing.toml") -Encoding utf8NoBOM
    "旧缓存字节" | Set-Content -LiteralPath (Join-Path $backupData "cache.db") -Encoding utf8NoBOM
    $guardCase = New-UpgradeCase -RepoRoot $repoRoot -InstallerPath (Join-Path $contractRoot "current-setup.exe") `
        -AppVersion "0.3.3" -ExpectedCommit ("a"*40) -SourceState "present" -Origin "0.1.0" `
        -EvidenceRoot (Join-Path $contractRoot "backup-guard") `
        -Metadata ([pscustomobject]@{ executable_sha256=("b"*64); persistent_format=([pscustomobject]@{ settings_format="1" }) }) `
        -DataDir $backupData -TempRoot $tempRoot
    New-Item -ItemType Directory -Path $guardCase.EvidenceRoot -Force | Out-Null
    Copy-Item -LiteralPath (Join-Path $backupData "settings.toml") -Destination (Join-Path $guardCase.EvidenceRoot "old-settings.toml")
    $guardCase.OldSettingsPath = Join-Path $guardCase.EvidenceRoot "old-settings.toml"
    $guardCase.CacheHash = (Get-FileHash -LiteralPath (Join-Path $backupData "cache.db") -Algorithm SHA256).Hash.ToLowerInvariant()
    $guardCase.PricingHash = (Get-FileHash -LiteralPath (Join-Path $backupData "pricing.toml") -Algorithm SHA256).Hash.ToLowerInvariant()
    $guardCase.OldHistorySchema = 4
    $guardCase.BackupsBefore = @()
    "非法备份" | Set-Content -LiteralPath (Join-Path $backupData "history.db.backup-v4") -Encoding utf8NoBOM
    Expect-Failure { Check-CurrentUsage -Case $guardCase } "legacy 起点的链路里也会核对历史备份"
    Remove-Item -LiteralPath (Join-Path $backupData "history.db.backup-v4")
    Check-CurrentUsage -Case $guardCase
    Check (Test-Path -LiteralPath (Join-Path $guardCase.EvidenceRoot "history-backup.json")) "备份判定写出证据"

    # I4 备份清单：结构升级不得覆盖已有备份，结构未变不得改动备份。
    $script:CurrentSchema = 4
    function Get-HistorySchemaVersion { param($RepoRoot,$Database) return $script:CurrentSchema }
    function Invoke-UpgradePython { param([string[]]$Arguments,[string]$EvidencePath="")
        $script:Trace.Add("python:"+$Arguments[0])
        return [pscustomobject]@{ ok=$true } }
    $backupCase = [pscustomobject]@{ RepoRoot=$repoRoot; DataDir=$dataRoot; EvidenceRoot=$contractRoot
        OldHistorySchema=4; ExpectedOldManifest=(Join-Path $repoRoot "scripts/fixtures/upgrade-0.1.0/expected.json")
        BackupsBefore=@() }
    $result = Assert-HistoryBackup -Case $backupCase -Expect "absent"
    Check ($result.applicable -and $result.expect -eq "absent") "结构未变时备份规则适用且要求不存在"
    "keep" | Set-Content -LiteralPath (Join-Path $dataRoot "history.db.backup-v3") -Encoding utf8NoBOM
    $backupCase.BackupsBefore = @(Get-HistoryBackups -DataDir $dataRoot)
    Check ((Assert-HistoryBackup -Case $backupCase -Expect "absent").expect -eq "absent") "结构未变时此前跳留下的备份允许保留"
    "new" | Set-Content -LiteralPath (Join-Path $dataRoot "history.db.backup-v4") -Encoding utf8NoBOM
    Expect-Failure { Assert-HistoryBackup -Case $backupCase -Expect "absent" } "结构未升级却新增备份被拒绝"
    $backupCase.BackupsBefore = @(Get-HistoryBackups -DataDir $dataRoot)
    $script:CurrentSchema = 5
    Expect-Failure { Assert-HistoryBackup -Case $backupCase } "结构升级不得覆盖这一跳之前已有的备份"
    Remove-Item -LiteralPath (Join-Path $dataRoot "history.db.backup-v4")
    $backupCase.BackupsBefore = @(Get-HistoryBackups -DataDir $dataRoot)
    "备份由这一跳留下" | Set-Content -LiteralPath (Join-Path $dataRoot "history.db.backup-v4") -Encoding utf8NoBOM
    $result = Assert-HistoryBackup -Case $backupCase
    Check ($result.expect -eq "created") "结构升级时自动要求备份"
    Check ($result.exists -and $backupCase.BackupName -eq "history.db.backup-v4") "结构升级的备份被登记为证据"
    Remove-Item -LiteralPath (Join-Path $dataRoot "history.db.backup-v4")
    Expect-Failure { Assert-HistoryBackup -Case $backupCase } "结构升级却没有备份被拒绝"
    $script:CurrentSchema = 4
    $backupCase.BackupsBefore = @(Get-HistoryBackups -DataDir $dataRoot)
    "tampered" | Set-Content -LiteralPath (Join-Path $dataRoot "history.db.backup-v3") -Encoding utf8NoBOM
    Expect-Failure { Assert-HistoryBackup -Case $backupCase } "结构未变不得改写此前跳留下的备份"
    Remove-Item -LiteralPath (Join-Path $dataRoot "history.db.backup-v3")
    $backupCase.BackupsBefore = @()
    $noHistory = [pscustomobject]@{ RepoRoot=$repoRoot; DataDir=$dataRoot; EvidenceRoot=$contractRoot
        OldHistorySchema=$null; ExpectedOldManifest="unused"; BackupsBefore=@() }
    Check (-not (Assert-HistoryBackup -Case $noHistory).applicable) "没有旧历史库时备份规则不适用"
    "非法备份" | Set-Content -LiteralPath (Join-Path $dataRoot "history.db.backup-v4") -Encoding utf8NoBOM
    Expect-Failure { Assert-HistoryBackup -Case $noHistory } "本跳之前没有历史库却出现备份被拒绝"
    Remove-Item -LiteralPath (Join-Path $dataRoot "history.db.backup-v4")

    # 快照函数（评审 2026-10-25 修复）：absent 哨兵必须稳定——"前后都不存在"
    # 不是变化；存在且变化必须检出。
    & {
        $snapRoot = Join-Path $contractRoot "snapshot"
        $missing = Join-Path $snapRoot "missing-dir"
        if (Test-Path $missing) { throw "测试合成路径意外已存在：$missing" }
        $a1 = @(Get-PathSnapshot $missing)
        $a2 = @(Get-PathSnapshot $missing)
        Check ((Compare-PathSnapshot -Before $a1 -After $a2).Count -eq 0) "前后都不存在不报变化"
        $present = Join-Path $snapRoot "present"
        New-Item -ItemType Directory -Path (Join-Path $present "sub") -Force | Out-Null
        $db = Join-Path $present "history.db"
        [IO.File]::WriteAllText($db, "seed", [Text.UTF8Encoding]::new($false))
        $b1 = @(Get-PathSnapshot $present)
        Check ((Compare-PathSnapshot -Before $b1 -After @(Get-PathSnapshot $present)).Count -eq 0) "未变化不报变化"
        Start-Sleep -Milliseconds 20
        [IO.File]::WriteAllText($db, "mutated", [Text.UTF8Encoding]::new($false))
        $diff = Compare-PathSnapshot -Before $b1 -After @(Get-PathSnapshot $present)
        Check ($diff.Count -eq 1 -and $diff[0] -like "*history.db|7|*") "内容变化按大小/时间检出：$($diff -join ';')"
        $absentDiff = Compare-PathSnapshot -Before $a1 -After $b1
        Check ($absentDiff.Count -gt 0) "从不存在到出现检为变化"
    }

    # 历史库快照范围（评审 2026-10-25 二轮）：必须覆盖主文件 + -wal + -shm
    # 三个文件——SQLite 的写入先进 WAL，只快照主文件会漏过同意前的写入。
    & {
        $histRoot = Join-Path $contractRoot "history-scope"
        New-Item -ItemType Directory -Path $histRoot -Force | Out-Null
        $encoding = [Text.UTF8Encoding]::new($false)
        [IO.File]::WriteAllText((Join-Path $histRoot 'history.db'), 'seed', $encoding)
        $before = @(Get-HistorySnapshot $histRoot)
        Check ($before.Count -eq 3 -and @($before | Where-Object { $_ -like 'absent|*' }).Count -eq 2) `
            "三文件快照：主文件在、wal/shm 以 absent 哨兵参与"
        Start-Sleep -Milliseconds 20
        # 注入 WAL 写入（评审探针的 wal-created 形态）
        [IO.File]::WriteAllText((Join-Path $histRoot 'history.db-wal'), 'written-before-consent', $encoding)
        $walDiff = Compare-PathSnapshot -Before $before -After @(Get-HistorySnapshot $histRoot)
        Check ($walDiff.Count -eq 1 -and $walDiff[0] -like '*history.db-wal|22|*') `
            "同意前新增 WAL 检为变化：$($walDiff -join ';')"
        # 注入 SHM 写入（shm-created 形态）
        $mid = @(Get-HistorySnapshot $histRoot)
        Start-Sleep -Milliseconds 20
        [IO.File]::WriteAllText((Join-Path $histRoot 'history.db-shm'), 'written-before-consent', $encoding)
        $shmDiff = Compare-PathSnapshot -Before $mid -After @(Get-HistorySnapshot $histRoot)
        Check ($shmDiff.Count -eq 1 -and $shmDiff[0] -like '*history.db-shm|22|*') `
            "同意前新增 SHM 检为变化：$($shmDiff -join ';')"
        # 三文件都不存在 → 前后快照差集为 0（absent 哨兵稳定）
        $empty = Join-Path $contractRoot "history-scope-empty"
        if (Test-Path $empty) { throw "测试合成路径意外已存在：$empty" }
        $e1 = @(Get-HistorySnapshot $empty)
        $e2 = @(Get-HistorySnapshot $empty)
        Check ((Compare-PathSnapshot -Before $e1 -After $e2).Count -eq 0) "三文件都不存在不报变化"
    }

    # 真实运行中升级编排，安装器、进程和窗口使用替身。
    & {
        function Assert-HostedInstallRunner {}
        function Assert-NoAliveTokenScope { if ($state.Alive) { throw '进程仍在运行' } }
        function Prepare-LaunchEvidence { return $contractRoot }
        function Get-UninstallEntry { return @{ InstallLocation=$contractRoot; DisplayVersion=$case.AppVersion } }
        function Test-InstalledExecutable { return 'new' }
        function Get-NativeExpectedRequests { return 3 }
        function Wait-NativeSummary {}
        function Launch-AppOnce {
            $state.Alive = $true
            $fake = [pscustomobject]@{ HasExited=$false; ExitCode=0; MainWindowHandle=[IntPtr]::Zero }
            $fake | Add-Member ScriptMethod CloseMainWindow { return $true }
            $fake | Add-Member ScriptMethod Refresh {}
            $fake | Add-Member ScriptMethod WaitForExit { param($timeout) return $this.HasExited }
            $state.Process = $fake
            return @{ Process=$fake; Pid=42 }
        }
        function Get-InstalledNativeNodes { return @{ Name='记住本次选择' } }
        function Save-ScenarioResult { param($Context,$Pass,$Stage,$Detail) $state.Pass=$Pass }
        function Stop-ScenarioProcess {}
        function Invoke-SilentInstall {
            $state.Live = $state.Alive
            $state.Text = [IO.File]::ReadAllText($settings)
            if ($fault -ne 'alive') {
                $state.Alive = $false
                $state.Process.HasExited = $true
            }
            if ($fault -eq 'nonzero') { $state.Process.ExitCode = 3 }
            if ($fault -eq 'changed') { [IO.File]::AppendAllText($settings,'# changed') }
        }
        $dir = Join-Path $contractRoot 'running-upgrade'
        New-Item -ItemType Directory -Path $dir | Out-Null
        $settings = Join-Path $dir 'settings.toml'
        foreach ($source in @('present','deleted')) {
            foreach ($fault in @('none','alive','nonzero','changed')) {
                $state = @{ Alive=$false; Live=$false; Pass=$false }
                $prefix = "privacy_policy_accepted = true`nprivacy_policy_revision = 10`nuser_agreement_accepted = true`nuser_agreement_revision = 10`n"
                $suffix = "`n`n[sources.claude]`nenabled = true`n"
                [IO.File]::WriteAllText($settings, $prefix + 'close_action = "quit"' + $suffix)
                $case = [pscustomobject]@{ DataDir=$dir; EvidenceRoot=$contractRoot; SourceState=$source
                    AppVersion='0.15.2'; Origin='0.15.1'; SettingsHash=(Get-LiteralSha256 $settings)
                    InstalledExeHash='old'; OldExeHash='old' }
                $invoke = { Install-UpgradePackage -Case $case -Origin $case.AppVersion -InstallerPath 'not-run.exe' }
                if ($fault -eq 'none') {
                    & $invoke | Out-Null
                    $action = if ($source -eq 'present') { 'ask' } else { 'minimize' }
                    $expectedText = if ($source -eq 'present') { $prefix + $suffix } else { $prefix + 'close_action = "minimize"' + $suffix }
                    Check ($state.Pass -and $state.Live -and $state.Text -ceq $expectedText -and
                        (Get-LiteralSha256 $settings) -ceq $case.SettingsHash) "运行中升级 $action 保留关窗设置"
                } else {
                    Expect-Failure $invoke "运行中升级拒绝 $source / $fault"
                    Check ($state.Live -and -not $state.Pass) "失败发生在旧进程运行期间 $source / $fault"
                }
            }
        }
    }

    # 真实生命周期路由，不启动安装器或窗口。old 的 3 条事实在删除来源之前生成。
    & {
        function Invoke-UpgradePython { param([string[]]$Arguments,[string]$EvidencePath="")
            & $script:RealPython -Arguments $Arguments -EvidencePath $EvidencePath
        }
        function Prepare-LaunchEvidence { param($DataDir,$EvidenceRoot,$Scenario,$RunId) return $EvidenceRoot }
        function Launch-AppOnce { param($ExePath,$Scenario,$RunId,$EvidenceDir,$LiveLogsDir)
            return [pscustomobject]@{ Stage='launched'; EvidenceDir=$EvidenceDir } }
        function Wait-NativeSummary { param($Context,$ExpectedRequests) $script:Trace.Add("native:$ExpectedRequests") }
        function Wait-CurrentSummary { param($Context,$ExpectedRequests,$TimeoutSeconds) $script:Trace.Add("legacy:$ExpectedRequests") }
        function Observe-ProcessAlive { param($Context,$DurationSeconds,$PollMilliseconds) $script:Trace.Add('observe') }
        function Close-AppGracefully { param($Context,$TimeoutSeconds) $script:Trace.Add("close:$TimeoutSeconds") }
        function Save-ScenarioResult { param($Context,$Pass,$Stage,$Detail) $script:Trace.Add("result:${Pass}:${Stage}") }
        foreach ($state in @('present','deleted')) {
            foreach ($origin in @('0.11.0','0.12.0')) {
                $case = New-UpgradeCase -RepoRoot $repoRoot -InstallerPath 'not-run.exe' -AppVersion '0.12.1' `
                    -ExpectedCommit ('a'*40) -SourceState $state -Origin $origin -EvidenceRoot $contractRoot `
                    -DataDir $dataRoot -TempRoot $tempRoot
                Set-UpgradeJump -Case $case -Version $origin | Out-Null
                Check-GoUpgrade ($case.ExpectedRequests -eq 3) "$origin / $state：升级后的清单仍为 3 条"
                if ($origin -eq '0.12.0') { $case.ExpectedRequests = 99 }
                $script:Trace.Clear()
                Invoke-UpgradeLifecycle -Case $case -Phase 'old' -Verify { $script:Trace.Add('verify') }
                $summary = if ($origin -eq '0.12.0') { 'native' } else { 'legacy' }
                $trace = $script:Trace -join ','
                Check-GoUpgrade ($trace -ceq "${summary}:3,verify,observe,close:30,verify,result:True:closed") `
                    "$origin / $state：旧阶段按运行时读取汇总并保持关闭前后核对（$trace）"
            }
        }
    }

    # 本轮 Go 包被已校验的旧 Go 包反装时，必须拒绝且不修改文件/注册，再按当前版本卸载。
    & {
        function Assert-HostedInstallRunner {}
        function Assert-NoAliveTokenScope {}
        function Get-UninstallEntry { [pscustomobject]@{ InstallLocation=$contractRoot; DisplayVersion='0.12.1' } }
        function Assert-NativeUninstallRegistration { param($AppVersion,$Entry) $script:Trace.Add("registration:$AppVersion") }
        function Get-LiteralSha256 { param($Path) return $hash }
        function Get-InstallerGuardSnapshot { param($InstallDirectory)
            return @{ installed_executable_sha256=('b'*64); files_sha256='files'; registry_sha256='keys' } }
        function Invoke-SilentInstall { param($Path,$EvidenceRoot,[switch]$ExpectRejected)
            $script:Trace.Add("reverse:${Path}:$($ExpectRejected.IsPresent)")
            return $exitCode
        }
        function Get-InstalledGateSnapshot { param($Paths) return 'unchanged' }
        function Invoke-OwnedNativeUninstall { param($AppVersion) $script:Trace.Add("uninstall:$AppVersion") }
        $case = [pscustomobject]@{ Origin='0.12.0'; AppVersion='0.12.1'; OldCustomDir=$null
            OldInstallerPath='old-go-setup.exe'; OldInstallerHash=('c'*64); EvidenceRoot=$contractRoot
            ExpectedCommit=('a'*40); DataDir=$dataRoot
            Metadata=[pscustomobject]@{ executable_sha256=('b'*64); installer_sha256=('f'*64) } }
        foreach ($mode in @('verified','unexpected-code','changed-old-hash')) {
            $exitCode = if ($mode -eq 'unexpected-code') { 1 } else { 2 }
            $hash = if ($mode -eq 'changed-old-hash') { 'd'*64 } else { 'c'*64 }
            $script:Trace.Clear()
            $errorText = $null
            try { Complete-OldCustomDirEvidence -Case $case } catch { $errorText = $_.Exception.Message }
            if ($mode -eq 'verified') {
                Check-GoUpgrade ($null -eq $errorText -and $script:Trace.Contains('reverse:old-go-setup.exe:True') -and
                    $script:Trace.Contains('uninstall:0.12.1')) "Go 反装：实际旧包用静默防降级契约，再核对当前包卸载"
            } elseif ($mode -eq 'unexpected-code') {
                Check-GoUpgrade ($errorText -match '2' -and -not $script:Trace.Contains('uninstall:0.12.1')) `
                    "Go 反装：非 2 退出码不能放行卸载"
            } else {
                Check-GoUpgrade ($errorText -match 'SHA' -and -not $script:Trace.Contains('reverse:old-go-setup.exe:True')) `
                    "Go 反装：旧包 SHA 改变时不执行安装器"
            }
        }
    }

    # 编排顺序：真实 Invoke-UpgradeScenario/Invoke-UpgradeChain，只替换外部动作。
    function Invoke-UpgradePython { param([string[]]$Arguments,[string]$EvidencePath="")
        if ($Arguments -contains "download-baseline") {
            $script:Trace.Add("download:"+$Arguments[$Arguments.IndexOf("--origin")+1])
            return [pscustomobject]@{ installer=(Join-Path $contractRoot "old-setup.exe"); installer_sha256=("c"*64) }
        }
        return (& $script:RealPython -Arguments $Arguments -EvidencePath $EvidencePath) }
    function Set-UpgradeJump { param($Case,[string]$Version)
        $script:Trace.Add("jump:"+$Version)
        return (& $script:RealSetJump -Case $Case -Version $Version) }
    function Install-UpgradeBaseline { param($Case) $script:Trace.Add("install-baseline")
        if ($script:FailAt -eq "install-baseline") { throw "injected install-baseline" } }
    function Prepare-OldUsage { param($Case) $script:Trace.Add("prepare-old") }
    function Prepare-LegacyUpgradePreferences { param($Case,$PreviousVersion) }
    function Assert-CurrentInstallerIdentity { param($Path,$AppVersion,$ExpectedCommit,$Metadata)
        $script:Trace.Add("installer-identity") }
    function Invoke-UpgradeLifecycle { param($Case,$Phase,$Verify,[switch]$ExpectNativeGate)
        if ($ExpectNativeGate) { $script:Trace.Add("uia:"+$Phase) }
        $script:Trace.Add("lifecycle:"+$Phase)
        if ($script:FailAt -eq ("lifecycle:"+$Phase)) { throw "injected lifecycle $Phase" }
        # 与真实实现一致：核对回调会被调用（这样"链路里到底有没有进核对路径"
        # 能在契约里看出来，而不是靠实现自证）。
        if ($null -ne $Verify) { & $Verify $Case $null | Out-Null } }
    function Check-OldUsage { param($Case,$Context=$null) $script:Trace.Add("old-facts:"+$Case.JumpOrigin) }
    function Check-CurrentUsage { param($Case,$Context=$null)
        $script:Trace.Add("check-current:"+$Case.JumpOrigin+":"+$Case.OldHistorySchema+":"+
            $Case.JumpSettingsFormat+"->"+$Case.JumpTargetSettingsFormat) }
    function Save-OldUpgradeState { param($Case) $script:Trace.Add("save-old") }
    function Install-UpgradeCurrent { param($Case) $script:Trace.Add("install-current") }
    function Assert-PreservedBeforeLaunch { param($Case) $script:Trace.Add("preserved") }
    function Assert-InstalledUpgrade { param($Case) $script:Trace.Add("installed") }
    function Grant-UpgradeConsent { param($Case) $script:Trace.Add("consent") }
    function Invoke-ConsentGateStage { param($Case,[string]$Phase) $script:Trace.Add("consent-gate:" + $Phase) }
    function Install-UpgradePackage { param($Case,$Origin,$InstallerPath) $script:Trace.Add("install:"+$Origin)
        if ($script:FailAt -eq ("install:"+$Origin)) { throw "injected install $Origin" } }
    function Save-UpgradeCaseResult { param($Case,$Pass,$Detail)
        $script:Trace.Add("case:$Pass")
        & $script:RealCaseResult -Case $Case -Pass $Pass -Detail $Detail }
    function Save-UpgradeFailureData { param($Case) $script:Trace.Add("failure-data") }
    function Save-JumpResult { param($Case,$Phase,$Pass,$Detail="")
        $script:Trace.Add("jump:${Phase}:${Pass}")
        & $script:RealJumpResult -Case $Case -Phase $Phase -Pass $Pass -Detail $Detail }
    function Remove-UpgradeSources { param($Case) $script:Trace.Add("delete-source") }
    function Assert-NoAliveTokenScope { }
    function Test-InstalledExecutable { param($Case) return ("d"*64) }

    foreach ($state in @("present","deleted")) {
        $case = New-UpgradeCase -RepoRoot $repoRoot -InstallerPath (Join-Path $contractRoot "current-setup.exe") `
            -AppVersion "0.3.3" -ExpectedCommit ("a"*40) -SourceState $state -Origin "0.1.0" `
            -EvidenceRoot (Join-Path $contractRoot ("scenario-"+$state)) `
            -Metadata ([pscustomobject]@{ executable_sha256=("b"*64); persistent_format=([pscustomobject]@{ settings_format="1" }) }) `
            -DataDir $dataRoot -TempRoot $tempRoot
        $script:Trace.Clear(); $script:FailAt = ""
        Invoke-UpgradeScenario -Case $case
        $expected = "jump:0.1.0,install-baseline,prepare-old,lifecycle:old,old-facts:0.1.0,save-old,"
        if ($state -eq "deleted") { $expected += "delete-source," }
        # 目标格式 1 < 3：既不观察重签，也不预写当前同意。
        $expected += "install-current,preserved,jump:0.3.3,lifecycle:current,"
        $expected += "check-current:0.3.3::1->1,lifecycle:restart,check-current:0.3.3::1->1,jump:current:True,case:True"
        Check (($script:Trace -join ",") -eq $expected) "$state：旧版先产数据，再直接覆盖升级并重启复核"
    }
    # WB05：目标格式 3（认识隐私修订号的版本）必须先经同意闸门观察段，
    # 再授权——顺序为 jump 切换 → gate → consent。
    & {
        $case = New-UpgradeCase -RepoRoot $repoRoot -InstallerPath (Join-Path $contractRoot "current-setup.exe") `
            -AppVersion "0.3.3" -ExpectedCommit ("a"*40) -SourceState "present" -Origin "0.1.0" `
            -EvidenceRoot (Join-Path $contractRoot "scenario-gate") `
            -Metadata ([pscustomobject]@{ executable_sha256=("b"*64); persistent_format=([pscustomobject]@{ settings_format="3" }) }) `
            -DataDir $dataRoot -TempRoot $tempRoot
        $script:Trace.Clear(); $script:FailAt = ""
        Invoke-UpgradeScenario -Case $case
        $expected = "jump:0.1.0,install-baseline,prepare-old,lifecycle:old,old-facts:0.1.0,save-old,"
        $expected += "install-current,preserved,jump:0.3.3,uia:current,lifecycle:current,"
        $expected += "check-current:0.3.3::1->3,lifecycle:restart,check-current:0.3.3::1->3,jump:current:True,case:True"
        Check (($script:Trace -join ",") -eq $expected) "格式3：先闸门观察再授权（gate 在 consent 前）"
    }
    # 0.6.0→0.6.1：0.6.0 的隐私修订为 2，当前共同同意修订为 3——旧同意
    # 对新版已失效（用户决定：协议更新后所有用户必须重新明确同意），
    # 因此闸门观察段必须适用、授权在观察之后。历史基线登记保持 2 不变
    # （不修改已发布版本的历史修订号来掩盖重新确认需求）。
    & {
        $case = New-UpgradeCase -RepoRoot $repoRoot -InstallerPath (Join-Path $contractRoot "current-setup.exe") `
            -AppVersion "0.6.1" -ExpectedCommit ("a"*40) -SourceState "present" -Origin "0.6.0" `
            -EvidenceRoot (Join-Path $contractRoot "scenario-stale-baseline") `
            -Metadata ([pscustomobject]@{ executable_sha256=("b"*64); persistent_format=([pscustomobject]@{ settings_format="3" }) }) `
            -DataDir $dataRoot -TempRoot $tempRoot
        $script:Trace.Clear(); $script:FailAt = ""
        Invoke-UpgradeScenario -Case $case
        $expected = "jump:0.6.0,install-baseline,prepare-old,lifecycle:old,old-facts:0.6.0,save-old,"
        $expected += "install-current,preserved,jump:0.6.1,uia:current,lifecycle:current,"
        $expected += "check-current:0.6.1::3->3,lifecycle:restart,check-current:0.6.1::3->3,jump:current:True,case:True"
        Check (($script:Trace -join ",") -eq $expected) "0.6.0（revision 2）→ 0.6.1（revision 3）：旧同意失效，先闸门观察再授权"
    }
    $currentRevision = Get-ConsentRevision -RepoRoot $repoRoot
    # 2026-10-28 复核：块注释里的假常量不能被当成真实声明。提取复用
    # upgrade_baselines.py 的 strip_rust_comments_and_strings，不在
    # PowerShell 里重写一份行首正则。
    & {
        $fakeRoot = Join-Path $contractRoot "consent-revision-source"
        $sourceDir = Join-Path $fakeRoot "internal/core/settings"
        New-Item -ItemType Directory -Path $sourceDir -Force | Out-Null
        [IO.File]::WriteAllText((Join-Path $sourceDir "settings.go"),
            "package settings`n/*`nconst PrivacyPolicyRevision uint8 = 1`n*/`n" +
            "const PrivacyPolicyRevision uint8 = $currentRevision`n",
            [Text.UTF8Encoding]::new($false))
        Check ((Get-ConsentRevision -RepoRoot $fakeRoot) -eq $currentRevision) `
            "块注释中的假常量不影响真实修订提取（复用 Python 剥离器）"
    }
    # 2026-10-28 复核：门禁适用性必须按**目标版本自身语义**与**实际落盘
    # 记录**判断——不能只看当前源码修订号，也不能把「隐私修订已到当前」
    # 当成协议同意也已存在。以下用真实 settings.toml 受控构造。
    & {
        $gateRoot = Join-Path $contractRoot "consent-applicability"
        New-Item -ItemType Directory -Path $gateRoot -Force | Out-Null
        $settings = Join-Path $gateRoot "settings.toml"
        $encoding = [Text.UTF8Encoding]::new($false)
        $entries = @([pscustomobject]@{ version="0.6.0"; privacy_revision=2 })
        function New-GateCase([string]$Origin) {
            [pscustomobject]@{ RepoRoot=$repoRoot; DataDir=$gateRoot; JumpOrigin=$Origin
                AppVersion="0.6.1"; JumpTargetSettingsFormat=3; Entries=$entries }
        }
        $mixed = "privacy_policy_accepted = true`nprivacy_policy_revision = 2`n" +
            "user_agreement_accepted = true`nuser_agreement_revision = $currentRevision`n"
        [IO.File]::WriteAllText($settings, $mixed, $encoding)
        Check (Test-ConsentGateApplies -Case (New-GateCase "0.6.1")) `
            "缺少本版隐私同意：本版协议同意不能代替它"
        $mixed = "privacy_policy_accepted = true`nprivacy_policy_revision = $currentRevision`n" +
            "user_agreement_accepted = true`nuser_agreement_revision = 3`n"
        [IO.File]::WriteAllText($settings, $mixed, $encoding)
        Check (Test-ConsentGateApplies -Case (New-GateCase "0.6.1")) `
            "缺少本版协议同意：本版隐私同意不能代替它"
        foreach ($oldRevision in 1..($currentRevision - 1)) {
            $previous = "privacy_policy_accepted = true`nprivacy_policy_revision = $oldRevision`n"
            if ($oldRevision -ge 3) {
                $previous += "user_agreement_accepted = true`nuser_agreement_revision = $oldRevision`n"
            }
            [IO.File]::WriteAllText($settings, $previous, $encoding)
            Check (Test-ConsentGateApplies -Case (New-GateCase "0.6.1")) `
                "旧同意修订 $oldRevision 进入本版时仍须观察零业务门禁"
        }
        [IO.File]::WriteAllText($settings,
            "privacy_policy_accepted = true`nprivacy_policy_revision = 3`n", $encoding)
        Check (Test-ConsentGateApplies -Case (New-GateCase "0.6.1")) `
            "无协议记录：门禁观察必须适用"
        [IO.File]::WriteAllText($settings,
            "privacy_policy_accepted = true`nprivacy_policy_revision = $currentRevision`nuser_agreement_accepted = true`nuser_agreement_revision = $currentRevision`n",
            $encoding)
        Check (-not (Test-ConsentGateApplies -Case (New-GateCase "0.6.1"))) `
            "当前版本四项精确匹配：门禁不适用"
        $futureRevision = $currentRevision + 1
        [IO.File]::WriteAllText($settings,
            "privacy_policy_accepted = true`nprivacy_policy_revision = $futureRevision`nuser_agreement_accepted = true`nuser_agreement_revision = $futureRevision`n",
            $encoding)
        Check (Test-ConsentGateApplies -Case (New-GateCase "0.6.1")) `
            "当前版本未来修订（程序降级）：门禁观察必须适用"
        [IO.File]::WriteAllText($settings,
            "privacy_policy_accepted = true`nprivacy_policy_revision = 2`n", $encoding)
        Check (-not (Test-ConsentGateApplies -Case (New-GateCase "0.6.0"))) `
            "0.6.0 中间跳按它自己的修订 2 判断：已同意，不按当前源码修订误开观察"
        [IO.File]::WriteAllText($settings,
            "privacy_policy_accepted = true`n", $encoding)
        Check (Test-ConsentGateApplies -Case (New-GateCase "0.6.0")) `
            "0.6.0 中间跳遇到布尔旧同意：门禁观察适用"
        [IO.File]::WriteAllText($settings,
            "privacy_policy_accepted = true`nprivacy_policy_revision = 3`n", $encoding)
        Check (-not (Test-ConsentGateApplies -Case (New-GateCase "0.6.0"))) `
            "0.6.0 接受不低于自身修订的隐私记录（其真实语义）"
        Check (-not (Test-ConsentGateApplies -Case ([pscustomobject]@{ JumpTargetSettingsFormat=2 }))) `
            "目标格式 < 3：无修订号闸门"
    }
    # 2026-10-29 复核：目标版本能力来自登记表，不能按「是否当前版本」推断。
    # 0.6.1 发布后作为历史目标时仍要求隐私与协议四项；0.6.0 仍是隐私-only。
    & {
        $capRoot = Join-Path $contractRoot "target-capability"
        New-Item -ItemType Directory -Path $capRoot -Force | Out-Null
        $settings = Join-Path $capRoot "settings.toml"
        $encoding = [Text.UTF8Encoding]::new($false)
        $entries = @(
            [pscustomobject]@{ version="0.6.0"; privacy_revision=2 }
            [pscustomobject]@{ version="0.6.1"; privacy_revision=3; agreement_revision=3 }
        )
        function New-CapCase([string]$Origin,[string]$Target) {
            [pscustomobject]@{ RepoRoot=$repoRoot; DataDir=$capRoot; JumpOrigin=$Origin
                AppVersion=$Target; JumpTargetSettingsFormat=3; Entries=$entries }
        }
        [IO.File]::WriteAllText($settings,
            "privacy_policy_accepted = true`nprivacy_policy_revision = 3`n", $encoding)
        Check (Test-ConsentGateApplies -Case (New-CapCase "0.6.1" "0.6.2")) `
            "0.6.1 历史目标缺协议记录：门禁必须关闭"
        Check (-not (Test-ConsentGateApplies -Case (New-CapCase "0.6.0" "0.6.2"))) `
            "0.6.0 历史目标隐私 rev2：仍按它自己的隐私-only 语义放行"
        & $script:RealGrantConsent -Case (New-CapCase "0.6.1" "0.6.2")
        $after061 = Invoke-UpgradePython -Arguments @((Join-Path $repoRoot "scripts/upgrade_fixture.py"),
            "consent-state","--data-dir",$capRoot)
        Check ($after061.privacy_policy_revision -eq 3 -and $after061.user_agreement_accepted -eq $true -and
            $after061.user_agreement_revision -eq 3) `
            "0.6.1 历史目标授权写入四项修订 3"
        & {
            function Get-ConsentRevision { param([string]$RepoRoot) return 3 }
            Check (-not (Test-ConsentGateApplies -Case (New-CapCase "0.6.2" "0.6.2"))) `
                "已同意 0.6.1 到共同同意修订未变的后续版本：无需重复询问"
        }
        Check (Test-ConsentGateApplies -Case (New-CapCase "0.6.2" "0.6.2")) `
            "后续共同同意修订变化（当前修订 $currentRevision）：必须重新询问"
    }
    # 授权装配：仅历史中间跳可调用预置助手；正式包必须走实际 UIA。
    & {
        $script:GrantCalls = @()
        function Invoke-UpgradePython { param([string[]]$Arguments,[string]$EvidencePath="")
            if ($Arguments -contains "privacy-revision") {
                return [pscustomobject]@{ privacy_revision=$currentRevision } }
            if ($Arguments -contains "ensure-consent") {
                $script:GrantCalls += ,@($Arguments)
                return [pscustomobject]@{ ok=$true } }
            throw "未预期的 Python 调用：$($Arguments -join ' ')" }
        $historyCase = [pscustomobject]@{ RepoRoot=$repoRoot; DataDir="unused"
            JumpOrigin="0.6.0"; AppVersion="0.6.1"; JumpTargetSettingsFormat=3
            Entries=@([pscustomobject]@{ version="0.6.0"; privacy_revision=2 }) }
        & $script:RealGrantConsent -Case $historyCase
        $historyArgs = $script:GrantCalls[-1]
        Check (($historyArgs -join " ") -match "--revision 2( |$)") `
            "0.6.0 中间跳授权使用该版本自己的修订 2：$($historyArgs -join ' ')"
        Check ($historyArgs -notcontains "--agreement") "0.6.0 中间跳不替旧版写协议同意"
        $currentCase = [pscustomobject]@{ RepoRoot=$repoRoot; DataDir="unused"
            JumpOrigin="0.6.1"; AppVersion="0.6.1"; JumpTargetSettingsFormat=3; Entries=@() }
        Expect-Failure { & $script:RealGrantConsent -Case $currentCase } "禁止脚本重写正式包的同意"
        Check ($script:GrantCalls.Count -eq 1) "阻断发生在调用 Python 修改设置之前"
    }
    # 真实 0.6.0 中间跳夹具：0.6.0 只写隐私修订 2、没有协议记录；当前版本
    # 重新同意写四项当前修订；重启前再次读取状态，门禁不再适用。
    & {
        $data = Join-Path $contractRoot "middle-0.6.0/.tokenscope"
        $sources = Join-Path $contractRoot "middle-0.6.0/sources"
        Invoke-UpgradePython -Arguments @((Join-Path $repoRoot "scripts/upgrade_fixture.py"),
            "prepare","--data-dir",$data,"--source-dir",$sources,
            "--profile","history","--consent-revision","2") | Out-Null
        $history = [pscustomobject]@{ RepoRoot=$repoRoot; DataDir=$data
            JumpOrigin="0.6.0"; AppVersion="0.6.1"; JumpTargetSettingsFormat=3
            Entries=@([pscustomobject]@{ version="0.6.0"; privacy_revision=2 }) }
        & $script:RealGrantConsent -Case $history
        $middle = Invoke-UpgradePython -Arguments @((Join-Path $repoRoot "scripts/upgrade_fixture.py"),
            "consent-state","--data-dir",$data)
        Check ($middle.state -eq "present" -and $middle.privacy_policy_accepted -eq $true -and
            $middle.privacy_policy_revision -eq 2 -and $null -eq $middle.user_agreement_accepted -and
            $null -eq $middle.user_agreement_revision) `
            "0.6.0 中间跳实际落盘：隐私修订 2、无协议记录"
        $current = [pscustomobject]@{ RepoRoot=$repoRoot; DataDir=$data
            JumpOrigin="0.6.1"; AppVersion="0.6.1"; JumpTargetSettingsFormat=3; Entries=@() }
        Check (Test-ConsentGateApplies -Case $current) `
            "0.6.0 记录（修订 2、无协议）进入当前版本前门禁必须关闭"
        $before = (Get-FileHash -LiteralPath (Join-Path $data 'settings.toml')).Hash
        Expect-Failure { & $script:RealGrantConsent -Case $current } "正式包中间跳仍禁止预写修订"
        Check ((Get-FileHash -LiteralPath (Join-Path $data 'settings.toml')).Hash -eq $before) "拒绝模拟授权后旧字段原字节保留"
        # 这里仅播种和检查重启时的既有状态，真实点击由 hosted 正式包脚本完成。
        [IO.File]::WriteAllText((Join-Path $data 'settings.toml'),
            "privacy_policy_accepted = true`nprivacy_policy_revision = $currentRevision`nuser_agreement_accepted = true`nuser_agreement_revision = $currentRevision`n",
            [Text.UTF8Encoding]::new($false))
        Check (-not (Test-ConsentGateApplies -Case $current)) `
            "重启前再次判断：当前版本记录完整，门禁不适用（不会反复询问）"
        Check (-not (Test-ConsentGateApplies -Case $current)) `
            "同一记录连续判断稳定（重启路径不再触发同意）"
    }

    # PR52 复盘（probe_stale_consent_gate.py）：观察函数把「字段存在」当
    # 「程序新写入」——启动前已有失效修订号（accepted=true、revision=1）
    # 且文件完全未变也被误判绕过。这里测真实 Invoke-ConsentGateStage 的
    # 完整判断路径：外部动作（注册表/进程/等待/证据落盘）全部惰性桩化，
    # 文件快照与比对用真实实现；观察期内的「程序写入」由等待桩注入。
    & {
        $gateRoot = Join-Path $contractRoot "gate-path"
        if (Test-Path $gateRoot) { throw "测试合成路径意外已存在：$gateRoot" }
        New-Item -ItemType Directory -Path (Join-Path $gateRoot "logs") -Force | Out-Null
        $settingsPath = Join-Path $gateRoot "settings.toml"
        $staleConsent = "privacy_policy_accepted = true`nprivacy_policy_revision = 1`nprice_auto_sync = false`n"
        [IO.File]::WriteAllText($settingsPath, $staleConsent, [Text.UTF8Encoding]::new($false))
        $mutate = $null
        function Get-UninstallEntry { [pscustomobject]@{ InstallLocation = $gateRoot } }
        function Launch-AppOnce { param($ExePath,$Scenario,$RunId,$EvidenceDir,$LiveLogsDir)
            [pscustomobject]@{ Process=[pscustomobject]@{ HasExited=$false; ExitCode=0 }
                EvidenceDir=$EvidenceDir; LiveLogsDir=$LiveLogsDir; Pid=4242 } }
        function Start-Sleep { if ($null -ne $mutate) { & $mutate } }
        function Stop-ScenarioProcess { }
        function Copy-LiveLogsToEvidence { }
        function Save-ScenarioResult { }
        function Invoke-UpgradeGateCase([string]$BaseText, [scriptblock]$Mutation, [string]$Label) {
            [IO.File]::WriteAllText($settingsPath, $BaseText, [Text.UTF8Encoding]::new($false))
            if (Test-Path (Join-Path $gateRoot "logs/new-before-consent.log")) {
                Remove-Item -Force (Join-Path $gateRoot "logs/new-before-consent.log") }
            if (Test-Path (Join-Path $gateRoot "history.db")) {
                Remove-Item -Force (Join-Path $gateRoot "history.db") }
            $mutate = $Mutation
            $case = [pscustomobject]@{ DataDir=$gateRoot
                EvidenceRoot=(Join-Path $gateRoot "evidence")
                JumpTargetSettingsFormat=3 }
            $errorText = $null
            try { & $script:RealConsentGate -Case $case -Phase "review" } catch { $errorText = $_.Exception.Message }
            return $errorText
        }
        # 已有失效修订号 + 文件完全未变 → 必须通过（红：现实现误判新写入）。
        $noChange = Invoke-UpgradeGateCase $staleConsent $null "stale-unchanged"
        Check ($null -eq $noChange) "闸门观察：已有失效修订号且文件未变 → 通过（不误判新写入）"
        # 观察期内程序新增修订号（布尔同意 → 出现修订号）→ 必须失败。
        $added = Invoke-UpgradeGateCase "privacy_policy_accepted = true`nprice_auto_sync = false`n" {
            [IO.File]::WriteAllText($settingsPath,
                "privacy_policy_accepted = true`nprivacy_policy_revision = 2`nprice_auto_sync = false`n",
                [Text.UTF8Encoding]::new($false)) } "revision-added"
        Check ($null -ne $added -and $added -like "*privacy_policy_revision*") "观察期新增修订号被拒：$added"
        # 观察期内程序把修订号 1 改写为 2 → 必须失败。
        $rewritten = Invoke-UpgradeGateCase $staleConsent { [IO.File]::WriteAllText($settingsPath,
            "privacy_policy_accepted = true`nprivacy_policy_revision = 2`nprice_auto_sync = false`n",
            [Text.UTF8Encoding]::new($false)) } "revision-rewritten"
        Check ($null -ne $rewritten -and $rewritten -like "*privacy_policy_revision*") "观察期改写修订号被拒：$rewritten"
        # 观察期内其他内容被改 → 沿用整文件比对失败。
        $other = Invoke-UpgradeGateCase $staleConsent { [IO.File]::WriteAllText($settingsPath,
            "privacy_policy_accepted = true`nprivacy_policy_revision = 1`nprice_auto_sync = true`n",
            [Text.UTF8Encoding]::new($false)) } "other-rewritten"
        Check ($null -ne $other -and $other -like "*settings.toml*") "观察期改写其他设置被拒：$other"
        # 观察期内业务日志/历史库新增 → 完整路径的文件哨兵仍然拦截。
        $newLog = Invoke-UpgradeGateCase $staleConsent { [IO.File]::WriteAllText((Join-Path $gateRoot "logs/new-before-consent.log"),
            "leak", [Text.UTF8Encoding]::new($false)) } "new-log"
        Check ($null -ne $newLog -and $newLog -like "*业务日志*") "观察期新增业务日志被拒：$newLog"
        $newHistory = Invoke-UpgradeGateCase $staleConsent { [IO.File]::WriteAllText((Join-Path $gateRoot "history.db"),
            "leak", [Text.UTF8Encoding]::new($false)) } "new-history"
        Check ($null -ne $newHistory -and $newHistory -like "*历史库*") "观察期历史库新写入被拒：$newHistory"
        # 2026-10-29 复核：PowerShell 文本比较大小写不敏感，只改注释大小写
        # 也会改变文件字节。门禁必须按原始字节比对，不能被 -ne 文本比较放过。
        $caseOnly = Invoke-UpgradeGateCase $staleConsent {
            $mutated = (Get-Content -LiteralPath $settingsPath -Raw -Encoding UTF8) -replace "privacy_policy_accepted","privacy_policy_Accepted"
            [IO.File]::WriteAllText($settingsPath, $mutated, [Text.UTF8Encoding]::new($false)) } "case-only"
        Check ($null -ne $caseOnly -and $caseOnly -like "*settings.toml*") "观察期仅大小写变化也按字节被拒：$caseOnly"
    }
    foreach ($failure in @("install-baseline","lifecycle:old","lifecycle:current","lifecycle:restart")) {
        $script:Trace.Clear(); $script:FailAt = $failure
        $case = New-UpgradeCase -RepoRoot $repoRoot -InstallerPath (Join-Path $contractRoot "current-setup.exe") `
            -AppVersion "0.3.3" -ExpectedCommit ("a"*40) -SourceState "present" -Origin "0.3.2" `
            -EvidenceRoot (Join-Path $contractRoot "failure") `
            -Metadata ([pscustomobject]@{ executable_sha256=("b"*64); persistent_format=([pscustomobject]@{ settings_format="1" }) }) `
            -DataDir $dataRoot -TempRoot $tempRoot
        Expect-Failure { Invoke-UpgradeScenario -Case $case } "$failure 失败不回退成功"
        Check (-not $script:Trace.Contains("case:True")) "$failure 不保存成功结果"
    }

    # 连续升级链：起点集合按版本升序逐跳，只播种一次，失败即中止后续跳。
    # 当前版本设置格式取 2：中间跳装的是旧版，必须按『上一跳格式 → 本跳格式』
    # 核对（1->1），只有装当前包的那一跳才是 1->2（v0.5.0 发布失败的回归）。
    foreach ($state in @("present","deleted")) {
        $case = New-UpgradeCase -RepoRoot $repoRoot -InstallerPath (Join-Path $contractRoot "current-setup.exe") `
            -AppVersion "0.3.3" -ExpectedCommit ("a"*40) -SourceState $state -Origin "0.1.0" `
            -EvidenceRoot (Join-Path $contractRoot ("chain-"+$state)) `
            -Metadata ([pscustomobject]@{ executable_sha256=("b"*64); persistent_format=([pscustomobject]@{ settings_format="2" }) }) `
            -DataDir $dataRoot -TempRoot $tempRoot
        $script:Trace.Clear(); $script:FailAt = ""
        Invoke-UpgradeChain -Case $case
        $expected = "jump:0.1.0,install-baseline,prepare-old,lifecycle:chain-00-old,old-facts:0.1.0,save-old,jump:chain-00-old:True,"
        if ($state -eq "deleted") { $expected += "delete-source," }
        $expected += "jump:0.3.2,download:0.3.2,install:0.3.2,consent,"
        $expected += "lifecycle:chain-01,check-current:0.3.2:4:1->1,jump:chain-01:True,"
        $expected += "jump:0.3.3,installer-identity,install:0.3.3,installed,preserved,lifecycle:chain-02,check-current:0.3.3:4:1->2,"
        $expected += "jump:chain-02:True,lifecycle:restart,check-current:0.3.3:4:1->2,jump:restart:True,case:True"
        Check (($script:Trace -join ",") -eq $expected) "$state：链路逐跳覆盖安装并只播种一次"
        Check ((@($case.Chain) -join "->") -eq "0.1.0->0.3.2->0.3.3") "链路记录起点集合与当前版本"
        Check ((@($script:Trace | Where-Object { $_ -like "prepare-old*" }).Count) -eq 1) "$state：链路只播种一次来源日志"
    }
    & {
        function Prepare-OldUsage { param($Case)
            [IO.File]::WriteAllText((Join-Path $Case.DataDir 'settings.toml'),
                'close_action = "quit"' + "`n", [Text.UTF8Encoding]::new($false))
        }
        function Grant-UpgradeConsent { param($Case)
            $script:Trace.Add("grant:$($Case.JumpOrigin)")
            & $script:RealGrantConsent -Case $Case
        }
        function Prepare-LaunchEvidence { param($DataDir,$EvidenceRoot,$Scenario,$RunId) return $EvidenceRoot }
        function Launch-AppOnce { param($ExePath,$Scenario,$RunId,$EvidenceDir,$LiveLogsDir)
            return [pscustomobject]@{ Stage='launched'; EvidenceDir=$EvidenceDir; Version=$Case.JumpOrigin }
        }
        function Invoke-InstalledNativeConsent {
            param($Context,$DataDir,$ExpectedRevision,$ExpectedPriorRevision,$SnapshotPaths,$BeforeSnapshot,[switch]$FileReadAudit)
            $before = Get-ConsentRecord -Case $Case
            $script:Trace.Add("uia:$($Context.Version):$($before.privacy_policy_revision)->$ExpectedRevision")
            # 替身只模拟已验证的 UIA InvokePattern 写入，不安装任何包。
            & $script:RealPython -Arguments @((Join-Path $Case.RepoRoot 'scripts/upgrade_fixture.py'),
                'ensure-consent','--data-dir',$DataDir,'--revision',[string]$ExpectedRevision,'--agreement') | Out-Null
        }
        function Wait-NativeSummary { param($Context,$ExpectedRequests) $script:Trace.Add("native:$($Context.Version):$ExpectedRequests") }
        function Wait-CurrentSummary { param($Context,$ExpectedRequests,$TimeoutSeconds) $script:Trace.Add("legacy:$($Context.Version)") }
        function Observe-ProcessAlive { param($Context,$DurationSeconds,$PollMilliseconds) }
        function Close-AppGracefully { param($Context,$TimeoutSeconds) $script:Trace.Add("closed:$($Context.Version)") }
        function Save-ScenarioResult { param($Context,$Pass,$Stage,$Detail) }
        function Invoke-UpgradeLifecycle { param($Case,$Phase,$Verify,[switch]$ExpectNativeGate)
            $script:Trace.Add("ran:$($Case.JumpOrigin):$Phase")
            if (Test-GoNativeUpgradeVersion -Version $Case.JumpOrigin) {
                & $script:RealUpgradeLifecycle -Case $Case -Phase $Phase -Verify $Verify -ExpectNativeGate:$ExpectNativeGate
            } else {
                & $Verify $Case $null | Out-Null
            }
        }
        $appVersion = (Get-Content -LiteralPath (Join-Path $repoRoot 'mygo.json') -Raw -Encoding utf8 | ConvertFrom-Json).version
        function Get-ConsentRevision { param([string]$RepoRoot) return $target.Revision }
        $goTargets = @(
            @{ Version='0.12.1'; Prior='0.12.0'; PriorFrom=3; PriorRev=7; Revision=7; Format=4 },
            @{ Version='0.13.0'; Prior='0.12.1'; PriorFrom=3; PriorRev=7; Revision=8; Format=5 },
            @{ Version='0.13.1'; Prior='0.13.0'; PriorFrom=7; PriorRev=8; Revision=8; Format=5 },
            @{ Version='0.14.0'; Prior='0.13.1'; PriorFrom=7; PriorRev=8; Revision=9; Format=6 },
            @{ Version='0.15.1'; Prior='0.14.0'; PriorFrom=8; PriorRev=9; Revision=10; Format=8 },
            @{ Version='0.15.2'; Prior='0.15.1'; PriorFrom=9; PriorRev=10; Revision=10; Format=8 },
            @{ Version='0.17.0'; Prior='0.16.0'; PriorFrom=9; PriorRev=10; Revision=11; Format=8 }
        )
        if ($appVersion -notin $goTargets.Version) {
            # 从实际入选的相邻版本读取协议修订，上一跳可能跨过多个补丁版本。
            $entries = Get-UpgradeBaselines -RepoRoot $repoRoot
            $previous = $entries |
                Where-Object { $_.status -eq 'published' -and [version]$_.version -lt [version]$appVersion } |
                Sort-Object { [version]$_.version } -Descending | Select-Object -First 1
            $chain = @(Get-UpgradeChain -Case @{ RepoRoot=$repoRoot; AppVersion=$appVersion })
            if (-not $previous -or $chain.Count -lt 2 -or $chain[-1] -ne $previous.version) {
                throw "$appVersion 的升级链必须包含上一已发布版本及其前一跳"
            }
            $priorSource = Get-UpgradeBaseline -Entries $entries -Origin $chain[-2]
            if (-not $priorSource.agreement_revision -or -not $previous.agreement_revision) {
                throw "升级链末两跳缺少协议修订"
            }
            $goTargets += @{ Version=$appVersion; Prior=$previous.version; PriorFrom=$priorSource.agreement_revision
                PriorRev=$previous.agreement_revision; Revision=$currentRevision; Format=8 }
        }
        foreach ($state in @('present','deleted')) { foreach ($target in $goTargets) {
            $path = Join-Path $contractRoot ("go-chain-" + $target.Version + "-" + $state)
            New-Item -ItemType Directory -Path $path | Out-Null
            $case = New-UpgradeCase -RepoRoot $repoRoot -InstallerPath 'not-run.exe' -AppVersion $target.Version `
                -ExpectedCommit ('a'*40) -SourceState $state -Origin '0.1.0' -EvidenceRoot (Join-Path $path 'evidence') `
                -DataDir $path -TempRoot $tempRoot `
                -Metadata ([pscustomobject]@{ executable_sha256=('b'*64); persistent_format=[pscustomobject]@{ settings_format=$target.Format } })
            $script:Trace.Clear()
            Invoke-UpgradeChain -Case $case
            $prior = $target.Prior
            $version = $target.Version
            $priorClicks = @($script:Trace | Where-Object { $_ -like "uia:${prior}:*" })
            $priorWant = if ($target.PriorRev -ne $target.PriorFrom) { "uia:${prior}:$($target.PriorFrom)->$($target.PriorRev)" } else { '' }
            Check-GoUpgrade ($script:Trace.Contains('grant:0.9.10') -and ($priorClicks -join ',') -ceq $priorWant -and
                $script:Trace.Contains("native:${prior}:3") -and $script:Trace.Contains("closed:$prior") -and
                -not $script:Trace.Contains("legacy:$prior") -and -not $script:Trace.Contains("grant:$prior")) `
                "$state：历史包 $prior 的 UIA 依照该版本的修订 $($target.PriorRev) 运行"
            $clicks = @($script:Trace | Where-Object { $_ -like "uia:${version}:*" })
            $want = if ($target.Revision -ne $target.PriorRev) { "uia:${version}:$($target.PriorRev)->$($target.Revision)" } else { '' }
            Check-GoUpgrade ($script:Trace.Contains('installer-identity') -and $script:Trace.Contains("ran:${version}:restart") -and
                @($script:Trace | Where-Object { $_ -ceq "native:${version}:3" }).Count -eq 2 -and
                ($clicks -join ',') -ceq $want -and -not $script:Trace.Contains("grant:$version") -and
                -not (Test-ConsentGateApplies -Case $case)) "$state：$prior 到 $version 仅在修订变化时重签，重启通过"
            foreach ($version in @($target.Prior,$target.Version)) {
                Set-UpgradeJump -Case $case -Version $version | Out-Null
                $denied = $false
                try { & $script:RealGrantConsent -Case $case } catch { $denied = $true }
                Check-GoUpgrade $denied "$version：禁止通过 Grant-UpgradeConsent 预写 Go 包同意"
            }
        } }
    }
    Expect-Failure { Get-JumpSettingsFormat -Case $case -Version "9.9.9" } "未登记设置格式的版本被拒绝"
    $case = New-UpgradeCase -RepoRoot $repoRoot -InstallerPath (Join-Path $contractRoot "current-setup.exe") `
        -AppVersion "0.3.3" -ExpectedCommit ("a"*40) -SourceState "present" -Origin "0.1.0" `
        -EvidenceRoot (Join-Path $contractRoot "chain-failure") `
        -Metadata ([pscustomobject]@{ executable_sha256=("b"*64); persistent_format=([pscustomobject]@{ settings_format="1" }) }) `
        -DataDir $dataRoot -TempRoot $tempRoot
    $script:Trace.Clear(); $script:FailAt = "install:0.3.2"
    Expect-Failure { Invoke-UpgradeChain -Case $case } "链中某一跳失败即中止"
    Check (-not ($script:Trace -join ",").Contains("chain-01")) "失败跳之后的核对不再执行"
    Check (-not $script:Trace.Contains("case:True")) "链路失败不保存成功结果"
    $script:FailAt = ""
    $result = Get-Content -LiteralPath (Join-Path $case.EvidenceRoot "upgrade-result.json") -Raw -Encoding utf8 | ConvertFrom-Json
    Check (($result.pass -eq $false) -and (@($result.chain) -join "->" -eq "0.1.0->0.3.2->0.3.3")) "链路失败写出逐跳结果"
    Check (($result.jumps | Where-Object { -not $_.pass } | Select-Object -First 1).phase -eq "failed") "链路失败记录失败阶段"

    # 2026-11-04 复核：真实登记表 → Python entries（resolved 视图）→
    # PowerShell 装配链必须保留协议能力。曾因 supports_user_agreement
    # 不认缩进、resolved_entry 白名单丢字段，真实 v0.6.1 条目缺
    # agreement_revision——0.6.1 作为未来版本的历史起点会被误装配成
    # 隐私-only，只有隐私同意也会被错误放行。
    & {
        $realEntries = Get-UpgradeBaselines -RepoRoot $repoRoot
        $entry061 = Get-UpgradeBaseline -Entries $realEntries -Origin "0.6.1"
        $entry060 = Get-UpgradeBaseline -Entries $realEntries -Origin "0.6.0"
        Check ($entry061.agreement_revision -eq 3 -and $entry061.privacy_revision -eq 3) `
            "真实登记表 0.6.1 条目经 resolved 视图仍带协议修订 3"
        Check (-not ($entry060.PSObject.Properties['agreement_revision'] -and
            $null -ne $entry060.agreement_revision)) `
            "真实登记表 0.6.0 条目不带协议字段（隐私-only 口径不变）"
        $agreementRoot = Join-Path $contractRoot "agreement-real-chain"
        New-Item -ItemType Directory -Path $agreementRoot -Force | Out-Null
        $agreementSettings = Join-Path $agreementRoot "settings.toml"
        $encoding = [Text.UTF8Encoding]::new($false)
        function New-RealChainCase([string]$Origin) {
            [pscustomobject]@{ RepoRoot=$repoRoot; DataDir=$agreementRoot; JumpOrigin=$Origin
                AppVersion="0.6.2"; JumpTargetSettingsFormat=3; Entries=$realEntries }
        }
        [IO.File]::WriteAllText($agreementSettings,
            "privacy_policy_accepted = true`nprivacy_policy_revision = 3`n", $encoding)
        Check (Test-ConsentGateApplies -Case (New-RealChainCase "0.6.1")) `
            "真实链：0.6.1 历史起点只有隐私同意 → 门禁未通过"
        [IO.File]::WriteAllText($agreementSettings,
            "privacy_policy_accepted = true`nprivacy_policy_revision = 3`nuser_agreement_accepted = true`nuser_agreement_revision = 3`n", $encoding)
        Check (-not (Test-ConsentGateApplies -Case (New-RealChainCase "0.6.1"))) `
            "真实链：0.6.1 历史起点隐私+协议四项匹配 → 放行"
        [IO.File]::WriteAllText($agreementSettings,
            "privacy_policy_accepted = true`nprivacy_policy_revision = 2`n", $encoding)
        Check (-not (Test-ConsentGateApplies -Case (New-RealChainCase "0.6.0"))) `
            "真实链：0.6.0 历史起点隐私 rev2 已同意 → 放行（口径不变）"
        [IO.File]::WriteAllText($agreementSettings,
            "privacy_policy_accepted = true`n", $encoding)
        Check (Test-ConsentGateApplies -Case (New-RealChainCase "0.6.0")) `
            "真实链：0.6.0 历史起点布尔旧同意 → 门禁未通过（口径不变）"
    }

    & {
        # 回归：旧版 0.11.0 退出后 WebView2 子进程可能短暂持有 leveldb 目录，
        # Move-DirectoryWaitingForTransientLock 仅对共享/字节锁冲突有限重试，
        # 超时或非共享异常必须立即抛出。
        $moveState = @{ Calls=0; Mode='recover' }
        function Move-Item {
            param([string]$LiteralPath,[string]$Destination,[string]$ErrorAction)
            $moveState.Calls++
            if ($moveState.Mode -eq 'recover' -and $moveState.Calls -lt 3) {
                throw [IO.IOException]::new('The process cannot access the file because it is being used by another process.', -2147024864)
            }
            if ($moveState.Mode -eq 'stuck') {
                throw [IO.IOException]::new('The process cannot access the file because it is being used by another process.', -2147024864)
            }
            if ($moveState.Mode -eq 'denied') {
                throw [UnauthorizedAccessException]::new('denied')
            }
        }
        Move-DirectoryWaitingForTransientLock -Source 'src' -Destination 'dst' -TimeoutSeconds 2 -PollMilliseconds 10
        Check ($moveState.Calls -eq 3) '旧 WebView2 leveldb 瞬态共享锁应重试直至移走'

        $moveState.Calls = 0; $moveState.Mode = 'stuck'
        Expect-Failure { Move-DirectoryWaitingForTransientLock -Source 'src' -Destination 'dst' -TimeoutSeconds 0 -PollMilliseconds 10 } `
            '持续共享锁超时后必须抛出异常'
        Check ($moveState.Calls -eq 1) '超时预算用尽时不再继续重试'

        $moveState.Calls = 0; $moveState.Mode = 'denied'
        Expect-Failure { Move-DirectoryWaitingForTransientLock -Source 'src' -Destination 'dst' -TimeoutSeconds 2 -PollMilliseconds 10 } `
            '非共享锁目录移动失败不得重试'
        Check ($moveState.Calls -eq 1) '非共享锁异常在首次失败即抛出'
    }

    if ($script:GoUpgradeFailures.Count -ne 0) { throw "Go 升级契约失败 $($script:GoUpgradeFailures.Count) 项" }
    Write-Host "升级契约 $script:Assertions 项通过"
}
finally {
    $resolved = [System.IO.Path]::GetFullPath($contractRoot)
    $tempBoundary = [System.IO.Path]::GetFullPath([System.IO.Path]::GetTempPath()).TrimEnd('\') + '\'
    if (-not $resolved.StartsWith($tempBoundary,[StringComparison]::OrdinalIgnoreCase) -or
        (Split-Path $resolved -Leaf) -notlike "tokenscope-upgrade-contracts-*") { throw "拒绝清理异常测试根" }
    python -B (Join-Path $PSScriptRoot "windows_recycle_target.py") $resolved (Split-Path -Parent $resolved)
    if ($LASTEXITCODE -ne 0) { throw "无法核对升级契约临时根已送入回收站" }
}
