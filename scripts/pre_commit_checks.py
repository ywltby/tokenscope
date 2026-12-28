"""从暂存区选择 Go、脚本与文档门禁。检查读取工作区时拒绝未暂存输入。"""

from __future__ import annotations

import argparse
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys

from build_inputs import ManifestError, go_list_objects, merge_records, validate_manifest

ROOT = Path(__file__).resolve().parent.parent
MANIFEST_PATH = "scripts/build-inputs.json"
MODE_FULL = "full"
MODE_SELECTED = "selected"
DOC_CHECK = "docs"
SCRIPTS_CHECK = "scripts-contracts"

# 门禁和构建配置变更要用完整规则检查自身，不能靠它们选择更少的检查放行。
FULL_TRIGGERS = (
    ".github/", ".githooks/", ".gitignore", MANIFEST_PATH, "go.mod", "go.sum", "go.work", "go.work.sum",
    "mygo.json", "sqlc.yaml", "build/installer.nsh", "build/installer-license.nsh",
    "scripts/build_installer.ps1", "release-change.json",
    "scripts/build_inputs.py", "scripts/test_build_inputs.py",
    "scripts/pre_commit_checks.py", "scripts/test_pre_commit_checks.py",
    "scripts/run_go_tests.py", "scripts/test_run_go_tests.py", "scripts/windows_recycle_target.py",
    "scripts/go_fixture_recycler.py",
    "scripts/check_staged_docs.py", "scripts/test_check_staged_docs.py",
)

GO_PATHS = ("go.mod", "go.sum", "go.work", "go.work.sum", "mygo.json", "sqlc.yaml",
            "cmd/", "internal/", "locales/", "resources/", "build/", "testdata/")
GO_CHECKS = ("go-fmt", "go-vet", "go-sqlc-diff", "go-i18n", "go-inputs", "go-build", "go-test", "go-race")
GO_RUNNER = ["python", "-B", "scripts/run_go_tests.py"]

CHECK_COMMANDS = {
    "go-fmt": [["gofmt", "-l"]],
    "go-vet": [["go", "vet", "./..."], ["go", "vet", "-tags=mygo_nowebview,acceptance", "./..."]],
    "go-sqlc-diff": [["go", "tool", "sqlc", "diff"]],
    "go-i18n": [["go", "tool", "mygo", "i18n", "check"]],
    "go-inputs": [["python", "-B", "scripts/build_inputs.py", "--check"]],
    "go-build": [["go", "build", "./..."], ["go", "build", "-tags=mygo_nowebview,acceptance", "./..."]],
    "go-test": [GO_RUNNER, [*GO_RUNNER, "--acceptance"]],
    "go-race": [[*GO_RUNNER, "--race"], [*GO_RUNNER, "--race", "--acceptance"]],
    SCRIPTS_CHECK: [
        ["python", "-B", "-m", "unittest", "discover", "-s", "scripts", "-p", "test_*.py"],
        ["pwsh", "-NoProfile", "-File", "scripts/check_powershell_syntax.ps1"],
        ["pwsh", "-NoProfile", "-File", "scripts/test_install_helpers.ps1"],
        ["pwsh", "-NoProfile", "-File", "scripts/test_upgrade_helpers.ps1"],
        ["pwsh", "-NoProfile", "-File", "scripts/test_native_window_action.ps1"],
        ["pwsh", "-NoProfile", "-File", "scripts/test_native_startup_dump.ps1"],
        ["pwsh", "-NoProfile", "-File", "scripts/test_read_tray_notification_area.ps1"],
    ],
    DOC_CHECK: [["python", "-B", "scripts/check_staged_docs.py"]],
}

FULL_CHECKS = (DOC_CHECK, SCRIPTS_CHECK, *GO_CHECKS)


class CheckError(ValueError):
    pass


def _in_scope(path, scope):
    if isinstance(scope, tuple):
        name, kind = scope
        return path == name or (kind == "directory" and path.startswith(name + "/"))
    return path.startswith(scope) if scope.endswith("/") else path == scope


def _matches(path, scopes):
    return any(_in_scope(path, scope) for scope in scopes)


def is_full_trigger(path):
    return _matches(path, FULL_TRIGGERS)


