"""验收临时根的路径保护和真实回收站契约。"""

import os
from pathlib import Path
import tempfile
import unittest
from unittest.mock import Mock

from recycle_native_temp_root import recycle_native_root


class RecycleNativeTempRootCase(unittest.TestCase):
    def setUp(self):
        keeper = tempfile.TemporaryDirectory(prefix="tokenscope-native-recycle-contract-")
        self.addCleanup(keeper.cleanup)
        self.parent = Path(keeper.name).resolve()
        self.root = self.parent / "tokenscope-native-acceptance-workspace-monorepo-ui-refresh-00112233"
        self.root.mkdir()

    def test_outside_and_unowned_path_are_not_handed_to_recycler(self):
        cleanup = Mock()
        for root, parent in [(self.root, self.parent.parent), (self.parent, self.parent.parent)]:
            with self.assertRaises(OSError):
                recycle_native_root(root, parent, cleanup=cleanup)
        cleanup.assert_not_called()
        self.assertTrue(self.root.is_dir())

    def test_hard_link_is_not_handed_to_recycler(self):
        cleanup = Mock()
        marker = self.parent / "outside"
        marker.write_bytes(b"sentinel")
        alias = self.root / "alias"
        os.link(marker, alias)
        with self.assertRaisesRegex(OSError, "非独立普通文件"):
            recycle_native_root(self.root, self.parent, cleanup=cleanup)
        cleanup.assert_not_called()
        self.assertTrue(alias.is_file())
        self.assertEqual(marker.read_bytes(), b"sentinel")

    @unittest.skipUnless(os.name == "nt", "requires the Windows Recycle Bin")
    def test_owned_fixture_is_recycled_and_sibling_remains(self):
        marker = self.parent / "outside"
        marker.write_bytes(b"sentinel")
        (self.root / "synthetic.txt").write_bytes(b"fixture")
        recycle_native_root(self.root, self.parent)
        self.assertFalse(self.root.exists())
        self.assertEqual(marker.read_bytes(), b"sentinel")
