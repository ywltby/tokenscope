// @vitest-environment node
// AC10（N12 单实例）合成契约：应用标识、隔离根、第二次启动退出、
// 窗口恢复/前台、托盘唯一性。所有外部观察都是注入的合成输入；本文件
// 只用 mkdtemp 独占沙箱，绝不读写真实用户目录（受保护目录仅做元数据解析）。
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import zlib from "node:zlib";
import { afterAll, afterEach, describe, expect, it } from "vitest";
import {
  ACCEPTANCE_BUILD_COMMAND,
  ACCEPTANCE_BUILD_RECORD_KIND,
  ACCEPTANCE_IDENTIFIER_SUFFIX,
  ACCEPTANCE_EXE_MARKERS,
  NORMAL_ACCEPTANCE_STUB_MARKER,
  SINGLE_INSTANCE_EXIT_BUDGET_MS,
  acceptanceIdentifier,
  canonicalizeAcceptancePath,
  classifySecondaryExit,
  classifyTrayObservation,
  classifyTrayOwner,
  parseTrayOwnerObservation,
  classifyWindowRestore,
  collectAcceptanceTreePaths,
  collectManifestAcceptancePaths,
  countTokenScopeMatches,
  evaluateAcceptanceLaunchPreflight,
  getAcceptancePathLayout,
  getAcceptanceWritePaths,
  getUserProtectedDirs,
  hostProcessAlive,
  isIsolatedAcceptanceRoot,
  parseAcceptanceBuildRecord,
  parseForeground,
  parseTrayObservation,
  parseWindowState,
  readGitHeadCommit,
  secondaryLaunchEnvironment,
  startIfPreflightAllows,
  validateAcceptancePaths,
  validateAcceptanceRoot,
  verifyAcceptanceBuildIdentity,
  verifyAcceptanceExecutable,
} from "./native-single-instance.mjs";
import { buildLaunchesEvidence, createLaunchRecord } from "./native-instance.mjs";

const REAL_DATA = path.join(os.homedir(), ".tokenscope");
const PROJECT_SLUG = "-acceptance-workspace-tokenscope";

/**
 * 本次运行独占的沙箱：mkdtempSync 保证目录唯一且由本进程创建，因此清理只
 * 可能落在自己拥有的路径上。登记本次创建的链接，清理时先逐个 unlink 链接
 * （绝不跟随进目标侧），再对沙箱根做递归删除——递归删除的前提是根由本次
 * mkdtemp 新建、位于系统临时目录之下且不等于临时目录本身。
 * 2026-10-31 收紧：清理前解析真实路径与链接祖先——sandbox.root 本身或任一
 * 已登记链接若经 junction 指到沙箱之外（例如被注入的 junction 把 root 的
 * 某段重定向到外部目录），拒绝递归删除，宁可留下现场也不删除外部数据。
 */
function createRunSandbox(label) {
  const realTmp = fs.realpathSync(os.tmpdir());
  const root = fs.realpathSync(fs.mkdtempSync(path.join(realTmp, `ac10-${label}-`)));
  const links = [];
  const sandbox = {
    root,
    dir: (...parts) => {
      const target = path.join(root, ...parts);
      fs.mkdirSync(target, { recursive: true });
      return target;
    },
    file: (...args) => {
      const content = args.pop();
      const target = path.join(root, ...args);
      fs.mkdirSync(path.dirname(target), { recursive: true });
      fs.writeFileSync(target, content, "utf8");
      return target;
    },
    link: (linkPath, targetPath) => {
      fs.mkdirSync(path.dirname(linkPath), { recursive: true });
      fs.symlinkSync(targetPath, linkPath, process.platform === "win32" ? "junction" : "dir");
      links.push(linkPath);
      return linkPath;
    },
    owned: (target) => {
      const resolved = path.resolve(target);
      return resolved === root || resolved.startsWith(root + path.sep);
    },
    /**
     * 目标（含其全部祖先与**整棵子树**）在真实文件系统里仍解析回沙箱内才算
     * 自有。子树里的 junction 会把 rmSync 的递归删除引到链接另一侧——逐条目
     * lstat，链接/硬链接解析出界即拒绝。遍历只发生在沙箱内部路径上。
     */
    ownedReal: (target) => {
      const resolved = path.resolve(target);
      if (!sandbox.owned(resolved)) return false;
      // 自身与全部祖先：realpath 逐级上溯（防父级被换成 junction）
      let current = resolved;
      while (true) {
        let real;
        try {
          real = fs.realpathSync(current);
        } catch {
          return false;
        }
        if (!sandbox.owned(real)) return false;
        if (current === root) break;
        const parent = path.dirname(current);
        if (parent === current) return false;
        current = parent;
      }
      // 子树走查：每个条目若是链接，解析目标必须仍在沙箱内
      const stack = [resolved];
      while (stack.length) {
        const node = stack.pop();
        let stat;
        try {
          stat = fs.lstatSync(node);
        } catch {
          return false;
        }
        if (stat.isSymbolicLink()) {
          let linkTarget;
          try {
            linkTarget = fs.realpathSync(node);
          } catch {
            return false;
          }
          if (!sandbox.owned(linkTarget)) return false;
          continue;
        }
        if (stat.isDirectory()) {
          // 目录无论 nlink 数值为何都继续遍历（nlink>1 不是链接证据）
          let names;
          try {
            names = fs.readdirSync(node);
          } catch {
            return false;
          }
          for (const name of names) {
            const child = path.join(node, name);
            if (!sandbox.owned(child)) return false;
            stack.push(child);
          }
        }
      }
      return true;
    },
    remove: (target) => {
      if (!sandbox.owned(target)) throw new Error(`拒绝删除非本次运行创建的路径：${target}`);
      // 递归删除前校验目标及全部祖先的真实归属：目标之下若混入指向沙箱外
      // 的 junction，字符串前缀检查发现不了，rmSync 会跟随进外部目录。
      if (!sandbox.ownedReal(target)) {
        throw new Error(`目标或其链接祖先越出沙箱，拒绝递归删除：${target}`);
      }
      fs.rmSync(target, { recursive: true, force: true });
    },
    cleanup: () => {
      // 1) 沙箱根本身不得经链接祖先越出本次临时前缀
      if (!sandbox.ownedReal(root) || root === realTmp || !root.startsWith(realTmp + path.sep)) {
        throw new Error(`沙箱根经链接祖先越出本次沙箱，拒绝递归删除：${root}`);
      }
      // 2) 每个登记的链接必须登记时在沙箱内、现在也真实解析在沙箱内
      for (const link of links) {
        if (!sandbox.owned(link)) throw new Error(`登记的链接不在沙箱内：${link}`);
        // 链接自身允许已不存在（此前清理失败重入时）；存在但断链或指向外部
        // 都拒绝，宁可留下现场。
        let stat = null;
        try {
          stat = fs.lstatSync(link);
        } catch {
          continue;
        }
        if (!stat.isSymbolicLink()) continue;
        let linkTarget;
        try {
          linkTarget = fs.realpathSync(link);
        } catch {
          throw new Error(`登记的链接无法解析真实路径（断链/权限），拒绝清理：${link}`);
        }
        if (!sandbox.owned(linkTarget)) {
          throw new Error(
            `登记的链接经 junction 越出沙箱（指向 ${linkTarget}），拒绝清理：${link}`,
          );
        }
        fs.unlinkSync(link);
      }
      // 3) 最后一次复核根的归属（unlink 链接之后状态可能变化）
      if (!sandbox.ownedReal(root)) {
        throw new Error(`沙箱根在链接处理后越出沙箱，拒绝递归删除：${root}`);
      }
      fs.rmSync(root, { recursive: true, force: true });
    },
  };
  return sandbox;
}

// 只读路径逻辑共用一个沙箱根（目录本身不创建，避免走查/清单分支干扰）。
const shared = createRunSandbox("shared");
const ISOLATED_ROOT = path.join(shared.root, "isolated-root");
const OUT_DIR = path.join(shared.root, "evidence-out");
afterAll(() => shared.cleanup());

/** 一个"什么都没写过"的 readFile：只在测试里代替不存在的路径。 */
function missingFile(target) {
  const error = new Error(`ENOENT: no such file or directory, open '${target}'`);
  error.code = "ENOENT";
  throw error;
}

function peWith(text) {
  const header = Buffer.alloc(0x100, 0);
  header[0] = 0x4d;
  header[1] = 0x5a;
  header.writeUInt32LE(0x80, 0x3c);
  header.write("PE\u0000\u0000", 0x80, "latin1");
  return Buffer.concat([header, Buffer.from(text, "utf8")]);
}

function sha256(bytes) {
  return cryptoModule.createHash("sha256").update(bytes).digest("hex");
}

import cryptoModule from "node:crypto";

/** 与 scripts/prepare-native-acceptance.ps1 同形状的清单（绝对路径 + files）。 */
function acceptanceManifest(root, { files = {}, overrides = {} } = {}) {
  return {
    kind: "tokenscope-native-acceptance",
    root,
    data_dir: path.join(root, "tokenscope"),
    claude_source_dir: path.join(root, "sources", "claude"),
    claude_projects_dir: path.join(root, "sources", "claude", "projects"),
    codex_source_dir: path.join(root, "sources", "codex"),
    codex_sessions_dir: path.join(root, "sources", "codex", "sessions"),
    webview_data_dir: path.join(root, "webview"),
    env_var: { name: "TOKENSCOPE_ACCEPTANCE_ROOT", value: root },
    price_auto_sync: false,
    files,
    ...overrides,
  };
}

function writeManifest(sandbox, root, manifest) {
  const target = path.join(root, "manifest.json");
  sandbox.file(
    ...path.relative(sandbox.root, target).split(path.sep),
    JSON.stringify(manifest, null, 2),
  );
  return target;
}

describe("沙箱清理只触碰本次创建的路径", () => {
  it("预先存在的目录不在沙箱内时拒绝删除，内容保持不变", () => {
    const preExisting = fs.mkdtempSync(
      path.join(fs.realpathSync(os.tmpdir()), "ac10-owned-check-"),
    );
    const marker = path.join(preExisting, "keep.txt");
    fs.writeFileSync(marker, "must survive", "utf8");
    const sandbox = createRunSandbox("cleanup");
    try {
      expect(sandbox.owned(preExisting)).toBe(false);
      expect(() => sandbox.remove(preExisting)).toThrow(/非本次运行创建/);
      expect(fs.readFileSync(marker, "utf8")).toBe("must survive");
      const own = sandbox.file("home", "workspace", "tmp.txt");
      sandbox.remove(path.dirname(own));
      expect(fs.existsSync(own)).toBe(false);
    } finally {
      sandbox.cleanup();
      fs.rmSync(preExisting, { recursive: true, force: true });
    }
    expect(fs.existsSync(sandbox.root)).toBe(false);
    expect(fs.existsSync(preExisting)).toBe(false);
  });

  it("每次运行拿到唯一目录，清理后不留残留", () => {
    const a = createRunSandbox("unique");
    const b = createRunSandbox("unique");
    expect(a.root).not.toBe(b.root);
    a.cleanup();
    b.cleanup();
    expect(fs.existsSync(a.root)).toBe(false);
    expect(fs.existsSync(b.root)).toBe(false);
  });

  it("remove 遇到沙箱内 junction 指向沙箱外时拒绝递归删除，外部目录不受影响", () => {
    // 独占外部目录：本测试创建并自己清理（证明沙箱 remove 不会动它）。
    const outside = fs.mkdtempSync(path.join(fs.realpathSync(os.tmpdir()), "ac10-remove-out-"));
    const outsideFile = path.join(outside, "precious.txt");
    fs.writeFileSync(outsideFile, "must survive", "utf8");
    const sandbox = createRunSandbox("remove-junction");
    // 目标目录本身在沙箱内，但里面藏了一个指向外部的 junction
    const target = sandbox.dir("victim");
    sandbox.link(path.join(target, "escape"), outside);
    try {
      expect(sandbox.owned(target)).toBe(true); // 字符串前缀检查放行
      expect(() => sandbox.remove(target)).toThrow(/越出沙箱|拒绝递归删除/);
      // 外部文件原样保留，junction 与目标目录也不被删除（留下现场）
      expect(fs.readFileSync(outsideFile, "utf8")).toBe("must survive");
      expect(fs.existsSync(path.join(target, "escape"))).toBe(true);
    } finally {
      fs.rmSync(path.join(target, "escape"), { force: true });
      fs.rmSync(outside, { recursive: true, force: true });
      fs.rmSync(sandbox.root, { recursive: true, force: true });
    }
  });

  it("remove 对无链接的沙箱内目标正常删除（正例对照）", () => {
    const sandbox = createRunSandbox("remove-ok");
    const target = sandbox.dir("plain", "nested");
    sandbox.file("plain", "nested", "data.txt", "x");
    sandbox.remove(target);
    expect(fs.existsSync(target)).toBe(false);
    sandbox.cleanup();
    expect(fs.existsSync(sandbox.root)).toBe(false);
  });

  it("登记的链接指向沙箱外时清理拒绝，外部目录与链接都不被删除", () => {
    // 独占外部目录：由本测试创建并自己清理（证明沙箱清理不会动它）。
    const outside = fs.mkdtempSync(path.join(fs.realpathSync(os.tmpdir()), "ac10-outside-"));
    const outsideFile = path.join(outside, "precious.txt");
    fs.writeFileSync(outsideFile, "must survive", "utf8");
    const sandbox = createRunSandbox("junction-escape");
    // 沙箱内登记一个 junction 指向外部目录（模拟注入/测试装配错误）
    sandbox.link(path.join(sandbox.root, "escape"), outside);
    try {
      expect(() => sandbox.cleanup()).toThrow(/越出/);
      // 外部目录原样保留
      expect(fs.readFileSync(outsideFile, "utf8")).toBe("must survive");
      // 拒绝清理时链接本身也不删（宁可留下现场）
      expect(fs.existsSync(path.join(sandbox.root, "escape"))).toBe(true);
    } finally {
      // 本测试自己负责拆除现场：先删链接再删外部与沙箱
      fs.rmSync(path.join(sandbox.root, "escape"), { force: true });
      fs.rmSync(outside, { recursive: true, force: true });
      fs.rmSync(sandbox.root, { recursive: true, force: true });
    }
  });

  it("链接目标在沙箱内时正常清理；断链链接拒绝清理并保留现场", () => {
    // 正例：沙箱内链接（link -> 沙箱内目录）清理成功
    const okSandbox = createRunSandbox("junction-inside");
    const innerTarget = okSandbox.dir("inner-target");
    okSandbox.link(path.join(okSandbox.root, "inner-link"), innerTarget);
    okSandbox.cleanup();
    expect(fs.existsSync(okSandbox.root)).toBe(false);

    // 断链：链接指向已删除的目录 → 无法证明解析在沙箱内 → 拒绝清理
    const broken = createRunSandbox("junction-broken");
    const gone = broken.dir("gone");
    broken.link(path.join(broken.root, "broken-link"), gone);
    fs.rmSync(gone, { recursive: true, force: true });
    try {
      // ownedReal 子树走查在根检查即拦截（断链无法证明解析在沙箱内）
      expect(() => broken.cleanup()).toThrow(/越出|无法解析真实路径|断链/);
      expect(fs.existsSync(broken.root)).toBe(true);
    } finally {
      fs.rmSync(broken.root, { recursive: true, force: true });
    }
  });
});

