/// 与 Rust 侧 SummaryReport / Group / CollectStats 逐字段对应的类型。
/// 注意：Codex 专属计数器为 0 时 Rust 端会省略字段，读取用 `?? 0`。

/**
 * 单个 token 桶的 IPC 值：
 * - `<= 2^53 - 1` 时为精确 JSON number；
 * - 聚合累计超出 JS `Number.MAX_SAFE_INTEGER` 后由后端序列化为十进制字符串，
 *   避免 `JSON.parse()` 丢尾数，前端统一经 `toTokenBigInt` 以原生 `BigInt` 运算。
 */
export type TokenCountValue = number | string;

/** IPC 十进制精确金额。number 仅兼容旧夹具；不能用于金额运算。 */
export type MoneyValue = string | number;

export interface TokenCounts {
  input: TokenCountValue;
  output: TokenCountValue;
  cache_write: TokenCountValue;
  cache_read: TokenCountValue;
}

export interface BigTokenCounts {
  input: bigint;
  output: bigint;
  cache_write: bigint;
  cache_read: bigint;
}

export interface Group {
  key: string;
  /** C2：展示名（项目维度 = 路径末段）；缺省展示 key */
  label?: string | null;
  requests: number;
  tokens: TokenCounts;
  cost_usd: MoneyValue;
  unknown_pricing: boolean;
  /** N18：含「事件缺写入分档、按合并价估算」的请求（独立于 unknown_pricing） */
  cache_write_split_estimated?: boolean;
  /** T3：含「线上来源缺缓存价、按 0 估算」的请求（已计入金额但不是完整官方价） */
  cache_price_zero_estimated?: boolean;
  unknown_tokens: TokenCounts;
  /** H06：未知费用的原因（`rollup_only` = 该组含只有日粒度的历史）。 */
  unknown_reason?: "rollup_only" | null;
  /**
   * T2：本组含被统计采用的日汇总时，这些汇总携带的 CCS「来源记录费用」之和
   * （来源工具记录值，非 TokenScope 请求级估算；null/缺省 = 未提供费用）。
   */
  source_cost_usd?: MoneyValue | null;
  /**
   * v0.9.1 缺陷 C：本组费用的构成——`"rollup_only"` = 全部用量来自最终采用
   * 的日汇总（有来源费用时前端以来源值作为费用读数）；`"mixed"` = 请求明细
   * 与日汇总并存（两部分分别标明）；缺省 = 纯明细组（展示与既有语义一致）。
   */
  cost_detail?: "rollup_only" | "mixed" | null;
  /**
   * 8.2（2026-11-14 第二轮复核）：来源费用覆盖完整性——`"full"` = 组内全部
   * 采用的汇总都提供费用（含全部显式 0）；`"partial"` = 部分提供、部分缺失
   * （已知金额照常累计，展示层必须披露覆盖不完整）；`"absent"` = 全部缺失
   * （显示「来源未提供费用」）；缺省 = 无采用的日汇总（纯明细组）。
   */
  source_cost_state?: "full" | "partial" | "absent" | null;
  /**
   * v0.9.2（2026-11-15）：费用列**单一显示金额**——互不重叠贡献的合计
   * （请求估算 + 可估算日汇总 + 采用汇总来源费用），未舍入相加；构成进
   * 悬浮详情，不再常驻展示。`null` = 完全没有费用依据（显示未知）。
   */
  total_cost_usd?: MoneyValue | null;
  /**
   * v0.9.2（第四轮复核）：本组有**实际使用中的 token 获得估算覆盖**（零元
   * 费率覆盖也算 true；找到候选但全部实际用量缺价为 false）。悬浮详情用它
   * 判断是否展示估算构成，不复用「金额非零」猜测。
   */
  has_estimated_cost?: boolean;
  /** v0.9.2：主金额之外仍有真实费用缺失（未知 token > 0）；v0.9.3 起展示为金额警告色，无脚注符号。 */
  cost_partially_unknown?: boolean;
  agents?: string[];
}

export interface SourceStat {
  /** 采集报告序列化 Claude 为 claude-code，不使用筛选 ID claude。 */
  agent: Exclude<SourceAgentId, "claude"> | "claude-code";
  stats: Record<string, number>;
}

