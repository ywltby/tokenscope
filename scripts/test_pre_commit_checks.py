"""提交前检查选择器的契约。

临时 Git 仓库真实调用 hook；命令执行器使用记录 argv 的替身，不真正构建。
分类只依据暂存区，但多数工具读取工作区，因此部分暂存必须明确阻止。
"""

from __future__ import annotations

import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest
from unittest.mock import patch

import pre_commit_checks as checks
from pre_commit_checks import (
    CheckError,
    FULL_CHECKS,
    _execute,
    build_changes,
    classify,
    expand_commands,
    manifest_index,
    run,
)

ROOT = Path(__file__).resolve().parent.parent
GO_CHECKS_EXPECTED = ["go-build", "go-fmt", "go-i18n", "go-inputs", "go-race",
                      "go-sqlc-diff", "go-test", "go-vet"]

MANIFEST = {
    "schema_version": 1,
    "generated": [
        {"path": "docs/privacy.md", "kind": "file",
         "consumers": [{"package": "tokenscope-go", "mode": "default"}]},
        {"path": "testdata/acceptance/probe.json", "kind": "file",
         "consumers": [{"package": "tokenscope-go", "mode": "acceptance"}]},
        {"path": "assets", "kind": "directory",
         "consumers": [{"package": "tokenscope-go", "mode": "default"}]},
    ],
    "manual": [],
}


def change(status, path, old_path=None):
    return {"status": status, "path": path, "old_path": old_path}


def setUpModule():
    """钩子会注入 GIT_DIR/GIT_INDEX_FILE；测试自建临时仓库，必须与调用者仓库隔离。

    实现本身保留这些变量（`git commit --only` 依赖它们），所以隔离只能发生在测试侧。
    """
    for key in [name for name in os.environ if name.startswith("GIT_")]:
        del os.environ[key]


def git_env():
    """Git 钩子会注入 GIT_DIR 等变量；测试仓库必须与调用者环境隔离。

    还要剔除影响钩子行为的变量：外层 `TOKENSCOPE_PRECOMMIT_MODE=full`
    （完整门禁自身运行时）会让临时仓库的钩子强制完整检查——临时仓库没有
    完整工程，提交必然失败；`CODEBUDDY_SAFE_DELETE_*` 是本机删除拦截，
    只属于调用者环境。
    """
    return {key: value for key, value in os.environ.items()
            if not key.startswith("GIT_")
            and key != "TOKENSCOPE_PRECOMMIT_MODE"
            and not key.startswith("CODEBUDDY_SAFE_DELETE_")}


class PureGoGateCase(unittest.TestCase):
    def test_full_gate_contains_the_native_tools_and_four_isolated_test_rounds(self):
        commands = expand_commands(classify([change("M", "scripts/pre_commit_checks.py")],
                                            manifest=MANIFEST)["checks"])
        for tool in (["gofmt", "-l"], ["go", "vet", "./..."],
                     ["go", "tool", "sqlc", "diff"], ["go", "tool", "mygo", "i18n", "check"],
                     ["go", "build", "./..."],
                     ["go", "build", "-tags=mygo_nowebview,acceptance", "./..."],
                     ["python", "-B", "scripts/build_inputs.py", "--check"]):
            self.assertIn(tool, commands)
        test_command = ["python", "-B", "scripts/run_go_tests.py"]
        for flags in ([], ["--acceptance"], ["--race"], ["--race", "--acceptance"]):
            self.assertIn(test_command + flags, commands)
        self.assertFalse({cmd[0] for cmd in commands} & {"cargo", "rustup", "pnpm", "node"})

    def test_canonical_legal_input_blocks_mixed_unstaged_changes(self):
        plan = classify([change("M", "docs/privacy.md")], manifest=MANIFEST,
                        unstaged=["docs/privacy.md", "internal/ui/state.go", "docs/notes.md"])
        self.assertIn("go-test", plan["checks"])
        self.assertIn("docs", plan["checks"])
        self.assertEqual(plan["blocked"], ["docs/privacy.md", "internal/ui/state.go"])


