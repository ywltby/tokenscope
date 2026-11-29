// U04（UI 调整计划 2026-10-13）：汇总页查询状态归属。
//
// 集中持有：查询会话（含批次复用守卫）、汇总、明细、分页、快照、错误态、
// 来源状态、刷新调度。页面上**同时显示的**汇总与明细永远属于同一批次、
// 同一 `query_id`——任何时候都不拼接两个会话的数据，也不持久化这种组合。
//
// U06 补充：自动刷新调度（`usage-updated` 变化通知、60 秒时钟检查与休眠恢复、
// 批次在途合并与补发、翻页保护让位提示）与状态胶囊的"更新于"文案都在这里；
// 手动刷新与筛选变化不走自动刷新路径，也不受翻页保护限制。
//
// 与页面（`Dashboard.vue`）的分工：
// - 这里持有状态与动作；页面只做模板渲染与 UI 局部状态（通知展开等）；
// - 筛选偏好（来源 / 维度 / 时间预设 / 日粒度参与方式 / 下钻）是查询口径的
//   唯一来源，启动时同步读取、变化即写盘；视图快照只在「偏好 + 时区」逐项
//   相等时用于首帧展示，从不反向改写偏好或时区；
// - 可见性由页面用 `onActivated` / `onDeactivated` 调 `setVisible(bool)` 传入
//   （见文件末尾的说明）。
import { computed, nextTick, onUnmounted, ref, watch, type Ref } from "vue";
import { invoke } from "@tauri-apps/api/core";
import { listen } from "@tauri-apps/api/event";
import {
  AGENT_LABEL,
  SOURCE_AGENT_IDS,
  sourceIdOf,
  type AgentFilter,
  type Dim,
  type EventDrill,
  type EventList,
  type RangeView,
  type SourceStatus,
  type SummaryReport,
} from "../types";
import {
  normalizePreset,
  presetKey,
  presetToQueryParams,
  type RangePreset,
} from "../lib/rangePreset";
import { SNAPSHOT_VERSION, enqueueSnapshotSave } from "../lib/viewSnapshot";
import { errorText, isQueryExpired } from "../lib/queryError";
import { totalTokens } from "../lib/tokenUsage";
import {
  loadViewFilterState,
  normalizeDrill,
  saveViewFilters,
  viewFiltersEqual,
  type RollupsMode,
  type ViewFilters,
} from "../lib/viewFilters";
import type { CollectionPillView } from "./collectionStatus";
import { useTimezone } from "./timezone";
import { collectIntervalText, useCollectInterval } from "./collectInterval";
import { todayInTz, tzDate } from "../lib/dates";
import { t } from "../lib/translate";
import { DATA_CHANGED_EVENT } from "../lib/dataEvents";

export type { RollupsMode };

/// SF04：查询会话句柄（query_begin 返回）——同一批次的汇总/明细/分页
/// 都绑定同一 query_id；价格修订随会话冻结。
type QueryHandle = {
  queryId: string;
  generation: number;
  pricingRevision: string;
  timezone: string;
  asOf: string;
  /** U01：后端冻结的时间范围（全部时间为 null/缺省）。 */
  range?: RangeView | null;
};

/// 主筛选身份（`drill: null` = 主批次身份；带 `drill` = 明细子查询身份）。
type MainIdentity = {
  by: Dim;
  agent: AgentFilter;
  preset: RangePreset | null;
  drill: EventDrill | null;
};

/// RC02：**成功首页身份**——只有它存在时"加载更多"才有分页资格。它记录
/// 本进程内一次真实成功的首页响应所属的 query_id/价格修订/身份/批次 epoch；
/// 磁盘恢复的旧视图**不赋予**该身份，因此其旧游标（属于保存时的旧
/// query_id）不得用于当前后端会话续页。
type LiveFirstPage = {
  queryId: string;
  pricingRevision: string;
  epoch: number;
  filters: MainIdentity;
};

/// 快照落盘载荷（v12：时间以预设保存，快照不含时区）。
type SnapshotPayload = {
  v: number;
  saved_at: string;
  filters: {
    by: Dim;
    agent: AgentFilter;
    preset: RangePreset | null;
    drill: EventDrill | null;
  };
  rollups_mode: RollupsMode;
  report: SummaryReport;
  events: EventList;
};

/// 合并通知的严重级别（排序决定折叠态展示哪一条）。
export type NoticeSeverity = "error" | "warning" | "info";

export interface NoticeAction {
  label: string;
  disabled?: boolean;
  run: () => void;
}

/** 合并通知的一条：文本 + 自己的动作（动作永远留在各自的条目上）。 */
export interface NoticeItem {
  id: string;
  severity: NoticeSeverity;
  text: string;
  /** 展开后逐条列出的细节（采集警告、逐条来源异常等）。 */
  details?: string[];
  actions: NoticeAction[];
}

/**
 * 统计来源交叉冲突的稳定类型键（后端 `RollupCoverage.conflict_kinds`）
 * → 界面本地化文案。未知类型回落到通用键，不静默隐藏。
 */
const CONFLICT_KIND_KEY: Record<string, string> = {
  crossed_token_buckets: "dashboard.conflictKindCrossed",
  opposed_requests_tokens: "dashboard.conflictKindOpposed",
};

/** 折叠态头部：最高严重级别的文本 + 条数 + 可展开性。 */
export interface NoticeHeadline {
  severity: NoticeSeverity;
  count: number;
  text: string;
  expandable: boolean;
  actions: NoticeAction[];
}

export interface UsageQueryOptions {
  /** 程序触发的刷新计数（价格同步、设置保存成功等）。 */
  refreshKey: () => number;
  /** 来源异常条目的「去设置 ›」动作（由页面接到应用壳）。 */
  goSettings?: () => void;
  /** PR2：读取侧状态胶囊（null = 用查询侧胶囊兜底），由页面桥接。 */
  collectionPill?: Ref<CollectionPillView | null>;
  /** PR2：采集错误通知（独立通道，由页面桥接进合并通知）。 */
  collectionNotice?: Ref<NoticeItem | null>;
}

const SEVERITY_ORDER: Record<NoticeSeverity, number> = { error: 0, warning: 1, info: 2 };

/// 下钻提示用**中文类型名**（不再是 `model: xxx`）。
const DRILL_TYPE_KEY: Record<EventDrill["type"], string> = {
  day: "dashboard.drillDay",
  model: "dashboard.drillModel",
  project: "dashboard.drillProject",
};

/** 时区身份：`local` 解析为本机 IANA 名后再与快照的统计时区比较。 */
function resolvedTzId(value: string): string {
  if (value !== "local") return value;
  try {
    return Intl.DateTimeFormat().resolvedOptions().timeZone || "local";
  } catch {
    return "local";
  }
}

/// 明细首页规模（与 `query_events` 的 limit 一致）：翻页保护的判定基准——
/// 本会话已加载更多时，自动刷新会作废用户正在看的续页。
const EVENTS_PAGE_SIZE = 200;
/// 汇总页可见时的时钟检查周期：自然日跨日与 24h 窗口移动都靠它发现。
const CLOCK_CHECK_INTERVAL_MS = 60_000;

/// 批次来源：决定 `query_begin` 的 `collect` 与 `trigger`。
/// - `startup`：启动首批查询，先采集（与既有行为一致）；
/// - `manual`：用户明确刷新/重抓，先采集；
/// - `filter`：筛选/时间/时区变化，只读已提交历史；最近采集键不命中时由
///   后端退回采集（应用范围扩展、来源或价格配置变化）；
/// - `auto`：自动刷新（事件通知、时间窗口到期），**不重复采集**，只读已提交的历史。
type BatchSource = "startup" | "manual" | "filter" | "auto";

/// 自动刷新被让位的原因：`data` = 有新数据；`window` = 时间范围到期。
type AutoReason = "data" | "window";

/** Jiff Zoned 输出带 IANA 注释；偏移已确定时刻，Date.parse 不支持末尾注释。 */
function queryTimeMs(iso: string): number {
  return Date.parse(iso.replace(/(?<=(?:Z|[+-]\d{2}:\d{2}))\[[^\[\]]+\]$/, ""));
}

/** 时刻串在统计时区下的日历日（"YYYY-MM-DD"）；缺失/非法返回 null。 */
function dayInTz(iso: string | null | undefined, tz: string): string | null {
  if (!iso) return null;
  const ms = queryTimeMs(iso);
  if (!Number.isFinite(ms)) return null;
  return tzDate(ms, tz);
}

/** 聚合表滚动重置身份：维度、来源、时间预设、日粒度参与方式与统计时区（不含下钻）。 */
function formatSummaryResetKey(
  by: Dim,
  agent: AgentFilter,
  preset: RangePreset | null,
  rollupsMode: RollupsMode,
  timezone: string,
): string {
  return JSON.stringify([by, agent, presetKey(preset), rollupsMode, timezone]);
}

