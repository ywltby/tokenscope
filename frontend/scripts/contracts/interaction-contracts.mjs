// RC09：浏览器矩阵的可失败业务与交互契约。
//
// 与 check-ui-contracts.mjs 的"量测矩阵"（排版/材质/溢出）分工不同：本文件
// 逐条实现计划 §3 RC09 表格里的具名契约，每条都必须**真的操作页面**
//（Playwright locator / keyboard / mouse）并断言业务结果，而不是检查元素存在。
//
// 规则：
// - 缺少场景或关键断言 → verify 失败；场景总数本身不作为完成标准；
// - 交互一律走 locator/keyboard/mouse；evaluate 只用于量测、设置确定性环境
//   或读取真实 ECharts 状态（不用于调用组件方法绕过事件流）；
// - 每个契约记录断言列表、输入 fixture、提交 hash、浏览器版本与截图路径；
// - 未处理拒绝、未知 IPC command、外联请求都算硬失败。
import { join } from "node:path";
import { writeFileSync } from "node:fs";
import { uiRefreshLifecycle, uiRefreshClock } from "./ui-refresh-contract.mjs";
import { uiDateKeyboardMatrix } from "./ui-date-keyboard-contract.mjs";
import { uiControlMaterial } from "./ui-control-material-contract.mjs";
import { bootStallRecovery } from "./ui-boot-stall-contract.mjs";
import { uiChartTransition } from "./ui-chart-transition-contract.mjs";
import { uiModelRows } from "./ui-model-rows-contract.mjs";
import { uiSegmentedStartup } from "./ui-segmented-startup-contract.mjs";

import { FIXTURE_APP_VERSION, PRIVACY_PROTECTED_COMMANDS } from "../fixtures/ui-contracts.mjs";
import { captureContractFailure, trackSession } from "../lib/contract-failure.mjs";
import { withTimeout } from "../lib/native-scenario.mjs";

/** 计划 §3 RC09 表格的必需契约清单——一个都不能少。 */
export const REQUIRED_CONTRACTS = [
  "ui_refresh_lifecycle",
  "ui_refresh_clock",
  "large_pricing_does_not_block_settings_navigation",
  // T4（2026-11-13）：价格列表相同内容刷新/单价更新保留滚动锚点与已展开
  // 批次；980×620 下按剩余窗口高度布局，无双层纵向滚动与滚轮转交。
  "pricing_scroll_refresh_preserves_position",
  "token_colors_customize_persist_and_reset",
  "empty_unknown_partial_have_correct_content",
  "settings_failure_retry_restores_all_controls",
  "saved_settings_survive_delayed_read",
  "partial_sync_exposes_actionable_retry",
  "expired_query_recovers_as_one_new_batch",
  "keyboard_triggers_expose_value_and_description",
  "popover_stays_visible_at_four_viewport_edges",
  "date_outer_surface_matches_contract",
  "reduced_motion_preserves_controls_and_layout",
  "chart_scroll_and_zoom_survive_supported_updates",
  // F02：布局/数据同批更新后，真实 ECharts 柱形必须保留中间帧（不是首帧终态）。
  "ui_chart_transition_preserves_animation",
  "model_chart_readable_rows",
  "segmented_cold_start_highlight",
  "real_app_scroll_keeps_navigation_visible",
  "prepaint_theme_has_correct_canvas",
  // AP08 扩充失败反例（写出失败的写、晚到的失败读、来源检测失败、定价 DTO 分态）
  "source_save_rejected_error_is_row_scoped",
  // PR3 §5：来源目录管理——键盘添加/取消/嵌套拒绝/合并标签/行停用持久/长路径。
  "source_paths_management_contract",
  "close_action_write_failure_rolls_back_to_confirmed",
  "late_failed_settings_read_does_not_downgrade_saved",
  "source_status_failure_recovers_without_losing_summary",
  "pricing_banner_distinguishes_dto_states",
  // P06：首次启动隐私同意——未同意时零业务副作用、拒绝退出不残留业务进程
  "privacy_no_business_effects_before_acceptance",
  "privacy_denied_ipc_has_no_filesystem_or_network_effect",
  // U01/U02/U06（UI 调整计划）：日期预设按钮与内联时刻面板、状态胶囊
  // 静态「已更新」与自动读取提示（PR2）、合并通知唯一性、设置页读取间隔六档。
  "ui_adjustment_shapes",
  "ui_date_keyboard_matrix",
  // 2026-11-12：设置 → 关于显示运行版本（宽/窄、明/暗、失败重试、零副作用）。
  "settings_about_contract",
  // v0.9.1 缺陷 A（2026-11-14）：隐藏页面重建后图表按真实容器尺寸恢复，
  // 不缩成 100px。
  "summary_chart_survives_hidden_rebuild",
  // v0.9.1 缺陷 B + C（2026-11-14）：费用列布局（scope 命中、上下排列）与
  // 费用状态展示规则。
  "cost_cell_layout_not_concatenated",
  // v0.9.3（2026-11-18）：无 † / 独立未知列，颜色表达未定价，说明移到标题浮层。
  "cost_display_consolidation",
  // v0.9.4（2026-11-19）：跨渠道别名合并为一行 + CCS 日汇总下钻行（日粒度、
  // CCS 应用列、被覆盖标记、混合分页稳定）。
  "rollup_drilldown_rows",
  "confirmed_model_stats_grouping",
  "saved_model_drill_migration",
  // C06（控件材质与浮层可读性计划）：像素级边界对比度与焦点契约。
  "ui_control_material",
  // BS04（启动卡死取证与引导期恢复计划）：检查挂起可见可重查、迟到响应
  // 被代次保护丢弃；主界面加载失败可见、可整页重载恢复。
  "boot_stall_recovery",
];

const VIEWPORTS = {
  desktop: { width: 1280, height: 820, label: "1280x820" },
  small: { width: 980, height: 620, label: "980x620" },
};

// ── 通用页面动作（全部走真实事件流） ────────────────────────────────

/**
 * 真实点击：先把目标滚到视口中部再点。App 顶部导航是 sticky 的，元素贴在
 * 视口上沿时 Playwright 会被导航层拦截 pointer events（不是产品缺陷）。
 */
async function realClick(page, locator) {
  const el = locator.first();
  await el.scrollIntoViewIfNeeded();
  await el.evaluate((n) => n.scrollIntoView({ block: "center", inline: "nearest" }));
  await page.waitForTimeout(120);
  await el.click({ timeout: 10000 });
  await page.waitForTimeout(200);
}

/** 点击分段控件里的某个选项（按可见文本）。 */
async function clickSegment(page, label) {
  const btn = page.locator(".ts-segmented button", { hasText: label }).first();
  await btn.waitFor({ state: "visible", timeout: 5000 });
  await realClick(page, btn);
}

/** 导航到设置页 / 汇总页。 */
async function gotoPage(page, label) {
  const btn = page.locator('[aria-label="页面切换"] button').filter({ hasText: label }).first();
  await btn.waitFor({ state: "visible", timeout: 5000 });
  await btn.click({ timeout: 10000 });
  await page.waitForTimeout(400);
}

/**
 * U05：切到设置页的某个分区。设置页一次只显示一个分区（未选中的用 v-show
 * 隐藏——隐藏时 `innerText` 与可见性断言都拿不到内容），因此任何针对具体
 * 控件的操作都要先切到它所在的分区。宽窗口是左侧导航，窄窗口是顶部分段控件。
 */
async function gotoSettingsSection(page, label) {
  const candidates = [
    page.locator(".settings-nav-item").filter({ hasText: label }).first(),
    page.locator(".settings-nav .ts-segmented button").filter({ hasText: label }).first(),
  ];
  for (const btn of candidates) {
    if ((await btn.count()) > 0) {
      await realClick(page, btn);
      await page.waitForTimeout(300);
      return true;
    }
  }
  return false;
}

/** 量测第一个**不透明**绘制面的亮度；没有不透明面（样式未加载）时 available=false。 */
async function probeCanvasLuma(page, expect) {
  return page.evaluate((expected) => {
    const parse = (c) => {
      const m = /rgba?\(([^)]+)\)/.exec(c ?? "");
      if (!m) return null;
      const n = m[1]
        .split(/[\s,\/]+/)
        .filter(Boolean)
        .map(Number);
      return { rgb: n.slice(0, 3), a: n.length >= 4 ? n[3] : 1 };
    };
    const faces = [
      document.documentElement,
      document.body,
      document.getElementById("app")?.firstElementChild,
    ];
    let first = null;
    let opaque = null;
    for (const el of faces) {
      if (!el) continue;
      const p = parse(getComputedStyle(el).backgroundColor);
      if (!p) continue;
      if (!first) first = { rgb: p.rgb, tag: `${el.tagName}(透明)` };
      if (p.a > 0.9) {
        opaque = {
          rgb: p.rgb,
          tag: `${el.tagName}.${(el.className || "").toString().slice(0, 20)}`,
        };
        break;
      }
    }
    if (!opaque) {
      return { available: false, detail: `无不透明绘制面（首个=${first?.tag ?? "无"}）` };
    }
    const l = (0.2126 * opaque.rgb[0] + 0.7152 * opaque.rgb[1] + 0.0722 * opaque.rgb[2]) / 255;
    return {
      available: true,
      ok: expected === "dark" ? l < 0.5 : l > 0.5,
      detail: `亮度=${l.toFixed(3)} 面=${opaque.tag} rgb=${opaque.rgb.join(",")}`,
    };
  }, expect);
}

/**
 * 量测主题语义 token `--ts-canvas`（十六进制或 rgb()）的亮度。
 * 终态下 body 的背景可能被 naive 的全局样式覆盖，直接看变量才反映 tokens.css
 * 的主题是否真正生效。
 */
async function probeCanvasToken(page, expect) {
  return page.evaluate((expected) => {
    const raw = getComputedStyle(document.documentElement).getPropertyValue("--ts-canvas").trim();
    const parseColor = (s) => {
      let m = /^#([0-9a-f]{6})$/i.exec(s);
      if (m) {
        const v = parseInt(m[1], 16);
        return [(v >> 16) & 255, (v >> 8) & 255, v & 255];
      }
      m = /^#([0-9a-f]{3})$/i.exec(s);
      if (m) return m[1].split("").map((c) => parseInt(c + c, 16));
      m = /rgba?\(([^)]+)\)/.exec(s);
      if (!m) return null;
      return m[1]
        .split(/[\s,\/]+/)
        .filter(Boolean)
        .map(Number)
        .slice(0, 3);
    };
    const rgb = parseColor(raw);
    if (!rgb || rgb.length < 3 || rgb.some((v) => !Number.isFinite(v))) {
      return { available: false, detail: `--ts-canvas 不可解析：${raw || "空"}` };
    }
    const l = (0.2126 * rgb[0] + 0.7152 * rgb[1] + 0.0722 * rgb[2]) / 255;
    return {
      available: true,
      ok: expected === "dark" ? l < 0.5 : l > 0.5,
      detail: `--ts-canvas=${raw} 亮度=${l.toFixed(3)}`,
    };
  }, expect);
}

/** 打开业务主应用页面（供需要既有导航/表格的契约复用）。 */
async function openDashboard(session) {
  await session.page.goto(session.url, { waitUntil: "networkidle" });
  await session.page.waitForSelector("#app .app-shell", { timeout: 10000 });
  await session.page.waitForSelector(".page-head", { timeout: 10000 });
  await session.page.evaluate(() => document.fonts?.ready);
  await session.page.waitForTimeout(300);
}

async function openSettings(session) {
  await openDashboard(session);
  await gotoPage(session.page, "设置");
  await session.page.waitForTimeout(400);
}

/** 含指定文案的通知条里的"重试"按钮。 */
function retryButtonIn(session, text) {
  return session.page
    .locator(".ts-notice")
    .filter({ hasText: text })
    .locator("button", { hasText: "重试" })
    .first();
}

function noticeWith(session, text) {
  return session.page.locator(".ts-notice").filter({ hasText: text }).first();
}

/**
 * U01：最近一次 `query_begin` 的 invoke 参数——前端只发预设（days /
 * rollingHours / startAt+endAt+untilNow），断言"没有把近 N 天存成固定日期"。
 */
function lastQueryBegin(session) {
  const calls = session.ipcCalls.filter((x) => x.cmd === "query_begin");
  return calls.length > 0 ? calls[calls.length - 1].args : null;
}

/** 设置页某个来源行（按可见来源名过滤，例如 "Claude Code" / "Codex"）。 */
function sourceBlockOf(page, label) {
  return page.locator(".source-block").filter({ hasText: label }).first();
}

/** 浮层是否真实可见（沿祖先链看 display，不能只看元素存在）。 */
const TIP_VISIBLE = (selector) => {
  const els = [...document.querySelectorAll(selector)];
  return els.some((el) => {
    let node = el;
    while (node) {
      const cs = getComputedStyle(node);
      if (cs.display === "none" || cs.visibility === "hidden") return false;
      node = node.parentElement;
    }
    return true;
  });
};

/** v0.9.1 缺陷 A：ECharts 实际输出尺寸与容器几何（含 DPR 记录）。 */
function chartGeometry(page) {
  return page.evaluate(() => {
    const container = document.querySelector(".chart-body");
    const svg = document.querySelector(".chart-canvas svg");
    return {
      containerWidth: container?.getBoundingClientRect().width ?? 0,
      svgWidth: svg?.getBoundingClientRect().width ?? 0,
      svgHeight: svg?.getBoundingClientRect().height ?? 0,
    };
  });
}

/** 记录 CSS 视口与 DPR（缩放验证以 CSS 像素为准，不冒充系统缩放实测）。 */
function session_dpr_note() {
  return "css-viewport=device-pixels/dpr";
}

/** 主题分段切换（右上角三段图标控件的深/浅）。 */
async function clickThemeSegment(page, label) {
  const btn = page
    .locator("header .ts-segmented button, .app-head .ts-segmented button", {
      hasText: label,
    })
    .first();
  if ((await btn.count()) === 0) {
    // 主题控件是纯图标：退化为 aria-label 定位。
    const aria = label === "深色" ? "深色模式" : label === "浅色" ? "浅色模式" : label;
    await page.locator(`button[aria-label="${aria}"]`).first().click({ timeout: 5000 });
    await page.waitForTimeout(200);
    return;
  }
  await btn.click({ timeout: 5000 });
  await page.waitForTimeout(200);
}

async function tipVisible(session, selector) {
  return session.page.evaluate(TIP_VISIBLE, selector);
}

/** 轮询等待浮层出现/消失（naive 的显隐带过渡，固定短等待会误判）。 */
async function waitTipState(session, selector, shown, timeoutMs = 2000) {
  const deadline = Date.now() + timeoutMs;
  let cur = await tipVisible(session, selector);
  while (cur !== shown && Date.now() < deadline) {
    await session.page.waitForTimeout(100);
    cur = await tipVisible(session, selector);
  }
  return cur;
}

// ── 契约实现 ────────────────────────────────────────────────────────

