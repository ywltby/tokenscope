#Requires -Version 7
param([string]$InstallerPath, [string]$OutDir)

function Find-PackagedWebViewSymbols {
    param([byte[]]$Image)
    $symbols = @('WebView2Loader.dll', 'CreateCoreWebView2Environment',
        'GetAvailableCoreWebView2BrowserVersionString', 'ICoreWebView2Controller')
    # Latin-1 is a lossless byte-to-character mapping. Search ASCII and UTF-16LE
    # API symbols without rejecting the intentional legacy migration messages.
    $raw = [Text.Encoding]::Latin1.GetString($Image)
    foreach ($symbol in $symbols) {
        $wide = [Text.Encoding]::Latin1.GetString([Text.Encoding]::Unicode.GetBytes($symbol))
        if ($raw.Contains($symbol, [StringComparison]::OrdinalIgnoreCase) -or
            $raw.Contains($wide, [StringComparison]::OrdinalIgnoreCase)) {
            Write-Output $symbol
        }
    }
}

function Assert-PackagedBuild {
    param([string[]]$Lines)
    foreach ($field in @('GOOS=windows', 'GOARCH=amd64', 'CGO_ENABLED=0')) {
        $name = ($field -split '=', 2)[0]
        $actual = @($Lines -cmatch ('^\s*build\s+' + [regex]::Escape($name) + '='))
        if ($actual.Count -ne 1 -or $actual[0] -cnotmatch ('^\s*build\s+' + [regex]::Escape($field) + '\s*$')) {
            throw "正式包构建字段不匹配 $field"
        }
    }
    $entry = @($Lines -cmatch '^\s*path\s+github\.com/ywltby/tokenscope/cmd/tokenscope\s*$')
    $mygo = @($Lines -cmatch '^\s*dep\s+github\.com/egoist/mygo\s+v0\.11\.1\s+h1:\S+\s*$')
    if ($entry.Count -ne 1 -or $mygo.Count -ne 1 -or ($Lines -match '^\s*=>')) {
        throw '正式包必须使用 TokenScope Go 入口与未替换的 MyGo v0.11.1'
    }
    $tagOptions = @($Lines -cmatch '^\s*build\s+-tags=')
    if ($tagOptions.Count -ne 1) { throw '正式包缺少唯一构建标签记录' }
    $tags = (($tagOptions[0] -creplace '^\s*build\s+-tags=', '').Trim('"') -split '[\s,]+')
    if ($tags -cnotcontains 'mygo_nowebview' -or $tags -cnotcontains 'mygo_noinspector' -or
        $tags -ccontains 'acceptance' -or $tags -ccontains 'automation') {
        throw "正式包标签不符合约束 $($tags -join ',')"
    }
}

function Get-PackagedSourceStamp {
    param([string[]]$Lines)
    $revisions = @($Lines -cmatch '^\s*build\s+vcs\.revision=[0-9a-f]{40}$')
    $states = @($Lines -cmatch '^\s*build\s+vcs\.modified=(true|false)$')
    if ($revisions.Count -ne 1 -or $states.Count -ne 1) {
        throw '包内主程序必须含有明确的源提交与工作树状态'
    }
    return @{
        commit = ($revisions[0] -csplit '=', 2)[1]
        dirty = (($states[0] -csplit '=', 2)[1] -ceq 'true')
    }
}

