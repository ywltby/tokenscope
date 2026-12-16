<#
.SYNOPSIS
    Native acceptance window helper (RC11): read the real window rect or ask
    the window to close, from outside the application.

.DESCRIPTION
    -Action rect  -> prints "PID <id> RECT x,y,w,h" (physical pixels)
    -Action close -> posts WM_CLOSE to the window (the same request the title
                     bar button makes), prints "CLOSED true|false"

    Only the process resolved by -ProcessId (or -Name) is touched. ASCII-only
    source so Windows PowerShell 5.1 parses it without a BOM.
#>
[CmdletBinding()]
param(
    [int]$ProcessId = 0,
    [string]$Name = 'tokenscope',
    [ValidateSet('rect', 'close', 'mainrect', 'dpi', 'minimize', 'restore', 'geometry', 'resize', 'state', 'foreground', 'theme', 'capture-frame')]
    [string]$Action = 'rect',
    [int]$Width = 0,
    [int]$Height = 0,
    [string]$OutPath
)

$ErrorActionPreference = 'Stop'
if (-not ('TsActWin' -as [type])) {
    Add-Type -TypeDefinition @'
using System;
using System.Text;
using System.Runtime.InteropServices;
public static class TsActWin {
    public delegate bool EnumProc(IntPtr h, IntPtr l);
    [DllImport("user32.dll")] public static extern bool EnumWindows(EnumProc cb, IntPtr l);
    [DllImport("user32.dll")] public static extern uint GetWindowThreadProcessId(IntPtr h, out uint pid);
    [DllImport("user32.dll")] public static extern bool IsWindowVisible(IntPtr h);
    [DllImport("user32.dll", CharSet=CharSet.Unicode)] public static extern int GetWindowText(IntPtr h, StringBuilder text, int count);
    [DllImport("user32.dll")] public static extern bool GetWindowRect(IntPtr h, out RECT r);
    [DllImport("user32.dll")] public static extern bool GetClientRect(IntPtr h, out RECT r);
    [DllImport("user32.dll")] public static extern bool SetWindowPos(IntPtr h, IntPtr after, int x, int y, int w, int height, uint flags);
    public static string Geometry(int pid) {
        IntPtr h = Find(pid); RECT r;
        if (h == IntPtr.Zero || !GetClientRect(h, out r)) throw new Exception("Missing owned window");
        return string.Format("{{\"width\":{0},\"height\":{1},\"dpi\":{2}}}", r.Right-r.Left, r.Bottom-r.Top, GetDpiForWindow(h));
    }
    public static bool Resize(int pid, int width, int height) {
        IntPtr h = Find(pid); RECT outer, client;
        if (h == IntPtr.Zero || width <= 0 || height <= 0) return false;
        ShowWindowAsync(h, 9);
        if (!GetWindowRect(h, out outer) || !GetClientRect(h, out client)) return false;
        return SetWindowPos(h, IntPtr.Zero, 0, 0,
            width + (outer.Right-outer.Left) - (client.Right-client.Left),
            height + (outer.Bottom-outer.Top) - (client.Bottom-client.Top), 0x0006);
    }
    [DllImport("user32.dll")] public static extern IntPtr GetParent(IntPtr h);
    [DllImport("user32.dll")] public static extern bool PostMessage(IntPtr h, uint msg, IntPtr wparam, IntPtr lparam);
    [DllImport("user32.dll")] public static extern bool SetProcessDPIAware();
    [DllImport("user32.dll")] public static extern uint GetDpiForWindow(IntPtr h);
    [DllImport("user32.dll")] public static extern bool ShowWindowAsync(IntPtr h, int command);
    [DllImport("user32.dll")] public static extern bool IsIconic(IntPtr h);
    [DllImport("user32.dll")] public static extern bool SetForegroundWindow(IntPtr h);
    [DllImport("user32.dll")] public static extern IntPtr GetForegroundWindow();
    [DllImport("user32.dll")] static extern IntPtr WindowFromPoint(POINT p);
    [DllImport("user32.dll")] static extern IntPtr GetAncestor(IntPtr h, uint flags);
    [DllImport("user32.dll")] static extern bool GetCursorPos(out POINT p);
    [DllImport("user32.dll")] static extern bool SetCursorPos(int x, int y);
    [DllImport("user32.dll")] static extern void mouse_event(uint flags, uint x, uint y, uint data, UIntPtr extraInfo);
    [DllImport("dwmapi.dll")] static extern int DwmGetWindowAttribute(IntPtr h, int attribute, out int value, int size);
    [DllImport("dwmapi.dll")] static extern int DwmGetWindowAttribute(IntPtr h, int attribute, out RECT value, int size);
    [DllImport("dwmapi.dll")] public static extern int DwmFlush();
    [DllImport("user32.dll")] static extern IntPtr GetDC(IntPtr h);
    [DllImport("user32.dll")] static extern int ReleaseDC(IntPtr h, IntPtr dc);
    [DllImport("gdi32.dll")] static extern uint GetPixel(IntPtr dc, int x, int y);
    [DllImport("dwmapi.dll")] public static extern int DwmIsCompositionEnabled(out bool enabled);
    [DllImport("uxtheme.dll")] public static extern bool IsThemeActive();
    [DllImport("uxtheme.dll")] public static extern bool IsAppThemed();
    public static int Attribute(IntPtr h, int id) {
        int value;
        int hr = DwmGetWindowAttribute(h, id, out value, sizeof(int));
        return hr == 0 ? value : hr;
    }
    public static int CaptionPixel(IntPtr h, RECT frame) {
        POINT pt = new POINT { X = (frame.Left + frame.Right) / 2,
            Y = frame.Top + (int)(GetDpiForWindow(h) / 8) };
        if (GetAncestor(WindowFromPoint(pt), 2) != h) return -1;
        var dc = GetDC(IntPtr.Zero);
        if (dc == IntPtr.Zero) return -1;
        try { return (int)GetPixel(dc, pt.X, pt.Y); }
        finally { ReleaseDC(IntPtr.Zero, dc); }
    }

    public static RECT VisibleFrame(IntPtr h) {
        RECT r;
        int result = DwmGetWindowAttribute(h, 9, out r, Marshal.SizeOf(typeof(RECT)));
        if (result != 0) Marshal.ThrowExceptionForHR(result);
        return r;
    }
    public static bool ActivateForCapture(IntPtr h, RECT frame) {
        if (GetForegroundWindow() == h) return true;
        SetForegroundWindow(h);
        DwmFlush();
        if (GetForegroundWindow() == h) return true;
        // A background process may be refused SetForegroundWindow.
        // Click only the owned caption, and only if it is the hit target.
        POINT original;
        if (!GetCursorPos(out original)) return false;
        POINT target = new POINT { X = (frame.Left + frame.Right) / 2,
            Y = frame.Top + (int)(GetDpiForWindow(h) / 12) };
        const uint posFlags = 0x0013; // NOSIZE | NOMOVE | NOACTIVATE
        if (!SetWindowPos(h, new IntPtr(-1), 0, 0, 0, 0, posFlags)) return false;
        try {
            DwmFlush();
            if (GetAncestor(WindowFromPoint(target), 2) != h || !SetCursorPos(target.X, target.Y)) return false;
            mouse_event(0x0002, 0, 0, 0, UIntPtr.Zero);
            mouse_event(0x0004, 0, 0, 0, UIntPtr.Zero);
            for (int i = 0; i < 25 && GetForegroundWindow() != h; i++) System.Threading.Thread.Sleep(20);
            return GetForegroundWindow() == h;
        }
        finally {
            SetCursorPos(original.X, original.Y);
            SetWindowPos(h, new IntPtr(-2), 0, 0, 0, 0, posFlags);
        }
    }
    public static bool UsesDarkFrame(int pid, int attribute) {
        IntPtr h = Find(pid);
        if (h == IntPtr.Zero) throw new Exception("Missing owned window");
        int dark;
        int result = DwmGetWindowAttribute(h, attribute, out dark, sizeof(int));
        if (result != 0) Marshal.ThrowExceptionForHR(result);
        return dark != 0;
    }
    public static bool ChangeState(int pid, bool minimized) {
        IntPtr h = Find(pid);
        if (h == IntPtr.Zero) return false;
        ShowWindowAsync(h, minimized ? 6 : 9);
        for (int i = 0; i < 40 && IsIconic(h) != minimized; i++) System.Threading.Thread.Sleep(50);
        if (!minimized) SetForegroundWindow(h);
        return IsIconic(h) == minimized;
    }
    [StructLayout(LayoutKind.Sequential)] public struct RECT { public int Left, Top, Right, Bottom; }
    [StructLayout(LayoutKind.Sequential)] struct POINT { public int X, Y; }
    static IntPtr _found = IntPtr.Zero;
    public static IntPtr Find(int pid) {
        _found = IntPtr.Zero;
        EnumWindows((h, l) => {
            uint wp; GetWindowThreadProcessId(h, out wp);
            if ((int)wp != pid || !IsWindowVisible(h) || GetParent(h) != IntPtr.Zero) return true;
            // WebView2 may create visible, zero-sized auxiliary top-level windows.
            // Bind all operations to the configured application title, not enumeration order.
            var title = new StringBuilder(256); GetWindowText(h, title, title.Capacity);
            if (title.ToString() == "TokenScope") { _found = h; return false; }
            return true;
        }, IntPtr.Zero);
        return _found;
    }
    // Find the title-bound top-level window even when it is hidden/minimized.
    public static IntPtr FindAny(int pid) {
        _found = IntPtr.Zero;
        EnumWindows((h, l) => {
            uint wp; GetWindowThreadProcessId(h, out wp);
            if ((int)wp != pid || GetParent(h) != IntPtr.Zero) return true;
            var title = new StringBuilder(256); GetWindowText(h, title, title.Capacity);
            if (title.ToString() == "TokenScope") { _found = h; return false; }
            return true;
        }, IntPtr.Zero);
        return _found;
    }
    public static string State(int pid) {
        IntPtr h = FindAny(pid);
        bool found = h != IntPtr.Zero;
        bool visible = found && IsWindowVisible(h);
        bool minimized = found && IsIconic(h);
        string rect = "none";
        if (found) {
            RECT r;
            if (GetWindowRect(h, out r)) rect = string.Format("{0},{1},{2},{3}", r.Left, r.Top, r.Right - r.Left, r.Bottom - r.Top);
        }
        return string.Format("STATE found {0} hwnd {1} visible {2} minimized {3} rect {4}",
            found ? "true" : "false", h, visible ? "true" : "false",
            minimized ? "true" : "false", rect);
    }
    public static string Foreground(int pid) {
        IntPtr h = FindAny(pid);
        IntPtr fg = GetForegroundWindow();
        uint fgPid = 0;
        if (fg != IntPtr.Zero) GetWindowThreadProcessId(fg, out fgPid);
        bool match = h != IntPtr.Zero && fg == h;
        return string.Format("FOREGROUND match {0} pid {1} hwnd {2} fg_pid {3} fg_hwnd {4}",
            match ? "true" : "false", pid, h, fgPid, fg);
    }
    public static string RectString(int pid) {
        IntPtr h = Find(pid);
        if (h == IntPtr.Zero) return "none";
        RECT r; if (!GetWindowRect(h, out r)) return "none";
        return string.Format("{0},{1},{2},{3}", r.Left, r.Top, r.Right - r.Left, r.Bottom - r.Top);
    }
    public static string LargestRect(int pid) {
        int bestW = 0, bestH = 0, bestX = 0, bestY = 0, bestArea = 0, count = 0;
        EnumWindows((h, l) => {
            uint wp; GetWindowThreadProcessId(h, out wp);
            if ((int)wp != pid || !IsWindowVisible(h) || GetParent(h) != IntPtr.Zero) return true;
            RECT r; if (!GetWindowRect(h, out r)) return true;
            int w = r.Right - r.Left, hh = r.Bottom - r.Top;
            count++;
            if (w * hh > bestArea) { bestArea = w * hh; bestW = w; bestH = hh; bestX = r.Left; bestY = r.Top; }
            return true;
        }, IntPtr.Zero);
        if (count == 0) return "none count=0";
        return string.Format("{0},{1},{2},{3} count={4}", bestX, bestY, bestW, bestH, count);
    }
    public static bool Close(int pid) {
        IntPtr h = Find(pid);
        if (h == IntPtr.Zero) return false;
        const uint WM_CLOSE = 0x0010;
        return PostMessage(h, WM_CLOSE, IntPtr.Zero, IntPtr.Zero);
    }
}
'@
}
[void][TsActWin]::SetProcessDPIAware()

