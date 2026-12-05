"""检查会输出非 ASCII 的命令行工具，即使 Runner 的输出管道默认 CP1252。"""
import json
import os
from pathlib import Path
import subprocess
import sys
import unittest

from workflow_test_temp import workflow_directory

SCRIPTS = Path(__file__).resolve().parent


class CliUTF8Case(unittest.TestCase):
    def invoke(self, name, *args):
        result = subprocess.run([sys.executable, "-B", str(SCRIPTS / name), *args],
                                env=dict(os.environ, PYTHONIOENCODING="cp1252", PYTHONUTF8="0"),
                                capture_output=True, check=False, timeout=20)
        self.assertNotIn(b"UnicodeEncodeError", result.stderr)
        return result

    def test_help_and_usage_preserve_utf8_under_cp1252(self):
        for name, args, code, expected in (
            ("make_legacy_cache.py", (), 2, "合成"),
            ("hosted_upgrade_evidence.py", ("audit", "--help"), 0, "文件审计证据"),
            ("update_model_display_catalog.py", ("--help",), 0, "离线重建"),
        ):
            with self.subTest(name=name):
                result = self.invoke(name, *args)
                self.assertEqual(result.returncode, code)
                self.assertIn(expected, result.stdout.decode("utf-8"))

    def test_ccs_fixture_reports_a_non_ascii_path_as_utf8_json(self):
        with workflow_directory() as root:
            target = root / "合成夹具.db"
            result = self.invoke("make_ccs_fixture.py", str(target))
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(Path(json.loads(result.stdout)["path"]), target)
            self.assertTrue(target.is_file())


if __name__ == "__main__":
    unittest.main()
