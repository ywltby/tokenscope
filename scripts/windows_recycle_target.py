"""受控 Windows 目录回收，必须核对 IFileOperation 与回收站收据。"""

from contextlib import contextmanager
import ctypes
from ctypes import wintypes
from dataclasses import dataclass
import json
import os
from pathlib import Path
import re
import stat
import sys
import time

# IFileOperation 操作标志（shobjidl_core.h / ShObjIdl.h）。FOFX_* 是 32 位扩展
# 标志，必须通过 IFileOperation::SetOperationFlags 设置；已废弃的
# SHFileOperationW 只认 16 位 FOF_*，无法表达「必须回收」的意图。
_FOF_NOERRORUI = 0x0400
_FOF_SILENT = 0x0004
_FOFX_EARLYFAILURE = 0x00100000
_FOFX_RECYCLEONDELETE = 0x00080000
# FOFX_RECYCLEONDELETE = "send it to the Recycle Bin rather than permanently
# deleting it"：接口不支持或回收被禁用时操作失败，绝不回退永久删除。
# FOFX_EARLYFAILURE 与 FOF_NOERRORUI 同设时任一子操作出错即整体停止并报错。
# 刻意不含 FOF_ALLOWUNDO（只是 "if possible"，可静默降级成永久删除），也不含
# "不显示确认框即继续删除" 的语义；取消/中止由 GetAnyOperationsAborted 反映。
_RECYCLE_FLAGS = (
    _FOFX_RECYCLEONDELETE | _FOFX_EARLYFAILURE | _FOF_NOERRORUI | _FOF_SILENT
)

_COINIT_APARTMENTTHREADED = 0x00000002  # IFileOperation 只能用于 STA
_CLSCTX_ALL = 0x00000017

# 已知 GUID（shobjidl_core.h），内存布局同 Windows GUID 结构。
_CLSID_FILE_OPERATION = (
    0x3AD05575, 0x8857, 0x4850, (0x92, 0x77, 0x11, 0xB8, 0x5B, 0xDB, 0x8E, 0x09)
)
_IID_IFILE_OPERATION = (
    0x947AAB5F, 0x0A5C, 0x4C13, (0xB4, 0xD6, 0x4B, 0xF7, 0x83, 0x6F, 0xC9, 0xF8)
)
_IID_ISHELL_ITEM = (
    0x43826D1E, 0xE718, 0x42EE, (0xBC, 0x55, 0xA1, 0xE2, 0x61, 0xC3, 0x7B, 0xFE)
)

# IFileOperation vtable 槽位（IUnknown 0-2 之后按 shobjidl_core.h 声明顺序）。
_VTBL_RELEASE = 2
_VTBL_SET_OPERATION_FLAGS = 5
_VTBL_DELETE_ITEM = 18
_VTBL_PERFORM_OPERATIONS = 21
_VTBL_GET_ANY_OPERATIONS_ABORTED = 22
# IShellItem::Release（IUnknown 继承）。
_ISHELL_ITEM_VTBL_RELEASE = 2

_S_FALSE = 0x00000001  # PerformOperations 未执行任何操作（HRESULT，非失败）
_ACCESS_DENIED_SRC = 0x80270021  # COPYENGINE_E_ACCESS_DENIED_SRC，不是共享冲突。
_AUDIT_SOURCE_DIAGNOSTICS = "--diagnose-audit-source-denial"
_AUDIT_ROOT_NAME = re.compile(r"tokenscope-audit-contract-[0-9a-f]{32}")
# PerformOperations 的共享冲突（COPYENGINE_E_SHARING_VIOLATION_SRC / _DEST）
# 或文件重名（HRESULT_FROM_WIN32(ERROR_FILE_EXISTS)）。不重试取消或权限错误。
_RETRYABLE_RECYCLE_ERRORS = frozenset({0x80270027, 0x80270028, 0x80070050})
_RECYCLE_ATTEMPTS = 6
_RECYCLE_TIMEOUT = 6.2
_RECEIPT_TIMEOUT = 1.24
_POLL_INTERVAL = 0.05
_VOLUME_LOCK_TIMEOUT_MS = 15_000
_WAIT_OBJECT_0 = 0
_WAIT_ABANDONED = 0x80
_WAIT_TIMEOUT = 0x102
_MUTEX_ACCESS = 0x00100001  # SYNCHRONIZE | MUTEX_MODIFY_STATE
_VOLUME_GUID_PATH = re.compile(
    r"\\\\\?\\Volume\{([0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12})\}\\", re.IGNORECASE)