class ClassifyCase(unittest.TestCase):
    def plan(self, *changes, **kwargs):
        return classify(changes, manifest=kwargs.pop("manifest", MANIFEST), **kwargs)

    def test_plain_document_uses_document_checks_only(self):
        self.assertEqual(self.plan(change("M", "docs/notes.md"))["checks"], ["docs"])

    def test_go_sources_and_fixture_changes_select_native_checks(self):
        for path in ("cmd/tool/main.go", "version.go", "docs/embed.go",
                     "internal/core/model/decimal.go", "locales/zh-Hans.json",
                     "testdata/golden/synth.json", "assets/app-icon.png",
                     "testdata/acceptance/probe.json",
                     "testdata/fixtures/window.yml"):
            with self.subTest(path=path):
                plan = self.plan(change("M", path))
                self.assertEqual(plan["mode"], "selected")
                self.assertEqual(plan["checks"], GO_CHECKS_EXPECTED)

    def test_config_and_gate_changes_fail_closed_to_full(self):
        for path in ("go.mod", "go.sum", "mygo.json", "sqlc.yaml", "build/installer.nsh",
                     "build/installer-license.nsh", "scripts/build_installer.ps1",
                     "scripts/build-inputs.json", "scripts/pre_commit_checks.py",
                     "scripts/run_go_tests.py", "scripts/go_fixture_recycler.py",
                     ".github/workflows/ci.yml", ".githooks/pre-commit"):
            with self.subTest(path=path):
                plan = self.plan(change("M", path))
                self.assertEqual(plan["mode"], "full")
                self.assertEqual(set(plan["checks"]), set(FULL_CHECKS))

    def test_manifest_registered_document_uses_go_and_doc_gates(self):
        plan = self.plan(change("M", "docs/privacy.md"))
        self.assertEqual(plan["triggers"]["docs/privacy.md"], ["manifest", "doc"])
        self.assertEqual(set(plan["checks"]), {*GO_CHECKS_EXPECTED, "docs"})

    def test_rename_uses_both_paths_and_deletion_checks_links(self):
        plan = self.plan(change("R", "docs/moved.md", "assets/original.png"),
                         change("D", "testdata/acceptance/probe.json"))
        self.assertIn("manifest", plan["triggers"]["assets/original.png"])
        self.assertIn("deleted-or-renamed", plan["triggers"]["docs/moved.md"])
        self.assertEqual(set(plan["checks"]), {*GO_CHECKS_EXPECTED, "docs"})

    def test_mixed_script_and_go_takes_union_without_duplicates(self):
        plan = self.plan(change("M", "internal/foo.go"), change("M", "scripts/demo.ps1"))
        self.assertEqual(set(plan["checks"]), {*GO_CHECKS_EXPECTED, "scripts-contracts"})
        commands = expand_commands(plan["checks"])
        self.assertEqual(len(commands), len(set(map(tuple, commands))))

    def test_unknown_or_missing_manifest_cannot_lower_gate(self):
        plan = self.plan(change("M", "unknown/file.cpp"))
        self.assertEqual(plan["mode"], "full")
        self.assertEqual(plan["fallback"], ["unknown/file.cpp"])
        self.assertEqual(self.plan(change("M", "docs/notes.md"), manifest=None)["mode"], "full")

    def test_go_working_tree_checks_see_untracked_code_and_manifest_children(self):
        plan = self.plan(change("M", "cmd/tool/main.go"),
                         unstaged=["docs/other.md", "docs/privacy.md", "assets/folder/icon.png",
                                   "other/debug.go", "scripts/go_fixture_recycler.py", "scripts/run_go_tests.py"])
        self.assertEqual(plan["blocked"], ["assets/folder/icon.png", "docs/privacy.md",
                                           "other/debug.go", "scripts/go_fixture_recycler.py", "scripts/run_go_tests.py"])

    def test_forced_full_and_scripts_only_use_relevant_guard(self):
        plan = self.plan(change("M", "docs/notes.md"), force_full=True,
                         unstaged=[".github/actions/checks/action.yml", "mygo.json", "scratch/readme.md"])
        self.assertEqual(plan["mode"], "full")
        self.assertEqual(plan["blocked"], [".github/actions/checks/action.yml", "mygo.json"])
        plan = self.plan(change("M", "scripts/demo.py"), unstaged=["scripts/other.py", "docs/notes.md"])
        self.assertEqual(plan["blocked"], ["scripts/other.py"])

    def test_document_only_is_not_blocked_by_compiled_inputs_and_empty_staging_skips(self):
        self.assertEqual(self.plan(change("M", "docs/notes.md"),
                                   unstaged=["docs/privacy.md", "internal/code.go"])["blocked"], [])
        self.assertEqual(self.plan()["checks"], [])

    def test_forced_full_checks_a_clean_checkout_and_guards_unstaged_inputs(self):
        plan = self.plan(force_full=True, unstaged=["internal/extra.go"])
        self.assertEqual(plan["mode"], "full")
        self.assertEqual(set(plan["checks"]), set(FULL_CHECKS))
        self.assertEqual(plan["blocked"], ["internal/extra.go"])


