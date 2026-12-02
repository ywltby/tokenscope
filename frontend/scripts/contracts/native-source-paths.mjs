// 原生主线场景：在隔离根中预置一个应用的历史自定义配置与用量，
// 经设置界面二次确认后重置，保留已采集历史。默认根继续自动采集；
// 正常退出/重启后设置持久，同一请求不再次计数。
// S00 生命周期约束同样适用：关闭/退出/等待各打阶段标记，同步命令 30 秒上限。
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { isDeepStrictEqual } from "node:util";
import { parse as parseToml, stringify as stringifyToml } from "smol-toml";
import {
  closeBrowserBounded,
  ensureNotCanceled,
  spawnSyncBounded,
} from "../lib/native-scenario.mjs";

const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms));
const manualSource = (root) => path.join(root, "sources-extra", "claude-manual");
const MANUAL_FIXTURE_RECORD = "before-reset";
const fixtureRecordId = (suffix) => `ui-source-paths-${suffix}`;

export function readManualFixtureRequest(page) {
  return page.evaluate(async (recordId) => {
    const root = document.querySelector("[data-summary-query]");
    const queryId = root?.getAttribute("data-summary-query");
    if (!queryId || root.getAttribute("data-events-query") !== queryId) return null;
    const requests = Number(root.getAttribute("data-requests"));
    let result;
    try {
      result = await window.__TAURI_INTERNALS__.invoke("query_events", { queryId, limit: 100 });
    } catch (error) {
      // 自动采集可以在 DOM 更新与调用之间淘汰该查询；下一次读取新批次。
      if (String(error?.message ?? error).includes("query_expired")) return null;
      throw error;
    }
    if (
      root.getAttribute("data-summary-query") !== queryId ||
      root.getAttribute("data-events-query") !== queryId
    ) {
      return null;
    }
    const rows = result.rows.filter((row) => row.record_id === recordId);
    return {
      queryId,
      requests,
      count: rows.length,
      row:
        rows.length === 1
          ? {
              id: rows[0].row_id,
              agent: rows[0].agent,
              tokens: [rows[0].input, rows[0].output, rows[0].cache_write, rows[0].cache_read],
            }
          : null,
    };
  }, fixtureRecordId(MANUAL_FIXTURE_RECORD));
}

function writeSyntheticUsage(root, record, { append = false } = {}) {
  const dir = path.join(root, "ui-source-paths");
  fs.mkdirSync(dir, { recursive: true });
  const event = {
    type: "assistant",
    timestamp: new Date().toISOString(),
    sessionId: fixtureRecordId(record),
    cwd: "C:/acceptance/workspace/ui-source-paths",
    message: {
      id: fixtureRecordId(record),
      model: "claude-sonnet-4-5",
      usage: {
        input_tokens: 210,
        output_tokens: 13,
        cache_creation_input_tokens: 11,
        cache_read_input_tokens: 7,
      },
    },
  };
  fs.writeFileSync(path.join(dir, "synthetic.jsonl"), JSON.stringify(event) + "\n", {
    encoding: "utf8",
    flag: append ? "a" : "w",
  });
}

export function prepareSourcePathsScenario(root) {
  const settingsPath = path.join(root, "tokenscope", "settings.toml");
  const settings = parseToml(fs.readFileSync(settingsPath, "utf8"));
  const manual = manualSource(root);
  settings.sources.claude = {
    enabled: settings.sources.claude.enabled,
    auto_discover: true,
    excluded_auto_paths: [],
    additional_paths: [{ path: manual, enabled: true }],
  };
  delete settings.sources.codex.dir;
  fs.writeFileSync(settingsPath, stringifyToml(settings), "utf8");
  writeSyntheticUsage(manual, MANUAL_FIXTURE_RECORD);
}

