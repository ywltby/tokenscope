#Requires -Version 7
<#
.SYNOPSIS
    Measure the primary display used for real-window acceptance tests.
.DESCRIPTION
    Only Windows GitHub-hosted runners may temporarily change display mode.
    -ProbeOnly measures without requesting any display change on any host.
    The requested application client size remains 1280 x 820 DIP.
#>
[CmdletBinding()]
param(
    [string]$EvidencePath = 'qa-artifacts/native-display.json',
    [switch]$ProbeOnly
)

function Test-HostedDisplayWrite {
    param([bool]$Windows, [string]$GitHubActions, [string]$RunnerEnvironment, [string]$RunnerOS, [switch]$ProbeOnly)
    return $Windows -and !$ProbeOnly -and $GitHubActions -ceq 'true' -and
        $RunnerEnvironment -ceq 'github-hosted' -and $RunnerOS -ceq 'Windows'
}

function ConvertTo-DisplayObservation {
    param($Snapshot)
    $workWidth = $Snapshot.work_right_px - $Snapshot.work_left_px
    $workHeight = $Snapshot.work_bottom_px - $Snapshot.work_top_px
    if (!$Snapshot.device -or $Snapshot.width_px -le 0 -or $Snapshot.height_px -le 0 -or
        $Snapshot.effective_dpi -le 0 -or $Snapshot.frame_width_px -le 0 -or $Snapshot.frame_height_px -le 0 -or
        $workWidth -le 0 -or $workHeight -le 0 -or $workWidth -gt $Snapshot.width_px -or $workHeight -gt $Snapshot.height_px) {
        throw 'Win32 did not report a coherent physical display, work area, DPI and nonclient frame.'
    }
    $workNeededWidth = [int][Math]::Ceiling(1280 * $Snapshot.effective_dpi / 96) + $Snapshot.frame_width_px
    $workNeededHeight = [int][Math]::Ceiling(820 * $Snapshot.effective_dpi / 96) + $Snapshot.frame_height_px
    [pscustomobject][ordered]@{
        device                  = $Snapshot.device
        width_px                = $Snapshot.width_px
        height_px               = $Snapshot.height_px
        work_left_px            = $Snapshot.work_left_px
        work_top_px             = $Snapshot.work_top_px
        work_right_px           = $Snapshot.work_right_px
        work_bottom_px          = $Snapshot.work_bottom_px
        work_width_px           = $workWidth
        work_height_px          = $workHeight
        effective_dpi           = $Snapshot.effective_dpi
        frame_width_px          = $Snapshot.frame_width_px
        frame_height_px         = $Snapshot.frame_height_px
        required_work_width_px  = $workNeededWidth
        required_work_height_px = $workNeededHeight
        fits                    = $Snapshot.width_px -ge 1366 -and $Snapshot.height_px -ge 900 -and
            $workWidth -ge $workNeededWidth -and $workHeight -ge $workNeededHeight
    }
}

function Get-DisplayModeFields {
    param($Mode)
    [ordered]@{
        width_px       = $Mode.width_px
        height_px      = $Mode.height_px
        bits_per_pixel = $Mode.bits_per_pixel
        frequency_hz   = $Mode.frequency_hz
    }
}

function Get-ModePreference {
    param($Mode)
    if ($Mode.width_px -eq 1920 -and $Mode.height_px -eq 1080) { return 0 }
    if ($Mode.width_px -eq 1600 -and $Mode.height_px -eq 1200) { return 1 }
    return 2
}

