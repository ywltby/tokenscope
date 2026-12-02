// 计划 A1/A2（docs/plans/active/2026-10-05-product-review-and-roadmap.md）：
// Dashboard 行为回归——mock IPC，不依赖 Tauri 运行时。
// F01：汇总与明细曾共用 runSeq，两个 immediate watcher 依次触发导致
// 首个汇总响应被作废（无快照 → 永久转圈；有快照 → 永久停留旧数据）。
import { beforeEach, describe, expect, it, vi } from "vitest";
import { flushPromises, mount, type VueWrapper } from "@vue/test-utils";
import { KeepAlive, defineComponent, h, nextTick, ref } from "vue";

const invokeMock = vi.hoisted(() => vi.fn());
vi.mock("@tauri-apps/api/core", () => ({ invoke: invokeMock }));

import Dashboard from "./Dashboard.vue";
// UX08：样式契约断言需要 SFC 源文本（项目无 @types/node，用 Vite ?raw）
import dashboardSource from "./Dashboard.vue?raw";
import TrendChart from "../components/TrendChart.vue";
import type { Dim, EventList, EventRow, Group, SourceStatus, SummaryReport } from "../types";
import {
  SNAPSHOT_VERSION,
  resetSnapshotQueueForTests,
  snapshotQueueIdle,
} from "../lib/viewSnapshot";
import { initTimezone, resetTimezoneForTests, useTimezone } from "../composables/timezone";
import { adoptCollectInterval, resetCollectIntervalForTests } from "../composables/collectInterval";
import { MODEL_KEY_VERSION, VIEW_FILTERS_KEY } from "../lib/viewFilters";
import type { RangePreset } from "../lib/rangePreset";
import { applyLocale, DEFAULT_LOCALE } from "../lib/translate";

function group(key: string, input: number): Group {
  return {
    key,
    requests: 1,
    tokens: { input, output: 1, cache_write: 0, cache_read: 0 },
    cost_usd: 0,
    unknown_pricing: false,
    unknown_tokens: { input: 0, output: 0, cache_write: 0, cache_read: 0 },
  };
}

const summaryA: SummaryReport = {
  query_id: "q-test-a",
  pricing_revision: "rev-test",
  timezone: "Asia/Shanghai",
  generated_at: "2026-10-05T00:00:00+08:00",
  sources: [],
  by: "day",
  groups: [group("2026-10-01", 10)],
  totals: group("合计", 10),
  warnings: [],
};

const summaryB: SummaryReport = {
  ...summaryA,
  groups: [group("2026-10-02", 99)],
  totals: group("合计", 99),
};

const events: EventList = {
  query_id: "q-test-a",
  pricing_revision: "rev-test",
  rows: [],
  total: 0,
  warnings: [],
};

/// SF04：query_begin 句柄（与 fixtures 的会话身份一致）。
const queryInfo = {
  queryId: "q-test-a",
  generation: 1,
  pricingRevision: "rev-test",
  timezone: "Asia/Shanghai",
  asOf: "2026-10-05T00:00:00+08:00",
};

/// 默认全部命令成功；个别测试用自定义实现覆盖特定命令。
function mockOk(): void {
  invokeMock.mockImplementation((cmd: string) => {
    if (cmd === "query_begin") return Promise.resolve(queryInfo);
    if (cmd === "view_cache_load") return Promise.resolve(null);
    if (cmd === "query_summary") return Promise.resolve(summaryA);
    if (cmd === "query_events") return Promise.resolve(events);
    if (cmd === "source_status") return Promise.resolve([]);
    // PR2：干净成功态的胶囊断言需要真实采集状态（无警告的已成功轮次）。
    if (cmd === "collection_status") return Promise.resolve(collectionStatusOk());
    return Promise.resolve(null);
  });
}

/// PR2：单测共用的"最近一轮成功、无警告"采集状态。
function collectionStatusOk(): Record<string, unknown> {
  return {
    revision: 2,
    runId: 1,
    phase: "succeeded",
    trigger: "manual",
    latestGeneration: null,
    changed: true,
    hasWarnings: false,
    lastCompletedAt: null,
    error: null,
  };
}

function mountDashboard(): VueWrapper {
  return mount(Dashboard, {
    props: { refreshKey: 0 },
    global: {
      // 重图表/表格子组件打桩：本组测试只验证查询编排与状态，不渲染 ECharts。
      stubs: {
        SummaryCards: true,
        UsageTable: true,
        TrendChart: true,
        EventTable: true,
        AgentIcon: true,
        DateRangeSelect: true,
      },
    },
  });
}

it("preset_change_keeps_one_batch_when_collection_status_arrives_late", async () => {
  let releaseStatus!: (value: Record<string, unknown>) => void;
  let begins = 0;
  invokeMock.mockImplementation((cmd: string, args?: Record<string, unknown>) => {
    if (cmd === "query_begin")
      return Promise.resolve({ ...queryInfo, queryId: `q-${++begins}`, generation: 7 });
    if (cmd === "query_summary") return Promise.resolve({ ...summaryA, query_id: args?.queryId });
    if (cmd === "query_events") return Promise.resolve({ ...events, query_id: args?.queryId });
    if (cmd === "collection_status")
      return new Promise<Record<string, unknown>>((resolve) => (releaseStatus = resolve));
    if (cmd === "source_status") return Promise.resolve([]);
    return Promise.resolve(null);
  });
  const w = mountDashboard();
  try {
    await flushPromises();
    expect(begins).toBe(1);
    state(w)["preset"] = { kind: "days", days: 7 };
    await flushPromises();
    expect(begins).toBe(2);
    expect(state(w)["report"]).toMatchObject({ query_id: "q-2" });

    // 真实 collectionStatus 组合式转发迟到状态；当前查询已覆盖第 7 代。
    releaseStatus({ ...collectionStatusOk(), latestGeneration: 7 });
    await flushPromises();
    expect(begins, "迟到的采集状态不得再建立第三批查询").toBe(2);
    expect(state(w)["report"]).toMatchObject({ query_id: "q-2" });
  } finally {
    w.unmount();
  }
});

/** setup 内部状态的类型友好读取（script setup 绑定在开发构建下可经 vm 代理访问）。 */
function state(w: VueWrapper): Record<string, unknown> {
  return w.vm as unknown as Record<string, unknown>;
}

/// U04：筛选偏好（localStorage `tokenscope-view-filters`）——偏好决定"查什么"，
/// 视图快照只在"偏好 + 时区"逐项相等时用于首帧展示。需要"恢复态"的用例先把
/// 偏好写成与 `snapshotPayload()` 的 filters 一致。
function useMatchingPreferences(): void {
  localStorage.setItem(
    VIEW_FILTERS_KEY,
    JSON.stringify({
      modelKeyVersion: MODEL_KEY_VERSION,
      by: "model",
      agent: "claude",
      preset: null,
      rollupsMode: "auto",
      drill: { type: "model", key: "claude-sonnet-4-5" },
    }),
  );
}

beforeEach(() => {
  invokeMock.mockReset();
  localStorage.clear();
  resetSnapshotQueueForTests();
  // U04：时区是模块级单例，且参与"快照是否可用于首帧"的逐项比较——每个用例
  // 从默认时区（Asia/Shanghai）起步，避免上一个用例的 initTimezone 结果串味。
  resetTimezoneForTests();
  // U06：自动读取间隔同样是模块级单例（缺省 5 分钟）。
  resetCollectIntervalForTests();
});

describe("Dashboard 查询编排", () => {
  it("dashboard_first_load：无快照首次加载，汇总与明细都落地且不永久 loading", async () => {
    mockOk();
    // 明细先于汇总返回，放大旧逻辑下 runSeq 互相作废的问题
    const w = mountDashboard();
    await flushPromises();
    expect(state(w)["report"]).not.toBeNull();
    expect(state(w)["events"]).not.toBeNull();
    expect(state(w)["loading"]).toBe(false);
    expect(state(w)["eventsLoading"]).toBe(false);
    expect(w.html()).toContain("summary-cards-stub");
    // 首次加载不应显示缓存标记
    expect(w.text()).not.toContain("缓存数据");
  });

  it("dashboard_parallel_requests_settle：汇总与明细两条并发请求互不作废", async () => {
    let resolveSummary!: (v: SummaryReport) => void;
    let resolveEvents!: (v: EventList) => void;
    invokeMock.mockImplementation((cmd: string) => {
      if (cmd === "query_begin") return Promise.resolve(queryInfo);
      if (cmd === "view_cache_load") return Promise.resolve(null);
      if (cmd === "query_summary") return new Promise((r) => (resolveSummary = r));
      if (cmd === "query_events") return new Promise((r) => (resolveEvents = r));
      if (cmd === "source_status") return Promise.resolve([]);
      if (cmd === "collection_status") return Promise.resolve(collectionStatusOk());
      return Promise.resolve(null);
    });
    const w = mountDashboard();
    await flushPromises();
    expect(state(w)["loading"]).toBe(true);
    expect(state(w)["eventsLoading"]).toBe(true);
    resolveEvents(events);
    await flushPromises();
    // 明细已回，汇总仍等待：此时 loading 必须仍为 true（独立状态）
    expect(state(w)["events"]).toBeNull();
    expect(state(w)["report"]).toBeNull();
    expect(state(w)["eventsLoading"]).toBe(false);
    resolveSummary(summaryA);
    await flushPromises();
    // 两条请求最终都必须落地（修复前：汇总响应被明细的请求代次作废）
    expect(state(w)["report"]).not.toBeNull();
    expect(state(w)["loading"]).toBe(false);
  });

  it("dashboard_latest_query_wins：在途筛选变化合并为待执行批，最新结果胜出", async () => {
    const resolvers: ((v: SummaryReport) => void)[] = [];
    invokeMock.mockImplementation((cmd: string) => {
      if (cmd === "query_begin") return Promise.resolve(queryInfo);
      if (cmd === "view_cache_load") return Promise.resolve(null);
      if (cmd === "query_summary") return new Promise((r) => resolvers.push(r));
      if (cmd === "query_events") return Promise.resolve(events);
      if (cmd === "source_status") return Promise.resolve([]);
      return Promise.resolve(null);
    });
    const w = mountDashboard();
    await flushPromises();
    // 切换 agent：首批在途（汇总挂起）→ 只记待执行，不立即发第二条汇总
    state(w)["agent"] = "claude";
    await nextTick();
    await flushPromises();
    expect(resolvers.length, "在途期间不发新查询").toBe(1);
    // 首批结算 → 待执行批（claude）立即执行
    resolvers[0](summaryA);
    await flushPromises();
    expect(resolvers.length, "结算后执行最后选择").toBe(2);
    resolvers[1](summaryB); // 新响应先回
    await flushPromises();
    const report = state(w)["report"] as SummaryReport;
    expect(report.groups[0].key).toBe("2026-10-02");
    expect(state(w)["loading"]).toBe(false);
    w.unmount();
  });

  it("ipc_error_visible：汇总失败有可见错误与重试，重试成功后恢复", async () => {
    let fail = true;
    invokeMock.mockImplementation((cmd: string) => {
      if (cmd === "query_begin") return Promise.resolve(queryInfo);
      if (cmd === "view_cache_load") return Promise.resolve(null);
      if (cmd === "query_summary") {
        return fail ? Promise.reject(new Error("boom")) : Promise.resolve(summaryA);
      }
      if (cmd === "query_events") return Promise.resolve(events);
      if (cmd === "source_status") return Promise.resolve([]);
      return Promise.resolve(null);
    });
    const w = mountDashboard();
    await flushPromises();
    // 修复前：异常是无 catch 的未处理 rejection，界面无任何提示
    expect(state(w)["summaryError"]).toBe("boom");
    expect(w.text()).toContain("汇总加载失败");
    const retry = w.findAll("button").find((b) => b.text().includes("重试"));
    expect(retry).toBeDefined();
    fail = false;
    await retry!.trigger("click");
    await flushPromises();
    expect(state(w)["report"]).not.toBeNull();
    expect(state(w)["summaryError"]).toBeNull();
  });

  it("total_row_clears_drill：合计行经独立事件清空下钻，不生成字面“合计”过滤", async () => {
    mockOk();
    const w = mountDashboard();
    await flushPromises();
    state(w)["by"] = "model";
    await nextTick();
    await flushPromises();
    const onClick = state(w)["onSummaryRowClick"] as (key: string) => void;
    onClick("claude-sonnet-4-5");
    expect((state(w)["drill"] as { key: string } | null)?.key).toBe("claude-sonnet-4-5");
    // U04：合计行由 UsageTable 的 `total-row` 事件单独通知——Dashboard 不再靠
    // 字面量「合计」判断，因此这里走合计行的专属入口。
    (state(w)["onTotalRowClick"] as () => void)();
    expect(state(w)["drill"]).toBeNull();
  });

  it.each([
    ["day", "2026-10-01", "日期"],
    ["model", "claudeopus55", "模型"],
    ["project", "C:/work/alpha", "项目"],
  ] as const)(
    "drill_hint_uses_chinese_type_name_%s：下钻提示用中文类型名",
    async (dim: string, key: string, zh: string) => {
      const report: SummaryReport = {
        ...summaryA,
        by: dim,
        groups: [{ ...group(key, 10), label: key }, group("合计", 10)],
        totals: group("合计", 10),
      };
      invokeMock.mockImplementation((cmd: string) => {
        if (cmd === "query_begin") return Promise.resolve(queryInfo);
        if (cmd === "query_summary") return Promise.resolve(report);
        if (cmd === "query_events") return Promise.resolve(events);
        if (cmd === "view_cache_load") return Promise.resolve(null);
        if (cmd === "source_status") return Promise.resolve([]);
        return Promise.resolve(null);
      });
      const w = mountDashboard();
      await flushPromises();
      state(w)["by"] = dim;
      await nextTick();
      await flushPromises();
      (state(w)["onSummaryRowClick"] as (k: string) => void)(key);
      await nextTick();
      expect(w.text()).toContain(`已筛选 ${zh}：${key}`);
      // 不再是 `${type}: ${label}` 形态
      expect(w.text()).not.toContain("model: ");
      expect(w.text()).not.toContain("project: ");
      expect(w.text()).not.toContain("day: ");
      w.unmount();
    },
  );

  it("model_group_label_and_drill_key_are_distinct：下钻键是身份键，展示标签是友好名", async () => {
    const modelReport: SummaryReport = {
      ...summaryA,
      by: "model",
      groups: [{ ...group("claudeopus55", 10), label: "Claude Opus 5.5" }, group("合计", 10)],
      totals: group("合计", 10),
    };
    invokeMock.mockImplementation((cmd: string) => {
      if (cmd === "query_begin") return Promise.resolve(queryInfo);
      if (cmd === "query_summary") return Promise.resolve(modelReport);
      if (cmd === "query_events") return Promise.resolve(events);
      if (cmd === "view_cache_load") return Promise.resolve(null);
      if (cmd === "source_status") return Promise.resolve([]);
      return Promise.resolve(null);
    });
    const w = mountDashboard();
    await flushPromises();
    state(w)["by"] = "model";
    await nextTick();
    await flushPromises();
    const onClick = state(w)["onSummaryRowClick"] as (key: string) => void;
    onClick("claudeopus55");
    await nextTick();
    const drill = state(w)["drill"] as { key: string; label?: string } | null;
    // 传后端查询的是身份键；展示用 label（绝不是把名称反过来当 key）。
    expect(drill?.key).toBe("claudeopus55");
    expect(drill?.label).toBe("Claude Opus 5.5");
    expect(w.text()).toContain("Claude Opus 5.5");
    expect(w.text()).not.toContain("claudeopus55");
  });

  it("drill_label_follows_current_summary：价格同步后筛选提示与新快照都用新展示名", async () => {
    // 展示名由后端汇总给出：价格同步前是旧写法，同步后换成友好名。
    let currentLabel = "claude-opus-5-5";
    invokeMock.mockImplementation((cmd: string) => {
      if (cmd === "query_begin") return Promise.resolve(queryInfo);
      if (cmd === "query_summary") {
        return Promise.resolve({
          ...summaryA,
          by: "model",
          groups: [{ ...group("claudeopus55", 10), label: currentLabel }, group("合计", 10)],
          totals: group("合计", 10),
        });
      }
      if (cmd === "query_events") return Promise.resolve(events);
      if (cmd === "view_cache_load") return Promise.resolve(null);
      if (cmd === "source_status") return Promise.resolve([]);
      return Promise.resolve(null);
    });
    const w = mountDashboard();
    await flushPromises();
    state(w)["by"] = "model";
    await nextTick();
    await flushPromises();
    (state(w)["onSummaryRowClick"] as (k: string) => void)("claudeopus55");
    await nextTick();
    expect(w.text()).toContain("claude-opus-5-5");

    // 价格同步后的重查：第二次汇总带回新的展示名。
    currentLabel = "Claude Opus 5.5";
    (state(w)["manualRefresh"] as () => void)();
    await flushPromises();
    await nextTick();
    await flushPromises();
    expect(w.text()).toContain("Claude Opus 5.5");
    expect(w.text(), "旧标签不得继续显示").not.toContain("model: claude-opus-5-5");

    // 新快照携带新展示名，不把过期标签写盘。
    const saves = invokeMock.mock.calls.filter((c) => c[0] === "view_cache_save");
    const last = saves.at(-1)?.[1] as { value: { filters: { drill: { label?: string } } } };
    expect(last.value.filters.drill.label).toBe("Claude Opus 5.5");
    w.unmount();
  });
});

