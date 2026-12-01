// D1/C5 打磨回归：EventTable——项目列末段展示（C2）与「加载更多」
// 分页交互（D1 游标的前端入口）。
// Task 7：费用悬浮提示——纯函数 formatCostBreakdown 的排版断言
//（NDataTable 虚拟滚动在测试环境不渲染行，与既有用例同口径）。
import { afterEach, describe, expect, it } from "vitest";
import { nextTick } from "vue";
import { mount } from "@vue/test-utils";
import { defineComponent, h, type VNode } from "vue";
import { NTag, NTooltip } from "naive-ui";
import EventTable from "./EventTable.vue";
import GroupCostBreakdownTooltip from "./GroupCostBreakdownTooltip.vue";
import {
  projectLabel,
  type EventCostBreakdown,
  type EventList,
  type EventRow,
  type Group,
  type RollupRowMeta,
} from "../types";
import { formatCostBreakdownRows, formatCostBreakdownText } from "../lib/costBreakdown";
import { UNIT_PRICE_SUFFIX_AFTER_AMOUNT } from "../lib/tokenDisplay";

function row(over: Partial<EventRow> = {}): EventRow {
  return {
    ts: "2026-10-05 10:00:00",
    record_id: "m1",
    cursor: "2026-10-05T10:00:00Z|m1",
    agent: "codex",
    model: "gpt-x",
    session_id: "s",
    project: "C:/work/alpha",
    input: 1,
    output: 1,
    cache_write: 0,
    cache_read: 0,
    cost_usd: 0,
    ...over,
  };
}

function list(rows: EventRow[], total: number): EventList {
  return { query_id: "q", pricing_revision: "rev", rows, total, warnings: [] };
}

/** Task 7 fixture：外置来源、完整匹配、峰谷档命中的高档请求（部分缺价）。 */
function highTierBd(): EventCostBreakdown {
  return {
    matched: {
      raw_key: "nano-gpt/qwen/qwen3.8-27b-obliterated:thinking",
      channel: "nano-gpt",
      source: "external",
      matched_key: "qwen3-8-27b-obliterated:thinking",
      match_mode: "full",
      candidate_count: 2,
      reason: "highest_complete_cost",
      schedule_label: "peak",
      schedule_timezone: "Asia/Shanghai",
      request_at: "2026-01-05T04:00:00Z",
    },
    basis: "prompt_tokens",
    basis_value: 277_001,
    segment_label: ">272K",
    lines: [
      { kind: "input", tokens: 272_001, unit_price: 8, subtotal: 2.176008, priced: true },
      { kind: "output", tokens: 1_000, unit_price: 30, subtotal: 0.03, priced: true },
      { kind: "cache_write", tokens: 0, unit_price: 10, subtotal: 0, priced: true },
      { kind: "cache_read", tokens: 5_000, unit_price: null, subtotal: 0, priced: false },
    ],
    cost_usd: 2.206008,
    unknown: { input: 0, output: 0, cache_write: 0, cache_read: 5_000 },
    complete: false,
  };
}

function lowTierBd(): EventCostBreakdown {
  const bd = highTierBd();
  return {
    ...bd,
    matched: { ...bd.matched, schedule_label: null, schedule_timezone: null },
    basis_value: 130_000,
    segment_label: null,
    lines: [
      { kind: "input", tokens: 100_000, unit_price: 4, subtotal: 0.4, priced: true },
      { kind: "output", tokens: 50_000, unit_price: 20, subtotal: 1.0, priced: true },
      { kind: "cache_write", tokens: 10_000, unit_price: 5, subtotal: 0.05, priced: true },
      { kind: "cache_read", tokens: 20_000, unit_price: 0.4, subtotal: 0.008, priced: true },
    ],
    cost_usd: 1.458,
    unknown: { input: 0, output: 0, cache_write: 0, cache_read: 0 },
    complete: true,
  };
}

const text = (bd: EventCostBreakdown) => formatCostBreakdownText(bd);

describe("EventTable（D1 分页 / C2 项目列）", () => {
  it("project_label_visible：项目列取路径末段（NDataTable 虚拟滚动在测试环境不渲染行，纯函数验证）", () => {
    // 正斜杠 / 反斜杠 / 尾部斜杠 / 无分隔符（slug、占位名）
    expect(projectLabel("C:/work/alpha")).toBe("alpha");
    expect(projectLabel("C:\\work\\beta")).toBe("beta");
    expect(projectLabel("D:/other/alpha/")).toBe("alpha");
    expect(projectLabel("(根目录)")).toBe("(根目录)");
    expect(projectLabel("my-slug")).toBe("my-slug");
  });

  it("scroll loading forwards remote requests without manual paging", async () => {
    const w = mount(EventTable, {
      props: { list: list([row()], 300), filterLabel: "", more: true },
    });
    const scroll = w.findComponent({ name: "ScrollList" });
    expect(scroll.props("more")).toBe(true);
    expect(scroll.props("total")).toBe(300);
    scroll.vm.$emit("load-more");
    expect(w.emitted("load-more")).toHaveLength(1);
    expect(w.findAll("button")).toHaveLength(0);
  });

  it("complete lists do not request another page", () => {
    const w = mount(EventTable, { props: { list: list([row()], 1), filterLabel: "" } });
    expect(w.findComponent({ name: "ScrollList" }).props("more")).toBe(false);
  });

  it("blocked pagination remains visible and reaches the scroll loader", async () => {
    const w = mount(EventTable, {
      props: {
        list: list([row()], 300),
        filterLabel: "",
        more: true,
        moreBlockedHint: "refresh required",
      },
    });
    expect(w.text()).toContain("refresh required");
    expect(w.findComponent({ name: "ScrollList" }).props("blocked")).toBe("refresh required");
    await w.setProps({ moreBlockedHint: undefined });
    expect(w.text()).not.toContain("refresh required");
  });
});

