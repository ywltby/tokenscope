// @vitest-environment node
// 受控 PID 复用：执行原生驱动真实 stop/cleanup 方法，避免只测试决策函数。
import fs from "node:fs";
import { execFileSync, spawn } from "node:child_process";
import { EventEmitter, once } from "node:events";
import { describe, expect, it } from "vitest";
import { beginIsolationCleanup, terminateAfterSnapshot } from "./acceptance-io.mjs";
import * as nativeInstance from "./native-instance.mjs";
import {
  STOP_TIMEOUT_MS,
  collectDescendants,
  descendantsAliveByName,
  listenersOnPort,
  mergePids,
  stopDecision,
} from "./native-instance.mjs";

const source = fs.readFileSync(new URL("../native-acceptance.mjs", import.meta.url), "utf8");
function method(start, end, dependencies) {
  const from = source.indexOf(start);
  const to = source.indexOf(end, from);
  if (from < 0 || to < 0) throw new Error(`找不到原生驱动方法：${start}`);
  return new Function(...Object.keys(dependencies), `return ({${source.slice(from, to)}})`)(
    ...Object.values(dependencies),
  );
}

function alive(pid) {
  try {
    process.kill(pid, 0);
    return true;
  } catch (error) {
    return error?.code === "EPERM";
  }
}

async function withChild(run) {
  const child = spawn(process.execPath, ["-e", "setTimeout(() => {}, 30000)"], {
    stdio: "ignore",
  });
  const exited = once(child, "exit");
  try {
    await run(child.pid, child);
  } finally {
    if (child.exitCode === null && child.signalCode === null) child.kill();
    await exited;
  }
}

function stopHarness(pid, nextName, timeOverride = null) {
  let now = 0;
  const oldTime = "2026-11-29T00:00:00.000001Z";
  const newTime = timeOverride ?? (nextName === "msedgewebview2.exe" ? oldTime : "2026-11-29T00:00:01.000001Z");
  const oldRows = [{ pid, ppid: 123, name: "msedgewebview2.exe", creationTime: oldTime }];
  const newRows = [{ pid, ppid: 456, name: nextName, creationTime: newTime }];
  const record = {
    hostPid: 123,
    hostExitCode: 0,
    port: 55555,
    descendantPids: [pid],
    processIdentities: [{ ...oldRows[0], trusted: true }],
    portOwnerPids: [],
  };
  const { aliveDescendantPidsOf } = method(
    "  aliveDescendantPidsOf(record) {",
    "\n  markHostExit(record) {",
    { descendantsAliveByName, descendantsAliveByIdentity: nativeInstance.descendantsAliveByIdentity, isProcessAlive: alive },
  );
  const inst = {
    current: record,
    opts: {},
    browser: null,
    attached: false,
    snapshot: { at: 1, ok: true, processes: oldRows, listeners: [] },
    disarmHostWatch() {},
    markHostExit() {},
    async refreshDescendants() {
      return this.snapshot;
    },
    aliveDescendantPidsOf,
    async probe() {
      this.snapshot = { at: now, ok: true, processes: newRows, listeners: [] };
      return this.snapshot;
    },
    async terminateRecordedPids() {}, // 不向任何进程发信号
  };
  const { stop } = method(
    '  async stop({ terminate = true, reason = "scenario-end" } = {}) {',
    "\n  /** 证据用：宿主日志尾部",
    {
      ensureNotCanceled() {},
      closeBrowserBounded: async () => ({ closed: true, reason: null }),
      Date: { now: () => now },
      hb() {},
      portListening: async () => false,
      sleep: async (ms) => { now += ms; },
      stopDecision,
      STOP_TIMEOUT_MS,
      hostProcessExited: nativeInstance.hostProcessExited,
      residualProcessEvidence: nativeInstance.residualProcessEvidence,
      mergePids,
      collectDescendants,
      listenersOnPort,
      recordProbe() {},
      nowIso: () => "2026-11-29T00:00:00Z",
    },
  );
  return { inst, stop, record, now: () => now };
}

