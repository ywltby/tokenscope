"""纯 Go 构建的路径、门禁分组与当前发行制品接线契约。"""
from pathlib import Path
import json
import re
import subprocess
import unittest

ROOT = Path(__file__).resolve().parent.parent
CHECK_GROUPS = ("product", "race", "contracts")
GROUP_CONDITION = re.compile(r"(?:always\(\) && )?inputs\.group == ['\"]([a-z-]+)['\"]")


def read(relative):
    return (ROOT / relative).read_text(encoding="utf-8")


def step_run_block(text, step_name):
    marker = f"      - name: {step_name}\n"
    if text.count(marker) != 1:
        raise AssertionError(f"步骤不是唯一命中：{step_name}")
    tail = text.split(marker, 1)[1]
    match = re.search(r"^        run: \|\n((?:          .*\n|\n)+)", tail, re.M)
    if match is None:
        raise AssertionError(f"步骤没有 run 块：{step_name}")
    return "\n".join(line[10:] for line in match[1].splitlines())


def collect_arguments(block):
    match = re.search(r"release_assets\.py collect(?P<rest>.*)", block)
    if match is None:
        raise AssertionError("步骤里没有 release_assets collect 调用")
    rest = match.group("rest")
    bundle = re.search(r"--bundle\s+(\S+)", rest)
    executable = re.search(r"--executable\s+(\S+)", rest)
    if bundle is None or executable is None:
        raise AssertionError("collect 调用缺少 --bundle 或 --executable")
    return bundle.group(1), executable.group(1)


def job_block(text, name):
    """截取工作流中顶层作业块（写法同 test_upgrade_workflow.py）。"""
    match = re.search(rf"^  {re.escape(name)}:\n((?:    .*\n|\n)+)", text, re.M)
    if match is None:
        raise AssertionError(f"workflow 里没有作业 {name}")
    return match[1]


def job_names(text):
    """`jobs:` 下的顶层作业名（缩进恰好 2 空格、行尾无值）。"""
    tail = text.split("\njobs:\n", 1)[1]
    return re.findall(r"^  ([A-Za-z0-9_-]+): *$", tail, re.M)


def needs_of(block):
    """作业的 `needs` 列表，支持内联与块序列两种写法。"""
    match = re.search(r"^    needs: *(\S.*)?$", block, re.M)
    if match is None:
        raise AssertionError("作业没有 needs")
    inline = match.group(1)
    if inline:
        return [item.strip().strip("'\"")
                for item in inline.strip().strip("[]").split(",") if item.strip()]
    items = []
    for line in block[match.end():].lstrip("\r\n").splitlines():
        stripped = line.strip()
        if not stripped:
            break
        if stripped.startswith("#"):
            continue
        if not stripped.startswith("- "):
            break
        items.append(stripped[2:].strip().strip("'\""))
    return items


def action_steps(relative):
    """按出现顺序提取复合动作的步骤：名字、`if` 条件与整块原始文本。"""
    steps = []
    for line in read(relative).split("\n"):
        if line.startswith("    - "):
            name = line[len("    - name: "):].strip() if line.startswith("    - name: ") else ""
            steps.append({"name": name, "condition": "", "text": [line]})
            continue
        if not steps:
            continue
        steps[-1]["text"].append(line)
        stripped = line.strip()
        if stripped.startswith("if: "):
            steps[-1]["condition"] = stripped[len("if: "):]
    return steps


def workflow_paths(relative):
    """提取 `on.<event>.paths` 列表（保持顺序，含否定模式）。"""
    patterns, inside, indent = [], False, None
    for line in read(relative).split("\n"):
        stripped = line.strip()
        if stripped == "paths:":
            inside, indent = True, len(line) - len(line.lstrip())
            continue
        if inside:
            if not stripped:
                continue
            if len(line) - len(line.lstrip()) <= indent:
                inside = False
                continue
            if stripped.startswith("- "):
                patterns.append(stripped[2:].strip().strip("'\""))
    return patterns


class GoWorkspaceCase(unittest.TestCase):
    def test_one_tracked_module_and_checksum_for_the_go_workspace(self):
        tracked = subprocess.run(
            ["git", "ls-files", "-z", "go.mod", "go.sum",
             ":(glob)**/go.mod", ":(glob)**/go.sum"],
            capture_output=True, check=True, cwd=ROOT,
        ).stdout.decode("utf-8").split("\0")
        self.assertEqual(sorted(filter(None, tracked)), ["go.mod", "go.sum"])
        go_module = read("go.mod")
        self.assertRegex(go_module, r"(?m)^module github\.com/ywltby/tokenscope$")
        version = re.search(r"(?m)^go (\d+)\.(\d+)(?:\.\d+)?$", go_module)
        self.assertIsNotNone(version)
        self.assertGreaterEqual(tuple(map(int, version.groups())), (1, 27))
        self.assertTrue(read("go.sum").strip())

    def test_manifest_records_are_repository_relative_without_run_metadata(self):
        text = read("scripts/build-inputs.json")
        value = json.loads(text)
        self.assertEqual(set(value), {"schema_version", "generated", "manual"})
        for record in value["generated"] + value["manual"]:
            path = record["path"]
            self.assertFalse(path.startswith("/"), path)
            self.assertNotIn("\\", path, path)
            self.assertNotIn(":", path, path)
            self.assertNotIn("..", path.split("/"), path)
        lowered = text.lower()
        for banned in ("run_id", "mtime", "c:\\\\"):
            self.assertNotIn(banned, lowered)


