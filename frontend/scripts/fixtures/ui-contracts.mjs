// UX00/RC09：真实组件量测入口的合成 IPC fixture（无任何真实用户数据）。
//
// 每个 fixture 是一个纯函数 `ipc(cmd, args)`：
//   - 返回普通值 = 该命令的成功响应（脚本包成 Promise.resolve）；
//   - 返回 REJECT 标记 = 该命令以 reject 响应（用于错误恢复验收）；
//   - 返回 DEFER 标记 = 该命令**挂起**，直到测试调用 `settleDeferred` 才响应
//    （RC09：写后旧读取回退、分页在途过期等竞态必须在真实浏览器里重演）；
//   - 返回 undefined = **未知命令**——脚本据此记为 IPC 泄漏并让验收失败。
//
// 协议对齐 SF04：query_begin 返回会话句柄，query_summary/query_events 只带
// query_id；因此 fixture 必须维护**真正的会话表**（多个 query_id、各自冻结
// 参数与游标位置），不能用一个常量 ID + 单个 sessionBy 冒充并发会话。
// 会话过期/游标错会话按后端同一口径返回结构化 `query_expired` 拒绝。
//
// SF07 的三态单价（number | "same_as_input" | null）在 fixture 中显式覆盖；
// empty / unknown-price / partial-price 同时给出**一致的汇总与明细 DTO**，
// 不允许"只有分组变化、明细固定正常"。
//
// 新增前端 command 时必须在此显式覆盖（否则脚本记为未知命令并失败）。

/** 命令需要 reject 时的显式标记（脚本翻译为 Promise.reject）。 */
export const REJECT = Symbol("ui-contracts.reject");
/** 命令需要挂起时的显式标记（脚本翻译为直到 settle 才结束的 Promise）。 */
export const DEFER = Symbol("ui-contracts.defer");

/**
 * 浏览器 fixture 的运行时版本（只读 `plugin:app|version` 的合成响应）。
 *
 * 刻意与仓库/安装包版本不同：契约断言界面显示的是 API 返回值，而不是
 * package.json 或写死常量；若实现偷用仓库版本，`9.8.7` 断言会失败。
 */
export const FIXTURE_APP_VERSION = "9.8.7";

export function reject(message) {
  return { [REJECT]: true, message };
}

/** P06：未同意基线的政策 DTO（与 src-tauri 下发的 PrivacySnapshot.policy 同形）。 */
export const PRIVACY_POLICY_DTO = {
  title: "TokenScope 隐私政策",
  date: "2026 年 12 月 2 日",
  markdown: [
    "# TokenScope 隐私政策",
    "",
    "更新日期：2026 年 12 月 2 日",
    "",
    "共同同意修订号：6",
    "",
    "同意前不读取使用数据。",
    "",
    "## 一、适用范围",
    "",
    "本政策适用于 TokenScope 自身的日志读取、统计、缓存、设置和价格同步功能。",
    "",
    "## 二、读取的数据及用途",
    "",
    "读取已启用来源中的会话日志并提取统计字段。",
    "Antigravity CLI 只在内存检查 </USER_REQUEST> 之后的 USER_SETTINGS_CHANGE 模型设置通知，不保存正文。",
    "Antigravity CLI 工作区索引仅查询 conversation_id 和 workspace_uris 两列，来源库不写入。",
    "Antigravity CLI 只为缺少模型的已完成步骤，短暂在内存读取同根 conversations/<id>.db 及其 WAL 原始页，按步骤查询 steps.metadata 与 gen_metadata.data 的结构化 BLOB，仅保留模型标识。原始页、BLOB 和会话原文均不落盘、不写日志、不上传。",
    "",
    "## 三、本地保存位置",
    "",
    "应用自身的数据保存在用户主目录的 .tokenscope 目录。",
    "",
    "## 四、网络请求与数据传输",
    "",
    "价格同步访问 models.dev 与 OpenRouter 的公开目录。",
    "",
    "## 五、第三方服务与运行时",
    "",
    "WebView2 受 Microsoft 的产品设置与政策约束。",
    "",
    "## 六、用户可以如何控制数据",
    "",
    "可以在设置中按应用启停日志来源或关闭自动价格同步。若该应用有历史自定义来源配置，可以选择「重置为默认」，保留应用总开关和已保存用量。",
    "",
    "## 七、保留、删除与卸载",
    "",
    "删除本地数据需要清理数据目录。",
    "",
    "## 八、反馈与联系方式",
    "",
    "可通过项目 Issues 联系维护者。",
    "",
    "## 九、政策更新",
    "",
    "数据处理方式变化时更新本文件的日期与内容。",
  ].join("\n"),
};

/**
 * P06：受隐私闸门保护的业务命令（与 `src-tauri/src/privacy.rs` 的
 * PROTECTED_COMMANDS 对齐）。未同意的 fixture 对这些命令一律返回
 * `privacy_consent_required`，与真实后端同形——否则既测不出泄漏，
 * 也测不出前端是否提前发业务命令。
 */
export const PRIVACY_PROTECTED_COMMANDS = [
  "summarize",
  "list_events",
  "query_begin",
  "query_summary",
  "query_events",
  "startup_diagnostics",
  "view_cache_load",
  "view_cache_save",
  "source_status",
  "source_config_set",
  "source_paths_list",
  "source_paths_reset_default",
  "source_path_add",
  "source_path_remove",
  "source_path_set_enabled",
  "source_auto_set",
  "cache_stats",
  "refresh_cache",
  "pricing_entries",
  "pricing_status",
  "open_pricing_file",
  "sync_pricing_openrouter",
  "autostart_status",
  "autostart_set",
  "settings_get",
  "settings_set_price_auto_sync",
  "settings_set_close_action",
  // U06：自动读取间隔（settings.toml 单一来源）同样受隐私闸门保护。
  "settings_set_collect_interval",
  // U03：统计时区（settings.toml 单一来源）同样受隐私闸门保护。
  "settings_set_timezone",
  // i18n：界面语言（settings.toml 单一来源）同样受隐私闸门保护。
  "settings_set_language",
  "close_resolve",
  "open_settings_file",
];

/** 引导状态快照（`ready` = 已有有效同意记录）。 */
export function privacySnapshot(phase) {
  return {
    phase,
    detail: null,
    exitPromptPending: false,
    diagnostics: [],
    policy: PRIVACY_POLICY_DTO,
  };
}

export function isReject(v) {
  return typeof v === "object" && v !== null && REJECT in v;
}

/** 挂起某个命令的响应，直到测试显式 settle/fail（key 用于定位那一次调用）。 */
export function defer(key) {
  return { [DEFER]: key };
}

export function isDeferred(v) {
  return typeof v === "object" && v !== null && DEFER in v;
}

const TZ = "Asia/Shanghai";
const AS_OF = "2026-10-07T22:00:00+08:00";
/** U01：同一冻结基准的统计时区自然日与本地分钟（`range` 回传用）。 */
const AS_OF_DAY = AS_OF.slice(0, 10);
const AS_OF_LOCAL_MINUTE = `${AS_OF_DAY}T${AS_OF.slice(11, 16)}`;
/** 纯日历减法（与前端 `addDays` 同语义，不受本机时区影响）。 */
function dayMinus(day, n) {
  const [y, m, d] = day.split("-").map(Number);
  return new Date(Date.UTC(y, m - 1, d) - n * 86400e3).toISOString().slice(0, 10);
}
/** 滚动 24 小时的起点（本地时刻与 UTC），固定值——只用于形态断言。 */
const ROLLING_START_LOCAL = `${dayMinus(AS_OF_DAY, 1)}T${AS_OF.slice(11, 16)}`;
const ROLLING_START_UTC = `${dayMinus(AS_OF_DAY, 1)}T14:00:00Z`;
const PRICING_REVISION = "rev-synthetic-1";
// 后端 model::UNKNOWN_PROJECT：聚合分组键、明细行兜底与下钻筛选共用同一判定。
const UNKNOWN_PROJECT = "(未知)";

/** 构造一个合成 Group。 */
function group(key, input, opts = {}) {
  const output = opts.output ?? Math.round(input / 2);
  const cache_write = opts.cache_write ?? 0;
  const cache_read = opts.cache_read ?? 0;
  return {
    key,
    label: opts.label ?? null,
    requests: opts.requests ?? 1,
    tokens: { input, output, cache_write, cache_read },
    cost_usd: opts.cost_usd ?? 0,
    unknown_pricing: opts.unknown_pricing ?? false,
    unknown_tokens: opts.unknown_tokens ?? { input: 0, output: 0, cache_write: 0, cache_read: 0 },
    // v0.9.1 缺陷 C：费用构成（rollup_only / mixed）；纯明细组缺省。
    cost_detail: opts.cost_detail,
    source_cost_usd: opts.source_cost_usd,
    // 8.2（第二轮复核）：来源费用覆盖完整性（full / partial / absent）。
    source_cost_state: opts.source_cost_state,
    // v0.9.2：费用列单一显示金额（互不重叠贡献合并）+ 部分缺失标记。
    // v0.9.2（第四轮复核）：有实际用量获得估算覆盖（零元费率也算），
    // 不能从金额或「找到候选」推断。
    has_estimated_cost: opts.has_estimated_cost ?? (opts.cost_usd ?? 0) > 0,
    total_cost_usd: opts.total_cost_usd,
    cost_partially_unknown: opts.cost_partially_unknown,
    // v0.9.2 第十一轮：费用依据含「线上缺缓存价按 0 估算」（金额可确定）。
    cache_price_zero_estimated: opts.cache_price_zero_estimated ?? false,
    unknown_reason: opts.unknown_reason,
    agents: opts.agents,
  };
}