export async function nativeSourcePaths({ inst, ck, ev, markStage, markStageDone, isCanceled }) {
  const page = () => inst.page;
  const root = () => page().locator("[data-summary-query]");
  const click = async (locator) => {
    await locator.scrollIntoViewIfNeeded();
    await locator.evaluate((el) => el.scrollIntoView({ block: "center" }));
    await locator.click();
  };
  const navigate = (label) =>
    click(
      page().locator('[aria-label="页面切换"]').getByRole("radio", { name: label, exact: true }),
    );
  const section = (label) =>
    click(
      page()
        .locator('[aria-label="设置分区"]')
        .getByRole("button", { name: label, exact: true })
        .or(
          page()
            .locator('[aria-label="设置分区"]')
            .getByRole("radio", { name: label, exact: true }),
        ),
    );
  const interval = async (label) => {
    await click(page().locator('[aria-label="自动读取间隔"]'));
    await click(
      page()
        .locator(".n-base-select-option")
        .filter({ hasText: new RegExp(`^${label}$`) }),
    );
  };
  const settingsPath = path.join(inst.root, "tokenscope", "settings.toml");
  const waitUntil = async (predicate, timeout = 20000) => {
    const deadline = Date.now() + timeout;
    while (!(await predicate())) {
      if (Date.now() >= deadline) throw new Error("native UI condition timed out");
      if (inst.proc.exitCode !== null) throw new Error("native application exited");
      await sleep(100);
    }
  };
  const savedInterval = (secs) =>
    new RegExp(`^collect_interval_secs\\s*=\\s*${secs}\\s*$`, "m").test(
      fs.readFileSync(settingsPath, "utf8"),
    );
  const readSettings = () => parseToml(fs.readFileSync(settingsPath, "utf8"));
  const sourcesPanel = () => page().locator('[data-section="sources"]');
  const sourceRow = (agent) => sourcesPanel().locator(`.source-block[data-agent="${agent}"]`);
  const resetRow = () => sourceRow("claude").locator(".source-legacy-row");
  const resetDialog = () => page().locator('.source-reset-dialog[role="dialog"]');
  const agents = ["claude", "codex", "workbuddy", "workbuddy-ai", "antigravity-cli"];
  const manualDir = manualSource(inst.root);
  const claudeDefault = path.join(inst.root, "sources", "claude", "projects");
  const codexDefault = path.join(inst.root, "sources", "codex", "sessions");
  const antigravityDefault = path.join(inst.root, "sources", "antigravity-cli");
  const normalize = (value) => value.toLowerCase().replaceAll("\\", "/");
  const hasTechnicalPath = (rows, expected) => {
    // CI 临时根也可能采用 8.3 短名。只规范化属于验收根的期望路径，
    // 绝不跟随 UI 渲染的任意路径。
    const canonical = fs.realpathSync.native(expected);
    return rows.some((row) =>
      [expected, canonical].some((p) => normalize(row).includes(normalize(p))),
    );
  };
  const technicalPaths = async (includeManual) => {
    await section("用量数据");
    const details = page().locator('[data-section="usage"] .tech-collapse');
    if (!(await details.locator(".tech-line").first().isVisible())) {
      await click(details.getByText("技术详情", { exact: true }));
    }
    await details.locator(".tech-line").first().waitFor({ state: "visible" });
    let rows;
    await waitUntil(async () => {
      rows = await details.locator(".tech-line").allInnerTexts();
      return (
        [claudeDefault, codexDefault, antigravityDefault].every((p) => hasTechnicalPath(rows, p)) &&
        hasTechnicalPath(rows, manualDir) === includeManual
      );
    });
    return rows;
  };
  const closeForRestart = async () => {
    const action = fileURLToPath(
      new URL("../../../scripts/native-window-action.ps1", import.meta.url),
    );
    ensureNotCanceled(isCanceled, "close-command");
    markStage("close-command");
    const result = spawnSyncBounded(
      "pwsh",
      ["-NoProfile", "-File", action, "-ProcessId", String(inst.proc.pid), "-Action", "close"],
      { action: "window-close", stage: "close-command" },
    );
    markStageDone("close-command");
    if (result.status !== 0 || !/CLOSED true/i.test(result.stdout))
      throw new Error(`WM_CLOSE failed: ${result.stderr} ${result.stdout}`);
    ensureNotCanceled(isCanceled, "click-quit");
    markStage("click-quit");
    await click(
      page().locator(".close-dialog").getByRole("button", { name: "直接退出", exact: true }),
    );
    markStageDone("click-quit");
    markStage("wait-host-exit");
    const deadline = Date.now() + 15000;
    while (inst.proc.exitCode === null && Date.now() < deadline) await sleep(100);
    markStageDone("wait-host-exit");
    if (inst.proc.exitCode !== 0)
      throw new Error(`restart requires clean exit, got ${inst.proc.exitCode}`);
    await closeBrowserBounded(inst.browser);
  };

  await inst.waitForData();
  await inst.setWindowSize(980, 620);
  let manualBefore;
  await waitUntil(async () => {
    manualBefore = await readManualFixtureRequest(page());
    return !!manualBefore;
  });
  const before = manualBefore.requests;
  ev.requests_before = before;
  ev.manual_request_before_reset = manualBefore;
  ck.add(
    "manual_fixture_is_collected_before_reset",
    manualBefore.count === 1 &&
      /^event:\d+$/.test(manualBefore.row?.id ?? "") &&
      manualBefore.row?.agent === "claude-code" &&
      isDeepStrictEqual(manualBefore.row.tokens, [210, 13, 11, 7]),
    JSON.stringify(manualBefore),
  );
  // 先把读取间隔降到 5 秒（设置保存路径，与 ui-refresh 相同；不算手动刷新），
  // 让后续"真实下一轮"的等待有确定上界。
  await navigate("设置");
  await section("数据源");
  await interval("5 秒");
  await waitUntil(
    async () => savedInterval(5) && (await page().locator(".interval-row .tz-state").count()) === 0,
  );

  await resetRow().waitFor({ state: "visible" });
  const switches = await Promise.all(
    agents.map(async (agent) => [agent, await sourceRow(agent).getByRole("switch").count()]),
  );
  ck.add(
    "only_one_switch_per_source_and_interval_precedes_sources",
    switches.every(([, count]) => count === 1) &&
      (await sourcesPanel()
        .locator('[id^="source-add-"], .source-row, .effective-path')
        .count()) === 0 &&
      (await sourcesPanel().evaluate((el) => {
        const interval = el.querySelector(".interval-row");
        const first = el.querySelector(".source-block");
        return !!(
          interval &&
          first &&
          interval.compareDocumentPosition(first) & Node.DOCUMENT_POSITION_FOLLOWING
        );
      })),
    JSON.stringify(switches),
  );
  ck.add(
    "only_claude_has_custom_source_reset",
    (await sourcesPanel().locator(".source-legacy-row").count()) === 1 &&
      (await resetRow().getByRole("button").count()) === 1,
    manualDir,
  );
  const pathsBefore = await technicalPaths(true);
  ck.add(
    "effective_paths_remain_visible_in_technical_details",
    [claudeDefault, codexDefault, antigravityDefault, manualDir].every((p) =>
      hasTechnicalPath(pathsBefore, p),
    ),
    JSON.stringify(pathsBefore),
  );
  await section("数据源");
  const preReset = readSettings().sources;
  await click(resetRow().getByRole("button"));
  await resetDialog().waitFor({ state: "visible" });
  await click(resetDialog().getByRole("button", { name: "取消", exact: true }));
  await resetDialog().waitFor({ state: "hidden" });
  ck.add(
    "cancel_reset_keeps_custom_config",
    isDeepStrictEqual(readSettings().sources, preReset) && (await resetRow().isVisible()),
    "取消未写入来源配置",
  );
  const configWasReset = (config) =>
    config?.enabled === preReset.claude.enabled &&
    config.auto_discover === true &&
    config.dir === undefined &&
    config.additional_paths?.length === 0 &&
    config.excluded_auto_paths?.length === 0;
  await click(resetRow().getByRole("button"));
  await resetDialog().waitFor({ state: "visible" });
  await click(resetDialog().getByRole("button", { name: "确认重置", exact: true }));
  await waitUntil(async () => configWasReset(readSettings().sources.claude));
  await resetDialog().waitFor({ state: "hidden" });
  await resetRow().waitFor({ state: "hidden" });
  const postReset = readSettings().sources;
  ck.add(
    "reset_keeps_switch_and_other_sources",
    configWasReset(postReset.claude) &&
      agents
        .filter((agent) => agent !== "claude")
        .every((agent) => {
          const key = agent.replaceAll("-", "_");
          return isDeepStrictEqual(postReset[key], preReset[key]);
        }),
    JSON.stringify(postReset.claude),
  );
  const pathsAfter = await technicalPaths(false);
  ck.add(
    "default_paths_remain_and_custom_path_is_removed",
    !hasTechnicalPath(pathsAfter, manualDir) &&
      [claudeDefault, codexDefault, antigravityDefault].every((p) =>
        hasTechnicalPath(pathsAfter, p),
      ),
    JSON.stringify(pathsAfter),
  );

  // 历史总数不减，随后默认根的请求应正常进入，已移除的根不再采集。
  await navigate("汇总");
  let manualAfter;
  await waitUntil(async () => {
    manualAfter = await readManualFixtureRequest(page());
    return !!manualAfter && manualAfter.queryId !== manualBefore.queryId;
  });
  ev.manual_request_after_reset = manualAfter;
  ck.add(
    "saved_usage_remains_after_reset",
    manualBefore.count === 1 &&
      manualAfter.count === 1 &&
      manualAfter.requests === before &&
      isDeepStrictEqual(manualAfter.row, manualBefore.row),
    JSON.stringify({ before: manualBefore, after: manualAfter }),
  );
  const writtenAt = Date.now();
  writeSyntheticUsage(manualDir, "removed-root-not-collected", { append: true });
  writeSyntheticUsage(claudeDefault, "default-root-after-reset");

  // 3) 真实下一轮自动读取：统计 +1（不点击刷新），汇总/明细同一查询。
  await waitUntil(
    async () => Number(await root().getAttribute("data-requests")) === before + 1,
    90000,
  );
  ev.autoVisibleLatencyMs = Date.now() - writtenAt;
  ck.add(
    "synthetic_usage_visible_without_manual_refresh",
    true,
    `requests ${before} -> ${before + 1}; ${ev.autoVisibleLatencyMs} ms`,
  );
  ck.add(
    "same_query_visible",
    (await root().getAttribute("data-summary-query")) ===
      (await root().getAttribute("data-events-query")),
    await root().getAttribute("data-summary-query"),
  );
  await page().screenshot({ path: path.join(inst.opts.shots, "ui-source-paths-reset.png") });

  // 4) 正常退出并重启（真实 WM_CLOSE → 点击「直接退出」→ 退出码 0）。
  await closeForRestart();
  await inst.launch();
  await inst.waitForData();

  // 5) 重启后没有旧配置提示，实际默认目录仍可核对。
  await navigate("设置");
  await section("数据源");
  await sourceRow("claude").getByRole("switch").waitFor({ state: "visible" });
  const technicalAfterRestart = await technicalPaths(false);
  ck.add(
    "reset_persists_after_restart",
    configWasReset(readSettings().sources.claude) &&
      (await resetRow().count()) === 0 &&
      !hasTechnicalPath(technicalAfterRestart, manualDir) &&
      [claudeDefault, codexDefault, antigravityDefault].every((p) =>
        hasTechnicalPath(technicalAfterRestart, p),
      ),
    JSON.stringify(technicalAfterRestart),
  );

  // 6) 同一请求不再次计数：等过至少两轮采集窗口（5 秒间隔）再断言计数不变。
  await navigate("汇总");
  await waitUntil(
    async () => Number(await root().getAttribute("data-requests")) === before + 1,
    30000,
  );
  const stabilityStartedAt = Date.now();
  while (Date.now() - stabilityStartedAt < 15000) {
    await sleep(1000);
    if (inst.proc.exitCode !== null) throw new Error("application exited during stability check");
    if (Math.floor((Date.now() - stabilityStartedAt) / 1000) % 5 === 0)
      process.stderr.write("[ui-source-paths] restart stability observation\n");
  }
  const after = Number(await root().getAttribute("data-requests"));
  ck.add(
    "history_not_double_counted_after_restart",
    after === before + 1,
    `requests=${after} expected=${before + 1}`,
  );
  ck.add(
    "same_query_visible_after_restart",
    (await root().getAttribute("data-summary-query")) ===
      (await root().getAttribute("data-events-query")),
    await root().getAttribute("data-summary-query"),
  );

  // WB07：停用 WorkBuddy AI 后，其已保存用量仍可查询（历史不随来源停用删除）。
  // 先切到 WorkBuddy AI 筛选读基线（unified fixture：主 2 + 子 agent 1 = 3 条），
  // 再停用总开关，回到全部来源确认总数不变（停用来源零采集、零删除）。
  await click(
    page()
      .locator('[aria-label="数据来源"]')
      .getByRole("radio", { name: "WorkBuddy AI", exact: true }),
  );
  await waitUntil(async () => Number(await root().getAttribute("data-requests")) === 3, 30000);
  const wbaiRequests = Number(await root().getAttribute("data-requests"));
  ck.add("workbuddy_ai_usage_visible", wbaiRequests === 3, `requests=${wbaiRequests}`);
  await click(
    page().locator('[aria-label="数据来源"]').getByRole("radio", { name: "全部", exact: true }),
  );
  await navigate("设置");
  await section("数据源");
  const wbaiSwitch = page().getByRole("switch", { name: "WorkBuddy AI 启用", exact: true });
  await click(wbaiSwitch);
  await waitUntil(
    async () =>
      (await page().locator('[aria-label="WorkBuddy AI 启用"]').getAttribute("aria-checked")) ===
      "false",
    30000,
  );
  await navigate("汇总");
  await waitUntil(
    async () => Number(await root().getAttribute("data-requests")) === before + 1,
    30000,
  );
  // 等待通过不代表断言成立：读停用后的实际总数再断言（waitUntil 超时即抛，
  // 拿"执行到了这里"当断言恒真）。
  const totalAfterDisable = Number(await root().getAttribute("data-requests"));
  ck.add(
    "workbuddy_ai_disable_keeps_saved_usage",
    totalAfterDisable === before + 1,
    `停用后全部来源总数=${totalAfterDisable} 期望=${before + 1}（含 WorkBuddy AI 已保存的 3 条）`,
  );
  // 计划要求的是"停用后其已保存用量仍可查询"：切回 WorkBuddy AI 筛选，
  // 停用来源的历史 3 条必须仍然可查（筛选维度不因总开关抹掉历史）。
  await click(
    page()
      .locator('[aria-label="数据来源"]')
      .getByRole("radio", { name: "WorkBuddy AI", exact: true }),
  );
  await waitUntil(async () => Number(await root().getAttribute("data-requests")) === 3, 30000);
  const wbaiAfterDisable = Number(await root().getAttribute("data-requests"));
  ck.add(
    "workbuddy_ai_saved_usage_queryable_after_disable",
    wbaiAfterDisable === 3,
    `停用后 WorkBuddy AI 筛选请求数=${wbaiAfterDisable} 期望=3`,
  );
  await page().screenshot({ path: path.join(inst.opts.shots, "ui-source-paths-restarted.png") });
}