@dataclass(frozen=True)
class _Volume:
    mount: str
    guid: str

    @property
    def mutex_name(self):
        return f"Global\\TokenScope.RecycleVolume.{self.guid}"

    @property
    def receipt_root(self):
        return f"\\\\?\\Volume{{{self.guid}}}\\$Recycle.Bin"

    def label(self):
        return f"卷={self.mount}（{self.guid}）"


@dataclass
class _ReceiptCounts:
    scans: int = 0
    directories: int = 0
    candidates: int = 0
    io_errors: int = 0
    short_reads: int = 0
    malformed: int = 0

    def describe(self, volume):
        return (f"{volume.label()}，扫描轮次={self.scans}，扫描目录={self.directories}，"
                f"扫描$I={self.candidates}，I/O 异常={self.io_errors}，短读={self.short_reads}，"
                f"无效记录={self.malformed}")


def _win_function(dll, name, restype, *argtypes):
    fn = getattr(dll, name)
    fn.argtypes = argtypes
    fn.restype = restype
    return fn


def _api_error(operation):
    return OSError(f"{operation}：{ctypes.WinError(ctypes.get_last_error())}")


def directory_identity(path):
    """卷序号、文件 ID 与创建时刻；不跟随重解析点。"""
    info = Path(path).lstat()
    if not stat.S_ISDIR(info.st_mode) or info.st_file_attributes & stat.FILE_ATTRIBUTE_REPARSE_POINT:
        raise OSError(f"拒绝读取非普通目录身份：{path}")
    return info.st_dev, info.st_ino, info.st_birthtime_ns


class _FileInformation(ctypes.Structure):
    _fields_ = [("attributes", wintypes.DWORD), ("creation", wintypes.FILETIME),
                ("access", wintypes.FILETIME), ("write", wintypes.FILETIME),
                ("volume", wintypes.DWORD), ("size_high", wintypes.DWORD),
                ("size_low", wintypes.DWORD), ("links", wintypes.DWORD),
                ("index_high", wintypes.DWORD), ("index_low", wintypes.DWORD)]


class _FileID(ctypes.Structure):
    _fields_ = [("volume", ctypes.c_ulonglong), ("identifier", ctypes.c_ubyte * 16)]


def _handle_identity(kernel, handle):
    read = _win_function(kernel, "GetFileInformationByHandle", wintypes.BOOL,
                         wintypes.HANDLE, ctypes.POINTER(_FileInformation))
    info = _FileInformation()
    if not read(handle, ctypes.byref(info)):
        raise _api_error("无法读取固定目录身份")
    if not info.attributes & stat.FILE_ATTRIBUTE_DIRECTORY or info.attributes & stat.FILE_ATTRIBUTE_REPARSE_POINT:
        raise OSError("固定对象不是普通目录")
    read_id = _win_function(kernel, "GetFileInformationByHandleEx", wintypes.BOOL,
                           wintypes.HANDLE, ctypes.c_int, ctypes.c_void_p, wintypes.DWORD)
    identity = _FileID()
    if not read_id(handle, 18, ctypes.byref(identity), ctypes.sizeof(identity)):
        raise _api_error("无法读取完整卷序号和文件 ID")
    created = (info.creation.dwHighDateTime << 32) | info.creation.dwLowDateTime
    return identity.volume, int.from_bytes(identity.identifier, "little"), (created - 116444736000000000) * 100