// 当前版本快照样例（模块级：多个 describe 共用）。
// v12：filters = { by, agent, preset, drill }——不再含 range/tz，时间范围以
// **预设**形式保存（跨日仍按相对口径重算）。
function snapshotPayload() {
  return {
    v: SNAPSHOT_VERSION,
    saved_at: "2026-10-05T00:00:00Z",
    filters: {
      by: "model",
      agent: "claude",
      preset: null,
      drill: { type: "model", key: "claude-sonnet-4-5" },
    },
    rollups_mode: "auto",
    report: summaryA,
    events,
  };
}

// ── U01/U03：时间预设的参数契约与快照时区隔离 ──────────────────────
describe("Dashboard 时间预设（U01/U03）", () => {
  function beginCalls(): unknown[][] {
    return invokeMock.mock.calls.filter((c) => c[0] === "query_begin");
  }
  function lastBeginArgs(): Record<string, unknown> {
    return beginCalls().at(-1)![1] as Record<string, unknown>;
  }

  it("days_preset_stays_relative_across_days：7d 预设跨日后仍发 days: 7", async () => {
    // 只接管 Date，不接管 setTimeout（flushPromises 依赖真实定时器）。
    vi.useFakeTimers({ toFake: ["Date"] });
    try {
      vi.setSystemTime(new Date("2026-10-12T04:00:00Z"));
      mockOk();
      const w = mountDashboard();
      await flushPromises();
      state(w)["preset"] = { kind: "days", days: 7 } as RangePreset;
      await nextTick();
      await flushPromises();
      expect(lastBeginArgs()).toMatchObject({ days: 7 });
      expect(lastBeginArgs(), "不得把预设折成固定日期").not.toHaveProperty("from");
      expect(lastBeginArgs().startAt).toBeNull();
      w.unmount();

      // 快照保存的是**预设**本身
      await snapshotQueueIdle();
      const saves = invokeMock.mock.calls.filter((c) => c[0] === "view_cache_save");
      const saved = (saves.at(-1)![1] as { value: { filters: { preset: RangePreset | null } } })
        .value;
      expect(saved.filters.preset).toEqual({ kind: "days", days: 7 });

      // 时钟推进一天后重新进入页面：恢复的仍是相对预设（后端按当天重算近 7 天）
      vi.setSystemTime(new Date("2026-10-13T04:00:00Z"));
      invokeMock.mockImplementation((cmd: string) => {
        if (cmd === "query_begin") return Promise.resolve(queryInfo);
        if (cmd === "view_cache_load") return Promise.resolve(saved);
        if (cmd === "query_summary") return Promise.resolve(summaryA);
        if (cmd === "query_events") return Promise.resolve(events);
        if (cmd === "source_status") return Promise.resolve([]);
        return Promise.resolve(null);
      });
      const w2 = mountDashboard();
      await flushPromises();
      expect(state(w2)["preset"], "恢复的必须是相对预设").toEqual({ kind: "days", days: 7 });
      expect(lastBeginArgs(), "跨日后仍然只发相对预设").toMatchObject({ days: 7 });
      w2.unmount();
    } finally {
      vi.useRealTimers();
    }
  });

  it("rolling_preset_sends_rolling_hours：24h 发 rollingHours: 24", async () => {
    mockOk();
    const w = mountDashboard();
    await flushPromises();
    state(w)["preset"] = { kind: "rolling", hours: 24 } as RangePreset;
    await nextTick();
    await flushPromises();
    expect(lastBeginArgs()).toMatchObject({ rollingHours: 24, days: null });
    expect(lastBeginArgs().untilNow).toBeNull();
    w.unmount();
  });

  it("restored_view_never_overwrites_timezone：时区来自 settings.toml，快照不改写它，只发一批查询", async () => {
    // U03：时区的唯一权威来源是 settings.toml——经 initTimezone 读取后注入
    // UTC（不再直接写全局 ref）。旧式快照带着时区字段：只允许它失效，
    // 绝不允许写回全局时区。
    // 时区从默认切到 UTC 会让本文件里之前挂载过、未卸载的实例（它们共享
    // 模块级单例）各重发一批查询：先让它们跑完，再清空调用记录——下面的
    // 计数只属于本次挂载。
    resetTimezoneForTests();
    invokeMock.mockReset();
    invokeMock.mockImplementation((cmd: string) => {
      if (cmd === "settings_get") return Promise.resolve({ timezone: "UTC" });
      if (cmd === "query_begin") return Promise.resolve({ ...queryInfo, timezone: "UTC" });
      if (cmd === "view_cache_load") {
        // 旧式快照带着时区字段：只允许它失效，绝不允许写回全局时区。
        const p = snapshotPayload();
        return Promise.resolve({
          ...p,
          filters: { by: "day", agent: "all", preset: null, drill: null, tz: "Asia/Shanghai" },
        });
      }
      if (cmd === "query_summary") return Promise.resolve({ ...summaryA, timezone: "UTC" });
      if (cmd === "query_events") return Promise.resolve(events);
      if (cmd === "source_status") return Promise.resolve([]);
      return Promise.resolve(null);
    });
    await initTimezone();
    await flushPromises();
    invokeMock.mockClear();
    const { tz } = useTimezone();
    expect(tz.value, "启动时区取自 settings.toml").toBe("UTC");
    const w = mountDashboard();
    await flushPromises();
    expect(tz.value, "全局时区不得被快照改写").toBe("UTC");
    expect(beginCalls().length, "时区不被改写 → 不重发查询").toBe(1);
    expect(lastBeginArgs().tz).toBe("UTC");
    w.unmount();
  });
});

describe("Dashboard 视图快照与刷新（C4/F08）", () => {
  it("view_cache_used_when_preferences_match：偏好与快照逐项相等时快照用于首帧（stale），偏好不被改写", async () => {
    // U04：筛选偏好决定"查什么"；视图快照只在"偏好 + 时区"逐项相等时用于首帧
    // 展示，并标记 stale——它不再反向改写偏好，也不写时区。
    useMatchingPreferences();
    let resolveSummary!: (v: SummaryReport) => void;
    invokeMock.mockImplementation((cmd: string) => {
      if (cmd === "query_begin") return Promise.resolve(queryInfo);
      if (cmd === "view_cache_load") return Promise.resolve(snapshotPayload());
      // 挂起后台刷新：先验证"缓存数据"展示态，再放行
      if (cmd === "query_summary") return new Promise((r) => (resolveSummary = r));
      if (cmd === "query_events") return Promise.resolve(events);
      if (cmd === "source_status") return Promise.resolve([]);
      return Promise.resolve(null);
    });
    const w = mountDashboard();
    await flushPromises();
    // 偏好在挂载前就已确定（同步读取），数据以"缓存数据"过期标记展示
    expect(state(w)["agent"]).toBe("claude");
    expect(state(w)["by"]).toBe("model");
    expect((state(w)["drill"] as { key: string } | null)?.key).toBe("claude-sonnet-4-5");
    expect(state(w)["report"]).not.toBeNull();
    expect(state(w)["stale"]).toBe(true);
    expect(w.text()).toContain("缓存数据");
    resolveSummary(summaryA);
    await flushPromises();
    // 后台刷新落地后过期标记清除
    expect(state(w)["stale"]).toBe(false);
  });

  it("view_cache_ignored_when_preferences_differ：偏好与快照不一致时快照不用于首帧，也不改写筛选", async () => {
    // 快照是 model/claude + 下钻，偏好是默认值（day/all/无下钻）→ 不展示旧数据。
    let resolveSummary!: (v: SummaryReport) => void;
    invokeMock.mockImplementation((cmd: string) => {
      if (cmd === "query_begin") return Promise.resolve(queryInfo);
      if (cmd === "view_cache_load") return Promise.resolve(snapshotPayload());
      if (cmd === "query_summary") return new Promise((r) => (resolveSummary = r));
      if (cmd === "query_events") return Promise.resolve(events);
      if (cmd === "source_status") return Promise.resolve([]);
      return Promise.resolve(null);
    });
    const w = mountDashboard();
    await flushPromises();
    expect(state(w)["by"], "偏好不被快照改写").toBe("day");
    expect(state(w)["agent"]).toBe("all");
    expect(state(w)["drill"]).toBeNull();
    expect(state(w)["report"], "不匹配的快照不得当首帧").toBeNull();
    expect(state(w)["stale"]).toBe(false);
    resolveSummary(summaryA);
    await flushPromises();
    expect(state(w)["report"]).not.toBeNull();
  });

  it("v4 旧快照（可能含混代拼接/晚到接管残留）被忽略，走正常加载", async () => {
    invokeMock.mockImplementation((cmd: string) => {
      if (cmd === "query_begin") return Promise.resolve(queryInfo);
      if (cmd === "view_cache_load") {
        const p = snapshotPayload();
        return Promise.resolve({ ...p, v: 4 });
      }
      if (cmd === "query_summary") return Promise.resolve(summaryA);
      if (cmd === "query_events") return Promise.resolve(events);
      if (cmd === "source_status") return Promise.resolve([]);
      return Promise.resolve(null);
    });
    const w = mountDashboard();
    await flushPromises();
    // v4 被忽略：筛选不得被恢复
    expect(state(w)["agent"]).toBe("all");
    expect(state(w)["stale"]).toBe(false);
  });

  it("old_project_identity_snapshot_is_ignored：旧项目身份快照的旧分组与旧下钻 key 都不恢复", async () => {
    invokeMock.mockImplementation((cmd: string) => {
      if (cmd === "query_begin") return Promise.resolve(queryInfo);
      if (cmd === "view_cache_load") {
        const p = snapshotPayload();
        return Promise.resolve({
          ...p,
          // v7 及更早的快照：项目 key 是"会话初始路径/slug"口径，分组 key 与
          // 下钻 key（老 slug）在项目根归并后都已失效——读取时必须整体忽略，
          // 而不是恢复旧分组。
          v: 6,
          filters: { ...p.filters, drill: { type: "project", key: "alpha" } },
        });
      }
      if (cmd === "query_summary") return Promise.resolve(summaryA);
      if (cmd === "query_events") return Promise.resolve(events);
      if (cmd === "source_status") return Promise.resolve([]);
      return Promise.resolve(null);
    });
    const w = mountDashboard();
    await flushPromises();
    expect(state(w)["agent"]).toBe("all");
    expect(state(w)["drill"]).toBeNull();
    expect(state(w)["stale"]).toBe(false);
    // 走正常加载：展示的是后端新分组，而不是旧快照里的旧分组。
    expect((state(w)["report"] as SummaryReport).groups[0].key).toBe("2026-10-01");
  });

  it("old_matching_rules_snapshot_is_ignored：旧匹配规则算出的金额不恢复，新响应后正常保存", async () => {
    invokeMock.mockImplementation((cmd: string) => {
      if (cmd === "query_begin") return Promise.resolve(queryInfo);
      if (cmd === "view_cache_load") {
        const p = snapshotPayload();
        // v8 快照：金额由旧的模型匹配规则（`-`/`.` 不等价）算出。
        return Promise.resolve({
          ...p,
          v: 8,
          report: {
            ...summaryA,
            groups: [group("claude-opus-5.5", 42)],
            totals: group("合计", 42),
          },
        });
      }
      if (cmd === "query_summary") return Promise.resolve(summaryA);
      if (cmd === "query_events") return Promise.resolve(events);
      if (cmd === "source_status") return Promise.resolve([]);
      return Promise.resolve(null);
    });
    const w = mountDashboard();
    await flushPromises();
    // 旧快照整体忽略：金额与分组来自新响应（而非旧规则的 42）。
    expect(state(w)["stale"]).toBe(false);
    const report = state(w)["report"] as SummaryReport;
    expect(report.groups[0].key).toBe("2026-10-01");
    // 新响应落地后按当前版本正常保存（含新的 v）。
    const w2 = mountDashboard();
    await flushPromises();
    await nextTick();
    const saves = invokeMock.mock.calls.filter((c) => c[0] === "view_cache_save");
    expect((saves.at(-1)?.[1] as { value: { v: number } }).value.v).toBe(SNAPSHOT_VERSION);
    w2.unmount();
  });

  it("late_snapshot_cannot_replace_fresh_report：晚到缓存不得覆盖新结果", async () => {
    let resolveCache!: (v: unknown) => void;
    invokeMock.mockImplementation((cmd: string) => {
      if (cmd === "query_begin") return Promise.resolve(queryInfo);
      if (cmd === "view_cache_load")
        return new Promise((r) => {
          resolveCache = r;
        });
      if (cmd === "query_summary") return Promise.resolve(summaryB); // 新汇总 99 先落地
      if (cmd === "query_events") return Promise.resolve(events);
      if (cmd === "source_status") return Promise.resolve([]);
      return Promise.resolve(null);
    });
    const w = mountDashboard();
    await flushPromises();
    expect((state(w)["report"] as SummaryReport).groups[0].key).toBe("2026-10-02");
    // 旧缓存（10）此时才到：必须被丢弃
    resolveCache(snapshotPayload());
    await flushPromises();
    expect((state(w)["report"] as SummaryReport).groups[0].key).toBe("2026-10-02");
    expect(state(w)["stale"]).toBe(false); // 新结果落地后缓存不再接管
  });

  it("view_cache_query_mismatch：v2 旧快照（ms range）不得当新数据展示", async () => {
    invokeMock.mockImplementation((cmd: string) => {
      if (cmd === "query_begin") return Promise.resolve(queryInfo);
      if (cmd === "view_cache_load")
        return Promise.resolve({ report: summaryA, events, saved_at: "x" });
      if (cmd === "query_summary") return Promise.resolve(summaryA);
      if (cmd === "query_events") return Promise.resolve(events);
      if (cmd === "source_status") return Promise.resolve([]);
      return Promise.resolve(null);
    });
    const w = mountDashboard();
    await flushPromises();
    // 旧快照整体忽略：数据来自新查询（stale 不被置位）
    expect(state(w)["stale"]).toBe(false);
  });

  it("events_load_more_pagination：游标追加载取，不重不漏且游标正确", async () => {
    const row = (ts: string, rid: string) => ({
      ts,
      record_id: rid,
      cursor: `${ts}T00:00:00.000Z|${rid}`,
      agent: "codex",
      model: "m",
      session_id: "s",
      project: "p",
      input: 1,
      output: 1,
      cache_write: 0,
      cache_read: 0,
      cost_usd: 0,
    });
    invokeMock.mockImplementation((cmd: string, args?: Record<string, unknown>) => {
      if (cmd === "query_begin") return Promise.resolve(queryInfo);
      if (cmd === "view_cache_load") return Promise.resolve(null);
      if (cmd === "query_summary") return Promise.resolve(summaryA);
      if (cmd === "query_events") {
        const before = (args?.before as string | null) ?? null;
        if (!before) {
          return Promise.resolve({
            ...events,
            rows: [row("2026-10-02 10:00:00", "b"), row("2026-10-01 09:00:00", "a")],
            total: 3,
            warnings: [],
          });
        }
        return Promise.resolve({
          ...events,
          rows: [row("2026-09-30 08:00:00", "z")],
          total: 3,
          warnings: [],
        });
      }
      if (cmd === "source_status") return Promise.resolve([]);
      return Promise.resolve(null);
    });
    const w = mountDashboard();
    await flushPromises();
    expect((state(w)["events"] as EventList).rows.length).toBe(2);
    expect(state(w)["hasMore"]).toBe(true);
    (state(w)["loadMoreEvents"] as () => void)();
    await flushPromises();
    const ev = state(w)["events"] as EventList;
    expect(ev.rows.length).toBe(3);
    expect(ev.rows.map((r) => r.record_id)).toEqual(["b", "a", "z"]);
    const call = invokeMock.mock.calls.filter((c) => c[0] === "query_events").at(-1)![1] as Record<
      string,
      unknown
    >;
    expect(call.before).toBe("2026-10-01 09:00:00T00:00:00.000Z|a");
    expect(state(w)["hasMore"]).toBe(false);
  });

  it("events_append_failure_retry_keeps_anchor：追加失败的重试仍走追加，不重置回首页（G-P3-4）", async () => {
    const row = (ts: string, rid: string) => ({
      ts,
      record_id: rid,
      cursor: `${ts}T00:00:00.000Z|${rid}`,
      agent: "codex",
      model: "m",
      session_id: "s",
      project: "p",
      input: 1,
      output: 1,
      cache_write: 0,
      cache_read: 0,
      cost_usd: 0,
    });
    let appendFails = true;
    invokeMock.mockImplementation((cmd: string, args?: Record<string, unknown>) => {
      if (cmd === "query_begin") return Promise.resolve(queryInfo);
      if (cmd === "view_cache_load") return Promise.resolve(null);
      if (cmd === "query_summary") return Promise.resolve(summaryA);
      if (cmd === "query_events") {
        const before = (args?.before as string | null) ?? null;
        if (!before) {
          return Promise.resolve({
            ...events,
            rows: [row("2026-10-02 10:00:00", "b"), row("2026-10-01 09:00:00", "a")],
            total: 3,
            warnings: [],
          });
        }
        if (appendFails) {
          appendFails = false;
          return Promise.reject(new Error("ipc glitch"));
        }
        return Promise.resolve({
          ...events,
          rows: [row("2026-09-30 08:00:00", "z")],
          total: 3,
          warnings: [],
        });
      }
      if (cmd === "source_status") return Promise.resolve([]);
      return Promise.resolve(null);
    });
    const w = mountDashboard();
    await flushPromises();
    (state(w)["loadMoreEvents"] as () => void)();
    await flushPromises();
    expect(state(w)["eventsError"]).toBe("ipc glitch");
    const firstPageCalls = () =>
      invokeMock.mock.calls.filter(
        (c) => c[0] === "query_events" && (c[1] as Record<string, unknown>).before == null,
      ).length;
    expect(firstPageCalls()).toBe(1);
    const retry = w.findAll("button").find((b) => b.text() === "重试");
    await retry!.trigger("click");
    await flushPromises();
    // 重试不回发首页请求（before==null 恰好 1 次）；追加成功后三行齐全。
    expect(firstPageCalls()).toBe(1);
    expect((state(w)["events"] as EventList).rows.map((r) => r.record_id)).toEqual(["b", "a", "z"]);
  });

  it("refresh_preserves_filters：手动刷新以当前筛选重跑且筛选不动", async () => {
    mockOk();
    const w = mountDashboard();
    await flushPromises();
    state(w)["agent"] = "claude";
    await nextTick();
    await flushPromises();
    // SF04：query_begin 携带主筛选参数；query_summary 只带 query_id。
    const calls = invokeMock.mock.calls.filter((c) => c[0] === "query_begin");
    const before = calls.length;
    const refresh = w.findAll("button").find((b) => b.text() === "刷新");
    expect(refresh).toBeDefined();
    await refresh!.trigger("click");
    await flushPromises();
    const after = invokeMock.mock.calls.filter((c) => c[0] === "query_begin");
    expect(after.length).toBeGreaterThan(before);
    expect(after.at(-1)![1]).toMatchObject({ agent: "claude" });
    expect(state(w)["agent"]).toBe("claude");
  });
});

