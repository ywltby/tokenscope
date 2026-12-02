//! CCS 金额精度升级不改变旧快照覆盖边界；所有输入与数据库均为合成。

use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicU64, Ordering};

use rusqlite::{Connection, params};
use tokenscope::aggregate::GroupBy;
use tokenscope::history::{EventWrite, HistoryDb, RollupConflictPolicy, WritePrecedence};
use tokenscope::import::ccs::{self, CcsSource, ImportPreview, ImportReport};
use tokenscope::model::{AgentKind, TokenCounts};
use tokenscope::model_identity::ModelIdentity;
use tokenscope::report::{SummaryOptions, summary};

static NEXT_FIXTURE: AtomicU64 = AtomicU64::new(0);
const DAY: &str = "2026-11-12";
const T1: &str = "2026-11-12T10:00:00Z";
const MID: &str = "2026-11-12T11:00:00Z";
const MODEL: &str = "claude-opus-4-7";
const EXACT: &str = "12144.004567890123456789";
const ROUNDED: &str = "12144.004567890124";

fn fixture(cost: Option<&str>) -> (PathBuf, PathBuf) {
    let sandbox = std::env::temp_dir().join(format!(
        "ts-ccs-decimal-{}-{}",
        std::process::id(),
        NEXT_FIXTURE.fetch_add(1, Ordering::Relaxed),
    ));
    std::fs::create_dir_all(sandbox.join("logs")).unwrap();
    let source = sandbox.join("cc-switch.db");
    let conn = Connection::open(&source).unwrap();
    conn.execute_batch(
        "PRAGMA user_version = 20;
         CREATE TABLE proxy_request_logs (
             request_id TEXT, app_type TEXT, provider_id TEXT, model TEXT,
             input_tokens INTEGER, output_tokens INTEGER, cache_read_tokens INTEGER,
             cache_creation_tokens INTEGER, created_at INTEGER, data_source TEXT,
             input_token_semantics INTEGER, total_cost_usd TEXT
         );
         CREATE TABLE usage_daily_rollups (
             date TEXT, app_type TEXT, provider_id TEXT, model TEXT,
             request_count INTEGER, input_tokens INTEGER, output_tokens INTEGER,
             cache_read_tokens INTEGER, cache_creation_tokens INTEGER,
             input_token_semantics INTEGER, total_cost_usd TEXT
         );",
    )
    .unwrap();
    if let Some(cost) = cost {
        conn.execute(
            "INSERT INTO usage_daily_rollups VALUES
                (?1, 'claude', 'synthetic', ?2, 10, 1000, 100, 300, 200, 2, ?3)",
            params![DAY, MODEL, cost],
        )
        .unwrap();
    }
    (sandbox, source)
}

fn preview_at(source: &Path, history: &HistoryDb) -> ImportPreview {
    ccs::preview(&CcsSource::open(source).unwrap(), history, "UTC").unwrap()
}

fn commit(plan: &ImportPreview, history: &HistoryDb) -> ImportReport {
    ccs::commit(
        &plan.plan_id,
        history,
        RollupConflictPolicy::KeepExisting,
        false,
    )
    .unwrap()
}

fn tokens(input: u64, output: u64, cache_write: u64, cache_read: u64) -> TokenCounts {
    TokenCounts {
        input,
        output,
        cache_write,
        cache_read,
        ..Default::default()
    }
}

fn intervening_request(history: &HistoryDb) {
    let ts = MID.parse().unwrap();
    history
        .write_batch(&[EventWrite {
            event_key: "synthetic-mid-request".into(),
            app: AgentKind::ClaudeCode,
            ts,
            model_raw: MODEL.into(),
            model_identity: ModelIdentity::parse(MODEL).identity_key(),
            session_id: Some("synthetic-mid-session".into()),
            record_id: Some("synthetic-mid-record".into()),
            project_key: None,
            session_initial_cwd: None,
            event_cwd: None,
            tokens: tokens(200, 20, 40, 60),
            precedence: WritePrecedence::NativeLog,
            observed_at: ts,
            aliases: Vec::new(),
            origins: Vec::new(),
        }])
        .unwrap();
}