@contextmanager
def pin_directory(path, expected_identity):
    """不共享 DELETE，固定目录到 Shell 排队完成；release 可幂等提前释放。"""
    kernel = ctypes.WinDLL("kernel32", use_last_error=True)
    create = _win_function(kernel, "CreateFileW", wintypes.HANDLE,
        wintypes.LPCWSTR, wintypes.DWORD, wintypes.DWORD, ctypes.c_void_p,
        wintypes.DWORD, wintypes.DWORD, wintypes.HANDLE)
    close = _win_function(kernel, "CloseHandle", wintypes.BOOL, wintypes.HANDLE)
    # FILE_LIST_DIRECTORY makes Windows enforce sharing; an attributes-only
    # handle can be excluded from delete-sharing checks.
    handle = create(str(path), 0x81, 3, None, 3, 0x02200000, None)
    if handle == ctypes.c_void_p(-1).value:
        raise _api_error(f"无法固定回收目录：{path}")

    def release():
        nonlocal handle
        if handle is not None:
            if not close(handle):
                raise _api_error(f"无法释放固定目录：{path}")
            handle = None

    try:
        if _handle_identity(kernel, handle) != tuple(expected_identity):
            raise OSError(f"回收目录身份已变化：{path}")
        yield release
    finally:
        release()


def _require_identity(path, expected):
    if directory_identity(path) != tuple(expected):
        raise OSError(f"回收目录身份已变化，保留现场：{path}")


def _mounted_volume(path):
    kernel = ctypes.WinDLL("kernel32", use_last_error=True)
    mount_for = _win_function(kernel, "GetVolumePathNameW", wintypes.BOOL,
                              wintypes.LPCWSTR, wintypes.LPWSTR, wintypes.DWORD)
    name_for = _win_function(kernel, "GetVolumeNameForVolumeMountPointW", wintypes.BOOL,
                             wintypes.LPCWSTR, wintypes.LPWSTR, wintypes.DWORD)
    mount = ctypes.create_unicode_buffer(32768)
    name = ctypes.create_unicode_buffer(64)
    if not mount_for(str(path), mount, len(mount)):
        raise _api_error(f"识别回收目标挂载点失败：{path}")
    if not name_for(mount.value, name, len(name)):
        raise _api_error(f"识别真实回收卷失败：{mount.value}")
    match = _VOLUME_GUID_PATH.fullmatch(name.value)
    if match is None:
        raise OSError(f"回收卷没有有效的 Windows 卷 GUID：{mount.value}")
    return _Volume(mount.value, match[1].lower())


@contextmanager
def _volume_recycle_lock(volume):
    # 以挂载管理器的真实卷 GUID 为键，避免同卷的盘符和挂载目录各拿一把锁。
    kernel = ctypes.WinDLL("kernel32", use_last_error=True)
    create = _win_function(kernel, "CreateMutexExW", wintypes.HANDLE,
                           ctypes.c_void_p, wintypes.LPCWSTR, wintypes.DWORD, wintypes.DWORD)
    wait = _win_function(kernel, "WaitForSingleObject", wintypes.DWORD,
                         wintypes.HANDLE, wintypes.DWORD)
    release = _win_function(kernel, "ReleaseMutex", wintypes.BOOL, wintypes.HANDLE)
    close = _win_function(kernel, "CloseHandle", wintypes.BOOL, wintypes.HANDLE)
    handle = create(None, volume.mutex_name, 0, _MUTEX_ACCESS)
    if not handle:
        raise _api_error(f"无法打开回收卷互斥锁（{volume.label()}）")
    try:
        outcome = wait(handle, _VOLUME_LOCK_TIMEOUT_MS)
        if outcome == _WAIT_TIMEOUT:
            raise OSError(f"等待回收卷互斥锁超时（{volume.label()}）")
        if outcome not in (_WAIT_OBJECT_0, _WAIT_ABANDONED):
            raise _api_error(f"无法等待回收卷互斥锁（{volume.label()}）")
        # WAIT_ABANDONED 也已取得所有权。调用方重新核对自己的目标与收据，
        # 不复用前一进程可能尚未完成的操作结果。
        try:
            yield
        finally:
            if not release(handle):
                raise _api_error(f"无法释放回收卷互斥锁（{volume.label()}）")
    finally:
        if not close(handle):
            raise _api_error(f"无法关闭回收卷互斥锁句柄（{volume.label()}）")


class _Guid(ctypes.Structure):
    _fields_ = [
        ("Data1", wintypes.DWORD),
        ("Data2", wintypes.WORD),
        ("Data3", wintypes.WORD),
        ("Data4", ctypes.c_ubyte * 8),
    ]


