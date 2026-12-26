<#
.SYNOPSIS
    RC10：为原生生产验收准备**隔离根**（合成日志 + 有效价格 + 离线设置）。

.DESCRIPTION
    创建一次验收专用的临时目录树，并把所有落盘目标写进去：
      <Root>\tokenscope\            TokenScope 自有数据目录（settings.toml、pricing.toml、
                                    快照、索引、cache.db、logs、view-cache、窗口状态）
      <Root>\sources\claude\        合成 Claude Code 项目日志
      <Root>\sources\codex\         合成 Codex 会话日志
      <Root>\webview\               WebView2 用户数据（由 acceptance 构建的 identifier/
                                    appDirectoriesOverride 指向这里）
      <Root>\manifest.json          绝对路径清单 + 每个文件的 SHA256/大小/写入时间

    安全约束（与根库 acceptance::bootstrap 的校验一致）：
      - -Root 必须是绝对路径；
      - 隔离根与全部真实用户数据目录互不包含（含联接别名）；
      - 已有根内不得存在重解析点或硬链接普通文件；
      - 目录已存在且非空时拒绝执行（除非它带着本脚本生成的 manifest.json，
        此时只做校验与补齐，绝不覆盖已有验收产物）；
      - 不修改 HOME/USERPROFILE/APPDATA，不写注册表，不安装自启；
      - 所有文本一律 UTF-8（无 BOM），换行 LF。

    合成日志内容（用于项目身份验收）：Claude 行带顶层 cwd——前两条位于
    `C:\acceptance\workspace\tokenscope`（其中一条是其子目录 src）与 Codex
    起始目录相同，应合并为**一行**（两侧 agent）；后两条越出该根到
    `C:\acceptance\workspace\bee`，应成为**新项目**（子目录 bee\123 归并进来）。
    事件总数仍由 -Events 决定。

.EXAMPLE
    $root = Join-Path ([System.IO.Path]::GetTempPath()) ('tokenscope-native-' + [guid]::NewGuid().ToString('N'))
    .\scripts\prepare-native-acceptance.ps1 -Root $root
    $env:TOKENSCOPE_ACCEPTANCE_ROOT = $root

.NOTES
    Windows PowerShell 5.1 按 ANSI 编码读取**无 BOM** 的 UTF-8 脚本，本脚本里的
    中文会变成乱码并破坏解析（报 "Missing expression after ','" 之类）。在 5.1
    宿主机上请改用：

        $src = Get-Content -Raw -Encoding UTF8 .\scripts\prepare-native-acceptance.ps1
        & ([scriptblock]::Create($src)) -Root $root

    或安装 PowerShell 7 后 `pwsh -File .\scripts\prepare-native-acceptance.ps1 -Root $root`。
    脚本文件本身保持仓库约定（UTF-8 无 BOM、LF）。
#>
[CmdletBinding()]
param(
    [Parameter(Mandatory = $true)]
    [string]$Root,

    [switch]$SkipPricing,

    [Alias('Profile')]
    [ValidateSet('default', 'unified', 'antigravity')]
    [string]$AcceptanceProfile = 'default',

    [switch]$NativeModelFixture,

    # 合成 Claude 事件总条数。默认 4 条（小样本，够看空/满两种状态）；
    # 需要验证明细分页 / 会话过期（RC02）时传 >200（前端单页 limit=200）。
    [int]$Events = 4
)

$ErrorActionPreference = 'Stop'
if ($NativeModelFixture -and $AcceptanceProfile -ne 'antigravity') {
    throw '-NativeModelFixture requires -Profile antigravity'
}

# 2026-10-23 取证装配：各阶段用单调时钟（Stopwatch）输出累计毫秒。正常路径进
# job 日志；prepare 挂起时这些输出留在子进程 stdout，由 spawnSyncBounded 超时
# 错误的尾部保留，把「只剩外层 ETIMEDOUT」变成可定位的阻塞阶段。
$stageStopwatch = [System.Diagnostics.Stopwatch]::StartNew()
function Write-Stage([string]$Name) {
    Write-Host ("[prepare] {0} at {1} ms" -f $Name, $stageStopwatch.ElapsedMilliseconds)
}
Write-Stage 'start'

function Write-Utf8NewLineLF {
    param([string]$Path, [string]$Content)
    $dir = Split-Path -Parent $Path
    Assert-AcceptanceWriteTarget -Path $Path
    if ($dir) { New-AcceptanceDirectory -Path $dir }
    $text = ($Content -replace "`r`n", "`n")
    $utf8NoBom = New-Object System.Text.UTF8Encoding($false)
    [System.IO.File]::WriteAllText($Path, $text, $utf8NoBom)
}

function Get-Sha256 {
    param([string]$Path)
    (Get-FileHash -Algorithm SHA256 -Path $Path).Hash.ToLowerInvariant()
}

# ── 1. 校验 -Root（在首笔文件写入前完成）────────────────────────────
if ($Root -notmatch '^(?:[A-Za-z]:[\\/]|[\\/]{2}[^\\/])') {
    throw "-Root 必须是绝对路径，收到 $Root"
}
if ([string]::IsNullOrWhiteSpace($env:USERPROFILE) -or
    $env:USERPROFILE -notmatch '^(?:[A-Za-z]:[\\/]|[\\/]{2}[^\\/])') {
    throw '无法定位绝对用户主目录，拒绝准备原生验收'
}

