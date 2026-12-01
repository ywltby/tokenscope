// @vitest-environment node
// 同意终态断言契约：直接执行 native-acceptance.mjs 里的
// strictConsentState（单一事实源），用真实反例揭示正则误放行。
import assert from "node:assert/strict";
import fs from "node:fs";
import { test } from "vitest";
import { parse as parseToml } from "smol-toml";
import { parseTOML } from "toml-eslint-parser";
import { privacySnapshot } from "../fixtures/ui-contracts.mjs";

const source = fs.readFileSync(new URL("../native-acceptance.mjs", import.meta.url), "utf8");

function loadConsentFunction(name) {
  const start = source.indexOf("function " + name + "(");
  if (start < 0) return null;
  let depth = 0;
  let end = -1;
  for (let i = source.indexOf("{", start); i < source.length; i += 1) {
    const ch = source[i];
    if (ch === "{") depth += 1;
    else if (ch === "}") {
      depth -= 1;
      if (depth === 0) {
        end = i + 1;
        break;
      }
    }
  }
  assert.ok(end > start, "strictConsentState 边界未找到");
  return new Function("parseToml", "parseTOML", `return ${source.slice(start, end)};`)(
    parseToml,
    parseTOML,
  );
}

const strictConsentState = loadConsentFunction("strictConsentState");
assert.ok(strictConsentState, "strictConsentState 未找到");
const settingsSource = fs.readFileSync(
  new URL("../../../crates/tokenscope-core/src/settings.rs", import.meta.url),
  "utf8",
);
const revision = /^\s*pub const PRIVACY_POLICY_REVISION: u8 = (\d+);$/m.exec(settingsSource);
assert.ok(revision, "settings.rs 未声明隐私修订");
const REV = Number(revision[1]);

test("旧修订 1/2/3/4/5 同意不能通过当前共同同意门禁", () => {
  for (const oldRevision of [1, 2, 3, 4, 5]) {
    const previous =
      "privacy_policy_accepted = true\n" +
      ("privacy_policy_revision = " + oldRevision + "\n") +
      (oldRevision >= 3
        ? "user_agreement_accepted = true\nuser_agreement_revision = " + oldRevision + "\n"
        : "");
    assert.equal(state(previous).ok, false, "旧修订 " + oldRevision + " 不得放行");
  }
  assert.equal(REV, 6);
});

test("修订 3/4/5 旧原生夹具保留两份同意记录，但不预先升修订号", () => {
  const older = loadConsentFunction("staleConsentFixtureText");
  assert.equal(typeof older, "function", "缺少旧修订夹具装配入口");
  const current =
    "privacy_policy_accepted = true\n" +
    ("privacy_policy_revision = " + REV + "\n") +
    "user_agreement_accepted = true\n" +
    ("user_agreement_revision = " + REV + "\n") +
    "price_auto_sync = false\n";
  for (const oldRevision of [2, 3, 4, 5]) {
    const text = older(current, oldRevision);
    const parsed = parseToml(text);
    assert.equal(parsed.privacy_policy_revision, oldRevision);
    assert.equal(parsed.privacy_policy_accepted, true);
    assert.equal(parsed.price_auto_sync, false);
    assert.equal(parsed.user_agreement_accepted, oldRevision >= 3 ? true : undefined);
    assert.equal(parsed.user_agreement_revision, oldRevision >= 3 ? oldRevision : undefined);
    assert.equal(state(text).ok, false);
  }
});

test("浏览器未同意夹具呈现修订 6 的来源设置及既有读取边界", () => {
  const snapshot = privacySnapshot("needs_consent");
  assert.equal(snapshot.phase, "needs_consent");
  assert.match(snapshot.policy.markdown, /共同同意修订号：6/);
  assert.match(snapshot.policy.markdown, /重置为默认/);
  assert.match(snapshot.policy.markdown, /Antigravity CLI/);
  assert.match(snapshot.policy.markdown, /USER_SETTINGS_CHANGE/);
  assert.match(snapshot.policy.markdown, /conversation_id.*workspace_uris/);
  assert.match(snapshot.policy.markdown, /conversations\/<id>\.db/);
  assert.match(snapshot.policy.markdown, /steps\.metadata.*gen_metadata\.data/);
  assert.match(snapshot.policy.markdown, /BLOB/);
});