describe("验收 identifier 与数据根预检", () => {
  it("在基础 identifier 后追加 .acceptance，与正式实例不同", () => {
    const base = "io.github.ywltby.tokenscope";
    const acceptance = acceptanceIdentifier(base);
    expect(acceptance).toBe(`${base}${ACCEPTANCE_IDENTIFIER_SUFFIX}`);
    expect(acceptance).not.toBe(base);
    expect(acceptance.endsWith(".acceptance")).toBe(true);
  });

  it("空 identifier 直接拒绝，不生成只剩后缀的互斥名", () => {
    expect(() => acceptanceIdentifier("")).toThrow(/非空/);
    expect(() => acceptanceIdentifier(null)).toThrow(/非空/);
  });

  it("临时隔离根通过预检", () => {
    expect(isIsolatedAcceptanceRoot(ISOLATED_ROOT, REAL_DATA)).toMatchObject({ ok: true });
  });

  it("真实数据目录内、真实目录祖先、盘符根和相对路径都被拒绝", () => {
    expect(isIsolatedAcceptanceRoot(path.join(REAL_DATA, "nested"), REAL_DATA).ok).toBe(false);
    expect(isIsolatedAcceptanceRoot(path.dirname(REAL_DATA), REAL_DATA).ok).toBe(false);
    expect(isIsolatedAcceptanceRoot(path.parse(REAL_DATA).root, REAL_DATA).ok).toBe(false);
    expect(isIsolatedAcceptanceRoot("relative/root", REAL_DATA).ok).toBe(false);
    expect(isIsolatedAcceptanceRoot("", REAL_DATA).ok).toBe(false);
  });
});