describe("原生退出等待的进程快照", () => {
  it("早于宿主创建的旧进程，不能仅因父 PID 数字复用就认作新宿主后代", () => {
    const processes = [
      { pid: 100, ppid: 1, name: "tokenscope.exe", creationTime: "2026-11-29T00:00:02.000001Z" },
      { pid: 200, ppid: 100, name: "msedgewebview2.exe", creationTime: "2026-11-29T00:00:01.000001Z" },
      { pid: 300, ppid: 100, name: "msedgewebview2.exe", creationTime: "2026-11-29T00:00:03.000001Z" },
    ];
    expect(collectDescendants(processes, 100)).toEqual([300]);
  });

  it("PID 已由非应用进程复用时，刷新快照后成功，不把新进程当成残留", async () => {
    await withChild(async (pid) => {
      const h = stopHarness(pid, "node.exe");
      const result = await h.stop.call(h.inst, { terminate: false, reason: "stale-table" });
      expect(result.action).toBe("done");
      expect(result.residual_pids).toEqual([]);
      expect(h.now()).toBeLessThan(STOP_TIMEOUT_MS);
      expect(alive(pid)).toBe(true);
    });
  });

  it("PID 被另一个同名 WebView2 复用时，也按创建时间确认原进程已退出", async () => {
    await withChild(async (pid) => {
      const h = stopHarness(pid, "msedgewebview2.exe", "2026-11-29T00:00:01.000001Z");
      const result = await h.stop.call(h.inst, { terminate: false, reason: "same-name-reused" });
      expect(result.action).toBe("done");
      expect(h.now()).toBeLessThan(STOP_TIMEOUT_MS);
      expect(alive(pid)).toBe(true);
    });
  });

  it("同一个 WebView2 后代仍存活时，20 秒仍须失败", async () => {
    await withChild(async (pid) => {
      const h = stopHarness(pid, "msedgewebview2.exe");
      await expect(h.stop.call(h.inst, { terminate: false, reason: "live-webview" })).rejects.toThrow(
        "20000 ms",
      );
      expect(h.record.stop.residual_pids).toEqual([pid]);
      expect(h.now()).toBe(STOP_TIMEOUT_MS);
      expect(alive(pid)).toBe(true);
    });
  });

  it("进程表探测失败时不能把未知状态当作全部退出", async () => {
    const h = stopHarness(1234, "node.exe");
    h.record.descendantPids = [];
    h.inst.probe = async function () {
      this.snapshot = { at: 1, ok: false, error: "probe failed", processes: [], listeners: [] };
      return this.snapshot;
    };
    await expect(h.stop.call(h.inst, { terminate: false, reason: "probe-failed" })).rejects.toThrow();
    expect(h.record.stop.action).toBe("timeout");
    expect(h.record.stop.kind).toBe("process-probe-failed");
    expect(h.now()).toBe(STOP_TIMEOUT_MS);
  });

  it("超过 20 秒才观察到退出也不能通过", () => {
    expect(stopDecision({ hostPid: 100, hostExited: true, elapsedMs: STOP_TIMEOUT_MS + 1 }).action).toBe("timeout");
  });

  it("宿主因终止信号退出后，即使退出码为 null 也应视为已退出", async () => {
    const h = stopHarness(1234, "node.exe");
    h.record.descendantPids = [];
    h.record.hostExitCode = null;
    h.record.hostSignal = "SIGTERM";
    h.record.hostExited = true;
    const result = await h.stop.call(h.inst, { terminate: false, reason: "signaled-exit" });
    expect(result.action).toBe("done");
  });

  it("进程表仍有相同端口的监听者时，即使 IPv4 连接失败也不能通过", async () => {
    const h = stopHarness(1234, "node.exe");
    h.record.descendantPids = [];
    h.inst.probe = async function () {
      this.snapshot = { at: 1, ok: true, processes: [], listeners: [{ port: 55555, pid: 9999, state: "Listen" }] };
      return this.snapshot;
    };
    await expect(h.stop.call(h.inst, { terminate: false, reason: "ipv6-listener" })).rejects.toThrow();
    expect(h.record.stop.kind).toBe("port-still-listening");
  });
});