function totals(groups) {
  const t = { input: 0, output: 0, cache_write: 0, cache_read: 0 };
  let requests = 0;
  let cost = 0;
  let unknown = false;
  let costDetail = null;
  let sourceCost = null;
  let sourceState = null;
  let estimated = false;
  const ut = { input: 0, output: 0, cache_write: 0, cache_read: 0 };
  for (const g of groups) {
    requests += g.requests;
    t.input += g.tokens.input;
    t.output += g.tokens.output;
    t.cache_write += g.tokens.cache_write;
    t.cache_read += g.tokens.cache_read;
    cost += g.cost_usd;
    unknown = unknown || g.unknown_pricing;
    estimated = estimated || g.has_estimated_cost === true;
    if (g.source_cost_usd != null) {
      sourceCost = (sourceCost ?? 0) + g.source_cost_usd;
    }
    // v0.9.1 缺陷 C：totals 构成聚合（与后端 finish 同规则）。
    costDetail =
      g.cost_detail === "mixed" || costDetail === "mixed" ? "mixed" : (g.cost_detail ?? costDetail);
    // 8.2：totals 覆盖状态聚合（任一 partial → partial；full+absent →
    // partial；全 absent → absent；全 full → full）。
    sourceState =
      g.source_cost_state === "partial" || sourceState === "partial"
        ? "partial"
        : (g.source_cost_state === "full" && sourceState === "absent") ||
            (g.source_cost_state === "absent" && sourceState === "full")
          ? "partial"
          : (g.source_cost_state ?? sourceState);
    for (const k of ["input", "output", "cache_write", "cache_read"]) {
      ut[k] += g.unknown_tokens?.[k] ?? 0;
    }
  }
  return {
    key: "合计",
    requests,
    tokens: t,
    cost_usd: cost,
    unknown_pricing: unknown,
    unknown_tokens: ut,
    cost_detail: costDetail,
    has_estimated_cost: estimated,
    ...(sourceCost != null || sourceState != null ? { source_cost_state: sourceState } : {}),
    ...(sourceCost != null ? { source_cost_usd: sourceCost } : {}),
    ...(estimated || sourceCost != null ? { total_cost_usd: cost + (sourceCost ?? 0) } : {}),
    cost_partially_unknown: ut.input + ut.output + ut.cache_write + ut.cache_read > 0,
  };
}

/** 一条事件行（含费用明细，供费用浮层与明细一致性验收）。 */
function eventRow(i, opts = {}) {
  const ts = `2026-10-0${(i % 7) + 1} 1${i % 10}:0${i % 6}:00`;
  const model = opts.model ?? "claude-sonnet-4-5-20250929";
  const project = opts.project ?? "/home/dev/projects/tokenscope";
  const recordId = opts.record_id ?? `rid-${i}`;
  const rowId = opts.row_id ?? `event:${i + 1}`;
  return {
    ts,
    record_id: recordId,
    cursor: `${ts.replace(" ", "T")}.000Z|${recordId}`,
    row_id: rowId,
    agent: opts.agent ?? "claude-code",
    model,
    session_id: `sess-${i}`,
    project,
    input: 1200 + i,
    output: 640 + i,
    cache_write: 0,
    cache_read: 0,
    cost_usd: opts.cost_usd === undefined ? 0.0126 : opts.cost_usd,
    cost_breakdown: opts.breakdown === null ? null : breakdown(opts.cost_usd ?? 0.0126),
    // 下钻按后端统计分组键筛选（model_stats_key），明细仍显示
    // 原始渠道 ID。identity 缺省时退回 model（与旧 fixture 逐字节兼容）。
    ...(opts.identity ? { identity: opts.identity } : {}),
    // v0.9.4：该请求用量已计入当日汇总（B 类覆盖标记）。
    ...(opts.covered_by_rollup ? { covered_by_rollup: opts.covered_by_rollup } : {}),
  };
}

/**
 * v0.9.4：一条 CCS 日汇总下钻行（日粒度，非逐请求事件）。model = 规范身份键
 * （与聚合分组同键，下钻筛选可命中）；rollup 元数据与后端 RollupRowMeta 对齐，
 * 费用构成字段供分组费用浮层复用。ts 即统计日，不补造时分秒/请求 ID/项目。
 */
function rollupRow(day, opts = {}) {
  const cost = opts.cost_usd ?? 0;
  const sourceCost = opts.source_cost_usd ?? null;
  // 后端 rollup_cost_parts：来源费用已给出时不再估算（估算部分为 0），
  // 行金额 = 估算 + 来源，与分组费用列同一口径。
  const estimated = sourceCost != null ? 0 : cost;
  const meta = {
    day,
    source_tz: opts.source_tz ?? "Asia/Shanghai",
    source: opts.source ?? "ccs",
    requests: opts.requests ?? 1,
    label: opts.label ?? "Claude Opus 4.7",
    models: opts.models ?? ["anthropic/claude-opus-4-7", "claude-opus-4-7"],
    cost_usd: estimated,
    total_cost_usd: opts.total_cost_usd ?? cost,
    source_cost_usd: sourceCost,
    source_cost_state: opts.source_cost_state ?? (sourceCost != null ? "full" : "absent"),
    cost_detail: "rollup_only",
    unknown_pricing: opts.unknown_pricing ?? false,
    unknown_reason: opts.unknown_reason ?? null,
    unknown_tokens: opts.unknown_tokens ?? { input: 0, output: 0, cache_write: 0, cache_read: 0 },
    cost_partially_unknown: opts.cost_partially_unknown ?? false,
    has_estimated_cost: opts.has_estimated_cost ?? estimated > 0,
    cache_write_split_estimated: false,
    cache_price_zero_estimated: opts.cache_price_zero_estimated ?? false,
  };
  const modelKey = opts.model ?? "claudeopus47";
  const agent = opts.agent ?? "claude-code";
  return {
    ts: day,
    // 日汇总没有请求 ID/会话/项目（后端一律空串），不补造。
    record_id: "",
    cursor: `rollup|${modelKey}|${day}`,
    row_id: opts.row_id ?? `rollup:${JSON.stringify([day, modelKey, meta.source_tz, agent])}`,
    agent,
    model: modelKey,
    session_id: "",
    project: "",
    input: opts.input ?? 0,
    output: opts.output ?? 0,
    cache_write: opts.cache_write ?? 0,
    cache_read: opts.cache_read ?? 0,
    cost_usd: cost,
    cost_breakdown: null,
    rollup: meta,
  };
}

/** 请求级费用明细 DTO（与后端 EventCostBreakdown 对齐）。 */
function breakdown(costUsd) {
  return {
    matched: {
      raw_key: "claude-sonnet-4-5-20250929",
      channel: null,
      source: "external",
      matched_key: "claude-sonnet-4-5-20250929",
      match_mode: "full",
      candidate_count: 1,
      reason: "highest_complete_cost",
      schedule_label: null,
      schedule_timezone: null,
      request_at: AS_OF,
      complete_candidate_count: 1,
      incomplete_candidate_count: 0,
      incomplete_candidates_excluded: 0,
    },
    basis: "prompt_tokens",
    basis_value: 1200,
    segment_label: null,
    lines: [
      {
        kind: "input",
        tokens: 1200,
        unit_price: 3,
        subtotal: 0.0036,
        priced: true,
        rate_kind: "fixed",
      },
      {
        kind: "output",
        tokens: 640,
        unit_price: 15,
        subtotal: 0.0096,
        priced: true,
        rate_kind: "fixed",
      },
      {
        kind: "cache_write",
        tokens: 0,
        unit_price: 0,
        subtotal: 0,
        priced: true,
        rate_kind: "fixed",
      },
      {
        kind: "cache_read",
        tokens: 0,
        unit_price: 0,
        subtotal: 0,
        priced: true,
        rate_kind: "fixed",
      },
    ],
    cost_usd: costUsd,
    unknown: { input: 0, output: 0, cache_write: 0, cache_read: 0 },
    complete: true,
  };
}

/** 部分计价明细：缓存命中无单价（不得把缺价显示成 $0）。 */
function partialBreakdown(costUsd) {
  const bd = breakdown(costUsd);
  bd.complete = false;
  bd.lines[3] = {
    kind: "cache_read",
    tokens: 9000,
    unit_price: null,
    subtotal: 0,
    priced: false,
    rate_kind: "unknown",
  };
  bd.unknown = { input: 0, output: 0, cache_write: 0, cache_read: 9000 };
  return bd;
}

const pricingStatusOk = {
  modelsdevAvailable: true,
  modelsdevCount: 42,
  modelsdevValidCount: 42,
  modelsdevSyncedAt: AS_OF,
  openrouterAvailable: true,
  openrouterValidCount: 8,
  externalCount: 5,
  externalValidCount: 5,
  hasAnyPricing: true,
  needsSync: false,
  warnings: [],
};

/** 主源缺失且**完全无价**：要清空所有可用价格计数（横幅才可以宣称"仅能显示为未知"）。 */
const pricingStatusNeedsSync = {
  ...pricingStatusOk,
  modelsdevAvailable: false,
  modelsdevCount: 0,
  modelsdevValidCount: 0,
  openrouterAvailable: false,
  openrouterValidCount: 0,
  externalCount: 0,
  externalValidCount: 0,
  hasAnyPricing: false,
  needsSync: true,
};

/**
 * AP05：主源缺失但**仍有可用价格**——needsSync=true 只说明主源没有有效候选，
 * 不等于"没有任何价格"。两种子态用来区分横幅不能只按 needsSync 下结论：
 * 只有外置价格表 / 只有 OpenRouter。
 */
const pricingStatusNeedsSyncExternalOnly = {
  ...pricingStatusNeedsSync,
  externalCount: 5,
  externalValidCount: 5,
  hasAnyPricing: true,
};

const pricingStatusNeedsSyncOpenrouterOnly = {
  ...pricingStatusNeedsSync,
  openrouterAvailable: true,
  openrouterValidCount: 8,
  hasAnyPricing: true,
};

const sourceStatusReady = [
  {
    agent: "claude-code",
    dir: "C:/Users/dev/.claude/projects",
    enabled: true,
    exists: true,
    files: 12,
    state: "ready",
  },
  {
    agent: "codex",
    dir: "C:/Users/dev/.codex/sessions",
    enabled: true,
    exists: true,
    files: 4,
    state: "ready",
  },
];

const quietSourceStatuses = [
  {
    agent: "workbuddy",
    dir: "C:/Users/dev/.workbuddy/projects",
    enabled: true,
    exists: false,
    files: 0,
    state: "not_installed",
  },
  {
    agent: "workbuddy-ai",
    dir: "C:/Users/dev/.workbuddy-ai/projects",
    enabled: false,
    exists: false,
    files: 0,
    state: "disabled",
  },
  {
    agent: "antigravity-cli",
    dir: "C:/Users/dev/.gemini/antigravity-cli",
    enabled: true,
    exists: true,
    files: 0,
    state: "empty",
  },
];