describe("Dashboard 状态（设计系统 Task 7）", () => {
  function emptyReport(warnings: string[] = [], sources: object[] = []) {
    return {
      ...summaryA,
      timezone: "UTC",
      generated_at: "t",
      sources,
      by: "day",
      groups: [],
      totals: {
        key: "totals",
        requests: 0,
        tokens: { input: 0, output: 0, cache_write: 0, cache_read: 0 },
        cost_usd: 0,
        unknown_pricing: false,
        unknown_tokens: { input: 0, output: 0, cache_write: 0, cache_read: 0 },
      },
      warnings,
    };
  }

  function mountEmpty(warnings: string[] = [], sources: object[] = []): VueWrapper {
    invokeMock.mockImplementation((cmd: string) => {
      if (cmd === "query_begin") return Promise.resolve(queryInfo);
      if (cmd === "query_summary") return Promise.resolve(emptyReport(warnings, sources));
      if (cmd === "query_events")
        return Promise.resolve({ ...events, rows: [], total: 0, warnings: [] });
      if (cmd === "source_status") return Promise.resolve([]);
      if (cmd === "view_cache_load") return Promise.resolve(null);
      return Promise.resolve(null);
    });
    return mount(Dashboard, { props: { refreshKey: 0 } });
  }

  it("空数据时有明确状态文案与下一步指引", async () => {
    const w = mountEmpty();
    await flushPromises();
    expect(w.text()).toContain("暂无数据");
    expect(w.text()).toContain("调整时间范围");
  });

  it("R08 empty_report_keeps_collection_errors_visible：空结果 + 采集异常必须可见", async () => {
    const w = mountEmpty(
      ["Codex 快照解析失败，该层已忽略"],
      [
        {
          agent: "codex",
          stats: { io_errors: 2, bad_lines: 5, lines_seen: 10, events: 0 },
        },
      ],
    );
    await flushPromises();
    const notice = w.findAll(".ts-notice").find((n) => n.text().includes("本轮采集存在部分问题"));
    // 采集诊断通知必须可见
    expect(notice).toBeDefined();
    expect(notice!.text()).toContain("2 个文件读取失败");
    expect(notice!.text()).toContain("5 行解析失败");
    expect(notice!.text()).toContain("1 条采集警告");
    // 详情可展开
    const toggle = notice!.findAll("button").find((b) => b.text().includes("详情"));
    await toggle!.trigger("click");
    expect(w.text()).toContain("Codex 快照解析失败");
    // 空状态仍显示
    expect(w.text()).toContain("暂无数据");
  });

  it("R08 partial_report_has_visible_notice：部分数据 + 警告可见且表格仍渲染", async () => {
    const r = { ...summaryA, warnings: ["来源目录重叠：重复文件只统计一次"] };
    invokeMock.mockImplementation((cmd: string) => {
      if (cmd === "query_begin") return Promise.resolve(queryInfo);
      if (cmd === "view_cache_load") return Promise.resolve(null);
      if (cmd === "query_summary") return Promise.resolve(r);
      if (cmd === "query_events") return Promise.resolve(events);
      if (cmd === "source_status") return Promise.resolve([]);
      return Promise.resolve(null);
    });
    const w = mountDashboard();
    await flushPromises();
    const notice = w.findAll(".ts-notice").find((n) => n.text().includes("本轮采集存在部分问题"));
    expect(notice, "部分数据的警告必须可见").toBeDefined();
    expect(notice!.text()).toContain("1 条采集警告");
    // 表格仍渲染（部分数据展示；mountDashboard 中表格已打桩）
    expect(w.html()).toContain("usage-table-stub");
  });

  it("R08 clean_empty_report_is_not_error：干净空区间不误报", async () => {
    const w = mountEmpty();
    await flushPromises();
    const notices = w.findAll(".ts-notice").filter((n) => n.text().includes("本轮采集"));
    expect(notices.length).toBe(0); // 干净空区间不得显示采集诊断
  });
});

describe("视图快照查询身份（R04）", () => {
  function deferred<T>(): [Promise<T>, (v: T) => void] {
    let resolve!: (v: T) => void;
    const promise = new Promise<T>((r) => {
      resolve = r;
    });
    return [promise, resolve];
  }

  it("snapshot_waits_for_matching_summary_and_events：两侧齐备才落盘", async () => {
    // 一条在途：首批原子完成后待执行批才发出，混代拼接不再由此路径产生；
    // 不变量改为「批内两侧齐备才保存」——claude 明细先回、汇总未回时不落盘。
    const [sumClaude, resolveSumClaude] = deferred<SummaryReport>();
    invokeMock.mockImplementation((cmd: string) => {
      if (cmd === "query_begin") return Promise.resolve(queryInfo);
      if (cmd === "view_cache_load") return Promise.resolve(null);
      if (cmd === "query_summary") {
        // 第一轮（all）正常返回；结算后待执行批（claude）的汇总挂起
        return invokeMock.mock.calls.filter((c) => c[0] === "query_summary").length === 1
          ? Promise.resolve(summaryA)
          : sumClaude;
      }
      if (cmd === "query_events") return Promise.resolve(events);
      if (cmd === "source_status") return Promise.resolve([]);
      return Promise.resolve(null);
    });
    const w = mountDashboard();
    await flushPromises();
    // 切 claude：首批在途 → 只记待执行；首批（all+all）原子完成并保存
    state(w)["agent"] = "claude";
    await flushPromises();
    const savesAfterFirst = invokeMock.mock.calls.filter((c) => c[0] === "view_cache_save");
    for (const call of savesAfterFirst) {
      const p = call[1] as { value: { filters: { agent: string } } };
      expect(p.value.filters.agent).toBe("all"); // 首批两侧同口径才允许保存
    }
    // 待执行批（claude）发出：明细先回、汇总仍挂起 → 不得落盘
    await flushPromises();
    const savesBeforeClaudeSummary = invokeMock.mock.calls.filter(
      (c) => c[0] === "view_cache_save",
    ).length;
    // claude 汇总落地 → 两侧齐备，允许同口径保存
    resolveSumClaude(summaryB);
    await flushPromises();
    const saves = invokeMock.mock.calls.filter((c) => c[0] === "view_cache_save");
    for (const call of saves) {
      const p = call[1] as { value: { filters: { agent: string } } };
      expect(["all", "claude"]).toContain(p.value.filters.agent); // 各保存都同口径
    }
    expect(saves.length, "claude 两侧齐备后落盘").toBeGreaterThan(savesBeforeClaudeSummary);
    w.unmount();
  });

  it("failed_refresh_does_not_save_mixed_snapshot：汇总失败不落盘", async () => {
    invokeMock.mockImplementation((cmd: string) => {
      if (cmd === "query_begin") return Promise.resolve(queryInfo);
      if (cmd === "view_cache_load") return Promise.resolve(null);
      if (cmd === "query_summary") return Promise.reject(new Error("boom"));
      if (cmd === "query_events") return Promise.resolve(events);
      if (cmd === "source_status") return Promise.resolve([]);
      return Promise.resolve(null);
    });
    const w = mountDashboard();
    await flushPromises();
    const saves = invokeMock.mock.calls.filter((c) => c[0] === "view_cache_save");
    expect(saves.length).toBe(0); // 汇总失败时明细不得单独落盘
    expect(state(w)["summaryError"]).toBe("boom");
  });

  it("stale_failure_shows_retry_state：旧数据 + 刷新失败 = 失败态（非后台刷新中）", async () => {
    // U04：先让偏好与快照一致，才有"恢复旧数据"的展示态。
    useMatchingPreferences();
    let fail = true;
    invokeMock.mockImplementation((cmd: string) => {
      if (cmd === "query_begin") return Promise.resolve(queryInfo);
      if (cmd === "view_cache_load") return Promise.resolve(snapshotPayload());
      if (cmd === "query_summary")
        return fail ? Promise.reject(new Error("net down")) : Promise.resolve(summaryA);
      if (cmd === "query_events") return Promise.resolve(events);
      if (cmd === "source_status") return Promise.resolve([]);
      if (cmd === "collection_status") return Promise.resolve(collectionStatusOk());
      return Promise.resolve(null);
    });
    const w = mountDashboard();
    await flushPromises();
    // 恢复后后台刷新失败：stale + error
    const pill = w.find(".page-head .ts-status-pill");
    expect(pill.classes()).toContain("ts-pill-warning");
    expect(pill.text()).toContain("刷新失败");
    expect(w.text()).toContain("net down");
    // 重试成功 → 状态胶囊给出本次查询的更新时间
    fail = false;
    const retry = w.findAll("button").find((b) => b.text() === "重试");
    await retry!.trigger("click");
    await flushPromises();
    expect(w.find(".page-head .ts-status-pill").text()).toBe("已更新");
  });

  it("first_load_failure_without_data_shows_failure_not_refreshing：首载失败且无数据 = 失败态（G-P2-1）", async () => {
    invokeMock.mockImplementation((cmd: string) => {
      if (cmd === "query_begin") return Promise.resolve(queryInfo);
      if (cmd === "view_cache_load") return Promise.resolve(null); // 无快照可恢复
      if (cmd === "query_summary") return Promise.reject(new Error("settings broken"));
      if (cmd === "query_events") return Promise.reject(new Error("settings broken"));
      if (cmd === "source_status") return Promise.resolve([]);
      return Promise.resolve(null);
    });
    const w = mountDashboard();
    await flushPromises();
    const pill = w.find(".page-head .ts-status-pill");
    expect(pill.classes()).toContain("ts-pill-warning");
    expect(pill.text()).toContain("刷新失败");
    expect(pill.text()).not.toContain("刷新中");
    expect(w.text()).toContain("settings broken");
  });

  it("unmounted_dashboard_cannot_overwrite_new_snapshot：卸载实例的晚到响应不落盘", async () => {
    const [sumAll, resolveSumAll] = deferred<SummaryReport>();
    invokeMock.mockImplementation((cmd: string) => {
      if (cmd === "query_begin") return Promise.resolve(queryInfo);
      if (cmd === "view_cache_load") return Promise.resolve(null);
      if (cmd === "query_summary") return sumAll;
      if (cmd === "query_events") return Promise.resolve(events);
      if (cmd === "source_status") return Promise.resolve([]);
      return Promise.resolve(null);
    });
    const w = mountDashboard();
    await flushPromises();
    w.unmount();
    // 卸载后旧实例的汇总才返回：不得更新状态，也不得触发保存
    resolveSumAll(summaryA);
    await flushPromises();
    const saves = invokeMock.mock.calls.filter((c) => c[0] === "view_cache_save");
    expect(saves.length).toBe(0);
  });
});