describe("退出前的快照与端口检测", () => {
  it("除 ECONNREFUSED 外的 socket 错误均按端口状态未知处理", async () => {
    const from = source.indexOf("function portListening(port, timeoutMs = 400) {");
    const to = source.indexOf("\n/** 进程是否仍存活", from);
    const create = (code) => {
      const socket = new EventEmitter();
      socket.setTimeout = () => {};
      socket.destroy = () => {};
      const net = { connect() { queueMicrotask(() => socket.emit("error", { code })); return socket; } };
      return new Function("net", `${source.slice(from, to)}; return portListening;`)(net);
    };
    expect(await create("ECONNREFUSED")(55555)).toBe(false);
    expect(await create("ECONNRESET")(55555)).toBe(true);
    expect(await create("EACCES")(55555)).toBe(true);
  });

  it("统一重启在点击退出前完成受证后代快照", async () => {
    const unified = fs.readFileSync(new URL("./native-unified.mjs", import.meta.url), "utf8");
    const from = unified.indexOf("  const closeForRestart = async () => {");
    const to = unified.indexOf("\n  const settingsPath", from);
    if (from < 0 || to < 0) throw new Error("找不到统一重启入口");
    const snippet = unified.slice(from, to).replace("import.meta.url", '"file:///C:/fixture/native-unified.mjs"');
    const calls = [];
    const inst = { proc: { pid: 123, exitCode: 0 }, async captureDescendantsBeforeExit() { calls.push("snapshot"); } };
    const page = () => ({ locator: () => ({ getByRole: () => ({}) }) });
    const dependencies = { inst, page, fileURLToPath: () => "fixture", ensureNotCanceled() {}, isCanceled: () => false, markStage() {}, markStageDone() {}, spawnSyncBounded: () => ({ status: 0, stdout: "CLOSED true" }), click: async () => { calls.push("click"); }, closeBrowserBounded: async () => {} };
    const close = new Function(...Object.keys(dependencies), `${snippet}; return closeForRestart;`)(...Object.values(dependencies));
    await close();
    expect(calls).toEqual(["snapshot", "click"]);
  });
});

function cleanupHarness(pid, identities, rows) {
  const commands = [];
  const { terminateRecordedPids } = method(
    "  async terminateRecordedPids(record, reason, { deadlineMs = null } = {}) {",
    "\n  /**\n   * 启动一次实例",
    {
      descendantsAliveByName,
      terminableProcessIdentities: nativeInstance.terminableProcessIdentities,
      safeTerminateCommand: nativeInstance.safeTerminateCommand,
      rememberProcessIdentities: nativeInstance.rememberProcessIdentities,
      hostProcessExited: nativeInstance.hostProcessExited,
      mergePids,
      process,
      psCommand: (command) => commands.push(command),
      nowIso: () => "2026-11-29T00:00:00Z",
      hb() {},
    },
  );
  const record = {
    hostPid: 123,
    hostExitCode: 0,
    descendantPids: [pid],
    processIdentities: identities,
  };
  const inst = {
    snapshot: { at: 1, ok: true, processes: rows },
    markHostExit() {},
    async probe() { return this.snapshot; },
  };
  return { terminateRecordedPids, record, inst, commands };
}

