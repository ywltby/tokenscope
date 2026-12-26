import contextlib
import io
import os
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch

import run_go_tests as runner


class GoTestRunnerCase(unittest.TestCase):
    def test_protected_temp_is_rejected_before_allocating_a_fixture(self):
        profile = Path(__file__).resolve().parents[1]
        for directory in (".tokenscope", ".claude", ".codex", ".codebuddy", ".antigravity", ".zcode", ".dsh", ".qoder", ".qoder-cn", ".local/share/mimocode", ".local/share/opencode"):
            with self.subTest(directory=directory), \
                    patch.dict(os.environ, {"TMPDIR": str(profile / directory / "temp")}), \
                    patch.object(runner, "real_user_profile", return_value=profile), \
                    patch.object(runner.tempfile, "gettempdir", side_effect=AssertionError("unexpected write probe")), \
                    patch.object(runner.tempfile, "mkdtemp") as create:
                with self.assertRaisesRegex(OSError, "用户数据或来源目录"):
                    runner.new_sandbox()
                create.assert_not_called()

    def test_codebuddy_env_root_is_protected_before_temp_allocation(self):
        profile = Path(__file__).resolve().parents[1]
        custom = profile / "custom-profile"
        with (patch.dict(os.environ, {"TMPDIR": str(custom / "temp"), "CODEBUDDY_CONFIG_DIR": f" {custom} "}),
              patch.object(runner, "real_user_profile", return_value=profile),
              patch.object(runner.tempfile, "mkdtemp") as create):
            with self.assertRaisesRegex(OSError, "用户数据或来源目录"):
                runner.new_sandbox()
            create.assert_not_called()

    def test_dsh_home_is_protected_before_temp_allocation(self):
        profile = Path(__file__).resolve().parents[1]
        custom = profile / "custom-dsh"
        for source in (str(custom), "~/custom-dsh", r"~\custom-dsh"):
            with (self.subTest(source=source),
                  patch.dict(os.environ, {"TMPDIR": str(custom / "temp"), "DSH_HOME": f" {source} "}),
                  patch.object(runner, "real_user_profile", return_value=profile),
                  patch.object(runner.tempfile, "mkdtemp") as create):
                with self.assertRaisesRegex(OSError, "用户数据或来源目录"):
                    runner.new_sandbox()
                create.assert_not_called()

    def test_mimo_data_roots_are_protected_before_temp_allocation(self):
        profile = Path(__file__).resolve().parents[1]
        custom = profile / "custom-mimo"
        for key, child in (("MIMOCODE_HOME", "data"), ("XDG_DATA_HOME", "mimocode"), ("XDG_DATA_HOME", "opencode")):
            with (self.subTest(key=key),
                  patch.dict(os.environ, {"TMPDIR": str(custom / child / "temp"), key: f" {custom} "}),
                  patch.object(runner, "real_user_profile", return_value=profile),
                  patch.object(runner.tempfile, "mkdtemp") as create):
                with self.assertRaisesRegex(OSError, "用户数据或来源目录"):
                    runner.new_sandbox()
                create.assert_not_called()

    def test_padded_database_overrides_are_protected_before_using_temp(self):
        profile = Path(__file__).resolve().parents[1]
        db = profile / "custom database.sqlite"
        for key in ("ZCODE_SESSION_DB_PATH", "ZCODE_SESSION_DB", "MIMOCODE_DB", "OPENCODE_DB"):
            with (self.subTest(key=key),
                  patch.dict(os.environ, {"TMPDIR": str(db), key: f" \t{db}\u00a0"}),
                  patch.object(runner, "real_user_profile", return_value=profile)):
                with self.assertRaisesRegex(OSError, "用户数据或来源目录"):
                    runner.configured_temp_parent()

    @unittest.skipUnless(os.name == "nt", "Windows TEMP 与回收站契约")
    def test_gcc_uses_a_private_ascii_temp_outside_the_checkout(self):
        parent, fixture = runner.new_sandbox()
        try:
            self.assertEqual(parent, Path(tempfile.gettempdir()).resolve())
            self.assertTrue(str(fixture).isascii())
            self.assertEqual(fixture.parent, parent)
            self.assertTrue((fixture / "home").is_dir())
        finally:
            runner.recycle_directory(fixture, parent)

    def test_four_rounds_cannot_mix_build_tags_or_cgo(self):
        for race in (False, True):
            for acceptance in (False, True):
                with self.subTest(race=race, acceptance=acceptance):
                    cmd, env = runner.test_command(race=race, acceptance=acceptance,
                                                   packages=["./internal/example"],
                                                   environment={"GOFLAGS": "-modfile=wrong", "CGO_ENABLED": "9",
                                                                "CODEBUDDY_CONFIG_DIR": "foreign", "DSH_HOME": "foreign",
                                                                "MIMOCODE_HOME": "foreign", "XDG_DATA_HOME": "foreign",
                                                                "MIMOCODE_DB": "foreign", "OPENCODE_DB": "foreign"})
                    self.assertNotIn("CODEBUDDY_CONFIG_DIR", env)
                    self.assertNotIn("DSH_HOME", env)
                    for key in ("MIMOCODE_HOME", "MIMOCODE_DB", "OPENCODE_DB", "XDG_DATA_HOME"):
                        self.assertNotIn(key, env)
                    self.assertEqual(cmd, ["go", "test", *(["-race", "-p", "1"] if race else []),
                                           "./internal/example"])
                    self.assertEqual(env["CGO_ENABLED"], "1" if race else "0")
                    self.assertEqual(env["GOFLAGS"], "-tags=mygo_nowebview" + (",acceptance" if acceptance else ""))

    def test_success_recycles_and_failed_test_retains_its_own_root(self):
        repo = Path(__file__).resolve().parents[1]
        parent = repo / ".tmp"
        fixture = parent / "r-simulated"
        for test_status in (0, 19):
            with self.subTest(status=test_status), contextlib.redirect_stderr(io.StringIO()), \
                    patch.dict(os.environ, {"ZCODE_SESSION_DB_PATH": "host-only", "ZCODE_SESSION_DB": "host-only"}), \
                    patch.object(runner, "new_sandbox", return_value=(parent, fixture)), \
                    patch.object(runner, "directory_identity", return_value=(1, 2, 3), create=True), \
                    patch.object(runner, "go_cache_paths", return_value={}), \
                    patch.object(runner, "recycle_directory") as recycle, \
                    patch.object(runner.subprocess, "run", return_value=subprocess.CompletedProcess([], test_status)) as execute:
                self.assertEqual(runner.run(cwd=repo, race=False, acceptance=True), test_status)
                env = execute.call_args.kwargs["env"]
                self.assertNotIn("ZCODE_SESSION_DB_PATH", env)
                self.assertNotIn("ZCODE_SESSION_DB", env)
                for name in ("TMP", "TEMP", "TMPDIR", "GOTMPDIR"):
                    self.assertEqual(Path(env[name]), fixture)
                for name in ("HOME", "USERPROFILE", "LOCALAPPDATA", "APPDATA"):
                    self.assertTrue(Path(env[name]).is_relative_to(fixture))
                if test_status:
                    recycle.assert_not_called()
                else:
                    recycle.assert_called_once_with(fixture, parent, expected_identity=(1, 2, 3))

    def test_identity_is_captured_before_any_child_process(self):
        repo = Path(__file__).resolve().parents[1]
        parent = repo / ".tmp"
        fixture = parent / "r-simulated"
        order = []
        with (contextlib.redirect_stderr(io.StringIO()),
              patch.object(runner, "new_sandbox", return_value=(parent, fixture)),
              patch.object(runner, "directory_identity", side_effect=lambda _: order.append("identity") or (1, 2, 3), create=True),
              patch.object(runner, "go_cache_paths", side_effect=lambda *_: order.append("cache") or {}),
              patch.object(runner, "recycle_directory"),
              patch.object(runner.subprocess, "run", return_value=subprocess.CompletedProcess([], 0))):
            self.assertEqual(runner.run(cwd=repo, race=False, acceptance=False), 0)
        self.assertEqual(order, ["identity", "cache"])
