// @vitest-environment node
import { describe, expect, it } from "vitest";
import { judgeIdentity } from "./native-identity-checks.mjs";

const C = "C:/acceptance/workspace/tokenscope";
const D = "D:/acceptance/workspace/tokenscope";
const B = "C:/acceptance/workspace/bee";
const tokens = { input: 100, output: 40, cache_write: 3, cache_read: 20 };
const totals = { requests: 10, tokens };
const snapshot = (overrides = {}) =>
  structuredClone({
    sameQuery: true,
    domMatches: true,
    summaryQuery: "q",
    eventsQuery: "q",
    eventArgs: { queryId: "q" },
    ...overrides,
    summary: {
      query_id: "q",
      by: "project",
      timezone: "UTC",
      groups: [],
      totals,
      ...overrides.summary,
    },
    events: { query_id: "q", rows: [], total: 21, ...overrides.events },
  });

const agyRow = (session_id, record_id, model, project, [input, output, cache_write, cache_read], cost_usd) => ({
  session_id, record_id, model, project, agent: "antigravity-cli",
  input, output, cache_write, cache_read, cost_usd,
  cost_breakdown: cost_usd === null ? null : { cost_usd },
  session_initial_cwd: project === "(未知)" ? null : C,
  event_cwd: project === "(未知)" ? null : C,
});
const agy = [
  agyRow("agy-fixture-main", "1", "synthetic-agy-model-high", C, [40,20,0,10], "0.0001"),
  agyRow("agy-fixture-main", "3", "synthetic-agy-model-high", C, [9,2,0,3], "0.0001"),
  agyRow("agy-fixture-main", "4", "agy-fixture-explicit", C, [31,5,0,2], null),
  agyRow("agy-fixture-child", "0", "unknown", C, [13,7,0,11], null),
  agyRow("agy-fixture-unmapped", "0", "agy-fixture-explicit", "(未知)", [17,4,5,0], null),
];
const goodAntigravity = {
  model: snapshot({
    beginCall: { args: { agent: "antigravity-cli" } },
    summary: {
      by: "model",
      totals: { requests: 5, tokens: { input: 110, output: 38, cache_write: 5, cache_read: 26 } },
      groups: [{ key: "unknown", label: "unknown", requests: 1, unknown_pricing: true, total_cost_usd: null }],
    },
    events: { total: 5, rows: agy },
  }),
  visibleLabels: ["unknown"],
  project: snapshot({ summary: { groups: [{ key: "(未知)", requests: 1 }] } }),
  detail: snapshot({
    eventArgs: { queryId: "q", project: "(未知)" },
    events: { total: 1, rows: [agy[4]] },
  }),
};