class ReleasePathCase(unittest.TestCase):
    def test_release_and_install_collect_the_same_root_target_layout(self):
        release = collect_arguments(step_run_block(
            read(".github/workflows/release.yml"), "Collect installer and checksums"))
        install = collect_arguments(step_run_block(
            read(".github/workflows/install-test.yml"),
            "Collect current installer and build identity"))
        self.assertEqual(release, install)
        bundle, executable = release
        self.assertEqual(bundle, "build/windows-amd64")
        self.assertEqual(executable, "build/windows-amd64/tokenscope.exe")
        for workflow in ("release", "install-test"):
            text = read(f".github/workflows/{workflow}.yml")
            self.assertIn("pwsh -NoProfile -File scripts/build_installer.ps1", text)
            self.assertEqual(read("scripts/build_installer.ps1").count("go tool mygo build -platform windows/amd64"), 1)
            self.assertIn("'-tags=mygo_nowebview'", text)
            self.assertIn("$proof.installer_sha256 -cne $metadata.installer_sha256", text)
            self.assertIn("$proof.executable_sha256 -cne $metadata.executable_sha256", text)

    def test_mygo_paths_come_from_the_go_product_config(self):
        config = json.loads(read("mygo.json"))
        self.assertEqual(config["out"], "build")
        self.assertEqual(config["main"], "./cmd/tokenscope")
        self.assertEqual(config["windows"]["installerInclude"], "build/installer.nsh")
        self.assertNotRegex(read("go.mod"), r"(?m)^replace\b")


class AcceptancePathCase(unittest.TestCase):
    def test_acceptance_default_exe_is_not_the_production_binary(self):
        script = read("cmd/native-acceptance/main.go")
        self.assertIn('flag.StringVar(&o.Exe, "exe", "build/acceptance/tokenscope.exe"', script)
        self.assertIn('flag.StringVar(&o.BuildRecord, "build-record", "qa-artifacts/acceptance-build/build-record.json"', script)
        workflow = read(".github/workflows/ui-e2e.yml")
        self.assertEqual(workflow.count("./scripts/record-acceptance-build.ps1"), 1)
        self.assertNotIn("go build", workflow)
        self.assertNotIn("mygo_noinspector", read("scripts/record-acceptance-build.ps1"))


