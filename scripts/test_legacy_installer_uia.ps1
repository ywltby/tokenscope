#Requires -Version 7
# 合成原生窗口记录，不运行历史安装包，不读取真实注册表。
[CmdletBinding()]
param([string]$SyntheticNsis)

$ErrorActionPreference = 'Stop'
. (Join-Path $PSScriptRoot 'legacy_installer_uia.ps1')

function Assert-LegacyFixture([bool]$Condition,[string]$Detail) {
    if (-not $Condition) { throw "FAIL $Detail" }
    Write-Output "PASS $Detail"
}

function Assert-LegacyBlocked([scriptblock]$Operation,[string]$Pattern) {
    $observed = $null
    try { & $Operation | Out-Null } catch { $observed = $_.Exception.Message }
    Assert-LegacyFixture ($null -ne $observed -and $observed -like $Pattern) "blocked: $Pattern (actual: $observed)"
}

function New-Window($Hwnd,$Parent,$Class,$Text,$Id=0,$Style=0,$Enabled=$true,$Owner=0,$OwnerProcess=407) {
    [pscustomobject]@{ Hwnd=$Hwnd; ParentHwnd=$Parent; OwnerHwnd=$Owner; ClassName=$Class;
        Text=$Text; ControlId=$Id; Style=$Style; Visible=$true; Enabled=$Enabled; ProcessId=$OwnerProcess }
}

$en = @{
    caption='TokenScope Setup'; welcome='Welcome to TokenScope Setup'; next='&Next >'; cancel='Cancel';
    newer="A newer version of TokenScope is already installed! It is not recommended that you install an older version. If you really want to install this older version, it's better to uninstall the current version first. Select the operation you want to perform and click Next to continue.";
    no_uninstall='Do not uninstall (Downgrading without uninstall is disabled for this installer)'; uninstall='Uninstall before installing';
    quit='Are you sure you want to quit TokenScope Setup?'; yes='&Yes'; no='&No'
}
$zh = @{
    caption='TokenScope 安装'; welcome='欢迎使用 TokenScope 安装程序'; next='下一步(&N) >'; cancel='取消(&C)';
    newer='有一个更新版本的 TokenScope 已经安装了！不推荐你安装旧的版本。如果你真的想要安装这个旧的版本，推荐先卸载当前版本。选择你想要执行的操作后点击下一步以继续。';
    no_uninstall='请勿卸载（此安装程序禁止未卸载就进行版本降级的操作）'; uninstall='安装前卸载';
    quit='确定要退出 TokenScope 安装程序吗？'; yes='是(&Y)'; no='否(&N)'
}
function New-Frame($Language,[switch]$Reinstall,[switch]$Confirmation) {
    New-Window 100 0 '#32770' $Language.caption
    New-Window 101 100 '#32770' ''
    New-Window 201 100 'Button' $Language.next 1 1
    New-Window 202 100 'Button' $Language.cancel 2 0
    if ($Reinstall) {
        New-Window 102 101 'Static' $Language.newer 1200
        New-Window 103 101 'Button' $Language.uninstall 1201 9
        New-Window 104 101 'Button' $Language.no_uninstall 58009 0x08000009 $false
    } else {
        New-Window 102 101 'Static' $Language.welcome 1200
    }
    if ($Confirmation) {
        New-Window 300 0 '#32770' $Language.caption 0 0 $true 100
        New-Window 301 300 'Static' $Language.quit 65535
        New-Window 302 300 'Button' $Language.yes 6 1
        New-Window 303 300 'Button' $Language.no 7 0
    }
}

