"""用实际 workflow 的 PowerShell 调用块验证安装参数与退出码契约。

只在临时影子工作区运行：test_install.ps1 替身采用生产脚本的参数声明，
记录绑定结果后退出，不执行安装、注册表操作或默认用户目录写入。
"""

from __future__ import annotations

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
WORKFLOWS = (
    ("install-test.yml",
     "Run install / first-launch migration / reinstall / uninstall scenarios",
     "current-installer",
     "${{ steps.app_version.outputs.version }}"),
    ("release.yml",
     "Install / first-launch migration / reinstall / uninstall scenarios",
     "installer", "${{ needs.gate.outputs.version }}"),
)
VERSION = "1.2.3"
SHA = "a" * 40
OLD_URL = "https://example.invalid/旧包/old-setup.exe"
OLD_HASH = "a" * 64


def installation_block(workflow: str, step: str, version_expression: str) -> str:
    """提取唯一的安装步骤 run 块，保留实际调用语句，不重写其实现。"""
    text = (ROOT / ".github/workflows" / workflow).read_text(encoding="utf-8")
    marker = f"      - name: {step}\n"
    if text.count(marker) != 1:
        raise ValueError(f"{workflow}: 安装步骤不是唯一命中")
    tail = text.split(marker, 1)[1]
    match = re.search(r"^        run: \|\n((?:          .*\n|\n)+)", tail, re.M)
    if match is None:
        raise ValueError(f"{workflow}: 没有安装 run 块")
    block = "\n".join(line[10:] for line in match[1].splitlines()) + "\n"
    if block.count(version_expression) != 1:
        raise ValueError(f"{workflow}: 缺少唯一版本输出引用")
    sha_expression = version_expression.replace(".version", ".sha")
    if block.count(sha_expression) != 1:
        raise ValueError(f"{workflow}: 缺少唯一提交输出引用")
    block = block.replace(version_expression, VERSION).replace(sha_expression, SHA)
    if "${{" in block:
        raise ValueError(f"{workflow}: 安装 run 块含未替换的表达式")
    return block


def parameter_probe() -> str:
    production = (ROOT / "scripts/test_install.ps1").read_text(encoding="utf-8-sig")
    declaration = re.search(r"^param\(\n.*?^\)", production, re.M | re.S)
    if declaration is None:
        raise ValueError("生产安装脚本缺少参数声明")
    return declaration[0] + r'''
$payload = @{
    installer = $InstallerPath
    version = $AppVersion
    commit = $ExpectedCommit
    extra_arguments = @($args)
}
[System.IO.File]::WriteAllText(
    $env:TOKENSCOPE_BINDING_RESULT,
    ($payload | ConvertTo-Json -Depth 4),
    [System.Text.UTF8Encoding]::new($false)
)
exit ([int]$env:TOKENSCOPE_BINDING_EXIT)
'''


