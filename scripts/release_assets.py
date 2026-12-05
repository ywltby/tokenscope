"""校验构建资产；历史发布复用原始字节，新发布只在草稿中上传且不覆盖版本。"""

from __future__ import annotations

import argparse
import base64
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tempfile
import time
from urllib.error import HTTPError
from urllib.request import urlopen
from urllib.parse import quote

from bump_version import declaration, historical_versions, resolve, uniform
from release_metadata import read_versions
from run_go_tests import configured_temp_parent
from windows_recycle_target import recycle_directory

ROOT = Path(__file__).resolve().parent.parent
HASH = re.compile(r"[0-9a-f]{64}")
GO_ENTRY = "github.com/ywltby/tokenscope/cmd/tokenscope"
LEGACY_VERSION = "0.1.0"
PERSISTENT_KEYS = ("cache_schema", "history_schema", "parser_revision",
                   "identity_revision", "pricing_index", "settings_format")


def digest(path):
    with Path(path).open("rb") as fh:
        return hashlib.file_digest(fh, "sha256").hexdigest()


def safe_name(name):
    if (not isinstance(name, str) or not name or name in (".", "..")
            or any(c in name for c in "/\\:\r\n") or name != name.strip()):
        raise ValueError(f"资产文件名非法：{name!r}")
    return name


def installer_name(version):
    uniform({"installer": version})
    return f"tokenscope-setup-{version}-amd64.exe"


def load_registry(path=None):
    """登记表读取与校验只有一份实现（scripts/upgrade_baselines.py）。"""
    from upgrade_baselines import REGISTRY, load_registry as load
    return load(path or REGISTRY)


def entry_of(registry, version):
    from upgrade_baselines import entry_of as lookup
    return lookup(registry, version)


def published_entry(registry, version):
    from upgrade_baselines import published_entry as lookup
    return lookup(registry, version)


def installer_of(entry):
    from upgrade_baselines import installer_asset

    installer = installer_asset(entry)
    if installer is None:
        raise ValueError(f"登记版本没有安装包：{entry['version']}")
    return installer


def download_entry(entry, directory):
    """按登记表原样复用历史发布字节：文件名、地址与 SHA256 都取自登记值。

    下载对网关瞬断（HTTP 502/503/504、TLS/连接类 OSError）有限重试：
    504 Gateway Timeout 是网关抖动而非服务端明确答复，CI 一次升级矩阵里
    多个作业同时拉资产时容易成批触发（2026-11-08 实测）。SHA256 逐字节
    校验保证重试不会引入坏数据。
    """
    directory = Path(directory)
    directory.mkdir(parents=True, exist_ok=True)
    attempts = 3
    paths = []
    for asset in entry["assets"]:
        path = directory / safe_name(asset["name"])
        if not path.is_file() or digest(path) != asset["sha256"]:
            temporary = path.with_name(path.name + ".download")
            try:
                for attempt in range(1, attempts + 1):
                    try:
                        with urlopen(asset["url"], timeout=180) as response, temporary.open("wb") as fh:
                            while chunk := response.read(1024 * 1024):
                                fh.write(chunk)
                        break
                    except HTTPError as exc:
                        if exc.code in (502, 503, 504) and attempt < attempts:
                            time.sleep(attempt)
                            continue
                        raise
                    except OSError:
                        if attempt < attempts:
                            time.sleep(attempt)
                            continue
                        raise
                if digest(temporary) != asset["sha256"]:
                    raise ValueError(f"旧资产 SHA256 不一致，拒绝使用：{path.name}")
                os.replace(temporary, path)
            finally:
                temporary.unlink(missing_ok=True)
        paths.append(path)
    return paths


def write_checksums(directory, paths):
    paths = list(paths)
    if len({safe_name(p.name) for p in paths}) != len(paths):
        raise ValueError("重复的校验和文件名")
    text = "".join(f"{digest(path)}  {path.name}\n" for path in paths)
    with (Path(directory) / "SHA256SUMS.txt").open("w", encoding="utf-8", newline="\n") as fh:
        fh.write(text)


def validate_persistent_format(value):
    if not isinstance(value, dict) or set(value) != set(PERSISTENT_KEYS):
        raise ValueError("构建元数据必须带六项持久格式指纹")
    for key, item in value.items():
        if not isinstance(item, str) or not item.strip() or item != item.strip():
            raise ValueError(f"持久格式指纹取值非法：{key}")


