// U04：汇总页查询状态归属（`useUsageQuery`）的行为回归。
//
// 这一层是"页面上同时显示的汇总与明细永远来自同一批次、同一 query_id"的
// 唯一实现点，因此下列断言全部针对**跨代拼接**与**可见性合并**：
// 1. 同一 query_id 内连续切换下钻，旧明细晚到被丢弃；
// 2. 分页响应晚于筛选变化到达时不拼接；
// 3. 局部重试只重发失败的一侧；
// 4. 快照不得与新数据混代保存；
// 5. 隐藏期间多次触发只合并成一批；
// 6. 无待刷新标记时不发查询、筛选与下钻保留；
// 7. 快照只在"偏好 + 时区"逐项相等时用于首帧展示。
//
// U06 追加（自动刷新调度）：`usage-updated` 触发 `collect:false` 自动批次、
// 批次在途收到更高代次后补发一批、rolling 与跨午夜的时钟检查、可见性/焦点
// 立即检查、隐藏时只置标记、翻页保护改为提示按钮、卸载取消监听与静默降级。
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { flushPromises, mount, type VueWrapper } from "@vue/test-utils";
import { defineComponent, h, nextTick } from "vue";

const invokeMock = vi.hoisted(() => vi.fn());
vi.mock("@tauri-apps/api/core", () => ({ invoke: invokeMock }));

/// U06：`usage-updated` 事件监听——测试直接持有注册的处理器并派发合成事件
/// （真实 Tauri 事件总线在测试环境不存在，这里只验证调度语义）。
const listenMock = vi.hoisted(() => vi.fn());
vi.mock("@tauri-apps/api/event", () => ({ listen: listenMock }));

import { useUsageQuery, type UsageQueryApi } from "./useUsageQuery";
import { applyLocale, localeRef } from "../lib/translate";
import { resetTimezoneForTests, useTimezone } from "./timezone";
import {
  resetSnapshotQueueForTests,
  snapshotQueueIdle,
  SNAPSHOT_VERSION,
} from "../lib/viewSnapshot";
import { MODEL_KEY_VERSION, VIEW_FILTERS_KEY } from "../lib/viewFilters";
import type { EventList, Group, SummaryReport } from "../types";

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

const reportA: SummaryReport = {
  query_id: "q-1",
  pricing_revision: "rev-1",
  timezone: "Asia/Shanghai",
  generated_at: "2026-10-05T00:00:00+08:00",
  sources: [],
  by: "day",
  groups: [group("2026-10-01", 10)],
  totals: group("合计", 10),
  warnings: [],
};

const reportB: SummaryReport = {
  ...reportA,
  groups: [group("2026-10-02", 99)],
  totals: group("合计", 99),
};

function eventRow(rid: string, ts = "2026-10-02 10:00:00") {
  return {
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
  };
}

function listOf(rows: string[], total = rows.length): EventList {
  return {
    query_id: "q-1",
    pricing_revision: "rev-1",
    rows: rows.map((rid) => eventRow(rid)),
    total,
    warnings: [],
  };
}

const emptyList: EventList = listOf([], 0);

const handle = {
  queryId: "q-1",
  generation: 1,
  pricingRevision: "rev-1",
  timezone: "Asia/Shanghai",
  asOf: "2026-10-05T00:00:00+08:00",
  range: null,
};

function okMock(overrides: Partial<Record<string, () => Promise<unknown>>> = {}): void {
  invokeMock.mockImplementation((cmd: string) => {
    if (overrides[cmd]) return overrides[cmd]!();
    if (cmd === "query_begin") return Promise.resolve(handle);
    if (cmd === "view_cache_load") return Promise.resolve(null);
    if (cmd === "query_summary") return Promise.resolve(reportA);
    if (cmd === "query_events") return Promise.resolve(emptyList);
    if (cmd === "source_status") return Promise.resolve([]);
    return Promise.resolve(null);
  });
}

let api: UsageQueryApi;
let goSettingsCalls = 0;

/// U06：已注册的 `usage-updated` 处理器与取消监听次数。
type UsageHandler = (ev: { payload?: { generation?: number } }) => void;
let usageHandlers: UsageHandler[] = [];
let unlistenCount = 0;

function emitUsageUpdated(generation: number): void {
  for (const h of [...usageHandlers]) h({ payload: { generation } });
}

/** 最近一次 `query_begin` 的参数。 */
function lastBegin(): Record<string, unknown> {
  return callsOf("query_begin").at(-1)![1] as Record<string, unknown>;
}

/** U06：写入筛选偏好（新实例启动时同步读取，决定"查什么"）。 */
function setPreferences(preset: unknown, drill: unknown = null): void {
  localStorage.setItem(
    VIEW_FILTERS_KEY,
    JSON.stringify({
      by: "model",
      agent: "codex",
      preset,
      rollupsMode: "auto",
      drill,
      modelKeyVersion: MODEL_KEY_VERSION,
    }),
  );
}

const Host = defineComponent({
  props: { refreshKey: { type: Number, default: 0 } },
  setup(props) {
    api = useUsageQuery({
      refreshKey: () => props.refreshKey,
      goSettings: () => {
        goSettingsCalls += 1;
      },
    });
    return () => h("div", "host");
  },
});

function mountHost(refreshKey = 0): VueWrapper {
  return mount(Host, { props: { refreshKey } });
}

function callsOf(cmd: string): unknown[][] {
  return invokeMock.mock.calls.filter((c) => c[0] === cmd);
}

function beginCalls(): number {
  return callsOf("query_begin").length;
}

function savePayloads(): { value: Record<string, unknown> }[] {
  return callsOf("view_cache_save").map((c) => c[1] as { value: Record<string, unknown> });
}

beforeEach(() => {
  invokeMock.mockReset();
  localStorage.clear();
  resetSnapshotQueueForTests();
  resetTimezoneForTests();
  goSettingsCalls = 0;
  // U06：事件监听默认成功注册，测试通过 emitUsageUpdated 派发。
  usageHandlers = [];
  unlistenCount = 0;
  listenMock.mockReset();
  listenMock.mockImplementation((event: string, handler: UsageHandler) => {
    if (event === "usage-updated") usageHandlers.push(handler);
    return Promise.resolve(() => {
      unlistenCount += 1;
    });
  });
});

