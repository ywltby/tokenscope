"""回收原生验收驱动自动创建且已经释放的 Windows 临时根。"""

import os
from pathlib import Path
import re
import stat
import sys
import tempfile

from run_rust_tests import _cleanup


ROOT_NAME = re.compile(r"tokenscope-native-acceptance-workspace-monorepo-[a-z0-9-]+-[a-f0-9]{8}")


def recycle_native_root(root, parent, *, cleanup=_cleanup):
    """只接收本轮自动根的绝对路径，不跟随目录内任何链接或重解析点。"""
    if (not root.is_absolute() or root.parent != parent or not ROOT_NAME.fullmatch(root.name)
            or root.resolve() != root):
        raise OSError(f"拒绝回收非自动创建的验收临时根：{root}")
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
    cleanup(root, parent)


if __name__ == "__main__":
    if len(sys.argv) != 2:
        sys.exit("用法：python -B scripts/recycle_native_temp_root.py <本轮自动验收根>")
    sys.stderr.reconfigure(encoding="utf-8")
    try:
        base = Path(os.environ.get("TEMP") or tempfile.gettempdir()).resolve()
        recycle_native_root(Path(sys.argv[1]), base)
    except OSError as error:
        print(error, file=sys.stderr)
        sys.exit(1)
