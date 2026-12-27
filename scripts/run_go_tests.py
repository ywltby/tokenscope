"""分别运行无 CGO、验收或竞态测试，只回收本轮创建的独占临时根。"""

import argparse
import ctypes
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile

from windows_recycle_target import directory_identity, recycle_directory

ROOT = Path(__file__).resolve().parent.parent


def test_command(*, race, acceptance, packages, environment):
    env = {**environment, "CGO_ENABLED": "1" if race else "0", "GOWORK": "off",
           "GOFLAGS": "-tags=mygo_nowebview" + (",acceptance" if acceptance else "")}
    for key in ("CODEBUDDY_CONFIG_DIR", "DSH_HOME", "MIMOCODE_HOME", "XDG_DATA_HOME", "MIMOCODE_DB", "OPENCODE_DB", "ZCODE_SESSION_DB_PATH", "ZCODE_SESSION_DB"):
        env.pop(key, None)
    # 重型竞态包并跑会在同卷回收锁和磁盘上排队。只限制包调度，
    # 保留包内并发、竞态检测与每个包原有的超时。
    return ["go", "test", *(["-race", "-p", "1"] if race else []), *packages], env


def real_user_profile():
    # CSIDL_PROFILE is resolved for the real Windows user, independently of
    # USERPROFILE and HOME supplied to later child processes.
    buffer = ctypes.create_unicode_buffer(260)
    if ctypes.windll.shell32.SHGetFolderPathW(None, 0x0028, None, 0, buffer) != 0:
        raise OSError("无法解析真实 Windows 用户目录")
    profile = Path(buffer.value)
    if not profile.is_absolute():
        raise OSError("Windows 返回的用户目录不是绝对路径")
    return profile.resolve(strict=True)


def configured_temp_parent():
    # tempfile.gettempdir() would write a probe while selecting a parent.
    # Validate the configured location before allowing any write there.
    raw = next((os.environ[key] for key in ("TMPDIR", "TEMP", "TMP") if os.environ.get(key)), "")
    candidate = Path(raw)
    if not candidate.is_absolute():
        raise OSError("请将 Windows TEMP 设为绝对路径")
    candidate = candidate.resolve()
    profile = real_user_profile()
    protected = [profile / part for part in (".tokenscope", ".claude", ".codex", ".cc-switch",
                                             ".workbuddy", ".workbuddy-ai", ".codebuddy", ".gemini", ".antigravity", ".zcode", ".dsh", ".qoder", ".qoder-cn", ".local/share/opencode", ".local/share/mimocode")]
    for name, child in (("MIMOCODE_HOME", "data"), ("XDG_DATA_HOME", "opencode"), ("XDG_DATA_HOME", "mimocode")):
        base = Path(os.environ.get(name, "").strip())
        if base.is_absolute():
            protected.append(base / child)
    dsh = os.environ.get("DSH_HOME", "").strip()
    if dsh == "~" or dsh.startswith(("~/", "~\\")):
        protected.append(profile / dsh[1:].lstrip("/\\"))
    elif Path(dsh).is_absolute():
        protected.append(Path(dsh))
    for key in ("CODEX_HOME", "CLAUDE_CONFIG_DIR", "CODEBUDDY_CONFIG_DIR",
                "ZCODE_SESSION_DB_PATH", "ZCODE_SESSION_DB", "OPENCODE_DB", "MIMOCODE_DB"):
        source = Path(os.environ.get(key, "").strip())
        if source.is_absolute():
            protected.append(source)
    if profile.is_relative_to(candidate) or any(candidate.is_relative_to(path.resolve()) for path in protected):
        raise OSError(f"Windows TEMP 指向用户数据或来源目录：{candidate}")
    if not str(candidate).isascii() or not candidate.is_dir():
        raise OSError(f"Windows TEMP 必须指向可供 GCC 使用的普通 ASCII 路径：{candidate}")
    return candidate