/** AP06：目录尚未修好时的来源状态（触发"数据目录不存在"通知）。 */
const sourceStatusMissing = [
  {
    agent: "claude-code",
    dir: "C:/Users/dev/.claude/projects",
    enabled: true,
    exists: false,
    files: 0,
    state: "missing",
  },
  {
    agent: "codex",
    dir: "C:/Users/dev/.codex/sessions",
    enabled: true,
    exists: true,
    files: 4,
    state: "ready",
  },
];

/** UX08：超长「当前生效目录」——用于真实浏览器换行/不横向溢出验收。 */
export const LONG_SOURCE_DIR =
  "C:/Users/very.long.user.name/AppData/Roaming/deeply/nested/agent/workspaces/tokenscope-monorepo/packages/frontend/.claude/projects";
/** PR3 §5：source_paths_list 的行（默认 + 手动；后端已解析身份/标签）。 */
export const SOURCE_ROWS_DEFAULT = [
  {
    id: "c:/users/dev/.claude/projects",
    agent: "claude",
    path: "C:/Users/dev/.claude/projects",
    canonical_identity: "c:/users/dev/.claude/projects",
    identity_confirmed: true,
    origins: ["默认自动"],
    mapping_path: "C:/Users/dev/.claude.json",
    row_enabled: true,
    enabled: true,
    state: "ready",
    diagnostics: [],
  },
  {
    id: "c:/users/dev/.codex/sessions",
    agent: "codex",
    path: "C:/Users/dev/.codex/sessions",
    canonical_identity: "c:/users/dev/.codex/sessions",
    identity_confirmed: true,
    origins: ["默认自动"],
    mapping_path: null,
    row_enabled: true,
    enabled: true,
    state: "ready",
    diagnostics: [],
  },
];

/** PR3：合并行（默认自动 + 手动同根）与超长路径行——标签合并与换行验收。 */
export const SOURCE_ROWS_MERGED_AND_LONG = [
  {
    id: "c:/users/dev/.claude/projects",
    agent: "claude",
    path: "C:/Users/dev/.claude/projects",
    canonical_identity: "c:/users/dev/.claude/projects",
    identity_confirmed: true,
    origins: ["默认自动", "手动"],
    mapping_path: "C:/Users/dev/.claude.json",
    row_enabled: true,
    enabled: true,
    state: "ready",
    diagnostics: ["同一物理根由多个候选指到：项目映射采用已核实的默认绑定"],
  },
  {
    id: LONG_SOURCE_DIR.toLowerCase(),
    agent: "claude",
    path: LONG_SOURCE_DIR,
    canonical_identity: LONG_SOURCE_DIR.toLowerCase(),
    identity_confirmed: true,
    origins: ["手动"],
    mapping_path: null,
    row_enabled: true,
    enabled: true,
    state: "ready",
    diagnostics: [],
  },
  {
    id: "c:/users/dev/.codex/sessions",
    agent: "codex",
    path: "C:/Users/dev/.codex/sessions",
    canonical_identity: "c:/users/dev/.codex/sessions",
    identity_confirmed: true,
    origins: ["默认自动"],
    mapping_path: null,
    row_enabled: true,
    enabled: true,
    state: "ready",
    diagnostics: [],
  },
];

const sourceStatusLong = [
  {
    agent: "claude-code",
    dir: LONG_SOURCE_DIR,
    enabled: true,
    exists: true,
    files: 12,
    state: "ready",
  },
  {
    agent: "codex",
    dir: "C:/Users/dev/.codex/sessions",
    enabled: true,
    exists: true,
    files: 4,
    state: "ready",
  },
];

// ── 各 fixture 的数据 ──────────────────────────────────────────────
const NORMAL_GROUPS = [
  group("2026-10-05", 120000, {
    output: 60000,
    cache_write: 4000,
    cache_read: 30000,
    cost_usd: 0.42,
    requests: 12,
  }),
  group("2026-10-06", 90000, {
    output: 45000,
    cache_write: 2000,
    cache_read: 21000,
    cost_usd: 0.31,
    requests: 9,
  }),
  group("2026-10-07", 140000, {
    output: 70000,
    cache_write: 5000,
    cache_read: 36000,
    cost_usd: 0.51,
    requests: 15,
  }),
];

const UNKNOWN_GROUPS = [
  group("gpt-5-codex", 80000, {
    output: 40000,
    unknown_pricing: true,
    cost_usd: 0,
    unknown_tokens: { input: 80000, output: 40000, cache_write: 0, cache_read: 0 },
  }),
  group("claude-opus-4-1", 20000, { output: 10000, cost_usd: 0.2 }),
];

const PARTIAL_GROUPS = [
  group("claude-sonnet-4-5", 60000, { output: 30000, cost_usd: 0.18 }),
  group("mystery-model", 30000, {
    output: 10000,
    unknown_pricing: true,
    unknown_tokens: { input: 0, output: 0, cache_write: 0, cache_read: 9000 },
  }),
];

const LONG_GROUPS = [
  group(
    "/Users/dev/very/deeply/nested/project/directory/name/that/is/extremely/long/tokenscope-monorepo",
    100000,
    { label: "tokenscope-monorepo", output: 50000, cost_usd: 0.35 },
  ),
  group("claude-sonnet-4-5-20250929-with-a-very-long-model-suffix-v2", 60000, {
    output: 30000,
    cost_usd: 0.2,
  }),
];

const MULTI_GROUPS = Array.from({ length: 30 }, (_, i) =>
  group(`model-${String(i).padStart(2, "0")}`, 40000 - i * 500, {
    output: 20000 - i * 200,
    cost_usd: 0.1,
  }),
);

// v0.9.1 缺陷 B + C（2026-11-14）：费用列布局与费用状态 fixture——
// 规则1 纯汇总+来源费用、规则2 显式 0、规则3 mixed、规则4 纯明细缺价。
// 8.2（第二轮复核）：rollup-paid 带 source_cost_state（full/partial 两个
// 变体由契约分别断言）；这里 partial 组披露覆盖不完整。
const SOURCE_COST_GROUPS = [
  // 规则1（v0.9.2）：有来源费用的汇总 token 不再计未定价——单金额 = 来源值。
  group("synthetic-rollup-paid", 100000, {
    output: 50000,
    cost_usd: 0,
    unknown_pricing: false,
    unknown_tokens: { input: 0, output: 0, cache_write: 0, cache_read: 0 },
    source_cost_usd: 7.25,
    total_cost_usd: 7.25,
    cost_detail: "rollup_only",
    source_cost_state: "full",
    requests: 30,
  }),
  // 显式 0：零费用覆盖，token 也不进未知。
  group("synthetic-rollup-zero", 40000, {
    output: 20000,
    cost_usd: 0,
    unknown_pricing: false,
    unknown_tokens: { input: 0, output: 0, cache_write: 0, cache_read: 0 },
    source_cost_usd: 0,
    total_cost_usd: 0,
    cost_detail: "rollup_only",
    source_cost_state: "full",
    requests: 12,
  }),
  // 部分覆盖：已知 7.25 + 缺失部分 10k token 未定价 → 金额 + †。
  group("synthetic-rollup-partial", 20000, {
    output: 10000,
    cost_usd: 0,
    unknown_pricing: true,
    unknown_tokens: { input: 10000, output: 0, cache_write: 0, cache_read: 0 },
    source_cost_usd: 7.25,
    total_cost_usd: 7.25,
    cost_detail: "rollup_only",
    source_cost_state: "partial",
    cost_partially_unknown: true,
    requests: 8,
  }),
  // mixed：明细估算 0.2 + 来源费用 9 → 单金额 9.20。
  group("synthetic-mixed", 60000, {
    output: 30000,
    cost_usd: 0.2,
    unknown_pricing: false,
    unknown_tokens: { input: 0, output: 0, cache_write: 0, cache_read: 0 },
    source_cost_usd: 9,
    total_cost_usd: 9.2,
    cost_detail: "mixed",
    source_cost_state: "full",
    requests: 18,
  }),
  // 零元价格（免费模型）：估算发生但金额 $0.00 → 显示 $0.00 而非「未知」。
  group("synthetic-free", 20000, {
    output: 10000,
    cost_usd: 0,
    has_estimated_cost: true,
    unknown_pricing: false,
    unknown_tokens: { input: 0, output: 0, cache_write: 0, cache_read: 0 },
    total_cost_usd: 0,
    cost_detail: "rollup_only",
    requests: 6,
  }),
  // v0.9.2 第十一轮：金额可确定（$2.00）、未定价 token 全 0，但依据含
  // 「线上缺缓存价按 0 估算」——浮层必须说明，金额区域仍只有一个金额。
  group("synthetic-cache-zero", 0, {
    output: 0,
    cache_read: 1000000,
    cache_write: 1000000,
    cost_usd: 2,
    has_estimated_cost: true,
    unknown_pricing: false,
    unknown_tokens: { input: 0, output: 0, cache_write: 0, cache_read: 0 },
    total_cost_usd: 2,
    cost_detail: "rollup_only",
    cache_price_zero_estimated: true,
    requests: 2,
  }),
  // 真实未定价：无候选（unknown 保留）。
  group("synthetic-unpriced", 30000, {
    output: 10000,
    cost_usd: 0,
    unknown_pricing: true,
    unknown_tokens: { input: 30000, output: 10000, cache_write: 0, cache_read: 0 },
    total_cost_usd: null,
    cost_partially_unknown: true,
    requests: 5,
  }),
  // 找到候选但所有实际用量都缺价（候选只提供 output 价、本行只用 input）：
  // 不是已知零元小计，必须显示「未知」。放在 unpriced 之后，避免前缀匹配
  // 误选（契约旧断言用 includes）。
  group("synthetic-unpriced-used", 25000, {
    output: 0,
    cost_usd: 0,
    unknown_pricing: true,
    unknown_tokens: { input: 25000, output: 0, cache_write: 0, cache_read: 0 },
    total_cost_usd: null,
    cost_partially_unknown: true,
    requests: 3,
  }),
];