def _make_guid(spec):
    d1, d2, d3, tail = spec
    return _Guid(d1, d2, d3, (ctypes.c_ubyte * 8)(*tail))


def _hr(value):
    """HRESULT 按无符号 32 位比较；失败码最高位为 1。"""
    return value & 0xFFFFFFFF


def _failed(value):
    return _hr(value) >= 0x80000000


def _vtable_method(ptr, index, restype, argtypes):
    """从 COM 接口指针取出第 index 个 vtable 方法。"""
    vtable = ctypes.cast(ctypes.cast(ptr, ctypes.POINTER(ctypes.c_void_p))[0],
                         ctypes.POINTER(ctypes.c_void_p))
    return ctypes.WINFUNCTYPE(restype, *argtypes)(vtable[index])


def _release(ptr, slot=_VTBL_RELEASE):
    if not ptr:
        return
    release = _vtable_method(ptr, slot, wintypes.ULONG, [ctypes.c_void_p])
    release(ptr)


def _default_file_operation(path, flags, *, _before_perform=None):
    """真实 IFileOperation 回收路径。仅做显式回收，不删除、不改名、不搬运。

    返回 (perform_hr, aborted)。任何前置步骤失败都以 OSError 上抛，由调用方
    保留现场并返回非零——绝不在失败时改用 DeleteFile / rmtree 等永久删除。
    """
    ole32 = ctypes.windll.ole32
    shell32 = ctypes.windll.shell32

    apartment = _hr(ole32.CoInitializeEx(None, _COINIT_APARTMENTTHREADED))
    # S_OK=0；S_FALSE=1 表示线程已在该套间初始化（仍是有效 STA，可用）。
    # 两者都是成功调用：每次成功调用都会增加线程的 COM 初始化计数，必须各自
    # 配对一次 CoUninitialize（微软 CoInitializeEx 文档）。
    if apartment not in (0x00000000, _S_FALSE):
        raise OSError(f"CoInitializeEx(STA) 失败 0x{apartment:08x}")

    op = ctypes.c_void_p()
    item = ctypes.c_void_p()
    try:
        clsid = _make_guid(_CLSID_FILE_OPERATION)
        iid_op = _make_guid(_IID_IFILE_OPERATION)
        hr = _hr(ole32.CoCreateInstance(
            ctypes.byref(clsid), None, _CLSCTX_ALL,
            ctypes.byref(iid_op), ctypes.byref(op)))
        if _failed(hr):
            raise OSError(f"CoCreateInstance(FileOperation) 失败 0x{hr:08x}")

        iid_item = _make_guid(_IID_ISHELL_ITEM)
        hr = _hr(shell32.SHCreateItemFromParsingName(
            ctypes.c_wchar_p(path), None, ctypes.byref(iid_item),
            ctypes.byref(item)))
        if _failed(hr):
            raise OSError(f"SHCreateItemFromParsingName 失败 0x{hr:08x}")

        set_flags = _vtable_method(
            op, _VTBL_SET_OPERATION_FLAGS, wintypes.LONG,
            [ctypes.c_void_p, wintypes.DWORD])
        hr = _hr(set_flags(op, flags))
        if _failed(hr):
            raise OSError(
                f"SetOperationFlags(FOFX_RECYCLEONDELETE) 失败 0x{hr:08x}")

        delete_item = _vtable_method(
            op, _VTBL_DELETE_ITEM, wintypes.LONG,
            [ctypes.c_void_p, ctypes.c_void_p, ctypes.c_void_p])
        # pfopsItem=NULL：取消仍由 GetAnyOperationsAborted 反映。
        hr = _hr(delete_item(op, item, None))
        if _failed(hr):
            raise OSError(f"DeleteItem(声明) 失败 0x{hr:08x}")

        perform = _vtable_method(
            op, _VTBL_PERFORM_OPERATIONS, wintypes.LONG, [ctypes.c_void_p])
        if _before_perform is not None:
            _before_perform()
        perform_hr = _hr(perform(op))

        aborted = wintypes.BOOL(False)
        get_aborted = _vtable_method(
            op, _VTBL_GET_ANY_OPERATIONS_ABORTED, wintypes.LONG,
            [ctypes.c_void_p, ctypes.POINTER(wintypes.BOOL)])
        hr = _hr(get_aborted(op, ctypes.byref(aborted)))
        if _failed(hr):
            raise OSError(f"GetAnyOperationsAborted 失败 0x{hr:08x}")
        return perform_hr, bool(aborted.value)
    finally:
        _release(item, _ISHELL_ITEM_VTBL_RELEASE)
        _release(op)
        # 成功的 CoInitializeEx（S_OK 或 S_FALSE）都要配对一次 CoUninitialize。
        # S_FALSE 只说明本次调用之前线程已在同一套间初始化过，不代表这次调用
        # 不需要释放：初始化计数已经加一，少释放一次就会泄漏。
        if apartment in (0x00000000, _S_FALSE):
            ole32.CoUninitialize()


