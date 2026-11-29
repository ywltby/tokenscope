// UP09（计划 §4.8）：原生验收实例生命周期的纯逻辑。
//
// 这里只放可单测的纯函数与常量：端口计算、端口归属判定、连接重试决策、退出确认、
// 证据拼装。真正的进程与网络查询由 `native-acceptance.mjs` 注入——沿用脚本现有的
// **一次 PowerShell 调用**（`Get-CimInstance Win32_Process` + `Get-NetTCPConnection`）
// 取回进程表与监听表，不另建适配器脚本（计划 §4.8 第 6 条）。

/** CDP 就绪（`/json/version` + `connectOverCDP`）阶段上限；与改动前的 45 秒一致。 */
export const CDP_READY_BUDGET_MS = 45000;
/** 等待应用页面 target 阶段上限；与改动前的 20 秒一致。 */
export const PAGE_TARGET_BUDGET_MS = 20000;
/** 单次启动总预算 = 两段之和（计划 §4.8 第 4 条：65 秒，不收紧也不放宽）。 */
export const LAUNCH_BUDGET_MS = CDP_READY_BUDGET_MS + PAGE_TARGET_BUDGET_MS;
/** 连接类瞬断的重试间隔（计划 §4.8 第 4 条）。 */
export const CONNECT_RETRY_INTERVAL_MS = 300;
/** 退出确认上限（计划 §4.8 第 2 条）。 */
export const STOP_TIMEOUT_MS = 20000;
/**
 * 宿主退出轮询间隔（计划 §4.8 第 4 条：宿主一旦退出立即失败）。
 * 与驱动进程里的子进程 `exit` 事件取先到者，保证数百毫秒内发现退出。
 */
export const HOST_EXIT_POLL_MS = 250;
/**
 * 进程/监听表探测自身的超时上限。实际等待取
 * `min(PROBE_TIMEOUT_MS, 本次启动剩余预算)`——预算耗尽时不再等待（计划 §4.8 第 4 条）。
 */
export const PROBE_TIMEOUT_MS = 30000;

/** 进程表 + 监听表探测所用 shell。沿用现有 `stop()` 用的 Windows PowerShell。 */
export const PROBE_SHELL = "powershell.exe";

/**
 * 进程表与监听表的一次 PowerShell 调用（单次进程启动，输出一段 JSON）。
 * 计划 §4.8 第 6 条要求沿用现有方式，不另建适配器脚本。
 */
export const PROCESS_PROBE_COMMAND = [
  "$ErrorActionPreference = 'Stop'",
  "try {",
  "$procs = @(Get-CimInstance Win32_Process -ErrorAction Stop | Select-Object ProcessId, ParentProcessId, Name, @{Name='CreationTimeUtc';Expression={ if ($_.CreationDate) { $_.CreationDate.ToUniversalTime().ToString('yyyy-MM-ddTHH:mm:ss.ffffffZ') } }})",
  "if ($procs.Count -eq 0) { throw '进程表为空' }",
  "$listen = @(Get-NetTCPConnection -State Listen -ErrorAction Stop | Select-Object LocalPort, OwningProcess, State)",
  "[pscustomobject]@{ ok = $true; processes = $procs; listeners = $listen } | ConvertTo-Json -Depth 3 -Compress",
  "} catch { [pscustomobject]@{ ok = $false; error = $_.Exception.Message } | ConvertTo-Json -Compress; exit 1 }",
].join("\n");

/** 探测进程的启动参数（测试固定住 shell 与单次调用形态）。 */
export function probeSpawnArgs() {
  return ["-NoProfile", "-NonInteractive", "-Command", PROCESS_PROBE_COMMAND];
}

/**
 * 本次启动的剩余预算（计划 §4.8 第 4 条：单次启动从启动进程到拿到应用页面共 65 秒，
 * 任何等待都不得超过 `启动开始 + 65 秒`，也不得超过所选阶段的原有上限）。
 * 调用方把「阶段上限与总上限取更严者」算好后传进来；`null`/`Infinity` 表示不受启动预算约束
 * （例如场景收尾的退出确认），此时返回 `Infinity`。
 */
export function remainingBudgetMs(deadlineMs, nowMs = Date.now()) {
  // `null` / `undefined` / 空串表示"没有启动预算约束"，不能被 Number() 折成 0（那就成了"预算已耗尽"）
  if (deadlineMs === null || deadlineMs === undefined || deadlineMs === "") {
    return Number.POSITIVE_INFINITY;
  }
  const deadline = Number(deadlineMs);
  if (!Number.isFinite(deadline)) return Number.POSITIVE_INFINITY;
  const now = Number(nowMs);
  return Math.max(0, Math.round(deadline - (Number.isFinite(now) ? now : Date.now())));
}

/**
 * 把某个等待自身的超时压到剩余预算之内：`min(max(自身超时, 下限), 剩余预算)`。
 * 返回 0 表示预算已耗尽——调用方**不得**再开启新的等待/连接/探测，
 * 而不是把等待抬到自己的最低值（那正是"探测仍可等 30 秒"的缺陷）。
 */
export function clampTimeoutToBudget({
  timeoutMs = 0,
  deadlineMs = null,
  nowMs = Date.now(),
  minMs = 0,
} = {}) {
  const remaining = remainingBudgetMs(deadlineMs, nowMs);
  const own = Number(timeoutMs);
  const floor = Math.max(0, Number(minMs) || 0);
  const wanted = Math.max(Number.isFinite(own) && own > 0 ? own : 0, floor);
  if (!Number.isFinite(remaining)) return Math.round(wanted);
  if (remaining <= 0) return 0;
  return Math.round(Math.min(wanted || remaining, remaining));
}

/**
 * 宿主退出失败的统一文案（计划 §4.8 第 4 条 / §6.2 行 4）：0 与非 0 都立即失败并报告退出码。
 * `connectDecision` 与 `HostExitError` 共用同一文本，避免两处措辞漂移。
 */
export function hostExitDetail({ code = null, atMs = null, source = null } = {}) {
  const codeText = code === null || code === undefined ? "unknown" : code;
  const detected =
    atMs === null || atMs === undefined
      ? ""
      : `（于启动后 ${Math.round(atMs)} ms 经${source === "exit-event" ? "子进程 exit 事件" : "存活轮询"}发现）`;
  return `宿主在启动阶段退出（退出码=${codeText}），立即失败且不再重试${detected}`;
}

/** 等待期间宿主退出：等待立即中止，错误里带退出码（§6.2 行 4）。 */
export class HostExitError extends Error {
  constructor(info = {}) {
    const code = info?.code ?? null;
    super(hostExitDetail({ code, atMs: info?.atMs ?? null, source: info?.source ?? null }));
    this.name = "HostExitError";
    this.kind = "host-exited";
    this.abortedBy = "host-exit";
    this.hostExitCode = code;
    this.detectedAtMs = info?.atMs ?? null;
  }
}

