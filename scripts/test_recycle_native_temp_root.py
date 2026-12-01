"""验收临时根的路径保护和真实回收站契约。"""

import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import Mock, patch

from recycle_native_temp_root import recycle_native_root


REPO = Path(__file__).resolve().parents[1]


class RecycleNativeTempRootCase(unittest.TestCase):
    def setUp(self):
        keeper = tempfile.TemporaryDirectory(prefix="ts-recycle-")
        self.addCleanup(keeper.cleanup)
        self.parent = Path(keeper.name).resolve()
        self.root = self.parent / "tokenscope-native-00112233"
        self.root.mkdir()
        self.stage_name = "ts-r-" + "0" * 20

    @staticmethod
    def identity_of(path):
        info = path.lstat()
        return f"{info.st_dev & 0xffff_ffff}:{info.st_ino}:{getattr(info, 'st_birthtime_ns', 0)}"

    def test_outside_and_unowned_path_are_not_handed_to_recycler(self):
        cleanup = Mock()
        for root, parent in [(self.root, self.parent.parent), (self.parent, self.parent.parent)]:
            with self.assertRaises(OSError):
                recycle_native_root(
                    root, parent, self.identity_of(self.root), self.stage_name, cleanup=cleanup,
                )
        cleanup.assert_not_called()
        self.assertTrue(self.root.is_dir())

    @unittest.skipUnless(os.name == "nt", "requires Windows file identity")
    def test_hard_link_is_not_handed_to_recycler(self):
        cleanup = Mock()
        marker = self.parent / "outside"
        marker.write_bytes(b"sentinel")
        alias = self.root / "alias"
        os.link(marker, alias)
        with self.assertRaisesRegex(OSError, "非独立普通文件"):
            recycle_native_root(
                self.root, self.parent, self.identity_of(self.root), self.stage_name, cleanup=cleanup,
            )
        cleanup.assert_not_called()
        self.assertTrue(alias.is_file())
        self.assertEqual(marker.read_bytes(), b"sentinel")

    @unittest.skipUnless(os.name == "nt", "requires Windows file identity")
    def test_directory_swapped_during_handoff_is_not_recycled(self):
        claimed = self.identity_of(self.root)
        moved = self.parent / "claimed"
        self.root.rename(moved)
        self.root.mkdir()
        marker = self.root / "replacement"
        marker.write_bytes(b"sentinel")
        cleanup = Mock()
        with self.assertRaisesRegex(OSError, "身份"):
            recycle_native_root(self.root, self.parent, claimed, self.stage_name, cleanup=cleanup)
        cleanup.assert_not_called()
        self.assertTrue(moved.is_dir())
        self.assertEqual(marker.read_bytes(), b"sentinel")

    @unittest.skipUnless(os.name == "nt", "requires Windows file identity")
    def test_last_identity_check_runs_after_the_path_length_walk(self):
        claimed = self.identity_of(self.root)
        moved = self.parent / "claimed"

        def swap_before_recycle(_):
            self.root.rename(moved)
            self.root.mkdir()
            return False

        with (patch("run_rust_tests._has_overlong_entry", side_effect=swap_before_recycle),
              patch("run_rust_tests._send_to_recycle_bin") as send):
            with self.assertRaisesRegex(OSError, "身份"):
                recycle_native_root(self.root, self.parent, claimed, self.stage_name)
        send.assert_not_called()
        self.assertTrue(moved.is_dir())
        self.assertTrue(self.root.is_dir())

    @unittest.skipUnless(os.name == "nt", "requires Windows file identity")
    def test_shell_handoff_cannot_select_replacement_at_original_name(self):
        claimed = self.identity_of(self.root)
        (self.root / "owned").write_bytes(b"original object")
        replacement = self.root / "replacement"
        received = []

        def select_in_shell(path, **_):
            if self.root.exists():
                self.root.rename(self.parent / "old")
            self.root.mkdir()
            replacement.write_bytes(b"not ours")
            target = Path(path)
            received.append(target)
            self.assertNotEqual(target, self.root)
            self.assertEqual(self.identity_of(target), claimed)
            self.assertEqual((target / "owned").read_bytes(), b"original object")
            # 模拟 Shell 已开始接手、但最终拒绝执行，检查两个对象均保留。
            return "shell refused"

        with patch("run_rust_tests._send_to_recycle_bin", side_effect=select_in_shell):
            with self.assertRaisesRegex(OSError, "shell refused") as error:
                recycle_native_root(self.root, self.parent, claimed, self.stage_name)
        self.assertEqual(len(received), 1)
        self.assertEqual(received[0], self.parent / self.stage_name)
        self.assertIn(str(received[0]), str(error.exception))
        self.assertEqual(replacement.read_bytes(), b"not ours")
        self.assertTrue((received[0] / "owned").is_file())

    @unittest.skipUnless(os.name == "nt", "requires Windows directory share locks")
    def test_target_is_pinned_while_shell_binds_and_queues_it(self):
        claimed = self.identity_of(self.root)
        destination = self.parent / "not-queued"

        def queue(path, flags, *, _before_perform):
            target = Path(path)
            self.assertEqual(self.identity_of(target), claimed)
            with self.assertRaises(OSError) as locked:
                target.rename(destination)
            self.assertEqual(locked.exception.winerror, 32)
            self.assertFalse(destination.exists())
            _before_perform()
            return 0x80070005, False

        with patch("run_rust_tests._default_file_operation", side_effect=queue) as shell:
            with self.assertRaisesRegex(OSError, "80070005"):
                recycle_native_root(self.root, self.parent, claimed, self.stage_name)
        shell.assert_called_once()
        self.assertEqual(self.identity_of(Path(shell.call_args.args[0])), claimed)

    @unittest.skipUnless(os.name == "nt", "requires Windows handle rename")
    def test_staging_name_collision_is_not_overwritten_or_recycled(self):
        claimed = self.identity_of(self.root)
        occupied = self.parent / self.stage_name
        occupied.mkdir()
        marker = occupied / "replacement"
        marker.write_bytes(b"not ours")
        with patch("run_rust_tests._send_to_recycle_bin") as shell:
            with self.assertRaisesRegex(OSError, "无法暂存"):
                recycle_native_root(self.root, self.parent, claimed, self.stage_name)
        shell.assert_not_called()
        self.assertEqual(self.identity_of(self.root), claimed)
        self.assertEqual(marker.read_bytes(), b"not ours")

    @unittest.skipUnless(os.name == "nt", "requires the Windows Recycle Bin")
    def test_owned_fixture_is_recycled_and_sibling_remains(self):
        marker = self.parent / "outside"
        marker.write_bytes(b"sentinel")
        (self.root / "synthetic.txt").write_bytes(b"fixture")
        recycle_native_root(self.root, self.parent, self.identity_of(self.root), self.stage_name)
        self.assertFalse(self.root.exists())
        self.assertEqual(marker.read_bytes(), b"sentinel")

    @unittest.skipUnless(os.name == "nt", "requires Windows native acceptance fixtures")
    def test_supplied_staging_name_must_stay_within_the_temp_parent(self):
        claimed = self.identity_of(self.root)
        with patch("run_rust_tests._send_to_recycle_bin") as shell:
            for invalid in [str(self.parent / self.stage_name), "../" + self.stage_name, self.root.name]:
                with self.subTest(invalid=invalid), self.assertRaisesRegex(OSError, "暂存名"):
                    recycle_native_root(self.root, self.parent, claimed, invalid)
        shell.assert_not_called()
        self.assertEqual(self.identity_of(self.root), claimed)

    @unittest.skipUnless(os.name == "nt", "requires Windows native acceptance fixtures")
    def test_entire_privacy_revision4_fixture_recycles_with_node_identity(self):
        home = self.parent / "home"
        home.mkdir()
        sentinel = home / "sentinel"
        sentinel.write_bytes(b"outside the acceptance root")
        script = r"""
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import fs from "node:fs";
import path from "node:path";
import { freshNativeRoot } from "./frontend/scripts/lib/native-root-name.mjs";
import { claimNativeTempRoot, finishNativeTempRoot } from "./frontend/scripts/lib/native-temp-root.mjs";

const [base, home, python] = process.argv.slice(1);
const root = freshNativeRoot("privacy-revision4-consent", base);
const owned = claimNativeTempRoot(root, root);
execFileSync("pwsh", [
  "-NoProfile", "-File", "scripts/prepare-native-acceptance.ps1", "-Root", root,
  "-Events", "8", "-Profile", "antigravity", "-NativeModelFixture",
], { env: { ...process.env, USERPROFILE: home }, timeout: 30000 });
const fixture = path.join(
  root, "sources", "workbuddy-ai", "projects", "-acceptance-workspace-tokenscope",
  "wa111111-2222-4333-8444-555555555555", "subagents", "agent-abc12345.jsonl",
);
assert.equal(fs.statSync(fixture).isFile(), true);
assert.deepEqual(finishNativeTempRoot(owned, { passed: true, stopped: true }, (dir, identity) => {
  const stageName = "ts-r-" + "1".repeat(20);
  execFileSync(python, ["-B", "scripts/recycle_native_temp_root.py", dir, identity, stageName], {
    env: { ...process.env, TEMP: base }, timeout: 20000,
  });
  assert.equal(fs.existsSync(path.join(base, stageName)), false);
}), { status: "recycled" });
assert.equal(fs.existsSync(fixture), false);
"""
        result = subprocess.run(
            ["node", "--input-type=module", "-e", script, str(self.parent), str(home), sys.executable],
            cwd=REPO, capture_output=True, encoding="utf-8", errors="replace", timeout=80,
        )
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(sentinel.read_bytes(), b"outside the acceptance root")
