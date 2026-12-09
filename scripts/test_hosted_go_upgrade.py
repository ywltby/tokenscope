"""Current package and hosted runtime boundary contracts without launching an app."""
import json
import os
import struct
import subprocess
import sys
import unittest
from pathlib import Path

try:
    from .workflow_test_temp import workflow_directory
except ImportError:
    from workflow_test_temp import workflow_directory

ROOT = Path(__file__).resolve().parent.parent


def source(path):
    return (ROOT / path).read_text(encoding="utf-8")


class HostedGoUpgradeCase(unittest.TestCase):
    def test_product_and_race_paths_do_not_require_old_toolchains(self):
        setup = source(".github/actions/setup/action.yml")
        checks = source(".github/actions/checks/action.yml")
        self.assertIn("actions/setup-go@", setup)
        self.assertIn("1.27.x", setup)
        self.assertIn("gcc", setup)
        self.assertNotRegex(setup + checks, r"(?im)\b(?:pnpm|playwright|cargo|rustup|setup-node)\b")
        for args in ("", " --acceptance", " --race", " --acceptance --race"):
            self.assertIn("python -B scripts/run_go_tests.py" + args + "\n", checks)
        self.assertIn("go vet '-tags=mygo_nowebview,acceptance' ./...", checks)
        ci = source(".github/workflows/ci.yml")
        self.assertRegex(ci, r"(?m)^  gate:$")

    def test_native_workflow_runs_the_single_go_suite(self):
        workflow = source(".github/workflows/ui-e2e.yml")
        self.assertRegex(workflow, r"(?m)^  native-ui:$")
        self.assertIn("go run ./cmd/native-acceptance --scenario all", workflow)
        self.assertNotRegex(workflow, r"(?im)^.*(?:\bpnpm\b|\bnode frontend|\b-Legacy\b).*")
        recorder = source("scripts/record-acceptance-build.ps1")
        self.assertIn("mygo_nowebview,acceptance", recorder)
        self.assertNotRegex(recorder, r"(?i)-legacy|\bcargo\b|tauri/custom-protocol")

    def test_hosted_workflows_run_one_verified_mapped_payload(self):
        for name in ("install-test", "release"):
            with self.subTest(workflow=name):
                workflow = source(f".github/workflows/{name}.yml")
                self.assertEqual(workflow.count("go tool mygo build -platform windows/amd64"), 1)
                self.assertIn("verify_go_package.ps1", workflow)
                self.assertIn("build/windows-amd64/tokenscope.exe", workflow)
                self.assertIn("installer_name", workflow)
                self.assertNotIn("Get-ChildItem installer/*-setup.exe", workflow)
        workflow = source(".github/workflows/install-test.yml")
        self.assertEqual(workflow.count("name: install-build-${{ github.run_id }}"), 3)
        self.assertGreaterEqual(workflow.count("ref: ${{ needs.install-test.outputs.sha }}"), 3)
        evidence = source("scripts/upgrade_test_helpers.ps1")
        self.assertRegex(evidence, r"installer_sha256\s*=")
        self.assertRegex(evidence, r"current_commit\s*=")

    def test_current_app_is_not_preapproved_and_uses_native_invoke(self):
        fresh = source("scripts/test_install.ps1")
        self.assertNotRegex(fresh, r"(?im)^privacy_policy_(?:accepted|revision)\s*=")
        standalone = ROOT / "scripts/installed_native_uia.ps1"
        self.assertTrue(standalone.is_file(), "正式安装验收缺少独立 UIA 客户端")
        uia = standalone.read_text(encoding="utf-8")
        for token in ("AutomationElement", "FromHandle", "ProcessId", "ControlType", "InvokePattern", ".Invoke()"):
            self.assertIn(token, uia)
        self.assertNotRegex(uia, r"(?i)SendKeys|mouse_event|MYGO_AUTOMATION|ensure-test-consent")
        upgrade = source("scripts/upgrade_test_helpers.ps1")
        self.assertIn("Invoke-InstalledNativeConsent", fresh)
        self.assertIn("Invoke-InstalledNativeConsent", upgrade)
        self.assertIn("Wait-NativeSummary", upgrade)
        self.assertIn("Wait-CurrentSummary", upgrade, "真实历史程序继续保留自身日志判据")

    def test_shared_directories_and_history_are_compared_by_bytes(self):
        common = source("scripts/installer_helpers.ps1")
        self.assertIn("SystemComponent", common)
        self.assertIn("user-backup.txt", source("scripts/upgrade_install_evidence.ps1"))
        self.assertNotRegex(common, r"(?im)Remove-Item\s+.*-Recurse")
        self.assertIn("0.1.0", source("scripts/upgrade_test_helpers.ps1"))

    def test_shared_directory_rejection_precedes_default_install_and_preserves_the_old_owner(self):
        upgrade = source("scripts/upgrade_test_helpers.ps1")
        custom = source("scripts/upgrade_install_evidence.ps1")
        body = upgrade.split("function Install-UpgradeCurrent", 1)[1].split("function", 1)[0]
        self.assertLess(body.index("Assert-GoInstallerRefusesOldCustomDir"), body.index("Install-UpgradePackage"))
        self.assertIn("-InstallDirectory $Case.OldCustomDir -ExpectRejected", custom)
        self.assertIn("old_owner_executable_sha256", custom)

    def test_native_installer_exercises_the_same_package_against_each_higher_registration(self):
        fresh = source("scripts/test_install.ps1")
        upgrade = source("scripts/upgrade_install_evidence.ps1")
        self.assertIn("Assert-GoInstallerRejectsDowngrade -InstallerPath $InstallerPath", fresh)
        self.assertIn("Assert-GoInstallerRejectsDowngrade -InstallerPath $Case.InstallerPath", upgrade)
        guard = source("build/installer.nsh")
        both_modes = guard.split("!macro customInit", 1)[1].split("!macroend", 1)[0]
        self.assertLess(both_modes.index("Call TSPreventDowngrade"), both_modes.index("IfSilent"))
        self.assertIn("Call TSPreventDowngrade", guard.split('Section "-TokenScopeGuard"', 1)[1].split("SectionEnd", 1)[0])

    def test_original_historical_reverse_wizard_is_read_only_and_reports_the_silent_limit(self):
        custom = source("scripts/upgrade_install_evidence.ps1")
        reverse = custom.split("function Complete-OldCustomDirEvidence", 1)[1]
        self.assertNotIn("Invoke-SilentInstall -Path $Case.OldInstallerPath", reverse)
        self.assertIn("Invoke-LegacyInteractiveDowngradeProbe", reverse)
        self.assertIn("Assert-InstallerGuardUnchanged", reverse)
        self.assertIn("not_supported_by_legacy_policy", reverse)
        self.assertIn("unsupported_tauri_16221", reverse)
        self.assertIn("interactive_downgrade_option_disabled", reverse)
        self.assertIn("16221", source("docs/releasing.md"))

    def test_leveldb_cases_are_physical_and_keep_distinct_timezone_assertions(self):
        from scripts.hosted_upgrade_evidence import build_leveldb
        writable, migration = build_leveldb("legacy-wins")
        _, protected = build_leveldb("toml-wins")
        tombstone, deleted = build_leveldb("tombstone")
        self.assertEqual(writable["CURRENT"], b"MANIFEST-000007\n")
        self.assertEqual(migration["timezone"], "UTC")
        self.assertEqual(protected["timezone"], "Asia/Shanghai")
        self.assertIsNone(deleted["timezone"])
        _, _, record_class = struct.unpack_from("<IHB", writable["MANIFEST-000007"])
        self.assertEqual(record_class, 1)
        self.assertIn(b"tokenscope-tz", tombstone["000005.log"])
        self.assertNotEqual(writable["000005.log"], tombstone["000005.log"])

    def test_python_fixture_and_receipt_use_the_product_leveldb_reader(self):
        # 把临时测试叠加到真实 Go package，既不修改产品代码也不启动 GUI。
        from scripts.hosted_upgrade_evidence import MODES, build_leveldb, snapshot, verify
        revision = json.loads(subprocess.check_output(
            [sys.executable, "-B", "scripts/upgrade_baselines.py", "privacy-revision"], cwd=ROOT,
        ))["privacy_revision"]
        self.assertIsInstance(revision, int)

        with workflow_directory("tokenscope-hosted-leveldb-") as temp:
            source = temp / "reader_test.go"
            source.write_text(r'''package settings

import (
    "os"
    "path/filepath"
    "testing"
)

func TestHostedPhysicalLevelDBFixture(t *testing.T) {
    for _, name := range []string{"legacy-wins", "toml-wins", "tombstone"} {
        t.Run(name, func(t *testing.T) {
            root := filepath.Join(os.Getenv("TOKENSCOPE_SYNTHETIC_HOSTED_LEVELDB_PROBE"), name)
            toml := filepath.Join(root, "settings.toml")
            old := filepath.Join(root, "leveldb")
            changed, err := migrateLegacyPrefs(toml, func() (string,error) { return old,nil }, readLegacyLocalStorage)
            if err != nil || !changed { t.Fatalf("wanted migration, changed=%v err=%v", changed, err) }
            changed, err = migrateLegacyPrefs(toml, func() (string,error) {
                t.Fatal("second migration tried reading")
                return "",nil
            }, readLegacyLocalStorage)
            if err != nil || changed { t.Fatalf("restart changed=%v err=%v", changed, err) }
        })
    }
}
''', encoding="utf-8")
            overlay = temp / "overlay.json"
            target = ROOT / "internal/core/settings/hosted_physical_leveldb_fixture_test.go"
            overlay.write_text(json.dumps({"Replace": {str(target): str(source)}}), encoding="utf-8")
            originals = {}
            for mode in MODES:
                case = temp / mode
                db = case / "leveldb"
                db.mkdir(parents=True)
                files, expected = build_leveldb(mode)
                for name, body in files.items():
                    (db / name).write_bytes(body)
                seed = case / "seed.json"
                seed.write_text(json.dumps({"leveldb_entries": snapshot(db)}), encoding="utf-8")
                originals[mode] = (seed, expected)
                settings = (f"privacy_policy_accepted = true\nprivacy_policy_revision = {revision}\n"
                            f"user_agreement_accepted = true\nuser_agreement_revision = {revision}\n")
                if mode == "toml-wins":
                    settings += 'timezone = "Asia/Shanghai"\n'
                (case / "settings.toml").write_text(settings, encoding="utf-8")
            env = dict(os.environ, CGO_ENABLED="0", GOFLAGS="-tags=mygo_nowebview",
                       TOKENSCOPE_SYNTHETIC_HOSTED_LEVELDB_PROBE=str(temp))
            command = subprocess.run(["go", "test", "-overlay", str(overlay), "-count=1", "-run",
                                      "^TestHostedPhysicalLevelDBFixture$", "./internal/core/settings"],
                                     check=False, cwd=ROOT, env=env, capture_output=True)
            self.assertEqual(command.returncode, 0, command.stdout + command.stderr)
            for mode, (seed, expected) in originals.items():
                with self.subTest(mode=mode):
                    result = verify(temp / mode / "leveldb", temp / mode / "settings.toml", seed, expected)
                    self.assertTrue(result["leveldb_unchanged"])

    def test_read_audit_requires_a_same_pid_positive_control_and_rejects_preclick_reads(self):
        from scripts.hosted_upgrade_evidence import read_observation

        objects = [r"C:\\synthetic\\Leveldb\\CURRENT", r"C:\\synthetic\\history.db",
                   r"C:\\synthetic\\Leveldb\\MANIFEST-000007", r"C:\\synthetic\\Leveldb\\000005.log"]
        start, click, end = 10, 20, 30
        def read(path, instant, pid=42, mask="0x1"):
            return {"path": path, "tick": instant, "pid": pid, "mask": mask}
        # 不同 PID 的同路径、正确 PID 的相似路径、仅取文件属性，均非被测内容读取。
        shared_noise = [
            read(objects[0], 14, pid=49),
            read(objects[0] + ".other", 15),
            read(objects[1], 16, mask="0x80"),
            read(objects[0], 9),
            read(objects[0], 31),
        ]
        positive = [read(path.lower(), 24) for path in objects]
        scope = dict(pid=42, start=start, click=click, end=end, objects=objects,
                     required_after=objects)
        receipt = read_observation(shared_noise + positive, **scope)
        self.assertTrue(receipt["pass"])
        self.assertTrue(receipt["positive_control"])
        self.assertFalse(read_observation(shared_noise + positive[:-1], **scope)["pass"])
        prebusiness = read_observation(shared_noise + positive + [read(objects[1], 17)], **scope)
        self.assertFalse(prebusiness["pass"])
        self.assertEqual(len(prebusiness["before_click_reads"]), 1)


if __name__ == "__main__":
    unittest.main()
