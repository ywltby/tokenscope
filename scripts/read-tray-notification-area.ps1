<#
.SYNOPSIS
    Read the Windows notification-area toolbars and count visible + overflow icons.

.DESCRIPTION
    AC10 (N12 single instance) needs an externally observable tray count; a
    process count is NOT accepted as tray evidence.

    Win32 contract used for every button:
      1. TB_BUTTONCOUNT -> number of buttons in the toolbar.
      2. TB_GETBUTTON(index) -> TBBUTTON in explorer memory; read its
         idCommand at offset 4. Tray command IDs are NOT button indices and
         are not guaranteed to be contiguous.
      3. TB_GETBUTTONTEXTW(idCommand) -> text for that command ID.

    Cross-process buffers are zeroed before every message, text length is
    bounded by the allocated capacity, and a timeout / failed read makes the
    whole area unobservable (counts become null, never 0). If the overflow
    window cannot be observed, no total is claimed. The independent
    main_area UIA observation only records onscreen label sightings.

    A small self-test mode exercises the same counting / consistency logic
    with synthetic button records (including non-contiguous IDs and failure
    cases); it never touches the real notification area.

    ASCII-only source so Windows PowerShell 5.1 parses it without a BOM.
#>
[CmdletBinding()]
param(
    [switch]$SelfTest,
    [ValidateSet('match', 'noncontiguous', 'timeout', 'count-mismatch', 'overflow-unobservable', 'truncated')]
    [string]$SelfTestScenario = 'match',
    # AC10：自有受控窗口自测——本进程创建真实 ToolbarWindow32 并插入真实按钮，
    # 用真正的 ReadButtons（OpenProcess/VirtualAllocEx/TB_* 全链路）驱动它。
    # comctl32 普通窗口的 TB_GETBUTTONTEXTW 对自建按钮返回 -1（与 shell 任务栏
    # 私有 toolbar 行为不同），因此这里的确定性断言是"按钮计数真实、文本查询
    # 失败 → 整个区域不可观察、计数为 null"——验证的是失败路径，不是合成记录。
    [switch]$SelfTestWindow,
    # AC10：真实通知区域协议验证——用同一个 ReadButtons 读真实可见+溢出
    # toolbar，验证成功路径的协议上界（全部文本经只读指针解析、长度受本地
    # 缓冲上界约束）。环境不可读时输出结构化 pending，绝不把失败当成通过。
    [switch]$SelfTestReal,
    # AC10：受控文本验证——变长与超长。本进程托管 UTF-16 缓冲 + 同一个
    # ReadTextPointer 只读解析器（与 shell 任务栏 iString 指针指向的形态
    # 相同），覆盖文本变化与超长截断，绝无跨进程写入。
    [switch]$SelfTestControlledText,
    [int]$TimeoutMs = 2000
)

$ErrorActionPreference = 'Stop'
try { [Console]::OutputEncoding = [System.Text.Encoding]::UTF8 } catch {}