# 跟随现有祖先解析 8.3 短名/联接；检查已有叶子时则用不跟随重解析点的
# 句柄读属性和真实 nlink。API 读取属性用零访问权限，不创建或写入文件。
if (-not ('TokenScopeAcceptancePath' -as [type])) {
    Add-Type -TypeDefinition @'
using System;
using System.Collections.Generic;
using System.ComponentModel;
using System.IO;
using System.Runtime.InteropServices;
using System.Text;
using Microsoft.Win32.SafeHandles;

public static class TokenScopeAcceptancePath {
    private const uint BackupSemantics = 0x02000000;
    private const uint OpenReparsePoint = 0x00200000;
    private const uint ShareAll = 7;

    [StructLayout(LayoutKind.Sequential)]
    public struct Entry {
        public uint Attributes;
        public uint CreationLow, CreationHigh, AccessLow, AccessHigh, WriteLow, WriteHigh;
        public uint Volume, SizeHigh, SizeLow, Links, IndexHigh, IndexLow;
        public bool Directory { get { return (Attributes & 0x10) != 0; } }
        public bool Reparse { get { return (Attributes & 0x400) != 0; } }
    }

    [DllImport("kernel32.dll", EntryPoint = "CreateFileW", CharSet = CharSet.Unicode,
               SetLastError = true, ExactSpelling = true)]
    private static extern SafeFileHandle Open(string name, uint access, uint share,
        IntPtr security, uint disposition, uint flags, IntPtr template);

    [DllImport("kernel32.dll", SetLastError = true, ExactSpelling = true)]
    [return: MarshalAs(UnmanagedType.Bool)]
    private static extern bool GetFileInformationByHandle(SafeFileHandle file, out Entry info);

    [DllImport("kernel32.dll", CharSet = CharSet.Unicode, SetLastError = true, ExactSpelling = true)]
    private static extern uint GetFinalPathNameByHandleW(SafeFileHandle file, StringBuilder result,
        uint length, uint flags);

    private static SafeFileHandle Existing(string path, bool follow) {
        var handle = Open(path, 0, ShareAll, IntPtr.Zero, 3,
                          BackupSemantics | (follow ? 0 : OpenReparsePoint), IntPtr.Zero);
        if (!handle.IsInvalid) return handle;
        var error = Marshal.GetLastWin32Error();
        handle.Dispose();
        if (error == 2 || error == 3) return null;
        throw new Win32Exception(error);
    }

    public static Entry? Inspect(string path) {
        using (var file = Existing(path, false)) {
            if (file == null) return null;
            Entry info;
            if (!GetFileInformationByHandle(file, out info))
                throw new Win32Exception(Marshal.GetLastWin32Error());
            return info;
        }
    }

    public static string Resolve(string path) {
        var current = Path.GetFullPath(path);
        var missing = new Stack<string>();
        for (;;) {
            using (var file = Existing(current, true)) {
                if (file != null) {
                    var result = new StringBuilder(260);
                    var count = GetFinalPathNameByHandleW(file, result, (uint)result.Capacity, 0);
                    if (count >= result.Capacity) {
                        result = new StringBuilder(checked((int)count + 1));
                        count = GetFinalPathNameByHandleW(file, result, (uint)result.Capacity, 0);
                    }
                    if (count == 0 || count >= result.Capacity)
                        throw new Win32Exception(Marshal.GetLastWin32Error());
                    var real = result.ToString();
                    if (real.StartsWith(@"\\?\UNC\", StringComparison.OrdinalIgnoreCase))
                        real = @"\\" + real.Substring(8);
                    else if (real.StartsWith(@"\\?\", StringComparison.Ordinal))
                        real = real.Substring(4);
                    foreach (var part in missing) real = Path.Combine(real, part);
                    return real;
                }
            }
            // 断链不能被当成将新建的普通路径。
            if (Inspect(current).HasValue) throw new IOException("Dangling acceptance path");
            var parent = Path.GetDirectoryName(current);
            if (String.IsNullOrEmpty(parent)) throw new DirectoryNotFoundException();
            missing.Push(Path.GetFileName(current));
            current = parent;
        }
    }
}
'@
}

function Test-AcceptancePathWithin([string]$Child, [string]$Parent) {
    $stem = $Parent.TrimEnd([char[]]'\/')
    return [string]::Equals($stem, $Child.TrimEnd([char[]]'\/'), [StringComparison]::OrdinalIgnoreCase) -or
        $Child.StartsWith($stem + '\', [StringComparison]::OrdinalIgnoreCase)
}

function Assert-UnprotectedAcceptancePath([string]$Path) {
    if (Test-AcceptancePathWithin $homeDir $Path) {
        throw "验收路径不得等于或包含真实用户主目录：$Path"
    }
    foreach ($p in $protected) {
        if ((Test-AcceptancePathWithin $Path $p) -or (Test-AcceptancePathWithin $p $Path)) {
            throw "验收路径与受保护用户目录冲突：$Path"
        }
    }
}

function Assert-AcceptanceEntry([string]$Path, $Info) {
    if ($null -eq $Info) { return }
    if ($Info.Reparse) { throw "验收根内发现联接或重解析点：$Path" }
    if (-not $Info.Directory -and $Info.Links -ne 1) {
        throw "验收根内发现非独立文件或硬链接（nlink=$($Info.Links)）：$Path"
    }
}

function Assert-AcceptanceWriteTarget([string]$Path, [switch]$Directory) {
    $canonical = [TokenScopeAcceptancePath]::Resolve($Path)
    if (-not (Test-AcceptancePathWithin $canonical $rootFull)) {
        throw "拟写路径不在验收根内：$Path"
    }
    Assert-UnprotectedAcceptancePath $canonical
    $info = [TokenScopeAcceptancePath]::Inspect($Path)
    Assert-AcceptanceEntry $Path $info
    if ($null -ne $info -and $info.Directory -ne $Directory.IsPresent) {
        throw "拟写路径类型与声明不符：$Path"
    }
}

function New-AcceptanceDirectory([string]$Path) {
    Assert-AcceptanceWriteTarget -Path $Path -Directory
    [System.IO.Directory]::CreateDirectory($Path) | Out-Null
}

$homeDir = [TokenScopeAcceptancePath]::Resolve($env:USERPROFILE)
$protected = @('.tokenscope', '.claude', '.codex', '.cc-switch', '.workbuddy',
    '.workbuddy-ai', '.codebuddy', '.zcode', '.dsh', '.qoder', '.qoder-cn', '.local\share\mimocode', '.local\share\opencode', '.gemini\antigravity-cli', '.gemini\antigravity') | ForEach-Object {
    [TokenScopeAcceptancePath]::Resolve((Join-Path $homeDir $_))
}
$dshHome = ([string]$env:DSH_HOME).Trim()
if ($dshHome -eq '~') { $dshHome = $homeDir }
elseif ($dshHome -match '^~[\\/]') { $dshHome = Join-Path $homeDir $dshHome.Substring(1).TrimStart([char[]]'\/') }
if ($dshHome -and [IO.Path]::IsPathFullyQualified($dshHome)) {
    $protected += [TokenScopeAcceptancePath]::Resolve($dshHome)
}
$codeBuddyConfig = ([string]$env:CODEBUDDY_CONFIG_DIR).Trim()
if ($codeBuddyConfig -match '^(?:[A-Za-z]:[\\/]|[\\/]{2})') {
    $protected += [TokenScopeAcceptancePath]::Resolve($codeBuddyConfig)
}
$mimoDataRoots = @{ MIMOCODE_HOME = 'data'; XDG_DATA_HOME = 'mimocode' }
foreach ($name in $mimoDataRoots.Keys) {
    $base = ([string][Environment]::GetEnvironmentVariable($name)).Trim()
    if ($base -and [IO.Path]::IsPathFullyQualified($base)) {
        $protected += [TokenScopeAcceptancePath]::Resolve((Join-Path $base $mimoDataRoots[$name]))
        if ($name -eq 'XDG_DATA_HOME') {
            $protected += [TokenScopeAcceptancePath]::Resolve((Join-Path $base 'opencode'))
        }
    }
}
$protected += @(foreach ($zcodeOverride in @($env:ZCODE_SESSION_DB_PATH, $env:ZCODE_SESSION_DB, $env:MIMOCODE_DB, $env:OPENCODE_DB)) {
    $zcodeFile = ([string]$zcodeOverride).Trim()
    if ($zcodeFile -and [IO.Path]::IsPathFullyQualified($zcodeFile)) {
        foreach ($suffix in @('', '-wal', '-shm', '-journal')) {
            [TokenScopeAcceptancePath]::Resolve($zcodeFile + $suffix)
        }
    }
})
$rootFull = [TokenScopeAcceptancePath]::Resolve($Root)
Assert-UnprotectedAcceptancePath $rootFull
$manifestPath = Join-Path $rootFull 'manifest.json'
$rootInfo = [TokenScopeAcceptancePath]::Inspect($rootFull)
if ($null -ne $rootInfo) {
    Assert-AcceptanceEntry $rootFull $rootInfo
    if (-not $rootInfo.Directory) { throw "-Root 不是目录：$rootFull" }
    $existing = @(Get-ChildItem -LiteralPath $rootFull -Force)
    if ($existing.Count -gt 0 -and $null -eq [TokenScopeAcceptancePath]::Inspect($manifestPath)) {
        throw "$rootFull 已存在且非空，但没有 manifest.json——拒绝写入非本次新建的目录"
    }
    # 遍历已有完整树，先读取叶子不跟随的属性，再决定能否进入子目录。
    $pending = [System.Collections.Generic.Stack[string]]::new()
    $pending.Push($rootFull)
    while ($pending.Count -gt 0) {
        $dir = $pending.Pop()
        foreach ($entry in Get-ChildItem -LiteralPath $dir -Force) {
            $info = [TokenScopeAcceptancePath]::Inspect($entry.FullName)
            if ($null -eq $info) { throw "验收根内条目走查期间消失：$($entry.FullName)" }
            Assert-AcceptanceEntry $entry.FullName $info
            if ($info.Directory) { $pending.Push($entry.FullName) }
        }
    }
}

# ── 2. 目录骨架 ───────────────────────────────────────────────────
$dataDir = Join-Path $rootFull 'tokenscope'
$claudeDir = Join-Path $rootFull 'sources\claude'
$codexDir = Join-Path $rootFull 'sources\codex'
$agyDir = Join-Path $rootFull 'sources\antigravity-cli'
$webviewDir = Join-Path $rootFull 'webview'
$projectSlug = '-acceptance-workspace-tokenscope'
$session = 'aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee'
$projectDir = Join-Path (Join-Path $claudeDir 'projects') $projectSlug
$codexDay = Join-Path (Join-Path $codexDir 'sessions') '2026\10\07'
$plannedDirs = @($dataDir, $claudeDir, $codexDir, $webviewDir, $projectDir, $codexDay)
$plannedFiles = @($manifestPath, (Join-Path $projectDir "${session}.jsonl"),
    (Join-Path $projectDir "broken-${session}.jsonl"),
    (Join-Path $codexDay 'rollout-acceptance.jsonl'), (Join-Path $dataDir 'settings.toml'))
if (-not $SkipPricing) { $plannedFiles += (Join-Path $dataDir 'pricing.toml') }
if ($AcceptanceProfile -ne 'default') {
    $ccsDir = Join-Path $rootFull 'sources\cc-switch'
    $plannedDirs += $ccsDir
    $plannedFiles += (Join-Path $ccsDir 'cc-switch.db')
    foreach ($app in @(
        @{ dir = Join-Path $rootFull 'sources\workbuddy'; session = 'wb111111-2222-4333-8444-555555555555' },
        @{ dir = Join-Path $rootFull 'sources\workbuddy-ai'; session = 'wa111111-2222-4333-8444-555555555555' }
    )) {
        $wbProject = Join-Path (Join-Path $app.dir 'projects') $projectSlug
        $subDir = Join-Path (Join-Path $wbProject $app.session) 'subagents'
        $plannedDirs += @($wbProject, $subDir)
        $plannedFiles += @((Join-Path $wbProject ($app.session + '.jsonl')),
            (Join-Path $subDir 'agent-abc12345.jsonl'))
    }
}
if ($AcceptanceProfile -eq 'antigravity') {
    $plannedDirs += @($agyDir, (Join-Path $agyDir 'brain'))
    foreach ($agySession in @('agy-fixture-main', 'agy-fixture-child', 'agy-fixture-unmapped')) {
        $agyLogs = Join-Path $agyDir ("brain\" + $agySession + '\.system_generated\logs')
        $plannedDirs += $agyLogs
        $plannedFiles += (Join-Path $agyLogs 'transcript.jsonl')
    }
    foreach ($leaf in @('conversation_summaries.db', 'conversation_summaries.db-journal',
            'conversation_summaries.db-wal', 'conversation_summaries.db-shm')) {
        $plannedFiles += (Join-Path $agyDir $leaf)
    }
}
if ($NativeModelFixture) {
    $agyNativeDbDir = Join-Path $agyDir 'conversations'
    $agyNativeDb = Join-Path $agyNativeDbDir 'agy-fixture-child.db'
    if ($null -ne [TokenScopeAcceptancePath]::Inspect($agyNativeDb)) {
        throw 'Native model fixture already exists; use a fresh acceptance root'
    }
    $plannedDirs += $agyNativeDbDir
    $plannedFiles += @($agyNativeDb, "$agyNativeDb-journal", "$agyNativeDb-wal", "$agyNativeDb-shm")
}
foreach ($d in $plannedDirs) { Assert-AcceptanceWriteTarget -Path $d -Directory }
foreach ($f in $plannedFiles) { Assert-AcceptanceWriteTarget -Path $f }
# 普通场景总是预置受测源码的共同修订，旧同意场景由驱动显式改写。
$revisionJson = python -B (Join-Path $PSScriptRoot 'upgrade_baselines.py') privacy-revision
if ($LASTEXITCODE -ne 0) { throw '读取 PRIVACY_POLICY_REVISION 失败' }
$consentRevision = ($revisionJson | ConvertFrom-Json).privacy_revision
if ($consentRevision -notmatch '^[1-9][0-9]{0,2}$' -or [int]$consentRevision -gt 255) {
    throw 'PRIVACY_POLICY_REVISION 必须是合法的正 u8'
}
foreach ($d in @($dataDir, $claudeDir, $codexDir, $webviewDir)) {
    New-AcceptanceDirectory -Path $d
}

$written = [ordered]@{}

function Record-File {
    param([string]$Path)
    $item = Get-Item -LiteralPath $Path
    $written[$Path] = [ordered]@{
        path     = $Path
        bytes    = $item.Length
        sha256   = (Get-Sha256 -Path $Path)
        written  = (Get-Date).ToString('o')
    }
}

# ── 3. 合成 agent 日志（真实 agent 日志永不参与） ──────────────────
if ($Events -lt 4) { throw "-Events 至少 4（基线合成事件数），收到 $Events" }
# 布局必须与适配器默认根一致：<claude 根>\projects\<slug>\*.jsonl
$entries = @(
    # cwd 覆盖阶段 A/B 的归属验收：前两条与 Codex 起始目录相同（其中一条是
    # 子目录，应归并到同一项目）；后两条越出该根，应成为新项目及其子目录。
    @{ ts = '2026-10-06T01:00:00.000Z'; model = 'claude-sonnet-4-5'; in = 1200; out = 640; cr = 3000; cw = 100; cwd = 'C:\acceptance\workspace\tokenscope' },
    @{ ts = '2026-10-06T02:30:00.000Z'; model = 'claude-sonnet-4-5'; in = 900;  out = 400; cr = 2000; cw = 0;   cwd = 'C:\acceptance\workspace\tokenscope\src' },
    @{ ts = '2026-10-07T03:15:00.000Z'; model = 'gpt-5-codex';       in = 500;  out = 200; cr = 0;    cw = 0;   cwd = 'C:\acceptance\workspace\bee' },
    @{ ts = '2026-10-07T04:45:00.000Z'; model = 'mystery-model';     in = 700;  out = 300; cr = 0;    cw = 0;   cwd = 'C:\acceptance\workspace\bee\123' }
)
if ($AcceptanceProfile -ne 'default') {
    $entries[0].model = 'claude-opus-5-5'
    $entries[1].model = 'claude-opus-5-5'
    $entries += @(
        @{ ts = '2026-10-08T01:00:00.000Z'; model = 'gpt-5.6'; in = 272000; out = 20; cr = 0; cw = 0; cwd = 'C:\acceptance\workspace\pricing' },
        @{ ts = '2026-10-08T01:01:00.000Z'; model = 'gpt-5.6'; in = 272001; out = 20; cr = 0; cw = 0; cwd = 'C:\acceptance\workspace\pricing\src' },
        @{ ts = '2026-10-08T17:00:00.000Z'; model = 'claude-opus-5-5'; in = 1000; out = 100; cr = 50; cw = 10; cwd = 'D:\acceptance\workspace\tokenscope' },
        @{ ts = '2026-10-09T01:00:00.000Z'; model = 'claude-opus-5-5'; in = 1000; out = 100; cr = 50; cw = 10; cwd = 'D:\acceptance\workspace\tokenscope\src' }
    )
    $Events = [Math]::Max($Events, $entries.Count)
}
# 分页/过期验收需要 >200 条明细：按需补齐合成事件（确定性取值，无随机）。
$fillerModels = @('claude-sonnet-4-5', 'gpt-5-codex')
for ($i = $entries.Count; $i -lt $Events; $i++) {
    $entries += @{
        ts    = ('2026-10-{0:d2}T{1:d2}:{2:d2}:00.000Z' -f (5 + ($i % 3)), (1 + ($i % 20)), ($i % 60))
        model = $fillerModels[$i % 2]
        in    = 300 + ($i % 50) * 7
        out   = 120 + ($i % 30) * 3
        cr    = ($i % 4) * 250
        cw    = ($i % 3) * 100
        cwd   = if ($i % 2 -eq 0) { 'C:\acceptance\workspace\tokenscope\src' } else { 'C:\acceptance\workspace\bee\123' }
    }
}
$idx = 0
$lines = foreach ($e in $entries) {
    $idx++
    $msg = @{
        id      = "msg-acceptance-$idx"
        role    = 'assistant'
        model   = $e.model
        content = @(@{ type = 'text'; text = 'acceptance synthetic reply' })
        usage   = @{
            input_tokens              = $e.in
            output_tokens             = $e.out
            cache_read_input_tokens   = $e.cr
            cache_creation_input_tokens = $e.cw
        }
    } | ConvertTo-Json -Compress -Depth 8
    (@{
        type = 'assistant'
        isSidechain = $false
        sessionId = $session
        timestamp = $e.ts
        cwd = $e.cwd
        message = ($msg | ConvertFrom-Json)
    } | ConvertTo-Json -Compress -Depth 10)
}
$claudeLog = Join-Path $projectDir "${session}.jsonl"
Write-Utf8NewLineLF -Path $claudeLog -Content (($lines -join "`n") + "`n")
Record-File -Path $claudeLog

# 畸形行样例：坏 JSON 必须被跳过并计入 bad_lines（适配器契约）。
$badLine = Join-Path $projectDir "broken-${session}.jsonl"
$badBody = (($lines[0]) + "`n" + '{"this": "is not a valid line"' + "`n")
Write-Utf8NewLineLF -Path $badLine -Content $badBody
Record-File -Path $badLine
Write-Stage 'claude-jsonl'

New-AcceptanceDirectory -Path $codexDay
$codexLines = @(
    (@{ timestamp = '2026-10-07T05:00:00.000Z'; type = 'session_meta'; payload = @{ id = 's-acc-1'; session_id = 's-acc-1'; cwd = 'C:\acceptance\workspace\tokenscope' } } | ConvertTo-Json -Compress -Depth 8),
    (@{ timestamp = '2026-10-07T05:00:00.000Z'; type = 'turn_context'; payload = @{ turn_id = 't-1'; model = 'gpt-5-codex'; cwd = 'C:\acceptance\workspace\tokenscope' } } | ConvertTo-Json -Compress -Depth 8),
    (@{ timestamp = '2026-10-07T05:00:10.000Z'; type = 'event_msg'; payload = @{ type = 'token_count'; info = @{ last_token_usage = @{ input_tokens = 2000; output_tokens = 800; cached_input_tokens = 1000; cache_write_input_tokens = 100; reasoning_output_tokens = 0; total_tokens = 2800 } } } } | ConvertTo-Json -Compress -Depth 10),
    (@{ timestamp = '2026-10-07T05:00:20.000Z'; type = 'event_msg'; payload = @{ type = 'token_count'; info = @{ last_token_usage = @{ input_tokens = 100; output_tokens = 20; cached_input_tokens = 0; cache_write_input_tokens = 0; reasoning_output_tokens = 0; total_tokens = 120 } } } } | ConvertTo-Json -Compress -Depth 10)
)
if ($AcceptanceProfile -ne 'default') {
    $codexLines = @($codexLines | ForEach-Object { $_ -replace 'gpt-5-codex', 'Claude_Opus_5.5' })
}
$codexLog = Join-Path $codexDay 'rollout-acceptance.jsonl'
Write-Utf8NewLineLF -Path $codexLog -Content (($codexLines -join "`n") + "`n")
Record-File -Path $codexLog
Write-Stage 'codex-rollout'

# ── 3b. WorkBuddy 合成转写（WB07；仅 unified profile）──────────────
# 口径与解析器契约一致：一次调用一行带 providerData.rawUsage + messageId；
# 缓存真值在 prompt_tokens_details.cached_tokens；失败调用不带用量不产生
# 事件；子 agent 独立文件独立 sessionId。cwd 与 Claude 共享路径，用于
# 验证同一路径跨四个应用合并为同一项目。每应用 3 条事件 + 1 条失败调用。
if ($AcceptanceProfile -ne 'default') {
    $wbApps = @(
        @{ dir = Join-Path $rootFull 'sources\workbuddy'; session = 'wb111111-2222-4333-8444-555555555555' },
        @{ dir = Join-Path $rootFull 'sources\workbuddy-ai'; session = 'wa111111-2222-4333-8444-555555555555' }
    )
    foreach ($app in $wbApps) {
        $wbProject = Join-Path (Join-Path $app.dir 'projects') $projectSlug
        $wbMain = @(
            # 旧形态行（含 hit/miss/credit；死字段存在且为 0）
            (@{
                type = 'function_call'; id = 'wb-row-1'; sessionId = $app.session;
                cwd = 'C:\acceptance\workspace\tokenscope'; timestamp = 1785643200000;
                providerData = @{
                    messageId = 'wb-msg-1'; model = 'claude-sonnet-4-5'; requestModelId = 'claude-sonnet-4-5';
                    rawUsage = @{
                        prompt_tokens = 800; completion_tokens = 300; total_tokens = 1100;
                        prompt_cache_hit_tokens = 500; prompt_cache_miss_tokens = 300;
                        prompt_tokens_details = @{ cached_tokens = 500 };
                        credit = 0; cached_tokens = 0; cache_read_input_tokens = 0;
                        cache_creation_input_tokens = 0
                    }
                }
            } | ConvertTo-Json -Compress -Depth 10),
            # 新形态行（无 hit/miss/credit）
            (@{
                type = 'message'; id = 'wb-row-2'; sessionId = $app.session;
                cwd = 'C:\acceptance\workspace\tokenscope\src'; timestamp = 1785646800000;
                role = 'assistant'; status = 'completed';
                providerData = @{
                    messageId = 'wb-msg-2'; model = 'gpt-5-codex'; requestModelId = 'gpt-5-codex';
                    rawUsage = @{
                        prompt_tokens = 600; completion_tokens = 150; total_tokens = 750;
                        prompt_tokens_details = @{ cached_tokens = 200 }
                    }
                }
            } | ConvertTo-Json -Compress -Depth 10),
            # 失败调用：status incomplete + error，无用量无 messageId（不计事件）
            (@{
                type = 'message'; id = 'wb-row-3'; sessionId = $app.session;
                cwd = 'C:\acceptance\workspace\tokenscope'; timestamp = 1785647400000;
                role = 'assistant'; status = 'incomplete';
                providerData = @{ error = @{ code = 'ECONNRESET'; message = 'acceptance synthetic failure' } }
            } | ConvertTo-Json -Compress -Depth 10)
        )
        $wbMainLog = Join-Path $wbProject ($app.session + '.jsonl')
        Write-Utf8NewLineLF -Path $wbMainLog -Content (($wbMain -join "`n") + "`n")
        Record-File -Path $wbMainLog
        # 子 agent 文件：独立 sessionId、agent-<8hex>.jsonl 命名（旧形态行）
        $subSession = 'sub' + $app.session.Substring(3)
        $wbSub = @(
            (@{
                type = 'function_call'; id = 'wb-sub-1'; sessionId = $subSession;
                cwd = 'C:\acceptance\workspace\tokenscope'; timestamp = 1785648000000;
                providerData = @{
                    messageId = 'wb-sub-msg-1'; model = 'claude-sonnet-4-5';
                    requestModelId = 'claude-sonnet-4-5';
                    rawUsage = @{
                        prompt_tokens = 100; completion_tokens = 40; total_tokens = 140;
                        prompt_cache_hit_tokens = 20; prompt_cache_miss_tokens = 80;
                        prompt_tokens_details = @{ cached_tokens = 20 }
                    }
                }
            } | ConvertTo-Json -Compress -Depth 10)
        )
        $wbSubLog = Join-Path (Join-Path $wbProject $app.session) 'subagents\agent-abc12345.jsonl'
        New-AcceptanceDirectory -Path (Split-Path -Parent $wbSubLog)
        Write-Utf8NewLineLF -Path $wbSubLog -Content (($wbSub -join "`n") + "`n")
        Record-File -Path $wbSubLog
    }
    Write-Stage 'workbuddy-jsonl'
}


# AG06: dedicated profile; default and unified counts stay unchanged.
if ($AcceptanceProfile -eq 'antigravity') {
    $agyTranscript = '.system_generated\logs\transcript.jsonl'
    $agyMain = @(
        @{ step_index = 0; type = 'USER_INPUT'; source = 'USER_EXPLICIT'; status = 'DONE';
           content = '<USER_REQUEST>Fixture request</USER_REQUEST><USER_SETTINGS_CHANGE>The user changed setting `Model Selection` from None to Synthetic Agy Model (High). </USER_SETTINGS_CHANGE>' },
        @{ step_index = 1; type = 'PLANNER_RESPONSE'; source = 'MODEL'; status = 'DONE';
           created_at = '2026-10-07T06:00:01Z'; input_tokens = 40; output_tokens = 20; cache_read_tokens = 10 },
        @{ step_index = 2; type = 'USER_INPUT'; source = 'USER_EXPLICIT'; status = 'DONE';
           content = '<USER_REQUEST>Quoted: <USER_SETTINGS_CHANGE>The user changed setting `Model Selection` from None to Fixture Fake Model. </USER_SETTINGS_CHANGE></USER_REQUEST>' },
        @{ step_index = 3; type = 'CHECKPOINT'; source = 'SYSTEM'; status = 'DONE';
           created_at = '2026-10-07T06:00:03Z'; input_tokens = 9; output_tokens = 2; cache_read_tokens = 3 },
        @{ step_index = 4; type = 'PLANNER_RESPONSE'; source = 'MODEL'; status = 'DONE';
           created_at = '2026-10-07T06:00:04Z'; model = 'agy-fixture-explicit'; input_tokens = 31; output_tokens = 5; cache_read_tokens = 2 },
        @{ step_index = 5; type = 'PLANNER_RESPONSE'; source = 'MODEL'; status = 'RUNNING';
           created_at = '2026-10-07T06:00:05Z'; model = 'must-not-be-counted'; input_tokens = 999; output_tokens = 999 }
    )
    $agyChild = @(
        @{ step_index = 0; type = 'PLANNER_RESPONSE'; source = 'MODEL'; status = 'DONE';
           created_at = '2026-10-07T06:01:00Z'; input_tokens = 13; output_tokens = 7; cache_read_tokens = 11 }
    )
    $agyUnmapped = @(
        @{ step_index = 0; type = 'PLANNER_RESPONSE'; source = 'MODEL'; status = 'DONE';
           created_at = '2026-10-07T06:02:00Z'; model = 'agy-fixture-explicit'; input_tokens = 17; output_tokens = 4; cache_write_tokens = 5 }
    )
    foreach ($fixture in @(
        @{ session = 'agy-fixture-main'; rows = $agyMain },
        @{ session = 'agy-fixture-child'; rows = $agyChild },
        @{ session = 'agy-fixture-unmapped'; rows = $agyUnmapped }
    )) {
        $log = Join-Path $agyDir ("brain\" + $fixture.session + "\" + $agyTranscript)
        $lines = @($fixture.rows | ForEach-Object { $_ | ConvertTo-Json -Compress })
        if ($fixture.session -eq 'agy-fixture-main') { $lines += '{bad-json' }
        Write-Utf8NewLineLF -Path $log -Content ($lines -join "`n")
        Record-File -Path $log
    }
    $agyDb = Join-Path $agyDir 'conversation_summaries.db'
    $maker = Join-Path $PSScriptRoot 'make_antigravity_workspace_fixture.py'
    foreach ($target in @($agyDb, "$agyDb-journal", "$agyDb-wal", "$agyDb-shm")) {
        Assert-AcceptanceWriteTarget -Path $target
    }
    & python -B $maker $agyDb
    if ($LASTEXITCODE -ne 0) { throw "Antigravity workspace fixture failed: $LASTEXITCODE" }
    Record-File -Path $agyDb
    if ($NativeModelFixture) {
        New-AcceptanceDirectory -Path $agyNativeDbDir
        foreach ($target in @($agyNativeDb, "$agyNativeDb-journal", "$agyNativeDb-wal", "$agyNativeDb-shm")) {
            Assert-AcceptanceWriteTarget -Path $target
        }
        & python -B $maker --native-model $agyNativeDb
        if ($LASTEXITCODE -ne 0) { throw "Antigravity native model fixture failed: $LASTEXITCODE" }
        Record-File -Path $agyNativeDb
    }
    Write-Stage 'antigravity-fixture'
}

# ── 4. 有效价格（外置 pricing.toml） ───────────────────────────────
if (-not $SkipPricing) {
    $pricing = @'
# 验收专用合成价格表（不是任何真实渠道账单）
[[model]]
prefix = "claude-sonnet-4-5"
input = 3.0
output = 15.0
cache_write = 3.75
cache_read = 0.3

[[model]]
prefix = "gpt-5-codex"
input = 1.25
output = 10.0

# 故意留一个未收录模型：mystery-model 必须始终显示"未知"，不得按 0 静默
'@
    $pricingPath = Join-Path $dataDir 'pricing.toml'
    Write-Utf8NewLineLF -Path $pricingPath -Content $pricing
    Record-File -Path $pricingPath
    Write-Stage 'pricing-toml'
}

if ($AcceptanceProfile -ne 'default') {
    if (-not $SkipPricing) {
        $pricing = @'
# 合成渠道价格，所有币值仅用于验收断言。
[[model]]
prefix = "external/claude-opus-5-5"
input = 8.0
output = 30.0
cache_write = 10.0

[[model.schedule]]
label = "合成峰谷"
timezone = "Asia/Shanghai"
[[model.schedule.period]]
label = "峰时"
start_time = "09:00"
end_time = "18:00"
input = 12.0
output = 35.0
[[model.schedule.period]]
label = "谷时"
start_time = "00:00"
end_time = "09:00"
input = 2.0
output = 10.0

[[model]]
prefix = "incomplete/claude-opus-5-5"
input = 999.0

[[model]]
prefix = "external/gpt-5.6"
input = 4.0
output = 20.0
cache_read = 0.4
cache_write = 5.0
[[model.segment]]
label = "不超过272K"
min_tokens = 0
max_tokens = 272001
input = 4.0
output = 20.0
cache_read = 0.4
cache_write = 5.0
[[model.segment]]
label = "超过272K"
min_tokens = 272001
input = 8.0
output = 30.0
cache_read = 0.8
cache_write = 10.0

[[model_policy]]
prefix = "claude-opus-5-5"
channel = "external"
source = "external"
cache_read = "same_as_input"
'@
        if ($AcceptanceProfile -eq 'antigravity') {
            $pricing += @"


[[model]]
prefix = "synthetic-agy-model-high"
input = 2.0
output = 3.0
cache_read = 1.0

[[model]]
prefix = "provider/unknown"
input = 100.0
output = 100.0
cache_read = 100.0
"@
        }
        Write-Utf8NewLineLF -Path $pricingPath -Content $pricing
        Record-File -Path $pricingPath
    }
    Write-Stage 'ccs-fixture-start'
    $ccsPath = Join-Path $rootFull 'sources\cc-switch\cc-switch.db'
    Assert-AcceptanceWriteTarget -Path $ccsPath
    $maker = Join-Path $PSScriptRoot 'make_ccs_fixture.py'
    & python -B $maker $ccsPath
    if ($LASTEXITCODE -ne 0) { throw "CCS 合成 fixture 生成失败，退出 $LASTEXITCODE" }
    Record-File -Path $ccsPath
    Write-Stage 'ccs-fixture-done'
}

# ── 5. 设置：显式两来源目录 + 关闭自动同步（验收期间绝不联网）+ 同意基线 ─
# privacy_policy_accepted = true 是**验收用的已同意基线**：既有场景直接覆盖
# 同意后的业务路径；同意记录带当前共同同意修订号（隐私政策 + 用户许可
# 协议同一次保存写入四项），与真实同意保存的形态一致。未同意场景
# （native-acceptance.mjs 的 privacy-consent-gate / privacy-accept-restart /
# privacy-preseeded 的旧修订形态）由驱动脚本在启动前改写这几行来构造。
$settings = @"
# 验收专用设置（由 scripts/prepare-native-acceptance.ps1 生成）
privacy_policy_accepted = true
privacy_policy_revision = $consentRevision
user_agreement_accepted = true
user_agreement_revision = $consentRevision
price_auto_sync = false

[sources.claude]
enabled = true
dir = "$($claudeDir -replace '\\','/')"

[sources.codex]
enabled = true
dir = "$($codexDir -replace '\\','/')"

[sources.workbuddy]
enabled = true

[sources.workbuddy_ai]
enabled = true
"@
$settingsPath = Join-Path $dataDir 'settings.toml'
Write-Utf8NewLineLF -Path $settingsPath -Content $settings
Record-File -Path $settingsPath
Write-Stage 'settings'

# ── 6. manifest：绝对路径清单 + 初始散列 ──────────────────────────
$manifest = [ordered]@{
    kind                = 'tokenscope-native-acceptance'
    root                = $rootFull
    data_dir            = $dataDir
    claude_source_dir   = $claudeDir
    claude_projects_dir = (Join-Path $claudeDir 'projects')
    codex_sessions_dir  = (Join-Path $codexDir 'sessions')
    codex_source_dir    = $codexDir
    antigravity_cli_source_dir = if ($AcceptanceProfile -eq 'antigravity') { $agyDir } else { $null }
    webview_data_dir    = $webviewDir
    env_var             = @{ name = 'TOKENSCOPE_ACCEPTANCE_ROOT'; value = $rootFull }
    price_auto_sync     = $false
    profile             = $AcceptanceProfile
    claude_events       = $Events
    files               = $written.Values
    prepared_at         = (Get-Date).ToString('o')
    script              = 'scripts/prepare-native-acceptance.ps1'
}
$manifest | ConvertTo-Json -Depth 6 | ForEach-Object { Write-Utf8NewLineLF -Path $manifestPath -Content $_ }

Write-Host "验收隔离根已准备：$rootFull"
Write-Host "  数据目录 = $dataDir"
Write-Host "  来源目录 = $claudeDir | $codexDir"
Write-Host "  WebView  = $webviewDir"
Write-Host "  清单     = $manifestPath（$($written.Count) 个文件，含 SHA256）"
Write-Stage 'done'
Write-Host "下一步：设置环境变量 TOKENSCOPE_ACCEPTANCE_ROOT 后启动 acceptance 构建"