describe("原生失败收尾的进程身份", () => {
  it("同名 PID 已复用时不能发送强制终止", async () => {
    const old = "2026-11-29T00:00:00.000001Z";
    const newer = "2026-11-29T00:00:01.000001Z";
    const h = cleanupHarness(1234, [{ pid: 1234, name: "msedgewebview2.exe", creationTime: old, trusted: true }], [
      { pid: 1234, name: "msedgewebview2.exe", creationTime: newer },
    ]);
    await h.terminateRecordedPids.call(h.inst, h.record, "pid-reused");
    expect(h.commands).toEqual([]);
  });

  it("记录或现状缺失创建时间时不能发送强制终止", async () => {
    const h = cleanupHarness(1234, [], [{ pid: 1234, name: "msedgewebview2.exe" }]);
    await h.terminateRecordedPids.call(h.inst, h.record, "identity-unknown");
    expect(h.commands).toEqual([]);
  });

  it("同一已核实后代仍存活时，生成带创建时间复核的收尾命令", async () => {
    const born = "2026-11-29T00:00:00.000001Z";
    const identity = { pid: 1234, name: "msedgewebview2.exe", creationTime: born, trusted: true };
    const h = cleanupHarness(1234, [identity], [identity]);
    await h.terminateRecordedPids.call(h.inst, h.record, "same-process");
    expect(h.commands).toHaveLength(1);
    expect(h.commands[0]).toContain(born);
    expect(h.commands[0]).toContain("$p.StartTime");
  });

  it("宿主尚在且身份一致时，终止前发现的新后代也必须登记并收尾", async () => {
    const hostTime = "2026-11-29T00:00:00.000001Z";
    const root = { pid: 100, ppid: 1, name: "tokenscope.exe", creationTime: hostTime, trusted: true };
    const child = { pid: 1234, ppid: 100, name: "msedgewebview2.exe", creationTime: "2026-11-29T00:00:01.000001Z" };
    const h = cleanupHarness(1234, [root], [root, child]);
    h.record.hostPid = 100;
    h.record.hostExitCode = null;
    h.record.spawnedAtMs = Date.parse(hostTime);
    h.record.descendantPids = [];
    await h.terminateRecordedPids.call(h.inst, h.record, "late-descendant");
    expect(h.record.descendantPids).toContain(1234);
    expect(h.commands.join("\n")).toContain("pid=1234");
  });
});

describe("隔离违例立即停止自有宿主", () => {
  it("只使用当前自有子进程句柄，附加实例或不匹配 PID 均不发信号", () => {
    let kills = 0;
    const child = { pid: 10, exitCode: null, signalCode: null, kill() { kills++; return true; } };
    expect(nativeInstance.terminateOwnedHostImmediately({ proc: child, current: { hostPid: 10 }, attached: true }).requested).toBe(false);
    expect(nativeInstance.terminateOwnedHostImmediately({ proc: child, current: { hostPid: 11 }, attached: false }).requested).toBe(false);
    expect(kills).toBe(0);
  });

  it("通过真实自有 ChildProcess 句柄发出立即终止", async () => {
    await withChild(async (pid, child) => {
      const result = nativeInstance.terminateOwnedHostImmediately({ proc: child, current: { hostPid: pid }, attached: false });
      expect(result.requested).toBe(true);
      expect(child.killed).toBe(true);
    });
  });

  it("进程表迟迟不返回时，也同步向自有 ChildProcess 句柄请求终止", async () => {
    let finishProbe;
    const order = [];
    const inst = {
      current: { hostPid: 1234 },
      attached: false,
      proc: { pid: 1234, exitCode: null, signalCode: null, kill() { order.push("kill-host"); return true; } },
      disarmHostWatch() {},
      refreshDescendants() { order.push("probe"); return new Promise((resolve) => { finishProbe = resolve; }); },
      async terminateRecordedPids() { order.push("kill-descendants"); return { pids: [] }; },
      async stop() { order.push("stop"); return { action: "stopped" }; },
    };
    const from = source.indexOf("  const stopForIsolation = (detail) => {");
    const to = source.indexOf("  const controlledIo = await", from);
    if (from < 0 || to < 0) throw new Error("找不到隔离违例入口");
    const build = new Function("inst", "ev", "ck", "hb", "beginIsolationCleanup", "terminateAfterSnapshot", "terminateOwnedHostImmediately", "cancelFlag", `let isolationCleanup = null; ${source.slice(from, to)}; return { stopForIsolation, cleanup: () => isolationCleanup };`);
    const harness = build(inst, {}, { add() {} }, () => {}, beginIsolationCleanup, terminateAfterSnapshot, nativeInstance.terminateOwnedHostImmediately, { requested: false });
    try {
      harness.stopForIsolation("controlled violation");
      expect(order).toContain("kill-host");
      expect(order.indexOf("kill-host")).toBeLessThan(order.indexOf("stop"));
    } finally {
      finishProbe?.({ ok: true });
      await harness.cleanup();
    }
  });
});

