"""校验发布版本和共同同意修订。当前产品只写 mygo.json 与 release-change.json。

历史版本按 Git ref 自身的布局读取。Go 的 mygo.json 优先，旧 Rust ref 只读
自身的核心或根 package manifest 与配套配置。坏的权威版本声明不能回退到旧布局。

安装包输入变更才要求应用版本递增。版本未变的非产品改动必须逐字节保留基线
的 release-change.json。共同同意修订可独立于发版与升级资产登记核验。
"""

from __future__ import annotations

import argparse
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile
import tomllib

from release_metadata import GO_MANIFEST, read_mygo_config, read_versions
import build_inputs

ROOT = Path(__file__).resolve().parent.parent
ZERO_VERSION = re.compile(r"0\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)")
CORE_MANIFEST = "crates/tokenscope-core/Cargo.toml"
SHELL_MANIFEST = "src-tauri/Cargo.toml"
LEGACY_MANIFEST = "Cargo.toml"
JSON_CONFIGS = ("frontend/package.json", "src-tauri/tauri.conf.json")
BUILD_INPUTS = "scripts/build-inputs.json"
LEGAL_DOCS = ("docs/privacy.md", "docs/terms.md")

# 不进入安装包的路径：文档、CI、脚本、测试装配与明确列出的仓库级配置。判断只看路径
# 形态；登记在 build-inputs.json 且被 default 构建消费的输入永远算产品。
NON_PRODUCT_PREFIXES = ("docs/", ".github/", ".githooks/", "scripts/",
                        "internal/e2e/", "cmd/native-acceptance/",
                        "frontend/scripts/", "src-tauri/tests/")
NON_PRODUCT_FILES = (".gitignore", ".gitattributes", ".editorconfig",
                     "release-change.json")
NON_PRODUCT_PATTERNS = (re.compile(r"^frontend/.+\.test\.(?:ts|mjs)$"),
                        re.compile(r"^crates/[^/]+/tests/.+"),
                        re.compile(r"^crates/[^/]+/examples/.+"),
                        re.compile(r"^.+_test\.go$"))


def git(root, *args):
    return subprocess.check_output(["git", "-C", str(root), *args],
                                   encoding="utf-8", stderr=subprocess.PIPE).strip()


def git_error_text(exc):
    detail = exc.stderr if exc.stderr is not None else exc.output
    if isinstance(detail, bytes):
        detail = detail.decode("utf-8", "replace")
    return (detail or "").strip()


def resolve(root, ref):
    if not isinstance(ref, str) or not ref or ref.startswith("-"):
        raise ValueError("版本基线引用非法")
    try:
        sha = git(root, "rev-parse", "--verify", "--end-of-options", ref + "^{commit}")
    except (subprocess.CalledProcessError, OSError) as exc:
        raise ValueError(f"版本基线引用无法解析：{ref}") from exc
    if not re.fullmatch(r"[0-9a-f]{40}", sha):
        raise ValueError("版本基线不是完整提交 SHA")
    return sha


def next_version(version, kind):
    match = ZERO_VERSION.fullmatch(version) if isinstance(version, str) else None
    if match is None or kind not in ("minor", "patch"):
        raise ValueError("只允许 0.x.y 与 minor/patch 递增")
    minor, patch = map(int, match.groups())
    return f"0.{minor + 1}.0" if kind == "minor" else f"0.{minor}.{patch + 1}"


def uniform(versions):
    if not versions or len(set(versions.values())) != 1:
        raise ValueError(f"应用版本不一致：{versions}")
    version = next(iter(versions.values()))
    next_version(version, "patch")  # 同时校验当前 0.x.y 策略。
    return version


def ref_has(root, sha, name):
    """该提交的树里是否存在该路径。

    不存在返回 False；Git 查询本身失败（非仓库、对象损坏、命令错误）抛
    ValueError——这与“该 ref 采用旧布局”是两件事，不能混淆后回退。
    """
    try:
        output = git(root, "ls-tree", "--name-only", sha, "--", name)
    except (subprocess.CalledProcessError, OSError) as exc:
        detail = git_error_text(exc) if isinstance(exc, subprocess.CalledProcessError) else str(exc)
        raise ValueError(f"读取历史版本布局失败：{detail or exc}") from exc
    return bool(output.strip())


def file_at(root, sha, name):
    try:
        return git(root, "show", f"{sha}:{name}")
    except (subprocess.CalledProcessError, OSError) as exc:
        detail = git_error_text(exc) if isinstance(exc, subprocess.CalledProcessError) else str(exc)
        raise ValueError(f"读取 {name}（{sha[:12]}）失败：{detail or exc}") from exc


