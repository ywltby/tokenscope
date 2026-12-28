"""从 Go 的实际 EmbedFiles、MyGo 包装配置和 sqlc 输入生成版本化清单。"""

from __future__ import annotations

import argparse
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile

ROOT = Path(__file__).resolve().parent.parent
DEFAULT_MANIFEST = ROOT / "scripts" / "build-inputs.json"
SCHEMA_VERSION = 1
MODES = ("default", "acceptance")
KINDS = ("file", "directory")
GO_PACKAGE = "tokenscope-go"

class ManifestError(ValueError):
    """清单、记录或证据非法（区别于"文件不存在"）。"""


# ── 记录合并与 schema ───────────────────────────────────────────────


def merge_records(records):
    merged = {}
    for record in records:
        if not isinstance(record, dict):
            raise ManifestError(f"记录不是对象：{record!r}")
        path = record.get("path")
        kind = record.get("kind")
        if not isinstance(path, str) or not path:
            raise ManifestError(f"记录缺少 path：{record!r}")
        if kind not in KINDS:
            raise ManifestError(f"记录 kind 非法：{kind!r}")
        consumers = record.get("consumers")
        if not isinstance(consumers, list) or not consumers:
            raise ManifestError(f"记录缺少 consumers：{record!r}")
        entry = merged.setdefault((kind, path), set())
        for consumer in consumers:
            if not isinstance(consumer, dict):
                raise ManifestError(f"消费方不是对象：{consumer!r}")
            package, mode = consumer.get("package"), consumer.get("mode")
            if not isinstance(package, str) or not package:
                raise ManifestError(f"消费方缺少 package：{consumer!r}")
            if mode not in MODES:
                raise ManifestError(f"未知构建模式：{mode!r}")
            entry.add((package, mode))
    result = [
        {"path": path, "kind": kind,
         "consumers": [{"package": package, "mode": mode} for package, mode in sorted(pairs)]}
        for (kind, path), pairs in merged.items()
    ]
    result.sort(key=lambda record: (record["path"], record["kind"]))
    return result


def collect_records(inputs_by_consumer):
    """`{(package, mode): [输入, ...]}` → 稳定排序的清单记录。

    输入串以 `/` 结尾表示目录输入（保留目录类型），其余按文件登记。
    """
    records = []
    for (package, mode), paths in sorted(inputs_by_consumer.items()):
        if mode not in MODES:
            raise ManifestError(f"未知构建模式：{mode!r}")
        for raw in paths:
            if not isinstance(raw, str) or not raw.strip():
                raise ManifestError(f"输入路径非法：{raw!r}")
            path = raw.strip().rstrip("/")
            kind = "directory" if raw.strip().endswith("/") else "file"
            records.append({"path": path, "kind": kind,
                            "consumers": [{"package": package, "mode": mode}]})
    return merge_records(records)


def validate_manifest(value):
    if not isinstance(value, dict) or set(value) != {"schema_version", "generated", "manual"}:
        raise ManifestError("清单必须恰好包含 schema_version、generated、manual")
    if type(value["schema_version"]) is not int or value["schema_version"] != SCHEMA_VERSION:
        raise ManifestError("清单 schema_version 不受支持")
    for key in ("generated", "manual"):
        if not isinstance(value[key], list):
            raise ManifestError(f"清单 {key} 必须是数组")
    return {"schema_version": SCHEMA_VERSION,
            "generated": merge_records(value["generated"]),
            "manual": merge_records(value["manual"])}


def load_manifest(path):
    try:
        raw = Path(path).read_text(encoding="utf-8")
    except OSError as exc:
        raise ManifestError(f"构建输入清单不可读：{exc}") from exc
    try:
        value = json.loads(raw)
    except json.JSONDecodeError as exc:
        raise ManifestError(f"构建输入清单不是合法 JSON：{exc}") from exc
    return validate_manifest(value)


def render_manifest(value):
    return json.dumps(validate_manifest(value), ensure_ascii=False, indent=2) + "\n"


def write_manifest(path, value, *, atomic=True):
    """原子替换清单；生成失败时调用方不得走到这里，避免用空清单覆盖旧清单。"""
    text = render_manifest(value)
    path = Path(path)
    if not atomic:
        path.write_text(text, encoding="utf-8")
        return path
    with tempfile.NamedTemporaryFile(mode="w", encoding="utf-8", newline="\n",
                                     dir=path.parent, prefix=".build-inputs-",
                                     delete=False) as handle:
        temporary = Path(handle.name)
        handle.write(text)
    os.replace(temporary, path)
    return path


# ── CI workflow paths 覆盖校验 ──────────────────────────────────────


def _workflow_patterns(path):
    """提取 workflow `on.<event>.paths` 列表（含否定模式，保持顺序）。"""
    text = Path(path).read_text(encoding="utf-8")
    patterns = []
    inside = False
    indent = None
    for line in text.split("\n"):
        stripped = line.strip()
        if stripped == "paths:":
            inside = True
            indent = len(line) - len(line.lstrip())
            continue
        if inside:
            if not stripped:
                continue
            current = len(line) - len(line.lstrip())
            if current <= indent:
                inside = False
                continue
            if stripped.startswith("- "):
                patterns.append(stripped[2:].strip().strip("'\""))
            else:
                inside = False
    return patterns