def _manifest_inputs(manifest):
    if not manifest:
        return []
    return [(entry["path"], entry["kind"]) for layer in ("generated", "manual")
            for entry in manifest.get(layer, [])]


def _classify_path(path, inputs, plan):
    if is_full_trigger(path):
        plan["mode"] = MODE_FULL
        plan["notes"].append(f"{path}：构建或门禁入口，完整模式")
        return ["full-trigger"]
    registered = _matches(path, inputs)
    is_go = path.endswith(".go") or _matches(path, GO_PATHS)
    doc = path.endswith(".md")
    if registered or is_go:
        plan["checks"].update(GO_CHECKS)
        if doc:
            plan["checks"].add(DOC_CHECK)
        return (["go"] if is_go else []) + (["manifest"] if registered else []) + (["doc"] if doc else [])
    if doc:
        plan["checks"].add(DOC_CHECK)
        return ["doc"]
    if path.startswith("scripts/") and path.endswith((".py", ".ps1")):
        plan["checks"].add(SCRIPTS_CHECK)
        return ["scripts"]
    plan["mode"] = MODE_FULL
    plan["fallback"].append(path)
    plan["notes"].append(f"{path}：未识别类别，完整模式兜底")
    return ["unrecognised"]


def classify(changes, *, manifest=None, unstaged=(), explain=False, force_full=False):
    plan = {"mode": MODE_SELECTED, "checks": set(), "triggers": {}, "notes": [],
            "fallback": [], "blocked": []}
    if not changes and not force_full:
        plan["checks"] = []
        return plan
    if force_full or manifest is None:
        plan["mode"] = MODE_FULL
        if manifest is None:
            plan["notes"].append("构建输入清单缺失或损坏：完整模式兜底")
    inputs = _manifest_inputs(manifest)
    for change in changes:
        for path in filter(None, (change.get("path"), change.get("old_path"))):
            reasons = _classify_path(path, inputs, plan)
            plan["triggers"].setdefault(path, []).extend(reasons)
        if str(change.get("status", ""))[:1] in ("D", "R"):
            plan["checks"].add(DOC_CHECK)
            plan["triggers"].setdefault(change["path"], []).append("deleted-or-renamed")
    if plan["mode"] == MODE_FULL:
        plan["checks"] = set(FULL_CHECKS)
    plan["checks"] = sorted(plan["checks"])
    plan["blocked"] = _blocked_inputs(plan["checks"], unstaged, manifest)
    return plan


def _blocked_inputs(checks, unstaged, manifest=None):
    # 文档检查只读 Git index。Go 与脚本读取工作区，因此它们的输入不能部分暂存。
    scopes = []
    go_selected = bool(set(checks).intersection(GO_CHECKS))
    if go_selected:
        scopes.extend((*GO_PATHS, MANIFEST_PATH, "scripts/build_inputs.py",
                       "scripts/run_go_tests.py", "scripts/windows_recycle_target.py",
                       "scripts/go_fixture_recycler.py"))
        scopes.extend(_manifest_inputs(manifest))
    if SCRIPTS_CHECK in checks:
        scopes.extend(("scripts/", ".github/", ".githooks/", "build/installer.nsh", "build/installer-license.nsh",
                       "mygo.json", "go.mod", "docs/privacy.md", "docs/terms.md"))
    return sorted({path for path in unstaged or ()
                   if (go_selected and path.endswith(".go")) or _matches(path, scopes)})


def expand_commands(checks):
    unknown = set(checks).difference(CHECK_COMMANDS)
    if unknown:
        raise CheckError(f"未知检查项：{', '.join(sorted(unknown))}")
    return [list(command) for group in FULL_CHECKS if group in checks for command in CHECK_COMMANDS[group]]


def manifest_index(root):
    """HEAD 与暂存区清单的并集；都不可用时返回 None（调用方完整兜底）。"""
    layers = []
    for spec in (f"HEAD:{MANIFEST_PATH}", f":{MANIFEST_PATH}"):
        result = subprocess.run(["git", "-C", str(root), "show", spec],
                                capture_output=True, check=False)
        if result.returncode != 0:
            continue
        try:
            value = json.loads(result.stdout.decode("utf-8"))
        except (json.JSONDecodeError, UnicodeDecodeError):
            return None
        try:
            layers.append(validate_manifest(value))
        except ManifestError:
            return None
    if not layers:
        return None
    merged = {"schema_version": 1, "generated": [], "manual": []}
    for layer in layers:
        merged["generated"].extend(layer["generated"])
        merged["manual"].extend(layer["manual"])
    return {"schema_version": 1,
            "generated": merge_records(merged["generated"]),
            "manual": merge_records(merged["manual"])}


