#Requires -Version 7
# Tauri CLI 2.12.1 的 PageReinstall 与上游 NSIS MUI 文案。导入不会启动任何程序。
# nsDialogs 的 radio 控件 ID 运行时分配，不纳入固定 ID 列表。
function Get-LegacyNsisTemplates {
    @{
        en = @{
            title='TokenScope Setup'; welcome='Welcome to TokenScope Setup'; next='Next >'; cancel='Cancel';
            newer='A newer version of TokenScope is already installed!'; uninstall='Uninstall before installing';
            no_uninstall='Do not uninstall (Downgrading without uninstall is disabled for this installer)';
            quit='Are you sure you want to quit TokenScope Setup?'
        }
        zh = @{
            title='TokenScope 安装'; welcome='欢迎使用 TokenScope 安装程序'; next='下一步 >'; cancel='取消';
            newer='有一个更新版本的 TokenScope 已经安装了！'; uninstall='安装前卸载';
            no_uninstall='请勿卸载（此安装程序禁止未卸载就进行版本降级的操作）';
            quit='确定要退出 TokenScope 安装程序吗？'
        }
    }
}

function ConvertTo-LegacyNsisButtonName([string]$Text) {
    return (($Text -creplace '\(&?[A-Za-z]\)','').Replace('&','')).Trim()
}

function Get-LegacyNsisPushButton {
    param($Nodes,[long]$Parent,[int]$Id,[string[]]$Names,[string]$Purpose,[switch]$AwaitReady)
    $buttons = @($Nodes | Where-Object {
        $_.ParentHwnd -eq $Parent -and $_.ControlId -eq $Id -and $_.ClassName -ieq 'Button'
    })
    if ($AwaitReady -and ($buttons.Count -eq 0 -or (
        $buttons.Count -eq 1 -and ($buttons[0].Style -band 15) -in @(0,1) -and (
            [string]::IsNullOrWhiteSpace($buttons[0].Text) -or (
                -not $buttons[0].Enabled -and (ConvertTo-LegacyNsisButtonName $buttons[0].Text) -cin $Names
            )
        )
    ))) {
        return
    }
    if ($buttons.Count -ne 1 -or -not $buttons[0].Enabled -or
        ($buttons[0].Style -band 15) -notin @(0,1) -or
        (ConvertTo-LegacyNsisButtonName $buttons[0].Text) -cnotin $Names) {
        throw "Missing unique, enabled NSIS $Purpose push button"
    }
    return $buttons[0]
}

function Get-LegacyNsisDecision {
    param(
        [object[]]$Nodes, [int]$ProcessId,
        [ValidateSet('observe','cancelling')][string]$Phase,
        [long]$WizardHwnd=0, [switch]$WelcomeAdvanced, [switch]$AwaitPageControls
    )
    $templates = Get-LegacyNsisTemplates
    $visible = @($Nodes | Where-Object { $_.ProcessId -eq $ProcessId -and $_.Visible })
    $dialogs = @($visible | Where-Object { $_.ClassName -ceq '#32770' -and $_.ParentHwnd -eq 0 })
    $wizards = @($dialogs | Where-Object {
        $_.OwnerHwnd -eq 0 -and $_.Text -cmatch '^(?:TokenScope Setup|TokenScope 安装)(?::.*)?$'
    })
    if ($wizards.Count -gt 1) { throw 'Found multiple candidate installer wizards' }
    if ($WizardHwnd -and $wizards.Count -eq 1 -and $wizards[0].Hwnd -ne $WizardHwnd) {
        throw 'Installer wizard HWND changed'
    }
    if ($wizards.Count -eq 0) {
        if ($dialogs.Count -gt 0) { throw 'Unexpected dialog without the owned installer wizard' }
        return
    }
    $wizard = $wizards[0]
    $template = if ($wizard.Text.StartsWith($templates.en.title,[StringComparison]::Ordinal)) { $templates.en } else { $templates.zh }
    $modals = @($dialogs | Where-Object Hwnd -ne $wizard.Hwnd)
    if ($Phase -eq 'cancelling') {
        if ($modals.Count -eq 0) { return }
        if ($modals.Count -ne 1 -or $modals[0].OwnerHwnd -ne $wizard.Hwnd -or
            $modals[0].Text -cne $template.title) { throw 'Unexpected NSIS quit confirmation window or owner' }
        $modal = $modals[0]
        $prompts = @($visible | Where-Object {
            $_.ParentHwnd -eq $modal.Hwnd -and $_.ClassName -ieq 'Static' -and $_.Text -ceq $template.quit
        })
        if ($prompts.Count -ne 1) { throw 'Unexpected NSIS quit confirmation message' }
        # A Windows message box localizes its buttons independently of the installer.
        $yes = Get-LegacyNsisPushButton -Nodes $visible -Parent $modal.Hwnd -Id 6 -Names @('Yes','是') -Purpose 'quit confirmation Yes' -AwaitReady:$AwaitPageControls
        $no = Get-LegacyNsisPushButton -Nodes $visible -Parent $modal.Hwnd -Id 7 -Names @('No','否') -Purpose 'quit confirmation No' -AwaitReady:$AwaitPageControls
        if ($null -eq $yes -or $null -eq $no) { return }
        return [pscustomobject]@{ Kind='confirm-quit'; WizardHwnd=$wizard.Hwnd; DialogHwnd=$modal.Hwnd;
            Button=$yes; Notice=$prompts[0] }
    }
    if ($modals.Count -gt 0) { throw 'Unexpected dialog before cancellation; no action is authorized' }
    $pages = @($visible | Where-Object { $_.ClassName -ceq '#32770' -and $_.ParentHwnd -eq $wizard.Hwnd })
    $labels = @($visible | Where-Object {
        $_.ClassName -ieq 'Static' -and $_.ParentHwnd -in $pages.Hwnd
    })
    $newer = @($labels | Where-Object { ([string]$_.Text).StartsWith($template.newer,[StringComparison]::Ordinal) })
    if ($newer.Count -gt 0) {
        if ($newer.Count -ne 1) { throw 'PageReinstall newer notice is ambiguous' }
        $noUninstall = @($visible | Where-Object { $_.ClassName -ieq 'Button' -and $_.Text -ceq $template.no_uninstall })
        $uninstall = @($visible | Where-Object { $_.ClassName -ieq 'Button' -and $_.Text -ceq $template.uninstall })
        # nsDialogs makes the label and radio HWNDs visible one at a time.
        # The bounded observer may await a complete frame, but cannot act on a partial frame.
        if ($AwaitPageControls -and ($noUninstall.Count -eq 0 -or $uninstall.Count -eq 0) -and
            $noUninstall.Count -le 1 -and $uninstall.Count -le 1) { return }
        if ($noUninstall.Count -ne 1 -or $uninstall.Count -ne 1 -or
            ($noUninstall[0].Style -band 15) -ne 9 -or ($uninstall[0].Style -band 15) -ne 9) {
            throw 'Expected two identifiable NSIS PageReinstall radio buttons'
        }
        if ($noUninstall[0].ParentHwnd -ne $newer[0].ParentHwnd -or $uninstall[0].ParentHwnd -ne $newer[0].ParentHwnd) {
            throw 'The warning and radio buttons are not on the same PageReinstall child dialog'
        }
        if ($noUninstall[0].Enabled -or ($noUninstall[0].Style -band 0x08000000) -eq 0) {
            throw 'PageReinstall no-uninstall radio is not disabled'
        }
        $cancel = Get-LegacyNsisPushButton -Nodes $visible -Parent $wizard.Hwnd -Id 2 -Names @($template.cancel) -Purpose 'Cancel' -AwaitReady:$AwaitPageControls
        if ($null -eq $cancel) { return }
        return [pscustomobject]@{ Kind='wizard-cancel'; WizardHwnd=$wizard.Hwnd; DialogHwnd=$wizard.Hwnd;
            PageHwnd=$newer[0].ParentHwnd; Button=$cancel; Notice=$newer[0]; Radio=$noUninstall[0] }
    }
    $welcome = @($labels | Where-Object Text -CEQ $template.welcome)
    if ($welcome.Count -eq 1 -and -not $WelcomeAdvanced) {
        $next = Get-LegacyNsisPushButton -Nodes $visible -Parent $wizard.Hwnd -Id 1 -Names @($template.next) -Purpose 'Welcome Next' -AwaitReady:$AwaitPageControls
        if ($null -eq $next) { return }
        return [pscustomobject]@{ Kind='welcome-next'; WizardHwnd=$wizard.Hwnd; DialogHwnd=$wizard.Hwnd;
            Button=$next; Notice=$welcome[0] }
    }
    if ($welcome.Count -gt 1) { throw 'Ambiguous NSIS Welcome page' }
}