foreach ($language in @($en,$zh)) {
    $welcome = Get-LegacyNsisDecision -Nodes @(New-Frame $language) -ProcessId 407 -Phase observe
    Assert-LegacyFixture ($welcome.Kind -ceq 'welcome-next' -and $welcome.Button.ControlId -eq 1 -and $welcome.WizardHwnd -eq 100) 'unique stock Welcome permits only its genuine Next button'
    $seen = Get-LegacyNsisDecision -Nodes @(New-Frame $language) -ProcessId 407 -Phase observe -WizardHwnd 100 -WelcomeAdvanced
    Assert-LegacyFixture ($null -eq $seen) 'Welcome can be advanced at most once'
    $candidate = Get-LegacyNsisDecision -Nodes @(New-Frame $language -Reinstall) -ProcessId 407 -Phase observe -WizardHwnd 100 -WelcomeAdvanced
    Assert-LegacyFixture ($candidate.Kind -ceq 'wizard-cancel' -and $candidate.Button.ControlId -eq 2 -and $candidate.Notice.Text -ceq $language.newer) 'newer PageReinstall retains observed text and permits only Cancel'
    Assert-LegacyFixture ($candidate.Radio.ControlId -eq 58009 -and $candidate.Radio.Hwnd -eq 104 -and -not $candidate.Radio.Enabled -and
        ($candidate.Radio.Style -band 0x08000000) -ne 0) 'disabled radio is measured without assuming any nsDialogs control ID'
    $quit = Get-LegacyNsisDecision -Nodes @(New-Frame $language -Reinstall -Confirmation) -ProcessId 407 -Phase cancelling -WizardHwnd 100
    Assert-LegacyFixture ($quit.Kind -ceq 'confirm-quit' -and $quit.Button.ControlId -eq 6 -and $quit.DialogHwnd -eq 300 -and
        $quit.Notice.Text -ceq $language.quit) 'only the wizard-owned known quit confirmation can receive Yes'
}

$enabled = @(New-Frame $en -Reinstall)
($enabled | Where-Object Hwnd -eq 104).Enabled = $true
($enabled | Where-Object Hwnd -eq 104).Style = 9
Assert-LegacyBlocked { Get-LegacyNsisDecision -Nodes $enabled -ProcessId 407 -Phase observe } '*disabled*'

$fakeButton = @(New-Frame $en -Reinstall)
($fakeButton | Where-Object Hwnd -eq 104).Style = 0x08000000
Assert-LegacyBlocked { Get-LegacyNsisDecision -Nodes $fakeButton -ProcessId 407 -Phase observe } '*radio*'

$spliced = @(New-Frame $en -Reinstall)
($spliced | Where-Object Hwnd -eq 104).ParentHwnd = 100
Assert-LegacyBlocked { Get-LegacyNsisDecision -Nodes $spliced -ProcessId 407 -Phase observe } '*same PageReinstall*'

$creatingChildren = @(New-Frame $en -Reinstall | Where-Object Hwnd -ne 104)
$notReady = Get-LegacyNsisDecision -Nodes $creatingChildren -ProcessId 407 -Phase observe -AwaitPageControls
Assert-LegacyFixture ($null -eq $notReady) 'native snapshots taken while nsDialogs creates controls authorize no action'
Assert-LegacyBlocked { Get-LegacyNsisDecision -Nodes $spliced -ProcessId 407 -Phase observe -AwaitPageControls } '*same PageReinstall*'
Assert-LegacyBlocked { Get-LegacyNsisDecision -Nodes $enabled -ProcessId 407 -Phase observe -AwaitPageControls } '*disabled*'

$blankWelcomeNext = @(New-Frame $en)
($blankWelcomeNext | Where-Object Hwnd -eq 201).Text = ''
Assert-LegacyFixture ($null -eq (Get-LegacyNsisDecision -Nodes $blankWelcomeNext -ProcessId 407 -Phase observe -AwaitPageControls)) 'Welcome Next with transient empty caption waits when awaiting page controls'
Assert-LegacyBlocked { Get-LegacyNsisDecision -Nodes $blankWelcomeNext -ProcessId 407 -Phase observe } '*Welcome Next*'

$disabledWelcomeNext = @(New-Frame $en)
($disabledWelcomeNext | Where-Object Hwnd -eq 201).Enabled = $false
Assert-LegacyFixture ($null -eq (Get-LegacyNsisDecision -Nodes $disabledWelcomeNext -ProcessId 407 -Phase observe -AwaitPageControls)) 'Welcome Next still disabled during page initialization waits when awaiting page controls'

$missingWelcomeNext = @(New-Frame $en | Where-Object Hwnd -ne 201)
Assert-LegacyFixture ($null -eq (Get-LegacyNsisDecision -Nodes $missingWelcomeNext -ProcessId 407 -Phase observe -AwaitPageControls)) 'Welcome page without visible Next button yet waits when awaiting page controls'

$wrongStyleWelcomeNext = @(New-Frame $en)
($wrongStyleWelcomeNext | Where-Object Hwnd -eq 201).Text = ''
($wrongStyleWelcomeNext | Where-Object Hwnd -eq 201).Style = 9
Assert-LegacyBlocked { Get-LegacyNsisDecision -Nodes $wrongStyleWelcomeNext -ProcessId 407 -Phase observe -AwaitPageControls } '*Welcome Next*'