def build_changes(root):
    """读取暂存区变更；Git 查询失败不能当作空提交。"""
    result = subprocess.run(["git", "-C", str(root), "diff", "--cached", "--name-status",
                             "-z", "--find-renames"], capture_output=True, check=False)
    if result.returncode != 0:
        raise CheckError("读取暂存区失败（git diff --cached），不能当作空提交")
    fields = [item.decode("utf-8") for item in result.stdout.split(b"\0") if item]
    changes, index = [], 0
    while index < len(fields):
        status = fields[index]
        if status[:1] in ("R", "C"):
            if index + 2 >= len(fields):
                raise CheckError("重命名记录不完整")
            changes.append({"status": "R", "path": fields[index + 2],
                            "old_path": fields[index + 1]})
            index += 3
            continue
        if index + 1 >= len(fields):
            raise CheckError("变更记录不完整")
        changes.append({"status": status[:1], "path": fields[index + 1], "old_path": None})
        index += 2
    return changes


def unstaged_paths(root):
    result = subprocess.run(["git", "-C", str(root), "diff", "--name-only", "-z"],
                            capture_output=True, check=False)
    if result.returncode != 0:
        raise CheckError("读取未暂存差异失败（git diff）")
    untracked = subprocess.run(["git", "-C", str(root), "ls-files", "--others",
                                "--exclude-standard", "-z"], capture_output=True, check=False)
    if untracked.returncode != 0:
        raise CheckError("读取未跟踪文件失败（git ls-files）")
    return sorted({item.decode("utf-8") for data in (result.stdout, untracked.stdout)
                   for item in data.split(b"\0") if item})


def unstaged_go_package_inputs(root):
    """拒绝被 Git 忽略、但会实际参加这四套 Go 检查的工作区源码。"""
    root = Path(root).resolve()
    try:
        listing = subprocess.run(["git", "ls-files", "--cached", "-z"], cwd=root,
                                 capture_output=True, check=True).stdout
        staged = set(listing.decode("utf-8").split("\0"))
        unexpected = set()
        fields = ("GoFiles", "CgoFiles", "TestGoFiles", "XTestGoFiles", "CFiles", "CXXFiles",
                  "MFiles", "HFiles", "FFiles", "SFiles", "SwigFiles", "SwigCXXFiles", "SysoFiles")
        for cgo in ("0", "1"):
            for tags in ("mygo_nowebview", "mygo_nowebview,acceptance"):
                env = {**os.environ, "GOOS": "windows", "GOARCH": "amd64", "GOWORK": "off",
                       "CGO_ENABLED": cgo, "GOFLAGS": f"-tags={tags}"}
                raw = subprocess.run(["go", "list", "-e", "-json", "./..."], cwd=root, env=env,
                                     capture_output=True, check=True).stdout
                for package in go_list_objects(raw.decode("utf-8")):
                    if not (package.get("Module") or {}).get("Main"):
                        continue
                    base = Path(package["Dir"])
                    for field in fields:
                        for filename in package.get(field, ()):
                            path = (base / filename).relative_to(root).as_posix()
                            if path not in staged:
                                unexpected.add(path)
        return sorted(unexpected)
    except (OSError, ValueError, KeyError, subprocess.CalledProcessError) as exc:
        raise CheckError(f"无法核对 Go 包的已暂存输入：{exc}") from exc


def run(commands, *, cwd, executor=None):
    """顺序执行；任一非零立即返回该退出码，后续命令不再运行。"""
    _configure_output()
    runner = executor or _execute
    for command in commands:
        status = runner(command, cwd)
        if status != 0:
            return status
    return 0


