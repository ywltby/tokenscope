"""验证独立夹具身份、失败保留和同一管道上多条请求的边界。"""

import io
import json
import os
import unittest
from unittest import mock

import go_fixture_recycler as worker
from workflow_test_temp import workflow_directory


@unittest.skipUnless(os.name == "nt", "Windows 夹具身份")
class FixtureWorkerCase(unittest.TestCase):
    def setUp(self):
        self.parent = self.enterContext(workflow_directory("tokenscope-worker-"))
        self.a = self.parent / "ts-go-123"
        self.b = self.parent / "ts-go-456"
        for root in (self.a, self.b):
            root.mkdir()
            (root / "中文.txt").write_text("fixture", encoding="utf-8")

    def request(self, *commands):
        output = io.StringIO()
        worker.serve(self.parent, io.StringIO("".join(command + "\n" for command in commands)), output)
        replies = [json.loads(line) for line in output.getvalue().splitlines()]
        self.assertEqual([reply["request"] for reply in replies], list(commands))
        return replies

    def test_outstanding_fixtures_are_retained_on_eof_and_failed_recycle_is_never_replayed(self):
        with mock.patch.object(worker, "recycle_directory", side_effect=OSError("missing receipt")) as recycle:
            replies = self.request("track ts-go-123", "track ts-go-456", "recycle ts-go-456", "recycle ts-go-456")
        self.assertEqual([r["ok"] for r in replies], [True, True, False, False])
        self.assertIn("missing receipt", replies[2]["error"])
        recycle.assert_called_once_with(self.b, self.parent, expected_identity=worker.directory_identity(self.b))
        self.assertTrue((self.a / "中文.txt").is_file())
        self.assertTrue((self.b / "中文.txt").is_file())

    def test_only_registered_direct_children_can_be_recycled(self):
        with mock.patch.object(worker, "recycle_directory") as recycle:
            replies = self.request("track ts-go-123/../ts-go-456", "track ts-go-456\\..",
                                   "track " + str(self.b), "recycle ts-go-456", "other ts-go-123",
                                   "track ts-go-123", "track ts-go-123", "recycle ts-go-123")
        self.assertEqual([r["ok"] for r in replies], [False] * 5 + [True, False, True])
        recycle.assert_called_once_with(self.a, self.parent, expected_identity=worker.directory_identity(self.a))

    def test_replaced_root_is_rejected_without_affecting_next_request(self):
        original = worker.directory_identity
        first = True

        def identity(path):
            nonlocal first
            if first and path == self.a:
                first = False
                return original(self.b)
            return original(path)

        with (mock.patch.object(worker, "directory_identity", side_effect=identity),
              mock.patch.object(worker, "recycle_directory") as recycle):
            replies = self.request("track ts-go-123", "recycle ts-go-123", "track ts-go-456", "recycle ts-go-456")
        self.assertEqual([r["ok"] for r in replies], [True, False, True, True])
        recycle.assert_called_once_with(self.b, self.parent, expected_identity=original(self.b))

    def test_hardlink_peer_outside_single_tree_refuses_the_request(self):
        (self.a / "peer").hardlink_to(self.b / "中文.txt")
        with mock.patch.object(worker, "recycle_directory") as recycle:
            replies = self.request("track ts-go-123", "recycle ts-go-123")
        self.assertFalse(replies[-1]["ok"])
        self.assertIn("hard-link", replies[-1]["error"])
        recycle.assert_not_called()
        self.assertTrue((self.b / "中文.txt").is_file())