/** 本次启动剩余预算耗尽：不再开启新的等待/连接/探测（§6.2 行 5：总时限不延长）。 */
export class BudgetExhaustedError extends Error {
  constructor({ detail = "", timeoutMs = 0 } = {}) {
    super(detail || `本次启动剩余预算耗尽（已等 ${Math.round(timeoutMs)} ms），不再开启新的等待`);
    this.name = "BudgetExhaustedError";
    this.kind = "budget-exhausted";
    this.abortedBy = "budget";
    this.timeoutMs = Math.round(timeoutMs);
  }
}

/**
 * 连接类瞬断：`socket hang up`、`ECONNRESET`、`ECONNREFUSED`、target 被销毁等
 * （计划 §4.8 第 4 条）。`fetch failed` 是 undici 的包裹错误——真实原因在 `cause`，
 * 调用方应把错误链一起传进来（见 native-acceptance.mjs 的 errorChain）。
 * 非此类错误不重试，直接按失败处理。
 */
const RETRYABLE_CONNECT_ERROR =
  /socket hang up|ECONNRESET|ECONNREFUSED|EPIPE|ETIMEDOUT|ECONNABORTED|fetch failed|aborted|timeout|Target closed|Target page, context or browser has been closed|browser has been closed|WebSocket error|WebSocket is not open|websocket url/i;

export function isRetryableConnectError(message) {
  return RETRYABLE_CONNECT_ERROR.test(String(message ?? ""));
}

/**
 * 同一驱动进程内第 n 次启动的端口：`--port + n`（计划 §4.8 第 1 条）。
 * `--port` 是本次运行的端口序列起点，启动序号从 1 起，端口不复用。
 */
export function launchPort(basePort, launchNumber) {
  const base = Number(basePort);
  const n = Number(launchNumber);
  if (!Number.isInteger(base) || base <= 0 || base > 65535)
    throw new Error(`非法基准端口：${basePort}`);
  if (!Number.isInteger(n) || n < 1) throw new Error(`非法启动序号：${launchNumber}`);
  const port = base + n;
  if (port > 65535) throw new Error(`启动序号越界：${base} + ${n} 超过 65535`);
  return port;
}

function uniqueSortedPids(values) {
  const set = new Set();
  for (const raw of values ?? []) {
    const pid = Number(raw);
    if (Number.isInteger(pid) && pid > 0) set.add(pid);
  }
  return [...set].sort((a, b) => a - b);
}

/** 合并两批 PID（证据里后代列表要累计，不能因为换了一次快照就丢）。 */
export function mergePids(left, right) {
  return uniqueSortedPids([...(left ?? []), ...(right ?? [])]);
}

/**
 * 进程名是否属于本应用家族（宿主或 WebView2 子进程）。PID 复用后的身份
 * 校验用：宿主退出后其 PID 可能被系统进程复用，名字不匹配即不算残留。
 */
export function processNameIsOurs(name) {
  const n = String(name ?? "").trim().toLowerCase();
  return n === "tokenscope.exe" || n === "msedgewebview2.exe";
}

/**
 * 存活后代判定（带身份校验）：只在进程仍存活**且**探测表里的名字属于本应用
 * 家族时才算残留；探测表中查不到的 PID 保守按存活处理。`processes` 传最近
 * 一次探测快照（缺省视为无表，全部保守保留）。
 */
export function descendantsAliveByName(pids, processes, isAlive = () => true) {
  const rows = new Map(
    (processes ?? []).filter((p) => Number.isInteger(p?.pid)).map((p) => [p.pid, p]),
  );
  return uniqueSortedPids(
    (pids ?? []).filter((pid) => {
      if (!Number.isInteger(pid) || pid <= 0 || !isAlive(pid)) return false;
      const row = rows.get(pid);
      return row ? processNameIsOurs(row.name) : true;
    }),
  );
}

function asArray(value) {
  if (value === null || value === undefined || value === "") return [];
  return Array.isArray(value) ? value : [value];
}

function validProcessCreationTime(value) {
  return typeof value === "string" &&
    /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}\.\d{6}Z$/.test(value) &&
    Number.isFinite(Date.parse(value));
}

/** `Get-CimInstance Win32_Process` 的一行；无创建时间时保留未知，不能据此终止。 */
export function normalizeProcessTable(raw) {
  return asArray(raw)
    .map((item) => {
      const row = {
        pid: Number(item?.ProcessId ?? item?.pid ?? item?.PID),
        ppid: Number(item?.ParentProcessId ?? item?.ppid ?? item?.ParentPid),
        name: String(item?.Name ?? item?.name ?? ""),
      };
      const creationTime = item?.CreationTimeUtc ?? item?.creationTime;
      if (validProcessCreationTime(creationTime)) row.creationTime = creationTime;
      return row;
    })
    .filter((item) => Number.isInteger(item.pid) && item.pid > 0);
}

/** `Get-NetTCPConnection -State Listen` 的一行 → `{ port, pid, state }`。 */
export function normalizeListeners(raw) {
  return asArray(raw)
    .map((item) => ({
      port: Number(item?.LocalPort ?? item?.port ?? item?.Port),
      pid: Number(item?.OwningProcess ?? item?.pid ?? item?.OwningPid),
      state: String(item?.State ?? item?.state ?? "Listen"),
    }))
    .filter((item) => Number.isInteger(item.port) && item.port > 0 && Number.isInteger(item.pid));
}

/**
 * 解析一次探测输出。PowerShell 的告警可能混进 stdout，因此先整体解析，
 * 失败再退回“最后一行 JSON”。解析不出返回 `ok:false`，由调用方按探测失败处理。
 */
export function parseProbeOutput(text) {
  const trimmed = String(text ?? "").trim();
  if (!trimmed) return { ok: false, error: "探测输出为空", processes: [], listeners: [] };
  const candidates = [trimmed, ...trimmed.split(/\r?\n/).reverse()];
  for (const candidate of candidates) {
    const line = candidate.trim();
    if (!line.startsWith("{")) continue;
    try {
      const data = JSON.parse(line);
      if (data?.ok === false) {
        return { ok: false, error: `进程探测失败：${String(data.error ?? "未知错误")}`, processes: [], listeners: [] };
      }
      const validList = (value) => Array.isArray(value) || (!!value && typeof value === "object");
      if (!validList(data?.processes) || !validList(data?.listeners)) continue;
      const rawProcesses = asArray(data.processes);
      const rawListeners = asArray(data.listeners);
      const processes = normalizeProcessTable(rawProcesses);
      const listeners = normalizeListeners(rawListeners);
      const idleRows = rawProcesses.filter((row) => (row?.ProcessId ?? row?.pid ?? row?.PID) === 0 &&
        Number(row?.ParentProcessId ?? row?.ppid ?? row?.ParentPid) === 0 && !!String(row?.Name ?? row?.name ?? ""));
      if (!processes.length || processes.length + idleRows.length !== rawProcesses.length || listeners.length !== rawListeners.length ||
          processes.some((row) => !Number.isInteger(row.ppid) || !row.name)) continue;
      return {
        ok: true,
        error: null,
        processes,
        listeners,
      };
    } catch {
      /* 换下一个候选 */
    }
  }
  return {
    ok: false,
    error: `探测输出不是 JSON：${trimmed.slice(0, 160)}`,
    processes: [],
    listeners: [],
  };
}