test("修订 5 旧原生场景先拒绝所有业务入口并运行当前修订重签流程", () => {
  assert.match(source, /source_paths_reset_default:\s*\{\s*agent:\s*"claude"\s*\}/);
  assert.match(
    source,
    /async "privacy-revision5-consent"\(context\)\s*\{[\s\S]*?priorRevision:\s*5/,
  );
  assert.match(source, /"privacy-revision5-consent":\s*5/);
  assert.match(source, /revision5_denied_all_protected_commands/);
});

function state(text) {
  return strictConsentState(text, REV);
}

test("当前版本四项精确匹配通过", () => {
  const text =
    "privacy_policy_accepted = true\n" +
    `privacy_policy_revision = ${REV}\n` +
    "user_agreement_accepted = true\n" +
    `user_agreement_revision = ${REV}\n`;
  assert.equal(state(text).ok, true, state(text).detail);
});

test("注释中的期望字段不能掩盖实际 false/30", () => {
  const text =
    "# privacy_policy_accepted = true\n" +
    "privacy_policy_accepted = false\n" +
    "# privacy_policy_revision = 3\n" +
    "privacy_policy_revision = 30\n" +
    "# user_agreement_accepted = true\n" +
    "user_agreement_accepted = false\n" +
    "# user_agreement_revision = 3\n" +
    "user_agreement_revision = 30\n";
  assert.equal(state(text).ok, false, state(text).detail);
});

test("子表与点号键不算顶层同意记录", () => {
  const subtable =
    "[notes]\n" +
    "privacy_policy_accepted = true\n" +
    `privacy_policy_revision = ${REV}\n` +
    "user_agreement_accepted = true\n" +
    `user_agreement_revision = ${REV}\n`;
  assert.equal(state(subtable).ok, false, state(subtable).detail);
  const dotted =
    `consent.privacy_policy_accepted = true\n` +
    `consent.privacy_policy_revision = ${REV}\n` +
    `consent.user_agreement_accepted = true\n` +
    `consent.user_agreement_revision = ${REV}\n`;
  assert.equal(state(dotted).ok, false, state(dotted).detail);
});

test("30 前缀、浮点与缺协议字段都被拒绝", () => {
  const prefix =
    "privacy_policy_accepted = true\n" +
    "privacy_policy_revision = 30\n" +
    "user_agreement_accepted = true\n" +
    "user_agreement_revision = 30\n";
  assert.equal(state(prefix).ok, false, state(prefix).detail);
  const float =
    "privacy_policy_accepted = true\n" +
    "privacy_policy_revision = 3.0\n" +
    "user_agreement_accepted = true\n" +
    "user_agreement_revision = 3.0\n";
  assert.equal(state(float).ok, false, state(float).detail);
  const missingAgreement =
    "privacy_policy_accepted = true\n" + `privacy_policy_revision = ${REV}\n`;
  assert.equal(state(missingAgreement).ok, false, state(missingAgreement).detail);
});

test("两份记录修订不一致被拒绝", () => {
  const text =
    "privacy_policy_accepted = true\n" +
    `privacy_policy_revision = ${REV}\n` +
    "user_agreement_accepted = true\n" +
    `user_agreement_revision = ${REV + 1}\n`;
  assert.equal(state(text).ok, false, state(text).detail);
});

test("非法 UTF-8 字节被拒绝", () => {
  const bytes = Buffer.from(
    "privacy_policy_accepted = true\n" +
      `privacy_policy_revision = ${REV}\n` +
      "user_agreement_accepted = true\n" +
      `user_agreement_revision = ${REV}\n`,
    "utf8",
  );
  // 在协议键值后注入孤立的 0xFF（String::from_utf8 会 InvalidData）。
  const broken = Buffer.concat([bytes, Buffer.from([0xff])]);
  assert.equal(state(broken).ok, false);
});