def read_persistent_format(path):
    value = json.loads(Path(path).read_text(encoding="utf-8"))
    validate_persistent_format(value)
    return {key: value[key] for key in PERSISTENT_KEYS}


def print_persistent_format(output, command=None, root=ROOT):
    """执行 Go 入口，把真实常量输出的六项指纹写成构建输入。"""
    command = command or ["go", "run", "./cmd/print-persistent-formats"]
    try:
        result = subprocess.run(command, cwd=str(root), capture_output=True,
                                encoding="utf-8", check=False, env={**os.environ, "CGO_ENABLED": "0"})
    except FileNotFoundError as exc:
        raise RuntimeError("找不到 go：先把 Go 工具链加入 PATH 再重试") from exc
    if result.returncode:
        raise RuntimeError(f"Go 持久格式指纹程序失败：{result.stderr.strip()}")
    lines = [line for line in result.stdout.splitlines() if line.strip()]
    if not lines:
        raise ValueError("Go 持久格式指纹程序没有输出")
    value = json.loads(lines[-1])
    validate_persistent_format(value)
    payload = {key: value[key] for key in PERSISTENT_KEYS}
    Path(output).write_text(json.dumps(payload, ensure_ascii=False, indent=2) + "\n",
                            encoding="utf-8", newline="\n")
    return payload


def verify_current(directory, commit, version):
    directory = Path(directory)
    name = installer_name(version)
    installers = [path.name for path in directory.iterdir() if path.suffix.lower() == ".exe"]
    if installers != [name] or not (directory / name).is_file() or (directory / name).is_symlink():
        raise ValueError(f"必须有且只有一个当前 MyGo 安装包：{name}")
    expected = {name, "build-metadata.json"}
    hashes = {}
    for line in (directory / "SHA256SUMS.txt").read_text(encoding="utf-8").splitlines():
        match = re.fullmatch(r"([0-9a-f]{64})  (.+)", line)
        if match is None:
            raise ValueError("SHA256SUMS 格式非法")
        filename = safe_name(match[2])
        if filename in hashes:
            raise ValueError("SHA256SUMS 文件名重复")
        hashes[filename] = match[1]
    if set(hashes) != expected:
        raise ValueError("SHA256SUMS 必须覆盖安装包和构建元数据，不能有额外条目")
    for filename, expected_hash in hashes.items():
        if digest(directory / filename) != expected_hash:
            raise ValueError(f"资产 SHA256 不一致：{filename}")
    metadata = json.loads((directory / "build-metadata.json").read_text(encoding="utf-8"))
    if (not isinstance(metadata, dict) or metadata.get("schema_version") != 2
            or metadata.get("commit") != commit
            or not re.fullmatch(r"[0-9a-f]{40}", commit)
            or metadata.get("version") != version
            or any(not isinstance(metadata.get(key), str) or not HASH.fullmatch(metadata[key])
                   for key in ("executable_sha256", "unbundled_executable_sha256"))):
        raise ValueError("构建元数据与被测来源、版本或 exe 哈希不一致")
    if metadata.get("installer_name") != name or metadata.get("installer_sha256") != hashes[name]:
        raise ValueError("安装包文件名或 SHA256 与构建元数据不一致")
    validate_persistent_format(metadata.get("persistent_format"))
    return metadata


def verify_packaged_source(executable, commit):
    """只读已解包主程序的 Go 构建信息，不启动程序。"""
    result = subprocess.run(["go", "version", "-m", "-json", str(executable)],
                            capture_output=True, encoding="utf-8", check=False)
    if result.returncode:
        raise ValueError(f"无法读取包内 Go 构建信息：{result.stderr.strip()}")
    try:
        build = json.loads(result.stdout)
    except json.JSONDecodeError as exc:
        raise ValueError("包内主程序缺少可读的 Go 构建信息") from exc
    if not isinstance(build, dict) or build.get("Path") != GO_ENTRY:
        raise ValueError("包内主程序不是 TokenScope Go 入口")
    settings = build.get("Settings")
    if not isinstance(settings, list):
        raise ValueError("包内主程序缺少 vcs.revision 和 vcs.modified")
    for key, expected in (("vcs.revision", commit), ("vcs.modified", "false")):
        values = [item.get("Value") for item in settings
                  if isinstance(item, dict) and item.get("Key") == key]
        if values != [expected]:
            raise ValueError(f"包内主程序 {key} 必须唯一且等于 {expected}，实得 {values!r}")