// v0.9.4：跨渠道别名合并 + CCS 日汇总下钻 fixture。
// - anthropic/claudefable52：两个渠道 ID（anthropic/claude-fable-5.2 与
//   claude-fable-5-2）经**已核实别名映射**归一为**一行**（补修一：真实快照
//   有 24 个同末段候选，不再依赖「目录唯一候选」），下钻仍见两侧原始 ID。
// - claudeopus47：纯日汇总（无逐请求记录），下钻按两天返回两条 CCS 行。
// - claudesonnet45：mixed——原生请求 + 被覆盖请求 + 日汇总行，验证混合分页。
const ROLLUP_DRILL_GROUPS = [
  group("anthropic/claudefable52", 4810, {
    label: "Claude Fable 5.2",
    output: 2570,
    cost_usd: 1.4,
    total_cost_usd: 1.4,
    requests: 4,
  }),
  group("claudeopus47", 50100000, {
    label: "Claude Opus 4.7",
    output: 10050000,
    cache_write: 20030000,
    cache_read: 30018123,
    cost_usd: 801.5,
    total_cost_usd: 801.5,
    has_estimated_cost: true,
    cost_detail: "rollup_only",
    requests: 234,
  }),
  group("claudesonnet45", 2405, {
    label: "Claude Sonnet 4.5",
    output: 1285,
    cost_usd: 0.18,
    source_cost_usd: 5,
    total_cost_usd: 5.18,
    cost_detail: "mixed",
    source_cost_state: "full",
    requests: 51,
  }),
];

// v0.9.4 补修二：同一批行按项目聚合——CCS 日汇总没有项目归属，与无项目
// 请求同入「未知」组；被覆盖请求的用量已在日行里，不重复计入具体项目组。
// 两组之和与按模型视图逐项相等（请求 289 / 总输入 100,155,338 / 费用 808.08）。
const ROLLUP_DRILL_PROJECT_GROUPS = [
  group(UNKNOWN_PROJECT, 50102405, {
    label: UNKNOWN_PROJECT,
    output: 10051285,
    cache_write: 20030000,
    cache_read: 30018123,
    cost_usd: 801.68,
    source_cost_usd: 5,
    total_cost_usd: 806.68,
    cost_detail: "mixed",
    source_cost_state: "full",
    requests: 285,
  }),
  group("/home/dev/projects/tokenscope", 4810, {
    label: "tokenscope",
    output: 2570,
    cost_usd: 1.4,
    total_cost_usd: 1.4,
    requests: 4,
  }),
];

const HY3_KEY = "tencent/hy3";
const HY3_STATS_GROUPS = [
  group(HY3_KEY, 4200, {
    label: "Hy3",
    requests: 6,
    output: 880,
    cache_write: 245,
    cache_read: 320,
    cost_usd: 0.0031,
    source_cost_usd: 1.25,
    total_cost_usd: 1.2531,
    source_cost_state: "full",
    cost_detail: "mixed",
    unknown_pricing: true,
    unknown_tokens: { input: 0, output: 0, cache_write: 150, cache_read: 0 },
    cost_partially_unknown: true,
  }),
];

function hy3Request(i, model, agent, tokens, rates) {
  const ts = `2026-05-28 ${i + 10}:00:00`;
  const row = eventRow(i, { model, agent, identity: HY3_KEY });
  const lines = ["input", "output", "cache_write", "cache_read"].map((kind, n) => ({
    kind,
    tokens: tokens[n],
    unit_price: rates[n],
    subtotal: (tokens[n] * rates[n]) / 1e6,
    priced: rates[n] != null,
  }));
  const unknown = Object.fromEntries(lines.map((l) => [l.kind, l.priced ? 0 : l.tokens]));
  const cost = lines.reduce((sum, l) => sum + l.subtotal, 0);
  return {
    ...row,
    ts,
    cursor: `${ts}|${row.record_id}`,
    input: tokens[0],
    output: tokens[1],
    cache_write: tokens[2],
    cache_read: tokens[3],
    cost_usd: cost,
    cost_breakdown: {
      ...breakdown(cost),
      matched: { ...breakdown(cost).matched, raw_key: model },
      basis_value: tokens[0] + tokens[2] + tokens[3],
      lines,
      unknown,
      complete: Object.values(unknown).every((n) => !n),
    },
  };
}

/** 明细行：与汇总同源（empty → 零行；unknown → 未知价行；partial → 混合）。 */
function rowsFor(kind) {
  switch (kind) {
    case "empty":
      return [];
    case "unknown":
      return [
        eventRow(1, { model: "gpt-5-codex", cost_usd: null, breakdown: null }),
        eventRow(2, { model: "claude-opus-4-1", cost_usd: 0.2 }),
        eventRow(3, { model: "gpt-5-codex", cost_usd: null, breakdown: null }),
      ];
    case "partial":
      return [
        eventRow(1, { model: "claude-sonnet-4-5", cost_usd: 0.18 }),
        eventRow(2, {
          model: "mystery-model",
          cost_usd: 0.02,
          breakdown: partialBreakdown(0.02),
        }),
        eventRow(3, { model: "mystery-model", cost_usd: 0.03, breakdown: partialBreakdown(0.03) }),
      ];
    case "long":
      return [
        eventRow(1, { project: LONG_SOURCE_DIR, model: "claude-sonnet-4-5-20250929-v2" }),
        eventRow(2, {
          project: LONG_SOURCE_DIR,
          model: "claude-sonnet-4-5-20250929-v2",
          cost_usd: 0.008,
        }),
      ];
    case "source-cost":
      // 明细与汇总同源：mixed 组的请求行可下钻核对；纯汇总组不发明请求行
      // （日汇总没有请求时间——契约只看汇总页费用列）。
      return [
        eventRow(1, { model: "synthetic-mixed", cost_usd: 0.2 }),
        eventRow(2, { model: "synthetic-unpriced", cost_usd: null, breakdown: null }),
      ];
    case "multi":
      return Array.from({ length: 8 }, (_, i) =>
        eventRow(i + 1, { model: `model-${String(i).padStart(2, "0")}` }),
      );
    case "legacy-model-drill":
      return [eventRow(1, { model: "spacebunny", identity: "spacebunny" })];
    case "legacy-model-ambiguous":
      return [
        eventRow(1, { model: "spacebunny", identity: "spacebunny" }),
        eventRow(2, { model: "opencode-go/spacebunny", identity: "opencodego/spacebunny" }),
      ];
    case "hy3-stats":
      return [
        hy3Request(3, "tencent/hy3:free", "claude-code", [200, 80, 5, 20], [0, 0, 0, 0]),
        hy3Request(2, HY3_KEY, "claude-code", [0, 0, 150, 0], [2, 5, null, 1]),
        hy3Request(1, "hy3", "workbuddy", [1000, 200, 0, 100], [2, 5, null, 1]),
        rollupRow("2026-05-28", {
          model: HY3_KEY,
          label: "Hy3",
          models: ["tencent/hy3:free"],
          requests: 3,
          input: 3000,
          output: 600,
          cache_write: 90,
          cache_read: 200,
          cost_usd: 1.25,
          source_cost_usd: 1.25,
        }),
      ];
    case "rollup-drill":
      // 行序镜像后端两段：事件段（原生请求）在前，日汇总段在后。
      return [
        // Fable：两侧渠道原始 ID，identity 同为规范键（下钻按身份命中两侧）。
        eventRow(1, {
          model: "anthropic/claude-fable-5.2",
          identity: "anthropic/claudefable52",
          cost_usd: 0.5,
        }),
        eventRow(2, {
          model: "claude-fable-5-2",
          identity: "anthropic/claudefable52",
          cost_usd: 0.4,
        }),
        eventRow(3, {
          model: "anthropic/claude-fable-5.2",
          identity: "anthropic/claudefable52",
          cost_usd: 0.3,
        }),
        eventRow(4, {
          model: "claude-fable-5-2",
          identity: "anthropic/claudefable52",
          cost_usd: 0.2,
        }),
        // Sonnet mixed：原生 + 被覆盖请求（事件段），随后日汇总行（汇总段）。
        // 原生那条无项目归属 → 与 CCS 日行同属「未知」项目组（补修二）。
        eventRow(5, {
          model: "claude-sonnet-4-5",
          identity: "claudesonnet45",
          cost_usd: 0.18,
          project: UNKNOWN_PROJECT,
        }),
        eventRow(6, {
          model: "claude-sonnet-4-5",
          identity: "claudesonnet45",
          cost_usd: 0.12,
          covered_by_rollup: "2026-05-28",
        }),
        // 汇总段按后端冻结索引排序：日降序，同日按规范身份键升序。
        // Opus 纯日汇总：两天两条 CCS 行，无逐请求记录。
        rollupRow("2026-05-29", {
          requests: 11,
          input: 100000,
          output: 50000,
          cache_write: 30000,
          cache_read: 18123,
          cost_usd: 1.5,
        }),
        rollupRow("2026-05-28", {
          requests: 223,
          input: 50000000,
          output: 10000000,
          cache_write: 20000000,
          cache_read: 30000000,
          cost_usd: 800,
        }),
        rollupRow("2026-05-28", {
          model: "claudesonnet45",
          label: "Claude Sonnet 4.5",
          models: ["claude-sonnet-4-5"],
          requests: 50,
          input: 1200,
          output: 640,
          cost_usd: 5,
          source_cost_usd: 5,
        }),
      ];
    default:
      return [
        eventRow(1, { cost_usd: 0.0126 }),
        eventRow(2, { cost_usd: 0.008 }),
        eventRow(3, { cost_usd: null, breakdown: null, model: "mystery-model" }),
        eventRow(4, { agent: "codex", model: "gpt-5-codex", cost_usd: 0.004 }),
        eventRow(5, { agent: "codex", model: "gpt-5-codex", cost_usd: 0.005 }),
        eventRow(6, { cost_usd: 0.006 }),
      ];
  }
}

