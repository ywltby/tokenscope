"""用 Windows 回收站收尾工作流替身目录。"""
from contextlib import contextmanager
from pathlib import Path
import tempfile

try:
    from .windows_recycle_target import recycle_directory
except ImportError:
    from windows_recycle_target import recycle_directory


@contextmanager
def workflow_directory(prefix="tokenscope-workflow-"):
    parent = Path(tempfile.gettempdir()).resolve(strict=True)
    path = Path(tempfile.mkdtemp(prefix=prefix, dir=parent))
    try:
        yield path
    finally:
        recycle_directory(path, parent)
