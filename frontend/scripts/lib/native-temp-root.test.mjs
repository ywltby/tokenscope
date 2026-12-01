// @vitest-environment node
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { onTestFinished, expect, it, vi } from "vitest";
import { spawnSyncBounded } from "./native-scenario.mjs";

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
  expect(driver).toContain("recycleNativeTempRoot(recyclerScript, owned, identity)");
  expect(driver).toContain("ev.temp_root_cleanup = nativeTempRootCleanupFailure(error)");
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

it("已认领的根回收成功后保留同名新目录并报告 recycled", async () => {
  const { claimNativeTempRoot, finishNativeTempRoot } = await import("./native-temp-root.mjs");
  const root = sandbox();
  const owned = claimNativeTempRoot(root, root);
  const replacement = path.join(path.dirname(root), "outside");
  fs.mkdirSync(replacement);
  fs.writeFileSync(path.join(replacement, "marker"), "replacement", "utf8");
  const incoming = fs.lstatSync(replacement, { bigint: true });

  expect(
    finishNativeTempRoot(owned, { passed: true, stopped: true }, (dir, identity) => {
      expect(dir).toBe(root);
      expect(identity).toBe(owned.identity);
      fs.rmdirSync(dir);
      fs.renameSync(replacement, dir);
    }),
  ).toEqual({ status: "recycled" });
  const retained = fs.lstatSync(root, { bigint: true });
  expect(retained.ino).toBe(incoming.ino);
  expect(retained.birthtimeNs).toBe(incoming.birthtimeNs);
  expect(fs.readFileSync(path.join(root, "marker"), "utf8")).toBe("replacement");
});

it("回收后的身份读取遇到非 ENOENT 错误时不判绿", async () => {
  const { claimNativeTempRoot, finishNativeTempRoot } = await import("./native-temp-root.mjs");
  const root = sandbox();
  const owned = claimNativeTempRoot(root, root);
  const error = Object.assign(new Error("无法读取目录身份"), { code: "EACCES" });
  const lstat = vi.spyOn(fs, "lstatSync");
  try {
    expect(() =>
      finishNativeTempRoot(owned, { passed: true, stopped: true }, () => {
        lstat.mockImplementationOnce(() => {
          throw error;
        });
      }),
    ).toThrow(error);
  } finally {
    lstat.mockRestore();
  }
});

it("子进程改名后无输出地超时，失败证据仍给出实际暂存路径", async () => {
  const { claimNativeTempRoot, nativeTempRootCleanupFailure, recycleNativeTempRoot } =
    await import("./native-temp-root.mjs");
  const root = sandbox();
  const owned = claimNativeTempRoot(root, root);
  let stagingPath;
  let failure;
  const child = `
    const fs = require("node:fs"), path = require("node:path");
    const [root, leaf] = process.argv.slice(1);
    fs.renameSync(root, path.join(path.dirname(root), leaf));
    setTimeout(() => {}, 20000);
  `;
  try {
    try {
      recycleNativeTempRoot("recycler.py", root, owned.identity, (command, args, options) => {
        expect(command).toBe("python");
        expect(args.slice(0, 4)).toEqual(["-B", "recycler.py", root, owned.identity]);
        expect(args[4]).toMatch(/^ts-r-[a-f0-9]{20}$/);
        stagingPath = path.join(path.dirname(root), args[4]);
        return spawnSyncBounded(process.execPath, ["-e", child, args[2], args[4]], {
          ...options,
          timeoutMs: 1500,
        });
      });
    } catch (error) {
      failure = nativeTempRootCleanupFailure(error);
    }
    expect(failure).toMatchObject({
      status: "failed",
      detail: expect.stringMatching(/ETIMEDOUT/),
      staging_path: stagingPath,
    });
    expect(fs.existsSync(root)).toBe(false);
    const staged = fs.lstatSync(stagingPath, { bigint: true });
    expect(`${staged.dev}:${staged.ino}:${staged.birthtimeNs}`).toBe(owned.identity);
    expect(nativeTempRootCleanupFailure(new Error("尚未启动回收"))).not.toHaveProperty(
      "staging_path",
    );
  } finally {
    if (stagingPath && fs.existsSync(stagingPath)) fs.rmdirSync(stagingPath);
  }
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
