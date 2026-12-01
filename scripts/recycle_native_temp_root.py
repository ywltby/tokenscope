"""回收原生验收驱动自动创建且已经释放的 Windows 临时根。"""

import os
from pathlib import Path
import re
import stat
import sys
import tempfile

from run_rust_tests import _cleanup
from windows_recycle_target import bind_recycle_target


ROOT_NAME = re.compile(r"tokenscope-native-(?:acceptance-workspace-monorepo-combo-)?[a-f0-9]{8}")
IDENTITY = re.compile(r"[0-9]+:[0-9]+:[0-9]+")


def recycle_native_root(root, parent, expected_identity, staging_name, *, cleanup=_cleanup):
    """只接收本轮自动根的绝对路径，不跟随目录内任何链接或重解析点。"""
    if (not root.is_absolute() or root.parent != parent or not ROOT_NAME.fullmatch(root.name)
            or root.resolve() != root):
        raise OSError(f"拒绝回收非自动创建的验收临时根：{root}")
    if not isinstance(expected_identity, str) or not IDENTITY.fullmatch(expected_identity):
        raise OSError("缺少有效的验收临时根身份，拒绝回收")

    def require_identity():
        info = root.lstat()
        # Node/libuv 的 Windows 卷序列号是 32 位，Python 可能返回完整 64 位。
        # 文件 ID 和创建时间则要精确匹配，始终用十进制字符串跨进程传递。
        birthtime = getattr(info, "st_birthtime_ns", None)
        actual = f"{info.st_dev & 0xffff_ffff}:{info.st_ino}:{birthtime}"
        if (not stat.S_ISDIR(info.st_mode) or not info.st_ino
                or getattr(info, "st_file_attributes", 0) & stat.FILE_ATTRIBUTE_REPARSE_POINT
                or root.resolve() != root or actual != expected_identity):
            raise OSError(f"验收临时根身份不符，拒绝回收：{root}")

    require_identity()
    stack = [root]
    while stack:
        path = stack.pop()
        info = path.lstat()
        if (stat.S_ISLNK(info.st_mode)
                or getattr(info, "st_file_attributes", 0) & stat.FILE_ATTRIBUTE_REPARSE_POINT):
            raise OSError(f"验收临时根含链接或重解析点，保留现场：{path}")
        if stat.S_ISDIR(info.st_mode):
            stack.extend(path.iterdir())
        elif path == root or not stat.S_ISREG(info.st_mode) or info.st_nlink != 1:
            raise OSError(f"验收临时根含非独立普通文件，保留现场：{path}")
    cleanup(
        root, parent,
        _bind_target=lambda: bind_recycle_target(root, parent, expected_identity, staging_name),
    )


if __name__ == "__main__":
    sys.stderr.reconfigure(encoding="utf-8")
    if len(sys.argv) != 4:
        sys.exit("用法：python -B scripts/recycle_native_temp_root.py <本轮自动验收根> <目录身份> <暂存名>")
    try:
        base = Path(os.environ.get("TEMP") or tempfile.gettempdir()).resolve()
        recycle_native_root(Path(sys.argv[1]), base, sys.argv[2], sys.argv[3])
    except OSError as error:
        print(error, file=sys.stderr)
        sys.exit(1)