def _pattern_matches(pattern, rel):
    if pattern == rel or pattern.rstrip("/") == rel:
        return True
    if pattern.endswith("/**"):
        return rel.startswith(pattern[:-3].rstrip("/") + "/")
    if pattern.endswith("**"):
        return rel.startswith(pattern[:-2])
    if pattern.endswith("*"):
        return rel.startswith(pattern[:-1]) if pattern.count("*") == 1 else False
    return False


def covers(patterns, rel):
    """按 GitHub paths 语义判断：后出现的匹配规则决定结果（含 `!` 否定）。"""
    decision = False
    for pattern in patterns:
        negate = pattern.startswith("!")
        candidate = pattern[1:] if negate else pattern
        if _pattern_matches(candidate, rel):
            decision = not negate
    return decision


def workflow_coverage(manifest_paths, workflow_files):
    """`workflow_files` 为 workflow 文件路径列表，返回 `{workflow: [未覆盖路径]}`。

    没有 `paths` 过滤的 workflow 视为"总是运行"，保守认为覆盖全部路径。"""
    missing = {}
    for workflow in workflow_files:
        patterns = _workflow_patterns(workflow)
        if not patterns:
            continue
        uncovered = sorted(rel for rel in manifest_paths if not covers(patterns, rel))
        if uncovered:
            missing[str(workflow)] = uncovered
    return missing


# ── CLI ─────────────────────────────────────────────────────────────


def go_list_objects(raw):
    """go list 发出连续 JSON 对象，不是 JSON 数组。"""
    decode = json.JSONDecoder()
    offset = 0
    while offset < len(raw):
        while offset < len(raw) and raw[offset].isspace():
            offset += 1
        if offset == len(raw):
            break
        try:
            value, offset = decode.raw_decode(raw, offset)
        except json.JSONDecodeError as exc:
            raise ManifestError(f"go list JSON 无效：{exc}") from exc
        if not isinstance(value, dict):
            raise ManifestError("go list JSON 项不是对象")
        yield value


def _go_list(root, *arguments):
    environment = {**os.environ, "GOOS": "windows", "GOARCH": "amd64", "CGO_ENABLED": "0",
                   "GOFLAGS": "-tags=mygo_nowebview", "GOWORK": "off"}
    cp = subprocess.run(["go", "list", "-json", *arguments], cwd=root, env=environment,
                        capture_output=True, encoding="utf-8", check=False)
    if cp.returncode:
        raise ManifestError(f"go list 失败：{cp.stderr.strip()}")
    return go_list_objects(cp.stdout)


def _inside(root, raw, *, directory=False, base=None):
    if not isinstance(raw, str) or not raw or Path(raw).is_absolute() or ".." in Path(raw).parts:
        raise ManifestError(f"输入不是仓库内的相对路径：{raw!r}")
    path = (base or root) / raw
    if not path.is_relative_to(root) or path.resolve(strict=True) != path:
        raise ManifestError(f"输入越界或经过链接：{path}")
    if (directory and not path.is_dir()) or (not directory and not path.is_file()):
        raise ManifestError(f"输入类型不一致：{path}")
    return path.relative_to(root).as_posix()


def _embedded(root, packages, fields):
    for package in packages:
        if not (package.get("Module") or {}).get("Main"):
            continue
        base = Path(package["Dir"])
        for field in fields:
            for filename in package.get(field, ()):
                yield _inside(root, filename, base=base)


def _sqlc_inputs(root):
    # 生成器配置当前以 YAML 标量声明 schema/queries。遇到新结构时明确失败，
    # 不能误把未识别的生成输入从清单或发布判断中删掉。
    config = (root / "sqlc.yaml").read_text(encoding="utf-8")
    declared = re.findall(r"(?m)^\s+(schema|queries):[^\S\n]*(.*)$", config)
    if {key for key, _ in declared} != {"schema", "queries"}:
        raise ManifestError("sqlc.yaml 必须登记 schema 与 queries")
    yield "sqlc.yaml"
    for key, item in declared:
        value = item.strip()
        if value.startswith(('"', '[')):
            value = json.loads(value)
        elif value.startswith("'") and value.endswith("'"):
            value = value[1:-1]
        values = value if isinstance(value, list) else [value]
        if not values or any(not isinstance(entry, str) or not entry for entry in values):
            raise ManifestError(f"无法解析 sqlc 的 {key} 路径：{item!r}")
        for entry in values:
            path = root / entry
            if path.is_dir():
                yield _inside(root, entry, directory=True) + "/"
            else:
                yield _inside(root, entry)