describe("进程身份链与真实终止句柄", () => {
  it("进程或监听表缺失、形态损坏或命令失败，不能解析成成功的空快照", () => {
    for (const raw of [
      "{}",
      JSON.stringify({ processes: [], listeners: [] }),
      JSON.stringify({ processes: [{ ProcessId: 100 }], listeners: [] }),
      JSON.stringify({ ok: false, error: "CIM denied", processes: [], listeners: [] }),
      JSON.stringify({ processes: [{ ProcessId: 100, ParentProcessId: 1, Name: "tokenscope.exe" }] }),
    ]) expect(nativeInstance.parseProbeOutput(raw).ok).toBe(false);
  });

  it("Windows 合法的 PID 0 系统空闲行不应使完整进程表被拒", () => {
    const rows = [
      { ProcessId: 0, ParentProcessId: 0, Name: "System Idle Process" },
      { ProcessId: 10, ParentProcessId: 4, Name: "tokenscope.exe" },
    ];
    const result = nativeInstance.parseProbeOutput(JSON.stringify({ processes: rows, listeners: [] }));
    expect(result.ok).toBe(true);
    expect(result.processes).toHaveLength(1);
  });

  it("不认领早于宿主的孤儿，也不沿已复用的子 PID 扩张身份链", () => {
    const hostTime = "2026-11-29T00:00:02.000001Z";
    const childTime = "2026-11-29T00:00:03.000001Z";
    const host = { pid: 100, ppid: 1, name: "tokenscope.exe", creationTime: hostTime };
    const real = { pid: 300, ppid: 100, name: "msedgewebview2.exe", creationTime: childTime };
    const orphan = { pid: 200, ppid: 100, name: "msedgewebview2.exe", creationTime: "2026-11-29T00:00:01.000001Z" };
    const record = { hostPid: 100, spawnedAtMs: Date.parse(hostTime) };
    expect(nativeInstance.rememberProcessIdentities(record, [host, orphan, real])).toEqual([300]);
    expect(record.processIdentities.find((row) => row.pid === 300).trusted).toBe(true);
    const reused = { ...real, creationTime: "2026-11-29T00:00:04.000001Z" };
    const foreign = { pid: 400, ppid: 300, name: "msedgewebview2.exe", creationTime: "2026-11-29T00:00:05.000001Z" };
    expect(nativeInstance.rememberProcessIdentities(record, [host, reused, foreign])).toEqual([]);
    expect(record.processIdentities.some((row) => row.pid === 400)).toBe(false);
  });

  it("启动证据保留进程身份并且不带命令行或进程路径", () => {
    const record = nativeInstance.createLaunchRecord({ index: 1, port: 9001 });
    record.processIdentities = [{ pid: 100, name: "tokenscope.exe", creationTime: "2026-11-29T00:00:00.000001Z", trusted: true, commandLine: "secret", path: "secret" }];
    const [evidence] = nativeInstance.buildLaunchesEvidence([record]);
    expect(evidence.process_identities).toEqual([{ pid: 100, name: "tokenscope.exe", creation_time: "2026-11-29T00:00:00.000001Z", trusted: true }]);
    expect(JSON.stringify(evidence.process_identities)).not.toContain("secret");
  });

  it.skipIf(process.platform !== "win32")("只结束创建时间匹配的自有子进程", async () => {
    await withChild(async (pid) => {
      const wrongTime = "2000-01-01T00:00:00.000001Z";
      const terminate = nativeInstance.safeTerminateCommand([{ pid, creationTime: wrongTime }]);
      // 单次启动 PowerShell，仍用 CIM 的时间戳检验真实句柄上的两种终止结果。
      const script = [
        "$ErrorActionPreference = 'Stop'",
        `$observed = Get-Process -Id ${pid}`,
        "$null = $observed.Handle",
        `$born = (Get-CimInstance Win32_Process -Filter 'ProcessId = ${pid}').CreationDate.ToUniversalTime().ToString('yyyy-MM-ddTHH:mm:ss.ffffffZ')`,
        terminate,
        "if ($observed.WaitForExit(150)) { throw 'Mismatched identity terminated the child' }",
        terminate.replace(`'${wrongTime}'`, "$born"),
        "if (-not $observed.WaitForExit(500)) { throw 'Matching identity did not terminate the child' }",
      ].join("; ");
      execFileSync("powershell.exe", ["-NoProfile", "-NonInteractive", "-Command", script]);
      expect(alive(pid)).toBe(false);
    });
  });
});