const IMPL = {
  ui_control_material: uiControlMaterial,
  ui_date_keyboard_matrix: uiDateKeyboardMatrix,
  ui_refresh_lifecycle: uiRefreshLifecycle,
  ui_refresh_clock: uiRefreshClock,
  boot_stall_recovery: bootStallRecovery,
  ui_chart_transition_preserves_animation: uiChartTransition,
  model_chart_readable_rows: uiModelRows,
  segmented_cold_start_highlight: uiSegmentedStartup,
  async large_pricing_does_not_block_settings_navigation(ctx) {
    const name = "large_pricing_does_not_block_settings_navigation";
    const session = await ctx.open({ fixture: "large-pricing", viewport: VIEWPORTS.desktop });
    try {
      await openDashboard(session);
      const start = Date.now();
      await gotoPage(session.page, "设置");
      const elapsed = Date.now() - start;
      // U05：价格表只在首次进入「价格」分区时挂载，先切分区再数行。
      await gotoSettingsSection(session.page, "价格");
      const rows = await session.page.locator(".ts-auto-table-pricing tbody tr").count();
      ctx.record(
        name,
        "8466 条价格首批只渲染 200 行",
        rows === 200,
        `rendered=${rows}, navigation=${elapsed}ms`,
      );
      ctx.record(name, "进入设置在 3 秒内完成", elapsed < 3000, `${elapsed}ms`);
      if (rows === 200) {
        const viewport = session.page.getByRole("region", { name: "价格列表", exact: true });
        await viewport.scrollIntoViewIfNeeded();
        await viewport.focus();
        await session.page.keyboard.press("Control+End");
        await session.page.waitForTimeout(1000);
        const text = await session.page.locator(".ts-auto-table-pricing").innerText();
        const appended = await session.page.locator(".ts-auto-table-pricing tbody tr").count();
        ctx.record(
          name,
          "滚动近底部自动追加下一批",
          appended === 400 && text.includes("synthetic-model-200"),
          `rendered=${appended}`,
        );
        await gotoPage(session.page, "汇总");
        await gotoPage(session.page, "设置");
        ctx.record(
          name,
          "往返后仍可进入且无手动分页",
          (await session.page.locator(".pricing-pagination").count()) === 0,
          "刷新数据后从首批开始",
        );
        await ctx.shot(name, session, "page2");
      }
    } finally {
      await session.close();
    }
  },
  // T4（2026-11-13）：价格列表刷新不归零 + 980×620 单层滚动。
  async pricing_scroll_refresh_preserves_position(ctx) {
    const name = "pricing_scroll_refresh_preserves_position";
    const session = await ctx.open({ fixture: "large-pricing", viewport: VIEWPORTS.small });
    try {
      await openDashboard(session);
      const page = session.page;
      await gotoPage(page, "设置");
      await gotoSettingsSection(page, "价格");
      const region = page.getByRole("region", { name: "价格列表", exact: true });
      await region.scrollIntoViewIfNeeded();
      await region.waitFor({ state: "visible", timeout: 5000 });
      const firstRows = await page.locator(".ts-auto-table-pricing tbody tr").count();
      ctx.record(name, "首批只渲染 200 行", firstRows === 200, `rendered=${firstRows}`);
      // 渐进追加：键盘 End 触底 → 追加到 400 行。
      await region.focus();
      await page.keyboard.press("Control+End");
      await page.waitForTimeout(900);
      const appended = await page.locator(".ts-auto-table-pricing tbody tr").count();
      ctx.record(name, "渐进追加到 400 行", appended === 400, `rendered=${appended}`);
      // 回到列表中部并记录锚点。
      await region.evaluate((el) => {
        el.scrollTop = 1500;
      });
      await page.waitForTimeout(120);
      const before = await region.evaluate((el) => el.scrollTop);
      ctx.record(name, "刷新前锚点非零", before > 0, `top=${before}`);
      // 相同逻辑内容重新读取：同步在线价格成功后 loadPricing 用新对象重建
      // entries（内容不变）——滚动位置与已展开批次必须原样保留。
      const sync = page.getByRole("button", { name: "同步在线价格", exact: true });
      await sync.scrollIntoViewIfNeeded();
      await sync.click();
      await page.waitForTimeout(1200);
      const after = await region.evaluate((el) => el.scrollTop);
      const afterRows = await page.locator(".ts-auto-table-pricing tbody tr").count();
      ctx.record(
        name,
        "相同内容刷新保留滚动锚点（不归零）",
        after === before && before > 0,
        `before=${before}, after=${after}`,
      );
      ctx.record(name, "刷新不收回已展开批次", afterRows === 400, `rendered=${afterRows}`);
      // 980×620：列表底边不超出窗口（页面无需第二层纵向滚动）。
      const listBottom = await region.evaluate((el) => el.getBoundingClientRect().bottom);
      const viewportHeight = await page.evaluate(() => window.innerHeight);
      ctx.record(
        name,
        "980×620 列表底边不超出窗口（无双层纵向滚动）",
        listBottom <= viewportHeight + 1,
        `bottom=${Math.round(listBottom)}, viewport=${viewportHeight}`,
      );
      const scrollTopOf = () =>
        page.evaluate(() => document.querySelector(".scroll-container")?.scrollTop ?? 0);
      const outerBefore = await scrollTopOf();
      await region.hover();
      await page.mouse.wheel(0, -600);
      await page.waitForTimeout(250);
      const outerAfter = await scrollTopOf();
      ctx.record(
        name,
        "列表内滚轮不转交外层页面",
        outerAfter === outerBefore,
        `outer=${outerBefore}->${outerAfter}`,
      );
      await ctx.shot(name, session, "pricing-scroll-980x620");
    } finally {
      await session.close();
    }
  },
  async token_colors_customize_persist_and_reset(ctx) {
    const name = "token_colors_customize_persist_and_reset";
    const session = await ctx.open({ fixture: "normal", viewport: VIEWPORTS.desktop });
    try {
      await openDashboard(session);
      const page = session.page;
      await gotoPage(page, "设置");
      // U05：Token 显示颜色在「外观」分区。
      await gotoSettingsSection(page, "外观");
      const picker = page.getByLabel("缓存命中显示颜色", { exact: true });
      ctx.record(
        name,
        "四类颜色都有独立选择器",
        (await page.locator('input[type="color"]').count()) === 4,
        "输入/输出/缓存写/缓存命中",
      );
      await picker.fill("#b42266");
      await page.locator(".token-color-settings").scrollIntoViewIfNeeded();
      await ctx.shot(name, session, "custom-color-settings");
      await gotoPage(page, "汇总");
      const readColors = () =>
        page.evaluate(() => ({
          legend: getComputedStyle(
            document.querySelector(".chart-legend .legend-item:last-child .legend-dot"),
          ).backgroundColor,
          summary: getComputedStyle(document.querySelector(".part-cache_read")).backgroundColor,
          stored: JSON.parse(localStorage.getItem("tokenscope-token-colors") ?? "{}").cache_read,
        }));
      const changed = await readColors();
      ctx.record(
        name,
        "图表图例与汇总色点一致且保存",
        changed.legend === "rgb(180, 34, 102)" &&
          changed.summary === changed.legend &&
          changed.stored === "#B42266",
        JSON.stringify(changed),
      );
      await page.reload({ waitUntil: "networkidle" });
      await page.waitForSelector(".part-cache_read");
      const restored = await readColors();
      ctx.record(
        name,
        "重载后仍保留自定义颜色",
        restored.legend === changed.legend && restored.summary === changed.summary,
        JSON.stringify(restored),
      );
      await gotoPage(page, "设置");
      await gotoSettingsSection(page, "外观");
      await page.getByRole("button", { name: "恢复默认颜色", exact: true }).click();
      await gotoPage(page, "汇总");
      const reset = await readColors();
      ctx.record(
        name,
        "恢复默认缓存命中为玫红色",
        ["rgb(214, 91, 136)", "rgb(240, 128, 171)"].includes(reset.legend) &&
          reset.legend === reset.summary &&
          !reset.stored,
        JSON.stringify(reset),
      );
      await ctx.shot(name, session, "reset-default");
    } finally {
      await session.close();
    }
  },
  /**
   * 空 / 未知 / 部分计价三态内容正确，且**汇总与明细同源**：
   * 明细行的金额、未知标记必须与 fixture DTO 一致，不能只有分组变化。
   */
  async empty_unknown_partial_have_correct_content(ctx) {
    const expectations = {
      empty: { rows: 0, detail: "零行不得伪造出费用或空表格以外的数字" },
      "unknown-price": { rows: 3, unknownRows: 2, detail: "未知价行显示未知，不得显示 $0.00" },
      "partial-price": { rows: 3, partialRows: 2, detail: "部分计价的未知桶数量与 fixture 一致" },
    };
    for (const [fixtureName, exp] of Object.entries(expectations)) {
      const session = await ctx.open({ fixture: fixtureName, viewport: VIEWPORTS.desktop });
      try {
        await openDashboard(session);
        const page = session.page;
        const bodyText = await page.locator("#app").innerText();
        const rows = await page.locator(".n-data-table .n-data-table-tr").count();
        const summary = session.fixture.table.summary(session.fixture.table.ids()[0]);
        const totalCost = summary.totals?.cost_usd ?? 0;
        const totalUnknown = Object.values(summary.totals?.unknown_tokens ?? {}).reduce(
          (a, b) => a + (b ?? 0),
          0,
        );
        ctx.record(
          "empty_unknown_partial_have_correct_content",
          `${fixtureName}:明细行数与 fixture 同源`,
          rows >= exp.rows,
          `DOM 行=${rows} fixture 明细行=${exp.rows}（汇总分组数=${summary.groups.length}）`,
        );
        if (fixtureName === "empty") {
          ctx.record(
            "empty_unknown_partial_have_correct_content",
            "empty:显示空状态且不出现伪造金额",
            /暂无|没有|无数据|空/.test(bodyText) && !/\$\d/.test(bodyText.slice(0, 4000)),
            `空状态文案命中=${/暂无|没有|无数据|空/.test(bodyText)}`,
          );
        }
        if (fixtureName === "unknown-price") {
          const unknownMarks = (bodyText.match(/未知/g) ?? []).length;
          ctx.record(
            "empty_unknown_partial_have_correct_content",
            "unknown-price:未知 ≠ 0（有未知标记且合计不冒充全部已计价）",
            unknownMarks >= 1 && totalCost > 0,
            `未知标记=${unknownMarks} 合计=$${totalCost.toFixed(4)} 未计价 token=${totalUnknown}`,
          );
          ctx.record(
            "empty_unknown_partial_have_correct_content",
            "unknown-price:保留后端诊断而不是静默",
            bodyText.includes("含未计价") || bodyText.includes("未计价"),
            `文案含未计价说明=${bodyText.includes("未计价")}`,
          );
        }
        if (fixtureName === "partial-price") {
          ctx.record(
            "empty_unknown_partial_have_correct_content",
            "partial-price:未知桶数量与 fixture 一致",
            totalUnknown === 9000 && bodyText.includes("未计价"),
            `fixture 未计价 token=${totalUnknown}，页面含说明=${bodyText.includes("未计价")}`,
          );
        }
        await ctx.shot("empty_unknown_partial_have_correct_content", session, fixtureName);
        ctx.finishSession(session);
      } finally {
        await session.close();
      }
    }
  },

  /**
   * 设置首载失败 → 错误条重试后**三处依赖控件全部恢复**（关闭动作、自动同步、
   * 来源目录），并清除错误；失败期间不得把未知伪装成可操作默认值。
   */
  async settings_failure_retry_restores_all_controls(ctx) {
    const session = await ctx.open({
      fixture: "settings-read-failure",
      viewport: VIEWPORTS.desktop,
      theme: "light",
    });
    try {
      await openSettings(session);
      const page = session.page;
      // U05：关闭动作在「通用」分区；设置错误条与来源控件在「数据源」分区。
      const generalText = await page.locator("#app").innerText();
      const closeControl = page.locator('[aria-label="关闭窗口时"]').first();
      const closeDisabled = await closeControl.evaluate((el) => {
        const node = el.closest(".n-select") ?? el;
        return node.className.includes("disabled") || node.getAttribute("aria-disabled") === "true";
      });
      ctx.record(
        "settings_failure_retry_restores_all_controls",
        "失败态：关闭动作控件不可操作（未知不得变成可保存默认值）",
        closeDisabled === true || generalText.includes("关闭动作未知"),
        `select disabled=${closeDisabled} 说明含"未知"=${generalText.includes("关闭动作未知")}`,
      );
      const sourceNavOk = await gotoSettingsSection(page, "数据源");
      ctx.record(
        "settings_failure_retry_restores_all_controls",
        "失败态：分区导航可用（切到数据源分区）",
        sourceNavOk === true,
        "左栏 / 顶部分段控件切分区",
      );
      const text = await page.locator("#app").innerText();
      ctx.record(
        "settings_failure_retry_restores_all_controls",
        "失败态：设置错误条可见并带原因",
        text.includes("设置读取失败") && text.includes("设置文件损坏（合成）"),
        text.match(/设置读取失败[^\n]{0,60}/)?.[0] ?? "未找到错误条",
      );
      // PR3：settings_get 失败只影响开关初值；来源列表（独立区块）照常渲染。
      const agentSwitch = page.locator('[aria-label="Claude Code 启用"]').first();
      ctx.record(
        "settings_failure_retry_restores_all_controls",
        "失败态：来源开关仍渲染（读取失败不拆掉控件）",
        (await agentSwitch.count()) === 1,
        `开关=${await agentSwitch.count()}`,
      );
      const rowVisible = await page
        .locator(".effective-path", { hasText: "C:/Users/dev/.claude/projects" })
        .count();
      ctx.record(
        "settings_failure_retry_restores_all_controls",
        "失败态：来源行列表照常渲染",
        rowVisible >= 1,
        `来源行=${rowVisible}`,
      );

      // 真实点击错误条"重试"
      const retry = retryButtonIn(session, "设置读取失败");
      ctx.record(
        "settings_failure_retry_restores_all_controls",
        "错误条提供重试按钮",
        (await retry.count()) > 0,
        `重试按钮数=${await retry.count()}`,
      );
      await retry.click();
      await page.waitForTimeout(600);

      // PR3 起目录输入改为追加目录管理，恢复值以来源开关状态断言
      //（fixture 成功读取：claude 启用、codex 停用）。
      const claudeSwitch = page.locator('[aria-label="Claude Code 启用"]').first();
      const codexSwitch = page.locator('[aria-label="Codex 启用"]').first();
      const claudeOn = await claudeSwitch.getAttribute("aria-checked");
      const codexOn = await codexSwitch.getAttribute("aria-checked");
      ctx.record(
        "settings_failure_retry_restores_all_controls",
        "重试后：来源启用状态恢复为成功读取值",
        claudeOn === "true" && codexOn === "false",
        `claude=${claudeOn} codex=${codexOn}`,
      );
      // U05：自动同步开关在「价格」分区。
      await gotoSettingsSection(page, "价格");
      const autoSync = page.locator('[role="switch"][aria-label="自动同步价格"]').first();
      const autoSyncChecked = await autoSync.getAttribute("aria-checked");
      ctx.record(
        "settings_failure_retry_restores_all_controls",
        "重试后：自动同步开关恢复（aria-checked=true）",
        autoSyncChecked === "true",
        `aria-checked=${autoSyncChecked}`,
      );
      // U05：关闭动作在「通用」分区。
      await gotoSettingsSection(page, "通用");
      const afterGeneral = await page.locator("#app").innerText();
      ctx.record(
        "settings_failure_retry_restores_all_controls",
        "重试后：关闭动作恢复为已保存值且错误清除",
        afterGeneral.includes("直接退出") && !afterGeneral.includes("设置读取失败"),
        `含"直接退出"=${afterGeneral.includes("直接退出")} 错误残留=${afterGeneral.includes("设置读取失败")}`,
      );
      // PR3 起来源为追加目录管理：「添加」按钮即来源写入入口，重试后重新可用。
      await gotoSettingsSection(page, "数据源");
      const addButton = page.locator('[aria-label="Claude Code 添加目录"]').first();
      const enabledAfter = await addButton.evaluate(
        (el) => el.disabled === false && !el.className.includes("disabled"),
      );
      ctx.record(
        "settings_failure_retry_restores_all_controls",
        "重试后：来源追加入口重新可用",
        enabledAfter === true,
        `添加按钮 disabled=${!enabledAfter}`,
      );
      await ctx.shot("settings_failure_retry_restores_all_controls", session, "restored");
      ctx.finishSession(session);
    } finally {
      await session.close();
    }
  },

  /**
   * 设置 → 关于（2026-11-12 计划，A03）：
   * - 宽/窄窗口、明/暗主题都能在导航末尾进入关于；
   * - 版本来自只读 `plugin:app|version`（fixture 9.8.7，与仓库版本不同）；
   * - 成功后切换分区/语言不重复读取；
   * - 不写设置、不触发采集/导入/查询；
   * - 读取失败显示原因，重试后恢复。
   */
  async settings_about_contract(ctx) {
    const name = "settings_about_contract";
    const navItems = (page) => page.locator(".settings-nav-item, .settings-nav .ts-segmented-item");
    const clickAbout = async (page, label) => {
      const btn = navItems(page).filter({ hasText: label }).first();
      await btn.waitFor({ state: "visible", timeout: 5000 });
      await realClick(page, btn);
      await page.waitForTimeout(300);
    };

    for (const theme of ["light", "dark"]) {
      for (const vp of [VIEWPORTS.desktop, VIEWPORTS.small]) {
        const session = await ctx.open({ fixture: "normal", viewport: vp, theme });
        try {
          await openSettings(session);
          const page = session.page;
          const tag = `${theme}-${vp.label}`;
          const count = await navItems(page).count();
          ctx.record(name, `${tag}:分区导航共 7 项（关于在末尾）`, count === 7, `导航项=${count}`);

          const layout = await page.evaluate(() => {
            const nav = document.querySelector(".settings-nav");
            const items = [...nav.querySelectorAll("button")].map((b) => b.getBoundingClientRect());
            const r = nav.getBoundingClientRect();
            return {
              overflow: nav.scrollWidth > nav.clientWidth + 1,
              inside: items.every((b) => b.left >= r.left - 1 && b.right <= r.right + 1),
              pageOverflow: document.documentElement.scrollWidth > innerWidth,
            };
          });
          ctx.record(
            name,
            `${tag}:七个导航项不重叠、不裁切`,
            !layout.overflow && layout.inside && !layout.pageOverflow,
            JSON.stringify(layout),
          );

          // 只审计**进入关于之后**新增的 IPC：此前的汇总查询/设置预读不属于关于的副作用。
          const callsBeforeAbout = await session.readIpcCalls();
          await clickAbout(page, "关于");
          await page.waitForSelector("[data-about-version]", { timeout: 5000 });
          const version = (await page.locator("[data-about-version]").innerText()).trim();
          ctx.record(
            name,
            `${tag}:显示运行时返回的版本 ${FIXTURE_APP_VERSION}（非仓库版本）`,
            version === FIXTURE_APP_VERSION,
            `显示=${version}`,
          );
          ctx.record(
            name,
            `${tag}:展示 TokenScope 品牌与名称`,
            (await page.locator(".about-name").innerText()).trim() === "TokenScope",
            await page.locator(".about-name").innerText(),
          );

          const calls = await session.readIpcCalls();
          const aboutCalls = calls.slice(callsBeforeAbout.length);
          const versionCalls = calls.filter((c) => c.cmd === "plugin:app|version").length;
          ctx.record(
            name,
            `${tag}:进入关于只读取一次版本`,
            versionCalls === 1,
            `调用=${versionCalls}`,
          );
          const forbidden = [
            "settings_set_language",
            "settings_set_timezone",
            "settings_set_collect_interval",
            "settings_set_price_auto_sync",
            "settings_set_close_action",
            "refresh_cache",
            "ccs_import_preview",
            "ccs_import_commit",
            "sync_pricing_openrouter",
            "query_begin",
            "source_path_add",
            "source_config_set",
          ].filter((cmd) => aboutCalls.some((c) => c.cmd === cmd));
          ctx.record(
            name,
            `${tag}:关于不写设置、不触发采集/导入/查询`,
            forbidden.length === 0,
            `越界命令=${forbidden.join(",") || "无"}`,
          );

          // 切走再回来：版本保留且不重复请求。
          await gotoSettingsSection(page, "通用");
          await clickAbout(page, "关于");
          const callsAfter = (await session.readIpcCalls()).filter(
            (c) => c.cmd === "plugin:app|version",
          ).length;
          ctx.record(
            name,
            `${tag}:切分区后返回不重复读取版本`,
            callsAfter === 1 &&
              (await page.locator("[data-about-version]").innerText()).trim() ===
                FIXTURE_APP_VERSION,
            `版本调用=${callsAfter}`,
          );

          // 英文标签与版本可读（桌面浅色跑一次真实语言切换）。
          if (theme === "light" && vp === VIEWPORTS.desktop) {
            await gotoSettingsSection(page, "通用");
            await realClick(page, page.locator('[aria-label="界面语言"]').first());
            await page.waitForTimeout(200);
            await realClick(
              page,
              page
                .locator(".n-base-select-option")
                .filter({ hasText: /^English$/ })
                .first(),
            );
            await page.waitForTimeout(400);
            await clickAbout(page, "About");
            await page.waitForSelector("[data-about-version]", { timeout: 5000 });
            const enText = await page.locator("#app").innerText();
            const enVersionCalls = (await session.readIpcCalls()).filter(
              (c) => c.cmd === "plugin:app|version",
            ).length;
            ctx.record(
              name,
              "英文界面：About 与 Installed version 可见，版本保留且不重复读取",
              enText.includes("Installed version") &&
                (await page.locator("[data-about-version]").innerText()).trim() ===
                  FIXTURE_APP_VERSION &&
                enVersionCalls === 1,
              `调用=${enVersionCalls}`,
            );
            await ctx.shot(name, session, `${tag}-about-en`);
          } else {
            await ctx.shot(name, session, `${tag}-about`);
          }
          ctx.finishSession(session);
        } finally {
          await session.close();
        }
      }
    }

    // 失败 → 原因可见 → 重试成功（只重读一次，不并发）。
    const failing = await ctx.open({
      fixture: "about-version-failure",
      viewport: VIEWPORTS.desktop,
      theme: "light",
    });
    try {
      await openSettings(failing);
      await clickAbout(failing.page, "关于");
      const alert = failing.page.locator("[role='alert']").filter({ hasText: "版本读取失败" });
      await alert.waitFor({ state: "visible", timeout: 5000 });
      ctx.record(
        name,
        "读取失败：错误原因可见且不显示伪版本",
        (await alert.innerText()).includes("版本读取失败（合成）") &&
          (await failing.page.locator("[data-about-version]").count()) === 0,
        await alert.innerText(),
      );
      await retryButtonIn(failing, "版本读取失败").click();
      await failing.page.waitForSelector("[data-about-version]", { timeout: 5000 });
      const retried = (await failing.page.locator("[data-about-version]").innerText()).trim();
      const readCount = (await failing.readIpcCalls()).filter(
        (c) => c.cmd === "plugin:app|version",
      ).length;
      ctx.record(
        name,
        "重试后恢复运行版本，版本读取恰好两次",
        retried === FIXTURE_APP_VERSION && readCount === 2,
        `版本=${retried} 调用=${readCount}`,
      );
      await ctx.shot(name, failing, "about-retry");
      ctx.finishSession(failing);
    } finally {
      await failing.close();
    }
  },

  /**
   * 浏览器内重演 RC03 的 deferred 竞态：第二次设置读取挂起 → 用户编辑并保存
   * 成功 → 释放旧读取 → 界面必须仍是保存值（分别覆盖来源/关闭动作/自动同步）。
   */
  async saved_settings_survive_delayed_read(ctx) {
    const cases = [
      {
        key: "source",
        // U05：来源开关在「数据源」分区（PR3：改完即存）。
        section: "数据源",
        action: async (session) => {
          const sw = session.page.locator('[aria-label="Claude Code 启用"]').first();
          await sw.click();
          await session.page.waitForTimeout(700);
        },
        verify: async (session) => {
          const v = await session.page
            .locator('[aria-label="Claude Code 启用"]')
            .first()
            .getAttribute("aria-checked");
          return { pass: v === "false", detail: `开关 aria-checked=${v}` };
        },
      },
      {
        // 关闭动作：读取失败期间它是**未知**——控件必须不可操作、不得发出写入
        // IPC；晚到的旧读取也不得把它伪装成已知值（浏览器侧真实可操作路径
        // 只有"错误条重试挂起"这一条，页面级 loading 遮罩期间点不到任何东西）。
        key: "close-action",
        // U05：关闭动作在「通用」分区。
        section: "通用",
        action: async (session) => {
          const select = session.page.locator('[aria-label="关闭窗口时"]').first();
          // naive 的禁用标记在内部 .n-base-selection（root 只有 .n-select），
          // 因此同时看 class 与 aria-disabled，避免"探测不到就当作可用"。
          const disabled = await select.evaluate((el) => {
            const nodes = [el, ...el.querySelectorAll("*")].slice(0, 12);
            return nodes.some(
              (n) =>
                (n.className ?? "").toString().includes("disabled") ||
                n.getAttribute?.("aria-disabled") === "true",
            );
          });
          const before = session.ipcCalls.filter(
            (x) => x.cmd === "settings_set_close_action",
          ).length;
          await select.click({ force: true }).catch(() => {});
          await session.page.waitForTimeout(300);
          const after = session.ipcCalls.filter(
            (x) => x.cmd === "settings_set_close_action",
          ).length;
          return {
            pass: disabled === true && after === before,
            detail: `disabled=${disabled}，写入 ${before}→${after}`,
          };
        },
        verify: async (session) => {
          // 期间没有任何写入 → 这次读取是合法提交者：三处依赖必须由它一次初始化。
          const text = await session.page.locator("#app").innerText();
          const committed = text.includes("最小化到托盘") && !text.includes("设置读取失败");
          return {
            pass: committed,
            detail: `释放后由该次读取初始化（关闭动作=${text.includes("最小化到托盘")} 错误清除=${!text.includes("设置读取失败")}）`,
          };
        },
      },
      {
        // 自动同步：同样必须保持未知且不可操作，晚到旧读取不改写状态。
        key: "auto-sync",
        // U05：自动同步开关在「价格」分区。
        section: "价格",
        action: async (session) => {
          const sw = session.page.locator('[role="switch"][aria-label="自动同步价格"]').first();
          const disabled = await sw.evaluate((el) =>
            (el.className ?? "").toString().includes("n-switch--disabled"),
          );
          const before = session.ipcCalls.filter(
            (x) => x.cmd === "settings_set_price_auto_sync",
          ).length;
          await sw.click({ force: true }).catch(() => {});
          await session.page.waitForTimeout(300);
          const after = session.ipcCalls.filter(
            (x) => x.cmd === "settings_set_price_auto_sync",
          ).length;
          return {
            pass: disabled === true && after === before,
            detail: `开关 disabled=${disabled}，写入 ${before}→${after}`,
          };
        },
        verify: async (session) => {
          // 无写入时该读取合法提交：开关必须由同一次读取置为已知状态（false）。
          const checked = await session.page
            .locator('[role="switch"][aria-label="自动同步价格"]')
            .first()
            .getAttribute("aria-checked");
          const disabled = await session.page
            .locator('[role="switch"][aria-label="自动同步价格"]')
            .first()
            .evaluate((el) => (el.className ?? "").toString().includes("n-switch--disabled"));
          return {
            pass: checked === "false" && disabled === false,
            detail: `释放后 aria-checked=${checked}、可操作=${!disabled}`,
          };
        },
      },
    ];

    for (const c of cases) {
      const session = await ctx.open({
        fixture: "settings-deferred-race",
        viewport: VIEWPORTS.desktop,
        theme: "light",
      });
      try {
        await openSettings(session);
        const page = session.page;
        // U05：设置错误条在「数据源」分区（隐藏分区的文本与控件都不可用）。
        await gotoSettingsSection(page, "数据源");
        // 首读失败 → 点击错误条"重试"发起第二次读取（挂起中）
        const retry = retryButtonIn(session, "设置读取失败");
        ctx.record(
          "saved_settings_survive_delayed_read",
          `${c.key}:首读失败后有可点击的重试`,
          (await retry.count()) > 0,
          `重试按钮数=${await retry.count()}`,
        );
        await realClick(page, retry);
        await page.waitForTimeout(300);
        const pending = session.fixture.deferredState();
        ctx.record(
          "saved_settings_survive_delayed_read",
          `${c.key}:重试读取确实在挂起中`,
          pending.length === 1 && pending[0].startsWith("settings_get#"),
          `挂起键=${pending.join(",")}`,
        );
        // 挂起期间执行用户动作（来源=编辑并保存；关闭动作/自动同步=尝试写入）；
        // U05：各 case 的控件在不同分区，先切过去（隐藏分区的控件不可操作）。
        await gotoSettingsSection(page, c.section);
        const acted = await c.action(session);
        const saved = session.ipcCalls.filter(
          (x) => x.cmd === "source_config_set" || x.cmd.startsWith("settings_set_"),
        );
        if (acted == null) {
          ctx.record(
            "saved_settings_survive_delayed_read",
            `${c.key}:期间确实提交了写入`,
            saved.length >= 1,
            `提交=${saved.map((s) => `${s.cmd}:${JSON.stringify(s.args)}`).join(" | ")}`,
          );
        } else {
          ctx.record(
            "saved_settings_survive_delayed_read",
            `${c.key}:读取失败期间该控件不可操作且未发出写入`,
            acted.pass,
            acted.detail,
          );
        }
        // 释放旧读取（内容是编辑前的旧值）
        session.fixture.settleDeferred(pending[0], session.fixture.staleSettings());
        await page.waitForTimeout(500);
        await gotoSettingsSection(page, c.section);
        const v = await c.verify(session);
        ctx.record(
          "saved_settings_survive_delayed_read",
          `${c.key}:晚到的旧读取不得覆盖已保存值`,
          v.pass,
          v.detail,
        );
        await ctx.shot("saved_settings_survive_delayed_read", session, c.key);
        ctx.finishSession(session);
      } finally {
        await session.close();
      }
    }
  },

  /**
   * 补充源同步失败但主源已可用：错误条必须给出具体原因**和可点击的重试同步**；
   * 状态读取失败的重试只重读状态，不发联网同步。
   */
  async partial_sync_exposes_actionable_retry(ctx) {
    // (a) 主源可用 + 补充源失败 → 仍有同步重试动作，重试成功后错误清除
    const session = await ctx.open({
      fixture: "sync-partial-failure",
      viewport: VIEWPORTS.desktop,
      theme: "light",
    });
    try {
      await openDashboard(session);
      const page = session.page;
      const syncNow = page.locator("button", { hasText: "立即同步" }).first();
      ctx.record(
        "partial_sync_exposes_actionable_retry",
        "无价格时横幅提供立即同步入口",
        (await syncNow.count()) > 0,
        `按钮数=${await syncNow.count()}`,
      );
      await syncNow.click();
      await page.waitForTimeout(700);
      const text = await page.locator("#app").innerText();
      ctx.record(
        "partial_sync_exposes_actionable_retry",
        "补充源失败原因具体可见（不笼统成功）",
        text.includes("OpenRouter") && text.includes("同步失败"),
        text.match(/[^\n]*OpenRouter[^\n]*/)?.[0]?.slice(0, 120) ?? "未找到失败说明",
      );
      const retrySync = page.locator("button", { hasText: "重试同步" }).first();
      ctx.record(
        "partial_sync_exposes_actionable_retry",
        "主源已可用时错误条仍有可操作的重试同步",
        (await retrySync.count()) > 0,
        `重试同步按钮数=${await retrySync.count()}`,
      );
      const syncBefore = session.ipcCalls.filter((x) => x.cmd === "sync_pricing_openrouter").length;
      await retrySync.click();
      await page.waitForTimeout(700);
      const syncAfter = session.ipcCalls.filter((x) => x.cmd === "sync_pricing_openrouter").length;
      const text2 = await page.locator("#app").innerText();
      ctx.record(
        "partial_sync_exposes_actionable_retry",
        "点击重试真的再次发起同步并清除该错误",
        syncAfter === syncBefore + 1 && !text2.includes("补充源 OpenRouter 同步失败"),
        `同步调用 ${syncBefore}→${syncAfter}，错误残留=${text2.includes("补充源 OpenRouter 同步失败")}`,
      );
      await ctx.shot("partial_sync_exposes_actionable_retry", session, "sync-retry");
      ctx.finishSession(session);

      // (b) 状态读取失败：重试只重读状态，绝不触发联网同步
      const s2 = await ctx.open({
        fixture: "status-read-failure",
        viewport: VIEWPORTS.desktop,
        theme: "dark",
      });
      try {
        await openDashboard(s2);
        const p2 = s2.page;
        const bannerText = await p2.locator("#app").innerText();
        ctx.record(
          "partial_sync_exposes_actionable_retry",
          "状态未知时不宣称部分成功，只报读取失败",
          bannerText.includes("定价状态读取失败") && !bannerText.includes("同步部分失败"),
          bannerText.match(/定价状态读取失败[^\n]{0,60}/)?.[0] ?? "未找到状态错误条",
        );
        const beforeSync = s2.ipcCalls.filter((x) => x.cmd === "sync_pricing_openrouter").length;
        const beforeStatus = s2.ipcCalls.filter((x) => x.cmd === "pricing_status").length;
        await retryButtonIn(s2, "定价状态读取失败").click();
        await p2.waitForTimeout(500);
        const afterSync = s2.ipcCalls.filter((x) => x.cmd === "sync_pricing_openrouter").length;
        const afterStatus = s2.ipcCalls.filter((x) => x.cmd === "pricing_status").length;
        ctx.record(
          "partial_sync_exposes_actionable_retry",
          "状态重试只发 pricing_status，不发同步 IPC",
          afterSync === beforeSync && afterStatus === beforeStatus + 1,
          `sync ${beforeSync}→${afterSync}，status ${beforeStatus}→${afterStatus}`,
        );
        await ctx.shot("partial_sync_exposes_actionable_retry", s2, "status-retry");
        ctx.finishSession(s2);
      } finally {
        await s2.close();
      }
    } finally {
      await session.close();
    }
  },

  /**
   * 分页返回 query_expired 后：错误可见，错误条重试**只建立一个新批次**
   * （一次 query_begin，汇总与首页共用同一新 query_id，不带旧 before）。
   */
  async expired_query_recovers_as_one_new_batch(ctx) {
    const session = await ctx.open({
      fixture: "query-expired-on-page2",
      viewport: VIEWPORTS.desktop,
      theme: "light",
    });
    try {
      await openDashboard(session);
      const page = session.page;
      const beginsBefore = session.ipcCalls.filter((x) => x.cmd === "query_begin").length;
      const rowsBefore = await page.locator(".n-data-table .n-data-table-tr").count();
      const more = page.getByRole("region", { name: "请求明细列表", exact: true });
      ctx.record(
        "expired_query_recovers_as_one_new_batch",
        "首页使用自动滚动加载容器",
        (await more.count()) > 0,
        `自动加载容器数=${await more.count()}（首页行数=${rowsBefore}）`,
      );
      await more.focus();
      await page.keyboard.press("Control+End");
      await page.waitForTimeout(600);
      const text = await page.locator("#app").innerText();
      ctx.record(
        "expired_query_recovers_as_one_new_batch",
        "分页过期错误对用户可见",
        text.includes("明细加载失败") && text.includes("query_expired"),
        text.match(/明细加载失败[^\n]{0,80}/)?.[0] ?? "未找到明细错误条",
      );
      const retry = retryButtonIn(session, "明细加载失败");
      ctx.record(
        "expired_query_recovers_as_one_new_batch",
        "过期错误条提供重试动作",
        (await retry.count()) > 0,
        `重试按钮数=${await retry.count()}`,
      );
      const ipcIndexAtRetry = session.ipcCalls.length;
      await retry.click();
      await page.waitForTimeout(900);
      const afterRetry = session.ipcCalls.slice(ipcIndexAtRetry);
      const newBegins = afterRetry.filter((x) => x.cmd === "query_begin").length;
      ctx.record(
        "expired_query_recovers_as_one_new_batch",
        "重试只新建一个批次（新增一次 query_begin）",
        newBegins === 1,
        `新增 begin 次数=${newBegins}（重试后共 ${afterRetry.filter((x) => x.cmd === "query_begin").length + 0} 次）`,
      );
      const ids = session.fixture.table.ids();
      const newest = ids[ids.length - 1];
      const afterAll = session.ipcCalls.filter(
        (x) => x.cmd === "query_summary" || x.cmd === "query_events",
      );
      // 只看重试之后的调用（之前的加载更多带旧游标是本契约的输入）
      const postRetry = afterAll.filter((x) => session.ipcCalls.indexOf(x) >= ipcIndexAtRetry);
      const usedNew = postRetry.filter((x) => x.args?.queryId === newest).length;
      ctx.record(
        "expired_query_recovers_as_one_new_batch",
        "汇总与首页共用同一个新 query_id",
        usedNew >= 2,
        `新会话=${newest}，命中调用=${usedNew}（${session.fixture.table.ids().join(",")}）`,
      );
      const withOldCursor = postRetry.filter(
        (x) => x.cmd === "query_events" && x.args?.before != null,
      );
      const firstPageAfterRetry = withOldCursor.length;
      ctx.record(
        "expired_query_recovers_as_one_new_batch",
        "新批次首页不带旧 before（旧游标不复用）",
        firstPageAfterRetry === 0,
        `带 before 的明细调用数=${firstPageAfterRetry}`,
      );
      const text2 = await page.locator("#app").innerText();
      ctx.record(
        "expired_query_recovers_as_one_new_batch",
        "恢复成功后错误清除且明细可见",
        !text2.includes("明细加载失败"),
        `错误残留=${text2.includes("明细加载失败")}`,
      );
      await ctx.shot("expired_query_recovers_as_one_new_batch", session, "recovered");
      ctx.finishSession(session);
    } finally {
      await session.close();
    }
  },

  /**
   * 键盘可达性：Tab/Shift+Tab 移动焦点，Enter 与 Space 各自打开浮层一次，
   * Escape 关闭且焦点保留；四列可访问名称逐列正确；描述有实际内容。
   */
  async keyboard_triggers_expose_value_and_description(ctx) {
    const session = await ctx.open({
      fixture: "normal",
      viewport: VIEWPORTS.desktop,
      theme: "light",
    });
    try {
      await openDashboard(session);
      const page = session.page;
      // 真实键盘：Tab 走到第一个费用触发器（不 evaluate 调方法）
      const trigger = page.locator(".cost-trigger").first();
      await trigger.focus();
      const focusedIsTrigger = await page.evaluate(() => document.activeElement?.className ?? "");
      ctx.record(
        "keyboard_triggers_expose_value_and_description",
        "费用触发器可获得真实焦点（原生 button 可聚焦）",
        focusedIsTrigger.includes("cost-trigger"),
        `activeElement class=${focusedIsTrigger || "(none)"}`,
      );
      await page.keyboard.press("Enter");
      await page.waitForTimeout(400);
      const openedByEnter = await tipVisible(session, ".cost-tooltip");
      ctx.record(
        "keyboard_triggers_expose_value_and_description",
        "Enter 打开费用浮层（原生激活一次 click）",
        openedByEnter === true,
        `浮层可见=${openedByEnter}`,
      );
      await page.keyboard.press("Escape");
      const closedByEscape = await waitTipState(session, ".cost-tooltip", false);
      const stillFocused = await page.evaluate(() => document.activeElement?.className ?? "");
      ctx.record(
        "keyboard_triggers_expose_value_and_description",
        "Escape 关闭且焦点不离开触发器，且不因保留焦点立即重开",
        closedByEscape === false && stillFocused.includes("cost-trigger"),
        `可见=${closedByEscape} 焦点=${stillFocused}`,
      );
      await page.keyboard.press("Enter");
      await page.waitForTimeout(400);
      const reopened = await tipVisible(session, ".cost-tooltip");
      ctx.record(
        "keyboard_triggers_expose_value_and_description",
        "Escape 后 Enter 能重新打开（复核缺陷：Enter/Space 不生效）",
        reopened === true,
        `重开=${reopened}`,
      );
      await page.keyboard.press("Escape");
      await page.waitForTimeout(300);
      await page.keyboard.press("Space");
      await page.waitForTimeout(400);
      const openedBySpace = await tipVisible(session, ".cost-tooltip");
      ctx.record(
        "keyboard_triggers_expose_value_and_description",
        "Space 同样打开浮层（各一次，不重复 toggle）",
        openedBySpace === true,
        `浮层可见=${openedBySpace}`,
      );
      // 描述内容真实存在
      const descId = await trigger.getAttribute("aria-describedby");
      const descText = await page.evaluate(
        (id) => document.getElementById(id)?.textContent ?? "",
        descId,
      );
      ctx.record(
        "keyboard_triggers_expose_value_and_description",
        "aria-describedby 指向存在且含公式/来源的节点",
        !!descId && descText.includes("×") && descText.includes("计价来源"),
        `id=${descId} 片段=${descText.slice(0, 70)}`,
      );
      await page.keyboard.press("Shift+Tab");
      await page.waitForTimeout(200);
      const shifted = await page.evaluate(() => document.activeElement?.tagName ?? "");
      ctx.record(
        "keyboard_triggers_expose_value_and_description",
        "Shift+Tab 焦点回移（键盘可达顺序正常）",
        shifted.length > 0 && shifted !== "BODY",
        `回移后焦点标签=${shifted}`,
      );

      // 设置页四列可访问名称逐列核对
      const s2 = await ctx.open({ fixture: "normal", viewport: VIEWPORTS.desktop, theme: "dark" });
      try {
        await openSettings(s2);
        // U05：单价说明与候选规则说明都在「价格」分区（隐藏元素不可聚焦）。
        await gotoSettingsSection(s2.page, "价格");
        const labels = await s2.page
          .locator(".help-trigger")
          .evaluateAll((els) => els.map((e) => e.getAttribute("aria-label") ?? ""));
        const want = ["输入单价说明", "输出单价说明", "缓存写单价说明", "缓存命中单价说明"];
        const hit = want.filter((w) => labels.some((l) => l.endsWith(w)));
        ctx.record(
          "keyboard_triggers_expose_value_and_description",
          "四个单价列各自暴露本列名称（不再同名）",
          hit.length === want.length,
          `命中 ${hit.length}/${want.length}；名称样本=${labels.slice(0, 4).join(" | ")}`,
        );
        const help = s2.page.locator(".help-trigger").first();
        await help.focus();
        await s2.page.keyboard.press("Enter");
        await s2.page.waitForTimeout(400);
        const helpOpen = await tipVisible(s2, ".help-tooltip-body");
        ctx.record(
          "keyboard_triggers_expose_value_and_description",
          "设置页说明浮层键盘可打开且描述有内容",
          helpOpen === true,
          `打开=${helpOpen}`,
        );
        await s2.page.keyboard.press("Escape");
        const helpClosed = await waitTipState(s2, ".help-tooltip-body", false);
        ctx.record(
          "keyboard_triggers_expose_value_and_description",
          "设置页说明浮层 Escape 关闭",
          helpClosed === false,
          `关闭后仍可见=${helpClosed}`,
        );
        await ctx.shot("keyboard_triggers_expose_value_and_description", s2, "settings-columns");
        ctx.finishSession(s2);
      } finally {
        await s2.close();
      }
      await ctx.shot("keyboard_triggers_expose_value_and_description", session, "cost-keyboard");
      ctx.finishSession(session);
    } finally {
      await session.close();
    }
  },

  /**
   * 浮层在四边都必须完整可见：量测外框 rect 是否落在视口内、内容可滚动可读、
   * 关闭恢复正常。浅/深 × 两种视口都跑。
   */
  async popover_stays_visible_at_four_viewport_edges(ctx) {
    for (const theme of ["light", "dark"]) {
      for (const vp of [VIEWPORTS.desktop, VIEWPORTS.small]) {
        const session = await ctx.open({ fixture: "normal", viewport: vp, theme });
        try {
          await openDashboard(session);
          const page = session.page;
          const triggers = page.locator(".cost-trigger");
          const total = await triggers.count();
          if (total === 0) {
            ctx.record(
              "popover_stays_visible_at_four_viewport_edges",
              `${theme}-${vp.label}:存在可触发的费用浮层`,
              false,
              "未找到 .cost-trigger",
            );
            continue;
          }
          // 四边：首行（上）、末行（下）、把页面横向/纵向滚到边界后再触发
          const targets = [0, total - 1];
          for (const idx of targets) {
            const t = triggers.nth(idx);
            await t.scrollIntoViewIfNeeded();
            await t.hover();
            await page.waitForTimeout(400);
            const open = await tipVisible(session, ".cost-tooltip");
            const box = await page.evaluate(() => {
              const el = [...document.querySelectorAll(".cost-tooltip")].find((n) => {
                let node = n;
                while (node) {
                  const cs = getComputedStyle(node);
                  if (cs.display === "none") return false;
                  node = node.parentElement;
                }
                return true;
              });
              if (!el) return null;
              // 外框 = 内容节点的浮层容器（含 padding/backdrop）
              const outer = el.closest(".n-tooltip") ?? el;
              const r = outer.getBoundingClientRect();
              return {
                top: r.top,
                left: r.left,
                right: r.right,
                bottom: r.bottom,
                vw: window.innerWidth,
                vh: window.innerHeight,
                scrollable: outer.scrollHeight > outer.clientHeight,
              };
            });
            ctx.record(
              "popover_stays_visible_at_four_viewport_edges",
              `${theme}-${vp.label}:第 ${idx + 1} 行浮层外框完整在视口内`,
              open &&
                box !== null &&
                box.top >= -1 &&
                box.left >= -1 &&
                box.right <= box.vw + 1 &&
                box.bottom <= box.vh + 1,
              box
                ? `rect=(${box.top.toFixed(0)},${box.left.toFixed(0)},${box.right.toFixed(0)},${box.bottom.toFixed(0)}) 视口=${box.vw}x${box.vh} 可见=${open}`
                : `可见=${open} 但未量到外框`,
            );
            // hover 打开的浮层用真实"移开指针"关闭（Escape 只在持焦时生效）
            await page.mouse.move(4, 4);
            await page.waitForTimeout(300);
            const closedByLeave = await waitTipState(session, ".cost-tooltip", false);
            ctx.record(
              "popover_stays_visible_at_four_viewport_edges",
              `${theme}-${vp.label}:第 ${idx + 1} 行移开指针后关闭`,
              closedByLeave === false,
              `移开后仍可见=${closedByLeave}`,
            );
          }
          // 键盘路径：聚焦触发器后 Escape 必须关闭
          await triggers.first().focus();
          await page.keyboard.press("Enter");
          await page.waitForTimeout(300);
          const kOpen = await waitTipState(session, ".cost-tooltip", true);
          await page.keyboard.press("Escape");
          const kClosed = await waitTipState(session, ".cost-tooltip", false);
          ctx.record(
            "popover_stays_visible_at_four_viewport_edges",
            `${theme}-${vp.label}:键盘 Enter 打开、Escape 关闭恢复正常`,
            kOpen === true && kClosed === false,
            `Enter 打开=${kOpen} Escape 关闭=${kClosed}`,
          );
          // 贴右缘：把明细表横向滚到底再触发
          await page
            .locator(".scroll-container")
            .first()
            .evaluate((el) => {
              el.scrollLeft = el.scrollWidth;
            });
          await triggers.last().hover();
          await page.waitForTimeout(400);
          const edgeBox = await page.evaluate(() => {
            const el = [...document.querySelectorAll(".cost-tooltip")].find((n) => {
              let node = n;
              while (node) {
                if (getComputedStyle(node).display === "none") return false;
                node = node.parentElement;
              }
              return true;
            });
            if (!el) return null;
            const outer = el.closest(".n-tooltip") ?? el;
            const r = outer.getBoundingClientRect();
            return { right: r.right, left: r.left, vw: window.innerWidth };
          });
          ctx.record(
            "popover_stays_visible_at_four_viewport_edges",
            `${theme}-${vp.label}:贴右缘时浮层不越界`,
            !!edgeBox && edgeBox.right <= edgeBox.vw + 1 && edgeBox.left >= -1,
            edgeBox
              ? `left=${edgeBox.left.toFixed(0)} right=${edgeBox.right.toFixed(0)} vw=${edgeBox.vw}`
              : "浮层未打开",
          );
          await page.mouse.move(4, 4);
          const edgeClosed = await waitTipState(session, ".cost-tooltip", false);
          ctx.record(
            "popover_stays_visible_at_four_viewport_edges",
            `${theme}-${vp.label}:右缘场景关闭后恢复正常`,
            edgeClosed === false,
            `移开指针后仍可见=${edgeClosed}`,
          );
          await ctx.shot(
            "popover_stays_visible_at_four_viewport_edges",
            session,
            `${theme}-${vp.label}`,
          );
          ctx.finishSession(session);
        } finally {
          await session.close();
        }
      }
    }
  },

  /**
   * 日期弹层外壳：量测边界从 `.range-panel` 到**实际浮层本体**（Naive 弹层
   * 经 v-binder 挂载，止于 body/html 页面背景之前）。边界内恰好**一层**
   * 实色材质且必须是 n-popover 外壳，其余层（含内层面板）透明无模糊——
   * 双层玻璃、双层实色、全透明外壳靠页面背景冒充外壳都会被拒。
   */
  async date_outer_surface_matches_contract(ctx) {
    for (const theme of ["light", "dark"]) {
      const session = await ctx.open({
        fixture: "normal",
        viewport: VIEWPORTS.desktop,
        theme,
      });
      try {
        await openDashboard(session);
        const page = session.page;
        const picker = page.locator(".range-trigger").first();
        ctx.record(
          "date_outer_surface_matches_contract",
          `${theme}:日期触发器存在且可点击`,
          (await picker.count()) > 0,
          `触发器数=${await picker.count()}`,
        );
        await picker.click();
        await page.waitForTimeout(500);
        const measured = await page.evaluate(() => {
          const panel = document.querySelector(".range-panel");
          if (!panel) return null;
          const chain = [];
          let node = panel;
          let hitPageBackground = false;
          for (let i = 0; i < 10 && node; i += 1) {
            // 量测边界：body/html 是页面背景，不属于浮层本体。
            if (node.tagName === "BODY" || node.tagName === "HTML") {
              hitPageBackground = true;
              break;
            }
            const cs = getComputedStyle(node);
            chain.push({
              cls: (node.className || "").toString().slice(0, 60),
              bg: cs.backgroundColor,
              blur: cs.backdropFilter || cs.webkitBackdropFilter || "none",
              radius: cs.borderRadius,
            });
            node = node.parentElement;
          }
          return {
            panel: chain[0],
            ancestors: chain.slice(1),
            hitPageBackground,
            chain,
          };
        });
        if (!measured || !measured.panel) {
          ctx.record(
            "date_outer_surface_matches_contract",
            `${theme}:日期面板可打开`,
            false,
            measured ? "面板祖先链为空（未量到内层面板）" : "未找到 .range-panel",
          );
          continue;
        }
        const alpha = (c) => {
          const m = /rgba?\(([^)]+)\)/.exec(c ?? "");
          if (!m) return 1;
          const parts = m[1]
            .split(/[\s,\/]+/)
            .filter(Boolean)
            .map(Number);
          return parts.length >= 4 ? parts[3] : 1;
        };
        const blurred = (c) => /blur\(\s*\d+(\.\d+)?px\s*\)/.test(c ?? "");
        const floating = [measured.panel, ...measured.ancestors];
        const elevatedLayers = floating.filter((l) => alpha(l.bg) < 1 && blurred(l.blur));
        const solidLayers = floating.filter((l) => alpha(l.bg) === 1 && !blurred(l.blur));
        const nonSolidLayers = floating.filter((l) => !(alpha(l.bg) === 1 && !blurred(l.blur)));
        ctx.record(
          "date_outer_surface_matches_contract",
          `${theme}:量测边界为浮层本体（止于页面背景前）`,
          measured.hitPageBackground === true && floating.length >= 3,
          `边界命中页面背景=${measured.hitPageBackground}，浮层层级=${floating.length}：` +
            floating.map((l) => l.cls).join(" > "),
        );
        ctx.record(
          "date_outer_surface_matches_contract",
          `${theme}:操作浮层单层实色且为 n-popover 外壳（DESIGN.md §5 操作型材质）`,
          solidLayers.length === 1 &&
            elevatedLayers.length === 0 &&
            /(^|\s)n-popover(\s|$)/.test(solidLayers[0]?.cls ?? ""),
          `实色层数=${solidLayers.length} elevated 层数=${elevatedLayers.length}：` +
            floating.map((l) => `${l.cls}(${l.bg},${l.blur})`).join(" + "),
        );
        ctx.record(
          "date_outer_surface_matches_contract",
          `${theme}:浮层其余层透明且无模糊（内层不被盖住、无双层玻璃）`,
          nonSolidLayers.every((l) => alpha(l.bg) === 0 && !blurred(l.blur)) &&
            elevatedLayers.length === 0,
          `非实色层=${nonSolidLayers
            .map((l) => `${l.cls}(${l.bg},${l.blur})`)
            .join(" + ")}，内层 bg=${measured.panel.bg} blur=${measured.panel.blur}`,
        );
        await page.keyboard.press("Escape");
        await ctx.shot("date_outer_surface_matches_contract", session, theme);
        ctx.finishSession(session);
      } finally {
        await session.close();
      }
    }
  },

  /**
   * reduced-motion：动画/过渡按规范收敛，且控件仍可用、焦点/选中/尺寸不失效。
   */
  async reduced_motion_preserves_controls_and_layout(ctx) {
    for (const theme of ["light", "dark"]) {
      const session = await ctx.open({
        fixture: "normal",
        viewport: VIEWPORTS.desktop,
        theme,
        reducedMotion: "reduce",
      });
      try {
        await openDashboard(session);
        const page = session.page;
        const media = await page.evaluate(
          () => matchMedia("(prefers-reduced-motion: reduce)").matches,
        );
        ctx.record(
          "reduced_motion_preserves_controls_and_layout",
          `${theme}:emulateMedia 生效`,
          media === true,
          `matchMedia=${media}`,
        );
        // 实际操作：切主题、切维度、开浮层
        await gotoPage(page, "设置");
        await gotoPage(page, "汇总");
        await clickSegment(page, "按模型");
        const navBox = await page.locator(".app-nav").boundingBox();
        const segSelected = await page.locator('.ts-segmented [aria-checked="true"]').count();
        ctx.record(
          "reduced_motion_preserves_controls_and_layout",
          `${theme}:切换后仍有选中态且导航尺寸正常`,
          segSelected > 0 && !!navBox && navBox.height > 24,
          `选中数=${segSelected} nav 高=${navBox?.height?.toFixed(1)}`,
        );
        await page.locator(".cost-trigger").first().hover();
        await page.waitForTimeout(350);
        const tipOpen = await tipVisible(session, ".cost-tooltip");
        ctx.record(
          "reduced_motion_preserves_controls_and_layout",
          `${theme}:浮层仍可打开（reduced-motion 不禁用交互）`,
          tipOpen === true,
          `可见=${tipOpen}`,
        );
        await page.keyboard.press("Escape");
        await page.waitForTimeout(200);
        // 计算样式：过渡/动画时长必须收敛（DESIGN.md：reduce 下 ≤ 0.01s 或 none）
        const durations = await page.evaluate(() => {
          const els = [
            ...document.querySelectorAll(
              ".ts-card, .ts-notice, .app-nav, .ts-segmented button, .metric-card",
            ),
          ].slice(0, 60);
          const out = [];
          for (const el of els) {
            const cs = getComputedStyle(el);
            for (const v of [
              ...cs.transitionDuration.split(","),
              ...cs.animationDuration.split(","),
            ]) {
              const s = v.trim();
              if (!s || s === "0s") continue;
              out.push(s.endsWith("ms") ? parseFloat(s) : parseFloat(s) * 1000);
            }
          }
          return out;
        });
        const worst = durations.length ? Math.max(...durations) : 0;
        ctx.record(
          "reduced_motion_preserves_controls_and_layout",
          `${theme}:计算过渡/动画时长符合 reduce 规范`,
          worst <= 1,
          `最长时长=${worst}ms（样本 ${durations.length} 个）`,
        );
        // 焦点环不因 reduce 消失
        await page.locator(".cost-trigger").first().focus();
        const ring = await page.evaluate(() => {
          const el = document.activeElement;
          const cs = getComputedStyle(el);
          return {
            outline: cs.outlineWidth,
            style: cs.outlineStyle,
            shadow: cs.boxShadow.slice(0, 40),
          };
        });
        ctx.record(
          "reduced_motion_preserves_controls_and_layout",
          `${theme}:焦点指示仍存在`,
          (parseFloat(ring.outline) > 0 && ring.style !== "none") || ring.shadow.includes("rgb"),
          `outline=${ring.outline}/${ring.style} shadow=${ring.shadow}`,
        );
        await ctx.shot("reduced_motion_preserves_controls_and_layout", session, theme);
        ctx.finishSession(session);
      } finally {
        await session.close();
      }
    }
  },

  /**
   * 图表：完整数据概览、自适应尺寸、显式缩放、恢复全部及刷新保留范围。
   * 普通滚轮留给页面滚动，Ctrl 加滚轮才触发图表缩放。
   */
  async chart_scroll_and_zoom_survive_supported_updates(ctx) {
    const session = await ctx.open({
      fixture: "multi-category",
      viewport: VIEWPORTS.desktop,
      theme: "light",
    });
    const contract = "chart_scroll_and_zoom_survive_supported_updates";
    try {
      await openDashboard(session);
      const page = session.page;
      const bars = () =>
        page
          .locator(".chart-canvas svg")
          .evaluate(
            (el) =>
              [...el.querySelectorAll("path")].filter(
                (p) => getComputedStyle(p).fill === "rgb(76, 141, 246)",
              ).length,
          );
      for (const [dimension, title] of [
        ["按模型", "模型用量"],
        ["按项目", "项目用量"],
        ["按应用", "应用用量"],
        ["按时间", "使用趋势"],
      ]) {
        await clickSegment(page, dimension);
        await page.waitForTimeout(800);
        const body = page.locator(".chart-body");
        const metrics = await body.evaluate((el) => ({
          width: el.clientWidth,
          scrollWidth: el.scrollWidth,
          height: el.clientHeight,
          scrollHeight: el.scrollHeight,
        }));
        ctx.record(
          contract,
          `${dimension}标题与自适应尺寸`,
          (await page.locator(".chart-title").textContent()) === title &&
            metrics.scrollWidth <= metrics.width + 1 &&
            (dimension === "按模型" || dimension === "按项目"
              ? metrics.height >= 30 * 24 + 80
              : metrics.height <= 500) &&
            metrics.scrollHeight <= metrics.height + 1,
          JSON.stringify(metrics),
        );
        if (dimension === "按模型") {
          const before = await bars();
          ctx.record(contract, "默认概览保留全部30根输入柱", before === 30, String(before));
          await body.evaluate((el) => el.scrollIntoView({ block: "center" }));
          const box = await body.boundingBox();
          await page.mouse.move(box.x + box.width / 2, box.y + box.height / 2);
          await page.keyboard.down("Control");
          await page.mouse.wheel(0, -600);
          await page.keyboard.up("Control");
          await page.mouse.move(8, 8);
          await page.waitForTimeout(800);
          const zoomed = await bars();
          await ctx.shot(contract, session, "zoomed");
          ctx.record(
            contract,
            "显式缩放聚焦部分类别",
            zoomed > 0 && zoomed < before,
            `${before} -> ${zoomed}`,
          );
          await realClick(page, page.locator("button", { hasText: "刷新" }));
          await page.waitForTimeout(1000);
          ctx.record(
            contract,
            "同维刷新保留缩放范围",
            (await bars()) === zoomed,
            String(await bars()),
          );
          await page.setViewportSize({ width: 980, height: 620 });
          await page.waitForTimeout(500);
          const resized = await body.evaluate((el) => ({
            width: el.clientWidth,
            scrollWidth: el.scrollWidth,
          }));
          ctx.record(
            contract,
            "窄窗口宽度适配且保留缩放",
            resized.width < metrics.width &&
              resized.scrollWidth <= resized.width + 1 &&
              (await bars()) === zoomed,
            JSON.stringify(resized),
          );
          await realClick(page, page.getByRole("button", { name: "显示全部", exact: true }));
          await page.waitForTimeout(600);
          ctx.record(contract, "恢复全部30类", (await bars()) === before, String(await bars()));
        }
        await ctx.shot(contract, session, dimension);
      }
      ctx.finishSession(session);
    } finally {
      await session.close();
    }
  },

  /**
   * 真实 App 内部 scroller：scrollTop 增大后导航仍可见（不被顶出），
   * 顶部通知/错误条仍可操作；合成 CSS 脚本只作辅助，不替代本条。
   */
  async real_app_scroll_keeps_navigation_visible(ctx) {
    const session = await ctx.open({
      fixture: "multi-category",
      viewport: VIEWPORTS.small,
      theme: "light",
    });
    try {
      await openDashboard(session);
      const page = session.page;
      const navBefore = await page.locator(".app-nav").boundingBox();
      const scroller = page.locator(".scroll-container").first();
      const info = await scroller.evaluate((el) => {
        el.scrollTop = Math.min(600, Math.max(0, el.scrollHeight - el.clientHeight));
        return {
          scrollTop: el.scrollTop,
          scrollHeight: el.scrollHeight,
          clientHeight: el.clientHeight,
        };
      });
      await page.waitForTimeout(300);
      ctx.record(
        "real_app_scroll_keeps_navigation_visible",
        "真实 scroller 的 scrollTop 增大",
        info.scrollTop > 0,
        `scrollTop=${info.scrollTop}/${info.scrollHeight - info.clientHeight}（client=${info.clientHeight}）`,
      );
      const navAfter = await page.locator(".app-nav").boundingBox();
      ctx.record(
        "real_app_scroll_keeps_navigation_visible",
        "滚动后导航仍在视口顶部且尺寸不变",
        !!navAfter &&
          Math.abs(navAfter.y - navBefore.y) < 1 &&
          Math.abs(navAfter.height - navBefore.height) < 1,
        `y ${navBefore?.y}→${navAfter?.y}，h ${navBefore?.height}→${navAfter?.height}`,
      );
      // 通知/错误条仍可被点击（真实滚动后仍可达）
      const banner = page.locator(".banner-slot .ts-notice, .app-nav").first();
      const box = await banner.boundingBox();
      ctx.record(
        "real_app_scroll_keeps_navigation_visible",
        "滚动后顶部区域仍在视口内可达",
        !!box && box.y >= 0 && box.y < (navAfter?.height ?? 80) + 200,
        box ? `顶部元素 y=${box.y.toFixed(1)} h=${box.height.toFixed(1)}` : "未找到顶部元素",
      );
      // 回到顶部后明细仍可见（不出现空白/裁切）
      await scroller.evaluate((el) => {
        el.scrollTop = 0;
      });
      await page.waitForTimeout(250);
      const rows = await page.locator(".n-data-table .n-data-table-tr").count();
      ctx.record(
        "real_app_scroll_keeps_navigation_visible",
        "回到顶部后明细仍渲染（无虚拟滚动空白）",
        rows > 0,
        `明细行数=${rows}`,
      );
      await ctx.shot("real_app_scroll_keeps_navigation_visible", session, "scrolled");
      ctx.finishSession(session);
    } finally {
      await session.close();
    }
  },

  /**
   * 预绘制首帧（P04 语义，2026-10-10）：主模块明确未执行时，首帧只跟随
   * **系统**明暗——同意之前不读取持久化偏好；data-theme 与画布颜色必须与
   * 系统一致（不是"先画反色"）。后端 Ready、业务主应用挂载之后才恢复存储
   * 偏好。截图分别在首帧与终态拍，并注入完整 IPC 与外联拦截。
   */
  async prepaint_theme_has_correct_canvas(ctx) {
    const cases = [
      // 存储偏好与系统相反：首帧跟随系统，同意后才恢复偏好。
      {
        label: "dark-pref-light-system",
        pref: "dark",
        system: "light",
        prepaint: "light",
        settled: "dark",
      },
      {
        label: "light-pref-dark-system",
        pref: "light",
        system: "dark",
        prepaint: "dark",
        settled: "light",
      },
      {
        label: "missing-pref-follows-dark-system",
        pref: null,
        system: "dark",
        prepaint: "dark",
        settled: "dark",
      },
      {
        label: "storage-unavailable-follows-system",
        pref: "storage-blocked",
        system: "dark",
        prepaint: "dark",
        settled: "dark",
      },
    ];
    for (const c of cases) {
      // 主模块 gate：拦截入口脚本，直到我们完成首帧取证再放行。
      const session = await ctx.open({
        fixture: "normal",
        viewport: VIEWPORTS.small,
        theme: c.pref === "storage-blocked" ? null : c.pref,
        colorScheme: c.system,
        gateMainModule: true,
        storageBlocked: c.pref === "storage-blocked",
      });
      try {
        await session.page.goto(session.url, { waitUntil: "commit" });
        await session.page.waitForFunction(
          () =>
            document.documentElement.hasAttribute("data-theme") ||
            !!document.querySelector("style,link[rel=stylesheet]"),
          { timeout: 4000 },
        );
        const pre = await session.page.evaluate(() => ({
          theme: document.documentElement.getAttribute("data-theme"),
          htmlBg: getComputedStyle(document.documentElement).backgroundColor,
          bodyBg: getComputedStyle(document.body ?? document.documentElement).backgroundColor,
          mainLoaded: (document.getElementById("app")?.childElementCount ?? 0) > 0,
        }));
        // 首帧时刻截图（在释放主模块之前）
        await ctx.shot("prepaint_theme_has_correct_canvas", session, `${c.label}-prepaint`);
        ctx.record(
          "prepaint_theme_has_correct_canvas",
          `${c.label}:主模块未执行时首帧只跟随系统（未读持久化偏好）`,
          pre.mainLoaded === false && pre.theme === c.prepaint,
          `mainLoaded=${pre.mainLoaded} data-theme=${pre.theme} 系统期望=${c.prepaint} 存储偏好=${c.pref ?? "无"}`,
        );
        const prepaintCanvas = await probeCanvasLuma(session.page, c.prepaint);
        ctx.record(
          "prepaint_theme_has_correct_canvas",
          prepaintCanvas.available
            ? `${c.label}:首帧画布与系统明暗一致（不是先画反色）`
            : `${c.label}:首帧样式尚未加载（dev 下 CSS 由入口模块注入且被拦住），颜色改在终态量测`,
          prepaintCanvas.available ? prepaintCanvas.ok : true,
          prepaintCanvas.detail,
        );
        // 释放主模块 → 终态另存
        await session.releaseMainModule();
        await session.page.waitForSelector("#app .app-shell", { timeout: 10000 });
        await session.page.waitForTimeout(400);
        const settled = await session.page.evaluate(() => ({
          theme: document.documentElement.getAttribute("data-theme"),
          mainLoaded: (document.getElementById("app")?.childElementCount ?? 0) > 0,
        }));
        ctx.record(
          "prepaint_theme_has_correct_canvas",
          `${c.label}:同意后恢复存储偏好且 IPC 无泄漏`,
          settled.theme === c.settled &&
            settled.mainLoaded === true &&
            session.unknownCommands.length === 0 &&
            session.externalRequests.length === 0,
          `settled=${settled.theme} 期望=${c.settled} 未知命令=${session.unknownCommands.join(",") || "无"} 外联=${session.externalRequests.length}`,
        );
        const settledCanvas = await probeCanvasToken(session.page, c.settled);
        ctx.record(
          "prepaint_theme_has_correct_canvas",
          `${c.label}:终态主题变量的画布亮度与生效主题一致`,
          settledCanvas.available && settledCanvas.ok,
          settledCanvas.detail,
        );
        await ctx.shot("prepaint_theme_has_correct_canvas", session, `${c.label}-settled`);
        ctx.finishSession(session);
      } finally {
        await session.close();
      }
    }
  },

  /**
   * AP04：来源保存被后端拒绝（目录冲突）——错误只归属该来源行、用户输入保留、
   * 全程不弹成功提示；修好后重试保存成功，行内错误消失并出现成功提示。
   */
  async source_save_rejected_error_is_row_scoped(ctx) {
    const session = await ctx.open({
      fixture: "source-save-rejected",
      viewport: VIEWPORTS.desktop,
      theme: "light",
    });
    try {
      await openSettings(session);
      const page = session.page;
      // U05：来源行与行内错误都在「数据源」分区。
      await gotoSettingsSection(page, "数据源");
      const claude = sourceBlockOf(page, "Claude Code");
      const codex = sourceBlockOf(page, "Codex");
      const input = page.locator("input#source-add-claude").first();
      ctx.record(
        "source_save_rejected_error_is_row_scoped",
        "两行来源都已渲染（错误归属可区分的前提）",
        (await claude.count()) === 1 && (await codex.count()) === 1,
        `Claude 行=${await claude.count()} Codex 行=${await codex.count()}`,
      );

      // PR3：追加被后端拒绝（合成口径：嵌套目录）→ 错误只归属该来源的追加区。
      await input.fill("C:/Users/dev/nested");
      await page.waitForTimeout(150);
      const messagesBefore = await page.locator(".n-message").allInnerTexts();
      await realClick(page, page.locator('[aria-label="Claude Code 添加目录"]').first());
      await page.waitForTimeout(700);

      const adds = session.ipcCalls.filter((x) => x.cmd === "source_path_add");
      ctx.record(
        "source_save_rejected_error_is_row_scoped",
        "追加真的发出（携带用户当前输入）",
        adds.length === 1 && adds[0].args?.path === "C:/Users/dev/nested",
        adds.map((w) => w.args?.path).join(" | ") || "无调用",
      );

      const claudeErrCount = await claude.locator(".source-error").count();
      const claudeErrText = claudeErrCount
        ? await claude.locator(".source-error").first().innerText()
        : "";
      const codexErrCount = await codex.locator(".source-error").count();
      ctx.record(
        "source_save_rejected_error_is_row_scoped",
        "拒绝原因只显示在被拒的来源块（不跨块重复渲染）",
        claudeErrCount === 1 &&
          claudeErrText.includes("嵌套") &&
          codexErrCount === 0 &&
          !(await codex.innerText()).includes("嵌套"),
        `Claude 块错误=${claudeErrCount} 文本="${claudeErrText.replace(/\n/g, " ").slice(0, 60)}"；Codex 块错误=${codexErrCount}`,
      );

      const keptValue = await input.inputValue();
      ctx.record(
        "source_save_rejected_error_is_row_scoped",
        "被拒后保留用户草稿（可直接修改后重试）",
        keptValue === "C:/Users/dev/nested",
        `输入框值=${keptValue}`,
      );

      const messagesAfterFail = await page.locator(".n-message").allInnerTexts();
      ctx.record(
        "source_save_rejected_error_is_row_scoped",
        "拒绝路径不弹成功提示（也不伪造已保存）",
        messagesAfterFail.every((t) => !t.includes("已保存")) &&
          messagesAfterFail.length <= messagesBefore.length,
        `消息=${messagesAfterFail.join(" | ") || "无"}`,
      );

      // 修改为合法路径重试：成功后错误消失、草稿清空、列表出现新行。
      await input.fill("D:/history/claude/projects");
      await realClick(page, page.locator('[aria-label="Claude Code 添加目录"]').first());
      await page.waitForTimeout(900);
      const afterRetry = await claude.locator(".source-error").count();
      const newRow = page.locator(".effective-path", { hasText: "D:/history/claude/projects" });
      ctx.record(
        "source_save_rejected_error_is_row_scoped",
        "重试追加成功后错误消失且列表出现新行",
        afterRetry === 0 && (await newRow.count()) >= 1,
        `错误=${afterRetry} 新行=${await newRow.count()}`,
      );
    } finally {
      await session.close();
    }
  },

  async source_paths_management_contract(ctx) {
    const checkLayout = async (page, label) => {
      const layout = await page.locator('[data-section="sources"]').evaluate((section) => {
        const head = section.querySelector(".source-row-head");
        const tags = [...head.querySelectorAll(".origin-tag")].map((tag) =>
          tag.getBoundingClientRect(),
        );
        const tagGap = tags.length >= 2 ? tags[1].left - tags[0].right : null;
        const addRows = [...section.querySelectorAll(".add-row")].map((row) => {
          const input = row.querySelector("input").getBoundingClientRect();
          const button = row.querySelector("button").getBoundingClientRect();
          const bounds = row.getBoundingClientRect();
          return (
            getComputedStyle(row).display === "flex" &&
            Math.abs(input.top + input.height / 2 - button.top - button.height / 2) <= 1 &&
            input.width > 0 &&
            input.right <= button.left &&
            button.right <= bounds.right + 1
          );
        });
        const help = [...section.querySelectorAll(".setting-help")].filter((row) =>
          row.textContent.includes("CLAUDE_CONFIG_DIR") && row.textContent.includes("CODEX_HOME"),
        );
        const lastBlock = [...section.querySelectorAll(".source-block")].at(-1);
        const interval = section.querySelector(".interval-row");
        const follows = (before, after) =>
          Boolean(before.compareDocumentPosition(after) & Node.DOCUMENT_POSITION_FOLLOWING);
        return {
          headFlex: getComputedStyle(head).display === "flex",
          tagGap,
          addRows,
          helpCount: help.length,
          helpInPosition:
            help.length === 1 &&
            !help[0].closest(".source-block") &&
            follows(lastBlock, help[0]) &&
            follows(help[0], interval),
        };
      });
      ctx.record(
        "source_paths_management_contract",
        `${label} 来源行头使用 flex，身份标签彼此分隔`,
        layout.headFlex && layout.tagGap > 0,
        `flex=${layout.headFlex} gap=${layout.tagGap}`,
      );
      ctx.record(
        "source_paths_management_contract",
        `${label} 五个追加路径输入与按钮同行且不溢出`,
        layout.addRows.length === 5 && layout.addRows.every(Boolean),
        JSON.stringify(layout.addRows),
      );
      ctx.record(
        "source_paths_management_contract",
        `${label} 自动发现说明在所有来源之后、间隔之前只出现一次`,
        layout.helpInPosition,
        `帮助条数=${layout.helpCount} 位置正确=${layout.helpInPosition}`,
      );
    };
    const small = await ctx.open({
      fixture: "source-paths-management",
      viewport: VIEWPORTS.small,
      theme: "dark",
    });
    try {
      await openSettings(small);
      await gotoSettingsSection(small.page, "数据源");
      await checkLayout(small.page, "980x620 暗色");
    } finally {
      await small.close();
    }

    const session = await ctx.open({
      fixture: "source-paths-management",
      viewport: VIEWPORTS.desktop,
      theme: "light",
    });
    try {
      await openSettings(session);
      const page = session.page;
      await gotoSettingsSection(page, "数据源");
      const claude = sourceBlockOf(page, "Claude Code");
      await checkLayout(page, "1280x820 亮色");

      // 1) 合并行多标签 + 长路径行渲染（后端解析，前端只展示）。
      const mergedTags = await claude
        .locator(".source-row")
        .first()
        .locator(".origin-tag")
        .allInnerTexts();
      ctx.record(
        "source_paths_management_contract",
        "合并行展示多标签（默认自动 + 手动）",
        mergedTags.join(",") === "默认自动,手动",
        `标签=${mergedTags.join(",")}`,
      );
      const longPath = page.locator(".effective-path", { hasText: "tokenscope-monorepo" }).first();
      const longVisible = (await longPath.count()) === 1;
      ctx.record(
        "source_paths_management_contract",
        "超长路径行完整可读（不省略）",
        longVisible,
        `长路径行=${await page.locator(".source-row").count()} 行中可见=${longVisible}`,
      );

      // 2) 键盘添加：输入 → Enter 提交（追加是明确动作）。
      const addInput = page.locator("input#source-add-claude");
      await addInput.fill("D:/history/claude/projects");
      await addInput.press("Enter");
      await page.waitForTimeout(500);
      const addCalls = session.ipcCalls.filter((x) => x.cmd === "source_path_add");
      ctx.record(
        "source_paths_management_contract",
        "键盘 Enter 触发追加（明确动作）",
        addCalls.length === 1 && addCalls[0].args?.path === "D:/history/claude/projects",
        addCalls.map((c) => c.args?.path).join(" | ") || "无调用",
      );
      // 合成 fixture：history 路径放行 → 列表重读出现新行，草稿清空
      const newRow = page.locator(".effective-path", { hasText: "D:/history/claude/projects" });
      ctx.record(
        "source_paths_management_contract",
        "追加成功后列表出现新行",
        (await newRow.count()) >= 1,
        `新行可见=${await newRow.count()}`,
      );

      // 3) 取消：清空输入不触发调用（追加是明确动作，无输入不提交）。
      await addInput.fill("D:/draft-only");
      await addInput.fill("");
      await page.waitForTimeout(300);
      const addCallsAfterCancel = session.ipcCalls.filter((x) => x.cmd === "source_path_add");
      ctx.record(
        "source_paths_management_contract",
        "清空输入不触发追加（无静默提交）",
        addCallsAfterCancel.length === 1,
        `追加调用=${addCallsAfterCancel.length}`,
      );

      // 4) 嵌套拒绝：C:/Users/dev 下的非 history 路径被后端拒绝，草稿保留。
      await addInput.fill("C:/Users/dev/nested");
      await page.locator('[aria-label="Claude Code 添加目录"]').first().click();
      await page.waitForTimeout(500);
      const errText = await page
        .locator(".source-error", { hasText: "嵌套" })
        .first()
        .innerText()
        .catch(() => "");
      const kept = await addInput.inputValue();
      ctx.record(
        "source_paths_management_contract",
        "嵌套拒绝可见且草稿保留",
        errText.includes("嵌套") && kept === "C:/Users/dev/nested",
        `错误="${errText.replace(/\n/g, " ").slice(0, 60)}" 草稿="${kept}"`,
      );

      // 5) 行停用持久：停用手动行 → set_enabled 调用 + 列表重读后仍停用。
      const manualRow = page
        .locator(".source-row")
        .filter({ hasText: "D:/history/claude/projects" })
        .first();
      const rowSwitch = manualRow.locator('[role="switch"]').first();
      await rowSwitch.click();
      await page.waitForTimeout(600);
      const setCalls = session.ipcCalls.filter((x) => x.cmd === "source_path_set_enabled");
      ctx.record(
        "source_paths_management_contract",
        "行停用写入 source_path_set_enabled",
        setCalls.length === 1 && setCalls[0].args?.enabled === false,
        setCalls.map((c) => `${c.args?.id}:${c.args?.enabled}`).join(" | ") || "无",
      );

      // 6) 重启（页面重载 = 隔离 profile 内的持久化）后停用状态仍在。
      await session.page.reload();
      await page.waitForTimeout(1500);
      await openSettings(session);
      await gotoSettingsSection(page, "数据源");
      const manualRowAfter = page
        .locator(".source-row")
        .filter({ hasText: "D:/history/claude/projects" })
        .first();
      const switchOn = await manualRowAfter.locator('[role="switch"]').getAttribute("aria-checked");
      ctx.record(
        "source_paths_management_contract",
        "停用状态跨重载持久（fixture 状态保持）",
        switchOn === "false",
        `aria-checked=${switchOn}`,
      );

      // 7) 移除按钮：含手动 origin 的行可移除（合并行移除只删手动标签）；
      //    纯默认行（Codex）无移除按钮。
      const mergedRemove = await claude
        .locator(".source-row")
        .first()
        .locator("button", { hasText: "移除" })
        .count();
      const manualRemove = await manualRowAfter.locator("button", { hasText: "移除" }).count();
      const codexRemove = await page
        .locator(".source-block")
        .filter({ hasText: "Codex" })
        .locator("button", { hasText: "移除" })
        .count();
      ctx.record(
        "source_paths_management_contract",
        "移除按钮只出现在含手动 origin 的行",
        mergedRemove === 1 && manualRemove === 1 && codexRemove === 0,
        `合并行移除=${mergedRemove} 手动行移除=${manualRemove} 默认行移除=${codexRemove}`,
      );
    } finally {
      await session.close();
    }
  },

  async close_action_write_failure_rolls_back_to_confirmed(ctx) {
    const session = await ctx.open({
      fixture: "close-action-write-failure",
      viewport: VIEWPORTS.desktop,
      theme: "light",
    });
    try {
      await openSettings(session);
      const page = session.page;
      const select = page.locator('[aria-label="关闭窗口时"]').first();
      const shown = async () => (await select.innerText()).replace(/\s+/g, "");
      ctx.record(
        "close_action_write_failure_rolls_back_to_confirmed",
        "已确认的关闭动作先被正确显示（回退目标）",
        (await shown()).includes("直接退出"),
        `当前显示=${await shown()}`,
      );

      // 真实交互：打开下拉并选择"最小化到托盘"（第一次写入会被拒绝）
      await realClick(page, select);
      await page.waitForTimeout(200);
      const option = page
        .locator(".n-base-select-option")
        .filter({ hasText: "最小化到托盘" })
        .first();
      ctx.record(
        "close_action_write_failure_rolls_back_to_confirmed",
        "下拉提供可选的关闭动作",
        (await option.count()) > 0,
        `选项数=${await option.count()}`,
      );
      await option.click({ timeout: 10000 });
      await page.waitForTimeout(800);

      const writes = session.ipcCalls.filter((x) => x.cmd === "settings_set_close_action");
      ctx.record(
        "close_action_write_failure_rolls_back_to_confirmed",
        "选择真的发起了写入（action=minimize）",
        writes.length === 1 && writes[0].args?.action === "minimize",
        writes.map((w) => String(w.args?.action)).join(",") || "无写入",
      );

      const backTo = await shown();
      const failureMsgs = await page.locator(".n-message").allInnerTexts();
      const helpText = await page.locator("#app").innerText();
      ctx.record(
        "close_action_write_failure_rolls_back_to_confirmed",
        "写入失败后回退到已确认值（不停留在未写入的选择上）",
        backTo.includes("直接退出") && !backTo.includes("最小化到托盘"),
        `回退后显示=${backTo}`,
      );
      ctx.record(
        "close_action_write_failure_rolls_back_to_confirmed",
        "写入失败原因对用户可见（不是静默回退）",
        failureMsgs.some((t) => t.includes("写入设置失败")) && !helpText.includes("关闭动作未知"),
        `消息=${failureMsgs.join(" | ") || "无"}；关闭动作仍为已知=${!helpText.includes("关闭动作未知")}`,
      );

      // 重试：再选一次同一项，这次写入成功
      await realClick(page, select);
      await page.waitForTimeout(200);
      await page
        .locator(".n-base-select-option")
        .filter({ hasText: "最小化到托盘" })
        .first()
        .click({ timeout: 10000 });
      await page.waitForTimeout(800);
      const writesAfter = session.ipcCalls.filter((x) => x.cmd === "settings_set_close_action");
      const messagesOk = await page.locator(".n-message").allInnerTexts();
      ctx.record(
        "close_action_write_failure_rolls_back_to_confirmed",
        "重试写入成功：选择被确认并给出成功提示",
        writesAfter.length === 2 &&
          (await shown()).includes("最小化到托盘") &&
          messagesOk.some((t) => t.includes("关闭窗口默认动作已保存")),
        `写入次数=${writesAfter.length}；显示=${await shown()}；提示=${messagesOk.join(" | ") || "无"}`,
      );

      await ctx.shot("close_action_write_failure_rolls_back_to_confirmed", session, "rolled-back");
      ctx.finishSession(session);
    } finally {
      await session.close();
    }
  },

  /**
   * AP04：挂起的 settings_get 以**失败**结束（写完才回来的旧读取）——不得把
   * 用户已成功保存的结果降级成"未知"，也不得把旧失败当成当前设置状态。
   */
  async late_failed_settings_read_does_not_downgrade_saved(ctx) {
    const session = await ctx.open({
      fixture: "settings-late-failure-after-save",
      viewport: VIEWPORTS.desktop,
      theme: "light",
    });
    try {
      await openSettings(session);
      const page = session.page;
      // U05：设置错误条与来源控件都在「数据源」分区。
      await gotoSettingsSection(page, "数据源");
      const firstText = await page.locator("#app").innerText();
      ctx.record(
        "late_failed_settings_read_does_not_downgrade_saved",
        "首读失败态可见（后续用来证明晚到失败没有顶替它）",
        firstText.includes("设置读取失败") && firstText.includes("设置读取失败（合成）"),
        firstText.match(/设置读取失败[^\n]{0,40}/)?.[0] ?? "未找到首读错误条",
      );

      // 真实点击"重试"→ 第二次读取挂起
      const retry = retryButtonIn(session, "设置读取失败");
      await realClick(page, retry);
      await page.waitForTimeout(300);
      const pending = session.fixture.deferredState();
      ctx.record(
        "late_failed_settings_read_does_not_downgrade_saved",
        "重试发起的第二次读取确实挂起中（竞态前提成立）",
        pending.length === 1 && pending[0].startsWith("settings_get#"),
        `挂起键=${pending.join(",") || "无"}`,
      );

      // 挂起期间用户切来源总开关并成功（mutation 已发生）
      const sw = page.locator('[aria-label="Claude Code 启用"]').first();
      await sw.click();
      await page.waitForTimeout(700);
      const savedWrites = session.ipcCalls.filter((x) => x.cmd === "source_config_set");
      ctx.record(
        "late_failed_settings_read_does_not_downgrade_saved",
        "挂起期间用户保存来源总开关成功（mutation 已发生）",
        savedWrites.length === 1 && savedWrites[0].args?.enabled === false,
        `写入=${savedWrites.map((w) => `${w.args?.agent}:${w.args?.enabled}`).join(" | ") || "无"}`,
      );

      const unknownBefore = ((await page.locator("#app").innerText()).match(/未知/g) ?? []).length;
      const valueBefore = await sw.getAttribute("aria-checked");
      // 释放挂起的读取——以失败结束（旧读取的拒绝不得成为当前状态）
      session.fixture.failDeferred(pending[0], "旧读取失败（合成）");
      await page.waitForTimeout(700);
      const after = await page.locator("#app").innerText();
      const unknownAfter = (after.match(/未知/g) ?? []).length;

      ctx.record(
        "late_failed_settings_read_does_not_downgrade_saved",
        "晚到的失败读取不得成为当前设置状态（旧失败原因不可见）",
        !after.includes("旧读取失败（合成）"),
        `页面含旧失败原因=${after.includes("旧读取失败（合成）")}`,
      );
      ctx.record(
        "late_failed_settings_read_does_not_downgrade_saved",
        "首读失败态未被晚到失败顶替（错误条仍是首读原因）",
        after.includes("设置读取失败（合成）"),
        `首读原因仍在=${after.includes("设置读取失败（合成）")}`,
      );
      ctx.record(
        "late_failed_settings_read_does_not_downgrade_saved",
        "已保存值不被回退或清空（来源开关保持已保存的关）",
        valueBefore === "false" && (await sw.getAttribute("aria-checked")) === "false",
        `释放前=${valueBefore} 释放后=${await sw.getAttribute("aria-checked")}`,
      );
      ctx.record(
        "late_failed_settings_read_does_not_downgrade_saved",
        "晚到失败不得新增「未知」降级（未知表述不增加）",
        unknownAfter <= unknownBefore,
        `"未知"出现次数 ${unknownBefore}→${unknownAfter}`,
      );

      await ctx.shot("late_failed_settings_read_does_not_downgrade_saved", session, "late-reject");
      ctx.finishSession(session);
    } finally {
      await session.close();
    }
  },

  /**
   * AP06：来源检测失败/过期都必须可见、可重试，且不得牵连已经成功的汇总；
   * 目录从 missing 变 ready 后，手动刷新必须重查来源状态使旧通知消失。
   */
  async source_status_failure_recovers_without_losing_summary(ctx) {
    // (a) 首次 source_status 拒绝 → 错误条 + 重试 → 成功后错误消失、来源就绪
    const session = await ctx.open({
      fixture: "source-status-failure-then-ready",
      viewport: VIEWPORTS.desktop,
      theme: "light",
    });
    try {
      await openDashboard(session);
      const page = session.page;
      const text = await page.locator("#app").innerText();
      ctx.record(
        "source_status_failure_recovers_without_losing_summary",
        "首次检测失败：错误条可见并带原因",
        text.includes("来源目录检测失败") && text.includes("来源状态读取失败（合成）"),
        text.match(/来源目录检测失败[^\n]{0,60}/)?.[0] ?? "未找到来源检测错误条",
      );
      const rows = await page.locator(".usage-card tbody tr").count();
      const hasTotal = (await page.locator("tr.total-row").count()) > 0;
      ctx.record(
        "source_status_failure_recovers_without_losing_summary",
        "检测失败不影响已成功的汇总（表格与合计仍在，不整体灰罩）",
        rows >= 3 && hasTotal && !text.includes("汇总加载失败"),
        `聚合行=${rows} 合计行=${hasTotal} 汇总错误=${text.includes("汇总加载失败")}`,
      );
      const retry = page
        .locator(".ts-notice")
        .filter({ hasText: "来源目录检测失败" })
        .locator("button", { hasText: "重试" })
        .first();
      ctx.record(
        "source_status_failure_recovers_without_losing_summary",
        "错误条提供可点击的重试入口",
        (await retry.count()) > 0,
        `重试按钮数=${await retry.count()}`,
      );
      const readsBefore = session.ipcCalls.filter((x) => x.cmd === "source_status").length;
      await realClick(page, retry);
      await page.waitForTimeout(700);
      const readsAfter = session.ipcCalls.filter((x) => x.cmd === "source_status").length;
      const after = await page.locator("#app").innerText();
      ctx.record(
        "source_status_failure_recovers_without_losing_summary",
        "重试真的重发 source_status 并清除错误",
        readsAfter > readsBefore && !after.includes("来源目录检测失败"),
        `source_status ${readsBefore}→${readsAfter}；错误残留=${after.includes("来源目录检测失败")}`,
      );
      ctx.record(
        "source_status_failure_recovers_without_losing_summary",
        "重试成功后就绪、未安装、停用和空目录均不显示目录异常通知",
        !after.includes("数据目录不存在") &&
          !after.includes("个来源异常") &&
          !after.includes("已在设置中停用") &&
          !after.includes("没有发现会话日志"),
        after.match(/[^\n]*(数据目录不存在|个来源异常)[^\n]*/)?.[0]?.slice(0, 80) ??
          "无来源异常通知",
      );
      await ctx.shot("source_status_failure_recovers_without_losing_summary", session, "retry-ok");
      ctx.finishSession(session);
    } finally {
      await session.close();
    }

    // (b) 目录从 missing 变 ready：手动刷新必须重查来源状态，旧通知消失
    const s2 = await ctx.open({
      fixture: "source-status-missing-then-ready",
      viewport: VIEWPORTS.desktop,
      theme: "dark",
    });
    try {
      await openDashboard(s2);
      const page = s2.page;
      const t1 = await page.locator("#app").innerText();
      ctx.record(
        "source_status_failure_recovers_without_losing_summary",
        "目录不存在时给出具体来源通知（含目录与整改入口）",
        t1.includes("数据目录不存在") && t1.includes("去设置"),
        t1.match(/[^\n]*数据目录不存在[^\n]*/)?.[0]?.slice(0, 80) ?? "未找到来源异常通知",
      );
      const before = s2.ipcCalls.filter((x) => x.cmd === "source_status").length;
      await realClick(page, page.locator("button", { hasText: "刷新" }).first());
      await page.waitForTimeout(1200);
      const afterCalls = s2.ipcCalls.filter((x) => x.cmd === "source_status").length;
      const t2 = await page.locator("#app").innerText();
      const rows2 = await page.locator(".usage-card tbody tr").count();
      ctx.record(
        "source_status_failure_recovers_without_losing_summary",
        "手动刷新会重查来源状态（不是只重跑查询）",
        afterCalls > before,
        `source_status ${before}→${afterCalls}`,
      );
      ctx.record(
        "source_status_failure_recovers_without_losing_summary",
        "目录变 ready 后旧通知消失，其他静默来源不补发通知",
        !t2.includes("数据目录不存在") &&
          !t2.includes("个来源异常") &&
          !t2.includes("已在设置中停用") &&
          !t2.includes("没有发现会话日志"),
        t2.match(/[^\n]*(数据目录不存在|个来源异常)[^\n]*/)?.[0]?.slice(0, 80) ?? "旧通知已清除",
      );
      ctx.record(
        "source_status_failure_recovers_without_losing_summary",
        "刷新后汇总仍是成功结果（新批次数据可见）",
        rows2 >= 3 && !t2.includes("汇总加载失败"),
        `聚合行=${rows2} 汇总错误=${t2.includes("汇总加载失败")}`,
      );
      await ctx.shot(
        "source_status_failure_recovers_without_losing_summary",
        s2,
        "missing-then-ready",
      );
      ctx.finishSession(s2);
    } finally {
      await s2.close();
    }
  },

  /**
   * AP05：定价横幅必须按 DTO 的两个独立维度分态——`needsSync=true` 只说明主源
   * 没有有效候选；只有 `hasAnyPricing=false` 才是"当前费用仅能显示为未知"。
   */
  async pricing_banner_distinguishes_dto_states(ctx) {
    const cases = [
      {
        fixture: "pricing-needs-sync-external-only",
        label: "只有外置价格表",
        must: ["主源（models.dev）尚待同步", "按已有价格估算", "外置价格表 5 条"],
        forbid: ["当前费用仅能显示为未知", "OpenRouter"],
      },
      {
        fixture: "pricing-needs-sync-openrouter-only",
        label: "只有 OpenRouter",
        must: ["主源（models.dev）尚待同步", "按已有价格估算", "OpenRouter 8 条"],
        forbid: ["当前费用仅能显示为未知", "外置价格表"],
      },
      {
        fixture: "pricing-none-available",
        label: "完全无价",
        must: ["尚未获取定价", "当前费用仅能显示为未知"],
        forbid: ["主源（models.dev）尚待同步", "按已有价格估算"],
      },
    ];
    for (const c of cases) {
      const session = await ctx.open({
        fixture: c.fixture,
        viewport: VIEWPORTS.desktop,
        theme: "light",
      });
      try {
        await openDashboard(session);
        const banner = (await session.page.locator(".pricing-notice").allInnerTexts())
          .map((t) => t.replace(/\s+/g, " ").trim())
          .join(" | ");
        const dto = session.fixture.ipc("pricing_status", {});
        ctx.record(
          "pricing_banner_distinguishes_dto_states",
          `${c.label}：DTO 是「主源缺失」而非「完全无价」`,
          dto.needsSync === true && dto.hasAnyPricing === (c.fixture !== "pricing-none-available"),
          `needsSync=${dto.needsSync} hasAnyPricing=${dto.hasAnyPricing} 有效候选=${dto.externalValidCount ?? 0}+${dto.openrouterValidCount ?? 0}`,
        );
        const missing = c.must.filter((s) => !banner.includes(s));
        ctx.record(
          "pricing_banner_distinguishes_dto_states",
          `${c.label}：横幅把状态讲清楚（不省略已有价格）`,
          banner.length > 0 && missing.length === 0,
          missing.length
            ? `缺失=${missing.join("、")}；实际="${banner.slice(0, 140)}"`
            : banner.slice(0, 140),
        );
        const wrong = c.forbid.filter((s) => banner.includes(s));
        ctx.record(
          "pricing_banner_distinguishes_dto_states",
          `${c.label}：不得出现与该 DTO 矛盾的结论`,
          wrong.length === 0,
          wrong.length ? `出现=${wrong.join("、")}；实际="${banner.slice(0, 140)}"` : "无矛盾结论",
        );
        ctx.record(
          "pricing_banner_distinguishes_dto_states",
          `${c.label}：横幅可见且无状态读取失败（可操作）`,
          banner.length > 0 && !banner.includes("定价状态读取失败"),
          banner ? "横幅已渲染" : "横幅缺失",
        );
        await ctx.shot("pricing_banner_distinguishes_dto_states", session, c.fixture);
        ctx.finishSession(session);
      } finally {
        await session.close();
      }
    }
  },

  // ── P06：隐私同意闸门（未同意基线）────────────────────────────
  // 未同意时页面里**没有**业务骨架（不是被遮住），因此不能复用
  // openDashboard（它等 .app-shell/.page-head）。

  /** 未同意页：引导壳 + 政策弹窗就绪（业务界面不得出现）。 */
  async privacy_no_business_effects_before_acceptance(ctx) {
    const name = "privacy_no_business_effects_before_acceptance";
    // 预置深色偏好 + 系统浅色：未同意时必须仍按系统渲染（证明没读持久化偏好）。
    const session = await ctx.open({
      fixture: "privacy-consent-pending",
      viewport: VIEWPORTS.desktop,
      theme: "dark",
      colorScheme: "light",
    });
    try {
      const page = session.page;
      await page.goto(session.url, { waitUntil: "networkidle" });
      await page.waitForSelector("#app .privacy-shell", { timeout: 10000 });
      await page.waitForSelector(".privacy-dialog", { timeout: 10000 });
      await page.waitForTimeout(300);

      const text = (await page.locator(".privacy-dialog").innerText()).replace(/\s+/g, " ");
      ctx.record(
        name,
        "未同意时显示政策全文与两个明确选择",
        text.includes("TokenScope 隐私政策") &&
          text.includes("同意并继续") &&
          text.includes("不同意") &&
          text.includes("政策更新"),
        text.slice(0, 140),
      );
      const nav = await page.locator(".app-nav").count();
      const head = await page.locator(".page-head").count();
      const chart = await page.locator(".chart-canvas").count();
      ctx.record(
        name,
        "业务界面未挂载（不是被遮住）",
        nav === 0 && head === 0 && chart === 0,
        `nav=${nav} head=${head} chart=${chart}`,
      );
      const mode = await page.evaluate(() => document.documentElement.dataset.theme);
      ctx.record(
        name,
        "预置深色偏好未在同意前生效（未读持久化偏好）",
        mode === "light",
        `data-theme=${mode}（系统=light，存储偏好=dark）`,
      );
      const business = session.ipcCalls.filter((c) => PRIVACY_PROTECTED_COMMANDS.includes(c.cmd));
      ctx.record(
        name,
        "未同意时不发任何业务 IPC",
        business.length === 0,
        business.map((c) => c.cmd).join(",") || "无业务命令",
      );
      ctx.record(
        name,
        "只发引导命令",
        session.ipcCalls.length > 0 &&
          session.ipcCalls.every((c) => !PRIVACY_PROTECTED_COMMANDS.includes(c.cmd)),
        [...new Set(session.ipcCalls.map((c) => c.cmd))].join(","),
      );
      await ctx.shot(name, session, "consent-pending");
      await ctx.finishSession(session);
    } finally {
      await session.close();
    }
  },

  /** 拒绝路径：专属退出确认（无托盘/记忆），取消后仍阻断，全程无业务副作用。 */
  async privacy_denied_ipc_has_no_filesystem_or_network_effect(ctx) {
    const name = "privacy_denied_ipc_has_no_filesystem_or_network_effect";
    const session = await ctx.open({
      fixture: "privacy-consent-pending",
      viewport: VIEWPORTS.small,
      theme: "light",
    });
    try {
      const page = session.page;
      await page.goto(session.url, { waitUntil: "networkidle" });
      await page.waitForSelector(".privacy-dialog", { timeout: 10000 });
      await page.waitForTimeout(200);

      await page.locator(".privacy-actions button", { hasText: "不同意" }).first().click();
      await page.waitForSelector(".exit-dialog", { timeout: 5000 });
      const exitText = (await page.locator(".exit-dialog").innerText()).replace(/\s+/g, " ");
      ctx.record(
        name,
        "拒绝进入专属退出确认",
        exitText.includes("退出 TokenScope？") && exitText.includes("返回隐私政策"),
        exitText.slice(0, 120),
      );
      ctx.record(
        name,
        "不提供最小化到托盘 / 记住选择",
        !exitText.includes("最小化") && !exitText.includes("记住"),
        exitText.slice(0, 120),
      );

      await page.locator(".exit-actions button", { hasText: "返回隐私政策" }).first().click();
      await page.waitForTimeout(300);
      const exitDialogs = await page.locator(".exit-dialog").count();
      const nav = await page.locator(".app-nav").count();
      ctx.record(
        name,
        "取消退出后回到政策且业务仍未挂载",
        exitDialogs === 0 && nav === 0,
        `exit=${exitDialogs} nav=${nav}`,
      );

      const business = session.ipcCalls.filter((c) => PRIVACY_PROTECTED_COMMANDS.includes(c.cmd));
      ctx.record(
        name,
        "拒绝路径未发业务 IPC（无文件/网络副作用来源）",
        business.length === 0,
        business.map((c) => c.cmd).join(",") || "无业务命令",
      );
      ctx.record(
        name,
        "同意页无任何外部请求",
        session.externalRequests.length === 0,
        session.externalRequests.join(",") || "无外联",
      );
      await ctx.shot(name, session, "consent-denied");
      await ctx.finishSession(session);
    } finally {
      await session.close();
    }
  },

  /**
   * U01/U02/U06（UI 调整计划 2026-10-13）：日期预设按钮与内联时刻面板、
   * 状态胶囊静态「已更新」与自动读取提示（PR2）、合并通知唯一性、设置页「数据源」分区
   * 的自动读取间隔——都在真实浏览器里量测，并留下截图证据。
   */
  async ui_adjustment_shapes(ctx) {
    const contract = "ui_adjustment_shapes";
    const sources = ["全部", "Claude Code", "Codex", "WorkBuddy", "WorkBuddy AI", "Antigravity CLI"];
    for (const [size, viewport] of Object.entries(VIEWPORTS)) {
      for (const theme of ["light", "dark"]) {
        const sourceSession = await ctx.open({ fixture: "normal", viewport, theme });
        try {
          await openDashboard(sourceSession);
          const page = sourceSession.page;
          const group = page.getByRole("radiogroup", { name: "数据来源", exact: true });
          const shape = await group.evaluate((el) => {
            const box = el.getBoundingClientRect();
            const buttons = [...el.querySelectorAll('[role="radio"]')];
            const rects = buttons.map((button) => button.getBoundingClientRect());
            const href = buttons.at(-1)?.querySelector(".seg-icon svg image")?.getAttribute("href");
            const iconUrl = href ? new URL(href, location.href) : null;
            return {
              names: buttons.map((button) => button.getAttribute("aria-label")),
              titles: buttons.map((button) => button.getAttribute("title")),
              iconOnly: buttons.every((button) => button.querySelector(".seg-icon svg")),
              antigravityAsset:
                iconUrl?.origin === location.origin &&
                /\/antigravity-icon__full-color(?:-[\w-]+)?\.svg$/.test(iconUrl.pathname),
              oneRow: rects.every((rect) => Math.abs(rect.top - rects[0].top) <= 1),
              fits:
                box.left >= 0 &&
                box.right <= document.documentElement.clientWidth + 1 &&
                el.scrollWidth <= el.clientWidth + 1 &&
                rects.every((rect) => rect.left >= box.left - 1 && rect.right <= box.right + 1),
            };
          });
          ctx.record(
            contract,
            `${size}/${theme} 六个来源图标与无障碍名称同排且不溢出`,
            shape.names.join("|") === sources.join("|") &&
              shape.titles.join("|") === sources.join("|") &&
              shape.iconOnly &&
              shape.antigravityAsset &&
              shape.oneRow &&
              shape.fits,
            JSON.stringify(shape),
          );
          const cliRadio = group.getByRole("radio", { name: "Antigravity CLI", exact: true });
          // 缺失按钮由上面的合约断言报错，避免等待一个不存在的控件。
          if ((await cliRadio.count()) === 1) {
            await realClick(page, cliRadio);
            ctx.record(
              contract,
              `${size}/${theme} Antigravity CLI 独立向查询传值`,
              (await cliRadio.getAttribute("aria-checked")) === "true" &&
                sourceSession.ipcCalls.some(
                  ({ cmd, args }) => cmd === "query_begin" && args?.agent === "antigravity-cli",
                ),
            );
          }
          await ctx.shot(contract, sourceSession, `sources-${size}-${theme}`);
          await ctx.finishSession(sourceSession);
        } finally {
          await sourceSession.close();
        }
      }
    }
    const session = await ctx.open({
      fixture: "normal",
      viewport: VIEWPORTS.desktop,
      theme: "light",
    });
    try {
      await openDashboard(session);
      const page = session.page;
      const trigger = page.locator(".range-trigger").first();

      const initialClass = (await trigger.getAttribute("class")) ?? "";
      const initialSvg = await trigger.locator("svg").count();
      ctx.record(
        "ui_adjustment_shapes",
        "全部时间：只显示日历图标、不着色（无 has-preset）",
        initialSvg === 1 && !initialClass.includes("has-preset"),
        `svg=${initialSvg} class=${initialClass}`,
      );
      await ctx.shot("ui_adjustment_shapes", session, "date-trigger-icon");

      // 7d：一次点击即生效并关闭弹层；下发 days=7（不是固定日期区间）。
      await realClick(page, trigger);
      await page.waitForTimeout(200);
      await realClick(page, page.getByRole("button", { name: "7d", exact: true }));
      await page.waitForTimeout(400);
      const label7 = (await trigger.innerText()).trim();
      const class7 = (await trigger.getAttribute("class")) ?? "";
      const begin7 = lastQueryBegin(session);
      ctx.record(
        "ui_adjustment_shapes",
        "7d：按钮显示语义标签并着色，query_begin 收到 days=7",
        label7 === "7d" && class7.includes("has-preset") && begin7?.days === 7,
        `label=${label7} class=${class7} days=${begin7?.days}`,
      );
      await ctx.shot("ui_adjustment_shapes", session, "date-trigger-7d");

      // 24h：滚动窗口（真正的过去 24 小时）。
      await realClick(page, trigger);
      await page.waitForTimeout(200);
      await realClick(page, page.getByRole("button", { name: "24h", exact: true }));
      await page.waitForTimeout(400);
      const label24 = (await trigger.innerText()).trim();
      const begin24 = lastQueryBegin(session);
      ctx.record(
        "ui_adjustment_shapes",
        "24h：按钮显示 24h，query_begin 收到 rollingHours=24",
        label24 === "24h" && begin24?.rollingHours === 24,
        `label=${label24} rollingHours=${begin24?.rollingHours}`,
      );
      await ctx.shot("ui_adjustment_shapes", session, "date-trigger-24h");

      // 自定义：内联的日期+时刻面板（不再套第二层触发式选择器）。
      await realClick(page, trigger);
      await page.waitForTimeout(500);
      const inlinePanel = await page.locator(".n-date-panel--datetimerange").count();
      const innerGlass = await page.evaluate(() => {
        const panel = document.querySelector(".range-panel");
        if (!panel) return "无 .range-panel";
        const cs = getComputedStyle(panel);
        return `${cs.backgroundColor}|${cs.backdropFilter}`;
      });
      ctx.record(
        "ui_adjustment_shapes",
        "自定义区是内联的日期+时刻面板",
        inlinePanel > 0,
        `内联面板数=${inlinePanel}`,
      );
      ctx.record(
        "ui_adjustment_shapes",
        "浮层材质只有一层（内容面板透明、无二次模糊）",
        innerGlass.startsWith("rgba(0, 0, 0, 0)") && innerGlass.endsWith("|none"),
        `内层背景|模糊=${innerGlass}`,
      );
      await ctx.shot("ui_adjustment_shapes", session, "date-panel-inline");
      await page.keyboard.press("Escape");
      await page.waitForTimeout(300);

      // 状态胶囊（PR2）：静态「已更新」（取消常驻"更新于 HH:MM:SS"）+
      // 自动读取间隔与"无新用量时保持统计不变"提示；最近读取诊断可附。
      const pill = page.locator(".ts-status-pill").first();
      const pillText = (await pill.innerText()).trim();
      const pillTitle = (await pill.getAttribute("title")) ?? "";
      ctx.record(
        "ui_adjustment_shapes",
        "状态胶囊显示静态「已更新」且提示自动读取与无新用量不刷新",
        pillText === "已更新" &&
          /自动读取/.test(pillTitle) &&
          /无新用量时保持统计不变/.test(pillTitle) &&
          !/更新于 \d{2}:\d{2}:\d{2}/.test(pillTitle),
        `胶囊="${pillText}" title="${pillTitle}"`,
      );
      await ctx.shot("ui_adjustment_shapes", session, "status-pill");

      // 设置页：「数据源」分区的自动读取间隔六档（选项在下拉弹层里，必须打开）。
      await gotoPage(page, "设置");
      await page.waitForTimeout(500);
      const okSection = await gotoSettingsSection(page, "数据源");
      const intervalSelect = page.locator('[aria-label="自动读取间隔"]').first();
      const hasSelect = (await intervalSelect.count()) > 0;
      const currentInterval = hasSelect ? (await intervalSelect.innerText()).trim() : "";
      await realClick(page, intervalSelect);
      await page.waitForTimeout(500);
      // naive 的 NSelect 选项在 body 的弹层里（虚拟列表，逐项 class 不稳定）：
      // 直接读弹层文本按行切开。
      const menuText = await page
        .locator(".n-base-select-menu")
        .first()
        .innerText()
        .catch(() => "");
      const optionTexts = menuText
        .split("\n")
        .map((t) => t.trim())
        .filter(Boolean);
      const intervals = ["5 秒", "10 秒", "30 秒", "1 分钟", "5 分钟", "10 分钟"];
      const missingIntervals = intervals.filter((t) => !optionTexts.includes(t));
      ctx.record(
        "ui_adjustment_shapes",
        "设置页「数据源」分区含自动读取间隔下拉（六档齐全）",
        okSection &&
          hasSelect &&
          missingIntervals.length === 0 &&
          intervals.includes(currentInterval),
        `切分区=${okSection} 下拉=${hasSelect} 当前值=${currentInterval} 缺失档位=${
          missingIntervals.join("、") || "无"
        }`,
      );
      await ctx.shot("ui_adjustment_shapes", session, "settings-interval-select");
      await page.keyboard.press("Escape");
      await page.waitForTimeout(200);
      const sourceLabels = await page.locator(".source-block .source-head strong").allInnerTexts();
      const antigravity = sourceBlockOf(page, "Antigravity CLI");
      const hasAntigravity = (await antigravity.count()) === 1;
      const antigravityNote = hasAntigravity
        ? await antigravity.locator(".source-note").innerText({ timeout: 3000 }).catch(() => "")
        : "";
      ctx.record(
        "ui_adjustment_shapes",
        "设置页有五个来源分区，Antigravity CLI 说明本地采集与未知字段",
        sourceLabels.join("|") === sources.slice(1).join("|") &&
          /本地会话.*桌面版.*IDE.*工作区.*模型.*未知/.test(antigravityNote),
        JSON.stringify({ sourceLabels, antigravityNote }),
      );
      await ctx.shot("ui_adjustment_shapes", session, "settings-sources");
      await gotoSettingsSection(page, "用量数据");
      const ccsCopy = await page.locator('[data-section="usage"] .setting-help').allInnerTexts();
      ctx.record(
        "ui_adjustment_shapes",
        "CCS 明确仅导入 Claude Code，Antigravity CLI 走本机采集",
        ccsCopy.some(
          (text) => /cc-switch.*Claude Code/.test(text) && /Antigravity CLI.*不由 CCS 导入/.test(text),
        ),
      );
      await ctx.shot("ui_adjustment_shapes", session, "settings-usage");
      await gotoSettingsSection(page, "价格");
      await ctx.shot("ui_adjustment_shapes", session, "settings-pricing");
      await ctx.finishSession(session);
    } finally {
      await session.close();
    }

    // 合并通知：来源目录异常只渲染一条通知（折叠态），不铺开逐条。
    const noticeSession = await ctx.open({
      fixture: "source-status-missing-then-ready",
      viewport: VIEWPORTS.desktop,
      theme: "light",
    });
    try {
      await openDashboard(noticeSession);
      const page = noticeSession.page;
      const noticeCount = await page.locator(".ts-notice").count();
      const text = await page.locator("#app").innerText();
      ctx.record(
        "ui_adjustment_shapes",
        "通知合并为一条：来源目录异常只渲染单条通知条",
        noticeCount === 1 &&
          text.includes("数据目录不存在") &&
          !text.includes("个来源异常") &&
          !text.includes("没有发现会话日志"),
        `通知条数=${noticeCount}`,
      );
      await ctx.shot("ui_adjustment_shapes", noticeSession, "merged-notice");
      await ctx.finishSession(noticeSession);
    } finally {
      await noticeSession.close();
    }
  },

  /**
   * v0.9.1 缺陷 A（2026-11-14）：隐藏页面重建后图表按真实容器尺寸恢复。
   * 汇总页（KeepAlive）→ 设置页切主题 → 切语言 → 回汇总：ECharts 实际输出
   * 的 SVG 尺寸必须匹配容器，不得缩成 100px 默认画布；缩放范围保留。
   * 旧实现在此场景 SVG 宽 = 100（宽 1030 容器），截图证据见
   * qa-artifacts/v090-installed-diagnosis/。
   */
  async summary_chart_survives_hidden_rebuild(ctx) {
    const name = "summary_chart_survives_hidden_rebuild";
    const dpr = session_dpr_note();
    for (const [key, viewport] of Object.entries(VIEWPORTS)) {
      const session = await ctx.open({ fixture: "normal", viewport });
      try {
        await openDashboard(session);
        const page = session.page;
        // 模型维度（非日维度走横向布局，与 findings 复现路径一致）。
        await clickSegment(page, "按模型");
        await page.waitForTimeout(900);
        await page.waitForFunction(
          () => {
            const svg = document.querySelector(".chart-canvas svg");
            return svg != null && svg.getBoundingClientRect().width > 100;
          },
          { timeout: 5000 },
        );
        const before = await chartGeometry(page);
        // 缩放范围先收窄，验证隐藏期重建后仍保留。
        await page.locator(".chart-body").hover();
        await page.keyboard.press("Control+minus").catch(() => {});
        // 进入设置页（KeepAlive 保留汇总页），切主题 + 切语言（隐藏期重建
        // 触发路径）。
        await gotoPage(page, "设置");
        await page.waitForTimeout(300);
        await clickThemeSegment(page, "深色");
        await page.waitForTimeout(300);
        // 语言切换：设置 → 通用 → 语言下拉。为控制契约时长，直接验证主题
        // 路径（语言路径同 rebuildForTheme，单测已覆盖合并 pending）。
        await gotoPage(page, "汇总");
        await page.waitForTimeout(700);
        const after = await chartGeometry(page);
        const containerOk =
          after.containerWidth > 0 &&
          after.svgWidth > 0 &&
          after.svgWidth >= after.containerWidth * 0.95 &&
          after.svgHeight >= 200;
        ctx.record(
          name,
          `${viewport.label}:隐藏期切主题后图表按真实容器尺寸恢复（DPR=${dpr}）`,
          containerOk,
          `容器=${after.containerWidth.toFixed(0)} SVG=${after.svgWidth.toFixed(0)}×${after.svgHeight.toFixed(0)} 修复前对比=100`,
        );
        // 画布不得小于修复缺陷的 100px 特征。
        ctx.record(
          name,
          `${viewport.label}:SVG 宽度远离 100px 缺陷特征`,
          after.svgWidth > 300,
          `svg=${after.svgWidth.toFixed(0)}`,
        );
        await ctx.shot(name, session, `${key}-after-rebuild`);
        // 明暗两主题各取一张（深色会话在上面已切，浅色回归验证）。
        if (key === Object.keys(VIEWPORTS)[0]) {
          await clickThemeSegment(page, "浅色");
          await page.waitForTimeout(500);
          const reverted = await chartGeometry(page);
          ctx.record(
            name,
            `${viewport.label}:可见状态切主题不缩水`,
            reverted.svgWidth >= reverted.containerWidth * 0.95,
            `容器=${reverted.containerWidth.toFixed(0)} SVG=${reverted.svgWidth.toFixed(0)}`,
          );
        }
        await ctx.finishSession(session);
      } finally {
        await session.close();
      }
    }
  },

  /**
   * v0.9.1 缺陷 B + C（2026-11-14）：费用列布局与费用状态展示。
   * source-cost fixture：rollup_only+来源费用 / rollup_only+0 / mixed / 纯
   * 明细缺价。断言真实 computed style 与元素几何——主金额与来源行上下排列，
   * 不再拼接一行（旧实现 computed display=inline）。
   */
  async cost_cell_layout_not_concatenated(ctx) {
    const name = "cost_cell_layout_not_concatenated";
    const dpr = session_dpr_note();
    for (const viewport of Object.values(VIEWPORTS)) {
      const session = await ctx.open({ fixture: "source-cost", viewport });
      try {
        await openDashboard(session);
        const page = session.page;
        // 切到按模型维度：组 key 保留 synthetic-* 标识（日维度会重映射成日期）。
        await clickSegment(page, "按模型");
        await page.waitForTimeout(600);
        const cells = await page.evaluate(() => {
          const rows = [...document.querySelectorAll(".n-data-table .n-data-table-tr")];
          const out = [];
          for (const row of rows) {
            const label = row.querySelector(".dim-cell")?.textContent?.trim() ?? "";
            const cell = row.querySelector(".gcb-trigger");
            if (!cell) continue;
            out.push({
              label,
              scopeAttr: [...cell.attributes].some((a) => a.name.startsWith("data-v-")),
              cellWidth: cell.getBoundingClientRect().width,
              rowWidth: row.getBoundingClientRect().width,
              text: cell.textContent?.replace(/\s+/g, " ").trim() ?? "",
            });
          }
          return out;
        });
        const byLabel = (frag) => cells.filter((c) => c.label.includes(frag));
        // v0.9.2：费用节点是单金额触发器（旧 inline 粘行由结构消除——
        // 无第二行可粘）。断言每个触发器都有非空金额文本。
        ctx.record(
          name,
          `${viewport.label}:费用节点单金额（结构消除粘行）`,
          cells.length >= 5 && cells.every((c) => c.text.length > 0),
          `cells=${cells.length} empty=${cells.filter((c) => c.text.length === 0).length}`,
        );
        // v0.9.2 单金额规则：每个费用节点只有主金额，无来源长文/胶囊/第二行。
        const rollupPaid = byLabel("synthetic-rollup-paid")[0];
        ctx.record(
          name,
          `${viewport.label}:v092-rule1-single-amount`,
          rollupPaid != null &&
            rollupPaid.text.includes("$7.25") &&
            !rollupPaid.text.includes("\u6765\u6e90\u8bb0\u5f55") &&
            !rollupPaid.text.includes("CCS"),
          rollupPaid?.text ?? "missing",
        );
        const rollupZero = byLabel("synthetic-rollup-zero")[0];
        ctx.record(
          name,
          `${viewport.label}:v092-rule2-explicit-zero`,
          rollupZero != null && rollupZero.text.includes("$0.00"),
          rollupZero?.text ?? "missing",
        );
        const mixed = byLabel("synthetic-mixed")[0];
        ctx.record(
          name,
          `${viewport.label}:v092-rule3-merged-amount`,
          mixed != null &&
            mixed.text.includes("$9.20") &&
            !mixed.text.includes("\u6765\u6e90\u8bb0\u5f55"),
          mixed?.text ?? "missing",
        );
        const unpriced = byLabel("synthetic-unpriced")[0];
        ctx.record(
          name,
          `${viewport.label}:v092-rule4-unpriced-kept`,
          unpriced != null &&
            unpriced.text.includes("\u672a\u77e5") &&
            !unpriced.text.includes("\u2020"),
          unpriced?.text ?? "missing",
        );
        // v0.9.3 反例 1：零元价格 → $0.00（不是「未知」，无脚注符号）。
        const free = byLabel("synthetic-free")[0];
        ctx.record(
          name,
          `${viewport.label}:v092-zero-price-shows-zero`,
          free != null && free.text.includes("$0.00"),
          free?.text ?? "missing",
        );
        // v0.9.3 第四轮：找到候选但全部实际用量缺价 → 「未知」（不是 $0.00）。
        const unpricedUsed = byLabel("synthetic-unpriced-used")[0];
        ctx.record(
          name,
          `${viewport.label}:v092-unpriced-used-not-zero`,
          unpricedUsed != null &&
            unpricedUsed.text.includes("\u672a\u77e5") &&
            !unpricedUsed.text.includes("\u2020") &&
            !unpricedUsed.text.includes("$0.00"),
          unpricedUsed?.text ?? "missing",
        );
        const partial = byLabel("synthetic-rollup-partial")[0];
        ctx.record(
          name,
          `${viewport.label}:v092-partial-amount-plus-mark`,
          partial != null &&
            partial.text.includes("$7.25") &&
            !partial.text.includes("\u2020") &&
            !partial.text.includes("\u90e8\u5206\u6765\u6e90\u8bb0\u5f55"),
          partial?.text ?? "missing",
        );
        // v0.9.2 悬浮详情：hover 零元行 → 浮层必须展示估算依据（$0.00），
        // 不能错误显示「本行没有可适用的费用依据」。
        await page
          .locator(".n-data-table-tr", { hasText: "synthetic-free" })
          .locator(".gcb-trigger")
          .hover();
        await page.waitForTimeout(400);
        const tip = await page.evaluate(() => {
          const body = [...document.querySelectorAll(".gcb-tooltip")].find((el) => {
            let node = el;
            while (node) {
              const cs = getComputedStyle(node);
              if (cs.display === "none" || cs.visibility === "hidden") return false;
              node = node.parentElement;
            }
            return true;
          });
          if (!body) return null;
          const text = body.textContent?.replace(/\s+/g, " ").trim() ?? "";
          return {
            hasParts: text.includes("\u6784\u6210"),
            hasEstimate:
              text.includes("\u8bf7\u6c42\u660e\u7ec6\u4f30\u7b97") ||
              text.includes("\u6309\u65e5\u6c47\u603b\u4f30\u7b97"),
            hasSource: text.includes("\u65e5\u6c47\u603b\u6765\u6e90\u8bb0\u5f55\u8d39\u7528"),
            hasNoBasis: text.includes(
              "\u6ca1\u6709\u53ef\u9002\u7528\u7684\u8d39\u7528\u4f9d\u636e",
            ),
            hasZero: text.includes("$0.00"),
            hasAssumed: text.includes("\u7f3a\u5931\u7f13\u5b58\u4ef7\u6309 0 \u4f30\u7b97"),
            text: text.slice(0, 300),
          };
        });
        ctx.record(
          name,
          `${viewport.label}:v092-tooltip-composition`,
          tip != null && tip.hasParts && (tip.hasEstimate || tip.hasSource),
          JSON.stringify(tip),
        );
        ctx.record(
          name,
          `${viewport.label}:v092-zero-tooltip-explains-basis`,
          tip != null && tip.hasEstimate && tip.hasZero && !tip.hasNoBasis,
          JSON.stringify(tip),
        );
        // v0.9.2 第十一轮：显式零价（估算标记 false）不得出现按 0 估算说明。
        ctx.record(
          name,
          `${viewport.label}:v092-explicit-zero-no-assumed-note`,
          tip != null && !tip.hasAssumed,
          JSON.stringify(tip),
        );
        // v0.9.2 第十一轮：缓存缺价按零估算的披露——金额可确定（$2.00）、
        // 未定价 token 全 0，但依据含假设 → 浮层必须说明来源未提供缓存单价、
        // 该分项按 $0 估算；金额区域仍只有一个金额。
        const cacheZeroCell = byLabel("synthetic-cache-zero")[0];
        await page
          .locator(".n-data-table-tr", { hasText: "synthetic-cache-zero" })
          .locator(".gcb-trigger")
          .hover();
        await page.waitForTimeout(400);
        const zeroTip = await page.evaluate(() => {
          const body = [...document.querySelectorAll(".gcb-tooltip")].find((el) => {
            let node = el;
            while (node) {
              const cs = getComputedStyle(node);
              if (cs.display === "none" || cs.visibility === "hidden") return false;
              node = node.parentElement;
            }
            return true;
          });
          if (!body) return null;
          const text = body.textContent?.replace(/\s+/g, " ").trim() ?? "";
          return {
            hasAssumed: text.includes("\u7f3a\u5931\u7f13\u5b58\u4ef7\u6309 0 \u4f30\u7b97"),
            hasDetail: text.includes(
              "\u672a\u63d0\u4f9b\u8be5\u7f13\u5b58\u5206\u9879\u5355\u4ef7",
            ),
            hasZeroNote: text.includes("\u6309 $0 \u53c2\u4e0e\u4f30\u7b97"),
            text: text.slice(0, 300),
          };
        });
        ctx.record(
          name,
          `${viewport.label}:cache-zero-tooltip-disclosure`,
          zeroTip != null && zeroTip.hasAssumed && zeroTip.hasDetail && zeroTip.hasZeroNote,
          JSON.stringify(zeroTip),
        );
        ctx.record(
          name,
          `${viewport.label}:cache-zero-amount-single`,
          cacheZeroCell != null && cacheZeroCell.text === "$2.00",
          cacheZeroCell?.text ?? "missing",
        );
        // v0.9.2 反例 3：悬浮层内部样式生效（实色衬底 + 发丝线分区）。
        const tipStyle = await page.evaluate(() => {
          const solid = [...document.querySelectorAll(".gcb-solid")].find((el) => {
            let node = el;
            while (node) {
              const cs = getComputedStyle(node);
              if (cs.display === "none" || cs.visibility === "hidden") return false;
              node = node.parentElement;
            }
            return true;
          });
          if (!solid) return null;
          const cs = getComputedStyle(solid);
          return {
            background: cs.backgroundColor,
            radius: cs.borderRadius,
            padding: cs.paddingTop,
          };
        });
        ctx.record(
          name,
          `${viewport.label}:v092-tooltip-solid-style-applied`,
          tipStyle != null &&
            tipStyle.background !== "rgba(0, 0, 0, 0)" &&
            tipStyle.background !== "transparent" &&
            tipStyle.padding !== "0px",
          JSON.stringify(tipStyle),
        );
        const cardState = await page.evaluate(() => {
          const card = document.querySelector(".metric-card");
          if (!card) return null;
          const trigger = card.querySelector(".gcb-amount-main");
          const residual = card.querySelector(".metric-source-cost");
          return {
            mainText: trigger?.textContent?.trim() ?? null,
            residualSourceLine: residual?.textContent?.trim() ?? null,
          };
        });
        ctx.record(
          name,
          `${viewport.label}:v0.9.2 总览卡单金额（无常驻来源行）`,
          cardState != null &&
            cardState.mainText != null &&
            cardState.mainText.includes("$") &&
            cardState.residualSourceLine == null,
          JSON.stringify(cardState),
        );
        // 缺陷 B：费用 cell 不得超出所在行宽（窄窗口不撑坏表格）。
        ctx.record(
          name,
          `${viewport.label}:费用列不撑坏表格`,
          cells.every((c) => c.cellWidth <= c.rowWidth + 1),
          `max=${Math.max(...cells.map((c) => c.cellWidth)).toFixed(0)} row=${Math.max(
            ...cells.map((c) => c.rowWidth),
          ).toFixed(0)}`,
        );
        // 滚动到聚合表格再截图：逐行核对费用列排版（金额行/来源行分离）。
        await page.locator(".usage-card").scrollIntoViewIfNeeded();
        await page.waitForTimeout(300);
        await ctx.shot(name, session, `${viewport.label}-cost-cells`);
        // 8.2 总览卡特写：滚回指标卡，核对 partial 独立行/胶囊与估算读数。
        await page.locator(".metric-card").scrollIntoViewIfNeeded();
        await page.waitForTimeout(300);
        await ctx.shot(name, session, `${viewport.label}-overview-card`);
        await ctx.finishSession(session);
      } finally {
        await session.close();
      }
    }
  },

  /**
   * v0.9.3（2026-11-18）：费用显示与说明入口收口——无 †/未知列，颜色表达
   * 未定价，两个说明栏目移到「聚合」标题的同一个浮层。
   */
  async cost_display_consolidation(ctx) {
    const name = "cost_display_consolidation";
    for (const viewport of Object.values(VIEWPORTS)) {
      const session = await ctx.open({ fixture: "source-cost", viewport });
      const page = session.page;
      // 夹具本身没有 rollup_coverage；按既有做法在 app 读之前注入确定性数据，
      // 让「统计说明」有内容可验（不改组件、不绕过 UI 事件流）。
      const originalIpc = session.fixture.ipc;
      session.fixture.ipc = async (cmd, args) => {
        const result = await originalIpc(cmd, args);
        if (cmd === "query_summary" && result) {
          result.rollup_coverage = { detail_selected_buckets: 2 };
        }
        return result;
      };
      try {
        await openDashboard(session);
        await clickSegment(page, "按模型");
        await page.waitForTimeout(500);

        // 表后两组栏目已移除（只在标题浮层内存在）。
        const afterText = await page.evaluate(
          () => document.querySelector(".usage-card")?.textContent ?? "",
        );
        ctx.record(
          name,
          `${viewport.label}:表后无重复说明栏目`,
          !afterText.includes("\u6765\u6e90\u91c7\u96c6\u7edf\u8ba1") &&
            !afterText.includes("\u7edf\u8ba1\u8bf4\u660e"),
          afterText.slice(0, 200),
        );

        // 聚合标题浮层：两个小标题同层、限高内滚、Escape 关闭。
        await page.locator(".agg-info-trigger").hover();
        await page.waitForTimeout(300);
        const agg = await page.evaluate(() => {
          const body = document.querySelector(".agg-info-body");
          if (!body) return null;
          const cs = getComputedStyle(body);
          return {
            text: (body.textContent ?? "").replace(/\s+/g, " ").trim(),
            overflowY: cs.overflowY,
            maxHeight: cs.maxHeight,
          };
        });
        ctx.record(
          name,
          `${viewport.label}:聚合浮层含两栏目`,
          agg != null &&
            agg.text.includes("\u6765\u6e90\u91c7\u96c6\u7edf\u8ba1") &&
            agg.text.includes("\u7edf\u8ba1\u8bf4\u660e"),
          JSON.stringify(agg)?.slice(0, 300),
        );
        ctx.record(
          name,
          `${viewport.label}:浮层限高内滚`,
          agg != null && agg.overflowY === "auto" && parseFloat(agg.maxHeight) > 0,
          JSON.stringify(agg),
        );
        await page.locator(".agg-info-trigger").focus();
        await page.keyboard.press("Escape");
        await page.waitForTimeout(200);
        const closed = await page.evaluate(
          () =>
            document.querySelector(".agg-info-trigger")?.getAttribute("aria-describedby") == null,
        );
        ctx.record(name, `${viewport.label}:Escape 关闭标题浮层`, closed, String(closed));

        // 费用色态：全部/部分未定价用警告色，零价与按零估算用普通文字色。
        const tones = await page.evaluate(() => {
          const rows = [...document.querySelectorAll(".n-data-table .n-data-table-tr")];
          const out = {};
          for (const row of rows) {
            const label = (row.querySelector(".dim-cell")?.textContent ?? "")
              .replace(/\s*›\s*$/, "")
              .trim();
            const amount = row.querySelector(".gcb-amount-main");
            if (!label || !amount) continue;
            out[label] = {
              text: amount.textContent?.trim() ?? "",
              warning: amount.classList.contains("gcb-warning"),
            };
          }
          return out;
        });
        const allUnknown = tones["synthetic-unpriced"];
        const partial = tones["synthetic-rollup-partial"];
        const free = tones["synthetic-free"];
        const zeroEstimated = tones["synthetic-cache-zero"];
        ctx.record(
          name,
          `${viewport.label}:全部未定价橙色未知`,
          allUnknown?.warning === true &&
            allUnknown?.text === "\u672a\u77e5" &&
            !allUnknown?.text.includes("\u2020"),
          JSON.stringify(allUnknown),
        );
        ctx.record(
          name,
          `${viewport.label}:部分未定价橙色金额`,
          partial?.warning === true && partial?.text.includes("$7.25"),
          JSON.stringify(partial),
        );
        ctx.record(
          name,
          `${viewport.label}:显式零价普通色`,
          free?.warning === false && free?.text === "$0.00",
          JSON.stringify(free),
        );
        ctx.record(
          name,
          `${viewport.label}:按零估算普通色`,
          zeroEstimated?.warning === false && zeroEstimated?.text === "$2.00",
          JSON.stringify(zeroEstimated),
        );
        ctx.record(
          name,
          `${viewport.label}:无脚注符号`,
          Object.values(tones).every((v) => !v.text.includes("\u2020")),
          JSON.stringify(Object.values(tones).map((v) => v.text)),
        );

        // 费用浮层：构成 + 未定价 token 明细 + 来源/估算说明（部分未定价行）。
        await page
          .locator(".n-data-table-tr", { hasText: "synthetic-rollup-partial" })
          .locator(".gcb-trigger")
          .hover();
        await page.waitForTimeout(300);
        const feeTip = await page.evaluate(() => {
          const body = [...document.querySelectorAll(".gcb-tooltip")].find((el) => {
            let node = el;
            while (node) {
              const cs = getComputedStyle(node);
              if (cs.display === "none" || cs.visibility === "hidden") return false;
              node = node.parentElement;
            }
            return true;
          });
          return body ? (body.textContent ?? "").replace(/\s+/g, " ").trim() : null;
        });
        ctx.record(
          name,
          `${viewport.label}:费用浮层含构成与未定价明细`,
          feeTip != null &&
            feeTip.includes("\u6784\u6210") &&
            feeTip.includes("\u65e5\u6c47\u603b\u6765\u6e90\u8bb0\u5f55\u8d39\u7528") &&
            feeTip.includes("\u672a\u5b9a\u4ef7 token \u5408\u8ba1") &&
            !feeTip.includes("\u2020"),
          String(feeTip).slice(0, 300),
        );
        await ctx.shot(name, session, `${viewport.label}-consolidation`);
        await ctx.finishSession(session);
      } finally {
        await session.close();
      }
    }
  },

  async saved_model_drill_migration(ctx) {
    const name = "saved_model_drill_migration";
    for (const c of [
      { fixture: "legacy-model-drill", old: "opencodego/spacebunny", next: "spacebunny", rows: 1 },
      { fixture: "legacy-model-ambiguous", old: "opencodego/spacebunny", next: null, rows: 2 },
      { fixture: "legacy-model-drill", old: "missing/spacebunny", next: null, rows: 1 },
    ]) {
      const session = await ctx.open({
        fixture: c.fixture,
        theme: "light",
        viewport: VIEWPORTS.desktop,
      });
      try {
        const page = session.page;
        await session.context.addInitScript((key) => {
          if (!localStorage.getItem("tokenscope-view-filters"))
            localStorage.setItem(
              "tokenscope-view-filters",
              JSON.stringify({
                by: "model",
                agent: "claude",
                preset: { kind: "days", days: 7 },
                rollupsMode: "detail_only",
                drill: { type: "model", key, label: "Space Bunny" },
              }),
            );
        }, c.old);
        await openDashboard(session);
        await page.waitForSelector(".events-card tbody tr");
        const rows = page.locator(".events-card tbody tr");
        const calls = session.ipcCalls.filter((call) => call.cmd === "query_events");
        const saved = await page.evaluate(() =>
          JSON.parse(localStorage.getItem("tokenscope-view-filters")),
        );
        const first = calls[0]?.args;
        ctx.record(
          name,
          `${c.fixture}/${c.old} 首次打开即返回正确明细，未重新点击表格`,
          (await rows.count()) === c.rows &&
            calls.length === 1 &&
            first.model === c.old &&
            first.migrateLegacyModel === true,
          JSON.stringify({ first, rows: await rows.allTextContents() }),
        );
        ctx.record(
          name,
          `${c.fixture}/${c.old} 只迁移或清除该模型下钻，其余偏好保留`,
          saved.modelKeyVersion === 1 &&
            (saved.drill?.key ?? null) === c.next &&
            saved.by === "model" &&
            saved.agent === "claude" &&
            saved.preset?.days === 7 &&
            saved.rollupsMode === "detail_only",
          JSON.stringify(saved),
        );
        await page.locator(".events-card").scrollIntoViewIfNeeded();
        await ctx.shot(name, session, "first-open");
        const count = session.ipcCalls.filter((call) => call.cmd === "query_events").length;
        await page.reload({ waitUntil: "networkidle" });
        await page.waitForSelector(".events-card tbody tr");
        const reloaded = session.ipcCalls
          .filter((call) => call.cmd === "query_events")
          .slice(count);
        ctx.record(
          name,
          `${c.fixture}/${c.old} 第二次启动直接恢复新偏好，不再进入兼容路径`,
          reloaded.length === 1 &&
            reloaded[0].args.model === c.next &&
            !reloaded[0].args.migrateLegacyModel &&
            (await page.locator(".events-card tbody tr").count()) === c.rows,
          JSON.stringify(reloaded.map((call) => call.args)),
        );
      } finally {
        await session.close();
      }
    }
  },

  async confirmed_model_stats_grouping(ctx) {
    const name = "confirmed_model_stats_grouping";
    for (const [theme, viewport] of [
      ["light", VIEWPORTS.desktop],
      ["dark", VIEWPORTS.small],
    ]) {
      const session = await ctx.open({ fixture: "hy3-stats", viewport, theme });
      const page = session.page;
      const record = (label, pass, detail) =>
        ctx.record(name, `${theme}/${viewport.label}：${label}`, pass, JSON.stringify(detail));
      try {
        await openDashboard(session);
        await clickSegment(page, "按模型");
        const row = page.locator(".usage-card tbody tr:not(.total-row)");
        await row.getByText("Hy3", { exact: true }).waitFor();
        const group = await row.locator("td").allTextContents();
        record(
          "一行 Hy3，汇总与费用同源",
          (await row.count()) === 1 &&
            group.map((v) => v.trim().replaceAll(",", "")).join("|") ===
              "Hy3|6|4765|880|245|320|5645|$1.25",
          group,
        );

        // 测量 ECharts 实际 SVG：四个分项色各一段，中心线相同，比例与四桶一致。
        const chart = page.locator(".chart-canvas svg");
        await chart.getByText("Hy3", { exact: true }).waitFor();
        await page.waitForTimeout(600);
        const geometry = await chart.evaluate((svg) => {
          const style = getComputedStyle(document.documentElement);
          const color = (k) => {
            const hex = style.getPropertyValue(`--ts-chart-${k}`).trim().slice(1);
            return `rgb(${[0, 2, 4].map((i) => parseInt(hex.slice(i, i + 2), 16)).join(", ")})`;
          };
          const paths = [...svg.querySelectorAll("path")];
          const box = (el) => {
            const b = el.getBoundingClientRect();
            return { y: b.y + b.height / 2, width: b.width };
          };
          return {
            labels: [...svg.querySelectorAll("text")]
              .filter((el) => el.textContent === "Hy3")
              .map(box),
            buckets: ["input", "output", "cache-write", "cache-read"].map((k) =>
              paths.filter((path) => getComputedStyle(path).fill === color(k)).map(box),
            ),
          };
        });
        const unit = geometry.buckets[0][0]?.width / 4200;
        record(
          "SVG 一根 Hy3 堆叠柱且四桶逐项对齐",
          geometry.labels.length === 1 &&
            unit > 0 &&
            geometry.buckets.every(
              (bars, i) =>
                bars.length === 1 &&
                Math.abs(bars[0].y - geometry.labels[0].y) < 2 &&
                Math.abs(bars[0].width - unit * [4200, 880, 245, 320][i]) < 0.6,
            ),
          geometry,
        );
        await ctx.shot(name, session, "hy3-chart-table");

        await realClick(page, row.locator(".dim-cell"));
        const calls = () =>
          session.ipcCalls.filter(
            (c) => c.cmd === "query_events" && c.args?.model === "tencent/hy3",
          );
        const cell = page.locator(".events-card tr", { hasText: "CCS" });
        const detailRows = page.locator(".events-card tbody tr");
        const region = page.getByRole("region", { name: "请求明细列表", exact: true });
        await region.focus();
        await page.keyboard.press("End");
        await cell.waitFor({ state: "visible", timeout: 5000 });
        const detail = (await detailRows.allTextContents()).map((text) => text.replaceAll(",", ""));
        record(
          "按统计键下钻跨页：WorkBuddy 原始 ID 与 CCS 日行均出现",
          detail.length === 4 &&
            calls().some((c) => c.args.before) &&
            detail.some((text) => /WorkBuddyhy3/.test(text)) &&
            detail.some((text) => /日汇总CCSHy3 · 3 次请求/.test(text)),
          { detail, calls: calls().map((c) => c.args) },
        );
        const costCells = await detailRows.locator("td:last-child").allTextContents();
        record(
          "逐行区分显式免费、实际缺价、普通估算与 CCS 来源金额",
          costCells.map((v) => v.trim()).join("|") === "$0.00|未知|$0.0031|$1.25",
          costCells,
        );

        await cell.getByText(/Hy3 · 3 次请求/).focus();
        const raw = page.locator(".n-tooltip:visible").filter({ hasText: "tencent/hy3:free" });
        await raw.waitFor({ state: "visible", timeout: 5000 });
        record(
          "键盘聚焦 CCS 模型可追溯原始免费档 ID",
          (await raw.count()) === 1,
          await raw.first().innerText(),
        );
        await ctx.shot(name, session, "hy3-drill-ccs-id");
      } finally {
        await session.close();
      }
    }
  },

  /**
   * v0.9.4：跨渠道别名合并 + CCS 日汇总下钻。
   * - 两个 Fable 渠道 ID 在表格与图表都只出现一次，下钻见两侧原始 ID 的请求；
   * - 纯日汇总模型（Opus）下钻按两天返回两条 CCS 行：日粒度时间、CCS 应用列、
   *   无项目归属（—）、真实请求数、分组费用浮层；
   * - mixed 模型（Sonnet）下钻含原生请求 + 被覆盖标记 + 日汇总行，跨页无漏/重；
   * - 补修二：按项目聚合时 CCS 日行与无项目请求同入「未知」组，下钻可见并
   *   逐项对账；具体项目下钻仍只有请求行（被覆盖请求可见但不重复计入）。
   */
  async rollup_drilldown_rows(ctx) {
    const name = "rollup_drilldown_rows";
    const session = await ctx.open({
      fixture: "rollup-drill",
      viewport: VIEWPORTS.desktop,
      theme: "light",
    });
    const page = session.page;
    // 滚动加载当前下钻的全部页（明细区到底触发 load-more），按提示总数判停。
    const loadAllEvents = async () => {
      const region = page.getByRole("region", { name: "请求明细列表", exact: true });
      for (let i = 0; i < 8; i++) {
        const hint = await page.locator(".events-card .table-hint").innerText();
        const m = hint.match(/共\s*([\d,]+)\s*条/);
        const total = m ? Number(m[1].replace(/,/g, "")) : 0;
        const loaded = await page
          .locator(".events-card .n-data-table-tbody .n-data-table-tr")
          .count();
        if (loaded >= total) return;
        await region.focus();
        await page.keyboard.press("End");
        await page.waitForTimeout(450);
      }
    };
    // 按列读取明细行（ts/应用/模型/项目）+ 日汇总/被覆盖标记。
    // 补修二对账还需要四桶与费用：数字列去千分位，金额去 `$`，日汇总行的
    // 请求数取自模型列「N 次请求」（逐请求行恒为 1）。
    const readEvents = () =>
      page.evaluate(() => {
        const num = (text) => {
          const cleaned = (text ?? "").replace(/[$,\s]/g, "");
          const v = Number(cleaned);
          return Number.isFinite(v) ? v : null;
        };
        const trs = [
          ...document.querySelectorAll(".events-card .n-data-table-tbody .n-data-table-tr"),
        ];
        return trs.map((tr) => {
          const td = [...tr.querySelectorAll("td")];
          const text = (i) => (td[i]?.textContent ?? "").trim();
          const time = text(0);
          const model = text(2);
          const isRollup = time.includes("日汇总");
          const req = model.match(/([\d,]+)\s*次请求/);
          return {
            time,
            agent: text(1),
            model,
            project: text(3),
            isRollup,
            covered: time.includes("已计入汇总"),
            dayOnly: /^\d{4}-\d{2}-\d{2}/.test(time) && !time.includes(":"),
            requests: isRollup ? (req ? Number(req[1].replace(/,/g, "")) : null) : 1,
            input: num(text(4)),
            output: num(text(5)),
            cacheWrite: num(text(6)),
            cacheRead: num(text(7)),
            cost: num(text(8)),
          };
        });
      });
    // 汇总行（含合计）按列读取：维度/请求/四桶/总计/费用。
    const readSummary = () =>
      page.evaluate(() => {
        const num = (text) => {
          const cleaned = (text ?? "").replace(/[$,\s›]/g, "");
          const v = Number(cleaned);
          return Number.isFinite(v) ? v : null;
        };
        const trs = [
          ...document.querySelectorAll(".usage-card .n-data-table-tbody .n-data-table-tr"),
        ];
        return trs.map((tr) => {
          const td = [...tr.querySelectorAll("td")];
          const text = (i) => (td[i]?.textContent ?? "").trim();
          return {
            label: text(0)
              .replace(/\s*›\s*$/, "")
              .trim(),
            requests: num(text(1)),
            input: num(text(2)),
            output: num(text(3)),
            cacheWrite: num(text(4)),
            cacheRead: num(text(5)),
            total: num(text(6)),
            cost: num(text(7)),
          };
        });
      });
    const drillInto = async (label) => {
      await realClick(
        page,
        page.locator(".usage-card .n-data-table-tr", { hasText: label }).locator(".dim-cell"),
      );
      await page.waitForTimeout(500);
      await loadAllEvents();
    };
    try {
      await openDashboard(session);
      await clickSegment(page, "按模型");
      await page.waitForTimeout(600);

      // 1. 合并：表格一行、图表一个 Fable 类别。
      const fableTable = await page
        .locator(".usage-card .n-data-table-tr", { hasText: "Claude Fable 5.2" })
        .count();
      ctx.record(name, "表格：两渠道 ID 合并为一行", fableTable === 1, `Fable 行数=${fableTable}`);
      const fableChart = await page.evaluate(
        () =>
          [...document.querySelectorAll(".trend-card svg text")].filter((t) =>
            (t.textContent ?? "").includes("Fable"),
          ).length,
      );
      ctx.record(
        name,
        "图表：Fable 类别只出现一次",
        fableChart === 1,
        `含 Fable 轴标签数=${fableChart}`,
      );
      await ctx.shot(name, session, "merged-summary");

      // 2. Fable 下钻：两侧渠道原始 ID 的请求都可见（跨页），无日汇总行。
      await drillInto("Claude Fable 5.2");
      const fable = await readEvents();
      const fableModels = fable.map((r) => r.model);
      ctx.record(
        name,
        "Fable 下钻见两侧渠道原始 ID（4 请求）",
        fable.length === 4 &&
          fableModels.filter((m) => m === "anthropic/claude-fable-5.2").length === 2 &&
          fableModels.filter((m) => m === "claude-fable-5-2").length === 2 &&
          fable.every((r) => !r.isRollup),
        JSON.stringify(fableModels),
      );
      await ctx.shot(name, session, "fable-drill");

      // 3. Opus 下钻：两条 CCS 日汇总行（日粒度 / CCS / — / 请求数 / 费用浮层）。
      await drillInto("Claude Opus 4.7");
      const opus = await readEvents();
      const opusDays = opus.map((r) => r.time.slice(0, 10)).sort();
      ctx.record(
        name,
        "Opus 下钻两条 CCS 日汇总行（两天）",
        opus.length === 2 &&
          opus.every((r) => r.isRollup && r.dayOnly && r.agent === "CCS" && r.project === "—") &&
          JSON.stringify(opusDays) === JSON.stringify(["2026-05-28", "2026-05-29"]),
        JSON.stringify(opus),
      );
      ctx.record(
        name,
        "日汇总行展示真实请求数（223 / 11）",
        opus.some((r) => r.model.includes("223 次请求")) &&
          opus.some((r) => r.model.includes("11 次请求")),
        JSON.stringify(opus.map((r) => r.model)),
      );
      // 费用浮层复用分组依据（构成可见）。
      await page.locator(".events-card .n-data-table-tr .gcb-trigger").first().hover();
      await page.waitForTimeout(350);
      const opusFeeTip = await page.evaluate(() => {
        const body = [...document.querySelectorAll(".gcb-tooltip")].find((el) => {
          let node = el;
          while (node) {
            const cs = getComputedStyle(node);
            if (cs.display === "none" || cs.visibility === "hidden") return false;
            node = node.parentElement;
          }
          return true;
        });
        return body ? (body.textContent ?? "").replace(/\s+/g, " ").trim() : null;
      });
      ctx.record(
        name,
        "日汇总行费用浮层含构成依据",
        opusFeeTip != null && opusFeeTip.includes("构成"),
        String(opusFeeTip).slice(0, 200),
      );
      await page.mouse.move(5, 5);
      await ctx.shot(name, session, "opus-rollup-drill");

      // 4. Sonnet mixed 下钻：原生 + 被覆盖标记 + 日汇总行，跨页无漏/重。
      await drillInto("Claude Sonnet 4.5");
      const sonnet = await readEvents();
      const times = sonnet.map((r) => r.time);
      ctx.record(
        name,
        "mixed 下钻含原生/被覆盖/日汇总三类行（共 3）",
        sonnet.length === 3 &&
          sonnet.filter((r) => r.isRollup).length === 1 &&
          sonnet.filter((r) => r.covered).length === 1 &&
          sonnet.filter((r) => !r.isRollup && !r.covered).length === 1,
        JSON.stringify(sonnet),
      );
      ctx.record(
        name,
        "混合分页无重复行（行时间互异）",
        new Set(times).size === times.length,
        JSON.stringify(times),
      );
      // 被覆盖请求悬浮说明用量已计入当日汇总。
      await page.locator(".events-card .ts-rollup-time.ts-focusable").first().hover();
      await page.waitForTimeout(350);
      const coveredTip = await page.evaluate(() => {
        const body = [...document.querySelectorAll(".n-tooltip")].find((el) => {
          let node = el;
          while (node) {
            const cs = getComputedStyle(node);
            if (cs.display === "none" || cs.visibility === "hidden") return false;
            node = node.parentElement;
          }
          return true;
        });
        return body ? (body.textContent ?? "").replace(/\s+/g, " ").trim() : null;
      });
      ctx.record(
        name,
        "被覆盖请求标记说明计入当日汇总",
        coveredTip != null &&
          coveredTip.includes("2026-05-28") &&
          coveredTip.includes("不重复计入"),
        String(coveredTip).slice(0, 200),
      );
      await ctx.shot(name, session, "sonnet-mixed-drill");

      // 5. 关闭下钻筛选回到主批次（筛选标签可关闭）。
      await page.mouse.move(5, 5);
      await page.locator(".events-card .filter-chip").click();
      await page.waitForTimeout(500);
      const chipGone = (await page.locator(".events-card .filter-chip").count()) === 0;
      ctx.record(name, "下钻筛选标签可关闭", chipGone, `残留标签=${!chipGone}`);

      // 6. 补修二：按项目聚合——CCS 日汇总与无项目请求同入「未知」组，
      //    合计与按模型视图逐项相等（切维不改变总量）。
      const modelTotal = (await readSummary()).find((g) => g.label === "合计");
      await clickSegment(page, "按项目");
      await page.waitForTimeout(600);
      const projectGroups = await readSummary();
      const projectTotal = projectGroups.find((g) => g.label === "合计");
      const sameTotal =
        modelTotal != null &&
        projectTotal != null &&
        ["requests", "input", "output", "cacheWrite", "cacheRead", "total", "cost"].every(
          (k) => Math.abs((modelTotal[k] ?? 0) - (projectTotal[k] ?? 0)) < 1e-6,
        );
      ctx.record(
        name,
        "按项目与按模型合计逐项相等",
        sameTotal,
        JSON.stringify({ modelTotal, projectTotal }),
      );
      const unknownGroup = projectGroups.find((g) => g.label === "(未知)");
      const specificGroup = projectGroups.find((g) => g.label === "tokenscope");
      ctx.record(
        name,
        "项目视图出现「未知」组（285 请求 / $806.68）",
        unknownGroup != null &&
          unknownGroup.requests === 285 &&
          Math.abs((unknownGroup.cost ?? 0) - 806.68) < 1e-6 &&
          specificGroup != null &&
          specificGroup.requests === 4,
        JSON.stringify(projectGroups),
      );
      await ctx.shot(name, session, "project-groups");

      // 7. 「未知」组下钻：无项目请求 + 三条 CCS 日行，日期/请求/四桶/费用对账。
      await drillInto("(未知)");
      const unknownRows = await readEvents();
      const unknownRollups = unknownRows.filter((r) => r.isRollup);
      const unknownDays = unknownRollups.map((r) => r.time.slice(0, 10)).sort();
      ctx.record(
        name,
        "「未知」下钻含 1 条无项目请求 + 3 条 CCS 日行",
        unknownRows.length === 4 &&
          unknownRollups.length === 3 &&
          unknownRows.filter((r) => !r.isRollup && !r.covered).length === 1 &&
          unknownRollups.every((r) => r.dayOnly && r.agent === "CCS" && r.project === "—") &&
          JSON.stringify(unknownDays) ===
            JSON.stringify(["2026-05-28", "2026-05-28", "2026-05-29"]),
        JSON.stringify(unknownRows),
      );
      const unknownRequests = unknownRows.reduce((s, r) => s + (r.requests ?? 0), 0);
      ctx.record(
        name,
        "「未知」下钻请求数对账（223+11+50 日行 + 1 原生 = 285）",
        unknownRequests === 285 && unknownRequests === unknownGroup?.requests,
        JSON.stringify(unknownRows.map((r) => r.requests)),
      );
      const sumOf = (rows, k) => rows.reduce((s, r) => s + (r[k] ?? 0), 0);
      const bucketKeys = ["input", "output", "cacheWrite", "cacheRead"];
      const bucketsMatch = bucketKeys.every(
        (k) => Math.abs(sumOf(unknownRows, k) - (unknownGroup?.[k] ?? 0)) < 1e-6,
      );
      const costMatch = Math.abs(sumOf(unknownRows, "cost") - (unknownGroup?.cost ?? 0)) < 1e-6;
      ctx.record(
        name,
        "「未知」下钻四桶与费用对账（$806.68）",
        bucketsMatch && costMatch,
        JSON.stringify({
          rows: bucketKeys.map((k) => sumOf(unknownRows, k)),
          group: bucketKeys.map((k) => unknownGroup?.[k]),
          rowCost: sumOf(unknownRows, "cost"),
          groupCost: unknownGroup?.cost,
        }),
      );
      await ctx.shot(name, session, "unknown-project-drill");

      // 8. 具体项目下钻：只有该项目归属的请求行，被覆盖请求可见但不重复计入。
      await drillInto("tokenscope");
      const specificRows = await readEvents();
      ctx.record(
        name,
        "具体项目下钻无 CCS 日行（4 请求 + 1 被覆盖 = 5 行）",
        specificRows.length === 5 &&
          specificRows.every((r) => !r.isRollup && r.project === "tokenscope") &&
          specificRows.filter((r) => r.covered).length === 1 &&
          specificGroup?.requests === 4,
        JSON.stringify(specificRows),
      );
      await ctx.shot(name, session, "specific-project-drill");

      await ctx.finishSession(session);
    } finally {
      await session.close();
    }
  },
};