$duplicateWelcomeNext = @(New-Frame $en) + @(New-Window 299 100 'Button' '' 1 1)
Assert-LegacyBlocked { Get-LegacyNsisDecision -Nodes $duplicateWelcomeNext -ProcessId 407 -Phase observe -AwaitPageControls } '*Welcome Next*'

$blankCancel = @(New-Frame $en -Reinstall)
($blankCancel | Where-Object Hwnd -eq 202).Text = ''
Assert-LegacyFixture ($null -eq (Get-LegacyNsisDecision -Nodes $blankCancel -ProcessId 407 -Phase observe -AwaitPageControls)) 'PageReinstall Cancel with transient empty caption waits when awaiting page controls'
Assert-LegacyBlocked { Get-LegacyNsisDecision -Nodes $blankCancel -ProcessId 407 -Phase observe } '*Cancel*'

$wrongCancel = @(New-Frame $en -Reinstall)
($wrongCancel | Where-Object Hwnd -eq 202).Text = '&Next >'
Assert-LegacyBlocked { Get-LegacyNsisDecision -Nodes $wrongCancel -ProcessId 407 -Phase observe -AwaitPageControls } '*Cancel*'

$blankQuitYes = @(New-Frame $en -Reinstall -Confirmation)
($blankQuitYes | Where-Object Hwnd -eq 302).Text = ''
Assert-LegacyFixture ($null -eq (Get-LegacyNsisDecision -Nodes $blankQuitYes -ProcessId 407 -Phase cancelling -WizardHwnd 100 -AwaitPageControls)) 'quit confirmation Yes with transient empty caption waits when awaiting page controls'
Assert-LegacyBlocked { Get-LegacyNsisDecision -Nodes $blankQuitYes -ProcessId 407 -Phase cancelling -WizardHwnd 100 } '*quit confirmation Yes*'

$changedWizard = @(New-Frame $en -Reinstall)
Assert-LegacyBlocked { Get-LegacyNsisDecision -Nodes $changedWizard -ProcessId 407 -Phase observe -WizardHwnd 999 } '*wizard HWND changed*'

$unknownPrompt = @(New-Frame $zh -Reinstall -Confirmation)
($unknownPrompt | Where-Object Hwnd -eq 301).Text = '是否卸载当前程序？'
Assert-LegacyBlocked { Get-LegacyNsisDecision -Nodes $unknownPrompt -ProcessId 407 -Phase cancelling -WizardHwnd 100 } '*quit confirmation*'
Assert-LegacyBlocked { Get-LegacyNsisDecision -Nodes @(New-Frame $en -Reinstall -Confirmation) -ProcessId 407 -Phase observe } '*unexpected dialog*'

$wrongOwner = @(New-Frame $en -Reinstall -Confirmation)
($wrongOwner | Where-Object Hwnd -eq 300).OwnerHwnd = 999
Assert-LegacyBlocked { Get-LegacyNsisDecision -Nodes $wrongOwner -ProcessId 407 -Phase cancelling -WizardHwnd 100 } '*quit confirmation*'

$changedAction = @(New-Frame $en)
($changedAction | Where-Object Hwnd -eq 201).Text = '&Install'
Assert-LegacyBlocked { Get-LegacyNsisDecision -Nodes $changedAction -ProcessId 407 -Phase observe } '*Next*'
Assert-LegacyBlocked { Get-LegacyNsisDecision -Nodes $changedAction -ProcessId 407 -Phase observe -AwaitPageControls } '*Next*'

$disabledWrongAction = @(New-Frame $en)
($disabledWrongAction | Where-Object Hwnd -eq 201).Text = '&Install'
($disabledWrongAction | Where-Object Hwnd -eq 201).Enabled = $false
Assert-LegacyBlocked { Get-LegacyNsisDecision -Nodes $disabledWrongAction -ProcessId 407 -Phase observe -AwaitPageControls } '*Next*'

$foreign = @(New-Frame $en -Reinstall)
($foreign | Where-Object Hwnd -eq 104).ProcessId = 998
Assert-LegacyBlocked { Get-LegacyNsisDecision -Nodes $foreign -ProcessId 407 -Phase observe } '*radio*'