describe("EventTable 费用悬浮（Task 7）", () => {
  it("高档请求：来源/模型、渠道、匹配方式与候选最高费用说明可见", () => {
    const t = text(highTierBd());
    expect(t).toContain("匹配模型 nano-gpt/qwen/qwen3.8-27b-obliterated:thinking");
    expect(t).toContain("计价来源 外置价格表");
    expect(t).toContain("渠道 nano-gpt");
    expect(t).toContain("完整匹配");
    expect(t).toContain("候选 2 条（完整 ?/不完整 ?），在完整候选中取最高费用");
  });

  it("请求时间、时间档及时区可见；无峰谷规则时明确说明", () => {
    expect(text(highTierBd())).toContain("请求时间 2026-01-05T04:00:00Z");
    expect(text(highTierBd())).toContain("时间档 peak（时区 Asia/Shanghai）");
    expect(text(lowTierBd())).toContain("时间档 无峰谷规则");
  });

  it("prompt 度量式 = input + cache_write + cache_read = basis_value", () => {
    expect(text(highTierBd())).toContain(
      "prompt tokens：输入（扣除缓存） 272,001 + 缓存写 0 + 缓存命中 5,000 = 总输入 277,001",
    );
    expect(text(lowTierBd())).toContain(
      "prompt tokens：输入（扣除缓存） 100,000 + 缓存写 10,000 + 缓存命中 20,000 = 总输入 130,000",
    );
  });

  it("命中档位可见：高档显示分段标签，低档显示基础价档", () => {
    expect(text(highTierBd())).toContain("命中档位 >272K");
    expect(text(lowTierBd())).toContain("命中档位 基础价档");
  });

  it("每个分项展示 token、USD/百万单价与小计；金额无二进制浮点长尾", () => {
    const t = text(highTierBd());
    expect(t).toContain("输入（扣除缓存） 272,001 × $8/M = $2.176008");
    expect(t).toContain("输出 1,000 × $30/M = $0.03");
    expect(t).toContain("缓存写 0 × $10/M = $0.00");
    expect(t).not.toMatch(/2\.1760080\d*0000/);
    expect(t).not.toContain("0.030000000000000002");
  });

  it("未计价分项有明确文案且标注 unknown；总价与缺价说明可见", () => {
    const rows = formatCostBreakdownRows(highTierBd());
    const unknownRow = rows.find((l) => l.label === "缓存命中");
    expect(unknownRow).toBeDefined();
    expect(unknownRow!.value).toContain("缺少单价");
    expect(unknownRow!.unknown).toBe(true);
    const t = formatCostBreakdownText(highTierBd());
    expect(t).toContain("估算合计 $2.206008");
    expect(t).toContain("未计价：缺价 ≠ 免费：未计价 token 不计入合计");
    // 完整计价请求不出缺价说明。
    expect(text(lowTierBd())).not.toContain("未计价");
  });

  it("cost_usd 列仍按原格式渲染；旧响应（无 breakdown）不崩溃", () => {
    const w = mount(EventTable, {
      props: {
        list: list(
          [
            row({ cost_usd: 2.206008, cost_breakdown: highTierBd() }),
            row({ record_id: "m2", cost_usd: 1.458, cost_breakdown: null }),
            row({ record_id: "m3", cost_usd: null }),
          ],
          3,
        ),
        filterLabel: "",
      },
    });
    // 挂载即无异常（行渲染交给 NDataTable；列渲染函数经类型检查覆盖）。
    expect(w.exists()).toBe(true);
  });
});