function Invoke-LegacyInteractiveDowngradeProbe {
    param(
        [Parameter(Mandatory=$true)][string]$Path,
        [Parameter(Mandatory=$true)][string]$ExpectedVersion,
        [Parameter(Mandatory=$true)][string]$HistoricalVersion
    )
    Assert-HostedInstallRunner
    if ($HistoricalVersion -cnotmatch '^0\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$' -or
        $ExpectedVersion -cnotmatch '^0\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$' -or
        [Version]$HistoricalVersion -lt [Version]'0.2.0' -or [Version]$HistoricalVersion -gt [Version]'0.11.0' -or
        [Version]$ExpectedVersion -le [Version]$HistoricalVersion) {
        throw 'The historical version must be in the disabled-downgrade range and older than the installed guardrail'
    }
    $asset = Get-Item -LiteralPath ([IO.Path]::GetFullPath($Path)) -ErrorAction Stop
    if ($asset.PSIsContainer -or $asset.Extension -ine '.exe' -or
        ($asset.Attributes -band [IO.FileAttributes]::ReparsePoint)) { throw 'Historical installer must be a regular EXE' }
    $identity = [Diagnostics.FileVersionInfo]::GetVersionInfo($asset.FullName)
    if ($identity.ProductName -cne 'TokenScope' -or ([string]$identity.ProductVersion).Trim() -cne $HistoricalVersion) {
        throw 'Historical NSIS PE product/version does not match the registered installer'
    }
    $sha = (Get-FileHash -LiteralPath $asset.FullName -Algorithm SHA256).Hash.ToLowerInvariant()
    Initialize-LegacyNsisNative
    $process = Start-Process -FilePath $asset.FullName -PassThru
    try {
        $receipt = Invoke-LegacyNsisWizardProcess -Process $process -Path $asset.FullName
        if ((Get-FileHash -LiteralPath $asset.FullName -Algorithm SHA256).Hash.ToLowerInvariant() -cne $sha) {
            throw 'Historical asset bytes changed during graphical verification'
        }
        $receipt.installer_path = $asset.FullName
        $receipt.installer_sha256 = $sha
        $receipt.historical_version = $HistoricalVersion
        $receipt.expected_installed_version = $ExpectedVersion
        # Tauri substitutes the product name, not the installed version, in newerVersionInstalled.
        $receipt.observed_installed_version = $null
        return $receipt
    } finally { $process.Dispose() }
}

