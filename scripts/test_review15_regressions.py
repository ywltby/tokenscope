"""第 15 节构建清单与暂存边界回归；全部写入仅发生在临时目录。"""

import contextlib
import io
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

import build_inputs as current
from pre_commit_checks import classify, unstaged_paths
from workflow_test_temp import workflow_directory

ROOT = Path(__file__).resolve().parent.parent


class ImportedRunnerEncodingCase(unittest.TestCase):
    def test_imported_runner_logs_unicode_under_english_windows_encoding(self):
        for missing in (False, True):
            with self.subTest(missing=missing):
                code = (
                    "import sys; from pre_commit_checks import run; "
                    "sys.exit(run([['missing-中文-tool']] if " + repr(missing) +
                    " else [[sys.executable, '-c', 'pass', '中文路径']], cwd='.'))"
                )
                env = {**os.environ, "PYTHONIOENCODING": "cp1252:strict"}
                result = subprocess.run(
                    [sys.executable, "-B", "-c", code], cwd=ROOT / "scripts",
                    env=env, capture_output=True,
                )
                self.assertEqual(result.returncode, 127 if missing else 0,
                                 result.stderr.decode("utf-8", errors="replace"))
                self.assertIn("中文", result.stdout.decode("utf-8"))
                if missing:
                    self.assertIn("找不到可执行文件", result.stderr.decode("utf-8"))


def record(path, package=current.GO_PACKAGE):
    return {"path": path, "kind": "file",
            "consumers": [{"package": package, "mode": "default"}]}


class ManualManifestCase(unittest.TestCase):
    def check_manifest(self, *, generated=(), manual=(), observed=(),
                       existing=("docs/manual.md",), tracked=("docs/manual.md",)):
        with workflow_directory("tokenscope-manual-input-") as root:
            for name in existing:
                path = root / name
                path.parent.mkdir(parents=True, exist_ok=True)
                path.write_text("fixture", encoding="utf-8")
            manifest = root / "manifest.json"
            manifest.write_text(json.dumps({"schema_version": 1, "generated": list(generated),
                                            "manual": list(manual)}), encoding="utf-8")
            listing = subprocess.CompletedProcess([], 0, stdout="\0".join(tracked).encode("utf-8"))
            output, error = io.StringIO(), io.StringIO()
            with (patch.object(current, "ROOT", root),
                  patch.object(sys, "argv", ["build_inputs.py", "--check", "--manifest", str(manifest)]),
                  patch.object(current, "collect_go_records", return_value=list(observed)),
                  patch.object(current, "workflow_coverage", return_value={}) as coverage,
                  patch.object(current.subprocess, "run", return_value=listing),
                  contextlib.redirect_stdout(output), contextlib.redirect_stderr(error)):
                result = current.main()
            covered = coverage.call_args.args[0] if coverage.called else set()
            return result, output.getvalue(), error.getvalue(), covered

    def test_valid_manual_entry_is_included_in_workflow_coverage(self):
        status, output, error, covered = self.check_manifest(manual=[record("docs/manual.md")])
        self.assertEqual(status, 0, error)
        self.assertEqual(json.loads(output)["records"], 1)
        self.assertEqual(covered, {"docs/manual.md"})

    def test_manual_entry_cannot_hide_missing_generated_entry(self):
        manual = record("docs/manual.md")
        status, _, error, _ = self.check_manifest(manual=[manual], observed=[manual])
        self.assertEqual(status, 1)
        self.assertIn("Go 构建输入已变更", error)

    def test_manual_unknown_consumer_fails_including_retired_consumer(self):
        for package in ("tokenscope-app", "unknown"):
            with self.subTest(package=package):
                status, _, error, _ = self.check_manifest(manual=[record("docs/manual.md", package)])
                self.assertEqual(status, 1)
                self.assertIn("人工输入消费方", error)

    def test_manual_path_must_be_registered_and_must_exist(self):
        for existing, tracked in ((("docs/manual.md",), ()), ((), ("docs/manual.md",))):
            with self.subTest(existing=existing, tracked=tracked):
                status, _, error, _ = self.check_manifest(manual=[record("docs/manual.md")],
                                                           existing=existing, tracked=tracked)
                self.assertEqual(status, 1)
                self.assertIn("manual.md", error)
        status, _, error, _ = self.check_manifest(manual=[record("./docs/manual.md")])
        self.assertEqual(status, 1)
        self.assertIn("规范仓库相对路径", error)

    def test_cli_manifest_error_has_no_traceback(self):
        with workflow_directory() as root:
            result = subprocess.run([sys.executable, "-B", str(ROOT / "scripts/build_inputs.py"),
                                     "--check", "--manifest", str(root / "missing.json"),
                                     "--evidence", str(root)], capture_output=True)
            self.assertNotEqual(result.returncode, 0)
            self.assertNotIn(b"Traceback", result.stderr)
            self.assertIn("构建输入清单失败".encode(), result.stderr)


class UntrackedInputCase(unittest.TestCase):
    def test_untracked_source_blocks_but_ignored_output_does_not(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            env = {k: v for k, v in os.environ.items() if not k.startswith("GIT_")}
            subprocess.run(["git", "init", "-q", temp], check=True, env=env)
            (root / ".gitignore").write_text("target/\n", encoding="utf-8")
            source = root / "internal/core/foo.go"
            source.parent.mkdir(parents=True)
            source.write_text("package core\n", encoding="utf-8")
            (root / "target").mkdir()
            (root / "target/output").touch()
            with patch.dict(os.environ, env, clear=True):
                paths = unstaged_paths(root)
            relative = source.relative_to(root).as_posix()
            self.assertIn(relative, paths)
            self.assertNotIn("target/output", paths)
            manifest = {"schema_version": 1, "generated": [], "manual": []}
            changes = [{"path": "internal/core/value.go", "status": "M"}]
            self.assertIn(relative, classify(changes, manifest=manifest, unstaged=paths)["blocked"])
            self.assertEqual(classify([{"path": "docs/plan.md", "status": "M"}],
                                     manifest=manifest, unstaged=paths)["blocked"], [])


if __name__ == "__main__":
    unittest.main()