class CommandExpansionCase(unittest.TestCase):
    def test_ccs_coverage_classifier_is_not_ignored_as_an_artifact(self):
        source = "internal/core/ccsimport/coverage.go"
        self.assertTrue((ROOT / source).is_file())
        result = subprocess.run(["git", "check-ignore", "--no-index", "-q", "--", source],
                                cwd=ROOT, capture_output=True, encoding="utf-8", env=git_env())
        self.assertEqual(result.returncode, 1, result.stdout + result.stderr)

    def test_only_known_mygo_windows_resource_is_ignored_during_packaging(self):
        for path, expected in (("cmd/tokenscope/mygo_windows_amd64.syso", 0),
                               ("cmd/tokenscope/custom.syso", 1)):
            with self.subTest(path=path):
                result = subprocess.run(["git", "check-ignore", "--no-index", "-q", "--", path],
                                        cwd=ROOT, capture_output=True, encoding="utf-8", env=git_env())
                self.assertEqual(result.returncode, expected, result.stdout + result.stderr)

    def test_ignored_compiled_go_source_cannot_spoof_staged_checks(self):
        row = {"Dir": str(ROOT / "internal" / "fixture"), "Module": {"Main": True},
               "GoFiles": ["tracked.go", "ignored.go"], "XTestGoFiles": ["tracked_test.go"]}
        git_files = b"internal/fixture/tracked.go\0internal/fixture/tracked_test.go\0"
        with patch.object(checks.subprocess, "run", side_effect=[
                subprocess.CompletedProcess([], 0, stdout=git_files),
                *[subprocess.CompletedProcess([], 0, stdout=json.dumps(row).encode("utf-8")) for _ in range(4)]]):
            self.assertEqual(checks.unstaged_go_package_inputs(ROOT), ["internal/fixture/ignored.go"])

    def test_go_tools_pin_native_build_flags_and_disable_cgo(self):
        with (patch("pre_commit_checks.shutil.which", return_value="go.exe"),
              patch("pre_commit_checks.subprocess.run") as execute):
            execute.return_value.returncode = 0
            self.assertEqual(_execute(["go", "tool", "mygo", "i18n", "check"], ROOT), 0)
            env = execute.call_args.kwargs["env"]
            self.assertEqual(env["GOFLAGS"], "-tags=mygo_nowebview")
            self.assertEqual(env["CGO_ENABLED"], "0")
            self.assertEqual(env["GOWORK"], "off")

    def test_gofmt_uses_staged_go_paths_and_reports_unformatted_files(self):
        with (patch("pre_commit_checks.shutil.which", return_value="gofmt.exe"),
              patch("pre_commit_checks.subprocess.run") as execute):
            execute.side_effect = [
                subprocess.CompletedProcess([], 0, stdout=b"cmd/unformatted.go\0"),
                subprocess.CompletedProcess([], 0, stdout=b"cmd/unformatted.go\n"),
            ]
            self.assertEqual(_execute(["gofmt", "-l"], ROOT), 1)
            self.assertEqual(execute.call_args.args[0], ["gofmt.exe", "-l", "./cmd/unformatted.go"])

    def test_unknown_group_fails(self):
        with self.assertRaises(CheckError):
            expand_commands(["undefined"])


