"""诊断不能掩盖竞态测试的原始退出码，也不可把磁盘余量当作回收站配额。"""
import contextlib
import io
import json
import os
from pathlib import Path, PureWindowsPath
import re
import shutil
import subprocess
import unittest
from unittest import mock

from workflow_test_temp import workflow_directory

ROOT = Path(__file__).resolve().parents[1]


class RecycleVolumeCase(unittest.TestCase):
    def test_workspace_and_go_process_temp_are_measured_independently(self):
        import recycle_volume_info as probe

        def fake(path):
            return {"volume_root": path.anchor, "volume_free_bytes": 1000,
                    "recycle_bytes": 37, "recycle_items": 2,
                    "configured_max_capacity_mib": None, "query_hresult": "0x00000000"}

        result = probe.collect(PureWindowsPath("D:/a/repo"), PureWindowsPath("C:/user/Temp"), measure=fake)
        self.assertEqual(result["integration_fixtures"]["volume_root"], "D:\\")
        self.assertEqual(result["go_process_temp"]["volume_root"], "C:\\")
        self.assertEqual(result["integration_fixtures"]["recycle_bytes"], 37)
        self.assertIsNone(result["integration_fixtures"]["configured_max_capacity_mib"])

    def test_shell_volume_query_has_a_separate_deadline(self):
        import recycle_volume_info as probe

        errors = io.StringIO()
        with (mock.patch.object(subprocess, "run", side_effect=subprocess.TimeoutExpired("measure", 20)) as worker,
              contextlib.redirect_stderr(errors)):
            self.assertEqual(probe.main([]), 1)
        self.assertTrue(0 < worker.call_args.kwargs["timeout"] <= 30)
        self.assertIn("超时", errors.getvalue())

    def test_race_job_records_volume_around_runs_without_masking_failure(self):
        text = (ROOT / ".github/actions/checks/action.yml").read_text(encoding="utf-8")
        step = text.split("- name: Independent normal and acceptance race tests", 1)[1]
        step = step.split("\n    - name:", 1)[0]
        block = re.search(r"(?m)^      run: \|\n((?:        .*\n?)+)", step)
        self.assertIsNotNone(block)
        body = "\n".join(line[8:] for line in block[1].splitlines())
        self.assertIn("scripts/recycle_volume_info.py", body)
        pwsh = shutil.which("pwsh")
        self.assertIsNotNone(pwsh)
        with workflow_directory() as tmp:
            staged = tmp / "race.ps1"
            call_log = tmp / "calls.jsonl"
            staged.write_text("""function python {
    [IO.File]::AppendAllText($env:TOKENSCOPE_TEST_CALLS,
        (ConvertTo-Json -InputObject @($args) -Compress) + [char]10)
    if ($args -contains 'scripts/recycle_volume_info.py') {
        $global:LASTEXITCODE = 42
    } elseif ($args -contains '--acceptance') {
        $global:LASTEXITCODE = [int]$env:TOKENSCOPE_TEST_ACCEPTANCE
    } else {
        $global:LASTEXITCODE = [int]$env:TOKENSCOPE_TEST_ORDINARY
    }
}
""" + body, encoding="utf-8", newline="\n")
            for ordinary, acceptance, exit_code, flags in (
                ("37", "0", 37, [False]), ("0", "41", 41, [False, True]), ("0", "0", 0, [False, True])
            ):
                with self.subTest(ordinary=ordinary, acceptance=acceptance):
                    call_log.write_text("", encoding="utf-8")
                    result = subprocess.run([pwsh, "-NoProfile", "-NonInteractive", "-File", str(staged)],
                                            env=dict(os.environ, TOKENSCOPE_TEST_CALLS=str(call_log),
                                                     TOKENSCOPE_TEST_ORDINARY=ordinary,
                                                     TOKENSCOPE_TEST_ACCEPTANCE=acceptance),
                                            capture_output=True, check=False, timeout=20)
                    self.assertEqual(result.returncode, exit_code, result.stdout + result.stderr)
                    calls = [json.loads(x) for x in call_log.read_text(encoding="utf-8").splitlines()]
                    self.assertEqual(len(calls), 2 * len(flags) + 1)
                    self.assertTrue(all("scripts/recycle_volume_info.py" in args for args in calls[::2]))
                    self.assertEqual(["--acceptance" in args for args in calls[1::2]], flags)


if __name__ == "__main__":
    unittest.main()
