"""验证共享 Windows 回收入口的边界、收据与 COM 收尾。"""

import contextlib
import os
from pathlib import Path
import subprocess
import sys
from types import SimpleNamespace
import unittest
from unittest import mock

import windows_recycle_target as recycle
from workflow_test_temp import workflow_directory


class RecyclePreflightCase(unittest.TestCase):
    def test_long_regular_file_is_seen_before_shell_operation(self):
        path = Path("C:/synthetic-root") / ("x" * 250 + ".txt")
        self.assertGreater(len(str(path)), 260)
        entry = SimpleNamespace(path=str(path), is_dir=lambda **_: False)
        with mock.patch.object(os, "scandir", return_value=contextlib.nullcontext([entry])):
            self.assertTrue(recycle._has_overlong_entry(path.parent))

    def test_enumeration_failure_is_not_treated_as_a_safe_tree(self):
        with mock.patch.object(os, "scandir", side_effect=OSError("synthetic scan failure")):
            self.assertTrue(recycle._has_overlong_entry(Path("C:/synthetic-root")))


@unittest.skipUnless(os.name == "nt", "Windows IFileOperation 与回收站")
class RecycleIntentCase(unittest.TestCase):
    def setUp(self):
        self.parent = self.enterContext(workflow_directory("tokenscope-recycle-contract-"))
        self.root = self.parent / "临时 目录"
        self.root.mkdir()
        self.marker = self.root / "标记 文件.txt"
        self.marker.write_text("synthetic", encoding="utf-8")

    def test_recycle_flags_are_explicit_and_no_permanent_fallback_is_used(self):
        seen = []

        def spy(path, flags):
            seen.append((path, flags))
            return 0, False

        self.assertIsNone(recycle._send_to_recycle_bin(str(self.root), _file_operation=spy))
        self.assertEqual(seen, [(str(self.root), recycle._RECYCLE_FLAGS)])
        flags = seen[0][1]
        self.assertTrue(flags & recycle._FOFX_RECYCLEONDELETE)
        self.assertTrue(flags & recycle._FOFX_EARLYFAILURE)
        self.assertFalse(flags & 0x0040, "不能以 FOF_ALLOWUNDO 退化到普通删除")
        self.assertEqual(self.marker.read_text(encoding="utf-8"), "synthetic")

    def test_refused_cancelled_or_noop_recycle_preserves_source(self):
        for response in ((0x80070005, False), (0, True), (recycle._S_FALSE, False),
                         OSError("synthetic CoCreateInstance failure")):
            with self.subTest(response=response):
                backend = mock.Mock()
                if isinstance(response, OSError):
                    backend.side_effect = response
                else:
                    backend.return_value = response
                with self.assertRaisesRegex(OSError, "保留现场"):
                    recycle.recycle_directory(self.root, self.parent, _file_operation=backend)
                backend.assert_called_once_with(str(self.root), recycle._RECYCLE_FLAGS)
                self.assertEqual(self.marker.read_text(encoding="utf-8"), "synthetic")

    def test_shell_sharing_conflict_retries_the_same_recycle_operation(self):
        for sharing in (0x80270027, 0x80270028):
            with self.subTest(sharing=sharing), mock.patch.object(recycle.time, "sleep") as wait:
                backend = mock.Mock(side_effect=[(sharing, False), (0, False)])
                self.assertIsNone(recycle._send_to_recycle_bin(str(self.root), _file_operation=backend))
                self.assertEqual(backend.call_args_list,
                                 [mock.call(str(self.root), recycle._RECYCLE_FLAGS)] * 2)
                wait.assert_called_once()

    def test_persistent_sharing_conflict_never_falls_back_to_deletion(self):
        backend = mock.Mock(return_value=(0x80270028, False))
        with mock.patch.object(recycle.time, "sleep") as wait:
            with self.assertRaisesRegex(OSError, "0x80270028.*保留现场"):
                recycle.recycle_directory(self.root, self.parent, _file_operation=backend)
        self.assertGreater(wait.call_count, 0)
        self.assertLessEqual(backend.call_count, 7)
        self.assertTrue(all(call == mock.call(str(self.root), recycle._RECYCLE_FLAGS)
                            for call in backend.call_args_list))
        self.assertEqual(self.marker.read_text(encoding="utf-8"), "synthetic")

    def test_retry_will_not_recycle_a_replacement_directory(self):
        original = self.root.stat()
        replacement = self.parent.stat()
        backend = mock.Mock(return_value=(0x80270028, False))
        with (mock.patch.object(recycle.time, "sleep"),
              mock.patch.object(recycle.os, "lstat", side_effect=[original, replacement])):
            error = recycle._send_to_recycle_bin(str(self.root), _file_operation=backend)
        self.assertIn("目标已变化", error)
        backend.assert_called_once()
        self.assertTrue(self.marker.is_file())

    def test_missing_or_unreadable_receipt_cannot_report_success(self):
        for receipt in (None, False):
            with (self.subTest(receipt=receipt),
                  mock.patch.object(recycle, "_send_to_recycle_bin", return_value=None),
                  mock.patch.object(Path, "exists", return_value=False),
                  mock.patch.object(recycle, "_recycle_bin_holds", return_value=receipt) as holds,
                  self.assertRaisesRegex(OSError, "无法核对回收站条目" if receipt is None else "可能已被永久删除")):
                recycle.recycle_directory(self.root, self.parent)
            holds.assert_called_once_with(str(self.root))
            self.assertTrue(self.marker.is_file())

    def test_long_path_preflight_preserves_source_before_touching_shell(self):
        with (mock.patch.object(recycle, "_has_overlong_entry", return_value=True),
              mock.patch.object(recycle, "_send_to_recycle_bin") as send,
              self.assertRaisesRegex(OSError, "超过回收接口能力")):
            recycle.recycle_directory(self.root, self.parent)
        send.assert_not_called()
        self.assertEqual(self.marker.read_text(encoding="utf-8"), "synthetic")

    def test_real_receipt_and_sqlite_child_exit_preserve_sibling(self):
        sibling = self.parent / "同级目录"
        sibling.mkdir()
        sentinel = sibling / "keep.txt"
        sentinel.write_text("keep", encoding="utf-8")
        deep = self.root / "深 目录" / ("n" * 100 + ".txt")
        deep.parent.mkdir()
        deep.write_text("deep synthetic", encoding="utf-8")
        db = self.root / "history.db"
        # 子进程故意不 close；进程退出应释放 SQLite Windows 文件句柄。
        code = ("import sqlite3, sys; db = sqlite3.connect(sys.argv[1]); "
                "db.execute('CREATE TABLE usage(n INT)'); db.commit()")
        subprocess.run([sys.executable, "-B", "-c", code, str(db)], check=True, timeout=15)
        self.assertTrue(db.is_file())
        recycle.recycle_directory(self.root, self.parent)
        self.assertFalse(self.root.exists())
        self.assertTrue(recycle._recycle_bin_holds(str(self.root)))
        self.assertEqual(sentinel.read_text(encoding="utf-8"), "keep")

    def test_junction_itself_is_rejected_and_its_external_target_is_not_recycled(self):
        outside = self.parent / "other"
        outside.mkdir()
        sentinel = outside / "sentinel.txt"
        sentinel.write_text("keep", encoding="utf-8")
        junction = self.root / "link"
        subprocess.run([os.environ.get("COMSPEC", "cmd.exe"), "/d", "/c", "mklink", "/J",
                        str(junction), str(outside)], capture_output=True, check=True, timeout=15)
        with self.assertRaisesRegex(OSError, "拒绝清理越界"):
            recycle.recycle_directory(junction, self.root)
        self.assertEqual(sentinel.read_text(encoding="utf-8"), "keep")
        recycle.recycle_directory(self.root, self.parent)
        self.assertTrue(recycle._recycle_bin_holds(str(self.root)))
        self.assertEqual(sentinel.read_text(encoding="utf-8"), "keep")


@unittest.skipUnless(os.name == "nt", "Windows COM")
class ComApartmentBalanceCase(unittest.TestCase):
    def test_only_successful_initialization_is_balanced(self):
        for status, expected in ((0, 1), (recycle._S_FALSE, 1), (-2147467259, 0)):
            with self.subTest(status=status):
                ole = SimpleNamespace(CoInitializeEx=mock.Mock(return_value=status),
                                      CoCreateInstance=mock.Mock(return_value=-2147467259),
                                      CoUninitialize=mock.Mock())
                dll = SimpleNamespace(ole32=ole, shell32=SimpleNamespace())
                with mock.patch.object(recycle.ctypes, "windll", dll), self.assertRaises(OSError):
                    recycle._default_file_operation("C:\\synthetic", recycle._RECYCLE_FLAGS)
                self.assertEqual(ole.CoUninitialize.call_count, expected)


if __name__ == "__main__":
    unittest.main()