/** H06：日汇总桶覆盖诊断（明细覆盖 / 汇总口径 / 未解决覆盖 / 时区提示）。 */
export interface RollupCoverage {
  detail_buckets: number;
  rollup_buckets: number;
  /**
   * 2026-11-05：汇总吸收了快照范围内明细、已用日汇总作为该范围总量的桶数
   * （明细仍可查看，不重复计入）。
   */
  covered_buckets?: number;
  /** 上述被汇总替代的**快照范围内**明细 token（不重复计入总量，仅作解释）。 */
  covered_detail_tokens?: TokenCounts;
  /**
   * C 类：请求数与四桶方向交叉、汇总与明细都不是对方超集的桶数。
   * 这些桶按请求明细统计、汇总不叠加，诊断独立显示（不计入采集警告数）。
   */
  unresolved_buckets: number;
  /** 上述交叉冲突桶中汇总侧四桶合计，仅作对账规模，不代表"丢失了这么多 token"。 */
  unresolved_covered_tokens: TokenCounts;
  /**
   * A 类：快照内明细逐项覆盖汇总（含完全相等），按请求明细统计、汇总不叠加
   * 的桶数。正常来源选择，不是告警；依据放在可展开的统计说明里。
   */
  detail_selected_buckets?: number;
  /**
   * C 类交叉冲突的明确类型（稳定键，供界面独立显示）：
   * `crossed_token_buckets` = 四桶方向交叉；
   * `opposed_requests_tokens` = 请求数与用量方向相反。
   */
  conflict_kinds?: string[];
  timezone_mismatch?: string | null;
  /** U01：时刻范围（24h/自定义到分钟）不取日汇总——所涉自然日确有日汇总时为 true。 */
  rollups_excluded_for_instant_range?: boolean;
  /**
   * 2026-11-05：同桶汇总来自不同时刻导入的批次时的披露（覆盖边界取最早快照
   * 时刻；落在批次之间的明细已按明细计入，可能与较晚批次重复）。
   */
  multi_batch_boundary?: string | null;
  /**
   * 2026-11-05：日汇总**没有可核对的来源快照时刻**时的披露——旧版导入
   * （批次时间是读取结束后生成的）或该行没有导入批次关联；边界不可确认，
   * 按整桶信任统计，快照之后的请求可能被少算。内容未变的重导不会消除它。
   */
  legacy_boundary?: string | null;
}

/**
 * U01：后端在查询入口冻结的时间范围（与 Rust 侧逐字段一致）。
 * `granularity: "day"` = 自然日模式；`"instant"` = 时刻模式（含 24h 与自定义
 * 到分钟的区间，`end` 为用户选中的最后一分钟，含）；全部时间为 `null`。
 */
export type RangeView =
  | { granularity: "day"; from: string | null; to: string | null }
  | {
      granularity: "instant";
      /** 统计时区本地时刻 "YYYY-MM-DDTHH:MM" */
      start_local: string;
      end_local: string;
      /** RFC3339 UTC（诊断用） */
      start: string;
      end: string;
    };

export interface SummaryReport {
  /** SF04：所属查询会话 ID（同批次的明细分页必须携带同一 query_id）。 */
  query_id: string;
  /** SF04：冻结的价格修订号。 */
  pricing_revision: string;
  timezone: string;
  generated_at: string;
  sources: SourceStat[];
  by: string;
  groups: Group[];
  totals: Group;
  warnings: string[];
  /** H06：日汇总桶覆盖诊断（缺省 = 本次查询没有日粒度历史）。 */
  rollup_coverage?: RollupCoverage;
  /** U01：本次查询冻结的时间范围（全部时间为 null/缺省）。 */
  range?: RangeView | null;
}

/** H05：CCS 导入的来源库默认路径与存在性（只读路径解析，不打开库）。 */
export interface CcsImportDefaults {
  path: string;
  exists: boolean;
  /** 日汇总的来源统计时区假设（CCS 用本机日生成日键）。 */
  timezone: string;
}