// 设计系统 Task 5：明细表列语义（对齐/数字/省略列）。
describe("EventTable 表格语义（设计系统 Task 5）", () => {
  function exposed(w: ReturnType<typeof mount>) {
    return w.vm as unknown as {
      columns: { key: string; align?: string; className?: string; ellipsis?: unknown }[];
    };
  }

  it("数字列居中且使用 tabular 数字类；模型列不强制固定布局", () => {
    const w = mount(EventTable, { props: { list: list([row()], 1), filterLabel: "" } });
    const cols = exposed(w).columns;
    for (const key of ["input", "output", "cache_write", "cache_read", "cost_usd"]) {
      const c = cols.find((x) => x.key === key);
      expect(c, `${key} 列存在`).toBeDefined();
      expect(c!.align).toBe("center");
      expect(c!.className).toContain("ts-num");
    }
    const model = cols.find((x) => x.key === "model");
    expect(model!.ellipsis).toBeUndefined();
  });

  it("R10 same_second_requests_have_distinct_row_keys：同秒同会话两行身份互异", () => {
    // 旧拼法（ts|agent|model|session）在同秒同会话时冲突——两条请求会
    // 共用费用浮层状态。行身份必须 = 后端唯一游标（完整精度时间 +
    // record_id）。
    const r1 = row({ ts: "2026-10-05 10:00:00", cursor: "2026-10-05T10:00:00.123450Z|m1" });
    const r2 = row({
      ts: "2026-10-05 10:00:00",
      cursor: "2026-10-05T10:00:00.234560Z|m2",
    });
    // fixture 前提：后端游标互异
    expect(r1.cursor).not.toBe(r2.cursor);
    // 从组件实际取 row-key 函数断言
    const vm = mount(EventTable, {
      props: { list: list([r1, r2], 2), filterLabel: "" },
    }).vm as unknown as { rowKey: (r: object) => string };
    expect(vm.rowKey(r1)).not.toBe(vm.rowKey(r2));
    expect(vm.rowKey(r1)).toBe(r1.cursor);
    expect(vm.rowKey(r2)).toBe(r2.cursor);
  });

  it("跨查询刷新：分页游标随 query_id/ridx 变化时，原生请求与 CCS 日汇总的行键保持稳定", () => {
    const nativeQ1 = row({
      ts: "2026-10-05 10:00:00",
      row_id: "event:101",
      cursor: JSON.stringify({
        v: 2,
        qid: "q-1",
        mfp: "m-1",
        dfp: "d-1",
        ts: "2026-10-05T02:00:00Z",
        rid: "m1",
        seq: 0,
      }),
    });
    const nativeQ2 = row({
      ts: "2026-10-05 10:00:00",
      row_id: "event:101",
      cursor: JSON.stringify({
        v: 2,
        qid: "q-2",
        mfp: "m-1",
        dfp: "d-1",
        ts: "2026-10-05T02:00:00Z",
        rid: "m1",
        seq: 0,
      }),
    });
    const nativeSibling = row({
      ts: "2026-10-05 10:00:00",
      row_id: "event:102",
      cursor: JSON.stringify({
        v: 2,
        qid: "q-2",
        mfp: "m-1",
        dfp: "d-1",
        ts: "2026-10-05T02:00:00Z",
        rid: "m2",
        seq: 1,
      }),
    });
    const rollupMeta = {
      day: "2026-10-05",
      source_tz: "Asia/Shanghai",
      source: "ccs",
      requests: 12,
      label: "Claude Opus 4.7",
      models: ["claude-opus-4-7"],
      cost_usd: 1.5,
      cost_detail: "rollup_only" as const,
      unknown_pricing: false,
      unknown_tokens: { input: 0, output: 0, cache_write: 0, cache_read: 0 },
      cost_partially_unknown: false,
      has_estimated_cost: true,
      cache_write_split_estimated: false,
      cache_price_zero_estimated: false,
    };
    const rollupId = `rollup:${JSON.stringify(["2026-10-05", "claudeopus47", "Asia/Shanghai", "claude-code"])}`;
    const rollupQ1 = row({
      ts: "2026-10-05",
      record_id: "",
      model: "claudeopus47",
      row_id: rollupId,
      cursor: JSON.stringify({
        v: 2,
        qid: "q-1",
        mfp: "m-1",
        dfp: "d-1",
        ts: "2026-10-05",
        rid: "",
        seq: 0,
        kind: "rollup",
        ridx: 0,
      }),
      rollup: rollupMeta,
    });
    const rollupQ2 = row({
      ts: "2026-10-05",
      record_id: "",
      model: "claudeopus47",
      row_id: rollupId,
      cursor: JSON.stringify({
        v: 2,
        qid: "q-2",
        mfp: "m-1",
        dfp: "d-1",
        ts: "2026-10-05",
        rid: "",
        seq: 0,
        kind: "rollup",
        ridx: 3,
      }),
      rollup: rollupMeta,
    });
    const vm = mount(EventTable, {
      props: { list: list([nativeQ1, rollupQ1], 2), filterLabel: "" },
    }).vm as unknown as { rowKey: (r: object) => string };
    expect(nativeQ1.cursor).not.toBe(nativeQ2.cursor);
    expect(rollupQ1.cursor).not.toBe(rollupQ2.cursor);
    expect(vm.rowKey(nativeQ1)).toBe("event:101");
    expect(vm.rowKey(nativeQ2)).toBe("event:101");
    expect(vm.rowKey(nativeSibling)).toBe("event:102");
    expect(vm.rowKey(rollupQ1)).toBe(rollupId);
    expect(vm.rowKey(rollupQ2)).toBe(rollupId);
  });

  it("卡片化：外层 .ts-card + 卡头「请求明细」，提示行不再用 opacity 压低", () => {
    const w = mount(EventTable, { props: { list: list([row()], 1), filterLabel: "" } });
    expect(w.find("section.ts-card").exists()).toBe(true);
    expect(w.find(".card-title").text()).toContain("请求明细");
    expect(w.find(".table-hint").exists()).toBe(true);
    expect(w.html()).not.toContain("opacity: 0.6");
  });

  it("下钻筛选在卡头显示为可关闭筛选标签，关闭 emit clear-filter", async () => {
    const w = mount(EventTable, {
      props: { list: list([row()], 1), filterLabel: "model: gpt-x", filterClosable: true },
    });
    const chip = w.find(".filter-chip");
    expect(chip.exists()).toBe(true);
    expect(chip.text()).toContain("model: gpt-x");
    await chip.trigger("click");
    expect(w.emitted("clear-filter")).toHaveLength(1);
  });
});