describe("useUsageQuery 单一查询身份（U04）", () => {
  it("stale_drill_page_is_dropped_in_same_query_id：旧下钻明细晚到被丢弃，且不新建批次", async () => {
    const gates: ((v: EventList) => void)[] = [];
    okMock({
      query_events: () => new Promise<EventList>((r) => gates.push(r)),
    });
    const w = mountHost();
    await flushPromises();
    expect(gates.length, "首批明细已发出").toBe(1);

    api.drill.value = { type: "model", key: "m1" };
    await nextTick();
    await flushPromises();
    api.drill.value = { type: "model", key: "m2" };
    await nextTick();
    await flushPromises();
    expect(gates.length, "两次下钻各发一次明细").toBe(3);

    gates[2](listOf(["m2-row"]));
    await flushPromises();
    expect(api.events.value?.rows.map((r) => r.record_id)).toEqual(["m2-row"]);

    // 旧的两条明细晚到：不得覆盖当前下钻结果
    gates[1](listOf(["m1-row"]));
    gates[0](listOf(["all-row"]));
    await flushPromises();
    expect(api.events.value?.rows.map((r) => r.record_id)).toEqual(["m2-row"]);
    expect(beginCalls(), "下钻复用同一 query_id，不新建批次").toBe(1);
    w.unmount();
  });

  it("late_append_page_is_not_merged_after_filter_change：筛选变化后的旧追加页不被拼接", async () => {
    let appendGate: ((v: EventList) => void) | null = null;
    let eventsSeq = 0;
    invokeMock.mockImplementation((cmd: string, args?: Record<string, unknown>) => {
      if (cmd === "query_begin") return Promise.resolve(handle);
      if (cmd === "view_cache_load") return Promise.resolve(null);
      if (cmd === "query_summary") return Promise.resolve(reportA);
      if (cmd === "query_events") {
        eventsSeq += 1;
        if (eventsSeq === 2) return new Promise<EventList>((r) => (appendGate = r)); // 追加页挂起
        if (args?.before) return Promise.resolve(listOf(["appended"]));
        return Promise.resolve(listOf([eventsSeq === 1 ? "first" : "fresh"], 3));
      }
      if (cmd === "source_status") return Promise.resolve([]);
      return Promise.resolve(null);
    });
    const w = mountHost();
    await flushPromises();
    expect(api.events.value?.rows.map((r) => r.record_id)).toEqual(["first"]);
    expect(api.hasMore.value).toBe(true);

    api.loadMoreEvents();
    await flushPromises();

    // 筛选变化：新批次，明细回到第一页
    api.by.value = "model";
    await nextTick();
    await flushPromises();
    expect(api.events.value?.rows.map((r) => r.record_id)).toEqual(["fresh"]);

    // 旧批次的追加页晚到：不得追加、不得覆盖
    appendGate!(listOf(["appended"]));
    await flushPromises();
    expect(api.events.value?.rows.map((r) => r.record_id)).toEqual(["fresh"]);
    w.unmount();
  });

  it("filter_changes_reuse_committed_history_while_manual_refresh_collects", async () => {
    setPreferences({ kind: "days", days: 7 });
    okMock();
    const w = mountHost();
    await flushPromises();
    expect(lastBegin()).toMatchObject({ collect: true, trigger: "startup" });

    const before = beginCalls();
    api.by.value = "project";
    await nextTick();
    await flushPromises();
    expect(beginCalls()).toBe(before + 1);
    expect(lastBegin(), "筛选变化只读已提交历史").toMatchObject({
      by: "project",
      collect: false,
      trigger: "filter",
    });

    api.manualRefresh();
    await flushPromises();
    expect(lastBegin(), "显式刷新仍先采集").toMatchObject({
      collect: true,
      trigger: "manual",
    });
    w.unmount();
  });

  it("rapid_filter_changes_keep_only_latest_batch_and_never_collect", async () => {
    okMock();
    const w = mountHost();
    await flushPromises();
    const before = beginCalls();

    api.by.value = "project";
    await nextTick();
    await flushPromises();
    api.by.value = "agent";
    await nextTick();
    await flushPromises();
    api.agent.value = "claude";
    await nextTick();
    await flushPromises();

    expect(beginCalls()).toBe(before + 3);
    expect(lastBegin()).toMatchObject({
      by: "agent",
      agent: "claude",
      collect: false,
      trigger: "filter",
    });
    // 每个新批次都建新会话；旧响应由代次守卫丢弃（见 late_append 回归）。
    expect(api.loading.value).toBe(false);
    w.unmount();
  });

  it("in_flight_batch_coalesces_later_selections_into_one_pending_batch", async () => {
    // “一条在途，待执行只保留最后一次选择”：首批评 gate 住，门内的后续触发
    // 不得立即再发查询，只把最后的选择留给批次结算后执行。
    let releaseSummary!: (v: SummaryReport) => void;
    let releaseEvents!: (v: EventList) => void;
    let firstRound = true;
    okMock({
      query_summary: () => {
        if (!firstRound) return Promise.resolve({ ...reportA, query_id: handle.queryId });
        return new Promise<SummaryReport>((r) => (releaseSummary = r));
      },
      query_events: () => {
        if (!firstRound) return Promise.resolve({ ...emptyList, query_id: handle.queryId });
        return new Promise<EventList>((r) => (releaseEvents = r));
      },
    });
    const w = mountHost();
    await flushPromises();
    expect(beginCalls(), "首批已发出并悬在在途").toBe(1);

    // 在途门内连续触发：两次筛选变化 + 一次手动刷新——立即只应有一条查询在途。
    api.by.value = "project";
    await nextTick();
    api.by.value = "agent";
    await nextTick();
    api.manualRefresh();
    await nextTick();

    expect(beginCalls(), "在途期间不得再发新查询").toBe(1);
    expect(api.loading.value, "在途状态不被后续触发清掉").toBe(true);

    // 结算在途批次：随后只执行**最后一次选择**（manual），不是逐个补发三批。
    firstRound = false;
    releaseSummary({ ...reportA, query_id: handle.queryId });
    releaseEvents({ ...emptyList, query_id: handle.queryId });
    await flushPromises();
    expect(beginCalls(), "结算后按最后选择执行一批").toBe(2);
    expect(lastBegin()).toMatchObject({ collect: true, trigger: "manual" });
    expect(api.loading.value).toBe(false);
    w.unmount();
  });

  it("queued_manual_intent_survives_later_filter_and_collects_latest_selection", async () => {
    // 反例（PR #61 独立复核）：collect:false 的筛选批在途 → 手动刷新 → 再切
    // 筛选。待执行**来源**被后到的筛选覆盖是正确的（最终用最新筛选），但
    // 手动要求的采集不得丢失：结算后的待执行批必须 collect:true。
    okMock();
    const w = mountHost();
    await flushPromises();
    expect(lastBegin()).toMatchObject({ collect: true, trigger: "startup" });

    // 从筛选批起挂起，制造"筛选批在途"。
    let releaseSummary!: (v: SummaryReport) => void;
    let releaseEvents!: (v: EventList) => void;
    let gateFirstRound = true;
    okMock({
      query_summary: () =>
        gateFirstRound
          ? new Promise<SummaryReport>((r) => (releaseSummary = r))
          : Promise.resolve({ ...reportA, query_id: handle.queryId }),
      query_events: () =>
        gateFirstRound
          ? new Promise<EventList>((r) => (releaseEvents = r))
          : Promise.resolve({ ...emptyList, query_id: handle.queryId }),
    });
    api.by.value = "project";
    await nextTick();
    await flushPromises();
    const before = beginCalls();
    expect(lastBegin(), "筛选批在途（collect:false）").toMatchObject({
      collect: false,
      trigger: "filter",
    });

    // 手动刷新进入待执行；随后的筛选覆盖待执行来源。
    api.manualRefresh();
    api.by.value = "agent";
    await nextTick();
    await flushPromises();
    expect(beginCalls(), "在途期间不新增批次").toBe(before);

    // 在途批结算 → 待执行批：最新筛选 + 未被吞掉的手动采集意图。
    gateFirstRound = false;
    releaseSummary({ ...reportA, query_id: handle.queryId });
    releaseEvents({ ...emptyList, query_id: handle.queryId });
    await flushPromises();
    expect(beginCalls(), "结算后只执行一批（最新筛选）").toBe(before + 1);
    expect(lastBegin(), "手动采集意图不被筛选覆盖").toMatchObject({
      by: "agent",
      collect: true,
    });
    w.unmount();
  });

  it("consumed_manual_intent_does_not_recollect_on_plain_filter", async () => {
    // 手动采集意图随成功消费后，普通筛选回到 collect:false——意图恰好
    // 消费一次，不向后续批次泄漏。
    okMock();
    const w = mountHost();
    await flushPromises();
    let releaseSummary!: (v: SummaryReport) => void;
    let releaseEvents!: (v: EventList) => void;
    let gateFirstRound = true;
    okMock({
      query_summary: () =>
        gateFirstRound
          ? new Promise<SummaryReport>((r) => (releaseSummary = r))
          : Promise.resolve({ ...reportA, query_id: handle.queryId }),
      query_events: () =>
        gateFirstRound
          ? new Promise<EventList>((r) => (releaseEvents = r))
          : Promise.resolve({ ...emptyList, query_id: handle.queryId }),
    });
    api.by.value = "project";
    await nextTick();
    await flushPromises();
    api.manualRefresh();
    api.by.value = "agent";
    await nextTick();
    gateFirstRound = false;
    releaseSummary({ ...reportA, query_id: handle.queryId });
    releaseEvents({ ...emptyList, query_id: handle.queryId });
    await flushPromises();
    expect(lastBegin(), "待执行批用最新筛选并采集").toMatchObject({
      by: "agent",
      collect: true,
    });

    api.by.value = "model";
    await nextTick();
    await flushPromises();
    expect(lastBegin(), "意图只消费一次").toMatchObject({
      by: "model",
      collect: false,
      trigger: "filter",
    });
    w.unmount();
  });

  it("failed_pending_collection_keeps_intent_for_retry", async () => {
    // 待执行批携带手动采集意图但 begin 失败：意图不被错误标为已消费，
    // 后续筛选批仍先采集（失败保留给重试）。
    okMock();
    const w = mountHost();
    await flushPromises();
    let beginFails = false;
    let gateFirstRound = true;
    let releaseSummary!: (v: SummaryReport) => void;
    let releaseEvents!: (v: EventList) => void;
    invokeMock.mockImplementation((cmd: string) => {
      if (cmd === "query_begin") {
        if (beginFails) return Promise.reject(new Error("begin boom"));
        return Promise.resolve(handle);
      }
      if (cmd === "query_summary") {
        return gateFirstRound
          ? new Promise<SummaryReport>((r) => (releaseSummary = r))
          : Promise.resolve({ ...reportA, query_id: handle.queryId });
      }
      if (cmd === "query_events") {
        return gateFirstRound
          ? new Promise<EventList>((r) => (releaseEvents = r))
          : Promise.resolve({ ...emptyList, query_id: handle.queryId });
      }
      if (cmd === "view_cache_load") return Promise.resolve(null);
      if (cmd === "source_status") return Promise.resolve([]);
      return Promise.resolve(null);
    });
    api.by.value = "project";
    await nextTick();
    await flushPromises();
    api.manualRefresh();
    api.by.value = "agent";
    await nextTick();

    // 在途批结算 → 待执行批（采集意图在身）但 begin 失败。
    beginFails = true;
    gateFirstRound = false;
    releaseSummary({ ...reportA, query_id: handle.queryId });
    releaseEvents({ ...emptyList, query_id: handle.queryId });
    await flushPromises();
    expect(beginCalls(), "待执行批已尝试（startup+筛选+待执行 = 3 次 begin）").toBe(3);
    expect(api.summaryError.value).toBe("begin boom");

    // 失败未消费意图：下一次筛选批仍先采集。
    beginFails = false;
    api.by.value = "model";
    await nextTick();
    await flushPromises();
    expect(lastBegin(), "失败后意图保留给重试").toMatchObject({
      by: "model",
      collect: true,
      trigger: "filter",
    });
    w.unmount();
  });

  it("hidden_filter_change_reactivates_as_filter_batch_not_collect", async () => {
    okMock();
    const w = mountHost();
    await flushPromises();
    api.setVisible(false);
    api.by.value = "model";
    await nextTick();
    await flushPromises();
    const before = beginCalls();
    api.setVisible(true);
    await nextTick();
    await flushPromises();
    expect(beginCalls()).toBe(before + 1);
    expect(lastBegin()).toMatchObject({ collect: false, trigger: "filter" });
    w.unmount();
  });

  it("hidden_data_changed_event_forces_collect_even_before_prop_update", async () => {
    okMock();
    const w = mountHost();
    await flushPromises();
    api.setVisible(false);
    window.dispatchEvent(new Event("tokenscope-data-changed"));
    await nextTick();
    await flushPromises();
    api.setVisible(true);
    await nextTick();
    await flushPromises();
    expect(lastBegin(), "隐藏期间的价格/来源写入必须在激活时先采集").toMatchObject({
      collect: true,
      trigger: "manual",
    });

    api.by.value = "project";
    await nextTick();
    await flushPromises();
    expect(lastBegin()).toMatchObject({ collect: false, trigger: "filter" });
    w.unmount();
  });

  it("same_change_via_prop_and_document_event_coalesces_into_one_batch", async () => {
    // MainApp 的设置页写入会**同时**递增 refreshKey prop 并广播携带同一
    // token 的文档事件（事件同步先到、prop 随渲染后到）——这是同一次变更的
    // 两个信号，必须合并为一批；两条独立路径（只递增 prop 或只广播事件）
    // 仍各自调度。
    okMock();
    const w = mountHost();
    await flushPromises();
    expect(lastBegin()).toMatchObject({ collect: true, trigger: "startup" });

    const before = beginCalls();
    // 同一次变更：事件先到（token = 递增后的 refreshKey 值），prop 后到。
    window.dispatchEvent(new CustomEvent("tokenscope-data-changed", { detail: 1 }));
    await w.setProps({ refreshKey: 1 });
    await nextTick();
    await flushPromises();

    expect(beginCalls(), "同一次变更只排一批").toBe(before + 1);
    expect(lastBegin(), "程序触发的批次先采集").toMatchObject({
      collect: true,
      trigger: "manual",
    });

    // 只递增 prop（无事件广播）：仍须调度。
    const propOnly = beginCalls();
    await w.setProps({ refreshKey: 2 });
    await nextTick();
    await flushPromises();
    expect(beginCalls(), "prop-only 仍调度").toBe(propOnly + 1);

    // 只广播事件（KeepAlive 停用期 prop 不可靠）：仍须调度；迟到的同 token
    // prop 回声不再重复排批。
    const eventOnly = beginCalls();
    window.dispatchEvent(new CustomEvent("tokenscope-data-changed", { detail: 3 }));
    await nextTick();
    await flushPromises();
    expect(beginCalls(), "event-only 仍调度").toBe(eventOnly + 1);
    await w.setProps({ refreshKey: 3 });
    await nextTick();
    await flushPromises();
    expect(beginCalls(), "同 token 的迟到 prop 回声不再排批").toBe(eventOnly + 1);

    // 反例（PR #61 独立复核）：同 token 回声若不同步 lastRefreshKey，下一次
    // 普通 begin 会把同一次变更再当成未处理程序刷新，多加一次采集意图——
    // 普通筛选必须回到 collect:false。
    api.by.value = "project";
    await nextTick();
    await flushPromises();
    expect(lastBegin(), "回声同步基线后普通筛选不重采集").toMatchObject({
      by: "project",
      collect: false,
      trigger: "filter",
    });
    w.unmount();
  });

  it("prop_first_then_same_token_event_is_still_one_change", async () => {
    // prop 先到（无事件）：正常调度；携带相同 token 的事件后到视为回声，
    // 同一次变更仍只处理一次。
    okMock();
    const w = mountHost();
    await flushPromises();
    const before = beginCalls();
    await w.setProps({ refreshKey: 1 });
    await nextTick();
    await flushPromises();
    expect(beginCalls(), "prop 先到正常调度").toBe(before + 1);
    expect(lastBegin()).toMatchObject({ collect: true, trigger: "manual" });

    window.dispatchEvent(new CustomEvent("tokenscope-data-changed", { detail: 1 }));
    await nextTick();
    await flushPromises();
    expect(beginCalls(), "同 token 事件回声不重复排批").toBe(before + 1);

    // 同 token 回声同步基线后，普通筛选回到 collect:false。
    api.by.value = "project";
    await nextTick();
    await flushPromises();
    expect(lastBegin(), "回声同步基线后普通筛选不重采集").toMatchObject({
      by: "project",
      collect: false,
      trigger: "filter",
    });
    w.unmount();
  });

  it("program_refresh_forces_next_collection_even_when_it_is_a_filter_batch", async () => {
    okMock();
    const w = mountHost();
    await flushPromises();
    expect(lastBegin()).toMatchObject({ collect: true, trigger: "startup" });

    // 价格同步/来源保存后的 refreshKey 在设置页（隐藏）到达：下一批即使
    // 来自筛选变化也必须先采集，不能复用同步前的价格/来源快照。
    api.setVisible(false);
    await w.setProps({ refreshKey: 1 });
    await nextTick();
    await flushPromises();
    api.setVisible(true);
    await nextTick();
    await flushPromises();
    expect(lastBegin(), "回到汇总页的程序刷新先采集").toMatchObject({ collect: true });

    api.by.value = "project";
    await nextTick();
    await flushPromises();
    expect(lastBegin(), "消费后的普通筛选回到只读历史").toMatchObject({
      by: "project",
      collect: false,
      trigger: "filter",
    });
    w.unmount();
  });

  it("local_retry_resends_only_failed_side：局部重试只重发失败的一侧", async () => {
    let failEvents = true;
    let failSummary = false;
    invokeMock.mockImplementation((cmd: string) => {
      if (cmd === "query_begin") return Promise.resolve(handle);
      if (cmd === "view_cache_load") return Promise.resolve(null);
      if (cmd === "source_status") return Promise.resolve([]);
      if (cmd === "query_summary") {
        return failSummary ? Promise.reject(new Error("sum boom")) : Promise.resolve(reportA);
      }
      if (cmd === "query_events") {
        return failEvents ? Promise.reject(new Error("ev boom")) : Promise.resolve(listOf(["a"]));
      }
      return Promise.resolve(null);
    });
    const w = mountHost();
    await flushPromises();
    expect(api.eventsError.value).toBe("ev boom");
    expect(beginCalls()).toBe(1);

    const summaryBefore = callsOf("query_summary").length;
    failEvents = false;
    api.retryAfterFailure("events");
    await flushPromises();
    expect(callsOf("query_summary").length, "明细局部重试不得重发汇总").toBe(summaryBefore);
    expect(api.eventsError.value).toBeNull();
    expect(api.events.value?.rows.map((r) => r.record_id)).toEqual(["a"]);

    const eventsBefore = callsOf("query_events").length;
    failSummary = true;
    api.manualRefresh();
    await flushPromises();
    expect(api.summaryError.value).toBe("sum boom");
    failSummary = false;
    const eventsAfterRefresh = callsOf("query_events").length;
    expect(eventsAfterRefresh, "手动刷新两侧各一次").toBeGreaterThan(eventsBefore);
    api.retryAfterFailure("summary");
    await flushPromises();
    expect(callsOf("query_events").length, "汇总局部重试不得重发明细").toBe(eventsAfterRefresh);
    expect(api.summaryError.value).toBeNull();
    w.unmount();
  });

  it("snapshot_never_mixes_generations：快照不落盘不同代的两侧", async () => {
    let summaryGate: ((v: SummaryReport) => void) | null = null;
    let summaryCalls = 0;
    let eventsCalls = 0;
    invokeMock.mockImplementation((cmd: string) => {
      if (cmd === "query_begin") return Promise.resolve(handle);
      if (cmd === "view_cache_load") return Promise.resolve(null);
      if (cmd === "source_status") return Promise.resolve([]);
      if (cmd === "query_summary") {
        summaryCalls += 1;
        if (summaryCalls === 1) return Promise.resolve(reportA);
        return new Promise<SummaryReport>((r) => (summaryGate = r));
      }
      if (cmd === "query_events") {
        eventsCalls += 1;
        return Promise.resolve(eventsCalls === 1 ? listOf(["old"]) : listOf(["new"]));
      }
      return Promise.resolve(null);
    });
    const w = mountHost();
    await flushPromises();
    await snapshotQueueIdle();
    expect(savePayloads().length, "首批两侧成功 → 落盘").toBe(1);

    // 新批次：明细成功、汇总仍挂起 → 不得把新一代明细与旧汇总拼成快照
    api.by.value = "model";
    await nextTick();
    await flushPromises();
    await snapshotQueueIdle();
    expect(savePayloads().length, "汇总未落地前不得落盘").toBe(1);

    summaryGate!({ ...reportB, by: "model" });
    await flushPromises();
    await snapshotQueueIdle();
    const last = savePayloads().at(-1)!.value as {
      filters: { by: string; preset: unknown };
      report: SummaryReport;
      events: EventList;
    };
    expect(last.report.by).toBe("model");
    expect(last.filters.by).toBe("model");
    expect(last.events.rows.map((r) => r.record_id)).toEqual(["new"]);
    w.unmount();
  });
});