function dimGroups(kind, by, session) {
  if (kind === "legacy-model-drill" || kind === "legacy-model-ambiguous") {
    return rowsFor(kind).map((r) =>
      group(r.identity ?? r.model, r.input, {
        label: r.model === "spacebunny" ? "Space Bunny" : "Space Bunny hosted",
        output: r.output,
        requests: 1,
        cost_usd: r.cost_usd,
        total_cost_usd: r.cost_usd,
      }),
    );
  }
  if (kind === "hy3-stats") {
    return by === "day"
      ? [{ ...HY3_STATS_GROUPS[0], key: "2026-05-28", label: null }]
      : HY3_STATS_GROUPS;
  }
  const base =
    kind === "multi"
      ? MULTI_GROUPS
      : kind === "unknown"
        ? UNKNOWN_GROUPS
        : kind === "partial"
          ? PARTIAL_GROUPS
          : kind === "long"
            ? LONG_GROUPS
            : kind === "source-cost"
              ? SOURCE_COST_GROUPS
              : kind === "rollup-drill"
                ? ROLLUP_DRILL_GROUPS
                : kind === "empty"
                  ? []
                  : NORMAL_GROUPS;
  if (kind === "multi") {
    // F02 浏览器契约：同一份真实组件随筛选状态产生 30/20/4/14/0 个类别，
    // 用于验证高度变化、维度切换、按日 7→14 与空→有值时的柱形中间帧。
    const range = session?.range ?? null;
    const allTime = range == null;
    const daySpan = (() => {
      if (allTime) return 7;
      if (range.granularity === "instant") return 0;
      const from = Date.parse(`${range.from}T00:00:00Z`);
      const to = Date.parse(`${range.to}T00:00:00Z`);
      if (!Number.isFinite(from) || !Number.isFinite(to)) return 7;
      return Math.max(1, Math.round((to - from) / 86_400_000) + 1);
    })();
    if (daySpan === 0) return [];
    const picks = (indices) => indices.map((index) => base[index]).filter(Boolean);
    if (by === "day") {
      // 不同日期跨度使用不同取值，保证 7→14 也是真实数值过渡而不是只多几根柱。
      const indices =
        daySpan <= 1
          ? [0]
          : daySpan <= 7
            ? [0, 2, 4, 6, 8, 10, 12]
            : Array.from({ length: daySpan }, (_, i) => i);
      return picks(indices)
        .slice(0, daySpan)
        .map((g, i) => ({
          ...g,
          key: `2026-09-${String(i + 1).padStart(2, "0")}`,
          label: null,
        }));
    }
    const modelIndices = allTime
      ? Array.from({ length: 30 }, (_, i) => i)
      : daySpan <= 1
        ? [0, 8, 16, 24]
        : daySpan <= 7
          ? Array.from({ length: 30 }, (_, i) => i).filter((i) => i % 3 !== 2)
          : daySpan <= 14
            ? Array.from({ length: 14 }, (_, i) => i * 2)
            : Array.from({ length: 30 }, (_, i) => i);
    const modelSpan = picks(modelIndices);
    if (by === "model")
      return modelSpan.map((g, i) => ({ ...g, key: `multi-model-${i}`, label: null }));
    if (by === "project")
      return modelSpan.map((g, i) => ({
        ...g,
        key: `/proj/multi-${i}`,
        label: `multi-project-${i}`,
      }));
    if (by === "agent")
      return [
        group("claude-code", 200000, { output: 100000, cost_usd: 0.8, requests: 30 }),
        group("codex", 80000, { output: 40000, cost_usd: 0.3, requests: 12 }),
      ];
    return modelSpan;
  }
  if (by === "model") {
    // v0.9.1：source-cost fixture 的 key 是契约的身份锚点（synthetic-*），
    // 不做 `${kind}-model-${i}` 重写。v0.9.4：rollup-drill 同理（规范身份键）。
    if (kind === "source-cost" || kind === "rollup-drill") return base;
    return base.map((g, i) => ({ ...g, key: `${kind}-model-${i}`, label: null }));
  }
  if (by === "project") {
    // v0.9.4 补修二：rollup-drill 的项目视图保留真实身份键（含「未知」），
    // 不做 `/proj/${kind}-${i}` 重写——否则契约无法点击「未知」组下钻。
    if (kind === "rollup-drill") return ROLLUP_DRILL_PROJECT_GROUPS;
    return base.map((g, i) => ({ ...g, key: `/proj/${kind}-${i}`, label: `${kind}-project-${i}` }));
  }
  if (by === "day") {
    // 日维度的类别必须是日期——否则"切维后不残留旧类别"会被 fixture 自己满足。
    return base.map((g, i) => ({
      ...g,
      key: `2026-09-${String(i + 1).padStart(2, "0")}`,
      label: null,
    }));
  }
  if (by === "agent")
    return [
      group("claude-code", 200000, { output: 100000, cost_usd: 0.8, requests: 30 }),
      group("codex", 80000, { output: 40000, cost_usd: 0.3, requests: 12 }),
    ];
  return base;
}

/** 设置页价格表视图（SF07 三态：number | "same_as_input" | null）。 */
function pricingView() {
  return {
    path: "C:/Users/dev/AppData/Roaming/tokenscope/pricing.toml",
    modelsdev_path: "C:/Users/dev/AppData/Roaming/tokenscope/models.dev.json",
    modelsdev_synced_at: AS_OF,
    modelsdev_count: 42,
    openrouter_path: "C:/Users/dev/AppData/Roaming/tokenscope/openrouter.json",
    openrouter_synced_at: AS_OF,
    openrouter_count: 18,
    external_count: 5,
    entries: [
      {
        prefix: "claude-sonnet-4-5",
        name: "Claude Sonnet 4.5",
        channel: null,
        input: 3,
        output: 15,
        cache_write: "same_as_input",
        cache_read: 0.3,
        source: "external",
        base_incomplete: false,
        basis: "prompt_tokens",
        has_tiered_pricing: false,
      },
      {
        prefix: "mystery-model",
        name: null,
        channel: null,
        input: null,
        output: null,
        cache_write: null,
        cache_read: null,
        source: "models.dev",
        base_incomplete: true,
        basis: null,
        has_tiered_pricing: false,
      },
    ],
    warnings: [],
  };
}

// ── 会话表（SF04：多 query_id、各自冻结参数与游标位置） ─────────────
/**
 * @param {object} cfg
 * @param {object[]} cfg.rows 明细全量行
 * @param {(by: string) => object[]} cfg.groupsOf 按维度取汇总分组
 * @param {number} cfg.pageSize 每页行数
 * @param {number} cfg.expireAfterPages 第几页之后返回 query_expired（Infinity = 不过期）
 */
function createSessionTable(cfg) {
  const pageSize = cfg.pageSize ?? 2;
  const expireAfterPages = cfg.expireAfterPages ?? Infinity;
  const sessions = new Map();
  let counter = 0;

  /**
   * U01：按请求的时间参数回传**冻结的范围**（与后端 `RangeView` 同形）——
   * 界面标签/悬停提示只读它，契约才能断言"范围与汇总同源"。
   * 四组参数（days / rollingHours / startAt+endAt / untilNow）与后端一致。
   */
  function rangeOf(args) {
    const rolling = args?.rollingHours;
    const startAt = typeof args?.startAt === "string" ? args.startAt : null;
    const endAt = typeof args?.endAt === "string" ? args.endAt : null;
    const untilNow = args?.untilNow === true;
    if (rolling != null) {
      return {
        granularity: "instant",
        start_local: ROLLING_START_LOCAL,
        end_local: AS_OF_LOCAL_MINUTE,
        start: ROLLING_START_UTC,
        end: AS_OF,
      };
    }
    if (startAt) {
      const midnight = startAt.slice(11) === "00:00";
      const lastMinute = endAt != null && endAt.slice(11) === "23:59";
      if (midnight && (lastMinute || untilNow)) {
        return {
          granularity: "day",
          from: startAt.slice(0, 10),
          to: lastMinute ? endAt.slice(0, 10) : AS_OF_DAY,
        };
      }
      return {
        granularity: "instant",
        start_local: startAt,
        end_local: untilNow ? AS_OF_LOCAL_MINUTE : endAt,
        start: AS_OF,
        end: AS_OF,
      };
    }
    if (args?.days != null) {
      const n = Math.max(1, Number(args.days) || 1);
      return { granularity: "day", from: dayMinus(AS_OF_DAY, n - 1), to: AS_OF_DAY };
    }
    return null;
  }

  function begin(args) {
    counter += 1;
    // 每个会话有独立 query_id（跨会话不复用），并**冻结**建会话时的参数。
    const id = `q-syn-${counter}-g1`;
    const range = rangeOf(args);
    sessions.set(id, {
      by: args?.by ?? "day",
      tz: args?.tz ?? TZ,
      range,
      frozenRows: cfg.rows.slice(),
      pagesServed: 0,
      cursors: new Set(),
    });
    return {
      queryId: id,
      generation: 1,
      pricingRevision: PRICING_REVISION,
      timezone: args?.tz ?? TZ,
      asOf: AS_OF,
      range,
    };
  }

  function summary(id) {
    const s = sessions.get(id);
    if (!s) return reject(`query_expired: 会话 ${id} 不存在或已失效，请刷新重试`);
    const real = cfg.groupsOf(s.by, s);
    const total = totals(real);
    return {
      query_id: id,
      pricing_revision: PRICING_REVISION,
      timezone: s.tz,
      generated_at: AS_OF,
      // U01：范围与汇总同源（界面显示必须取自这里）。
      range: s.range ?? null,
      sources: [
        {
          agent: "claude-code",
          stats: { files_scanned: 12, lines_seen: 800, events: s.frozenRows.length },
        },
        { agent: "codex", stats: { files_scanned: 4, lines_seen: 200, events: 1 } },
      ],
      by: s.by,
      groups: real.length > 0 ? [...real, total] : [],
      totals: total,
      warnings: [],
    };
  }

  function events(id, args) {
    const s = sessions.get(id);
    if (!s) return reject(`query_expired: 会话 ${id} 不存在或已失效，请刷新重试`);
    const rows = s.frozenRows;
    const before = args?.before ?? null;
    const migrate = args?.migrateLegacyModel === true;
    if (migrate && (before != null || typeof args.model !== "string" || !args.model))
      return reject("旧模型下钻只允许在模型首页迁移");
    const model = migrate ? (cfg.legacyModelTargets?.[args.model] ?? null) : args?.model;
    // 下钻过滤与后端一致（模型/项目/日）。模型按统计分组键命中
    // （identity 缺省退回 model），明细行仍保留原始渠道 ID 供展示。
    let scoped = rows;
    if (model) scoped = scoped.filter((r) => (r.identity ?? r.model) === model);
    // v0.9.4 补修二：日汇总行没有项目归属，只命中「未知」筛选（与聚合分组
    // 同一判定）；具体项目仍只匹配有该项目归属的请求行。
    if (args?.project)
      scoped = scoped.filter((r) =>
        r.rollup ? args.project === UNKNOWN_PROJECT : r.project === args.project,
      );
    if (args?.day) scoped = scoped.filter((r) => r.ts.startsWith(args.day));
    // 按真实后端 PageCursor v2 格式为本次会话签发游标：每次刷新新建 query_id 时
    // 游标都会随 qid 变化，仅用于会话内分页；跨刷新稳定性由独立的 row_id 承载。
    const mfp = JSON.stringify([s.by, s.tz, s.range ?? null]);
    const dfp = JSON.stringify([model ?? null, args?.project ?? null, args?.day ?? null]);
    let rollupIndex = 0;
    const scopedWithCursor = scoped.map((r, i) => {
      const sessionCursor = r.rollup
        ? JSON.stringify({
            v: 2,
            qid: id,
            mfp,
            dfp,
            ts: r.ts,
            rid: "",
            seq: 0,
            kind: "rollup",
            ridx: rollupIndex++,
          })
        : JSON.stringify({
            v: 2,
            qid: id,
            mfp,
            dfp,
            ts: `${r.ts.replace(" ", "T")}.000Z`,
            rid: r.record_id ?? "",
            seq: i,
          });
      return { ...r, cursor: sessionCursor };
    });
    // 翻页偏移在**当前筛选后的行序**内定位（与后端游标按筛选指纹定位一致）；
    // 用全量行序的下标切筛选后的列表会漏掉跨页的日汇总行。
    let offset = 0;
    if (before != null) {
      if (!s.cursors.has(before)) {
        // 游标必须属于当前会话（外会话/旧磁盘视图的游标 → 结构化拒绝）。
        return reject("query_expired: 游标不属于当前查询会话，请刷新重试");
      }
      const idx = scopedWithCursor.findIndex((r) => r.cursor === before);
      offset = idx + 1;
    }
    s.pagesServed += 1;
    if (s.pagesServed > expireAfterPages) {
      sessions.delete(id);
      return reject("query_expired: 查询会话已过期，请刷新重试");
    }
    const page = scopedWithCursor.slice(offset, offset + pageSize);
    for (const r of page) s.cursors.add(r.cursor);
    return {
      query_id: id,
      pricing_revision: PRICING_REVISION,
      rows: page,
      total: scopedWithCursor.length,
      warnings: [],
      ...(migrate ? { model_filter_migration: { from: args.model, to: model } } : {}),
    };
  }

  return {
    begin,
    summary,
    events,
    /** 强制让某会话失效（测试可在页面上读取到句柄后再触发过期）。 */
    expire(id) {
      sessions.delete(id);
    },
    ids() {
      return [...sessions.keys()];
    },
    size() {
      return sessions.size;
    },
  };
}