// 设计系统 Task 6：费用明细玻璃浮层——触发路径、浮层视觉、分段结构。
describe("EventTable 费用浮层（设计系统 Task 6）", () => {
  /// 取费用列 render 的 VNode（NTooltip）——行级渲染在测试环境不可达，
  /// 与既有用例同口径直接调列渲染函数。

  // UX03 重构：费用触发器提取为 CostBreakdownTooltip（事件转发给父层
  // 持有的三态状态）。以下断言 EventTable 列渲染的**状态协调**：
  // toggle/hover/escape 事件正确驱动 show 翻转；组件内部的键盘/焦点
  // 语义由下方真实挂载测试覆盖。
  it("费用浮层状态协调：toggle 打开/Escape 关闭、hover 跟随指针", async () => {
    const w = mount(EventTable, {
      props: {
        list: list([row({ cost_usd: 2.206008, cost_breakdown: highTierBd() })], 1),
        filterLabel: "",
      },
    });
    const propsOf = (): Record<string, unknown> => {
      const cols = (
        w.vm as unknown as { columns: { key: string; render?: (r: object) => unknown }[] }
      ).columns;
      const cost = cols.find((c) => c.key === "cost_usd")!;
      const vnode = cost.render!(
        row({ cost_usd: 2.206008, cost_breakdown: highTierBd() }),
      ) as VNode;
      return vnode.props as Record<string, unknown>;
    };
    let p = propsOf();
    expect(p.open).toBe(false);
    expect(typeof p.onToggle).toBe("function");
    expect(typeof p.onEscape).toBe("function");
    // click（toggle）打开
    (p.onToggle as () => void)();
    await nextTick();
    p = propsOf();
    expect(p.open, "toggle 后 show 翻转").toBe(true);
    // Escape 关闭
    (p.onEscape as () => void)();
    await nextTick();
    expect((propsOf() as Record<string, unknown>).open).toBe(false);
    // hover 跟随指针
    (propsOf()["onHover-enter"] as () => void)();
    await nextTick();
    expect((propsOf() as Record<string, unknown>).open).toBe(true);
    (propsOf()["onHover-leave"] as () => void)();
    await nextTick();
    expect((propsOf() as Record<string, unknown>).open).toBe(false);
  });
});

// UX03：费用触发器真实浮层可访问性——名称含当前请求金额、描述关联
// 指向打开时的存在节点、Escape 关闭且焦点保留、focus 保持时鼠标离开
// 不关闭。CostBreakdownTooltip 提取后可直接挂载真实组件。
import { flushPromises } from "@vue/test-utils";
import { computed, ref } from "vue";
import CostBreakdownTooltip from "./CostBreakdownTooltip.vue";