function Initialize-LegacyNsisNative {
    if ('TokenScopeLegacyNsis.Native' -as [type]) { return }
    Add-Type -TypeDefinition @'
using System;
using System.Collections.Generic;
using System.Diagnostics;
using System.Runtime.InteropServices;
using System.Text;
using System.Text.RegularExpressions;

namespace TokenScopeLegacyNsis {
    public sealed class Node {
        public long Hwnd { get; set; }
        public long ParentHwnd { get; set; }
        public long OwnerHwnd { get; set; }
        public int ProcessId { get; set; }
        public string ClassName { get; set; }
        public string Text { get; set; }
        public int ControlId { get; set; }
        public int Style { get; set; }
        public bool Visible { get; set; }
        public bool Enabled { get; set; }
    }

    // The leading vtable slots below follow Windows SDK UIAutomationClient.idl.
    // Reserved methods are only present for ABI ordering and are never used.
    [ComImport, Guid("30cbe57d-d9d0-452a-ab13-7ac5ac4825ee"), InterfaceType(ComInterfaceType.InterfaceIsIUnknown)]
    interface IAutomation {
        void ReservedCompareElements();
        void ReservedCompareRuntimeIds();
        void ReservedGetRootElement();
        IElement ElementFromHandle(IntPtr hwnd);
    }
    [ComImport, Guid("d22108aa-8ac5-49a5-837b-37bbb3d7591e"), InterfaceType(ComInterfaceType.InterfaceIsIUnknown)]
    interface IElement {
        void ReservedSetFocus();
        void ReservedGetRuntimeId();
        void ReservedFindFirst();
        void ReservedFindAll();
        void ReservedFindFirstBuildCache();
        void ReservedFindAllBuildCache();
        void ReservedBuildUpdatedCache();
        [return: MarshalAs(UnmanagedType.Struct)] object GetCurrentPropertyValue(int propertyId);
        void ReservedGetCurrentPropertyValueEx();
        void ReservedGetCachedPropertyValue();
        void ReservedGetCachedPropertyValueEx();
        void ReservedGetCurrentPatternAs();
        void ReservedGetCachedPatternAs();
        [return: MarshalAs(UnmanagedType.IUnknown)] object GetCurrentPattern(int patternId);
    }
    [ComImport, Guid("fb377fbe-8ea6-46d5-9c73-6499642d3059"), InterfaceType(ComInterfaceType.InterfaceIsIUnknown)]
    interface IInvoke {
        void Invoke();
    }
    // IAccessible extends IDispatch. Keep all intervening SDK OleAcc.idl slots;
    // this uses the direct ABI, not dynamic dispatch or late-bound property names.
    [ComImport, Guid("618736e0-3c3d-11cf-810c-00aa00389b71"), InterfaceType(ComInterfaceType.InterfaceIsIUnknown)]
    interface IAccessible {
        void ReservedGetTypeInfoCount();
        void ReservedGetTypeInfo();
        void ReservedGetIDsOfNames();
        void ReservedDispatchInvoke();
        void ReservedGetParent();
        void ReservedGetChildCount();
        void ReservedGetChild();
        [PreserveSig] int GetName([MarshalAs(UnmanagedType.Struct)] object child, [MarshalAs(UnmanagedType.BStr)] out string name);
        void ReservedGetValue();
        void ReservedGetDescription();
        [PreserveSig] int GetRole([MarshalAs(UnmanagedType.Struct)] object child, [MarshalAs(UnmanagedType.Struct)] out object role);
        [PreserveSig] int GetState([MarshalAs(UnmanagedType.Struct)] object child, [MarshalAs(UnmanagedType.Struct)] out object state);
        void ReservedGetHelp();
        void ReservedGetHelpTopic();
        void ReservedGetKeyboardShortcut();
        void ReservedGetFocus();
        void ReservedGetSelection();
        [PreserveSig] int GetDefaultAction([MarshalAs(UnmanagedType.Struct)] object child, [MarshalAs(UnmanagedType.BStr)] out string action);
        void ReservedSelect();
        void ReservedLocation();
        void ReservedNavigate();
        void ReservedHitTest();
        [PreserveSig] int DoDefaultAction([MarshalAs(UnmanagedType.Struct)] object child);
    }
    [ComImport, Guid("828055ad-355b-4435-86d5-3b51c14a9b1b"), InterfaceType(ComInterfaceType.InterfaceIsIUnknown)]
    interface ILegacyPattern {
        void ReservedSelect();
        void DoDefaultAction();
        void ReservedSetValue();
        int GetCurrentChildId();
        void ReservedGetCurrentName();
        void ReservedGetCurrentValue();
        void ReservedGetCurrentDescription();
        void ReservedGetCurrentRole();
        void ReservedGetCurrentState();
        void ReservedGetCurrentHelp();
        void ReservedGetCurrentKeyboardShortcut();
        void ReservedGetCurrentSelection();
        void ReservedGetCurrentDefaultAction();
        void ReservedGetCachedChildId();
        void ReservedGetCachedName();
        void ReservedGetCachedValue();
        void ReservedGetCachedDescription();
        void ReservedGetCachedRole();
        void ReservedGetCachedState();
        void ReservedGetCachedHelp();
        void ReservedGetCachedKeyboardShortcut();
        void ReservedGetCachedSelection();
        void ReservedGetCachedDefaultAction();
        IAccessible GetIAccessible();
    }
    public sealed class MsaaWitness {
        public long Hwnd { get; set; }
        public int ProcessId { get; set; }
        public int Role { get; set; }
        public int State { get; set; }
        public string Name { get; set; }
        public string DefaultAction { get; set; }
        public string Source { get; set; }
    }
    public sealed class UiaWitness {
        public long Hwnd { get; set; }
        public int ProcessId { get; set; }
        public int ControlType { get; set; }
        public string Name { get; set; }
        public bool Enabled { get; set; }
        public bool Offscreen { get; set; }
        public string Method { get; set; }
        public MsaaWitness Msaa { get; set; }
    }

    public static class Accessibility {
        const int ProcessId = 30002, ControlType = 30003, Name = 30005;
        const int IsEnabled = 30010, NativeWindowHandle = 30020, IsOffscreen = 30022;
        const int HasInvokePattern = 30031, HasLegacyPattern = 30090;
        const int Button = 50000, RadioButton = 50013, Pane = 50033;
        const int InvokePattern = 10000, LegacyPattern = 10018;
        const int ClientObject = -4, ChildIdSelf = 0;
        const int PushButtonRole = 0x2B, RadioButtonRole = 0x2D;
        const int Unavailable = 0x1, InvisibleOrOffscreen = 0x18000;

        [DllImport("oleacc.dll")]
        static extern int AccessibleObjectFromWindow(IntPtr hwnd, int id, ref Guid iid,
            [MarshalAs(UnmanagedType.Interface)] out IAccessible accessible);
        [DllImport("oleacc.dll")]
        static extern int CreateStdAccessibleObject(IntPtr hwnd, int id, ref Guid iid,
            [MarshalAs(UnmanagedType.Interface)] out IAccessible accessible);
        [DllImport("oleacc.dll")]
        static extern int WindowFromAccessibleObject([MarshalAs(UnmanagedType.Interface)] IAccessible accessible, out IntPtr hwnd);
        [DllImport("user32.dll")]
        static extern uint GetWindowThreadProcessId(IntPtr hwnd, out int processId);

        static string Caption(string text) {
            return Regex.Replace(text ?? "", @"\(&?[A-Za-z]\)", "").Replace("&", "").Trim();
        }
        static long NativeHandle(long hwnd) { return hwnd & 0xFFFFFFFFL; }
        static void Release(object value) {
            if (value != null && Marshal.IsComObject(value)) Marshal.ReleaseComObject(value);
        }
        static void RequireSuccess(int result, string operation) {
            if (result != 0) throw new InvalidOperationException(operation + " returned HRESULT 0x" + result.ToString("X8"));
        }
        static void VerifyUia(UiaWitness seen, long hwnd, int pid, string name, int type, bool enabled) {
            if (hwnd == 0 || pid <= 0 || String.IsNullOrWhiteSpace(name) ||
                NativeHandle(seen.Hwnd) != NativeHandle(hwnd) || seen.ProcessId != pid ||
                (seen.ControlType != type && seen.ControlType != Pane) || seen.Enabled != enabled || seen.Offscreen ||
                !String.Equals(Caption(seen.Name), Caption(name), StringComparison.Ordinal)) {
                throw new InvalidOperationException(
                    "CUIAutomation did not identify the exact owned NSIS control: pid=" + seen.ProcessId + "/" + pid +
                    " HWND=" + seen.Hwnd + "/" + hwnd + " role=" + seen.ControlType + "/" + type +
                    " enabled=" + seen.Enabled + " offscreen=" + seen.Offscreen + " name=" + seen.Name);
            }
        }
        public static string SelectVerifiedRoute(UiaWitness uia, MsaaWitness msaa, long hwnd, int pid,
            string name, int type, bool enabled, bool hasInvoke, bool hasBoundLegacy) {
            if ((type != Button || !enabled) && (type != RadioButton || enabled))
                throw new InvalidOperationException("Unexpected NSIS accessibility operation");
            VerifyUia(uia, hwnd, pid, name, type, enabled);
            if (uia.ControlType == Button && hasInvoke) return "UIA.InvokePattern";
            if (uia.ControlType == RadioButton && msaa == null) return "UIA.ControlState";

            if (msaa == null) throw new InvalidOperationException("MSAA proof is required for the NSIS control");
            int role = type == Button ? PushButtonRole : RadioButtonRole;
            if (NativeHandle(msaa.Hwnd) != NativeHandle(hwnd) || msaa.ProcessId != pid || msaa.Role != role ||
                (((msaa.State & Unavailable) == 0) != enabled) || (msaa.State & InvisibleOrOffscreen) != 0 ||
                !String.Equals(Caption(msaa.Name), Caption(name), StringComparison.Ordinal)) {
                throw new InvalidOperationException(
                    "MSAA did not corroborate the exact owned NSIS control: pid=" + msaa.ProcessId + "/" + pid +
                    " HWND=" + msaa.Hwnd + "/" + hwnd + " role=" + msaa.Role + "/" + role +
                    " state=0x" + msaa.State.ToString("X") + " name=" + msaa.Name + " source=" + msaa.Source);
            }
            if (type == RadioButton) return "UIA+MSAA.ControlState";
            if (String.IsNullOrWhiteSpace(msaa.DefaultAction)) {
                throw new InvalidOperationException("MSAA NSIS pushbutton does not provide a default action");
            }
            return hasBoundLegacy ? "UIA.LegacyIAccessiblePattern.DoDefaultAction" : "MSAA.accDoDefaultAction";
        }

        static MsaaWitness ReadMsaa(IAccessible accessible, string source, bool inspectAction) {
            RequireSuccess(WindowFromAccessibleObject(accessible, out IntPtr hwnd), "MSAA WindowFromAccessibleObject");
            if (hwnd == IntPtr.Zero || GetWindowThreadProcessId(hwnd, out int pid) == 0)
                throw new InvalidOperationException("MSAA object did not reverse-bind to an owned window");
            RequireSuccess(accessible.GetName(ChildIdSelf, out string name), "MSAA accName(CHILDID_SELF)");
            RequireSuccess(accessible.GetRole(ChildIdSelf, out object role), "MSAA accRole(CHILDID_SELF)");
            RequireSuccess(accessible.GetState(ChildIdSelf, out object state), "MSAA accState(CHILDID_SELF)");
            if (!(role is int) || !(state is int))
                throw new InvalidOperationException("MSAA did not return the numeric role and state of the NSIS control");
            string action = null;
            if (inspectAction && accessible.GetDefaultAction(ChildIdSelf, out action) != 0) action = null;
            return new MsaaWitness { Hwnd = hwnd.ToInt64(), ProcessId = pid, Name = name, Role = (int)role,
                State = (int)state, DefaultAction = action, Source = source };
        }

        static UiaWitness Visit(long hwnd, int pid, string name, int type, bool enabled, bool exerciseMsaa) {
            // Standard UI Automation and Microsoft Active Accessibility providers only.
            // Never use raw control commands or try a second action after an invocation.
            var cls = Type.GetTypeFromCLSID(new Guid("ff48dba4-60ef-4201-aa87-54103eef594e"));
            var automation = (IAutomation)Activator.CreateInstance(cls);
            IElement element = null;
            object pattern = null;
            IAccessible accessible = null;
            try {
                element = automation.ElementFromHandle((IntPtr)hwnd);
                if (element == null) throw new InvalidOperationException("Owned NSIS control has no UI Automation element");
                var seen = new UiaWitness {
                    Hwnd = Convert.ToInt64(element.GetCurrentPropertyValue(NativeWindowHandle)),
                    ProcessId = Convert.ToInt32(element.GetCurrentPropertyValue(ProcessId)),
                    ControlType = Convert.ToInt32(element.GetCurrentPropertyValue(ControlType)),
                    Name = (string)element.GetCurrentPropertyValue(Name),
                    Enabled = (bool)element.GetCurrentPropertyValue(IsEnabled),
                    Offscreen = (bool)element.GetCurrentPropertyValue(IsOffscreen),
                };
                VerifyUia(seen, hwnd, pid, name, type, enabled);
                if (!exerciseMsaa && seen.ControlType == type) {
                    if (type == RadioButton) {
                        seen.Method = SelectVerifiedRoute(seen, null, hwnd, pid, name, type, enabled, false, false);
                        return seen;
                    }
                    if (element.GetCurrentPropertyValue(HasInvokePattern) is bool canInvoke && canInvoke) {
                        pattern = element.GetCurrentPattern(InvokePattern);
                        var button = pattern as IInvoke;
                        if (button != null) {
                            seen.Method = SelectVerifiedRoute(seen, null, hwnd, pid, name, type, enabled, true, false);
                            button.Invoke();
                            return seen;
                        }
                        Release(pattern);
                        pattern = null;
                    }
                }

                // The native client may expose an NSIS Button HWND only as a Pane.
                // Use its actual Legacy pattern only if backed by the checked object itself.
                // A standard Oleacc proxy cannot be reverse-bridged by ElementFromIAccessible.
                ILegacyPattern legacy = null;
                string source = null;
                if (!exerciseMsaa && element.GetCurrentPropertyValue(HasLegacyPattern) is bool hasLegacy && hasLegacy) {
                    pattern = element.GetCurrentPattern(LegacyPattern);
                    legacy = pattern as ILegacyPattern;
                    if (legacy != null) {
                        // GetIAccessible returns null for an Oleacc/UIA bridge proxy.
                        accessible = legacy.GetIAccessible();
                        if (accessible != null && legacy.GetCurrentChildId() != ChildIdSelf)
                            throw new InvalidOperationException("UIA LegacyIAccessiblePattern does not identify CHILDID_SELF");
                        source = "IUIAutomationLegacyIAccessiblePattern.GetIAccessible";
                    }
                }
                if (accessible == null) {
                    legacy = null;
                    var iid = typeof(IAccessible).GUID;
                    int result = AccessibleObjectFromWindow((IntPtr)hwnd, ClientObject, ref iid, out accessible);
                    source = "AccessibleObjectFromWindow(OBJID_CLIENT)";
                    if (result != 0 || accessible == null) {
                        Release(accessible);
                        accessible = null;
                        int proxyResult = CreateStdAccessibleObject((IntPtr)hwnd, ClientObject, ref iid, out accessible);
                        source = "CreateStdAccessibleObject(OBJID_CLIENT)";
                        if (proxyResult != 0 || accessible == null)
                            throw new InvalidOperationException("No MSAA object for UIA role " + seen.ControlType +
                                " HWND " + hwnd + ": AccessibleObjectFromWindow=0x" + result.ToString("X8") +
                                " CreateStdAccessibleObject=0x" + proxyResult.ToString("X8"));
                    }
                }
                seen.Msaa = ReadMsaa(accessible, source, type == Button);
                seen.Method = SelectVerifiedRoute(seen, seen.Msaa, hwnd, pid, name, type, enabled, false, legacy != null);
                if (type == Button) {
                    if (legacy != null) legacy.DoDefaultAction();
                    else RequireSuccess(accessible.DoDefaultAction(ChildIdSelf), "MSAA accDoDefaultAction(CHILDID_SELF)");
                }
                return seen;
            } finally {
                Release(accessible);
                Release(pattern);
                Release(element);
                Release(automation);
            }
        }
        public static UiaWitness ReadDisabledRadio(long hwnd, int pid, string name, bool exerciseMsaa) {
            return Visit(hwnd, pid, name, RadioButton, false, exerciseMsaa);
        }
        public static UiaWitness InvokeButton(long hwnd, int pid, string name, bool exerciseMsaa) {
            return Visit(hwnd, pid, name, Button, true, exerciseMsaa);
        }
    }

    public static class Native {
        delegate bool Enumerate(IntPtr hwnd, IntPtr data);
        [DllImport("kernel32.dll", CharSet = CharSet.Unicode, SetLastError = true, EntryPoint = "QueryFullProcessImageNameW")]
        static extern bool QueryFullProcessImageName(IntPtr process, int flags, StringBuilder buffer, ref int length);
        [DllImport("user32.dll")] static extern bool EnumWindows(Enumerate callback, IntPtr data);
        [DllImport("user32.dll")] static extern bool EnumChildWindows(IntPtr parent, Enumerate callback, IntPtr data);
        [DllImport("user32.dll")] static extern uint GetWindowThreadProcessId(IntPtr hwnd, out int processId);
        [DllImport("user32.dll")] static extern IntPtr GetParent(IntPtr hwnd);
        [DllImport("user32.dll")] static extern IntPtr GetWindow(IntPtr hwnd, uint command);
        [DllImport("user32.dll")] static extern bool IsWindowVisible(IntPtr hwnd);
        [DllImport("user32.dll")] static extern bool IsWindowEnabled(IntPtr hwnd);
        [DllImport("user32.dll")] static extern int GetDlgCtrlID(IntPtr hwnd);
        [DllImport("user32.dll", EntryPoint = "GetWindowLongW")] static extern int GetWindowLong(IntPtr hwnd, int index);
        [DllImport("user32.dll", CharSet = CharSet.Unicode)] static extern int GetClassName(IntPtr hwnd, StringBuilder buffer, int count);
        [DllImport("user32.dll", CharSet = CharSet.Unicode)] static extern int GetWindowText(IntPtr hwnd, StringBuilder buffer, int count);
        [DllImport("user32.dll", CharSet = CharSet.Unicode, EntryPoint = "SendMessageTimeoutW")]
        static extern IntPtr SendMessageTimeout(IntPtr hwnd, uint message, UIntPtr wParam, StringBuilder buffer,
            uint flags, uint timeoutMs, out UIntPtr result);

        static Node Read(IntPtr hwnd, int processId, bool top) {
            int owner;
            if (GetWindowThreadProcessId(hwnd, out owner) == 0 || owner != processId || !IsWindowVisible(hwnd))
                return null;
            var cls = new StringBuilder(128);
            if (GetClassName(hwnd, cls, cls.Capacity) == 0) return null;
            string name = cls.ToString();
            if (name != "#32770" && !String.Equals(name, "Static", StringComparison.OrdinalIgnoreCase)
                && !String.Equals(name, "Button", StringComparison.OrdinalIgnoreCase)) return null;

            var text = new StringBuilder(4096);
            if (top) {
                GetWindowText(hwnd, text, text.Capacity);
            } else {
                UIntPtr chars;
                // GetWindowText cannot read another process's child control. The only message sent here is WM_GETTEXT.
                if (SendMessageTimeout(hwnd, 0x000D, (UIntPtr)text.Capacity, text, 0x0003, 120, out chars) == IntPtr.Zero
                    || chars.ToUInt64() >= (ulong)(text.Capacity - 1)) text.Clear();
            }
            return new Node {
                Hwnd = hwnd.ToInt64(), ProcessId = owner, ClassName = name, Text = text.ToString(),
                ParentHwnd = top ? 0 : GetParent(hwnd).ToInt64(),
                OwnerHwnd = top ? GetWindow(hwnd, 4).ToInt64() : 0,
                ControlId = GetDlgCtrlID(hwnd), Style = GetWindowLong(hwnd, -16),
                Visible = true, Enabled = IsWindowEnabled(hwnd),
            };
        }

        public static string ImagePath(IntPtr process) {
            var buffer = new StringBuilder(32768);
            int length = buffer.Capacity;
            if (!QueryFullProcessImageName(process, 0, buffer, ref length))
                throw new InvalidOperationException("Cannot read installer image path: " + Marshal.GetLastWin32Error());
            return buffer.ToString();
        }

        public static Node[] Capture(int processId) {
            var result = new List<Node>();
            var timer = Stopwatch.StartNew();
            bool exhausted = false;
            EnumWindows((hwnd, state) => {
                if (exhausted) return false;
                Node top = Read(hwnd, processId, true);
                if (top == null) return true;
                result.Add(top);
                EnumChildWindows(hwnd, (child, ignored) => {
                    if (result.Count >= 128 || timer.ElapsedMilliseconds >= 1400) {
                        exhausted = true;
                        return false;
                    }
                    Node row = Read(child, processId, false);
                    if (row != null) result.Add(row);
                    return true;
                }, IntPtr.Zero);
                return !exhausted;
            }, IntPtr.Zero);
            if (exhausted) throw new InvalidOperationException("Legacy NSIS window observation exceeded its bounds");
            return result.ToArray();
        }
    }
}
'@
}