& {
    function Assert-HostedInstallRunner { throw 'synthetic hosted guard' }
    Assert-LegacyBlocked {
        Invoke-LegacyInteractiveDowngradeProbe -Path 'unregistered-inert.exe' -ExpectedVersion 0.12.0 -HistoricalVersion 0.11.0
    } '*synthetic hosted guard*'
}

Initialize-LegacyNsisNative
$uia = [TokenScopeLegacyNsis.UiaWitness]::new()
$uia.Hwnd = 393584
$uia.ProcessId = 2012
$uia.ControlType = 50033
$uia.Name = 'Next >'
$uia.Enabled = $true
$msaa = [TokenScopeLegacyNsis.MsaaWitness]::new()
$msaa.Hwnd = 393584
$msaa.ProcessId = 2012
$msaa.Role = 0x2b
$msaa.Name = '&Next >'
$msaa.DefaultAction = 'Press'
$msaa.Source = 'AccessibleObjectFromWindow(OBJID_CLIENT)'
$selectButton = {
    param([bool]$HasInvoke,[bool]$HasBoundLegacy)
    [TokenScopeLegacyNsis.Accessibility]::SelectVerifiedRoute($uia,$msaa,393584,2012,'&Next >',50000,$true,$HasInvoke,$HasBoundLegacy)
}
Assert-LegacyFixture ((& $selectButton $false $false) -ceq 'MSAA.accDoDefaultAction') 'Runner Pane can fall back only with a matching native MSAA pushbutton and actual default action'
Assert-LegacyFixture ((& $selectButton $false $true) -ceq 'UIA.LegacyIAccessiblePattern.DoDefaultAction') 'genuine bound LegacyIAccessiblePattern is preferred when present'
$uia.ControlType = 50000
Assert-LegacyFixture ((& $selectButton $true $true) -ceq 'UIA.InvokePattern') 'native UIA Button+InvokePattern remains preferred'
$uia.ControlType = 50033
$uia.ProcessId = 9999
Assert-LegacyBlocked { & $selectButton $false $false } '*CUIAutomation*pid=9999/2012*'
$uia.ProcessId = 2012
$uia.Hwnd = 19288
Assert-LegacyBlocked { & $selectButton $false $false } '*CUIAutomation*HWND=19288/393584*'
$uia.Hwnd = 393584
$uia.Offscreen = $true
Assert-LegacyBlocked { & $selectButton $false $false } '*CUIAutomation*offscreen=True*'
$uia.Offscreen = $false
$uia.ControlType = 50007
Assert-LegacyBlocked { & $selectButton $false $false } '*CUIAutomation*role=50007/50000*'
$uia.ControlType = 50033
$msaa.ProcessId = 9999
Assert-LegacyBlocked { & $selectButton $false $true } '*MSAA*pid=9999/2012*'
$msaa.ProcessId = 2012
$msaa.Hwnd = 19288
Assert-LegacyBlocked { & $selectButton $false $false } '*MSAA*HWND=19288/393584*'
$msaa.Hwnd = 393584
$msaa.Name = 'Install'
Assert-LegacyBlocked { & $selectButton $false $false } '*MSAA*name=Install*'
$msaa.Name = '&Next >'
$msaa.DefaultAction = ''
Assert-LegacyBlocked { & $selectButton $false $true } '*MSAA*default action*'
$msaa.DefaultAction = 'Press'
$msaa.Role = 0x2d
Assert-LegacyBlocked { & $selectButton $false $false } '*MSAA*role=45/43*'
$msaa.Role = 0x2b
$msaa.State = 0x10000
Assert-LegacyBlocked { & $selectButton $false $false } '*MSAA*state=0x10000*'

$uia.Name = $en.no_uninstall
$uia.Enabled = $false
$msaa.Name = $en.no_uninstall
$msaa.Role = 0x2d
$msaa.State = 1
$msaa.DefaultAction = $null
$selectRadio = {
    [TokenScopeLegacyNsis.Accessibility]::SelectVerifiedRoute($uia,$msaa,393584,2012,$en.no_uninstall,50013,$false,$false,$false)
}
Assert-LegacyFixture ((& $selectRadio) -ceq 'UIA+MSAA.ControlState') 'raw Pane can corroborate a disabled MSAA radio without invoking it'
$msaa.State = 0
Assert-LegacyBlocked { & $selectRadio } '*MSAA*state=0x0*'
$msaa.State = 1
$uia.Enabled = $true
Assert-LegacyBlocked { & $selectRadio } '*CUIAutomation*enabled=True*'

