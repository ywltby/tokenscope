"""按 Windows 目录句柄绑定原生验收的回收目标。"""

from contextlib import ExitStack, contextmanager
import ctypes
from ctypes import wintypes
import re
import stat

import run_rust_tests


_FILE_LIST_DIRECTORY = 0x0001
_FILE_READ_ATTRIBUTES = 0x0080
_DELETE = 0x00010000
_FILE_SHARE_READ_WRITE = 0x0003  # 不授予 FILE_SHARE_DELETE。
_OPEN_EXISTING = 3
_OPEN_DIRECTORY_NO_FOLLOW = 0x02200000  # BACKUP_SEMANTICS | OPEN_REPARSE_POINT
_FILE_RENAME_INFO_CLASS = 3
_INVALID_HANDLE_VALUE = ctypes.c_void_p(-1).value
_WINDOWS_EPOCH_100NS = 116444736000000000
_STAGING_NAME = re.compile(r"ts-r-[a-f0-9]{20}")


class _HandleInfo(ctypes.Structure):
    _fields_ = [
        ("attributes", wintypes.DWORD),
        ("creation", wintypes.FILETIME),
        ("access", wintypes.FILETIME),
        ("write", wintypes.FILETIME),
        ("volume", wintypes.DWORD),
        ("size_high", wintypes.DWORD),
        ("size_low", wintypes.DWORD),
        ("links", wintypes.DWORD),
        ("index_high", wintypes.DWORD),
        ("index_low", wintypes.DWORD),
    ]

    def identity(self):
        file_id = (self.index_high << 32) | self.index_low
        created = (self.creation.dwHighDateTime << 32) | self.creation.dwLowDateTime
        return f"{self.volume}:{file_id}:{(created - _WINDOWS_EPOCH_100NS) * 100}"


class _RenameInfo(ctypes.Structure):
    _fields_ = [
        ("flags", wintypes.DWORD),  # FileRenameInfo: ReplaceIfExists = FALSE。
        ("root_directory", wintypes.HANDLE),
        ("name_bytes", wintypes.DWORD),
        ("name", wintypes.WCHAR * 1),
    ]


def _kernel32():
    api = ctypes.WinDLL("kernel32", use_last_error=True)
    api.CreateFileW.argtypes = [
        wintypes.LPCWSTR, wintypes.DWORD, wintypes.DWORD, wintypes.LPVOID,
        wintypes.DWORD, wintypes.DWORD, wintypes.HANDLE,
    ]
    api.CreateFileW.restype = wintypes.HANDLE
    api.GetFileInformationByHandle.argtypes = [wintypes.HANDLE, ctypes.POINTER(_HandleInfo)]
    api.GetFileInformationByHandle.restype = wintypes.BOOL
    api.SetFileInformationByHandle.argtypes = [
        wintypes.HANDLE, ctypes.c_int, wintypes.LPVOID, wintypes.DWORD,
    ]
    api.SetFileInformationByHandle.restype = wintypes.BOOL
    api.CloseHandle.argtypes = [wintypes.HANDLE]
    api.CloseHandle.restype = wintypes.BOOL
    return api


@contextmanager
def _pin_directory(api, path, access):
    handle = api.CreateFileW(
        str(path), access | _FILE_READ_ATTRIBUTES, _FILE_SHARE_READ_WRITE,
        None, _OPEN_EXISTING, _OPEN_DIRECTORY_NO_FOLLOW, None,
    )
    if handle == _INVALID_HANDLE_VALUE:
        raise ctypes.WinError(ctypes.get_last_error(), f"无法固定验收目录：{path}")
    try:
        info = _HandleInfo()
        if not api.GetFileInformationByHandle(handle, ctypes.byref(info)):
            raise ctypes.WinError(ctypes.get_last_error())
        if (not info.attributes & stat.FILE_ATTRIBUTE_DIRECTORY
                or info.attributes & stat.FILE_ATTRIBUTE_REPARSE_POINT):
            raise OSError(f"验收目录不是独立常规目录：{path}")
        yield handle, info
    finally:
        if not api.CloseHandle(handle):
            raise ctypes.WinError(ctypes.get_last_error())


def _rename_by_handle(api, handle, stage):
    # 保持同卷且不覆盖现有条目，源对象由句柄而不是路径选定。
    name = str(stage).encode("utf-16-le")
    storage = ctypes.create_string_buffer(ctypes.sizeof(_RenameInfo) + len(name) + 2)
    info = _RenameInfo.from_buffer(storage)
    info.name_bytes = len(name)
    ctypes.memmove(ctypes.addressof(storage) + _RenameInfo.name.offset, name, len(name))
    if not api.SetFileInformationByHandle(
            handle, _FILE_RENAME_INFO_CLASS, storage, ctypes.sizeof(storage)):
        raise ctypes.WinError(ctypes.get_last_error(), f"无法暂存验收临时根：{stage}")


@contextmanager
def bind_recycle_target(root, parent, expected_identity, staging_name):
    """用已核验的句柄转入同一父目录的新名字，原路径不再交给 Shell。"""
    if not _STAGING_NAME.fullmatch(staging_name):
        raise OSError("拒绝不符合约定的验收回收暂存名")
    api = _kernel32()
    # 25 字符，不超过最短自动根名称，保留已有路径预算。
    stage = parent / staging_name
    with _pin_directory(api, parent, _FILE_LIST_DIRECTORY), ExitStack() as source:
        if parent.resolve() != parent:
            raise OSError(f"验收临时根父目录已变化：{parent}")
        handle, info = source.enter_context(_pin_directory(api, root, _DELETE))
        if not (info.index_high or info.index_low) or info.identity() != expected_identity:
            raise OSError(f"验收临时根身份不符，拒绝回收：{root}")
        _rename_by_handle(api, handle, stage)

        def perform(path, flags):
            # 固定目录直到 Shell 绑定并入队。执行回收自身需要 DELETE，届时解除
            # 源句柄的共享限制；此后 Shell 仅持有随机暂存名称，不会重选旧路径。
            return run_rust_tests._default_file_operation(
                path, flags, _before_perform=source.close)

        yield stage, perform