describe("视图快照批次与恢复所有权（F03）", () => {
  function deferred<T>(): [Promise<T>, (v: T) => void] {
    let resolve!: (v: T) => void;
    const promise = new Promise<T>((r) => {
      resolve = r;
    });
    return [promise, resolve];
  }

  type SavePayload = {
    value: {
      filters: { by: string; agent: string };
      report: SummaryReport;
      events: EventList;
    };
  };

  function saveCalls(): SavePayload[] {
    return invokeMock.mock.calls
      .filter((c) => c[0] === "view_cache_save")
      .map((c) => c[1] as SavePayload);
  }

  it("same_filter_refresh_failure_does_not_save_mixed_snapshot：同筛选刷新新汇总成功+明细失败不得落盘拼接", async () => {
    // 旧 10/10 已保存；同筛选手动刷新：汇总 99 成功、明细失败——
    // 不得出现 filters 与旧明细（同筛选但旧批次）拼成的 99/10 快照。
    invokeMock.mockImplementation((cmd: string) => {
      if (cmd === "query_begin") return Promise.resolve(queryInfo);
      if (cmd === "view_cache_load") return Promise.resolve(null);
      if (cmd === "query_summary") {
        return invokeMock.mock.calls.filter((c) => c[0] === "query_summary").length === 1
          ? Promise.resolve(summaryA)
          : Promise.resolve(summaryB);
      }
      if (cmd === "query_events") {
        return invokeMock.mock.calls.filter((c) => c[0] === "query_events").length === 1
          ? Promise.resolve(events)
          : Promise.reject(new Error("ev boom"));
      }
      if (cmd === "source_status") return Promise.resolve([]);
      return Promise.resolve(null);
    });
    const w = mountDashboard();
    await flushPromises();
    expect(saveCalls().length).toBeGreaterThanOrEqual(1); // 首批 10/10 正常落盘
    const refreshBtn = w.findAll("button").find((b) => b.text() === "刷新");
    await refreshBtn!.trigger("click");
    await flushPromises();
    // 汇总已是 99（2026-10-02），但明细失败：任何保存都不得携带新汇总
    for (const call of saveCalls()) {
      expect(call.value.report.groups[0].key).toBe("2026-10-01");
    }
  });

  it("dimension_switch_waits_for_matching_report：切维度后明细先到不得保存 model/day 拼接", async () => {
    // day 批次完成后切 model：明细（model）先回、汇总（model）在途——
    // 不得保存 filters.by=model + report.by=day 的混代快照。
    const [sumModel, resolveSumModel] = deferred<SummaryReport>();
    invokeMock.mockImplementation((cmd: string) => {
      if (cmd === "query_begin") return Promise.resolve(queryInfo);
      if (cmd === "view_cache_load") return Promise.resolve(null);
      if (cmd === "query_summary") {
        return invokeMock.mock.calls.filter((c) => c[0] === "query_summary").length === 1
          ? Promise.resolve(summaryA)
          : sumModel;
      }
      if (cmd === "query_events") return Promise.resolve(events);
      if (cmd === "source_status") return Promise.resolve([]);
      return Promise.resolve(null);
    });
    const w = mountDashboard();
    await flushPromises();
    state(w)["by"] = "model";
    await flushPromises();
    // 明细（model）已落地、汇总（model）仍挂起：任何保存的 filters.by
    // 必须与 report.by 一致（修复前保存 model/day 拼接）
    for (const call of saveCalls()) {
      expect(call.value.filters.by).toBe(call.value.report.by);
    }
    // 汇总随后落地 → 同批次保存放行（report.by 与查询维度一致）
    resolveSumModel({ ...summaryB, by: "model" });
    await flushPromises();
    const last = saveCalls().at(-1)!.value;
    expect(last.filters.by).toBe("model");
    expect(last.report.by).toBe("model");
  });

  it("user_filter_change_prevents_late_cache_restore：用户已选筛选，晚到缓存不得接管", async () => {
    // 首载未返回时用户选 claude；all 筛选的启动缓存晚到——不得重置筛选。
    const [cache, resolveCache] = deferred<unknown>();
    invokeMock.mockImplementation((cmd: string) => {
      if (cmd === "query_begin") return Promise.resolve(queryInfo);
      if (cmd === "view_cache_load") return cache;
      if (cmd === "query_summary") return new Promise(() => {}); // 首载挂起
      if (cmd === "query_events") return new Promise(() => {});
      if (cmd === "source_status") return Promise.resolve([]);
      return Promise.resolve(null);
    });
    const w = mountDashboard();
    await flushPromises();
    state(w)["agent"] = "claude";
    await flushPromises();
    resolveCache(snapshotPayload()); // filters.agent = "all"
    await flushPromises();
    expect(state(w)["agent"]).toBe("claude");
    expect(state(w)["report"]).toBeNull();
    expect(state(w)["stale"]).toBe(false);
  });

  it("append_cannot_invalidate_new_filter_first_page：新筛选首批在途时追加被拒绝", async () => {
    // 切筛选后首批（model）在途：此时触发的"加载更多"必须被拒绝——
    // 旧筛选的游标不得用于新筛选，model 首批也不得被追加响应作废。
    const row = (ts: string, rid: string) => ({
      ts,
      record_id: rid,
      cursor: `${ts}T00:00:00.000Z|${rid}`,
      agent: "codex",
      model: "m",
      session_id: "s",
      project: "p",
      input: 1,
      output: 1,
      cache_write: 0,
      cache_read: 0,
      cost_usd: 0,
    });
    const [firstModelPage, resolveFirstModelPage] = deferred<EventList>();
    invokeMock.mockImplementation((cmd: string) => {
      if (cmd === "query_begin") return Promise.resolve(queryInfo);
      if (cmd === "view_cache_load") return Promise.resolve(null);
      if (cmd === "query_summary") return Promise.resolve(summaryA);
      if (cmd === "query_events") {
        const n = invokeMock.mock.calls.filter((c) => c[0] === "query_events").length;
        if (n === 1)
          return Promise.resolve({
            ...events,
            rows: [row("2026-10-02 10:00:00", "a")],
            total: 3,
            warnings: [],
          });
        if (n === 2) return firstModelPage; // model 首批挂起
        return Promise.resolve({
          ...events,
          rows: [row("2026-10-01 09:00:00", "z")],
          total: 3,
          warnings: [],
        });
      }
      if (cmd === "source_status") return Promise.resolve([]);
      return Promise.resolve(null);
    });
    const w = mountDashboard();
    await flushPromises();
    expect((state(w)["events"] as EventList).rows.map((r) => r.record_id)).toEqual(["a"]);
    state(w)["by"] = "model";
    await flushPromises(); // model 首批在途（eventsLoading = true）
    (state(w)["loadMoreEvents"] as () => void)(); // 必须被拒绝：不发起第三次请求
    await flushPromises();
    resolveFirstModelPage({
      query_id: "q-test-a",
      pricing_revision: "rev-test",
      rows: [row("2026-10-02 11:00:00", "b")],
      total: 3,
      warnings: [],
    });
    await flushPromises();
    const evCalls = invokeMock.mock.calls.filter((c) => c[0] === "query_events");
    expect(evCalls.length).toBe(2);
    expect((state(w)["events"] as EventList).rows.map((r) => r.record_id)).toEqual(["b"]);
  });
});

describe("Dashboard 来源筛选（纯图标分段）", () => {
  it("来源只显示图标且保留名称，点击切换过滤", async () => {
    mockOk();
    const w = mountDashboard();
    await flushPromises();
    const group = w.find('[role="radiogroup"][aria-label="数据来源"]');
    expect(group.exists()).toBe(true);
    const items = group.findAll('[role="radio"]');
    expect(items.map((t) => t.text())).toEqual(["", "", "", "", "", ""]);
    expect(items.map((t) => t.attributes("aria-label"))).toEqual([
      "全部",
      "Claude Code",
      "Codex",
      "WorkBuddy",
      "WorkBuddy AI",
      "Antigravity CLI",
    ]);
    expect(items.map((t) => t.attributes("title"))).toEqual([
      "全部",
      "Claude Code",
      "Codex",
      "WorkBuddy",
      "WorkBuddy AI",
      "Antigravity CLI",
    ]);
    expect(items[0].attributes("aria-checked")).toBe("true");
    // AgentIcon 保留品牌身份，文字由可访问名称与悬停提示承载。
    expect(items[1].find(".seg-icon").exists()).toBe(true);
    await items[2].trigger("click");
    await flushPromises();
    expect(state(w)["agent"]).toBe("codex");
    const antigravity = group.get('[role="radio"][aria-label="Antigravity CLI"]');
    expect(antigravity.get("agent-icon-stub").attributes("name")).toBe("antigravity-cli");
    await antigravity.trigger("click");
    await flushPromises();
    expect(antigravity.attributes("aria-checked")).toBe("true");
    expect(
      invokeMock.mock.calls.filter(([cmd]) => cmd === "query_begin").at(-1)?.[1],
    ).toMatchObject({
      agent: "antigravity-cli",
    });
    w.unmount();
  });
});