function Invoke-NativeDisplayPreparation {
    param(
        [bool]$AllowChange,
        [scriptblock]$Measure,
        [scriptblock]$ReadModes,
        [scriptblock]$TestMode,
        [scriptblock]$ApplyMode,
        [int]$PollCount = 20,
        [scriptblock]$Pause = { Start-Sleep -Milliseconds 100 }
    )
    $report = [pscustomobject][ordered]@{
        kind                = 'tokenscope-native-display-preflight'
        schema_version      = 1
        observed_at_utc     = [DateTimeOffset]::UtcNow.ToString('o')
        minimum_screen_px   = @{ width = 1366; height = 900 }
        largest_client_dip  = @{ width = 1280; height = 820 }
        dpi_source          = 'GetDpiForWindow (per-monitor-aware probe)'
        allow_mode_change   = $AllowChange
        status              = 'blocked'
        reason              = $null
        error               = $null
        before              = $null
        after               = $null
        supported_modes     = @()
        attempts            = [Collections.Generic.List[object]]::new()
    }
    try {
        $report.before = ConvertTo-DisplayObservation (& $Measure)
        $report.after = $report.before
        if ($report.before.fits) {
            $report.status = 'ready'
            $report.reason = 'already_sufficient'
            return $report
        }

        $modes = @(& $ReadModes $report.before.device)
        $report.supported_modes = @($modes | ForEach-Object { Get-DisplayModeFields $_ })
        if (!$AllowChange) {
            $report.reason = 'read_only_insufficient'
            return $report
        }

        # Only try dimensions that could contain the full outer window at the observed DPI.
        $minWidth = [Math]::Max(1366, $report.before.required_work_width_px)
        $minHeight = [Math]::Max(900, $report.before.required_work_height_px)
        $candidates = @($modes | Where-Object {
            $_.width_px -ge $minWidth -and $_.height_px -ge $minHeight -and
                ($_.width_px -ne $report.before.width_px -or $_.height_px -ne $report.before.height_px)
        } | Sort-Object @{ Expression = { Get-ModePreference $_ } },
            @{ Expression = { [long]$_.width_px * $_.height_px } },
            @{ Expression = 'bits_per_pixel'; Descending = $true },
            @{ Expression = 'frequency_hz'; Descending = $true })
        if ($candidates.Count -eq 0) {
            $report.reason = 'no_supported_mode'
            return $report
        }

        $seenGeometry = [Collections.Generic.HashSet[string]]::new()
        foreach ($mode in $candidates) {
            $key = "$($mode.width_px)x$($mode.height_px)"
            if ($seenGeometry.Contains($key)) { continue }
            $attempt = Get-DisplayModeFields $mode
            $attempt.test_code = $null
            $attempt.apply_code = $null
            $attempt.observed = $null
            $attempt.measure_error = $null
            $report.attempts.Add($attempt)
            $attempt.test_code = & $TestMode $mode
            if ($attempt.test_code -cne 0) { continue }
            $attempt.apply_code = & $ApplyMode $mode
            if ($attempt.apply_code -cne 0) { continue }

            for ($i = 0; $i -lt $PollCount; $i++) {
                & $Pause
                try {
                    $now = ConvertTo-DisplayObservation (& $Measure)
                } catch {
                    # Mode and work-area updates can briefly describe different frames.
                    $attempt.measure_error = $_.Exception.Message
                    continue
                }
                $report.after = $now
                $attempt.observed = $now
                $attempt.measure_error = $null
                if ($now.device -ceq $report.before.device -and $now.width_px -eq $mode.width_px -and
                    $now.height_px -eq $mode.height_px) {
                    [void]$seenGeometry.Add($key)
                    if ($now.fits) {
                        $report.status = 'ready'
                        $report.reason = 'mode_changed'
                        return $report
                    }
                }
            }
        }
        $report.reason = 'supported_modes_did_not_fit'
    } catch {
        $report.reason = 'display_probe_failed'
        $report.error = $_.Exception.Message
    }
    return $report
}

