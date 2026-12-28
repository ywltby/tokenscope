"""升级 workflow 的契约：起点矩阵、空矩阵、参数传递与失败传播。

执行实际 workflow 的调用块，只记录参数，安装器永不执行。
"""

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
SHA = "a" * 40
WORKFLOWS = {"install-test.yml": "install-test", "release.yml": "gate"}
MARKER = "      - name: Run real upgrade from ${{ matrix.origin }}\n"
CHAIN_MARKER = "      - name: Run chained upgrades\n"
PLAN_MARKER = "      - name: Select upgrade origins from the checked-in registry\n"


def job_block(text, name):
    match = re.search(rf"^  {re.escape(name)}:\n((?:    .*\n|\n)+)", text, re.M)
    if match is None:
        raise AssertionError(f"workflow 里没有作业 {name}")
    return match[1]


def run_block(text, marker):
    if text.count(marker) != 1:
        raise AssertionError(f"调用块必须唯一：{marker.strip()}")
    match = re.search(r"^        run: \|\n((?:          .*\n|\n)+)", text.split(marker)[1], re.M)
    if match is None:
        raise AssertionError(f"调用块缺少 run：{marker.strip()}")
    return "\n".join(line[10:] for line in match[1].splitlines()) + "\n"


class UpgradeMatrixCase(unittest.TestCase):
    def workflow(self, name):
        return (ROOT / ".github" / "workflows" / name).read_text(encoding="utf-8")

    def test_plan_preserves_published_011_closure_outside_selected_origins(self):
        pwsh = shutil.which("pwsh")
        self.assertIsNotNone(pwsh, "升级契约要求 PowerShell 7")
        with workflow_directory() as directory:
            workspace = Path(directory)
            registry = workspace / "scripts/fixtures/upgrade_baselines.json"
            registry.parent.mkdir(parents=True)
            for name in ("upgrade_baselines.py", "bump_version.py", "release_assets.py", "release_metadata.py",
                         "build_inputs.py", "run_go_tests.py", "windows_recycle_target.py"):
                shutil.copyfile(ROOT / "scripts" / name, workspace / "scripts" / name)
            original = (ROOT / "scripts/fixtures/upgrade_baselines.json").read_text(encoding="utf-8")
            current = json.loads((ROOT / "mygo.json").read_text(encoding="utf-8"))["version"]
            output = workspace / "github-output"
            env = dict(os.environ, GITHUB_OUTPUT=str(output), PYTHONUTF8="1")
            runner = workspace / "plan.ps1"
            for status in ("published", "missing", "unpublished"):
                payload = json.loads(original)
                if status == "missing":
                    payload["entries"] = [e for e in payload["entries"] if e["version"] != "0.11.0"]
                elif status == "unpublished":
                    entry = next(e for e in payload["entries"] if e["version"] == "0.11.0")
                    entry.update(status=status, assets=[])
                registry.write_text(json.dumps(payload), encoding="utf-8", newline="\n")
                targets = ("0.12.1", "0.12.0", current) if status == "published" else ("0.12.1",)
                for target in targets:
                    selected = subprocess.check_output(
                        ["python", "-B", "scripts/upgrade_baselines.py", "select", "--current-version", target],
                        cwd=workspace, env=env)
                    matrix = json.loads(selected)
                    if target in ("0.12.1", "0.12.0"):
                        self.assertEqual("0.11.0" in matrix["origins"], target == "0.12.0")
                        self.assertLessEqual(len(matrix["origins"]), 7)
                    else:
                        # Exercise the actual release selection before either
                        # workflow reaches its install jobs.
                        self.assertEqual(matrix["chain"], matrix["origins"])
                        self.assertEqual(matrix["include"], [
                            {"origin": version, "source_state": state}
                            for version in matrix["origins"] for state in ("present", "deleted")
                        ])

                    for workflow, dependency in WORKFLOWS.items():
                        with self.subTest(workflow=workflow, target=target, status=status):
                            block = run_block(self.workflow(workflow), PLAN_MARKER)
                            block = block.replace("${{ needs." + dependency + ".outputs.version }}", target)
                            self.assertNotIn("${{", block)
                            runner.write_text('$ErrorActionPreference="Stop"\n' + block,
                                              encoding="utf-8", newline="\n")
                            output.write_text("", encoding="utf-8")
                            result = subprocess.run([pwsh, "-NoProfile", "-File", str(runner)],
                                                    cwd=workspace, env=env, capture_output=True)
                            stderr = result.stderr.decode("utf-8")
                            if status != "published":
                                self.assertNotEqual(result.returncode, 0, stderr)
                                self.assertIn("必须先登记真实", stderr)
                                self.assertIn("0.11.0", stderr)
                                self.assertEqual(output.read_text(encoding="utf-8"), "")
                                continue
                            self.assertEqual(result.returncode, 0, stderr)
                            line, = output.read_text(encoding="utf-8").splitlines()
                            self.assertTrue(line.startswith("include="), line)
                            def key(row):
                                return row["origin"], row["source_state"], row.get("legacy_preferences", "auto")
                            rows = [key(row) for row in json.loads(line.removeprefix("include="))]
                            self.assertCountEqual(rows, set(rows))
                            self.assertEqual(set(rows), {key(row) for row in matrix["include"]} | {
                                ("0.2.0", "present", "auto"), ("0.11.0", "present", "auto"),
                                ("0.11.0", "deleted", "auto"), ("0.11.0", "present", "tombstone"),
                            })

    def test_installer_consent_is_a_separate_release_gate(self):
        for name, identity in WORKFLOWS.items():
            text = self.workflow(name)
            job = job_block(text, "installer-consent")
            self.assertIn("runs-on: windows-latest", job)
            self.assertIn("scenario: [fresh, upgrade]", job)
            self.assertIn("actions/download-artifact@", job)
            self.assertIn("needs." + identity + ".outputs.sha", job)
            self.assertIn("scripts/test_installer_consent.ps1", job)
            self.assertIn("installer-consent-evidence-", job)
            self.assertNotIn("continue-on-error", job)
            if name == "release.yml":
                self.assertIn("installer-consent", job_block(text, "publish").split("steps:")[0])
        script = (ROOT / "scripts/test_installer_consent.ps1").read_text(encoding="utf-8")
        self.assertLess(script.index("Assert-HostedInstallRunner"), script.index("[Diagnostics.Process]::Start"))
        for needle in ("Invoke-InstalledNativeConsent", "Get-InstalledGateSnapshot", "Wait-NativeSummary",
                       "Test-ExactNativeConsent", "Assert-CurrentInstallerIdentity", "0.20.0",
                       "Wait-WizardPage", "Assert-LicenseState", "1034", "1203", "1204", "child.MainWindowHandle", "InvokePattern", "Get-LiteralSha256"):
            self.assertIn(needle, script)
        self.assertNotRegex(script, r"(privacy_policy|user_agreement)_accepted\s*=")

    def test_both_workflows_select_origins_offline_and_refuse_empty_matrix(self):
        for name in WORKFLOWS:
            with self.subTest(workflow=name):
                text = self.workflow(name)
                plan = job_block(text, "plan-upgrades")
                self.assertIn("scripts/upgrade_baselines.py select --current-version", plan)
                self.assertIn("起点集合为空", plan)
                self.assertIn("GITHUB_OUTPUT", plan)
                self.assertNotIn("gh ", plan)
                upgrade = job_block(text, "upgrade-test")
                self.assertIn("include: ${{ fromJSON(needs.plan-upgrades.outputs.include) }}", upgrade)
                self.assertIn("needs: [", upgrade)
                self.assertIn("plan-upgrades", upgrade)
                self.assertIn("Origin = '${{ matrix.origin }}'", upgrade)
                self.assertIn("SourceState = '${{ matrix.source_state }}'", upgrade)

    def test_no_origin_is_skipped_and_no_failure_is_hidden(self):
        for name in WORKFLOWS:
            with self.subTest(workflow=name):
                text = self.workflow(name)
                upgrade = job_block(text, "upgrade-test")
                self.assertNotIn("continue-on-error", upgrade)
                self.assertNotIn("exclude:", upgrade)
                self.assertNotIn("if: false", upgrade)
                # 起点只能来自矩阵，工作流不得写死某个版本或跳过某个起点。
                self.assertNotIn("0.1.0", upgrade)
                self.assertNotIn("0.3.", upgrade)
                # 只有证据上传允许带条件；调用本身与作业级不得跳过起点。
                # release.yml 例外：作业级 if 只能来自发布判定。
                if name == "release.yml":
                    self.assertEqual(upgrade.count("if:"), 2)
                    self.assertIn("if: needs.gate.outputs.release == 'true'", upgrade)
                else:
                    self.assertEqual(upgrade.count("if:"), 1)
                    self.assertNotIn("  upgrade-test:\n    if:", text)

    def test_install_test_chain_runs_only_on_manual_dispatch(self):
        text = self.workflow("install-test.yml")
        chain = job_block(text, "upgrade-chain")
        self.assertIn("if: github.event_name == 'workflow_dispatch'", chain)
        self.assertIn("scripts/test_upgrade_chain.ps1", chain)
        self.assertIn("SourceState = '${{ matrix.source_state }}'", chain)

    def test_release_chain_runs_before_publish_and_shares_the_same_selection(self):
        text = self.workflow("release.yml")
        chain = job_block(text, "upgrade-chain")
        self.assertIn("scripts/test_upgrade_chain.ps1", chain)
        self.assertIn("SourceState = '${{ matrix.source_state }}'", chain)
        self.assertNotIn("Origin =", chain)
        publish = job_block(text, "publish")
        self.assertIn("upgrade-chain", publish.split("steps:")[0])
        self.assertIn("upgrade-test", publish.split("steps:")[0])
        with workflow_directory() as temporary:
            for state in ("present", "deleted"):
                for exit_code in (0, 37):
                    with self.subTest(state=state, exit=exit_code):
                        bound = self.invoke_chain(text, temporary, state, exit_code)
                        self.assertEqual(bound["version"], "0.3.3")
                        self.assertEqual(bound["commit"], SHA)
                        self.assertEqual(bound["state"], state)
                        self.assertEqual(bound["extra_arguments"], [])

    def invoke_chain(self, workflow_text, temporary, state, exit_code):
        block = run_block(workflow_text, CHAIN_MARKER)
        workspace = Path(temporary) / f"中文 影子 {state} {exit_code}"
        scripts = workspace / "scripts"
        scripts.mkdir(parents=True, exist_ok=True)
        installer = workspace / "installer/tokenscope-setup-0.3.3-amd64.exe"
        installer.parent.mkdir(parents=True, exist_ok=True)
        installer.write_bytes(b"inert, never executed")
        (installer.parent / "build-metadata.json").write_text(
            json.dumps({"installer_name": installer.name}), encoding="utf-8")
        declaration = re.search(r"^param\(\n.*?^\)", (ROOT / "scripts/test_upgrade_chain.ps1")
                                .read_text(encoding="utf-8-sig"), re.M | re.S)
        self.assertIsNotNone(declaration)
        (scripts / "test_upgrade_chain.ps1").write_text(declaration[0] + r'''
$bound = @{ installer=$InstallerPath; version=$AppVersion; commit=$ExpectedCommit;
    state=$SourceState; extra_arguments=@($args) }
[IO.File]::WriteAllText($env:TOKENSCOPE_UPGRADE_BOUND,($bound|ConvertTo-Json),[Text.UTF8Encoding]::new($false))
exit ([int]$env:TOKENSCOPE_UPGRADE_EXIT)
''', encoding="utf-8")
        for expression, value in (("needs.gate.outputs.version", "0.3.3"),
                                  ("needs.gate.outputs.sha", SHA),
                                  ("matrix.source_state", state)):
            placeholder = "${{ " + expression + " }}"
            self.assertEqual(block.count(placeholder), 1)
            block = block.replace(placeholder, value)
        self.assertNotIn("${{", block)
        runner = workspace / "invoke.ps1"
        runner.write_text('$ErrorActionPreference="Stop"\n' + block, encoding="utf-8")
        output = workspace / "bound.json"
        env = dict(os.environ, TOKENSCOPE_UPGRADE_BOUND=str(output),
                   TOKENSCOPE_UPGRADE_EXIT=str(exit_code))
        result = subprocess.run([shutil.which("pwsh"), "-NoProfile", "-File", str(runner)],
                                cwd=workspace, env=env, capture_output=True, check=False)
        self.assertEqual(result.returncode, exit_code,
                         result.stderr.decode("utf-8", errors="replace"))
        bound = json.loads(output.read_text(encoding="utf-8"))
        self.assertTrue(Path(bound.pop("installer")).samefile(installer))
        return bound

    def test_both_workflows_bind_exact_artifact_origin_source_state_and_propagate_failure(self):
        pwsh = shutil.which("pwsh")
        self.assertIsNotNone(pwsh, "升级契约要求 PowerShell 7")
        script = (ROOT / "scripts/test_upgrade.ps1").read_text(encoding="utf-8-sig")
        declaration = re.search(r"^param\(\n.*?^\)", script, re.M | re.S)
        self.assertIsNotNone(declaration)
        for workflow, dependency in WORKFLOWS.items():
            text = self.workflow(workflow)
            template = run_block(text, MARKER)
            for origin in ("0.1.0", "0.3.2"):
                for state in ("present", "deleted"):
                    block = template
                    for expression, value in ((f"needs.{dependency}.outputs.version", "0.3.3"),
                                              (f"needs.{dependency}.outputs.sha", SHA),
                                              ("matrix.origin", origin),
                                              ("matrix.source_state", state),
                                              ("matrix.legacy_preferences || 'auto'", "tombstone" if state == "deleted" else "auto")):
                        placeholder = "${{ " + expression + " }}"
                        self.assertEqual(block.count(placeholder), 1)
                        block = block.replace(placeholder, value)
                    self.assertNotIn("${{", block)
                    for exit_code in (0, 37):
                        with self.subTest(workflow=workflow, origin=origin, state=state,
                                          exit=exit_code), workflow_directory() as temporary:
                            workspace = Path(temporary) / "中文 影子"
                            scripts = workspace / "scripts"
                            scripts.mkdir(parents=True)
                            installer = workspace / "installer/tokenscope-setup-0.3.3-amd64.exe"
                            installer.parent.mkdir()
                            installer.write_bytes(b"inert, never executed")
                            (installer.parent / "build-metadata.json").write_text(
                                json.dumps({"installer_name": installer.name}), encoding="utf-8")
                            stub = declaration[0] + r'''
$bound = @{ installer=$InstallerPath; version=$AppVersion; commit=$ExpectedCommit;
    state=$SourceState; origin=$Origin; legacy_preferences=$LegacyPreferencesMode; extra_arguments=@($args) }
[IO.File]::WriteAllText($env:TOKENSCOPE_UPGRADE_BOUND,($bound|ConvertTo-Json),[Text.UTF8Encoding]::new($false))
exit ([int]$env:TOKENSCOPE_UPGRADE_EXIT)
'''
                            (scripts / "test_upgrade.ps1").write_text(stub, encoding="utf-8")
                            runner = workspace / "invoke.ps1"
                            runner.write_text('$ErrorActionPreference="Stop"\n' + block, encoding="utf-8")
                            output = workspace / "bound.json"
                            env = dict(os.environ, TOKENSCOPE_UPGRADE_BOUND=str(output),
                                       TOKENSCOPE_UPGRADE_EXIT=str(exit_code))
                            result = subprocess.run([pwsh,"-NoProfile","-File",str(runner)], cwd=workspace,
                                                    env=env,capture_output=True,check=False)
                            self.assertEqual(result.returncode,exit_code,result.stderr.decode("utf-8",errors="replace"))
                            bound = json.loads(output.read_text(encoding="utf-8"))
                            self.assertTrue(Path(bound.pop("installer")).samefile(installer))
                            self.assertEqual(bound,{"version":"0.3.3","commit":SHA,"state":state,
                                                    "origin":origin,"legacy_preferences":"tombstone" if state == "deleted" else "auto",
                                                    "extra_arguments":[]})