/**
 * 宿主退出信号（计划 §4.8 第 4 条）：驱动进程里的子进程 `exit` 事件（`notify`）
 * 与短间隔存活轮询取先到者。resolve 出 `{ code, atMs, source }`；宿主不退出则永不 resolve。
 *
 * 单独用 exit 事件不够：`spawn` 的宿主若被别处结束、或事件在等待中途丢失，
 * 等待会一直挂到自己的超时；单独用轮询也不够：至少要等一个轮询周期才发现。
 * 两者一起才满足"数百毫秒内中止"。
 */
export function createHostExitSignal({
  isAlive = () => true,
  readExitCode = () => null,
  intervalMs = HOST_EXIT_POLL_MS,
  now = () => Date.now(),
  onExit = null,
  setTimer = setTimeout,
  clearTimer = clearTimeout,
} = {}) {
  let resolveSignal;
  const signal = new Promise((resolve) => {
    resolveSignal = resolve;
  });
  let settled = false;
  let timer = null;
  let polls = 0;
  let explicitCode;
  const clear = () => {
    if (timer !== null) {
      clearTimer(timer);
      timer = null;
    }
  };
  const settle = (source, code) => {
    if (settled) return;
    settled = true;
    clear();
    const value = code === undefined || code === null ? readExitCode() : code;
    const info = { code: value ?? null, atMs: now(), source };
    try {
      onExit?.(info);
    } catch {
      /* 记录回调失败不影响退出信号本身 */
    }
    resolveSignal(info);
  };
  const poll = () => {
    timer = null;
    if (settled) return;
    polls++;
    let alive = true;
    try {
      alive = isAlive() !== false;
    } catch {
      alive = false;
    }
    if (!alive) {
      settle("poll");
      return;
    }
    timer = setTimer(poll, Math.max(1, Math.round(intervalMs)));
  };
  return {
    signal,
    start() {
      if (!settled && timer === null) timer = setTimer(poll, 0);
      return this;
    },
    /** 由驱动侧的 `child.on("exit")` 调用；即使退出码为 null（信号终止）也要触发。 */
    notify(code) {
      if (code !== undefined && code !== null) explicitCode = code;
      settle("exit-event", explicitCode);
      return this;
    },
    stop() {
      clear();
      return this;
    },
    isSettled: () => settled,
    exitInfo: () => (settled ? { code: explicitCode ?? null } : null),
    get polls() {
      return polls;
    },
  };
}

/**
 * 让一个可能不可取消的等待（`connectOverCDP`、`fetch`、重试间隔）在
 * 「目标完成」「宿主退出」「预算耗尽」之间取先到者。
 *
 * 取消分支抛出 `HostExitError` / `BudgetExhaustedError`，并在**取消当下**执行
 * `onCancel`（例如 `AbortController.abort()`）——不能等到任务自己迟到结束才清理，
 * 否则被取消的请求会继续挂着。迟到的成功结果不返回给调用方，而是交给
 * `onLateResult` 收尾（例如 `browser.close()`），这样旧连接既不会被当成新的尝试结果，
 * 也不会悬空。
 */
export function awaitWithHostExit({
  task,
  hostExit = null,
  timeoutMs = 0,
  timeoutDetail = "",
  onCancel = null,
  onLateResult = null,
  onAbandon = null,
  setTimer = setTimeout,
  clearTimer = clearTimeout,
} = {}) {
  const waitMs = Math.max(0, Math.round(Number(timeoutMs) || 0));
  if (waitMs <= 0) {
    // 预算已耗尽：不启动新的等待/连接（§6.2 行 5）。此时底层还没开始，直接给出取消结论。
    runCallback(onCancel, { kind: "budget-exhausted", timeoutMs: 0, detail: timeoutDetail });
    return Promise.reject(new BudgetExhaustedError({ timeoutMs: 0, detail: timeoutDetail }));
  }
  const lateResult = typeof onLateResult === "function" ? onLateResult : onAbandon;
  return new Promise((resolve, reject) => {
    let settled = false;
    let timer = null;
    const finish = (action, cancelReason = null) => {
      if (settled) return;
      settled = true;
      if (timer !== null) {
        clearTimer(timer);
        timer = null;
      }
      if (cancelReason !== null) runCallback(onCancel, cancelReason);
      action();
    };
    timer = setTimer(
      () =>
        finish(
          () => reject(new BudgetExhaustedError({ timeoutMs: waitMs, detail: timeoutDetail })),
          { kind: "timeout", timeoutMs: waitMs, detail: timeoutDetail },
        ),
      waitMs,
    );
    const observed = Promise.resolve()
      .then(task)
      .then(
        (value) => ({ ok: true, value }),
        (error) => ({ ok: false, error }),
      );
    if (hostExit?.signal) {
      hostExit.signal.then(
        (info) =>
          finish(() => reject(new HostExitError(info)), { kind: "host-exit", info }),
        () => {},
      );
    }
    observed.then((result) => {
      if (settled) {
        // 已经被取消：迟到的成功结果交给收尾逻辑，不回传
        if (result.ok) runCallback(lateResult, result.value);
        return;
      }
      finish(() => (result.ok ? resolve(result.value) : reject(result.error)));
    });
  });
}

/** 回调失败不影响主流程：取消结论已经确定，清理异常不能改变它。 */
function runCallback(callback, value) {
  if (typeof callback !== "function") return;
  try {
    callback(value);
  } catch {
    /* 忽略回调异常 */
  }
}

/**
 * 在剩余预算内建立 CDP 连接（§4.8 第 4 条）：
 *   - 底层 `connectOverCDP` 显式拿到同一份超时（`{ timeout }`），不会在外层结束后继续等；
 *   - 竞速失败后迟到的连接交给 `close()`，既不悬空，也不会被当成新的尝试结果。
 */
export function connectWithBudget({
  connect,
  url,
  timeoutMs,
  hostExit = null,
  timeoutDetail = "",
} = {}) {
  return awaitWithHostExit({
    task: () => connect(url, { timeout: timeoutMs }),
    hostExit,
    timeoutMs,
    timeoutDetail,
    onLateResult: (browser) => {
      try {
        Promise.resolve(browser?.close?.()).catch(() => {});
      } catch {
        /* 取消后的清理失败不改变本次失败结论 */
      }
    },
  });
}