def build_metadata(executable, commit, output, persistent_format, root=ROOT, *, installer):
    if resolve(root, "HEAD") != commit:
        raise ValueError("构建来源 SHA 与实际 checkout 不一致")
    validate_persistent_format(persistent_format)
    version = uniform(read_versions(Path(root)))
    installer = Path(installer)
    if installer.name != installer_name(version):
        raise ValueError("安装包文件名与 mygo.json 版本或 amd64 架构不一致")
    installer_hash = digest(installer)
    parent = configured_temp_parent()
    temporary = Path(tempfile.mkdtemp(prefix="tokenscope-nsis-payload-", dir=parent))
    try:
        # 来源及 SHA 均取 NSIS 实际载荷，不使用未打包的 exe 代替。
        packaged = extract_payload(installer, temporary, name="tokenscope.exe")
        verify_packaged_source(packaged, commit)
        payload_hash = digest(packaged)
        if digest(installer) != installer_hash:
            raise ValueError("安装包在读取 NSIS 主程序时发生变化")
    except (ValueError, OSError, RuntimeError) as exc:
        raise ValueError(f"{exc}，保留提取现场：{temporary}") from exc
    # 只有来源校验和回收站收据均通过，才写可用于发布的元数据。
    recycle_directory(temporary, parent)
    payload = {"schema_version": 2, "commit": commit,
               "version": version,
               "installer_name": installer.name,
               "installer_sha256": installer_hash,
               "executable_sha256": payload_hash,
               "unbundled_executable_sha256": digest(executable),
               "persistent_format": {key: persistent_format[key] for key in PERSISTENT_KEYS}}
    Path(output).write_text(json.dumps(payload, ensure_ascii=False, indent=2) + "\n",
                            encoding="utf-8", newline="\n")
    return payload


def extract_payload(installer, directory, name="tokenscope.exe", command=None):
    """只读 NSIS 容器，提取唯一根目录主程序；不执行安装器或载荷。"""
    safe_name(name)
    command = command or shutil.which("7z") or shutil.which("7z.exe")
    if command is None:
        bundled = Path(os.environ.get("ProgramFiles", "C:/Program Files")) / "7-Zip/7z.exe"
        if not bundled.is_file():
            raise RuntimeError("缺少 7-Zip，不能核对 NSIS 实际主程序载荷")
        command = str(bundled)
    directory = Path(directory)
    directory.mkdir(parents=True, exist_ok=True)
    if any(directory.iterdir()):
        raise ValueError("主程序提取目录必须为空")

    def run(*args):
        result = subprocess.run([command, *args], capture_output=True,
                                encoding="utf-8-sig", check=False)
        if result.returncode:
            raise RuntimeError(f"NSIS 载荷读取失败：{result.stderr.strip()}")
        return result.stdout

    listing = run("l", "-slt", "-ba", "-sccUTF-8", "-r-", str(installer), name)
    paths = [line[7:] for line in listing.splitlines() if line.startswith("Path = ")]
    if paths != [name]:
        raise ValueError("NSIS 必须包含唯一根目录主程序，拒绝缺失、重复或嵌套路径")
    run("x", "-y", "-sccUTF-8", "-r-", "-o" + str(directory), str(installer), name)
    payload = directory / name
    if (payload.is_symlink() or not payload.is_file() or not payload.stat().st_size
            or not payload.resolve().is_relative_to(directory.resolve())):
        raise ValueError("NSIS 主程序没有被完整提取到临时目录")
    return payload


def collect(bundle, executable, directory, commit, version, persistent_format=None, root=ROOT):
    if persistent_format is None:
        raise ValueError("收集构建产物前必须先生成持久格式指纹")
    filename = installer_name(version)
    installer = Path(bundle) / filename
    if not installer.is_file():
        raise ValueError(f"当前版本安装包不存在：{installer.name}")
    directory = Path(directory)
    directory.mkdir(parents=True, exist_ok=True)
    if any(directory.iterdir()):
        raise ValueError("当前产物目录必须为空，拒绝混入旧产物")
    target = directory / filename
    shutil.copyfile(installer, target)
    metadata = directory / "build-metadata.json"
    build_metadata(executable, commit, metadata, read_persistent_format(persistent_format),
                   root=root, installer=target)
    write_checksums(directory, [target, metadata])
    return verify_current(directory, commit, version)