describe("EventTable 费用触发器可访问性（UX03）", () => {
  function bd(): EventCostBreakdown {
    return {
      matched: {
        raw_key: "nano-gpt/qwen/x",
        channel: "nano-gpt",
        source: "external",
        matched_key: "x",
        match_mode: "full",
        candidate_count: 1,
        reason: "highest_complete_cost",
        schedule_label: null,
        schedule_timezone: null,
        request_at: "2026-01-05T04:00:00Z",
      },
      basis: "prompt_tokens",
      basis_value: 277_001,
      segment_label: null,
      lines: [
        { kind: "input", tokens: 272_001, unit_price: 8, subtotal: 2.176008, priced: true },
        { kind: "cache_read", tokens: 5_000, unit_price: null, subtotal: 0, priced: false },
      ],
      cost_usd: 2.206008,
      unknown: { input: 0, output: 0, cache_write: 0, cache_read: 5_000 },
      complete: false,
      excluded_candidate_warning: null,
    };
  }

  const TIP_STYLE =
    "box-sizing: border-box; max-width: min(480px, calc(100vw - 32px)); backdrop-filter: var(--ts-glass-blur-popover); border-radius: var(--ts-radius-popover);";

  /** 真实挂载：父层持有三态状态（与 EventTable 的 hoverKey/focusKey/
   * pinnedKey 同构——hover-leave 只清 hover，focus 在时保持打开）。 */
  function mountCell() {
    const hover = ref(false);
    const focus = ref(false);
    const pinned = ref(false);
    const Host = defineComponent({
      setup() {
        const open = computed(() => hover.value || focus.value || pinned.value);
        return () =>
          h(CostBreakdownTooltip, {
            cost: 2.206008,
            breakdown: bd(),
            open: open.value,
            // RC06：外部点击只在**固定态**生效（hover/focus 各自独立）。
            pinned: pinned.value,
            tooltipStyle: TIP_STYLE,
            "onHover-enter": () => (hover.value = true),
            "onHover-leave": () => (hover.value = false),
            "onFocus-enter": () => (focus.value = true),
            "onFocus-leave": () => (focus.value = false),
            onToggle: () => (pinned.value = !pinned.value),
            onEscape: () => {
              hover.value = false;
              focus.value = false;
              pinned.value = false;
            },
          });
      },
    });
    const host = mount(Host, { attachTo: document.body });
    // RC06：触发器是原生 button（浏览器内建 Enter/Space 激活）。
    const trigger = host.find("button.cost-trigger");
    return { host, trigger };
  }

  function tipVisible(): boolean {
    const tips = Array.from(document.querySelectorAll<HTMLElement>(".cost-tooltip"));
    return tips.some((el) => {
      let node: HTMLElement | null = el;
      while (node) {
        if (getComputedStyle(node).display === "none") return false;
        node = node.parentElement;
      }
      return true;
    });
  }

  async function waitTip(shown: boolean): Promise<void> {
    const deadline = Date.now() + 1000;
    while (Date.now() < deadline) {
      if (tipVisible() === shown) return;
      await flushPromises();
      await new Promise((r) => setTimeout(r, 10));
    }
    expect(tipVisible(), `费用浮层应${shown ? "出现" : "消失"}于文档`).toBe(shown);
  }

  afterEach(() => {
    document.body.innerHTML = "";
  });

  it.each([
    { priced: false, text: "未知" },
    { priced: true, text: "$0.00" },
  ])("实际用量费用不明与显式零费率不混淆：$text", ({ priced, text }) => {
    const w = mount(CostBreakdownTooltip, {
      props: {
        cost: 0,
        breakdown: {
          ...bd(),
          cost_usd: 0,
          lines: [
            {
              kind: "cache_write",
              tokens: 150,
              unit_price: priced ? 0 : null,
              subtotal: 0,
              priced,
            },
          ],
          unknown: { input: 0, output: 0, cache_write: priced ? 0 : 150, cache_read: 0 },
          complete: priced,
        },
        open: false,
        pinned: false,
      },
    });
    expect(w.find(".cost-trigger").text()).toBe(text);
    w.unmount();
  });

  it("cost_trigger_exposes_amount_and_description：名称含金额、描述指向存在节点", async () => {
    const { host, trigger } = mountCell();
    expect(trigger.exists(), "费用触发器应存在").toBe(true);
    expect(trigger.attributes("aria-label")).toBe("估算费用 $2.21，查看计算明细");
    expect(trigger.attributes("aria-describedby")).toBeUndefined();
    await trigger.trigger("focus");
    await waitTip(true);
    const descId = trigger.attributes("aria-describedby")!;
    expect(descId).toBeTruthy();
    expect(document.getElementById(descId), "描述节点必须存在").not.toBeNull();
    expect(document.getElementById(descId)!.textContent).toContain("估算合计");
    host.unmount();
  });

  it("tooltip_escape_closes_without_losing_trigger：Escape 关闭且焦点保留", async () => {
    const { host, trigger } = mountCell();
    // 真实键盘路径：focus 进入 → 鼠标掠过再离开（focus 分支不受影响）
    // → Escape 关闭 → 焦点仍持有且不循环重开。
    await (trigger.element as HTMLElement).focus();
    await trigger.trigger("focus");
    await waitTip(true);
    expect(document.activeElement).toBe(trigger.element);
    await trigger.trigger("mouseenter");
    await trigger.trigger("mouseleave");
    await flushPromises();
    expect(tipVisible(), "focus 在时鼠标离开不得关闭").toBe(true);
    await trigger.trigger("keydown", { key: "Escape" });
    await waitTip(false);
    // Escape 关闭不移动焦点：触发器仍持有文档焦点。
    expect(document.activeElement).toBe(trigger.element);
    // 关闭后不因焦点保持而循环重开。
    await flushPromises();
    expect(tipVisible()).toBe(false);
    host.unmount();
  });

  // RC06：触发器改为原生 button —— Enter/Space 由浏览器合成一次 click，
  // 组件不得再手写 keydown 处理（否则重复 toggle）。复核现象：Escape 后
  // 焦点保留，但 Enter/Space 都无法重新打开浮层。
  it("cost_tooltip_reopens_with_enter_and_space_after_escape", async () => {
    const { host, trigger } = mountCell();
    expect(trigger.element.tagName, "触发器应为原生 button").toBe("BUTTON");
    expect(trigger.attributes("type")).toBe("button");
    // focus 打开
    await (trigger.element as HTMLElement).focus();
    await trigger.trigger("focus");
    await waitTip(true);
    // Escape 关闭且焦点不离开触发器
    await trigger.trigger("keydown", { key: "Escape" });
    await waitTip(false);
    expect(document.activeElement).toBe(trigger.element);
    // 单独 keydown 不得 toggle（证明没有会与原生重复的手写键盘处理）
    for (const key of ["Enter", " "]) {
      await trigger.trigger("keydown", { key, preventDefault: () => {} } as never);
      await flushPromises();
      expect(tipVisible(), `单独 keydown(${key}) 不得 toggle`).toBe(false);
    }
    // 浏览器为 Enter 合成的一次 click → 重新打开
    await trigger.trigger("click");
    await waitTip(true);
    await trigger.trigger("click");
    await waitTip(false);
    // Space 的合成 click 同样能打开
    await trigger.trigger("click");
    await waitTip(true);
    host.unmount();
  });

  // RC06：费用浮层的外部点击关闭（复核现象：只有帮助浮层能外部关闭，
  // 费用浮层依赖的 NTooltip clickoutside 在 trigger="manual" 下不生效）。
  it("cost_tooltip_closes_on_outside_click", async () => {
    const { host, trigger } = mountCell();
    // 点击固定 → 打开
    await trigger.trigger("click");
    await waitTip(true);
    const descId = trigger.attributes("aria-describedby");
    expect(descId, "固定态必须有描述关联").toBeTruthy();
    // 移开指针（hover 结束，但 pinned 仍在 → 不得关闭）
    await trigger.trigger("mouseleave");
    await flushPromises();
    expect(tipVisible(), "固定态下移开指针不得关闭").toBe(true);
    // 点击浮层与触发器之外的位置 → 关闭并清除描述关联
    const outside = document.createElement("div");
    outside.id = "rc06-outside-target";
    document.body.appendChild(outside);
    outside.dispatchEvent(new MouseEvent("click", { bubbles: true }));
    await flushPromises();
    await waitTip(false);
    expect(trigger.attributes("aria-describedby"), "关闭后描述关联清除").toBeUndefined();
    // 触发器仍可再次激活
    await trigger.trigger("click");
    await waitTip(true);
    host.unmount();
  });

  // RC06/RC07：浮层自身说明单价量纲，且部分计价状态出现在内容里。
  it("cost_tooltip_states_unit_and_partial_status", async () => {
    const { host, trigger } = mountCell();
    await trigger.trigger("focus");
    await waitTip(true);
    const body = document.getElementById(trigger.attributes("aria-describedby")!);
    expect(body, "描述节点必须存在").not.toBeNull();
    const text = body!.textContent ?? "";
    // 量纲来自单一来源，且写在浮层内部（不是只在列头/注释里）
    expect(text).toContain("USD / 1M token");
    expect(text).toContain("每百万 token");
    // 公式行的单位与 UNIT_PRICE_SUFFIX 同源
    expect(text).toContain(`${UNIT_PRICE_SUFFIX_AFTER_AMOUNT} =`);
    // 未完成计价（fixture complete=false）必须显式说明，不伪装成完整金额
    expect(text).toContain("未计价");
    host.unmount();
  });

  it("浮层视觉：真实挂载后 480px border-box + 玻璃模糊 + 公式区实色衬底", async () => {
    const { host, trigger } = mountCell();
    await trigger.trigger("focus");
    await waitTip(true);
    // naive 把 tooltipStyle 放到浮层容器上；沿 .cost-tooltip 祖先找
    const tip = Array.from(document.querySelectorAll<HTMLElement>(".cost-tooltip")).find((el) => {
      let node: HTMLElement | null = el;
      while (node) {
        if (getComputedStyle(node).display !== "none") return true;
        node = node.parentElement;
      }
      return false;
    });
    expect(tip, "浮层应可见").toBeDefined();
    let styled: HTMLElement | null = tip!;
    let foundBox = false;
    while (styled) {
      if (getComputedStyle(styled).boxSizing === "border-box") foundBox = true;
      styled = styled.parentElement;
    }
    expect(foundBox, "浮层链路存在 border-box（480px 上限按 border-box 计算）").toBe(true);
    // 公式区（bd-formula 实色衬底）渲染在浮层内容中（teleport 到 body）。
    expect(document.body.innerHTML).toContain("bd-formula");
    expect(document.body.innerHTML).toContain("ts-card-solid");
    host.unmount();
  });
});

