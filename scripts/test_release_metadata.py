import tempfile
import unittest

from release_metadata import metadata, read_versions
from pathlib import Path

SHA = "a" * 40


class ReleaseMetadataTests(unittest.TestCase):
    def make(self, ref, version="0.1.0", sha=SHA):
        return metadata(ref, sha, {"app": version, "frontend": version})

    def test_main_uses_application_version_and_stays_prerelease(self):
        result = self.make("refs/heads/main")
        self.assertEqual(result["tag"], "v0.1.0")
        self.assertEqual(result["prerelease"], "true")
        self.assertEqual(result["latest"], "false")
        self.assertEqual(result["tag"], self.make("refs/heads/main", sha="b" * 40)["tag"])
        self.assertEqual(self.make("refs/heads/main", version="0.2.0")["tag"], "v0.2.0")

    def test_stable_tag_is_latest(self):
        result = self.make("refs/tags/v0.1.0")
        self.assertEqual(result["prerelease"], "false")
        self.assertEqual(result["latest"], "true")

    def test_prerelease_version_tags_stay_prereleases(self):
        for version in ("0.1.0-rc.1", "1.0.0-0", "1.0.0-alpha.2+build.5"):
            with self.subTest(version=version):
                result = self.make("refs/tags/v" + version, version)
                self.assertEqual(result["prerelease"], "true")
                self.assertEqual(result["latest"], "false")

    def test_rejects_non_release_refs(self):
        for ref in ("refs/heads/feature", "refs/tags/pre-" + SHA, "refs/pull/1/merge"):
            with self.subTest(ref=ref), self.assertRaises(ValueError):
                self.make(ref)

    def test_rejects_invalid_semver_and_mismatches(self):
        for version in ("01.0.0", "1.0", "1.0.0-01", "1.0.0-", "1.0.0+", "1.0.0\n"):
            with self.subTest(version=version), self.assertRaises(ValueError):
                self.make("refs/tags/v" + version, version)
        with self.assertRaises(ValueError):
            self.make("refs/tags/v0.2.0")
        with self.assertRaises(ValueError):
            metadata("refs/heads/main", SHA, {"app": "0.1.0", "frontend": "0.2.0"})

    def test_rejects_partial_sha(self):
        with self.assertRaises(ValueError):
            self.make("refs/heads/main", sha="abc123")

    def test_repository_reads_only_mygo_version(self):
        versions = read_versions(Path(__file__).resolve().parent.parent)
        self.assertEqual(set(versions), {"mygo.json"})

    def test_current_version_never_uses_residual_rust_or_web_manifests(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            (root / "mygo.json").write_text('{"name":"tokenscope","version":"0.11.0"}',
                                           encoding="utf-8")
            stale = root / "crates/tokenscope-core/Cargo.toml"
            stale.parent.mkdir(parents=True)
            stale.write_text('[package]\nversion = "0.9.9"\n', encoding="utf-8")
            self.assertEqual(read_versions(root), {"mygo.json": "0.11.0"})
            for broken in ("[]", "{}", '{"version":7}', '{"version":"0.11"}', "{"):
                with self.subTest(broken=broken):
                    (root / "mygo.json").write_text(broken, encoding="utf-8")
                    with self.assertRaisesRegex(ValueError, "mygo.json"):
                        read_versions(root)


if __name__ == "__main__":
    unittest.main()
