"""Contract checks for known tray-only partial verification."""
from unittest import TestCase

try:
    from . import check_native_single_instance_evidence as checker
except ImportError:
    import check_native_single_instance_evidence as checker


def evidence():
    return {
        "status": "passed",
        "checks": [{"name": name, "ok": True}
                   for name in (*checker.REQUIRED_OK, *sorted(checker.TRAY_CHECKS))],
        "failed": [],
        "pending": [],
    }


class AdjudicationTests(TestCase):
    def test_unexpected_pending_cannot_be_permitted_by_a_caller(self):
        payload = evidence()
        payload["status"] = "partially-verified"
        payload["pending"] = ["unknown_read_probe"]
        result = checker.evaluate(payload, checker.TRAY_CHECKS | {"unknown_read_probe"})
        self.assertFalse(result["allowed"])
        self.assertEqual(result["unexpected_pending"], ["unknown_read_probe"])

    def test_scenario_error_blocks_even_if_all_checks_were_already_recorded(self):
        payload = evidence()
        payload["status"] = "failed"
        payload["error"] = "failed to restore the original overflow visibility"
        result = checker.evaluate(payload, checker.TRAY_CHECKS)
        self.assertFalse(result["allowed"])

    def test_pending_never_coexists_with_complete_verification(self):
        payload = evidence()
        name = "tray_count_unchanged_after_second"
        next(row for row in payload["checks"] if row["name"] == name)["ok"] = None
        payload.update(status="partially-verified", pending=[name], verification_complete=True)
        result = checker.evaluate(payload, checker.TRAY_CHECKS)
        self.assertFalse(result["allowed"])
        self.assertFalse(result["verification_complete"])