class GitIntegrationCase(unittest.TestCase):
    """真实钩子路径：临时仓库里跑分类、执行与提交阻止。"""

    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="tokenscope-hook-")
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name) / "中文 仓库"
        (self.root / "scripts").mkdir(parents=True)
        (self.root / "docs").mkdir()
        (self.root / "resources" / "icons").mkdir(parents=True)
        (self.root / "scripts" / "build-inputs.json").write_text(
            json.dumps(MANIFEST, ensure_ascii=False), encoding="utf-8")
        (self.root / "docs" / "notes.md").write_text("# 说明\n", encoding="utf-8")
        (self.root / "resources" / "icons" / "fixture.svg").write_text("<svg/>\n",
                                                                        encoding="utf-8")
        self.git("init", "-q", "-b", "main")
        self.git("config", "user.name", "TokenScope fixture")
        self.git("config", "user.email", "fixture@example.invalid")
        self.git("add", ".")
        self.git("commit", "-qm", "baseline")

    def git(self, *args):
        return subprocess.check_output(["git", "-C", str(self.root), *args],
                                       encoding="utf-8", stderr=subprocess.STDOUT,
                                       env=git_env())

    def stage(self, relative):
        self.git("add", "--", relative)

    def test_document_only_submission_does_not_start_the_go_compiler(self):
        (self.root / "docs" / "notes.md").write_text("# 说明\n新增\n", encoding="utf-8")
        self.stage("docs/notes.md")
        changes = build_changes(self.root)
        plan = classify(changes, manifest=manifest_index(self.root))
        commands = expand_commands(plan["checks"])
        self.assertEqual(commands, [["python", "-B", "scripts/check_staged_docs.py"]])

    def test_mixed_staged_change_includes_go_and_document_checks(self):
        (self.root / "docs" / "notes.md").write_text("# 说明\n新增\n", encoding="utf-8")
        (self.root / "resources" / "icons" / "fixture.svg").write_text("<svg/> v2\n",
                                                                        encoding="utf-8")
        self.stage("docs/notes.md")
        self.stage("resources/icons/fixture.svg")
        changes = build_changes(self.root)
        self.assertEqual({c["path"] for c in changes},
                         {"docs/notes.md", "resources/icons/fixture.svg"})
        selected = classify(changes, manifest=manifest_index(self.root))["checks"]
        self.assertEqual(set(selected), {*GO_CHECKS_EXPECTED, "docs"})

    def test_empty_index_reports_nothing_to_check(self):
        self.assertEqual(build_changes(self.root), [])

    def test_forced_full_empty_index_run_uses_parent_for_docs_and_all_native_checks(self):
        with (patch.dict(os.environ, {"TOKENSCOPE_PRECOMMIT_MODE": "full"}),
              patch("sys.argv", ["pre_commit_checks.py", "--root", str(self.root)]),
              patch.object(checks, "unstaged_go_package_inputs", return_value=[]),
              patch.object(checks, "run", return_value=0) as run_all):
            self.assertEqual(checks.main(), 0)
        run_all.assert_called_once()
        commands = run_all.call_args.args[0]
        self.assertEqual(commands[0], ["python", "-B", "scripts/check_staged_docs.py",
                                       "--base-ref", "HEAD^"])
        self.assertIn(["go", "build", "./..."], commands)
        self.assertIn(["python", "-B", "scripts/run_go_tests.py", "--race", "--acceptance"], commands)

    def test_git_query_failure_is_not_treated_as_empty_stage(self):
        with tempfile.TemporaryDirectory() as other:
            with self.assertRaises(CheckError):
                build_changes(Path(other))

    def test_runner_change_returns_non_zero_and_stops_on_first_failure(self):
        calls = []

        def executor(argv, cwd):
            calls.append(argv)
            return 7 if len(calls) == 2 else 0

        status = run([["a"], ["b"], ["c"]], cwd=self.root, executor=executor)
        self.assertEqual(status, 7)
        self.assertEqual(calls, [["a"], ["b"]])

    def test_missing_executable_fails_loudly_instead_of_passing(self):
        # 缺解释器/工具必须明确失败（退出码 127），不能静默放行。
        self.assertEqual(run([["tokenscope-missing-tool-xyz", "--version"]], cwd=self.root),
                         127)

    def test_run_does_not_mutate_git_index_or_stash(self):
        (self.root / "docs" / "notes.md").write_text("# 说明\n未暂存改动\n", encoding="utf-8")
        before = self.git("status", "--porcelain=v1", "-z")
        run([["a"]], cwd=self.root, executor=lambda argv, cwd: 0)
        self.assertEqual(before, self.git("status", "--porcelain=v1", "-z"))
        self.assertFalse((self.root / ".git" / "refs" / "stash").exists())


