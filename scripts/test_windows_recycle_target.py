"""验证共享 Windows 回收入口的边界、收据与 COM 收尾。"""

import contextlib
import io
import json
import os
from pathlib import Path
import subprocess
import sys
import time
from types import SimpleNamespace
import unittest
from unittest import mock

import windows_recycle_target as recycle
from workflow_test_temp import workflow_directory

SCRIPT = Path(recycle.__file__).resolve()


class PollClock:
    def __init__(self, case):
        self.now = 0.0
        self.intervals = []
        case.enterContext(mock.patch.object(recycle.time, "monotonic", side_effect=lambda: self.now))
        case.enterContext(mock.patch.object(recycle.time, "sleep", side_effect=self.wait))

    def wait(self, interval):
        self.intervals.append(interval)
        self.now += interval


class RecycleCliEncodingCase(unittest.TestCase):
    def command(self, *args):
        return subprocess.run(
            [sys.executable, "-B", str(SCRIPT), *map(str, args)],
            capture_output=True, timeout=25,
            env={**os.environ, "PYTHONIOENCODING": "cp1252:strict", "PYTHONUTF8": "0"},
        )

    @unittest.skipUnless(os.name == "nt", "真实 Windows 回收站")
    def test_cp1252_host_does_not_turn_a_confirmed_recycle_into_failure(self):
        with workflow_directory("tokenscope-recycle-cli-") as parent:
            root = parent / "仅测试 回收"
            root.mkdir()
            (root / "marker.txt").write_text("synthetic", encoding="utf-8")
            result = self.command(root, parent)
            self.assertEqual(result.returncode, 0, result.stderr.decode("utf-8", "replace"))
            self.assertIn("Windows 回收站条目已核实", result.stdout.decode("utf-8"))
            self.assertIn(str(root), result.stdout.decode("utf-8"))
            self.assertTrue(recycle._recycle_bin_holds(str(root)))

    def test_usage_stderr_is_utf8_under_cp1252(self):
        result = self.command()
        self.assertEqual(result.returncode, 2, result.stderr.decode("utf-8", "replace"))
        self.assertIn("用法", result.stderr.decode("utf-8"))
        self.assertNotIn(b"UnicodeEncodeError", result.stderr)

    def test_imported_main_also_writes_utf8_under_cp1252(self):
        result = subprocess.run(
            [sys.executable, "-B", "-c",
             "from windows_recycle_target import main; raise SystemExit(main([]))"],
            cwd=SCRIPT.parent, capture_output=True, timeout=10,
            env={**os.environ, "PYTHONIOENCODING": "cp1252:strict", "PYTHONUTF8": "0"},
        )
        self.assertEqual(result.returncode, 2)
        self.assertIn("用法", result.stderr.decode("utf-8"))

    @unittest.skipUnless(os.name == "nt", "真实 Windows 回收边界")
    def test_invalid_target_stderr_stays_utf8_and_does_not_recycle(self):
        with workflow_directory("tokenscope-recycle-cli-") as parent:
            root = parent / "保留 现场"
            root.mkdir()
            result = self.command(root, parent / "并非直接父目录")
            self.assertEqual(result.returncode, 1)
            self.assertIn("拒绝清理越界", result.stderr.decode("utf-8"))
            self.assertIn(str(root), result.stderr.decode("utf-8"))
            self.assertTrue(root.is_dir())


