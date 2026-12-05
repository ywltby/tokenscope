#Requires -Version 7
# The display operations in these tests are fixtures. They never call user32.
$ErrorActionPreference = 'Stop'
Set-StrictMode -Version Latest

$entry = Join-Path $PSScriptRoot 'prepare-native-display.ps1'
if (-not (Test-Path -LiteralPath $entry -PathType Leaf)) {
    throw 'Native display preflight is missing. The virtual runner must not launch undersized real-window tests.'
}
. $entry

function Assert-Equal($actual, $expected, [string]$label) {
    if ($actual -cne $expected) { throw "$label expected '$expected', observed '$actual'" }
}

function New-SimulatedScreen([int]$width, [int]$height, [int]$workWidth, [int]$workHeight, [int]$dpi = 96) {
    [pscustomobject]@{
        device          = '\\.\DISPLAY1'
        width_px        = $width
        height_px       = $height
        work_left_px    = 0
        work_top_px     = 0
        work_right_px   = $workWidth
        work_bottom_px  = $workHeight
        effective_dpi   = $dpi
        frame_width_px  = 16
        frame_height_px = 39
    }
}

function New-SimulatedMode([int]$width, [int]$height) {
    [pscustomobject]@{ width_px = $width; height_px = $height; bits_per_pixel = 32; frequency_hz = 60 }
}

$unexpected = { throw 'Unexpected display mode operation' }
$noWait = {}
$hosted = @{ Windows = $true; GitHubActions = 'true'; RunnerEnvironment = 'github-hosted'; RunnerOS = 'Windows' }
Assert-Equal (Test-HostedDisplayWrite @hosted) $true 'disposable Windows runner'
Assert-Equal (Test-HostedDisplayWrite @hosted -ProbeOnly) $false 'read-only switch'
foreach ($name in @('Windows', 'GitHubActions', 'RunnerEnvironment', 'RunnerOS')) {
    $wrong = $hosted.Clone()
    $wrong[$name] = if ($name -eq 'Windows') { $false } else { 'other' }
    Assert-Equal (Test-HostedDisplayWrite @wrong) $false "host guard rejects $name"
}
Write-Output 'PASS disposable runner guard, including forced read-only mode'

$r = Invoke-NativeDisplayPreparation -AllowChange $true `
    -Measure { New-SimulatedScreen 1920 1080 1920 1040 } `
    -ReadModes $unexpected -TestMode $unexpected -ApplyMode $unexpected -Pause $noWait
Assert-Equal $r.status 'ready' 'already adequate'
Assert-Equal $r.after.required_work_height_px 859 'native title bar included'
Assert-Equal $r.after.effective_dpi 96 'real DPI retained'
Assert-Equal $r.attempts.Count 0 'no API changing the display when already sufficient'
Write-Output 'PASS adequate screen skips mode enumeration and mutation'