def compare_assets(release, expected, complete):
    actual = {}
    for asset in release.get("assets", []):
        name = safe_name(asset.get("name"))
        if name in actual:
            raise ValueError("远端资产名重复")
        actual[name] = asset.get("digest")
    if any(name not in expected or value != expected[name] for name, value in actual.items()):
        raise ValueError("已有远端资产与本次来源不一致，拒绝覆盖")
    if complete and actual != expected:
        raise ValueError("远端资产不完整")


def publish_immutable(github, tag, commit, paths, notes):
    paths = list(paths)
    expected = {safe_name(p.name): "sha256:" + digest(p) for p in paths}
    if len(expected) != len(paths):
        raise ValueError("发布资产名称重复")
    tag_commit = github.get_tag(tag)
    release = github.get_release(tag)
    if tag_commit is not None and tag_commit != commit:
        raise ValueError("已有版本标签指向另一提交，拒绝移动")
    if release is not None:
        # tag 已存在时 target_commitish 是被忽略的创建提示；真实来源以
        # tag 解引用的 commit + 固定资产哈希判断，不拿分支提示替代来源。
        if tag_commit is None:
            raise ValueError("已有发布记录缺少固定版本标签，拒绝猜测来源")
        compare_assets(release, expected, complete=not release["draft"])
        if not release["draft"]:
            if tag_commit is None:
                raise ValueError("已发布版本缺少对应标签")
            return
    if tag_commit is None:
        github.create_tag(tag, commit)
    if release is None:
        github.create_draft(tag, commit, notes)
    github.upload(tag, paths)
    release = github.get_release(tag)
    if (release is None or not release.get("draft")
            or github.get_tag(tag) != commit):
        raise ValueError("上传后发布身份改变")
    compare_assets(release, expected, complete=True)
    github.publish(tag)
    release = github.get_release(tag)
    if release is None or release.get("draft") or github.get_tag(tag) != commit:
        raise ValueError("公开发布未完成或标签身份改变")
    compare_assets(release, expected, complete=True)


class Github:
    def __init__(self, repository):
        if not re.fullmatch(r"[\w.-]+/[\w.-]+", repository):
            raise ValueError("仓库名称非法")
        self.repository = repository
        self.api = "repos/" + repository
        self.release_ids = {}

    def run(self, *args, optional=False):
        result = subprocess.run(["gh", *args], capture_output=True, encoding="utf-8", check=False)
        if result.returncode:
            if optional and "HTTP 404" in result.stderr:
                return None
            raise RuntimeError(f"GitHub 操作失败：{result.stderr.strip()}")
        return result.stdout

    def get_tag(self, tag):
        result = self.run("api", f"{self.api}/git/ref/tags/{tag}", optional=True)
        if result is None:
            return None
        # /commits 将 annotated/lightweight tag 都解引用到实际提交。
        return json.loads(self.run("api", f"{self.api}/commits/{tag}"))["sha"]

    def get_release(self, tag):
        if tag in self.release_ids:
            release = json.loads(self.run("api", f"{self.api}/releases/{self.release_ids[tag]}"))
            return self.remember_release(tag, release)
        result = self.run("api", f"{self.api}/releases/tags/{tag}", optional=True)
        if result is not None:
            return self.remember_release(tag, json.loads(result))
        # by-tag 文档只保证已发布版本；认证的 list 接口可读取本仓草稿。
        page = 1
        while True:
            releases = json.loads(self.run("api", f"{self.api}/releases?per_page=100&page={page}"))
            for release in releases:
                if release.get("tag_name") == tag:
                    return self.remember_release(tag, release)
            if len(releases) < 100:
                return None
            page += 1

    def remember_release(self, tag, release):
        if (not isinstance(release, dict) or release.get("tag_name") != tag
                or type(release.get("id")) is not int or release["id"] <= 0):
            raise ValueError("GitHub Release 身份与目标标签不一致")
        known = self.release_ids.get(tag)
        if known is not None and known != release["id"]:
            raise ValueError("GitHub Release ID 在本次发布中改变")
        self.release_ids[tag] = release["id"]
        return release

    def create_tag(self, tag, sha):
        self.run("api", "--method", "POST", f"{self.api}/git/refs",
                 "-f", "ref=refs/tags/" + tag, "-f", "sha=" + sha)

    def create_draft(self, tag, sha, notes):
        if self.get_tag(tag) != sha:
            raise ValueError("草稿创建前固定标签身份改变")
        with tempfile.TemporaryDirectory(prefix="tokenscope-release-notes-") as temporary:
            path = Path(temporary) / "release.json"
            path.write_text(json.dumps({"tag_name": tag, "target_commitish": "main",
                            "name": "TokenScope " + tag, "body": notes, "draft": True,
                            "prerelease": True, "make_latest": "false"}, ensure_ascii=False), encoding="utf-8")
            created = json.loads(self.run("api", "--method", "POST", f"{self.api}/releases",
                                         "--input", str(path)))
            if created.get("draft") is not True:
                raise ValueError("GitHub 未按请求创建发布草稿")
            self.remember_release(tag, created)

    def upload(self, tag, paths):
        release = self.get_release(tag)
        if release is None or release.get("draft") is not True:
            raise ValueError("只允许向身份已确认的草稿上传资产")
        existing = {a["name"] for a in release["assets"]}
        for path in paths:
            if path.name in existing:
                continue
            endpoint = (f"https://uploads.github.com/{self.api}/releases/{release['id']}/assets"
                        "?name=" + quote(safe_name(path.name), safe=""))
            uploaded = json.loads(self.run("api", "--method", "POST", endpoint,
                                          "-H", "Content-Type: application/octet-stream",
                                          "--input", str(path)))
            if uploaded.get("name") != path.name or uploaded.get("digest") != "sha256:" + digest(path):
                raise ValueError("GitHub 上传响应中的资产身份或 SHA256 不一致")

    def publish(self, tag):
        release = self.get_release(tag)
        if release is None or release.get("draft") is not True:
            raise ValueError("只允许公开已确认身份的草稿")
        self.run("api", "--method", "PATCH", f"{self.api}/releases/{release['id']}",
                 "-F", "draft=false", "-F", "prerelease=true", "-f", "make_latest=false")