class HookWiringCase(unittest.TestCase):
    """真实钩子脚本 + 替身检查器：非零退出必须阻止真实的 git commit。

    只替换被钩子调用的检查器（临时仓库里放 `scripts/pre_commit_checks.py` 替身），
    钩子本身用仓库里受版本管理的 `.githooks/pre-commit`，因此验证的是真实接线。
    """

    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="tokenscope-hookwire-")
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name) / "hook 仓库"
        (self.root / "scripts").mkdir(parents=True)
        self.git("init", "-q", "-b", "main")
        self.git("config", "user.name", "TokenScope fixture")
        self.git("config", "user.email", "fixture@example.invalid")
        self.git("config", "core.hooksPath", str(ROOT / ".githooks"))
        (self.root / "note.txt").write_text("内容\n", encoding="utf-8")

    @property
    def hooks_path(self):
        return ROOT / ".githooks"

    def git(self, *args, extra_env=None):
        environment = git_env()
        if extra_env:
            environment.update(extra_env)
        return subprocess.run(["git", "-C", str(self.root), *args],
                              capture_output=True, encoding="utf-8", errors="replace",
                              env=environment)

    def write_stub(self, code):
        (self.root / "scripts" / "pre_commit_checks.py").write_text(
            f"import sys\nprint('stub checks')\nsys.exit({code})\n", encoding="utf-8")

    def write_echo_stub(self):
        """替身只回显它看到的暂存区，用来验证钩子把 Git 准备的 index 传下去了。"""
        (self.root / "scripts" / "pre_commit_checks.py").write_text(
            "import subprocess, sys\n"
            "result = subprocess.run(['git', 'diff', '--cached', '--name-only', '-z',\n"
            "                         '--find-renames'], capture_output=True)\n"
            "staged = result.stdout.decode('utf-8', 'replace').replace(chr(0), '|')\n"
            "print('STAGED=[' + staged + ']')\n"
            "sys.exit(0)\n", encoding="utf-8")

    def test_only_commit_exposes_the_paths_git_prepared_for_that_commit(self):
        """`git commit --only <path>` 用临时 index；钩子必须读到它，不能读默认 index。"""
        self.write_stub(0)  # 初始提交也需要一个放行的替身
        (self.root / "Cargo.toml").write_text("内容 = 1\n", encoding="utf-8")
        self.assertEqual(self.git("add", "Cargo.toml").returncode, 0)
        self.assertEqual(self.git("commit", "-qm", "初始").returncode, 0)
        self.write_echo_stub()
        (self.root / "Cargo.toml").write_text("内容 = 2\n", encoding="utf-8")

        result = self.git("commit", "--only", "Cargo.toml", "-m", "only 提交")
        combined = result.stdout + result.stderr
        self.assertIn("STAGED=[Cargo.toml|]", combined,
                      f"钩子没读到 --only 提交的路径：{combined!r}")
        self.assertEqual(result.returncode, 0, combined)

    def test_failing_check_blocks_commit_and_success_allows_it(self):
        self.assertTrue(self.hooks_path.is_dir(), "缺少受版本管理的 .githooks 目录")
        self.assertEqual(self.git("add", "note.txt").returncode, 0)

        self.write_stub(7)
        blocked = self.git("commit", "-m", "应被阻止")
        self.assertNotEqual(blocked.returncode, 0, blocked.stdout)
        self.assertEqual(self.git("log", "--oneline").stdout.strip(), "",
                         "检查失败时不得产生提交")

        self.write_stub(0)
        allowed = self.git("commit", "-m", "应成功")
        self.assertEqual(allowed.returncode, 0, allowed.stderr)
        self.assertIn("应成功", self.git("log", "--oneline").stdout)


