import { isPositiveMoney } from "./native-decimal.mjs";

const C = "C:/acceptance/workspace/tokenscope";
const D = "D:/acceptance/workspace/tokenscope";
const B = "C:/acceptance/workspace/bee";
const AGY = "antigravity-cli";
const UNKNOWN_PROJECT = "(未知)";
export const NATIVE_IDENTITY_REQUESTS = 21;
const AGY_SHARED_REQUESTS = 14;
const AGY_REQUESTS = 5;
const AGY_TOKENS = { input: 110, output: 38, cache_write: 5, cache_read: 26 };
const AGY_EXPECTED = [
  ["agy-fixture-main", "1", "synthetic-agy-model-high", C, [40, 20, 0, 10]],
  ["agy-fixture-main", "3", "synthetic-agy-model-high", C, [9, 2, 0, 3]],
  ["agy-fixture-main", "4", "agy-fixture-explicit", C, [31, 5, 0, 2]],
  ["agy-fixture-child", "0", "unknown", C, [13, 7, 0, 11]],
  ["agy-fixture-unmapped", "0", "agy-fixture-explicit", UNKNOWN_PROJECT, [17, 4, 5, 0]],
];
const buckets = ["input", "output", "cache_write", "cache_read"];
const rows = (snapshot) => snapshot?.events?.rows ?? [];
const groups = (snapshot) =>
  (snapshot?.summary?.groups ?? []).filter((group) => group.key !== "合计");
const same = (snapshot) =>
  Boolean(
    snapshot?.sameQuery &&
    snapshot.domMatches === true &&
    snapshot.summaryQuery &&
    snapshot.summaryQuery === snapshot.eventsQuery &&
    snapshot.summary?.query_id === snapshot.summaryQuery &&
    snapshot.events?.query_id === snapshot.eventsQuery,
  );
const totalsEqual = (a, b) =>
  Boolean(
    a &&
    b &&
    Number.isFinite(a.requests) &&
    a.requests === b.requests &&
    buckets.every(
      (bucket) => Number.isFinite(a.tokens?.[bucket]) && a.tokens[bucket] === b.tokens?.[bucket],
    ),
  );
const preserved = (before, after) =>
  same(before) &&
  same(after) &&
  before.events.total === after.events.total &&
  totalsEqual(before.summary.totals, after.summary.totals);
const raw = (snapshot, id) => rows(snapshot).find((row) => row.record_id === id);
const structuralKey = (value) =>
  String(value)
    .toLowerCase()
    .replace(/[^a-z0-9/:]/g, "");
// 本夹具未提供目录关系；末段唯一也不能据此认定跨渠道别名。
function dayOf(row, timezone) {
  const date = new Date(row.ts);
  if (!Number.isFinite(date.valueOf())) return null;
  const parts = new Intl.DateTimeFormat("en-CA", {
    timeZone: timezone ?? "UTC",
    year: "numeric",
    month: "2-digit",
    day: "2-digit",
  }).formatToParts(date);
  const part = (type) => parts.find((p) => p.type === type)?.value;
  return `${part("year")}-${part("month")}-${part("day")}`;
}