def manifest_version(root, sha, name):
    try:
        data = tomllib.loads(file_at(root, sha, name))
    except tomllib.TOMLDecodeError as exc:
        raise ValueError(f"{name}（{sha[:12]}）的 TOML 无法解析") from exc
    package = data.get("package")
    if not isinstance(package, dict) or not isinstance(package.get("version"), str):
        raise ValueError(f"{name}（{sha[:12]}）缺少 package.version")
    return package["version"]


def json_version(root, sha, name):
    try:
        value = json.loads(file_at(root, sha, name))
    except json.JSONDecodeError as exc:
        raise ValueError(f"{name}（{sha[:12]}）的 JSON 无法解析") from exc
    if not isinstance(value, dict) or not isinstance(value.get("version"), str):
        raise ValueError(f"{name}（{sha[:12]}）缺少 version")
    return value["version"]


def historical_versions(root, ref):
    sha = resolve(root, ref)
    if ref_has(root, sha, GO_MANIFEST):
        config = read_mygo_config(file_at(root, sha, GO_MANIFEST), f"{GO_MANIFEST}（{sha[:12]}）")
        return sha, uniform({GO_MANIFEST: config["version"]})
    manifest = CORE_MANIFEST if ref_has(root, sha, CORE_MANIFEST) else LEGACY_MANIFEST
    versions = {manifest: manifest_version(root, sha, manifest),
                SHELL_MANIFEST: manifest_version(root, sha, SHELL_MANIFEST)}
    for name in JSON_CONFIGS:
        versions[name] = json_version(root, sha, name)
    return sha, uniform(versions)


def declaration(root):
    path = root / "release-change.json"
    if not path.is_file():
        raise ValueError("缺少本轮 release-change.json")
    value = json.loads(path.read_text(encoding="utf-8"))
    if (not isinstance(value, dict) or type(value.get("schema_version")) is not int
            or value["schema_version"] != 1 or value.get("kind") not in ("minor", "patch")
            or not isinstance(value.get("summary"), str) or not value["summary"].strip()
            or set(value) != {"schema_version", "kind", "summary"}):
        raise ValueError("版本声明必须包含 schema_version=1、minor/patch 和非空 summary")
    return value


def registration(manifest):
    """`build-inputs.json` 里被 default 构建消费的输入，按文件与目录分开。"""
    files, directories = set(), []
    for record in (*manifest["generated"], *manifest["manual"]):
        if not any(consumer.get("mode") == "default"
                   for consumer in record["consumers"]):
            continue
        path = str(record["path"]).strip("/")
        if record["kind"] == "directory":
            directories.append(path)
        elif record["kind"] == "file":
            files.add(path)
    return files, tuple(directories)


def is_registered(path, files, directories):
    if path in files:
        return True
    return any(path == directory or path.startswith(directory + "/")
               for directory in directories)


def is_non_product(path):
    # 任意目录的 Markdown 默认非产品，已登记的 default 构建输入优先于此规则。
    if path in NON_PRODUCT_FILES or path.endswith(".md"):
        return True
    if any(path.startswith(prefix) for prefix in NON_PRODUCT_PREFIXES):
        return True
    return any(pattern.fullmatch(path) for pattern in NON_PRODUCT_PATTERNS)


def release_relevant(paths, manifest):
    """返回这次改动里会进入安装包的路径，保持输入顺序并去重。

    只认 `build-inputs.json`：登记了 default 消费方的输入永远算产品（
    `docs/privacy.md` 会被编译进程序）；其余路径按明确的非产品清单排除，
    未知路径一律按产品处理。
    """
    files, directories = registration(manifest)
    relevant, seen = [], set()
    for raw in paths:
        path = str(raw).replace("\\", "/").strip("/")
        if not path or path in seen:
            continue
        seen.add(path)
        if is_registered(path, files, directories) or not is_non_product(path):
            relevant.append(path)
    return relevant


def build_manifest(root):
    return build_inputs.load_manifest(Path(root) / BUILD_INPUTS)


def changed_paths(root, base):
    """基线到 HEAD 的改动路径；重命名按删除 + 新增两条参与判断。

    `-z` 让 Git 原样输出路径，中文与空白路径不会被转义成引号形式。
    """
    raw = git(root, "diff", "--name-status", "--no-renames", "-z", f"{base}..HEAD")
    fields = raw.split("\0")
    return [fields[index + 1] for index in range(0, len(fields) - 1, 2)
            if fields[index]]


def declaration_text(root):
    with (Path(root) / "release-change.json").open(encoding="utf-8", newline="") as handle:
        return handle.read()