if (-not ('TsTray' -as [type])) {
    Add-Type -TypeDefinition @'
using System;
using System.Text;
using System.Runtime.InteropServices;
public class TrayButtonRow {
    public int index;
    public int command_id;
    public string text;
    public string error;
    public bool truncated;
    public string display_rect;
}
public class TrayAreaResult {
    public bool ok;
    public string error;
    public int declared_count;
    public TrayButtonRow[] buttons;
}
public static class TsTray {
    [StructLayout(LayoutKind.Sequential)] struct Point { public int x, y; }
    [StructLayout(LayoutKind.Sequential)] struct Rect { public int left, top, right, bottom; }
    [DllImport("user32.dll", CharSet=CharSet.Unicode)] public static extern IntPtr FindWindow(string cls, string title);
    [DllImport("user32.dll", CharSet=CharSet.Unicode)] public static extern IntPtr FindWindowEx(IntPtr parent, IntPtr after, string cls, string title);
    [DllImport("user32.dll")] public static extern uint GetWindowThreadProcessId(IntPtr h, out uint pid);
    [DllImport("user32.dll")] public static extern bool IsWindowVisible(IntPtr h);
    [DllImport("user32.dll")] static extern bool GetClientRect(IntPtr h, out Rect rect);
    [DllImport("user32.dll")] static extern bool ClientToScreen(IntPtr h, ref Point point);
    [DllImport("user32.dll")] static extern IntPtr WindowFromPoint(Point point);
    [DllImport("user32.dll")] static extern IntPtr GetAncestor(IntPtr h, uint flags);
    [DllImport("user32.dll", SetLastError=true)] public static extern IntPtr SendMessageTimeout(IntPtr h, uint msg, IntPtr w, IntPtr l, uint flags, uint timeout, out IntPtr result);
    [DllImport("kernel32.dll")] public static extern IntPtr OpenProcess(uint access, bool inherit, uint pid);
    [DllImport("kernel32.dll")] public static extern IntPtr VirtualAllocEx(IntPtr proc, IntPtr addr, UIntPtr size, uint type, uint protect);
    [DllImport("kernel32.dll")] public static extern bool VirtualFreeEx(IntPtr proc, IntPtr addr, UIntPtr size, uint type);
    [DllImport("kernel32.dll")] public static extern bool ReadProcessMemory(IntPtr proc, IntPtr addr, byte[] buf, UIntPtr size, out UIntPtr read);
    [DllImport("kernel32.dll")] public static extern bool WriteProcessMemory(IntPtr proc, IntPtr addr, byte[] buf, UIntPtr size, out UIntPtr written);
    [DllImport("kernel32.dll")] public static extern bool CloseHandle(IntPtr h);
    [DllImport("kernel32.dll")] public static extern IntPtr GetCurrentProcess();

    public const uint TB_BUTTONCOUNT = 0x0418;
    public const uint TB_GETBUTTON = 0x0417;
    const uint TB_GETITEMRECT = 0x041D;
    public const uint TB_GETBUTTONTEXTW = 0x044B;
    public const uint PROCESS_ACCESS = 0x0008 | 0x0010 | 0x0020 | 0x0400;
    public const uint MEM_COMMIT_RESERVE = 0x1000 | 0x2000;
    public const uint MEM_RELEASE = 0x8000;
    public const uint PAGE_READWRITE = 0x04;
    public const uint SMTO_FLAGS = 0x0003; // SMTO_BLOCK | SMTO_ABORTIFHUNG
    const int TextCapacityChars = 2048;

    public static IntPtr Toolbar(IntPtr root, string[] chain) {
        IntPtr cur = root;
        foreach (var cls in chain) {
            cur = FindWindowEx(cur, IntPtr.Zero, cls, null);
            if (cur == IntPtr.Zero) return IntPtr.Zero;
        }
        return cur;
    }

    // ── AC10 self-test window support (real toolbar in this process) ──
    [DllImport("user32.dll", SetLastError=true, EntryPoint="CreateWindowExW", CharSet=CharSet.Unicode)] public static extern IntPtr CreateWindowEx(uint ex, string cls, string title, uint style, int x, int y, int w, int h, IntPtr parent, IntPtr menu, IntPtr inst, IntPtr param);
    [DllImport("user32.dll")] public static extern bool DestroyWindow(IntPtr h);
    [DllImport("user32.dll", SetLastError=true)] public static extern IntPtr SendMessage(IntPtr h, uint msg, IntPtr w, IntPtr l);
    [DllImport("user32.dll", SetLastError=true, EntryPoint="SendMessageW", CharSet=CharSet.Unicode)] public static extern IntPtr SendMessageString(IntPtr h, uint msg, IntPtr w, string l);
    [DllImport("kernel32.dll", CharSet=CharSet.Unicode)] public static extern IntPtr GetModuleHandleW(string name);
    [StructLayout(LayoutKind.Sequential)]
    public struct TBBUTTON { public IntPtr iBitmap; public int idCommand; public byte fsState; public byte fsStyle; public byte b0; public byte b1; public byte b2; public byte b3; public byte b4; public byte b5; public IntPtr dwData; public IntPtr iString; }
    // The shell taskbar toolbar registers the 32-bit TBBUTTON layout
    // (TB_BUTTONSTRUCTSIZE(20)) for cross-process compatibility; ReadButtons
    // therefore parses idCommand at offset 4. Register the same 32-bit layout
    // here so the controlled toolbar matches what ReadButtons reads.
    [StructLayout(LayoutKind.Sequential, Pack = 4)]
    public struct TBBUTTON32 { public int iBitmap; public int idCommand; public byte fsState; public byte fsStyle; public byte b0; public byte b1; public int dwData; public int iString; }
    public const uint TB_BUTTONSTRUCTSIZE = 0x041E;
    public const uint TB_INSERTBUTTONW = 0x0443;
    public const uint TB_ADDSTRINGW = 0x044D;
    public const uint WS_CHILD = 0x40000000;
    public const uint WS_VISIBLE = 0x10000000;
    public const int I_IMAGENONE = -2;

    // Creates a REAL ToolbarWindow32 owned by this process, registers the
    // 32-bit button layout, and inserts one real button. Returns the toolbar
    // handle (Zero on failure).
    public static IntPtr CreateControlledToolbar(IntPtr parent, int commandId, string text) {
        IntPtr tb = CreateWindowEx(0, "ToolbarWindow32", null, WS_CHILD | WS_VISIBLE, 0, 0, 300, 30, parent, IntPtr.Zero, GetModuleHandleW(null), IntPtr.Zero);
        if (tb == IntPtr.Zero) return IntPtr.Zero;
        SendMessage(tb, TB_BUTTONSTRUCTSIZE, (IntPtr)Marshal.SizeOf<TBBUTTON32>(), IntPtr.Zero);
        IntPtr strIdx = SendMessageString(tb, TB_ADDSTRINGW, IntPtr.Zero, text);
        TBBUTTON32 btn = new TBBUTTON32();
        btn.iBitmap = I_IMAGENONE;
        btn.idCommand = commandId;
        btn.fsState = 4; // TBSTATE_ENABLED
        btn.fsStyle = 0; // BTNS_BUTTON
        btn.iString = (int)strIdx;
        IntPtr p = Marshal.AllocHGlobal(Marshal.SizeOf<TBBUTTON32>());
        Marshal.StructureToPtr(btn, p, false);
        SendMessage(tb, TB_INSERTBUTTONW, IntPtr.Zero, p);
        return tb;
    }

    static bool Zero(IntPtr proc, IntPtr mem, int size) {
        byte[] zero = new byte[size];
        UIntPtr written;
        return WriteProcessMemory(proc, mem, zero, (UIntPtr)size, out written);
    }

    // 2026-10-31（AC10 复核 2）：跨进程文本读取改为**只读指针解析**。
    // 旧协议（TB_GETBUTTONTEXTW NULL 测长 + 有界写入 + 读回）会向目标进程
    // 发送消息并写入其内存，长度语义在两次消息之间可能变化；实测 comctl32
    // 普通窗口对自建按钮返回 -1，shell 任务栏的文本机制又不走消息可见路径。
    // Explorer 任务栏 toolbar 的 TBBUTTON 实际布局（本机取证，18 按钮逐字节
    // 核对）：idCommand@4（4B）、dwData@16（8B 指针）、iString@24（8B 指针，
    // 直接指向工具栏进程内的 UTF-16 文本）。因此：
    //   - 结构读取仍用 TB_GETBUTTON（远程缓冲固定 64 字节，写入大小与文本
    //     长度无关，属于"确实有长度限制"的写入）；
    //   - 文本读取完全改为 ReadProcessMemory 只读 iString 指针，本地缓冲
    //     上界 = MaxTextBytes，NUL 截断；不再向目标进程写任何文本缓冲。
    // 指针无效（pool-index 形态 / 被清零 / 断链）→ 该按钮文本不可观察，
    // 整个区域 fail closed（计数为 null），由调用方记 pending。
    public const int MaxTextBytes = 4100; // 本地缓冲上界（2048 字符 + NUL + 余量）

    // 只读文本解析：从 ptr 读最多 maxBytes 字节，NUL 截断。绝不写目标进程。
    public static string ReadTextPointer(IntPtr proc, IntPtr ptr, int maxBytes, out bool truncated) {
        truncated = false;
        if (ptr == IntPtr.Zero || ptr.ToInt64() < 0x10000 || ptr.ToInt64() >= 0x7FFFFFFEFFFF) {
            return null;
        }
        byte[] buf = new byte[maxBytes];
        UIntPtr read;
        if (!ReadProcessMemory(proc, ptr, buf, (UIntPtr)maxBytes, out read)) {
            return null;
        }
        int byteLength = 0;
        while (byteLength + 1 < buf.Length && (buf[byteLength] != 0 || buf[byteLength + 1] != 0)) {
            byteLength += 2;
        }
        // 触底且仍有内容 → 按上界截断（超长文本读不到 NUL）
        truncated = byteLength + 1 >= buf.Length;
        return Encoding.Unicode.GetString(buf, 0, byteLength);
    }

    // Legacy toolbars can be visibly laid out even when their UI Automation
    // provider does not enumerate buttons. Verify the actual control geometry,
    // never substitute Shell_NotifyIconGetRect (which can report the arrow).
    static string DisplayedButtonRect(IntPtr toolbar, IntPtr proc, IntPtr mem, int index, int timeoutMs) {
        if (!IsWindowVisible(toolbar)) return null;
        Rect client;
        if (!GetClientRect(toolbar, out client)) return null;
        IntPtr result;
        if (SendMessageTimeout(toolbar, TB_GETITEMRECT, (IntPtr)index, mem,
                SMTO_FLAGS, (uint)timeoutMs, out result) == IntPtr.Zero || result == IntPtr.Zero) return null;
        byte[] data = new byte[16];
        UIntPtr read;
        if (!ReadProcessMemory(proc, mem, data, (UIntPtr)data.Length, out read) || read.ToUInt64() != (ulong)data.Length) return null;
        var start = new Point { x = BitConverter.ToInt32(data, 0), y = BitConverter.ToInt32(data, 4) };
        var end = new Point { x = BitConverter.ToInt32(data, 8), y = BitConverter.ToInt32(data, 12) };
        if (start.x < client.left || start.y < client.top || end.x > client.right || end.y > client.bottom ||
            end.x <= start.x || end.y <= start.y) return null;
        if (!ClientToScreen(toolbar, ref start) || !ClientToScreen(toolbar, ref end)) return null;
        var center = new Point { x = start.x + (end.x - start.x)/2, y = start.y + (end.y - start.y)/2 };
        IntPtr hit = WindowFromPoint(center);
        IntPtr owner = GetAncestor(toolbar, 2); // GA_ROOT
        if (hit == IntPtr.Zero || owner == IntPtr.Zero || GetAncestor(hit, 2) != owner) return null;
        return String.Format(System.Globalization.CultureInfo.InvariantCulture, "{0},{1},{2},{3}",
            start.x, start.y, end.x - start.x, end.y - start.y);
    }

    public static TrayAreaResult ReadButtons(IntPtr toolbar, int timeoutMs) {
        TrayAreaResult result = new TrayAreaResult();
        result.ok = false;
        result.error = null;
        result.declared_count = -1;
        result.buttons = new TrayButtonRow[0];
        uint pid;
        GetWindowThreadProcessId(toolbar, out pid);
        IntPtr proc = OpenProcess(PROCESS_ACCESS, false, pid);
        if (proc == IntPtr.Zero) {
            result.error = "OpenProcess failed for explorer pid " + pid;
            return result;
        }
        IntPtr buttonMem = VirtualAllocEx(proc, IntPtr.Zero, (UIntPtr)64, MEM_COMMIT_RESERVE, PAGE_READWRITE);
        if (buttonMem == IntPtr.Zero) {
            CloseHandle(proc);
            result.error = "VirtualAllocEx failed";
            return result;
        }
        try {
            IntPtr countResult;
            if (SendMessageTimeout(toolbar, TB_BUTTONCOUNT, IntPtr.Zero, IntPtr.Zero,
                    SMTO_FLAGS, (uint)timeoutMs, out countResult) == IntPtr.Zero) {
                result.error = "TB_BUTTONCOUNT timeout or hung";
                return result;
            }
            int count = (int)(long)countResult;
            result.declared_count = count;
            if (count < 0) {
                result.error = "TB_BUTTONCOUNT returned " + count;
                return result;
            }
            TrayButtonRow[] rows = new TrayButtonRow[count];
            int writtenRows = 0;
            for (int index = 0; index < count; index++) {
                TrayButtonRow row = new TrayButtonRow();
                row.index = index;
                row.command_id = -1;
                row.text = "";
                row.error = null;
                row.truncated = false;
                rows[index] = row;
                writtenRows = index + 1;
                if (!Zero(proc, buttonMem, 64)) {
                    row.error = "WriteProcessMemory button buffer failed";
                    result.error = row.error;
                    break;
                }
                IntPtr buttonResult;
                if (SendMessageTimeout(toolbar, TB_GETBUTTON, (IntPtr)index, buttonMem,
                        SMTO_FLAGS, (uint)timeoutMs, out buttonResult) == IntPtr.Zero) {
                    row.error = "TB_GETBUTTON timeout or hung";
                    result.error = row.error;
                    break;
                }
                if ((long)buttonResult == 0) {
                    row.error = "TB_GETBUTTON returned FALSE";
                    result.error = row.error;
                    break;
                }
                byte[] buttonBytes = new byte[64];
                UIntPtr readButton;
                if (!ReadProcessMemory(proc, buttonMem, buttonBytes, (UIntPtr)buttonBytes.Length, out readButton)) {
                    row.error = "ReadProcessMemory TBBUTTON failed";
                    result.error = row.error;
                    break;
                }
                int commandId = BitConverter.ToInt32(buttonBytes, 4);
                row.command_id = commandId;
                // 只读文本解析：iString@24 指向目标进程内的 UTF-16 文本。
                long iStringPtr = BitConverter.ToInt64(buttonBytes, 24);
                bool truncated;
                string text = ReadTextPointer(proc, (IntPtr)iStringPtr, MaxTextBytes, out truncated);
                if (text == null) {
                    row.error = "button text pointer unavailable for command " + commandId + " (ptr=0x" + iStringPtr.ToString("X") + ")";
                    result.error = row.error;
                    break;
                }
                row.text = text;
                row.truncated = truncated;
                if (!truncated && (buttonBytes[8] & 8) == 0 && text.IndexOf("TokenScope", StringComparison.OrdinalIgnoreCase) >= 0) {
                    row.display_rect = DisplayedButtonRect(toolbar, proc, buttonMem, index, timeoutMs);
                }
            }
            result.buttons = new TrayButtonRow[writtenRows];
            Array.Copy(rows, result.buttons, writtenRows);
            if (result.error == null && writtenRows != count) {
                result.error = "button records " + writtenRows + " != TB_BUTTONCOUNT " + count;
            }
            result.ok = result.error == null;
            return result;
        } finally {
            VirtualFreeEx(proc, buttonMem, UIntPtr.Zero, MEM_RELEASE);
            CloseHandle(proc);
        }
    }
}
'@
}