class FirstCommitCase(unittest.TestCase):
    """还没有 HEAD 的仓库：暂存区与空树比较，不能当作 Git 查询失败。"""

    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="tokenscope-firstcommit-")
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name) / "首次 仓库"
        (self.root / "docs").mkdir(parents=True)
        self.git("init", "-q", "-b", "main")

    def git(self, *args):
        return subprocess.run(["git", "-C", str(self.root), *args],
                              capture_output=True, encoding="utf-8", errors="replace",
                              env=git_env())

    def test_first_commit_is_read_from_the_empty_tree(self):
        (self.root / "docs" / "notes.md").write_text("# 说明\n", encoding="utf-8")
        self.assertEqual(self.git("add", "docs/notes.md").returncode, 0)
        changes = build_changes(self.root)
        self.assertEqual(changes, [{"status": "A", "path": "docs/notes.md",
                                    "old_path": None}])
        plan = classify(changes, manifest=MANIFEST)
        self.assertEqual(plan["checks"], ["docs"])
        self.assertEqual(plan["mode"], "selected")


class UserDataIsolationCase(unittest.TestCase):
    """被选中的检查不得写用户数据目录（本机 `~/.tokenscope`）。"""

    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="tokenscope-userdata-")
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name) / "仓库"
        (self.root / "docs").mkdir(parents=True)
        subprocess.run(["git", "-C", str(self.root), "init", "-q", "-b", "main"],
                       capture_output=True, env=git_env())
        (self.root / "docs" / "notes.md").write_text("# 说明\n", encoding="utf-8")
        subprocess.run(["git", "-C", str(self.root), "add", "docs/notes.md"],
                       capture_output=True, env=git_env())

    @property
    def data_dir(self):
        home = os.environ.get("USERPROFILE") or os.environ.get("HOME") or ""
        return Path(home) / ".tokenscope"

    def snapshot(self):
        if not self.data_dir.exists():
            return None
        return sorted(str(path.relative_to(self.data_dir))
                      for path in self.data_dir.rglob("*"))

    def test_selected_checks_do_not_touch_user_data_directory(self):
        before = self.snapshot()
        status = run([["python", "-B", str(ROOT / "scripts/check_staged_docs.py"),
                       "--root", str(self.root)]], cwd=self.root)
        self.assertEqual(status, 0)
        self.assertEqual(before, self.snapshot())


