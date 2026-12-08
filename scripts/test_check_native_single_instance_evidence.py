# -*- coding: utf-8 -*-
"""`check_native_single_instance_evidence.py` 的契约测试（合成 evidence，不读真实运行）。"""

from __future__ import annotations

import importlib.util
import json
import sys
import unittest
from pathlib import Path
from unittest.mock import patch

try:
    from .workflow_test_temp import workflow_directory
except ImportError:
    from workflow_test_temp import workflow_directory

ROOT = Path(__file__).resolve().parents[1]
SCRIPT = ROOT / "scripts" / "check_native_single_instance_evidence.py"

spec = importlib.util.spec_from_file_location("ac10_evidence_check", SCRIPT)
module = importlib.util.module_from_spec(spec)
assert spec.loader is not None
spec.loader.exec_module(module)


def base_evidence() -> dict:
    """全部关键项与托盘三项都通过、无失败、无 pending 的基线 evidence。"""
    checks = [
        {"name": name, "ok": True, "detail": "ok"}
        for name in list(module.REQUIRED_OK) + sorted(module.TRAY_CHECKS)
    ]
    return {
        "checks": checks,
        "failed": [],
        "pending": [],
        "verification_complete": True,
    }


class EvidenceCheckCase(unittest.TestCase):
    def test_non_object_evidence_is_structurally_blocked(self) -> None:
        result = module.evaluate([], module.TRAY_CHECKS)
        self.assertFalse(result["allowed"])
        self.assertEqual(result["verdict"], "blocked")
        self.assertTrue(result["reasons"])

    def test_malformed_collections_fail_closed_without_raising(self) -> None:
        for field, values in {
            "checks": (None, {}, 0, "checks", [1], [{"name": []}], [{"name": 2}], [{}]),
            "failed": (None, {}, 0, "failure", [{}], [1], ["valid", None]),
            "pending": (None, {}, 0, "pending", [[]], [1], ["valid", None]),
        }.items():
            for value in values:
                with self.subTest(field=field, value=value):
                    payload = base_evidence()
                    payload[field] = value
                    result = module.evaluate(payload, module.TRAY_CHECKS)
                    self.assertFalse(result["allowed"])
                    self.assertEqual(result["verdict"], "blocked")
                    self.assertIn(field, " ".join(result["reasons"]))

    def test_only_retained_fixture_marker_still_requires_cleanup_record(self) -> None:
        payload = base_evidence()
        payload["retained_fixture"] = ""
        result = module.evaluate(payload, module.TRAY_CHECKS)
        self.assertFalse(result["allowed"])
        self.assertIn("清理", " ".join(result["reasons"]))

    def test_all_required_ok_and_no_failures_is_allowed(self) -> None:
        result = module.evaluate(base_evidence(), module.TRAY_CHECKS)
        self.assertTrue(result["allowed"])
        self.assertEqual(result["reasons"], [])

    def test_tray_pending_is_only_partial_verification(self) -> None:
        # 真实驱动器形态：pending 项也在 checks 里，但 ok 为空（不是 true）
        evidence = base_evidence()
        for row in evidence["checks"]:
            if row["name"] in module.TRAY_CHECKS:
                row["ok"] = None
        evidence["pending"] = sorted(module.TRAY_CHECKS)
        evidence["verification_complete"] = False
        result = module.evaluate(evidence, module.TRAY_CHECKS)
        self.assertTrue(result["allowed"])
        # 托盘六项（展示层 3 + 归属层 3）都允许 pending
        self.assertEqual(len(result["accepted_pending"]), 6)
        # 归属层全 pending → 唯一性未验证（不是通过）
        self.assertFalse(result["primary_icon_positive_observation"])
        # 放行只是部分验证：不宣称 AC10 通过
        self.assertEqual(result["verdict"], "partial")
        self.assertEqual(result["ac10_conclusion"], "none")
        self.assertFalse(result["verification_complete"])

    def test_primary_icon_positive_observation_only_when_owner_checks_pass(self) -> None:
        """归属层三项全部通过才算取得主进程图标阳性观察；缺一项即未验证。"""
        full = base_evidence()
        self.assertTrue(module.evaluate(full, module.TRAY_CHECKS)["primary_icon_positive_observation"])

        partial = base_evidence()
        for row in partial["checks"]:
            if row["name"] == "tray_owner_single_icon_after_second":
                row["ok"] = None
        partial["pending"] = ["tray_owner_single_icon_after_second"]
        partial["verification_complete"] = False
        result = module.evaluate(partial, module.TRAY_CHECKS)
        self.assertTrue(result["allowed"])
        self.assertFalse(result["primary_icon_positive_observation"])

    def test_missing_tray_checks_entirely_blocks(self) -> None:
        """托盘三项既不在 checks 也不在 pending：不能当成"没有失败"放行。"""
        evidence = base_evidence()
        evidence["checks"] = [
            row for row in evidence["checks"] if row["name"] not in module.TRAY_CHECKS
        ]
        evidence["pending"] = []
        result = module.evaluate(evidence, module.TRAY_CHECKS)
        self.assertFalse(result["allowed"])
        self.assertEqual(sorted(result["missing_tray"]), sorted(module.TRAY_CHECKS))
        self.assertIn("缺少托盘检查记录", " ".join(result["reasons"]))

    def test_check_detail_and_summary_mismatch_blocks(self) -> None:
        """checks 里托盘项 ok=false，但 failed 未列：明细与汇总不一致 → 阻断。"""
        evidence = base_evidence()
        evidence["checks"].append(
            {"name": "single_tray_icon_before_second", "ok": False, "detail": "0，期望 1"}
        )
        evidence["failed"] = []
        evidence["pending"] = [
            "single_tray_icon_after_second",
            "tray_count_unchanged_after_second",
        ]
        result = module.evaluate(evidence, module.TRAY_CHECKS)
        self.assertFalse(result["allowed"])
        self.assertEqual(
            result["checks_false_not_in_failed"], ["single_tray_icon_before_second"]
        )
        self.assertIn("明细与汇总不一致", " ".join(result["reasons"]))

    def test_tray_pending_blocks_when_not_allowed(self) -> None:
        evidence = base_evidence()
        evidence["pending"] = sorted(module.TRAY_CHECKS)
        result = module.evaluate(evidence, frozenset())
        self.assertFalse(result["allowed"])
        self.assertIn("集合外", " ".join(result["reasons"]))

    def test_unexpected_pending_blocks(self) -> None:
        evidence = base_evidence()
        evidence["pending"] = ["second_process_exit_code_zero"]
        result = module.evaluate(evidence, module.TRAY_CHECKS)
        self.assertFalse(result["allowed"])
        self.assertEqual(result["unexpected_pending"], ["second_process_exit_code_zero"])

    def test_any_failure_blocks(self) -> None:
        evidence = base_evidence()
        evidence["failed"] = ["first_window_foreground"]
        result = module.evaluate(evidence, module.TRAY_CHECKS)
        self.assertFalse(result["allowed"])
        self.assertIn("存在失败项", " ".join(result["reasons"]))

    def test_missing_required_check_blocks(self) -> None:
        evidence = base_evidence()
        evidence["checks"] = [
            row for row in evidence["checks"] if row["name"] != "real_data_untouched"
        ]
        result = module.evaluate(evidence, module.TRAY_CHECKS)
        self.assertFalse(result["allowed"])
        self.assertEqual(result["missing_required"], ["real_data_untouched"])

    def test_required_check_not_ok_blocks(self) -> None:
        evidence = base_evidence()
        for row in evidence["checks"]:
            if row["name"] == "second_process_exit_code_zero":
                row["ok"] = False
        result = module.evaluate(evidence, module.TRAY_CHECKS)
        self.assertFalse(result["allowed"])
        self.assertEqual(result["failed_required"], ["second_process_exit_code_zero"])

    def test_cli_reads_evidence_file(self) -> None:
        evidence = base_evidence()
        for row in evidence["checks"]:
            if row["name"] in module.TRAY_CHECKS:
                row["ok"] = None
        evidence["pending"] = sorted(module.TRAY_CHECKS)
        evidence["verification_complete"] = False
        with workflow_directory() as tmp:
            path = Path(tmp) / "evidence.json"
            path.write_text(json.dumps(evidence, ensure_ascii=False), encoding="utf-8")
            code = module.main(["--evidence", str(path), "--allow-pending", "tray"])
            self.assertEqual(code, 0)
            strict = module.main(["--evidence", str(path), "--allow-pending", "none"])
            self.assertEqual(strict, 1)

    def test_cli_missing_or_broken_evidence_returns_1(self) -> None:
        with workflow_directory() as tmp:
            missing = Path(tmp) / "nope.json"
            self.assertEqual(module.main(["--evidence", str(missing)]), 1)
            broken = Path(tmp) / "broken.json"
            broken.write_text("{not json", encoding="utf-8")
            self.assertEqual(module.main(["--evidence", str(broken)]), 1)

    def test_utf8_stdio_guard_tolerates_streams_without_reconfigure(self) -> None:
        """非 CJK 控制台：输出编码不得让判定崩掉（Runner 实测 cp1252 崩过一次）。

        助手只改编码，不改判定；被替换成不带 reconfigure 的流时必须安全跳过。
        """
        class Plain:
            pass

        class Exploding:
            def reconfigure(self, **kwargs):  # noqa: ARG002 - 模拟不支持
                raise ValueError("not a text stream")

        original = (sys.stdout, sys.stderr)
        try:
            sys.stdout = Plain()
            sys.stderr = Exploding()
            module.ensure_utf8_stdio()  # 不抛错即可
        finally:
            sys.stdout, sys.stderr = original

    def test_ui_e2e_runs_single_instance_and_judges_with_this_checker(self) -> None:
        workflow = (ROOT / ".github/workflows/ui-e2e.yml").read_text(encoding="utf-8")
        harness = (ROOT / "internal/e2e/harness.go").read_text(encoding="utf-8")
        scenario = (ROOT / "internal/e2e/scenarios_single_instance.go").read_text(encoding="utf-8")
        self.assertIn("go run ./cmd/native-acceptance --scenario all", workflow)
        self.assertIn('"ui-single-instance": singleInstance', harness)
        self.assertIn("judgeSingleInstance(ctx, opt, c.Out)", harness)
        self.assertIn('result.Scenarios[name] = "failed"', harness)
        self.assertIn('result.Scenarios[name] = "partially-verified"', harness)
        self.assertIn('"check_native_single_instance_evidence.py"', scenario)
        self.assertIn('"--allow-pending", "tray"', scenario)
        self.assertIn('"--require-cleanup"', scenario)
        self.assertIn("--require-cleanup", workflow)


