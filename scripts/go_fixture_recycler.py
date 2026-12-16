"""单个 Go 测试进程的夹具回收。仅接受直接子目录名，管道关闭即退出。"""

from collections import Counter
import json
import os
from pathlib import Path
import re
import stat
import sys

from windows_recycle_target import directory_identity, recycle_directory


def _check_tree(root):
    reparse = stat.FILE_ATTRIBUTE_REPARSE_POINT
    # Inspect the synthetic tree without following reparse points first. Known
    # internal witnesses are safe to recycle together. Anything that could leave
    # this single fixture or recurse via a junction is diagnosed and preserved.
    ordinary = {root}
    linked = []
    hardlinks = []
    stack = [root]
    while stack:
        directory = stack.pop()
        with os.scandir(directory) as entries:
            for entry in entries:
                path = Path(entry.path)
                metadata = entry.stat(follow_symlinks=False)
                if metadata.st_file_attributes & reparse:
                    if metadata.st_reparse_tag == 0x80000023: # AF_UNIX is not a name redirect.
                        continue
                    if metadata.st_reparse_tag not in (0xA0000003, 0xA000000C): # junction or symlink
                        raise OSError(f"Unknown reparse tag under fixture: {path}")
                    raw = os.readlink(path)
                    if raw.startswith(("\\\\?\\", "\\??\\")):
                        raw = raw[4:]
                    target = Path(os.path.abspath(path.parent / raw))
                    linked.append((path, target))
                    continue
                ordinary.add(path)
                if stat.S_ISDIR(metadata.st_mode):
                    stack.append(path)
                else:
                    # DirEntry.stat on Windows can omit file id and link count.
                    full = os.stat(path, follow_symlinks=False)
                    if full.st_nlink > 1:
                        hardlinks.append((path, (full.st_dev, full.st_ino), full.st_nlink))
    for path, target in linked:
        if (target not in ordinary or target == root
                or any(other.is_relative_to(target) for other, _ in linked)):
            raise OSError(f"Refusing fixture link to an external, cyclic, or nested target: {path}")
    inside_counts = Counter(identity for _, identity, _ in hardlinks)
    for path, identity, count in hardlinks:
        if not identity[1] or inside_counts[identity] != count:
            raise OSError(f"Refusing fixture with hard-link peers outside this tree: {path}")


def serve(parent, requests, responses):
    parent_id = directory_identity(parent)
    tracked = {}
    for line in requests:
        request = line.rstrip("\r\n")
        reply = {"request": request, "ok": False}
        try:
            match = re.fullmatch(r"(track|recycle) (ts-go-[0-9]+)", request)
            if match is None:
                raise OSError("invalid fixture request")
            action, name = match.groups()
            root = parent / name
            if (not parent.is_absolute() or parent.resolve(strict=True) != parent
                    or parent_id != directory_identity(parent) or root.resolve(strict=True) != root):
                raise OSError(f"unsafe fixture path: {root}")
            identity = directory_identity(root)
            if action == "track":
                if name in tracked:
                    raise OSError(f"already tracked: {root}")
                tracked[name] = identity
            else:
                # 即使回收结果不确定，也不重复提交或在进程退出时清理。
                if tracked.pop(name, None) != identity:
                    raise OSError(f"unregistered or replaced fixture: {root}")
                _check_tree(root)
                recycle_directory(root, parent, expected_identity=identity)
            reply["ok"] = True
        except OSError as exc:
            reply["error"] = str(exc)
        print(json.dumps(reply), file=responses, flush=True)


if __name__ == "__main__":
    serve(Path(__file__).resolve(strict=True).parents[1] / ".tmp", sys.stdin, sys.stdout)