describe("Dashboard 页头与通知（设计系统 Task 3）", () => {
  it("大标题在左，状态胶囊与刷新在右，不显示时区日期说明", async () => {
    mockOk();
    const w = mountDashboard();
    await flushPromises();
    expect(w.find(".page-title").text()).toBe("用量汇总");
    const head = w.find(".page-head");
    expect(head.find(".page-sub").exists()).toBe(false);
    const pill = head.find(".ts-status-pill");
    expect(pill.exists()).toBe(true);
    expect(pill.text()).toBe("已更新");
    expect(head.findAll("button").some((b) => b.text() === "刷新")).toBe(true);
  });

  it("stale 快照 → 标题行警告胶囊；后台刷新落地 → 成功胶囊", async () => {
    // U04：快照仅在偏好与时区逐项相等时用于首帧（这里让偏好与快照一致）。
    useMatchingPreferences();
    let resolveSummary!: (v: SummaryReport) => void;
    invokeMock.mockImplementation((cmd: string) => {
      if (cmd === "query_begin") return Promise.resolve(queryInfo);
      if (cmd === "view_cache_load") return Promise.resolve(snapshotPayload());
      if (cmd === "query_summary") return new Promise((r) => (resolveSummary = r));
      if (cmd === "query_events") return Promise.resolve(events);
      if (cmd === "source_status") return Promise.resolve([]);
      if (cmd === "collection_status") return Promise.resolve(collectionStatusOk());
      return Promise.resolve(null);
    });
    const w = mountDashboard();
    await flushPromises();
    const pill = w.find(".page-head .ts-status-pill");
    expect(pill.classes()).toContain("ts-pill-warning");
    expect(pill.text()).toContain("缓存数据");
    resolveSummary(summaryA);
    await flushPromises();
    expect(w.find(".page-head .ts-status-pill").classes()).toContain("ts-pill-success");
  });

  it("筛选顺序固定：来源首行，日期与聚合维度次行，时区仅在设置页", async () => {
    mockOk();
    const w = mountDashboard();
    await flushPromises();
    const src = w.find('[aria-label="数据来源"]').element;
    const dim = w.find('[aria-label="聚合维度"]').element;
    const range = w.findComponent({ name: "DateRangeSelect" }).element;
    expect(w.find(".tz-select").exists()).toBe(false);
    const FOLLOWING = Node.DOCUMENT_POSITION_FOLLOWING;
    expect(src.compareDocumentPosition(range) & FOLLOWING).toBeTruthy();
    expect(range.compareDocumentPosition(dim) & FOLLOWING).toBeTruthy();
    expect(range.parentElement).toBe(dim.parentElement);
    expect(src.parentElement).not.toBe(dim.parentElement);
  });

  it("来源异常渲染为内联通知，去设置动作发出 go-settings", async () => {
    invokeMock.mockImplementation((cmd: string) => {
      if (cmd === "query_begin") return Promise.resolve(queryInfo);
      if (cmd === "view_cache_load") return Promise.resolve(null);
      if (cmd === "query_summary") return Promise.resolve(summaryA);
      if (cmd === "query_events") return Promise.resolve(events);
      if (cmd === "source_status")
        return Promise.resolve([
          {
            agent: "codex",
            dir: "C:/codex",
            enabled: true,
            exists: false,
            files: 0,
            state: "missing",
          },
        ]);
      return Promise.resolve(null);
    });
    const w = mountDashboard();
    await flushPromises();
    const notice = w.find(".ts-notice");
    expect(notice.exists()).toBe(true);
    expect(notice.text()).toContain("Codex 数据目录不存在");
    expect(notice.find(".ts-notice-icon").exists()).toBe(true);
    const action = notice.findAll("button, a").find((n) => n.text().includes("去设置"));
    expect(action).toBeDefined();
    await action!.trigger("click");
    expect(w.emitted("go-settings")).toBeTruthy();
  });

  it.each([
    ["missing", "数据目录不存在"],
    ["inaccessible", "数据目录无法读取或不是有效目录"],
    ["conflict", "来源目录冲突"],
    ["not_installed", null],
    ["disabled", null],
    ["empty", null],
    ["ready", null],
  ] as const)("来源状态 %s 只在故障时渲染后端返回的目录", async (state, message) => {
    const dir = "C:/fixture/claude-env/projects";
    invokeMock.mockImplementation((cmd: string) => {
      if (cmd === "query_begin") return Promise.resolve(queryInfo);
      if (cmd === "query_summary") return Promise.resolve(summaryA);
      if (cmd === "query_events") return Promise.resolve(events);
      if (cmd === "collection_status") return Promise.resolve(collectionStatusOk());
      if (cmd === "source_status")
        return Promise.resolve([
          {
            agent: "claude-code",
            dir,
            enabled: state !== "disabled",
            exists: !["missing", "not_installed", "disabled"].includes(state),
            files: state === "ready" ? 1 : 0,
            state,
          } satisfies SourceStatus,
        ]);
      return Promise.resolve(null);
    });
    const w = mountDashboard();
    await flushPromises();
    const notice = w.find(".notice-merged");
    if (message) {
      expect(notice.text()).toContain(message);
      expect(notice.text()).toContain(dir);
    } else {
      expect(notice.exists()).toBe(false);
    }
  });

  it("单条来源通知只展开异常明细，不重复标题或去设置动作", async () => {
    invokeMock.mockImplementation((cmd: string) => {
      if (cmd === "query_begin") return Promise.resolve(queryInfo);
      if (cmd === "view_cache_load") return Promise.resolve(null);
      if (cmd === "query_summary") return Promise.resolve(summaryA);
      if (cmd === "query_events") return Promise.resolve(events);
      if (cmd === "source_status")
        return Promise.resolve([
          {
            agent: "codex",
            dir: "C:/codex",
            enabled: true,
            exists: false,
            files: 0,
            state: "missing",
          },
          {
            agent: "claude-code",
            dir: "C:/claude",
            enabled: true,
            exists: true,
            files: 0,
            state: "inaccessible",
          },
        ]);
      return Promise.resolve(null);
    });
    const w = mountDashboard();
    await flushPromises();
    // 收起时：一条合并通知，不铺开逐条明细
    expect(w.text()).toContain("2 个来源异常");
    expect(w.text()).not.toContain("数据目录不存在");
    const notice = w.findAll(".ts-notice").find((n) => n.text().includes("个来源异常"))!;
    const toggle = notice.findAll("button").find((b) => b.text().includes("详情"));
    expect(toggle).toBeDefined();
    await toggle!.trigger("click");
    // 只有标题行显示总括和动作，展开区只列出这条通知的两项细节。
    const details = w.get(".source-details");
    expect(details.findAll(".source-detail-line")).toHaveLength(2);
    expect(details.text()).not.toContain("2 个来源异常");
    expect(details.text()).toContain("数据目录不存在");
    expect(details.text()).toContain("数据目录无法读取或不是有效目录");
    expect(w.findAll("button").filter((b) => b.text().includes("去设置"))).toHaveLength(1);
  });

  const conflictedAntigravity: SourceStatus = {
    agent: "antigravity-cli",
    dir: "C:/fixture/shared-ag-root",
    enabled: true,
    exists: true,
    files: 0,
    state: "conflict",
  };

  it.each([
    ["zh-CN", "Antigravity CLI 来源目录冲突", "没有发现会话日志", "去设置"],
    ["en-US", "— Conflicted. Skipped this round", "no session logs were found", "Go to Settings"],
  ] as const)(
    "source_status_directory_conflict_is_not_empty (%s)",
    async (locale, message, emptyMessage, settingsLabel) => {
      applyLocale(locale);
      invokeMock.mockImplementation((cmd: string) => {
        if (cmd === "query_begin") return Promise.resolve(queryInfo);
        if (cmd === "query_summary") return Promise.resolve(summaryA);
        if (cmd === "query_events") return Promise.resolve(events);
        if (cmd === "source_status") return Promise.resolve([conflictedAntigravity]);
        return Promise.resolve(null);
      });
      const w = mountDashboard();
      try {
        await flushPromises();
        const notices = w.findAll(".ts-notice");
        expect(notices).toHaveLength(1);
        expect(notices[0].text()).toContain(message);
        expect(notices[0].text()).toContain(conflictedAntigravity.dir);
        expect(notices[0].text()).not.toContain(emptyMessage);
        const action = notices[0].findAll("button").find((b) => b.text().startsWith(settingsLabel));
        expect(action).toBeDefined();
        await action!.trigger("click");
        expect(w.emitted("go-settings")).toBeTruthy();
      } finally {
        w.unmount();
        applyLocale(DEFAULT_LOCALE);
      }
    },
  );

  it("source_status_directory_conflict_coexists_with_rollup_conflict", async () => {
    invokeMock.mockImplementation((cmd: string) => {
      if (cmd === "query_begin") return Promise.resolve(queryInfo);
      if (cmd === "query_summary")
        return Promise.resolve({
          ...summaryA,
          rollup_coverage: {
            detail_buckets: 1,
            rollup_buckets: 0,
            conflict_kinds: ["crossed_token_buckets"],
            unresolved_buckets: 1,
            unresolved_covered_tokens: { input: 0, output: 0, cache_write: 0, cache_read: 0 },
          },
        });
      if (cmd === "query_events") return Promise.resolve(events);
      if (cmd === "source_status") return Promise.resolve([conflictedAntigravity]);
      return Promise.resolve(null);
    });
    const w = mountDashboard();
    try {
      await flushPromises();
      const notices = w.findAll(".ts-notice");
      expect(notices).toHaveLength(1);
      expect(notices[0].text()).toContain("共 2 条通知");
      const toggle = notices[0].findAll("button").find((b) => b.text().includes("详情"));
      expect(toggle).toBeDefined();
      await toggle!.trigger("click");
      const detail = w.findAll(".source-detail-line").map((row) => row.text());
      const pathDetails = detail.filter((row) => row.includes(conflictedAntigravity.dir));
      expect(pathDetails).toHaveLength(1);
      expect(pathDetails[0]).toContain("来源目录冲突");
      expect(detail.join("\n")).not.toContain("没有发现会话日志");
      expect(detail.filter((row) => row.includes("统计来源冲突"))).toHaveLength(1);
      expect(detail.find((row) => row.includes("统计来源冲突"))).toContain("四桶方向交叉");
    } finally {
      w.unmount();
    }
  });

  it("surfaces a shared source directory conflict before expanding the source notice", async () => {
    invokeMock.mockImplementation((cmd: string) => {
      if (cmd === "query_begin") return Promise.resolve(queryInfo);
      if (cmd === "query_summary") return Promise.resolve(summaryA);
      if (cmd === "query_events") return Promise.resolve(events);
      if (cmd === "source_status")
        return Promise.resolve([
          { ...conflictedAntigravity, agent: "codex" },
          conflictedAntigravity,
        ]);
      return Promise.resolve(null);
    });
    const w = mountDashboard();
    try {
      await flushPromises();
      const notice = w.get(".ts-notice");
      expect(notice.text()).toContain("2 个来源异常");
      expect(notice.text()).toContain("来源目录冲突");
      expect(notice.text()).toContain("本轮未采集该目录");
      const toggle = notice.findAll("button").find((b) => b.text().includes("详情"));
      expect(toggle).toBeDefined();
      await toggle!.trigger("click");
      expect(w.text()).toContain("Codex 来源目录");
      expect(w.text()).toContain("Antigravity CLI 来源目录");
      expect(w.text()).not.toContain("没有发现会话日志");
    } finally {
      w.unmount();
    }
  });

  it("notices_merge_into_one_row：三类问题并存时只渲染一条通知，展开后逐条且动作可用", async () => {
    // U04：页面上只显示一条通知（原来最多七种通知条并存）——展示最高严重级别
    // 与条数，展开后逐条列出；动作保留在各自的条目上。
    invokeMock.mockImplementation((cmd: string) => {
      if (cmd === "query_begin") return Promise.resolve(queryInfo);
      if (cmd === "view_cache_load") return Promise.resolve(null);
      if (cmd === "query_summary") return Promise.reject(new Error("sum boom"));
      if (cmd === "query_events") return Promise.reject(new Error("ev boom"));
      if (cmd === "source_status")
        return Promise.resolve([
          {
            agent: "codex",
            dir: "C:/codex",
            enabled: true,
            exists: false,
            files: 0,
            state: "missing",
          },
        ]);
      return Promise.resolve(null);
    });
    const w = mountDashboard();
    await flushPromises();
    const noticeRows = w.findAll(".ts-notice");
    expect(noticeRows.length, "只允许一条合并通知").toBe(1);
    expect(noticeRows[0].attributes("role"), "最高严重级别驱动语义").toBe("alert");
    expect(noticeRows[0].text()).toContain("共 3 条通知");
    // 折叠态不铺开逐条明细
    expect(w.text()).not.toContain("数据目录不存在");

    const toggle = noticeRows[0].findAll("button").find((b) => b.text().includes("详情"))!;
    expect(toggle, "多条通知必须可展开").toBeDefined();
    await toggle.trigger("click");
    const lines = w.findAll(".source-detail-line");
    expect(lines.length).toBe(3);
    expect(lines.map((l) => l.text()).join("\n")).toContain("Codex 数据目录不存在");

    // 动作保留在各自条目上：来源异常 → 去设置；两条失败 → 各自重试
    const goSettings = lines
      .find((l) => l.text().includes("数据目录不存在"))!
      .findAll("button")
      .find((b) => b.text().includes("去设置"))!;
    await goSettings.trigger("click");
    expect(w.emitted("go-settings")).toBeTruthy();
    const retries = w.findAll(".source-detail-line button").filter((b) => b.text() === "重试");
    expect(retries.length, "汇总与明细各自可重试").toBe(2);
  });

  it("instant_range_hint_enters_merged_notice：时刻模式提示进入合并通知", async () => {
    invokeMock.mockImplementation((cmd: string) => {
      if (cmd === "query_begin") return Promise.resolve(queryInfo);
      if (cmd === "view_cache_load") return Promise.resolve(null);
      if (cmd === "query_summary")
        return Promise.resolve({
          ...summaryA,
          rollup_coverage: {
            detail_buckets: 1,
            rollup_buckets: 2,
            unresolved_buckets: 0,
            unresolved_covered_tokens: { input: 0, output: 0, cache_write: 0, cache_read: 0 },
            rollups_excluded_for_instant_range: true,
          },
        });
      if (cmd === "query_events") return Promise.resolve(events);
      if (cmd === "source_status") return Promise.resolve([]);
      return Promise.resolve(null);
    });
    const w = mountDashboard();
    await flushPromises();
    const noticeRows = w.findAll(".ts-notice");
    expect(noticeRows.length).toBe(1);
    expect(noticeRows[0].text()).toContain("只统计请求明细，不含只有日粒度的历史");
    w.unmount();
  });

  it("汇总加载失败渲染为可重试内联通知（非 NAlert）", async () => {
    invokeMock.mockImplementation((cmd: string) => {
      if (cmd === "query_begin") return Promise.resolve(queryInfo);
      if (cmd === "view_cache_load") return Promise.resolve(null);
      if (cmd === "query_summary") return Promise.reject(new Error("boom"));
      if (cmd === "query_events") return Promise.resolve(events);
      if (cmd === "source_status") return Promise.resolve([]);
      return Promise.resolve(null);
    });
    const w = mountDashboard();
    await flushPromises();
    const notices = w.findAll(".ts-notice");
    expect(notices.length).toBeGreaterThan(0);
    expect(notices.some((n) => n.text().includes("汇总加载失败"))).toBe(true);
    expect(w.find(".n-alert").exists()).toBe(false);
  });
});

// UX05：图表实例生命周期与类别展示——父级用 computed 缓存真实类别（排除
// 合计），以真实类别数判断是否绘制；无关父级更新不改变 groups 身份。
describe("Dashboard 图表类别（UX05）", () => {
  function reportWith(count: number, by: Dim): SummaryReport {
    const real = Array.from({ length: count }, (_, i) => group(`${by}-${i}`, 10));
    const total = group("合计", 10 * count);
    return {
      ...summaryA,
      by,
      // 后端契约：groups 含合计行（即使没有任何真实类别）
      groups: [...real, total],
      totals: total,
    };
  }

  function mountWith(report: SummaryReport): VueWrapper {
    invokeMock.mockImplementation((cmd: string) => {
      if (cmd === "query_begin") return Promise.resolve(queryInfo);
      if (cmd === "view_cache_load") return Promise.resolve(null);
      if (cmd === "query_summary") return Promise.resolve(report);
      if (cmd === "query_events") return Promise.resolve(events);
      if (cmd === "source_status") return Promise.resolve([]);
      return Promise.resolve(null);
    });
    return mountDashboard();
  }

  it("zero_one_two_categories_have_explicit_rendering：各维度 0/1/2 类别渲染明确", async () => {
    const dims: Dim[] = ["day", "model", "project", "agent"];
    for (const dim of dims) {
      // 0 个真实类别（仅有合计）→ 不绘制图表，给明确空状态
      const w0 = mountWith(reportWith(0, dim));
      await flushPromises();
      expect(w0.findComponent(TrendChart).exists(), `${dim} 0 类别不应绘制图表`).toBe(false);
      expect(w0.find(".chart-empty").exists(), `${dim} 0 类别应有明确空状态`).toBe(true);
      w0.unmount();

      for (const n of [1, 2]) {
        const w = mountWith(reportWith(n, dim));
        await flushPromises();
        const chart = w.findComponent(TrendChart);
        expect(chart.exists(), `${dim} ${n} 类别应绘制图表`).toBe(true);
        // 传给图表的是真实类别（不含合计）
        expect((chart.props("groups") as Group[]).length).toBe(n);
        expect((chart.props("groups") as Group[]).every((x) => x.key !== "合计")).toBe(true);
        w.unmount();
      }
    }
  });

  it("chart_groups_identity_is_stable_across_unrelated_updates：无关更新不改 groups 身份", async () => {
    mockOk();
    const w = mountDashboard();
    await flushPromises();
    const before = w.findComponent(TrendChart).props("groups");
    expect(Array.isArray(before)).toBe(true);
    // 无关状态变化触发父级重渲染：不得生成新数组（否则图表被无谓重建）
    state(w)["showSourceDetails"] = true;
    await nextTick();
    const after = w.findComponent(TrendChart).props("groups");
    expect(after).toBe(before);
    w.unmount();
  });
});

// UX08：空状态标题对齐既有字阶（卡片级结论 17px/600/1.3/-0.01em）。
describe("Dashboard 空状态字阶（UX08）", () => {
  it("empty_title_uses_card_level_scale", () => {
    const block = /\.empty-title\s*\{([^}]*)\}/.exec(dashboardSource);
    expect(block, "必须存在 .empty-title 规则").not.toBeNull();
    const body = block![1];
    expect(body).toContain("font-size: 17px");
    expect(body).toContain("font-weight: 600");
    // 非标字阶（15px / 650）不得残留
    expect(body).not.toContain("15px");
    expect(body).not.toContain("650");
  });
});