/** H05：导入预览（不写入任何用量）。 */
export interface CcsImportPreview {
  plan_id: string;
  logical_source: string;
  source_path: string;
  source_schema: string;
  source_day_timezone: string;
  history_generation: number;
  generated_at: string;
  /** 来源快照建立时刻的下界：提交时写入导入批次，供日汇总覆盖判定使用。 */
  snapshot_started_utc: string;
  expires_in_seconds: number;
  requests_total: number;
  requests_importable: number;
  requests_skipped_other_app: number;
  requests_skipped_duplicate_of_proxy: number;
  requests_rejected: number;
  rejected_reasons: string[];
  would_insert: number;
  would_update: number;
  would_unchanged: number;
  would_conflict: number;
  would_stale: number;
  /** H05：身份不足但库内有"同时间同用量"候选的记录数（只作核对线索）。 */
  would_overlap: number;
  /** H05：存在未解决的重叠候选——提交需要用户显式确认，否则后端拒绝。 */
  overlap_unresolved: boolean;
  /** 重叠候选样例（最多 5 条）。 */
  overlap_examples: string[];
  net_new_tokens: TokenCounts;
  rollups_total: number;
  rollups_new: number;
  rollups_unchanged: number;
  rollups_conflicting: number;
  /** 不支持的应用与字段非法的日汇总行数（total 可大于其余三分量之和）。 */
  rollups_rejected: number;
  unsupported_apps: [string, number][];
  records_without_project: number;
}

/** H05：导入提交结果（可核查）。 */
export interface CcsImportReport {
  run_id: number;
  logical_source: string;
  requests_inserted: number;
  requests_updated: number;
  requests_unchanged: number;
  requests_conflicted: number;
  requests_stale: number;
  /** 本批按"新增"导入但存在重叠候选的记录数（审计用）。 */
  requests_overlap: number;
  rollups_snapshotted: number;
  rollups_conflicted: number;
  net_new_tokens: TokenCounts;
  generation_after: number;
}

export interface SourceStatus {
  agent: string;
  dir: string;
  enabled: boolean;
  exists: boolean;
  files: number;
  /** conflict 表示该来源目录因跨应用冲突未纳入本轮采集。 */
  state: "disabled" | "not_installed" | "missing" | "inaccessible" | "empty" | "ready" | "conflict";
  /** 后端汇总的应用级故障；有可读文件时仍可能包含独立路径故障。 */
  diagnostics?: SourceFault[];
}

export type SourceFault =
  | { kind: "missing" | "unreadable" | "not_directory" | "file_conflict"; path: string }
  | { kind: "root_conflict"; path: string; peer: string };

/** Task 2：定价可用性状态（结构化 DTO，横幅据 needs_sync 渲染） */
export interface PricingStatus {
  /** SF10：available = 存在可解析费率路径的有效候选（明确 0 也算有价） */
  modelsdevAvailable: boolean;
  /** 原始条目数（技术诊断，与有效候选数区分"已读取"与"有效可用"） */
  modelsdevCount: number;
  /** SF10：主源有效候选数 */
  modelsdevValidCount?: number;
  modelsdevSyncedAt?: string | null;
  openrouterAvailable: boolean;
  /** SF10：补充源有效候选数 */
  openrouterValidCount?: number;
  externalCount: number;
  /** SF10：外置源有效候选数 */
  externalValidCount?: number;
  hasAnyPricing: boolean;
  needsSync: boolean;
  warnings: string[];
}

/** C1：单一来源配置（enabled + 显式目录覆盖） */
export interface SourceConfig {
  enabled: boolean;
  dir?: string | null;
}

export interface CacheInfo {
  path: string;
  files: number;
  events: number;
}

/** SF07：三态单价线格式（与后端 RateSpec serde 对齐）——数字 = USD/百万
 * token；"same_as_input" = 沿用输入价（随分段/时间规则解析）；null = 未知。 */
export type RateSpecView = MoneyValue | "same_as_input" | null;

export interface OpenRouterPrice {
  input: RateSpecView;
  output: RateSpecView;
  cache_write: RateSpecView;
  cache_read: RateSpecView;
  name?: string | null;
}

/** Task 8：价格计划视图（与后端 PricePlan 对齐）。 */
export interface PriceRatesView {
  input?: RateSpecView;
  output?: RateSpecView;
  cache_write?: RateSpecView;
  cache_read?: RateSpecView;
}

