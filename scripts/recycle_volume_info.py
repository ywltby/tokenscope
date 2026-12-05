"""一次性 Windows Runner 上的只读回收站容量诊断，不影响测试判定。"""
import ctypes
from ctypes import wintypes
import json
from pathlib import Path
import shutil
import subprocess
import sys

from run_go_tests import configured_temp_parent


class QueryInfo(ctypes.Structure):
    _fields_ = [("cbSize", wintypes.DWORD), ("size", ctypes.c_longlong),
                ("items", ctypes.c_longlong)]


def volume_root(kernel, path):
    output = ctypes.create_unicode_buffer(32768)
    fn = kernel.GetVolumePathNameW
    fn.argtypes = [wintypes.LPCWSTR, wintypes.LPWSTR, wintypes.DWORD]
    fn.restype = wintypes.BOOL
    if not fn(str(path.resolve(strict=True)), output, len(output)):
        raise ctypes.WinError(ctypes.get_last_error())
    return output.value


def configured_limit(kernel, root):
    # 没有显式值时不要用磁盘空间或一个假定的默认百分比冒充回收站配额。
    import winreg

    output = ctypes.create_unicode_buffer(64)
    name = kernel.GetVolumeNameForVolumeMountPointW
    name.argtypes = [wintypes.LPCWSTR, wintypes.LPWSTR, wintypes.DWORD]
    name.restype = wintypes.BOOL
    if not name(root, output, len(output)):
        return None
    marker = output.value.find("{")
    if marker < 0 or not output.value.rstrip("\\").endswith("}"):
        return None
    guid = output.value[marker:].rstrip("\\")
    subkey = r"Software\Microsoft\Windows\CurrentVersion\Explorer\BitBucket\Volume" + "\\" + guid
    try:
        with winreg.OpenKey(winreg.HKEY_CURRENT_USER, subkey, access=winreg.KEY_QUERY_VALUE) as key:
            capacity, kind = winreg.QueryValueEx(key, "MaxCapacity")
    except OSError:
        return None
    return capacity if kind == winreg.REG_DWORD and 0 <= capacity < 0xFFFFFFFF else None


def measure_volume(path):
    kernel = ctypes.WinDLL("kernel32", use_last_error=True)
    root = volume_root(kernel, path)
    usage = shutil.disk_usage(root)
    query = ctypes.WinDLL("shell32").SHQueryRecycleBinW
    query.argtypes = [wintypes.LPCWSTR, ctypes.POINTER(QueryInfo)]
    query.restype = wintypes.LONG
    details = QueryInfo()
    details.cbSize = ctypes.sizeof(details)
    status = query(root, ctypes.byref(details)) & 0xFFFFFFFF
    return {
        "volume_root": root,
        "volume_free_bytes": usage.free,
        "volume_total_bytes": usage.total,
        "recycle_bytes": details.size if status == 0 else None,
        "recycle_items": details.items if status == 0 else None,
        "configured_max_capacity_mib": configured_limit(kernel, root),
        "query_hresult": f"0x{status:08x}",
    }


def collect(workspace, sandbox_parent, *, measure=measure_volume):
    # Go 的 integration 夹具在 checkout/target/_g，测试进程临时根在另一块盘时也分开记。
    return {"integration_fixtures": measure(workspace), "go_process_temp": measure(sandbox_parent)}


def main(argv=None):
    args = sys.argv[1:] if argv is None else argv
    if args == ["--collect"]:
        measurements = collect(Path.cwd(), configured_temp_parent())
        print(json.dumps(measurements, ensure_ascii=False, sort_keys=True))
        return 0
    if args:
        return 2
    # 诊断不能让真实门禁为等待 Windows Shell 返回而无限停住。
    try:
        worker = subprocess.run([sys.executable, "-B", str(Path(__file__).resolve()), "--collect"],
                                capture_output=True, encoding="utf-8", check=False, timeout=20)
    except subprocess.TimeoutExpired:
        print("读取回收站卷信息超时", file=sys.stderr)
        return 1
    sys.stdout.write(worker.stdout)
    sys.stderr.write(worker.stderr)
    return worker.returncode


if __name__ == "__main__":
    sys.stdout.reconfigure(encoding="utf-8")
    sys.stderr.reconfigure(encoding="utf-8")
    sys.exit(main())