def file_text_at(root, sha, name):
    """不裁剪空白地读取该提交里的文件原文，供逐字节比较。"""
    try:
        output = subprocess.check_output(["git", "-C", str(root), "show", f"{sha}:{name}"],
                                         stderr=subprocess.PIPE)
    except (subprocess.CalledProcessError, OSError) as exc:
        detail = git_error_text(exc) if isinstance(exc, subprocess.CalledProcessError) else str(exc)
        raise ValueError(f"读取 {name}（{sha[:12]}）失败：{detail or exc}") from exc
    return output.decode("utf-8")


def declaration_text_at(root, sha):
    """基线提交里的声明原文；该提交没有声明时返回 None。"""
    if not ref_has(root, sha, "release-change.json"):
        return None
    return file_text_at(root, sha, "release-change.json")


def validate_consent_revision(root, sha, changed):
    """共同同意修订同时覆盖隐私政策和用户许可协议。"""
    from upgrade_baselines import read_current_privacy_revision, read_tag_privacy_revision

    baseline_revision = read_tag_privacy_revision(sha, root=root)
    if baseline_revision is None:
        if any(ref_has(root, sha, name) for name in LEGAL_DOCS):
            raise ValueError("协议基线缺少可识别的同意修订号")
        baseline_revision = 0
    current_revision = read_current_privacy_revision(root)
    if current_revision is None or current_revision <= baseline_revision:
        raise ValueError("用户协议更新时必须提高共同同意修订号")
    return {"base_sha": sha, "base_revision": baseline_revision, "revision": current_revision,
            "changed_legal_docs": list(changed)}


def check_consent_revision(root, base_ref, expected_base=None, expected=None):
    """只核验工作区法律原文与基线修订，不要求发版或基线资产登记。"""
    root = Path(root)
    sha = resolve(root, base_ref)
    changed = []
    for name in LEGAL_DOCS:
        old = file_text_at(root, sha, name) if ref_has(root, sha, name) else None
        try:
            with (root / name).open(encoding="utf-8", newline="") as handle:
                current = handle.read()
        except FileNotFoundError:
            current = None
        if old != current:
            changed.append(name)
    if not changed:
        raise ValueError("隐私政策或用户协议需要有实际正文变化，才能核验共同同意修订")
    result = validate_consent_revision(root, sha, changed)
    if expected_base is not None and result["base_revision"] != expected_base:
        raise ValueError(f"协议基线修订应为 {expected_base}，实际 {result['base_revision']}")
    if expected is not None and result["revision"] != expected:
        raise ValueError(f"当前协议修订应为 {expected}，实际 {result['revision']}")
    return result


def check(root, base_ref):
    root = Path(root)
    sha, previous = historical_versions(root, base_ref)
    current = uniform(read_versions(root))
    change = declaration(root)
    changed = changed_paths(root, sha)
    relevant = release_relevant(changed, build_manifest(root))
    legal_changes = [name for name in LEGAL_DOCS if name in changed]
    if legal_changes:
        validate_consent_revision(root, sha, legal_changes)
    expected = next_version(previous, change["kind"])
    if not relevant and current == previous:
        if declaration_text_at(root, sha) != declaration_text(root):
            raise ValueError("版本未变时 release-change.json 必须与基线逐字节一致")
        return {"version": current, "previous": previous, "kind": change["kind"],
                "base_sha": sha, "release": False}
    if current != expected:
        detail = ("；产品改动：" + "、".join(relevant[:3])
                  + (f" 等 {len(relevant)} 个" if len(relevant) > 3 else "")
                  if relevant else "")
        raise ValueError(f"版本应从 {previous} 按 {change['kind']} 升至 {expected}，"
                         f"实际 {current}{detail}")
    return {"version": current, "previous": previous, "kind": change["kind"],
            "base_sha": sha, "release": True}


def check_event(root, event, event_name):
    if event_name == "pull_request":
        if event.get("pull_request", {}).get("base", {}).get("ref") != "main":
            raise ValueError("版本门禁只接受目标 main 的 PR")
        git(root, "fetch", "--no-tags", "origin", "+refs/heads/main:refs/remotes/origin/main")
        base = resolve(root, "origin/main")
        ancestor = subprocess.run(["git", "-C", str(root), "merge-base", "--is-ancestor",
                                   base, "HEAD"], capture_output=True, check=False)
        if ancestor.returncode != 0:
            raise ValueError("main 已推进，当前被测提交未包含最新基线；请更新 PR 并重新检查")
    elif event_name == "push" and event.get("ref") == "refs/heads/main":
        base = event.get("before", "")
        if not re.fullmatch(r"[0-9a-f]{40}", base) or base == "0" * 40:
            raise ValueError("main push 缺少真实 before 提交")
    elif event_name == "push" and str(event.get("ref", "")).startswith("refs/tags/v"):
        current = uniform(read_versions(Path(root)))
        if event["ref"] != "refs/tags/v" + current:
            raise ValueError("版本标签与应用版本不一致")
        return {"version": current, "kind": "existing-tag", "release": True}
    else:
        raise ValueError("不支持的版本校验事件")
    return check(root, base)


