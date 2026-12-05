<# Contract tests for the bounded tray-panel observation lifecycle.
   The injected actions are synthetic and never access the desktop. #>
$ErrorActionPreference = 'Stop'
$helper = Join-Path $PSScriptRoot 'tray-ui-observation.ps1'
if (-not (Test-Path -LiteralPath $helper)) {
    Write-Output 'FAIL tray observer lifecycle is not implemented'
    exit 1
}
. $helper

function Assert-True([bool]$condition, [string]$message) {
    if (-not $condition) { throw $message }
}

# The open and read actions receive the same mutable state, so restoration is
# attempted even when opening or observation throws after changing the panel.
$trace = [System.Collections.Generic.List[string]]::new()
$out = Invoke-TrayUiObservation `
    -Open { param($s) $trace.Add('open'); $s.initial_visible=$false; $s.attempted_open=$true } `
    -Observe { param($s) $trace.Add('observe'); return [pscustomobject]@{ count=2 } } `
    -Restore { param($s) $trace.Add('restore'); return $true }
Assert-True ($out.ok -and $out.value.count -eq 2) 'successful observation must preserve its value'
Assert-True (($trace -join ',') -eq 'open,observe,restore') 'restoration must happen after observation'

$trace.Clear()
$out = Invoke-TrayUiObservation `
    -Open { param($s) $trace.Add('open'); $s.initial_visible=$false; $s.attempted_open=$true; throw 'open interrupted' } `
    -Observe { param($s) $trace.Add('observe') } `
    -Restore { param($s) $trace.Add('restore'); return $true }
Assert-True (-not $out.ok -and $out.error -match 'open interrupted') 'interrupted open must be unobservable'
Assert-True (($trace -join ',') -eq 'open,restore') 'interrupted open must still restore and must not observe'

$trace.Clear()
$out = Invoke-TrayUiObservation `
    -Open { param($s) $trace.Add('open'); $s.initial_visible=$true } `
    -Observe { param($s) $trace.Add('observe'); throw 'read failed' } `
    -Restore { param($s) $trace.Add('restore'); return $true }
Assert-True (-not $out.ok -and $out.error -match 'read failed') 'failed read must not pass'
Assert-True (($trace -join ',') -eq 'open,observe,restore') 'failed read must still restore'

$out = Invoke-TrayUiObservation `
    -Open { param($s) $s.initial_visible=$false; $s.attempted_open=$true } `
    -Observe { param($s) return [pscustomobject]@{ count=2 } } `
    -Restore { param($s) return $false }
Assert-True (-not $out.ok -and $out.error -match 'restore') 'restore failure must override an otherwise successful read'

$out = Invoke-TrayUiObservation `
    -Open { param($s) $s.initial_visible=$true } `
    -Observe { param($s) return [pscustomobject]@{ count=2 } } `
    -Restore { param($s) if (-not $s.initial_visible) { throw 'originally open panel was closed' }; return $true }
Assert-True $out.ok 'originally open panel must remain open'

# The visual enumerator must return individual rows, including zero and more
# than one match; counting a nested array as one would fabricate a mismatch.
Add-Type -AssemblyName UIAutomationClient
Add-Type -AssemblyName UIAutomationTypes
function New-FakeRect([int]$left, [int]$top, [int]$width, [int]$height) {
    # The observer reads geometry properties, so synthetic rectangles do not
    # require the desktop runtime to resolve the WPF WindowsBase type.
    [pscustomobject]@{
        IsEmpty=$false; Left=$left; Top=$top; Width=$width; Height=$height
        Right=$left + $width; Bottom=$top + $height
    }
}
function New-FakeArea([int]$count) {
    $elements = @(
        for ($i = 0; $i -lt $count; $i++) {
            [pscustomobject]@{ Current=[pscustomobject]@{
                ControlType=[System.Windows.Automation.ControlType]::Button
                IsOffscreen=$false
                BoundingRectangle=(New-FakeRect ($i * 20) 0 10 10)
            } }
        }
    )
    $area = [pscustomobject]@{
        Current=[pscustomobject]@{ IsOffscreen=$false; BoundingRectangle=(New-FakeRect 0 0 500 500) }
        Elements=$elements
    }
    $area | Add-Member -MemberType ScriptMethod -Name FindAll -Value { param($scope, $condition) return $this.Elements }
    return $area
}
$areas = @{ 1001=(New-FakeArea 3); 1002=(New-FakeArea 0) }
$visibleRows = @(Get-TrayVisibleMatches ([IntPtr]1001) ([IntPtr]1002) -ResolveArea { param($handle) $areas[[int]$handle] })
Assert-True ($visibleRows.Count -eq 3) 'three visual matches must be three separate rows'
Assert-True (@($visibleRows | Where-Object { $_.offscreen -ne $false }).Count -eq 0) 'visual rows must be marked onscreen'

# Missing overflow must not suppress a read-only main-area observation or imply
# that the hidden area, total or owner was observed.
$mainHandles = [Collections.Generic.List[int]]::new()
$main = Get-TrayMainAreaObservation -FindArea { [IntPtr]1001 } -ResolveArea {
    param($handle)
    $mainHandles.Add([int]$handle)
    return $areas[[int]$handle]
}
Assert-True ($main.scope -eq 'main-area-only' -and $main.observable -and $main.onscreen_label_matches -eq 3) 'main area reads the scoped onscreen rows even without an overflow handle'
Assert-True ($mainHandles.Count -eq 1 -and $mainHandles[0] -eq 1001) 'main-only probe must not access any overflow element'
Assert-True ($null -eq $main.PSObject.Properties['token_scope_count'] -and $null -eq $main.PSObject.Properties['owner']) 'main-only observation is not an overall count or owner observation'

$missingMain = Get-TrayMainAreaObservation -FindArea { throw 'shell did not expose its main area' } -ResolveArea { throw 'area must not be queried after missing handle' }
Assert-True (-not $missingMain.observable -and $null -eq $missingMain.onscreen_label_matches -and $missingMain.error -match 'did not expose') 'unobservable main area yields an explicit diagnostic and a null match count'

$mixed = New-FakeArea 2
$mixed.Elements[0].Current.IsOffscreen = $true
$partial = Get-TrayMainAreaObservation -FindArea { [IntPtr]1200 } -ResolveArea { $mixed }
Assert-True ($partial.observable -and $partial.onscreen_label_matches -eq 1 -and $partial.matches[0].rect -eq '20,0,10,10') 'main observation ignores offscreen label matches'
$empty = Get-TrayMainAreaObservation -FindArea { [IntPtr]1002 } -ResolveArea { $areas[1002] }
Assert-True ($empty.observable -and $empty.onscreen_label_matches -eq 0 -and $empty.scope -eq 'main-area-only') 'zero UIA matches only describes the visible area'

Write-Output 'PASS tray observer synthetic lifecycle: success, interrupted open/read, restore failure, originally open'
