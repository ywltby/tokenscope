// @vitest-environment node
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { onTestFinished, expect, it } from "vitest";

const driver = fs.readFileSync(new URL("../native-acceptance.mjs", import.meta.url), "utf8");

it("原生驱动只在证据落盘后回收本轮自动分配的根", () => {
  const reserve = driver.indexOf("claimNativeTempRoot(root, launchPreflight.paths.root)");
  const startup = driver.indexOf("const manifest = await inst.prepareRoot()");
  const finish = driver.indexOf("finishNativeTempRoot(");
  const evidence = driver.indexOf("persistEvidence();");
  expect(reserve).toBeGreaterThan(0);
  expect(reserve).toBeLessThan(startup);
  expect(finish).toBeGreaterThan(evidence);
  expect(evidence).toBeGreaterThan(startup);
  expect(driver).toMatch(/!ROOT && !attachExisting && SCENARIO !== "expire-start"/);
  expect(
    driver.includes(
      '["-B", path.join(REPO, "scripts", "recycle_native_temp_root.py"), owned, identity]',
    ),
  ).toBe(true);
});

function sandbox() {
  const parent = fs.mkdtempSync(
    path.join(fs.realpathSync.native(os.tmpdir()), "tokenscope-native-cleanup-contract-"),
  );
  onTestFinished(() => {
    for (const name of ["owned", "old-owned", "outside"]) {
      const dir = path.join(parent, name);
      if (!fs.existsSync(dir)) continue;
      for (const file of ["marker", "alias"]) {
        const leaf = path.join(dir, file);
        if (fs.existsSync(leaf)) fs.unlinkSync(leaf);
      }
      fs.rmdirSync(dir);
    }
    fs.rmdirSync(parent);
  });
  return path.join(parent, "owned");
}

it("仅在验收全绿且进程已结束时才放行自有根", async () => {
  const { claimNativeTempRoot, finishNativeTempRoot } = await import("./native-temp-root.mjs");
  const root = sandbox();
  const owned = claimNativeTempRoot(root, root);
  const recycle = (dir, identity) => {
    expect(dir).toBe(root);
    expect(identity).toBe(owned.identity);
    expect(typeof identity).toBe("string");
    fs.rmdirSync(dir);
  };
  for (const [owner, passed, stopped, reason] of [
    [null, true, true, "not-owned"],
    [owned, false, true, "acceptance-not-passed"],
    [owned, true, false, "exit-not-confirmed"],
  ]) {
    expect(finishNativeTempRoot(owner, { passed, stopped }, recycle)).toEqual({
      status: "retained",
      reason,
    });
    expect(fs.existsSync(root)).toBe(true);
  }
  expect(finishNativeTempRoot(owned, { passed: true, stopped: true }, recycle).status).toBe(
    "recycled",
  );
  expect(fs.existsSync(root)).toBe(false);
});

it("根路径与预检不一致时不创建目录", async () => {
  const { claimNativeTempRoot } = await import("./native-temp-root.mjs");
  const root = sandbox();
  const preflightRoot = path.join(path.dirname(root), "outside");
  expect(() => claimNativeTempRoot(root, preflightRoot)).toThrow("与预检路径不一致");
  expect(fs.existsSync(root)).toBe(false);
  expect(fs.existsSync(preflightRoot)).toBe(false);
});

it("已存在或被替换的根不回收，回收失败不能判绿", async () => {
  const { claimNativeTempRoot, finishNativeTempRoot } = await import("./native-temp-root.mjs");
  const root = sandbox();
  const owned = claimNativeTempRoot(root, root);
  expect(() => claimNativeTempRoot(root, root)).toThrow();
  const passed = { passed: true, stopped: true };
  expect(() =>
    finishNativeTempRoot(owned, passed, () => {
      throw new Error("回收拒绝");
    }),
  ).toThrow("回收拒绝");
  expect(() => finishNativeTempRoot(owned, passed, () => {})).toThrow("仍存在");
  fs.renameSync(root, path.join(path.dirname(root), "old-owned"));
  fs.mkdirSync(root);
  expect(() =>
    finishNativeTempRoot(owned, passed, () => {
      throw new Error("操作不应发生");
    }),
  ).toThrow(/身份/);
});