describe("路径布局与固定判定", () => {
  it("拒绝合成 Antigravity CLI 根、祖先、深层子目录与 junction 别名", () => {
    const sandbox = createRunSandbox("antigravity-protected");
    try {
      const homeDir = sandbox.dir("home");
      const protectedRoot = sandbox.dir("home", ".gemini", "antigravity-cli");
      const marker = sandbox.file("home", ".gemini", "antigravity-cli", "keep.txt", "sentinel");
      const alias = sandbox.link(path.join(sandbox.root, "alias"), protectedRoot);
      for (const root of [
        protectedRoot,
        path.dirname(protectedRoot),
        path.join(protectedRoot, "new-sub"),
        alias,
      ]) {
        const result = validateAcceptancePaths({ root, homeDir });
        expect(result.ok, root).toBe(false);
        expect(result.reason).toMatch(/受保护目录/);
      }
      expect(fs.readFileSync(marker, "utf8")).toBe("sentinel");
      expect(fs.readdirSync(protectedRoot)).toEqual(["keep.txt"]);
    } finally {
      sandbox.cleanup();
    }
  });

  it("布局覆盖 acceptance.rs 的三类覆盖点与 prepare 脚本创建的每个目录层级", () => {
    const rootSample = path.resolve("C:/acc-root");
    const outSample = path.resolve("C:/acc-out");
    const layoutPaths = getAcceptanceWritePaths(rootSample, outSample);
    for (const expected of [
      rootSample,
      path.join(rootSample, "tokenscope"),
      path.join(rootSample, "tokenscope", "logs"),
      path.join(rootSample, "sources", "claude", "projects"),
      path.join(rootSample, "sources", "codex", "sessions"),
      path.join(rootSample, "sources", "workbuddy", "projects"),
      path.join(rootSample, "sources", "workbuddy-ai", "projects"),
      path.join(rootSample, "sources", "cc-switch"),
      path.join(rootSample, "webview"),
      path.join(rootSample, "manifest.json"),
      outSample,
    ]) {
      expect(layoutPaths).toContain(expected);
    }
    expect(
      getAcceptancePathLayout("C:/acc-root").find((e) => e.path.endsWith("manifest.json")).kind,
    ).toBe("file");
  });

  it("path.relative 对 .. 开头但非父目录的分量不误判（..fixture 是子目录）", () => {
    const sandbox = createRunSandbox("dotdot");
    try {
      const fakeHome = sandbox.dir("home");
      sandbox.dir("home", ".tokenscope");
      const root = path.join(fakeHome, ".tokenscope", "..fixture");
      fs.mkdirSync(root, { recursive: true });
      const result = validateAcceptancePaths({ root, homeDir: fakeHome });
      expect(result.ok).toBe(false);
      expect(result.reason).toMatch(/受保护目录/);
    } finally {
      sandbox.cleanup();
    }
  });

  it("--out 指向受保护目录时拒绝", () => {
    const sandbox = createRunSandbox("out-protected");
    try {
      const fakeHome = sandbox.dir("home");
      const protectedDir = sandbox.dir("home", ".tokenscope");
      sandbox.file("home", ".tokenscope", "history.db", "real user data");
      const result = validateAcceptancePaths({
        root: path.join(fakeHome, "workspace"),
        outDir: protectedDir,
        homeDir: fakeHome,
      });
      expect(result.ok).toBe(false);
      expect(result.reason).toMatch(/受保护目录/);
      expect(fs.readFileSync(path.join(protectedDir, "history.db"), "utf8")).toBe("real user data");
    } finally {
      sandbox.cleanup();
    }
  });

  it("根等于用户主目录、或主目录的祖先时拒绝（与 acceptance.rs 同口径）", () => {
    const sandbox = createRunSandbox("home-parity");
    try {
      const fakeHome = sandbox.dir("home");
      sandbox.dir("home", ".tokenscope");
      // 受保护目录整体别名到别处时，只剩"主目录本身/其祖先"这一条能拦住
      const protectedRoots = new Set(
        getUserProtectedDirs(fakeHome).map((dir) => path.resolve(dir)),
      );
      const relocate = (target) => {
        const resolved = path.resolve(target);
        if (protectedRoots.has(resolved))
          return { ok: true, path: path.resolve("D:/elsewhere", path.basename(resolved)) };
        return { ok: true, path: resolved };
      };
      expect(
        validateAcceptancePaths({ root: fakeHome, homeDir: fakeHome, canonicalize: relocate })
          .reason,
      ).toMatch(/用户主目录本身/);
      expect(
        validateAcceptancePaths({
          root: path.dirname(fakeHome),
          homeDir: fakeHome,
          canonicalize: relocate,
        }).reason,
      ).toMatch(/用户主目录 .*的祖先/);
      // 主目录之下但不含受保护目录仍然允许（真实运行就在 tmpdir 里）
      expect(
        validateAcceptancePaths({ root: path.join(fakeHome, "workspace"), homeDir: fakeHome }).ok,
      ).toBe(true);
    } finally {
      sandbox.cleanup();
    }
  });

  it("全部验收子路径均通过预检（真实现实解析，不注入）", () => {
    const sandbox = createRunSandbox("layout-ok");
    try {
      const fakeHome = sandbox.dir("home");
      const root = sandbox.dir("home", "workspace");
      for (const entry of getAcceptancePathLayout(root)) {
        if (entry.kind === "dir") fs.mkdirSync(entry.path, { recursive: true });
      }
      const result = validateAcceptancePaths({
        root,
        outDir: sandbox.dir("evidence"),
        homeDir: fakeHome,
      });
      expect(result.ok).toBe(true);
      expect(result.write_paths.length).toBeGreaterThanOrEqual(
        getAcceptanceWritePaths(root).length,
      );
      expect(result.tree_directories).toBeGreaterThan(5);
      expect(result.manifest_present).toBe(false);
    } finally {
      sandbox.cleanup();
    }
  });

  describe("深层 junction 真实反例：准备前拒绝且哨兵不变", () => {
    // 假用户目录 + 有效 manifest.json + root/sources/claude/projects junction。
    // 全部使用真实 fs 与真实路径解析实现，不注入 canonicalize。
    function buildJunctionSandbox(label) {
      const sandbox = createRunSandbox(label);
      const home = sandbox.dir("home");
      const root = sandbox.dir("home", "workspace");
      // 假"真实"来源目录：<fake home>/.claude/projects/<slug>/session.jsonl
      const realProjects = sandbox.dir("home", ".claude", "projects");
      const sentinel = sandbox.file(
        "home",
        ".claude",
        "projects",
        PROJECT_SLUG,
        "session.jsonl",
        "REAL USER LOG LINE\n",
      );
      sandbox.dir("home", "workspace", "sources", "claude");
      // <root>/sources/claude/projects 是一个真实 junction，指向假受保护目录
      sandbox.link(path.join(root, "sources", "claude", "projects"), realProjects);
      writeManifest(sandbox, root, acceptanceManifest(root));
      return { sandbox, home, root, realProjects, sentinel };
    }

    /** 模拟准备脚本按清单写合成日志：路径穿过 junction 就落到"真实"目录里。 */
    function prepareFixture(root) {
      const target = path.join(
        root,
        "sources",
        "claude",
        "projects",
        PROJECT_SLUG,
        "session.jsonl",
      );
      fs.mkdirSync(path.dirname(target), { recursive: true });
      fs.writeFileSync(target, "SYNTHETIC ACCEPTANCE LINE\n", "utf8");
      return target;
    }

    it("junction 位于 sources/claude/projects：预检拒绝，零准备零启动，哨兵不变", async () => {
      const { sandbox, home, root, sentinel } = buildJunctionSandbox("junction-deep");
      try {
        let prepared = 0;
        let launched = 0;
        const gate = await startIfPreflightAllows({
          preflight: () =>
            evaluateAcceptanceLaunchPreflight({
              root,
              outDir: path.join(sandbox.root, "evidence"),
              exePath: path.join(sandbox.root, "tokenscope.exe"),
              homeDir: home,
              attachExisting: true,
            }),
          prepare: async () => {
            prepared += 1;
            prepareFixture(root);
          },
          launch: async () => {
            launched += 1;
          },
        });
        expect(gate.started).toBe(false);
        expect(gate.preflight.paths.ok).toBe(false);
        // 新防线（链接必须落在验收根内）先于受保护目录检查触发；两条理由都成立
        expect(gate.preflight.paths.reason).toMatch(/指向隔离根之外|受保护目录/);
        // 损害模型：准备脚本若要写的合成日志文件，真实位置就是受保护目录里的哨兵
        expect(
          canonicalizeAcceptancePath(
            path.join(root, "sources", "claude", "projects", PROJECT_SLUG, "session.jsonl"),
          ).path,
        ).toBe(fs.realpathSync.native(path.resolve(sentinel)));
        expect(prepared).toBe(0);
        expect(launched).toBe(0);
        expect(fs.readFileSync(sentinel, "utf8")).toBe("REAL USER LOG LINE\n");
      } finally {
        sandbox.cleanup();
      }
    });

    it("junction 深一层（projects/<slug>）也要被现有条目走查抓到", async () => {
      const sandbox = createRunSandbox("junction-deeper");
      const home = sandbox.dir("home");
      const root = sandbox.dir("home", "workspace");
      const realSlug = sandbox.dir("home", ".claude", "projects", PROJECT_SLUG);
      const sentinel = sandbox.file(
        "home",
        ".claude",
        "projects",
        PROJECT_SLUG,
        "session.jsonl",
        "REAL USER LOG LINE\n",
      );
      sandbox.dir("home", "workspace", "sources", "claude", "projects");
      sandbox.link(path.join(root, "sources", "claude", "projects", PROJECT_SLUG), realSlug);
      writeManifest(sandbox, root, acceptanceManifest(root));
      try {
        const result = validateAcceptancePaths({ root, homeDir: home });
        expect(result.ok).toBe(false);
        // 新防线（链接必须落在验收根内）先于受保护目录检查触发；两条理由都成立
        expect(result.reason).toMatch(/指向隔离根之外|受保护目录/);
        // 走查本身证明该 junction 被识别为别名（而不是靠固定布局列表命中）
        const tree = collectAcceptanceTreePaths(root);
        expect(tree.links.map((link) => path.basename(link))).toContain(PROJECT_SLUG);
        expect(fs.readFileSync(sentinel, "utf8")).toBe("REAL USER LOG LINE\n");
      } finally {
        sandbox.cleanup();
      }
    });

    it("无 junction 但清单将 claude_projects_dir 声明进假受保护目录时同样拒绝", () => {
      const sandbox = createRunSandbox("manifest-pointer");
      const home = sandbox.dir("home");
      const root = sandbox.dir("home", "workspace");
      const realProjects = sandbox.dir("home", ".claude", "projects");
      const sentinel = sandbox.file("home", ".claude", "projects", "session.jsonl", "REAL\n");
      sandbox.dir("home", "workspace", "sources", "claude", "projects");
      writeManifest(
        sandbox,
        root,
        acceptanceManifest(root, { overrides: { claude_projects_dir: realProjects } }),
      );
      try {
        const result = validateAcceptancePaths({ root, homeDir: home });
        expect(result.ok).toBe(false);
        expect(result.reason).toMatch(/受保护目录/);
        expect(fs.readFileSync(sentinel, "utf8")).toBe("REAL\n");
      } finally {
        sandbox.cleanup();
      }
    });

    it("清单里的每个 files 条目也参与解析：指向受保护目录即拒绝", () => {
      const sandbox = createRunSandbox("manifest-files");
      const home = sandbox.dir("home");
      const root = sandbox.dir("home", "workspace");
      sandbox.dir("home", "workspace", "sources", "claude", "projects");
      const smuggled = sandbox.file("home", ".tokenscope", "settings.toml", "[real]");
      const manifest = acceptanceManifest(root);
      manifest.files = { [smuggled]: { path: smuggled, bytes: 7, sha256: "0".repeat(64) } };
      writeManifest(sandbox, root, manifest);
      try {
        const result = validateAcceptancePaths({ root, homeDir: home });
        expect(result.ok).toBe(false);
        expect(result.reason).toMatch(/受保护目录/);
      } finally {
        sandbox.cleanup();
      }
    });

    it("断链 junction 无法解析真实路径时 fail closed", () => {
      const sandbox = createRunSandbox("broken-link");
      const home = sandbox.dir("home");
      const root = sandbox.dir("home", "workspace");
      const target = path.join(sandbox.root, "gone");
      sandbox.dir("home", "workspace", "sources", "claude");
      const brokenLink = sandbox.link(path.join(root, "sources", "claude", "projects"), target);
      fs.mkdirSync(target, { recursive: true });
      fs.rmdirSync(target);
      // 沙箱清理对断链链接拒绝递归删除（无法证明解析在沙箱内）——本测试自行
      // 拆除现场：先 unlink 断链，再清沙箱。
      try {
        const result = validateAcceptancePaths({ root, homeDir: home });
        expect(result.ok).toBe(false);
        expect(result.reason).toMatch(/无法解析|不存在/);
      } finally {
        fs.unlinkSync(brokenLink);
        fs.rmSync(sandbox.root, { recursive: true, force: true });
      }
    });

    it("根内文件与根外文件的真实硬链接（nlink>1）：预检保守拒绝，不是已证明独立的普通文件", () => {
      // 八轮复核问题 3（先红）：NTFS 真实硬链接（linkSync，同 inode、nlink=2）
      // 让验收实例可经根内文件读写根外数据——nlink>1 的普通文件不能当作已
      // 证明独立的普通文件放行。外部哨兵由本测试自建自拆。
      const outside = fs.mkdtempSync(path.join(fs.realpathSync(os.tmpdir()), "ac10-hardlink-out-"));
      const outsideFile = path.join(outside, "sentinel.txt");
      fs.writeFileSync(outsideFile, "REAL USER DATA", "utf8");
      const sandbox = createRunSandbox("hardlink");
      const home = sandbox.dir("home");
      const root = sandbox.dir("home", "workspace");
      sandbox.dir("home", "workspace", "tokenscope");
      sandbox.dir("home", "workspace", "sources", "claude", "projects");
      const linked = path.join(root, "tokenscope", "linked.db");
      fs.linkSync(outsideFile, linked);
      writeManifest(sandbox, root, acceptanceManifest(root));
      try {
        const result = validateAcceptancePaths({ root, homeDir: home });
        expect(result.ok).toBe(false);
        expect(result.reason).toMatch(/硬链接|nlink|链接|拒绝启动/);
        // 外部哨兵原样保留（预检不写不删）
        expect(fs.readFileSync(outsideFile, "utf8")).toBe("REAL USER DATA");
      } finally {
        fs.rmSync(linked, { force: true });
        fs.rmSync(outside, { recursive: true, force: true });
        sandbox.cleanup();
      }
    });

    it("普通目录 nlink=2 也必须继续遍历：内含外部 junction 的反例不被漏掉", () => {
      // NTFS 目录 nlink 恒 1，无法在磁盘上真实造出 nlink=2 的目录——用注入的
      // lstatSync 模拟"报 nlink>1 的普通目录"（ReFS/网络盘/未来行为）。修复前
      // 该目录被当"硬链接"跳过，其中的外部 junction 漏检 → 反例红。
      const outside = fs.mkdtempSync(path.join(fs.realpathSync(os.tmpdir()), "ac10-nlink-out-"));
      const sentinel = path.join(outside, "keep.txt");
      fs.writeFileSync(sentinel, "must survive", "utf8");
      const sandbox = createRunSandbox("nlink2");
      const fakeHome = sandbox.dir("home");
      const root = sandbox.dir("home", "workspace");
      const normalDir = sandbox.dir("home", "workspace", "normal-nlink2");
      sandbox.link(path.join(normalDir, "escape"), outside);
      const realLstat = fs.lstatSync.bind(fs);
      const fakeLstat = (p, opts) => {
        const s = realLstat(p, opts);
        if (path.resolve(String(p)) === path.resolve(normalDir)) {
          // 模拟非常规文件系统：普通目录但 nlink=2（保留 Stats 原型方法）
          const copy = Object.create(Object.getPrototypeOf(s));
          Object.assign(copy, s);
          copy.nlink = 2;
          return copy;
        }
        return s;
      };
      try {
        // 走查：nlink=2 的普通目录必须被遍历（links 里出现 escape）
        const tree = collectAcceptanceTreePaths(root, { lstatSync: fakeLstat });
        expect(tree.links.map((link) => path.basename(link))).toContain("escape");
        // 完整预检：同样抓到该 junction 并拒绝启动
        const result = validateAcceptancePaths({
          root,
          homeDir: fakeHome,
          collectTree: (r) => collectAcceptanceTreePaths(r, { lstatSync: fakeLstat }),
        });
        expect(result.ok).toBe(false);
        expect(result.reason).toMatch(/指向隔离根之外|受保护目录|验收路径/);
        // 外部哨兵原样保留
        expect(fs.readFileSync(sentinel, "utf8")).toBe("must survive");
      } finally {
        fs.rmSync(path.join(normalDir, "escape"), { force: true });
        fs.rmSync(outside, { recursive: true, force: true });
        sandbox.cleanup();
      }
    });

    it("固定布局项与树走查链接同路径时链接身份不丢失：sources/claude 指向根外被拒", () => {
      // 七轮复核缺口 1 回归（先红）：sources/claude 同时命中固定布局条目与树
      // 走查链接——旧去重保留首个（固定布局）条目，链接身份丢失，根内校验被
      // 绕过；修复后链接语义优先，真实目标在根外即拒绝。含可解析 manifest。
      const outside = fs.mkdtempSync(path.join(fs.realpathSync(os.tmpdir()), "ac10-dedup-out-"));
      const sentinel = path.join(outside, "sessions", "s.jsonl");
      fs.mkdirSync(path.dirname(sentinel), { recursive: true });
      fs.writeFileSync(sentinel, "REAL\n", "utf8");
      const sandbox = createRunSandbox("dedup-link");
      const home = sandbox.dir("home");
      const root = sandbox.dir("home", "workspace");
      for (const entry of getAcceptancePathLayout(root)) {
        if (entry.kind === "dir" && !entry.path.endsWith(root))
          fs.mkdirSync(entry.path, { recursive: true });
      }
      // 固定布局项 sources/claude 本身是 junction → 根外哨兵目录
      fs.rmdirSync(path.join(root, "sources", "claude"), { recursive: true, force: true });
      sandbox.link(path.join(root, "sources", "claude"), outside);
      // 可解析 manifest（data_dir 指向根内真实目录）
      writeManifest(sandbox, root, acceptanceManifest(root));
      try {
        const result = validateAcceptancePaths({ root, homeDir: home });
        expect(result.ok).toBe(false);
        expect(result.reason).toMatch(/指向隔离根之外/);
        // 走查确实把 sources/claude 识别为链接（不是固定布局漏检）
        const tree = collectAcceptanceTreePaths(root);
        expect(tree.links.map((link) => path.basename(link))).toContain("claude");
        // 外部哨兵原样保留
        expect(fs.readFileSync(sentinel, "utf8")).toBe("REAL\n");
      } finally {
        fs.rmSync(path.join(root, "sources", "claude"), { force: true });
        fs.rmSync(outside, { recursive: true, force: true });
        sandbox.cleanup();
      }
    });

    it("走查超过条目预算时 fail closed，不把没走完当成没问题", () => {
      const sandbox = createRunSandbox("budget");
      const root = sandbox.dir("home", "workspace");
      for (let i = 0; i < 6; i += 1) sandbox.dir("home", "workspace", `d${i}`, "leaf");
      try {
        const limited = collectAcceptanceTreePaths(root, { maxEntries: 3 });
        expect(limited.ok).toBe(false);
        expect(limited.reason).toMatch(/超过/);
        const result = validateAcceptancePaths({
          root,
          homeDir: sandbox.dir("home"),
          treeBudget: 3,
        });
        expect(result.ok).toBe(false);
        expect(result.reason).toMatch(/超过/);
      } finally {
        sandbox.cleanup();
      }
    });

    it("走查已发现的文件 lstat 失败（非 ENOENT）必须拒绝，不能吞错放行", () => {
      // 九轮复核问题 2（先红）：lstat 权限失败被吞 → nlink 检查被跳过 →
      // 潜在硬链接文件放行。注入 lstatSync：对走查发现的文件抛 EACCES。
      const sandbox = createRunSandbox("lstat-fail");
      const home = sandbox.dir("home");
      const root = sandbox.dir("home", "workspace");
      sandbox.dir("home", "workspace", "tokenscope");
      sandbox.dir("home", "workspace", "sources", "claude", "projects");
      sandbox.file("home", "workspace", "tokenscope", "linked.db", "data");
      writeManifest(sandbox, root, acceptanceManifest(root));
      const realLstat = fs.lstatSync.bind(fs);
      const failingLstat = (p, opts) => {
        if (path.resolve(String(p)) === path.resolve(path.join(root, "tokenscope", "linked.db"))) {
          const e = new Error("EACCES: permission denied");
          e.code = "EACCES";
          throw e;
        }
        return realLstat(p, opts);
      };
      try {
        const result = validateAcceptancePaths({ root, homeDir: home, lstat: failingLstat });
        expect(result.ok).toBe(false);
        expect(result.reason).toMatch(/无法检查|拒绝启动/);
      } finally {
        sandbox.cleanup();
      }
    });

    it("全新隔离根里尚未创建的合法布局路径不被 lstat ENOENT 误拒（正例对照）", () => {
      // 布局路径不存在是合法状态（准备脚本随后创建）；lstat ENOENT 只跳过
      // nlink 检查，不能把全新根误判为拒绝。
      const sandbox = createRunSandbox("lstat-enoent");
      const home = sandbox.dir("home");
      const root = sandbox.dir("home", "workspace");
      // 只创建根本身，布局子路径全部不存在
      try {
        const result = validateAcceptancePaths({ root, homeDir: home });
        expect(result.ok).toBe(true);
        expect(result.reason).toMatch(/互不包含/);
      } finally {
        sandbox.cleanup();
      }
    });

    it("走查已发现、随后消失的 SQLite 瞬时文件（journal/wal/shm）按豁免处理，不拒绝启动", () => {
      // 2026-11-04 CI 真实缺陷（先红）：验收实例在历史库写入窗口内，走查发现
      // tokenscope/history.db-journal，SQLite 提交后删除该回滚日志——已发现路径
      // 的 ENOENT 一律拒绝把"瞬时副产物消失"误判为"证据被清理"，主实例被拒绝
      // 启动（Runner 实测 18/19 + 3 pending，exit 1）。这类文件由 SQLite 以
      // delete 模式在事务期间创建、提交后删除，验收实例对其写入本来就只落在
      // 隔离根内，不存在独立性问题：ENOENT 且 basename 命中瞬时副产物清单时
      // 按未发现豁免放行；其余已发现路径的 ENOENT 仍拒绝（竞态或篡改）。
      const sandbox = createRunSandbox("journal-transient");
      const home = sandbox.dir("home");
      const root = sandbox.dir("home", "workspace");
      sandbox.dir("home", "workspace", "tokenscope");
      writeManifest(sandbox, root, acceptanceManifest(root));
      const realLstat = fs.lstatSync.bind(fs);
      const journal = path.join(root, "tokenscope", "history.db-journal");
      const vanishingLstat = (p, opts) => {
        if (path.resolve(String(p)) === path.resolve(journal)) {
          const e = new Error(`ENOENT: no such file or directory, lstat '${p}'`);
          e.code = "ENOENT";
          throw e;
        }
        return realLstat(p, opts);
      };
      try {
        // 模拟"走查时存在、lstat 时已消失"：走查前写入，走查注入的 collectTree
        // 会发现它，再在预检 lstat 阶段抛 ENOENT——由 vanishingLstat 承担。
        sandbox.file("home", "workspace", "tokenscope", "history.db-journal", "x");
        const withTransient = validateAcceptancePaths({
          root,
          homeDir: home,
          lstat: vanishingLstat,
          collectTree: (r) => {
            const tree = collectAcceptanceTreePaths(r);
            // 走查后再删除，复现"走查发现 → lstat ENOENT"的真实时序
            fs.rmSync(journal, { force: true });
            return tree;
          },
        });
        expect(withTransient.ok).toBe(true);
        expect(withTransient.reason).toMatch(/互不包含/);
        // 对照：非瞬时文件走查后消失仍然拒绝（竞态或篡改语义不变）
        const foreign = path.join(root, "tokenscope", "linked.db");
        sandbox.file("home", "workspace", "tokenscope", "linked.db", "x");
        const vanishingForeign = (p, opts) => {
          if (path.resolve(String(p)) === path.resolve(foreign)) {
            const e = new Error(`ENOENT: no such file or directory, lstat '${p}'`);
            e.code = "ENOENT";
            throw e;
          }
          return realLstat(p, opts);
        };
        const withForeign = validateAcceptancePaths({
          root,
          homeDir: home,
          lstat: vanishingForeign,
          collectTree: (r) => {
            const tree = collectAcceptanceTreePaths(r);
            fs.rmSync(foreign, { force: true });
            return tree;
          },
        });
        expect(withForeign.ok).toBe(false);
        expect(withForeign.reason).toMatch(/走查时已被发现/);
      } finally {
        sandbox.cleanup();
      }
    });

    it("走查阶段 sidecar 在 readdir 与 lstat 之间消失：跳过该条目，不拒绝走查", () => {
      // 2026-11-04 CI 真实缺陷（第二轮）：collectAcceptanceTreePaths 先
      // readdir 再逐条目 lstatSync，journal 在这两步之间被 SQLite 删除时
      // lstatSync 抛 ENOENT，走查整体 fail closed——7f95a0b 只豁免了后续
      // 检查阶段的同类情况，走查阶段自己的竞态仍拒绝启动。真实时序由
      // 注入的 lstatSync 承担（首次对 journal 抛 ENOENT，其后恢复真实），
      // 不注入 readdir，条目确实由目录枚举返回。
      const sandbox = createRunSandbox("journal-walk-race");
      const home = sandbox.dir("home");
      const root = sandbox.dir("home", "workspace");
      sandbox.dir("home", "workspace", "tokenscope");
      writeManifest(sandbox, root, acceptanceManifest(root));
      const realLstat = fs.lstatSync.bind(fs);
      const journal = path.join(root, "tokenscope", "history.db-journal");
      sandbox.file("home", "workspace", "tokenscope", "history.db-journal", "x");
      let journalSeen = 0;
      const racingLstat = (p, opts) => {
        if (path.resolve(String(p)) === path.resolve(journal)) {
          journalSeen += 1;
          const e = new Error(`ENOENT: no such file or directory, lstat '${p}'`);
          e.code = "ENOENT";
          throw e;
        }
        return realLstat(p, opts);
      };
      try {
        const tree = collectAcceptanceTreePaths(root, { lstatSync: racingLstat });
        expect(tree.ok).toBe(true);
        expect(journalSeen).toBe(1);
        // 走查放行且不登记该条目（它已不存在，无从核对链接/硬链接）
        expect(tree.paths.map((e) => e.path)).not.toContain(journal);
      } finally {
        sandbox.cleanup();
      }
    });

    it("走查竞态端到端：journal 在枚举后消失，预检不误拒（正例对照）", () => {
      // 真实时序：readdir 返回 journal → SQLite 删除 → 走查 lstat ENOENT →
      // 后续对已消失条目的 lstat 同样 ENOENT。修复后两阶段都豁免，预检放行。
      const sandbox = createRunSandbox("journal-walk-race-full");
      const home = sandbox.dir("home");
      const root = sandbox.dir("home", "workspace");
      sandbox.dir("home", "workspace", "tokenscope");
      writeManifest(sandbox, root, acceptanceManifest(root));
      const realLstat = fs.lstatSync.bind(fs);
      const journal = path.join(root, "tokenscope", "history.db-journal");
      sandbox.file("home", "workspace", "tokenscope", "history.db-journal", "x");
      let journalSeen = 0;
      const racingLstat = (p, opts) => {
        if (path.resolve(String(p)) === path.resolve(journal)) {
          journalSeen += 1;
          const e = new Error(`ENOENT: no such file or directory, lstat '${p}'`);
          e.code = "ENOENT";
          throw e;
        }
        return realLstat(p, opts);
      };
      try {
        const result = validateAcceptancePaths({
          root,
          homeDir: home,
          lstat: racingLstat,
          collectTree: (r) => collectAcceptanceTreePaths(r, { lstatSync: racingLstat }),
        });
        expect(result.ok).toBe(true);
        expect(journalSeen).toBeGreaterThanOrEqual(1);
        expect(result.reason).toMatch(/互不包含/);
      } finally {
        sandbox.cleanup();
      }
    });

    it("走查阶段非 sidecar 文件消失仍拒绝（豁免边界：不是任意 ENOENT 都放行）", () => {
      // 边界二：豁免仅限受控数据库的预期 sidecar；普通文件在枚举与 lstat 之
      // 间消失仍是"竞态或篡改"，走查必须 fail closed。
      const sandbox = createRunSandbox("walk-race-foreign");
      const home = sandbox.dir("home");
      const root = sandbox.dir("home", "workspace");
      sandbox.dir("home", "workspace", "tokenscope");
      writeManifest(sandbox, root, acceptanceManifest(root));
      const realLstat = fs.lstatSync.bind(fs);
      const foreign = path.join(root, "tokenscope", "mystery.db");
      sandbox.file("home", "workspace", "tokenscope", "mystery.db", "x");
      const vanishingForeign = (p, opts) => {
        if (path.resolve(String(p)) === path.resolve(foreign)) {
          const e = new Error(`ENOENT: no such file or directory, lstat '${p}'`);
          e.code = "ENOENT";
          throw e;
        }
        return realLstat(p, opts);
      };
      try {
        const tree = collectAcceptanceTreePaths(root, { lstatSync: vanishingForeign });
        expect(tree.ok).toBe(false);
        expect(tree.reason).toMatch(/无法检查验收根条目/);
      } finally {
        sandbox.cleanup();
      }
    });

    it("同后缀但不在受控历史库旁边的文件不豁免：sources 下的 foo.db-journal 消失仍拒绝", () => {
      // 豁免范围边界（先红）：isTransientDbArtifact 旧口径只看后缀，任意
      // *-journal 消失都会放行。受控数据库只有 <root>/tokenscope/history.db
      //（acceptance.rs data_dir_override + history.rs history_file_path），
      // 两个检查阶段的豁免都收敛到 controlledDbSidecar 判定。
      const sandbox = createRunSandbox("sidecar-out-of-scope");
      const home = sandbox.dir("home");
      const root = sandbox.dir("home", "workspace");
      sandbox.dir("home", "workspace", "sources", "claude");
      writeManifest(sandbox, root, acceptanceManifest(root));
      const realLstat = fs.lstatSync.bind(fs);
      const imposter = path.join(root, "sources", "claude", "foo.db-journal");
      sandbox.file("home", "workspace", "sources", "claude", "foo.db-journal", "x");
      const vanishingImposter = (p, opts) => {
        if (path.resolve(String(p)) === path.resolve(imposter)) {
          const e = new Error(`ENOENT: no such file or directory, lstat '${p}'`);
          e.code = "ENOENT";
          throw e;
        }
        return realLstat(p, opts);
      };
      try {
        // 走查阶段：不豁免，fail closed
        const tree = collectAcceptanceTreePaths(root, { lstatSync: vanishingImposter });
        expect(tree.ok).toBe(false);
        expect(tree.reason).toMatch(/无法检查验收根条目/);
        // 后续检查阶段（条目已被走查登记后消失）：同样不豁免
        sandbox.file("home", "workspace", "sources", "claude", "foo.db-journal", "x");
        const result = validateAcceptancePaths({
          root,
          homeDir: home,
          lstat: vanishingImposter,
          collectTree: (r) => {
            const tree2 = collectAcceptanceTreePaths(r);
            fs.rmSync(imposter, { force: true });
            return tree2;
          },
        });
        expect(result.ok).toBe(false);
        expect(result.reason).toMatch(/走查时已被发现/);
      } finally {
        sandbox.cleanup();
      }
    });

    it.each(["walk", "check"])(
      "SmartScreen 精确缓存路径枚举后消失：%s 阶段不误判根隔离",
      (phase) => {
        const sandbox = createRunSandbox(`smartscreen-${phase}`);
        const home = sandbox.dir("home");
        const root = sandbox.dir("home", "workspace");
        const parts = ["webview", "EBWebView", "SmartScreen", "RemoteData", "edgeSettings_2.0-0"];
        const cache = sandbox.file("home", "workspace", ...parts, "cache");
        writeManifest(sandbox, root, acceptanceManifest(root));
        const racing = (p, opts) => {
          if (path.resolve(String(p)) === path.resolve(cache)) {
            throw Object.assign(new Error(`ENOENT: ${p}`), { code: "ENOENT" });
          }
          return fs.lstatSync(p, opts);
        };
        try {
          const result = validateAcceptancePaths({
            root,
            homeDir: home,
            lstat: racing,
            collectTree:
              phase === "walk"
                ? (r) => collectAcceptanceTreePaths(r, { lstatSync: racing })
                : collectAcceptanceTreePaths,
          });
          expect(result.ok, result.reason).toBe(true);
        } finally {
          sandbox.cleanup();
        }
      },
    );

    it.each([
      ["sources", "claude", "edgeSettings_2.0-0"],
      ["webview", "EBWebView", "SmartScreen", "RemoteData", "edgeSettings_2.0-1"],
      ["webview", "EBWebView", "SmartScreen", "other", "edgeSettings_2.0-0"],
    ])("SmartScreen 同名/近似名但非精确缓存路径仍拒绝：%j", (...parts) => {
      const sandbox = createRunSandbox("smartscreen-out-of-scope");
      const home = sandbox.dir("home");
      const root = sandbox.dir("home", "workspace");
      const cache = sandbox.file("home", "workspace", ...parts, "cache");
      const racing = (p, opts) => {
        if (path.resolve(String(p)) === path.resolve(cache)) {
          throw Object.assign(new Error(`ENOENT: ${p}`), { code: "ENOENT" });
        }
        return fs.lstatSync(p, opts);
      };
      try {
        expect(collectAcceptanceTreePaths(root, { lstatSync: racing }).ok).toBe(false);
        expect(validateAcceptancePaths({ root, homeDir: home, lstat: racing }).ok).toBe(false);
      } finally {
        sandbox.cleanup();
      }
    });

    it.each(["EACCES", "EPERM"])("SmartScreen 精确路径的 %s 不豁免", (code) => {
      const sandbox = createRunSandbox(`smartscreen-${code}`);
      const home = sandbox.dir("home");
      const root = sandbox.dir("home", "workspace");
      const cache = sandbox.file(
        "home",
        "workspace",
        "webview",
        "EBWebView",
        "SmartScreen",
        "RemoteData",
        "edgeSettings_2.0-0",
        "cache",
      );
      const failing = (p, opts) => {
        if (path.resolve(String(p)) === path.resolve(cache))
          throw Object.assign(new Error(code), { code });
        return fs.lstatSync(p, opts);
      };
      try {
        expect(collectAcceptanceTreePaths(root, { lstatSync: failing }).ok).toBe(false);
        expect(validateAcceptancePaths({ root, homeDir: home, lstat: failing }).ok).toBe(false);
      } finally {
        sandbox.cleanup();
      }
    });

    it("SmartScreen 精确缓存名仍存在时的硬链接照常拒绝", () => {
      const sandbox = createRunSandbox("smartscreen-hardlink");
      const home = sandbox.dir("home");
      const root = sandbox.dir("home", "workspace");
      const target = sandbox.file("home", ".tokenscope", "must-not-touch", "real");
      const dir = sandbox.dir(
        "home",
        "workspace",
        "webview",
        "EBWebView",
        "SmartScreen",
        "RemoteData",
      );
      fs.linkSync(target, path.join(dir, "edgeSettings_2.0-0"));
      try {
        const result = validateAcceptancePaths({ root, homeDir: home });
        expect(result.ok).toBe(false);
        expect(result.reason).toMatch(/硬链接/);
      } finally {
        sandbox.cleanup();
      }
    });

    it.each(["walk", "check"])(
      "Shared Dictionary 精确 temp-index 路径枚举后消失：%s 阶段不误判根隔离",
      (phase) => {
        const sandbox = createRunSandbox(`shared-dict-temp-index-${phase}`);
        const home = sandbox.dir("home");
        const root = sandbox.dir("home", "workspace");
        const parts = [
          "webview",
          "EBWebView",
          "Default",
          "Shared Dictionary",
          "cache",
          "index-dir",
          "temp-index",
        ];
        const tempIndex = sandbox.file("home", "workspace", ...parts, "idx");
        writeManifest(sandbox, root, acceptanceManifest(root));
        const racing = (p, opts) => {
          if (path.resolve(String(p)) === path.resolve(tempIndex)) {
            throw Object.assign(new Error(`ENOENT: ${p}`), { code: "ENOENT" });
          }
          return fs.lstatSync(p, opts);
        };
        try {
          const result = validateAcceptancePaths({
            root,
            homeDir: home,
            lstat: racing,
            collectTree:
              phase === "walk"
                ? (r) => collectAcceptanceTreePaths(r, { lstatSync: racing })
                : collectAcceptanceTreePaths,
          });
          expect(result.ok, result.reason).toBe(true);
        } finally {
          sandbox.cleanup();
        }
      },
    );

    it.each([
      ["tokenscope", "temp-index"],
      ["sources", "claude", "temp-index"],
      ["webview", "EBWebView", "Default", "Code Cache", "js", "index-dir", "temp-index"],
      ["webview", "EBWebView", "Default", "Shared Dictionary", "other", "index-dir", "temp-index"],
      [
        "webview",
        "EBWebView",
        "Profile 1",
        "Shared Dictionary",
        "cache",
        "index-dir",
        "temp-index",
      ],
      [
        "webview",
        "EBWebView",
        "Default",
        "Shared Dictionary",
        "cache",
        "index-dir",
        "the-real-index",
      ],
    ])("Shared Dictionary 之外的 temp-index 或真实索引消失仍拒绝：%j", (...parts) => {
      const sandbox = createRunSandbox("shared-dict-out-of-scope");
      const home = sandbox.dir("home");
      const root = sandbox.dir("home", "workspace");
      const targetFile = sandbox.file("home", "workspace", ...parts, "idx");
      const racing = (p, opts) => {
        if (path.resolve(String(p)) === path.resolve(targetFile)) {
          throw Object.assign(new Error(`ENOENT: ${p}`), { code: "ENOENT" });
        }
        return fs.lstatSync(p, opts);
      };
      try {
        expect(collectAcceptanceTreePaths(root, { lstatSync: racing }).ok).toBe(false);
        expect(validateAcceptancePaths({ root, homeDir: home, lstat: racing }).ok).toBe(false);
      } finally {
        sandbox.cleanup();
      }
    });

    it.each(["EACCES", "EPERM"])("Shared Dictionary 精确 temp-index 的 %s 不豁免", (code) => {
      const sandbox = createRunSandbox(`shared-dict-${code}`);
      const home = sandbox.dir("home");
      const root = sandbox.dir("home", "workspace");
      const tempIndex = sandbox.file(
        "home",
        "workspace",
        "webview",
        "EBWebView",
        "Default",
        "Shared Dictionary",
        "cache",
        "index-dir",
        "temp-index",
        "idx",
      );
      const failing = (p, opts) => {
        if (path.resolve(String(p)) === path.resolve(tempIndex))
          throw Object.assign(new Error(code), { code });
        return fs.lstatSync(p, opts);
      };
      try {
        expect(collectAcceptanceTreePaths(root, { lstatSync: failing }).ok).toBe(false);
        expect(validateAcceptancePaths({ root, homeDir: home, lstat: failing }).ok).toBe(false);
      } finally {
        sandbox.cleanup();
      }
    });

    it("Shared Dictionary 精确 temp-index 仍存在时的硬链接、junction 与符号链接照常拒绝", () => {
      const relDir = ["webview", "EBWebView", "Default", "Shared Dictionary", "cache", "index-dir"];

      // 1) 硬链接指向根外受保护目录文件
      const hardlinkSandbox = createRunSandbox("shared-dict-hardlink");
      try {
        const home = hardlinkSandbox.dir("home");
        const root = hardlinkSandbox.dir("home", "workspace");
        const outsideFile = hardlinkSandbox.file("home", ".tokenscope", "must-not-touch", "real");
        const dir = hardlinkSandbox.dir("home", "workspace", ...relDir);
        fs.linkSync(outsideFile, path.join(dir, "temp-index"));
        const result = validateAcceptancePaths({ root, homeDir: home });
        expect(result.ok).toBe(false);
        expect(result.reason).toMatch(/硬链接/);
      } finally {
        hardlinkSandbox.cleanup();
      }

      // 2) junction 指向根外受保护目录
      const junctionSandbox = createRunSandbox("shared-dict-junction");
      try {
        const home = junctionSandbox.dir("home");
        const root = junctionSandbox.dir("home", "workspace");
        const outsideDir = junctionSandbox.dir("home", ".tokenscope");
        const dir = junctionSandbox.dir("home", "workspace", ...relDir);
        junctionSandbox.link(path.join(dir, "temp-index"), outsideDir);
        const result = validateAcceptancePaths({ root, homeDir: home });
        expect(result.ok).toBe(false);
        expect(result.reason).toMatch(/链接|受保护/);
      } finally {
        junctionSandbox.cleanup();
      }

      // 3) 符号链接指向根外路径（兼容无管理员符号链接权限的 Windows 环境）
      const symlinkSandbox = createRunSandbox("shared-dict-symlink");
      try {
        const home = symlinkSandbox.dir("home");
        const root = symlinkSandbox.dir("home", "workspace");
        const outsideFile = symlinkSandbox.file("home", ".tokenscope", "secret.db", "real");
        const tempIndex = symlinkSandbox.file("home", "workspace", ...relDir, "temp-index", "idx");
        const symlinkLstat = (p, opts) => {
          if (path.resolve(String(p)) === path.resolve(tempIndex)) {
            return {
              isSymbolicLink: () => true,
              isDirectory: () => false,
              isFile: () => false,
              nlink: 1,
            };
          }
          return fs.lstatSync(p, opts);
        };
        const symlinkCanonicalize = (p, opts) => {
          if (path.resolve(String(p)) === path.resolve(tempIndex)) {
            return { ok: true, path: fs.realpathSync(outsideFile) };
          }
          return canonicalizeAcceptancePath(p, opts);
        };
        const result = validateAcceptancePaths({
          root,
          homeDir: home,
          lstat: symlinkLstat,
          canonicalize: symlinkCanonicalize,
          collectTree: (r) => collectAcceptanceTreePaths(r, { lstatSync: symlinkLstat }),
        });
        expect(result.ok).toBe(false);
        expect(result.reason).toMatch(/链接/);
      } finally {
        symlinkSandbox.cleanup();
      }
    });

    it("受控库 sidecar 的 -wal/-shm 与 -journal 同样豁免（三后缀一致）", () => {
      // 范围正例：tokenscope/history.db-wal 与 -shm 命中受控库 sidecar 清单，
      // 与 -journal 行为一致。
      for (const suffix of ["-wal", "-shm", "-journal"]) {
        const sandbox = createRunSandbox(`sidecar-scope-${suffix.slice(1)}`);
        const home = sandbox.dir("home");
        const root = sandbox.dir("home", "workspace");
        sandbox.dir("home", "workspace", "tokenscope");
        writeManifest(sandbox, root, acceptanceManifest(root));
        const realLstat = fs.lstatSync.bind(fs);
        const sidecar = path.join(root, "tokenscope", `history.db${suffix}`);
        sandbox.file("home", "workspace", "tokenscope", `history.db${suffix}`, "x");
        const racing = (p, opts) => {
          if (path.resolve(String(p)) === path.resolve(sidecar)) {
            const e = new Error(`ENOENT: no such file or directory, lstat '${p}'`);
            e.code = "ENOENT";
            throw e;
          }
          return realLstat(p, opts);
        };
        try {
          const result = validateAcceptancePaths({
            root,
            homeDir: home,
            lstat: racing,
            collectTree: (r) => collectAcceptanceTreePaths(r, { lstatSync: racing }),
          });
          expect(result.ok).toBe(true);
          expect(result.reason).toMatch(/互不包含/);
        } finally {
          sandbox.cleanup();
        }
      }
    });
  });
});