class EndToEndOnlyCommitCase(unittest.TestCase):
    """真实选择器 + 真实文档检查 + `git commit --only`：坏链接必须真的阻止提交。

    与 HookWiringCase 的区别：这里不放替身，临时仓库里是仓库中受版本管理的
    `pre_commit_checks.py` / `build_inputs.py` / `check_staged_docs.py` 本体，
    因此验证的是「选中了检查」进而「检查确实执行并失败」。
    """

    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="tokenscope-e2e-only-")
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name) / "端到端 仓库"
        (self.root / "scripts").mkdir(parents=True)
        (self.root / "docs").mkdir()
        for name in ("pre_commit_checks.py", "build_inputs.py", "check_staged_docs.py"):
            shutil.copyfile(ROOT / "scripts" / name, self.root / "scripts" / name)
        (self.root / "scripts" / "build-inputs.json").write_text(
            json.dumps({"schema_version": 1, "generated": [], "manual": []}),
            encoding="utf-8")
        (self.root / "docs" / "ok.md").write_text("# 正常\n", encoding="utf-8")
        self.git("init", "-q", "-b", "main")
        self.git("config", "user.name", "TokenScope fixture")
        self.git("config", "user.email", "fixture@example.invalid")
        # 基线提交在挂上钩子之前完成，避免基线本身触发完整门禁。
        self.assertEqual(self.git("add", "-A").returncode, 0)
        self.assertEqual(self.git("commit", "-qm", "baseline").returncode, 0)
        self.git("config", "core.hooksPath", str(ROOT / ".githooks"))

    def git(self, *args):
        environment = git_env()
        return subprocess.run(["git", "-C", str(self.root), *args],
                              capture_output=True, encoding="utf-8", errors="replace",
                              env=environment)

    def test_broken_link_in_only_commit_runs_the_checker_and_blocks(self):
        target = self.root / "docs" / "tracked.md"
        target.write_text("# 初始\n", encoding="utf-8")
        self.assertEqual(self.git("add", "docs/tracked.md").returncode, 0)
        self.assertEqual(self.git("commit", "-qm", "跟踪一个文档").returncode, 0)

        # 工作区改坏但不 add：`--only` 会把工作区版本放进临时 index，
        # 检查器必须读到它，否则会看到"没有暂存文件"而放行。
        target.write_text("# 坏链接\n\n[缺失](nope.md)\n", encoding="utf-8")
        result = self.git("commit", "--only", "docs/tracked.md", "-m", "应被阻止")
        combined = result.stdout + result.stderr
        self.assertNotEqual(result.returncode, 0, combined)
        self.assertIn("nope.md", combined, f"文档检查没有真正执行：{combined!r}")
        self.assertEqual(len(self.git("log", "--oneline").stdout.strip().splitlines()), 2,
                         "检查失败时不得产生提交")

    def test_clean_change_in_only_commit_is_allowed(self):
        target = self.root / "docs" / "tracked-ok.md"
        target.write_text("# 初始\n", encoding="utf-8")
        self.assertEqual(self.git("add", "docs/tracked-ok.md").returncode, 0)
        self.assertEqual(self.git("commit", "-qm", "跟踪另一个文档").returncode, 0)

        target.write_text("# 正常改动\n\n[正常](ok.md)\n", encoding="utf-8")
        result = self.git("commit", "--only", "docs/tracked-ok.md", "-m", "应成功")
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(len(self.git("log", "--oneline").stdout.strip().splitlines()), 3)


    def test_deleting_a_referenced_file_is_blocked_by_the_real_checker(self):
        """分类器选中文档检查 + 检查器真的发现失效引用 → 提交被阻止。"""
        (self.root / "docs" / "dep.md").write_text("# 依赖\n", encoding="utf-8")
        (self.root / "docs" / "referrer.md").write_text(
            "# 引用者\n\n[依赖](dep.md)\n", encoding="utf-8")
        self.assertEqual(self.git("add", "-A").returncode, 0)
        self.assertEqual(self.git("commit", "-qm", "加入引用").returncode, 0)

        self.assertEqual(self.git("rm", "-q", "docs/dep.md").returncode, 0)
        result = self.git("commit", "-m", "删除被引用的文件")
        combined = result.stdout + result.stderr
        self.assertNotEqual(result.returncode, 0, combined)
        self.assertIn("referrer.md", combined, f"未检查未修改文档的引用：{combined!r}")
        # baseline + "加入引用" 两个提交；被阻止的这次不得产生提交。
        self.assertEqual(len(self.git("log", "--oneline").stdout.strip().splitlines()), 2,
                         "检查失败时不得产生提交")

    def test_deleting_an_unreferenced_file_is_allowed(self):
        (self.root / "docs" / "lonely.md").write_text("# 无人引用\n", encoding="utf-8")
        self.assertEqual(self.git("add", "-A").returncode, 0)
        self.assertEqual(self.git("commit", "-qm", "加入孤立文档").returncode, 0)

        self.assertEqual(self.git("rm", "-q", "docs/lonely.md").returncode, 0)
        result = self.git("commit", "-m", "删除无人引用的文件")
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)


if __name__ == "__main__":
    unittest.main()
