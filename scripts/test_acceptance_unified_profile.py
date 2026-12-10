"""AC02: the unified profile is synthetic and complete before any GUI launch."""

from contextlib import closing
import json
import os
from pathlib import Path
import sqlite3
import subprocess
import tempfile
import tomllib
import unittest

try:
    from .workflow_test_temp import workflow_directory
except ImportError:
    from workflow_test_temp import workflow_directory


class UnifiedProfileTests(unittest.TestCase):
    @unittest.skipUnless(os.name == "nt", "requires Windows paths")
    def test_zcode_overrides_and_sidecars_cannot_become_acceptance_roots(self):
        script = Path(__file__).with_name("prepare-native-acceptance.ps1")
        with workflow_directory("tokenscope-zcode-preflight-") as temporary:
            profile = temporary / "profile"
            profile.mkdir()
            db = temporary / "custom database.sqlite"
            legacy = temporary / "legacy database.sqlite"
            env = {**os.environ, "USERPROFILE": str(profile),
                   "ZCODE_SESSION_DB_PATH": f" \t{db}\u00a0", "ZCODE_SESSION_DB": f"\u00a0{legacy}\t "}
            for target in (db, Path(str(db) + "-wal"), Path(str(db) + "-shm"),
                           Path(str(db) + "-journal"), legacy, profile / ".zcode"):
                with self.subTest(target=target.name):
                    result = subprocess.run(
                        ["pwsh", "-NoProfile", "-File", str(script), "-Root", str(target)],
                        cwd=script.parent.parent, env=env, capture_output=True, timeout=30)
                    self.assertNotEqual(result.returncode, 0)
                    self.assertIn("受保护用户目录冲突", result.stderr.decode("utf-8", errors="replace"))
                    self.assertFalse(target.exists())

    @unittest.skipUnless(os.name == "nt", "requires Windows junction and NTFS hard links")
    def test_direct_prepare_rejects_reused_root_reparse_and_hardlinks_without_writes(self):
        for scenario in ("outside-junction", "outside-hardlink"):
            with self.subTest(scenario=scenario), tempfile.TemporaryDirectory(
                prefix="tokenscope-preflight-"
            ) as temporary:
                case = Path(temporary)
                root = case / "isolated"
                outside = case / "outside"
                home = case / "home"
                for folder in (root, outside, home):
                    folder.mkdir()
                manifest = root / "manifest.json"
                manifest.write_bytes(b'{"kind":"tokenscope-native-acceptance"}')
                sentinel = outside / "settings.toml"
                sentinel.write_bytes(b"synthetic sentinel")
                if scenario == "outside-junction":
                    junction = root / "sources" / "antigravity-cli"
                    junction.parent.mkdir()
                    subprocess.run(
                        ["pwsh", "-NoProfile", "-Command",
                         "New-Item -ItemType Junction -Path $env:TS_TEST_JUNCTION "
                         "-Target $env:TS_TEST_OUTSIDE | Out-Null"],
                        env={**os.environ, "TS_TEST_JUNCTION": str(junction),
                             "TS_TEST_OUTSIDE": str(outside)},
                        check=True, timeout=30,
                    )
                    expected_children = ["manifest.json", "sources"]
                else:
                    target = root / "tokenscope" / "settings.toml"
                    target.parent.mkdir()
                    os.link(sentinel, target)
                    self.assertEqual(sentinel.stat().st_nlink, 2)
                    expected_children = ["manifest.json", "tokenscope"]
                original_manifest = manifest.read_bytes()
                original_sentinel = sentinel.read_bytes()
                script = Path(__file__).with_name("prepare-native-acceptance.ps1")
                output = subprocess.run(
                    ["pwsh", "-NoProfile", "-File", str(script), "-Root", str(root)],
                    env={**os.environ, "USERPROFILE": str(home)},
                    capture_output=True, check=False, timeout=30,
                )
                log = (output.stdout + output.stderr).decode("utf-8", errors="replace")
                self.assertNotEqual(output.returncode, 0, log)
                self.assertNotIn("[prepare] claude-jsonl", log)
                self.assertEqual(sorted(p.name for p in root.iterdir()), expected_children)
                self.assertEqual(manifest.read_bytes(), original_manifest)
                self.assertEqual(sentinel.read_bytes(), original_sentinel)

    def test_profile_covers_identity_boundaries_schedules_and_ccs(self):
        with tempfile.TemporaryDirectory(prefix="tokenscope-unified-profile-") as temporary:
            root = Path(temporary) / "isolated"
            script = Path(__file__).with_name("prepare-native-acceptance.ps1")
            output = subprocess.run(
                ["pwsh", "-NoProfile", "-File", str(script), "-Root", str(root), "-Profile", "unified"],
                capture_output=True, check=False, timeout=30,
            )
            # 重定向时 pwsh 按控制台代码页输出（本机 936），这里只取诊断文本。
            self.assertEqual(output.returncode, 0,
                             (output.stdout + output.stderr).decode("utf-8", errors="replace"))
            manifest = json.loads((root / "manifest.json").read_text(encoding="utf-8"))
            self.assertEqual(manifest["profile"], "unified")
            self.assertFalse((root / "sources/antigravity-cli").exists())
            events = [json.loads(line) for file in (root / "sources/claude").rglob("*.jsonl")
                      if not file.name.startswith("broken-") for line in file.read_text(encoding="utf-8").splitlines()]
            self.assertEqual(len(events), 8)
            self.assertTrue({272000, 272001}.issubset({row["message"]["usage"]["input_tokens"] for row in events}))
            self.assertIn("claude-opus-5-5", {row["message"]["model"] for row in events})
            codex = next((root / "sources/codex").rglob("*.jsonl")).read_text(encoding="utf-8")
            self.assertIn("Claude_Opus_5.5", codex)
            pricing = tomllib.loads((root / "tokenscope/pricing.toml").read_text(encoding="utf-8"))
            self.assertTrue(any(row.get("segment") for row in pricing["model"]))
            self.assertTrue(any(row.get("schedule") for row in pricing["model"]))
            self.assertEqual(pricing["model_policy"][0]["cache_read"], "same_as_input")
            self.assertTrue(any("output" not in row for row in pricing["model"]))
            with closing(sqlite3.connect((root / "sources/cc-switch/cc-switch.db").as_uri() + "?mode=ro", uri=True)) as database:
                self.assertEqual(database.execute("SELECT count(*) FROM proxy_request_logs").fetchone()[0], 2)
                self.assertEqual(database.execute("SELECT count(*) FROM usage_daily_rollups").fetchone()[0], 1)


    def test_antigravity_profile_has_exact_synthetic_uses_and_workspace_schema(self):
        with tempfile.TemporaryDirectory(prefix="tokenscope-agy-fixture-") as temporary:
            root = Path(temporary) / "isolated"
            script = Path(__file__).with_name("prepare-native-acceptance.ps1")
            output = subprocess.run(
                ["pwsh", "-NoProfile", "-File", str(script), "-Root", str(root), "-Profile", "antigravity"],
                capture_output=True, check=False, timeout=30,
            )
            self.assertEqual(output.returncode, 0,
                             (output.stdout + output.stderr).decode("utf-8", errors="replace"))
            manifest = json.loads((root / "manifest.json").read_text(encoding="utf-8"))
            self.assertEqual(manifest["profile"], "antigravity")
            source = root / "sources/antigravity-cli"
            manifest_source = Path(manifest["antigravity_cli_source_dir"])
            # CI may spell TEMP with an 8.3 alias; the manifest uses the long path.
            self.assertTrue(manifest_source.samefile(source),
                            f"{manifest_source} does not identify {source}")
            files = sorted(p.relative_to(source).as_posix() for p in source.rglob("*") if p.is_file())
            self.assertEqual(files, [
                "brain/agy-fixture-child/.system_generated/logs/transcript.jsonl",
                "brain/agy-fixture-main/.system_generated/logs/transcript.jsonl",
                "brain/agy-fixture-unmapped/.system_generated/logs/transcript.jsonl",
                "conversation_summaries.db",
            ])
            read_lines = lambda session: (source / "brain" / session / ".system_generated/logs/transcript.jsonl").read_text(encoding="utf-8").splitlines()
            main = [json.loads(line) for line in read_lines("agy-fixture-main")[:-1]]
            self.assertEqual([(row["step_index"], row["type"], row["status"]) for row in main], [
                (0, "USER_INPUT", "DONE"), (1, "PLANNER_RESPONSE", "DONE"),
                (2, "USER_INPUT", "DONE"), (3, "CHECKPOINT", "DONE"),
                (4, "PLANNER_RESPONSE", "DONE"), (5, "PLANNER_RESPONSE", "RUNNING"),
            ])
            body, tail = main[2]["content"].rsplit("</USER_REQUEST>", 1)
            self.assertIn("Fixture Fake Model", body)
            self.assertNotIn("<USER_SETTINGS_CHANGE>", tail)
            self.assertIn("Synthetic Agy Model (High)", main[0]["content"].rsplit("</USER_REQUEST>", 1)[1])
            child = json.loads(read_lines("agy-fixture-child")[0])
            self.assertNotIn("model", child)
            self.assertEqual(child["input_tokens"], 13)
            prices = tomllib.loads((root / "tokenscope/pricing.toml").read_text(encoding="utf-8"))
            self.assertIn("provider/unknown", {row["prefix"] for row in prices["model"]})
            self.assertIn("synthetic-agy-model-high", {row["prefix"] for row in prices["model"]})
            with closing(sqlite3.connect((source / "conversation_summaries.db").as_uri() + "?mode=ro", uri=True)) as database:
                self.assertEqual(database.execute(
                    "SELECT conversation_id, workspace_uris FROM conversation_summaries ORDER BY conversation_id"
                ).fetchall(), [
                    ("agy-fixture-child", '["file:///C:/acceptance/workspace/tokenscope"]'),
                    ("agy-fixture-main", '["file:///C:/acceptance/workspace/tokenscope"]'),
                ])


if __name__ == "__main__":
    unittest.main()