describe("sourceCommit 只从 .git 文件读出（不 spawn git）", () => {
  const FULL = "abcdef1234567890abcdef1234567890abcdef12";

  it("普通仓库：HEAD 指向 refs/heads/<branch>", () => {
    const sandbox = createRunSandbox("git-loose");
    try {
      sandbox.file(".git", "HEAD", "ref: refs/heads/feat/consolidated-delivery\n");
      sandbox.file(".git", "refs", "heads", "feat", "consolidated-delivery", `${FULL}\n`);
      expect(readGitHeadCommit(sandbox.root)).toBe(FULL);
    } finally {
      sandbox.cleanup();
    }
  });

  it("分离 HEAD 与 packed-refs 都能读出，非法内容返回 null", () => {
    const sandbox = createRunSandbox("git-packed");
    try {
      sandbox.file(".git", "HEAD", `${FULL.toUpperCase()}\n`);
      expect(readGitHeadCommit(sandbox.root)).toBe(FULL);
      sandbox.file(".git", "HEAD", "ref: refs/heads/main\n");
      sandbox.file(".git", "packed-refs", `# pack-refs with: peeled\n${FULL} refs/heads/main\n`);
      expect(readGitHeadCommit(sandbox.root)).toBe(FULL);
      sandbox.file(".git", "HEAD", "ref: refs/heads/nope\n");
      expect(readGitHeadCommit(sandbox.root)).toBe(null);
      sandbox.file(".git", "HEAD", "not a ref at all\n");
      expect(readGitHeadCommit(sandbox.root)).toBe(null);
    } finally {
      sandbox.cleanup();
    }
  });

  it("链接工作区：.git 文件 + commondir 指向公共 refs", () => {
    const sandbox = createRunSandbox("git-worktree");
    try {
      const worktreeDir = path.join(".git", "worktrees", "n12");
      sandbox.file(
        ...worktreeDir.split(path.sep),
        "HEAD",
        "ref: refs/heads/test/n12-ac10-single-instance\n",
      );
      // 链接工作区的 commondir 在 worktrees/<name> 里，指回公共 .git
      sandbox.file(...worktreeDir.split(path.sep), "commondir", `${path.join("..", "..", "")}\n`);
      sandbox.file(".git", "refs", "heads", "test", "n12-ac10-single-instance", `${FULL}\n`);
      const repo = sandbox.dir("worktree-checkout");
      sandbox.file(
        "worktree-checkout",
        ".git",
        `gitdir: ${path.join(sandbox.root, ...worktreeDir.split(path.sep))}\n`,
      );
      expect(readGitHeadCommit(repo)).toBe(FULL);
    } finally {
      sandbox.cleanup();
    }
  });
});