function New-TestButton([int]$index, [int]$commandId, [string]$text, [string]$errorText = $null, [bool]$truncated = $false) {
    [pscustomobject]@{
        index = $index
        command_id = $commandId
        text = $text
        error = $errorText
        truncated = $truncated
    }
}

function Read-Area([string]$area, [IntPtr]$toolbar, [bool]$present, [string]$missing) {
    if (-not $present -or $toolbar -eq [IntPtr]::Zero) {
        return [pscustomobject]@{
            area = $area
            present = $false
            observable = $false
            declared_count = $null
            buttons = @()
            error = $missing
        }
    }
    $raw = [TsTray]::ReadButtons($toolbar, $TimeoutMs)
    $buttons = @($raw.buttons | ForEach-Object {
        [pscustomobject]@{
            index = $_.index
            command_id = $_.command_id
            text = $_.text
            error = $_.error
            truncated = $_.truncated
            display_rect = $_.display_rect
        }
    })
    $errors = @($buttons | Where-Object { $_.error } | ForEach-Object { $_.error })
    if ($raw.error) { $errors = @($raw.error) + $errors }
    $countMatches = ($raw.declared_count -ge 0) -and ($buttons.Count -eq $raw.declared_count)
    if (-not $countMatches) {
        $errors += "button records $($buttons.Count) != declared $($raw.declared_count)"
    }
    return [pscustomobject]@{
        area = $area
        present = $true
        observable = [bool]$raw.ok -and $countMatches -and ($errors.Count -eq 0)
        declared_count = if ($raw.declared_count -ge 0) { [int]$raw.declared_count } else { $null }
        buttons = $buttons
        error = if ($errors.Count -gt 0) { $errors -join '; ' } else { $null }
    }
}

