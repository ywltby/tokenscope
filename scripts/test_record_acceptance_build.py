"""受控 Go 验收构建记录契约。真实 PowerShell 脚本配合惰性 go/git 替身。"""
import hashlib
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
RECORDER = ROOT / "scripts/record-acceptance-build.ps1"
WORKFLOW = ROOT / ".github/workflows/ui-e2e.yml"
RECORD = ROOT / "internal/e2e/buildrecord.go"
SHA = "a" * 40
COMMAND = "go build -tags mygo_nowebview,acceptance -o build/acceptance/tokenscope.exe ./cmd/tokenscope"
MOCK_PAYLOAD = b"fixture only, never launched"


class RecordAcceptanceBuildCase(unittest.TestCase):
    def setUp(self):
        self.recorder = RECORDER.read_text(encoding="utf-8")
        self.go_record = RECORD.read_text(encoding="utf-8")

    def test_controlled_build_command_matches_the_native_preflight(self):
        self.assertIn(f"$buildCommand = '{COMMAND}'", self.recorder)
        self.assertIn(f'const BuildCommand = "{COMMAND}"', self.go_record)
        self.assertNotRegex(self.recorder, r"(?i)-legacy|\bcargo\b|tauri/custom-protocol")
        self.assertIn("build/acceptance/tokenscope.exe", self.recorder)

    def test_native_tray_owner_probe_targets_mygo_hidden_window_and_named_id(self):
        probe = (ROOT / "scripts/read-tray-icon-owner.ps1").read_text(encoding="utf-8")
        driver = (ROOT / "internal/e2e/scenarios_single_instance.go").read_text(encoding="utf-8")
        for required in ("[switch]$MyGo", "MyGoApp", "main-tray", "16777619", "0x80000000"):
            self.assertIn(required, probe)
        self.assertIn('"-MyGo"', driver)

    def test_identity_does_not_trust_the_marker_or_ci_claim_alone(self):
        for predicate in ('b.BuildCommand != BuildCommand', 'b.TreeClean == nil',
                          'b.SourceCommit', 'sha != b.ArtifactSHA', 'buildinfo.ReadFile(opt.Exe)',
                          'fields["CGO_ENABLED"] != "0"', 'fields["-tags"] != "mygo_nowebview,acceptance"',
                          'd.Replace == nil', 'b.Identity = "assumed"', 'CI requires a clean acceptance build'):
            self.assertIn(predicate, self.go_record)
        self.assertNotIn('b.Identity = "verified"', self.go_record)
        harness = (ROOT / "internal/e2e/harness.go").read_text(encoding="utf-8")
        suite = harness.split("func Run(", 1)[1]
        self.assertLess(suite.index("verifyBuild(ctx, opt)"), suite.index("newCase("))

    def test_workflow_uses_the_recorder_and_declared_default_go_paths(self):
        workflow = WORKFLOW.read_text(encoding="utf-8")
        self.assertIn("./scripts/record-acceptance-build.ps1", workflow)
        self.assertNotIn("go build ", workflow)
        cli = (ROOT / "cmd/native-acceptance/main.go").read_text(encoding="utf-8")
        self.assertIn('"build/acceptance/tokenscope.exe"', cli)
        self.assertIn('"qa-artifacts/acceptance-build/build-record.json"', cli)

    def run_probe(self, root, *, wrong_exe=False):
        scripts = root / "scripts"
        scripts.mkdir(exist_ok=True)
        shutil.copyfile(RECORDER, scripts / "record.ps1")
        caller = root / "caller.ps1"
        caller.write_text(r'''
$ErrorActionPreference = 'Stop'
function go {
    if ($args[0] -ne 'build') { throw 'not a build invocation' }
    $output = Join-Path (Get-Location) $args[([Array]::IndexOf($args,'-o') + 1)]
    [IO.Directory]::CreateDirectory((Split-Path -Parent $output)) | Out-Null
    [IO.File]::WriteAllText($output,'fixture only, never launched')
    $observed = @{ args=@($args); flags=$env:GOFLAGS; cgo=$env:CGO_ENABLED }
    [IO.File]::WriteAllText($env:TOKENSCOPE_RECORD_COMMAND,($observed | ConvertTo-Json -Depth 4))
    $global:LASTEXITCODE = 0
}
function git {
    $global:LASTEXITCODE = 0
    if ($args -contains 'rev-parse') { return ('a' * 40) }
    if ($args -contains 'status') { return ' M fixture.go' }
    throw 'unexpected git probe'
}
if ($env:TOKENSCOPE_RECORD_WRONG -eq 'yes') {
    & (Join-Path $PSScriptRoot 'scripts/record.ps1') -Exe 'arbitrary.exe'
} else {
    & (Join-Path $PSScriptRoot 'scripts/record.ps1') -SkipBuild
}
if ($env:CGO_ENABLED -ne '1' -or $env:GOFLAGS -ne '-mod=readonly') {
    throw 'build environment leaked into the caller'
}
''', encoding="utf-8")
        pwsh = shutil.which("pwsh")
        self.assertIsNotNone(pwsh)
        invocation = root / "invocation.json"
        result = subprocess.run([pwsh, "-NoProfile", "-NonInteractive", "-File", str(caller)],
                                env=dict(os.environ, TOKENSCOPE_RECORD_COMMAND=str(invocation),
                                         TOKENSCOPE_RECORD_WRONG="yes" if wrong_exe else "no",
                                         GITHUB_ACTIONS="true", GITHUB_RUN_ID="123",
                                         CGO_ENABLED="1", GOFLAGS="-mod=readonly"),
                                capture_output=True, check=False, cwd=root)
        return result, invocation

    def test_skipbuild_still_executes_pinned_command_and_records_provenance(self):
        with workflow_directory() as root:
            result, invocation = self.run_probe(root)
            self.assertEqual(result.returncode, 0, result.stderr)
            command = json.loads(invocation.read_text(encoding="utf-8"))
            self.assertEqual(command["args"], COMMAND.split()[1:])
            self.assertEqual(command["cgo"], "0")
            self.assertEqual(command["flags"], "-tags=mygo_nowebview")
            record = json.loads((root / "qa-artifacts/acceptance-build/build-record.json").read_text(encoding="utf-8"))
            self.assertEqual(record["kind"], "tokenscope-acceptance-build")
            self.assertEqual(record["artifact_sha256"], hashlib.sha256(MOCK_PAYLOAD).hexdigest())
            self.assertEqual(record["source_commit"], SHA)
            self.assertEqual(record["tags"], ["mygo_nowebview", "acceptance"])
            self.assertEqual(record["builder"], "ci")
            self.assertFalse(record["tree_clean"])
            self.assertEqual(record["tree_dirty_count"], 1)
            self.assertEqual(record["ci"]["run_id"], "123")
            self.assertTrue(Path(record["artifact_path"]).samefile(root / "build/acceptance/tokenscope.exe"))

    def test_exe_override_cannot_register_an_arbitrary_file(self):
        with workflow_directory() as root:
            result, invocation = self.run_probe(root, wrong_exe=True)
            self.assertNotEqual(result.returncode, 0)
            self.assertFalse(invocation.exists())
            self.assertFalse((root / "qa-artifacts/acceptance-build/build-record.json").exists())


if __name__ == "__main__":
    unittest.main()