/** 请求明细滚动重置身份：来源、时间预设、日粒度参与方式、统计时区与下钻筛选（不含聚合维度）。 */
function formatEventsResetKey(
  agent: AgentFilter,
  preset: RangePreset | null,
  rollupsMode: RollupsMode,
  timezone: string,
  drill: EventDrill | null,
): string {
  return JSON.stringify([
    agent,
    presetKey(preset),
    rollupsMode,
    timezone,
    drill ? [drill.type, drill.key] : null,
  ]);
}

export function useUsageQuery(opts: UsageQueryOptions) {
  // ── 筛选偏好（决定"查什么"）────────────────────────────────
  const initialState = loadViewFilterState();
  const initial: ViewFilters = initialState.filters;
  let legacyModel = initialState.legacyModel ? (initial.drill?.key ?? null) : null;
  let applyingModelMigration = false;
  const by = ref<Dim>(initial.by);
  const agent = ref<AgentFilter>(initial.agent);
  const preset = ref<RangePreset | null>(initial.preset);
  const rollupsMode = ref<RollupsMode>(initial.rollupsMode);
  const drill = ref<EventDrill | null>(initial.drill);
  /// U01：本批次后端回传的冻结范围——日期按钮的标签/悬停提示与汇总数字同源。
  const batchRange = ref<RangeView | null>(null);
  const { tz } = useTimezone();

  // ── 数据与状态 ──────────────────────────────────────────
  const report = ref<SummaryReport | null>(null);
  const events = ref<EventList | null>(null);
  const loading = ref(false);
  const eventsLoading = ref(false);
  const moreLoading = ref(false);
  const summaryError = ref<string | null>(null);
  const eventsError = ref<string | null>(null);
  /// G-P3-4：明细失败发生在首页还是追加页——追加失败的原地重试必须仍走
  /// 追加，不把已累积分页重置回首页。
  const eventsFailureWasAppend = ref(false);
  const stale = ref(false);
  const cachedAt = ref<string | null>(null);
  const currentQuery = ref<QueryHandle | null>(null);
  const displayedQuery = ref<QueryHandle | null>(null);
  /// 当前已展示批次各自对应的稳定筛选身份：同筛选下后台/手动刷新不变化，
  /// 切换维度（聚合表）、来源/时间范围/日粒度/时区（双表）或下钻（明细表）时
  /// 随批次提交原子切换，驱动对应 ScrollList 回顶部。
  const summaryResetKey = ref<string>(
    formatSummaryResetKey(
      initial.by,
      initial.agent,
      initial.preset,
      initial.rollupsMode,
      resolvedTzId(tz.value),
    ),
  );
  const eventsResetKey = ref<string>(
    formatEventsResetKey(
      initial.agent,
      initial.preset,
      initial.rollupsMode,
      resolvedTzId(tz.value),
      initial.drill,
    ),
  );
  // 新批次两侧先暂存，展示结果只在同一会话齐备后一起替换。
  let stagedReport: SummaryReport | null = null;
  let stagedEvents: EventList | null = null;
  function publishBatch(): void {
    if (!stagedReport || !stagedEvents || !currentQuery.value) return;
    if (
      stagedReport.query_id !== currentQuery.value.queryId ||
      stagedEvents.query_id !== currentQuery.value.queryId ||
      stagedReport.pricing_revision !== stagedEvents.pricing_revision
    )
      return;
    const sk = summaryKey ?? mainIdentity();
    const ek = eventsKey.value ?? eventIdentity();
    const resolvedTz = currentQuery.value.timezone || resolvedTzId(tz.value);
    summaryResetKey.value = formatSummaryResetKey(
      sk.by,
      sk.agent,
      sk.preset,
      batchRollups,
      resolvedTz,
    );
    eventsResetKey.value = formatEventsResetKey(
      ek.agent,
      ek.preset,
      batchRollups,
      resolvedTz,
      ek.drill,
    );
    report.value = stagedReport;
    events.value = stagedEvents;
    displayedQuery.value = currentQuery.value;
    batchRange.value = currentQuery.value.range ?? null;
    stale.value = false;
    saveSnapshot();
  }
  /// RC02：当前批次是否已成功建立后端会话（begin 成功）。
  const sessionReady = ref(false);
  const liveFirstPage = ref<LiveFirstPage | null>(null);

  const hasMore = computed(() => !!events.value && events.value.rows.length < events.value.total);

  // F01/F03：汇总与明细各自持有请求代次（曾共用一个 runSeq，两个 immediate
  // watcher 依次启动使后者作废前者，首屏永远转圈或停在旧快照）；refreshEpoch
  // 是共享刷新批次，两条查询携带同一 epoch，请求代次只负责丢弃旧响应。
  let summarySeq = 0;
  let eventsSeq = 0;
  let refreshEpoch = 0;
  let summaryBatchEpoch = -1;
  let eventsBatchEpoch = -1;
  // SF05/SF04：每批次共享一次 begin_query Promise，汇总/明细并发读取同一会话。
  let beginPromise: Promise<QueryHandle | null> | null = null;
  let beginEpoch = -1;
  /// H08：本批次捕获的日粒度参与方式（与 begin 同一时刻读取）。
  let batchRollups: RollupsMode = "auto";
  // R04：实例 disposal——卸载后晚到的响应不得更新状态或落盘快照。
  let disposed = false;
  // R04：汇总/明细各自的**请求时捕获身份**（不可变）——响应返回时不再读当前
  // 筛选冒充请求身份（混代数据保存的根因）。
  let summaryKey: MainIdentity | null = null;
  const eventsKey = ref<MainIdentity | null>(null);

  // ── 可见性与刷新调度（U04/U06）────────────────────────────
  /// 汇总页是否可见（KeepAlive 停用期间为 false）。
  const visible = ref(true);
  let pageVisible = true;
  let hostVisible = true;
  let nativeVisibilityKnown = false;
  let documentVisible = typeof document === "undefined" || document.visibilityState !== "hidden";
  /// 待刷新标记：隐藏期间的所有刷新触发都只置位，回到页面时合并成一批。
  const pendingRefresh = ref(false);
  let pendingManual = false;
  let pendingFilter = false;
  let pendingAuto: AutoReason | null = null;
  /// U06：最近一次已知的历史库代次——收到的 `usage-updated` 与查询句柄的
  /// `generation` 两者取最大（只反映"历史库到哪一代"）。
  const latestGeneration = ref(0);
  /// U06：自动刷新让位时显示的提示按钮文案来源（`null` = 无提示）。
  /// 翻页保护下不刷新，改为提示；点击提示等同手动刷新。
  const refreshHint = ref<AutoReason | null>(null);
  /// U06：本会话是否已成功追加过明细页（翻页保护的另一半：已有续页内容）。
  const appendedInSession = ref(false);
  /// U06：批次调度状态。
  /// - `batchSource`：本批次的触发来源（决定 `collect`/`trigger` 参数）；
  /// - `batchInFlight`：本批次尚未结束的请求数（2 = 汇总 + 明细首页）；
  /// - `batchSettled`：本批次是否已判定完成（防止追加页结束时重复判定）；
  /// - `notifiedGeneration`：收到的 `usage-updated` 代次最大值；
  /// - `notifiedAtBatchStart`：本批次开始时的 `notifiedGeneration`——两者不同
  ///   即"批次执行期间历史库又有写入"，批次完成后补发一批。
  let batchSource: BatchSource = "startup";
  /// 程序触发（价格同步、来源保存、重扫、导入）要求下一批**先采集**。
  /// 即使下一批是筛选变化，也不能复用同步前的价格/来源快照；成功后消费，
  /// 失败保留给重试。
  let collectRequestSeq = 0;
  let consumedCollectSeq = 0;
  /// 同一次设置写入的两个信号（refreshKey prop 与文档事件）只排一批：
  /// 先到者调度，后到者若 token 相同视为回声（只同步基线）。
  let lastHandledChangeToken: number | null = null;
  /// 最近一次已处理的程序刷新键：KeepAlive 停用期间 props 更新不可靠，
  /// 激活帧还要再比较一次，避免漏掉价格同步/来源保存。
  let lastRefreshKey = opts.refreshKey();
  let batchInFlight = 0;
  let batchSettled = true;
  let notifiedGeneration = 0;
  let notifiedAtBatchStart = 0;
  /// 时钟检查定时器（仅汇总页可见时运行）。
  let clockTimer: ReturnType<typeof setInterval> | null = null;
  /// `usage-updated` 的取消监听句柄（非 Tauri 环境保持 null）。
  let unlistenUsage: (() => void) | null = null;
  let unlistenNativeFocus: (() => void) | null = null;
  let unlistenWindowVisibility: (() => void) | null = null;

  /// U06：自动读取间隔（`settings.toml`）——只用于状态胶囊的悬停提示；
  /// 真正的读取节奏由后端定时线程决定。
  const { intervalSecs } = useCollectInterval();

  // ── 来源状态（AP06）───────────────────────────────────────
  const sourceStatus = ref<SourceStatus[]>([]);
  const sourceError = ref<string | null>(null);
  const sourcesLoading = ref(false);
  let sourcesInflight: Promise<void> | null = null;
  let sourcesAgain = false;

  function mainIdentity(): MainIdentity {
    return { by: by.value, agent: agent.value, preset: preset.value, drill: null };
  }

  function eventIdentity(): MainIdentity {
    return {
      by: by.value,
      agent: agent.value,
      preset: preset.value,
      drill: drill.value ? { ...drill.value } : null,
    };
  }

  function preferenceSnapshot(): ViewFilters {
    return {
      by: by.value,
      agent: agent.value,
      preset: preset.value,
      rollupsMode: rollupsMode.value,
      drill: drill.value ? { ...drill.value } : null,
    };
  }

  function sameMainIdentity(a: MainIdentity, b: MainIdentity): boolean {
    // U01：时间按**预设**比较（快照不再保存固定日期区间）；时区不在快照里，
    // 由 useTimezone 单独持有，不作为筛选身份的一部分。
    // 注意：这里**只比主身份**（by/agent/preset）——下钻是明细侧的子查询身份，
    // 汇总侧没有这个概念；保存快照时明细身份带 drill（见 saveSnapshot），
    // 分页守卫另有 drill 的显式比较（见 loadEvents）。
    return a.by === b.by && a.agent === b.agent && presetKey(a.preset) === presetKey(b.preset);
  }

  function sameDrill(a: EventDrill | null, b: EventDrill | null): boolean {
    return (a?.type ?? null) === (b?.type ?? null) && (a?.key ?? null) === (b?.key ?? null);
  }

  function persistFilters(): void {
    // 主筛选在迁移完成前变化，仍保留旧键标记；不能提前把未经确认的键标为新版。
    saveViewFilters(preferenceSnapshot(), legacyModel ? 0 : undefined);
  }

  // ── 查询会话与两条查询 ────────────────────────────────────
  /// SF04：创建（或复用）当前批次的查询会话。同一 epoch 只发起一次
  /// begin_query，refresh/loadEvents 共享该 Promise；晚到的旧 begin 不得
  /// 接管新批次（epoch/queryId 双重守卫）。
  function beginQueryForCurrentEpoch(): Promise<QueryHandle | null> {
    const epoch = refreshEpoch;
    if (beginPromise && beginEpoch === epoch) return beginPromise;
    beginEpoch = epoch;
    sessionReady.value = false;
    batchRollups = rollupsMode.value;
    // 参数在 async 函数体首个 await 之前同步求值，与 epoch 一一对应。
    // **U06/F03 接入点**：启动与显式刷新先采集；筛选与自动刷新传
    // `collect: false`，只基于已提交的历史建快照；最近采集键不命中时后端
    // 会退回采集，绝不返回空结果。
    beginPromise = (async () => {
      const refreshKey = opts.refreshKey();
      if (refreshKey !== lastRefreshKey) {
        collectRequestSeq += 1;
        lastRefreshKey = refreshKey;
      }
      const collectSeq = collectRequestSeq;
      const collect =
        batchSource === "startup" || batchSource === "manual" || collectSeq > consumedCollectSeq;
      const trigger = batchSource;
      try {
        const h = await invoke<QueryHandle>("query_begin", {
          by: by.value,
          agent: agent.value,
          // U01：只发时间预设（days / rollingHours / startAt+endAt / untilNow）——
          // 四组互斥由后端判定，前端不做边界计算、不再发 from/to。
          ...presetToQueryParams(preset.value),
          tz: tz.value,
          // H08：日粒度历史参与方式（`detail_only` = 只看请求明细）。
          rollups: batchRollups === "detail_only" ? "detail_only" : null,
          collect,
          trigger,
        });
        if (epoch !== refreshEpoch || disposed) return null; // 旧 begin 晚到不接管
        if (collect) consumedCollectSeq = Math.max(consumedCollectSeq, collectSeq);
        currentQuery.value = h;
        // U01：范围的唯一来源是后端冻结结果（标签只做展示，不参与查询）。
        // U06：句柄代次并入 latestGeneration（"历史库到哪一代"的最大值）。
        if (typeof h.generation === "number" && Number.isFinite(h.generation)) {
          latestGeneration.value = Math.max(latestGeneration.value, h.generation);
        }
        sessionReady.value = true;
        return h;
      } catch (e) {
        // 会话建立失败：保留旧视图（不伪装已更新），错误在汇总侧可见。
        if (epoch === refreshEpoch && !disposed) {
          summaryError.value = errorText(e);
          // RC02：失败的 Promise 不得留在缓存里——否则同一 epoch 的"重试"
          // 会复用已失败的 begin，永远不重发（failed_begin_can_be_retried）。
          if (beginEpoch === epoch) {
            beginPromise = null;
            beginEpoch = -1;
          }
          sessionReady.value = false;
        }
        return null;
      }
    })();
    return beginPromise;
  }

  async function refresh(): Promise<void> {
    const seq = ++summarySeq;
    const epoch = refreshEpoch;
    const captured = mainIdentity();
    loading.value = true;
    summaryError.value = null;
    try {
      const h = await beginQueryForCurrentEpoch();
      if (seq !== summarySeq || disposed || epoch !== refreshEpoch) return;
      if (!h) return; // begin 失败已写入 summaryError；保留旧视图
      const fresh = await invoke<SummaryReport>("query_summary", { queryId: h.queryId });
      if (seq !== summarySeq || disposed || epoch !== refreshEpoch) return;
      if (h.queryId !== currentQuery.value?.queryId) return; // 会话已被新批次替换
      stagedReport = fresh;
      summaryBatchEpoch = epoch;
      summaryKey = captured;
      publishBatch();
    } catch (e) {
      if (seq === summarySeq && !disposed) {
        summaryError.value = errorText(e);
        // RC02：会话已失效 → 本批次不再有 live 会话，恢复动作必须新建批次。
        if (isQueryExpired(e)) sessionReady.value = false;
      }
    } finally {
      if (seq === summarySeq && !disposed) loading.value = false;
      if (seq === summarySeq) settleBatchSide(epoch);
    }
  }

  async function loadEvents(append = false): Promise<void> {
    if (append) {
      // F03：追加页仅允许在所属明细首批完成后执行，且锚点必须与当前显示
      // 的明细同主身份——旧筛选的游标不得用于新筛选，新筛选首批也不得被
      // 追加响应作废。
      if (eventsLoading.value || !eventsKey.value) return;
      const live = liveFirstPage.value;
      if (!live || live.queryId !== currentQuery.value?.queryId) return;
      if (events.value?.query_id !== live.queryId || report.value?.query_id !== live.queryId)
        return;
      const current = eventIdentity();
      if (!sameMainIdentity(live.filters, current)) return;
      if (!sameDrill(live.filters.drill, current.drill)) return;
      if (!sameMainIdentity(eventsKey.value, current)) return;
      if (!sameDrill(eventsKey.value.drill, current.drill)) return;
    } else {
      // RC02：新的首页请求开始即作废旧首页身份——成功前不得续页。
      liveFirstPage.value = null;
      stagedEvents = null;
    }
    const seq = ++eventsSeq;
    const epoch = refreshEpoch;
    let captured = eventIdentity();
    const anchor = append ? (events.value?.rows.at(-1)?.cursor ?? null) : null;
    if (!append) eventsLoading.value = true;
    moreLoading.value = append;
    eventsError.value = null;
    try {
      // SF04：共享本批次的会话；下钻/翻页在同一 query_id 上执行。
      const h = await beginQueryForCurrentEpoch();
      if (seq !== eventsSeq || disposed || epoch !== refreshEpoch) return;
      if (!h) {
        // 会话建立失败：保留旧明细（不伪装已更新），错误在汇总侧可见。
        eventsError.value = summaryError.value;
        return;
      }
      const migrateLegacyModel =
        !append && captured.drill?.type === "model" && legacyModel === captured.drill.key;
      const list = await invoke<EventList>("query_events", {
        queryId: h.queryId,
        model: captured.drill?.type === "model" ? captured.drill.key : null,
        project: captured.drill?.type === "project" ? captured.drill.key : null,
        day: captured.drill?.type === "day" ? captured.drill.key : null,
        limit: EVENTS_PAGE_SIZE,
        before: anchor,
        ...(migrateLegacyModel ? { migrateLegacyModel: true } : {}),
      });
      if (seq !== eventsSeq || disposed) return;
      if (h.queryId !== currentQuery.value?.queryId) return; // 旧会话响应不落地
      if (migrateLegacyModel) {
        if (
          !sameMainIdentity(captured, eventIdentity()) ||
          batchRollups !== rollupsMode.value ||
          h.timezone !== resolvedTzId(tz.value)
        )
          return;
        const migration = list.model_filter_migration;
        const previous = captured.drill;
        if (
          !migration ||
          !previous ||
          previous.type !== "model" ||
          migration.from !== previous.key
        ) {
          throw new Error("model_filter_migration: invalid response");
        }
        const next = migration.to ? { ...previous, key: migration.to } : null;
        legacyModel = null;
        applyingModelMigration = true;
        try {
          drill.value = next;
          persistFilters();
          await nextTick();
        } finally {
          applyingModelMigration = false;
        }
        if (seq !== eventsSeq || disposed || epoch !== refreshEpoch) return;
        captured = { ...captured, drill: next };
      }
      if (append && events.value) {
        stagedEvents = { ...list, rows: [...events.value.rows, ...list.rows] };
        // U06：本会话已有续页内容——自动刷新会作废它，改走翻页保护提示。
        appendedInSession.value = true;
      } else {
        stagedEvents = list;
        eventsKey.value = captured;
        eventsBatchEpoch = epoch;
        // RC02：成功首页才赋予 live 分页资格（恢复视图永不进入本分支）。
        liveFirstPage.value = {
          queryId: h.queryId,
          pricingRevision: list.pricing_revision,
          epoch,
          filters: captured,
        };
      }
      publishBatch();
    } catch (e) {
      if (seq === eventsSeq && !disposed) {
        eventsError.value = errorText(e);
        eventsFailureWasAppend.value = append;
        // RC02：会话失效 → 恢复动作改为新建批次（局部重试无意义）。
        if (isQueryExpired(e)) sessionReady.value = false;
      }
    } finally {
      if (seq === eventsSeq && !disposed) {
        eventsLoading.value = false;
        moreLoading.value = false;
      }
      if (seq === eventsSeq) settleBatchSide(epoch);
    }
  }

  function loadMoreEvents(): void {
    void loadEvents(true);
  }

  function saveSnapshot(): void {
    // F03：保存门槛 = 汇总与明细均成功且属于**当前批次**（epoch 一致），
    // 主键完全一致（含 by），且 report.by 与键一致。任一侧失败/旧批次 →
    // 保留上一份一致快照，不由另一侧成功写新旧拼接；分页追加只延长同
    // 批次明细，drill 是明细侧子查询身份（汇总无 drill 概念）。
    if (!report.value || !events.value || !eventsKey.value || !summaryKey) return;
    if (summaryBatchEpoch !== refreshEpoch || eventsBatchEpoch !== refreshEpoch) return;
    const sk = summaryKey;
    const ek = eventsKey.value;
    if (!sameMainIdentity(sk, ek)) return;
    if (report.value.by !== sk.by) return;
    // SF04：两侧必须来自同一后端会话（query_id/价格修订一致）——
    // 跨会话拼接的 report/events 不落盘。
    if (report.value.query_id !== events.value.query_id) return;
    if (report.value.pricing_revision !== events.value.pricing_revision) return;
    const payload: SnapshotPayload = {
      v: SNAPSHOT_VERSION,
      saved_at: new Date().toISOString(),
      // 复核修订：下钻标签写**当前汇总解析出的**展示名，避免把过期标签带进快照。
      filters: {
        by: ek.by,
        agent: ek.agent,
        preset: ek.preset,
        drill: ek.drill ? { ...ek.drill, label: resolvedDrillLabel(ek.drill) } : null,
      },
      rollups_mode: rollupsMode.value,
      report: report.value,
      events: events.value,
    };
    enqueueSnapshotSave(payload);
  }

  // ── 刷新批次调度（U04/U06）────────────────────────────────
  // F03：主刷新协调入口——同一 epoch 传给汇总与明细两条查询。
  // U06：批次来源决定 `collect`/`trigger`（见 `BatchSource`），并重置
  // 翻页保护与"批次期间是否有新写入"的判定。
  // 待执行批：一条在途时后到的批次选择（后到覆盖先到，只保留最后一次），
  // 当前批次结算后立即执行——在途查询不取消，但绝不堆积并发批。
  let pendingBatchSource: Exclude<BatchSource, "startup" | "auto"> | null = null;

  function startRefreshBatch(source: BatchSource = "manual"): void {
    // 一条在途：只记最后一次选择；结算后经 scheduleBatchRefresh / 批次来源
    // 对应的入口执行（隐藏置标记、可见立即开始、翻页保护的合并语义保持不变）。
    // `startup` 只在挂载时出现（此时必无在途批次），不会走到这里。
    if (batchInFlight > 0) {
      if (source === "auto") requestAutoRefresh("data");
      else if (source !== "startup") pendingBatchSource = source;
      return;
    }
    stagedReport = null;
    stagedEvents = null;
    refreshEpoch++;
    batchSource = source;
    batchInFlight = 2; // 本批次恰好两条请求：汇总 + 明细首页
    batchSettled = false;
    notifiedAtBatchStart = notifiedGeneration;
    // 新批次回到首页规模：翻页保护与它的提示一并作废。
    appendedInSession.value = false;
    refreshHint.value = null;
    // RC02：新批次 = 新会话——旧首页身份与"会话已就绪"标记立即作废。
    liveFirstPage.value = null;
    sessionReady.value = false;
    void refresh();
    void loadEvents();
  }

  /// U06：本批次的一侧请求结束。两侧都结束后才判定"批次完成"——
  /// 完成时机与是否补发下一批由 `maybeCatchUpAfterBatch` 决定。
  function settleBatchSide(epoch: number): void {
    if (disposed || epoch !== refreshEpoch) return;
    if (batchInFlight > 0) batchInFlight -= 1;
    if (batchInFlight > 0 || batchSettled) return;
    batchSettled = true;
    // 待执行批先执行：新批次开始时刷新 notifiedAtBatchStart，批次期间收到
    // 的更高代次由新批次的快照覆盖，补发判定自然吸收（后到的选择一定比
    // 本批次开始时的新）。
    if (pendingBatchSource !== null) {
      const source = pendingBatchSource;
      pendingBatchSource = null;
      scheduleBatchRefresh(source);
    }
    maybeCatchUpAfterBatch();
  }

  /// U06：批次完成后补发判定——批次执行期间历史库又有写入（收到更高的
  /// `usage-updated`）时，这一批的快照可能没覆盖那部分数据，立即再发一批
  /// 自动刷新；否则不发。
  ///
  /// 判据用"批次开始时已知的通知代次"而不是句柄代次：批次开始时已收到的
  /// 通知，其写入在批次的快照里必然已可见（后端先写历史库再发事件）；只有
  /// 批次**执行期间**到达的通知才可能没被覆盖。再检查句柄的冻结事务代次，
  /// 已覆盖通知时不补发；失败时也不因旧通知无限重试。
  function maybeCatchUpAfterBatch(): void {
    if (disposed) return;
    if (notifiedGeneration <= notifiedAtBatchStart) return;
    if ((currentQuery.value?.generation ?? -1) >= notifiedGeneration) return;
    requestAutoRefresh("data");
  }

  /// U06：本会话是否已有续页内容——已加载更多（或正在加载更多）时，
  /// 自动刷新会重建会话、把用户翻出来的续页丢掉，必须让位给提示按钮。
  const pagedSession = computed(
    () =>
      moreLoading.value ||
      appendedInSession.value ||
      (events.value?.rows.length ?? 0) > EVENTS_PAGE_SIZE,
  );

  /// U06：翻页保护下的提示按钮文案（时间窗口到期与有新数据两种原因）。
  const autoRefreshHint = computed<string | null>(() => {
    if (refreshHint.value === "window") return t("dashboard.hintWindowMoved");
    if (refreshHint.value === "data") return t("dashboard.hintNewData");
    return null;
  });

  /// U04：可见时立刻发起一批；隐藏时只置待刷新标记（回到页面时合并成一批）。
  function scheduleBatchRefresh(source: "manual" | "filter" = "manual"): void {
    if (!visible.value) {
      pendingRefresh.value = true;
      pendingManual = true;
      pendingFilter = source === "filter";
      return;
    }
    startRefreshBatch(source);
  }

  /// C4/F03：手动刷新——以当前筛选重跑两条查询；也是用户操作。
  /// AP06：同时重查来源状态（目录修好后旧通知必须消失）。
  /// U06：手动刷新始终重新采集（`collect: true`），不受翻页保护限制。
  function manualRefresh(): void {
    void loadSources();
    // 一条在途：待执行**来源**可被后到的筛选覆盖（最终用最新筛选），但
    // 手动要求的采集意图独立记账（`collectRequestSeq`），不被覆盖吞掉——
    // 意图随批次的 `query_begin` 成功才消费，失败保留给重试。
    if (batchInFlight > 0) collectRequestSeq += 1;
    startRefreshBatch("manual");
  }

  /// H08：切换"只看请求明细"——桶选择在建快照时固定，必须重建查询会话，
  /// 所以与其它筛选项一样经偏好 watcher 走同一刷新路径。
  function setRollupsMode(mode: RollupsMode): void {
    rollupsMode.value = mode;
  }

  /// RC02：统一错误恢复入口。
  /// - 会话级失败（begin 失败、query_expired、会话被淘汰/外会话游标）→
  ///   建立**一个新批次**：一次 query_begin，汇总与首页共享同一新 query_id；
  /// - 普通当前会话请求失败 → 局部重试（只重发失败的那一侧）。
  function retryAfterFailure(scope: "summary" | "events"): void {
    const err = scope === "summary" ? summaryError.value : eventsError.value;
    if (!sessionReady.value || isQueryExpired(err)) {
      startRefreshBatch();
    } else if (scope === "summary") {
      void refresh();
    } else if (eventsFailureWasAppend.value && events.value?.rows.at(-1)?.cursor) {
      // G-P3-4：追加页失败的重试仍走追加（首页身份与锚点均未失效）。
      void loadEvents(true);
    } else {
      void loadEvents();
    }
  }

  /// RC02：恢复视图 / 新批次首页未成功时没有分页资格——按钮禁用并说明原因，
  /// 不允许"点击无反馈"。
  const moreBlockedHint = computed<string | undefined>(() =>
    hasMore.value && !liveFirstPage.value ? t("status.loadMoreReady") : undefined,
  );

  // ── 下钻 ────────────────────────────────────────────────
  function onSummaryRowClick(key: string): void {
    if (by.value === "agent") {
      // Agent 行：切换顶部 agent 过滤，不进入明细下钻
      const source = sourceIdOf(key);
      agent.value = SOURCE_AGENT_IDS.find((id) => id === source) ?? "all";
      drill.value = null;
      return;
    }
    const row = report.value?.groups.find((g) => g.key === key);
    // MP04：筛选键始终是后端身份 key；展示名另存 label（模型维度 = 友好名）。
    drill.value = {
      type: by.value as "day" | "model" | "project",
      key,
      label: row?.label ?? key,
    };
  }

  /// U04：合计行由 `UsageTable` 的 `total-row` 事件单独通知——这里不再靠
  /// 字面量「合计」判断（合计不是维度值，不得生成同名字面过滤）。
  function onTotalRowClick(): void {
    if (by.value === "agent") agent.value = "all";
    drill.value = null;
  }

  function clearDrill(): void {
    drill.value = null;
  }

  /// 复核修订：下钻标签**跟随当前汇总**——价格同步/模型展示名更新后，表格与
  /// 筛选提示必须同时显示新名称；汇总里找不到时回退磁盘快照里的 label，再退回
  /// 身份键。项目维度保留完整路径，避免同名不同路径产生歧义。
  function resolvedDrillLabel(d: EventDrill): string {
    if (d.type === "project") return d.key;
    return report.value?.groups.find((g) => g.key === d.key)?.label ?? d.label ?? d.key;
  }

  const drillLabel = (d: EventDrill): string =>
    `${t(DRILL_TYPE_KEY[d.type])}${t("cost.labelJoin")}${resolvedDrillLabel(d)}`;

  // ── 来源状态 ────────────────────────────────────────────
  // AP06：来源检测独立状态。读取失败**不**清空已成功的汇总数据，只标注
  // 来源状态可能过期；在途期间合并连点，只记一次补读意图。
  async function loadSources(): Promise<void> {
    if (sourcesInflight) {
      sourcesAgain = true;
      await sourcesInflight;
      return;
    }
    const round = (async () => {
      sourcesLoading.value = true;
      try {
        const fresh = await invoke<SourceStatus[]>("source_status");
        if (disposed) return;
        sourceStatus.value = fresh;
        sourceError.value = null;
      } catch (e) {
        if (disposed) return;
        sourceError.value = errorText(e);
      } finally {
        sourcesLoading.value = false;
      }
    })();
    sourcesInflight = round;
    try {
      await round;
    } finally {
      sourcesInflight = null;
      if (sourcesAgain && !disposed) {
        sourcesAgain = false;
        await loadSources();
      }
    }
  }

  // ── 状态胶囊与通知 ──────────────────────────────────────
  // 任务 3：标题行状态胶囊——stale / 刷新中 / 刷新失败四态可见。
  // PR2：取消常驻"更新于 HH:MM:SS"——正常态显示静态绿点"已更新"；读取侧
  // 状态（正在读取 / 读取失败 / 状态不可用 / 部分异常）由 collectionStatus
  // 提供并在查询侧无在途、无失败、非 stale、已有有效统计时优先展示（查询
  // 在途时"刷新中…"优先；查询先结束而读取最短期未满时回落到读取反馈）。
  const statusPill = computed<{
    cls: string;
    text: string;
    title: string;
    spin: boolean;
    dot: boolean;
  }>(() => {
    const baseTitle = t("status.intervalTitle", {
      interval: collectIntervalText(intervalSecs.value),
    });
    const failed = summaryError.value || eventsError.value;
    const queryBusy = loading.value || eventsLoading.value;
    const collection = opts.collectionPill?.value ?? null;
    if (!queryBusy && !failed && !stale.value && report.value && collection) {
      return {
        cls: collection.cls,
        text: collection.text,
        title: `${baseTitle}${collection.recent ?? ""}`,
        spin: collection.spin,
        dot: collection.dot,
      };
    }
    // R04 状态机：stale + 失败 = 旧数据/刷新失败（不能谎称"后台刷新中"）；
    // stale + 刷新中才显示后台刷新。
    if (stale.value && failed)
      return {
        cls: "ts-pill-warning",
        text: t("status.cachedFailed"),
        title: baseTitle,
        spin: false,
        dot: false,
      };
    if (stale.value && queryBusy)
      return {
        cls: "ts-pill-warning",
        text: t("status.cachedRefreshing"),
        title: baseTitle,
        spin: false,
        dot: false,
      };
    // 首载失败且无任何数据可恢复：必须显示失败而非"刷新中"（G-P2-1）。
    if (!report.value && failed)
      return {
        cls: "ts-pill-warning",
        text: t("status.refreshFailedNoData"),
        title: baseTitle,
        spin: false,
        dot: false,
      };
    if (queryBusy || !report.value)
      return {
        cls: "ts-pill-info",
        text: t("status.refreshing"),
        title: baseTitle,
        spin: false,
        dot: false,
      };
    if (failed)
      return {
        cls: "ts-pill-warning",
        text: t("status.refreshFailedStale"),
        title: baseTitle,
        spin: false,
        dot: false,
      };
    return {
      cls: "ts-pill-success",
      text: t("status.updated"),
      title: baseTitle,
      spin: false,
      dot: true,
    };
  });

  // R08（Task 8）：采集诊断——空结果/部分结果都必须可见，不依赖表格挂载。
  // 分开命名：warnings（重叠/缓存降级等）、坏行、IO 错误——不声称所有
  // warning 都表示丢数据；干净空区间不误报。
  //
  // 2026-11-05：只有日粒度的历史（CCS 汇总）是**统计口径**选择，不是采集
  // 问题——它的费用未知由明细/费用列与独立通知披露，不再计入「本轮采集存在
  // 部分问题」。
  // 2026-11-07：统计来源冲突同样**不**混入采集警告计数。后端已把冲突诊断
  // 从 `SummaryReport.warnings` 移到 `rollup_coverage` 的结构化字段；这里
  // 的 `warns` 只保留真实采集警告（IO 错误、缓存降级、重叠等），冲突由
  // `notices` 独立成条显示并给出明确类型。
  const collectionDiagnostics = computed(() => {
    // H06：日汇总的时区不匹配是「当前视图看不到这部分历史」的可恢复提示，
    // 由通知列表单独成条（不计入采集警告计数，免得把时区提示说成采集问题）。
    const warns = [...(report.value?.warnings ?? [])];
    const timezoneMismatch = report.value?.rollup_coverage?.timezone_mismatch ?? null;
    // 2026-11-05：同桶汇总来自不同时刻导入的批次——覆盖边界只能取最早快照时刻，
    // 落在批次之间的明细已按明细计入，可能与较晚批次重复（后端给文案）。
    const multiBatchBoundary = report.value?.rollup_coverage?.multi_batch_boundary ?? null;
    // 2026-11-05：旧版导入的批次时间语义不同、无法当可靠边界 → 后端给披露文案。
    const legacyBoundary = report.value?.rollup_coverage?.legacy_boundary ?? null;
    const instantOnly = report.value?.rollup_coverage?.rollups_excluded_for_instant_range === true;
    const statsList = report.value?.sources.map((s) => s.stats) ?? [];
    const ioErrors = statsList.reduce((a, st) => a + (st.io_errors ?? 0), 0);
    const badLines = statsList.reduce((a, st) => a + (st.bad_lines ?? 0), 0);
    // H06：含只有日粒度的历史时，费用按「未知」披露（不是模型未收录）。
    const rollupOnly = report.value?.totals.unknown_reason === "rollup_only";
    // 已按规则用汇总覆盖部分明细的桶：统计口径已处理完（不算采集问题），但
    // "汇总是否真的包含这些明细"无法逐请求证实——按披露要求给出规模。
    const covered = report.value?.rollup_coverage?.covered_buckets ?? 0;
    const coveredTokens = (() => {
      const t = report.value?.rollup_coverage?.covered_detail_tokens;
      return t ? totalTokens(t) : 0n;
    })();
    // 统计来源选择依据（A 类）与交叉冲突（C 类）：都是**统计口径**，
    // 不参与 `clean` 判定，也不计入采集警告计数。
    const detailSelected = report.value?.rollup_coverage?.detail_selected_buckets ?? 0;
    const conflictKinds = report.value?.rollup_coverage?.conflict_kinds ?? [];
    const conflictBuckets = report.value?.rollup_coverage?.unresolved_buckets ?? 0;
    const selectionBasis =
      detailSelected > 0 ? t("dashboard.selectionBasis", { count: detailSelected }) : null;
    const clean = warns.length === 0 && ioErrors === 0 && badLines === 0;
    const summaryText = clean
      ? null
      : [
          warns.length > 0 ? t("status.warnCount", { count: warns.length }) : null,
          ioErrors > 0 ? t("status.ioErrorCount", { count: ioErrors }) : null,
          badLines > 0 ? t("status.badLineCount", { count: badLines }) : null,
        ]
          .filter(Boolean)
          .join(t("dashboard.listJoin"));
    return {
      clean,
      summaryText,
      warns,
      ioErrors,
      badLines,
      rollupOnly,
      covered,
      coveredTokens,
      detailSelected,
      selectionBasis,
      conflictKinds,
      conflictBuckets,
      timezoneMismatch,
      multiBatchBoundary,
      legacyBoundary,
      instantOnly,
    };
  });

  /// U01：时刻模式提示——当前范围精确到时刻时不取日汇总，必须让用户知道
  /// "这部分历史看不到"（进入合并通知，由界面写文案）。
  const instantRangeHint = computed<string | null>(() =>
    report.value?.rollup_coverage?.rollups_excluded_for_instant_range === true
      ? t("dashboard.instantRangeHint")
      : null,
  );

  const problemSources = computed(() => sourceStatus.value.filter((x) => x.state !== "ready"));

  function sourceNoticeText(s: SourceStatus): string {
    const agent = AGENT_LABEL[s.agent] ?? s.agent;
    if (s.state === "disabled") return t("dashboard.sourceDisabled", { agent });
    if (s.state === "missing") return t("dashboard.sourceMissing", { agent, dir: s.dir });
    if (s.state === "conflict")
      return t("dashboard.sourceDirectoryConflict", {
        agent,
        dir: s.dir,
        status: t("settings.stateConflicted"),
      });
    return t("dashboard.sourceNoLogs", { agent, dir: s.dir });
  }

  /// U04 通知合并：页面上**只显示一条通知**（原来最多七条并存），展示最高
  /// 严重级别与条数，展开后逐条列出。动作留在各自条目上：
  /// 重试（汇总/明细失败、来源检测失败）、去设置（来源异常）、
  /// 只看请求明细（时区不匹配）、恢复自动参与（仅明细模式）、详情（采集诊断）。
  const notices = computed<NoticeItem[]>(() => {
    const list: NoticeItem[] = [];
    if (summaryError.value) {
      list.push({
        id: "summary-error",
        severity: "error",
        text: t("dashboard.summaryLoadFailed", { message: summaryError.value }),
        actions: [{ label: t("dashboard.retry"), run: () => retryAfterFailure("summary") }],
      });
    }
    if (eventsError.value) {
      list.push({
        id: "events-error",
        severity: "error",
        text: t("dashboard.eventsLoadFailed", { message: eventsError.value }),
        actions: [{ label: t("dashboard.retry"), run: () => retryAfterFailure("events") }],
      });
    }
    if (sourceError.value) {
      list.push({
        id: "source-error",
        severity: "error",
        text:
          t("dashboard.sourcesDetectFailed", {
            suffix: sourceStatus.value.length > 0 ? t("dashboard.sourcesStaleSuffix") : "",
          }) +
          t("cost.labelJoin") +
          sourceError.value,
        actions: [
          {
            label: sourcesLoading.value ? t("dashboard.retrying") : t("dashboard.retry"),
            disabled: sourcesLoading.value,
            run: () => void loadSources(),
          },
        ],
      });
    }
    const problems = problemSources.value;
    if (problems.length > 0) {
      const headline =
        problems.length === 1
          ? sourceNoticeText(problems[0])
          : t("dashboard.sourcesProblem", { count: problems.length });
      const conflict =
        problems.length > 1 ? problems.find((s) => s.state === "conflict") : undefined;
      list.push({
        id: "source-problem",
        severity: "warning",
        text: conflict ? `${headline} ${sourceNoticeText(conflict)}` : headline,
        details: problems.length > 1 ? problems.map((s) => sourceNoticeText(s)) : undefined,
        actions:
          problems.some((s) => s.state !== "disabled") && opts.goSettings
            ? [{ label: t("dashboard.goSettings"), run: () => opts.goSettings?.() }]
            : [],
      });
    }
    if (!collectionDiagnostics.value.clean) {
      list.push({
        id: "collection",
        severity: "warning",
        text: t("dashboard.collectDiag", { summary: collectionDiagnostics.value.summaryText }),
        details:
          collectionDiagnostics.value.warns.length > 0
            ? [...collectionDiagnostics.value.warns]
            : undefined,
        actions: [],
      });
    }
    if (instantRangeHint.value) {
      list.push({
        id: "instant-range",
        severity: "warning",
        text: instantRangeHint.value,
        actions: [],
      });
    }
    if (rollupsMode.value === "auto" && collectionDiagnostics.value.covered > 0) {
      list.push({
        id: "rollup-covered",
        severity: "info",
        text: t("dashboard.rollupCovered", {
          count: collectionDiagnostics.value.covered,
          tokens: collectionDiagnostics.value.coveredTokens.toString(),
        }),
        // 依据放在可展开的统计说明里，不在通知条上堆大段文字。
        details: [t("dashboard.selectionBasisRollup")],
        actions: [
          { label: t("dashboard.detailOnlyToggle"), run: () => setRollupsMode("detail_only") },
        ],
      });
    }
    if (
      rollupsMode.value === "auto" &&
      collectionDiagnostics.value.conflictBuckets > 0 &&
      collectionDiagnostics.value.conflictKinds.length > 0
    ) {
      // 真实交叉冲突：独立成条、给出明确类型，不是采集失败也不暗示数据丢失。
      // 不进 `collectionDiagnostics.warns`，因此不计入采集警告计数。
      const kinds = collectionDiagnostics.value.conflictKinds
        .map((k) => t(CONFLICT_KIND_KEY[k] ?? "dashboard.conflictKindOther"))
        .join(t("dashboard.listJoin"));
      list.push({
        id: "rollup-source-conflict",
        severity: "warning",
        text: t("dashboard.sourceConflict", {
          count: collectionDiagnostics.value.conflictBuckets,
          kinds,
        }),
        details: [t("dashboard.sourceConflictBasis")],
        actions: [
          { label: t("dashboard.detailOnlyToggle"), run: () => setRollupsMode("detail_only") },
        ],
      });
    }
    if (rollupsMode.value === "auto" && collectionDiagnostics.value.legacyBoundary) {
      list.push({
        id: "rollup-legacy-boundary",
        severity: "warning",
        text: collectionDiagnostics.value.legacyBoundary,
        actions: [
          { label: t("dashboard.detailOnlyToggle"), run: () => setRollupsMode("detail_only") },
        ],
      });
    }
    if (rollupsMode.value === "auto" && collectionDiagnostics.value.multiBatchBoundary) {
      list.push({
        id: "rollup-multi-batch",
        severity: "warning",
        text: collectionDiagnostics.value.multiBatchBoundary,
        actions: [
          { label: t("dashboard.detailOnlyToggle"), run: () => setRollupsMode("detail_only") },
        ],
      });
    }
    if (rollupsMode.value === "auto" && collectionDiagnostics.value.timezoneMismatch) {
      list.push({
        id: "rollup-timezone",
        severity: "warning",
        text: collectionDiagnostics.value.timezoneMismatch,
        actions: [
          { label: t("dashboard.detailOnlyToggle"), run: () => setRollupsMode("detail_only") },
        ],
      });
    } else if (rollupsMode.value === "detail_only") {
      list.push({
        id: "rollup-detail-only",
        severity: "info",
        text: t("dashboard.detailOnlyOnly"),
        actions: [{ label: t("dashboard.detailOnlyResume"), run: () => setRollupsMode("auto") }],
      });
    }
    // PR2：采集错误通知（读取失败 / 状态不可用）——独立通道，由页面桥接；
    // 只有下一次成功采集能清除它，不被另一路成功（查询成功）覆盖。
    const collectionNotice = opts.collectionNotice?.value ?? null;
    if (collectionNotice) list.push(collectionNotice);
    // 稳定排序：严重级别优先，同级别保持声明顺序。
    return list.sort((a, b) => SEVERITY_ORDER[a.severity] - SEVERITY_ORDER[b.severity]);
  });

  const noticeHeadline = computed<NoticeHeadline | null>(() => {
    const list = notices.value;
    if (list.length === 0) return null;
    const top = list[0];
    return {
      severity: top.severity,
      count: list.length,
      text:
        list.length === 1
          ? top.text
          : top.text + t("dashboard.noticeCountSuffix", { count: list.length }),
      expandable: list.length > 1 || (top.details?.length ?? 0) > 0,
      // 折叠态保留**最高严重级别那条**的动作（"重试"不必先展开才能点到）；
      // 其余条目的动作在展开后各自出现。
      actions: top.actions,
    };
  });

  // ── 可见性（U04/U06）────────────────────────────────────
  /// 页面用 `onActivated` / `onDeactivated` 调用。选择理由：
  /// - 汇总页由 `KeepAlive` 保留，`v-if` 为假时父级不会再为它生成 vnode，
  ///   props 更新不可靠；
  /// - `onActivated` / `onDeactivated` 是 `KeepAlive` 明确保证的生命周期信号，
  ///   不会有"隐藏了却以为可见"的窗口；
  /// - 独立 mount 该组合式函数（无 KeepAlive）时两个钩子都不触发，
  ///   `visible` 保持默认 true，行为与"页面一直可见"一致。
  function setVisible(next: boolean): void {
    pageVisible = next;
    updateVisibility();
  }

  function updateVisibility(): void {
    // 原生事件到达后以宿主为准；WebView 的 visibilitychange 可能缺失或滞后。
    const next = pageVisible && (nativeVisibilityKnown ? hostVisible : documentVisible);
    if (next === visible.value) return;
    visible.value = next;
    // U06：时钟检查只跟随"汇总页可见"——隐藏时没有要自动刷新的页面。
    if (next) startClockTimer();
    else stopClockTimer();
    if (!next) return;
    // 激活帧内可能还有其它触发要落地（KeepAlive 复用实例时 props 会在这一帧
    // 补齐，比如隐藏期间外部递增的 refreshKey）——统一推迟一帧再合并处理，
    // 保证"回到页面只发起一批"，不依赖 activated 钩子与 watcher 的先后顺序。
    void nextTick(() => {
      if (disposed || !visible.value) return;
      const manual = pendingManual;
      const filter = pendingFilter;
      const auto = pendingAuto;
      const refreshKey = opts.refreshKey();
      const refreshChanged = refreshKey !== lastRefreshKey;
      lastRefreshKey = refreshKey;
      if (refreshChanged) collectRequestSeq += 1;
      pendingRefresh.value = false;
      pendingManual = false;
      pendingFilter = false;
      pendingAuto = null;
      // 回到页面：只发起一批刷新，筛选、下钻与滚动位置都不动；顺带重查来源
      // 状态（隐藏期间可能改过来源目录）。隐藏期间的筛选变化复用已提交历史，
      // 其他手动/程序刷新仍先采集；程序刷新优先，避免复用同步前的价格快照。
      if (manual || refreshChanged) {
        void loadSources();
        startRefreshBatch(refreshChanged || !filter ? "manual" : "filter");
      } else if (auto) {
        requestAutoRefresh(auto);
      } else {
        checkTimeWindow();
      }
    });
  }

  // ── 自动刷新调度（U06）──────────────────────────────────
  /// 自动刷新（`usage-updated` 事件、时间窗口到期、窗口恢复）的唯一入口。
  /// 合并规则：隐藏时只置待刷新标记；批次在途时只更新 `latestGeneration`
  /// （批次完成后由 `maybeCatchUpAfterBatch` 决定补发）；已有续页内容时
  /// 不刷新，改为提示按钮。手动刷新与筛选变化不走这里，不受这些限制。
  function requestAutoRefresh(reason: AutoReason = "data"): void {
    if (!visible.value) {
      pendingRefresh.value = true;
      pendingAuto = reason;
      return;
    }
    if (batchInFlight > 0) return;
    if (pagedSession.value) {
      // 翻页保护：重建会话会丢掉用户翻出来的续页，让位给提示按钮。
      refreshHint.value = reason;
      return;
    }
    startRefreshBatch("auto");
  }

  /// `usage-updated` 事件处理器：载荷是历史库代次（仅确有写入时发出）。
  function notifyUsageUpdated(generation: number): void {
    if (typeof generation !== "number" || !Number.isFinite(generation)) return;
    latestGeneration.value = Math.max(latestGeneration.value, generation);
    notifiedGeneration = Math.max(notifiedGeneration, generation);
    // 采集状态与用量事件可以晚于查询返回；当前冻结事务已覆盖的通知
    // 不再建批次，也不在隐藏/分页状态下留下虚假的待刷新标记。
    if (generation <= (currentQuery.value?.generation ?? -1)) return;
    requestAutoRefresh("data");
  }

  /// 当前预设是否包含"今天"：自然日预设（当日 / 7d…）、24h 滚动窗口与
  /// "至今"都包含今天；自定义范围按选择的本地日期判断。全部时间不算。
  function presetFollowsToday(): boolean {
    const p = preset.value;
    if (!p || p.kind === "all") return false;
    if (p.kind === "days") return true;
    if (p.kind === "rolling") return true;
    if (p.end === "now") return true;
    const today = todayInTz(tz.value);
    return p.start.slice(0, 10) <= today && today <= p.end.slice(0, 10);
  }

  /// 时间窗口到期检查：rolling 每次检查都刷新；自然日/含今天的范围在统计
  /// 时区的"今天"已不同于本次 `as_of` 的日期时刷新；其余范围不因时钟刷新。
  function checkTimeWindow(): void {
    if (disposed || !visible.value) return;
    const p = preset.value;
    if (!p || p.kind === "all") return;
    if (p.kind === "rolling") {
      requestAutoRefresh("window");
      return;
    }
    if (!presetFollowsToday()) return;
    const asOfDay = dayInTz(currentQuery.value?.asOf, tz.value);
    if (!asOfDay) return; // 还没有成功批次：首次查询本身就是最新的
    if (todayInTz(tz.value) !== asOfDay) requestAutoRefresh("window");
  }

  function stopClockTimer(): void {
    if (clockTimer !== null) {
      clearInterval(clockTimer);
      clockTimer = null;
    }
  }

  function startClockTimer(): void {
    if (clockTimer !== null) return;
    clockTimer = setInterval(checkTimeWindow, CLOCK_CHECK_INTERVAL_MS);
  }

  /// 窗口重新可见 / 获得焦点：立即检查一次，覆盖休眠恢复（定时器在睡眠
  /// 期间不推进）。
  function onWindowResume(): void {
    checkTimeWindow();
  }

  function onVisibilityChange(): void {
    const wasVisible = visible.value;
    documentVisible = document.visibilityState !== "hidden";
    updateVisibility();
    if (wasVisible && visible.value && documentVisible) checkTimeWindow();
  }

  /// 设置页写入完成（价格同步/来源保存/重扫/导入）的文档级通知。
  /// 汇总页隐藏时 `refreshKey` prop 可能尚未更新，这里直接记录"下一批先采集"；
  /// 可见时等价一次程序刷新，立即读取新上下文。
  /// 同一次变更的两个信号（事件先到、prop 随渲染后到）合并为一批：事件
  /// 携带 token，refreshKey watcher 见到相同 token 只同步基线不再排批；
  /// 无 token（旧来源）或 token 不同（另一次变更）仍独立调度。
  function onDataChangedEvent(ev?: Event): void {
    const token =
      ev && "detail" in ev && typeof (ev as CustomEvent).detail === "number"
        ? ((ev as CustomEvent<number>).detail as number)
        : null;
    if (token !== null && token === lastHandledChangeToken) return;
    lastHandledChangeToken = token;
    collectRequestSeq += 1;
    if (!visible.value) {
      pendingRefresh.value = true;
      pendingManual = true;
      pendingFilter = false;
      return;
    }
    void loadSources();
    startRefreshBatch("manual");
  }

  /// 历史库变化通知（U06）：非 Tauri 环境（测试 / 浏览器预览）没有事件系统，
  /// 必须静默降级——不得抛出、不得留下未处理 rejection。
  function attachUsageListener(): void {
    try {
      void listen<boolean>("window-visibility", (event) => {
        if (disposed || typeof event.payload !== "boolean") return;
        nativeVisibilityKnown = true;
        hostVisible = event.payload;
        updateVisibility();
      })
        .then((un) => {
          if (disposed) un();
          else unlistenWindowVisibility = un;
        })
        .catch(() => {
          /* 浏览器预览没有宿主窗口。 */
        });
    } catch {
      /* 非 Tauri 环境。 */
    }
    // WebView2 的宿主窗口恢复不保证派发 DOM focus/visibilitychange。
    // Tauri 原生焦点事件也走同一调度器，保留在途合并和分页保护。
    try {
      void listen("tauri://focus", onWindowResume)
        .then((un) => {
          if (disposed) un();
          else unlistenNativeFocus = un;
        })
        .catch(() => {
          /* 浏览器预览没有原生事件总线。 */
        });
    } catch {
      /* 非 Tauri 环境。 */
    }
    try {
      void listen<{ generation?: number }>("usage-updated", (ev) => {
        if (disposed) return;
        notifyUsageUpdated(ev?.payload?.generation as number);
      })
        .then((un) => {
          if (disposed) {
            un();
            return;
          }
          unlistenUsage = un;
        })
        .catch(() => {
          /* 非 Tauri 环境：没有事件总线，静默降级 */
        });
    } catch {
      /* listen 本身不可用：同上 */
    }
  }

  // ── 启动 ────────────────────────────────────────────────
  /// U04：偏好变化 = 查询口径变化 → 写盘 + 按可见性刷新（可见时同一批次两条
  /// 查询；隐藏时只标记）。
  watch([by, agent, preset, rollupsMode], () => {
    persistFilters();
    scheduleBatchRefresh("filter");
  });
  /// 下钻是同一 query_id 内的明细子查询：可见时重扫明细，隐藏时合并到待刷新。
  watch(drill, () => {
    if (applyingModelMigration) return;
    // 用户主动选择的新筛选不再属于待迁移的旧偏好。
    legacyModel = null;
    persistFilters();
    if (!visible.value) {
      pendingRefresh.value = true;
      pendingManual = true;
      pendingFilter = true;
      return;
    }
    void loadEvents();
  });
  /// 时区不是偏好（唯一来源是 settings.toml），但影响统计口径；只重查历史。
  watch(tz, () => scheduleBatchRefresh("filter"));
  /// refreshKey 是程序触发（价格同步、设置保存成功等）：新批次但不算用户操作。
  /// 同一次写入已由文档事件调度过（token 相同）时，这里只是迟到回声——
  /// **同步 lastRefreshKey 基线**（事件分支未更新它），不再增加采集意图或
  /// 排批；不同步会让下一次普通 begin 把同一次变更再当成未处理程序刷新，
  /// 多加一次采集意图（collect:true 泄漏到普通筛选）。
  watch(
    () => opts.refreshKey(),
    () => {
      const key = opts.refreshKey();
      if (key === lastHandledChangeToken) {
        lastHandledChangeToken = null;
        lastRefreshKey = key;
        return;
      }
      lastHandledChangeToken = key;
      collectRequestSeq += 1;
      lastRefreshKey = key;
      void loadSources();
      scheduleBatchRefresh();
    },
  );

  // U06：时钟检查（60 秒）与休眠恢复（focus / visibilitychange）——
  // 只在这两处注册，卸载时一并拆除。
  if (typeof window !== "undefined")
    window.addEventListener(DATA_CHANGED_EVENT, onDataChangedEvent);
  if (typeof window !== "undefined") window.addEventListener("focus", onWindowResume);
  if (typeof document !== "undefined") {
    document.addEventListener("visibilitychange", onVisibilityChange);
  }

  onUnmounted(() => {
    disposed = true;
    stopClockTimer();
    if (typeof window !== "undefined")
      window.removeEventListener(DATA_CHANGED_EVENT, onDataChangedEvent);
    if (typeof window !== "undefined") window.removeEventListener("focus", onWindowResume);
    if (typeof document !== "undefined") {
      document.removeEventListener("visibilitychange", onVisibilityChange);
    }
    if (unlistenUsage) {
      unlistenUsage();
      unlistenUsage = null;
    }
    unlistenNativeFocus?.();
    unlistenNativeFocus = null;
    unlistenWindowVisibility?.();
    unlistenWindowVisibility = null;
  });

  // 视图快照：只在"偏好 + 时区"逐项相等时用于首帧展示（标记 stale），
  // 不触发筛选 watcher、不写偏好、不改写时区。
  async function loadViewCache(): Promise<void> {
    try {
      const cached = await invoke<SnapshotPayload | null>("view_cache_load");
      // R04：晚到的缓存不得覆盖已落地的新结果；卸载实例同样不恢复。
      if (disposed || legacyModel || report.value || events.value) return;
      // 只接受当前版快照；旧版本可能含混代数据，一律走正常加载。
      if (!cached || cached.v !== SNAPSHOT_VERSION || !cached.report || !cached.filters) return;
      const restored: ViewFilters = {
        by: cached.filters.by,
        agent: cached.filters.agent,
        preset: normalizePreset(cached.filters.preset),
        rollupsMode: cached.rollups_mode === "detail_only" ? "detail_only" : "auto",
        drill: normalizeDrill(cached.filters.drill),
      };
      // 偏好（来源/维度/预设/日粒度参与方式/下钻）与时区逐项相等才可用：
      // 快照的统计时区取自它的 report（v12 起 filters 不再保存时区）。
      if (!viewFiltersEqual(restored, preferenceSnapshot())) return;
      if (!cached.report.timezone || cached.report.timezone !== resolvedTzId(tz.value)) return;
      summaryResetKey.value = formatSummaryResetKey(
        restored.by,
        restored.agent,
        restored.preset,
        restored.rollupsMode,
        cached.report.timezone,
      );
      eventsResetKey.value = formatEventsResetKey(
        restored.agent,
        restored.preset,
        restored.rollupsMode,
        cached.report.timezone,
        restored.drill,
      );
      report.value = cached.report;
      events.value = cached.events ?? null;
      batchRange.value = cached.report.range ?? null;
      eventsKey.value = {
        by: restored.by,
        agent: restored.agent,
        preset: restored.preset,
        drill: restored.drill,
      };
      // RC02：恢复的旧视图没有当前后端会话的 live 首页身份——旧游标只能
      // 作 stale 展示，续页必须等本批次首页成功。
      liveFirstPage.value = null;
      cachedAt.value = cached.saved_at;
      stale.value = true;
    } catch {
      // 视图缓存损坏：静默忽略，走正常加载
    }
  }

  void loadSources();
  void loadViewCache();
  // U06：历史库变化通知（非 Tauri 环境静默降级）与可见时的时钟检查。
  attachUsageListener();
  startClockTimer();
  // 启动首批查询（偏好决定"查什么"）：先采集，触发源为 startup。
  startRefreshBatch("startup");

  return {
    // 筛选偏好
    by,
    agent,
    preset,
    rollupsMode,
    drill,
    batchRange,
    // 数据
    report,
    events,
    loading,
    eventsLoading,
    moreLoading,
    hasMore,
    stale,
    cachedAt,
    summaryError,
    eventsError,
    sessionReady,
    liveFirstPage,
    currentQuery,
    // 来源
    sourceStatus,
    sourceError,
    sourcesLoading,
    problemSources,
    // 派生
    statusPill,
    collectionDiagnostics,
    instantRangeHint,
    notices,
    noticeHeadline,
    moreBlockedHint,
    drillLabel,
    summaryResetKey,
    eventsResetKey,
    // 动作
    refresh,
    manualRefresh,
    startRefreshBatch,
    retryAfterFailure,
    loadEvents,
    loadMoreEvents,
    setRollupsMode,
    onSummaryRowClick,
    onTotalRowClick,
    clearDrill,
    loadSources,
    saveSnapshot,
    // 可见性与刷新调度（U06：requestAutoRefresh / notifyUsageUpdated /
    // autoRefreshHint 是自动刷新的全部对外接口）
    visible,
    pendingRefresh,
    latestGeneration,
    autoRefreshHint,
    setVisible,
    requestAutoRefresh,
    notifyUsageUpdated,
  };
}

export type UsageQueryApi = ReturnType<typeof useUsageQuery>;