#[test]
fn reimport_keeps_legacy_subnormal_rollup_cost_unchanged() {
    const TINY: &str = "1e-309";
    let (dir, source) = fixture(Some(TINY));
    let history_path = dir.join("data").join("history.db");
    let history = HistoryDb::open(&history_path).unwrap();
    let initial = commit(&preview_at(&source, &history), &history);
    let db = Connection::open(&history_path).unwrap();
    let legacy_cost = TINY.parse::<f64>().unwrap().to_string();
    db.execute(
        "UPDATE import_runs SET started_utc = ?1, import_revision = 2 WHERE id = ?2",
        params![T1, initial.run_id],
    )
    .unwrap();
    db.execute(
        "UPDATE ccs_daily_usage SET source_cost_usd = ?1, revision = 7",
        [&legacy_cost],
    )
    .unwrap();
    let start_generation = history.generation().unwrap();

    let plan = preview_at(&source, &history);
    assert_eq!(plan.rollups_unchanged, 1);
    assert_eq!(plan.rollups_conflicting, 0);
    let after = commit(&plan, &history);
    // 首次精度确认使旧预览失效，重复确认不再改动代次。
    assert_eq!(after.generation_after, start_generation + 1);
    let again = commit(&preview_at(&source, &history), &history);
    assert_eq!(again.generation_after, after.generation_after);
    let persisted: (String, i64, i64) = db
        .query_row(
            "SELECT source_cost_usd, import_run_id, revision FROM ccs_daily_usage",
            [],
            |row| Ok((row.get(0)?, row.get(1)?, row.get(2)?)),
        )
        .unwrap();
    assert_eq!(persisted, (legacy_cost, initial.run_id, 7));
    assert_eq!(
        history.daily_rollups(None).unwrap()[0]
            .source_cost_usd
            .as_ref()
            .unwrap()
            .to_string(),
        TINY
    );
}

#[test]
fn ccs_source_amounts_keep_subnormal_precision_in_requests_and_rollups() {
    const TINY: &str = "5.000000000000000001e-324";
    let (dir, source) = fixture(Some(TINY));
    let source_db = Connection::open(&source).unwrap();
    source_db
        .execute(
            "INSERT INTO proxy_request_logs VALUES
             ('1', 'claude', 'synthetic', ?1, 10, 2, 0, 0, 1794481200, 'proxy', 2, ?2)",
            params![MODEL, TINY],
        )
        .unwrap();
    let history_path = dir.join("data").join("history.db");
    let history = HistoryDb::open(&history_path).unwrap();
    let result = commit(&preview_at(&source, &history), &history);
    assert_eq!(result.requests_inserted, 1);
    assert_eq!(result.rollups_snapshotted, 1);
    let db = Connection::open(&history_path).unwrap();
    for query in [
        "SELECT source_cost_usd FROM event_origins",
        "SELECT source_cost_usd FROM ccs_daily_usage",
    ] {
        let stored: Option<String> = db.query_row(query, [], |row| row.get(0)).unwrap();
        assert_eq!(stored.as_deref(), Some(TINY), "{query}");
    }
}