export interface PriceSegmentView {
  label?: string | null;
  min_tokens: number;
  /** null = 无上限 */
  max_tokens?: number | null;
  prices: PriceRatesView;
}

export interface SchedulePeriodView {
  start_time: string;
  end_time: string;
  /** 规范化三字母（mon/tue/...）；null = 每天 */
  weekdays?: string[] | null;
  prices: PriceRatesView;
}

export interface PriceScheduleView {
  label?: string | null;
  /** IANA 时区；null = UTC */
  timezone?: string | null;
  periods: SchedulePeriodView[];
  /** 规则级价格（无 period 命中时的基线覆盖） */
  prices?: PriceRatesView;
}

export interface PricingEntry {
  prefix: string;
  name?: string | null;
  /** 渠道（原始键第一个 / 之前）；null = 无 vendor 前缀 */
  channel?: string | null;
  /** SF07：四类基础单价三态（null = 未知、0 = 免费、"same_as_input" = 同输入价） */
  input: RateSpecView;
  output: RateSpecView;
  cache_write: RateSpecView;
  cache_read: RateSpecView;
  source: string;
  /** SF07（原 incomplete）：基础费率可解析性缺失——任一分项未知，或
   * SameAsInput 的输入价未知（依赖未定）。不等同"任意请求都会完整"。 */
  base_incomplete?: boolean;
  /** 计价依据（"prompt_tokens" 等）；null = 未声明 */
  basis?: string | null;
  segments?: PriceSegmentView[];
  schedules?: PriceScheduleView[];
  /** 有分段或峰谷规则（设置页据此渲染档位展开） */
  has_tiered_pricing?: boolean;
  /** 同前缀 OpenRouter 条目价格；null = OpenRouter 无对应模型 */
  openrouter?: OpenRouterPrice | null;
}

export interface PricingView {
  path: string;
  modelsdev_path: string;
  modelsdev_synced_at?: string | null;
  modelsdev_count: number;
  openrouter_path: string;
  openrouter_synced_at?: string | null;
  openrouter_count: number;
  external_count: number;
  entries: PricingEntry[];
  warnings: string[];
}

/** Task 5/6：请求级费用明细 DTO（与后端 EventCostBreakdown 对齐）。 */
export type CostLineKind =
  | "input"
  | "output"
  | "cache_write"
  | "cache_read"
  /** N18：可信分档事件把写入拆成两行（5m/1h），不再输出合并 cache_write 行 */
  | "cache_write_5m"
  | "cache_write_1h";

/** 单价来源（缓存读取定价解析计划 Task 5）：fixed / same_as_input / unknown。 */
export type RateKind = "fixed" | "same_as_input" | "assumed_zero" | "unknown";

export interface CostLine {
  kind: CostLineKind;
  tokens: TokenCountValue;
  /** USD / 百万 token；null = 该分项缺价（未计价，≠ 0） */
  unit_price: MoneyValue | null;
  subtotal: MoneyValue;
  priced: boolean;
  /** 单价来源；same_as_input 时 unit_price 已是解析后的实际数值 */
  rate_kind?: RateKind;
  /** F04：单价合法但 token × 单价超出十进制金额上限——分项不计金额，
   *  token 计入未计价；展示为"金额超出可表示范围"，不得显示为免费 */
  overflow?: boolean;
}

export type MatchMode = "full" | "full_variant_fallback" | "prefix" | "prefix_variant_fallback";

export interface MatchedCandidate {
  /** 原始完整模型键（来源侧写法） */
  raw_key: string;
  channel: string | null;
  /** external / models.dev / openrouter */
  source: string;
  matched_key: string;
  match_mode: MatchMode;
  candidate_count: number;
  /** 候选中最高费用（保守估算）：highest_complete_cost / highest_partial_cost */
  reason: string;
  schedule_label: string | null;
  schedule_timezone: string | null;
  /** 历史事件时间（RFC3339） */
  request_at: string | null;
  /** 完整候选数（两阶段选择诊断） */
  complete_candidate_count?: number;
  /** 不完整候选数 */
  incomplete_candidate_count?: number;
  /** 被排除未参与主估算的不完整候选数 */
  incomplete_candidates_excluded?: number;
}