$target = $ProcessId
if ($Action -in @('minimize', 'restore', 'resize', 'geometry', 'state', 'foreground', 'theme', 'capture-frame') -and $target -le 0) {
    throw 'This action requires an explicit owned ProcessId'
}
if ($target -le 0) {
    $cand = @(Get-Process -Name $Name -ErrorAction SilentlyContinue | Sort-Object StartTime -Descending)
    if ($cand.Count -eq 0) { Write-Output "PID none"; exit 4 }
    $target = $cand[0].Id
}
if ($Action -eq 'geometry') {
    Write-Output ([TsActWin]::Geometry($target))
}
elseif ($Action -eq 'resize') {
    if (-not [TsActWin]::Resize($target, $Width, $Height)) { throw 'Native resize failed' }
    Write-Output ([TsActWin]::Geometry($target))
}
elseif ($Action -in @('minimize', 'restore')) {
    $changed = [TsActWin]::ChangeState($target, $Action -eq 'minimize')
    Write-Output ("PID {0} STATE_CHANGED {1}" -f $target, $changed)
    if (-not $changed) { exit 5 }
}
elseif ($Action -eq 'dpi') {
    Write-Output ("PID {0} DPI {1}" -f $target, [TsActWin]::GetDpiForWindow([TsActWin]::Find($target)))
}
elseif ($Action -eq 'mainrect') {
    Write-Output ("PID {0} MAINRECT {1}" -f $target, [TsActWin]::LargestRect($target))
}
elseif ($Action -eq 'rect') {
    Write-Output ("PID {0} RECT {1}" -f $target, [TsActWin]::RectString($target))
}
elseif ($Action -eq 'state') {
    Write-Output ([TsActWin]::State($target))
}
elseif ($Action -eq 'foreground') {
    Write-Output ([TsActWin]::Foreground($target))
}
elseif ($Action -eq 'theme') {
    try { $dark = [TsActWin]::UsesDarkFrame($target, 20) }
    catch { $dark = [TsActWin]::UsesDarkFrame($target, 19) }
    $frameTheme = if ($dark) { 'dark' } else { 'light' }
    Write-Output "FRAME_THEME $frameTheme"
}
elseif ($Action -eq 'capture-frame') {
    Add-Type -AssemblyName System.Windows.Forms
    $window = [TsActWin]::Find($target)
    if ($window -eq [IntPtr]::Zero -or [TsActWin]::IsIconic($window)) { throw 'Missing visible owned window' }
    $frame = [TsActWin]::VisibleFrame($window)
    $rect = [Drawing.Rectangle]::FromLTRB($frame.Left, $frame.Top, $frame.Right, $frame.Bottom)
    if (-not [Windows.Forms.SystemInformation]::VirtualScreen.Contains($rect)) { throw 'Owned frame is partly outside the desktop' }
    $composition = $false
    $compositionHr = [TsActWin]::DwmIsCompositionEnabled([ref]$composition)
    $darkAttr = if ([TsActWin]::Attribute($window, 20) -lt 0) { 19 } else { 20 }
    $systemDark = [Microsoft.Win32.Registry]::GetValue(
        'HKEY_CURRENT_USER\Software\Microsoft\Windows\CurrentVersion\Themes\Personalize',
        'AppsUseLightTheme', 1) -eq 0

    $samples = [Collections.Generic.List[object]]::new()
    function Add-CaptionObservation([string]$phase) {
        $bounds = [TsActWin]::VisibleFrame($window)
        $samples.Add([ordered]@{
            at = [DateTimeOffset]::UtcNow.ToString('o')
            phase = $phase
            visible = [TsActWin]::IsWindowVisible($window)
            active = ([TsActWin]::GetForegroundWindow() -eq $window)
            dark = [TsActWin]::Attribute($window, $darkAttr)
            nonclient = [TsActWin]::Attribute($window, 1)
            colorRef = [TsActWin]::CaptionPixel($window, $bounds)
            left = $bounds.Left
            top = $bounds.Top
            width = ($bounds.Right - $bounds.Left)
            height = ($bounds.Bottom - $bounds.Top)
        })
    }
    Add-CaptionObservation 'before-activation'

    if (-not [TsActWin]::ActivateForCapture($window, $frame)) { throw 'Owned window is not foreground' }
    $stable = 0
    Add-CaptionObservation 'activated'
    $flush = [TsActWin]::DwmFlush()
    Add-CaptionObservation 'flushed'
    $stop = [Diagnostics.Stopwatch]::StartNew()
    do {
        Start-Sleep -Milliseconds 45
        $flush = [TsActWin]::DwmFlush()
        Add-CaptionObservation 'settling'
        $last = $samples[$samples.Count-1]
        $prev = $samples[$samples.Count-2]
        if ($last.active -and $last.visible -and $last.colorRef -ge 0 -and
            $last.colorRef -eq $prev.colorRef -and $last.dark -eq $prev.dark -and
            $last.left -eq $prev.left -and $last.top -eq $prev.top -and
            $last.width -eq $prev.width -and $last.height -eq $prev.height) { $stable++ } else { $stable=0 }
        if ($stop.Elapsed.TotalSeconds -gt 3) { throw 'No stable owned frame after activation' }
    } while ($stable -lt 3)
    $frame = [TsActWin]::VisibleFrame($window)
    $rect = [Drawing.Rectangle]::FromLTRB($frame.Left, $frame.Top, $frame.Right, $frame.Bottom)
    if (-not [Windows.Forms.SystemInformation]::VirtualScreen.Contains($rect)) { throw 'Stable frame outside the desktop' }
    $bmp = [Drawing.Bitmap]::new($rect.Width, $rect.Height)
    try {
        $graphics = [Drawing.Graphics]::FromImage($bmp)
        try { $graphics.CopyFromScreen($rect.Location, [Drawing.Point]::Empty, $rect.Size) }
        finally { $graphics.Dispose() }
        if ([TsActWin]::GetForegroundWindow() -ne $window) { throw 'Foreground changed during capture' }
        $file = [IO.File]::Open($OutPath, [IO.FileMode]::CreateNew)
        try { $bmp.Save($file, [Drawing.Imaging.ImageFormat]::Png) }
        finally { $file.Dispose() }
    }
    finally { $bmp.Dispose() }
    Add-CaptionObservation 'captured'
    [ordered]@{
        method = 'desktop'
        capture = 'CopyFromScreen'
        hwnd = $window.ToInt64()
        dpi = [TsActWin]::GetDpiForWindow($window)
        system = [Environment]::OSVersion.VersionString
        systemDark = $systemDark
        darkAttr = $darkAttr
        composition = $composition
        compositionHr = $compositionHr
        themeActive = [TsActWin]::IsThemeActive()
        appThemed = [TsActWin]::IsAppThemed()
        flush = $flush
        samples = $samples.ToArray()
    } | ConvertTo-Json -Depth 5 -Compress
}
else {
    Write-Output ("PID {0} CLOSED {1}" -f $target, [TsActWin]::Close($target))
}