#[test]
fn reimport_repairs_legacy_text_without_moving_coverage_boundary() {
    let (dir, source) = fixture(Some(EXACT));
    let history_path = dir.join("data").join("history.db");
    let history = HistoryDb::open(&history_path).unwrap();
    let first = commit(&preview_at(&source, &history), &history);
    assert_eq!(first.rollups_snapshotted, 1);
    let db = Connection::open(&history_path).unwrap();
    // v0.10.2 的源费用已经经过 f64 持久化，批次修订 2 有已知快照时刻。
    db.execute(
        "UPDATE import_runs SET started_utc = ?1, import_revision = 2 WHERE id = ?2",
        params![T1, first.run_id],
    )
    .unwrap();
    db.execute(
        "UPDATE ccs_daily_usage SET source_cost_usd = ?1, revision = 7",
        [ROUNDED],
    )
    .unwrap();
    intervening_request(&history);
    let generation_before_repair = history.generation().unwrap();

    let plan = preview_at(&source, &history);
    assert_eq!(plan.rollups_unchanged, 1);
    assert_eq!(plan.rollups_conflicting, 0);
    let second = commit(&plan, &history);
    let record = || {
        db.query_row(
            "SELECT source_cost_usd, import_run_id, revision FROM ccs_daily_usage",
            [],
            |row| {
                Ok((
                    row.get::<_, String>(0)?,
                    row.get::<_, i64>(1)?,
                    row.get::<_, i64>(2)?,
                ))
            },
        )
        .unwrap()
    };
    assert_eq!(record(), (EXACT.into(), first.run_id, 7));
    assert_eq!(history.generation().unwrap(), generation_before_repair + 1);
    let cost = history.daily_rollups(None).unwrap()[0]
        .source_cost_usd
        .as_ref()
        .unwrap()
        .to_string();
    assert_eq!(cost, EXACT);

    let options = SummaryOptions {
        by: GroupBy::Model,
        agent: Some(AgentKind::ClaudeCode),
        claude_dir: Some(dir.join("logs")),
        codex_dir: Some(dir.join("no-codex")),
        workbuddy_dir: Some(dir.join("no-workbuddy")),
        workbuddy_ai_dir: Some(dir.join("no-workbuddy-ai")),
        antigravity_cli_dir: Some(dir.join("no-antigravity")),
        claude_enabled: Some(true),
        codex_enabled: Some(false),
        workbuddy_enabled: Some(false),
        workbuddy_ai_enabled: Some(false),
        antigravity_cli_enabled: Some(false),
        cache_dir: Some(dir.join("data")),
        pricing_path: Some(dir.join("pricing.toml")),
        pricing_index: Some(dir.join("pricing-index.json")),
        modelsdev_path: Some(dir.join("modelsdev.json")),
        openrouter_path: Some(dir.join("openrouter.json")),
        tz: Some("UTC".into()),
        from: Some(DAY.into()),
        to: Some(DAY.into()),
        ..Default::default()
    };
    let report = summary(&options).unwrap();
    assert_eq!(report.totals.requests, 11);
    assert_eq!(report.totals.tokens, tokens(1200, 120, 240, 360));

    let third = commit(&preview_at(&source, &history), &history);
    assert_eq!(third.generation_after, second.generation_after);
    assert_eq!(record(), (EXACT.into(), first.run_id, 7));

    // 已经按精确来源修复的旧行仍指向旧批次，但下一次真实调整属于冲突。
    let source_db = Connection::open(&source).unwrap();
    let revised = "12144.004567890123456788";
    assert_eq!(revised.parse::<f64>(), EXACT.parse::<f64>());
    source_db
        .execute(
            "UPDATE usage_daily_rollups SET total_cost_usd = ?1",
            [revised],
        )
        .unwrap();
    let conflict = preview_at(&source, &history);
    assert_eq!(
        (conflict.rollups_unchanged, conflict.rollups_conflicting),
        (0, 1)
    );
    assert_eq!(commit(&conflict, &history).rollups_conflicted, 1);
    assert_eq!(record(), (EXACT.into(), first.run_id, 7));
}

#[test]
fn new_exact_cost_changes_are_not_confused_with_legacy_rounding() {
    let (dir, source) = fixture(Some("1"));
    let history = HistoryDb::open(&dir.join("data").join("history.db")).unwrap();
    commit(&preview_at(&source, &history), &history);
    let db = Connection::open(&source).unwrap();
    db.execute(
        "UPDATE usage_daily_rollups SET total_cost_usd = '1.00000000000000000001'",
        [],
    )
    .unwrap();
    let plan = preview_at(&source, &history);
    assert_eq!(plan.rollups_conflicting, 1);
    assert_eq!(plan.rollups_unchanged, 0);
    assert_eq!(commit(&plan, &history).rollups_conflicted, 1);
    assert_eq!(
        history.daily_rollups(None).unwrap()[0]
            .source_cost_usd
            .as_ref()
            .unwrap()
            .to_string(),
        "1"
    );
}