def _check_gofmt(executable, cwd):
    listing = subprocess.run(["git", "ls-files", "--cached", "-z", "--", "*.go"],
                             cwd=cwd, check=False, stdout=subprocess.PIPE)
    if listing.returncode != 0:
        return listing.returncode
    paths = ["./" + path for path in listing.stdout.decode("utf-8").split("\0") if path]
    # Git 给出明确的受检文件，避免递归进入构建产物。分批以限制 Windows 命令行长度。
    unformatted = False
    for start in range(0, len(paths), 64):
        result = subprocess.run([executable, "-l", *paths[start:start + 64]], cwd=cwd,
                                check=False, stdout=subprocess.PIPE)
        if result.returncode != 0:
            return result.returncode
        if result.stdout:
            print(result.stdout.decode("utf-8"), end="", flush=True)
            unformatted = True
    return int(unformatted)


def _execute(argv, cwd):
    print(f"[pre-commit] {' '.join(argv)}", flush=True)
    executable = shutil.which(argv[0])
    if executable is None:
        print(f"[pre-commit] 找不到可执行文件：{argv[0]}（拒绝在无验证的情况下提交）",
              file=sys.stderr)
        return 127
    if argv == ["gofmt", "-l"]:
        return _check_gofmt(executable, cwd)
    if argv[0] == "go":
        env = {**os.environ, "CGO_ENABLED": "0", "GOFLAGS": "-tags=mygo_nowebview", "GOWORK": "off"}
        return subprocess.run([executable, *argv[1:]], cwd=cwd, env=env, check=False).returncode
    return subprocess.run([executable, *argv[1:]], cwd=cwd, check=False).returncode


def _configure_output():
    """CLI 与导入调用共用 UTF-8 输出；保留无 reconfigure 的内存捕获流。"""
    for stream in (sys.stdout, sys.stderr):
        if hasattr(stream, "reconfigure"):
            stream.reconfigure(encoding="utf-8")


def main():
    _configure_output()
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--explain", action="store_true", help="只打印选中检查，不执行")
    parser.add_argument("--root", type=Path, default=ROOT)
    args = parser.parse_args()
    mode = os.environ.get("TOKENSCOPE_PRECOMMIT_MODE", "auto")
    if mode not in ("auto", "full"):
        print(f"[pre-commit] TOKENSCOPE_PRECOMMIT_MODE 非法：{mode}", file=sys.stderr)
        return 2
    try:
        changes = build_changes(args.root)
        plan = classify(changes, manifest=manifest_index(args.root),
                        unstaged=unstaged_paths(args.root), force_full=(mode == "full"))
        if not args.explain and set(plan["checks"]).intersection(GO_CHECKS):
            plan["blocked"] = sorted(set(plan["blocked"]) | set(unstaged_go_package_inputs(args.root)))
    except CheckError as exc:
        print(f"[pre-commit] 选择检查失败：{exc}", file=sys.stderr)
        return 2
    if not changes and mode != MODE_FULL:
        print("[pre-commit] 暂存区没有文件，无检查项")
        return 0
    print(f"[pre-commit] 模式={plan['mode']} 检查={'、'.join(plan['checks']) or '（无）'}")
    for path, reasons in sorted(plan["triggers"].items()):
        print(f"[pre-commit]   {path} ← {','.join(reasons)}")
    for note in plan["notes"]:
        print(f"[pre-commit] 说明：{note}")
    if plan["blocked"]:
        print("[pre-commit] 以下检查输入存在未暂存差异或尚未跟踪，请先处理后再提交：", file=sys.stderr)
        for path in plan["blocked"]:
            print(f"[pre-commit]   {path}", file=sys.stderr)
        if not args.explain:
            return 3
    if not plan["checks"]:
        return 0
    commands = expand_commands(plan["checks"])
    if not changes:
        # 干净检出时复查 HEAD 本次提交的文档与被删引用，仍由 index 提供目标树。
        doc_command = CHECK_COMMANDS[DOC_CHECK][0]
        commands = [
            [*command, "--base-ref", "HEAD^"] if command == doc_command else command
            for command in commands
        ]
    if args.explain:
        print(f"[pre-commit] 选中 {len(commands)} 条命令：")
        for command in commands:
            print(" ".join(command))
        return 0
    status = run(commands, cwd=args.root)
    if status != 0:
        print(f"[pre-commit] 检查失败，退出码 {status}", file=sys.stderr)
    return status


if __name__ == "__main__":
    sys.exit(main())