def latest_main_registry(github, path="scripts/fixtures/upgrade_baselines.json"):
    """发布前读**最新 main 固定 SHA** 下的登记表：撤回发生在工作流检出之后也要拦住。

    工作流检出的是发布提交，工作区里的登记表可能已经落后于 main；只有按 main
    的当前提交读取并校验，撤回保护才成立。读取失败一律阻断发布。
    """
    ref = json.loads(github.run("api", f"{github.api}/git/ref/heads/main"))
    sha = ((ref or {}).get("object") or {}).get("sha")
    if not isinstance(sha, str) or re.fullmatch(r"[0-9a-f]{40}", sha) is None:
        raise ValueError("最新 main 的提交身份非法，拒绝发布")
    payload = json.loads(github.run("api", f"{github.api}/contents/{path}?ref={sha}"))
    if (not isinstance(payload, dict) or payload.get("encoding") != "base64"
            or not isinstance(payload.get("content"), str) or not payload["content"].strip()):
        raise ValueError("最新 main 的登记表读取失败：内容缺失，拒绝发布")
    try:
        # GitHub 的 contents 响应按行折行，解码前先去掉所有空白。
        content = "".join(payload["content"].split())
        text = base64.b64decode(content, validate=True).decode("utf-8")
    except (ValueError, UnicodeDecodeError) as exc:
        raise ValueError(f"最新 main 的登记表不是合法 UTF-8/Base64：{exc}") from exc
    from upgrade_baselines import parse_registry
    return parse_registry(text, source=f"main@{sha}:{path}")


def assert_publishable(registry, version):
    """撤回的版本不再进入发布：本次将创建的任一版本都会被拒绝。"""
    refused = [entry["version"] for entry in registry["entries"]
               if entry["status"] == "withdrawn" and entry["version"] in (LEGACY_VERSION, version)]
    if refused:
        raise ValueError(f"最新 main 的登记表把 {refused} 标为 withdrawn：拒绝发布")