/**
 * 一次进程/监听表探测（沿用一次 PowerShell 调用，§4.8 第 6 条）：
 *   - 自身超时取 `min(PROBE_TIMEOUT_MS, 本次启动剩余预算)`；预算耗尽时**不 spawn**；
 *   - 宿主退出信号先到时立刻结束本次探测并终止 PowerShell（由调用方的决策点抛出带退出码的错误）。
 * 返回 `{ ok, processes, listeners, ms, timeout_ms, error, hostExited? }`；探测失败不抛错。
 */
export function createProbeFn({
  spawnFn,
  shell = PROBE_SHELL,
  spawnArgs = probeSpawnArgs,
  ownTimeoutMs = PROBE_TIMEOUT_MS,
  now = () => Date.now(),
  setTimer = setTimeout,
  clearTimer = clearTimeout,
} = {}) {
  if (typeof spawnFn !== "function") throw new Error("createProbeFn 需要注入 spawn 实现");
  return function probe({ deadlineMs = null, hostExit = null } = {}) {
    return new Promise((resolve) => {
      const startedAt = now();
      const timeoutMs = clampTimeoutToBudget({ timeoutMs: ownTimeoutMs, deadlineMs, nowMs: startedAt });
      if (timeoutMs <= 0) {
        resolve({
          ok: false,
          error: `本次启动剩余预算已耗尽，不开启新的探测（自身超时 ${ownTimeoutMs} ms 被截断）`,
          processes: [],
          listeners: [],
          timeout_ms: 0,
          ms: 0,
        });
        return;
      }
      let child;
      try {
        child = spawnFn(shell, spawnArgs(), { windowsHide: true });
      } catch (e) {
        resolve({
          ok: false,
          error: `探测进程启动失败：${String(e?.message ?? e)}`,
          processes: [],
          listeners: [],
          timeout_ms: timeoutMs,
          ms: now() - startedAt,
        });
        return;
      }
      let out = "";
      let err = "";
      let done = false;
      let timer = null;
      const finish = (result) => {
        if (done) return;
        done = true;
        if (timer !== null) clearTimer(timer);
        resolve({ ...result, timeout_ms: timeoutMs, ms: now() - startedAt });
      };
      timer = setTimer(() => {
        try {
          child.kill();
        } catch {}
        finish({
          ok: false,
          error: `探测自身超过 ${timeoutMs} ms（已按本次启动剩余预算截断），已终止本次探测`,
          processes: [],
          listeners: [],
        });
      }, timeoutMs);
      if (child.stdout && child.stderr) {
        child.stdout.on("data", (d) => (out += d));
        child.stderr.on("data", (d) => (err += d));
      }
      child.on("error", (e) =>
        finish({
          ok: false,
          error: `探测进程错误：${String(e?.message ?? e)}`,
          processes: [],
          listeners: [],
        }),
      );
      child.on("close", (code, signal) => {
        const parsed = parseProbeOutput(out);
        if ((code !== undefined && code !== 0) || signal) {
          finish({ ok: false, processes: [], listeners: [], error: `进程探测异常退出：code=${code ?? "null"} signal=${signal ?? "null"}${err.trim() ? `；stderr: ${err.trim().slice(0, 200)}` : ""}` });
          return;
        }
        finish({
          ...parsed,
          error: parsed.error ? `${parsed.error}${err.trim() ? `；stderr: ${err.trim().slice(0, 200)}` : ""}` : null,
        });
      });
      if (hostExit?.signal) {
        hostExit.signal.then(
          (info) => {
            try {
              child.kill();
            } catch {}
            finish({
              ok: false,
              hostExited: true,
              hostExitCode: info?.code ?? null,
              error: `宿主已退出（退出码=${info?.code ?? "unknown"}），探测中止`,
              processes: [],
              listeners: [],
            });
          },
          () => {},
        );
      }
    });
  };
}

/**
 * 递归记录宿主后代（按父 PID），用于端口归属判定与关闭确认（计划 §4.8 第 2、3 条）。
 * 返回不含宿主自身的 PID 列表。
 */
/**
 * 应用家族进程名（小写比对）：宿主本体与 WebView2 渲染/配套进程。
 * 与 `stop()` 的残留身份校验同一份命名口径——PID 被复用后新进程名不在此列，
 * 就不会被当成"应用的后代"。
 */
export const APP_PROCESS_NAMES = Object.freeze(["tokenscope.exe", "msedgewebview2.exe"]);

/** 进程名是否属于应用家族（大小写无关）。 */
export function isAppProcessName(name) {
  return APP_PROCESS_NAMES.includes(String(name ?? "").trim().toLowerCase());
}

/**
 * 按进程名身份校验的后代遍历：只有当父进程本身属于应用家族时才接受其子进程。
 *
 * 为什么需要：进程表快照里 `hostPid` 可能在测量间隙被系统复用（既有事故记录：
 * "宿主 pid 752 干净退出后被复用，退出确认把 126 个系统进程当残留"）。此时直接
 * 按 ppid 全量递归会把 `csrss.exe` / `wininit.exe` / `services.exe` 这类 Session-0
 * 系统进程当成应用后代。这里先验证宿主行本身属于应用家族，再逐层只通过应用
 * 家族父进程展开——真实的"应用拉起外部进程"仍是宿主的直接子进程，照样会被
 * 算进来，不会漏判。
 *
 * 返回 `{ resolved, descendants }`：`resolved === false` 表示快照里找不到宿主行、
 * 或宿主行名字不是应用家族（PID 已被复用 / 探测数据不可信）——调用方必须按
 * "身份不可用"处理，不得当成"没有后代"而静默通过。
 */
export function collectAppDescendants(processes, rootPid) {
  const hostPid = Number(rootPid);
  if (!Number.isInteger(hostPid) || hostPid <= 0) {
    return { resolved: false, descendants: [] };
  }
  const rows = (processes ?? []).filter((p) => Number.isInteger(p?.pid) && p.pid > 0);
  const hostRow = rows.find((row) => row.pid === hostPid);
  if (!hostRow || !isAppProcessName(hostRow.name)) {
    return { resolved: false, descendants: [] };
  }
  const found = new Set();
  let frontier = [hostPid];
  while (frontier.length) {
    const next = [];
    for (const parent of frontier) {
      for (const row of rows) {
        if (row.ppid !== parent || row.pid === hostPid || found.has(row.pid)) continue;
        found.add(row.pid);
        // 只有应用家族的父进程才继续向下展开（PID 复用幽灵树在第一步就被切断）
        if (isAppProcessName(row.name)) next.push(row.pid);
      }
    }
    frontier = next;
  }
  return { resolved: true, descendants: uniqueSortedPids([...found]) };
}