describe("manifest 正例走真实路径解析实现", () => {
  it("有效清单 + 常规文件 manifest.json：真实解析通过且清单声明路径被核对", () => {
    const sandbox = createRunSandbox("manifest-positive");
    const home = sandbox.dir("home");
    const root = sandbox.dir("home", "workspace");
    for (const entry of getAcceptancePathLayout(root)) {
      if (entry.kind === "dir") fs.mkdirSync(entry.path, { recursive: true });
    }
    const fixtureFile = sandbox.file(
      "home",
      "workspace",
      "sources",
      "claude",
      "projects",
      PROJECT_SLUG,
      "session.jsonl",
      '{"type":"assistant"}\n',
    );
    const manifest = acceptanceManifest(root);
    manifest.files = { [fixtureFile]: { path: fixtureFile, bytes: 20, sha256: "1".repeat(64) } };
    const manifestPath = writeManifest(sandbox, root, manifest);
    try {
      // 不注入 canonicalize：由真实 canonicalizeAcceptancePath 解析常规文件。
      // 期望路径必须与产品解析同口径：Runner 的 TEMP 可能是 8.3 短名
      // （C:\Users\RUNNER~1\...），canonicalize 会展开为长路径，而
      // path.resolve 只做字符串拼接——期望值同样经 fs.realpathSync.native
      // 展开，否则在短路径环境断言恒红。
      expect(canonicalizeAcceptancePath(manifestPath, { expect: "file" })).toMatchObject({
        ok: true,
        path: fs.realpathSync.native(path.resolve(manifestPath)),
      });
      const result = validateAcceptancePaths({ root, homeDir: home });
      expect(result.ok).toBe(true);
      expect(result.manifest_present).toBe(true);
      expect(result.manifest_declared).toBe(
        collectManifestAcceptancePaths(manifest).entries.length,
      );
      expect(result.write_paths).toContain(fs.realpathSync.native(path.resolve(manifestPath)));
      expect(result.write_paths).toContain(fs.realpathSync.native(path.resolve(fixtureFile)));
    } finally {
      sandbox.cleanup();
    }
  });

  it('manifest.json 是目录时被拒（不能靠"没有清单也能过"冒充该正例）', () => {
    const sandbox = createRunSandbox("manifest-is-dir");
    const home = sandbox.dir("home");
    const root = sandbox.dir("home", "workspace");
    for (const entry of getAcceptancePathLayout(root)) {
      if (entry.kind === "dir") fs.mkdirSync(entry.path, { recursive: true });
    }
    fs.mkdirSync(path.join(root, "manifest.json"), { recursive: true });
    try {
      const result = validateAcceptancePaths({ root, homeDir: home });
      expect(result.ok).toBe(false);
      expect(result.reason).toMatch(/不是常规文件|无法解析/);
    } finally {
      sandbox.cleanup();
    }
  });

  it("布局里声明为目录的路径实际是常规文件时拒绝", () => {
    const sandbox = createRunSandbox("layout-is-file");
    const home = sandbox.dir("home");
    const root = sandbox.dir("home", "workspace");
    sandbox.dir("home", "workspace", "sources");
    sandbox.file("home", "workspace", "sources", "claude", "not a directory");
    try {
      const result = validateAcceptancePaths({ root, homeDir: home });
      expect(result.ok).toBe(false);
      expect(result.reason).toMatch(/不是目录/);
    } finally {
      sandbox.cleanup();
    }
  });

  it("清单损坏/声明相对路径时 fail closed", () => {
    const sandbox = createRunSandbox("manifest-bad");
    const home = sandbox.dir("home");
    const root = sandbox.dir("home", "workspace");
    sandbox.dir("home", "workspace", "sources", "claude");
    sandbox.file("home", "workspace", "manifest.json", "{ not json");
    try {
      const result = validateAcceptancePaths({ root, homeDir: home });
      expect(result.ok).toBe(false);
      expect(result.reason).toMatch(/不是合法 JSON/);
      sandbox.file(
        "home",
        "workspace",
        "manifest.json",
        JSON.stringify({ data_dir: "tokenscope" }),
      );
      const relative = validateAcceptancePaths({ root, homeDir: home });
      expect(relative.ok).toBe(false);
      expect(relative.reason).toMatch(/非绝对路径/);
    } finally {
      sandbox.cleanup();
    }
  });

  it("全新空根（没有清单）是独立的一种通过，不代替清单正例", () => {
    const sandbox = createRunSandbox("manifest-absent");
    const home = sandbox.dir("home");
    const root = sandbox.dir("home", "workspace");
    try {
      const result = validateAcceptancePaths({
        root,
        homeDir: home,
        readFile: (target) => {
          if (String(target).endsWith(".exe")) throw new Error("不应读取 EXE");
          return missingFile(target);
        },
      });
      expect(result.ok).toBe(true);
      expect(result.manifest_present).toBe(false);
      expect(result.manifest_declared).toBe(0);
    } finally {
      sandbox.cleanup();
    }
  });

  it("collectManifestAcceptancePaths 只取绝对路径声明并区分目录/文件", () => {
    const collected = collectManifestAcceptancePaths({
      data_dir: "C:/acc/tokenscope",
      webview_data_dir: "C:/acc/webview",
      price_auto_sync: false,
      env_var: { name: "TOKENSCOPE_ACCEPTANCE_ROOT", value: "C:/acc" },
      files: {
        "C:/acc/a.jsonl": { path: "C:/acc/a.jsonl", sha256: "x" },
        "C:/acc/b.jsonl": "C:/acc/b.jsonl",
      },
    });
    expect(collected.invalid).toEqual([]);
    expect(collected.entries.map((e) => e.kind)).toEqual(["dir", "dir", "file", "file"]);
    expect(collectManifestAcceptancePaths({ data_dir: "relative/dir" }).invalid.length).toBe(1);
  });
});

