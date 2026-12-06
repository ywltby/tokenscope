"""正式包扫描及构建记录检查，不执行安装器或启动进程载荷。"""

from pathlib import Path
import shutil
import subprocess
import unittest


ROOT = Path(__file__).resolve().parent.parent
PWSH = shutil.which("pwsh")


@unittest.skipUnless(PWSH, "Windows PowerShell 契约")
class GoPackageSmokeCase(unittest.TestCase):
    def check(self, program):
        source = "$ErrorActionPreference='Stop'\n. ./scripts/verify_go_package.ps1\n" + program
        result = subprocess.run([PWSH, "-NoProfile", "-NonInteractive", "-Command", source], cwd=ROOT,
                                capture_output=True, encoding="utf-8", check=False)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn("verified contract", result.stdout)

    def test_probe_detects_both_encodings_but_not_migration_text(self):
        self.check("""
$ascii = [Text.Encoding]::ASCII.GetBytes('xCreateCoreWebView2EnvironmentWithOptionsx')
$wide = [Text.Encoding]::Unicode.GetBytes('xWebView2Loader.dllx')
$legal = [Text.Encoding]::UTF8.GetBytes('migrate legacy WebView2 settings from Local Storage')
if (@(Find-PackagedWebViewSymbols $ascii).Count -ne 1) { throw 'ASCII loader not detected' }
if (@(Find-PackagedWebViewSymbols $wide).Count -ne 1) { throw 'UTF-16 loader not detected' }
if (@(Find-PackagedWebViewSymbols $legal).Count -ne 0) { throw 'migration text is not an API symbol' }
Write-Output 'verified contract'
""")

    def test_build_contract_rejects_acceptance_cgo_and_replaced_dependency(self):
        self.check('''
$info = @('path github.com/ywltby/tokenscope/cmd/tokenscope',
    'dep github.com/egoist/mygo v0.11.1 h1:example',
    'build GOOS=windows', 'build GOARCH=amd64', 'build CGO_ENABLED=0',
    'build -tags=mygo_nowebview,mygo_noinspector')
Assert-PackagedBuild $info
foreach ($changed in @('build -tags=mygo_nowebview,mygo_noinspector,acceptance', 'build CGO_ENABLED=1', '=> ../fork (devel)')) {
    $blocked = $false
    try { Assert-PackagedBuild ($info + $changed) } catch { $blocked = $true }
    if (-not $blocked) { throw "invalid build was accepted: $changed" }
}
Write-Output 'verified contract'
''')

    def test_smoke_labels_dirty_source_separately_from_the_commit(self):
        self.check('''
$sha = '0123456789012345678901234567890123456789'
$stamp = Get-PackagedSourceStamp @("build vcs.revision=$sha", 'build vcs.modified=true')
if ($stamp.commit -cne $sha -or $stamp.dirty -ne $true) { throw 'missing dirty source evidence' }
$blocked = $false
try { Get-PackagedSourceStamp @("build vcs.revision=$sha") } catch { $blocked = $true }
if (-not $blocked) { throw 'source stamp silently guessed a clean build' }
Write-Output 'verified contract'
''')

    def test_smoke_evidence_cannot_target_real_data_or_reuse_stale_witnesses(self):
        self.check('''
$protected = Join-Path $env:USERPROFILE '.tokenscope'
$blocked = $false
try { Assert-PackageEvidencePath (Join-Path $protected 'proof') $protected } catch { $blocked = $true }
if (-not $blocked -or -not (Get-Command Assert-PackageEvidencePath -ErrorAction Stop)) { throw 'missing evidence isolation' }
Assert-PackageEvidencePath (Join-Path $env:TEMP ('ts-uncreated-' + [Guid]::NewGuid().ToString('N'))) $protected
Write-Output 'verified contract'
''')
