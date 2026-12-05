"""纯 Go 构建输入、工作流过滤与清单 schema 契约。"""

import json
import unittest
from pathlib import Path
from unittest.mock import patch

import build_inputs as manifest
from workflow_test_temp import workflow_directory

from build_inputs import (
    ManifestError,
    collect_records,
    load_manifest,
    merge_records,
    workflow_coverage,
)
class GoInputManifestCase(unittest.TestCase):
    def test_current_module_exposes_no_cargo_input_probe(self):
        for name in ("parse_dep_info", "parse_build_script_output", "PACKAGE_ROOTS"):
            with self.subTest(name=name):
                self.assertFalse(hasattr(manifest, name))

    def test_stream_values_are_not_assumed_to_be_one_json_document(self):
        self.assertEqual(list(manifest.go_list_objects('{"ImportPath":"x"}\n {"ImportPath":"y"}\n')),
                         [{"ImportPath": "x"}, {"ImportPath": "y"}])
        with self.assertRaises(manifest.ManifestError):
            list(manifest.go_list_objects('{}\n{"truncated":'))

    def test_actual_go_inputs_include_legal_docs_icon_and_sqlc(self):
        records = manifest.collect_go_records(manifest.ROOT)
        by_path = {row["path"]: {c["mode"] for c in row["consumers"]} for row in records}
        for path in ("docs/privacy.md", "docs/terms.md", "assets/app-icon.png", "mygo.json",
                     "locales/en.json", "locales/zh-Hans.json", "sqlc.yaml",
                     "internal/core/history/sql/schema.sql", "internal/core/history/sql/queries.sql"):
            with self.subTest(path=path):
                self.assertIn("default", by_path.get(path, set()))
        self.assertNotIn("internal/app/privacy/docs/privacy.md", by_path)
        self.assertNotIn("internal/app/privacy/docs/terms.md", by_path)
        self.assertFalse(any(p.startswith(("src-tauri/", "frontend/")) for p in by_path))

    def test_packager_automatically_consumes_the_resource_tree_as_a_product_input(self):
        records = manifest.collect_go_records(manifest.ROOT)
        self.assertIn({"path": "resources", "kind": "directory",
                       "consumers": [{"package": manifest.GO_PACKAGE, "mode": "default"}]}, records)

    def test_missing_go_probe_input_does_not_fall_back_to_a_saved_manifest(self):
        with (patch.object(manifest, "_sqlc_inputs", return_value=[]),
              patch.object(manifest, "_go_list", return_value=[]),
              self.assertRaisesRegex(ManifestError, "Go 普通或 acceptance 输入探测为空")):
            manifest.collect_go_records(manifest.ROOT)


class MergeCase(unittest.TestCase):
    def record(self, path, kind, package, mode):
        return {"path": path, "kind": kind,
                "consumers": [{"package": package, "mode": mode}]}

    def test_same_path_and_kind_merge_consumers_sorted_and_deduplicated(self):
        merged = merge_records([
            self.record("docs/privacy.md", "file", "tokenscope-go", "acceptance"),
            self.record("docs/privacy.md", "file", "tokenscope-go", "default"),
            self.record("docs/privacy.md", "file", "tokenscope-go", "default"),
        ])
        self.assertEqual(merged, [{
            "path": "docs/privacy.md", "kind": "file",
            "consumers": [
                {"package": "tokenscope-go", "mode": "acceptance"},
                {"package": "tokenscope-go", "mode": "default"},
            ],
        }])

    def test_same_path_with_different_kind_stays_separate(self):
        merged = merge_records([self.record("x", "file", "tokenscope-go", "default"),
                                self.record("x", "directory", "tokenscope-go", "default")])
        self.assertEqual([r["kind"] for r in merged], ["directory", "file"])

    def test_unknown_mode_is_rejected(self):
        with self.assertRaises(ManifestError):
            merge_records([self.record("a", "file", "tokenscope-go", "release")])