function Get-DisplayEvidenceFile {
    param([string]$Repo, [string]$Path)
    $out = [IO.Path]::GetFullPath($Path, $Repo)
    $area = [IO.Path]::Combine($Repo, 'qa-artifacts')
    if (!$out.StartsWith($area + [IO.Path]::DirectorySeparatorChar, [StringComparison]::OrdinalIgnoreCase) -or
        [IO.Path]::GetExtension($out) -cne '.json' -or $out.Substring(2).Contains(':')) {
        throw 'Display evidence must be a new JSON file under this checkout qa-artifacts.'
    }
    for ($dir = [IO.Path]::GetDirectoryName($out); $dir; $dir = [IO.Path]::GetDirectoryName($dir)) {
        $item = Get-Item -LiteralPath $dir -Force -ErrorAction SilentlyContinue
        if ($item -and (!$item.PSIsContainer -or ($item.Attributes -band [IO.FileAttributes]::ReparsePoint))) {
            throw "Unsafe display evidence directory: $dir"
        }
    }
    if (Test-Path -LiteralPath $out) { throw "Display evidence already exists: $out" }
    return $out
}

function Initialize-DisplayApi {
    if ('TokenScopeDisplayProbe' -as [type]) { return }
    Add-Type -TypeDefinition @'
using System;
using System.Collections.Generic;
using System.ComponentModel;
using System.Runtime.InteropServices;

public static class TokenScopeDisplayProbe {
    const uint CDS_TEST = 0x00000002;
    const uint WS_POPUP = 0x80000000;
    const uint WS_OVERLAPPEDWINDOW = 0x00CF0000;
    const uint MONITOR_DEFAULTTOPRIMARY = 1;
    const uint MONITORINFOF_PRIMARY = 1;
    static readonly IntPtr PerMonitorV2 = new IntPtr(-4);

    [StructLayout(LayoutKind.Sequential)] struct Point { public int x, y; }
    [StructLayout(LayoutKind.Sequential)] struct Rect { public int left, top, right, bottom; }

    [StructLayout(LayoutKind.Sequential, CharSet=CharSet.Unicode)]
    struct MonitorInfo {
        public int cbSize;
        public Rect monitor, work;
        public uint flags;
        [MarshalAs(UnmanagedType.ByValTStr, SizeConst=32)] public string device;
    }

    [StructLayout(LayoutKind.Sequential, CharSet=CharSet.Unicode)]
    internal struct DevMode {
        [MarshalAs(UnmanagedType.ByValTStr, SizeConst=32)] public string name;
        public ushort specVersion, driverVersion, size, driverExtra;
        public uint fields;
        // Display side of the DEVMODE union (POINTL, orientation, fixed output).
        public int positionX, positionY;
        public uint orientation, fixedOutput;
        public short color, duplex, yResolution, ttOption, collate;
        [MarshalAs(UnmanagedType.ByValTStr, SizeConst=32)] public string formName;
        public ushort logPixels;
        public uint bitsPerPel, pelsWidth, pelsHeight, displayFlags, displayFrequency;
        public uint icmMethod, icmIntent, mediaType, ditherType, reserved1, reserved2, panningWidth, panningHeight;
    }

    public sealed class Mode {
        internal DevMode native;
        internal string device;
        public uint width_px { get { return native.pelsWidth; } }
        public uint height_px { get { return native.pelsHeight; } }
        public uint bits_per_pixel { get { return native.bitsPerPel; } }
        public uint frequency_hz { get { return native.displayFrequency; } }
    }

    public sealed class Snapshot {
        public string device { get; set; }
        public int width_px { get; set; }
        public int height_px { get; set; }
        public int work_left_px { get; set; }
        public int work_top_px { get; set; }
        public int work_right_px { get; set; }
        public int work_bottom_px { get; set; }
        public int effective_dpi { get; set; }
        public int frame_width_px { get; set; }
        public int frame_height_px { get; set; }
    }

    [DllImport("user32.dll", SetLastError=true)]
    static extern IntPtr SetThreadDpiAwarenessContext(IntPtr context);
    [DllImport("user32.dll")]
    static extern IntPtr MonitorFromPoint(Point point, uint flags);
    [DllImport("user32.dll")]
    static extern IntPtr MonitorFromWindow(IntPtr window, uint flags);
    [DllImport("user32.dll", CharSet=CharSet.Unicode, ExactSpelling=true, SetLastError=true)]
    static extern bool GetMonitorInfoW(IntPtr monitor, ref MonitorInfo info);
    [DllImport("user32.dll", CharSet=CharSet.Unicode, ExactSpelling=true)]
    static extern bool EnumDisplaySettingsW(string device, int index, ref DevMode mode);
    [DllImport("user32.dll", CharSet=CharSet.Unicode, ExactSpelling=true)]
    static extern int ChangeDisplaySettingsExW(string device, ref DevMode mode, IntPtr hwnd, uint flags, IntPtr arg);
    [DllImport("user32.dll", CharSet=CharSet.Unicode, ExactSpelling=true, SetLastError=true)]
    static extern IntPtr CreateWindowExW(uint exStyle, string className, string title, uint style,
        int x, int y, int width, int height, IntPtr parent, IntPtr menu, IntPtr instance, IntPtr param);
    [DllImport("user32.dll", SetLastError=true)]
    static extern bool DestroyWindow(IntPtr window);
    [DllImport("user32.dll")]
    static extern uint GetDpiForWindow(IntPtr window);
    [DllImport("user32.dll", SetLastError=true)]
    static extern bool AdjustWindowRectExForDpi(ref Rect rect, uint style, bool hasMenu, uint exStyle, uint dpi);

    static bool ReadMode(string device, int index, out DevMode mode) {
        mode = new DevMode { size = checked((ushort)Marshal.SizeOf(typeof(DevMode))) };
        return EnumDisplaySettingsW(device, index, ref mode);
    }

    public static Snapshot Measure() {
        IntPtr prior = SetThreadDpiAwarenessContext(PerMonitorV2);
        if (prior == IntPtr.Zero) throw new Win32Exception(Marshal.GetLastWin32Error(), "SetThreadDpiAwarenessContext failed");
        try {
            IntPtr primary = MonitorFromPoint(new Point(), MONITOR_DEFAULTTOPRIMARY);
            var info = new MonitorInfo { cbSize = Marshal.SizeOf(typeof(MonitorInfo)) };
            if (primary == IntPtr.Zero || !GetMonitorInfoW(primary, ref info) || (info.flags & MONITORINFOF_PRIMARY) == 0)
                throw new InvalidOperationException("GetMonitorInfoW could not measure the primary desktop.");
            DevMode active;
            if (!ReadMode(info.device, -1, out active))
                throw new InvalidOperationException("EnumDisplaySettingsW could not read the active mode for " + info.device);
            if (active.pelsWidth != info.monitor.right - info.monitor.left ||
                active.pelsHeight != info.monitor.bottom - info.monitor.top ||
                info.work.left < info.monitor.left || info.work.right > info.monitor.right ||
                info.work.top < info.monitor.top || info.work.bottom > info.monitor.bottom)
                throw new InvalidOperationException("Physical mode and monitor rectangles are inconsistent.");

            // No WS_VISIBLE and no ShowWindow: this probe owns no user window.
            IntPtr window = CreateWindowExW(0, "STATIC", "", WS_POPUP,
                info.monitor.left + 1, info.monitor.top + 1, 1, 1,
                IntPtr.Zero, IntPtr.Zero, IntPtr.Zero, IntPtr.Zero);
            if (window == IntPtr.Zero) throw new Win32Exception(Marshal.GetLastWin32Error(), "DPI probe window creation failed");
            uint dpi;
            try {
                if (MonitorFromWindow(window, 0) != primary)
                    throw new InvalidOperationException("DPI probe window was not on the primary monitor.");
                dpi = GetDpiForWindow(window);
            } finally {
                if (!DestroyWindow(window)) throw new Win32Exception(Marshal.GetLastWin32Error(), "DPI probe window cleanup failed");
            }
            if (dpi == 0) throw new InvalidOperationException("GetDpiForWindow did not return a valid effective DPI.");
            var frame = new Rect();
            if (!AdjustWindowRectExForDpi(ref frame, WS_OVERLAPPEDWINDOW, false, 0, dpi))
                throw new Win32Exception(Marshal.GetLastWin32Error(), "AdjustWindowRectExForDpi failed");
            return new Snapshot {
                device = info.device, width_px = checked((int)active.pelsWidth), height_px = checked((int)active.pelsHeight),
                work_left_px = info.work.left, work_right_px = info.work.right,
                work_top_px = info.work.top, work_bottom_px = info.work.bottom,
                effective_dpi = checked((int)dpi), frame_width_px = frame.right - frame.left, frame_height_px = frame.bottom - frame.top
            };
        } finally {
            if (SetThreadDpiAwarenessContext(prior) == IntPtr.Zero)
                throw new Win32Exception(Marshal.GetLastWin32Error(), "Could not restore the probe thread DPI context");
        }
    }

    public static Mode[] ReadModes(string device) {
        var modes = new List<Mode>();
        DevMode mode;
        for (int index = 0; ReadMode(device, index, out mode); index++)
            modes.Add(new Mode { device = device, native = mode });
        return modes.ToArray();
    }

    public static int RequestMode(Mode choice, bool testOnly) {
        if (Measure().device != choice.device)
            throw new InvalidOperationException("The primary display changed before the request.");
        DevMode mode = choice.native;
        // Use only enumerated display mode fields, not monitor position/orientation or printer fields.
        mode.fields &= 0x007C0000;
        mode.fields |= 0x00180000; // DM_PELSWIDTH | DM_PELSHEIGHT
        // No CDS_UPDATEREGISTRY: the applied mode stays session-only.
        return ChangeDisplaySettingsExW(choice.device, ref mode, IntPtr.Zero, testOnly ? CDS_TEST : 0, IntPtr.Zero);
    }
}
'@
}