describe("useUsageQuery 切页保留与待刷新标记（U04）", () => {
  it("hidden_triggers_coalesce_into_one_batch：隐藏期间多次触发只合并成一批", async () => {
    okMock();
    const w = mountHost();
    await flushPromises();
    expect(beginCalls()).toBe(1);

    api.setVisible(false);
    await nextTick();
    // 隐藏期间的多种触发：筛选、时区、refreshKey、程序触发的自动刷新
    api.by.value = "model";
    await nextTick();
    api.requestAutoRefresh();
    api.notifyUsageUpdated(7);
    await w.setProps({ refreshKey: 1 });
    useTimezone().tz.value = "UTC";
    await nextTick();
    await flushPromises();

    expect(beginCalls(), "隐藏期间不得发查询").toBe(1);
    expect(api.pendingRefresh.value, "必须记下待刷新标记").toBe(true);

    api.setVisible(true);
    await flushPromises();
    expect(beginCalls(), "回到页面只发一批").toBe(2);
    expect(api.pendingRefresh.value).toBe(false);
    expect(api.by.value, "筛选保留").toBe("model");
    expect(api.latestGeneration.value).toBe(7);

    api.setVisible(true);
    await flushPromises();
    expect(beginCalls(), "无待刷新标记的再次激活不重复查询").toBe(2);
    w.unmount();
  });

  it("activation_without_pending_marker_keeps_state_and_sends_nothing：无标记时切回不发查询且保留下钻", async () => {
    okMock();
    const w = mountHost();
    await flushPromises();
    const begins = beginCalls();
    api.drill.value = { type: "model", key: "m1", label: "M1" };
    await nextTick();
    await flushPromises();

    api.setVisible(false);
    await nextTick();
    api.setVisible(true);
    await flushPromises();
    expect(beginCalls(), "无待刷新标记时不发查询").toBe(begins);
    expect(api.drill.value?.key, "下钻保留").toBe("m1");
    expect(api.pendingRefresh.value).toBe(false);
    w.unmount();
  });

  it("filters_persist_across_instances：筛选偏好写盘，新实例同步读取", async () => {
    okMock();
    const w = mountHost();
    await flushPromises();
    api.by.value = "project";
    api.agent.value = "codex";
    api.preset.value = { kind: "days", days: 14 };
    api.setRollupsMode("detail_only");
    api.drill.value = { type: "day", key: "2026-10-01" };
    await nextTick();
    await flushPromises();
    const stored = JSON.parse(localStorage.getItem(VIEW_FILTERS_KEY)!);
    expect(stored).toMatchObject({
      by: "project",
      agent: "codex",
      preset: { kind: "days", days: 14 },
      rollupsMode: "detail_only",
      drill: { type: "day", key: "2026-10-01" },
    });
    w.unmount();

    // 新实例：偏好决定"查什么"（首批查询就带上下钻与维度）
    const w2 = mountHost();
    await flushPromises();
    expect(api.by.value).toBe("project");
    expect(api.agent.value).toBe("codex");
    expect(api.preset.value).toEqual({ kind: "days", days: 14 });
    expect(api.rollupsMode.value).toBe("detail_only");
    expect(api.drill.value?.key).toBe("2026-10-01");
    const begin = callsOf("query_begin").at(-1)![1] as Record<string, unknown>;
    expect(begin).toMatchObject({
      by: "project",
      agent: "codex",
      days: 14,
      rollups: "detail_only",
    });
    const events = callsOf("query_events").at(-1)![1] as Record<string, unknown>;
    expect(events).toMatchObject({ day: "2026-10-01" });
    w2.unmount();
  });
});