function Assert-PackageEvidencePath {
    param([string]$Directory, [string]$ProtectedData)
    if ($Directory.Equals($ProtectedData, [StringComparison]::OrdinalIgnoreCase) -or
        $Directory.StartsWith($ProtectedData + '\', [StringComparison]::OrdinalIgnoreCase)) {
        throw '证据目录不能位于真实用户数据目录中'
    }
    $ancestor = [IO.DirectoryInfo]::new($Directory)
    while ($ancestor) {
        $item = Get-Item -LiteralPath $ancestor.FullName -Force -ErrorAction SilentlyContinue
        if ($item -and (-not $item.PSIsContainer -or ($item.Attributes -band [IO.FileAttributes]::ReparsePoint))) {
            throw "证据路径不是普通目录 $($ancestor.FullName)"
        }
        $ancestor = $ancestor.Parent
    }
    foreach ($name in @('go-package-smoke.json', 'go-package-window.png')) {
        if (Get-Item -LiteralPath (Join-Path $Directory $name) -Force -ErrorAction SilentlyContinue) {
            throw '请为本次正式包验证选择尚未写入同名证据的目录'
        }
    }
}

function Initialize-PackageWindowProbe {
    Add-Type -AssemblyName UIAutomationClient
    Add-Type -AssemblyName System.Drawing.Common
    if ('TokenScopePackageWindow' -as [type]) { return }
    Add-Type -TypeDefinition @'
using System;
using System.Runtime.InteropServices;
public static class TokenScopePackageWindow {
    [StructLayout(LayoutKind.Sequential)] public struct Rect { public int Left, Top, Right, Bottom; }
    [StructLayout(LayoutKind.Sequential)] public struct Point { public int X, Y; }
    [DllImport("user32.dll")] public static extern IntPtr SetThreadDpiAwarenessContext(IntPtr context);
    [DllImport("user32.dll")] public static extern bool GetClientRect(IntPtr hwnd, out Rect rect);
    [DllImport("user32.dll")] public static extern bool ClientToScreen(IntPtr hwnd, ref Point point);
    [DllImport("user32.dll")] public static extern bool IsWindowVisible(IntPtr hwnd);
    [DllImport("user32.dll")] public static extern uint GetDpiForWindow(IntPtr hwnd);
    [DllImport("user32.dll")] public static extern bool SetForegroundWindow(IntPtr hwnd);
    [DllImport("user32.dll")] public static extern IntPtr GetForegroundWindow();
    [DllImport("user32.dll")] private static extern IntPtr WindowFromPoint(Point point);
    [DllImport("user32.dll")] private static extern IntPtr GetAncestor(IntPtr hwnd, uint flags);
    public static bool OwnsPoint(IntPtr window, int x, int y) {
        return GetAncestor(WindowFromPoint(new Point { X=x, Y=y }), 2) == window;
    }
}
'@
}

function Get-PackagedConsentWindow {
    param([Diagnostics.Process]$Process)
    $watch = [Diagnostics.Stopwatch]::StartNew()
    $nameProperty = [System.Windows.Automation.AutomationElement]::NameProperty
    $en = [System.Windows.Automation.PropertyCondition]::new($nameProperty, 'Accept and continue')
    $zh = [System.Windows.Automation.PropertyCondition]::new($nameProperty, '同意并继续')
    $name = [System.Windows.Automation.OrCondition]::new($en, $zh)
    $kind = [System.Windows.Automation.PropertyCondition]::new(
        [System.Windows.Automation.AutomationElement]::ControlTypeProperty,
        [System.Windows.Automation.ControlType]::Button)
    $condition = [System.Windows.Automation.AndCondition]::new($kind, $name)
    while ($watch.Elapsed.TotalSeconds -lt 20) {
        $Process.Refresh()
        if ($Process.HasExited) { throw "解包的程序未渲染窗口，退出码 $($Process.ExitCode)" }
        $window = $Process.MainWindowHandle
        if ($window -ne [IntPtr]::Zero -and [TokenScopePackageWindow]::IsWindowVisible($window)) {
            try {
                $root = [System.Windows.Automation.AutomationElement]::FromHandle($window)
                $button = $root.FindFirst([System.Windows.Automation.TreeScope]::Descendants, $condition)
                if ($null -ne $button -and $root.Current.ProcessId -eq $Process.Id -and
                    $button.Current.IsEnabled -and -not $button.Current.IsOffscreen) {
                    return @{ Handle = $window; Label = $button.Current.Name }
                }
            }
            catch [System.Windows.Automation.ElementNotAvailableException] {
                # The first native layout may replace its UIA tree before the next frame.
            }
        }
        Start-Sleep -Milliseconds 150
    }
    throw '未在解包程序的可见原生窗口中观测到隐私同意控件'
}

function Save-PackagedWindow {
    param([IntPtr]$Window, [string]$Screenshot)
    $before = [TokenScopePackageWindow]::SetThreadDpiAwarenessContext([IntPtr](-4))
    try {
        $rect = [TokenScopePackageWindow+Rect]::new()
        $origin = [TokenScopePackageWindow+Point]::new()
        if (-not [TokenScopePackageWindow]::GetClientRect($Window, [ref]$rect) -or
            -not [TokenScopePackageWindow]::ClientToScreen($Window, [ref]$origin)) {
            throw '无法读取已渲染窗口的客户区'
        }
        $width = $rect.Right - $rect.Left
        $height = $rect.Bottom - $rect.Top
        if ($width -lt 320 -or $height -lt 200) { throw '原生窗口没有可验证的客户区尺寸' }
        [void][TokenScopePackageWindow]::SetForegroundWindow($Window)
        Start-Sleep -Milliseconds 250
        if ([TokenScopePackageWindow]::GetForegroundWindow() -ne $Window) {
            throw '被测窗口未能成为前台，拒绝保存桌面上的其他内容'
        }
        foreach ($y in @(5, [int]($height / 2), ($height - 5))) {
            foreach ($x in @(5, [int]($width / 2), ($width - 5))) {
                if (-not [TokenScopePackageWindow]::OwnsPoint($Window, $origin.X + $x, $origin.Y + $y)) {
                    throw '被测窗口客户区被遮挡，拒绝保存桌面上的其他内容'
                }
            }
        }
        $bitmap = [Drawing.Bitmap]::new($width, $height)
        try {
            $graphics = [Drawing.Graphics]::FromImage($bitmap)
            try { $graphics.CopyFromScreen($origin.X, $origin.Y, 0, 0, $bitmap.Size) }
            finally { $graphics.Dispose() }
            if ([TokenScopePackageWindow]::GetForegroundWindow() -ne $Window) {
                throw '取像时前台窗口已变化'
            }
            $colors = [Collections.Generic.HashSet[int]]::new()
            for ($y = 5; $y -lt $height; $y += [Math]::Max(1, [int]($height / 38))) {
                for ($x = 5; $x -lt $width; $x += [Math]::Max(1, [int]($width / 52))) {
                    [void]$colors.Add($bitmap.GetPixel($x, $y).ToArgb())
                }
            }
            if ($colors.Count -lt 8) { throw '采集画面接近空白，不能证明原生窗口完成绘制' }
            $png = [IO.File]::Open($Screenshot, [IO.FileMode]::CreateNew, [IO.FileAccess]::Write)
            try { $bitmap.Save($png, [Drawing.Imaging.ImageFormat]::Png) }
            finally { $png.Dispose() }
            return @{ width_px = $width; height_px = $height; sampled_colors = $colors.Count
                      os_window_dpi = [TokenScopePackageWindow]::GetDpiForWindow($Window) }
        }
        finally { $bitmap.Dispose() }
    }
    finally {
        if ($before -ne [IntPtr]::Zero) { [void][TokenScopePackageWindow]::SetThreadDpiAwarenessContext($before) }
    }
}

if ($MyInvocation.InvocationName -eq '.') { return }
$ErrorActionPreference = 'Stop'
if (-not $InstallerPath -or -not $OutDir) { throw '请提供 InstallerPath 和 OutDir' }
$installer = (Resolve-Path -LiteralPath $InstallerPath).Path
$out = $ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($OutDir)
$homeFolder = [Environment]::GetFolderPath([Environment+SpecialFolder]::UserProfile)
if (-not $homeFolder) { throw '无法确定真实 Windows 用户目录' }
$data = [IO.Path]::GetFullPath((Join-Path $homeFolder '.tokenscope'))
Assert-PackageEvidencePath $out $data
if (Get-Process -Name tokenscope -ErrorAction SilentlyContinue) {
    throw '已有 TokenScope 进程，拒绝让正式包探测唤起现有实例'
}
$repo = (Resolve-Path -LiteralPath (Join-Path $PSScriptRoot '..')).Path
$config = Get-Content -LiteralPath (Join-Path $repo 'mygo.json') -Raw -Encoding utf8 | ConvertFrom-Json
if ((Split-Path -Leaf $installer) -cne "tokenscope-setup-$($config.version)-amd64.exe") {
    throw '待验证安装包不符合 MyGo 正式文件名'
}
[void](New-Item -ItemType Directory -Force -Path $out)
$parent = [string](python -B -X utf8 -c "import sys; sys.path.insert(0, sys.argv[1]); from run_go_tests import configured_temp_parent; print(configured_temp_parent())" (Join-Path $repo 'scripts'))
if ($LASTEXITCODE -or -not [IO.Path]::IsPathFullyQualified($parent)) { throw '无法确定隔离验证的 Windows TEMP' }
$sandbox = Join-Path $parent ('p-' + [Guid]::NewGuid().ToString('N').Substring(0, 10))
$runtime = Join-Path $sandbox 'run'
if ([Text.Encoding]::UTF8.GetByteCount((Join-Path $runtime 'mygo-4294967295-000000000000.sock')) -ge 100) {
    throw '私有运行目录超出 MyGo 单实例 socket 长度，拒绝回退公用路径'
}
[void](New-Item -ItemType Directory -Path $sandbox)
$proc = $null
$verified = $false
Push-Location -LiteralPath $repo
try {
    $payload = Join-Path $sandbox 'payload'
    python -B -X utf8 -c "import sys; sys.path.insert(0, 'scripts'); from release_assets import extract_payload; extract_payload(sys.argv[1], sys.argv[2])" $installer $payload
    if ($LASTEXITCODE) { throw 'NSIS 主程序提取失败' }
    $exe = Join-Path $payload 'tokenscope.exe'
    $build = @(go version -m $exe)
    if ($LASTEXITCODE) { throw '包内主程序缺少 Go 构建记录' }
    Assert-PackagedBuild $build
    $origin = Get-PackagedSourceStamp $build
    $sha = git rev-parse HEAD
    if ($LASTEXITCODE -or $origin.commit -cne $sha) {
        throw '解包主程序的源提交与当前检出不一致'
    }
    if ($env:GITHUB_ACTIONS -eq 'true' -and $origin.dirty) {
        throw 'CI 正式包必须从干净检出构建'
    }
    $symbols = @(Find-PackagedWebViewSymbols ([IO.File]::ReadAllBytes($exe)))
    if ($symbols.Count) { throw "正式包包含 WebView2 符号 $($symbols -join ', ')" }

    $profile = Join-Path $sandbox 'home'
    $socket = Join-Path $sandbox 'automation.sock'
    $invalidRoot = Join-Path $sandbox 'not-an-acceptance-root'
    $launch = [Diagnostics.ProcessStartInfo]::new($exe)
    $launch.UseShellExecute = $false
    $launch.WorkingDirectory = $payload
    $vars = @{ HOME = $profile; USERPROFILE = $profile; APPDATA = (Join-Path $sandbox 'appdata')
               LOCALAPPDATA = (Join-Path $sandbox 'local'); TEMP = (Join-Path $sandbox 'tmp')
               TMP = (Join-Path $sandbox 'tmp'); XDG_RUNTIME_DIR = $runtime
               MYGO_LOCALE = 'en'; MYGO_AUTOMATION = $socket
               TOKENSCOPE_ACCEPTANCE_ROOT = $invalidRoot }
    foreach ($folder in @($profile, $vars.APPDATA, $vars.LOCALAPPDATA, $vars.TEMP, $runtime)) {
        [void](New-Item -ItemType Directory -Path $folder)
    }
    foreach ($key in $vars.Keys) { $launch.Environment[$key] = $vars[$key] }
    Initialize-PackageWindowProbe
    $proc = [Diagnostics.Process]::Start($launch)
    $observed = Get-PackagedConsentWindow $proc
    $shot = Join-Path $out 'go-package-window.png'
    $pixels = Save-PackagedWindow $observed.Handle $shot
    $entries = @(Get-ChildItem -LiteralPath $sandbox -Force)
    if ($entries.Name -contains 'automation.sock' -or $entries.Name -contains 'not-an-acceptance-root') {
        throw '正式包错误响应了验收环境变量'
    }
    if (Test-Path -LiteralPath (Join-Path $profile '.tokenscope')) {
        throw '未同意时正式包创建了业务数据目录'
    }
    $evidence = [ordered]@{
        source_commit = $sha
        source_tree_dirty = $origin.dirty
        version = $config.version
        installer_name = (Split-Path -Leaf $installer)
        installer_sha256 = (Get-FileHash -LiteralPath $installer -Algorithm SHA256).Hash.ToLowerInvariant()
        executable_sha256 = (Get-FileHash -LiteralPath $exe -Algorithm SHA256).Hash.ToLowerInvariant()
        webview2_symbols = @()
        automation_env_ignored = $true
        privacy_gate_control = $observed.Label
        native_pixels = $pixels
        screenshot = (Split-Path -Leaf $shot)
    } | ConvertTo-Json -Depth 5
    $json = [IO.File]::Open((Join-Path $out 'go-package-smoke.json'), [IO.FileMode]::CreateNew, [IO.FileAccess]::Write)
    try {
        $text = [Text.UTF8Encoding]::new($false).GetBytes($evidence.Replace([string][char]13, '') + [char]10)
        $json.Write($text, 0, $text.Length)
    }
    finally { $json.Dispose() }
    $verified = $true
}
finally {
    if ($proc -and -not $proc.HasExited) {
        # The owned process is still on the privacy gate. Do not consent or
        # affect any other instance merely to close this disposable probe.
        $proc.Kill()
        if (-not $proc.WaitForExit(5000)) { throw '无法收尾独立启动的验证进程' }
    }
    if ($null -ne $proc) { $proc.Dispose() }
    Pop-Location
    if ($verified) {
        python -B -X utf8 (Join-Path $PSScriptRoot 'windows_recycle_target.py') $sandbox $parent
        if ($LASTEXITCODE) { throw '解包临时目录未取得 Windows 回收站收据' }
    } else {
        Write-Output "已保留失败现场 $sandbox"
    }
}
Write-Output "已验证正式包原生绘制和启动隔离 $(Join-Path $out 'go-package-smoke.json')"