class InstallWorkflowCase(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.pwsh = shutil.which("pwsh")
        if cls.pwsh is None:
            raise RuntimeError("安装调用契约要求 PowerShell 7（pwsh）")
        cls.probe = parameter_probe()

    def invoke(self, workflow, step, artifact_dir, version_expression,
               old_url, old_hash, exit_code):
        with workflow_directory(prefix="tokenscope-workflow-") as parent:
            workspace = Path(parent) / "中文 影子工作区"
            scripts = workspace / "scripts"
            scripts.mkdir(parents=True)
            (scripts / "test_install.ps1").write_text(self.probe, encoding="utf-8")
            installer = workspace / artifact_dir / f"tokenscope-setup-{VERSION}-amd64.exe"
            installer.parent.mkdir(parents=True)
            installer.write_bytes(b"inert fixture, never executed")
            (installer.parent / "build-metadata.json").write_text(
                json.dumps({"installer_name": installer.name}), encoding="utf-8")
            (installer.parent / "foreign-setup.exe").write_bytes(b"unrelated, never executed")
            runner = workspace / "invoke.ps1"
            runner.write_text(
                '$ErrorActionPreference = "Stop"\n'
                + installation_block(workflow, step, version_expression),
                encoding="utf-8",
            )
            result_path = workspace / "bound.json"
            env = os.environ.copy()
            env.update(OLD_INSTALLER_URL=old_url, OLD_INSTALLER_SHA256=old_hash,
                       TOKENSCOPE_BINDING_RESULT=str(result_path),
                       TOKENSCOPE_BINDING_EXIT=str(exit_code))
            result = subprocess.run(
                [self.pwsh, "-NoProfile", "-NonInteractive", "-File", str(runner)],
                cwd=workspace, env=env, capture_output=True, check=False,
            )
            self.assertEqual(result.returncode, exit_code,
                             result.stderr.decode("utf-8", errors="replace"))
            self.assertTrue(result_path.is_file(), "安装替身未被调用")
            bound = json.loads(result_path.read_text(encoding="utf-8"))
            # Runner 的 TEMP 可用 8.3 短名，Get-ChildItem.FullName 会展开长名。
            # 必须指向同一个实际产物；字符串不同不代表安装器不同。
            actual_installer = Path(bound.pop("installer"))
            self.assertTrue(actual_installer.is_absolute(), "安装器路径必须是绝对路径")
            self.assertTrue(actual_installer.is_file(), "安装器路径必须存在")
            self.assertTrue(actual_installer.samefile(installer), "必须调用预期安装产物")
            self.assertEqual(bound, {
                "version": VERSION,
                "commit": SHA,
                "extra_arguments": [],
            })

    def check_workflows(self, exit_code):
        for workflow in WORKFLOWS:
            for old_url, old_hash in (("", ""), (OLD_URL, ""),
                                      ("", OLD_HASH), (OLD_URL, OLD_HASH)):
                with self.subTest(workflow=workflow[0], old_url=old_url,
                                  old_hash=old_hash, exit_code=exit_code):
                    self.invoke(*workflow, old_url, old_hash, exit_code)

    def test_required_arguments_bind_by_name_and_legacy_variables_are_ignored(self):
        self.check_workflows(exit_code=0)

    def test_installer_failure_exit_code_is_propagated(self):
        self.check_workflows(exit_code=37)

    def test_installed_directory_handles_nsis_quotes(self):
        production = (ROOT / "scripts/installer_helpers.ps1").read_text(encoding="utf-8-sig")
        function = re.search(r"^function Get-UninstallEntry \{\n.*?^\}",
                             production, re.M | re.S)
        self.assertIsNotNone(function, "缺少生产注册项读取函数")
        probe = function[0] + r'''
function Get-ChildItem {
    [CmdletBinding()] param([string]$LiteralPath)
    [pscustomobject]@{ PSPath = "foreign" }
    [pscustomobject]@{ PSPath = "hidden" }
    [pscustomobject]@{ PSPath = "tokenscope" }
}
function Get-ItemProperty {
    [CmdletBinding()] param([string]$LiteralPath)
    if ($LiteralPath -eq "foreign") { return [pscustomobject]@{ DisplayName = "Other" } }
    if ($LiteralPath -eq "hidden") { return [pscustomobject]@{ DisplayName = "TokenScope Hidden"; SystemComponent = 1 } }
    return (Get-Content $env:TOKENSCOPE_REGISTRY_INPUT -Raw | ConvertFrom-Json)
}
$UninstallKeyRoot = "mock-registry"
$entry = Get-UninstallEntry
$exe = Join-Path $entry.InstallLocation "tokenscope.exe"
[System.IO.File]::WriteAllText(
    $env:TOKENSCOPE_BINDING_RESULT,
    (@{ entry = $entry; exe = $exe } | ConvertTo-Json -Depth 4),
    [System.Text.UTF8Encoding]::new($false)
)
'''
        for quoted in (False, True):
            with self.subTest(quoted=quoted), workflow_directory() as parent:
                directory = Path(parent) / "TokenScope 中文目录"
                directory.mkdir()
                exe = directory / "tokenscope.exe"
                exe.write_bytes(b"inert fixture, never executed")
                original = {"DisplayName": "TokenScope", "DisplayVersion": VERSION,
                            "InstallLocation": f'"{directory}"' if quoted else str(directory),
                            "UninstallString": f'"{directory / "uninstall.exe"}"'}
                source = Path(parent) / "registry.json"
                source.write_text(json.dumps(original, ensure_ascii=False), encoding="utf-8")
                runner = Path(parent) / "registry-probe.ps1"
                runner.write_text('$ErrorActionPreference = "Stop"\n' + probe, encoding="utf-8")
                result_path = Path(parent) / "result.json"
                env = os.environ.copy()
                env.update(TOKENSCOPE_REGISTRY_INPUT=str(source),
                           TOKENSCOPE_BINDING_RESULT=str(result_path))
                result = subprocess.run(
                    [self.pwsh, "-NoProfile", "-NonInteractive", "-File", str(runner)],
                    env=env, capture_output=True, check=False,
                )
                self.assertEqual(result.returncode, 0,
                                 result.stderr.decode("utf-8", errors="replace"))
                payload = json.loads(result_path.read_text(encoding="utf-8"))
                self.assertTrue(Path(payload["exe"]).samefile(exe))
                expected = dict(original, InstallLocation=str(directory))
                self.assertEqual(payload["entry"], expected)


if __name__ == "__main__":
    unittest.main()