#[test]
fn exactly_equal_legacy_reimport_confirms_precision_before_a_real_change() {
    let (dir, source) = fixture(Some("1"));
    let history_path = dir.join("data/history.db");
    let history = HistoryDb::open(&history_path).unwrap();
    let first = commit(&preview_at(&source, &history), &history);
    let db = Connection::open(&history_path).unwrap();
    db.execute(
        "UPDATE import_runs SET started_utc = ?1, import_revision = 2 WHERE id = ?2",
        params![T1, first.run_id],
    )
    .unwrap();
    db.execute("UPDATE ccs_daily_usage SET revision = 7", [])
        .unwrap();
    let stored = || {
        db.query_row(
            "SELECT c.id, c.source_cost_usd, c.import_run_id, c.revision, i.started_utc
             FROM ccs_daily_usage c JOIN import_runs i ON c.import_run_id = i.id",
            [],
            |r| {
                Ok((
                    r.get::<_, i64>(0)?,
                    r.get::<_, String>(1)?,
                    r.get::<_, i64>(2)?,
                    r.get::<_, i64>(3)?,
                    r.get::<_, String>(4)?,
                ))
            },
        )
        .unwrap()
    };
    let initial = stored();
    let precise = "1.00000000000000000001";
    let source_db = Connection::open(&source).unwrap();
    let set_source_cost = |value| {
        source_db
            .execute(
                "UPDATE usage_daily_rollups SET total_cost_usd = ?1",
                [value],
            )
            .unwrap();
    };
    set_source_cost(precise);
    let stale = preview_at(&source, &history);
    assert_eq!((stale.rollups_unchanged, stale.rollups_conflicting), (1, 0));
    set_source_cost("1");
    let same = preview_at(&source, &history);
    assert_eq!((same.rollups_unchanged, same.rollups_conflicting), (1, 0));
    let confirmed = commit(&same, &history);
    assert_eq!(confirmed.rollups_snapshotted, 0);
    assert_eq!(
        stored(),
        initial,
        "确认精度也不改变用量快照、归属或覆盖时刻"
    );
    let error = ccs::commit(
        &stale.plan_id,
        &history,
        RollupConflictPolicy::TakeSource,
        false,
    )
    .expect_err("精度确认后，不能用旧的非冲突预览覆盖已确认金额");
    assert!(error.to_string().contains("重新预览"));
    assert_eq!(
        commit(&preview_at(&source, &history), &history).generation_after,
        confirmed.generation_after
    );
    drop(history);
    let history = HistoryDb::open(&history_path).unwrap();

    set_source_cost(precise);
    let conflict = preview_at(&source, &history);
    assert_eq!(
        (conflict.rollups_unchanged, conflict.rollups_conflicting),
        (0, 1)
    );
    let kept = commit(&conflict, &history);
    assert_eq!(kept.rollups_conflicted, 1);
    assert_eq!(kept.generation_after, confirmed.generation_after);
    assert_eq!(stored(), initial, "保留原值时不能移动旧边界");

    let take = ccs::commit(
        &preview_at(&source, &history).plan_id,
        &history,
        RollupConflictPolicy::TakeSource,
        false,
    )
    .unwrap();
    assert_eq!((take.rollups_snapshotted, take.rollups_conflicted), (1, 0));
    let replacement = stored();
    assert_eq!(replacement.0, initial.0);
    assert_eq!(replacement.1, precise);
    assert_eq!(
        replacement.2, take.run_id,
        "明确采纳现场时按既有策略更新来源边界"
    );
    assert_ne!(replacement.4, initial.4);
}