// ── RC02：恢复游标隔离与过期重试（2026-10-08 复核） ──
// 复核缺陷：磁盘恢复的旧游标缺少"当前首页成功"门槛；过期错误条的"重试"
// 复用已完成的 beginPromise，继续请求同一过期 query（begin 次数不变）。
describe("Dashboard 恢复分页资格与过期恢复（RC02）", () => {
  function deferred<T>(): [Promise<T>, (v: T) => void] {
    let resolve!: (v: T) => void;
    const promise = new Promise<T>((r) => {
      resolve = r;
    });
    return [promise, resolve];
  }

  function row(ts: string, rid: string) {
    return {
      ts,
      record_id: rid,
      cursor: `${ts}T00:00:00.000Z|${rid}`,
      agent: "codex",
      model: "claude-sonnet-4-5",
      session_id: "s",
      project: "p",
      input: 1,
      output: 1,
      cache_write: 0,
      cache_read: 0,
      cost_usd: 0,
    };
  }

  /** 恢复用旧视图：与 snapshotPayload() 的筛选一致，1 行但 total 5（有余量）。 */
  function restoredPayload() {
    const p = snapshotPayload();
    return {
      ...p,
      events: {
        query_id: "q-old-session",
        pricing_revision: "rev-test",
        rows: [row("2026-10-04 08:00:00", "old")],
        total: 5,
        warnings: [],
      },
    };
  }

  function eventsCalls() {
    return invokeMock.mock.calls
      .filter((c) => c[0] === "query_events")
      .map((c) => c[1] as { queryId: string; before: string | null });
  }

  function beginCalls(): number {
    return invokeMock.mock.calls.filter((c) => c[0] === "query_begin").length;
  }

  function retryButtonFor(w: VueWrapper, noticeText: string) {
    const notice = w.findAll(".ts-notice").find((n) => n.text().includes(noticeText));
    return notice?.findAll("button").find((b) => b.text() === "重试");
  }

  it("restored_view_cannot_page_before_current_first_page_succeeds：恢复视图无 live 分页资格", async () => {
    // U04：恢复态要求偏好与快照一致（快照只是首帧兜底，不再改写偏好）。
    useMatchingPreferences();
    const newHandle = { ...queryInfo, queryId: "q-new-session" };
    // 新批次首页在被显式放行前一律拒绝（恢复后的批次刷新也可能发起首页）。
    let allowFirstPage = false;
    invokeMock.mockImplementation((cmd: string, args?: { before?: string | null }) => {
      if (cmd === "query_begin") return Promise.resolve(newHandle);
      if (cmd === "view_cache_load") return Promise.resolve(restoredPayload());
      if (cmd === "query_summary")
        return Promise.resolve({ ...summaryA, query_id: newHandle.queryId });
      if (cmd === "query_events") {
        if (!args?.before && !allowFirstPage) return Promise.reject(new Error("first page down"));
        return Promise.resolve({
          query_id: "q-new-session",
          pricing_revision: "rev-test",
          rows: [row("2026-10-06 10:00:00", "a"), row("2026-10-06 09:00:00", "b")],
          total: 5,
          warnings: [],
        });
      }
      if (cmd === "source_status") return Promise.resolve([]);
      return Promise.resolve(null);
    });
    const w = mountDashboard();
    await flushPromises();
    // 旧数据保留（stale 展示），失败状态可见
    expect((state(w)["events"] as EventList).rows.map((r) => r.record_id)).toEqual(["old"]);
    expect(state(w)["eventsError"]).toBe("first page down");
    expect(state(w)["liveFirstPage"]).toBeNull();
    // 恢复期间按钮禁用并说明原因（不能点击无反馈）
    expect(state(w)["moreBlockedHint"]).toBe("刷新完成后可继续加载");

    // 触发加载更多：不得发出任何带旧 before 的 query_events
    (state(w)["loadMoreEvents"] as () => void)();
    await flushPromises();
    for (const c of eventsCalls()) {
      expect(c.before, "恢复视图的旧游标不得用于续页").toBeNull();
    }
    expect((state(w)["events"] as EventList).rows.map((r) => r.record_id)).toEqual(["old"]);

    // 新首页成功后才可用它的末行游标分页
    allowFirstPage = true;
    (state(w)["retryAfterFailure"] as (s: string) => void)("events");
    await flushPromises();
    expect((state(w)["events"] as EventList).rows.map((r) => r.record_id)).toEqual(["a", "b"]);
    expect(state(w)["liveFirstPage"]).not.toBeNull();
    expect(state(w)["moreBlockedHint"]).toBeUndefined();

    (state(w)["loadMoreEvents"] as () => void)();
    await flushPromises();
    const last = eventsCalls().at(-1)!;
    expect(last.before, "续页必须用当前首页的末行游标").toBe("2026-10-06 09:00:00T00:00:00.000Z|b");
    w.unmount();
  });

  it("expired_retry_starts_one_query_for_summary_and_first_page：过期重试只建一个新批次", async () => {
    let beginSeq = 0;
    let eventsSeqN = 0;
    invokeMock.mockImplementation((cmd: string) => {
      if (cmd === "query_begin") {
        beginSeq += 1;
        return Promise.resolve({ ...queryInfo, queryId: `q-batch-${beginSeq}` });
      }
      if (cmd === "view_cache_load") return Promise.resolve(null);
      if (cmd === "query_summary")
        return Promise.resolve({ ...summaryA, query_id: `q-batch-${beginSeq}` });
      if (cmd === "query_events") {
        eventsSeqN += 1;
        if (eventsSeqN === 2) {
          // 追加页过期（会话被淘汰）
          return Promise.reject(new Error("query_expired: 查询会话不存在或已失效，请刷新重试"));
        }
        return Promise.resolve({
          query_id: `q-batch-${beginSeq}`,
          pricing_revision: "rev-test",
          rows: [row("2026-10-06 10:00:00", "a")],
          total: 2,
          warnings: [],
        });
      }
      if (cmd === "source_status") return Promise.resolve([]);
      return Promise.resolve(null);
    });
    const w = mountDashboard();
    await flushPromises();
    expect(beginCalls()).toBe(1);
    expect((state(w)["events"] as EventList).rows.length).toBe(1);

    // 加载更多 → 过期错误可见
    (state(w)["loadMoreEvents"] as () => void)();
    await flushPromises();
    expect(state(w)["eventsError"]).toContain("query_expired");
    expect(beginCalls()).toBe(1);

    // 点击明细错误条"重试"：严格只新增一次 begin，汇总与首页共享新会话
    const retry = retryButtonFor(w, "明细加载失败");
    expect(retry, "明细错误条必须有重试按钮").toBeDefined();
    await retry!.trigger("click");
    await flushPromises();
    expect(beginCalls(), "过期恢复必须只新增一次 query_begin").toBe(2);

    const after = eventsCalls().filter((c) => c.queryId === "q-batch-2");
    expect(after.length, "新会话必须重新取首页").toBeGreaterThanOrEqual(1);
    expect(after[0].before, "新批次首页不带旧 before").toBeNull();
    // 旧页不被追加到新批次
    expect((state(w)["events"] as EventList).rows.map((r) => r.record_id)).toEqual(["a"]);
    expect(state(w)["eventsError"]).toBeNull();
    // 汇总侧同样落在新会话上
    const summaryCalls = invokeMock.mock.calls.filter((c) => c[0] === "query_summary");
    expect((summaryCalls.at(-1)![1] as { queryId: string }).queryId).toBe("q-batch-2");
    w.unmount();
  });

  it("failed_begin_can_be_retried：begin 拒绝后重试不复用已失败 Promise", async () => {
    let beginSeq = 0;
    invokeMock.mockImplementation((cmd: string) => {
      if (cmd === "query_begin") {
        beginSeq += 1;
        if (beginSeq === 1) return Promise.reject(new Error("begin down"));
        return Promise.resolve({ ...queryInfo, queryId: "q-ok" });
      }
      if (cmd === "view_cache_load") return Promise.resolve(null);
      if (cmd === "query_summary") return Promise.resolve({ ...summaryA, query_id: "q-ok" });
      if (cmd === "query_events") {
        return Promise.resolve({
          query_id: "q-ok",
          pricing_revision: "rev-test",
          rows: [row("2026-10-06 10:00:00", "a")],
          total: 1,
          warnings: [],
        });
      }
      if (cmd === "source_status") return Promise.resolve([]);
      return Promise.resolve(null);
    });
    const w = mountDashboard();
    await flushPromises();
    expect(beginCalls()).toBe(1);
    expect(state(w)["summaryError"]).toBe("begin down");

    const retry = retryButtonFor(w, "汇总加载失败");
    expect(retry).toBeDefined();
    await retry!.trigger("click");
    await flushPromises();
    expect(beginCalls(), "重试必须真正重发 begin").toBe(2);
    expect(state(w)["report"]).not.toBeNull();
    expect(state(w)["summaryError"]).toBeNull();
    w.unmount();
  });

  it("late_expired_page_cannot_replace_refreshed_results：晚到的旧分页不覆盖新批次", async () => {
    const [latePage, resolveLatePage] = deferred<EventList>();
    let beginSeq = 0;
    let eventsSeqN = 0;
    invokeMock.mockImplementation((cmd: string) => {
      if (cmd === "query_begin") {
        beginSeq += 1;
        return Promise.resolve({ ...queryInfo, queryId: `q-batch-${beginSeq}` });
      }
      if (cmd === "view_cache_load") return Promise.resolve(null);
      if (cmd === "query_summary")
        return Promise.resolve({ ...summaryA, query_id: `q-batch-${beginSeq}` });
      if (cmd === "query_events") {
        eventsSeqN += 1;
        if (eventsSeqN === 2) return latePage; // 旧批次的追加页挂起
        return Promise.resolve({
          query_id: `q-batch-${beginSeq}`,
          pricing_revision: "rev-test",
          rows: [row("2026-10-06 10:00:00", eventsSeqN === 1 ? "first" : "fresh")],
          total: 2,
          warnings: [],
        });
      }
      if (cmd === "source_status") return Promise.resolve([]);
      return Promise.resolve(null);
    });
    const w = mountDashboard();
    await flushPromises();
    expect((state(w)["events"] as EventList).rows.map((r) => r.record_id)).toEqual(["first"]);

    // 旧批次追加页在途
    (state(w)["loadMoreEvents"] as () => void)();
    await flushPromises();

    // 用户刷新建立新批次并成功落地
    (state(w)["manualRefresh"] as () => void)();
    await flushPromises();
    expect((state(w)["events"] as EventList).rows.map((r) => r.record_id)).toEqual(["fresh"]);

    // 旧批次的过期分页晚到：不得追加、不得覆盖新批次结果
    resolveLatePage({
      query_id: "q-batch-1",
      pricing_revision: "rev-test",
      rows: [row("2026-10-01 00:00:00", "stale")],
      total: 2,
      warnings: [],
    });
    await flushPromises();
    expect((state(w)["events"] as EventList).rows.map((r) => r.record_id)).toEqual(["fresh"]);
    w.unmount();
  });
});

// ── AP06：来源检测的失败可见性、可重试与刷新重查 ──
// 复核缺陷：`void loadSources()` 没有 catch——source_status 拒绝会成为未处理
// Promise，界面既没有错误也没有重试；且来源状态只在挂载时读一次，用户把
// 目录修好后点"刷新"，旧 missing/empty 通知仍然挂着。
describe("Dashboard 来源检测失败（AP06）", () => {
  function statusProbe(): { reasons: unknown[]; stop: () => void } {
    const reasons: unknown[] = [];
    const onNode = (r: unknown): void => {
      reasons.push(r);
    };
    const proc = (
      globalThis as unknown as {
        process?: {
          on: (e: string, cb: (r: unknown) => void) => void;
          off: (e: string, cb: (r: unknown) => void) => void;
        };
      }
    ).process;
    proc?.on("unhandledRejection", onNode);
    return {
      reasons,
      stop: () => proc?.off("unhandledRejection", onNode),
    };
  }

  async function settle(): Promise<void> {
    await flushPromises();
    await new Promise((r) => setTimeout(r, 0));
    await flushPromises();
  }

  function retryIn(w: VueWrapper, noticeText: string) {
    const notice = w.findAll(".ts-notice").find((n) => n.text().includes(noticeText));
    return notice?.findAll("button").find((b) => b.text().includes("重试"));
  }

  const readyClaude = {
    agent: "claude-code",
    dir: "C:/claude",
    enabled: true,
    exists: true,
    files: 3,
    state: "ready",
  };
  const missingCodex = {
    agent: "codex",
    dir: "C:/codex",
    enabled: true,
    exists: false,
    files: 0,
    state: "missing",
  };

  it("source_status_failure_is_visible_and_retryable：失败可见可重试且不产生未处理拒绝", async () => {
    const probe = statusProbe();
    let statusCalls = 0;
    invokeMock.mockImplementation((cmd: string) => {
      if (cmd === "query_begin") return Promise.resolve(queryInfo);
      if (cmd === "view_cache_load") return Promise.resolve(null);
      if (cmd === "query_summary") return Promise.resolve(summaryA);
      if (cmd === "query_events") return Promise.resolve(events);
      if (cmd === "source_status") {
        statusCalls += 1;
        return statusCalls === 1
          ? Promise.reject(new Error("设置解析失败: settings.toml"))
          : Promise.resolve([readyClaude]);
      }
      return Promise.resolve(null);
    });
    const w = mountDashboard();
    await settle();
    expect(probe.reasons, "source_status 拒绝不得成为未处理 rejection").toEqual([]);
    probe.stop();

    expect(w.text()).toContain("来源目录检测失败");
    expect(w.text()).toContain("设置解析失败: settings.toml");
    // 来源检测失败不得动已成功的汇总数据
    expect(state(w)["report"], "汇总结果必须保留").toBeTruthy();

    const retry = retryIn(w, "来源目录检测失败");
    expect(retry, "错误条必须有重试入口").toBeDefined();
    await retry!.trigger("click");
    await settle();
    expect(statusCalls).toBe(2);
    expect(state(w)["sourceError"], "重试成功后错误必须消失").toBeNull();
    expect((state(w)["sourceStatus"] as unknown[]).length).toBe(1);
    expect(w.text()).not.toContain("来源目录检测失败");
    w.unmount();
  });

  it("manual_refresh_rechecks_source_status：目录修复后刷新使旧通知消失", async () => {
    let statusCalls = 0;
    invokeMock.mockImplementation((cmd: string) => {
      if (cmd === "query_begin") return Promise.resolve(queryInfo);
      if (cmd === "view_cache_load") return Promise.resolve(null);
      if (cmd === "query_summary") return Promise.resolve(summaryA);
      if (cmd === "query_events") return Promise.resolve(events);
      if (cmd === "source_status") {
        statusCalls += 1;
        return Promise.resolve(statusCalls === 1 ? [missingCodex] : [readyClaude]);
      }
      return Promise.resolve(null);
    });
    const w = mountDashboard();
    await flushPromises();
    expect(w.text()).toContain("数据目录不存在");

    const refresh = w.findAll("button").find((b) => b.text().trim() === "刷新");
    expect(refresh).toBeDefined();
    await refresh!.trigger("click");
    await flushPromises();
    expect(statusCalls, "手动刷新必须重查来源状态").toBe(2);
    expect(w.text(), "目录恢复后旧通知必须消失").not.toContain("数据目录不存在");
    w.unmount();
  });

  it("failed_status_read_marks_previous_state_stale：读取失败不把旧状态标为最新", async () => {
    let statusCalls = 0;
    invokeMock.mockImplementation((cmd: string) => {
      if (cmd === "query_begin") return Promise.resolve(queryInfo);
      if (cmd === "view_cache_load") return Promise.resolve(null);
      if (cmd === "query_summary") return Promise.resolve(summaryA);
      if (cmd === "query_events") return Promise.resolve(events);
      if (cmd === "source_status") {
        statusCalls += 1;
        return statusCalls === 1
          ? Promise.resolve([missingCodex])
          : Promise.reject(new Error("读取超时"));
      }
      return Promise.resolve(null);
    });
    const w = mountDashboard();
    await flushPromises();
    expect(w.text()).toContain("数据目录不存在");

    const refresh = w.findAll("button").find((b) => b.text().trim() === "刷新")!;
    await refresh.trigger("click");
    await flushPromises();
    expect(w.text()).toContain("来源目录检测失败");
    expect(w.text(), "必须标注旧状态可能过期，而不是当作最新").toContain("可能已过期");
    expect(w.text()).toContain("读取超时");
    w.unmount();
  });
});