def publish(directory, commit, version):
    metadata = verify_current(directory, commit, version)
    directory = Path(directory)
    provenance = directory / "provenance.sigstore.json"
    if not provenance.is_file() or not provenance.stat().st_size:
        raise ValueError("当前资产缺少 Sigstore 来源证明")
    github = Github(os.environ["GITHUB_REPOSITORY"])
    registry = latest_main_registry(github)
    assert_publishable(registry, version)
    legacy = published_entry(registry, LEGACY_VERSION)
    _, historical = historical_versions(ROOT, legacy["commit"])
    if historical != legacy["version"]:
        raise ValueError("历史提交的四份版本配置不一致")
    subprocess.run(["git", "-C", str(ROOT), "merge-base", "--is-ancestor",
                    legacy["commit"], commit], check=True)
    github = Github(os.environ["GITHUB_REPOSITORY"])
    with tempfile.TemporaryDirectory(prefix="tokenscope-history-release-") as temporary:
        old_paths = download_entry(legacy, temporary)
        old_notes = (f"历史版本身份回补：{legacy['version']}。\n\n"
                     f"Source commit: {legacy['commit']}\n"
                     f"Original release: {legacy['origin_release']}\n\n"
                     "复用原安装包、校验和与来源证明的相同字节和原文件名，未重新构建。\n"
                     "沿用原发布时的验收边界；当前版本的升级证据在后续 Release 中记录。\n")
        publish_immutable(github, legacy["tag"], legacy["commit"], old_paths, old_notes)
    paths = [directory / metadata["installer_name"], directory / "SHA256SUMS.txt",
             directory / "build-metadata.json", provenance]
    notes = (f"TokenScope {version}\n\n{declaration(ROOT)['summary']}\n\nSource commit: {commit}\n"
             f"Build and checks: {os.environ.get('GITHUB_SERVER_URL', 'https://github.com')}/"
             f"{os.environ['GITHUB_REPOSITORY']}/actions/runs/{os.environ['GITHUB_RUN_ID']}\n\n"
             "Windows x64 NSIS installer; checksums, build metadata and Sigstore provenance attached.\n"
             f"Installed executable SHA256: {metadata['executable_sha256']}\n"
             "The installer is not Authenticode-signed.\n")
    publish_immutable(github, "v" + version, commit, paths, notes)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest="mode", required=True)
    for mode in ("verify", "publish"):
        command = sub.add_parser(mode)
        command.add_argument("--directory", type=Path, required=True)
        command.add_argument("--commit", required=True)
        command.add_argument("--version", required=True)
    command = sub.add_parser("build-metadata")
    command.add_argument("--executable", type=Path, required=True)
    command.add_argument("--installer", type=Path, required=True)
    command.add_argument("--commit", required=True)
    command.add_argument("--output", type=Path, required=True)
    command.add_argument("--persistent-format", type=Path, required=True)
    command = sub.add_parser("checksums")
    command.add_argument("--directory", type=Path, required=True)
    command.add_argument("files", nargs="+")
    command = sub.add_parser("download-baseline")
    command.add_argument("--directory", type=Path, required=True)
    command.add_argument("--origin", required=True)
    command = sub.add_parser("print-persistent-format")
    command.add_argument("--output", type=Path, required=True)
    command = sub.add_parser("collect")
    command.add_argument("--bundle", type=Path, required=True)
    command.add_argument("--executable", type=Path, required=True)
    command.add_argument("--directory", type=Path, required=True)
    command.add_argument("--commit", required=True)
    command.add_argument("--version", required=True)
    command.add_argument("--persistent-format", type=Path, required=True)
    args = parser.parse_args()
    try:
        if args.mode == "build-metadata":
            result = build_metadata(args.executable, args.commit, args.output,
                                    read_persistent_format(args.persistent_format), installer=args.installer)
        elif args.mode == "checksums":
            write_checksums(args.directory, [args.directory / safe_name(n) for n in args.files])
            result = {"ok": True}
        elif args.mode == "download-baseline":
            entry = published_entry(load_registry(), args.origin)
            paths = download_entry(entry, args.directory)
            asset = installer_of(entry)
            installer = next(p for p in paths if p.name == asset["name"])
            result = {"origin": entry["version"], "profile": entry["profile"],
                      "directory": str(args.directory), "installer": str(installer),
                      "installer_sha256": asset["sha256"]}
        elif args.mode == "print-persistent-format":
            result = print_persistent_format(args.output)
        elif args.mode == "verify":
            result = verify_current(args.directory, args.commit, args.version)
        elif args.mode == "collect":
            result = collect(args.bundle, args.executable, args.directory, args.commit,
                             args.version, args.persistent_format)
        else:
            publish(args.directory, args.commit, args.version)
            result = {"published": "v" + args.version, "commit": args.commit}
        print(json.dumps(result, ensure_ascii=False, indent=2))
        return 0
    except (ValueError, OSError, KeyError, RuntimeError, subprocess.CalledProcessError) as exc:
        print(f"发布资产校验失败：{exc}", file=sys.stderr)
        return 1


if __name__ == "__main__":
    sys.stdout.reconfigure(encoding="utf-8")
    sys.stderr.reconfigure(encoding="utf-8")
    sys.exit(main())