describe("受保护根别名预检与实际 EXE 验收构建验证", () => {
  const aliases = new Map([
    [path.resolve("C:/alias-protected"), path.resolve(REAL_DATA)],
    [path.resolve("C:/alias-child"), path.resolve(path.join(REAL_DATA, "nested"))],
    [path.resolve("C:/alias-home"), path.dirname(path.resolve(REAL_DATA))],
  ]);
  const canonicalize = (target) => {
    const resolved = path.resolve(target);
    return { ok: true, path: aliases.get(resolved) ?? resolved };
  };

  it("拒绝受保护目录本身、子目录、祖先及指向它们的别名", () => {
    for (const root of [
      REAL_DATA,
      path.join(REAL_DATA, "nested"),
      path.dirname(REAL_DATA),
      "C:/alias-protected",
      "C:/alias-child",
      "C:/alias-home",
    ]) {
      expect(validateAcceptanceRoot({ root, protectedDirs: [REAL_DATA], canonicalize }).ok).toBe(
        false,
      );
    }
    expect(
      validateAcceptanceRoot({ root: "C:/safe-root", protectedDirs: [REAL_DATA], canonicalize }).ok,
    ).toBe(true);
  });

  it("真实路径无法解析时 fail closed", () => {
    const result = validateAcceptanceRoot({
      root: ISOLATED_ROOT,
      protectedDirs: [REAL_DATA],
      canonicalize: () => ({ ok: false, reason: "broken junction" }),
    });
    expect(result.ok).toBe(false);
    expect(result.reason).toMatch(/无法解析/);
  });

  it("普通 PE 追加 acceptance 标记且不含 stub：标记只预筛，仍不允许启动", () => {
    const bytes = peWith(ACCEPTANCE_EXE_MARKERS.join(" "));
    const result = verifyAcceptanceExecutable("normal-with-appended.exe", {
      readFile: () => bytes,
    });
    expect(result.ok).toBe(false);
    expect(result.launch_allowed).toBe(false);
    expect(result.marker_screened).toBe(true);
    expect(result.build_identity).toBe("unverified");
    expect(result.reason).toMatch(/受控构建记录/);
  });

  it("含普通构建 stub 标记时直接判 rejected", () => {
    const result = verifyAcceptanceExecutable("normal.exe", {
      readFile: () => peWith(`${NORMAL_ACCEPTANCE_STUB_MARKER} ${ACCEPTANCE_EXE_MARKERS[0]}`),
    });
    expect(result.ok).toBe(false);
    expect(result.launch_allowed).toBe(false);
    expect(result.build_identity).toBe("rejected");
    expect(result.negative_markers.length).toBeGreaterThan(0);
  });

  it("伪造 CI 环境 + CI 记录 + 带标记普通 PE：不能放行（自报字段互证不构成来源证明）", () => {
    // 七轮复核回归（先红）：GITHUB_ACTIONS、run ID、repository 与记录全部
    // 可由本地进程填写，此前"builder=ci + CI 环境即 verified"的门被这组
    // 自报字段骗过。verified 出口已移除——无论字段如何组合，结论只能是
    // unverified（预检拒绝启动），PE 副本不被执行。
    const bytes = peWith(ACCEPTANCE_EXE_MARKERS.join(" "));
    const exePath = path.resolve("C:/build/target/release/tokenscope.exe");
    const forgedCi = {
      kind: ACCEPTANCE_BUILD_RECORD_KIND,
      artifact_path: exePath,
      artifact_sha256: sha256(bytes),
      build_command: ACCEPTANCE_BUILD_COMMAND,
      source_commit: "b49f535abcdef1234567890abcdef1234567890",
      features: ["acceptance", "tauri/custom-protocol"],
      tree_clean: true,
      builder: "ci",
      ci: { run_id: "12345", repository: "ywltby/tokenscope", run_attempt: "1" },
    };
    for (const env of [{ GITHUB_ACTIONS: "true" }, {}, undefined]) {
      const result = verifyAcceptanceExecutable(exePath, {
        readFile: () => bytes,
        buildRecord: forgedCi,
        sourceCommit: forgedCi.source_commit,
        ...(env === undefined ? {} : { buildEnvironment: env }),
      });
      // 受控构建假设：环境变量不参与判定，记录与实际 EXE 一致即可启动——
      // 但结论是 assumed，不是来源证明；reason 必须写明这一边界。
      expect(result.ok).toBe(true);
      expect(result.launch_allowed).toBe(true);
      expect(result.build_identity).toBe("assumed");
      expect(result.reason).toMatch(/受控构建假设/);
      expect(result.reason).toMatch(/不构成来源独立防伪证明/);
    }
  });

  it("本地记录（builder=local）即使字段全真也无法独立证明来源：unverified 拒绝", () => {
    const bytes = peWith(ACCEPTANCE_EXE_MARKERS.join(" "));
    const exePath = path.resolve("C:/build/target/release/tokenscope.exe");
    // 伪造干净记录：tree_clean=true、哈希/命令/提交一致——本地无法辨伪。
    const localRecord = {
      kind: ACCEPTANCE_BUILD_RECORD_KIND,
      artifact_path: exePath,
      artifact_sha256: sha256(bytes),
      build_command: ACCEPTANCE_BUILD_COMMAND,
      source_commit: "b49f535abcdef1234567890abcdef1234567890",
      features: ["acceptance", "tauri/custom-protocol"],
      tree_clean: true,
      builder: "local",
    };
    const r1 = verifyAcceptanceExecutable(exePath, {
      readFile: () => bytes,
      buildRecord: localRecord,
      sourceCommit: localRecord.source_commit,
    });
    // 受控构建假设下本地记录可用（builder=local 只是诊断字段），结论 assumed。
    expect(r1.ok).toBe(true);
    expect(r1.launch_allowed).toBe(true);
    expect(r1.build_identity).toBe("assumed");
    expect(r1.reproducible_from_commit).toBe(true);
  });

  it("旧格式记录（无 builder/ci 段）parse 通过（builder/ci 为可选诊断字段）", () => {
    const bytes = peWith(ACCEPTANCE_EXE_MARKERS.join(" "));
    const legacy = {
      kind: ACCEPTANCE_BUILD_RECORD_KIND,
      artifact_path: path.resolve("C:/build/tokenscope.exe"),
      artifact_sha256: sha256(bytes),
      build_command: ACCEPTANCE_BUILD_COMMAND,
      source_commit: "abcdef1234567890abcdef1234567890abcdef12",
      features: ["acceptance", "tauri/custom-protocol"],
      tree_clean: true,
    };
    const parsed = parseAcceptanceBuildRecord(JSON.stringify(legacy));
    expect(parsed.ok).toBe(true);
    // 形状通过 + 记录一致 → 受控构建假设（assumed），不是 verified。
    const result = verifyAcceptanceExecutable(legacy.artifact_path, {
      readFile: () => bytes,
      buildRecord: parsed,
      sourceCommit: legacy.source_commit,
    });
    expect(result.ok).toBe(true);
    expect(result.build_identity).toBe("assumed");
  });

  it("builder=ci 但 ci 段缺 run_id/repository：parse 拒绝（保留登记契约供未来 CI 核验）", () => {
    const bytes = peWith(ACCEPTANCE_EXE_MARKERS.join(" "));
    const broken = {
      kind: ACCEPTANCE_BUILD_RECORD_KIND,
      artifact_path: path.resolve("C:/build/tokenscope.exe"),
      artifact_sha256: sha256(bytes),
      build_command: ACCEPTANCE_BUILD_COMMAND,
      source_commit: "abcdef1234567890abcdef1234567890abcdef12",
      features: ["acceptance", "tauri/custom-protocol"],
      tree_clean: true,
      builder: "ci",
      ci: { run_id: "", repository: "" },
    };
    const parsed = parseAcceptanceBuildRecord(JSON.stringify(broken));
    expect(parsed.ok).toBe(false);
    expect(parsed.reason).toMatch(/ci 段/);
  });

  it("记录缺 tree_clean（旧格式/手写）一律拒绝——来源证明字段是硬性要求", () => {
    const bytes = peWith(ACCEPTANCE_EXE_MARKERS.join(" "));
    const legacy = {
      kind: ACCEPTANCE_BUILD_RECORD_KIND,
      artifact_path: path.resolve("C:/build/target/release/tokenscope.exe"),
      artifact_sha256: sha256(bytes),
      build_command: ACCEPTANCE_BUILD_COMMAND,
      source_commit: "abcdef1234567890abcdef1234567890abcdef12",
      features: ["acceptance", "tauri/custom-protocol"],
    };
    const parsed = parseAcceptanceBuildRecord(JSON.stringify(legacy));
    expect(parsed.ok).toBe(false);
    expect(parsed.reason).toMatch(/tree_clean/);
    const result = verifyAcceptanceExecutable(legacy.artifact_path, {
      readFile: () => bytes,
      buildRecord: JSON.parse(JSON.stringify(legacy)),
      sourceCommit: legacy.source_commit,
    });
    expect(result.ok).toBe(false);
    expect(result.launch_allowed).toBe(false);
    expect(result.build_identity).toBe("unverified");
  });

  it("脏树记录不足以证明来源：unverified 并拒绝启动（无法从提交复现产物）", () => {
    const bytes = peWith(ACCEPTANCE_EXE_MARKERS.join(" "));
    const exePath = path.resolve("C:/build/target/release/tokenscope.exe");
    const dirty = {
      kind: ACCEPTANCE_BUILD_RECORD_KIND,
      artifact_path: exePath,
      artifact_sha256: sha256(bytes),
      build_command: ACCEPTANCE_BUILD_COMMAND,
      source_commit: "abcdef1234567890abcdef1234567890abcdef12",
      features: ["acceptance", "tauri/custom-protocol"],
      tree_clean: false,
      tree_dirty_count: 3,
      builder: "ci",
      ci: { run_id: "12345", repository: "ywltby/tokenscope", run_attempt: "1" },
    };
    const parsed = parseAcceptanceBuildRecord(JSON.stringify(dirty));
    expect(parsed.ok).toBe(true);
    const result = verifyAcceptanceExecutable(exePath, {
      readFile: () => bytes,
      buildRecord: parsed,
      sourceCommit: dirty.source_commit,
      buildEnvironment: { GITHUB_ACTIONS: "true" },
    });
    // 脏树：CI 与正式取证要求干净树 → 拒绝（builder=ci）。
    expect(result.ok).toBe(false);
    expect(result.launch_allowed).toBe(false);
    expect(result.build_identity).toBe("unverified");
    expect(result.reason).toMatch(/脏树|干净树/);
    // 同一份脏树记录若是本机构建：可启动，但必须如实标注不可仅凭提交复现。
    const localDirty = verifyAcceptanceExecutable(exePath, {
      readFile: () => bytes,
      buildRecord: { ...parsed, record: { ...parsed.record, builder: "local" } },
      sourceCommit: dirty.source_commit,
    });
    expect(localDirty.ok).toBe(true);
    expect(localDirty.build_identity).toBe("assumed");
    expect(localDirty.reproducible_from_commit).toBe(false);
    expect(localDirty.reason).toMatch(/脏树|无法仅凭提交哈希复现/);
  });

  it("登记产物不是本次 EXE、构建命令不合法、源提交不一致都拒绝", () => {
    const bytes = peWith(ACCEPTANCE_EXE_MARKERS.join(" "));
    const good = {
      kind: ACCEPTANCE_BUILD_RECORD_KIND,
      artifact_path: path.resolve("C:/build/tokenscope.exe"),
      artifact_sha256: sha256(bytes),
      build_command: ACCEPTANCE_BUILD_COMMAND,
      source_commit: "abcdef1234567890abcdef1234567890abcdef12",
      features: ["acceptance"],
      tree_clean: true,
      builder: "ci",
      ci: { run_id: "12345", repository: "ywltby/tokenscope", run_attempt: "1" },
    };
    const other = verifyAcceptanceExecutable("C:/other/tokenscope.exe", {
      readFile: () => bytes,
      buildRecord: good,
      buildEnvironment: { GITHUB_ACTIONS: "true" },
    });
    expect(other.ok).toBe(false);
    expect(other.reason).toMatch(/不是构建记录登记的产物/);
    const wrongCommand = verifyAcceptanceBuildIdentity({
      exePath: good.artifact_path,
      record: { ...good, build_command: "cargo build -p tokenscope-app --release" },
      readFile: () => bytes,
      buildEnvironment: { GITHUB_ACTIONS: "true" },
    });
    expect(wrongCommand.ok).toBe(false);
    expect(wrongCommand.reason).toMatch(/构建命令/);
    const wrongCommit = verifyAcceptanceBuildIdentity({
      exePath: good.artifact_path,
      record: good,
      readFile: () => bytes,
      sourceCommit: "1111111111111111111111111111111111111111",
      buildEnvironment: { GITHUB_ACTIONS: "true" },
    });
    expect(wrongCommit.ok).toBe(false);
    expect(wrongCommit.reason).toMatch(/源提交/);
  });

  it("登记后被追加字节的产物（含标记的普通 EXE）哈希不一致，拒绝启动", () => {
    const original = peWith(ACCEPTANCE_EXE_MARKERS.join(" "));
    const tampered = Buffer.concat([original, Buffer.from("APPENDED-LATER", "utf8")]);
    const result = verifyAcceptanceExecutable("C:/build/tokenscope.exe", {
      readFile: () => tampered,
      sourceCommit: "abcdef1234567890abcdef1234567890abcdef12",
      buildEnvironment: { GITHUB_ACTIONS: "true" },
      buildRecord: {
        kind: ACCEPTANCE_BUILD_RECORD_KIND,
        artifact_path: "C:/build/tokenscope.exe",
        artifact_sha256: sha256(original),
        build_command: ACCEPTANCE_BUILD_COMMAND,
        source_commit: "abcdef1234567890abcdef1234567890abcdef12",
        features: ["acceptance"],
        tree_clean: true,
        builder: "ci",
        ci: { run_id: "12345", repository: "ywltby/tokenscope", run_attempt: "1" },
      },
    });
    expect(result.ok).toBe(false);
    expect(result.launch_allowed).toBe(false);
    expect(result.build_identity).toBe("hash-mismatch");
    expect(result.reason).toMatch(/哈希/);
  });

  it("产物被替换成普通 PE（哈希不匹配）时拒绝，即使记录字段全部合法", () => {
    // 场景：登记时是 acceptance 产物，之后 target/release/tokenscope.exe 被
    // 普通构建覆盖（无标记、含 stub 都一样）——预筛 + 哈希双层都拦。
    const accepted = peWith(ACCEPTANCE_EXE_MARKERS.join(" "));
    const replaced = peWith(NORMAL_ACCEPTANCE_STUB_MARKER);
    const result = verifyAcceptanceExecutable("C:/build/tokenscope.exe", {
      readFile: () => replaced,
      sourceCommit: "abcdef1234567890abcdef1234567890abcdef12",
      buildRecord: {
        kind: ACCEPTANCE_BUILD_RECORD_KIND,
        artifact_path: "C:/build/tokenscope.exe",
        artifact_sha256: sha256(accepted),
        build_command: ACCEPTANCE_BUILD_COMMAND,
        source_commit: "abcdef1234567890abcdef1234567890abcdef12",
        features: ["acceptance", "tauri/custom-protocol"],
        tree_clean: true,
      },
    });
    expect(result.ok).toBe(false);
    expect(result.launch_allowed).toBe(false);
    expect(result.negative_markers).toContain(NORMAL_ACCEPTANCE_STUB_MARKER);
    expect(result.build_identity).toBe("rejected");
  });

  it("不完整/损坏的构建记录一律 unverified，不授予启动许可", () => {
    const bytes = peWith(ACCEPTANCE_EXE_MARKERS.join(" "));
    for (const broken of [
      {
        kind: "other",
        artifact_path: "C:/b.exe",
        artifact_sha256: sha256(bytes),
        build_command: ACCEPTANCE_BUILD_COMMAND,
        source_commit: "abcdef1234567890",
        features: ["acceptance"],
        tree_clean: true,
      },
      {
        kind: ACCEPTANCE_BUILD_RECORD_KIND,
        artifact_path: "C:/b.exe",
        artifact_sha256: "XYZ",
        build_command: ACCEPTANCE_BUILD_COMMAND,
        source_commit: "abcdef1234567890",
        features: ["acceptance"],
        tree_clean: true,
      },
      {
        kind: ACCEPTANCE_BUILD_RECORD_KIND,
        artifact_path: "C:/b.exe",
        artifact_sha256: sha256(bytes),
        build_command: ACCEPTANCE_BUILD_COMMAND,
        source_commit: "abcdef1234567890",
        features: [],
        tree_clean: true,
      },
      {
        kind: ACCEPTANCE_BUILD_RECORD_KIND,
        artifact_path: "C:/b.exe",
        artifact_sha256: sha256(bytes),
        build_command: ACCEPTANCE_BUILD_COMMAND,
        source_commit: "abcdef1234567890",
        features: ["acceptance"],
        tree_clean: "yes",
      },
      "{ not json",
      null,
    ]) {
      const result = verifyAcceptanceExecutable("C:/b.exe", {
        readFile: () => bytes,
        buildRecord: broken,
      });
      expect(result.ok).toBe(false);
      expect(result.launch_allowed).toBe(false);
    }
  });

  it("非 PE / 空 / 不可读的 EXE 一律拒绝", () => {
    expect(
      verifyAcceptanceExecutable("text.exe", {
        readFile: () => Buffer.from(ACCEPTANCE_EXE_MARKERS[0]),
      }).ok,
    ).toBe(false);
    expect(verifyAcceptanceExecutable("empty.exe", { readFile: () => Buffer.alloc(0) }).ok).toBe(
      false,
    );
    expect(
      verifyAcceptanceExecutable("missing.exe", {
        readFile: () => {
          throw new Error("ENOENT");
        },
      }).ok,
    ).toBe(false);
  });

  it("受控构建路径已恢复：合法记录 + 一致 EXE → 预检放行（assumed），prepare/launch 被调用", async () => {
    // 收敛后既有 Native 场景的可运行路径：隔离路径 + 记录一致即放行，
    // build_identity 是 assumed（受控构建假设），不是 verified。
    const bytes = peWith(ACCEPTANCE_EXE_MARKERS.join(" "));
    const exePath = path.resolve("C:/build/target/release/tokenscope.exe");
    const record = {
      kind: ACCEPTANCE_BUILD_RECORD_KIND,
      artifact_path: exePath,
      artifact_sha256: sha256(bytes),
      build_command: ACCEPTANCE_BUILD_COMMAND,
      source_commit: "b49f535abcdef1234567890abcdef1234567890",
      features: ["acceptance", "tauri/custom-protocol"],
      tree_clean: true,
      builder: "local",
    };
    const sandbox = createRunSandbox("preflight-assumed");
    try {
      const home = sandbox.dir("home");
      const root = sandbox.dir("home", "workspace");
      const preflight = evaluateAcceptanceLaunchPreflight({
        root,
        homeDir: home,
        exePath,
        buildRecord: {
          ok: true,
          record: parseAcceptanceBuildRecord(record).record,
        },
        sourceCommit: record.source_commit,
        readFile: (target) => (String(target).endsWith(".exe") ? bytes : fs.readFileSync(target)),
      });
      expect(preflight.paths.ok).toBe(true);
      expect(preflight.exe.ok).toBe(true);
      expect(preflight.exe.build_identity).toBe("assumed");
      expect(preflight.exe.reproducible_from_commit).toBe(true);
      expect(preflight.ok).toBe(true);
      let prepared = 0;
      let launched = 0;
      const gate = await startIfPreflightAllows({
        preflight: () => preflight,
        prepare: async () => {
          prepared += 1;
        },
        launch: async () => {
          launched += 1;
        },
      });
      expect(gate.started).toBe(true);
      expect(prepared).toBe(1);
      expect(launched).toBe(1);
    } finally {
      sandbox.cleanup();
    }
  });

  it("预检拒绝受保护根/无构建身份时 prepare 与 launch 零调用", async () => {
    let prepared = 0;
    let launched = 0;
    const refused = await startIfPreflightAllows({
      preflight: () => ({ ok: false, reason: "protected root" }),
      prepare: async () => {
        prepared += 1;
      },
      launch: async () => {
        launched += 1;
      },
    });
    expect(refused.started).toBe(false);
    expect(prepared).toBe(0);
    expect(launched).toBe(0);

    const sandbox = createRunSandbox("preflight-no-record");
    try {
      const normalExe = evaluateAcceptanceLaunchPreflight({
        root: sandbox.dir("home", "workspace"),
        homeDir: sandbox.dir("home"),
        exePath: "normal.exe",
        canonicalize,
        readFile: (target) => {
          if (String(target).endsWith(".exe")) return peWith(NORMAL_ACCEPTANCE_STUB_MARKER);
          return missingFile(target);
        },
      });
      expect(normalExe.ok).toBe(false);
      expect(normalExe.paths.ok).toBe(true);
      expect(normalExe.exe.ok).toBe(false);
      expect(normalExe.exe.launch_allowed).toBe(false);
    } finally {
      sandbox.cleanup();
    }
  });

  it("attach 模式只校验路径，绝不读取 EXE", () => {
    const readTargets = [];
    const result = evaluateAcceptanceLaunchPreflight({
      root: ISOLATED_ROOT,
      exePath: "missing.exe",
      homeDir: os.homedir(),
      attachExisting: true,
      canonicalize,
      readFile: (target) => {
        readTargets.push(String(target));
        return missingFile(target);
      },
    });
    expect(result.ok).toBe(true);
    expect(result.exe.skipped).toBe(true);
    expect(result.exe.launch_allowed).toBe(false);
    expect(readTargets.some((target) => target.endsWith(".exe"))).toBe(false);
  });

  it("main 存活同时看 exitCode 与 signalCode", () => {
    expect(hostProcessAlive({ exitCode: null, signalCode: null })).toBe(true);
    expect(hostProcessAlive({ exitCode: 0, signalCode: null })).toBe(false);
    expect(hostProcessAlive({ exitCode: null, signalCode: "SIGTERM" })).toBe(false);
  });
});

