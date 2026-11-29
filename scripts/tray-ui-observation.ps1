<# AC10: briefly expose the actual notification-area overflow for observation.
   Callers must use Invoke-TrayUiObservation so every exit path attempts to
   restore the original visibility. No application window is focused. #>

function Invoke-TrayUiObservation {
    param(
        [Parameter(Mandatory=$true)][scriptblock]$Open,
        [Parameter(Mandatory=$true)][scriptblock]$Observe,
        [Parameter(Mandatory=$true)][scriptblock]$Restore
    )
    $state = [pscustomobject]@{ initial_visible=$null; attempted_open=$false; overflow=[IntPtr]::Zero; shell=[IntPtr]::Zero; shell_pid=0; button=[IntPtr]::Zero }
    $value = $null
    $errorText = $null
    $restored = $false
    try {
        & $Open $state | Out-Null
        $value = & $Observe $state
    } catch {
        $errorText = [string]$_.Exception.Message
    } finally {
        try {
            $restored = (& $Restore $state) -eq $true
            if (-not $restored) { throw 'restore did not preserve original overflow visibility' }
        } catch {
            $restoreError = 'restore failed: ' + [string]$_.Exception.Message
            $errorText = if ($errorText) { "$errorText; $restoreError" } else { $restoreError }
        }
    }
    [pscustomobject]@{
        ok = ($null -eq $errorText)
        value = $value
        error = $errorText
        panel_initially_visible = $state.initial_visible
        panel_opened_by_observer = $state.attempted_open
        panel_restored = $restored
    }
}

function Initialize-TrayUiNative {
    if ('TokenScopeTrayUI.Native' -as [type]) { return }
    Add-Type -AssemblyName UIAutomationClient
    Add-Type -AssemblyName UIAutomationTypes
    Add-Type -TypeDefinition @'
using System;
using System.Runtime.InteropServices;
namespace TokenScopeTrayUI {
    public static class Native {
        [DllImport("user32.dll", CharSet=CharSet.Unicode, EntryPoint="FindWindowW")]
        public static extern IntPtr FindWindow(string cls, string title);
        [DllImport("user32.dll", CharSet=CharSet.Unicode, EntryPoint="FindWindowExW")]
        public static extern IntPtr FindWindowEx(IntPtr parent, IntPtr after, string cls, string title);
        [DllImport("user32.dll")]
        public static extern bool IsWindowVisible(IntPtr h);
        [DllImport("user32.dll")]
        public static extern bool IsWindowEnabled(IntPtr h);
        [DllImport("user32.dll")]
        public static extern int GetDlgCtrlID(IntPtr h);
        [DllImport("user32.dll")]
        public static extern IntPtr SendMessageTimeout(IntPtr h, uint msg, IntPtr w, IntPtr l, uint flags, uint timeout, out IntPtr result);
        [DllImport("user32.dll")]
        public static extern uint GetWindowThreadProcessId(IntPtr h, out uint pid);
    }
}
'@
}

function Open-TrayUiPanel($state) {
    if (-not [Environment]::UserInteractive) { throw 'interactive desktop unavailable' }
    Initialize-TrayUiNative
    $shell = [TokenScopeTrayUI.Native]::FindWindow('Shell_TrayWnd', $null)
    if ($shell -eq [IntPtr]::Zero -or -not [TokenScopeTrayUI.Native]::IsWindowVisible($shell)) {
        throw 'visible Explorer taskbar unavailable'
    }
    [uint32]$shellPid = 0
    [void][TokenScopeTrayUI.Native]::GetWindowThreadProcessId($shell, [ref]$shellPid)
    if ($shellPid -eq 0) { throw 'taskbar process unavailable' }
    $shellProcess = [Diagnostics.Process]::GetProcessById([int]$shellPid)
    if ($shellProcess.ProcessName -ne 'explorer' -or $shellProcess.SessionId -ne [Diagnostics.Process]::GetCurrentProcess().SessionId) {
        throw 'Explorer taskbar belongs to another session'
    }
    $state.shell = $shell
    $state.shell_pid = $shellPid
    $state.overflow = [TokenScopeTrayUI.Native]::FindWindow('NotifyIconOverflowWindow', $null)
    $state.initial_visible = ($state.overflow -ne [IntPtr]::Zero -and [TokenScopeTrayUI.Native]::IsWindowVisible($state.overflow))
    if (-not $state.initial_visible) {
        $area = [TokenScopeTrayUI.Native]::FindWindowEx($shell, [IntPtr]::Zero, 'TrayNotifyWnd', $null)
        if ($area -eq [IntPtr]::Zero) { throw 'notification area unavailable' }
        $button = [IntPtr]::Zero
        $candidate = [IntPtr]::Zero
        do {
            $candidate = [TokenScopeTrayUI.Native]::FindWindowEx($area, $candidate, 'Button', $null)
            if ($candidate -ne [IntPtr]::Zero -and [TokenScopeTrayUI.Native]::GetDlgCtrlID($candidate) -eq 1502) {
                if ($button -ne [IntPtr]::Zero) { throw 'ambiguous overflow button' }
                $button = $candidate
            }
        } while ($candidate -ne [IntPtr]::Zero)
        if ($button -eq [IntPtr]::Zero -or -not [TokenScopeTrayUI.Native]::IsWindowVisible($button) -or -not [TokenScopeTrayUI.Native]::IsWindowEnabled($button)) {
            throw 'notification overflow button unavailable'
        }
        [uint32]$buttonPid = 0
        [void][TokenScopeTrayUI.Native]::GetWindowThreadProcessId($button, [ref]$buttonPid)
        if ($buttonPid -ne $shellPid) { throw 'overflow button is not owned by the taskbar process' }
        $state.button = $button
        $state.attempted_open = $true
        [IntPtr]$reply = [IntPtr]::Zero
        if ([TokenScopeTrayUI.Native]::SendMessageTimeout($button, 0x00F5, [IntPtr]::Zero, [IntPtr]::Zero, 3, 2000, [ref]$reply) -eq [IntPtr]::Zero) {
            throw 'notification overflow button activation timed out'
        }
        $deadline = [Diagnostics.Stopwatch]::StartNew()
        do {
            $state.overflow = [TokenScopeTrayUI.Native]::FindWindow('NotifyIconOverflowWindow', $null)
            if ($state.overflow -ne [IntPtr]::Zero -and [TokenScopeTrayUI.Native]::IsWindowVisible($state.overflow)) { break }
            Start-Sleep -Milliseconds 100
        } while ($deadline.ElapsedMilliseconds -lt 2000)
    }
    if ($state.overflow -eq [IntPtr]::Zero -or -not [TokenScopeTrayUI.Native]::IsWindowVisible($state.overflow)) {
        throw 'notification overflow panel did not become visible'
    }
}