if ($MyInvocation.InvocationName -eq '.') { return }
$ErrorActionPreference = 'Stop'
Set-StrictMode -Version Latest

$destination = Get-DisplayEvidenceFile -Repo (Split-Path -Parent $PSScriptRoot) -Path $EvidencePath
$canChange = Test-HostedDisplayWrite -Windows $IsWindows -GitHubActions $env:GITHUB_ACTIONS `
    -RunnerEnvironment $env:RUNNER_ENVIRONMENT -RunnerOS $env:RUNNER_OS -ProbeOnly:$ProbeOnly
$report = Invoke-NativeDisplayPreparation -AllowChange $canChange `
    -Measure {
        if (!$IsWindows) { throw 'The native display probe requires Windows.' }
        Initialize-DisplayApi
        [TokenScopeDisplayProbe]::Measure()
    } `
    -ReadModes { param($device) [TokenScopeDisplayProbe]::ReadModes($device) } `
    -TestMode { param($mode) [TokenScopeDisplayProbe]::RequestMode($mode, $true) } `
    -ApplyMode {
        param($mode)
        if (!$canChange) { throw 'Refusing a display change outside the disposable Windows runner.' }
        [TokenScopeDisplayProbe]::RequestMode($mode, $false)
    }

$json = ($report | ConvertTo-Json -Depth 8).Replace("`r", '') + "`n"
Write-Output $json.TrimEnd()
[void][IO.Directory]::CreateDirectory([IO.Path]::GetDirectoryName($destination))
$file = [IO.File]::Open($destination, [IO.FileMode]::CreateNew, [IO.FileAccess]::Write, [IO.FileShare]::None)
try {
    $bytes = [Text.UTF8Encoding]::new($false).GetBytes($json)
    $file.Write($bytes, 0, $bytes.Length)
} finally {
    $file.Dispose()
}

if ($report.status -ne 'ready') {
    [Console]::Error.WriteLine("Native display preflight blocked: $($report.reason). Evidence: $destination")
    exit 1
}
exit 0