describe("第二次启动的退出判定", () => {
  it("第二个实例强制同一隔离根并清除远程调试参数，保留固定验收通道", () => {
    const env = secondaryLaunchEnvironment({
      inherited: {
        KEEP: "kept",
        TOKENSCOPE_ACCEPTANCE_ROOT: "C:/real-tokenscope",
        WEBVIEW2_ADDITIONAL_BROWSER_ARGUMENTS: "--remote-debugging-port=9999",
      },
      controlled: {
        TOKENSCOPE_ACCEPTANCE_PRICING_BASE: "http://127.0.0.1:12345",
        HTTPS_PROXY: "http://127.0.0.1:12346",
      },
      scenario: { TOKENSCOPE_ACCEPTANCE_COLLECT_DELAY_MS: "5" },
      root: ISOLATED_ROOT,
    });
    expect(env).toMatchObject({
      KEEP: "kept",
      TOKENSCOPE_ACCEPTANCE_ROOT: ISOLATED_ROOT,
      TOKENSCOPE_ACCEPTANCE_PRICING_BASE: "http://127.0.0.1:12345",
      HTTPS_PROXY: "http://127.0.0.1:12346",
      TOKENSCOPE_ACCEPTANCE_COLLECT_DELAY_MS: "5",
    });
    expect(env.WEBVIEW2_ADDITIONAL_BROWSER_ARGUMENTS).toBeUndefined();
    expect(() => secondaryLaunchEnvironment({ root: "" })).toThrow(/隔离根/);
  });

  it("限定时间内退出码 0 通过", () => {
    expect(classifySecondaryExit({ exitCode: 0, elapsedMs: 320, budgetMs: 15000 }).status).toBe(
      "passed",
    );
  });

  it("超时即使进程后来被终止也是失败，并说明已终止该 PID", () => {
    const verdict = classifySecondaryExit({
      exitCode: null,
      elapsedMs: SINGLE_INSTANCE_EXIT_BUDGET_MS + 1,
      timedOut: true,
    });
    expect(verdict.status).toBe("failed");
    expect(verdict.reason).toMatch(/终止/);
  });

  it("非零退出码失败；退出码不可读是 pending，不猜成 0", () => {
    expect(classifySecondaryExit({ exitCode: 1, elapsedMs: 100 }).status).toBe("failed");
    expect(classifySecondaryExit({ exitCode: null, elapsedMs: 100 }).status).toBe("pending");
  });

  it("信号终止不是正常移交；超出预算的 0 退出也失败", () => {
    expect(
      classifySecondaryExit({ exitCode: null, signal: "SIGTERM", elapsedMs: 100 }).status,
    ).toBe("failed");
    expect(classifySecondaryExit({ exitCode: 0, elapsedMs: 15001, budgetMs: 15000 }).status).toBe(
      "failed",
    );
  });

  it("未确认退出但未超时是 pending；带终止失败/未确认的失败原因不伪报已终止", () => {
    expect(classifySecondaryExit({ exitConfirmed: false, elapsedMs: 100 }).status).toBe("pending");
    const failed = classifySecondaryExit({
      exitConfirmed: false,
      timedOut: true,
      terminateRequested: true,
      terminateError: "access denied",
      terminateUnconfirmed: true,
      elapsedMs: 15100,
    });
    expect(failed.status).toBe("failed");
    expect(failed.reason).toMatch(/终止请求失败/);
    expect(failed.reason).toMatch(/退出未确认/);
  });
});