def _source_access_probe():
    """只打开并关闭句柄以观察 Win32 授权/共享结果，不请求删除操作。"""
    kernel = ctypes.WinDLL("kernel32", use_last_error=True)
    create = _win_function(kernel, "CreateFileW", wintypes.HANDLE,
        wintypes.LPCWSTR, wintypes.DWORD, wintypes.DWORD, ctypes.c_void_p,
        wintypes.DWORD, wintypes.DWORD, wintypes.HANDLE)
    close = _win_function(kernel, "CloseHandle", wintypes.BOOL, wintypes.HANDLE)

    def probe(path, access):
        # OPEN_EXISTING + OPEN_REPARSE_POINT | BACKUP_SEMANTICS。没有
        # DELETE_ON_CLOSE，不对句柄设置处置，也不跟随最终重解析点。
        handle = create(str(path), access, 7, None, 3, 0x02200000, None)
        if handle == ctypes.c_void_p(-1).value or not close(handle):
            return ctypes.get_last_error()
        return 0

    return probe


def _report_audit_source_denial(root, parent, identity, parent_identity):
    report = {"phase": "PerformOperations", "hresult": "0x80270021", "aborted": False,
              "observation": "post_failure", "access": {}, "enumeration_errors": {}, "truncated": False}
    remaining = 256

    def count(bucket, code):
        key = str(code)
        bucket[key] = bucket.get(key, 0) + 1

    try:
        _check_target(root, parent)
        _require_identity(parent, parent_identity)
        _require_identity(root, identity)
        probe = _source_access_probe()

        def inspect(path, kind, access=0x10000):
            count(report["access"].setdefault(kind, {}), probe(path, access))

        def walk(path):
            nonlocal remaining
            try:
                with os.scandir(path) as entries:
                    for entry in entries:
                        if remaining == 0:
                            report["truncated"] = True
                            return
                        remaining -= 1
                        try:
                            info = os.lstat(entry.path)
                            if info.st_file_attributes & stat.FILE_ATTRIBUTE_REPARSE_POINT:
                                inspect(entry.path, "reparse_delete")
                            elif stat.S_ISDIR(info.st_mode):
                                inspect(entry.path, "directory_delete")
                                child = (info.st_dev, info.st_ino, info.st_birthtime_ns)
                                with pin_directory(entry.path, child):
                                    walk(entry.path)
                            else:
                                kind = "file_hardlink_delete" if info.st_nlink > 1 else "file_delete"
                                inspect(entry.path, kind)
                        except OSError as exc:
                            count(report["enumeration_errors"], getattr(exc, "winerror", None))
            except OSError as exc:
                count(report["enumeration_errors"], getattr(exc, "winerror", None))

        # 在新的固定句柄打开前探测这两个对象，避免把自己的固定误报为共享冲突。
        inspect(parent, "parent_delete_child", 0x40)
        inspect(root, "root_delete")
        with pin_directory(parent, parent_identity), pin_directory(root, identity):
            walk(root)
    except Exception as exc:
        # 诊断失败不替换 Shell 原错误，也不输出异常中的具体路径。
        report["probe_error"] = {"type": type(exc).__name__, "winerror": getattr(exc, "winerror", None)}
    print("[recycle-source-denial] " + json.dumps(report, sort_keys=True), file=sys.stderr)


