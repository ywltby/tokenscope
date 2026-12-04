"""验收构建记录三处一致性：JS 常量、记录脚本与工作流。

只读源码文本，不构建、不启动 Native、不访问真实用户数据。
"""

from pathlib import Path
import re
import unittest

ROOT = Path(__file__).resolve().parent.parent
LIB = ROOT / "frontend/scripts/lib/native-single-instance.mjs"
RECORDER = ROOT / "scripts/record-acceptance-build.ps1"
WORKFLOW = ROOT / ".github/workflows/ui-e2e.yml"
DRIVER = ROOT / "frontend/scripts/native-acceptance.mjs"

CARGO = ("cargo build --locked -p tokenscope-app --release "
         "--features acceptance,tauri/custom-protocol --bin tokenscope")


def js_constant(text, name):
    match = re.search(rf'export const {name} =\s*\n?\s*"([^"]+)"', text)
    if not match:
        match = re.search(rf'export const {name} = "([^"]+)"', text)
    assert match, f"{name} 未导出"
    return match[1]


class RecordAcceptanceBuildCase(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.lib = LIB.read_text(encoding="utf-8")
        cls.recorder = RECORDER.read_text(encoding="utf-8")
        cls.workflow = WORKFLOW.read_text(encoding="utf-8")
        cls.driver = DRIVER.read_text(encoding="utf-8")

    def test_default_go_build_uses_both_tags_and_no_cgo(self):
        self.assertIn("go build -tags mygo_nowebview,acceptance -o build/acceptance/tokenscope.exe ./cmd/tokenscope", self.recorder)
        self.assertIn("$env:CGO_ENABLED = '0'", self.recorder)
        self.assertIn("tags            = @('mygo_nowebview', 'acceptance')", self.recorder)
        self.assertIn("./scripts/record-acceptance-build.ps1 -Legacy", self.workflow)

    def test_native_tray_owner_probe_targets_mygo_hidden_window_and_named_id(self):
        probe = (ROOT / "scripts/read-tray-icon-owner.ps1").read_text(encoding="utf-8")
        driver = (ROOT / "internal/e2e/scenarios_single_instance.go").read_text(encoding="utf-8")
        for required in ("[switch]$MyGo", "MyGoApp", "main-tray", "16777619", "0x80000000"):
            self.assertIn(required, probe)
        self.assertIn('"-MyGo"', driver)

    def test_build_command_matches_across_js_and_recorder(self):
        self.assertEqual(js_constant(self.lib, "ACCEPTANCE_BUILD_COMMAND"), CARGO)
        self.assertIn(f"$buildCommand = '{CARGO}'", self.recorder)

    def test_record_kind_matches_across_js_and_recorder(self):
        kind = js_constant(self.lib, "ACCEPTANCE_BUILD_RECORD_KIND")
        self.assertEqual(kind, "tokenscope-acceptance-build")
        self.assertIn(f"kind            = '{kind}'", self.recorder)

    def test_recorder_records_hash_commit_and_features(self):
        for required in ("Get-FileHash -Algorithm SHA256", "artifact_sha256",
                         "git -C $repo rev-parse HEAD", "source_commit",
                         "features        = @('acceptance', 'tauri/custom-protocol')"):
            with self.subTest(required=required):
                self.assertIn(required, self.recorder)

    def test_skipbuild_cannot_skip_the_controlled_command(self):
        # -SkipBuild 语义收窄：受控命令永远执行（增量 no-op），否则任何普通 PE
        # 的哈希都能被登记进记录并获得 verified。
        body = self.recorder[self.recorder.index("[switch]$SkipBuild"):]
        # 不再存在"if (-not $SkipBuild) { 构建 }"的跳过分支：命令调用必须无条件出现
        self.assertNotIn("if (-not $SkipBuild) {", body)
        self.assertIn("& $cargoProgram @cargoArguments", body)
        # 文档说明必须保留收窄语义，防止回归
        self.assertIn("不能跳过命令本身", self.recorder)

    def test_exe_parameter_is_pinned_to_the_controlled_artifact(self):
        # -Exe 收窄：登记路径必须是 target/release/tokenscope.exe，登记其他
        # 路径的哈希会让任意文件获得验收身份。
        self.assertIn("$controlledArtifact = Join-Path $repo 'target/release/tokenscope.exe'",
                      self.recorder)
        self.assertIn("只接受受控构建的实际产物", self.recorder)
        self.assertIn("拒绝登记", self.recorder)

    def test_record_carries_tree_state_and_lib_requires_it(self):
        # 登记侧写入 tree_clean / tree_dirty_count；lib 侧把 tree_clean 设为
        # 必填——旧格式/手写记录无法通过 parse。
        self.assertIn("tree_clean", self.recorder)
        self.assertIn("tree_dirty_count", self.recorder)
        self.assertIn("git -C $repo status --porcelain", self.recorder)
        lib_parse = self.lib[self.lib.index("export function parseAcceptanceBuildRecord"):]
        lib_parse = lib_parse[:lib_parse.index("export function verifyAcceptanceBuildIdentity")]
        self.assertIn("tree_clean", lib_parse)
        self.assertIn("必须由 record-acceptance-build.ps1 登记源树状态", lib_parse)

    def test_record_carries_builder_grade_and_lib_gates_on_ci(self):
        # AC10 收敛后：builder/ci 段是自报诊断字段，记录只在**受控构建假设**
        # （assumed）下使用——lib 无 verified 出口，也不再有 GitHub artifact
        # 绑定实验（未接线，已从交付代码移除）。
        self.assertIn("$builder = if ($isCi) { 'ci' } else { 'local' }", self.recorder)
        self.assertIn("builder         = $builder", self.recorder)
        self.assertIn("run_id      = $env:GITHUB_RUN_ID", self.recorder)
        self.assertIn("repository  = $env:GITHUB_REPOSITORY", self.recorder)
        lib_identity = self.lib[self.lib.index("export function verifyAcceptanceBuildIdentity"):]
        lib_identity = lib_identity[:lib_identity.index("export function verifyAcceptanceExecutable")]
        # 无 verified 出口：身份函数的结论只有 assumed / unverified / hash-mismatch
        self.assertNotIn('build_identity: "verified"', lib_identity)
        self.assertIn('const buildIdentity = "assumed"', lib_identity)
        # 证明边界写在 reason 里：受控构建假设、不构成来源独立防伪证明
        self.assertIn("受控构建假设", lib_identity)
        self.assertIn("不构成来源独立防伪证明", lib_identity)
        # 脏树分级：本机可放行但必须标注不可仅凭提交复现；CI 要求干净树
        self.assertIn("reproducible_from_commit: false", lib_identity)
        self.assertIn("CI 与正式取证要求干净树", lib_identity)
        # 不再以自报环境变量/字段作为许可条件（注释里可提及，许可逻辑不得引用）
        code_only = "\n".join(line for line in lib_identity.splitlines()
                              if not line.strip().startswith("//"))
        self.assertNotIn("GITHUB_ACTIONS", code_only)
        # 绑定实验（ZIP 解析 / GitHub run 核验）已移除：不留未接线死代码
        self.assertNotIn("verifyBuildOriginBinding", self.lib)
        self.assertNotIn("readZipEntryBytes", self.lib)
        self.assertNotIn("ZIP_READ_LIMITS", self.lib)
        # 合成测试覆盖受控构建路径（assumed 放行 + 拒绝分支）
        test_text = (ROOT / "frontend/scripts/lib/native-single-instance.test.mjs").read_text(
            encoding="utf-8")
        self.assertIn("受控构建路径已恢复", test_text)
        self.assertIn('toBe("assumed")', test_text)

    def test_workflow_uses_recorder_instead_of_bare_cargo_build(self):
        self.assertIn("./scripts/record-acceptance-build.ps1", self.workflow)
        # 工作流里不得再出现"构建但不登记"的裸 cargo build acceptance 命令
        bare = [line for line in self.workflow.splitlines()
                if "--features acceptance" in line and "record-acceptance-build" not in line]
        self.assertEqual(bare, [], f"工作流仍有未登记的 acceptance 构建：{bare}")

    def test_driver_feeds_record_and_commit_into_preflight(self):
        preflight = self.driver[self.driver.index("evaluateAcceptanceLaunchPreflight({"):]
        preflight = preflight[:preflight.index("});")]
        self.assertIn("buildRecordPath: BUILD_RECORD", preflight)
        self.assertIn("sourceCommit: readGitHeadCommit(REPO)", preflight)
        self.assertIn("launchPreflight.paths.ok", self.driver)
        self.assertNotIn("launchPreflight.root.ok", self.driver)

    def test_marker_screening_alone_never_allows_launch(self):
        body = self.lib[self.lib.index("export function verifyAcceptanceExecutable"):]
        body = body[:body.index("export function evaluateAcceptanceLaunchPreflight")]
        # 标记预筛之后必须先过身份门；旧的"marker-screened 即放行"结论不得回来
        self.assertIn("verifyAcceptanceBuildIdentity({", body)
        self.assertIn("if (!identity.ok) {", body)
        self.assertNotIn('"marker-screened"', body)
        self.assertIn("launch_allowed: false", body)


if __name__ == "__main__":
    unittest.main()
