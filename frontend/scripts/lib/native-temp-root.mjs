// 只有本次运行排他创建且身份未变化的临时根才允许移交回收。
import fs from "node:fs";
import path from "node:path";

function rootIdentity(root) {
  const status = fs.lstatSync(root, { bigint: true });
  if (!status.isDirectory() || status.isSymbolicLink() || fs.realpathSync.native(root) !== root) {
    throw new Error(`验收临时根身份无法确认：${root}`);
  }
  return `${status.dev}:${status.ino}:${status.birthtimeNs}`;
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
  try {
    fs.lstatSync(owned.root);
  } catch (error) {
    if (error?.code === "ENOENT") return { status: "recycled" };
    throw error;
  }
  throw new Error(`回收后验收临时根仍存在：${owned.root}`);
}