def receipt_bytes(path):
    data = (str(path) + "\x00").encode("utf-16-le")
    return (2).to_bytes(8, "little") + bytes(16) + (len(data) // 2).to_bytes(4, "little") + data


@unittest.skipUnless(os.name == "nt", "Windows 卷与回收证据")
class RecycleReceiptRetryCase(unittest.TestCase):
    def setUp(self):
        self.parent = self.enterContext(workflow_directory("tokenscope-receipt-test-"))
        self.root = self.parent / "目标"
        self.root.mkdir()
        self.bins = self.parent / "receipt-fixture"
        self.receipt = self.bins / "S-1-synthetic" / "$Isynthetic"
        self.receipt.parent.mkdir(parents=True)
        self.receipt.touch()
        actual_scan = os.scandir
        self.enterContext(mock.patch.object(
            os, "scandir", side_effect=lambda path: actual_scan(
                self.bins if Path(path).name == "$Recycle.Bin" else path)))

    def read_attempts(self, *outcomes):
        remaining = iter(outcomes)

        def open_receipt(path, mode):
            self.assertEqual(Path(path), self.receipt)
            self.assertEqual(mode, "rb")
            value = next(remaining)
            if isinstance(value, OSError):
                raise value
            return io.BytesIO(value)

        return mock.patch("builtins.open", side_effect=open_receipt)

    def test_truncated_body_must_not_count_as_a_complete_receipt(self):
        body = receipt_bytes(self.root)[:-2]  # 留下完全匹配的路径，但丢掉声明长度的一部分
        clock = PollClock(self)
        with self.read_attempts(*([body] * 64)) as read:
            self.assertIs(recycle._recycle_bin_holds(str(self.root)), False)
        self.assertGreater(read.call_count, 1)
        self.assertAlmostEqual(clock.now, 1.24)
        self.assertLessEqual(max(clock.intervals), 0.05)

    def test_direct_receipt_uses_the_same_exact_path_and_complete_body_checks(self):
        volume = SimpleNamespace(receipt_root=str(self.bins))
        destination = self.receipt.with_name("$Rsynthetic")
        for body, exact in ((receipt_bytes(self.root), True),
                            (receipt_bytes(self.root)[:-2], False),
                            (receipt_bytes(self.parent / "other"), False)):
            with (self.subTest(exact=exact), self.read_attempts(body) as read,
                  mock.patch.object(recycle, "_scan_receipts", return_value=True) as scan):
                held = recycle._recycle_bin_holds(str(self.root), volume=volume, destination=destination)
                self.assertTrue(held)
                read.assert_called_once()
                self.assertEqual(scan.call_count, 0 if exact else 1)

    def test_only_a_recycled_name_on_the_expected_volume_yields_a_candidate(self):
        volume = recycle._mounted_volume(self.root)
        destination = Path(volume.receipt_root) / "S-1-synthetic" / "$R012345.tmp"
        self.assertEqual(recycle._receipt_for_destination(volume, destination),
                         destination.with_name("$I012345.tmp"))
        for path in (self.parent / "$R012345.tmp", destination / "$Rnested",
                     destination.with_name("not-recycled"), Path(volume.receipt_root) / "$R012345.tmp"):
            with self.subTest(path=path):
                self.assertIsNone(recycle._receipt_for_destination(volume, path))

    def test_scanning_time_counts_toward_deadline_and_slow_scan_cannot_trigger_another(self):
        clock = PollClock(self)

        def scan(*_):
            clock.now += 1.3
            return None

        with mock.patch.object(recycle, "_scan_receipts", side_effect=scan) as probe:
            self.assertIsNone(recycle._recycle_bin_holds(str(self.root)))
        probe.assert_called_once()
        self.assertEqual(clock.intervals, [])

    def test_exact_receipt_returns_immediately_or_on_first_ready_poll(self):
        clock = PollClock(self)
        with mock.patch.object(recycle, "_scan_receipts", side_effect=[True, None, False, True]):
            self.assertIs(recycle._recycle_bin_holds(str(self.root)), True)
            self.assertEqual(clock.intervals, [])
            self.assertIs(recycle._recycle_bin_holds(str(self.root)), True)
        self.assertLessEqual(clock.now, 0.1)
        self.assertEqual(len(clock.intervals), 2)

    def test_short_header_and_concurrent_io_are_retried_until_exact_receipt(self):
        payload = receipt_bytes(self.root)
        with (self.read_attempts(payload[:12], PermissionError(13, "sharing"), payload) as read,
              mock.patch.object(recycle.time, "sleep") as wait):
            self.assertIs(recycle._recycle_bin_holds(str(self.root)), True)
        self.assertEqual(read.call_count, 3)
        self.assertEqual(wait.call_count, 2)

    def test_missing_exact_receipt_reports_scan_anomalies_and_does_not_retry_shell(self):
        payload = receipt_bytes(self.parent / "different-path")
        clock = PollClock(self)
        values = (FileNotFoundError(2, "concurrent metadata removal"),
                  receipt_bytes(self.root)[:-2], *([payload] * 62))
        exists = Path.exists
        with (self.read_attempts(*values) as read,
              mock.patch.object(recycle, "_send_to_recycle_bin", return_value=None) as send,
              mock.patch.object(Path, "exists", new=lambda path: False if path == self.root else exists(path)),
              self.assertRaises(OSError) as error):
            recycle.recycle_directory(self.root, self.parent)
        message = str(error.exception)
        attempts = read.call_count
        self.assertGreater(attempts, 2)
        self.assertAlmostEqual(clock.now, 1.24)
        for expected in ("回收站中没有该路径的条目", "卷=", f"扫描轮次={attempts}", f"扫描$I={attempts}",
                         "I/O 异常=1", "短读=1", recycle._mounted_volume(self.root).guid):
            self.assertIn(expected, message)
        send.assert_called_once()
        self.assertTrue(self.root.is_dir())


_PARALLEL_RECYCLE = r"""
from pathlib import Path
import sys
import time
from unittest.mock import patch
import windows_recycle_target as recycle

parent, role = Path(sys.argv[1]), sys.argv[2]
root = parent / role
recycle._VOLUME_LOCK_TIMEOUT_MS = 250

def wait(name):
    deadline = time.monotonic() + 18
    while not (parent / name).is_file():
        if time.monotonic() >= deadline:
            raise AssertionError(f"missing parent signal {name}")
        time.sleep(0.01)

def send(*args, **kwargs):
    (parent / (role + "-shell")).touch()

def receipt(*args, **kwargs):
    (parent / (role + "-receipt")).touch()
    if role == "first":
        wait("release-first")
        raise OSError("synthetic receipt failure")
    return True

exists = Path.exists
with (patch.object(recycle, "_send_to_recycle_bin", side_effect=send),
      patch.object(recycle, "_recycle_bin_holds", side_effect=receipt),
      patch.object(Path, "exists", new=lambda path: False if path == root else exists(path))):
    try:
        recycle.recycle_directory(root, parent)
    except OSError as exc:
        print(exc, file=sys.stderr, flush=True)
        status = 1
    else:
        status = 0
if role == "first":
    (parent / "first-finished").touch()
    wait("exit-first")
sys.exit(status)
"""


@unittest.skipUnless(os.name == "nt", "真实跨进程 Win32 同卷互斥")
class RecycleVolumeLockCase(unittest.TestCase):
    def test_volume_aliases_share_one_native_name_and_scan_the_actual_volume(self):
        first_guid = "98ba527f-536f-46e7-affb-006661f8ea33"
        second_guid = "323ebf4f-98f2-4b2a-b994-31695a4d08ab"
        mountpoints = {"X:\\dir": "X:\\", "C:\\mount\\dir": "C:\\mount\\",
                       "C:\\another": "C:\\"}
        guids = {"X:\\": first_guid.upper(), "C:\\mount\\": first_guid, "C:\\": second_guid}

        def mount_for(path, output, _length):
            output.value = mountpoints[path]
            return 1

        def name_for(path, output, _length):
            output.value = f"\\\\?\\Volume{{{guids[path]}}}\\"
            return 1

        kernel = SimpleNamespace(GetVolumePathNameW=mock.Mock(side_effect=mount_for),
                                 GetVolumeNameForVolumeMountPointW=mock.Mock(side_effect=name_for))
        with mock.patch.object(recycle.ctypes, "WinDLL", return_value=kernel):
            direct = recycle._mounted_volume("X:\\dir")
            alias = recycle._mounted_volume("C:\\mount\\dir")
            other = recycle._mounted_volume("C:\\another")
        self.assertEqual(direct.mutex_name, alias.mutex_name)
        self.assertNotEqual(other.mutex_name, alias.mutex_name)
        self.assertEqual(direct.receipt_root, alias.receipt_root)
        self.assertEqual(direct.receipt_root, f"\\\\?\\Volume{{{first_guid}}}\\$Recycle.Bin")

    def test_another_process_cannot_start_shell_until_receipt_query_finishes(self):
        with workflow_directory("tokenscope-recycle-volume-") as parent:
            for role in ("first", "blocked", "next"):
                (parent / role).mkdir()

            def command(role):
                return [sys.executable, "-B", "-X", "utf8", "-c", _PARALLEL_RECYCLE, str(parent), role]

            def marker(name, owner):
                deadline = time.monotonic() + 10
                while not (parent / name).is_file():
                    self.assertIsNone(owner.poll(), "first subprocess exited before the expected marker")
                    self.assertLess(time.monotonic(), deadline, f"subprocess did not create {name}")
                    time.sleep(0.01)

            with subprocess.Popen(command("first"), cwd=SCRIPT.parent, stdout=subprocess.PIPE,
                                  stderr=subprocess.PIPE, creationflags=subprocess.CREATE_NO_WINDOW) as first:
                try:
                    marker("first-receipt", first)
                    blocked = subprocess.run(command("blocked"), cwd=SCRIPT.parent, capture_output=True,
                                             timeout=10, creationflags=subprocess.CREATE_NO_WINDOW)
                    self.assertEqual(blocked.returncode, 1, blocked.stderr.decode("utf-8"))
                    self.assertIn("等待回收卷互斥锁超时", blocked.stderr.decode("utf-8"))
                    self.assertFalse((parent / "blocked-shell").exists())
                    self.assertTrue((parent / "blocked").is_dir())

                    (parent / "release-first").touch()
                    marker("first-finished", first)
                    self.assertIsNone(first.poll(), "先持锁进程仍须存活，不能依赖进程退出释放")
                    successor = subprocess.run(command("next"), cwd=SCRIPT.parent, capture_output=True,
                                               timeout=10, creationflags=subprocess.CREATE_NO_WINDOW)
                    self.assertEqual(successor.returncode, 0, successor.stderr.decode("utf-8"))
                    self.assertTrue((parent / "next-receipt").is_file())
                finally:
                    (parent / "release-first").touch()
                    (parent / "exit-first").touch()
                    try:
                        _, error = first.communicate(timeout=6)
                    except subprocess.TimeoutExpired:
                        first.kill()
                        _, error = first.communicate(timeout=6)
                self.assertEqual(first.returncode, 1, error.decode("utf-8"))
                self.assertIn(b"synthetic receipt failure", error)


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
        for response in ((0x80070005, False), (0, True), (0x80070050, True), (recycle._S_FALSE, False),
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

    def test_file_exists_retries_with_fresh_shell_and_requires_real_receipt(self):
        shell = recycle._default_file_operation
        attempts = []

        def collide_once(path, flags, *, _before_perform):
            attempts.append((path, flags))
            if len(attempts) == 1:
                _before_perform()
                return 0x80070050, False
            return shell(path, flags, _before_perform=_before_perform)

        with mock.patch.object(recycle, "_default_file_operation", side_effect=collide_once):
            recycle.recycle_directory(self.root, self.parent)
        self.assertEqual(attempts, [(str(self.root), recycle._RECYCLE_FLAGS)] * 2)
        self.assertFalse(self.root.exists())
        self.assertTrue(recycle._recycle_bin_holds(str(self.root)))

    def test_busy_source_is_polled_without_repeating_shell_until_ready(self):
        clock = PollClock(self)
        backend = mock.Mock(side_effect=[(0x80270027, False), (0, False)])
        probe = mock.Mock(side_effect=[32, 32, 0])
        with mock.patch.object(recycle, "_source_access_probe", return_value=probe):
            self.assertIsNone(recycle._send_to_recycle_bin(str(self.root), _file_operation=backend))
        self.assertEqual(backend.call_count, 2)
        self.assertEqual(probe.call_count, 3)
        self.assertLessEqual(clock.now, 0.16)

    def test_source_still_busy_at_deadline_is_retained(self):
        clock = PollClock(self)
        backend = mock.Mock(return_value=(0x80270027, False))
        with mock.patch.object(recycle, "_source_access_probe", return_value=lambda *_: 32):
            error = recycle._send_to_recycle_bin(str(self.root), _file_operation=backend)
        self.assertIn("0x80270027", error)
        backend.assert_called_once()
        self.assertAlmostEqual(clock.now, 6.2)
        self.assertLessEqual(max(clock.intervals), 0.05)
        self.assertTrue(self.marker.is_file())

    def test_audit_access_denied_collects_bounded_source_probes_and_remains_failure(self):
        root = self.parent / ("tokenscope-audit-contract-" + "1" * 32)
        root.mkdir()
        outside = self.parent / "junction-target"
        outside.mkdir()
        (outside / "not-probed.txt").write_text("outside synthetic", encoding="utf-8")
        leaf = root / "private-fixture-name.txt"
        leaf.write_text("only synthetic", encoding="utf-8")
        (root / "same-inode.txt").hardlink_to(leaf)
        subprocess.run(
            ["pwsh", "-NoProfile", "-Command",
             "New-Item -ItemType Junction -Path $env:TOKENSCOPE_AUDIT_LINK "
             "-Target $env:TOKENSCOPE_AUDIT_LINK_TARGET -ErrorAction Stop | Out-Null"],
            env=dict(os.environ, TOKENSCOPE_AUDIT_LINK=str(root / "junction"),
                     TOKENSCOPE_AUDIT_LINK_TARGET=str(outside)),
            check=True, capture_output=True, timeout=15,
        )

        def denied(path, flags, *, _before_perform):
            _before_perform()
            return 0x80270021, False

        stderr, stdout = io.StringIO(), io.StringIO()
        with (mock.patch.object(recycle, "_default_file_operation", side_effect=denied) as shell,
              mock.patch.object(recycle.time, "sleep") as wait,
              mock.patch.object(recycle, "_recycle_bin_holds") as receipt,
              contextlib.redirect_stderr(stderr), contextlib.redirect_stdout(stdout)):
            status = recycle.main(["--diagnose-audit-source-denial", str(root), str(self.parent)])
        self.assertEqual(status, 1, stderr.getvalue())
        shell.assert_called_once()
        wait.assert_not_called()
        receipt.assert_not_called()
        self.assertEqual(stdout.getvalue(), "")
        record, _, original = stderr.getvalue().partition("\n")
        self.assertIn("PerformOperations 回收失败 0x80270021", original)
        self.assertIn("保留现场", original)
        self.assertTrue(record.startswith("[recycle-source-denial] "), record)
        result = json.loads(record.removeprefix("[recycle-source-denial] "))
        self.assertEqual(result["phase"], "PerformOperations")
        self.assertEqual(result["hresult"], "0x80270021")
        self.assertFalse(result["aborted"])
        self.assertEqual(result["access"], {
            "parent_delete_child": {"0": 1}, "root_delete": {"0": 1},
            "file_hardlink_delete": {"0": 2}, "reparse_delete": {"0": 1},
        })
        self.assertFalse(result["truncated"])
        self.assertNotIn(str(self.parent), record)
        self.assertNotIn(leaf.name, record)
        self.assertNotIn("only synthetic", record)
        self.assertEqual(leaf.read_text(encoding="utf-8"), "only synthetic")
        self.assertTrue((outside / "not-probed.txt").is_file())

    def test_audit_source_probe_is_opt_in_and_does_not_mask_observation_failure(self):
        root = self.parent / ("tokenscope-audit-contract-" + "2" * 32)
        root.mkdir()

        def result(code):
            def shell(path, flags, *, _before_perform):
                _before_perform()
                return code, False
            return shell

        for code, enabled in ((0x80270021, False), (0x80070005, True), (0x80270021, True)):
            with self.subTest(code=code, enabled=enabled):
                stderr = io.StringIO()
                args = [str(root), str(self.parent)]
                if enabled:
                    args.insert(0, "--diagnose-audit-source-denial")
                with (mock.patch.object(recycle, "_default_file_operation", side_effect=result(code)) as shell,
                      mock.patch.object(recycle.os, "scandir", wraps=recycle.os.scandir) as scan,
                      contextlib.redirect_stderr(stderr)):
                    scan.side_effect = [contextlib.nullcontext(iter(())), OSError("synthetic scan error")]
                    status = recycle.main(args)
                self.assertEqual(status, 1, stderr.getvalue())
                shell.assert_called_once()
                self.assertIn(f"PerformOperations 回收失败 0x{code:08x}", stderr.getvalue())
                if code == 0x80270021 and enabled:
                    self.assertIn("[recycle-source-denial]", stderr.getvalue())
                    self.assertIn('"enumeration_errors"', stderr.getvalue())
                else:
                    self.assertNotIn("[recycle-source-denial]", stderr.getvalue())
                self.assertTrue(root.is_dir())

    def test_persistent_shell_conflict_never_falls_back_to_deletion(self):
        for code in (0x80270028, 0x80070050):
            with self.subTest(code=code), mock.patch.object(recycle.time, "sleep") as wait:
                backend = mock.Mock(return_value=(code, False))
                with self.assertRaisesRegex(OSError, f"0x{code:08x}.*保留现场"):
                    recycle.recycle_directory(self.root, self.parent, _file_operation=backend)
                self.assertGreater(wait.call_count, 0)
                self.assertLessEqual(backend.call_count, 7)
                self.assertTrue(all(call == mock.call(str(self.root), recycle._RECYCLE_FLAGS)
                                    for call in backend.call_args_list))
                self.assertEqual(self.marker.read_text(encoding="utf-8"), "synthetic")

    def test_retry_will_not_recycle_a_replacement_directory(self):
        original = self.root.stat()
        replacement = self.parent.stat()
        actual = os.lstat
        waited = False

        def wait(_):
            nonlocal waited
            waited = True

        def info(path, *args, **kwargs):
            if Path(path) == self.root:
                return replacement if waited else original
            return actual(path, *args, **kwargs)

        for code in (0x80270028, 0x80070050):
            waited = False
            backend = mock.Mock(return_value=(code, False))
            with (self.subTest(code=code), mock.patch.object(recycle.time, "sleep", side_effect=wait),
                  mock.patch.object(recycle.os, "lstat", side_effect=info)):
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
            holds.assert_called_once()
            self.assertEqual(holds.call_args.args, (str(self.root),))
            self.assertEqual(holds.call_args.kwargs["volume"], recycle._mounted_volume(self.root))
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