def _next_poll(deadline):
    remaining = deadline - time.monotonic()
    if remaining <= 0:
        return False
    time.sleep(min(_POLL_INTERVAL, remaining))
    return time.monotonic() < deadline


def _retry_ready(path, original, parent, parent_identity, identity, code, deadline):
    # 共享冲突时只探测句柄，避免窗口尚未释放就反复提交 Shell 操作。
    # 目标卷重名没有可单独查询的源句柄，只允许有上限的同目录重试。
    probe = _source_access_probe() if code == 0x80270027 else None
    while _next_poll(deadline):
        if not os.path.samestat(original, os.lstat(path)):
            raise OSError("等待重试时回收目标已变化")
        _require_identity(parent, parent_identity)
        _require_identity(path, identity)
        if probe is None or probe(path, 0x10000) != 32:  # DELETE, ERROR_SHARING_VIOLATION
            return time.monotonic() < deadline
    return False


def _send_to_recycle_bin(path, *, _file_operation=None, expected_identity=None, parent_identity=None,
                         _diagnose_source_denial=False):
    """把整个路径显式送入回收站。返回 None 表示成功，否则返回错误说明。

    走 IFileOperation + FOFX_RECYCLEONDELETE：明确要求回收，接口不支持或回收
    被禁用时操作失败而非永久删除。任何失败、取消、中止都返回非零说明并保留
    源内容，由调用方拒绝把门禁标记为成功。`_file_operation` 仅供测试注入模拟
    接口失败/取消，不修改用户系统策略。
    """
    backend = _default_file_operation if _file_operation is None else _file_operation
    try:
        original = os.lstat(path)
        identity = directory_identity(path) if expected_identity is None else tuple(expected_identity)
        parent = Path(path).parent
        parent_identity = directory_identity(parent) if parent_identity is None else tuple(parent_identity)
        deadline = time.monotonic() + _RECYCLE_TIMEOUT
        for attempt in range(_RECYCLE_ATTEMPTS):
            _check_target(Path(path), parent)
            _require_identity(parent, parent_identity)
            _require_identity(path, identity)
            with pin_directory(parent, parent_identity) as release_parent, pin_directory(path, identity) as release_root:
                def handoff():
                    _check_target(Path(path), parent)
                    _require_identity(parent, parent_identity)
                    _require_identity(path, identity)
                    release_root()
                    release_parent()
                if _file_operation is None:
                    perform_hr, aborted = backend(path, _RECYCLE_FLAGS, _before_perform=handoff)
                else:
                    # Injected two-argument backends have no separate enqueue phase.
                    handoff()
                    perform_hr, aborted = backend(path, _RECYCLE_FLAGS)
            if aborted or _hr(perform_hr) not in _RETRYABLE_RECYCLE_ERRORS or attempt + 1 == _RECYCLE_ATTEMPTS:
                break
            # 每次重新创建 IFileOperation，只允许再次显式回收同一目录。
            # 目标丢失或被替换立即停止，成功后仍须核对原路径的回执。
            if not _retry_ready(path, original, parent, parent_identity, identity, _hr(perform_hr), deadline):
                break
    except OSError as error:
        return str(error)
    if aborted:
        return "回收操作被取消或中止"
    if _failed(perform_hr):
        if _diagnose_source_denial and _hr(perform_hr) == _ACCESS_DENIED_SRC:
            _report_audit_source_denial(Path(path), parent, identity, parent_identity)
        return f"PerformOperations 回收失败 0x{perform_hr:08x}"
    if _hr(perform_hr) == _S_FALSE:
        return "PerformOperations 未执行任何操作（可能无可回收项）"
    return None