function Restore-TrayUiPanel($state) {
    if ($null -eq $state.initial_visible) { return $true }
    $current = [TokenScopeTrayUI.Native]::FindWindow('NotifyIconOverflowWindow', $null)
    if ($state.initial_visible) {
        return ($current -ne [IntPtr]::Zero -and [TokenScopeTrayUI.Native]::IsWindowVisible($current))
    }
    if ($state.attempted_open -and $current -ne [IntPtr]::Zero -and [TokenScopeTrayUI.Native]::IsWindowVisible($current)) {
        if ($state.button -eq [IntPtr]::Zero -or [TokenScopeTrayUI.Native]::GetDlgCtrlID($state.button) -ne 1502) { return $false }
        [uint32]$buttonPid = 0
        [uint32]$overflowPid = 0
        [void][TokenScopeTrayUI.Native]::GetWindowThreadProcessId($state.button, [ref]$buttonPid)
        [void][TokenScopeTrayUI.Native]::GetWindowThreadProcessId($current, [ref]$overflowPid)
        if ($buttonPid -ne $state.shell_pid -or $overflowPid -ne $state.shell_pid) { return $false }
        [IntPtr]$reply = [IntPtr]::Zero
        if ([TokenScopeTrayUI.Native]::SendMessageTimeout($state.button, 0x00F5, [IntPtr]::Zero, [IntPtr]::Zero, 3, 2000, [ref]$reply) -eq [IntPtr]::Zero) { return $false }
        $deadline = [Diagnostics.Stopwatch]::StartNew()
        do {
            if (-not [TokenScopeTrayUI.Native]::IsWindowVisible($current)) { break }
            Start-Sleep -Milliseconds 100
        } while ($deadline.ElapsedMilliseconds -lt 2000)
    }
    return ($current -eq [IntPtr]::Zero -or -not [TokenScopeTrayUI.Native]::IsWindowVisible($current))
}

function Get-TrayVisibleMatches {
    param(
        [IntPtr]$visibleToolbar,
        [IntPtr]$overflowToolbar,
        [scriptblock]$ResolveArea = { param($handle) [System.Windows.Automation.AutomationElement]::FromHandle($handle) }
    )
    $rows = [Collections.Generic.List[object]]::new()
    $seen = [Collections.Generic.HashSet[string]]::new()
    $condition = New-Object System.Windows.Automation.PropertyCondition([System.Windows.Automation.AutomationElement]::NameProperty, 'TokenScope')
    foreach ($item in @(@{name='visible'; handle=$visibleToolbar}, @{name='overflow'; handle=$overflowToolbar})) {
        if ($item.handle -eq [IntPtr]::Zero) { throw "$($item.name) toolbar unavailable" }
        $area = & $ResolveArea $item.handle
        if ($null -eq $area) { throw "$($item.name) toolbar UI Automation unavailable" }
        $areaRect = $area.Current.BoundingRectangle
        if ($area.Current.IsOffscreen -or $areaRect.IsEmpty -or $areaRect.Width -le 0 -or $areaRect.Height -le 0) {
            throw "$($item.name) toolbar is not visible"
        }
        $elements = $area.FindAll([System.Windows.Automation.TreeScope]::Descendants, $condition)
        foreach ($element in $elements) {
            $current = $element.Current
            $rect = $current.BoundingRectangle
            if ($current.ControlType -ne [System.Windows.Automation.ControlType]::Button -or $current.IsOffscreen -or $rect.IsEmpty -or $rect.Width -le 0 -or $rect.Height -le 0 -or
                $rect.Left -lt $areaRect.Left -or $rect.Top -lt $areaRect.Top -or $rect.Right -gt $areaRect.Right -or $rect.Bottom -gt $areaRect.Bottom) {
                throw "$($item.name) TokenScope element is not fully visible"
            }
            $key = [string]::Format([Globalization.CultureInfo]::InvariantCulture, '{0},{1},{2},{3}', $rect.Left,$rect.Top,$rect.Width,$rect.Height)
            if (-not $seen.Add($key)) { throw 'duplicate TokenScope display rectangle' }
            $rows.Add([pscustomobject]@{area=$item.name; text='TokenScope'; rect=$key; offscreen=$false})
        }
    }
    return $rows.ToArray()
}
