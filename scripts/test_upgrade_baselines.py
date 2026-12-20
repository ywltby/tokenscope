"""升级起点登记表与选择规则的契约测试：全部离线，远端读取用替身。

断言里的版本集合来自 `scripts/fixtures/upgrade_baselines_test.json`——一份固定的历史
快照，而不是仓库里的真实登记表。真实登记表每发布一版都要登记新条目，若契约直接读它，
每次登记都得连测试一起改；这里只验证规则本身，登记动作另有 `test_upgrade_workflow.py`
和 `upgrade_baselines.py check` 覆盖。"""

import copy
import json
import os
from pathlib import Path
import ssl
import subprocess
import tempfile
import unittest
from unittest.mock import patch
from urllib.error import HTTPError, URLError

import upgrade_baselines as baselines

SHA = "a" * 40
FINGERPRINT = {"cache_schema": "11", "history_schema": "4", "parser_revision": "1",
               "identity_revision": "1", "pricing_index": "9", "settings_format": "1"}


def release(tag, assets, commit=SHA, draft=False):
    return {"tag_name": tag, "draft": draft, "assets": assets}


def asset(name, digest=None, tag="v0.3.2"):
    value = {"name": name,
             "browser_download_url": f"https://github.com/ywltby/tokenscope/releases/download/{tag}/{name}"}
    if digest is not None:
        value["digest"] = "sha256:" + digest
    return value


class FakeApi:
    def __init__(self, releases=None, commits=None):
        self.releases = releases or {}
        self.commits = commits or {}

    def release(self, tag):
        return self.releases.get(tag)

    def tag_commit(self, tag):
        return self.commits.get(tag)