// v0.9.4：CCS 日汇总下钻行——日粒度展示、来源列、合并渠道说明、被覆盖
// 请求标记，费用列复用分组浮层（与聚合行同一依据）。行渲染在测试环境
// 不可达，与既有用例同口径直接调列渲染函数。
describe("EventTable 日汇总下钻行（v0.9.4）", () => {
  function rollupMeta(over: Partial<RollupRowMeta> = {}): RollupRowMeta {
    return {
      day: "2026-05-28",
      source_tz: "Asia/Shanghai",
      source: "ccs",
      requests: 223,
      label: "Claude Opus 4.7",
      models: ["anthropic/claude-opus-4-7", "claude-opus-4-7"],
      cost_usd: 1.5,
      total_cost_usd: 1.5,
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
      ...over,
    };
  }

  function rollupRow(over: Partial<EventRow> = {}): EventRow {
    return row({
      ts: "2026-05-28",
      record_id: "",
      cursor:
        '{"v":2,"qid":"q","mfp":"m","dfp":"d","ts":"2026-05-28","rid":"","seq":0,"kind":"rollup","ridx":0}',
      agent: "claude-code",
      model: "claudeopus47",
      session_id: "",
      project: "",
      input: 100,
      output: 200,
      cache_write: 300,
      cache_read: 400,
      cost_usd: 1.5,
      cost_breakdown: null,
      rollup: rollupMeta(),
      ...over,
    });
  }

  function mountWith(r: EventRow) {
    return mount(EventTable, { props: { list: list([r], 1), filterLabel: "" } });
  }

  function renderOf(w: ReturnType<typeof mount>, key: string, r: EventRow): VNode | string {
    const cols = (
      w.vm as unknown as { columns: { key: string; render?: (r: object) => unknown }[] }
    ).columns;
    return cols.find((c) => c.key === key)!.render!(r) as VNode | string;
  }

  it("rollup_row_stays_day_granularity：时间列只到统计日 + 日汇总标签，应用列 = 来源名，项目不补造", () => {
    const r = rollupRow();
    const w = mountWith(r);
    const ts = renderOf(w, "ts", r) as VNode;
    expect(ts.type).toBe("span");
    expect((ts.props as { class: string }).class).toContain("ts-rollup-time");
    const kids = ts.children as unknown[];
    expect(kids[0], "不补造时分秒").toBe("2026-05-28");
    const tag = kids[1] as VNode;
    expect(tag.type).toBe(NTag);
    expect((tag.children as { default: () => string }).default()).toBe("日汇总");
    expect(renderOf(w, "agent", r)).toBe("CCS");
    expect(renderOf(w, "project", r)).toBe("—");
  });

  it("rollup_model_shows_label_requests_and_merged_channels：展示名 + 真实请求数，悬浮见合并渠道与时区", () => {
    const r = rollupRow();
    const w = mountWith(r);
    const tip = renderOf(w, "model", r) as VNode;
    expect(tip.type).toBe(NTooltip);
    const slots = tip.children as { trigger: () => VNode; default: () => string };
    const trigger = slots.trigger();
    const kids = trigger.children as unknown[];
    expect(kids[0]).toBe("Claude Opus 4.7");
    const req = kids[1] as VNode;
    expect((req.props as { class: string }).class).toContain("ts-rollup-requests");
    expect(String(req.children)).toContain("223 次请求");
    const content = slots.default();
    expect(content).toContain("anthropic/claude-opus-4-7");
    expect(content).toContain("claude-opus-4-7");
    expect(content).toContain("Asia/Shanghai");
  });

  it("合并模型 ID 支持键盘聚焦、移开鼠标仍保持、Escape 关闭", async () => {
    const r = rollupRow({ rollup: rollupMeta({ label: "Hy3", models: ["tencent/hy3:free"] }) });
    const w = mountWith(r);
    const tip = () => renderOf(w, "model", r) as VNode;
    const vnode = tip();
    const trigger = (vnode.children as { trigger: () => VNode }).trigger();
    const handlers = trigger.props as {
      "aria-label": string;
      onFocus: () => void;
      onMouseleave: () => void;
      onKeydown: (e: KeyboardEvent) => void;
    };
    expect(handlers["aria-label"]).toContain("tencent/hy3:free");
    handlers.onFocus();
    await nextTick();
    expect(tip().props?.show).toBe(true);
    handlers.onMouseleave();
    await nextTick();
    expect(tip().props?.show).toBe(true);
    handlers.onKeydown(new KeyboardEvent("keydown", { key: "Escape" }));
    await nextTick();
    expect(tip().props?.show).toBe(false);
    w.unmount();
  });

  it("rollup_cost_reuses_group_tooltip：费用列走分组浮层，构成与聚合行同源，三态协调一致", async () => {
    const r = rollupRow();
    const w = mountWith(r);
    const cell = renderOf(w, "cost_usd", r) as VNode;
    expect(cell.type).toBe(GroupCostBreakdownTooltip);
    const p = cell.props as Record<string, unknown>;
    expect(p.displayText).toBe("$1.50");
    expect(p.unknownOnly).toBe(false);
    const g = p.group as Group;
    expect(g.key).toBe("claudeopus47");
    expect(g.cost_usd).toBe(1.5);
    expect(g.total_cost_usd).toBe(1.5);
    expect(g.has_estimated_cost).toBe(true);
    expect(g.source_cost_state).toBe("absent");
    expect(g.cost_detail).toBe("rollup_only");
    expect(g.tokens).toEqual({ input: 100, output: 200, cache_write: 300, cache_read: 400 });
    // 三态协调：toggle 打开、Escape 关闭（与请求级浮层共用 openKey）。
    (p.onToggle as () => void)();
    await nextTick();
    expect((renderOf(w, "cost_usd", r) as VNode).props!.open).toBe(true);
    ((renderOf(w, "cost_usd", r) as VNode).props!.onEscape as () => void)();
    await nextTick();
    expect((renderOf(w, "cost_usd", r) as VNode).props!.open).toBe(false);
  });

  it("rollup_unknown_cost_still_opens_basis：无费用依据显示「未知」，浮层仍可查缺项", () => {
    const r = rollupRow({
      cost_usd: null,
      rollup: rollupMeta({
        cost_usd: 0,
        total_cost_usd: null,
        has_estimated_cost: false,
        unknown_pricing: true,
        unknown_reason: "rollup_only",
        unknown_tokens: { input: 100, output: 200, cache_write: 300, cache_read: 400 },
        cost_partially_unknown: true,
      }),
    });
    const w = mountWith(r);
    const cell = renderOf(w, "cost_usd", r) as VNode;
    expect(cell.type).toBe(GroupCostBreakdownTooltip);
    const p = cell.props as Record<string, unknown>;
    expect(p.displayText).toBe("未知");
    expect(p.unknownOnly).toBe(true);
    const g = p.group as Group;
    expect(g.unknown_tokens).toEqual({
      input: 100,
      output: 200,
      cache_write: 300,
      cache_read: 400,
    });
    expect(g.unknown_reason).toBe("rollup_only");
  });

  it("covered_request_marks_day：被汇总覆盖的请求保留明细并标记已计入当日汇总", () => {
    const r = row({ covered_by_rollup: "2026-05-28" });
    const w = mountWith(r);
    const tip = renderOf(w, "ts", r) as VNode;
    expect(tip.type).toBe(NTooltip);
    const slots = tip.children as { trigger: () => VNode; default: () => string };
    const kids = slots.trigger().children as unknown[];
    expect(kids[0]).toBe(r.ts);
    const tag = kids[1] as VNode;
    expect(tag.type).toBe(NTag);
    expect((tag.children as { default: () => string }).default()).toBe("已计入汇总");
    expect(slots.default()).toContain("2026-05-28");
    expect(slots.default()).toContain("不重复计入");
  });

  it("plain_rows_keep_existing_render：普通请求行不受日汇总分支影响", () => {
    const r = row({ project: "slug" });
    const w = mountWith(r);
    expect(renderOf(w, "ts", r)).toBe(r.ts);
    expect(renderOf(w, "agent", r)).toBe("Codex");
    expect((renderOf(w, "model", r) as VNode).children).toBe("gpt-x");
    expect(renderOf(w, "project", r)).toBe("slug");
  });

  it("single_request_beyond_js_max_safe_int_matches_between_row_and_breakdown：明细表与费用浮层保持同一精确整数", async () => {
    const bigBd = highTierBd();
    bigBd.basis_value = "9007199254740993";
    bigBd.lines = [
      {
        kind: "input",
        tokens: "9007199254740993",
        unit_price: 3,
        subtotal: 27021597.76,
        priced: true,
      },
      { kind: "output", tokens: "9007199254740995", unit_price: null, subtotal: 0, priced: false },
      { kind: "cache_write", tokens: 0, unit_price: 3.75, subtotal: 0, priced: true },
      { kind: "cache_read", tokens: 0, unit_price: 0.3, subtotal: 0, priced: true },
    ];
    bigBd.complete = false;
    bigBd.unknown = { input: 0, output: "9007199254740995", cache_write: 0, cache_read: 0 };

    const r = row({
      input: "9007199254740993",
      output: "9007199254740995",
      cache_write: 0,
      cache_read: 0,
      cost_usd: 27021597.76,
      cost_breakdown: bigBd,
    });
    const w = mountWith(r);
    expect(renderOf(w, "input", r)).toBe("9,007,199,254,740,993");
    expect(renderOf(w, "output", r)).toBe("9,007,199,254,740,995");
    const cell = renderOf(w, "cost_usd", r) as VNode;
    const tip = mount(CostBreakdownTooltip, {
      props: { ...(cell.props as Record<string, unknown>), open: true } as never,
      attachTo: document.body,
    });
    try {
      await flushPromises();
      const body = document.querySelector(".cost-tooltip");
      expect(body, "费用浮层内容必须挂载到文档").not.toBeNull();
      const text = body!.textContent ?? "";
      expect(text).toContain("9,007,199,254,740,993");
      expect(text).toContain("9,007,199,254,740,995");
      expect(text).not.toContain("9,007,199,254,740,992");
      expect(text).not.toContain("9,007,199,254,740,996");
    } finally {
      tip.unmount();
      w.unmount();
      document.body.innerHTML = "";
    }
  });
});