export function collectDescendants(processes, rootPid) {
  const hostPid = Number(rootPid);
  if (!Number.isInteger(hostPid) || hostPid <= 0) return [];
  const rows = (processes ?? []).filter((p) => Number.isInteger(p?.pid) && p.pid > 0);
  const byPid = new Map(rows.map((row) => [row.pid, row]));
  const found = new Set();
  let frontier = [hostPid];
  while (frontier.length) {
    const next = [];
    for (const parent of frontier) {
      for (const row of rows) {
        if (row.ppid !== parent || row.pid === hostPid || found.has(row.pid)) continue;
        // Windows 的 ParentProcessId 是历史数字，不会因父进程退出而更新。父 PID 被
        // 新宿主复用时，创建时间早于新父进程的旧孩子不能被认领。
        const parentTime = byPid.get(parent)?.creationTime;
        if (validProcessCreationTime(parentTime) && validProcessCreationTime(row.creationTime) && row.creationTime < parentTime) continue;
        found.add(row.pid);
        next.push(row.pid);
      }
    }
    frontier = next;
  }
  return uniqueSortedPids([...found]);
}

/**
 * 记录宿主存活时见到的进程身份。只有从有可信创建时间的宿主沿完整父子链
 * 观察到的进程，才有资格在失败收尾时被终止；身份缺失仍保守计入退出等待。
 */
export function rememberProcessIdentities(record, processes) {
  const rows = (processes ?? []).filter((row) => Number.isInteger(row?.pid) && row.pid > 0);
  const byPid = new Map(rows.map((row) => [row.pid, row]));
  const root = byPid.get(record.hostPid);
  if (!root || String(root.name).toLowerCase() !== "tokenscope.exe") return [];
  record.processIdentities ??= [];
  const known = new Map(record.processIdentities.map((identity) => [identity.pid, identity]));
  let rootIdentity = known.get(root.pid);
  if (!rootIdentity) {
    const born = validProcessCreationTime(root.creationTime) ? Date.parse(root.creationTime) : NaN;
    rootIdentity = {
      pid: root.pid,
      name: root.name,
      creationTime: root.creationTime ?? null,
      trusted: Number.isFinite(born) && Number.isFinite(record.spawnedAtMs) && born >= record.spawnedAtMs,
    };
    record.processIdentities.push(rootIdentity);
    known.set(root.pid, rootIdentity);
  }
  if (validProcessCreationTime(rootIdentity.creationTime) && validProcessCreationTime(root.creationTime) && rootIdentity.creationTime !== root.creationTime) return [];
  const found = new Set();
  let frontier = [root.pid];
  while (frontier.length) {
    const next = [];
    for (const parent of frontier) {
      const parentRow = byPid.get(parent);
      const parentIdentity = known.get(parent);
      for (const row of rows) {
        if (row.ppid !== parent || row.pid === root.pid || found.has(row.pid)) continue;
        const parentTime = parentRow?.creationTime;
        const childTime = row.creationTime;
        if (validProcessCreationTime(parentTime) && validProcessCreationTime(childTime) && childTime < parentTime) continue;
        let identity = known.get(row.pid);
        if (identity && validProcessCreationTime(identity.creationTime) && validProcessCreationTime(childTime) && identity.creationTime !== childTime) continue;
        if (!identity) {
          identity = {
            pid: row.pid,
            name: row.name,
            creationTime: childTime ?? null,
            trusted: parentIdentity?.trusted === true && validProcessCreationTime(parentTime) && validProcessCreationTime(childTime),
          };
          record.processIdentities.push(identity);
          known.set(row.pid, identity);
        }
        found.add(row.pid);
        next.push(row.pid);
      }
    }
    frontier = next;
  }
  return uniqueSortedPids([...found]);
}

/** 未知身份保守等；仅当前创建时间明确不同，才认定旧 PID 对应的进程已退出。 */
export function descendantsAliveByIdentity(record, processes, isAlive = () => true) {
  const rows = new Map((processes ?? []).map((row) => [row.pid, row]));
  const identities = new Map((record.processIdentities ?? []).map((row) => [row.pid, row]));
  return uniqueSortedPids((record.descendantPids ?? []).filter((pid) => {
    if (!isAlive(pid)) return false;
    const before = identities.get(pid)?.creationTime;
    const current = rows.get(pid)?.creationTime;
    return !(validProcessCreationTime(before) && validProcessCreationTime(current) && before !== current);
  }));
}

/** 当前快照和首次记录均可核实且创建时间相同，才可尝试终止。 */
export function terminableProcessIdentities(record, snapshot) {
  if (!snapshot?.ok) return [];
  const rows = new Map((snapshot.processes ?? []).map((row) => [row.pid, row]));
  const wanted = new Set(mergePids(record.descendantPids, hostProcessExited(record) ? [] : [record.hostPid]));
  return (record.processIdentities ?? []).filter((identity) => {
    const row = rows.get(identity.pid);
    return wanted.has(identity.pid) && identity.trusted === true &&
      validProcessCreationTime(identity.creationTime) && row?.creationTime === identity.creationTime &&
      String(row.name).toLowerCase() === String(identity.name).toLowerCase();
  });
}

/** Node 的信号退出可能没有数字退出码，但退出事实不能因此丢失。 */
export function hostProcessExited(record) {
  return record?.hostExited === true || record?.hostExitCode != null || record?.hostSignal != null;
}

/** 隔离违例先通过本次 spawn 返回的进程句柄停止宿主，不按裸 PID 查杀。 */
export function terminateOwnedHostImmediately(instance) {
  const child = instance?.proc;
  const record = instance?.current;
  if (!record || instance?.attached || !child || child.pid !== record.hostPid || typeof child.kill !== "function") {
    return { requested: false, reason: "没有可确认的自有宿主句柄" };
  }
  if (child.exitCode != null || child.signalCode != null) return { requested: false, reason: "宿主已退出" };
  try {
    const requested = child.kill();
    return { requested: requested === true, reason: requested === true ? null : "句柄终止请求失败" };
  } catch (error) {
    return { requested: false, reason: String(error?.message ?? error).slice(0, 300) };
  }
}

/**
 * 持有目标进程句柄后再次比对创建时间，再用同一 Process 实例终止，避免
 * 快照到终止之间 PID 被复用。脚本只接受数字 PID 和规范 UTC 时间，不含路径。
 */
export function safeTerminateCommand(identities) {
  const targets = (identities ?? [])
    .filter((row) => Number.isInteger(row.pid) && row.pid > 4 && validProcessCreationTime(row.creationTime))
    .map((row) => `@{pid=${row.pid}; born='${row.creationTime}'}`);
  if (!targets.length) return "";
  return `$targets=@(${targets.join(",")}); foreach($t in $targets) { try { $p=Get-Process -Id $t.pid -ErrorAction Stop; $handle=$p.Handle; if ($p.StartTime.ToUniversalTime().ToString('yyyy-MM-ddTHH:mm:ss.ffffffZ') -eq $t.born) { $p.Kill() } } catch {} }`;
}

/** 只公开 PID、名称与创建时间，不记录进程命令行和路径。 */
export function residualProcessEvidence(pids, processes) {
  const rows = new Map((processes ?? []).map((row) => [row.pid, row]));
  return uniqueSortedPids(pids).map((pid) => ({
    pid,
    name: rows.get(pid)?.name ?? null,
    creation_time: rows.get(pid)?.creationTime ?? null,
  }));
}