export interface EventCostBreakdown {
  matched: MatchedCandidate;
  /** "prompt_tokens" 等 */
  basis: string | null;
  basis_value: TokenCountValue;
  /** 命中分段标签；null = 基础价档 */
  segment_label: string | null;
  lines: CostLine[];
  cost_usd: MoneyValue;
  unknown: TokenCounts;
  complete: boolean;
  /** 有不完整候选被排除时的提示（非本公式 unknown） */
  excluded_candidate_warning?: string | null;
  /** N18：事件分项未知而候选声明了分档价 → 写费按总量单价估算（≠ 完整精确费用） */
  cache_write_split_estimated?: boolean;
  /** T3：线上来源缺缓存价按 0 估算 → 费用明细展示估算依据 */
  cache_price_zero_estimated?: boolean;
}

export interface EventRow {
  ts: string;
  /** D1 游标第二分量（Claude = message.id；Codex 为空） */
  record_id: string;
  /** Task 2：会话内不透明分页游标（绑定 query_id），仅用于翻页原样回传 */
  cursor: string;
  /**
   * 跨查询刷新稳定的行身份标识（原生请求 = `event:<id>`，CCS 日汇总 =
   * `rollup:[day,model_key,source_tz,app]`），与会话分页游标解耦，供滚动锚点与浮层状态复用。
   */
  row_id?: string;
  agent: string;
  model: string;
  session_id: string;
  project: string;
  /** B02：会话初始工作目录（项目根归并口径的一部分）；null/缺省 = 无可信 cwd */
  session_initial_cwd?: string | null;
  /** B02：该请求作用域内最近观察到的结构化工作目录（保留子目录细节） */
  event_cwd?: string | null;
  input: TokenCountValue;
  output: TokenCountValue;
  cache_write: TokenCountValue;
  cache_read: TokenCountValue;
  /** N18：5m/1h 缓存写分项（分项未知时缺省/null，不得当 0） */
  cache_write_5m?: TokenCountValue | null;
  cache_write_1h?: TokenCountValue | null;
  cost_usd?: MoneyValue | null;
  /** Task 6：请求级费用计算明细；null/缺省 = 未收录模型或旧后端 */
  cost_breakdown?: EventCostBreakdown | null;
  /** v0.9.4：存在 = 本行是 CCS 日汇总行（日粒度，非逐请求事件） */
  rollup?: RollupRowMeta | null;
  /** v0.9.4：存在 = 该请求用量已计入当日汇总（聚合不重复计入，明细仍可查看） */
  covered_by_rollup?: string | null;
}

/**
 * v0.9.4：下钻日汇总行元数据（与后端 RollupRowMeta 对齐）——与聚合分组
 * 同一冻结快照、同一费用函数产出；展示停留在日粒度，不补造时分秒/请求 ID/
 * 项目归属。费用构成字段与 Group 同义，可构造伪 Group 复用分组费用浮层。
 */
export interface RollupRowMeta {
  /** CCS 统计日（来源时区自然日，"YYYY-MM-DD"） */
  day: string;
  source_tz: string;
  /** 逻辑来源标识（如 "ccs"）——应用列展示为来源名 */
  source: string;
  requests: number;
  /** 可信模型展示名（与聚合行同一规则） */
  label: string;
  /** 合并的原始渠道模型 ID（去重排序） */
  models: string[];
  cost_usd: MoneyValue;
  total_cost_usd?: MoneyValue | null;
  source_cost_usd?: MoneyValue | null;
  source_cost_state?: "full" | "partial" | "absent" | null;
  cost_detail: "rollup_only";
  unknown_pricing: boolean;
  unknown_reason?: "rollup_only" | null;
  unknown_tokens: TokenCounts;
  cost_partially_unknown: boolean;
  has_estimated_cost: boolean;
  cache_write_split_estimated: boolean;
  cache_price_zero_estimated: boolean;
}

export interface EventList {
  /** SF04：所属查询会话 ID（分页/追加必须同一会话）。 */
  query_id: string;
  /** SF04：冻结的价格修订号。 */
  pricing_revision: string;
  rows: EventRow[];
  total: number;
  warnings: string[];
  /** 仅旧偏好的显式迁移首页返回；null 目标表示清除该条模型下钻。 */
  model_filter_migration?: { from: string; to: string | null };
}

