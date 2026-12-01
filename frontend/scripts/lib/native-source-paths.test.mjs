// @vitest-environment node
import assert from "node:assert/strict";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { parse } from "smol-toml";
import { test } from "vitest";
import * as sourcePaths from "../contracts/native-source-paths.mjs";

test("原生数据源重置预置一个应用的自定义路径与可保留的历史请求", () => {
  const root = fs.mkdtempSync(path.join(os.tmpdir(), "ts-source-native-"));
  try {
    const app = path.join(root, "tokenscope");
    const settings = path.join(app, "settings.toml");
    fs.mkdirSync(app);
    fs.writeFileSync(
      settings,
      'price_auto_sync = false\n[sources.claude]\ndir = "old-claude"\nenabled = true\n[sources.codex]\ndir = "old-codex"\nenabled = true\n',
      "utf8",
    );
    assert.equal(typeof sourcePaths.prepareSourcePathsScenario, "function", "缺少原生重置夹具入口");
    sourcePaths.prepareSourcePathsScenario(root);
    const parsed = parse(fs.readFileSync(settings, "utf8"));
    assert.equal(parsed.price_auto_sync, false);
    assert.deepEqual({ ...parsed.sources.codex }, { enabled: true });
    assert.equal(parsed.sources.claude.enabled, true);
    assert.equal(parsed.sources.claude.auto_discover, true);
    const manual = parsed.sources.claude.additional_paths[0];
    assert.equal(manual.enabled, true);
    assert.equal(manual.path, path.join(root, "sources-extra", "claude-manual"));
    const record = JSON.parse(
      fs.readFileSync(path.join(manual.path, "ui-source-paths", "synthetic.jsonl"), "utf8"),
    );
    assert.equal(record.type, "assistant");
    assert.ok(record.message?.id && record.message?.usage?.input_tokens > 0);
  } finally {
    fs.rmSync(root, { recursive: true, force: true });
  }
});