/**
 * `State` 在 PowerShell 里是 `TcpState` 枚举，`ConvertTo-Json` 会序列化成数字
 * （Listen = 2），也可能直接给字符串。两种形态都要算监听者——实测只认字符串会把
 * 真实监听者全部漏掉，端点归属永远判成“无监听者”。
 */
const LISTEN_STATES = new Set(["listen", "2"]);

/** 监听指定端口的进程 PID（只算 Listen 状态）。 */
export function listenersOnPort(listeners, port) {
  const wanted = Number(port);
  return uniqueSortedPids(
    (listeners ?? [])
      .filter(
        (l) =>
          Number(l?.port) === wanted &&
          LISTEN_STATES.has(String(l?.state ?? "Listen").toLowerCase()),
      )
      .map((l) => l.pid),
  );
}

/**
 * 端点归属判定（计划 §4.8 第 3 条）：监听者必须是宿主或本次已记录的后代。
 * 无监听者 → `none`（继续等）；出现任何不属于本次实例的监听者 → `foreign`（失败）。
 */
export function classifyPortOwner({ listenerPids, hostPid, descendantPids } = {}) {
  const pids = uniqueSortedPids(listenerPids);
  const host = Number(hostPid);
  const owned = new Set(uniqueSortedPids([host, ...(descendantPids ?? [])]));
  if (!pids.length) {
    return {
      kind: "none",
      listenerPids: [],
      ownedPids: [],
      foreignPids: [],
      detail: "端口没有监听者",
    };
  }
  const foreignPids = pids.filter((pid) => !owned.has(pid));
  const ownedPids = pids.filter((pid) => owned.has(pid));
  if (foreignPids.length) {
    return {
      kind: "foreign",
      listenerPids: pids,
      ownedPids,
      foreignPids,
      detail: `端口监听者 PID ${foreignPids.join(",")} 既不是宿主 ${host} 也不在已记录后代 [${[...(descendantPids ?? [])].join(",")}] 中`,
    };
  }
  const kind = pids.includes(host) ? "host" : "descendant";
  return {
    kind,
    listenerPids: pids,
    ownedPids,
    foreignPids: [],
    detail: `端口由${kind === "host" ? "宿主" : "已记录后代"} PID ${pids.join(",")} 监听`,
  };
}

/**
 * 启动阶段的下一步动作（计划 §4.8 第 2、3、4 条）：
 * 宿主退出立即失败并报退出码；外来监听者立即失败且不结束它；瞬断在预算内重试。
 */
export function connectDecision({
  error = null,
  hostExitCode = null,
  ownerKind = "none",
  ownerDetail = "",
  elapsedMs = 0,
  budgetMs = CDP_READY_BUDGET_MS,
} = {}) {
  if (hostExitCode !== null && hostExitCode !== undefined) {
    return {
      action: "fail",
      kind: "host-exited",
      detail: hostExitDetail({ code: hostExitCode }),
      retryAfterMs: 0,
    };
  }
  if (ownerKind === "foreign") {
    return {
      action: "fail",
      kind: "foreign-listener",
      detail: `端口归属不符：${ownerDetail}；不连接、不结束外来进程`,
      retryAfterMs: 0,
    };
  }
  if (error && !isRetryableConnectError(error)) {
    return {
      action: "fail",
      kind: "connect-error",
      detail: `连接失败且不属于可重试瞬断：${error}`,
      retryAfterMs: 0,
    };
  }
  if (elapsedMs >= budgetMs) {
    return {
      action: "fail",
      kind: "budget-exhausted",
      detail: `启动预算 ${budgetMs} ms 用尽（已用 ${Math.round(elapsedMs)} ms）${error ? `；最后一次错误：${error}` : ""}`,
      retryAfterMs: 0,
    };
  }
  return {
    action: "retry",
    kind: error
      ? "transient-connect-error"
      : ownerKind === "none"
        ? "no-listener"
        : "not-connected",
    detail: error
      ? `可重试瞬断：${error}`
      : ownerKind === "none"
        ? "端口尚无监听者，继续等待"
        : "端点已存在但尚未连接成功",
    retryAfterMs: CONNECT_RETRY_INTERVAL_MS,
  };
}

/** 应用页面 target：沿用现有 `/tauri/i` 匹配（计划 §19 保留）。 */
export function pickTauriTarget(urls) {
  const list = (urls ?? []).filter((u) => typeof u === "string");
  return list.find((u) => /tauri/i.test(u)) ?? null;
}

/** target 列表文案：等待超时与失败证据都要记录它（计划 §6.2）。 */
export function describeTargets(urls) {
  const list = (urls ?? []).filter((u) => typeof u === "string");
  return list.length ? list.map((u) => JSON.stringify(u)).join(", ") : "（当前没有 target）";
}

/** 页面 target 阶段的下一步动作；阶段上限 20 秒，超时把 target 列表写进证据。 */
export function pageTargetDecision({
  hostExitCode = null,
  urls = [],
  elapsedMs = 0,
  budgetMs = PAGE_TARGET_BUDGET_MS,
} = {}) {
  if (hostExitCode !== null && hostExitCode !== undefined) {
    return {
      action: "fail",
      kind: "host-exited",
      detail: `宿主在等待页面 target 时退出（退出码=${hostExitCode}）`,
    };
  }
  const target = pickTauriTarget(urls);
  if (target) return { action: "found", kind: "tauri-target", detail: target, target };
  if (elapsedMs >= budgetMs) {
    return {
      action: "fail",
      kind: "target-timeout",
      detail: `没有 tauri 页面 target（等待 ${budgetMs} ms；现有 target：${describeTargets(urls)}）`,
      targets: [...urls],
    };
  }
  return {
    action: "retry",
    kind: "waiting-target",
    detail: `等待 tauri 页面 target（现有：${describeTargets(urls)}）`,
  };
}

/** 原始 target 列表里的 page 候选（只认 type=page；iframe/service_worker 等不算页面归属）。 */
function rawPageTargets(rawTargets) {
  if (!Array.isArray(rawTargets)) return [];
  return rawTargets.filter((t) => t && t.type === "page" && typeof t.url === "string");
}

/**
 * 原始 target 列表（/json/list）判定：与 pageTargetDecision 同一失败语义，但归属依据是
 * WebView2 的权威 target url，而不是 Playwright 的 frame 提交 URL。
 *
 * 背景（2026-11-11 run 42943893611 attempt 1 取证）：WebView2 在 NavigationStarting 就把
 * target url 改成应用地址（提交尚未发生），frame 要等提交完成才更新；慢提交轮里
 * Playwright 的 page.url() 全程只有 about:blank，驱动在 20 秒预算耗尽时误杀健康启动
 * （实测提交在失败 1.9 秒后完成、页面正常运行）。原始列表与 Playwright 列表共用
 * `/tauri/i` 匹配与同一 20 秒预算：target 不存在时照样在预算内失败，断言不放宽。
 */