// ── U04：切页保留（KeepAlive 实例保留、隐藏期间合并、回到页面只发一批） ──
describe("Dashboard 切页保留（U04）", () => {
  function mountKeepAliveHost(): {
    w: VueWrapper;
    setPage: (p: "summary" | "settings") => void;
    bumpRefreshKey: () => void;
  } {
    const page = ref<"summary" | "settings">("summary");
    const refreshKey = ref(0);
    const Host = defineComponent({
      render: () =>
        h(KeepAlive, null, {
          default: () =>
            page.value === "summary"
              ? h(Dashboard, { refreshKey: refreshKey.value })
              : h("div", { class: "stub-other" }, "设置"),
        }),
    });
    const w = mount(Host, {
      global: {
        stubs: {
          SummaryCards: true,
          UsageTable: true,
          TrendChart: true,
          EventTable: true,
          AgentIcon: true,
          DateRangeSelect: true,
        },
      },
    });
    return {
      w,
      setPage: (p: "summary" | "settings"): void => {
        page.value = p;
      },
      bumpRefreshKey: (): void => {
        refreshKey.value += 1;
      },
    };
  }

  function beginCalls(): number {
    return invokeMock.mock.calls.filter((c) => c[0] === "query_begin").length;
  }

  it("keepalive_preserves_filters_and_coalesces_hidden_refresh：筛选/下钻保留，隐藏触发合并为一批", async () => {
    mockOk();
    const { w, setPage, bumpRefreshKey } = mountKeepAliveHost();
    await flushPromises();
    const dash = (): Record<string, unknown> =>
      w.findComponent(Dashboard).vm as unknown as Record<string, unknown>;
    const beginsAfterLoad = beginCalls();
    expect(dash()["report"] as SummaryReport | null).not.toBeNull();

    // 用户筛选 + 下钻
    dash()["agent"] = "claude";
    await nextTick();
    await flushPromises();
    (dash()["onSummaryRowClick"] as (k: string) => void)("2026-10-01");
    await nextTick();
    await flushPromises();
    const beginsAfterDrill = beginCalls();
    expect(beginsAfterDrill).toBeGreaterThan(beginsAfterLoad);

    // 切到设置再回来：无待刷新标记 → 不发查询，筛选与下钻保留
    setPage("settings");
    await nextTick();
    await flushPromises();
    expect(w.find(".stub-other").exists()).toBe(true);
    setPage("summary");
    await nextTick();
    await flushPromises();
    expect(beginCalls(), "无待刷新标记时不发查询").toBe(beginsAfterDrill);
    expect(dash()["agent"]).toBe("claude");
    expect((dash()["drill"] as { key: string } | null)?.key).toBe("2026-10-01");

    // 隐藏期间的多次触发（自动刷新入口 ×2 + usage-updated ×1 + refreshKey ×1）：
    // 只置标记
    const requestAutoRefresh = dash()["requestAutoRefresh"] as () => void;
    const notifyUsageUpdated = dash()["notifyUsageUpdated"] as (g: number) => void;
    setPage("settings");
    await nextTick();
    await flushPromises();
    requestAutoRefresh();
    requestAutoRefresh();
    notifyUsageUpdated(9);
    bumpRefreshKey();
    await nextTick();
    await flushPromises();
    expect(beginCalls(), "隐藏期间不发查询").toBe(beginsAfterDrill);

    // 回到页面：只发一批，筛选与下钻仍保留
    setPage("summary");
    await nextTick();
    await flushPromises();
    expect(beginCalls(), "回到页面只发一批").toBe(beginsAfterDrill + 1);
    expect(dash()["agent"]).toBe("claude");
    expect((dash()["drill"] as { key: string } | null)?.key).toBe("2026-10-01");
    expect(dash()["pendingRefresh"], "标记已消费").toBe(false);
    w.unmount();
  });
});

// ── U06：自动读取的状态与按钮（更新时间胶囊 / 刷新按钮 / 翻页保护提示） ──
describe("Dashboard 自动读取状态（U06）", () => {
  function eventRow(rid: string) {
    return {
      ts: "2026-10-02 10:00:00",
      record_id: rid,
      cursor: `2026-10-02T10:00:00.000Z|${rid}`,
      agent: "codex",
      model: "m",
      session_id: "s",
      project: "p",
      input: 1,
      output: 1,
      cache_write: 0,
      cache_read: 0,
      cost_usd: 0,
    };
  }

  function mockWithAsOf(asOf: string): void {
    invokeMock.mockImplementation((cmd: string) => {
      if (cmd === "query_begin") return Promise.resolve({ ...queryInfo, asOf });
      if (cmd === "view_cache_load") return Promise.resolve(null);
      if (cmd === "query_summary") return Promise.resolve(summaryA);
      if (cmd === "query_events") return Promise.resolve(events);
      if (cmd === "source_status") return Promise.resolve([]);
      if (cmd === "collection_status") return Promise.resolve(collectionStatusOk());
      return Promise.resolve(null);
    });
  }

  it("状态胶囊显示本次查询的 as_of（按统计时区）", async () => {
    mockWithAsOf("2026-10-05T22:34:56+08:00");
    const w = mountDashboard();
    await flushPromises();
    const pill = w.find(".page-head .ts-status-pill");
    expect(pill.text()).toBe("已更新");
    expect(pill.classes()).toContain("ts-pill-success");
    expect(pill.attributes("title"), "悬停提示随读取间隔设置").toBe(
      "每 5 分钟自动读取；无新用量时保持统计不变",
    );
    w.unmount();
  });

  it("as_of 按统计时区换算：UTC 下显示同一时刻的 UTC 时间", async () => {
    invokeMock.mockImplementation((cmd: string) => {
      if (cmd === "settings_get") return Promise.resolve({ timezone: "UTC" });
      if (cmd === "query_begin") return Promise.resolve({ ...queryInfo, timezone: "UTC" });
      if (cmd === "view_cache_load") return Promise.resolve(null);
      if (cmd === "query_summary") return Promise.resolve({ ...summaryA, timezone: "UTC" });
      if (cmd === "query_events") return Promise.resolve(events);
      if (cmd === "source_status") return Promise.resolve([]);
      if (cmd === "collection_status") return Promise.resolve(collectionStatusOk());
      return Promise.resolve(null);
    });
    const { initTimezone } = await import("../composables/timezone");
    await initTimezone();
    const w = mountDashboard();
    await flushPromises();
    expect(useTimezone().tz.value).toBe("UTC");
    expect(w.find(".page-head .ts-status-pill").text()).toBe("已更新");
    w.unmount();
  });

  it("读取间隔设置变化后悬停提示跟随（5 秒）", async () => {
    adoptCollectInterval(5);
    mockWithAsOf("2026-10-05T09:05:00+08:00");
    const w = mountDashboard();
    await flushPromises();
    const pill = w.find(".page-head .ts-status-pill");
    expect(pill.text()).toBe("已更新");
    expect(pill.attributes("title")).toBe("每 5 秒自动读取；无新用量时保持统计不变");
    w.unmount();
  });

  it("刷新按钮带装饰性图标与文字标签，刷新中显示加载态并禁用", async () => {
    mockOk();
    const w = mountDashboard();
    await flushPromises();
    const btn = w.findAll("button").find((b) => b.text() === "刷新")!;
    expect(btn, "保留文字标签与可访问名称").toBeDefined();
    expect(btn.find("svg[aria-hidden='true']").exists(), "刷新图标是装饰图形").toBe(true);
    expect(btn.attributes("disabled")).toBeUndefined();

    // 手动刷新：汇总挂起 → 加载态 + 禁用
    let release!: (v: SummaryReport) => void;
    invokeMock.mockImplementation((cmd: string) => {
      if (cmd === "query_begin") return Promise.resolve(queryInfo);
      if (cmd === "view_cache_load") return Promise.resolve(null);
      if (cmd === "query_summary") return new Promise<SummaryReport>((r) => (release = r));
      if (cmd === "query_events") return Promise.resolve(events);
      if (cmd === "source_status") return Promise.resolve([]);
      return Promise.resolve(null);
    });
    await btn.trigger("click");
    await flushPromises();
    expect(btn.classes(), "刷新中显示加载态").toContain("n-button--loading");
    expect(btn.attributes("disabled"), "刷新中禁用").toBeDefined();
    release(summaryA);
    await flushPromises();
    expect(btn.classes()).not.toContain("n-button--loading");
    expect(btn.attributes("disabled")).toBeUndefined();
    w.unmount();
  });

  it("翻页保护：自动刷新改为「有新数据 · 刷新」提示按钮，点击等同手动刷新", async () => {
    invokeMock.mockImplementation((cmd: string, args?: Record<string, unknown>) => {
      if (cmd === "query_begin") return Promise.resolve(queryInfo);
      if (cmd === "view_cache_load") return Promise.resolve(null);
      if (cmd === "query_summary") return Promise.resolve(summaryA);
      if (cmd === "source_status") return Promise.resolve([]);
      if (cmd === "query_events") {
        const rows = args?.before ? [eventRow("p2")] : [eventRow("p1")];
        return Promise.resolve({
          query_id: "q-test-a",
          pricing_revision: "rev-test",
          rows,
          total: 3,
          warnings: [],
        });
      }
      return Promise.resolve(null);
    });
    const w = mountDashboard();
    await flushPromises();
    (state(w)["loadMoreEvents"] as () => void)();
    await flushPromises();
    expect(
      (state(w)["events"] as EventList).rows.map((r) => r.record_id),
      "已加载更多",
    ).toEqual(["p1", "p2"]);

    (state(w)["notifyUsageUpdated"] as (g: number) => void)(7);
    await flushPromises();
    const hint = w.findAll("button").find((b) => b.text() === "有新数据 · 刷新");
    expect(hint, "翻页后改为提示按钮").toBeDefined();
    const beginsBefore = invokeMock.mock.calls.filter((c) => c[0] === "query_begin").length;

    await hint!.trigger("click");
    await flushPromises();
    const begins = invokeMock.mock.calls.filter((c) => c[0] === "query_begin");
    expect(begins.length).toBe(beginsBefore + 1);
    expect(begins.at(-1)![1]).toMatchObject({ collect: true, trigger: "manual" });
    expect(w.findAll("button").some((b) => b.text() === "有新数据 · 刷新")).toBe(false);
    w.unmount();
  });
});

// ── v0.9.4 升级回归：v21 视图快照拒读 ────────────────────────────────
// v0.9.3 与 v0.9.4 的前端快照格式版本同为 21：升级后 loadViewCache 会把
// v0.9.3 的聚合与明细当首帧恢复——两行同名 Claude Fable 5.2（跨渠道别名
// 未合并）与空的 CCS 明细（当时日汇总下钻 0 行）；首次查询失败时旧结果还会
// 继续作为缓存展示。快照版本升到 22 后 v21 一律忽略，由首次正常查询从现有
// 历史库重建；筛选偏好与时区独立保存，不受拒读影响。
const FABLE_LABEL = "Claude Fable 5.2";
const OPUS_LABEL = "Claude Opus 4.7";
const CCS_DRILL = { type: "model", key: "claudeopus47", label: OPUS_LABEL };

function labelled(key: string, input: number, label: string, requests: number): Group {
  return { ...group(key, input), label, requests };
}

/// v0.9.3 形状：同一模型的两个渠道身份各一行，展示名相同。
const splitFableReport: SummaryReport = {
  ...summaryA,
  by: "model",
  groups: [
    labelled("anthropic/claudefable52", 2000, FABLE_LABEL, 2),
    labelled("claudefable52", 3000, FABLE_LABEL, 3),
    labelled("claudeopus47", 50000000, OPUS_LABEL, 234),
  ],
  totals: group("合计", 50005000),
};

/// v0.9.4 形状：别名合并后 Fable 只有一行（requests = 两侧之和）。
const mergedFableReport: SummaryReport = {
  ...splitFableReport,
  groups: [
    labelled("anthropic/claudefable52", 5000, FABLE_LABEL, 5),
    labelled("claudeopus47", 50000000, OPUS_LABEL, 234),
  ],
};

function ccsDayRow(day: string, requests: number, input: number, cost: number): EventRow {
  return {
    ts: day,
    record_id: "",
    cursor: `rollup|${day}|claudeopus47`,
    agent: "claude-code",
    model: "claude-opus-4-7",
    session_id: "",
    project: "",
    input,
    output: 0,
    cache_write: 0,
    cache_read: 0,
    cost_usd: cost,
    rollup: {
      day,
      source_tz: "Asia/Shanghai",
      source: "ccs",
      requests,
      label: OPUS_LABEL,
      models: ["claude-opus-4-7"],
      cost_usd: cost,
      total_cost_usd: cost,
      source_cost_usd: null,
      source_cost_state: "absent",
      cost_detail: "rollup_only",
      unknown_pricing: false,
      unknown_reason: null,
      unknown_tokens: { input: 0, output: 0, cache_write: 0, cache_read: 0 },
      cost_partially_unknown: false,
      has_estimated_cost: true,
      cache_write_split_estimated: false,
      cache_price_zero_estimated: false,
    },
  };
}

/// v0.9.4 的 CCS 模型下钻：两条日汇总行（日降序）。
const ccsDayEvents: EventList = {
  ...events,
  rows: [ccsDayRow("2026-05-29", 11, 100000, 1.25), ccsDayRow("2026-05-28", 223, 50000000, 42.5)],
  total: 2,
};

/// v0.9.3 留下的快照：格式版本 21、两行同名 Fable、空的 CCS 明细。
function v21Payload() {
  return {
    v: 21,
    saved_at: "2026-11-18T00:00:00Z",
    filters: { by: "model", agent: "claude", preset: null, drill: CCS_DRILL },
    rollups_mode: "auto",
    report: splitFableReport,
    events: { ...events, rows: [], total: 0 },
  };
}

/// 偏好与时区都与该快照匹配（时区 = 默认 Asia/Shanghai，report 同值）。
function useUpgradePreferences(): void {
  localStorage.setItem(
    VIEW_FILTERS_KEY,
    JSON.stringify({
      modelKeyVersion: MODEL_KEY_VERSION,
      by: "model",
      agent: "claude",
      preset: null,
      rollupsMode: "auto",
      drill: CCS_DRILL,
    }),
  );
}

function fableRows(report: SummaryReport | null): Group[] {
  return (report?.groups ?? []).filter((g) => g.label === FABLE_LABEL);
}