def _mygo_inputs(root):
    config = json.loads((root / "mygo.json").read_text(encoding="utf-8"))
    yield "mygo.json"
    yield _inside(root, config["icon"])
    yield _inside(root, config["windows"]["installerInclude"])
    yield _inside(root, "build/installer-license.nsh")
    yield _inside(root, "scripts/build_installer.ps1")
    # Upstream automatically sweeps this directory even when a file is not
    # embedded by Go or listed in mygo.json. Keep directory consumption so a
    # newly added Markdown resource is not misclassified as a pure doc change.
    if (root / "resources").exists():
        yield _inside(root, "resources", directory=True) + "/"
    for entry in config.get("resources", []):
        if (root / entry).is_dir():
            yield _inside(root, entry, directory=True) + "/"
        else:
            yield _inside(root, entry)
    catalog = config["i18n"]
    locale = _inside(root, catalog["dir"], directory=True)
    texts = sorted((root / locale).glob("*.json"))
    if not any(path.name == f'{catalog["source"]}.json' for path in texts):
        raise ManifestError("MyGo 主语言目录缺少源 JSON")
    for path in texts:
        yield _inside(root, path.relative_to(root).as_posix())


def _directory_inputs(root, relative):
    queue = [relative]
    while queue:
        directory = root / _inside(root, queue.pop(), directory=True)
        for entry in directory.iterdir():
            name = entry.relative_to(root).as_posix()
            if entry.is_dir():
                queue.append(name)
            else:
                yield _inside(root, name)


def collect_go_records(root):
    root = Path(root).resolve(strict=True)
    try:
        sql = set(_sqlc_inputs(root))
        default = set(_embedded(root, _go_list(root, "-deps", "./cmd/tokenscope"), ("EmbedFiles",)))
        acceptance = set(_embedded(root, _go_list(root, "-tags=mygo_nowebview,acceptance", "-test", "./..."),
                                    ("EmbedFiles", "TestEmbedFiles", "XTestEmbedFiles")))
        if not default or not acceptance:
            raise ManifestError("Go 普通或 acceptance 输入探测为空")
        # 测试专用嵌入不进入 default，包装输入也不假记为验收可执行文件的资源。
        return collect_records({(GO_PACKAGE, "default"): default | sql | set(_mygo_inputs(root)),
                                (GO_PACKAGE, "acceptance"): acceptance | sql})
    except (OSError, KeyError, TypeError, json.JSONDecodeError) as exc:
        raise ManifestError(f"Go 构建输入不可读：{exc}") from exc


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    mode = parser.add_mutually_exclusive_group(required=True)
    mode.add_argument("--update", action="store_true", help="重新生成并原子替换清单")
    mode.add_argument("--check", action="store_true", help="只比较，不修改清单")
    parser.add_argument("--manifest", type=Path, default=DEFAULT_MANIFEST)
    parser.add_argument("--evidence", type=Path)
    args = parser.parse_args()
    try:
        previous = load_manifest(args.manifest) if args.manifest.exists() or args.check else {"manual": []}
        active = {"schema_version": SCHEMA_VERSION, "generated": collect_go_records(ROOT),
                  "manual": previous["manual"]}
        for record in active["manual"]:
            path = record["path"]
            if any(c["package"] != GO_PACKAGE for c in record["consumers"]):
                raise ManifestError(f"人工输入消费方非法：{path}")
            if _inside(ROOT, path, directory=record["kind"] == "directory") != path:
                raise ManifestError(f"人工输入不是规范仓库相对路径：{path}")
        records = active["generated"] + active["manual"]
        pending = subprocess.run(["git", "ls-files", "--cached", "--others", "--exclude-standard", "-z"],
                                 cwd=ROOT, capture_output=True, check=True).stdout.decode("utf-8").split("\0")
        tracked = set(pending)
        active_files = set()
        for record in records:
            path = record["path"]
            found = set(_directory_inputs(ROOT, path)) if record["kind"] == "directory" else {path}
            untracked = found - tracked
            if not found or untracked:
                raise ManifestError(f"构建输入未纳入仓库：{', '.join(sorted(untracked)) or path}")
            active_files.update(found)
        install_workflow = ROOT / ".github" / "workflows" / "install-test.yml"
        uncovered = workflow_coverage(active_files, [install_workflow])
        if uncovered:
            raise ManifestError("安装工作流的 paths 遗漏构建输入：" + ", ".join(uncovered[str(install_workflow)]))
        if args.update:
            write_manifest(args.manifest, active)
        elif previous != validate_manifest(active):
            raise ManifestError("Go 构建输入已变更，请运行 --update 并提交清单")
        result = {"mode": "update" if args.update else "check", "records": len(records)}
        if args.evidence:
            args.evidence.mkdir(parents=True, exist_ok=True)
            (args.evidence / "go-build-inputs.json").write_text(render_manifest(active), encoding="utf-8", newline="\n")
        print(json.dumps(result, ensure_ascii=False, indent=2))
        return 0
    except (ManifestError, OSError, subprocess.CalledProcessError) as exc:
        print(f"构建输入清单失败：{exc}", file=sys.stderr)
        return 1


if __name__ == "__main__":
    sys.stdout.reconfigure(encoding="utf-8")
    sys.stderr.reconfigure(encoding="utf-8")
    sys.exit(main())