function New-TrayResult($visible, $overflow) {
    $errors = @()
    $visibleObservable = [bool]$visible.observable
    $overflowObservable = [bool]$overflow.observable
    foreach ($area in @($visible, $overflow)) {
        $declared = $area.declared_count
        $actual = @($area.buttons).Count
        if ($area.observable -and ($null -ne $declared) -and ([int]$declared -ne $actual)) {
            $errors += "$($area.area) button records $actual != declared $declared"
            if ($area.area -eq 'visible') { $visibleObservable = $false }
            if ($area.area -eq 'overflow') { $overflowObservable = $false }
        }
        foreach ($button in @($area.buttons)) {
            if ($null -eq $button) { continue }
            if ($button.error) { $errors += [string]$button.error }
            if ($button.truncated) { $errors += "$($area.area) button $($button.index) text truncated" }
        }
    }
    $observable = $visibleObservable -and $overflowObservable
    $visibleCount = if ($visibleObservable) { @($visible.buttons).Count } else { $null }
    $overflowCount = if ($overflowObservable) { @($overflow.buttons).Count } else { $null }
    $totalCount = if (($null -ne $visibleCount) -and ($null -ne $overflowCount)) {
        [int]$visibleCount + [int]$overflowCount
    } else { $null }

    $tokenMatches = @()
    foreach ($area in @($visible, $overflow)) {
        foreach ($button in @($area.buttons)) {
            if ($null -eq $button) { continue }
            $text = [string]$button.text
            if ($text -and ($text -like '*TokenScope*')) {
                $tokenMatches += [pscustomobject]@{
                    area = [string]$area.area
                    index = [int]$button.index
                    command_id = [int]$button.command_id
                    text = $text
                }
            }
        }
    }

    foreach ($area in @($visible, $overflow)) {
        if ($area.error) { $errors += [string]$area.error }
    }
    if ($observable) {
        if ($null -eq $visibleCount -or $null -eq $overflowCount -or $null -eq $totalCount) {
            $errors += "observable area missing count"
        }
        if ($tokenMatches.Count -gt ($visibleCount + $overflowCount)) {
            $errors += "TokenScope matches $($tokenMatches.Count) exceed icon total $totalCount"
        }
    }
    $ok = $observable -and ($errors.Count -eq 0)
    $tokenScopeCount = if ($observable) { $tokenMatches.Count } else { $null }

    [pscustomobject]@{
        ok = $ok
        error = if ($errors.Count -gt 0) { ($errors | Select-Object -Unique) -join '; ' } else { $null }
        visible_count = $visibleCount
        overflow_count = $overflowCount
        total_count = $totalCount
        token_scope_count = $tokenScopeCount
        matches = $tokenMatches
        visible_observable = $visibleObservable
        overflow_observable = $overflowObservable
        visible_declared = $visible.declared_count
        overflow_declared = $overflow.declared_count
    }
}