export function rawTargetDecision({
  hostExitCode = null,
  rawTargets = null,
  rawTargetsError = null,
  elapsedMs = 0,
  budgetMs = PAGE_TARGET_BUDGET_MS,
} = {}) {
  if (hostExitCode !== null && hostExitCode !== undefined) {
    return {
      action: "fail",
      kind: "host-exited",
      detail: `宿主在等待页面 target 时退出（退出码=${hostExitCode}）`,
    };
  }
  const pages = rawPageTargets(rawTargets);
  const urls = pages.map((t) => t.url);
  const match = pickTauriTarget(urls);
  if (match) {
    const target = pages.find((t) => t.url === match);
    return {
      action: "found",
      kind: "tauri-raw-target",
      detail: match,
      target: { id: target.id ?? null, url: target.url },
    };
  }
  if (elapsedMs >= budgetMs) {
    return {
      action: "fail",
      kind: "target-timeout",
      detail: `没有 tauri 页面 target（等待 ${budgetMs} ms；原始 target：${describeTargets(urls)}${rawTargetsError ? `；列表请求失败：${rawTargetsError}` : ""}）`,
      targets: urls,
    };
  }
  return {
    action: "retry",
    kind: "waiting-target",
    detail: `等待 tauri 页面 target（原始：${describeTargets(urls)}${rawTargetsError ? `；列表请求失败：${rawTargetsError}` : ""}）`,
  };
}

/** 为单个页面建立 CDP 会话并读取 targetId；两次等待都受同一启动截止时刻约束。 */
async function readCdpTargetId({
  page,
  newCDPSession,
  hostExit = null,
  deadlineMs,
  now = Date.now,
  timeoutDetail = "按 targetId 定位页面",
}) {
  const remaining = () => Math.max(0, Math.round(deadlineMs - now()));
  let session = null;
  let released = false;
  const detach = (target) => {
    try {
      const pendingDetach = target?.detach?.();
      if (pendingDetach && typeof pendingDetach.catch === "function")
        pendingDetach.catch(() => {});
    } catch {
      /* 会话已断开：释放失败不改变既有结论 */
    }
  };
  const release = () => {
    if (released) return;
    released = true;
    detach(session);
  };

  session = await awaitWithHostExit({
    task: () => newCDPSession(page),
    hostExit,
    timeoutMs: remaining(),
    timeoutDetail: `${timeoutDetail}：建立 CDP 会话超过本次启动剩余预算`,
    onCancel: release,
    // 取消后才建成的会话立即释放，绝不再用于查询（`onCancel` 执行时会话还不存在）。
    onLateResult: (lateSession) => detach(lateSession),
  });
  try {
    const info = await awaitWithHostExit({
      task: () => session.send("Target.getTargetInfo"),
      hostExit,
      timeoutMs: remaining(),
      timeoutDetail: `${timeoutDetail}：Target.getTargetInfo 超过本次启动剩余预算`,
      onCancel: release,
      // 迟到结果只做收尾：不回到调用方，也不重复释放。
      onLateResult: release,
    });
    return info?.targetInfo?.targetId ?? null;
  } finally {
    release();
  }
}

/**
 * 按 CDP targetId 找到对应的 Playwright Page（PR #64 复核缺口修复）。
 *
 * `newCDPSession` 与 `Target.getTargetInfo` 都可能不返回：两者各自接入
 * `awaitWithHostExit`，共用调用方给定的启动截止时刻（页面阶段 20 秒与 65 秒总上限取严）。
 * 预算耗尽或宿主退出时立即失败（错误带 `abortedBy`，由调用方走失败收尾），取消当下释放
 * 已建立的会话；取消后迟到的会话/查询结果只做清理，不会被当成页面命中。
 *
 * 单个页面的普通会话错误（如 target 刚销毁）仍按瞬断跳过，返回 `null` 交给上层继续轮询。
 */
export async function findPageByTargetIdBounded({
  pages = [],
  targetId,
  cache = new Map(),
  newCDPSession,
  hostExit = null,
  deadlineMs = null,
  now = Date.now,
  timeoutDetail = "按 targetId 定位页面",
} = {}) {
  if (!targetId) return null;
  const wanted = String(targetId);
  const bounded =
    deadlineMs !== null &&
    deadlineMs !== undefined &&
    deadlineMs !== "" &&
    Number.isFinite(Number(deadlineMs));
  // 未受启动预算约束时仍给页面阶段同一上限兜底，避免出现无界等待。
  const deadline = bounded ? Number(deadlineMs) : now() + PAGE_TARGET_BUDGET_MS;
  for (const page of pages) {
    try {
      let id = cache.get(page) ?? null;
      if (!id) {
        id = await readCdpTargetId({
          page,
          newCDPSession,
          hostExit,
          deadlineMs: deadline,
          now,
          timeoutDetail,
        });
        cache.set(page, id);
      }
      if (id && id === wanted) return page;
    } catch (error) {
      if (error?.abortedBy) throw error;
      // 单个页面的会话失败（如 target 刚销毁）：跳过该页，下轮重查
    }
  }
  return null;
}

/**
 * 退出确认决策（计划 §4.8 第 2 条）：宿主与全部已记录后代退出、端口不再监听才算结束，
 * 上限 20 秒；超时返回残留 PID 列表。
 */
export function stopDecision({
  hostPid = null,
  hostExited = false,
  aliveDescendantPids = [],
  portListening = false,
  probeOk = true,
  elapsedMs = 0,
  timeoutMs = STOP_TIMEOUT_MS,
} = {}) {
  const host = Number(hostPid);
  const alive = uniqueSortedPids(aliveDescendantPids);
  const residualPids = uniqueSortedPids([...(hostExited ? [] : [host]), ...alive]);
  if (!probeOk && elapsedMs >= timeoutMs) {
    return {
      action: "timeout",
      kind: "process-probe-failed",
      residualPids,
      detail: `超过 ${timeoutMs} ms 仍无法核实进程身份，退出未确认`,
    };
  }
  if (probeOk && elapsedMs <= timeoutMs && hostExited && !residualPids.length && !portListening) {
    return {
      action: "done",
      kind: "exited-and-port-released",
      residualPids: [],
      detail: `宿主与后代已退出、端口已释放（${Math.round(elapsedMs)} ms）`,
    };
  }
  if (elapsedMs >= timeoutMs) {
    return {
      action: "timeout",
      kind: portListening ? "port-still-listening" : residualPids.length ? "processes-still-alive" : "exit-observation-timed-out",
      residualPids,
      detail: `超过 ${timeoutMs} ms 仍未确认退出：残留 PID [${residualPids.join(",") || "无"}]${portListening ? "；端口仍在监听" : ""}`,
    };
  }
  return {
    action: "wait",
    kind: "waiting-exit",
    residualPids,
    detail: `等待宿主与后代退出、端口释放（已等 ${Math.round(elapsedMs)} ms）`,
  };
}