@contextmanager
def _track_destination(root, identity):
    # 只读属性并共享 DELETE。Shell 放行后仍可通过原目录句柄查询新路径。
    # 这个句柄仅为加速定位，不能替代排队时的独占固定或回收站收据。
    kernel = ctypes.WinDLL("kernel32", use_last_error=True)
    create = _win_function(kernel, "CreateFileW", wintypes.HANDLE,
        wintypes.LPCWSTR, wintypes.DWORD, wintypes.DWORD, ctypes.c_void_p,
        wintypes.DWORD, wintypes.DWORD, wintypes.HANDLE)
    close = _win_function(kernel, "CloseHandle", wintypes.BOOL, wintypes.HANDLE)
    final = _win_function(kernel, "GetFinalPathNameByHandleW", wintypes.DWORD,
                          wintypes.HANDLE, wintypes.LPWSTR, wintypes.DWORD, wintypes.DWORD)
    handle = create(str(root), 0x80, 7, None, 3, 0x02200000, None)
    if handle == ctypes.c_void_p(-1).value:
        yield lambda: None
        return

    def locate():
        buffer = ctypes.create_unicode_buffer(32768)
        size = final(handle, buffer, len(buffer), 1)  # VOLUME_NAME_GUID
        return Path(buffer.value) if 0 < size < len(buffer) else None

    try:
        if _handle_identity(kernel, handle) != identity:
            raise OSError(f"回收目录身份已变化：{root}")
        yield locate
    finally:
        if not close(handle):
            raise _api_error("无法关闭回收目标定位句柄")


def _receipt_for_destination(volume, destination):
    if (destination is not None and destination.parent.parent == Path(volume.receipt_root)
            and destination.name.startswith("$R") and len(destination.name) > 2):
        return destination.with_name("$I" + destination.name[2:])
    return None


def _read_receipt(entry, cutoff, counts):
    try:
        info = entry.stat(follow_symlinks=False)
        if (not stat.S_ISREG(info.st_mode) or info.st_file_attributes & stat.FILE_ATTRIBUTE_REPARSE_POINT
                or info.st_mtime < cutoff):
            return None
        with open(entry, "rb") as handle:
            header = handle.read(28)
            if len(header) != 28:
                counts.short_reads += 1
                return None
            if int.from_bytes(header[0:8], "little") != 2:
                return None
            length = int.from_bytes(header[24:28], "little")
            if not 0 < length <= 32768:
                counts.malformed += 1
                return None
            raw = handle.read(length * 2)
            if len(raw) != length * 2:
                counts.short_reads += 1
                return None
            return raw.decode("utf-16-le").rstrip("\x00")
    except OSError:
        counts.io_errors += 1
    except UnicodeDecodeError:
        counts.malformed += 1
    return None


def _scan_receipts(volume, target, cutoff, counts):
    counts.scans += 1
    bins = []
    try:
        with os.scandir(volume.receipt_root) as entries:
            for entry in entries:
                try:
                    if entry.is_dir(follow_symlinks=False):
                        bins.append(entry.path)
                except OSError:
                    counts.io_errors += 1
    except OSError:
        counts.io_errors += 1
    readable = False
    for bin_dir in bins:
        try:
            with os.scandir(bin_dir) as entries:
                counts.directories += 1
                for entry in entries:
                    if entry.name[:2].upper() != "$I":
                        continue
                    counts.candidates += 1
                    original = _read_receipt(entry, cutoff, counts)
                    if original is not None and os.path.normcase(original) == target:
                        return True
            readable = True
        except OSError:
            counts.io_errors += 1
    return False if readable else None


def _recycle_bin_holds(path, *, volume=None, counts=None, destination=None):
    """短时复扫同一真实卷。只认可完整且原路径精确匹配的回收站元数据。"""
    volume = _mounted_volume(path) if volume is None else volume
    counts = _ReceiptCounts() if counts is None else counts
    target = os.path.normcase(os.path.abspath(path))
    cutoff = time.time() - 600
    readable = False
    deadline = time.monotonic() + _RECEIPT_TIMEOUT
    candidate = _receipt_for_destination(volume, destination)
    if candidate is not None:
        counts.candidates += 1
        original = _read_receipt(candidate, cutoff, counts)
        if original is not None and os.path.normcase(original) == target:
            return True
    # 句柄路径不可用、命名规则变化或候选不匹配时仍扫描原卷。
    while True:
        held = _scan_receipts(volume, target, cutoff, counts)
        if held is True:
            return True
        readable = readable or held is False
        if not _next_poll(deadline):
            return False if readable else None