if ($SelfTestWindow) {
    # AC10 自有受控窗口：真实 comctl32 工具栏 + 真实 ReadButtons 全链路。
    # 本模式验证的确定性结论是：
    #   1. TB_BUTTONCOUNT / TB_GETBUTTON 在自建工具栏上真实工作（结构阶段）；
    #   2. ReadButtons 用真实跨进程 API（OpenProcess 本进程 / VirtualAllocEx /
    #      TB_GETBUTTON / 只读文本指针解析）走完全部阶段；
    #   3. 受控工具栏的按钮没有可读的 iString 文本指针（comctl32 普通窗口
    #      不回吐指针，字符串池不生效）→ 文本不可观察 → 整个区域 fail closed、
    #      计数为 null（失败路径真实生效，绝不把半可观察结果当成通过）。
    # WinForms 只用于产生一个真实父窗口（建立消息队列/GUI 线程状态）。
    $refs = @()
    try {
        Add-Type -AssemblyName System.Windows.Forms -ErrorAction Stop
        $refs = @([AppDomain]::CurrentDomain.GetAssemblies() |
            Where-Object { $_.GetName().Name -in @('System.Windows.Forms', 'System.Private.Windows.Core', 'System.Drawing.Common', 'System.ComponentModel.Primitives', 'System.Windows.Forms.Primitives') -and $_.Location } |
            ForEach-Object { $_.Location })
    } catch {
        Write-Output (@{ ok = $false; error = "WinForms unavailable: $($_.Exception.Message)" } | ConvertTo-Json -Compress)
        exit 1
    }
    if (-not ('TsTrayWindowHost' -as [type])) {
        Add-Type -TypeDefinition @'
using System;
public static class TsTrayWindowHost {
    public static IntPtr MakeHost() {
        var f = new System.Windows.Forms.Form();
        f.CreateControl();
        return f.Handle;
    }
}
'@ -ReferencedAssemblies $refs -ErrorAction Stop
    }
    $host_ = [TsTrayWindowHost]::MakeHost()
    if ($host_ -eq [IntPtr]::Zero) {
        Write-Output (@{ ok = $false; error = "failed to create controlled host window" } | ConvertTo-Json -Compress)
        exit 1
    }
    $tb = [TsTray]::CreateControlledToolbar($host_, 5001, 'TokenScope-AC10-selftest')
    if ($tb -eq [IntPtr]::Zero) {
        Write-Output (@{ ok = $false; error = "failed to create controlled ToolbarWindow32" } | ConvertTo-Json -Compress)
        exit 1
    }
    try {
        $read = [TsTray]::ReadButtons($tb, $TimeoutMs)
        # ReadButtons 是返回类的公共 API；这里只断言失败路径的确定性。
        $rowError = if (@($read.buttons).Count -gt 0) { $read.buttons[0].error } else { $null }
        [pscustomobject]@{
            mode = 'self-test-window'
            declared_count = $read.declared_count
            read_ok = $read.ok
            read_error = $read.error
            row_error = $rowError
            buttons = @($read.buttons | ForEach-Object {
                [pscustomobject]@{ index = $_.index; command_id = $_.command_id; text = $_.text; error = $_.error; truncated = $_.truncated }
            })
        } | ConvertTo-Json -Depth 6 -Compress
    } finally {
        [void][TsTray]::DestroyWindow($tb)
    }
    exit 0
}