/**
 * 构造指定名称的 fixture。
 * @param {string} name
 * @returns {{ name: string, meta: object, ipc: (cmd: string, args: object) => unknown,
 *   table: ReturnType<typeof createSessionTable>, settleDeferred: (key: string, value: unknown) => void,
 *   failDeferred: (key: string, message: string) => void, deferredState: () => string[] }}
 */
export function buildFixture(name) {
  const cfg = SCENARIOS[name] ?? SCENARIOS.normal;
  // 非时间维度行高契约：模型 / 项目 / 应用统一用合成数据覆盖 5/20/40 行，
  // 四桶互斥堆叠均有非零值；展示名与身份键故意不同（项目含长路径以验证轴上省略与悬浮全名）。
  const rowCount = cfg.modelCount;
  const stackedTokens = (input) => ({
    output: Math.round(input * 0.5),
    cache_write: Math.round(input * 0.25),
    cache_read: Math.round(input * 0.25),
  });
  const modelGroups = rowCount
    ? Array.from({ length: rowCount }, (_, i) => {
        const input = (rowCount - i) * 1000;
        return {
          ...group(`readable-model-${i}`, input, stackedTokens(input)),
          label: `Model ${String(i).padStart(2, "0")} / a-very-long-friendly-model-name-for-truncation`,
        };
      })
    : null;
  const projectGroups = rowCount
    ? Array.from({ length: rowCount }, (_, i) => {
        const input = (rowCount - i) * 1000;
        return {
          ...group(
            `/workspace/org/team/repo-group/Project ${String(i).padStart(2, "0")} / a-very-long-project-directory-name-for-truncation`,
            input,
            stackedTokens(input),
          ),
          label: `Project ${String(i).padStart(2, "0")} / a-very-long-project-directory-name-for-truncation`,
        };
      })
    : null;
  const agentGroups = rowCount
    ? Array.from({ length: rowCount }, (_, i) => {
        const input = (rowCount - i) * 1000;
        return {
          ...group(`readable-agent-${i}`, input, stackedTokens(input)),
          label: `Agent ${String(i).padStart(2, "0")} / synthetic-coding-assistant`,
        };
      })
    : null;
  const mixedCount = cfg.mixedRowCount;
  const mixedModelGroups = mixedCount
    ? Array.from({ length: mixedCount }, (_, i) => {
        const input = (mixedCount - i) * 1000;
        const label =
          i === 1
            ? "DeepSeek V4.1 Flash 1017"
            : i === 19
              ? "DeepSeek V4 Flash 0731"
              : i === 39
                ? "Model 39 / an-extra-long-friendly-model-name-that-must-truncate-at-end-never-left"
                : i === 41
                  ? "Nemotron 3 Ultra 550B A55B"
                  : `m${String(i).padStart(2, "0")}`;
        return {
          ...group(`mixed-model-${i}`, input, stackedTokens(input)),
          label,
        };
      })
    : null;
  const mixedProjectGroups = mixedCount
    ? Array.from({ length: mixedCount }, (_, i) => {
        const input = (mixedCount - i) * 1000;
        const label =
          i === 1
            ? "DeepSeek-Workspace-1017"
            : i === 19
              ? "DeepSeek-Workspace-0731"
              : i === 39
                ? "Project 39 / an-extra-long-project-directory-name-that-must-truncate-at-end-never-left"
                : i === 41
                  ? "Nemotron 3 Ultra 550B Repo"
                  : `p${String(i).padStart(2, "0")}`;
        return {
          ...group(`/workspace/org/team/repo-group/${label}`, input, stackedTokens(input)),
          label,
        };
      })
    : null;
  const mixedAgentGroups = mixedCount
    ? Array.from({ length: mixedCount }, (_, i) => {
        const input = (mixedCount - i) * 1000;
        const label =
          i === 1
            ? "DeepSeek Agent 1017"
            : i === 19
              ? "DeepSeek Agent 0731"
              : i === 39
                ? "Agent 39 / an-extra-long-coding-assistant-display-name-for-end-ellipsis-check"
                : i === 41
                  ? "Nemotron 3 Ultra 550B Agent"
                  : `a${String(i).padStart(2, "0")}`;
        return {
          ...group(`mixed-agent-${i}`, input, stackedTokens(input)),
          label,
        };
      })
    : null;
  const activeModelGroups = mixedModelGroups ?? modelGroups;
  const activeProjectGroups = mixedProjectGroups ?? projectGroups;
  const activeAgentGroups = mixedAgentGroups ?? agentGroups;
  const rows = activeModelGroups
    ? activeModelGroups.map((g, i) => eventRow(i + 1, { model: g.key }))
    : rowsFor(cfg.kind);
  const table = createSessionTable({
    rows,
    groupsOf: (by, session) => {
      if (by === "model" && activeModelGroups) return activeModelGroups;
      if (by === "project" && activeProjectGroups) return activeProjectGroups;
      if (by === "agent" && activeAgentGroups) return activeAgentGroups;
      return dimGroups(cfg.kind, by, session);
    },
    pageSize: cfg.pageSize ?? 2,
    expireAfterPages: cfg.expireAfterPages ?? Infinity,
    legacyModelTargets: cfg.legacyModelTargets,
  });

  // 挂起响应：key → {resolve, reject}，由测试在确定时刻 settle。
  const pending = new Map();
  function settleDeferred(key, value) {
    const p = pending.get(key);
    if (!p)
      throw new Error(
        `没有挂起的 deferred：${key}（现有：${[...pending.keys()].join(",") || "无"}）`,
      );
    pending.delete(key);
    p.resolve(value);
  }
  function failDeferred(key, message) {
    const p = pending.get(key);
    if (!p) throw new Error(`没有挂起的 deferred：${key}`);
    pending.delete(key);
    p.reject(new Error(message));
  }

  // PR3：来源行可变集合（cfg.sourceRows 指定初始集；缺省默认两行）。
  let sourceRows =
    (cfg.sourceRows ?? "default") === "merged"
      ? SOURCE_ROWS_MERGED_AND_LONG.map((r) => ({ ...r, origins: [...r.origins] }))
      : SOURCE_ROWS_DEFAULT.map((r) => ({ ...r, origins: [...r.origins] }));

  // 可变状态（错误恢复类 fixture 需要"第一次失败、重试成功"）
  const state = {
    settingsGets: 0,
    syncRuns: 0,
    statusReads: 0,
    sourceReads: 0,
    sourceWrites: 0,
    savedSources:
      cfg.sourceConfig === "legacy-reset"
        ? {
            claude: {
              enabled: true,
              auto_discover: false,
              excluded_auto_paths: ["C:/Users/dev/.claude/projects"],
              additional_paths: [{ path: LONG_SOURCE_DIR, enabled: true }],
            },
          }
        : {},
    closeWrites: 0,
    bootstrapCalls: 0,
    aboutVersionReads: 0,
  };

  /** 设置读取响应（按 cfg.settings 模式）。
   *
   * 同意后，语言与时区会在设置预读前分别读取 `settings_get`。
   * 错误恢复夹具从设置预读起拒绝读取，直到契约执行真实重试动作；
   * 后台刷新不能替用户完成重试。
   */
  function settingsResponse() {
    state.settingsGets += 1;
    const n = state.settingsGets;
    if (cfg.settings === "fail-then-ok") {
      if (n >= 3 && !state.allowSettingsRetry) return reject("设置文件损坏（合成）");
      return {
        close_action: "quit",
        price_auto_sync: true,
        // U06：自动读取间隔（后端缺省 300）。
        collect_interval_secs: 300,
        sources: {
          claude: { enabled: true, dir: "C:/restored/claude" },
          codex: { enabled: false, dir: "C:/restored/codex" },
        },
      };
    }
    if (cfg.settings === "close-quit") {
      // AP04：已确认的关闭动作（quit）——用于"写入失败必须回退到已确认值"。
      return {
        close_action: "quit",
        price_auto_sync: true,
        collect_interval_secs: 300,
        sources: {
          claude: { enabled: true, dir: "C:/confirmed/claude" },
          codex: { enabled: false, dir: "C:/confirmed/codex" },
        },
      };
    }
    if (cfg.settings === "defer-second-read") {
      // RC09：首读失败（错误条出现、页面级 loading 已结束）→ 用户点重试发起
      // 第二次读取并挂起 → 期间编辑并保存 → 测试释放"旧值"读取。
      // 这一步必须是物理上可操作的：页面遮罩还在时用户根本点不到保存。
      if (n < 3) return { close_action: null, price_auto_sync: true, collect_interval_secs: 300 };
      if (!state.allowSettingsRetry) return reject("设置读取失败（合成）");
      return defer(`settings_get#${n}`);
    }
    return {
      close_action: null,
      price_auto_sync: true,
      collect_interval_secs: 300,
      sources: structuredClone(state.savedSources),
    };
  }

  /** 挂起的第二次 settings_get 在测试里被释放时使用的"旧值"载荷。 */
  const staleSettingsPayload = {
    close_action: "minimize",
    price_auto_sync: false,
    sources: { claude: { enabled: true, dir: "C:/old" }, codex: { enabled: true, dir: "D:/old" } },
  };

  function common(cmd, args) {
    switch (cmd) {
      // P06：隐私引导——普通场景等价"已有有效同意记录（ready）"，
      // 未同意场景由 cfg.privacy === "pending" 返回 needs_consent，
      // 业务命令在 ipc() 里统一被拒绝。
      // BS04：defer-first 第 1 次检查挂起（模拟检查耗时长的现场），
      // 之后的调用（重新检查）照常返回 ready。
      case "privacy_bootstrap":
        if (cfg.privacy === "defer-first") {
          state.bootstrapCalls += 1;
          if (state.bootstrapCalls === 1) return defer("privacy_bootstrap#1");
          return privacySnapshot("ready");
        }
        return privacySnapshot(cfg.privacy === "pending" ? "needs_consent" : "ready");
      case "privacy_accept":
        return privacySnapshot("ready");
      case "privacy_exit_resolve":
        return null;
      case "startup_diagnostics":
        return (
          cfg.startup ?? {
            state: "ok",
            dir: "C:/Users/dev/AppData/Roaming/tokenscope/logs",
            message: null,
          }
        );
      case "plugin:event|listen":
        return 1;
      case "plugin:event|unlisten":
        return null;
      case "plugin:window|set_theme":
        return null;
      case "plugin:window|theme":
        // 合成浏览器由调用方模拟系统明暗，不覆盖页面的媒体查询。
        return null;
      // 设置 → 关于：Tauri 只读 app API。只在真正进入关于时被调用；失败场景
      // 首次拒绝、重试成功，用于验证错误原因与重试路径。
      case "plugin:app|version": {
        state.aboutVersionReads += 1;
        if (cfg.aboutVersion === "fail-then-ok" && state.aboutVersionReads === 1)
          return reject("版本读取失败（合成）");
        return FIXTURE_APP_VERSION;
      }
      case "collection_status":
        // PR2：只读采集状态快照——浏览器契约里等价"最近一轮成功、无警告"。
        // latestGeneration 为 null：不触发"有新数据"自动刷新，保持既有
        // 契约的查询次数语义不变。
        return {
          revision: 2,
          runId: 1,
          phase: "succeeded",
          trigger: "startup",
          latestGeneration: null,
          changed: true,
          hasWarnings: false,
          lastCompletedAt: "2026-10-15T02:16:05.041Z",
          error: null,
        };
      case "pricing_status": {
        state.statusReads += 1;
        // RC09：状态读取失败形态——pricing_status 本身拒绝（不是价格列表）。
        if (cfg.statusFails) return reject("pricing_status 读取失败（合成）");
        if (cfg.sync === "partial-then-ok") {
          // 同步前：还没有可用价格；同步后：主源已可用（needsSync=false）。
          return state.syncRuns > 0 ? { ...pricingStatusOk } : { ...pricingStatusNeedsSync };
        }
        // AP05：按 DTO 区分横幅状态——needsSync 与 hasAnyPricing 是两个独立维度。
        if (cfg.pricing === "needs-sync-external-only")
          return { ...pricingStatusNeedsSyncExternalOnly };
        if (cfg.pricing === "needs-sync-openrouter-only")
          return { ...pricingStatusNeedsSyncOpenrouterOnly };
        if (cfg.pricing === "none-available") return { ...pricingStatusNeedsSync };
        return pricingStatusOk;
      }
      case "source_status": {
        state.sourceReads += 1;
        // AP06：首次检测失败 / 目录尚未修好 → 用户重试或手动刷新后必须重查。
        if (cfg.sourceStatus === "fail-then-ready") {
          if (state.sourceReads === 1) return reject("来源状态读取失败（合成）");
          return [...sourceStatusReady, ...quietSourceStatuses];
        }
        if (cfg.sourceStatus === "missing-then-ready") {
          const statuses = state.sourceReads === 1 ? sourceStatusMissing : sourceStatusReady;
          return [...statuses, ...quietSourceStatuses];
        }
        if (
          cfg.sourceConfig === "legacy-reset" &&
          state.savedSources.claude?.enabled !== false &&
          state.savedSources.claude?.additional_paths?.length
        ) {
          return [
            {
              agent: "claude-code",
              dir: LONG_SOURCE_DIR,
              enabled: true,
              exists: true,
              files: 0,
              state: "conflict",
              diagnostics: [{ kind: "file_conflict", path: LONG_SOURCE_DIR }],
            },
            ...sourceStatusReady.filter((s) => s.agent !== "claude-code"),
          ];
        }
        return cfg.kind === "long" ? sourceStatusLong : sourceStatusReady;
      }
      case "view_cache_load":
        return cfg.viewCache ?? null;
      case "view_cache_save":
        return null;
      case "settings_get":
        return settingsResponse();
      case "settings_set_close_action": {
        state.closeWrites += 1;
        // AP04：写入被后端拒绝（不是读取失败）——界面必须回退到已确认值。
        if (cfg.closeWrite === "fail-then-ok" && state.closeWrites === 1)
          return reject("写入设置失败：磁盘不可写（合成）");
        return null;
      }
      case "settings_set_collect_interval": {
        // U06：自动读取间隔（白名单 5/10/30/60/300/600）——返回落盘值；
        // 界面写入走串行保存队列，白名单外的值后端会拒绝（这里同形拒绝）。
        const secs = args?.secs;
        if (![5, 10, 30, 60, 300, 600].includes(secs))
          return reject(`自动读取间隔只能是 5/10/30/60/300/600 秒（收到 ${secs}）`);
        return secs;
      }
      case "settings_set_language": {
        // i18n：后端只接受 zh-CN / en-US（同形拒绝其余取值）。
        const language = String(args?.language ?? "").trim();
        if (language !== "zh-CN" && language !== "en-US")
          return reject("界面语言只接受 zh-CN / en-US（收到 ）");
        return language;
      }
      case "settings_set_price_auto_sync":
        return args?.enabled ?? true;
      case "cache_stats":
      case "refresh_cache":
        return { path: "C:/Users/dev/AppData/Roaming/tokenscope/cache.db", files: 3, events: 120 };
      case "pricing_entries": {
        if (cfg.statusFails) return reject("价格状态读取失败（合成）");
        const view = pricingView();
        if (cfg.largePricing) {
          const sample = view.entries[0];
          view.entries = Array.from({ length: 8466 }, (_, i) => ({
            ...sample,
            prefix: `synthetic-model-${i}`,
            name: `合成模型 ${i}`,
            source: "models.dev",
          }));
          view.modelsdev_count = 8466;
        }
        return view;
      }
      case "autostart_status":
        return false;
      case "autostart_set":
        return true;
      case "source_config_set": {
        state.sourceWrites += 1;
        // AP04/Task 2：后端按行拒绝（目录冲突）——错误必须只归属该来源行。
        if (cfg.sourceWrite === "fail-then-ok" && state.sourceWrites === 1)
          return reject("来源目录冲突：两个启用的来源不能指向同一目录（合成）");
        // 成功写入必须可读回；设置保存通知刷新后不能凭空退回旧目录。
        const key = args.agent.replaceAll("-", "_");
        state.savedSources[key] = { ...state.savedSources[key], enabled: args.enabled };
        // PR3：总开关只写 enabled（dir 参数已废弃，不得覆盖列表）。
        const row = sourceRows.find((r) => r.agent === args.agent);
        if (row) row.enabled = args.enabled;
        return null;
      }
      // ── PR3 §5：来源目录管理（列表/追加/移除/行启停/自动开关）──
      case "source_paths_list": {
        state.sourceReads += 1;
        return sourceRows.map((r) => ({ ...r, origins: [...r.origins] }));
      }
      case "source_paths_reset_default": {
        const agent = args.agent;
        const key = agent.replaceAll("-", "_");
        state.savedSources[key] = { enabled: state.savedSources[key]?.enabled ?? true };
        sourceRows = [
          ...sourceRows.filter((row) => row.agent !== agent),
          ...SOURCE_ROWS_DEFAULT.filter((row) => row.agent === agent).map((row) => ({
            ...row,
            enabled: state.savedSources[key].enabled,
          })),
        ];
        return null;
      }
      case "source_path_add": {
        const path = String(args?.path ?? "").trim();
        if (!/^[a-zA-Z]:[\/]/.test(path))
          return reject(`目录必须是绝对路径：${path || "（空）"}（合成）`);
        const exists = sourceRows.find((r) => r.canonical_identity === path.toLowerCase());
        if (exists) return reject(`目录已在列表中：${exists.path}（合成）`);
        // 合成口径：C:/Users/dev 的子目录一律按"与默认根嵌套"拒绝（父/子）。
        if (
          path.toLowerCase().startsWith("c:/users/dev/") &&
          !path.toLowerCase().includes("history")
        )
          return reject("目录与已有来源存在嵌套关系（合成）：请改用互不嵌套的目录");
        const id = path.toLowerCase();
        sourceRows.push({
          id,
          agent: args.agent,
          path,
          canonical_identity: id,
          identity_confirmed: true,
          origins: ["手动"],
          mapping_path: null,
          row_enabled: true,
          enabled: true,
          state: "ready",
          diagnostics: [],
        });
        return `added:${id}`;
      }
      case "source_path_remove": {
        const before = sourceRows.length;
        sourceRows = sourceRows.filter(
          (r) => !(r.agent === args.agent && r.id === args.id && r.origins.includes("手动")),
        );
        if (sourceRows.length === before) return reject("该行没有可移除的手动目录（合成）");
        return null;
      }
      case "source_path_set_enabled": {
        const row = sourceRows.find((r) => r.agent === args.agent && r.id === args.id);
        if (!row) return reject("来源已变化，请重试（合成）");
        row.row_enabled = args.enabled;
        row.enabled = args.enabled && row.origins.includes("默认自动");
        return null;
      }
      case "source_auto_set":
        return args?.enabled ?? true;
      case "sync_pricing_openrouter": {
        state.syncRuns += 1;
        if (cfg.sync === "fail") return reject("OpenRouter: 同步失败（合成）");
        if (cfg.sync === "partial-then-ok") {
          if (state.syncRuns === 1)
            return reject(
              "补充源 OpenRouter 同步失败：网络不可达（合成）；主源 models.dev 已写入 42 条",
            );
          return [{ source: "models.dev", count: 42 }];
        }
        return [];
      }
      // U03：统计时区保存（settings.toml 单一来源）——返回归一化后的落盘值。
      case "settings_set_timezone":
        return typeof args?.timezone === "string" ? args.timezone : null;
      // H05/U05：CCS 导入面板进入「用量数据」分区后才解析默认路径（只读路径
      // 解析，不打开来源库）。本契约矩阵不驱动导入流程，因此预览/提交显式
      // 拒绝——一旦误触发立刻可见，而不是静默返回空数据。
      case "ccs_import_defaults":
        return {
          path: "C:/Users/dev/AppData/Roaming/cc-switch/cc-switch.db",
          exists: true,
          timezone: "Asia/Shanghai",
        };
      case "ccs_import_preview":
        return reject("CCS 预览未在本契约矩阵中启用（合成）");
      case "ccs_import_commit":
        return reject("CCS 提交未在本契约矩阵中启用（合成）");
      case "ccs_import_discard":
        return false;
      case "open_settings_file":
        return "C:/Users/dev/AppData/Roaming/tokenscope/settings.toml";
      case "open_pricing_file":
        return "C:/Users/dev/AppData/Roaming/tokenscope/pricing.toml";
      default:
        return undefined;
    }
  }

  function ipc(cmd, args) {
    // P06：未同意基线——业务命令一律返回 privacy_consent_required（与真实
    // 后端同形）：前端若在同意前发业务命令，契约会直接失败而不是静默通过。
    if (cfg.privacy === "pending" && PRIVACY_PROTECTED_COMMANDS.includes(cmd)) {
      return reject(`privacy_consent_required：尚未同意隐私政策（${cmd}）`);
    }
    if (cmd === "query_begin") return table.begin(args);
    if (cmd === "query_summary") return table.summary(args?.queryId);
    if (cmd === "query_events") return table.events(args?.queryId, args);
    const res = common(cmd, args);
    if (isDeferred(res)) {
      // 注册挂起响应；测试通过 settleDeferred/failDeferred 决定结束时刻。
      const key = res[DEFER];
      return new Promise((resolve, rejectFn) => {
        pending.set(key, { resolve, reject: rejectFn });
      });
    }
    return res;
  }

  return {
    name,
    meta: { theme: null, viewport: null, kind: cfg.kind, scenario: cfg },
    ipc,
    table,
    settleDeferred,
    failDeferred,
    deferredState: () => [...pending.keys()],
    /** 释放"第二次设置读取"用的旧载荷（写后回退竞态用）。 */
    staleSettings: () => staleSettingsPayload,
    /** BS04：挂起检查被迟到释放时的 needs_consent 快照（代次保护必须丢弃它）。 */
    staleBootstrap: () => privacySnapshot("needs_consent"),
    state,
  };
}

