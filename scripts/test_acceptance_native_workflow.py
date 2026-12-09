"""原生工作流接线契约，只用替身验证命令，不启动 GUI。"""
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import unittest

try:
    from .workflow_test_temp import workflow_directory
except ImportError:
    from workflow_test_temp import workflow_directory

ROOT = Path(__file__).resolve().parent.parent
WORKFLOW = ROOT / ".github/workflows/ui-e2e.yml"
PROOF_ROOT = "qa-artifacts/go-native-e2e"
STEP = "Run all 20 native scenarios with isolated fixtures"


class AcceptanceNativeWorkflowCase(unittest.TestCase):
    def setUp(self):
        self.workflow = WORKFLOW.read_text(encoding="utf-8")
        self.driver = (ROOT / "cmd/native-acceptance/main.go").read_text(encoding="utf-8")
        self.harness = (ROOT / "internal/e2e/harness.go").read_text(encoding="utf-8")

    def test_native_job_keeps_identity_and_has_only_one_suite_invocation(self):
        self.assertIn("\n  native-ui:\n", self.workflow)
        self.assertIn("pull_request:", self.workflow)
        self.assertIn("push:", self.workflow)
        self.assertIn("workflow_dispatch:", self.workflow)
        self.assertEqual(self.workflow.count("go run ./cmd/native-acceptance"), 1)
        self.assertNotRegex(self.workflow, r"(?im)node |pnpm|playwright|-Legacy|continue-on-error")
        self.assertLess(self.workflow.index("record-acceptance-build.ps1"), self.workflow.index(STEP))

    def test_display_comes_from_runner_and_its_observation_is_uploaded(self):
        prepare = "pwsh -NoProfile -File scripts/prepare-native-display.ps1 -EvidencePath qa-artifacts/native-display.json"
        self.assertIn(prepare, self.workflow)
        self.assertLess(self.workflow.index(prepare), self.workflow.index(STEP))
        upload = self.workflow.split("      - name: Upload", 1)[1]
        self.assertIn("qa-artifacts/native-display.json", upload)
        self.assertNotRegex(self.workflow, r"(?im)continue-on-error|1280\s*[x×]\s*820\s*skip")

    @unittest.skipUnless(os.name == "nt", "Win32 显示探针的模拟契约")
    def test_runner_display_plan_contract_does_not_change_the_local_display(self):
        pwsh = shutil.which("pwsh")
        self.assertIsNotNone(pwsh)
        result = subprocess.run([pwsh, "-NoProfile", "-NonInteractive", "-File",
                                 str(ROOT / "scripts/test_prepare_native_display.ps1")],
                                cwd=ROOT, capture_output=True, check=False, timeout=30)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)

    def test_workflow_explicitly_adjudicates_only_tray_pending(self):
        command = ("python -B scripts/check_native_single_instance_evidence.py --evidence "
                   + PROOF_ROOT + "/ui-single-instance/evidence.json --allow-pending tray --require-cleanup")
        self.assertEqual(self.workflow.count(command), 1)
        start = self.workflow.index(command)
        upload = self.workflow.index("      - name: Upload")
        self.assertLess(self.workflow.index(STEP), start)
        self.assertLess(start, upload)
        self.assertRegex(self.workflow[start:upload], r"\n +exit \$LASTEXITCODE\n")

    def test_shared_runner_setup_sets_python_utf8_for_later_steps(self):
        setup = (ROOT / ".github/actions/setup/action.yml").read_text(encoding="utf-8")
        self.assertRegex(setup, r"Add-Content -LiteralPath \$env:GITHUB_ENV -Value 'PYTHONUTF8=1' -Encoding utf8NoBOM")

    def test_all_comes_from_go_registry_and_requires_all_contract_evidence(self):
        self.assertIn("e2e.Run(ctx, o)", self.driver)
        self.assertIn('flag.StringVar(&o.Name, "scenario", "all"', self.driver)
        self.assertIn('flag.StringVar(&o.BuildRecord, "build-record", "qa-artifacts/acceptance-build/build-record.json"', self.driver)
        self.assertIn("negativePreflight(ctx, opt, out, verifyRealData)", self.harness)
        self.assertIn("missing native contract evidence", self.harness)
        case = (ROOT / "internal/e2e/case.go").read_text(encoding="utf-8") if (ROOT / "internal/e2e/case.go").is_file() else self.harness
        self.assertIn("AF_UNIX path under an explicitly supplied root", self.driver)
        self.assertIn("newCase(ctx, opt, name", self.harness)
        self.assertIn("RealUnchanged", self.harness + case)

    def test_negative_preflight_runs_with_the_same_precleanup_fingerprint_guard(self):
        preflight = (ROOT / "internal/e2e/preflight.go").read_text(encoding="utf-8")
        self.assertIn('filepath.Join(out, "preflight-negative"), "", "", verifyRealData)', preflight)

    def test_real_workflow_run_block_binds_all_and_propagates_nonzero(self):
        heading = "      - name: " + STEP
        block = self.workflow.split(heading, 1)[1].split("\n      - ", 1)[0]
        match = re.search(r"(?m)^        run: \|\n((?:          .*\n?)+)", block)
        self.assertIsNotNone(match)
        body = "\n".join(line[10:] for line in match[1].splitlines())
        self.assertRegex(block, r"CGO_ENABLED: '0'")
        self.assertIn("GOFLAGS: -tags=mygo_nowebview", block)
        pwsh = shutil.which("pwsh")
        self.assertIsNotNone(pwsh)
        with workflow_directory() as root:
            runner = root / "workflow.ps1"
            record = root / "go.json"
            runner.write_text("""function go {
    [IO.File]::WriteAllText($env:TOKENSCOPE_PROBE_PATH, (ConvertTo-Json -InputObject @($args) -Compress))
    $global:LASTEXITCODE = [int]$env:TOKENSCOPE_PROBE_CODE
}
""" + body, encoding="utf-8")
            for code in (0, 37):
                with self.subTest(code=code):
                    result = subprocess.run([pwsh, "-NoProfile", "-NonInteractive", "-File", str(runner)],
                                            env=dict(os.environ, TOKENSCOPE_PROBE_PATH=str(record),
                                                     TOKENSCOPE_PROBE_CODE=str(code)),
                                            capture_output=True, check=False)
                    self.assertEqual(result.returncode, code, result.stderr)
                    self.assertEqual(json.loads(record.read_text(encoding="utf-8")),
                                     ["run", "./cmd/native-acceptance", "--scenario", "all", "--out", PROOF_ROOT])

    def test_upload_preserves_original_evidence_and_record_on_failure(self):
        upload = self.workflow.split("      - name: Upload", 1)[1]
        self.assertIn("if: always()", upload)
        self.assertIn(PROOF_ROOT, upload)
        self.assertIn("qa-artifacts/acceptance-build/build-record.json", upload)
        self.assertRegex(self.workflow, r"timeout-minutes: [1-9][0-9]")
        checks = (ROOT / ".github/actions/checks/action.yml").read_text(encoding="utf-8")
        self.assertIn('unittest discover -s scripts -p "test_*.py"', checks)


if __name__ == "__main__":
    unittest.main()