def new_sandbox():
    if os.name != "nt":
        raise OSError("Go 测试要求 Windows 回收站，没有永久删除后备路径")
    # MinGW's ld does not reliably decode a linker script path below a
    # non-ASCII checkout. Use the configured Windows Temp, never the repo.
    parent = configured_temp_parent()
    sandbox = Path(tempfile.mkdtemp(prefix="tokenscope-go-", dir=parent))
    for name in ("home", "local", "roaming"):
        (sandbox / name).mkdir()
    return parent, sandbox


def go_cache_paths(cwd, sandbox):
    # 保留工具链本身已经选择的缓存位置，避免把真实用户目录作为业务夹具，
    # 也不在改写 USERPROFILE 后为每个测试轮次重新下载模块。
    names = ("GOPATH", "GOMODCACHE", "GOCACHE", "GOENV")
    environment = {**os.environ, "GOFLAGS": "", "GOWORK": "off"}
    environment.update({key: str(sandbox) for key in ("TMP", "TEMP", "TMPDIR", "GOTMPDIR")})
    result = subprocess.run(["go", "env", "-json", *names], cwd=cwd, env=environment,
                            capture_output=True, encoding="utf-8", check=True)
    return json.loads(result.stdout)


def run(*, cwd, race, acceptance, packages=("./...",)):
    try:
        parent, sandbox = new_sandbox()
        identity = directory_identity(sandbox)
        tool_paths = go_cache_paths(cwd, sandbox)
    except (OSError, ValueError, subprocess.CalledProcessError) as exc:
        print(f"[go-tests] 无法准备隔离测试环境：{exc}", file=sys.stderr)
        return 2
    command, env = test_command(race=race, acceptance=acceptance, packages=packages,
                                environment={**os.environ, **tool_paths})
    # RecycledTempDir-based Go fixtures already have their own validated roots
    # and receipts. Keep the runner's process temporary files separate.
    env.update({key: str(sandbox) for key in ("TMP", "TEMP", "TMPDIR", "GOTMPDIR")})
    env.update({"HOME": str(sandbox / "home"), "USERPROFILE": str(sandbox / "home"),
                "LOCALAPPDATA": str(sandbox / "local"), "APPDATA": str(sandbox / "roaming")})
    print(f"[go-tests] CGO_ENABLED={env['CGO_ENABLED']} {env['GOFLAGS']}，临时根 {sandbox}",
          file=sys.stderr, flush=True)
    try:
        status = subprocess.run(command, cwd=cwd, env=env, check=False).returncode
    except KeyboardInterrupt:
        print(f"[go-tests] 测试中断，保留 {sandbox}", file=sys.stderr)
        return 130
    except OSError as exc:
        print(f"[go-tests] 启动失败，保留 {sandbox}：{exc}", file=sys.stderr)
        return 127
    if status:
        print(f"[go-tests] 测试退出码 {status}，保留 {sandbox}", file=sys.stderr)
        return status
    try:
        recycle_directory(sandbox, parent, expected_identity=identity)
    except OSError as exc:
        print(f"[go-tests] 回收失败：{exc}", file=sys.stderr)
        return 1
    print(f"[go-tests] Windows 回收站条目已核实：{sandbox}", file=sys.stderr, flush=True)
    return 0


def main(argv=None):
    for stream in (sys.stdout, sys.stderr):
        if hasattr(stream, "reconfigure"):
            stream.reconfigure(encoding="utf-8")
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--race", action="store_true")
    parser.add_argument("--acceptance", action="store_true")
    parser.add_argument("packages", nargs="*", default=["./..."])
    args = parser.parse_args(argv)
    if any(not item.startswith("./") or ".." in Path(item).parts for item in args.packages):
        parser.error("仅接受当前 Go 工作区内以 ./ 开头的包路径")
    return run(cwd=ROOT, race=args.race, acceptance=args.acceptance, packages=args.packages)


if __name__ == "__main__":
    sys.exit(main())