def _has_overlong_entry(root, limit=240):
    """临时根内部是否存在超出回收接口能力的路径（调用 Shell 前探测）。

    命中就直接拒绝、现场一点不动，避免任何 Shell 删除操作做到一半再失败。
    枚举出的**每个条目（含普通文件）**都按完整路径长度检查；不跟随链接进入
    外部目标（链接/junction 只按其自身路径判断，不展开）。枚举本身失败
    （例如已无法访问的超长目录）同样按命中处理。
    """
    stack = [str(root)]
    while stack:
        current = stack.pop()
        if len(current) > limit:
            return True
        try:
            with os.scandir(current) as entries:
                for entry in entries:
                    path = entry.path
                    if len(path) > limit:
                        return True
                    try:
                        if entry.is_dir(follow_symlinks=False) and not os.path.isjunction(path):
                            stack.append(path)
                    except OSError:
                        return True
        except OSError:
            return True
    return False


def _check_target(root, parent):
    if (not root.is_absolute() or not parent.is_absolute() or root.parent != parent
            or not parent.is_dir() or parent.resolve() != parent
            or root.is_symlink() or root.is_junction() or root.resolve() != root
            or not root.is_dir()):
        raise OSError(f"拒绝清理越界或被替换的临时根：{root}")


def recycle_directory(root, parent, *, _file_operation=None, expected_identity=None,
                      _diagnose_source_denial=False):
    root, parent = Path(root), Path(parent)
    _check_target(root, parent)
    if os.name != "nt":
        raise OSError(f"非 Windows 平台无法保证回收站语义，保留现场：{root}")
    if _diagnose_source_denial and _AUDIT_ROOT_NAME.fullmatch(root.name) is None:
        raise OSError("只读源树诊断只允许用于合成文件审计夹具")
    identity = directory_identity(root) if expected_identity is None else tuple(expected_identity)
    parent_identity = directory_identity(parent)
    _require_identity(root, identity)
    volume = _mounted_volume(root)
    with _volume_recycle_lock(volume):
        # 等待期间不能信任旧路径，重核边界、身份和树，不触碰被替换的根。
        _check_target(root, parent)
        _require_identity(root, identity)
        _require_identity(parent, parent_identity)
        # 显式回收：不依赖宿主对 Temp 的放行策略，也没有永久删除回退。
        if _has_overlong_entry(root):
            raise OSError(
                f"临时根内含超过回收接口能力的路径，未做任何删除，保留现场：{root}")
        _check_target(root, parent)
        _require_identity(root, identity)
        _require_identity(parent, parent_identity)
        with _track_destination(root, identity) as locate:
            problem = _send_to_recycle_bin(str(root), _file_operation=_file_operation,
                                          expected_identity=identity, parent_identity=parent_identity,
                                          _diagnose_source_denial=_diagnose_source_denial)
            if problem is not None:
                raise OSError(f"送入回收站失败（{problem}），保留现场：{root}")
            destination = locate()
        if root.exists() and directory_identity(root) == identity:
            raise OSError(f"回收后原临时根仍存在，保留现场：{root}")
        # 从 Shell 到回执均持同卷锁，原路径消失不能代替 $I 收据。
        counts = _ReceiptCounts()
        held = _recycle_bin_holds(str(root), volume=volume, counts=counts, destination=destination)
        if held is None:
            raise OSError(f"无法核对回收站条目，不能确认已回收：{root}（{counts.describe(volume)}）")
        if not held:
            raise OSError(f"回收站中没有该路径的条目，可能已被永久删除：{root}（{counts.describe(volume)}）")


def main(argv=None):
    for stream in (sys.stdout, sys.stderr):
        if hasattr(stream, "reconfigure"):
            stream.reconfigure(encoding="utf-8", errors="backslashreplace")
    args = sys.argv[1:] if argv is None else argv
    diagnose = bool(args and args[0] == _AUDIT_SOURCE_DIAGNOSTICS)
    if diagnose:
        args = args[1:]
    if len(args) != 2:
        print(f"用法：windows_recycle_target.py [{_AUDIT_SOURCE_DIAGNOSTICS}] <绝对目录> <绝对直接父目录>",
              file=sys.stderr)
        return 2
    try:
        recycle_directory(*(Path(path) for path in args), _diagnose_source_denial=diagnose)
    except OSError as exc:
        print(exc, file=sys.stderr)
        return 1
    print(f"Windows 回收站条目已核实：{args[0]}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
