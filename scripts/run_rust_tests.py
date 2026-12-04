"""在独立临时根运行 Rust 测试，子进程退出后严格检查清理结果。

进程退出会释放测试全局查询表中的 SQLite 读快照，因此不依赖每个用例都能在
函数末尾删除仍被打开的文件。仅删除本次创建的目录，不扫描或清扫历史 Temp。
测试失败/中断时保留现场；清理失败同样返回非零，不把测试通过当作收尾成功。
"""

import os
from pathlib import Path
import subprocess
import sys
import tempfile

if __package__:
    from .windows_recycle_target import recycle_directory as _cleanup
else:
    from windows_recycle_target import recycle_directory as _cleanup


def run(command, *, cwd, temp_parent=None):
    parent = Path(temp_parent or tempfile.gettempdir()).resolve()
    root = Path(tempfile.mkdtemp(prefix="tokenscope-test-", dir=parent))
    env = dict(os.environ)
    env.update({key: str(root) for key in ("TMP", "TEMP", "TMPDIR")})
    print(f"[rust-tests] 本轮临时根：{root}", file=sys.stderr, flush=True)
    try:
        status = subprocess.run(command, cwd=cwd, env=env, check=False).returncode
    except KeyboardInterrupt:
        print(f"[rust-tests] 运行中断，保留临时根：{root}", file=sys.stderr)
        return 130
    except OSError as error:
        print(f"[rust-tests] 启动失败：{error}；保留临时根：{root}", file=sys.stderr)
        return 127
    if status != 0:
        print(f"[rust-tests] 测试退出码 {status}，保留临时根：{root}", file=sys.stderr)
        return status
    try:
        _cleanup(root, parent)
    except OSError as error:
        print(f"[rust-tests] 测试已通过但回收失败：{error}；保留现场：{root}",
              file=sys.stderr)
        return 1
    print(f"[rust-tests] 回收已核实（临时根已进入回收站）：{root}",
          file=sys.stderr, flush=True)
    return 0


def main(argv=None):
    for stream in (sys.stdout, sys.stderr):
        if hasattr(stream, "reconfigure"):
            stream.reconfigure(encoding="utf-8")
    command = list(sys.argv[1:] if argv is None else argv)
    if command[:1] == ["--"]:
        command.pop(0)
    if command[:2] != ["cargo", "test"]:
        print("用法：python -B scripts/run_rust_tests.py -- cargo test <原有参数>",
              file=sys.stderr)
        return 2
    return run(command, cwd=Path.cwd())


if __name__ == "__main__":
    sys.exit(main())