$r = Invoke-NativeDisplayPreparation -AllowChange $false `
    -Measure { New-SimulatedScreen 1024 768 1024 728 } `
    -ReadModes { New-SimulatedMode 1920 1080 } `
    -TestMode $unexpected -ApplyMode $unexpected -Pause $noWait
Assert-Equal $r.status 'blocked' 'undersized local display'
Assert-Equal $r.reason 'read_only_insufficient' 'read-only diagnostics'
Assert-Equal $r.before.width_px 1024 'preserve original physical width'
Assert-Equal $r.supported_modes.Count 1 'read-only enumeration can still diagnose'
Write-Output 'PASS local probe enumerates without any testing or application of modes'

$state = @{ screen = New-SimulatedScreen 1024 768 1024 728 }
$r = Invoke-NativeDisplayPreparation -AllowChange $true `
    -Measure { $state.screen } `
    -ReadModes {
        New-SimulatedMode 1536 1024
        New-SimulatedMode 1600 1200
        New-SimulatedMode 1280 1024
        New-SimulatedMode 1920 1080
    } `
    -TestMode { param($mode) if ($mode.width_px -eq 1920) { -2 } else { 0 } } `
    -ApplyMode {
        param($mode)
        if ($mode.width_px -ne 1600) { throw 'Preference or supported-mode filter violated' }
        $state.screen = New-SimulatedScreen 1600 1200 1600 1160
        0
    } -PollCount 2 -Pause $noWait
Assert-Equal $r.status 'ready' 'valid supported fallback'
Assert-Equal $r.attempts.Count 2 'candidate count'
Assert-Equal $r.attempts[0].width_px 1920 'first requested mode'
Assert-Equal $r.attempts[0].test_code -2 'Win32 rejection evidenced'
Assert-Equal $r.attempts[0].apply_code $null 'do not apply rejected modes'
Assert-Equal $r.attempts[1].height_px 1200 'preferred alternative'
Assert-Equal $r.after.width_px 1600 'success reflects remeasured physical mode'
Write-Output 'PASS preferred modes, CDS_TEST rejection, and observed fallback'

$r = Invoke-NativeDisplayPreparation -AllowChange $true `
    -Measure { New-SimulatedScreen 1024 768 1024 728 } `
    -ReadModes { New-SimulatedMode 1920 1080 } `
    -TestMode { 0 } -ApplyMode { 0 } -PollCount 2 -Pause $noWait
Assert-Equal $r.status 'blocked' 'false-success status'
Assert-Equal $r.reason 'supported_modes_did_not_fit' 'settings change not actually observed'
Assert-Equal $r.attempts[0].apply_code 0 'claimed Win32 success evidenced'
Assert-Equal $r.after.width_px 1024 'old screen measured after change'
Write-Output 'PASS driver status alone is not a display preflight success'

$state = @{ screen = New-SimulatedScreen 1024 768 1024 728 }
$r = Invoke-NativeDisplayPreparation -AllowChange $true `
    -Measure { $state.screen } `
    -ReadModes { New-SimulatedMode 1920 1080 } `
    -TestMode { 0 } -ApplyMode { $state.screen = New-SimulatedScreen 1920 1080 1920 850; 0 } `
    -PollCount 2 -Pause $noWait
Assert-Equal $r.status 'blocked' 'taskbar/work-area restriction even at preferred resolution'
Assert-Equal $r.after.height_px 1080 'actual mode recorded'
Assert-Equal $r.after.work_height_px 850 'actual undersized work area recorded'
Assert-Equal $r.after.required_work_height_px 859 'do not drop nonclient area'
Write-Output 'PASS physical resolution cannot substitute for measured work area'

$r = Invoke-NativeDisplayPreparation -AllowChange $true `
    -Measure { New-SimulatedScreen 1920 1080 1920 1040 144 } `
    -ReadModes { New-SimulatedMode 1920 1080; New-SimulatedMode 1280 850 } `
    -TestMode $unexpected -ApplyMode $unexpected -Pause $noWait
Assert-Equal $r.status 'blocked' '96-DPI fit cannot be substituted for actual 144 DPI'
Assert-Equal $r.reason 'no_supported_mode' 'no candidate fits at measured DPI'
Assert-Equal $r.before.required_work_width_px 1936 'scaled DIP threshold'
Assert-Equal $r.before.required_work_height_px 1269 'scaled DIP and nonclient area'
Assert-Equal $r.before.effective_dpi 144 'do not rewrite host DPI'
Write-Output 'PASS real OS DPI participates in the geometry, not simulated zoom'

$r = Invoke-NativeDisplayPreparation -AllowChange $true `
    -Measure { throw 'Simulated GetMonitorInfo failure' } `
    -ReadModes $unexpected -TestMode $unexpected -ApplyMode $unexpected -Pause $noWait
Assert-Equal $r.status 'blocked' 'failed probe must not allow an unmeasured run'
Assert-Equal $r.reason 'display_probe_failed' 'failed probe recorded'
Assert-Equal $r.error 'Simulated GetMonitorInfo failure' 'probe failure diagnostics'
Write-Output 'PASS unavailable measurement fails closed'