#[test]
fn unassociated_amount_is_not_automatically_treated_as_known_legacy_rounding() {
    let (dir, source) = fixture(Some("1"));
    let history_path = dir.join("data/history.db");
    let history = HistoryDb::open(&history_path).unwrap();
    let first = commit(&preview_at(&source, &history), &history);
    Connection::open(&history_path)
        .unwrap()
        .execute("UPDATE ccs_daily_usage SET import_run_id = NULL", [])
        .unwrap();
    let same = preview_at(&source, &history);
    assert_eq!(same.rollups_unchanged, 1);
    assert_eq!(
        commit(&same, &history).generation_after,
        first.generation_after
    );
    Connection::open(&source)
        .unwrap()
        .execute(
            "UPDATE usage_daily_rollups SET total_cost_usd = '1.00000000000000000001'",
            [],
        )
        .unwrap();
    let conflict = preview_at(&source, &history);
    assert_eq!(
        (conflict.rollups_unchanged, conflict.rollups_conflicting),
        (0, 1)
    );
    assert_eq!(commit(&conflict, &history).rollups_conflicted, 1);
}

#[test]
fn precision_confirmation_does_not_follow_a_reused_daily_row_id() {
    let (dir, source) = fixture(Some("1"));
    let history_path = dir.join("data/history.db");
    let history = HistoryDb::open(&history_path).unwrap();
    let first = commit(&preview_at(&source, &history), &history);
    let stored = Connection::open(&history_path).unwrap();
    stored
        .execute(
            "UPDATE import_runs SET import_revision = 2 WHERE id = ?1",
            [first.run_id],
        )
        .unwrap();
    commit(&preview_at(&source, &history), &history);

    // 模拟删除后同一 SQLite rowid 被另一条旧快照使用；它甚至来自同一旧批次。
    stored
        .execute_batch(
            "CREATE TEMP TABLE reusable_snapshot AS SELECT * FROM ccs_daily_usage;
             DELETE FROM ccs_daily_usage;
             UPDATE reusable_snapshot SET provider_id = 'another-provider';
             INSERT INTO ccs_daily_usage SELECT * FROM reusable_snapshot;",
        )
        .unwrap();
    Connection::open(&source)
        .unwrap()
        .execute(
            "UPDATE usage_daily_rollups SET provider_id = 'another-provider', total_cost_usd = ?1",
            ["1.00000000000000000001"],
        )
        .unwrap();
    let plan = preview_at(&source, &history);
    assert_eq!((plan.rollups_unchanged, plan.rollups_conflicting), (1, 0));
    assert_eq!(commit(&plan, &history).rollups_snapshotted, 0);
    let result = stored
        .query_row(
            "SELECT source_cost_usd, import_run_id FROM ccs_daily_usage",
            [],
            |r| Ok((r.get::<_, String>(0)?, r.get::<_, i64>(1)?)),
        )
        .unwrap();
    assert_eq!(result, ("1.00000000000000000001".into(), first.run_id));
}

#[test]
fn source_request_fee_is_persisted_without_rounding() {
    let (dir, source) = fixture(None);
    let source_db = Connection::open(&source).unwrap();
    source_db
        .execute(
            "INSERT INTO proxy_request_logs VALUES
             ('1', 'claude', 'synthetic', ?1, 10, 2, 0, 0, 1794481200, 'proxy', 2, ?2)",
            params![MODEL, EXACT],
        )
        .unwrap();
    let history_path = dir.join("data").join("history.db");
    let history = HistoryDb::open(&history_path).unwrap();
    let result = commit(&preview_at(&source, &history), &history);
    assert_eq!(result.requests_inserted, 1);
    let db = Connection::open(&history_path).unwrap();
    let stored: String = db
        .query_row("SELECT source_cost_usd FROM event_origins", [], |row| {
            row.get(0)
        })
        .unwrap();
    assert_eq!(stored, EXACT);
}