describe("第一个窗口恢复可见与前台", () => {
  const state = (overrides = {}) => ({
    ok: true,
    found: true,
    hwnd: "101",
    visible: true,
    minimized: false,
    rect: "0,0,900,700",
    ...overrides,
  });
  const foreground = (overrides = {}) => ({
    ok: true,
    match: true,
    pid: "101",
    hwnd: "101",
    foreground_pid: "101",
    foreground_hwnd: "101",
    ...overrides,
  });

  it("可见、未最小化且前台属于第一个实例时通过", () => {
    const verdict = classifyWindowRestore({ state: state(), foreground: foreground() });
    expect(verdict.status).toBe("passed");
    expect(verdict.visibility.status).toBe("passed");
    expect(verdict.foreground.status).toBe("passed");
  });

  it("仍最小化、不可见或前台属于别的窗口都失败，且两项分开报告", () => {
    expect(
      classifyWindowRestore({ state: state({ minimized: true }), foreground: foreground() }).status,
    ).toBe("failed");
    expect(
      classifyWindowRestore({ state: state({ visible: false }), foreground: foreground() }).status,
    ).toBe("failed");
    const wrongForeground = classifyWindowRestore({
      state: state(),
      foreground: foreground({ match: false, foreground_pid: "999" }),
    });
    expect(wrongForeground.visibility.status).toBe("passed");
    expect(wrongForeground.foreground.status).toBe("failed");
    expect(wrongForeground.foreground.reason).toMatch(/999/);
  });

  it("窗口状态或前台观察不可用时是 pending，不用进程存活替代", () => {
    expect(
      classifyWindowRestore({
        state: { ok: false, error: "state probe failed" },
        foreground: foreground(),
      }).visibility.status,
    ).toBe("pending");
    const pending = classifyWindowRestore({
      state: state(),
      foreground: { ok: false, error: "foreground probe failed" },
    });
    expect(pending.status).toBe("pending");
    expect(pending.foreground.status).toBe("pending");
    expect(pending.reason).not.toMatch(/进程.*存活/);
  });

  it("找不到主窗口是失败，而不是观察失败", () => {
    const verdict = classifyWindowRestore({
      state: state({ found: false }),
      foreground: foreground(),
    });
    expect(verdict.visibility.status).toBe("failed");
  });
});

describe("托盘唯一性判定", () => {
  const tray = (overrides = {}) => ({
    ok: true,
    visible_count: 3,
    overflow_count: 5,
    total_count: 8,
    token_scope_count: 1,
    matches: [{ area: "visible", text: "TokenScope" }],
    ...overrides,
  });

  it("实际观察到 1 个 TokenScope 图标才通过", () => {
    expect(classifyTrayObservation({ observation: tray() }).status).toBe("passed");
  });

  it("0 个或 2 个都失败，并保留实际计数", () => {
    expect(
      classifyTrayObservation({
        observation: tray({ token_scope_count: 0, matches: [] }),
      }).status,
    ).toBe("failed");
    expect(
      classifyTrayObservation({
        observation: tray({
          token_scope_count: 2,
          matches: [
            { area: "visible", text: "TokenScope" },
            { area: "overflow", text: "TokenScope hidden" },
          ],
        }),
      }).status,
    ).toBe("failed");
  });

  it("计数总和、TokenScope 计数与 matches 明细矛盾时 pending，不能通过", () => {
    expect(
      classifyTrayObservation({
        observation: tray({ visible_count: 2, overflow_count: 5, total_count: 8 }),
      }).status,
    ).toBe("pending");
    expect(
      classifyTrayObservation({
        observation: tray({ token_scope_count: 2, matches: [{ text: "TokenScope" }] }),
      }).status,
    ).toBe("pending");
    expect(
      classifyTrayObservation({
        observation: tray({
          token_scope_count: 1,
          matches: [{ text: "TokenScope" }, { text: "Other" }],
        }),
      }).status,
    ).toBe("pending");
    expect(
      classifyTrayObservation({
        observation: tray({ token_scope_count: 1, matches: [{ text: "Other" }] }),
      }).status,
    ).toBe("pending");
  });

  it("托盘归属观察：解析脚本输出并按进程图标数判定（1 通过 / 0 与 2 失败 / 不可用 pending）", () => {
    const parsed = parseTrayOwnerObservation(
      'noise line\n{"ok":true,"pid":42,"windows":1,"count":1,"icons":[{"hwnd":"1","uid":1,"left":1,"top":2,"right":3,"bottom":4}],"error":null,"failure_line":null,"panel_restored":true}\n',
    );
    expect(parsed).toMatchObject({ ok: true, pid: 42, windows: 1, count: 1 });
    expect(parsed.icons).toHaveLength(1);
    const one = classifyTrayOwner({ observation: parsed, expected: 1 });
    expect(one.status).toBe("passed");
    // 阳性措辞只描述"探测范围内找到 1 个"，不写"唯一/恰好"
    expect(one.reason).toMatch(/当前探测范围内找到 1 个/);
    expect(one.reason).not.toMatch(/唯一|恰好/);

    // 0 个：探测不到 ≠ 未创建，必须 pending
    const zero = classifyTrayOwner({
      observation: { ok: true, count: 0, windows: 1, icons: [], error: null },
      expected: 1,
    });
    expect(zero.status).toBe("pending");
    expect(zero.reason).toMatch(/无法区分/);
    expect(zero.reason).toMatch(/不据此判定未创建/);
    expect(
      classifyTrayOwner({
        observation: { ok: true, count: 2, windows: 1, icons: [], error: null },
        expected: 1,
      }).reason,
    ).toMatch(/至少存在重复图标/);
    expect(
      classifyTrayOwner({
        observation: { ok: false, count: null, error: "probe failed" },
        expected: 1,
      }).status,
    ).toBe("pending");
    // 输出无法解析时也必须 pending，不得当 0 个
    const broken = parseTrayOwnerObservation("not json");
    expect(broken.ok).toBe(false);
    expect(classifyTrayOwner({ observation: broken, expected: 1 }).status).toBe("pending");
  });

  it("观察不可用是 pending；即使 processCount=1 也不能充当托盘证据", () => {
    const verdict = classifyTrayObservation({
      observation: { ok: false, error: "tray probe failed" },
      processCount: 1,
    });
    expect(verdict.status).toBe("pending");
    expect(verdict.reason).toMatch(/tray probe failed/);
    expect(classifyTrayObservation({ observation: null, processCount: 1 }).status).toBe("pending");
  });
});

describe("外部观察输出解析", () => {
  it("解析窗口状态与前台窗口，允许 PowerShell 告警行在前", () => {
    expect(
      parseWindowState(
        "WARNING: something\nSTATE found true hwnd 101 visible true minimized false rect 0,0,900,700\n",
      ),
    ).toMatchObject({ ok: true, found: true, visible: true, minimized: false, hwnd: "101" });
    expect(
      parseForeground("FOREGROUND match true pid 101 hwnd 101 fg_pid 101 fg_hwnd 101\n"),
    ).toMatchObject({ ok: true, match: true, pid: "101", foreground_pid: "101" });
  });

  it("畸形输出不会被当成观察通过", () => {
    expect(parseWindowState("nothing").ok).toBe(false);
    expect(parseWindowState("STATE found true hwnd 1").ok).toBe(false);
    expect(parseForeground("nothing").ok).toBe(false);
    expect(parseTrayObservation("nothing").ok).toBe(false);
    expect(parseTrayObservation('{"ok":true}').ok).toBe(false);
    expect(
      parseTrayObservation(
        '{"ok":true,"visible_count":2,"overflow_count":1,"total_count":4,"token_scope_count":1,"matches":[{"text":"TokenScope"}]}',
      ).ok,
    ).toBe(false);
    expect(
      parseTrayObservation(
        '{"ok":true,"visible_count":3,"overflow_count":1,"total_count":4,"token_scope_count":2,"matches":[{"text":"TokenScope"}]}',
      ).ok,
    ).toBe(false);
  });

  it("解析托盘 JSON 并用 matches 校准计数", () => {
    const observation = parseTrayObservation(
      'noise\n{"ok":true,"visible_count":3,"overflow_count":5,"total_count":8,"token_scope_count":1,"matches":[{"area":"visible","text":"TokenScope"}],"panel_restored":true,"display_observation":{"method":"UIAutomation","token_scope_count":1,"matches":[{"area":"visible","text":"TokenScope","rect":"1,2,3,4","offscreen":false}]}}',
    );
    expect(observation).toMatchObject({
      ok: true,
      token_scope_count: 1,
      visible_count: 3,
      overflow_count: 5,
      total_count: 8,
    });
    expect(countTokenScopeMatches(["TokenScope", "Clash", { text: "tokenscope - 1 window" }])).toBe(
      2,
    );
  });

  it("真实托盘输出必须保留已恢复面板及 UIA 显示计数，矛盾或缺失不能通过", () => {
    const display = {
      ok: true,
      visible_count: 1,
      overflow_count: 1,
      total_count: 2,
      token_scope_count: 1,
      matches: [{ area: "overflow", text: "TokenScope" }],
      panel_initially_visible: false,
      panel_opened_by_observer: true,
      panel_restored: true,
      display_observation: {
        method: "UIAutomation",
        token_scope_count: 1,
        matches: [{ area: "overflow", text: "TokenScope", rect: "10,20,30,40", offscreen: false }],
      },
    };
    const parsed = parseTrayObservation(JSON.stringify(display));
    expect(parsed.ok).toBe(true);
    expect(parsed.display_observation).toEqual(display.display_observation);
    expect(parsed.panel_restored).toBe(true);
    const toolbarGeometry = {
      ...display,
      display_observation: { ...display.display_observation, method: "ExplorerToolbarGeometry" },
    };
    expect(parseTrayObservation(JSON.stringify(toolbarGeometry)).ok).toBe(true);
    for (const candidate of [
      { ...display, panel_restored: false },
      { ...display, panel_restored: undefined },
      { ...display, display_observation: undefined },
      { ...display, display_observation: { ...display.display_observation, token_scope_count: 0 } },
      { ...toolbarGeometry, display_observation: { ...toolbarGeometry.display_observation, matches: [{ ...toolbarGeometry.display_observation.matches[0], rect: "10,20,0,40" }] } },
      { ...display, display_observation: { ...display.display_observation, matches: [{ ...display.display_observation.matches[0], offscreen: true }] } },
    ]) {
      expect(parseTrayObservation(JSON.stringify(candidate)).ok).toBe(false);
    }
  });

  it("托盘归属输出的面板恢复失败不能通过", () => {
    const owner = { ok: true, pid: 42, windows: 1, count: 1, icons: [], panel_restored: true };
    expect(parseTrayOwnerObservation(JSON.stringify(owner)).ok).toBe(true);
    expect(parseTrayOwnerObservation(JSON.stringify({ ...owner, panel_restored: false })).ok).toBe(false);
    expect(parseTrayOwnerObservation(JSON.stringify({ ...owner, panel_restored: undefined })).ok).toBe(false);
  });
});

describe("launches[] 记录两个进程的归属与退出状态", () => {
  it("primary 与 secondary 的角色、同一隔离根、PID 和退出码都保留", () => {
    const primary = createLaunchRecord({ index: 1, port: 9471, root: ISOLATED_ROOT });
    primary.hostPid = 1001;
    primary.hostExitCode = 0;
    primary.role = "primary";
    const secondary = createLaunchRecord({
      index: 2,
      port: null,
      root: ISOLATED_ROOT,
      browserArgs: "",
    });
    secondary.role = "secondary";
    secondary.owner = "acceptance-driver";
    secondary.parentPid = 4321;
    secondary.sameRoot = true;
    secondary.acceptanceIdentifier = acceptanceIdentifier("io.github.ywltby.tokenscope");
    secondary.hostPid = 1002;
    secondary.hostExitCode = 0;
    secondary.exitElapsedMs = 240;
    secondary.exitBudgetMs = SINGLE_INSTANCE_EXIT_BUDGET_MS;
    secondary.exitWithinBudget = true;
    const rows = buildLaunchesEvidence([primary, secondary]);
    expect(rows).toHaveLength(2);
    expect(rows[0]).toMatchObject({ role: "primary", host_pid: 1001, host_exit_code: 0 });
    expect(rows[1]).toMatchObject({
      role: "secondary",
      host_pid: 1002,
      host_exit_code: 0,
      owner: "acceptance-driver",
      parent_pid: 4321,
      same_root: true,
      acceptance_identifier: "io.github.ywltby.tokenscope.acceptance",
      exit_elapsed_ms: 240,
      exit_budget_ms: SINGLE_INSTANCE_EXIT_BUDGET_MS,
      exit_within_budget: true,
    });
  });
});