const good = {
  antigravity_step_usage_and_unknown_are_preserved: goodAntigravity,
  project_same_path_merges_across_agents: {
    project: snapshot({
      summary: {
        groups: [
          {
            key: C,
            label: "tokenscope",
            requests: 14,
            agents: ["claude-code", "codex", "workbuddy", "workbuddy-ai", "antigravity-cli"],
          },
        ],
        totals,
      },
    }),
    detail: snapshot({
      events: {
        rows: [
          { agent: "claude-code" },
          { agent: "codex" },
          { agent: "workbuddy" },
          { agent: "workbuddy-ai" },
          { agent: "antigravity-cli" },
        ],
        total: 14,
      },
    }),
    detailText: "Claude Code Codex WorkBuddy WorkBuddy AI Antigravity CLI",
  },
  project_subdir_stays_in_root: {
    all: snapshot({
      events: {
        rows: [
          { record_id: "msg-acceptance-1", project: C, event_cwd: C },
          { record_id: "msg-acceptance-2", project: C, event_cwd: C + "/src" },
        ],
        total: 10,
      },
    }),
  },
  project_out_of_root_switches: {
    all: snapshot({
      events: {
        rows: [
          { record_id: "msg-acceptance-3", project: B, event_cwd: B },
          { record_id: "msg-acceptance-4", project: B, event_cwd: B + "/123" },
        ],
        total: 10,
      },
    }),
  },
  project_label_is_last_segment: {
    project: snapshot({
      summary: {
        groups: [
          { key: C, label: "tokenscope" },
          { key: D, label: "tokenscope" },
          { key: B, label: "bee" },
        ],
        totals,
      },
    }),
    visibleLabels: ["tokenscope", "tokenscope", "bee"],
  },
  model_variants_merge_with_friendly_name: {
    model: snapshot({
      summary: {
        groups: [{ key: "claudeopus55", label: "Claude Opus 5.5", requests: 6 }],
        totals,
      },
    }),
    visibleLabels: ["Claude Opus 5.5"],
    usageText: "Claude Opus 5.5",
  },
  model_detail_keeps_raw_names: {
    detail: snapshot({
      events: { rows: [{ model: "claude-opus-5-5" }, { model: "Claude_Opus_5.5" }], total: 6 },
    }),
    detailText: "claude-opus-5-5 Claude_Opus_5.5",
  },
  drill_from_day_model_project_rows: {
    drills: ["day", "model", "project"].map((type) => ({
      type,
      key: type === "day" ? "2026-10-06" : "selected",
      expectedRequests: 2,
      snapshot: snapshot({
        eventArgs: { queryId: "q", [type]: type === "day" ? "2026-10-06" : "selected" },
        events: { total: 2, rows: [{ [type]: "selected", ts: "2026-10-06T01:00:00Z" }] },
      }),
      filtered: true,
      // WB07：cleared totals 与统一 fixture 基线 21 对齐（helper 默认 total）。
      cleared: snapshot({ summary: { totals: { ...totals, requests: 21 } } }),
      clearedFilter: true,
    })),
  },
  source_file_deletion_keeps_history: {
    before: snapshot(),
    after: snapshot(),
    deletedFiles: ["synthetic.jsonl"],
    fileAbsent: true,
    deletedAtMs: 100,
    firstProcess: true,
    traceBoundarySeq: 5,
    backendTrace: [
      { seq: 1, event: "business_ready" },
      { seq: 2, event: "collect_round_start" },
      { seq: 3, event: "history_open" },
      { seq: 4, event: "collect_round_start" },
      { seq: 5, event: "source_root_read" },
      { seq: 6, event: "collect_round_start" },
    ],
    round: {
      start: { kind: "status-enter", phase: "running", at_ms: 101, runId: 3 },
      end: { kind: "status-exit", at_ms: 102, runId: 3, phase: "succeeded", latestGeneration: 3 },
    },
    queriedAtMs: 103,
    afterQueryCall: {
      command: "query_begin",
      status: "fulfilled",
      args: { collect: true },
      value: { queryId: "q", generation: 4 },
    },
  },
  rescan_and_rebuild_keep_history: {
    before: snapshot(),
    rescanned: snapshot(),
    rebuilt: snapshot(),
    rescanCall: { command: "refresh_cache", status: "fulfilled" },
    indexDeleted: true,
    indexRecreated: true,
    cleanExit: true,
  },
  workbuddy_sources_selected_independently: {
    wb: snapshot({
      summary: { totals: { requests: 3, tokens } },
      events: { rows: [{ agent: "workbuddy" }], total: 3 },
    }),
    wbai: snapshot({
      summary: { totals: { requests: 3, tokens } },
      events: { rows: [{ agent: "workbuddy-ai" }], total: 3 },
    }),
    all: snapshot({
      summary: { totals: { requests: 21, tokens } },
      events: { total: 21 },
    }),
  },
  workbuddy_subagent_usage_counted: {
    wb: snapshot({
      events: {
        rows: [
          { record_id: "wb-msg-1", agent: "workbuddy" },
          { record_id: "wb-msg-2", agent: "workbuddy" },
          { record_id: "wb-sub-msg-1", agent: "workbuddy" },
        ],
        total: 3,
      },
    }),
  },
  workbuddy_failed_call_not_counted: {
    wb: snapshot({
      summary: { totals: { requests: 3, tokens } },
      events: {
        rows: [
          { record_id: "wb-msg-1", agent: "workbuddy" },
          { record_id: "wb-msg-2", agent: "workbuddy" },
          { record_id: "wb-sub-msg-1", agent: "workbuddy" },
        ],
        total: 3,
      },
    }),
  },
  source_disable_keeps_history: {
    disabledSwitch: true,
    disableCall: {
      command: "source_config_set",
      status: "fulfilled",
      args: { agent: "claude", enabled: false },
    },
    sourceRows: [{ agent: "claude", enabled: false }],
    claude: snapshot({
      summary: { totals: { requests: 8, tokens } },
      events: { rows: [{ agent: "claude-code" }], total: 8 },
    }),
    beginArgs: { agent: "claude" },
    beforeClaude: { requests: 8, tokens },
  },
};