class CleanupEvidenceCheckCase(unittest.TestCase):
    def write_bundle(self, root: Path, status: str = "passed") -> tuple[Path, dict, dict]:
        root.mkdir(parents=True, exist_ok=True)
        evidence = base_evidence()
        evidence.update({
            "status": status,
            "fixture": str(root / "synthetic-fixture"),
            "fixture_identity": ["1", "2", "3"],
            "cleanup_record": "cleanup.json",
            "retained_fixture": str(root / "synthetic-fixture") if status == "partially-verified" else "",
        })
        if status == "partially-verified":
            for row in evidence["checks"]:
                if row["name"] in module.TRAY_CHECKS:
                    row["ok"] = None
            evidence["pending"] = sorted(module.TRAY_CHECKS)
            evidence["verification_complete"] = False
        cleanup = {
            "fixture": evidence["fixture"],
            "identity": evidence["fixture_identity"],
            "status": "retained" if status == "partially-verified" else "recycled",
            "error": "",
            "recorded_at": "2026-12-06T12:00:00Z",
        }
        path = root / "evidence.json"
        self.write_json(path, evidence)
        self.write_json(root / "cleanup.json", cleanup)
        return path, evidence, cleanup

    @staticmethod
    def write_json(path: Path, value: object) -> None:
        path.write_text(json.dumps(value, ensure_ascii=False), encoding="utf-8")

    def assert_cleanup_blocked(self, evidence: dict) -> None:
        result = module.evaluate(evidence, module.TRAY_CHECKS)
        self.assertFalse(result["allowed"], result)
        self.assertIn("清理", " ".join(result["reasons"]))

    def test_matching_final_cleanup_records_allow_scenario_results(self) -> None:
        with workflow_directory() as root:
            for status in ("passed", "partially-verified"):
                with self.subTest(status=status):
                    path, _, _ = self.write_bundle(root / status, status)
                    result = module.evaluate(module.load_evidence(path), module.TRAY_CHECKS)
                    self.assertTrue(result["allowed"], result["reasons"])

    def test_new_plain_dictionary_cannot_assert_its_cleanup_was_verified(self) -> None:
        with workflow_directory() as root:
            _, evidence, _ = self.write_bundle(root)
            evidence["cleanup_verified"] = True
            evidence["cleanup_errors"] = []
            evidence["source_path"] = str(root / "evidence.json")
            self.assert_cleanup_blocked(evidence)

    def test_missing_cleanup_record_blocks_cli(self) -> None:
        with workflow_directory() as root:
            path, evidence, _ = self.write_bundle(root / "bundle")
            path = root / "evidence.json"
            self.write_json(path, evidence)
            self.assert_cleanup_blocked(module.load_evidence(path))
            self.assertEqual(module.main(["--evidence", str(path), "--json"]), 1)

    def test_removing_cleanup_reference_cannot_downgrade_modern_evidence(self) -> None:
        with workflow_directory() as root:
            path, evidence, _ = self.write_bundle(root)
            del evidence["cleanup_record"]
            self.write_json(path, evidence)
            self.assert_cleanup_blocked(module.load_evidence(path))

    def test_live_gate_requires_cleanup_even_for_unmarked_legacy_evidence(self) -> None:
        with workflow_directory() as root:
            path = root / "evidence.json"
            self.write_json(path, base_evidence())
            self.assertEqual(module.main(["--evidence", str(path)]), 0)
            self.assertEqual(module.main(["--evidence", str(path), "--require-cleanup"]), 1)

    def test_modern_scenario_and_receipt_must_agree_with_pending_and_retention(self) -> None:
        with workflow_directory() as root:
            for scenario, problem in (
                ("partially-verified", "missing-retained-path"),
                ("partially-verified", "no-pending"),
                ("passed", "has-pending"),
                ("passed", "retained-path"),
                ("passed", "invalid-status"),
            ):
                with self.subTest(scenario=scenario, problem=problem):
                    path, evidence, _ = self.write_bundle(root, scenario)
                    if problem == "missing-retained-path":
                        del evidence["retained_fixture"]
                    elif problem == "no-pending":
                        evidence["pending"] = []
                        for row in evidence["checks"]:
                            row["ok"] = True
                    elif problem == "has-pending":
                        name = next(iter(module.TRAY_CHECKS))
                        evidence.update(pending=[name], verification_complete=False)
                        next(row for row in evidence["checks"] if row["name"] == name)["ok"] = None
                    elif problem == "retained-path":
                        evidence["retained_fixture"] = evidence["fixture"]
                    else:
                        evidence["status"] = []
                    self.write_json(path, evidence)
                    self.assert_cleanup_blocked(module.load_evidence(path))

    def test_same_directory_alias_is_not_the_cleanup_record(self) -> None:
        with workflow_directory() as root:
            path, _, _ = self.write_bundle(root)
            actual = root / "other.json"
            original_resolve = Path.resolve

            def resolve(candidate, *args, **kwargs):
                if candidate.name == "cleanup.json":
                    return actual
                return original_resolve(candidate, *args, **kwargs)

            actual.write_bytes((root / "cleanup.json").read_bytes())
            with patch.object(Path, "resolve", autospec=True, side_effect=resolve):
                self.assert_cleanup_blocked(module.load_evidence(path))

    def test_numeric_tray_check_values_do_not_count_as_observations(self) -> None:
        evidence = base_evidence()
        for row in evidence["checks"]:
            if row["name"] in module.TRAY_CHECKS:
                row["ok"] = 1
        self.assertFalse(module.evaluate(evidence, module.TRAY_CHECKS)["allowed"])

    def test_nonfinal_wrong_or_error_cleanup_states_block(self) -> None:
        with workflow_directory() as root:
            for scenario, state, error in (
                ("passed", "prepared", ""),
                ("passed", "unconfirmed", "recycle could not be confirmed"),
                ("passed", "retained", ""),
                ("partially-verified", "recycled", ""),
                ("passed", "unexpected", ""),
                ("passed", "recycled", "receipt failed"),
                ("partially-verified", "retained", "cancelled"),
                (None, "recycled", ""),
            ):
                with self.subTest(scenario=scenario, state=state, error=error):
                    path, _, cleanup = self.write_bundle(root, scenario)
                    cleanup.update(status=state, error=error)
                    self.write_json(root / "cleanup.json", cleanup)
                    self.assert_cleanup_blocked(module.load_evidence(path))

    def test_cleanup_fixture_and_identity_must_match(self) -> None:
        with workflow_directory() as root:
            for field, value in (
                ("fixture", str(root / "other-fixture")),
                ("identity", ["1", "2", "4"]),
                ("fixture", None),
                ("identity", None),
            ):
                with self.subTest(field=field, value=value):
                    path, _, cleanup = self.write_bundle(root)
                    cleanup[field] = value
                    self.write_json(root / "cleanup.json", cleanup)
                    self.assert_cleanup_blocked(module.load_evidence(path))

    def test_matching_but_malformed_fixture_identities_block(self) -> None:
        with workflow_directory() as root:
            for identity in (None, [], ["1", "2"], [1, 2, 3], ["1", "two", "3"], ["1", "2", "-3"]):
                with self.subTest(identity=identity):
                    path, evidence, cleanup = self.write_bundle(root)
                    evidence["fixture_identity"] = cleanup["identity"] = identity
                    self.write_json(path, evidence)
                    self.write_json(root / "cleanup.json", cleanup)
                    self.assert_cleanup_blocked(module.load_evidence(path))

    def test_missing_or_relative_fixture_paths_block(self) -> None:
        with workflow_directory() as root:
            for fixture in (None, "", "relative-fixture"):
                with self.subTest(fixture=fixture):
                    path, evidence, cleanup = self.write_bundle(root)
                    evidence["fixture"] = cleanup["fixture"] = fixture
                    self.write_json(path, evidence)
                    self.write_json(root / "cleanup.json", cleanup)
                    self.assert_cleanup_blocked(module.load_evidence(path))

    def test_cleanup_reference_cannot_leave_bundle_or_choose_another_file(self) -> None:
        with workflow_directory() as root:
            for reference in (
                None, "", "../cleanup.json", "..\\cleanup.json", "sub/cleanup.json",
                "sub\\cleanup.json", str(root / "cleanup.json"), "other.json",
            ):
                with self.subTest(reference=reference):
                    path, evidence, _ = self.write_bundle(root)
                    evidence["cleanup_record"] = reference
                    self.write_json(path, evidence)
                    self.assert_cleanup_blocked(module.load_evidence(path))

    def test_resolved_cleanup_path_cannot_escape_bundle(self) -> None:
        with workflow_directory() as root:
            path, _, _ = self.write_bundle(root / "bundle")
            evidence = module.load_evidence(path)
            original_resolve = Path.resolve

            def resolve(candidate, *args, **kwargs):
                if candidate.name == "cleanup.json":
                    return root / "outside.json"
                return original_resolve(candidate, *args, **kwargs)

            with patch.object(Path, "resolve", autospec=True, side_effect=resolve):
                self.assert_cleanup_blocked(evidence)

    def test_malformed_or_nonobject_cleanup_record_blocks(self) -> None:
        with workflow_directory() as root:
            for raw in ("{broken", "[]", "null", '"recycled"'):
                with self.subTest(raw=raw):
                    path, _, _ = self.write_bundle(root)
                    (root / "cleanup.json").write_text(raw, encoding="utf-8")
                    self.assert_cleanup_blocked(module.load_evidence(path))

    def test_cleanup_is_rechecked_when_evidence_is_evaluated(self) -> None:
        with workflow_directory() as root:
            path, _, cleanup = self.write_bundle(root)
            evidence = module.load_evidence(path)
            self.assertTrue(module.evaluate(evidence, module.TRAY_CHECKS)["allowed"])
            cleanup["status"] = "unconfirmed"
            self.write_json(root / "cleanup.json", cleanup)
            self.assert_cleanup_blocked(evidence)


if __name__ == "__main__":
    unittest.main()