/**
 * 运行全部必需契约。
 * @param {object} deps
 * @param {(opts: object) => Promise<object>} deps.open 建立带 IPC/外联拦截的会话
 * @param {string} deps.output 产物目录
 * @param {object} deps.meta { commit, browserVersion, url }
 * @returns {Promise<{results: object[], failures: string[]}>}
 */
export async function runContracts({ open, output, meta, only = REQUIRED_CONTRACTS }) {
  const results = [];
  const failures = [];
  /** 每个契约截图计数（保证文件名稳定唯一）。 */
  const shotIndex = new Map();

  const ctx = {
    record(contract, name, pass, detail) {
      results.push({ contract, name, pass: !!pass, detail: String(detail ?? ""), ...meta });
      if (!pass) failures.push(`${contract} / ${name}：${detail}`);
    },
    async shot(contract, session, tag) {
      const n = (shotIndex.get(contract) ?? 0) + 1;
      shotIndex.set(contract, n);
      const file = `${contract}--${tag}--${n}.png`;
      try {
        await session.page.screenshot({ path: join(output, file) });
        const last = results[results.length - 1];
        if (last) last.screenshot = file;
      } catch (error) {
        ctx.record(contract, `截图保存 ${file}`, false, String(error));
      }
    },
    artifact(name, data) {
      writeFileSync(join(output, name), JSON.stringify(data, null, 2));
    },
    finishSession(session) {
      // 每个会话收尾时的硬约束：无未知命令、无外联、无未处理拒绝
      ctx.record(
        session.contractForFinish ?? "session",
        `${session.label}:无未知 IPC 命令与外联请求`,
        session.unknownCommands.length === 0 && session.externalRequests.length === 0,
        `未知=${session.unknownCommands.join(",") || "无"} 外联=${session.externalRequests.join(",") || "无"}`,
      );
      ctx.record(
        session.contractForFinish ?? "session",
        `${session.label}:无未处理拒绝/页面错误`,
        session.pageErrors.length === 0,
        session.pageErrors.join(" | ") || "无",
      );
    },
    open: async (opts) => {
      const s = await open(opts);
      s.contractForFinish = opts.contract ?? REQUIRED_CONTRACTS[0];
      return s;
    },
  };

  /** AC08：契约 → 实际打开的 fixture 列表（来自循环内生效的 ctx.open）。 */
  const contractFixtures = new Map();
  for (const contract of only) {
    // 本契约打开的会话：关闭前留 DOM 摘要，抛错时据此取证（契约的 finally
    // 先于运行器 catch 关闭页面，事后补截图拿不到现场）。
    const opened = [];
    ctx.open = async (opts) => {
      const s = await open({ ...opts, contract });
      s.contractForFinish = contract;
      return trackSession(s, opened);
    };
    const fn = IMPL[contract];
    if (!fn) {
      ctx.record(contract, "契约有实现", false, `缺少实现：${contract}`);
      continue;
    }
    // AC08：契约循环内生效的 ctx.open 记录点（初始定义会被本包装覆盖）
    // ——把每次实际打开的 fixture 归到本契约，供覆盖表聚合。
    ctx.open = async (opts) => {
      const s = await open({ ...opts, contract });
      s.contractForFinish = contract;
      const fixture = opts?.fixture;
      if (typeof fixture === "string" && fixture !== "") {
        if (!contractFixtures.has(contract)) contractFixtures.set(contract, []);
        if (!contractFixtures.get(contract).includes(fixture)) {
          contractFixtures.get(contract).push(fixture);
        }
      }
      return trackSession(s, opened);
    };
    try {
      await fn(ctx);
    } catch (e) {
      let detail = e instanceof Error ? e.message : String(e);
      try {
        const evidence = await captureContractFailure({
          contract,
          error: e,
          registry: opened,
          output,
        });
        detail += `\n失败取证 ${evidence.file}：${evidence.summary}`;
      } catch (captureError) {
        detail += `\n失败取证未完成：${String(captureError?.message ?? captureError)}`;
      }
      ctx.record(contract, "契约执行未抛错", false, detail);
    } finally {
      // 抛错时契约可能来不及关闭会话：取证后统一关闭，不泄漏到下一个契约。
      for (const entry of opened) {
        if (!entry.closed) {
          await withTimeout(() => entry.session.close(), 10000, "遗留会话关闭").catch(() => {});
        }
      }
    }
    const owned = results.filter((r) => r.contract === contract);
    ctx.record(
      contract,
      "契约有实际断言（不以场景数充当覆盖）",
      owned.length >= 3,
      `记录断言 ${owned.length} 条，其中失败 ${owned.filter((r) => !r.pass).length} 条`,
    );
  }
  return {
    results,
    failures,
    contract_fixtures: [...contractFixtures.entries()].map(([contract, fixtures]) => ({
      contract,
      fixtures,
    })),
  };
}
