// @vitest-environment node
import fs from "node:fs";
import path from "node:path";
import { expect, it } from "vitest";
import { freshNativeRoot } from "./native-root-name.mjs";

const driver = fs.readFileSync(new URL("../native-acceptance.mjs", import.meta.url), "utf8");
const prepare = fs.readFileSync(
  new URL("../../../scripts/prepare-native-acceptance.ps1", import.meta.url),
  "utf8",
);
const maxPath = 240;
const fixturePath = path.win32.join(
  prepare.match(/Join-Path \$rootFull '([^']+workbuddy-ai)'/)[1],
  "projects",
  prepare.match(/\$projectSlug = '([^']+)'/)[1],
  prepare.match(/session = '(wa[a-f0-9-]+)'/)[1],
  prepare.match(/\$wbSubLog = .* '([^']+)'/)[1],
);

const tempDirs = ["admin", "runneradmin"].map(
  (account) => `C:\\Users\\${account}\\AppData\\Local\\Temp`,
);

it.each(tempDirs)("%s 中最深的 WorkBuddy AI 夹具路径可回收", (temp) => {
  const leaf = path.basename(freshNativeRoot("privacy-revision4-consent", temp));
  expect(leaf).toMatch(/^tokenscope-native-[a-f0-9]{8}$/);
  const fullPath = path.win32.join(temp, leaf, fixturePath);
  expect(fullPath.length, fullPath).toBeLessThanOrEqual(maxPath);
});

it("驱动用同一命名器，保留 combo 的专用长路径及实际换行断言", () => {
  expect(driver).toMatch(/ROOT \|\| state\?\.root \|\| freshNativeRoot\(SCENARIO,/);
  const leaf = path.basename(freshNativeRoot("combo", tempDirs[0]));
  expect(leaf).toMatch(/^tokenscope-native-acceptance-workspace-monorepo-combo-[a-f0-9]{8}$/);
  expect(driver).toContain("long_source_path_wraps_without_horizontal_overflow");
  expect(driver).toContain("ev.settingsOverflow.lines >= 2");
});
