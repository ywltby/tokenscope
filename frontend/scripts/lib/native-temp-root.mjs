// 只有本次运行排他创建且身份未变化的临时根才允许移交回收。
import fs from "node:fs";
import path from "node:path";
import { randomBytes } from "node:crypto";
import { spawnSyncBounded } from "./native-scenario.mjs";

function entryIdentity(status) {
  return `${status.dev}:${status.ino}:${status.birthtimeNs}`;
}

function rootIdentity(root) {
  const status = fs.lstatSync(root, { bigint: true });
  if (!status.isDirectory() || status.isSymbolicLink() || fs.realpathSync.native(root) !== root) {
    throw new Error(`验收临时根身份无法确认：${root}`);
  }
  return entryIdentity(status);
}

export function recycleNativeTempRoot(script, root, identity, run = spawnSyncBounded) {
  // 父进程先确定暂存名，即使子进程超时前没输出，仍能记录该路径。
  const stagingName = `ts-r-${randomBytes(10).toString("hex")}`;
  const stagingPath = path.join(path.dirname(root), stagingName);
  try {
    const result = run("python", ["-B", script, root, identity, stagingName], {
      action: "recycle-native-temp-root",
    });
    if (result.status !== 0) {
      throw new Error(result.stderr.trim() || `回收退出码 ${result.status}`);
    }
  } catch (cause) {
    throw Object.assign(new Error(String(cause?.message ?? cause), { cause }), { stagingPath });
  }
}

export function nativeTempRootCleanupFailure(error) {
  const failure = { status: "failed", detail: String(error?.message ?? error) };
  // 记录约定路径，不表示已完成改名，也不把这条路径当作回收授权。
  if (error?.stagingPath) failure.staging_path = error.stagingPath;
  return failure;
}

export function claimNativeTempRoot(root, preflightRoot) {
  if (!path.isAbsolute(root)) throw new Error("验收临时根必须为绝对路径");
  const parent = fs.realpathSync.native(path.dirname(root));
  const canonical = path.join(parent, path.basename(root));
  if (canonical !== preflightRoot) throw new Error("验收临时根与预检路径不一致");
  // 不复用已有目录，即便恰好为空。仅在既有启动预检放行后调用。
  fs.mkdirSync(canonical);
  return { root: canonical, identity: rootIdentity(canonical) };
}

export function finishNativeTempRoot(owned, { passed, stopped }, recycle) {
  if (!owned) return { status: "retained", reason: "not-owned" };
  if (!passed) return { status: "retained", reason: "acceptance-not-passed" };
  if (!stopped) return { status: "retained", reason: "exit-not-confirmed" };
  if (rootIdentity(owned.root) !== owned.identity)
    throw new Error(`验收临时根身份已变，拒绝回收：${owned.root}`);
  recycle(owned.root, owned.identity);
  let remaining;
  try {
    remaining = fs.lstatSync(owned.root, { bigint: true });
  } catch (error) {
    if (error?.code === "ENOENT") return { status: "recycled" };
    throw error;
  }
  if (entryIdentity(remaining) === owned.identity) {
    throw new Error(`回收后验收临时根仍存在：${owned.root}`);
  }
  // 子进程已核实回收；原名被另一对象占用时不跟随、不清理该对象。
  return { status: "recycled" };
}