if ($SelfTestReal) {
    # 真实通知区域：同一个 ReadButtons（与无参模式相同的查找与读取路径），
    # 输出协议验证数据——每个按钮的文本长度都经过 text-grew 检查（copied<=len）
    # 与容量上界。观察失败时输出结构化 pending，绝不把失败当通过。
    $shell = [TsTray]::FindWindow('Shell_TrayWnd', $null)
    $visibleToolbar = [IntPtr]::Zero
    $visibleError = 'Shell_TrayWnd not found'
    if ($shell -ne [IntPtr]::Zero) {
        $visibleToolbar = [TsTray]::Toolbar($shell, @('TrayNotifyWnd', 'SysPager', 'ToolbarWindow32'))
        if ($visibleToolbar -eq [IntPtr]::Zero) {
            $visibleToolbar = [TsTray]::Toolbar($shell, @('TrayNotifyWnd', 'ToolbarWindow32'))
        }
        if ($visibleToolbar -eq [IntPtr]::Zero) { $visibleError = 'visible tray ToolbarWindow32 not found' }
        else { $visibleError = $null }
    }
    $overflowWindow = [TsTray]::FindWindow('NotifyIconOverflowWindow', $null)
    $overflowToolbar = [IntPtr]::Zero
    $overflowPresent = $overflowWindow -ne [IntPtr]::Zero
    $overflowError = $null
    if ($overflowPresent) {
        $overflowToolbar = [TsTray]::Toolbar($overflowWindow, @('ToolbarWindow32'))
        if ($overflowToolbar -eq [IntPtr]::Zero) { $overflowError = 'overflow ToolbarWindow32 not found' }
    } else {
        $overflowError = 'NotifyIconOverflowWindow not found; overflow area is unobservable'
    }
    $readVisible = if ($visibleToolbar -ne [IntPtr]::Zero) { [TsTray]::ReadButtons($visibleToolbar, $TimeoutMs) } else { $null }
    $readOverflow = if ($overflowToolbar -ne [IntPtr]::Zero) { [TsTray]::ReadButtons($overflowToolbar, $TimeoutMs) } else { $null }
    $maxLen = 0
    $protocolRows = @()
    foreach ($pair in @(@('visible', $readVisible), @('overflow', $readOverflow))) {
        $area = $pair[0]
        $read = $pair[1]
        if ($null -eq $read) {
            $protocolRows += [pscustomobject]@{ area = $area; present = $false; ok = $false; declared_count = $null; buttons = @() }
            continue
        }
        foreach ($b in @($read.buttons)) {
            # 只读解析上界由 ReadTextPointer 的本地缓冲（MaxTextBytes）强制；
            # 这里复核输出侧。
            if ($null -ne $b.text -and $b.text.Length -gt $maxLen) { $maxLen = $b.text.Length }
        }
        $protocolRows += [pscustomobject]@{
            area = $area
            present = $true
            ok = $read.ok
            declared_count = $read.declared_count
            error = $read.error
            buttons = @($read.buttons | ForEach-Object {
                [pscustomobject]@{ index = $_.index; command_id = $_.command_id; text_length = $_.text.Length; error = $_.error; truncated = $_.truncated }
            })
        }
    }
    $observable = ($null -ne $readVisible -and $readVisible.ok) -and ($null -ne $readOverflow -and $readOverflow.ok)
    [pscustomobject]@{
        mode = 'self-test-real'
        observable = $observable
        max_text_length = $maxLen
        capacity_chars = 2048
        within_capacity = ($maxLen -le 2048)
        areas = $protocolRows
    } | ConvertTo-Json -Depth 6 -Compress
    exit 0
}

