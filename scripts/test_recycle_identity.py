"""保存旧分支的目录身份交接回归，所有目标均为合成目录。"""

import os
from pathlib import Path
import unittest
from unittest import mock

import windows_recycle_target as recycle
from workflow_test_temp import workflow_directory


@unittest.skipUnless(os.name == "nt", "Windows directory identity")
class RecycleIdentityCase(unittest.TestCase):
    def setUp(self):
        self.parent = self.enterContext(workflow_directory("tokenscope-identity-"))
        self.root = self.parent / "target"
        self.root.mkdir()
        self.other = self.parent / "other"
        self.other.mkdir()
        (self.root / "keep.txt").write_text("synthetic", encoding="utf-8")

    def test_creation_identity_is_required_to_match_before_shell(self):
        wrong_identity = recycle.directory_identity(self.other)
        with (mock.patch.object(recycle, "_send_to_recycle_bin") as send,
              self.assertRaisesRegex(OSError, "身份")):
            recycle.recycle_directory(self.root, self.parent, expected_identity=wrong_identity)
        send.assert_not_called()
        self.assertTrue((self.root / "keep.txt").is_file())

    def test_identity_is_rechecked_after_the_long_path_walk(self):
        original = self.root.lstat()
        other = self.other.lstat()
        actual = Path.lstat
        walked = False

        def walk(_):
            nonlocal walked
            walked = True
            return False

        def info(path, *args, **kwargs):
            if path == self.root:
                return other if walked else original
            return actual(path, *args, **kwargs)

        with (mock.patch.object(recycle, "_has_overlong_entry", side_effect=walk),
              mock.patch.object(Path, "lstat", new=info),
              mock.patch.object(recycle, "_send_to_recycle_bin") as send,
              self.assertRaisesRegex(OSError, "变化")):
            recycle.recycle_directory(self.root, self.parent)
        send.assert_not_called()
        self.assertTrue((self.root / "keep.txt").is_file())

    def test_pin_blocks_replacement_until_shell_has_bound_the_target(self):
        expected = recycle.directory_identity(self.root)
        with recycle.pin_directory(self.root, expected) as release:
            # 不做改名实验；直接请求 DELETE 权限应被共享方式拒绝。
            kernel = recycle.ctypes.WinDLL("kernel32", use_last_error=True)
            create = recycle._win_function(kernel, "CreateFileW", recycle.wintypes.HANDLE,
                recycle.wintypes.LPCWSTR, recycle.wintypes.DWORD, recycle.wintypes.DWORD,
                recycle.ctypes.c_void_p, recycle.wintypes.DWORD, recycle.wintypes.DWORD,
                recycle.wintypes.HANDLE)
            handle = create(str(self.root), 0x10000, 7, None, 3, 0x02200000, None)
            if handle != recycle.ctypes.c_void_p(-1).value:
                close = recycle._win_function(kernel, "CloseHandle", recycle.wintypes.BOOL, recycle.wintypes.HANDLE)
                close(handle)
            self.assertEqual(handle, recycle.ctypes.c_void_p(-1).value)
            self.assertEqual(recycle.ctypes.get_last_error(), 32)
            release()
        self.assertEqual(recycle.directory_identity(self.root), expected)

    def test_new_directory_at_old_name_does_not_turn_success_into_failure(self):
        original = self.root.lstat()
        other = self.other.lstat()
        actual = Path.lstat
        sent = False

        def send(*_, **__):
            nonlocal sent
            sent = True

        def info(path, *args, **kwargs):
            if path == self.root:
                return other if sent else original
            return actual(path, *args, **kwargs)

        with (mock.patch.object(Path, "lstat", new=info),
              mock.patch.object(recycle, "_send_to_recycle_bin", side_effect=send),
              mock.patch.object(recycle, "_recycle_bin_holds", return_value=True) as receipt):
            recycle.recycle_directory(self.root, self.parent)
        receipt.assert_called_once()
        self.assertTrue((self.root / "keep.txt").is_file())

    def test_target_and_parent_stay_pinned_until_shell_enqueue(self):
        events = []
        expected = recycle.directory_identity(self.root)
        actual_pin = recycle.pin_directory

        def backend(path, flags, *, _before_perform):
            events.append("bound")
            _before_perform()
            events.append("perform")
            return 0, False

        from contextlib import contextmanager
        @contextmanager
        def pin(path, identity):
            with actual_pin(path, identity) as release:
                def handoff():
                    events.append("release-parent" if Path(path) == self.parent else "release-target")
                    release()
                yield handoff

        with (mock.patch.object(recycle, "pin_directory", side_effect=pin),
              mock.patch.object(recycle, "_default_file_operation", side_effect=backend)):
            self.assertIsNone(recycle._send_to_recycle_bin(str(self.root), expected_identity=expected))
        self.assertEqual(events, ["bound", "release-target", "release-parent", "perform"])


if __name__ == "__main__":
    unittest.main()