/** 一次启动的证据骨架（计划 §4.8 第 5 条）。 */
export function createLaunchRecord({
  index,
  port,
  root = "",
  logPath = "",
  browserArgs = "",
  startedAtMs = Date.now(),
  role = "primary",
} = {}) {
  return {
    index,
    role,
    port,
    root,
    logPath,
    browserArgs,
    startedAtMs,
    startedAt: new Date(startedAtMs).toISOString(),
    // 启动预算（§4.8 第 4 条）：总上限与当前阶段上限取更严者作为一切等待的截止时刻
    launchDeadlineMs: null,
    phaseDeadlineMs: null,
    hostExitDetected: null,
    attached: false,
    hostPid: null,
    hostExitCode: null,
    hostExited: false,
    hostSignal: null,
    spawnError: null,
    // AC10：进程归属（两个进程都记录）与第二次启动的退出观察（exit* 字段 primary 为 null）
    owner: "acceptance-driver",
    parentPid: null,
    sameRoot: null,
    acceptanceIdentifier: null,
    exitElapsedMs: null,
    exitBudgetMs: null,
    exitWithinBudget: null,
    exitTimedOut: null,
    exitCanceled: null,
    descendantPids: [],
    portOwnerPids: [],
    ownerChecks: [],
    probes: [],
    attempts: [],
    pageTargets: [],
    pageTargetUrl: null,
    stageMs: { spawn: null, cdp_ready: null, page_target: null, total: null },
    stop: null,
    failure: null,
  };
}

/** 记录一次 PowerShell 探测：耗时与结果都进证据。 */
export function recordProbe(
  record,
  { atMs = 0, ms = 0, ok = true, error = null, listenerPids = [] } = {},
) {
  if (!record) return record;
  record.probes.push({
    at_ms: Math.round(atMs),
    ms: Math.round(ms),
    ok: !!ok,
    error: error ?? null,
  });
  record.portOwnerPids = mergePids(record.portOwnerPids, listenerPids);
  return record;
}

/** 记录一次连接尝试（时间与错误），重试成功时两次都要留在证据里。 */
export function recordConnectAttempt(
  record,
  { atMs = 0, phase = "cdp", ok = true, error = null, ms = 0, aborted = null } = {},
) {
  if (!record) return record;
  record.attempts.push({
    at_ms: Math.round(atMs),
    phase,
    ok: !!ok,
    error: error ?? null,
    ms: Math.round(ms),
    // 被宿主退出/预算取消的尝试单独标注，便于从证据里区分"自己超时"与"被中止"
    aborted: aborted ?? null,
  });
  return record;
}

/** 记录一次端口归属核实。 */
export function recordOwnerCheck(record, { atMs = 0, owner, probe_ms = 0 } = {}) {
  if (!record) return record;
  record.ownerChecks.push({
    at_ms: Math.round(atMs),
    kind: owner?.kind ?? "unknown",
    listener_pids: [...(owner?.listenerPids ?? [])],
    foreign_pids: [...(owner?.foreignPids ?? [])],
    probe_ms: Math.round(probe_ms),
  });
  return record;
}

/** 宿主日志尾部：失败证据要能直接看到应用为什么没起来（计划 §4.8 第 5 条）。 */
export function hostLogTail(text, { maxLines = 80, maxChars = 6000 } = {}) {
  const lines = String(text ?? "").split(/\r?\n/);
  const tail = lines.slice(Math.max(0, lines.length - maxLines));
  let body = tail.join("\n");
  if (body.length > maxChars) body = `…${body.slice(body.length - maxChars)}`;
  return body;
}

/** `launches[]`：序号、端口、宿主 PID 与退出码、后代 PID、端口所属 PID、尝试、target、阶段耗时。 */
export function buildLaunchesEvidence(records) {
  return (records ?? []).map((record) => ({
    index: record.index,
    role: record.role ?? "primary",
    port: record.port,
    attached: record.attached === true,
    host_pid: record.hostPid,
    host_exit_code: record.hostExitCode,
    host_signal: record.hostSignal ?? null,
    host_exit_detected: record.hostExitDetected ? { ...record.hostExitDetected } : null,
    root: record.root,
    owner: record.owner ?? "acceptance-driver",
    parent_pid: record.parentPid ?? null,
    same_root: record.sameRoot ?? null,
    acceptance_identifier: record.acceptanceIdentifier ?? null,
    exit_elapsed_ms: record.exitElapsedMs ?? null,
    exit_budget_ms: record.exitBudgetMs ?? null,
    exit_within_budget: record.exitWithinBudget ?? null,
    exit_timed_out: record.exitTimedOut ?? null,
    exit_canceled: record.exitCanceled ?? null,
    exit_confirmed: record.exitConfirmed ?? null,
    exit_before_terminate: record.exitBeforeTerminate ?? null,
    exit_after_terminate: record.exitAfterTerminate ?? null,
    terminate_requested: record.terminateRequested ?? null,
    terminate_error: record.terminateError ?? null,
    terminate_unconfirmed: record.terminateUnconfirmed ?? null,
    spawn_error: record.spawnError ?? null,
    budget_ms:
      Number.isFinite(Number(record.launchDeadlineMs)) && Number.isFinite(Number(record.startedAtMs))
        ? Math.round(Number(record.launchDeadlineMs) - Number(record.startedAtMs))
        : null,
    descendant_pids: [...record.descendantPids],
    process_identities: (record.processIdentities ?? []).map((identity) => ({
      pid: identity.pid,
      name: identity.name,
      creation_time: identity.creationTime ?? null,
      trusted: identity.trusted === true,
    })),
    port_owner_pids: [...record.portOwnerPids],
    browser_args: record.browserArgs,
    page_target_url: record.pageTargetUrl,
    page_targets: [...record.pageTargets],
    raw_targets: record.rawTargets ?? null,
    raw_targets_error: record.rawTargetsError ?? null,
    page_target_attachment: record.pageTargetAttachment ?? null,
    runtime_version: record.runtimeVersion ?? null,
    page_observations: record.pageObservations ?? [],
    startup_events: record.startupEvents ?? [],
    startup_events_error: record.startupEventsError ?? null,
    invalid_startup_markers: record.invalidStartupMarkers ?? 0,
    startup_page_events: record.pageEvents ?? [],
    startup_diagnostics: record.startupDiagnostics ?? null,
    connect_attempts: record.attempts.map((a) => ({ ...a })),
    owner_checks: record.ownerChecks.map((c) => ({ ...c })),
    probes: record.probes.map((p) => ({ ...p })),
    stage_ms: { ...record.stageMs },
    started_at: record.startedAt,
    failure: record.failure,
    stop: record.stop,
  }));
}