function Assert-LegacyNsisProcessIdentity {
    param([Diagnostics.Process]$Process,[string]$Path,[long]$StartTicks)
    if ($Process.HasExited) { throw 'The owned historical installer has already exited' }
    $actualStart = $Process.StartTime.ToUniversalTime().Ticks
    $image = [IO.Path]::GetFullPath([TokenScopeLegacyNsis.Native]::ImagePath($Process.Handle))
    if ($actualStart -ne $StartTicks -or $image -ine $Path) {
        throw "The owned installer no longer matches image/creation time (image=[$image]/[$Path], ticks=$actualStart/$StartTicks)"
    }
}

function Invoke-LegacyNsisUiaAction {
    param([int]$ProcessId,[string]$Path,[long]$StartTicks,[string]$Kind,
        [long]$WizardHwnd,[long]$ButtonHwnd,[switch]$ExerciseMsaa)
    $process = [Diagnostics.Process]::GetProcessById($ProcessId)
    try {
        Assert-LegacyNsisProcessIdentity -Process $process -Path $Path -StartTicks $StartTicks
        $phase = if ($Kind -ceq 'confirm-quit') { 'cancelling' } else { 'observe' }
        $nodes = [TokenScopeLegacyNsis.Native]::Capture($ProcessId)
        $decision = Get-LegacyNsisDecision -Nodes $nodes -ProcessId $ProcessId -Phase $phase -WizardHwnd $WizardHwnd
        if ($null -eq $decision -or $decision.Kind -cne $Kind -or $decision.Button.Hwnd -ne $ButtonHwnd) {
            throw 'The authorized NSIS action changed before UIA invocation'
        }

        $radioUia = if ($Kind -ceq 'wizard-cancel') {
            [TokenScopeLegacyNsis.Accessibility]::ReadDisabledRadio($decision.Radio.Hwnd,$ProcessId,$decision.Radio.Text,$ExerciseMsaa.IsPresent)
        }
        $uia = [TokenScopeLegacyNsis.Accessibility]::InvokeButton($ButtonHwnd,$ProcessId,$decision.Button.Text,$ExerciseMsaa.IsPresent)
        [pscustomobject]@{ kind=$Kind; method=$uia.Method; provider='CUIAutomation'; pid=$ProcessId; hwnd=$ButtonHwnd;
            dialog_hwnd=$decision.DialogHwnd; control_id=$decision.Button.ControlId; text=$decision.Button.Text;
            uia_name=$uia.Name; uia_control_type=$uia.ControlType; uia_hwnd=$uia.Hwnd; uia_pid=$uia.ProcessId;
            uia_enabled=$uia.Enabled; uia_offscreen=$uia.Offscreen; msaa=$uia.Msaa; radio_uia=$radioUia;
            quit_prompt=$(if ($Kind -ceq 'confirm-quit') { $decision.Notice.Text }) }
    } finally { $process.Dispose() }
}