class RegistryCase(unittest.TestCase):
    TEST_REGISTRY = baselines.ROOT / "scripts/fixtures/upgrade_baselines_test.json"

    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="tokenscope-baselines-")
        self.addCleanup(self.temp.cleanup)
        self.registry = baselines.load_registry(self.TEST_REGISTRY)

    def write(self, payload):
        path = Path(self.temp.name) / "upgrade_baselines.json"
        path.write_text(json.dumps(payload, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")
        return path

    def without(self, *versions):
        registry = copy.deepcopy(self.registry)
        registry["entries"] = [e for e in registry["entries"] if e["version"] not in versions]
        return registry

    def with_entry(self, version, **changes):
        registry = copy.deepcopy(self.registry)
        for entry in registry["entries"]:
            if entry["version"] == version:
                entry.update(changes)
                return registry
        raise AssertionError(f"登记表没有 {version}")


class SelectionCase(RegistryCase):
    def test_published_registry_selects_baseline_and_previous_version(self):
        selected = baselines.select_origins(self.registry, "0.3.3")
        self.assertEqual([e["version"] for e in selected], ["0.1.0", "0.3.2"])
        payload = baselines.selection_payload(self.registry, "0.3.3")
        self.assertEqual(payload["origins"], ["0.1.0", "0.3.2"])
        self.assertEqual(payload["include"], [
            {"origin": "0.1.0", "source_state": "present"},
            {"origin": "0.1.0", "source_state": "deleted"},
            {"origin": "0.3.2", "source_state": "present"},
            {"origin": "0.3.2", "source_state": "deleted"}])
        self.assertEqual(payload["chain"], payload["origins"])

    def test_before_previous_version_is_registered_selection_falls_back(self):
        registry = self.without("0.3.2")
        self.assertEqual([e["version"] for e in baselines.select_origins(registry, "0.3.2")],
                         ["0.1.0", "0.3.1"])
        self.assertEqual([e["version"] for e in baselines.select_origins(registry, "0.3.3")],
                         ["0.1.0", "0.3.1"])

    def test_withdrawn_and_unpublished_versions_are_never_origins(self):
        registry = self.with_entry("0.3.3", status="withdrawn",
                                   withdrawn={"date": "2026-10-20", "reason": "崩溃"})
        registry["entries"].append({"version": "0.3.4", "tag": "v0.3.4", "commit": SHA,
                                    "origin_release": "v0.3.4", "profile": "history",
                                    "status": "unpublished", "assets": []})
        self.assertEqual([e["version"] for e in baselines.select_origins(registry, "0.3.5")],
                         ["0.1.0", "0.3.2"])

    def test_each_persistent_format_keeps_its_own_latest_representative(self):
        registry = self.with_entry("0.2.0", persistent_format={**FINGERPRINT, "history_schema": "3"})
        selected = [e["version"] for e in baselines.select_origins(registry, "0.3.3")]
        self.assertEqual(selected, ["0.1.0", "0.2.0", "0.3.2"])

    def test_two_versions_of_one_format_are_not_treated_as_separate_groups(self):
        registry = self.with_entry("0.2.1", persistent_format={**FINGERPRINT, "history_schema": "3"})
        registry = copy.deepcopy(registry)
        selected = [e["version"] for e in baselines.select_origins(registry, "0.3.3")]
        self.assertEqual(selected, ["0.1.0", "0.2.1", "0.3.2"])

    def test_pricing_index_only_difference_does_not_split_groups(self):
        # 2026-11-14（用户批准的方案 A）：价格索引是升级时**自动重建**的派生
        # 缓存（v10→v11 已验证拒绝读取后按来源重建），不产生需要升级夹具
        # 覆盖的迁移差异——仅 pricing_index 不同的两个版本属于同一分组，取
        # 最新一个作代表。分组键单独定义（ORIGIN_GROUP_KEYS），不从
        # PERSISTENT_KEYS / 发布元数据 / 资产核验中删除 pricing_index。
        registry = self.with_entry("0.3.2", persistent_format={**FINGERPRINT, "pricing_index": "10"})
        selected = [e["version"] for e in baselines.select_origins(registry, "0.3.3")]
        self.assertEqual(selected, ["0.1.0", "0.3.2"],
                         "仅 pricing_index 不同不新增分组：仍取该组最新 0.3.2")

    def test_other_format_fields_still_split_groups(self):
        # 除 pricing_index 外的任何字段不同仍分别保留代表（迁移路径有差异，
        # 必须各有起点）。
        for field, value in (("cache_schema", "12"), ("history_schema", "5"),
                             ("parser_revision", "2"), ("identity_revision", "2"),
                             ("settings_format", "2")):
            registry = self.with_entry("0.3.2", persistent_format={**FINGERPRINT, field: value})
            selected = [e["version"] for e in baselines.select_origins(registry, "0.3.3")]
            self.assertEqual(
                selected, ["0.1.0", "0.3.1", "0.3.2"],
                f"{field} 不同必须仍是独立分组")

    def test_missing_or_withdrawn_baseline_requires_review(self):
        for registry in (self.without("0.1.0"),
                         self.with_entry("0.1.0", status="withdrawn",
                                         withdrawn={"date": "2026-10-20", "reason": "崩溃"})):
            with self.subTest(registry=registry["entries"][0]["version"]):
                with self.assertRaises(ValueError):
                    baselines.select_origins(registry, "0.3.3")

    def test_too_many_origins_stop_instead_of_expanding_silently(self):
        registry = self.without("0.3.2", "0.3.3")
        for index, version in enumerate(("0.3.2", "0.3.3", "0.3.4", "0.3.5", "0.3.6", "0.3.7", "0.3.8", "0.3.9")):
            registry["entries"].append({
                "version": version, "tag": "v" + version, "commit": SHA,
                "origin_release": "v" + version, "profile": "history", "status": "published",
                "persistent_format": {**FINGERPRINT, "history_schema": str(10 + index)},
                "assets": [{"name": f"TokenScope_v{version}_windows-x64-setup.exe",
                            "url": "https://github.com/ywltby/tokenscope/releases/download/v"
                                   f"{version}/TokenScope_v{version}_windows-x64-setup.exe",
                            "sha256": "0" * 64}]})
        self.assertEqual(len(baselines.select_origins(registry, "0.3.8")), 8)
        payload = baselines.selection_payload(registry, "0.3.9")
        origins = ["0.1.0", "0.3.1", "0.3.2", "0.3.3", "0.3.4", "0.3.5", "0.3.6", "0.3.7", "0.3.8"]
        self.assertEqual(payload["origins"], origins)
        self.assertEqual(payload["chain"], origins)
        self.assertEqual(payload["include"], [
            {"origin": origin, "source_state": state}
            for origin in origins for state in ("present", "deleted")
        ])
        with self.assertRaisesRegex(ValueError, "起点数 10 超过 9"):
            baselines.select_origins(registry, "0.3.10")


class RegistryValidationCase(RegistryCase):
    def payload(self):
        return copy.deepcopy(self.registry)

    def assert_rejected(self, payload):
        with self.assertRaises(ValueError):
            baselines.load_registry(self.write(payload))

    def test_new_installer_uses_version_and_architecture_without_rewriting_old_assets(self):
        payload = self.payload()
        entry = next(value for value in payload["entries"] if value["version"] == "0.3.2")
        original = copy.deepcopy(baselines.installer_asset(entry))
        name = "tokenscope-setup-0.3.2-amd64.exe"
        go = {**original, "name": name, "url": original["url"].rsplit("/", 1)[0] + "/" + name}
        entry["assets"] = [go if item == original else item for item in entry["assets"]]
        parsed = baselines.load_registry(self.write(payload))
        self.assertEqual(baselines.installer_asset(baselines.published_entry(parsed, "0.3.2")), go)
        old = baselines.published_entry(self.registry, "0.3.2")
        self.assertEqual(baselines.installer_asset(old), original)
        for candidate in ("tokenscope-setup-0.3.1-amd64.exe", "tokenscope-setup-0.3.2-arm64.exe"):
            with self.subTest(candidate=candidate):
                invalid = copy.deepcopy(payload)
                bad = baselines.entry_of(invalid, "0.3.2")["assets"]
                for item in bad:
                    if item["name"] == name:
                        item["name"] = candidate
                        item["url"] = item["url"].rsplit("/", 1)[0] + "/" + candidate
                self.assert_rejected(invalid)
        entry["assets"].append(original)
        self.assert_rejected(payload)

    def test_broken_registry_structures_are_rejected(self):
        payload = self.payload()
        payload["schema_version"] = 1
        self.assert_rejected(payload)
        payload = self.payload()
        payload["entries"][1]["assets"][0]["sha256"] = "not-a-digest"
        self.assert_rejected(payload)
        payload = self.payload()
        payload["entries"][1]["assets"][0]["url"] = "https://example.invalid/setup.exe"
        self.assert_rejected(payload)
        payload = self.payload()
        payload["entries"][1]["assets"] = payload["entries"][1]["assets"][:2]
        self.assert_rejected(payload)
        payload = self.payload()
        payload["entries"][1]["assets"].append(copy.deepcopy(payload["entries"][1]["assets"][0]))
        self.assert_rejected(payload)
        payload = self.payload()
        payload["entries"][1]["profile"] = "legacy-cache"
        self.assert_rejected(payload)
        payload = self.payload()
        payload["entries"][1]["status"] = "withdrawn"
        self.assert_rejected(payload)
        payload = self.payload()
        payload["entries"][1]["persistent_format"].pop("identity_revision")
        self.assert_rejected(payload)
        payload = self.payload()
        payload["entries"][1]["persistent_format"]["history_schema"] = 4
        self.assert_rejected(payload)
        payload = self.payload()
        payload["entries"][1]["expected_after"] = {"present": "scripts/fixtures/x.json"}
        self.assert_rejected(payload)
        payload = self.payload()
        payload["entries"][1]["commit"] = "short"
        self.assert_rejected(payload)

    def test_unpublished_entry_carries_commit_and_reason_without_assets(self):
        payload = self.payload()
        payload["entries"].append({"version": "0.3.4", "tag": "v0.3.4", "commit": SHA,
                                   "origin_release": "v0.3.4", "profile": "history",
                                   "status": "unpublished", "assets": []})
        path = self.write(payload)
        registry = baselines.load_registry(path)
        self.assertEqual(registry["entries"][-1]["status"], "unpublished")

    def test_resolved_entry_exposes_manifest_paths_and_installer(self):
        view = baselines.resolved_entry(baselines.published_entry(self.registry, "0.2.0"))
        self.assertEqual(view["expected_old"], str(baselines.ROOT / baselines.DEFAULT_EXPECTED))
        self.assertEqual(view["expected_after"]["present"], view["expected_old"])
        self.assertEqual(view["expected_after"]["deleted"], view["expected_old"])
        self.assertEqual(view["installer_name"], "TokenScope_v0.2.0_windows-x64-setup.exe")
        self.assertEqual(view["installer_sha256"],
                         "2a84dad613481b28ba09b0c820eba11875ee93ee5b6afb20d34bd3b7fcccbb9c")

    def test_privacy_revision_follows_settings_format(self):
        # 0.6.0 起设置格式 3 的基线认识隐私修订号：登记必须携带该基线自己
        # 认识的修订号（编排旧阶段播种同意与闸门观察适用性都取自它）；
        # 格式 < 3 的布尔时代基线不得登记。
        payload = self.payload()
        payload["entries"][1]["persistent_format"]["settings_format"] = "3"
        self.assert_rejected(payload)
        payload["entries"][1]["privacy_revision"] = 0
        self.assert_rejected(payload)
        payload["entries"][1]["privacy_revision"] = True
        self.assert_rejected(payload)
        payload["entries"][1]["privacy_revision"] = 2
        baselines.load_registry(self.write(payload))
        payload = self.payload()
        payload["entries"][1]["privacy_revision"] = 2
        self.assert_rejected(payload)

    def test_resolved_entry_exposes_privacy_revision(self):
        view = baselines.resolved_entry(baselines.published_entry(self.registry, "0.2.0"))
        self.assertIsNone(view["privacy_revision"])

    def test_resolved_entry_preserves_agreement_revision(self):
        # 2026-11-04 真实缺陷：协议能力必须穿过 entries/resolved_entry 到达
        # PowerShell 装配链（Get-UpgradeBaselines 读的就是 resolved 视图）——
        # 白名单丢字段会让 0.6.1 历史起点被误装配成隐私-only。
        payload = self.payload()
        entry = payload["entries"][1]
        version = entry["version"]
        entry["persistent_format"]["settings_format"] = "3"
        entry["privacy_revision"] = 3
        entry["agreement_revision"] = 3
        registry = baselines.load_registry(self.write(payload))
        view = baselines.resolved_entry(baselines.published_entry(registry, version))
        self.assertEqual(view["agreement_revision"], 3)
        self.assertEqual(view["privacy_revision"], 3)
        outbound = baselines.entries_payload(registry)
        target = next(e for e in outbound["entries"] if e["version"] == version)
        self.assertEqual(target["agreement_revision"], 3)
        # 0.6.0 形态（隐私-only）：视图中协议修订为 None，不冒充协议感知。
        payload2 = self.payload()
        entry2 = payload2["entries"][1]
        version2 = entry2["version"]
        entry2["persistent_format"]["settings_format"] = "3"
        entry2["privacy_revision"] = 2
        registry2 = baselines.load_registry(self.write(payload2))
        view2 = baselines.resolved_entry(baselines.published_entry(registry2, version2))
        self.assertIsNone(view2["agreement_revision"])

    def test_agreement_revision_validation(self):
        # agreement_revision 与 privacy_revision 共用「共同同意修订号」：
        # 只接受格式 3 起的正整数且等于 privacy_revision，其余一律拒绝。
        good = self.payload()
        entry = good["entries"][1]
        entry["persistent_format"]["settings_format"] = "3"
        entry["privacy_revision"] = 3
        entry["agreement_revision"] = 3
        baselines.load_registry(self.write(good))
        for bad in (0, True, 4, "3"):
            with self.subTest(value=bad):
                payload = self.payload()
                item = payload["entries"][1]
                item["persistent_format"]["settings_format"] = "3"
                item["privacy_revision"] = 3
                item["agreement_revision"] = bad
                self.assert_rejected(payload)
        # 布尔时代（格式 < 3）基线不得携带协议字段。
        payload = self.payload()
        payload["entries"][1]["agreement_revision"] = 2
        self.assert_rejected(payload)


class CheckCase(RegistryCase):
    def setUp(self):
        super().setUp()
        self.work = Path(self.temp.name) / "downloads"
        self.work.mkdir()
        self.metadata_file = self.work / "build-metadata.json"

    def api_for_registry(self, registry, *, commit_ok=True, drop=(), replace=()):
        releases, commits = {}, {}
        for entry in registry["entries"]:
            if entry["version"] in drop:
                continue
            assets = []
            for a in entry["assets"]:
                digest = "0" * 64 if a["name"] in replace else a["sha256"]
                assets.append(asset(a["name"], digest))
            releases[entry["tag"]] = release(entry["tag"], assets)
            commits[entry["tag"]] = entry["commit"] if commit_ok else SHA
        return FakeApi(releases, commits)

    def run_check(self, registry, base="0.3.2", **kwargs):
        path = self.write(registry)
        api = self.api_for_registry(registry, **kwargs)
        with patch.object(baselines, "base_version", return_value=base), \
                patch.object(baselines, "download", return_value=(self.metadata_file, "0" * 64)):
            self.metadata_file.write_text(json.dumps({"schema_version": 1}), encoding="utf-8")
            return baselines.check_registry("origin/main", path=path, api=api)

    def test_missing_base_version_is_reported_with_the_add_command(self):
        registry = self.without("0.3.2")
        path = self.write(registry)
        with patch.object(baselines, "base_version", return_value="0.3.2"):
            with self.assertRaises(ValueError) as caught:
                baselines.check_registry("origin/main", path=path, api=self.api_for_registry(registry))
        self.assertIn("add --tag v0.3.2", str(caught.exception))

    def test_non_published_base_version_is_reported_but_still_mergeable(self):
        for status in ("unpublished", "withdrawn"):
            with self.subTest(status=status):
                registry = copy.deepcopy(self.registry)
                entry = next(e for e in registry["entries"] if e["version"] == "0.3.2")
                entry["status"] = status
                if status == "withdrawn":
                    entry["withdrawn"] = {"date": "2026-10-20", "reason": "崩溃"}
                else:
                    entry["assets"] = []
                    entry["persistent_format"] = None
                path = self.write(registry)
                with patch.object(baselines, "base_version", return_value="0.3.2"), \
                        patch.object(baselines, "download",
                                     return_value=(self.metadata_file, "0" * 64)):
                    self.metadata_file.write_text(json.dumps({"schema_version": 1}),
                                                  encoding="utf-8")
                    result = baselines.check_registry("origin/main", path=path,
                                                      api=self.api_for_registry(registry))
                self.assertEqual(result["base_version"], "0.3.2")
                self.assertTrue(any("0.3.2" in warning for warning in result["warnings"]))
                self.assertNotIn("0.3.2", result["checked"])

    def test_unpublished_entry_keeps_expectations_without_installer(self):
        registry = copy.deepcopy(self.registry)
        registry["entries"].append({"version": "0.3.4", "tag": "v0.3.4", "commit": SHA,
                                    "origin_release": "v0.3.4", "profile": "history",
                                    "status": "unpublished", "persistent_format": None,
                                    "assets": []})
        payload = baselines.entries_payload(baselines.load_registry(self.write(registry)))
        entry = payload["entries"][-1]
        self.assertEqual(entry["version"], "0.3.4")
        self.assertEqual(entry["status"], "unpublished")
        self.assertIsNone(entry["installer_name"])
        self.assertIsNone(entry["installer_sha256"])
        self.assertIsNone(entry["persistent_format"])
        self.assertTrue(entry["expected_old"].endswith("expected.json"))

    def test_deleted_release_or_moved_tag_fails_with_withdrawn_hint(self):
        for kwargs in ({"drop": ("0.3.1",)}, {"commit_ok": False}):
            with self.subTest(kwargs=kwargs), self.assertRaises(ValueError) as caught:
                self.run_check(self.registry, **kwargs)
            self.assertIn("withdrawn", str(caught.exception))

    def test_replaced_asset_digest_fails(self):
        with self.assertRaises(ValueError) as caught:
            self.run_check(self.registry, replace=("TokenScope_v0.3.1_windows-x64-setup.exe",))
        self.assertIn("被替换", str(caught.exception))

    def test_withdrawn_entry_with_existing_release_is_only_a_warning(self):
        registry = self.with_entry("0.3.1", status="withdrawn",
                                   withdrawn={"date": "2026-10-20", "reason": "崩溃"})
        result = self.run_check(registry)
        self.assertEqual(result["checked"], ["0.1.0", "0.2.0", "0.2.1", "0.3.0", "0.3.2", "0.3.3"])
        self.assertTrue(any("0.3.1" in warning for warning in result["warnings"]))

    def test_metadata_fingerprint_must_match_the_registry(self):
        registry = copy.deepcopy(self.registry)
        api = self.api_for_registry(registry)
        path = self.write(registry)
        metadata = {"schema_version": 2, "persistent_format": {**FINGERPRINT, "settings_format": "2"}}

        def fake_download(url, sha256, directory, name):
            self.metadata_file.write_text(json.dumps(metadata), encoding="utf-8")
            return self.metadata_file, sha256 or "0" * 64

        with patch.object(baselines, "base_version", return_value="0.3.2"), \
                patch.object(baselines, "download", side_effect=fake_download):
            with self.assertRaises(ValueError) as caught:
                baselines.check_registry("origin/main", path=path, api=api)
        self.assertIn("持久格式", str(caught.exception))

    def test_metadata_pricing_index_mismatch_is_still_rejected(self):
        # 2026-11-14（方案 A）：pricing_index 只从**选点分组键**排除——登记表
        # 与发布元数据的一致性校验仍用完整指纹，任何一项（含 pricing_index）
        # 不一致都拒绝，不因分组调整放松资产核验。
        registry = copy.deepcopy(self.registry)
        api = self.api_for_registry(registry)
        path = self.write(registry)
        metadata = {"schema_version": 2, "persistent_format": {**FINGERPRINT, "pricing_index": "10"}}

        def fake_download(url, sha256, directory, name):
            self.metadata_file.write_text(json.dumps(metadata), encoding="utf-8")
            return self.metadata_file, sha256 or "0" * 64

        with patch.object(baselines, "base_version", return_value="0.3.2"), \
                patch.object(baselines, "download", side_effect=fake_download):
            with self.assertRaises(ValueError) as caught:
                baselines.check_registry("origin/main", path=path, api=api)
        self.assertIn("持久格式", str(caught.exception))

    def test_github_errors_are_not_skipped(self):
        class Broken(FakeApi):
            def __init__(self, inner):
                super().__init__(inner.releases, inner.commits)

            def release(self, tag):
                raise RuntimeError("GitHub 读取失败：HTTP 500")

        path = self.write(self.registry)
        with patch.object(baselines, "base_version", return_value="0.3.2"):
            with self.assertRaises(RuntimeError):
                baselines.check_registry("origin/main", path=path,
                                         api=Broken(self.api_for_registry(self.registry)))


class AddCase(RegistryCase):
    def test_unpublished_release_waits_and_unpublished_status_needs_reason(self):
        registry = self.without("0.3.3")
        path = self.write(registry)
        with self.assertRaises(ValueError) as caught:
            baselines.add_entry("v0.3.3", api=FakeApi(), path=path)
        self.assertIn("等待 v0.3.3", str(caught.exception))
        with self.assertRaises(ValueError):
            baselines.add_entry("v0.3.3", api=FakeApi(), path=path, status="unpublished")
        entry = baselines.add_entry("v0.3.3", api=FakeApi(), path=path, status="unpublished",
                                    commit=SHA, reason="发布流水线失败")
        self.assertEqual(entry["status"], "unpublished")
        self.assertEqual(baselines.load_registry(path)["entries"][-1]["version"], "0.3.3")

    def test_schema_one_metadata_requires_manual_registration(self):
        registry = self.without("0.3.3")
        path = self.write(registry)
        assets = [asset("TokenScope_v0.3.3_windows-x64-setup.exe", "1" * 64, tag="v0.3.3"),
                  asset("SHA256SUMS.txt", "2" * 64, tag="v0.3.3"),
                  asset("provenance.sigstore.json", "3" * 64, tag="v0.3.3"),
                  asset("build-metadata.json", "4" * 64, tag="v0.3.3")]
        api = FakeApi({"v0.3.3": release("v0.3.3", assets, commit=SHA)}, {"v0.3.3": SHA})
        metadata = self.work_dir() / "build-metadata.json"

        def fake_download(url, sha256, directory, name):
            path_ = Path(directory) / name
            if name == "build-metadata.json":
                path_.write_text(json.dumps({"schema_version": 1, "version": "0.3.3"}),
                                 encoding="utf-8")
            else:
                path_.write_bytes(name.encode("utf-8"))
            return path_, "1" * 64

        with patch.object(baselines, "download", side_effect=fake_download):
            with self.assertRaises(ValueError) as caught:
                baselines.add_entry("v0.3.3", api=api, path=path)
        self.assertIn("persistent_format", str(caught.exception))
        self.assertEqual(len(baselines.load_registry(path)["entries"]), 6)

    def work_dir(self):
        return Path(self.temp.name)

    def test_add_registers_downloaded_assets_and_metadata(self):
        registry = self.without("0.3.3")
        path = self.write(registry)
        names = ["TokenScope_v0.3.3_windows-x64-setup.exe", "SHA256SUMS.txt",
                 "provenance.sigstore.json", "build-metadata.json"]
        api = FakeApi({"v0.3.3": release("v0.3.3", [asset(n, "5" * 64, tag="v0.3.3") for n in names],
                                        commit=SHA)}, {"v0.3.3": SHA})

        def fake_download(url, sha256, directory, name):
            path_ = Path(directory) / name
            if name == "build-metadata.json":
                path_.write_text(json.dumps({"schema_version": 2, "persistent_format": FINGERPRINT}),
                                 encoding="utf-8")
            else:
                path_.write_bytes(name.encode("utf-8"))
            return path_, "5" * 64

        with patch.object(baselines, "download", side_effect=fake_download):
            with patch.object(baselines, "digest", return_value="5" * 64):
                entry = baselines.add_entry("v0.3.3", api=api, path=path,
                                            directory=self.temp.name)
        self.assertEqual([a["sha256"] for a in entry["assets"]], ["5" * 64] * 4)
        self.assertEqual(entry["origin_release"], "v0.3.3")
        self.assertEqual(entry["profile"], "history")
        self.assertEqual(entry["persistent_format"], FINGERPRINT)
        self.assertNotIn("privacy_revision", entry)
        stored = baselines.load_registry(path)
        self.assertEqual([e["version"] for e in stored["entries"]],
                         ["0.1.0", "0.2.0", "0.2.1", "0.3.0", "0.3.1", "0.3.2", "0.3.3"])

    def test_format3_add_registers_tag_privacy_revision_and_reloads(self):
        # PR52 复盘反例（probe_baseline_registration.py）：设置格式 3 的
        # add_entry 不带 privacy_revision 就写盘，登记「成功」后 load_registry
        # 拒读整表。修复后：修订号取自该标签自身源码（不读当前工作树），
        # add → reload → select → check 全链可用。
        registry = self.without("0.3.3")
        path = self.write(registry)
        names = ["TokenScope_v0.3.3_windows-x64-setup.exe", "SHA256SUMS.txt",
                 "provenance.sigstore.json", "build-metadata.json"]
        api = FakeApi({"v0.3.3": release("v0.3.3", [asset(n, "5" * 64, tag="v0.3.3") for n in names],
                                        commit=SHA)}, {"v0.3.3": SHA})

        def fake_download(url, sha256, directory, name):
            path_ = Path(directory) / name
            if name == "build-metadata.json":
                path_.write_text(json.dumps({"schema_version": 2,
                                             "persistent_format": {**FINGERPRINT, "settings_format": "3"}}),
                                 encoding="utf-8")
            else:
                path_.write_bytes(name.encode("utf-8"))
            return path_, "5" * 64

        with patch.object(baselines, "download", side_effect=fake_download), \
                patch.object(baselines, "digest", return_value="5" * 64), \
                patch.object(baselines, "read_tag_privacy_revision", return_value=2), \
                patch.object(baselines, "read_tag_agreement_required", return_value=False):
            entry = baselines.add_entry("v0.3.3", api=api, path=path, directory=self.temp.name)
        self.assertEqual(entry["privacy_revision"], 2)
        reloaded = baselines.load_registry(path)
        view = baselines.resolved_entry(baselines.published_entry(reloaded, "0.3.3"))
        self.assertEqual(view["privacy_revision"], 2)
        self.assertEqual(baselines.selection_payload(reloaded, "0.3.4")["origins"][-1], "0.3.3")
        releases, commits = {}, {}
        for stored in reloaded["entries"]:
            releases[stored["tag"]] = release(stored["tag"],
                                              [asset(a["name"], a["sha256"]) for a in stored["assets"]])
            commits[stored["tag"]] = stored["commit"]

        def check_download(url, sha256, directory, name):
            path_ = Path(directory) / name
            path_.write_text(json.dumps({"schema_version": 1}), encoding="utf-8")
            return path_, sha256

        with patch.object(baselines, "base_version", return_value="0.3.2"), \
                patch.object(baselines, "download", side_effect=check_download):
            result = baselines.check_registry("origin/main", path=path, api=FakeApi(releases, commits))
        self.assertEqual(result["checked"][-1], "0.3.3")

    def test_format3_add_fails_clean_without_tag_revision(self):
        # 标签源码拿不到修订号 → 写盘前整表校验失败，登记表保持原样
        # （不能把「下一次 load 拒读」的坏表留给 CI）。
        registry = self.without("0.3.3")
        path = self.write(registry)
        names = ["TokenScope_v0.3.3_windows-x64-setup.exe", "SHA256SUMS.txt",
                 "provenance.sigstore.json", "build-metadata.json"]
        api = FakeApi({"v0.3.3": release("v0.3.3", [asset(n, "5" * 64, tag="v0.3.3") for n in names],
                                        commit=SHA)}, {"v0.3.3": SHA})

        def fake_download(url, sha256, directory, name):
            path_ = Path(directory) / name
            if name == "build-metadata.json":
                path_.write_text(json.dumps({"schema_version": 2,
                                             "persistent_format": {**FINGERPRINT, "settings_format": "3"}}),
                                 encoding="utf-8")
            else:
                path_.write_bytes(name.encode("utf-8"))
            return path_, "5" * 64

        with patch.object(baselines, "download", side_effect=fake_download), \
                patch.object(baselines, "digest", return_value="5" * 64), \
                patch.object(baselines, "read_tag_privacy_revision", return_value=None, create=True):
            with self.assertRaises(ValueError) as caught:
                baselines.add_entry("v0.3.3", api=api, path=path, directory=self.temp.name)
        self.assertIn("PRIVACY_POLICY_REVISION", str(caught.exception))
        self.assertEqual(baselines.load_registry(path), registry)

    def test_format3_add_registers_agreement_revision_from_indented_tag_source(self):
        # 2026-11-04 真实缺陷回归：真实 settings.rs 的协议字段带缩进，
        # 行首锚定识别不到 → add 产出缺 agreement_revision 的 0.6.1 条目，
        # 之后以它为历史起点会被装配成隐私-only 门禁。真实读取链
        # （read_tag_privacy_revision → extract、read_tag_agreement_required →
        # supports_user_agreement）经替身 git 全程参与，不替身被测函数本身。
        registry = self.without("0.3.3")
        path = self.write(registry)
        names = ["TokenScope_v0.3.3_windows-x64-setup.exe", "SHA256SUMS.txt",
                 "provenance.sigstore.json", "build-metadata.json"]
        api = FakeApi({"v0.3.3": release("v0.3.3", [asset(n, "5" * 64, tag="v0.3.3") for n in names],
                                        commit=SHA)}, {"v0.3.3": SHA})

        def fake_download(url, sha256, directory, name):
            path_ = Path(directory) / name
            if name == "build-metadata.json":
                path_.write_text(json.dumps({"schema_version": 2,
                                             "persistent_format": {**FINGERPRINT, "settings_format": "3"}}),
                                 encoding="utf-8")
            else:
                path_.write_bytes(name.encode("utf-8"))
            return path_, "5" * 64

        def fake_git_show(args, **kwargs):
            if "ls-tree" in args:
                path = "crates/tokenscope-core/src/settings.rs"
                return subprocess.CompletedProcess(args, 0, stdout=path if args[-1] == path else "",
                                                   stderr="")
            return subprocess.CompletedProcess(args, 0,
                                               stdout=PrivacyRevisionLexerCase.AGREEMENT_REAL_SHAPE,
                                               stderr="")

        with patch.object(baselines, "download", side_effect=fake_download), \
                patch.object(baselines, "digest", return_value="5" * 64), \
                patch.object(baselines.subprocess, "run", side_effect=fake_git_show):
            entry = baselines.add_entry("v0.3.3", api=api, path=path, directory=self.temp.name)
        self.assertEqual(entry["privacy_revision"], 3)
        self.assertEqual(entry["agreement_revision"], 3)
        reloaded = baselines.load_registry(path)
        view = baselines.resolved_entry(baselines.published_entry(reloaded, "0.3.3"))
        self.assertEqual(view["agreement_revision"], 3)

    def test_format3_add_omits_agreement_revision_for_privacy_only_source(self):
        # 0.6.0 形态（结构体无协议字段）：add 不得登记 agreement_revision，
        # 也不得把注释/字符串里的假字段当成协议能力。
        registry = self.without("0.3.3")
        path = self.write(registry)
        names = ["TokenScope_v0.3.3_windows-x64-setup.exe", "SHA256SUMS.txt",
                 "provenance.sigstore.json", "build-metadata.json"]
        api = FakeApi({"v0.3.3": release("v0.3.3", [asset(n, "5" * 64, tag="v0.3.3") for n in names],
                                        commit=SHA)}, {"v0.3.3": SHA})
        privacy_only = (
            "pub const PRIVACY_POLICY_REVISION: u8 = 2;\n"
            "pub struct Settings {\n"
            "    pub privacy_policy_accepted: Option<bool>,\n"
            "}\n"
            "// pub user_agreement_accepted: bool,\n"
            "const S: &str = \"pub user_agreement_revision: Option<u8>,\";\n"
        )

        def fake_download(url, sha256, directory, name):
            path_ = Path(directory) / name
            if name == "build-metadata.json":
                path_.write_text(json.dumps({"schema_version": 2,
                                             "persistent_format": {**FINGERPRINT, "settings_format": "3"}}),
                                 encoding="utf-8")
            else:
                path_.write_bytes(name.encode("utf-8"))
            return path_, "5" * 64

        def fake_git_show(args, **kwargs):
            if "ls-tree" in args:
                path = "crates/tokenscope-core/src/settings.rs"
                return subprocess.CompletedProcess(args, 0, stdout=path if args[-1] == path else "",
                                                   stderr="")
            return subprocess.CompletedProcess(args, 0, stdout=privacy_only, stderr="")

        with patch.object(baselines, "download", side_effect=fake_download), \
                patch.object(baselines, "digest", return_value="5" * 64), \
                patch.object(baselines.subprocess, "run", side_effect=fake_git_show):
            entry = baselines.add_entry("v0.3.3", api=api, path=path, directory=self.temp.name)
        self.assertEqual(entry["privacy_revision"], 2)
        self.assertNotIn("agreement_revision", entry)
        baselines.load_registry(path)


class WithdrawCase(RegistryCase):
    def test_withdraw_marks_the_entry_and_removes_it_from_selection(self):
        registry = self.without("0.3.2")
        path = self.write(registry)
        entry = baselines.withdraw_entry("0.3.1", "配置损坏", "2026-10-20", path=path)
        self.assertEqual(entry["status"], "withdrawn")
        self.assertEqual(entry["withdrawn"]["date"], "2026-10-20")
        stored = baselines.load_registry(path)
        self.assertEqual([e["version"] for e in baselines.select_origins(stored, "0.3.3")],
                         ["0.1.0", "0.3.0"])
        with self.assertRaises(ValueError):
            baselines.withdraw_entry("0.3.1", "", "2026-10-20", path=path)
        with self.assertRaises(ValueError):
            baselines.withdraw_entry("9.9.9", "配置损坏", "2026-10-20", path=path)


class RepositoryCase(unittest.TestCase):
    def test_repository_is_read_from_the_registry_and_tokens_are_optional(self):
        registry = baselines.load_registry()
        self.assertEqual(registry["repository"], "ywltby/tokenscope")
        with patch.dict(os.environ, {"GH_TOKEN": "", "GITHUB_TOKEN": ""}),                 patch.object(baselines, "local_gh_token", return_value=None):
            api = baselines.Api(registry["repository"])
        self.assertIsNone(api.token)
        with patch.dict(os.environ, {"GITHUB_TOKEN": "token"}),                 patch.object(baselines, "local_gh_token", side_effect=AssertionError("不应调用")):
            self.assertEqual(baselines.Api(registry["repository"]).token, "token")

    def test_missing_env_token_falls_back_to_logged_in_gh(self):
        with patch.dict(os.environ, {"GH_TOKEN": "", "GITHUB_TOKEN": ""}),                 patch.object(baselines, "local_gh_token", return_value="gh-token"):
            self.assertEqual(baselines.Api("ywltby/tokenscope").token, "gh-token")

    def test_gh_token_lookup_failures_return_none(self):
        failed = subprocess.CompletedProcess(["gh"], 1, stdout="", stderr="not logged in")
        with patch.object(baselines.subprocess, "run", return_value=failed):
            self.assertIsNone(baselines.local_gh_token())
        with patch.object(baselines.subprocess, "run", side_effect=FileNotFoundError("gh")):
            self.assertIsNone(baselines.local_gh_token())
        ok = subprocess.CompletedProcess(["gh"], 0, stdout="abc\n", stderr="")
        with patch.object(baselines.subprocess, "run", return_value=ok):
            self.assertEqual(baselines.local_gh_token(), "abc")


class NetworkRetryCase(unittest.TestCase):
    def test_transport_errors_retry_then_succeed(self):
        calls, sleeps = [], []

        def action():
            calls.append(1)
            if len(calls) < 3:
                raise URLError(ssl.SSLEOFError(8, "EOF occurred in violation of protocol"))
            return "ok"

        self.assertEqual(baselines.with_network_retry(action, sleep=sleeps.append), "ok")
        self.assertEqual((len(calls), sleeps), (3, [1, 2]))

    def test_transport_errors_fail_after_bounded_attempts(self):
        calls, sleeps = [], []

        def action():
            calls.append(1)
            raise ConnectionResetError("reset")

        with self.assertRaises(ConnectionResetError):
            baselines.with_network_retry(action, sleep=sleeps.append)
        self.assertEqual((len(calls), sleeps), (baselines.NETWORK_ATTEMPTS, [1, 2]))

    def test_http_status_errors_are_not_retried(self):
        calls, sleeps = [], []

        def action():
            calls.append(1)
            raise HTTPError("https://api.github.com/x", 403, "rate limit exceeded", None, None)

        with self.assertRaises(HTTPError):
            baselines.with_network_retry(action, sleep=sleeps.append)
        self.assertEqual((len(calls), sleeps), (1, []))

    def test_gateway_timeouts_retry_then_succeed(self):
        calls, sleeps = [], []

        def action():
            calls.append(1)
            if len(calls) < 3:
                raise HTTPError("https://api.github.com/x", 504, "Gateway Timeout", None, None)
            return "ok"

        self.assertEqual(baselines.with_network_retry(action, sleep=sleeps.append), "ok")
        self.assertEqual((len(calls), sleeps), (3, [1, 2]))

    def test_gateway_timeout_exhausts_attempts_and_raises(self):
        calls, sleeps = [], []

        def action():
            calls.append(1)
            raise HTTPError("https://api.github.com/x", 503, "Service Unavailable", None, None)

        with self.assertRaises(HTTPError):
            baselines.with_network_retry(action, sleep=sleeps.append)
        self.assertEqual((len(calls), sleeps), (baselines.NETWORK_ATTEMPTS, [1, 2]))


class PrivacyRevisionLexerCase(RegistryCase):
    """二十轮复核 P3：修订号提取的 Rust 词法回归——调用**真实**提取函数
    （不是直接测剥离器），覆盖生命周期、字符字面量与字符串内假常量三种
    形态；受控退回有缺陷的词法器时，本类必须变红。"""

    LEXER_CASES = {
        "lifetime_static": (
            "const NAME: &'static str = \"x\";\n"
            "pub const PRIVACY_POLICY_REVISION: u8 = 2;\n"
        ),
        "char_literal": (
            "const QUOTE: char = '\"';\n"
            "const NEWLINE: char = '\n';\n"
            "pub const PRIVACY_POLICY_REVISION: u8 = 2;\n"
        ),
        "fake_constant_in_string": (
            "const S: &str = \"const PRIVACY_POLICY_REVISION: u8 = 1;\";\n"
            "pub const PRIVACY_POLICY_REVISION: u8 = 2;\n"
        ),
        "fake_constant_in_block_comment": (
            "/* const PRIVACY_POLICY_REVISION: u8 = 1; */\n"
            "pub const PRIVACY_POLICY_REVISION: u8 = 2;\n"
        ),
    }

    def test_supports_user_agreement_ignores_comments_and_strings(self):
        self.assertTrue(baselines.supports_user_agreement(
            "pub user_agreement_accepted: bool,\npub user_agreement_revision: Option<u8>,\n"))
        self.assertFalse(baselines.supports_user_agreement(
            "pub privacy_policy_accepted: bool,\n"))
        self.assertFalse(baselines.supports_user_agreement(
            "/* pub user_agreement_accepted: bool, */\n"
            "const S: &str = \"user_agreement_accepted: bool\";\n"))

    # 真实 v0.6.1 settings.rs 的形态：协议字段在结构体内带缩进，doc 注释
    # 提到 [`PRIVACY_POLICY_REVISION`]；0.6.0 同结构没有协议字段。
    AGREEMENT_REAL_SHAPE = (
        "pub const PRIVACY_POLICY_REVISION: u8 = 3;\n\n"
        "pub struct Settings {\n"
        "    pub privacy_policy_accepted: Option<bool>,\n"
        "    /// 用户许可协议同意记录（与 [`PRIVACY_POLICY_REVISION`] 共用修订）。\n"
        "    pub user_agreement_accepted: bool,\n"
        "    /// 精确等于当前修订；None/不一致 = 重新询问。\n"
        "    pub user_agreement_revision: Option<u8>,\n"
        "}\n"
    )

    def test_supports_user_agreement_recognizes_indented_fields(self):
        # 2026-11-04 真实缺陷：行首锚定不认缩进，真实 v0.6.1 标签源码被
        # 误判为隐私-only，add 产出缺 agreement_revision 的条目。
        self.assertTrue(baselines.supports_user_agreement(self.AGREEMENT_REAL_SHAPE))
        self.assertTrue(baselines.supports_user_agreement(
            "    pub user_agreement_accepted: bool,\n"))
        self.assertTrue(baselines.supports_user_agreement(
            "\tpub user_agreement_revision: Option<u8>,\n"))
        # 0.6.0 形态：privacy-only，结构体没有协议字段。
        self.assertFalse(baselines.supports_user_agreement(
            "pub const PRIVACY_POLICY_REVISION: u8 = 2;\n"
            "pub struct Settings {\n"
            "    pub privacy_policy_accepted: Option<bool>,\n"
            "}\n"))

    def test_supports_user_agreement_ignores_indented_fakes(self):
        # 注释（含 doc 注释）与字符串里的假字段不得判为协议感知；
        # 块注释跨行带缩进的假声明同样忽略。
        self.assertFalse(baselines.supports_user_agreement(
            "    // pub user_agreement_accepted: bool,\n"
            "    /// [`user_agreement_revision`] 见文档\n"))
        self.assertFalse(baselines.supports_user_agreement(
            "const S: &str = \"pub user_agreement_accepted: bool,\";\n"))
        self.assertFalse(baselines.supports_user_agreement(
            "/* pub user_agreement_accepted: bool,\n"
            "   pub user_agreement_revision: Option<u8>, */\n"))

    def test_real_release_tags_agreement_capability(self):
        # 真实发布标签源码（本地全量克隆；浅克隆缺对象时优雅跳过）：
        # v0.6.1 = 隐私修订 3 + 协议感知；v0.6.0 = 隐私修订 2、隐私-only。
        for tag, revision, agreement in (("v0.6.1", 3, True), ("v0.6.0", 2, False)):
            with self.subTest(tag=tag):
                probe = subprocess.run(
                    ["git", "-C", str(baselines.ROOT), "rev-parse", tag + "^{commit}"],
                    capture_output=True, encoding="utf-8", check=False)
                commit = probe.stdout.strip()
                present = False
                if probe.returncode == 0 and commit:
                    present = subprocess.run(
                        ["git", "-C", str(baselines.ROOT), "cat-file", "-e", commit + "^{commit}"],
                        capture_output=True, check=False,
                    ).returncode == 0
                if not present:
                    self.skipTest(f"当前克隆不含 {tag}（浅克隆）；本地已验证")
                self.assertEqual(baselines.read_tag_privacy_revision(commit), revision)
                self.assertEqual(baselines.read_tag_agreement_required(commit), agreement)

    def make_repo(self, source_text):
        root = Path(self.temp.name) / "lexer-repo"
        settings = root / "crates/tokenscope-core/src/settings.rs"
        settings.parent.mkdir(parents=True, exist_ok=True)
        settings.write_text(source_text, encoding="utf-8", newline="\n")
        for args in (
            ["git", "init", "-q"],
            ["git", "add", "-A"],
            ["git", "-c", "user.name=t", "-c", "user.email=t@example.invalid",
             "commit", "-q", "-m", "lexer fixture"],
        ):
            subprocess.run(args, cwd=str(root), check=True, capture_output=True)
        commit = subprocess.run(["git", "rev-parse", "HEAD"], cwd=str(root),
                                check=True, capture_output=True, encoding="utf-8").stdout.strip()
        return root, commit

    def test_read_tag_privacy_revision_reads_real_constant(self):
        for name, text in self.LEXER_CASES.items():
            with self.subTest(case=name):
                root, commit = self.make_repo(text)
                self.assertEqual(
                    baselines.read_tag_privacy_revision(commit, root=root), 2,
                    f"{name}：真实提取函数必须读到 2（生命周期/字符字面量不得吞掉常量）")

    def test_ref_consent_source_matches_that_ref_architecture(self):
        rust = "pub const PRIVACY_POLICY_REVISION: u8 = 6;\n"
        root, old = self.make_repo(rust)
        go = root / "internal/core/settings/settings.go"
        go.parent.mkdir(parents=True)
        (root / "mygo.json").write_text('{"version":"0.11.0"}', encoding="utf-8")
        go_text = (
            "package settings\n"
            "const lexicalDecoy = `\nconst PrivacyPolicyRevision = 99\n`\n"
            "// const PrivacyPolicyRevision = 42\n"
            "/* const PrivacyPolicyRevision = 5 */\n"
            "const (\n    SettingsFormatRevision = 4\n    PrivacyPolicyRevision uint8 = 7\n)\n"
            "type Settings struct {\n   UserAgreementAccepted bool\n"
            "   UserAgreementRevision *uint8\n}\n"
        )
        go.write_text(go_text, encoding="utf-8")

        def commit(message):
            subprocess.run(["git", "add", "-A"], cwd=root, check=True, capture_output=True)
            subprocess.run(["git", "-c", "user.name=t", "-c", "user.email=t@example.invalid",
                            "commit", "-qm", message], cwd=root, check=True, capture_output=True)
            return subprocess.check_output(["git", "rev-parse", "HEAD"], cwd=root,
                                           encoding="utf-8").strip()

        go_ref = commit("Go layout")
        self.assertEqual(baselines.read_tag_privacy_revision(old, root=root), 6)
        self.assertEqual(baselines.read_tag_privacy_revision(go_ref, root=root), 7)
        self.assertTrue(baselines.read_tag_agreement_required(go_ref, root=root))
        go.write_text("package settings\n/* const PrivacyPolicyRevision = 7 */\n", encoding="utf-8")
        broken = commit("Go revision is missing")
        self.assertIsNone(baselines.read_tag_privacy_revision(broken, root=root))
        self.assertFalse(baselines.read_tag_agreement_required(broken, root=root))

    def test_registered_baselines_keep_reading_current_revision(self):
        # 标签读取与对照值必须来自同一个 Git 快照。提交钩子中工作区
        # 可能已提高修订号，尚未提交的修订不能改变历史基线。
        source = subprocess.run(
            ["git", "-C", str(baselines.ROOT), "show",
             "HEAD:internal/core/settings/settings.go"],
            capture_output=True, encoding="utf-8", check=True,
        ).stdout
        expected = baselines.extract_go_privacy_revision(source)
        self.assertIsNotNone(expected)
        self.assertEqual(
            baselines.read_tag_privacy_revision("HEAD"),
            expected,
        )
        # 已登记基线 0.6.0（44c026d）：CI 的浅克隆可能不含该提交——
        # 仅在对象存在时断言，缺失时按可用历史优雅跳过（本地已验证为 2）。
        commit = "44c026da7acc01cb9c05bef62d52a270a6b80284"
        present = subprocess.run(
            ["git", "-C", str(baselines.ROOT), "cat-file", "-e", commit + "^{commit}"],
            capture_output=True, check=False,
        ).returncode == 0
        if present:
            self.assertEqual(baselines.read_tag_privacy_revision(commit), 2)
        else:
            self.skipTest(f"当前克隆不含 {commit[:7]}（浅克隆）；本地已验证读取为 2")


if __name__ == "__main__":
    unittest.main()