def atomic_write(changes):
    """先暂存全部 UTF-8 内容；任一替换失败则恢复已替换文件，不留半次更新。"""
    originals = {}
    for path in changes:
        if path.exists():
            with path.open(encoding="utf-8", newline="") as fh:
                originals[path] = fh.read()
        else:
            originals[path] = None
    staged, committed = {}, []
    try:
        for path, text in changes.items():
            with tempfile.NamedTemporaryFile(mode="w", encoding="utf-8", newline="\n",
                                             dir=path.parent, prefix=".tokenscope-version-",
                                             delete=False) as fh:
                staged[path] = Path(fh.name)
                fh.write(text)
        for path, temporary in staged.items():
            os.replace(temporary, path)
            committed.append(path)
    except BaseException:
        for path in reversed(committed):
            original = originals[path]
            if original is None:
                path.unlink(missing_ok=True)
            else:
                with tempfile.NamedTemporaryFile(mode="w", encoding="utf-8", newline="",
                                                 dir=path.parent, prefix=".tokenscope-version-",
                                                 delete=False) as fh:
                    rollback = Path(fh.name)
                    fh.write(original)
                try:
                    os.replace(rollback, path)
                finally:
                    rollback.unlink(missing_ok=True)
        raise
    finally:
        for temporary in staged.values():
            temporary.unlink(missing_ok=True)


def bump(root, kind, base_ref="origin/main", summary="版本更新"):
    root = Path(root)
    _, previous = historical_versions(root, base_ref)
    path = root / GO_MANIFEST
    config = read_mygo_config(path.read_text(encoding="utf-8"))
    current = uniform({GO_MANIFEST: config["version"]})
    if current not in {previous, next_version(previous, "minor"), next_version(previous, "patch")}:
        raise ValueError("工作区版本偏离当前 main 基线，请先核对已有版本改动")
    version = next_version(previous, kind)
    if not isinstance(summary, str) or not summary.strip():
        raise ValueError("本轮版本摘要不能为空")
    config["version"] = version
    changes = {path: json.dumps(config, ensure_ascii=False, indent=2) + "\n"}
    changes[root / "release-change.json"] = json.dumps(
        {"schema_version": 1, "kind": kind, "summary": summary},
        ensure_ascii=False, indent=2) + "\n"
    atomic_write(changes)
    check(root, base_ref)
    return version


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    mode = parser.add_mutually_exclusive_group(required=True)
    mode.add_argument("--bump", choices=("minor", "patch"))
    mode.add_argument("--check", action="store_true")
    mode.add_argument("--check-consent-revision", action="store_true")
    parser.add_argument("--base-ref", default="origin/main")
    parser.add_argument("--summary", default="版本更新")
    parser.add_argument("--event-file", type=Path)
    parser.add_argument("--expect-base-revision", type=int)
    parser.add_argument("--expect-revision", type=int)
    args = parser.parse_args()
    if args.check_consent_revision and args.event_file:
        parser.error("--check-consent-revision 不使用 GitHub 事件")
    if not args.check_consent_revision and (
            args.expect_base_revision is not None or args.expect_revision is not None):
        parser.error("--expect-base-revision/--expect-revision 只用于 --check-consent-revision")
    try:
        if args.bump:
            result = {"version": bump(ROOT, args.bump, args.base_ref, args.summary)}
        elif args.check_consent_revision:
            result = check_consent_revision(ROOT, args.base_ref, args.expect_base_revision,
                                            args.expect_revision)
        elif args.event_file:
            result = check_event(ROOT, json.loads(args.event_file.read_text(encoding="utf-8")),
                                 os.environ.get("GITHUB_EVENT_NAME"))
        else:
            result = check(ROOT, args.base_ref)
        print(json.dumps(result, ensure_ascii=False, indent=2))
        return 0
    except (ValueError, OSError, KeyError, subprocess.CalledProcessError) as exc:
        print(f"版本校验失败：{exc}", file=sys.stderr)
        return 1


if __name__ == "__main__":
    sys.stdout.reconfigure(encoding="utf-8")
    sys.stderr.reconfigure(encoding="utf-8")
    sys.exit(main())