export interface EventDrill {
  type: "day" | "model" | "project";
  /** 后端筛选键（模型维度 = 等价身份键，如 `claudeopus55`）。 */
  key: string;
  /** MP04：展示名（模型维度 = 友好名，项目维度 = 路径末段）；仅用于文案。 */
  label?: string;
}

export type Dim = "day" | "model" | "project" | "agent";
export const SOURCE_AGENT_IDS = [
  "claude",
  "codex",
  "workbuddy",
  "workbuddy-ai",
  "antigravity-cli",
] as const;
export type SourceAgentId = (typeof SOURCE_AGENT_IDS)[number];
export type AgentFilter = "all" | SourceAgentId;

/// 关闭窗口默认动作（settings.toml close_action；缺省 null = 每次询问）。
export type CloseAction = "minimize" | "quit";

/**
 * 来源 ID 归一化（Task 8 修复）：source_status 序列化的 agent 值
 * （"claude-code"）→ 来源 ID（"claude"，与 settings_get /
 * source_config_set 的后端契约一致）。不归一化则 Claude 行草稿键错配。
 */
export function sourceIdOf(agent: string): string {
  return agent === "claude-code" ? "claude" : agent;
}

/** PR3 §5：来源目录管理行（source_paths_list；id = 规范化身份键）。
 *  后端已解析路径身份/重叠/标签——前端只展示，不重算。 */
export interface SourcePathRow {
  id: string;
  agent: SourceAgentId;
  path: string;
  canonical_identity: string;
  identity_confirmed: boolean;
  origins: string[];
  mapping_path: string | null;
  row_enabled: boolean;
  enabled: boolean;
  state: "ready" | "missing" | "no_permission" | "not_directory" | "conflicted";
  diagnostics: string[];
}

export const AGENT_LABEL: Record<string, string> = {
  "claude-code": "Claude Code",
  codex: "Codex",
  workbuddy: "WorkBuddy",
  "workbuddy-ai": "WorkBuddy AI",
  "antigravity-cli": "Antigravity CLI",
  claude: "Claude Code",
  all: "全部",
};

export const STAT_KEYS: { key: string; label: string }[] = [
  { key: "files_scanned", label: "文件" },
  { key: "lines_seen", label: "行" },
  { key: "events", label: "事件" },
  { key: "duplicates_dropped", label: "去重丢弃" },
  { key: "bad_lines", label: "坏行" },
  { key: "skipped_sidechain", label: "跳过 sidechain" },
  { key: "skipped_synthetic", label: "跳过 synthetic" },
  { key: "skipped_zero_usage", label: "跳过零分量" },
  { key: "skipped_no_model", label: "跳过无模型" },
  { key: "ignored_token_usage_record", label: "忽略 usage_record" },
  { key: "io_errors", label: "读取失败" },
];

export function fmtNum(n: number | bigint | string): string {
  if (typeof n === "bigint") {
    const sign = n < 0n ? "-" : "";
    const digits = (n < 0n ? -n : n).toString();
    return sign + digits.replace(/\B(?=(\d{3})+(?!\d))/g, ",");
  }
  if (typeof n === "string") {
    const trimmed = n.trim();
    if (/^-?\d+$/.test(trimmed)) {
      const sign = trimmed.startsWith("-") ? "-" : "";
      const digits = sign ? trimmed.slice(1) : trimmed;
      return sign + digits.replace(/\B(?=(\d{3})+(?!\d))/g, ",");
    }
    const parsed = Number(trimmed);
    return Number.isFinite(parsed) ? parsed.toLocaleString("en-US") : trimmed;
  }
  return n.toLocaleString("en-US");
}

/// C2：明细/表格的项目展示名 = 路径末段（完整身份见原值）。
/// 正反斜杠都容忍；无分隔符（slug、"(根目录)"）原样返回。
export function projectLabel(path: string): string {
  const segs = path.split(/[\\/]/).filter((s) => s.length > 0);
  return segs.length > 0 ? segs[segs.length - 1] : path;
}