/** 场景配置表：每个 fixture 明确它的失败/挂起/过期形态。 */
const SCENARIOS = {
  normal: { kind: "normal" },
  "large-pricing": { kind: "normal", largePricing: true },
  empty: { kind: "empty" },
  "unknown-price": { kind: "unknown" },
  "partial-price": { kind: "partial" },
  // v0.9.1 缺陷 B + C：费用列布局与费用状态（rollup_only/0/mixed/缺价）。
  "source-cost": { kind: "source-cost" },
  // v0.9.4：跨渠道别名合并 + CCS 日汇总下钻（混合分页 pageSize=2）。
  "rollup-drill": { kind: "rollup-drill", pageSize: 2 },
  "hy3-stats": { kind: "hy3-stats", pageSize: 2 },
  "legacy-model-drill": {
    kind: "legacy-model-drill",
    legacyModelTargets: { "opencodego/spacebunny": "spacebunny" },
  },
  "legacy-model-ambiguous": {
    kind: "legacy-model-ambiguous",
    legacyModelTargets: { "opencodego/spacebunny": null },
  },
  // AC08 归因补修：长路径换行断言需要长路径行在列表里——PR3 起默认行
  // 是短路径（SOURCE_ROWS_DEFAULT），必须声明 merged 才含 LONG_SOURCE_DIR
  // 行；此前全矩阵未在本地跑过，该缺口未被察觉。
  "long-text": { kind: "long", sourceRows: "merged" },
  "multi-category": { kind: "multi", pageSize: 4 },
  "model-rows-5": { kind: "normal", modelCount: 5 },
  "model-rows-20": { kind: "normal", modelCount: 20 },
  "model-rows-40": { kind: "normal", modelCount: 40 },
  "model-rows-mixed-40": { kind: "normal", mixedRowCount: 40 },
  "model-rows-mixed-41": { kind: "normal", mixedRowCount: 41 },
  "model-rows-mixed-43": { kind: "normal", mixedRowCount: 43 },
  // RC09：设置首载失败 → 重试恢复全部依赖控件
  "settings-read-failure": { kind: "normal", settings: "fail-then-ok" },
  // RC09：真实浏览器重演"读取挂起 → 编辑 → 保存成功 → 释放旧读取"
  "settings-deferred-race": { kind: "normal", settings: "defer-second-read" },
  // RC09：补充源同步失败但主源已可用 → 错误条必须有可点击的重试
  "sync-partial-failure": { kind: "normal", sync: "partial-then-ok" },
  // RC09：分页在途/翻页后会话过期 → 错误可见且重试只建一个新批次
  "query-expired-on-page2": { kind: "normal", pageSize: 2, expireAfterPages: 1 },
  // RC09：状态读取失败（不谎称部分成功）+ 价格列表读取失败
  "status-read-failure": { kind: "normal", statusFails: true },
  // AP04：来源保存被后端拒绝（目录冲突）→ 错误只归属该行、输入保留、重试成功
  "source-save-rejected": { kind: "normal", sourceWrite: "fail-then-ok" },
  // 旧配置重置及关联故障诊断。默认界面使用 normal 夹具另做对照。
  "source-paths-management": { kind: "normal", sourceRows: "merged", sourceConfig: "legacy-reset" },
  // AP04：关闭动作写入被拒绝 → 界面回退到已确认值（quit），错误可见可重试
  "close-action-write-failure": {
    kind: "normal",
    settings: "close-quit",
    closeWrite: "fail-then-ok",
  },
  // AP04：挂起的 settings_get 以 reject 结束 → 不得把已保存值降级成"未知"
  "settings-late-failure-after-save": { kind: "normal", settings: "defer-second-read" },
  // AP06：来源检测首次拒绝 → 错误条重试成功后来源状态就绪，汇总不受影响
  "source-status-failure-then-ready": { kind: "normal", sourceStatus: "fail-then-ready" },
  // AP06：目录从 missing 变 ready → 手动刷新重查来源状态，旧通知消失
  "source-status-missing-then-ready": { kind: "normal", sourceStatus: "missing-then-ready" },
  // AP05：needsSync=true 但**有**可用价格（只有外置价格表 / 只有 OpenRouter）
  "pricing-needs-sync-external-only": { kind: "normal", pricing: "needs-sync-external-only" },
  "pricing-needs-sync-openrouter-only": { kind: "normal", pricing: "needs-sync-openrouter-only" },
  // AP05：主源缺失且完全无价 → 这才是"当前费用仅能显示为未知"
  "pricing-none-available": { kind: "normal", pricing: "none-available" },
  // P06：未同意隐私政策——只有引导命令可用，业务命令统一被拒绝，业务界面不挂载
  "privacy-consent-pending": { kind: "normal", privacy: "pending" },
  // BS04：第 1 次 privacy_bootstrap 挂起（检查耗时长的现场），之后的调用返回 ready
  "privacy-bootstrap-deferred": { kind: "normal", privacy: "defer-first" },
  // 关于：首次版本读取失败、重试成功（错误原因可见 + 重试恢复）。
  "about-version-failure": { kind: "normal", aboutVersion: "fail-then-ok" },
};

export const FIXTURE_NAMES = Object.keys(SCENARIOS);