class ManifestCase(unittest.TestCase):
    def test_load_rejects_broken_schema_and_unknown_fields(self):
        with workflow_directory() as parent:
            path = Path(parent) / "build-inputs.json"
            for value in ({"schema_version": 2, "generated": [], "manual": []},
                          {"schema_version": 1, "generated": []},
                          {"schema_version": 1, "generated": [
                              {"path": "a", "kind": "symlink",
                               "consumers": [{"package": "tokenscope-go", "mode": "default"}]}],
                           "manual": []}):
                with self.subTest(value=value):
                    path.write_text(json.dumps(value), encoding="utf-8")
                    with self.assertRaises(ManifestError):
                        load_manifest(path)

    def test_load_returns_sorted_records(self):
        with workflow_directory() as parent:
            path = Path(parent) / "build-inputs.json"
            path.write_text(json.dumps({
                "schema_version": 1,
                "generated": [{"path": "b", "kind": "file", "consumers": [
                    {"package": "tokenscope-go", "mode": "default"}]},
                    {"path": "a", "kind": "file", "consumers": [
                        {"package": "tokenscope-go", "mode": "default"}]}],
                "manual": [],
            }), encoding="utf-8")
            loaded = load_manifest(path)
            self.assertEqual([r["path"] for r in loaded["generated"]], ["a", "b"])


class WorkflowCoverageCase(unittest.TestCase):
    """CI/安装/Native UI 的 paths 过滤必须覆盖清单里的全部路径。"""

    def write(self, parent, name, text):
        path = Path(parent) / name
        path.write_text(text, encoding="utf-8")
        return path

    def test_paths_filter_must_cover_every_manifest_path(self):
        with workflow_directory() as parent:
            workflow = self.write(parent, "install-test.yml", """
on:
  pull_request:
    branches: [main]
    paths:
      - 'internal/**'
      - 'resources/**'

permissions:
  contents: read
""")
            missing = workflow_coverage(
                ["internal/core/catalog/model_display_catalog.json", "docs/privacy.md"], [workflow])
            self.assertEqual(missing, {str(workflow): ["docs/privacy.md"]})

    def test_workflow_without_paths_is_conservatively_covered(self):
        with workflow_directory() as parent:
            workflow = self.write(parent, "ci.yml",
                                  "on:\n  push:\n    branches: [main]\n")
            self.assertEqual(workflow_coverage(["docs/privacy.md"], [workflow]), {})

    def test_negated_pattern_after_wildcard_removes_coverage(self):
        with workflow_directory() as parent:
            workflow = self.write(parent, "w.yml", """
on:
  pull_request:
    paths:
      - '**'
      - '!docs/**'
""")
            missing = workflow_coverage(["docs/privacy.md", "mygo.json"],
                                        [workflow])
            self.assertEqual(list(missing.values()), [["docs/privacy.md"]])

    def test_directory_pattern_covers_descendants(self):
        with workflow_directory() as parent:
            workflow = self.write(parent, "w.yml", """
on:
  pull_request:
    paths:
      - 'resources/icons/**'
""")
            self.assertEqual(
                workflow_coverage(["resources/icons"], [workflow]),
                {str(workflow): ["resources/icons"]})


class CollectCase(unittest.TestCase):
    """记录收集的合并语义：同一文件被两模式消费时两条记录都保留。"""

    def test_two_go_build_modes_are_not_collapsed(self):
        records = collect_records({
            ("tokenscope-go", "default"): ["internal/core/catalog/model_display_catalog.json"],
            ("tokenscope-go", "acceptance"): ["internal/core/catalog/model_display_catalog.json"],
        })
        self.assertEqual(records, [{
            "path": "internal/core/catalog/model_display_catalog.json", "kind": "file",
            "consumers": [
                {"package": "tokenscope-go", "mode": "acceptance"},
                {"package": "tokenscope-go", "mode": "default"},
            ],
        }])

    def test_directory_records_are_marked_as_directories(self):
        records = collect_records({("tokenscope-go", "default"): ["resources/icons/"]})
        self.assertEqual(records[0]["kind"], "directory")
        self.assertEqual(records[0]["path"], "resources/icons")


if __name__ == "__main__":
    unittest.main()