describe("useUsageQuery 按应用行筛选", () => {
  it.each([
    ["claude-code", "claude"],
    ["codex", "codex"],
    ["workbuddy", "workbuddy"],
    ["workbuddy-ai", "workbuddy-ai"],
    ["antigravity-cli", "antigravity-cli"],
    ["unknown-source", "all"],
    ["", "all"],
    [null, "all"],
  ] as const)("row %s applies source filter %s", async (key, expected) => {
    const initialAgent = expected === "codex" ? "claude" : "codex";
    localStorage.setItem(
      VIEW_FILTERS_KEY,
      JSON.stringify({
        by: "agent",
        agent: initialAgent,
        drill: { type: "project", key: "C:/fixture/old-project" },
        modelKeyVersion: MODEL_KEY_VERSION,
      }),
    );
    okMock({
      query_summary: () =>
        Promise.resolve({
          ...reportA,
          by: "agent",
          groups: key ? [group(key, 10)] : [],
        }),
    });
    const w = mountHost();
    try {
      await flushPromises();
      expect(api.by.value).toBe("agent");
      expect(api.agent.value).toBe(initialAgent);
      expect(api.drill.value?.key).toBe("C:/fixture/old-project");
      expect(lastBegin()).toMatchObject({ by: "agent", agent: initialAgent });
      const before = beginCalls();

      if (key === null) api.onTotalRowClick();
      else api.onSummaryRowClick(key);
      await flushPromises();

      expect(api.agent.value).toBe(expected);
      expect(api.drill.value).toBeNull();
      expect(beginCalls()).toBe(before + 1);
      expect(lastBegin()).toMatchObject({
        by: "agent",
        agent: expected,
        collect: false,
        trigger: "filter",
      });
    } finally {
      w.unmount();
    }
  });
});

describe("useUsageQuery 快照首帧（U04）", () => {
  function snapshotPayload(report: SummaryReport, filters: Record<string, unknown>) {
    return {
      v: SNAPSHOT_VERSION,
      saved_at: "2026-10-05T00:00:00Z",
      filters,
      rollups_mode: "auto",
      report,
      events: listOf(["snap"]),
    };
  }

  it("snapshot_used_only_when_preferences_and_timezone_match：偏好与时区逐项相等才用于首帧", async () => {
    localStorage.setItem(
      VIEW_FILTERS_KEY,
      JSON.stringify({
        by: "model",
        agent: "claude",
        preset: null,
        rollupsMode: "auto",
        drill: { type: "model", key: "m1" },
        modelKeyVersion: MODEL_KEY_VERSION,
      }),
    );
    invokeMock.mockImplementation((cmd: string) => {
      if (cmd === "query_begin") return Promise.resolve(handle);
      if (cmd === "source_status") return Promise.resolve([]);
      if (cmd === "view_cache_load")
        return Promise.resolve(
          snapshotPayload(reportA, {
            by: "model",
            agent: "claude",
            preset: null,
            drill: { type: "model", key: "m1" },
          }),
        );
      if (cmd === "query_summary") return new Promise<SummaryReport>(() => {}); // 后台刷新挂起
      if (cmd === "query_events") return new Promise<EventList>(() => {});
      return Promise.resolve(null);
    });
    const w = mountHost();
    await flushPromises();
    expect(api.report.value, "首帧用快照兜底").not.toBeNull();
    expect(api.stale.value, "快照必须标记为过期").toBe(true);
    expect(api.by.value).toBe("model");
    expect(api.drill.value?.key).toBe("m1");
    w.unmount();
  });

  it("snapshot_ignored_when_timezone_differs：时区不同则快照不用于首帧（且不改写时区）", async () => {
    // 偏好与快照 filters 一致，但快照的统计时区是 Asia/Shanghai，当前时区 UTC。
    invokeMock.mockImplementation((cmd: string) => {
      if (cmd === "settings_get") return Promise.resolve({ timezone: "UTC" });
      if (cmd === "query_begin") return Promise.resolve({ ...handle, timezone: "UTC" });
      if (cmd === "source_status") return Promise.resolve([]);
      if (cmd === "view_cache_load")
        return Promise.resolve(
          snapshotPayload(reportA, { by: "day", agent: "all", preset: null, drill: null }),
        );
      if (cmd === "query_summary") return new Promise<SummaryReport>(() => {});
      if (cmd === "query_events") return new Promise<EventList>(() => {});
      return Promise.resolve(null);
    });
    const { initTimezone } = await import("./timezone");
    await initTimezone();
    await flushPromises();
    expect(useTimezone().tz.value).toBe("UTC");

    const w = mountHost();
    await flushPromises();
    expect(api.report.value, "时区不同的快照不得展示").toBeNull();
    expect(api.stale.value).toBe(false);
    expect(useTimezone().tz.value, "快照绝不改写时区").toBe("UTC");
    w.unmount();
  });

  it("v21_snapshot_ignored_after_upgrade：v0.9.3 快照（v21）偏好与时区都匹配也不恢复", async () => {
    // v0.9.4 的跨渠道别名合并与 CCS 日汇总下钻改变了聚合与明细读数，而
    // v0.9.3 写下的快照格式版本同为 21——必须整体拒读，由首次正常查询从
    // 现有历史库重建；筛选偏好与时区独立保存，不受拒读影响。
    const filters = {
      by: "model",
      agent: "claude",
      preset: null,
      drill: { type: "model", key: "m1" },
    };
    localStorage.setItem(
      VIEW_FILTERS_KEY,
      JSON.stringify({ ...filters, rollupsMode: "auto", modelKeyVersion: MODEL_KEY_VERSION }),
    );
    okMock({
      view_cache_load: () => Promise.resolve({ ...snapshotPayload(reportA, filters), v: 21 }),
      query_summary: () => new Promise<SummaryReport>(() => {}), // 首次查询挂起
      query_events: () => new Promise<EventList>(() => {}),
    });
    const w = mountHost();
    await flushPromises();
    expect(api.report.value, "v21 快照不得当首帧").toBeNull();
    expect(api.events.value, "v21 明细同样不得恢复").toBeNull();
    expect(api.stale.value).toBe(false);
    expect(api.by.value, "偏好独立保存，拒读快照不丢偏好").toBe("model");
    expect(api.agent.value).toBe("claude");
    expect(api.drill.value?.key).toBe("m1");
    expect(useTimezone().tz.value, "时区设置不受影响").toBe("Asia/Shanghai");
    w.unmount();
  });
});