Write-Output 'PASS legacy interactive downgrade read-only contracts'

if ($SyntheticNsis) {
    # 这个临时向导只含欢迎页和三个原生观察控件。没有注册表、文件安装或卸载动作。
    $compiler = (Get-Item -LiteralPath $SyntheticNsis).FullName
    $parent = (Get-Item -LiteralPath ([IO.Path]::GetTempPath())).FullName
    $scratch = Join-Path $parent ('tokenscope-nsis-observer-' + [Guid]::NewGuid().ToString('N'))
    [IO.Directory]::CreateDirectory($scratch) | Out-Null
    $success = $false
    try {
        foreach ($case in @(
            @{ name='English'; suffix='cancel'; text=$en; abort=''; enabled='0'; extension=''; failure='' },
            @{ name='English'; suffix='msaa-cancel'; text=$en; abort=''; enabled='0'; extension=''; failure=''; msaa=$true },
            @{ name='SimpChinese'; suffix='msaa-confirm'; text=$zh; abort='!define MUI_ABORTWARNING'; enabled='0'; extension=''; failure=''; msaa=$true },
            @{
                name='English'; suffix='wrong-exit'; text=$en; abort='!define MUI_CUSTOMFUNCTION_ABORT FixtureAbort';
                enabled='0'; extension=('Function FixtureAbort' + [char]10 + '  SetErrorLevel 0' + [char]10 + 'FunctionEnd');
                failure='*cancel exit code*'
            },
            @{
                name='English'; suffix='enabled-radio'; text=$en; abort=''; enabled='1'; extension=''; failure='*not disabled*'
            }
        )) {
            $template = @'
Unicode true
Name "TokenScope"
RequestExecutionLevel user
OutFile "__OUT__"
!include "MUI2.nsh"
!include "nsDialogs.nsh"
__ABORT__
!insertmacro MUI_PAGE_WELCOME
Page custom PageFixture
!insertmacro MUI_PAGE_INSTFILES
!insertmacro MUI_LANGUAGE "__LANG__"

Function PageFixture
  nsDialogs::Create 1018
  Pop $0
  ${NSD_CreateLabel} 0 0 100% 24u "__NOTICE__"
  Pop $0
  ${NSD_CreateRadioButton} 30u 50u -30u 8u "__REMOVE__"
  Pop $0
  ${NSD_Check} $0
  ${NSD_CreateRadioButton} 30u 70u -30u 8u "__KEEP__"
  Pop $0
  EnableWindow $0 __ENABLED__
  nsDialogs::Show
FunctionEnd

Section
  Abort "The synthetic observer must never reach the installation step"
SectionEnd
__EXTRA__
'@
            $stem = $case.name + '-' + $case.suffix
            $exe = Join-Path $scratch ($stem + '.exe')
            $fixture = Join-Path $scratch ($stem + '.nsi')
            $source = $template.Replace('__OUT__',$exe).Replace('__LANG__',$case.name).Replace('__ABORT__',$case.abort).
                Replace('__NOTICE__',$case.text.newer).Replace('__REMOVE__',$case.text.uninstall).Replace('__KEEP__',$case.text.no_uninstall).
                Replace('__ENABLED__',$case.enabled).Replace('__EXTRA__',$case.extension)
            [IO.File]::WriteAllText($fixture,$source,[Text.UTF8Encoding]::new($false))
            & $compiler /V2 /INPUTCHARSET UTF8 $fixture
            if ($LASTEXITCODE -ne 0) { throw '合成 NSIS 向导编译失败' }
            Initialize-LegacyNsisNative
            $process = Start-Process -FilePath $exe -PassThru
            try {
                if ($case.failure) {
                    $failure = $null
                    try { Invoke-LegacyNsisWizardProcess -Process $process -Path $exe | Out-Null }
                    catch { $failure = $_.Exception }
                    Assert-LegacyFixture ($null -ne $failure -and $failure.Message -like $case.failure) "$stem 在真实原生向导中阻断"
                    $observation = $failure.Data['legacy_interactive_observation']
                    Assert-LegacyFixture ($process.HasExited -and $null -ne $observation -and $false -eq $observation.pass -and
                        $observation.pid -eq $process.Id -and @($observation.observed_controls).Count -gt 0) (
                        "$stem 仅停止所启动进程且保留观测 " +
                        "(exited=$($process.HasExited), observed=$($null -ne $observation), pass=$($observation.pass), " +
                        "probed=$($process.Id)/$($observation.pid), controls=$(@($observation.observed_controls).Count))")
                    continue
                }
                $result = Invoke-LegacyNsisWizardProcess -Process $process -Path $exe -ExerciseMsaa:([bool]$case.msaa)
            } finally { $process.Dispose() }
            Assert-LegacyFixture ($result.pass -and $result.exit_confirmed -and $result.pid -gt 0 -and $result.wizard_hwnd -gt 0 -and
                $result.newer_notice -ceq $case.text.newer -and -not $result.no_uninstall_radio.enabled -and
                $result.no_uninstall_radio.ws_disabled -and $result.no_uninstall_radio.uia_enabled -ceq $false -and
                $result.no_uninstall_radio.uia_pid -eq $result.pid -and
                $result.no_uninstall_radio.uia_hwnd -eq $result.no_uninstall_radio.hwnd -and
                $result.no_uninstall_radio.uia_offscreen -ceq $false -and
                $result.no_uninstall_radio.uia_name -ceq $case.text.no_uninstall -and
                $result.no_uninstall_radio.uia_control_type -in @(50013,50033)) "$stem 实窗验证了同 PID、原生文案与禁用 radio"
            $unboundActions = @($result.actions | Where-Object {
                $_.uia_pid -ne $result.pid -or $_.uia_hwnd -ne $_.hwnd -or -not $_.uia_enabled -or
                $_.uia_offscreen -cne $false -or
                (ConvertTo-LegacyNsisButtonName $_.uia_name) -cne (ConvertTo-LegacyNsisButtonName $_.text)
            })
            Assert-LegacyFixture ($unboundActions.Count -eq 0 -and $result.actions.Count -gt 0) "$stem 所有动作带真实 UIA PID、HWND、文案、Enabled 与 Offscreen"
            if ($case.msaa -or $result.no_uninstall_radio.uia_control_type -eq 50033) {
                $radio = $result.no_uninstall_radio
                Assert-LegacyFixture ($radio.accessibility_method -ceq 'UIA+MSAA.ControlState' -and
                    $radio.msaa.Role -eq 0x2d -and ($radio.msaa.State -band 1) -ne 0 -and
                    $radio.msaa.ProcessId -eq $result.pid -and $radio.msaa.Hwnd -eq $radio.hwnd) "$stem 真实 MSAA 独立证实同一 HWND radio 为 0x2D 且 unavailable"
            }
            if ($case.msaa) {
                $invalidReceipts = @($result.actions | Where-Object {
                    $_.method -cne 'MSAA.accDoDefaultAction' -or $_.uia_control_type -notin @(50000,50033) -or
                    $_.msaa.Role -ne 0x2b -or $_.msaa.Hwnd -ne $_.hwnd -or $_.msaa.ProcessId -ne $result.pid -or
                    -not $_.msaa.DefaultAction -or -not $_.msaa.Source
                })
                Assert-LegacyFixture ($invalidReceipts.Count -eq 0 -and $result.actions.Count -gt 0) "$stem 真实 MSAA 按钮回执与同 HWND/PID 的原始 UIA 证据一致"
                $actionReceipt = @($result.actions | ForEach-Object {
                    "$($_.kind):UIA=$($_.uia_control_type)/MSAA=$($_.msaa.Role)/$($_.msaa.Source)"
                }) -join ','
                Write-Output $actionReceipt
            }
            $actionNames = @($result.actions | ForEach-Object kind) -join ','
            $expected = if ($case.abort) { 'welcome-next,wizard-cancel,confirm-quit' } else { 'welcome-next,wizard-cancel' }
            Assert-LegacyFixture ($actionNames -ceq $expected -and $result.exit_code -eq 1) "$stem 原生辅助功能只执行受控动作 $actionNames，取消退出码 $($result.exit_code)"
        }
        $success = $true
    } finally {
        if ($success) {
            python -B (Join-Path $PSScriptRoot 'windows_recycle_target.py') $scratch $parent
            if ($LASTEXITCODE -ne 0) { throw '无法验证合成夹具回收' }
        } else { Write-Output "保留失败现场 $scratch" }
    }
}