RELEASE_CONDITION = "if: needs.gate.outputs.release == 'true'"


class ReleaseSkipCase(unittest.TestCase):
    """版本没变时 Release 只跑 gate：下游作业一律按发布判定跳过。"""

    def setUp(self):
        self.text = (ROOT / ".github/workflows/release.yml").read_text(encoding="utf-8")

    def test_gate_publishes_the_release_decision_from_the_version_check(self):
        gate = job_block(self.text, "gate")
        self.assertIn("release: ${{ steps.version.outputs.release }}", gate)
        self.assertLess(gate.index("scripts/bump_version.py --check"),
                        gate.index("scripts/release_metadata.py"),
                        "版本检查必须仍然是 gate 的第一个校验步骤")
        self.assertLess(gate.index("id: version"),
                        gate.index("scripts/release_metadata.py"))

    def test_release_metadata_only_runs_when_the_version_changed(self):
        gate = job_block(self.text, "gate")
        identity = gate.split("id: metadata", 1)[1]
        self.assertEqual(identity.count("if: steps.version.outputs.release == 'true'"), 1)

    def test_every_downstream_job_waits_for_the_release_decision(self):
        jobs = self.text.split("\njobs:\n", 1)[1]
        names = re.findall(r"(?m)^  ([^\s#][^:\n]*):[ \t]*(?:#.*)?$", jobs)
        self.assertIn("gate", names)
        self.assertGreater(len(names), 1, "Release 必须包含 gate 以外的作业")
        for name in names:
            if name == "gate":
                continue
            with self.subTest(job=name):
                block = job_block(self.text, name)
                self.assertRegex(block, rf"(?m)^    {re.escape(RELEASE_CONDITION)}$",
                                 f"作业 {name} 缺少发布判定")


if __name__ == "__main__":
    unittest.main()