describe("Dashboard v0.9.4 升级（v21 视图快照拒读）", () => {
  it("v21_snapshot_not_restored：偏好与时区都匹配，v21 的两行 Fable 与空 CCS 明细仍不得当首帧", async () => {
    useUpgradePreferences();
    let resolveSummary!: (v: SummaryReport) => void;
    let resolveEvents!: (v: EventList) => void;
    invokeMock.mockImplementation((cmd: string) => {
      if (cmd === "query_begin") return Promise.resolve(queryInfo);
      if (cmd === "view_cache_load") return Promise.resolve(v21Payload());
      // 挂起首次查询：首屏只可能来自快照。
      if (cmd === "query_summary") return new Promise((r) => (resolveSummary = r));
      if (cmd === "query_events") return new Promise((r) => (resolveEvents = r));
      if (cmd === "source_status") return Promise.resolve([]);
      return Promise.resolve(null);
    });
    const w = mountDashboard();
    await flushPromises();
    expect(state(w)["report"], "v21 的两行同名 Fable 不得恢复为首帧").toBeNull();
    expect(state(w)["events"], "v21 的空 CCS 明细不得恢复").toBeNull();
    expect(state(w)["stale"]).toBe(false);
    expect(w.text()).not.toContain("缓存数据");
    // 独立保存的偏好照常生效：拒读快照不等于丢偏好。
    expect(state(w)["by"]).toBe("model");
    expect(state(w)["agent"]).toBe("claude");
    expect((state(w)["drill"] as { key: string }).key).toBe("claudeopus47");
    // 首次正常查询落地后才是 v0.9.4 的结果。
    resolveSummary(mergedFableReport);
    resolveEvents(ccsDayEvents);
    await flushPromises();
    expect(fableRows(state(w)["report"] as SummaryReport).length).toBe(1);
    expect((state(w)["events"] as EventList).rows.length).toBe(2);
    w.unmount();
  });

  it("v21_snapshot_not_shown_on_first_query_failure：首次查询失败只提示刷新失败，不回显旧结果", async () => {
    useUpgradePreferences();
    invokeMock.mockImplementation((cmd: string) => {
      if (cmd === "query_begin") return Promise.resolve(queryInfo);
      if (cmd === "view_cache_load") return Promise.resolve(v21Payload());
      if (cmd === "query_summary") return Promise.reject(new Error("net down"));
      if (cmd === "query_events") return Promise.reject(new Error("net down"));
      if (cmd === "collection_status") return Promise.resolve(collectionStatusOk());
      if (cmd === "source_status") return Promise.resolve([]);
      return Promise.resolve(null);
    });
    const w = mountDashboard();
    await flushPromises();
    const pill = w.find(".page-head .ts-status-pill");
    expect(pill.classes()).toContain("ts-pill-warning");
    expect(pill.text()).toContain("刷新失败");
    expect(w.text()).toContain("net down");
    expect(state(w)["report"], "失败时不得回显 v21 的两行 Fable").toBeNull();
    expect(state(w)["events"], "失败时不得回显 v21 的空 CCS 明细").toBeNull();
    expect(state(w)["stale"]).toBe(false);
    expect(w.text()).not.toContain("缓存数据");
    await snapshotQueueIdle();
    const saves = invokeMock.mock.calls.filter((c) => c[0] === "view_cache_save");
    expect(saves.length, "失败不落盘").toBe(0);
    w.unmount();
  });

  it("upgraded_query_merges_fable_and_shows_ccs_days：新查询合并 Fable、CCS 下钻两条日行，落盘当前快照", async () => {
    useUpgradePreferences();
    invokeMock.mockImplementation((cmd: string) => {
      if (cmd === "query_begin") return Promise.resolve(queryInfo);
      if (cmd === "view_cache_load") return Promise.resolve(v21Payload());
      if (cmd === "query_summary") return Promise.resolve(mergedFableReport);
      if (cmd === "query_events") return Promise.resolve(ccsDayEvents);
      if (cmd === "collection_status") return Promise.resolve(collectionStatusOk());
      if (cmd === "source_status") return Promise.resolve([]);
      return Promise.resolve(null);
    });
    const w = mountDashboard();
    await flushPromises();
    await nextTick();
    await snapshotQueueIdle();
    const fable = fableRows(state(w)["report"] as SummaryReport);
    expect(fable.length, "跨渠道别名合并为一行").toBe(1);
    expect(fable[0].key).toBe("anthropic/claudefable52");
    expect(fable[0].requests).toBe(5);
    const list = state(w)["events"] as EventList;
    expect(list.rows.map((r) => r.rollup?.day)).toEqual(["2026-05-29", "2026-05-28"]);
    expect(list.rows.map((r) => r.rollup?.requests)).toEqual([11, 223]);
    expect(state(w)["stale"]).toBe(false);
    const saves = invokeMock.mock.calls.filter((c) => c[0] === "view_cache_save");
    const saved = (
      saves.at(-1)![1] as { value: { v: number; report: SummaryReport; events: EventList } }
    ).value;
    expect(saved.v, "新快照必须使用当前视图版本").toBe(SNAPSHOT_VERSION);
    expect(fableRows(saved.report).length).toBe(1);
    expect(saved.events.rows.length).toBe(2);
    w.unmount();
  });

  it("current_snapshot_still_restores_first_frame：当前版本偏好匹配时可恢复，后台查询成功后由新结果替换", async () => {
    useUpgradePreferences();
    const cached = {
      ...v21Payload(),
      v: SNAPSHOT_VERSION,
      report: mergedFableReport,
      events: ccsDayEvents,
    };
    const newer: SummaryReport = {
      ...mergedFableReport,
      groups: [
        labelled("anthropic/claudefable52", 7000, FABLE_LABEL, 7),
        labelled("claudeopus47", 50000000, OPUS_LABEL, 234),
      ],
    };
    let resolveSummary!: (v: SummaryReport) => void;
    let resolveEvents!: (v: EventList) => void;
    invokeMock.mockImplementation((cmd: string) => {
      if (cmd === "query_begin") return Promise.resolve(queryInfo);
      if (cmd === "view_cache_load") return Promise.resolve(cached);
      if (cmd === "query_summary") return new Promise((r) => (resolveSummary = r));
      if (cmd === "query_events") return new Promise((r) => (resolveEvents = r));
      if (cmd === "source_status") return Promise.resolve([]);
      return Promise.resolve(null);
    });
    const w = mountDashboard();
    await flushPromises();
    expect(state(w)["stale"], "当前版本 + 偏好匹配 → 首帧恢复").toBe(true);
    expect(w.text()).toContain("缓存数据");
    expect(fableRows(state(w)["report"] as SummaryReport)[0].requests).toBe(5);
    expect((state(w)["events"] as EventList).rows.length).toBe(2);
    resolveSummary(newer);
    resolveEvents({
      ...ccsDayEvents,
      rows: [...ccsDayEvents.rows, ccsDayRow("2026-05-27", 30, 300000, 3.5)],
      total: 3,
    });
    await flushPromises();
    expect(state(w)["stale"], "新结果落地后过期标记清除").toBe(false);
    expect(w.text()).not.toContain("缓存数据");
    expect(fableRows(state(w)["report"] as SummaryReport)[0].requests, "由新结果替换").toBe(7);
    expect((state(w)["events"] as EventList).rows.length).toBe(3);
    w.unmount();
  });
});

it.each([false, true])(
  "v22 的拆分 Hy3 快照不能恢复；首次查询失败=$0，筛选仍保留",
  async (fails) => {
    const drill = { type: "model", key: "tencent/hy3:free", label: "Hy3" };
    const filters = { by: "model", agent: "all", preset: null, drill };
    localStorage.setItem(
      VIEW_FILTERS_KEY,
      JSON.stringify({ ...filters, rollupsMode: "auto", modelKeyVersion: MODEL_KEY_VERSION }),
    );
    const split: SummaryReport = {
      ...summaryA,
      by: "model",
      groups: [labelled("hy3", 1000, "Hy3", 1), labelled("tencent/hy3:free", 3000, "Hy3", 3)],
    };
    const merged: SummaryReport = { ...split, groups: [labelled("tencent/hy3", 4000, "Hy3", 4)] };
    let resolveSummary!: (v: SummaryReport) => void;
    let resolveEvents!: (v: EventList) => void;
    invokeMock.mockImplementation((cmd: string) => {
      if (cmd === "query_begin") return Promise.resolve(queryInfo);
      if (cmd === "view_cache_load")
        return Promise.resolve({
          v: 22,
          saved_at: "2026-11-20T00:00:00Z",
          filters,
          rollups_mode: "auto",
          report: split,
          events,
        });
      if (cmd === "query_summary")
        return fails
          ? Promise.reject(new Error("fixture offline"))
          : new Promise((resolve) => (resolveSummary = resolve));
      if (cmd === "query_events")
        return fails
          ? Promise.reject(new Error("fixture offline"))
          : new Promise((resolve) => (resolveEvents = resolve));
      if (cmd === "source_status") return Promise.resolve([]);
      return Promise.resolve(null);
    });
    const w = mountDashboard();
    await flushPromises();
    expect(state(w)["report"]).toBeNull();
    expect(state(w)["events"]).toBeNull();
    expect(state(w)["stale"]).toBe(false);
    expect(state(w)["drill"]).toEqual(drill);
    expect(state(w)["by"]).toBe("model");

    if (fails) {
      expect(w.text()).toContain("刷新失败");
      expect(w.text()).not.toContain("缓存数据");
      await snapshotQueueIdle();
      expect(invokeMock.mock.calls.filter((c) => c[0] === "view_cache_save")).toHaveLength(0);
      w.unmount();
      return;
    }

    resolveSummary(merged);
    resolveEvents(events);
    await flushPromises();
    await snapshotQueueIdle();
    expect((state(w)["report"] as SummaryReport).groups).toEqual(merged.groups);
    const save = invokeMock.mock.calls.filter((c) => c[0] === "view_cache_save").at(-1);
    expect(save?.[1]).toMatchObject({ value: { v: SNAPSHOT_VERSION, report: merged } });
    w.unmount();
  },
);

// ── v0.9.9 升级：v24 快照里的旧裸 ID 标签不得成为首屏 ─────────────────
// v0.9.8 的聚合行显示原始裸 ID；v0.9.9 起由随包规范目录给出正式名。
// v24 快照的标签不再可信：拒读后由首次成功查询重建，筛选偏好独立保留。
const V24_OLD_LABEL = "deepseek-v4-flash";
const V24_NEW_LABEL = "DeepSeek V4 Flash";

function v24Report(label: string): SummaryReport {
  return {
    ...summaryA,
    by: "model",
    groups: [labelled("deepseek-v4-flash", 1000, label, 7)],
    totals: group("合计", 1000),
  };
}

function v24Payload(): Record<string, unknown> {
  return {
    v: 24,
    saved_at: "2026-11-24T22:34:00Z",
    filters: { by: "model", agent: "claude", preset: { kind: "days", days: 7 }, drill: null },
    rollups_mode: "auto",
    report: v24Report(V24_OLD_LABEL),
    events,
  };
}

/// 偏好与时区（默认 Asia/Shanghai）都与该快照匹配；唯一失效原因是格式版本。
function useV24Preferences(): void {
  localStorage.setItem(
    VIEW_FILTERS_KEY,
    JSON.stringify({
      modelKeyVersion: MODEL_KEY_VERSION,
      by: "model",
      agent: "claude",
      preset: { kind: "days", days: 7 },
      rollupsMode: "auto",
      drill: null,
    }),
  );
}

describe("Dashboard v0.9.9 升级（v24 视图快照拒读）", () => {
  it("v24_snapshot_not_restored_on_first_frame：挂起首次查询时旧裸 ID 标签不得回显", async () => {
    useV24Preferences();
    let resolveSummary!: (v: SummaryReport) => void;
    let resolveEvents!: (v: EventList) => void;
    invokeMock.mockImplementation((cmd: string) => {
      if (cmd === "query_begin") return Promise.resolve(queryInfo);
      if (cmd === "view_cache_load") return Promise.resolve(v24Payload());
      // 挂起首次查询：首屏只可能来自快照。
      if (cmd === "query_summary") return new Promise((r) => (resolveSummary = r));
      if (cmd === "query_events") return new Promise((r) => (resolveEvents = r));
      if (cmd === "source_status") return Promise.resolve([]);
      return Promise.resolve(null);
    });
    const w = mountDashboard();
    await flushPromises();
    expect(state(w)["report"], "v24 的旧裸 ID 标签不得恢复为首帧").toBeNull();
    expect(state(w)["events"], "v24 的明细不得恢复为首帧").toBeNull();
    expect(state(w)["stale"]).toBe(false);
    expect(w.text()).not.toContain("缓存数据");
    expect(w.text()).not.toContain(V24_OLD_LABEL);
    // 拒读快照不等于丢偏好：来源/维度/预设/日粒度参与方式照常生效。
    expect(state(w)["by"]).toBe("model");
    expect(state(w)["agent"]).toBe("claude");
    expect(state(w)["preset"]).toEqual({ kind: "days", days: 7 });
    expect(state(w)["rollupsMode"]).toBe("auto");
    expect(state(w)["drill"]).toBeNull();

    resolveSummary(v24Report(V24_NEW_LABEL));
    resolveEvents(events);
    await flushPromises();
    await nextTick();
    await flushPromises();
    await snapshotQueueIdle();
    const report = state(w)["report"] as SummaryReport;
    expect(report.groups[0].label).toBe(V24_NEW_LABEL);
    expect(w.text()).not.toContain(V24_OLD_LABEL);
    expect(state(w)["stale"]).toBe(false);
    const save = invokeMock.mock.calls.filter((c) => c[0] === "view_cache_save").at(-1);
    const saved = (save?.[1] as { value: { v: number; report: SummaryReport; filters: unknown } })
      .value;
    expect(saved.v, "新快照必须使用当前视图版本").toBe(SNAPSHOT_VERSION);
    expect(saved.report.groups[0].label).toBe(V24_NEW_LABEL);
    expect(saved.filters).toEqual({
      by: "model",
      agent: "claude",
      preset: { kind: "days", days: 7 },
      drill: null,
    });
    w.unmount();
  });

  it("v24_snapshot_not_shown_on_first_query_failure：首次查询失败不回显旧标签", async () => {
    useV24Preferences();
    invokeMock.mockImplementation((cmd: string) => {
      if (cmd === "query_begin") return Promise.resolve(queryInfo);
      if (cmd === "view_cache_load") return Promise.resolve(v24Payload());
      if (cmd === "query_summary") return Promise.reject(new Error("net down"));
      if (cmd === "query_events") return Promise.reject(new Error("net down"));
      if (cmd === "collection_status") return Promise.resolve(collectionStatusOk());
      if (cmd === "source_status") return Promise.resolve([]);
      return Promise.resolve(null);
    });
    const w = mountDashboard();
    await flushPromises();
    expect(w.find(".page-head .ts-status-pill").text()).toContain("刷新失败");
    expect(state(w)["report"]).toBeNull();
    expect(state(w)["events"]).toBeNull();
    expect(state(w)["stale"]).toBe(false);
    expect(w.text()).not.toContain("缓存数据");
    expect(w.text()).not.toContain(V24_OLD_LABEL);
    await snapshotQueueIdle();
    expect(invokeMock.mock.calls.filter((c) => c[0] === "view_cache_save")).toHaveLength(0);
    w.unmount();
  });

  it.each([25, 26])(
    "旧 v%i 快照不恢复，首查重建为带稳定行标识与精确金额的 v27",
    async (oldVersion) => {
      useV24Preferences();
      const oldPayload = { ...v24Payload(), v: oldVersion };
      let resolveSummary!: (v: SummaryReport) => void;
      let resolveEvents!: (v: EventList) => void;
      invokeMock.mockImplementation((cmd: string) => {
        if (cmd === "query_begin") return Promise.resolve(queryInfo);
        if (cmd === "view_cache_load") return Promise.resolve(oldPayload);
        if (cmd === "query_summary") return new Promise((r) => (resolveSummary = r));
        if (cmd === "query_events") return new Promise((r) => (resolveEvents = r));
        if (cmd === "source_status") return Promise.resolve([]);
        return Promise.resolve(null);
      });
      const w = mountDashboard();
      await flushPromises();
      expect(state(w)["report"], "旧快照不得恢复为首帧").toBeNull();
      expect(state(w)["events"], "旧明细不得恢复为首帧").toBeNull();
      expect(state(w)["stale"]).toBe(false);

      resolveSummary(v24Report(V24_NEW_LABEL));
      resolveEvents({
        ...events,
        rows: [
          {
            ts: "2026-10-05 10:00:00",
            record_id: "rid-1",
            cursor: JSON.stringify({
              v: 2,
              qid: queryInfo.queryId,
              mfp: "m",
              dfp: "d",
              ts: "2026-10-05T02:00:00Z",
              rid: "rid-1",
              seq: 0,
            }),
            row_id: "event:1",
            agent: "claude-code",
            model: "deepseek-v4-flash",
            session_id: "s-1",
            project: "/workspace/app",
            input: 1000,
            output: 200,
            cache_write: 0,
            cache_read: 0,
            cost_usd: "0.010000000000000001",
          },
        ],
        total: 1,
      });
      await flushPromises();
      await nextTick();
      await flushPromises();
      await snapshotQueueIdle();
      const save = invokeMock.mock.calls.filter((c) => c[0] === "view_cache_save").at(-1);
      const saved = (save?.[1] as { value: { v: number; events: EventList } }).value;
      expect(saved.v).toBe(27);
      expect(saved.events.rows[0]?.row_id).toBe("event:1");
      expect(saved.events.rows[0]?.cost_usd).toBe("0.010000000000000001");
      w.unmount();
    },
  );
});