function Start-LegacyNsisUiaAction {
    param($Decision,[int]$ProcessId,[string]$Path,[long]$StartTicks,[switch]$ExerciseMsaa)
    # An accessible action may block while its provider opens a modal dialog. Keep the
    # observer able to read and bind that owned dialog while the invoke runs.
    $pipeline = [PowerShell]::Create()
    try {
        $null = $pipeline.AddScript(@'
param($Helper,$ActionPid,$Image,$Created,$Kind,$Wizard,$Button,$DirectMsaa)
$ErrorActionPreference = 'Stop'
. $Helper
Invoke-LegacyNsisUiaAction -ProcessId $ActionPid -Path $Image -StartTicks $Created -Kind $Kind -WizardHwnd $Wizard -ButtonHwnd $Button -ExerciseMsaa:$DirectMsaa
'@).AddArgument((Join-Path $PSScriptRoot 'legacy_installer_uia.ps1')).AddArgument($ProcessId).AddArgument($Path).
            AddArgument($StartTicks).AddArgument($Decision.Kind).AddArgument([long]$Decision.WizardHwnd).AddArgument([long]$Decision.Button.Hwnd).
            AddArgument($ExerciseMsaa.IsPresent)
        $completion = $pipeline.BeginInvoke()
        [pscustomobject]@{ Pipeline=$pipeline; Completion=$completion; Kind=$Decision.Kind }
    } catch {
        $pipeline.Dispose()
        throw
    }
}

function Receive-LegacyNsisUiaAction {
    param($Operation)
    if (-not $Operation.Completion.AsyncWaitHandle.WaitOne(7000)) {
        throw "Timed out waiting for NSIS $($Operation.Kind) UI Automation result"
    }
    try { $result = @($Operation.Pipeline.EndInvoke($Operation.Completion)) }
    catch {
        $errorDetail = ($Operation.Pipeline.Streams.Error | ForEach-Object { $_.Exception.Message }) -join ', '
        throw "NSIS $($Operation.Kind) UI Automation failed: $($_.Exception.Message) $errorDetail"
    }
    if ($Operation.Pipeline.HadErrors -or $result.Count -ne 1 -or $result[0].kind -cne $Operation.Kind) {
        throw "Missing actual UIA receipt for NSIS $($Operation.Kind)"
    }
    return $result[0]
}

function Invoke-LegacyNsisWizardProcess {
    param([Diagnostics.Process]$Process,[string]$Path,[switch]$ExerciseMsaa)
    # The inert NSIS regression can exercise Oleacc even when local UIA has InvokePattern.
    # The hosted historical-asset entry point does not set or expose this switch.
    $operations = [Collections.Generic.List[object]]::new()
    $actions = [Collections.Generic.List[object]]::new()
    $reinstall = $cancelOperation = $cancelReceipt = $null
    $processId = $Process.Id
    $wizard = 0
    $phase = 'observe'
    $welcomeAdvanced = $confirmedQuit = $false
    $lastNodes = @()
    try {
        $startTicks = $Process.StartTime.ToUniversalTime().Ticks
        $timer = [Diagnostics.Stopwatch]::StartNew()
        while ($timer.Elapsed.TotalSeconds -lt 35) {
            if ($Process.HasExited) {
                if ($null -eq $reinstall -or $null -eq $cancelOperation) {
                    throw "Historical installer exited before the PageReinstall observation and Cancel (exit $($Process.ExitCode))"
                }
                # Cancel can return from its modal loop after the confirmation.
                # Retain the invocation order, not the worker completion order.
                if ($null -eq $cancelReceipt) {
                    $cancelReceipt = Receive-LegacyNsisUiaAction -Operation $cancelOperation
                }
                # NSIS distinguishes IDCANCEL (1) from success (0) and section abort (2).
                # A process exit after a successful UIA call is not proof of user cancellation.
                if ($Process.ExitCode -ne 1) { throw "Unexpected NSIS cancel exit code $($Process.ExitCode), expected 1" }
                $orderedActions = @($actions | Where-Object kind -CEQ 'welcome-next') + @($cancelReceipt) +
                    @($actions | Where-Object kind -CEQ 'confirm-quit')
                return [ordered]@{
                    pass=$true; pid=$processId; wizard_hwnd=$wizard; page_reinstall_hwnd=$reinstall.PageHwnd;
                    newer_notice=$reinstall.Notice.Text; newer_notice_hwnd=$reinstall.Notice.Hwnd;
                    no_uninstall_radio=[ordered]@{
                        hwnd=$reinstall.Radio.Hwnd; control_id=$reinstall.Radio.ControlId; parent_hwnd=$reinstall.Radio.ParentHwnd;
                        class=$reinstall.Radio.ClassName; text=$reinstall.Radio.Text;
                        enabled=$reinstall.Radio.Enabled; win32_style=('0x{0:X8}' -f [int]$reinstall.Radio.Style);
                        ws_disabled=(($reinstall.Radio.Style -band 0x08000000) -ne 0)
                        uia_enabled=$cancelReceipt.radio_uia.Enabled; uia_control_type=$cancelReceipt.radio_uia.ControlType;
                        uia_name=$cancelReceipt.radio_uia.Name; uia_offscreen=$cancelReceipt.radio_uia.Offscreen;
                        uia_hwnd=$cancelReceipt.radio_uia.Hwnd; uia_pid=$cancelReceipt.radio_uia.ProcessId;
                        accessibility_method=$cancelReceipt.radio_uia.Method; msaa=$cancelReceipt.radio_uia.Msaa
                    };
                    actions=$orderedActions; exit_confirmed=$true; exit_code=$Process.ExitCode
                }
            }
            try { Assert-LegacyNsisProcessIdentity -Process $Process -Path $Path -StartTicks $startTicks }
            catch { if ($Process.HasExited) { continue }; throw }
            $nodes = [TokenScopeLegacyNsis.Native]::Capture($processId)
            if ($nodes.Count -gt 0) { $lastNodes = $nodes }
            if ($null -ne $cancelOperation -and $null -eq $cancelReceipt -and $cancelOperation.Completion.IsCompleted) {
                $cancelReceipt = Receive-LegacyNsisUiaAction -Operation $cancelOperation
            }
            $action = Get-LegacyNsisDecision -Nodes $nodes -ProcessId $processId -Phase $phase -WizardHwnd $wizard -WelcomeAdvanced:$welcomeAdvanced -AwaitPageControls
            if ($null -eq $action -or ($confirmedQuit -and $action.Kind -ceq 'confirm-quit')) {
                Start-Sleep -Milliseconds 120
                continue
            }
            if ($action.Kind -ceq 'confirm-quit' -and
                ($null -eq $cancelOperation -or ($cancelOperation.Completion.IsCompleted -and $cancelOperation.Pipeline.HadErrors))) {
                throw 'NSIS Cancel UIA action failed before the quit confirmation'
            }
            $wizard = $action.WizardHwnd
            $operation = Start-LegacyNsisUiaAction -Decision $action -ProcessId $processId -Path $Path -StartTicks $startTicks -ExerciseMsaa:$ExerciseMsaa
            $operations.Add($operation)
            switch ($action.Kind) {
                'welcome-next' {
                    $actions.Add((Receive-LegacyNsisUiaAction -Operation $operation))
                    $welcomeAdvanced = $true
                }
                'wizard-cancel' {
                    $reinstall = $action
                    $cancelOperation = $operation
                    $phase = 'cancelling'
                }
                'confirm-quit' {
                    $actions.Add((Receive-LegacyNsisUiaAction -Operation $operation))
                    $confirmedQuit = $true
                }
            }
        }
        $last = @($lastNodes | Where-Object Text | Select-Object -First 12 |
            ForEach-Object { "$($_.ClassName)/$($_.ControlId):$($_.Text.Substring(0,[Math]::Min(115,$_.Text.Length)))" })
        throw "Timed out in historical NSIS phase $phase; observed owned controls: $($last -join ' | ')"
    } catch {
        $_.Exception.Data['legacy_interactive_observation'] = [ordered]@{
            pass=$false; pid=$processId; wizard_hwnd=$wizard; phase=$phase;
            observed_controls=@($lastNodes | Select-Object -First 24);
            newer_notice=$reinstall.Notice.Text; no_uninstall_radio=$reinstall.Radio; cancel_action=$cancelReceipt;
            exit_code=$(if ($Process.HasExited) { $Process.ExitCode });
            actions=@($actions.ToArray()); error=$_.Exception.Message
        }
        throw
    } finally {
        # This is the exact process returned by our own Start-Process.
        # Never target by process name and never kill a process tree.
        try {
            if (-not $Process.HasExited) {
                try { $Process.Kill() }
                catch [InvalidOperationException] { if (-not $Process.HasExited) { throw } }
                if (-not $Process.WaitForExit(5000)) { throw 'Owned historical installer did not stop' }
            }
        } finally {
            foreach ($operation in $operations) { $operation.Pipeline.Dispose() }
        }
    }
}