// 这些纯判定直接供原生场景使用；缺响应、缺回调或身份不一致一律失败。
export function judgeIdentity(name, evidence = {}) {
  let ok = false;
  const e = evidence;
  switch (name) {
    case "project_same_path_merges_across_agents": {
      const matches = groups(e.project).filter((group) => group.key === C);
      // AG06：共享项目覆盖五应用，新增三条 Antigravity CLI 主请求和一条子代理请求。
      ok =
        same(e.project) &&
        same(e.detail) &&
        matches.length === 1 &&
        matches[0].requests === AGY_SHARED_REQUESTS &&
        e.detail.events.total === AGY_SHARED_REQUESTS &&
        ["claude-code", "codex", "workbuddy", "workbuddy-ai", AGY].every(
          (agent) =>
            matches[0].agents?.includes(agent) && rows(e.detail).some((row) => row.agent === agent),
        ) &&
        ["Claude Code", "Codex", "WorkBuddy", "WorkBuddy AI", "Antigravity CLI"].every((label) =>
          e.detailText?.includes(label),
        );
      break;
    }
    case "project_subdir_stays_in_root": {
      const first = raw(e.all, "msg-acceptance-1");
      const row = raw(e.all, "msg-acceptance-2");
      ok =
        same(e.all) &&
        first?.project === C &&
        first.event_cwd?.replaceAll("\\", "/") === C &&
        row?.project === C &&
        row.event_cwd?.replaceAll("\\", "/") === C + "/src";
      break;
    }
    case "project_out_of_root_switches": {
      const first = raw(e.all, "msg-acceptance-3");
      const child = raw(e.all, "msg-acceptance-4");
      ok =
        same(e.all) &&
        first?.project === B &&
        child?.project === B &&
        first.event_cwd?.replaceAll("\\", "/") === B &&
        child.event_cwd?.replaceAll("\\", "/") === B + "/123";
      break;
    }
    case "project_label_is_last_segment": {
      const list = groups(e.project);
      ok =
        same(e.project) &&
        [C, D].every((key) => list.filter((group) => group.key === key).length === 1) &&
        list.length > 1 &&
        list.every((group) => (group.label ?? group.key) === group.key.split("/").at(-1)) &&
        list.every((group) => e.visibleLabels?.includes(group.label ?? group.key)) &&
        e.visibleLabels?.filter((label) => label === "tokenscope").length === 2;
      break;
    }
    case "model_variants_merge_with_friendly_name": {
      const matches = groups(e.model).filter((group) => group.key === "claudeopus55");
      // v0.9.9：真实 ID 由随包公开规范目录给出**发布方**名称；夹具 pricing 快照里
      // 的渠道名 "Synthetic Opus 5.5" 属于同末段的近似名，不得覆盖它。这里同时
      // 断言正向名称可见、渠道名不可见，比"有名字即可"更严格。
      ok =
        same(e.model) &&
        matches.length === 1 &&
        matches[0].requests === 6 &&
        matches[0].label === "Claude Opus 5.5" &&
        e.visibleLabels?.includes("Claude Opus 5.5") &&
        !e.visibleLabels?.includes("Synthetic Opus 5.5") &&
        typeof e.usageText === "string" &&
        !e.usageText.includes("claudeopus55");
      break;
    }
    case "model_detail_keeps_raw_names":
      ok =
        same(e.detail) &&
        e.detail.events.total === 6 &&
        ["claude-opus-5-5", "Claude_Opus_5.5"].every(
          (model) =>
            rows(e.detail).some((row) => row.model === model) && e.detailText?.includes(model),
        );
      break;
    case "drill_from_day_model_project_rows":
      ok =
        Array.isArray(e.drills) &&
        e.drills.length === 3 &&
        ["day", "model", "project"].every((type) => {
          const drill = e.drills.find((item) => item.type === type);
          const snapshot = drill?.snapshot;
          return Boolean(
            drill &&
            same(snapshot) &&
            snapshot.eventArgs?.[type] === drill.key &&
            drill.filtered &&
            snapshot.events.total === drill.expectedRequests &&
            rows(snapshot).length > 0 &&
            rows(snapshot).every((row) =>
              type === "day"
                ? dayOf(row, snapshot.summary.timezone) === drill.key
                : type === "model"
                  ? structuralKey(row.model) === drill.key
                  : row.project === drill.key,
            ) &&
            same(drill.cleared) &&
            // AG06：既有 16 请求，加 5 条 Antigravity CLI 合成使用量。
            drill.cleared.summary.totals.requests === NATIVE_IDENTITY_REQUESTS &&
            drill.cleared.events.total === NATIVE_IDENTITY_REQUESTS &&
            drill.clearedFilter,
          );
        });
      break;
    case "source_file_deletion_keeps_history": {
      // 首进程内每个真实领队恰有一次 begin_run + collect_round_start；
      // ordinal 对应 runId，不把旧轮次晚送达的页面时间当作后端起点。
      const starts = (e.backendTrace ?? []).filter((row) => row.event === "collect_round_start");
      const next = starts.find((row) => row.seq > e.traceBoundarySeq);
      const runId = next ? starts.indexOf(next) + 1 : null;
      ok =
        preserved(e.before, e.after) &&
        e.deletedFiles?.length === 1 &&
        e.fileAbsent === true &&
        e.firstProcess === true &&
        e.backendTrace?.filter((row) => row.event === "business_ready").length === 1 &&
        Number.isSafeInteger(e.traceBoundarySeq) &&
        e.traceBoundarySeq >= 0 &&
        Boolean(next) &&
        Number.isFinite(e.deletedAtMs) &&
        e.round?.start?.kind === "status-enter" &&
        e.round.start.phase === "running" &&
        e.round.start.runId === runId &&
        e.round.end?.runId === runId &&
        e.round.end.kind === "status-exit" &&
        e.round.end.phase === "succeeded" &&
        e.round.end.at_ms >= e.round.start.at_ms &&
        e.queriedAtMs >= e.round.end.at_ms &&
        e.afterQueryCall?.command === "query_begin" &&
        e.afterQueryCall.status === "fulfilled" &&
        e.afterQueryCall.args?.collect === true &&
        e.afterQueryCall.value?.queryId === e.after.summaryQuery &&
        Number.isFinite(e.round.end.latestGeneration) &&
        e.afterQueryCall.value.generation >= e.round.end.latestGeneration;
      break;
    }
    case "rescan_and_rebuild_keep_history":
      ok =
        preserved(e.before, e.rescanned) &&
        preserved(e.before, e.rebuilt) &&
        e.rescanCall?.command === "refresh_cache" &&
        e.rescanCall.status === "fulfilled" &&
        e.indexDeleted === true &&
        e.indexRecreated === true &&
        e.cleanExit === true;
      break;
    case "source_disable_keeps_history":
      ok =
        e.disabledSwitch === true &&
        e.disableCall?.command === "source_config_set" &&
        e.disableCall.status === "fulfilled" &&
        e.disableCall.args?.agent === "claude" &&
        e.disableCall.args.enabled === false &&
        e.sourceRows?.some((row) => row.agent === "claude" && row.enabled === false) &&
        same(e.claude) &&
        e.beginArgs?.agent === "claude" &&
        e.claude.summary.totals.requests === 8 &&
        totalsEqual(e.beforeClaude, e.claude.summary.totals) &&
        e.claude.events.total === 8 &&
        rows(e.claude).length > 0 &&
        rows(e.claude).every((row) => row.agent === "claude-code");
      break;
    case "workbuddy_sources_selected_independently": {
      // WB07：四应用都能在来源筛选中独立选中；两个 WorkBuddy 的数值与
      // 合成 fixture 一致（主 2 + 子 agent 1 = 3）。
      const wbOk =
        same(e.wb) &&
        e.wb.summary.totals.requests === 3 &&
        e.wb.events.total === 3 &&
        rows(e.wb).every((row) => row.agent === "workbuddy");
      const wbaiOk =
        same(e.wbai) &&
        e.wbai.summary.totals.requests === 3 &&
        e.wbai.events.total === 3 &&
        rows(e.wbai).every((row) => row.agent === "workbuddy-ai");
      ok =
        wbOk &&
        wbaiOk &&
        same(e.all) &&
        e.all.summary.totals.requests === NATIVE_IDENTITY_REQUESTS &&
        e.all.events.total === NATIVE_IDENTITY_REQUESTS;
      break;
    }
    case "workbuddy_subagent_usage_counted":
      ok =
        same(e.wb) &&
        rows(e.wb).some((row) => row.record_id === "wb-sub-msg-1") &&
        rows(e.wb).some((row) => row.record_id === "wb-msg-1") &&
        rows(e.wb).some((row) => row.record_id === "wb-msg-2");
      break;
    case "workbuddy_failed_call_not_counted":
      // 失败调用行（无 messageId）不产生事件：record_id 集合必须恰为
      // fixture 里三个带 messageId 的行——精确比对，防止"拿不存在的 id
      // 比较恒真"的弱断言。
      ok =
        same(e.wb) &&
        e.wb.events.total === 3 &&
        JSON.stringify(
          rows(e.wb)
            .map((row) => row.record_id)
            .sort(),
        ) === JSON.stringify(["wb-msg-1", "wb-msg-2", "wb-sub-msg-1"]);
      break;
    case "antigravity_step_usage_and_unknown_are_preserved": {
      const model = e.model;
      const unknown = groups(model).find((group) => group.key === "unknown");
      const unknownProject = groups(e.project).find((group) => group.key === UNKNOWN_PROJECT);
      const unmapped = rows(e.detail)[0];
      ok =
        same(model) &&
        model.beginCall?.args?.agent === AGY &&
        model.summary.by === "model" &&
        totalsEqual(model.summary.totals, { requests: AGY_REQUESTS, tokens: AGY_TOKENS }) &&
        model.events.total === AGY_REQUESTS &&
        rows(model).length === AGY_EXPECTED.length &&
        AGY_EXPECTED.every(([sessionId, recordId, rawModel, project, tokens]) => {
          const row = rows(model).find(
            (item) => item.session_id === sessionId && item.record_id === recordId,
          );
          return (
            row?.agent === AGY &&
            row.model === rawModel &&
            row.project === project &&
            buckets.every((bucket, index) => row[bucket] === tokens[index]) &&
            (rawModel !== "unknown" || (row.cost_usd === null && row.cost_breakdown === null)) &&
            (rawModel !== "synthetic-agy-model-high" ||
              (isPositiveMoney(row.cost_usd) && Boolean(row.cost_breakdown)))
          );
        }) &&
        unknown?.requests === 1 &&
        unknown.label === "unknown" &&
        unknown.unknown_pricing === true &&
        unknown.total_cost_usd == null &&
        e.visibleLabels?.includes("unknown") &&
        same(e.project) &&
        same(e.detail) &&
        unknownProject?.requests === 1 &&
        e.detail.eventArgs?.project === UNKNOWN_PROJECT &&
        e.detail.events.total === 1 &&
        rows(e.detail).length === 1 &&
        unmapped?.session_id === "agy-fixture-unmapped" &&
        unmapped.project === UNKNOWN_PROJECT &&
        unmapped.session_initial_cwd === null &&
        unmapped.event_cwd === null;
      break;
    }
    default:
      throw new Error(`未知 AC03 断言：${name}`);
  }
  return { ok: Boolean(ok), basis: JSON.stringify(e) };
}