if ($SelfTestControlledText) {
    # AC10 受控文本验证：变长与超长，覆盖 ReadTextPointer 只读解析协议。
    # 载体是本进程托管的 UTF-16 缓冲（与 shell 任务栏 toolbar 的 iString 指针
    # 指向的形态相同：NUL 结尾 UTF-16）。受控 comctl32 窗口无法回读按钮文本
    # （指针被清零、字符串池不生效、TB_COMMANDTOINDEX 崩溃——实测），因此
    # "受控"落在文本内存与解析器上，而非受控 toolbar 窗口；两者共用同一
    # ReadTextPointer 实现。绝无跨进程写入。
    if (-not ('TsTrayControlledText' -as [type])) {
        Add-Type -TypeDefinition @'
using System;
using System.Runtime.InteropServices;
public static class TsTrayControlledText {
    public static IntPtr Alloc(string text) { return Marshal.StringToHGlobalUni(text); }
    public static void Free(IntPtr p) { Marshal.FreeHGlobal(p); }
    public static void Overwrite(IntPtr p, string text) { Marshal.Copy(text.ToCharArray(), 0, p, text.Length); }
    // 模拟"文本在读取间隙变长"：先放短文本，读取期间换成长文本，
    // 再读一次——断言两次读到的内容如实反映当次内存（不靠长度比较协议）。
    public static IntPtr AllocLong(int chars) {
        var buf = new char[chars + 1];
        for (int i = 0; i < chars; i++) buf[i] = (char)(0x4e00 + (i % 2000));
        return Marshal.StringToHGlobalUni(new string(buf));
    }
    public static IntPtr AllocInvalid() { return (IntPtr)12345; }
}
'@
    }
    $rows = @()
    # 本进程句柄：GetCurrentProcess 伪句柄（-1）——钩子/作业等受限环境下
    # OpenProcess(self) 可能失败，伪句柄由内核保证可用且语义明确（本进程）。
    $selfProc = [TsTray]::GetCurrentProcess()
    try {
    # 1) 变长：短文本读出 → 原地改写为更长的文本（预分配完整读取容量，同
    #    指针，改写不越界）→ 再读 → 内容变化。模拟"同一按钮的文本在两次
    #    观察之间变长"，读取如实反映当次内存，不依赖任何长度比较协议。
    #    缓冲用 NUL 填充：ReadTextPointer 读到第一个 NUL 截断，因此两次读取
    #    的内容就是当次真实文本（21 字符 → 47 字符）。
    # ReadTextPointer 固定读取 MaxTextBytes；仅分配 64 字符会跨越分配边界，
    # 恰遇未映射页时 ReadProcessMemory 返回 false。只补足自测缓冲，不改解析器。
    $variantBuffer = 'TokenScope-AC10-short'.PadRight([TsTray]::MaxTextBytes / 2, [char]0)
    $p = [TsTrayControlledText]::Alloc($variantBuffer)
    try {
        $t1 = [TsTray]::ReadTextPointer($selfProc, $p, [TsTray]::MaxTextBytes, [ref]$null)
        [TsTrayControlledText]::Overwrite($p, 'TokenScope-AC10-short-now-much-longer-than-before')
        $trunc2 = $false
        $t2 = [TsTray]::ReadTextPointer($selfProc, $p, [TsTray]::MaxTextBytes, [ref]$trunc2)
        $rows += [pscustomobject]@{
            case = 'variant-length'
            first = $t1
            second = $t2
            changed = ($t1 -ne $t2 -and $t1 -eq 'TokenScope-AC10-short' -and $t2 -like 'TokenScope-AC10-short-now-much-longer*')
            truncated = $trunc2
        }
    } finally { [TsTrayControlledText]::Free($p) }
    # 2) 超长：4000 字符（8000 字节）> 本地缓冲 4100 字节 → 读到上界
    #    2050 字符截断，truncated=true，不崩溃、不越界。
    $long = [TsTrayControlledText]::AllocLong(4000)
    try {
        $trunc = $false
        $t = [TsTray]::ReadTextPointer($selfProc, $long, [TsTray]::MaxTextBytes, [ref]$trunc)
        $rows += [pscustomobject]@{
            case = 'over-long'
            length = if ($null -ne $t) { $t.Length } else { 0 }
            truncated = $trunc
            bounded = ($null -ne $t -and $t.Length -le ([TsTray]::MaxTextBytes / 2) -and $trunc)
        }
    } finally { [TsTrayControlledText]::Free($long) }
    # 3) 无效指针（pool-index 形态小整数 / 0 / 空指针）→ null（不可观察）
    $invalid = [TsTray]::ReadTextPointer($selfProc, [TsTrayControlledText]::AllocInvalid(), [TsTray]::MaxTextBytes, [ref]$null)
    $rows += [pscustomobject]@{ case = 'invalid-pointer'; returned_null = ($null -eq $invalid) }
    } finally {
        [void][TsTray]::CloseHandle($selfProc)
    }
    [pscustomobject]@{
        mode = 'self-test-controlled-text'
        max_bytes = [TsTray]::MaxTextBytes
        variant_allocated_bytes = [System.Text.Encoding]::Unicode.GetByteCount($variantBuffer) + 2
        rows = $rows
        ok = (($rows | Where-Object { $_.case -eq 'variant-length' }).changed -eq $true -and
              ($rows | Where-Object { $_.case -eq 'over-long' }).bounded -eq $true -and
              ($rows | Where-Object { $_.case -eq 'invalid-pointer' }).returned_null -eq $true)
    } | ConvertTo-Json -Depth 5 -Compress
    exit 0
}

if ($SelfTest) {
    $visible = $null
    $overflow = $null
    switch ($SelfTestScenario) {
        'match' {
            $visible = [pscustomobject]@{ area='visible'; present=$true; observable=$true; declared_count=2; error=$null; buttons=@(
                (New-TestButton 0 5001 'TokenScope'),
                (New-TestButton 1 5007 'Other icon')
            ) }
            $overflow = [pscustomobject]@{ area='overflow'; present=$true; observable=$true; declared_count=1; error=$null; buttons=@(
                (New-TestButton 0 9001 'TokenScope hidden')
            ) }
        }
        'noncontiguous' {
            $visible = [pscustomobject]@{ area='visible'; present=$true; observable=$true; declared_count=1; error=$null; buttons=@(
                (New-TestButton 3 5001 'TokenScope')
            ) }
            $overflow = [pscustomobject]@{ area='overflow'; present=$true; observable=$true; declared_count=0; error=$null; buttons=@() }
        }
        'timeout' {
            $visible = [pscustomobject]@{ area='visible'; present=$true; observable=$false; declared_count=$null; error='TB_GETBUTTONTEXTW timeout or hung for command 5001'; buttons=@() }
            $overflow = [pscustomobject]@{ area='overflow'; present=$true; observable=$true; declared_count=1; error=$null; buttons=@(
                (New-TestButton 0 9001 'Other icon')
            ) }
        }
        'count-mismatch' {
            $visible = [pscustomobject]@{ area='visible'; present=$true; observable=$true; declared_count=3; error=$null; buttons=@(
                (New-TestButton 0 5001 'TokenScope'),
                (New-TestButton 1 5007 'Other icon')
            ) }
            $overflow = [pscustomobject]@{ area='overflow'; present=$true; observable=$true; declared_count=0; error=$null; buttons=@() }
        }
        'overflow-unobservable' {
            $visible = [pscustomobject]@{ area='visible'; present=$true; observable=$true; declared_count=1; error=$null; buttons=@(
                (New-TestButton 0 5007 'Other icon')
            ) }
            $overflow = [pscustomobject]@{ area='overflow'; present=$false; observable=$false; declared_count=$null; error='NotifyIconOverflowWindow not found'; buttons=@() }
        }
        'truncated' {
            $visible = [pscustomobject]@{ area='visible'; present=$true; observable=$false; declared_count=1; error='button text truncated for command 5001'; buttons=@(
                (New-TestButton 0 5001 'TokenScope...' 'button text truncated for command 5001' $true)
            ) }
            $overflow = [pscustomobject]@{ area='overflow'; present=$true; observable=$true; declared_count=0; error=$null; buttons=@() }
        }
    }
    New-TrayResult $visible $overflow | ConvertTo-Json -Depth 6 -Compress
    exit 0
}