describe("AC03 原生身份具名判定", () => {
  for (const [name, evidence] of Object.entries(good)) {
    it(`${name}：完整真实观察形状通过`, () => {
      expect(judgeIdentity(name, structuredClone(evidence)).ok).toBe(true);
    });
    it(`${name}：缺少探针或响应不冒充通过`, () => {
      expect(judgeIdentity(name, {}).ok).toBe(false);
    });
  }

  it("rejects false model switches, priced unknowns and fabricated workspaces", () => {
    for (const corrupt of [
      (e) => { e.model.events.rows[1].model = "fixture-fake-model"; },
      (e) => { e.model.events.rows[3].cost_usd = 0; },
      (e) => { e.model.events.rows[3].cost_breakdown = { cost_usd: 0 }; },
      (e) => { e.model.summary.groups[0].label = "Invented model"; },
      (e) => { e.detail.events.rows[0].project = C; },
      (e) => { e.detail.events.rows[0].event_cwd = C; },
      (e) => { e.model.events.rows[0].input = 30; },
    ]) {
      const evidence = structuredClone(goodAntigravity);
      corrupt(evidence);
      expect(judgeIdentity("antigravity_step_usage_and_unknown_are_preserved", evidence).ok).toBe(false);
    }
  });
  it("失败调用行混入事件时，精确 id 集合断言拒绝通过", () => {
    const extra = structuredClone(good.workbuddy_failed_call_not_counted);
    extra.wb.events.rows.push({ record_id: "wb-row-3", agent: "workbuddy" });
    extra.wb.events.total = 4;
    expect(judgeIdentity("workbuddy_failed_call_not_counted", extra).ok).toBe(false);
    // 总数对但集合错（失败行顶掉一条真实调用）同样拒绝。
    const swapped = structuredClone(good.workbuddy_failed_call_not_counted);
    swapped.wb.events.rows[0].record_id = "wb-row-3";
    expect(judgeIdentity("workbuddy_failed_call_not_counted", swapped).ok).toBe(false);
  });
  it("同名项目不可以合为一行", () => {
    const evidence = structuredClone(good.project_label_is_last_segment);
    evidence.project.summary.groups.splice(1, 1);
    expect(judgeIdentity("project_label_is_last_segment", evidence).ok).toBe(false);
  });
  it("同末段渠道名不得覆盖发布方名称", () => {
    // v0.9.9：真实 ID 的展示名来自随包公开规范目录（发布方名称）。
    // 夹具里的渠道名即使与末段同形，也不能把它顶掉。
    const evidence = structuredClone(good.model_variants_merge_with_friendly_name);
    evidence.model.summary.groups[0].label = "Synthetic Opus 5.5";
    evidence.visibleLabels = ["Synthetic Opus 5.5"];
    expect(judgeIdentity("model_variants_merge_with_friendly_name", evidence).ok).toBe(false);
  });
  it("只有第二条的子目录归属，不能证明初始根仍正确", () => {
    const evidence = structuredClone(good.project_subdir_stays_in_root);
    evidence.all.events.rows = evidence.all.events.rows.filter(
      (row) => row.record_id !== "msg-acceptance-1",
    );
    expect(judgeIdentity("project_subdir_stays_in_root", evidence).ok).toBe(false);
  });
  it("IPC筛选正确但DOM仍是旧全集或错误行时，三个具名下钻检查都失败", () => {
    for (const [name, property] of [
      ["project_same_path_merges_across_agents", "detail"],
      ["model_detail_keeps_raw_names", "detail"],
    ]) {
      const evidence = structuredClone(good[name]);
      evidence[property].domMatches = false;
      expect(judgeIdentity(name, evidence).ok).toBe(false);
    }
    const evidence = structuredClone(good.drill_from_day_model_project_rows);
    evidence.drills[0].snapshot.domMatches = false;
    expect(judgeIdentity("drill_from_day_model_project_rows", evidence).ok).toBe(false);
  });
  it("四桶任一变化，删除和重建历史检查都拒绝通过", () => {
    const deletion = structuredClone(good.source_file_deletion_keeps_history);
    deletion.after.summary.totals.tokens.cache_read++;
    expect(judgeIdentity("source_file_deletion_keeps_history", deletion).ok).toBe(false);
    const rebuild = structuredClone(good.rescan_and_rebuild_keep_history);
    rebuild.rebuilt.summary.totals.requests++;
    expect(judgeIdentity("rescan_and_rebuild_keep_history", rebuild).ok).toBe(false);
  });
  it("只有删除前的采集终态不能证明删除后的下一轮", () => {
    const evidence = structuredClone(good.source_file_deletion_keeps_history);
    evidence.round.start.at_ms = 99;
    evidence.backendTrace = evidence.backendTrace.filter(
      (row) => row.seq <= evidence.traceBoundarySeq,
    );
    expect(judgeIdentity("source_file_deletion_keeps_history", evidence).ok).toBe(false);
  });
  it("旧轮次回调晚送达，仍不能替代删除后真正开始的后端轮次", () => {
    const evidence = structuredClone(good.source_file_deletion_keeps_history);
    evidence.round.start.runId = 2;
    evidence.round.end.runId = 2;
    expect(judgeIdentity("source_file_deletion_keeps_history", evidence).ok).toBe(false);
  });
  it("后端start在删除边界之前或探针缺失，都不能证明新轮次", () => {
    for (const mutate of [
      (e) => (e.traceBoundarySeq = 6),
      (e) => delete e.backendTrace,
      (e) => (e.firstProcess = false),
      (e) => (e.afterQueryCall.args.collect = false),
      (e) => (e.afterQueryCall.value.queryId = "old"),
    ]) {
      const evidence = structuredClone(good.source_file_deletion_keeps_history);
      mutate(evidence);
      expect(judgeIdentity("source_file_deletion_keeps_history", evidence).ok).toBe(false);
    }
  });
  it("文件仍存在不能证明来源删除后历史保留", () => {
    const evidence = structuredClone(good.source_file_deletion_keeps_history);
    evidence.fileAbsent = false;
    expect(judgeIdentity("source_file_deletion_keeps_history", evidence).ok).toBe(false);
  });
  it("任一维度下钻参数、query_id 或清除结果不符即失败", () => {
    for (const mutate of [
      (e) => (e.drills[0].snapshot.eventArgs.day = null),
      (e) => (e.drills[1].snapshot.sameQuery = false),
      (e) => (e.drills[2].cleared.summary.totals.requests = 9),
    ]) {
      const evidence = structuredClone(good.drill_from_day_model_project_rows);
      mutate(evidence);
      expect(judgeIdentity("drill_from_day_model_project_rows", evidence).ok).toBe(false);
    }
  });
});