class CiLayoutCase(unittest.TestCase):
    def test_race_budget_covers_both_serial_rounds(self):
        race = job_block(read(".github/workflows/ci.yml"), "race")
        budget = re.search(r"^ +timeout-minutes: *(\d+) *$", race, re.M)
        self.assertIsNotNone(budget)
        self.assertGreaterEqual(int(budget[1]), 75)

    def test_go_cache_uses_the_module_lock_and_race_has_a_separate_compiler(self):
        setup = read(".github/actions/setup/action.yml")
        self.assertIn("cache-dependency-path: go.sum", setup)
        self.assertIn("inputs.race == 'true'", setup)
        self.assertIn("$target = & $compiler -dumpmachine", setup)
        self.assertIn("mingw-w64-ucrt-x86_64-gcc", setup)

    def test_checks_action_runs_go_rounds_once_and_does_not_drop_nowebview(self):
        checks = read(".github/actions/checks/action.yml")
        commands = re.findall(r"(?m)^ *python -B scripts/run_go_tests.py(.*)$", checks)
        self.assertEqual(commands, ["", " --acceptance", " --race", " --acceptance --race"])
        self.assertIn("go vet '-tags=mygo_nowebview,acceptance' ./...", checks)
        self.assertIn("go tool sqlc diff", checks)
        self.assertIn("go tool mygo i18n check", checks)
        self.assertIn("python -B scripts/build_inputs.py --check", checks)
        self.assertRegex(checks, r'CGO_ENABLED: .0.')
        self.assertRegex(checks, r'CGO_ENABLED: .1.')

    def test_every_checks_step_belongs_to_exactly_one_group(self):
        """拆分后不得有检查掉出所有组：每步恰属一组，且每组都有步骤在跑。"""
        steps = action_steps(".github/actions/checks/action.yml")
        self.assertGreater(len(steps), 1, "checks 动作没有步骤")
        self.assertEqual(steps[0]["name"], "Validate the check group")
        self.assertEqual(steps[0]["condition"], "", "组校验自身不挂在任何组上")
        body = "\n".join(steps[0]["text"])
        for group in CHECK_GROUPS:
            self.assertIn(group, body, f"组校验没有列出 {group}")
        groups = []
        for step in steps[1:]:
            match = GROUP_CONDITION.fullmatch(step["condition"])
            self.assertIsNotNone(match, f"步骤没有归属组：{step['name']}")
            self.assertIn(match.group(1), CHECK_GROUPS, step["name"])
            groups.append(match.group(1))
        self.assertEqual(sorted(set(groups)), sorted(CHECK_GROUPS), "有组没有步骤在跑")

    def test_ci_runs_each_check_group_once_and_gate_covers_them(self):
        """每组各被一个作业调用一次；gate 汇总全部检查且自身不跑检查。"""
        ci = read(".github/workflows/ci.yml")
        called = {}
        for name in job_names(ci):
            block = job_block(ci, name)
            if "./.github/actions/checks" not in block:
                continue
            match = re.search(r"^ *group: *([a-z-]+) *$", block, re.M)
            self.assertIsNotNone(match, f"作业 {name} 没有传给 checks 的 group")
            called[name] = match.group(1)
        self.assertEqual(sorted(called.values()), sorted(CHECK_GROUPS),
                         "三个组必须各被调用恰好一次")
        for name, group in called.items():
            self.assertEqual(name, group, "作业名与组名一致（gate 的 needs 依赖它）")
        gate = job_block(ci, "gate")
        self.assertNotIn("./.github/actions/checks", gate, "gate 不再直接跑检查")
        self.assertEqual(sorted(needs_of(gate)), sorted(CHECK_GROUPS))

    def test_release_gate_keeps_identity_checks_without_full_quality_gate(self):
        # 完整质量门禁由 PR 必需检查（ci.yml 的 gate）保证；Release 的 gate 只保留
        # 发布身份校验。防止日后删测试时连身份校验一起删掉，或把 CI 的完整门禁误删。
        release_gate = job_block(read(".github/workflows/release.yml"), "gate")
        self.assertIn("bump_version.py --check", release_gate)
        self.assertIn("release_metadata.py", release_gate)
        self.assertIn("id: metadata", release_gate)
        for duplicated in ("./.github/actions/setup", "./.github/actions/checks"):
            self.assertNotIn(duplicated, release_gate, duplicated)
        # CI 侧只要求工作流仍在调用该动作；每个步骤的归属与作业调用由
        # CheckGroupCase 覆盖（gate 本身是汇总作业，不再直接跑检查）。
        self.assertIn("./.github/actions/checks", read(".github/workflows/ci.yml"))

    def test_install_test_paths_cover_go_product_and_policy(self):
        patterns = workflow_paths(".github/workflows/install-test.yml")
        for name in ("**/*.go", "go.mod", "go.sum", "mygo.json", "build/installer.nsh", "build/installer-license.nsh",
                     "docs/privacy.md", "docs/terms.md", "scripts/**", "locales/**", "resources/**"):
            self.assertIn(name, patterns)
        for legacy in ("Cargo.lock", "crates/tokenscope-core/**", "src-tauri/**", "frontend/**"):
            self.assertNotIn(legacy, patterns)

    def test_gitignore_keeps_native_builds_and_probe_evidence_out_of_the_checkout(self):
        artifacts = [".tmp/ts-go-smoke", "build/windows-amd64/tokenscope.exe",
                     "build/acceptance/tokenscope.exe",
                     "qa-artifacts/contract/go-package-smoke.json"]
        result = subprocess.run(["git", "check-ignore", "--", *artifacts], cwd=ROOT,
                                capture_output=True, encoding="utf-8", check=True)
        self.assertEqual(result.stdout.splitlines(), artifacts)
        self.assertTrue((ROOT / "build/installer.nsh").is_file())


class LegacyReferenceCase(unittest.TestCase):
    """有效入口不得残留旧布局路径；历史文档不在检查范围。"""

    ACTIVE_GLOBS = (".github", "scripts")

    def test_checkout_has_no_retired_build_roots(self):
        for name in ("crates", "src-tauri", "frontend", "Cargo.toml", "Cargo.lock", "rustfmt.toml"):
            with self.subTest(name=name):
                self.assertFalse((ROOT / name).exists())

    def test_no_active_entry_point_references_legacy_shell_target(self):
        offenders = []
        for folder in self.ACTIVE_GLOBS:
            for path in sorted((ROOT / folder).rglob("*")):
                if not path.is_file() or path.name == Path(__file__).name:
                    continue
                if path.suffix not in (".yml", ".yaml", ".mjs", ".js", ".py", ".ps1", ".rs"):
                    continue
                if "src-tauri/target" in path.read_text(encoding="utf-8"):
                    offenders.append(str(path.relative_to(ROOT)))
        self.assertEqual(offenders, [])


if __name__ == "__main__":
    unittest.main()