describe("useUsageQuery 通知合并（U04）", () => {
  it("英文汇总页翻译可读来源的独立故障，标题保留应用名", async () => {
    const previousLocale = localeRef.value;
    applyLocale("en-US");
    const diagnostics = [
      { kind: "file_conflict", path: "C:/shared" },
      { kind: "missing", path: "C:/old" },
    ];
    okMock({
      source_status: () =>
        Promise.resolve([
          {
            agent: "claude-code",
            dir: "C:/ok",
            enabled: true,
            exists: true,
            files: 1,
            state: "ready",
            diagnostics,
          },
        ]),
    });
    const w = mountHost();
    try {
      await flushPromises();
      expect(api.notices.value).toHaveLength(1);
      expect(api.notices.value[0]).toMatchObject({
        id: "source-problem",
        text: expect.stringMatching(/^Claude Code .*C:\/shared.*claimed by multiple apps/),
        details: ["Claude Code data directory does not exist (C:/old)."],
      });
    } finally {
      w.unmount();
      applyLocale(previousLocale);
    }
  });

  it.each(["not_installed", "disabled", "empty", "ready"])(
    "静默来源状态 %s 不产生通知",
    async (state) => {
      okMock({
        source_status: () =>
          Promise.resolve([
            {
              agent: "workbuddy",
              dir: "C:/fixture/workbuddy",
              enabled: state !== "disabled",
              exists: state === "empty" || state === "ready",
              files: state === "ready" ? 1 : 0,
              state,
            },
          ]),
      });
      const w = mountHost();
      try {
        await flushPromises();
        expect(api.problemSources.value).toEqual([]);
        expect(api.notices.value).toEqual([]);
        expect(api.noticeHeadline.value).toBeNull();
      } finally {
        w.unmount();
      }
    },
  );

  it.each([false, true])("折叠标题采用代表状态和路径的故障（多个来源=%s）", async (multiple) => {
    const dir = "C:/fixture/Z";
    const peer = "C:/other/Z";
    okMock({
      source_status: () =>
        Promise.resolve([
          {
            agent: "claude-code",
            dir,
            enabled: true,
            exists: true,
            files: 0,
            state: "conflict",
            diagnostics: [
              { kind: "not_directory", path: "C:/fixture/A" },
              { kind: "root_conflict", path: "C:/fixture/B", peer: "C:/other/B" },
              { kind: "not_directory", path: dir },
              { kind: "root_conflict", path: dir, peer },
            ],
          },
          ...(multiple
            ? [
                {
                  agent: "codex",
                  dir: "C:/codex",
                  enabled: true,
                  exists: false,
                  files: 0,
                  state: "missing",
                },
              ]
            : []),
        ]),
    });
    const w = mountHost();
    try {
      await flushPromises();
      const [notice] = api.notices.value;
      const conflict = `Claude Code 来源目录（${dir}）与其他应用的来源（${peer}）重叠，本轮未采集该目录。`;
      expect(notice.text).toContain(conflict);
      expect(notice.text).not.toContain("C:/fixture/A");
      expect(notice.details).toEqual([
        ...(multiple ? [conflict] : []),
        "Claude Code 来源路径不是目录（C:/fixture/A）。",
        "Claude Code 来源目录（C:/fixture/B）与其他应用的来源（C:/other/B）重叠，本轮未采集该目录。",
        `Claude Code 来源路径不是目录（${dir}）。`,
        ...(multiple ? ["Codex 数据目录不存在（C:/codex）。"] : []),
      ]);
    } finally {
      w.unmount();
    }
  });

  it.each([
    ["missing", "数据目录不存在"],
    ["inaccessible", "数据目录无法读取或不是有效目录"],
    ["conflict", "来源目录冲突"],
  ])("真正的来源异常 %s 保留说明和去设置动作", async (state, message) => {
    const dir = "C:/fixture/workbuddy";
    okMock({
      source_status: () =>
        Promise.resolve([
          { agent: "workbuddy", dir, enabled: true, exists: state !== "missing", files: 0, state },
        ]),
    });
    const w = mountHost();
    try {
      await flushPromises();
      expect(api.notices.value).toHaveLength(1);
      const [notice] = api.notices.value;
      expect(notice).toMatchObject({ id: "source-problem", severity: "warning" });
      expect(notice.text).toContain(message);
      expect(notice.text).toContain(dir);
      expect(notice.actions.map((a) => a.label)).toEqual(["去设置 ›"]);
      notice.actions[0].run();
      expect(goSettingsCalls).toBe(1);
    } finally {
      w.unmount();
    }
  });

  it("notices_merge_into_one_list_with_actions：三类问题合并为一条列表，动作各自保留", async () => {
    invokeMock.mockImplementation((cmd: string) => {
      if (cmd === "query_begin") return Promise.resolve(handle);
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
    const w = mountHost();
    await flushPromises();
    const notices = api.notices.value;
    expect(notices.map((n) => n.text).join("\n")).toContain("汇总加载失败");
    expect(notices.map((n) => n.text).join("\n")).toContain("明细加载失败");
    expect(notices.map((n) => n.text).join("\n")).toContain("Codex 数据目录不存在");
    // 最高严重级别在首位
    expect(notices[0].severity).toBe("error");
    // 各自的动作都在自己的条目上
    const labels = notices.flatMap((n) => n.actions.map((a) => a.label));
    expect(labels).toContain("重试");
    expect(labels).toContain("去设置 ›");
    const goSettings = notices.find((n) => n.text.includes("数据目录不存在"))!.actions[0];
    goSettings.run();
    expect(goSettingsCalls).toBe(1);
    w.unmount();
  });

  it("clean_result_has_no_notice：干净结果没有通知（空区间不误报）", async () => {
    okMock();
    const w = mountHost();
    await flushPromises();
    expect(api.notices.value).toEqual([]);
    w.unmount();
  });

  it("instant_range_hint_enters_merged_notice：时刻模式提示进入合并通知", async () => {
    okMock({
      query_summary: () =>
        Promise.resolve({
          ...reportA,
          rollup_coverage: {
            detail_buckets: 1,
            rollup_buckets: 2,
            unresolved_buckets: 0,
            unresolved_covered_tokens: { input: 0, output: 0, cache_write: 0, cache_read: 0 },
            rollups_excluded_for_instant_range: true,
          },
        }),
    });
    const w = mountHost();
    await flushPromises();
    const texts = api.notices.value.map((n) => n.text);
    expect(texts.some((t) => t.includes("精确到时刻"))).toBe(true);
    expect(api.collectionDiagnostics.value.clean, "时刻提示不是采集警告").toBe(true);
    w.unmount();
  });

  it("normal_ccs_rollup_supplementation_preserves_totals_and_details_without_notice", async () => {
    // B 类：CCS 汇总 10 请求 / 1,000 输入，替代快照内 1 请求 / 100 输入；
    // 快照后新增 1 请求 / 200 输入，仍独立计入。
    const day = "2026-10-01";
    const covered = { input: 100, output: 10, cache_write: 20, cache_read: 30 };
    const added = { input: 200, output: 20, cache_write: 40, cache_read: 60 };
    const tokens = { input: 1200, output: 120, cache_write: 240, cache_read: 360 };
    const details = listOf(["covered", "added"]);
    details.rows = [
      { ...details.rows[0], ...covered, agent: "claude-code", covered_by_rollup: day },
      { ...details.rows[1], ...added, agent: "claude-code" },
    ];
    okMock({
      query_summary: () =>
        Promise.resolve({
          ...reportA,
          groups: [{ ...group(day, 1200), requests: 11, tokens }],
          totals: { ...reportA.totals, requests: 11, tokens, unknown_reason: "rollup_only" },
          rollup_coverage: {
            detail_buckets: 0,
            rollup_buckets: 0,
            covered_buckets: 1,
            covered_detail_tokens: covered,
            unresolved_buckets: 0,
            unresolved_covered_tokens: { input: 0, output: 0, cache_write: 0, cache_read: 0 },
          },
        }),
      query_events: () => Promise.resolve(details),
    });
    const w = mountHost();
    await flushPromises();
    expect(api.report.value?.totals).toMatchObject({ requests: 11, tokens });
    expect(api.events.value).toMatchObject({ total: 2, rows: details.rows });
    expect(api.rollupsMode.value).toBe("auto");
    expect(api.collectionDiagnostics.value.clean).toBe(true);
    expect(api.notices.value, "正常补足不进入常驻通知").toEqual([]);
    expect(api.noticeHeadline.value).toBeNull();
    w.unmount();
  });

  it("source_conflict_is_independent_not_collection_warning：统计来源冲突独立显示", async () => {
    // 2026-11-07 语义变化（用户明确修正）：交叉冲突之前把"未纳入若干 token"
    // 塞进 report.warnings，被算成"本轮采集存在部分问题 / N 条采集警告"。
    // 现在后端给出**结构化冲突类型**（conflict_kinds），界面独立成条，
    // 不再混入采集警告计数；真实交叉冲突仍必须可见，且给出明确类型。
    okMock({
      query_summary: () =>
        Promise.resolve({
          ...reportA,
          warnings: [],
          rollup_coverage: {
            detail_buckets: 1,
            rollup_buckets: 0,
            covered_buckets: 0,
            covered_detail_tokens: { input: 0, output: 0, cache_write: 0, cache_read: 0 },
            detail_selected_buckets: 0,
            conflict_kinds: ["crossed_token_buckets"],
            unresolved_buckets: 1,
            unresolved_covered_tokens: { input: 500, output: 0, cache_write: 0, cache_read: 0 },
          },
        }),
    });
    const w = mountHost();
    await flushPromises();
    const conflict = api.notices.value.find((n) => n.id === "rollup-source-conflict");
    expect(conflict, "真实交叉冲突必须独立成条、不隐藏").toBeDefined();
    expect(conflict!.severity).toBe("warning");
    expect(conflict!.text, "必须给出明确冲突类型").toContain("四桶方向交叉");
    expect(conflict!.text, "不再暗示同量数据全部丢失").not.toContain("未纳入");
    const texts = api.notices.value.map((n) => n.text).join("\n");
    expect(texts, "统计来源冲突不是采集失败").not.toContain("本轮采集存在部分问题");
    expect(api.collectionDiagnostics.value.clean, "冲突不污染采集警告计数").toBe(true);
    expect(api.collectionDiagnostics.value.warns).toEqual([]);
    w.unmount();
  });

  it("real_io_errors_and_bad_lines_still_warn_with_source_conflict", async () => {
    // 反例：真实采集 IO 错误 / 坏行仍须提示，且与统计来源冲突各自独立，
    // 不得为了消掉冲突告警而把真实采集问题一起隐藏。
    okMock({
      query_summary: () =>
        Promise.resolve({
          ...reportA,
          warnings: ["读取失败：来源目录不可读"],
          sources: [{ agent: "claude-code", stats: { io_errors: 2, bad_lines: 3 } }],
          rollup_coverage: {
            detail_buckets: 1,
            rollup_buckets: 0,
            covered_buckets: 0,
            covered_detail_tokens: { input: 0, output: 0, cache_write: 0, cache_read: 0 },
            detail_selected_buckets: 0,
            conflict_kinds: ["opposed_requests_tokens"],
            unresolved_buckets: 1,
            unresolved_covered_tokens: { input: 0, output: 0, cache_write: 0, cache_read: 0 },
          },
        }),
    });
    const w = mountHost();
    await flushPromises();
    const diag = api.collectionDiagnostics.value;
    expect(diag.clean).toBe(false);
    expect(diag.warns, "真实采集警告仍在采集诊断通道").toHaveLength(1);
    expect(diag.ioErrors).toBe(2);
    expect(diag.badLines).toBe(3);
    expect(diag.summaryText).toContain("采集警告");
    expect(diag.summaryText).toContain("文件读取失败");
    expect(diag.summaryText).toContain("行解析失败");
    const collection = api.notices.value.find((n) => n.id === "collection");
    expect(collection, "采集诊断通知仍存在").toBeDefined();
    const conflict = api.notices.value.find((n) => n.id === "rollup-source-conflict");
    expect(conflict, "冲突独立成条，不并入采集通知").toBeDefined();
    expect(conflict!.text).toContain("请求数与用量方向相反");
    w.unmount();
  });

  it("normal_source_selection_has_no_alert_and_basis_is_expandable", async () => {
    // A 类（明细逐项覆盖汇总，含完全相等）是正常来源选择：不弹告警；
    // 依据放在可展开的统计说明里，由 UsageTable 渲染。
    okMock({
      query_summary: () =>
        Promise.resolve({
          ...reportA,
          rollup_coverage: {
            detail_buckets: 1,
            rollup_buckets: 0,
            covered_buckets: 0,
            covered_detail_tokens: { input: 0, output: 0, cache_write: 0, cache_read: 0 },
            detail_selected_buckets: 1,
            conflict_kinds: [],
            unresolved_buckets: 0,
            unresolved_covered_tokens: { input: 0, output: 0, cache_write: 0, cache_read: 0 },
          },
        }),
    });
    const w = mountHost();
    await flushPromises();
    expect(api.collectionDiagnostics.value.clean).toBe(true);
    expect(api.notices.value.find((n) => n.id === "rollup-source-conflict")).toBeUndefined();
    expect(api.notices.value.find((n) => n.id === "collection")).toBeUndefined();
    const texts = api.notices.value.map((n) => n.text).join("\n");
    expect(texts, "正常来源选择不弹大段告警").not.toContain("本轮采集存在部分问题");
    expect(api.collectionDiagnostics.value.selectionBasis).toContain("1");
    w.unmount();
  });
});

// ── U06：自动刷新调度（变化通知 / 时间窗口到期 / 翻页保护 / 可见性） ──
describe("useUsageQuery 自动刷新调度（U06）", () => {
  afterEach(() => {
    vi.useRealTimers();
  });

  /// 只伪造定时器与时钟：`flushPromises` 依赖真实 setTimeout。
  function fakeClock(at: string | Date): void {
    vi.useFakeTimers({ toFake: ["setInterval", "clearInterval", "Date"] });
    vi.setSystemTime(typeof at === "string" ? new Date(at) : at);
  }

  /// 每 60 秒一次的时钟检查：推进一个周期并让批次落地。
  async function advanceOneCheck(): Promise<void> {
    vi.advanceTimersByTime(60_000);
    await flushPromises();
  }

  it("usage_event_triggers_auto_batch_keeping_filters_and_drill：事件触发 collect:false 自动批次，筛选与下钻保留", async () => {
    setPreferences({ kind: "days", days: 7 }, { type: "model", key: "m1", label: "M1" });
    okMock();
    const w = mountHost();
    await flushPromises();
    expect(beginCalls()).toBe(1);
    expect(lastBegin(), "启动首批查询").toMatchObject({ collect: true, trigger: "startup" });

    emitUsageUpdated(4);
    await flushPromises();

    expect(beginCalls()).toBe(2);
    expect(lastBegin(), "自动批次不重复采集且带 auto 触发源").toMatchObject({
      collect: false,
      trigger: "auto",
      by: "model",
      agent: "codex",
      days: 7,
    });
    const events = callsOf("query_events").at(-1)![1] as Record<string, unknown>;
    expect(events, "下钻保留").toMatchObject({ model: "m1" });
    expect(api.drill.value?.key).toBe("m1");
    w.unmount();
  });

  it("higher_generation_during_batch_triggers_one_catch_up_batch：在途收到更高代次 → 完成后补发一批，仅一批", async () => {
    let summaryCalls = 0;
    let releaseFirst!: (v: SummaryReport) => void;
    okMock({
      query_summary: () => {
        summaryCalls += 1;
        if (summaryCalls === 1) return new Promise<SummaryReport>((r) => (releaseFirst = r));
        return Promise.resolve(reportA);
      },
    });
    const w = mountHost();
    await flushPromises();
    expect(beginCalls()).toBe(1);

    emitUsageUpdated(5); // 批次在途
    await flushPromises();
    expect(beginCalls(), "在途只更新 latestGeneration，不并发第二批").toBe(1);
    expect(api.latestGeneration.value).toBe(5);

    releaseFirst(reportA);
    await flushPromises();
    expect(beginCalls(), "完成后补发一批").toBe(2);
    expect(lastBegin()).toMatchObject({ collect: false, trigger: "auto" });

    await flushPromises();
    expect(beginCalls(), "补发批次的数据已覆盖该代次，不再重复").toBe(2);
    w.unmount();
  });

  it("settled_batch_without_higher_generation_sends_nothing：在途没收到更高代次则不补发", async () => {
    let releaseSummary!: (v: SummaryReport) => void;
    okMock({ query_summary: () => new Promise<SummaryReport>((r) => (releaseSummary = r)) });
    const w = mountHost();
    await flushPromises();
    expect(beginCalls()).toBe(1);

    releaseSummary(reportA);
    await flushPromises();
    expect(beginCalls(), "没有新数据通知时不补发").toBe(1);
    w.unmount();
  });

  it("notification_already_in_snapshot_needs_no_catch_up", async () => {
    let releaseSummary!: (v: SummaryReport) => void;
    okMock({
      query_begin: () => Promise.resolve({ ...handle, generation: 5 }),
      query_summary: () => new Promise<SummaryReport>((r) => (releaseSummary = r)),
    });
    const w = mountHost();
    await flushPromises();
    emitUsageUpdated(5);
    releaseSummary(reportA);
    await flushPromises();
    expect(beginCalls(), "本批次已读到通知对应的事务，无需补发").toBe(1);
    w.unmount();
  });

  it("preset_change_ignores_late_notifications_already_in_snapshot", async () => {
    okMock({ query_begin: () => Promise.resolve({ ...handle, generation: 5 }) });
    const w = mountHost();
    try {
      await flushPromises();
      api.preset.value = { kind: "days", days: 7 };
      await flushPromises();
      expect(beginCalls()).toBe(2);
      expect(lastBegin()).toMatchObject({ days: 7, collect: false, trigger: "filter" });

      // 两个通知通道可能晚于这次查询完成；事务已经覆盖其代次。
      emitUsageUpdated(5);
      await flushPromises();
      api.notifyUsageUpdated(4);
      await flushPromises();
      expect(beginCalls(), "切换预设只产生一批，不被迟到通知再次刷新").toBe(2);
      expect(callsOf("query_summary")).toHaveLength(2);
      expect(callsOf("query_events")).toHaveLength(2);
    } finally {
      w.unmount();
    }
  });

  it("covered_hidden_notification_does_not_queue_a_refresh", async () => {
    okMock();
    const w = mountHost();
    try {
      await flushPromises();
      api.setVisible(false);
      emitUsageUpdated(handle.generation);
      await flushPromises();
      expect(api.pendingRefresh.value).toBe(false);

      api.setVisible(true);
      await flushPromises();
      expect(beginCalls(), "全部时间恢复可见时不补发已覆盖通知").toBe(1);
    } finally {
      w.unmount();
    }
  });

  it("covered_notification_does_not_show_a_pagination_refresh_hint", async () => {
    okMock({ query_events: () => Promise.resolve(listOf(["first"], 500)) });
    const w = mountHost();
    try {
      await flushPromises();
      await api.loadEvents(true);
      emitUsageUpdated(handle.generation);
      await flushPromises();
      expect(beginCalls()).toBe(1);
      expect(api.autoRefreshHint.value, "数据没有更新，不显示有新数据").toBeNull();
    } finally {
      w.unmount();
    }
  });

  it("invalid_generation_notification_does_not_start_a_query", async () => {
    okMock();
    const w = mountHost();
    try {
      await flushPromises();
      for (const generation of [undefined, Number.NaN, Number.POSITIVE_INFINITY]) {
        emitUsageUpdated(generation as number);
        await flushPromises();
      }
      expect(beginCalls()).toBe(1);
    } finally {
      w.unmount();
    }
  });

  it("rolling_preset_refreshes_on_every_clock_check：rolling 预设每次时钟检查都刷新", async () => {
    fakeClock("2026-10-05T12:00:00+08:00");
    setPreferences({ kind: "rolling", hours: 24 });
    okMock();
    const w = mountHost();
    await flushPromises();
    expect(beginCalls()).toBe(1);

    await advanceOneCheck();
    expect(beginCalls(), "60 秒检查 → 一批").toBe(2);
    expect(lastBegin()).toMatchObject({ collect: false, trigger: "auto", rollingHours: 24 });

    await advanceOneCheck();
    expect(beginCalls(), "下一次检查再一批（24h 窗口持续移动）").toBe(3);
    expect(api.pendingRefresh.value).toBe(false);
    w.unmount();
  });

  it("natural_day_preset_refreshes_after_stats_timezone_midnight：跨日后自然日预设刷新", async () => {
    fakeClock("2026-10-05T23:30:00+08:00");
    setPreferences({ kind: "days", days: 7 });
    okMock(); // 句柄 as_of = 2026-10-05T00:00:00+08:00
    const w = mountHost();
    await flushPromises();
    expect(beginCalls()).toBe(1);

    await advanceOneCheck();
    expect(beginCalls(), "统计时区的今天与 as_of 同日 → 不刷新").toBe(1);

    vi.setSystemTime(new Date("2026-10-06T00:30:00+08:00"));
    await advanceOneCheck();
    expect(beginCalls(), "跨过统计时区午夜 → 刷新").toBe(2);
    expect(lastBegin()).toMatchObject({ collect: false, trigger: "auto", days: 7 });
    w.unmount();
  });

  it("all_time_range_never_refreshes_on_clock_check：全部时间不因时钟刷新", async () => {
    fakeClock("2026-10-05T12:00:00+08:00");
    okMock();
    const w = mountHost();
    await flushPromises();
    expect(beginCalls()).toBe(1);

    await advanceOneCheck();
    vi.setSystemTime(new Date("2026-10-08T12:00:00+08:00"));
    await advanceOneCheck();
    expect(beginCalls(), "全部时间不设范围也不截断，无到期概念").toBe(1);
    w.unmount();
  });

  it("visibilitychange_and_focus_check_immediately：可见性与窗口焦点立即检查一次", async () => {
    fakeClock("2026-10-05T12:00:00+08:00");
    setPreferences({ kind: "rolling", hours: 24 });
    okMock();
    const w = mountHost();
    await flushPromises();
    expect(beginCalls()).toBe(1);

    document.dispatchEvent(new Event("visibilitychange"));
    await flushPromises();
    expect(beginCalls(), "visibilitychange 恢复可见 → 立即刷新一次").toBe(2);

    window.dispatchEvent(new Event("focus"));
    await flushPromises();
    expect(beginCalls(), "窗口获得焦点 → 立即刷新一次").toBe(3);
    w.unmount();
  });

  it("hidden_usage_event_only_marks_pending：隐藏时只置待刷新标记（不发查询）", async () => {
    okMock();
    const w = mountHost();
    await flushPromises();
    expect(beginCalls()).toBe(1);

    api.setVisible(false);
    await nextTick();
    emitUsageUpdated(9);
    await flushPromises();
    expect(beginCalls(), "隐藏期间不发查询").toBe(1);
    expect(api.pendingRefresh.value).toBe(true);
    expect(api.latestGeneration.value).toBe(9);

    api.setVisible(true);
    await flushPromises();
    expect(beginCalls(), "回到页面只发一批").toBe(2);
    expect(lastBegin()).toMatchObject({ collect: false, trigger: "auto" });
    expect(api.pendingRefresh.value).toBe(false);
    w.unmount();
  });

  it("paged_session_defers_auto_refresh_into_hint_button：已加载更多时自动刷新不执行，改显示提示按钮", async () => {
    invokeMock.mockImplementation((cmd: string, args?: Record<string, unknown>) => {
      if (cmd === "query_begin") return Promise.resolve(handle);
      if (cmd === "view_cache_load") return Promise.resolve(null);
      if (cmd === "query_summary") return Promise.resolve(reportA);
      if (cmd === "source_status") return Promise.resolve([]);
      if (cmd === "query_events") {
        return Promise.resolve(args?.before ? listOf(["p2"], 3) : listOf(["p1"], 3));
      }
      return Promise.resolve(null);
    });
    const w = mountHost();
    await flushPromises();
    expect(beginCalls()).toBe(1);

    api.loadMoreEvents();
    await flushPromises();
    expect(api.events.value?.rows.map((r) => r.record_id)).toEqual(["p1", "p2"]);

    emitUsageUpdated(6);
    await flushPromises();
    expect(beginCalls(), "已加载更多：自动刷新不执行").toBe(1);
    expect(api.autoRefreshHint.value, "改为提示按钮").toBe("有新数据 · 刷新");

    api.manualRefresh();
    await flushPromises();
    expect(beginCalls(), "点击提示等同手动刷新").toBe(2);
    expect(lastBegin()).toMatchObject({ collect: true, trigger: "manual" });
    expect(api.autoRefreshHint.value, "新批次后提示消失").toBeNull();
    w.unmount();
  });

  it("window_expiry_while_paged_hints_time_range_updated：翻页保护下时间窗口到期显示专用文案", async () => {
    fakeClock("2026-10-05T12:00:00+08:00");
    setPreferences({ kind: "rolling", hours: 24 });
    invokeMock.mockImplementation((cmd: string, args?: Record<string, unknown>) => {
      if (cmd === "query_begin") return Promise.resolve(handle);
      if (cmd === "view_cache_load") return Promise.resolve(null);
      if (cmd === "query_summary") return Promise.resolve(reportA);
      if (cmd === "source_status") return Promise.resolve([]);
      if (cmd === "query_events") {
        return Promise.resolve(args?.before ? listOf(["p2"], 3) : listOf(["p1"], 3));
      }
      return Promise.resolve(null);
    });
    const w = mountHost();
    await flushPromises();
    api.loadMoreEvents();
    await flushPromises();
    expect(beginCalls()).toBe(1);

    await advanceOneCheck();
    expect(beginCalls(), "翻页保护下时钟到期也不刷新").toBe(1);
    expect(api.autoRefreshHint.value).toBe("时间范围已更新 · 刷新");
    w.unmount();
  });

  it("loading_more_in_flight_blocks_auto_refresh：加载更多在途同样阻止自动刷新", async () => {
    let appendGate: ((v: EventList) => void) | null = null;
    invokeMock.mockImplementation((cmd: string, args?: Record<string, unknown>) => {
      if (cmd === "query_begin") return Promise.resolve(handle);
      if (cmd === "view_cache_load") return Promise.resolve(null);
      if (cmd === "query_summary") return Promise.resolve(reportA);
      if (cmd === "source_status") return Promise.resolve([]);
      if (cmd === "query_events") {
        if (args?.before) return new Promise<EventList>((r) => (appendGate = r));
        return Promise.resolve(listOf(["p1"], 3));
      }
      return Promise.resolve(null);
    });
    const w = mountHost();
    await flushPromises();

    api.loadMoreEvents();
    await flushPromises();
    expect(api.moreLoading.value, "追加页在途").toBe(true);

    emitUsageUpdated(3);
    await flushPromises();
    expect(beginCalls(), "加载更多在途：自动刷新让位").toBe(1);
    expect(api.autoRefreshHint.value).toBe("有新数据 · 刷新");

    appendGate!(listOf(["p2"], 3));
    await flushPromises();
    expect(api.moreLoading.value).toBe(false);
    w.unmount();
  });

  it("usage_listener_is_removed_on_unmount_and_degrades_silently：卸载取消监听；非 Tauri 环境静默降级", async () => {
    okMock();
    const w = mountHost();
    await flushPromises();
    expect(usageHandlers.length, "注册了 usage-updated 监听").toBe(1);
    expect(unlistenCount).toBe(0);
    w.unmount();
    await flushPromises();
    expect(unlistenCount, "卸载时取消用量、原生焦点与宿主可见性监听").toBe(3);

    // 事件系统不可用（非 Tauri 环境）：不得抛出、不得产生未处理 rejection
    listenMock.mockRejectedValue(new Error("not a tauri environment"));
    okMock();
    const before = beginCalls();
    const w2 = mountHost();
    await flushPromises();
    expect(beginCalls(), "监听失败不影响查询").toBe(before + 1);
    w2.unmount();
  });
});

describe("query coherence and reactivation regressions", () => {
  afterEach(() => {
    vi.useRealTimers();
    vi.restoreAllMocks();
  });
  it("native hidden window defers notifications and clock checks until restored", async () => {
    vi.useFakeTimers({ toFake: ["setInterval", "clearInterval", "Date"] });
    vi.setSystemTime(new Date("2026-10-05T12:00:00+08:00"));
    setPreferences({ kind: "rolling", hours: 24 });
    okMock();
    const w = mountHost();
    await flushPromises();
    const listener = listenMock.mock.calls.find(([event]) => event === "window-visibility");
    expect(listener).toBeTruthy();
    const before = beginCalls();
    listener![1]({ payload: false });
    vi.spyOn(document, "visibilityState", "get").mockReturnValue("hidden");
    document.dispatchEvent(new Event("visibilitychange"));
    api.notifyUsageUpdated(20);
    api.notifyUsageUpdated(21);
    await vi.advanceTimersByTimeAsync(60_000);
    await flushPromises();
    expect(beginCalls()).toBe(before);
    expect(api.pendingRefresh.value).toBe(true);
    // 切页激活不能绕过宿主不可见状态。
    api.setVisible(false);
    api.setVisible(true);
    await flushPromises();
    expect(beginCalls()).toBe(before);
    // WebView DOM 状态仍滞后时，原生恢复信号应当足以恢复刷新。
    listener![1]({ payload: true });
    await flushPromises();
    expect(beginCalls()).toBe(before + 1);
    expect(lastBegin()).toMatchObject({ collect: false, trigger: "auto" });
    w.unmount();
  });
  it("native focus refreshes rolling without a DOM focus event", async () => {
    setPreferences({ kind: "rolling", hours: 24 });
    okMock();
    const w = mountHost();
    await flushPromises();
    const listener = listenMock.mock.calls.find(([event]) => event === "tauri://focus");
    expect(listener, "WebView2 恢复必须接原生焦点事件").toBeTruthy();
    const before = beginCalls();
    listener![1]({ payload: null });
    await flushPromises();
    expect(beginCalls()).toBe(before + 1);
    expect(lastBegin()).toMatchObject({ collect: false, trigger: "auto" });
    w.unmount();
  });
  it("first-page failure reports an error instead of endless refresh", async () => {
    okMock({ query_events: () => Promise.reject(new Error("events unavailable")) });
    const w = mountHost();
    await flushPromises();
    expect(api.report.value).toBeNull();
    expect(api.statusPill.value.text).toBe("刷新失败 · 暂无数据");
    w.unmount();
  });
  it("keeps displayed query identity atomic", async () => {
    okMock();
    const w = mountHost();
    await flushPromises();
    let releaseEvents!: (v: EventList) => void;
    okMock({
      query_begin: () => Promise.resolve({ ...handle, queryId: "q-2", generation: 2 }),
      query_summary: () => Promise.resolve({ ...reportB, query_id: "q-2" }),
      query_events: () =>
        new Promise<EventList>((r) => {
          releaseEvents = r;
        }),
    });
    api.manualRefresh();
    await flushPromises();
    const pair = [api.report.value?.query_id, api.events.value?.query_id];
    releaseEvents({ ...emptyList, query_id: "q-2" });
    await flushPromises();
    w.unmount();
    expect(pair[0], `displayed identities: ${pair}`).toBe(pair[1]);
  });
  it.each(["page", "window"])(
    "preserves paged session across hidden %s notification",
    async (scope) => {
      okMock({ query_events: () => Promise.resolve(listOf(["first"], 500)) });
      const w = mountHost();
      await flushPromises();
      await api.loadEvents(true);
      await flushPromises();
      const before = beginCalls();
      const setHidden = (visible: boolean) => {
        if (scope === "page") api.setVisible(visible);
        else
          listenMock.mock.calls.find(([event]) => event === "window-visibility")![1]({
            payload: visible,
          });
      };
      setHidden(false);
      api.notifyUsageUpdated(2);
      setHidden(true);
      await flushPromises();
      const after = beginCalls();
      const hint = api.autoRefreshHint.value;
      w.unmount();
      expect(after).toBe(before);
      expect(hint).toBeTruthy();
    },
  );
  it("checks midnight immediately on page activation", async () => {
    vi.useFakeTimers({ toFake: ["Date", "setInterval", "clearInterval"] });
    vi.setSystemTime(new Date("2026-10-05T15:59:00Z"));
    setPreferences({ kind: "days", days: 1 });
    okMock({
      query_begin: () =>
        Promise.resolve({ ...handle, asOf: "2026-10-05T23:59:00+08:00[Asia/Shanghai]" }),
    });
    const w = mountHost();
    await flushPromises();
    expect(api.statusPill.value.text).toBe("已更新");
    const before = beginCalls();
    api.setVisible(false);
    vi.setSystemTime(new Date("2026-10-05T16:01:00Z"));
    api.setVisible(true);
    await flushPromises();
    const after = beginCalls();
    w.unmount();
    vi.useRealTimers();
    expect(after).toBe(before + 1);
  });

  it("scroll reset keys stay stable on same-filter refresh and reset only affected lists on filter change", async () => {
    let qn = 1;
    let currentBy = "day";
    let failNext = false;
    invokeMock.mockImplementation((cmd: string, args?: Record<string, unknown>) => {
      if (cmd === "view_cache_load") return Promise.resolve(null);
      if (cmd === "source_status") return Promise.resolve([]);
      if (cmd === "query_begin") {
        if (failNext) {
          failNext = false;
          return Promise.reject(new Error("transient begin error"));
        }
        currentBy = String(args?.by ?? "day");
        const id = `q-${qn++}`;
        return Promise.resolve({
          ...handle,
          queryId: id,
          generation: qn,
        });
      }
      if (cmd === "query_summary") {
        return Promise.resolve({
          ...reportA,
          by: currentBy,
          query_id: String(args?.queryId),
        });
      }
      if (cmd === "query_events") {
        return Promise.resolve({
          ...listOf(["e-1", "e-2"], 2),
          query_id: String(args?.queryId),
        });
      }
      return Promise.resolve(null);
    });
    const w = mountHost();
    await flushPromises();
    const s0 = api.summaryResetKey.value;
    const e0 = api.eventsResetKey.value;

    // 1) 后台自动刷新与手动刷新（同筛选）：双表重置键均不变
    api.notifyUsageUpdated(99);
    await flushPromises();
    expect(api.summaryResetKey.value).toBe(s0);
    expect(api.eventsResetKey.value).toBe(e0);

    api.manualRefresh();
    await flushPromises();
    expect(api.summaryResetKey.value).toBe(s0);
    expect(api.eventsResetKey.value).toBe(e0);

    // 2) 下钻筛选与清除下钻：只变请求明细重置键，聚合表重置键不变
    api.onSummaryRowClick("2026-10-01");
    await flushPromises();
    expect(api.summaryResetKey.value).toBe(s0);
    expect(api.eventsResetKey.value).not.toBe(e0);
    const eDrill = api.eventsResetKey.value;

    api.clearDrill();
    await flushPromises();
    expect(api.summaryResetKey.value).toBe(s0);
    expect(api.eventsResetKey.value).toBe(e0);
    expect(api.eventsResetKey.value).not.toBe(eDrill);

    // 3) 切换维度：只变聚合表重置键，请求明细重置键不变
    api.by.value = "model";
    await flushPromises();
    expect(api.summaryResetKey.value).not.toBe(s0);
    expect(api.eventsResetKey.value).toBe(e0);
    const sModel = api.summaryResetKey.value;

    // 4) 切换时间范围（先模拟一次失败不提前变更，再成功切换）：双表重置键同时变化
    failNext = true;
    api.preset.value = { kind: "days", days: 7 };
    await flushPromises();
    expect(api.summaryResetKey.value, "失败的筛选请求不得提前重置旧视图").toBe(sModel);
    expect(api.eventsResetKey.value).toBe(e0);

    api.retryAfterFailure("summary");
    await flushPromises();
    expect(api.summaryResetKey.value).not.toBe(sModel);
    expect(api.eventsResetKey.value).not.toBe(e0);
    const s7d = api.summaryResetKey.value;
    const e7d = api.eventsResetKey.value;

    // 5) 切换来源与日粒度模式：双表重置键均变化
    api.agent.value = "claude";
    await flushPromises();
    expect(api.summaryResetKey.value).not.toBe(s7d);
    expect(api.eventsResetKey.value).not.toBe(e7d);
    const sClaude = api.summaryResetKey.value;
    const eClaude = api.eventsResetKey.value;

    api.setRollupsMode("detail_only");
    await flushPromises();
    expect(api.summaryResetKey.value).not.toBe(sClaude);
    expect(api.eventsResetKey.value).not.toBe(eClaude);

    w.unmount();
  });
});