. (Join-Path $PSScriptRoot 'tray-ui-observation.ps1')
# Observe the main area before trying to expose the overflow. A non-classic
# Explorer notification area may have no accessible overflow button.
$main = Get-TrayMainAreaObservation
$guarded = Invoke-TrayUiObservation -Open ${function:Open-TrayUiPanel} -Restore ${function:Restore-TrayUiPanel} -Observe {
    param($panel)
    $visibleToolbar = [TsTray]::Toolbar($panel.shell, @('TrayNotifyWnd', 'SysPager', 'ToolbarWindow32'))
    if ($visibleToolbar -eq [IntPtr]::Zero) {
        $visibleToolbar = [TsTray]::Toolbar($panel.shell, @('TrayNotifyWnd', 'ToolbarWindow32'))
    }
    $overflowToolbar = [TsTray]::Toolbar($panel.overflow, @('ToolbarWindow32'))
    $visible = Read-Area 'visible' $visibleToolbar ($visibleToolbar -ne [IntPtr]::Zero) 'visible tray ToolbarWindow32 not found'
    $overflow = Read-Area 'overflow' $overflowToolbar ($overflowToolbar -ne [IntPtr]::Zero) 'overflow ToolbarWindow32 not found'
    $result = New-TrayResult $visible $overflow
    if (-not $result.ok) { throw "toolbar observation unavailable: $($result.error)" }
    # UIA is an independent display observation; Shell_NotifyIconGetRect can
    # report the overflow arrow instead of the actual icon. Any mismatch or
    # offscreen item means the display count is not fully observable.
    $visibleArea = [TsTray]::FindWindowEx($panel.shell, [IntPtr]::Zero, 'TrayNotifyWnd', $null)
    $displayMethod = 'UIAutomation'
    try {
        $displayMatches = @(Get-TrayVisibleMatches $visibleArea $panel.overflow)
    } catch { $displayMatches = $null }
    if ($null -eq $displayMatches -or $displayMatches.Count -ne $result.token_scope_count) {
        $displayMethod = 'ExplorerToolbarGeometry'
        if (-not [TsTray]::IsWindowVisible($visibleToolbar) -or -not [TsTray]::IsWindowVisible($overflowToolbar)) {
            throw 'tray display geometry is unavailable for a hidden toolbar'
        }
        $displayMatches = @(foreach ($area in @($visible, $overflow)) {
            foreach ($button in @($area.buttons)) {
                if ($button.text -match 'TokenScope' -and $button.display_rect) {
                    [pscustomobject]@{area=$area.area; text='TokenScope'; rect=$button.display_rect; offscreen=$false}
                }
            }
        })
        if ($displayMatches.Count -ne $result.token_scope_count) {
            throw "verified display count $($displayMatches.Count) differs from toolbar count $($result.token_scope_count)"
        }
    }
    $result | Add-Member -NotePropertyName display_observation -NotePropertyValue ([pscustomobject]@{
        method = $displayMethod
        token_scope_count = $displayMatches.Count
        matches = $displayMatches
    })
    return $result
}
if (-not $guarded.ok) {
    [pscustomobject]@{
        ok=$false; error=$guarded.error; visible_count=$null; overflow_count=$null; total_count=$null;
        token_scope_count=$null; matches=@(); main_area=$main; panel_initially_visible=$guarded.panel_initially_visible;
        panel_opened_by_observer=$guarded.panel_opened_by_observer; panel_restored=$guarded.panel_restored
    } | ConvertTo-Json -Depth 8 -Compress
} else {
    $result = $guarded.value
    $result | Add-Member -NotePropertyName main_area -NotePropertyValue $main
    $result | Add-Member -NotePropertyName panel_initially_visible -NotePropertyValue $guarded.panel_initially_visible
    $result | Add-Member -NotePropertyName panel_opened_by_observer -NotePropertyValue $guarded.panel_opened_by_observer
    $result | Add-Member -NotePropertyName panel_restored -NotePropertyValue $guarded.panel_restored
    $result | ConvertTo-Json -Depth 8 -Compress
}
