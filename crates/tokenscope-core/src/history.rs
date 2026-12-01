//! 统一用量历史库（H01）：`~/.tokenscope/history.db`。
//!
//! 定位（计划 §3）：**持久事实存储**，不是可丢弃缓存。原生日志采集与 CCS
//! 手动导入写入同一份用量事实；来源文件被删除、来源停用、指纹重置或重新
//! 扫描都不删除已保存的用量。所有写入只落在 TokenScope 自己的数据目录。
//!
//! 结构要点：
//! - `usage_events` 一次已归一化请求一行，四桶 token 为经 Rust 校验的十进制
//!   `u64` **文本**（SQLite 有符号整数上限不得截断有效数值，也禁止 SQLite
//!   隐式转 REAL 汇总）；
//! - `event_aliases` 把同一请求的不同身份（原生身份、经兼容规则验证的 CCS
//!   身份）映射到同一事件行——跨来源导入去重靠它，不靠文件路径或批次；
//! - `event_origins` 记录该事件来自哪个源文件位置或哪条 CCS 来源记录（同一
//!   来源记录键唯一），并保留 CCS 侧的原模型/计价模型/来源费用/时间精度；
//! - `source_files` 只承载采集指纹与诊断，**不级联删除用量**；
//! - `ccs_daily_usage` 单独保存只有日粒度的外部汇总（H05 起使用），不与请求
//!   明细混表；`import_runs` 承载导入批次审计。
//!
//! 版本与身份修订（`history_meta` + `PRAGMA user_version`）：未知的更高版本
//! 直接报错并**保留文件**，绝不删表重建；迁移在写事务内完成，失败整体回滚。

use std::collections::{BTreeMap, BTreeSet};
use std::path::{Path, PathBuf};

use anyhow::{Context, Result, anyhow, bail};
use jiff::Timestamp;
use rusqlite::{Connection, OptionalExtension, Transaction, TransactionBehavior, params};
use serde::Serialize;

use crate::bigint::BigUint;
use crate::decimal::Decimal;
use crate::model::{AgentKind, BigTokenCounts, TokenCounts, UNKNOWN_MODEL};
use crate::retry::HISTORY_BUSY_TIMEOUT;
use crate::source::antigravity_cli::{ModelEvidence, classify_model};

/// 当前库结构版本（`PRAGMA user_version`）。
///
/// - v1 = `history_meta` + `source_files` + `usage_events`；
/// - v2 = 别名 / 来源记录 / CCS 日汇总 / 导入批次四表（H01 起）；
/// - v5 = N18 缓存写分档：`usage_events` 增加 `cache_write_5m` /
///   `cache_write_1h` 两个可空列（NULL = 分项未知），迁移纯加列、
///   不改任何既有 token 事实；
/// - v6 = Antigravity CLI 的逐文件观察，以及明细行标识的持久高水位。
pub const HISTORY_SCHEMA_VERSION: i64 = 6;

/// 适配器输出语义版本：标记新写入的事件/来源并进入发行指纹，不触发结构迁移。
/// 旧文件重解析由 report::PARSE_RULES_REVISION 驱动，未纠正的事实保留原版本标记。
/// v2：Codex 压缩请求配对与线程设置模型归属。
/// v3：N18 —— Claude `cache_creation` 的 5m/1h 分项读取与持久化；
/// 来源文件仍在盘上时，重解析安全补齐分项列（同来源键命中同一事件，
/// 内容差异仅来自分档 → 按终值规则 Update）。
pub const PARSER_REVISION: i64 = 3;

/// 模型身份规则版本：等价键规则升级时递增（只重建派生键，不删 token 事实）。
pub const IDENTITY_REVISION: i64 = 1;

/// 来源记录种类：原生日志文件内的位置。
pub const ORIGIN_KIND_NATIVE_FILE: &str = "native_file";
/// 来源记录种类：CCS 请求明细行。
pub const ORIGIN_KIND_CCS_REQUEST: &str = "ccs_request";
/// 来源记录种类：遗留 `cache.db` 迁移过来的已缓存用量。
pub const ORIGIN_KIND_LEGACY_CACHE: &str = "legacy_cache";

/// 跨会话复制证据的别名方案（Claude，2026-11-07）：值 = `message.id |
/// requestId | uuid | 观察内容摘要`。同一原始观察被复制到别的会话时命中
/// 同一别名，因此只贡献一次用量；内容不同则摘要不同，不构成同一身份。
pub const ALIAS_CLAUDE_COPY: &str = "claude-copy";

const ALIAS_ANTIGRAVITY_STEP: &str = "antigravity-cli-step";

const META_GENERATION: &str = "generation";
const META_PARSER_REVISION: &str = "parser_revision";
const META_IDENTITY_REVISION: &str = "identity_revision";
const META_CREATED_UTC: &str = "created_utc";
const META_MAX_EVENT_ID: &str = "max_event_id";
/// H03：遗留 `cache.db` 一次性迁移标记（"done" = 已完成，不重复迁移）。
const META_LEGACY_MIGRATION: &str = "legacy_cache_migration";

/// v1 结构（历史版本，仅供迁移与测试构造旧库使用）。
const SCHEMA_V1: &str = r"
CREATE TABLE IF NOT EXISTS history_meta (
    key TEXT PRIMARY KEY,
    value TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS source_files (
    id INTEGER PRIMARY KEY,
    app TEXT NOT NULL,
    root TEXT NOT NULL,
    path TEXT NOT NULL,
    fingerprint TEXT NOT NULL DEFAULT '',
    size_bytes INTEGER NOT NULL DEFAULT 0,
    mtime_ms INTEGER NOT NULL DEFAULT 0,
    context_revision TEXT NOT NULL DEFAULT '',
    state TEXT NOT NULL DEFAULT 'present',
    last_seen_utc TEXT,
    last_success_utc TEXT,
    observations INTEGER NOT NULL DEFAULT 0,
    diagnostic TEXT,
    lines_seen INTEGER NOT NULL DEFAULT 0,
    bad_lines INTEGER NOT NULL DEFAULT 0,
    skipped_sidechain INTEGER NOT NULL DEFAULT 0,
    skipped_synthetic INTEGER NOT NULL DEFAULT 0,
    skipped_zero_usage INTEGER NOT NULL DEFAULT 0,
    skipped_no_model INTEGER NOT NULL DEFAULT 0,
    ignored_token_usage_record INTEGER NOT NULL DEFAULT 0,
    parsed_events INTEGER NOT NULL DEFAULT 0,
    UNIQUE(app, root, path)
);
CREATE TABLE IF NOT EXISTS usage_events (
    id INTEGER PRIMARY KEY,
    event_key TEXT NOT NULL UNIQUE,
    app TEXT NOT NULL,
    ts_seconds INTEGER NOT NULL,
    ts_nanos INTEGER NOT NULL CHECK (ts_nanos BETWEEN 0 AND 999999999),
    model_raw TEXT NOT NULL,
    model_identity TEXT NOT NULL,
    identity_revision INTEGER NOT NULL,
    session_id TEXT,
    record_id TEXT,
    project_key TEXT,
    session_initial_cwd TEXT,
    event_cwd TEXT,
    input_tokens TEXT NOT NULL,
    output_tokens TEXT NOT NULL,
    cache_write_tokens TEXT NOT NULL,
    cache_read_tokens TEXT NOT NULL,
    origin_rank INTEGER NOT NULL DEFAULT 1,
    observed_at_utc TEXT NOT NULL,
    observed_at_seconds INTEGER NOT NULL,
    observed_at_nanos INTEGER NOT NULL CHECK (observed_at_nanos BETWEEN 0 AND 999999999),
    parser_revision INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_usage_time
    ON usage_events(ts_seconds, ts_nanos, id);
CREATE INDEX IF NOT EXISTS idx_usage_app_time
    ON usage_events(app, ts_seconds, ts_nanos, id);
CREATE INDEX IF NOT EXISTS idx_usage_project_time
    ON usage_events(project_key, ts_seconds, ts_nanos, id);
CREATE INDEX IF NOT EXISTS idx_usage_model_time
    ON usage_events(model_identity, ts_seconds, ts_nanos, id);
";

/// v2 结构：跨来源身份、来源证据、CCS 日粒度汇总、导入批次审计。
const SCHEMA_V2: &str = r"
CREATE TABLE IF NOT EXISTS event_aliases (
    id INTEGER PRIMARY KEY,
    event_id INTEGER NOT NULL REFERENCES usage_events(id),
    app TEXT NOT NULL,
    identity_scheme TEXT NOT NULL,
    identity_value TEXT NOT NULL,
    created_generation INTEGER NOT NULL DEFAULT 0,
    UNIQUE(app, identity_scheme, identity_value)
);
CREATE INDEX IF NOT EXISTS idx_alias_event ON event_aliases(event_id);
CREATE TABLE IF NOT EXISTS event_origins (
    id INTEGER PRIMARY KEY,
    event_id INTEGER NOT NULL REFERENCES usage_events(id),
    origin_kind TEXT NOT NULL,
    origin_key TEXT NOT NULL,
    app TEXT NOT NULL,
    import_run_id INTEGER,
    parser_revision INTEGER NOT NULL,
    source_model_raw TEXT,
    pricing_model TEXT,
    source_cost_usd TEXT,
    ts_precision_seconds INTEGER NOT NULL DEFAULT 0,
    UNIQUE(origin_kind, origin_key)
);
CREATE INDEX IF NOT EXISTS idx_origin_event ON event_origins(event_id);
CREATE TABLE IF NOT EXISTS import_runs (
    id INTEGER PRIMARY KEY,
    logical_source TEXT NOT NULL,
    source_path TEXT NOT NULL,
    source_schema TEXT NOT NULL,
    started_utc TEXT NOT NULL,
    committed_utc TEXT,
    status TEXT NOT NULL,
    detail TEXT,
    requests_inserted INTEGER NOT NULL DEFAULT 0,
    requests_updated INTEGER NOT NULL DEFAULT 0,
    requests_unchanged INTEGER NOT NULL DEFAULT 0,
    requests_conflicted INTEGER NOT NULL DEFAULT 0,
    requests_stale INTEGER NOT NULL DEFAULT 0,
    requests_rejected INTEGER NOT NULL DEFAULT 0,
    rollups_snapshotted INTEGER NOT NULL DEFAULT 0,
    rollups_conflicted INTEGER NOT NULL DEFAULT 0,
    net_input_tokens TEXT NOT NULL DEFAULT '0',
    net_output_tokens TEXT NOT NULL DEFAULT '0',
    net_cache_write_tokens TEXT NOT NULL DEFAULT '0',
    net_cache_read_tokens TEXT NOT NULL DEFAULT '0',
    import_revision INTEGER NOT NULL DEFAULT 1
);
CREATE TABLE IF NOT EXISTS ccs_daily_usage (
    id INTEGER PRIMARY KEY,
    logical_source TEXT NOT NULL,
    day TEXT NOT NULL,
    source_tz TEXT NOT NULL,
    app TEXT NOT NULL,
    provider_id TEXT NOT NULL DEFAULT '',
    model TEXT NOT NULL DEFAULT '',
    request_model TEXT NOT NULL DEFAULT '',
    pricing_model TEXT NOT NULL DEFAULT '',
    request_count INTEGER NOT NULL,
    input_tokens TEXT NOT NULL,
    output_tokens TEXT NOT NULL,
    cache_write_tokens TEXT NOT NULL,
    cache_read_tokens TEXT NOT NULL,
    input_semantics INTEGER NOT NULL,
    source_cost_usd TEXT,
    import_run_id INTEGER,
    revision INTEGER NOT NULL DEFAULT 1,
    UNIQUE(logical_source, day, source_tz, app, provider_id, model, request_model, pricing_model)
);
CREATE INDEX IF NOT EXISTS idx_ccs_daily_day ON ccs_daily_usage(day, app, model);
";

/// v1 建表 SQL（迁移使用；集成测试据此构造旧版本库以验证升级保留历史）。
#[doc(hidden)]
pub fn legacy_v1_schema_for_tests() -> &'static str {
    SCHEMA_V1
}

/// v2 建表 SQL（迁移使用；集成测试据此构造 v2 旧库验证 v3 数据迁移）。
#[doc(hidden)]
pub fn legacy_v2_schema_for_tests() -> &'static str {
    SCHEMA_V2
}

/// v3 数据迁移：修复三个"旧库升级后行为不正确"的数据问题（结构不变，只改数据）。
///
/// - **日汇总身份去掉 `source_tz`**（v2 把它放进了唯一键）：同一 CCS 库改选
///   来源时区再次导入时，同一份日汇总获得了两个身份、统计重复累计。重建表并把
///   仅时区不同的重复行折叠为最早一条（同键快照冲突一律保留先存值，与运行期
///   KeepExisting 策略一致）；CCS 的完整主键本就不含时区（计划 §5.3）。
/// - **观察时间改写为事件时间**：v2 及更早版本把"采集时刻"存进
///   `observed_at`，升级后代码按"事件时间"判定终值新旧——旧记录的采集时刻
///   总是晚于其事件时间，后续真实终值会被误判为过期。全部改写为
///   `ts_seconds/ts_nanos`（CCS 行本来就存事件时间，改写是无操作）。
/// - **补齐 Codex 保守重播身份别名**：v2 时代的原生事件没有 `codex-usage`
///   别名，而已采集文件的指纹命中会让重解析不再发生——文件一旦移动到归档
///   目录就找不到旧事件、重复计量。从库内字段重建该别名（与
///   `UsageEvent::same_source_identity` 同一构造规则）；同身份对应多个事件时
///   无法唯一改绑，保持缺失（这些事件维持既有保守行为）。
const SCHEMA_V3: &str = r"
CREATE TABLE ccs_daily_usage_v3 (
    id INTEGER PRIMARY KEY,
    logical_source TEXT NOT NULL,
    day TEXT NOT NULL,
    source_tz TEXT NOT NULL,
    app TEXT NOT NULL,
    provider_id TEXT NOT NULL DEFAULT '',
    model TEXT NOT NULL DEFAULT '',
    request_model TEXT NOT NULL DEFAULT '',
    pricing_model TEXT NOT NULL DEFAULT '',
    request_count INTEGER NOT NULL,
    input_tokens TEXT NOT NULL,
    output_tokens TEXT NOT NULL,
    cache_write_tokens TEXT NOT NULL,
    cache_read_tokens TEXT NOT NULL,
    input_semantics INTEGER NOT NULL,
    source_cost_usd TEXT,
    import_run_id INTEGER,
    revision INTEGER NOT NULL DEFAULT 1,
    UNIQUE(logical_source, day, app, provider_id, model, request_model, pricing_model)
);
INSERT INTO ccs_daily_usage_v3(logical_source, day, source_tz, app, provider_id, model,
    request_model, pricing_model, request_count, input_tokens, output_tokens,
    cache_write_tokens, cache_read_tokens, input_semantics, source_cost_usd,
    import_run_id, revision)
SELECT logical_source, day, source_tz, app, provider_id, model, request_model, pricing_model,
    request_count, input_tokens, output_tokens, cache_write_tokens, cache_read_tokens,
    input_semantics, source_cost_usd, import_run_id, revision
FROM ccs_daily_usage c
WHERE c.id = (
    SELECT MIN(c2.id) FROM ccs_daily_usage c2
    WHERE c2.logical_source = c.logical_source AND c2.day = c.day AND c2.app = c.app
      AND c2.provider_id = c.provider_id AND c2.model = c.model
      AND c2.request_model = c.request_model AND c2.pricing_model = c.pricing_model
);
DROP TABLE ccs_daily_usage;
ALTER TABLE ccs_daily_usage_v3 RENAME TO ccs_daily_usage;
CREATE INDEX IF NOT EXISTS idx_ccs_daily_day ON ccs_daily_usage(day, app, model);
UPDATE usage_events SET observed_at_seconds = ts_seconds, observed_at_nanos = ts_nanos,
    -- observed_at_utc 与运行期写入同格式（RFC3339，jiff Timestamp Display）；
    -- 亚秒不进 utc 文本（真值保留在 observed_at_nanos），迁移纯 SQL 不做逐行分支。
    observed_at_utc = strftime('%Y-%m-%dT%H:%M:%SZ', ts_seconds, 'unixepoch');
INSERT INTO event_aliases(event_id, app, identity_scheme, identity_value, created_generation)
SELECT e.id, 'codex', 'codex-usage',
       e.session_id || '|' || e.model_raw || '|' || e.input_tokens || '|' || e.output_tokens
         || '|' || e.cache_write_tokens || '|' || e.cache_read_tokens,
       0
FROM usage_events e
WHERE e.app = 'codex'
  AND COALESCE(e.session_id, '') <> ''
  AND e.model_raw <> ''
  AND NOT EXISTS (
      SELECT 1 FROM event_aliases x
      WHERE x.event_id = e.id AND x.identity_scheme = 'codex-usage')
  AND (
      SELECT COUNT(*) FROM usage_events g
      WHERE g.app = 'codex' AND COALESCE(g.session_id, '') <> '' AND g.model_raw <> ''
        AND g.session_id = e.session_id AND g.model_raw = e.model_raw
        AND g.input_tokens = e.input_tokens AND g.output_tokens = e.output_tokens
        AND g.cache_write_tokens = e.cache_write_tokens
        AND g.cache_read_tokens = e.cache_read_tokens
  ) = 1
  AND NOT EXISTS (
      SELECT 1 FROM event_aliases y
      WHERE y.app = 'codex' AND y.identity_scheme = 'codex-usage'
        AND y.identity_value = e.session_id || '|' || e.model_raw || '|' || e.input_tokens
          || '|' || e.output_tokens || '|' || e.cache_write_tokens || '|' || e.cache_read_tokens
  );
";

/// 版本化迁移表：`(目标版本, SQL)`，从 0 起按序执行。
/// v4 数据迁移：合并被旧实现遗留的 **Codex 重复事件**（路径来源键时代的产物）。
///
/// v2 及更早版本的采集身份是"文件路径 + 行序 + 内容指纹"——同一请求的副本
/// （归档移动、后到副本、迁移后重扫）因来源键不同被各自插入，而当时的解析
/// 又不写保守重播身份别名，这些重复行此后无法被任何一次重解析命中。合并
/// 规则与 `dedupe` §3.2 的保守重播规则完全一致：同 `(session, 原始模型, 四桶)`
/// 视为同一次请求（该口径的"同模型同用量独立请求被保守合并"限制已在
/// stats-semantics §3.2 披露，迁移沿用同一限制，不新增猜测）。
///
/// 组内保留一条事实承载行：原生优先（`origin_rank` 高者）、时间最早、行号
/// 最小（与重播规则"保留首条"一致）；其余行的来源证据与别名改挂到保留行后
/// 删除，并为保留行补齐 `codex-usage` 别名——此后的重解析与 CCS 导入命中
/// 同一事件，重复不再增长。可区分的独立请求（不同会话/模型/四桶）不参与
/// 合并，事实一律保留。
const SCHEMA_V4: &str = r"
CREATE TEMP TABLE v4_keeper AS
SELECT id AS keeper_id,
       session_id || '|' || model_raw || '|' || input_tokens || '|' || output_tokens
         || '|' || cache_write_tokens || '|' || cache_read_tokens AS grp
FROM (
    SELECT id, session_id, model_raw, input_tokens, output_tokens,
           cache_write_tokens, cache_read_tokens,
           ROW_NUMBER() OVER (
               PARTITION BY session_id, model_raw, input_tokens, output_tokens,
                            cache_write_tokens, cache_read_tokens
               ORDER BY origin_rank DESC, ts_seconds ASC, ts_nanos ASC, id ASC
           ) AS rn
    FROM usage_events
    WHERE app = 'codex' AND COALESCE(session_id, '') <> '' AND model_raw <> ''
)
WHERE rn = 1;

CREATE TEMP TABLE v4_loser AS
SELECT e.id,
       e.session_id || '|' || e.model_raw || '|' || e.input_tokens || '|' || e.output_tokens
         || '|' || e.cache_write_tokens || '|' || e.cache_read_tokens AS grp
FROM usage_events e
WHERE e.app = 'codex' AND COALESCE(e.session_id, '') <> '' AND e.model_raw <> ''
  AND NOT EXISTS (SELECT 1 FROM v4_keeper k WHERE k.keeper_id = e.id)
  AND EXISTS (
      SELECT 1 FROM usage_events g
      WHERE g.app = 'codex' AND g.id <> e.id
        AND COALESCE(g.session_id, '') = e.session_id AND g.model_raw = e.model_raw
        AND g.input_tokens = e.input_tokens AND g.output_tokens = e.output_tokens
        AND g.cache_write_tokens = e.cache_write_tokens
        AND g.cache_read_tokens = e.cache_read_tokens
  );

UPDATE event_aliases
SET event_id = (SELECT k.keeper_id FROM v4_loser l JOIN v4_keeper k ON k.grp = l.grp
                WHERE l.id = event_aliases.event_id)
WHERE event_id IN (SELECT id FROM v4_loser);

UPDATE event_origins
SET event_id = (SELECT k.keeper_id FROM v4_loser l JOIN v4_keeper k ON k.grp = l.grp
                WHERE l.id = event_origins.event_id)
WHERE event_id IN (SELECT id FROM v4_loser);

DELETE FROM usage_events WHERE id IN (SELECT id FROM v4_loser);

INSERT INTO event_aliases(event_id, app, identity_scheme, identity_value, created_generation)
SELECT k.keeper_id, 'codex', 'codex-usage', k.grp, 0
FROM v4_keeper k
WHERE NOT EXISTS (
      SELECT 1 FROM event_aliases a
      WHERE a.event_id = k.keeper_id AND a.identity_scheme = 'codex-usage')
  AND NOT EXISTS (
      SELECT 1 FROM event_aliases a
      WHERE a.app = 'codex' AND a.identity_scheme = 'codex-usage'
        AND a.identity_value = k.grp);

DROP TABLE v4_loser;
DROP TABLE v4_keeper;
";

/// v6 只补逐文件观察和已签发事件 ID 高水位，不重写已有用量事实。
const SCHEMA_V6: &str = r"
CREATE TABLE IF NOT EXISTS event_file_observations (
    event_id INTEGER NOT NULL REFERENCES usage_events(id),
    app TEXT NOT NULL,
    source_file TEXT NOT NULL,
    event_key TEXT NOT NULL,
    ts_seconds INTEGER NOT NULL,
    ts_nanos INTEGER NOT NULL CHECK (ts_nanos BETWEEN 0 AND 999999999),
    model_raw TEXT NOT NULL,
    model_identity TEXT NOT NULL,
    project_key TEXT,
    session_initial_cwd TEXT,
    event_cwd TEXT,
    input_tokens TEXT NOT NULL,
    output_tokens TEXT NOT NULL,
    cache_write_tokens TEXT NOT NULL,
    cache_read_tokens TEXT NOT NULL,
    cache_write_5m TEXT,
    cache_write_1h TEXT,
    parser_revision INTEGER NOT NULL,
    PRIMARY KEY (event_id, source_file)
);
INSERT INTO history_meta(key, value)
SELECT 'max_event_id', CAST(COALESCE(MAX(id), 0) AS TEXT) FROM usage_events WHERE true
ON CONFLICT(key) DO NOTHING;
";

const MIGRATIONS: &[(i64, &str)] = &[
    (1, SCHEMA_V1),
    (2, SCHEMA_V2),
    (3, SCHEMA_V3),
    (4, SCHEMA_V4),
    // N18 分项加列由 migrate_v5_columns 幂等执行。
    (5, ""),
    (6, SCHEMA_V6),
];

/// v5 幂等迁移：`usage_events` 缺哪个分项列就补哪个。
fn migrate_v5_columns(tx: &Transaction<'_>) -> Result<()> {
    let mut existing = std::collections::HashSet::new();
    let mut stmt = tx.prepare("PRAGMA table_info(usage_events)")?;
    let rows = stmt.query_map([], |r| r.get::<_, String>(1))?;
    for name in rows {
        existing.insert(name?);
    }
    drop(stmt);
    for column in ["cache_write_5m", "cache_write_1h"] {
        if !existing.contains(column) {
            tx.execute(
                &format!("ALTER TABLE usage_events ADD COLUMN {column} TEXT"),
                [],
            )?;
        }
    }
    Ok(())
}

/// 写入优先级：数值越大越可信。原生日志终值优先于 CCS 导入值；同一优先级
/// 内部按观察时间取更晚者（计划 §5.3：与导入顺序无关）。
#[derive(Debug, Clone, Copy, PartialEq, Eq, PartialOrd, Ord)]
pub enum WritePrecedence {
    CcsImport = 0,
    NativeLog = 1,
}

impl WritePrecedence {
    fn rank(self) -> i64 {
        self as i64
    }

    fn from_rank(rank: i64) -> Self {
        if rank >= WritePrecedence::NativeLog.rank() {
            WritePrecedence::NativeLog
        } else {
            WritePrecedence::CcsImport
        }
    }
}

/// 同一请求的一条来源身份（`(app, scheme, value)` 全局唯一）。
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct EventAlias {
    pub app: AgentKind,
    pub scheme: String,
    pub value: String,
}

/// 事件的一条来源证据（同一 `(kind, key)` 只能指向一个事件）。
#[derive(Debug, Clone, PartialEq)]
pub struct EventOrigin {
    pub origin_kind: String,
    pub origin_key: String,
    pub app: AgentKind,
    pub import_run_id: Option<i64>,
    pub parser_revision: i64,
    /// CCS 侧原模型名（保留原值，供口径核对）。
    pub source_model_raw: Option<String>,
    /// CCS 侧计价模型名。
    pub pricing_model: Option<String>,
    /// CCS 来源费用（与 TokenScope 当前费率估算分开保存）。
    pub source_cost_usd: Option<Decimal>,
    /// true = 来源时间只有秒级精度（CCS 请求），不伪造纳秒。
    pub ts_precision_seconds: bool,
}

/// 一次事件写入（合并语义由 [`HistoryDb::write_batch`] 统一实施）。
#[derive(Debug, Clone, PartialEq)]
pub struct EventWrite {
    /// 来源记录主键（原生 = 原生记录身份；CCS = 逻辑来源 + 原始 request_id）。
    pub event_key: String,
    pub app: AgentKind,
    pub ts: Timestamp,
    pub model_raw: String,
    pub model_identity: String,
    pub session_id: Option<String>,
    pub record_id: Option<String>,
    pub project_key: Option<String>,
    pub session_initial_cwd: Option<String>,
    pub event_cwd: Option<String>,
    pub tokens: TokenCounts,
    pub precedence: WritePrecedence,
    /// 本次观察时间（同一优先级下判定终值新旧；不影响展示口径）。
    pub observed_at: Timestamp,
    /// 该请求可证实的身分别名（原生身份 / CCS 兼容解析出的原生身份）。
    pub aliases: Vec<EventAlias>,
    /// 该请求的来源证据（源文件位置 / CCS 来源记录）。
    pub origins: Vec<EventOrigin>,
}

/// 批次写入结果（逐类计数，与计划 §7 H05 的预览/审计口径一致）。
#[derive(Debug, Default, Clone, PartialEq, Eq, Serialize)]
pub struct WriteSummary {
    /// 新插入的事件数。
    pub inserted: u64,
    /// 同一事件的终值更新数。
    pub updated: u64,
    /// 没有当前观察而被显式退选删除的事件数。
    pub deleted: u64,
    /// 内容完全相同、跳过的记录数。
    pub unchanged: u64,
    /// 低优先级来源（CCS）与高优先级来源（原生）冲突、保留原生值的记录数。
    pub conflicts: u64,
    /// 观察时间早于已存终值、保留较新值的记录数。
    pub stale: u64,
    /// 自动插入的新请求中，存在"同时间同用量但身份不足"重叠候选的记录数
    /// （仅供审计：调用方决定是否允许这类导入）。
    pub overlap_candidates: u64,
    /// 因跨会话复制证据而**合并掉的旧事实数**（2026-11-07）：同一请求的多条
    /// 历史重复行合成一条。不是新增消费，也不计入 `inserted`/`updated`。
    pub merged: u64,
    /// 新增的别名行数。
    pub aliases_added: u64,
    /// 新增的来源证据行数。
    pub origins_added: u64,
    /// **本批插入**事件的四桶之和：只给已有事件补来源证据时保持 0
    ///（净新增用量必须按真正新增的事实统计；采用任意精度 BigTokenCounts，永不溢出）。
    pub inserted_tokens: BigTokenCounts,
}

impl WriteSummary {
    /// 本批次插入、改写或删除的用量行数。
    pub fn changed_events(&self) -> u64 {
        self.inserted + self.updated + self.deleted
    }
}

/// 原生采集结果：升级纠正的诊断只存在于本轮，不写入持久计数或查询 DTO。
#[derive(Debug, Default, Clone, PartialEq, Eq)]
pub struct CollectedWriteSummary {
    pub events: WriteSummary,
    pub models_corrected: u64,
    pub ambiguous_models: u64,
}

/// 单条写入在库内的处置分类（预览与提交共用同一判定，见
/// [`HistoryDb::classify_write`]）。
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize)]
#[serde(rename_all = "snake_case")]
pub enum WriteClass {
    /// 库内没有该请求 → 新增。
    Insert,
    /// 同一请求的新终值 → 更新。
    Update,
    /// 内容完全相同 → 跳过。
    Unchanged,
    /// 低优先级来源与已存高优先级终值冲突 → 保留已存值。
    Conflict,
    /// 观察时间早于已存终值 → 保留较新值。
    Stale,
    /// **重叠候选未解决**：来源记录没有可证实身份，但库内存在"同应用、同模型
    /// 等价身份、四桶相同、时间接近"的既有请求。时间与用量相同只是核对线索，
    /// 不能据此宣称是同一次请求——默认按冲突呈现并要求用户显式决定
    ///（计划 §5.3：缺少跨来源身份且存在重叠候选时，预览列为未解决，
    /// 默认不提交含此类冲突的计划）。
    OverlapCandidate,
}

/// 日粒度汇总快照的一条写入（CCS 完整主键 + 来源时区 + 归一化四桶）。
///
/// 与请求明细分表保存：日汇总没有逐请求时间、会话与 cwd，不能伪造成请求
/// 事件，也不能与明细直接相加（计划 §5.3）。
#[derive(Debug, Clone, PartialEq)]
pub struct DailyRollupWrite {
    pub logical_source: String,
    /// CCS 原始统计日（`YYYY-MM-DD`，来源时区下的自然日，不重切时区）。
    pub day: String,
    /// 来源统计时区（CCS 用 `localtime` 生成日键，这里存导入时的本机时区假设）。
    /// **不是身份的一部分**：同一 CCS 库改选时区再次导入更新该假设，不产生
    /// 第二份快照。
    pub source_tz: String,
    pub app: AgentKind,
    pub provider_id: String,
    pub model: String,
    pub request_model: String,
    pub pricing_model: String,
    pub request_count: u64,
    pub tokens: TokenCounts,
    /// 归一化后的输入口径版本（`2` = fresh，与 CCS rollup 写入口径一致）。
    pub input_semantics: i64,
    pub source_cost_usd: Option<Decimal>,
    /// 来源可验证修订；CCS 不提供 → 0（内容不同的同键快照一律计冲突，
    /// 不自动认定"后导入的就是更新版本"）。
    pub revision: i64,
}

/// 同键快照内容冲突时的处置策略。
#[derive(Debug, Clone, Copy, PartialEq, Eq, Default)]
pub enum RollupConflictPolicy {
    /// 默认：保留已存快照，把差异列为冲突交给用户决定。
    #[default]
    KeepExisting,
    /// 用户在本轮预览中明确选择"以来源为准"。
    TakeSource,
}

/// 日汇总批次结果。
#[derive(Debug, Default, Clone, Copy, PartialEq, Eq, Serialize)]
pub struct RollupSummary {
    pub inserted: u64,
    pub unchanged: u64,
    pub replaced: u64,
    pub conflicted: u64,
}

/// 日汇总的库内处置分类（预览与提交共用）。
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize)]
#[serde(rename_all = "snake_case")]
pub enum RollupClass {
    /// 库内没有同键快照。
    New,
    /// 同键内容完全相同。
    Unchanged,
    /// 同键内容不同：来源缺少可验证修订时按冲突呈现，不静默覆盖较新值。
    Conflicting,
}

/// 一次导入批次的审计记录（与数据同事务提交）。
#[derive(Debug, Clone, PartialEq)]
pub struct ImportRunRecord {
    pub logical_source: String,
    pub source_path: String,
    pub source_schema: String,
    pub started_utc: String,
    pub status: String,
    pub detail: Option<String>,
    pub import_revision: i64,
}

/// 导入批次结果。
#[derive(Debug, Clone, PartialEq, Eq, Serialize)]
pub struct ImportOutcome {
    pub run_id: i64,
    pub events: WriteSummary,
    pub rollups: RollupSummary,
}

/// 查询汇总所需的库内事件窄投影（不读取会话/cwd/事件键等宽字段）。
#[derive(Debug, Clone, PartialEq)]
pub(crate) struct SummaryEvent {
    pub id: i64,
    pub app: AgentKind,
    pub ts: Timestamp,
    pub model_raw: String,
    pub model_identity: String,
    pub project_key: Option<String>,
    pub tokens: TokenCounts,
}

/// 库内事件（读取形态）。
#[derive(Debug, Clone, PartialEq)]
pub struct StoredEvent {
    pub id: i64,
    pub event_key: String,
    pub app: AgentKind,
    pub ts: Timestamp,
    pub model_raw: String,
    pub model_identity: String,
    pub identity_revision: i64,
    pub session_id: Option<String>,
    pub record_id: Option<String>,
    pub project_key: Option<String>,
    pub session_initial_cwd: Option<String>,
    pub event_cwd: Option<String>,
    pub tokens: TokenCounts,
    pub precedence: WritePrecedence,
    pub observed_at: Timestamp,
    pub parser_revision: i64,
}

/// 来源文件身份（`(app, root, path)` 唯一）。
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SourceFileKey {
    pub app: AgentKind,
    pub root: String,
    pub path: String,
}

/// 来源文件登记（缺失只更新状态，绝不级联删除用量）。
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SourceFileRecord {
    pub key: SourceFileKey,
    pub fingerprint: String,
    pub size_bytes: u64,
    pub mtime_ms: i64,
    pub context_revision: String,
    pub last_success_utc: Option<String>,
    /// H04：本次文件解析的逐文件统计。指纹命中（本轮未重解析）时由采集层
    /// 沿用上一次写入的值，来源统计因此始终完整可见（与旧缓存的语义一致）。
    pub stats: crate::source::CollectStats,
}

/// Antigravity CLI 一条合法全零终值对当前文件观察的显式退选。
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct EventRetraction {
    /// `antigravity-cli-step` 值。
    pub strong_id: String,
    /// 与正用量观察相同的规范化来源文件键。
    pub source_file: String,
}

/// H07：流式读取的一行轻量索引（不含事件本体，避免整表物化）。
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct RowRef {
    pub id: i64,
    pub ts: Timestamp,
    pub record_id: String,
}

/// 行读取的秒级粗时间窗口（含端点）。精确边界仍由调用方复核；这里只让
/// SQLite 跳过明显在范围外的行，不改变任何统计口径。
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq)]
pub struct RowWindow {
    pub start_secs: Option<i64>,
    pub end_secs: Option<i64>,
}

/// H07：只读快照——独立只读连接 + 显式读事务。
///
/// WAL 模式下，读事务在第一次读取时建立一致视图：采集或导入提交之后，**旧
/// 查询看到的仍是事务开始时的数据**（不静默换页、不混入新数据）；快照被淘汰
/// 或超过闲置期限时随连接一起释放，读事务不再长期阻塞 WAL checkpoint。
/// 连接与写连接分离，因此快照不占用写入方的锁。
pub struct ReadSnapshot {
    /// `rusqlite::Connection` 是 `Send` 但不是 `Sync`：查询会话可能被多个线程
    /// 读取（汇总/分页），因此连接放在互斥量后面——同一时刻一个读者，语义不变。
    conn: std::sync::Mutex<Connection>,
    closed: bool,
}

/// 当前存活的只读快照数（诊断与测试：验证读事务随会话淘汰/超时释放）。
pub fn open_read_snapshot_count() -> usize {
    OPEN_READ_SNAPSHOTS.load(std::sync::atomic::Ordering::Relaxed)
}

static OPEN_READ_SNAPSHOTS: std::sync::atomic::AtomicUsize = std::sync::atomic::AtomicUsize::new(0);

impl std::fmt::Debug for ReadSnapshot {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("ReadSnapshot")
            .field("closed", &self.closed)
            .finish()
    }
}

/// 一批采集写入中的真实纠错意图（只读预扫结果）。
#[derive(Debug, Default)]
struct CorrectionPlan {
    /// 会被合并、升级、转移或改写的既有事实 ID（去重后计"组"）。
    rows: std::collections::HashSet<i64>,
    /// 获准走纠错通道的写入索引；未列入的写入若在事务内触发纠错则整批拒绝。
    writes: std::collections::HashSet<usize>,
}

impl CorrectionPlan {
    fn groups(&self) -> usize {
        self.rows.len()
    }

    fn allows(&self, index: usize) -> bool {
        self.writes.contains(&index)
    }

    fn mark(&mut self, index: usize, ids: impl IntoIterator<Item = i64>) {
        self.rows.extend(ids);
        self.writes.insert(index);
    }
}

impl HistoryDb {
    /// 建立一个只读快照（独立连接，不阻塞写入连接）。
    pub fn read_snapshot(&self) -> Result<ReadSnapshot> {
        let conn = Connection::open_with_flags(
            &self.path,
            rusqlite::OpenFlags::SQLITE_OPEN_READ_ONLY | rusqlite::OpenFlags::SQLITE_OPEN_NO_MUTEX,
        )
        .with_context(|| format!("打开历史库只读快照失败: {}", self.path.display()))?;
        conn.busy_timeout(std::time::Duration::from_millis(5000))?;
        // 显式读事务：视图在第一次读取时固定，之后不再变化（WAL 快照隔离）。
        conn.execute_batch("BEGIN")
            .context("开启历史库只读事务失败")?;
        OPEN_READ_SNAPSHOTS.fetch_add(1, std::sync::atomic::Ordering::Relaxed);
        Ok(ReadSnapshot {
            conn: std::sync::Mutex::new(conn),
            closed: false,
        })
    }
}

impl ReadSnapshot {
    fn lock(&self) -> std::sync::MutexGuard<'_, Connection> {
        self.conn.lock().unwrap_or_else(|e| e.into_inner())
    }

    /// 快照内的用量/身份 generation（冻结视图，不随新提交改变）。
    pub fn generation(&self) -> Result<u64> {
        match self.meta(META_GENERATION)? {
            Some(v) => parse_u64_text(&v, META_GENERATION),
            None => Ok(0),
        }
    }

    fn meta(&self, key: &str) -> Result<Option<String>> {
        Ok(self
            .lock()
            .query_row(
                "SELECT value FROM history_meta WHERE key = ?1",
                params![key],
                |r| r.get::<_, String>(0),
            )
            .optional()?)
    }

    /// 快照内的事件总数（`None` = 全部应用）。
    pub fn event_count(&self, app: Option<AgentKind>) -> Result<u64> {
        let n: i64 = self.lock().query_row(
            "SELECT COUNT(*) FROM usage_events WHERE (?1 IS NULL OR app = ?1)",
            params![app.map(|a| a.as_str())],
            |r| r.get(0),
        )?;
        Ok(n.max(0) as u64)
    }

    /// 日汇总快照（按时间/应用过滤在调用方完成）。
    ///
    /// **统计口径（2026-11-05）**：只返回 Claude Code 的 CCS 日汇总——CCS 在
    /// 本项目的用途是补充 Claude Code 被清理的会话历史；Codex/WorkBuddy 等
    /// 其他应用以 TokenScope 自身采集与已保存的原生历史为准。非 Claude 的
    /// 旧汇总行保留在库中（不删除事实），只是不参与统计。
    pub fn rollups(&self, app: Option<AgentKind>) -> Result<Vec<StoredRollup>> {
        let conn = self.lock();
        let mut stmt = conn.prepare(
            "SELECT c.logical_source, c.day, c.source_tz, c.app, c.provider_id, c.model,
                    c.request_model, c.pricing_model, c.request_count, c.input_tokens,
                    c.output_tokens, c.cache_write_tokens, c.cache_read_tokens,
                    c.input_semantics, c.source_cost_usd,
                    COALESCE(NULLIF(ir.started_utc, ''), ir.committed_utc), ir.import_revision
             FROM ccs_daily_usage c
             LEFT JOIN import_runs ir ON ir.id = c.import_run_id
             WHERE (?1 IS NULL OR c.app = ?1) AND c.app = 'claude-code'
             ORDER BY c.day, c.app, c.model, c.provider_id",
        )?;
        let rows = stmt.query_map(params![app.map(|a| a.as_str())], row_to_stored_rollup)?;
        let mut out = Vec::new();
        for r in rows {
            out.push(r?);
        }
        Ok(out)
    }

    /// **分批**流式遍历行索引（keyset 分页）：每批在**锁内**只取数据，
    /// 回调在**锁外**执行——回调因此可以安全地再次读取本快照（早期实现
    /// 在持锁期间回调，`fetch_events` 会重复获取同一把非重入互斥量而死锁）。
    ///
    /// 2026-11-05：只遍历**参与统计**的事件——非 Claude 的纯 CCS 导入事实
    ///（`origin_rank = 0`）不在此列；事实仍保留在库中（诊断/审计接口可读），
    /// 同一事件一旦有原生来源（`origin_rank = 1`）就照常参与。
    pub fn for_each_row_batch(
        &self,
        app: Option<AgentKind>,
        batch: usize,
        f: &mut dyn FnMut(&[RowRef]) -> Result<()>,
    ) -> Result<()> {
        self.for_each_row_batch_window(app, RowWindow::default(), batch, f)
    }

    /// 带时间窗口的分批行遍历。窗口按 `ts_seconds` 粗过滤（秒级含端点），
    /// 调用方仍用精确时间边界复核；只减少范围外的 SQLite 行，不改变语义。
    pub fn for_each_row_batch_window(
        &self,
        app: Option<AgentKind>,
        window: RowWindow,
        batch: usize,
        f: &mut dyn FnMut(&[RowRef]) -> Result<()>,
    ) -> Result<()> {
        let batch = batch.max(1) as i64;
        let mut after: Option<(i64, i64, i64)> = None;
        loop {
            let rows = {
                let conn = self.lock();
                let mut stmt = conn.prepare(
                    "SELECT id, ts_seconds, ts_nanos, record_id
                     FROM usage_events
                     WHERE (?1 IS NULL OR app = ?1)
                       AND (app = 'claude-code' OR origin_rank >= 1)
                       AND (?2 IS NULL OR ts_seconds >= ?2)
                       AND (?3 IS NULL OR ts_seconds <= ?3)
                       AND (?4 IS NULL OR (ts_seconds, ts_nanos, id) > (?4, ?5, ?6))
                     ORDER BY ts_seconds, ts_nanos, id
                     LIMIT ?7",
                )?;
                let (s, n, i) = match after {
                    Some(v) => (Some(v.0), Some(v.1), Some(v.2)),
                    None => (None, None, None),
                };
                let mapped = stmt.query_map(
                    params![
                        app.map(|a| a.as_str()),
                        window.start_secs,
                        window.end_secs,
                        s,
                        n,
                        i,
                        batch
                    ],
                    |row| {
                        let id: i64 = row.get(0)?;
                        let secs: i64 = row.get(1)?;
                        let nanos: i64 = row.get(2)?;
                        let record_id: Option<String> = row.get(3)?;
                        Ok(RowRef {
                            id,
                            ts: timestamp_from_parts(secs, nanos),
                            record_id: record_id.unwrap_or_default(),
                        })
                    },
                )?;
                let mut out = Vec::new();
                for r in mapped {
                    out.push(r?);
                }
                out
            };
            if rows.is_empty() {
                return Ok(());
            }
            after = rows
                .last()
                .map(|r| (r.ts.as_second(), r.ts.subsec_nanosecond() as i64, r.id));
            f(&rows)?;
        }
    }

    /// **流式**遍历行的轻量索引，顺序固定为 `(ts_seconds, ts_nanos, id)` 升序。
    /// 逐行回调（内部按批读取，锁不跨越回调）。
    pub fn stream_rows(
        &self,
        app: Option<AgentKind>,
        f: &mut dyn FnMut(RowRef) -> Result<()>,
    ) -> Result<()> {
        self.stream_rows_window(app, RowWindow::default(), f)
    }

    /// 带时间窗口的行索引遍历（窗口只作秒级粗过滤，精确边界由调用方复核）。
    pub fn stream_rows_window(
        &self,
        app: Option<AgentKind>,
        window: RowWindow,
        f: &mut dyn FnMut(RowRef) -> Result<()>,
    ) -> Result<()> {
        self.for_each_row_batch_window(app, window, 1024, &mut |rows| {
            for r in rows {
                f(r.clone())?;
            }
            Ok(())
        })
    }

    /// **流式**分批读取事件本体：每批至多 `chunk` 条，内存占用与批大小成正比。
    pub fn for_each_chunk(
        &self,
        app: Option<AgentKind>,
        chunk: usize,
        f: &mut dyn FnMut(&[StoredEvent]) -> Result<()>,
    ) -> Result<()> {
        self.for_each_chunk_window(app, RowWindow::default(), chunk, f)
    }

    /// 带时间窗口的事件本体分批读取（窗口语义同 [`Self::stream_rows_window`]）。
    pub fn for_each_chunk_window(
        &self,
        app: Option<AgentKind>,
        window: RowWindow,
        chunk: usize,
        f: &mut dyn FnMut(&[StoredEvent]) -> Result<()>,
    ) -> Result<()> {
        self.for_each_row_batch_window(app, window, chunk, &mut |rows| {
            let ids: Vec<i64> = rows.iter().map(|r| r.id).collect();
            // 锁已释放：`fetch_events` 在这里取锁不会与行扫描互锁。
            let events = self.fetch_events(&ids)?;
            f(&events)
        })
    }

    /// 汇总/覆盖统计的窄投影分批读取（不读会话、cwd、事件键等宽字段）。
    pub(crate) fn for_each_summary_chunk(
        &self,
        app: Option<AgentKind>,
        chunk: usize,
        f: &mut dyn FnMut(&[SummaryEvent]) -> Result<()>,
    ) -> Result<()> {
        self.for_each_row_batch_window(app, RowWindow::default(), chunk, &mut |rows| {
            let ids: Vec<i64> = rows.iter().map(|r| r.id).collect();
            let events = self.fetch_summary_events(&ids)?;
            f(&events)
        })
    }

    /// 按 id 批量取事件本体（排序按库内 `(ts, id)`，调用方按需重排）。
    pub fn fetch_events(&self, ids: &[i64]) -> Result<Vec<StoredEvent>> {
        if ids.is_empty() {
            return Ok(Vec::new());
        }
        // id 是库内整数主键：拼占位符而不是插值，避免 SQL 注入面。
        let placeholders = std::iter::repeat_n("?", ids.len())
            .collect::<Vec<_>>()
            .join(",");
        let sql = format!(
            "SELECT id, event_key, app, ts_seconds, ts_nanos, model_raw, model_identity,
                    identity_revision, session_id, record_id, project_key,
                    session_initial_cwd, event_cwd, input_tokens, output_tokens,
                    cache_write_tokens, cache_read_tokens, origin_rank, observed_at_seconds,
                    observed_at_nanos, parser_revision, cache_write_5m, cache_write_1h
             FROM usage_events WHERE id IN ({placeholders})"
        );
        let conn = self.lock();
        let mut stmt = conn.prepare(&sql)?;
        let rows = stmt.query_map(rusqlite::params_from_iter(ids.iter()), row_to_stored_event)?;
        let mut out = Vec::with_capacity(ids.len());
        for r in rows {
            out.push(r?);
        }
        Ok(out)
    }

    /// 汇总热路径：只取聚合与计价需要的列（不含事件键、会话、cwd 等宽字段）。
    pub(crate) fn fetch_summary_events(&self, ids: &[i64]) -> Result<Vec<SummaryEvent>> {
        if ids.is_empty() {
            return Ok(Vec::new());
        }
        let placeholders = std::iter::repeat_n("?", ids.len())
            .collect::<Vec<_>>()
            .join(",");
        let sql = format!(
            "SELECT id, app, ts_seconds, ts_nanos, model_raw, model_identity, project_key,
                    input_tokens, output_tokens, cache_write_tokens, cache_read_tokens,
                    cache_write_5m, cache_write_1h
             FROM usage_events WHERE id IN ({placeholders})"
        );
        let conn = self.lock();
        let mut stmt = conn.prepare(&sql)?;
        let rows = stmt.query_map(rusqlite::params_from_iter(ids.iter()), row_to_summary_event)?;
        let mut out = Vec::with_capacity(ids.len());
        for r in rows {
            out.push(r?);
        }
        Ok(out)
    }

    /// 覆盖桶统计：按应用（可选）与等价模型集合读取窄投影，只为确有日汇总
    /// 的模型读取事件；模型集合过大时退回完整窄投影，不改变正确性。
    pub(crate) fn for_each_summary_chunk_for_models(
        &self,
        app: Option<AgentKind>,
        models: &std::collections::HashSet<String>,
        chunk: usize,
        f: &mut dyn FnMut(&[SummaryEvent]) -> Result<()>,
    ) -> Result<()> {
        if models.is_empty() || models.len() > 256 {
            return self.for_each_summary_chunk(app, chunk, f);
        }
        let models: Vec<&str> = models.iter().map(String::as_str).collect();
        let model_placeholders = (0..models.len())
            .map(|i| format!("?{}", i + 2))
            .collect::<Vec<_>>()
            .join(",");
        let after_idx = 2 + models.len();
        let after_next = after_idx + 1;
        let after_last = after_idx + 2;
        let limit_idx = after_idx + 3;
        let sql = format!(
            "SELECT id, app, ts_seconds, ts_nanos, model_raw, model_identity, project_key,
                    input_tokens, output_tokens, cache_write_tokens, cache_read_tokens,
                    cache_write_5m, cache_write_1h
             FROM usage_events
             WHERE (?1 IS NULL OR app = ?1)
               AND (app = 'claude-code' OR origin_rank >= 1)
               AND model_identity IN ({model_placeholders})
               AND (?{after_idx} IS NULL
                    OR (ts_seconds, ts_nanos, id) > (?{after_idx}, ?{after_next}, ?{after_last}))
             ORDER BY ts_seconds, ts_nanos, id
             LIMIT ?{limit_idx}",
        );
        let batch = chunk.max(1) as i64;
        let mut after: Option<(i64, i64, i64)> = None;
        loop {
            let rows = {
                let conn = self.lock();
                let mut stmt = conn.prepare(&sql)?;
                let (s, n, i) = match after {
                    Some(v) => (Some(v.0), Some(v.1), Some(v.2)),
                    None => (None, None, None),
                };
                let mut args: Vec<rusqlite::types::Value> = Vec::with_capacity(limit_idx);
                args.push(
                    app.map(|a| rusqlite::types::Value::Text(a.as_str().to_string()))
                        .unwrap_or(rusqlite::types::Value::Null),
                );
                args.extend(
                    models
                        .iter()
                        .map(|m| rusqlite::types::Value::Text((*m).to_string())),
                );
                args.push(s.map_or(rusqlite::types::Value::Null, |v| {
                    rusqlite::types::Value::Integer(v)
                }));
                args.push(n.map_or(rusqlite::types::Value::Null, |v| {
                    rusqlite::types::Value::Integer(v)
                }));
                args.push(i.map_or(rusqlite::types::Value::Null, |v| {
                    rusqlite::types::Value::Integer(v)
                }));
                args.push(rusqlite::types::Value::Integer(batch));
                let mapped =
                    stmt.query_map(rusqlite::params_from_iter(args), row_to_summary_event)?;
                let mut out = Vec::new();
                for r in mapped {
                    out.push(r?);
                }
                out
            };
            if rows.is_empty() {
                return Ok(());
            }
            after = rows
                .last()
                .map(|r| (r.ts.as_second(), r.ts.subsec_nanosecond() as i64, r.id));
            f(&rows)?;
        }
    }
    /// v0.9.4：快照内事件的去重结构身份键集合（按应用，可见性与覆盖桶扫描
    /// 同一过滤）。用于扩展覆盖桶的 SQL 收窄集合——渠道别名归一后，不同
    /// 写法的原生明细也能命中汇总桶。走 `idx_usage_model_time` 前导列。
    pub(crate) fn distinct_model_identities(
        &self,
        app: Option<AgentKind>,
    ) -> Result<std::collections::HashSet<String>> {
        let conn = self.lock();
        let mut stmt = conn.prepare(
            "SELECT DISTINCT model_identity FROM usage_events
             WHERE (?1 IS NULL OR app = ?1)
               AND (app = 'claude-code' OR origin_rank >= 1)",
        )?;
        let rows = stmt.query_map(rusqlite::params![app.map(|a| a.as_str())], |r| {
            r.get::<_, String>(0)
        })?;
        let mut out = std::collections::HashSet::new();
        for r in rows {
            out.insert(r?);
        }
        Ok(out)
    }

    pub fn close(&mut self) {
        if self.closed {
            return;
        }
        self.closed = true;
        OPEN_READ_SNAPSHOTS.fetch_sub(1, std::sync::atomic::Ordering::Relaxed);
        // 只读事务用 ROLLBACK 结束：不产生写入，也不留下未提交状态。
        if let Err(e) = self.lock().execute_batch("ROLLBACK") {
            log::debug!("历史库只读快照结束事务失败（连接即将释放）: {e}");
        }
    }

    pub fn is_closed(&self) -> bool {
        self.closed
    }
}

impl Drop for ReadSnapshot {
    fn drop(&mut self) {
        self.close();
    }
}

/// 来源文件读取形态。
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct StoredSourceFile {
    pub key: SourceFileKey,
    pub fingerprint: String,
    pub size_bytes: u64,
    pub mtime_ms: i64,
    pub context_revision: String,
    pub state: String,
    pub last_seen_utc: Option<String>,
    pub last_success_utc: Option<String>,
    pub observations: u64,
    pub stats: crate::source::CollectStats,
}

/// H06：日汇总快照的读取形态（只有日粒度，没有逐请求时间/会话/cwd）。
#[derive(Debug, Clone, PartialEq)]
pub struct StoredRollup {
    pub logical_source: String,
    /// CCS 原始统计日（来源时区的自然日，不重切时区）。
    pub day: String,
    pub source_tz: String,
    pub app: AgentKind,
    pub provider_id: String,
    pub model: String,
    pub request_model: String,
    pub pricing_model: String,
    pub request_count: u64,
    pub tokens: TokenCounts,
    pub input_semantics: i64,
    pub source_cost_usd: Option<Decimal>,
    /// 该快照的**来源建立时刻**：`import_runs.started_utc`，即打开来源库、
    /// 建立一致读快照**之前**捕获的时刻（`CcsSource::open`）；缺该值时回退
    /// 提交时刻。`None` = 旧数据未关联导入批次。
    ///
    /// 2026-11-05（第三轮）：覆盖判定以它为边界——不晚于它的明细视为可能已含于
    /// 汇总（信任 CCS 汇总口径），更晚的请求按明细计入。此前用预览读完数据之后
    /// 才生成的 `generated_at` 当边界，会把"快照建立之后、预览结束之前"到达的
    /// 请求静默排除；同桶多行时取**最早**的该时刻（见 `report` 的桶级判定）。
    pub import_at: Option<jiff::Timestamp>,
    /// 该批次的时间是否可当作覆盖边界（`import_runs.import_revision >= 2`）。
    ///
    /// 2026-11-05（第四轮）：v0.7.0 及更早的批次把 `started_utc` 写成"预览读取
    /// 完成之后"的时间，与新版"快照建立时刻的下界"语义不同，而两者都可能是
    /// `import_revision = 1` 之前的历史值——无法事后区分，因此旧记录一律视为
    /// **边界不可确认**：不拿它做覆盖判定（不猜造历史），改按整桶信任口径统计
    /// 并如实披露。
    pub boundary_known: bool,
}

/// TokenScope 数据目录下的历史库路径（`~/.tokenscope/history.db`）。
pub fn history_file_path() -> Result<PathBuf> {
    Ok(crate::report::data_dir()?.join("history.db"))
}

// 迁移路径的检查点轨迹（仅测试）：验证「备份完成后仍会迁移」与「迁移
// 事务使用固定锁等待值」，不改变生产行为。
#[cfg(test)]
thread_local! {
    static MIGRATE_TRACE: std::cell::RefCell<Vec<String>> =
        const { std::cell::RefCell::new(Vec::new()) };
}

#[cfg(test)]
fn trace(msg: String) {
    MIGRATE_TRACE.with(|t| t.borrow_mut().push(msg));
}

#[cfg(test)]
fn take_trace() -> Vec<String> {
    MIGRATE_TRACE.with(|t| std::mem::take(&mut *t.borrow_mut()))
}

/// 迁移失败 + 数据位置说明。
///
/// 两个约束同时成立：
/// - `Display` 自带完整原因（"执行 v1 迁移失败: ...（历史库文件保留在 X，可
///   重试；不执行删表重建）"）——调用方只用单层 `to_string()` 也必须看到未知
///   版本 / SQL 失败，不得被位置说明压成一句无信息量的话；
/// - `source` 保留原始类型化错误链——打开层重试要按 `rusqlite::Error` 类型
///   判定瞬态错误，不能用 `anyhow!("{:#}")` 把类型字符串化。
#[derive(Debug)]
struct MigrateFailure {
    detail: String,
    source: anyhow::Error,
}

impl std::fmt::Display for MigrateFailure {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(f, "{}", self.detail)
    }
}

impl std::error::Error for MigrateFailure {
    fn source(&self) -> Option<&(dyn std::error::Error + 'static)> {
        Some(&*self.source)
    }
}

/// 打开/创建历史库（含版本迁移）。未知的更高版本一律报错且保留文件。
#[derive(Debug)]
pub struct HistoryDb {
    conn: Connection,
    path: PathBuf,
}

impl HistoryDb {
    /// 并发首次初始化：另一个连接可能正在同一新建库上做 WAL 切换/迁移，
    /// 本连接会拿到 SQLITE_READONLY（2026-10-19 探针：30 轮里 11 轮失败，
    /// 9 次在 v1 迁移的 execute_batch、2 次在 WAL 切换；预建库后并发打开、
    /// 保持连接存活的并发打开、串行打开三组对照均 30/30 通过）。
    ///
    /// 这类错误**不能靠同一连接重试**：探针实测同一连接内重试 migrate
    /// 20 次仍失败（连接级 journal 状态与库头不一致），重新打开连接才恢复。
    /// 因此在这里重试整个打开序列（每次新建连接）；绝对 deadline 只在本层
    /// 创建一次，只约束失败后的下一次重试，不中断成功的打开或迁移。
    pub fn open(path: &Path) -> Result<Self> {
        Self::open_with_clock(path, &crate::retry::RealClock)
    }

    /// 生产打开序列（时钟可注入：生产用 [`crate::retry::RealClock`]；测试用
    /// 步进假时钟模拟「两个预算检查点之间发生真实 I/O（备份）消耗」，从而
    /// 覆盖 `open → open_once → migrate` 的**生产接线**）。
    fn open_with_clock(path: &Path, clock: &dyn crate::retry::Clock) -> Result<Self> {
        #[cfg(feature = "acceptance")]
        crate::acceptance::record_path("history_open", path, serde_json::json!({}))?;
        let deadline =
            crate::retry::Deadline::new(clock, crate::retry::CONCURRENT_INIT_RETRY_BUDGET);
        crate::retry::retry_until(
            &deadline,
            clock,
            crate::retry::CONCURRENT_INIT_RETRY_BACKOFF,
            || Self::open_once(path, &deadline, clock),
        )
    }

    fn open_once(
        path: &Path,
        deadline: &crate::retry::Deadline,
        clock: &dyn crate::retry::Clock,
    ) -> Result<Self> {
        if let Some(dir) = path.parent()
            && !dir.as_os_str().is_empty()
        {
            std::fs::create_dir_all(dir)
                .with_context(|| format!("创建历史库目录失败: {}", dir.display()))?;
        }
        let conn = Connection::open(path)
            .with_context(|| format!("打开历史库失败: {}", path.display()))?;
        // WAL 切换需要短暂独占，且 SQLite 不为该切换调用 busy handler；
        // **每次尝试内部**都恢复固定 busy_timeout，再在同一个
        // 绝对 deadline 内小步重试（内层不重算预算）。并发**首次**初始化时
        // 另一连接可能正在切换 WAL，本连接会拿到 SQLITE_READONLY
        //（2026-10-19 探针：2/30 轮），与 DatabaseBusy 同一判定。
        crate::retry::retry_until(
            deadline,
            clock,
            crate::retry::CONCURRENT_INIT_RETRY_BACKOFF,
            || {
                crate::retry::apply_busy_timeout(&conn, HISTORY_BUSY_TIMEOUT)?;
                Ok(conn.pragma_update(None, "journal_mode", "WAL")?)
            },
        )
        .context("设置历史库 WAL 日志模式失败")?;
        conn.pragma_update(None, "foreign_keys", "ON")
            .context("启用历史库外键约束失败")?;
        // 持久事实存储：提交即落盘（WAL + FULL），不因崩溃丢已确认的用量。
        conn.pragma_update(None, "synchronous", "FULL")
            .context("设置历史库同步级别失败")?;
        let db = Self {
            conn,
            path: path.to_path_buf(),
        };
        // 2026-11-05：迁移段必须**进程内串行**——多路查询并发首次打开同一个
        // 旧库时，两路会同时读到旧版本并各自尝试备份；`VACUUM INTO` 的目标
        // 已存在时第二次会失败（真实升级验收里表现为 query_begin 打开失败，
        // 汇总因此永远不出现）。锁只覆盖"读版本 + 备份 + 迁移"，最新库的
        // 打开只多一次空锁。
        {
            static MIGRATE_LOCK: std::sync::OnceLock<std::sync::Mutex<()>> =
                std::sync::OnceLock::new();
            let lock = MIGRATE_LOCK.get_or_init(|| std::sync::Mutex::new(()));
            let _guard = lock.lock().unwrap_or_else(|e| e.into_inner());
            // 迁移失败：Display 带出完整原因与保留位置，source 保留类型化错误链
            //（打开层重试按类型判定瞬态错误，不得字符串化）。
            db.migrate().map_err(|e| {
                anyhow::Error::new(MigrateFailure {
                    detail: format!(
                        "{:#}（历史库文件保留在 {}，可重试；不执行删表重建）",
                        e,
                        path.display()
                    ),
                    source: e,
                })
            })?;
        }
        crate::retry::apply_busy_timeout(&db.conn, HISTORY_BUSY_TIMEOUT)?;
        Ok(db)
    }

    pub fn path(&self) -> &Path {
        &self.path
    }

    /// 当前库结构版本（`PRAGMA user_version`）。
    pub fn schema_version(&self) -> Result<i64> {
        Ok(self
            .conn
            .pragma_query_value(None, "user_version", |r| r.get::<_, i64>(0))?)
    }

    /// 版本迁移：**先备份**（SQLite 在线备份语义的 `VACUUM INTO`，生成可直接
    /// 打开的完整副本），再在事务内按序执行迁移，失败整体回滚并保留原库。
    ///
    /// 备份只在实际发生升级（`0 < 现有版本 < 当前版本`）时生成，且已存在则
    /// 不覆盖——用户总能在 TokenScope 数据目录里找到升级前的可恢复副本
    ///（计划 §6：变更前通过 SQLite 备份 API 在 TokenScope 目录生成可恢复备份）。
    ///
    /// 读版本、备份和迁移事务使用固定锁等待值。备份与 DDL 耗时不受
    /// 重试截止时间限制；只有瞬态失败后的重试需要检查该截止时间。
    fn migrate(&self) -> Result<()> {
        // 读版本前恢复常驻锁等待值。
        crate::retry::apply_busy_timeout(&self.conn, HISTORY_BUSY_TIMEOUT)?;
        let current = self.schema_version()?;
        if current > HISTORY_SCHEMA_VERSION {
            bail!(
                "历史库结构版本 {current} 高于本程序支持的 {HISTORY_SCHEMA_VERSION}；\
                 保留文件不作修改，请升级 TokenScope 后再打开"
            );
        }
        // 最新结构且必要元信息完整时只读返回，不争抢业务写锁。
        if current == HISTORY_SCHEMA_VERSION {
            let present: i64 = self.conn.query_row(
                "SELECT COUNT(*) FROM history_meta WHERE key IN (?1, ?2, ?3, ?4, ?5)",
                params![
                    META_GENERATION,
                    META_PARSER_REVISION,
                    META_IDENTITY_REVISION,
                    META_CREATED_UTC,
                    META_MAX_EVENT_ID,
                ],
                |row| row.get(0),
            )?;
            if present == 5 {
                return Ok(());
            }
        }
        if current > 0 && current < HISTORY_SCHEMA_VERSION {
            // 升级前先落可恢复备份（失败即中止本次升级，结构不变）。
            crate::retry::apply_busy_timeout(&self.conn, HISTORY_BUSY_TIMEOUT)?;
            self.backup_before_upgrade(current)?;
            #[cfg(test)]
            trace("backup_done".to_string());
        }
        // 建立迁移事务（BEGIN IMMEDIATE 等写锁）前恢复常驻锁等待值。
        let _tx_busy = crate::retry::apply_busy_timeout(&self.conn, HISTORY_BUSY_TIMEOUT)?;
        #[cfg(test)]
        trace(format!("tx_busy_ms={}", _tx_busy.as_millis()));
        let tx = Transaction::new_unchecked(&self.conn, TransactionBehavior::Immediate)?;
        for (version, sql) in MIGRATIONS {
            if *version > current {
                if *version == 5 {
                    migrate_v5_columns(&tx).with_context(|| format!("执行 v{version} 迁移失败"))?;
                } else {
                    if *version == 4 {
                        preserve_event_id_high_water(&tx)?;
                    }
                    tx.execute_batch(sql)
                        .with_context(|| format!("执行 v{version} 迁移失败"))?;
                }
                tx.pragma_update(None, "user_version", *version)?;
                log::info!("历史库迁移：v{current} → v{version}");
            }
        }
        // 元信息补齐（已存在的值一律保留：迁移不重置 generation 等计数）。
        let now = Timestamp::now().to_string();
        for (key, value) in [
            (META_GENERATION, "0".to_string()),
            (META_PARSER_REVISION, PARSER_REVISION.to_string()),
            (META_IDENTITY_REVISION, IDENTITY_REVISION.to_string()),
            (META_CREATED_UTC, now),
        ] {
            tx.execute(
                "INSERT INTO history_meta(key, value) VALUES(?1, ?2)
                 ON CONFLICT(key) DO NOTHING",
                params![key, value],
            )?;
        }
        preserve_event_id_high_water(&tx)?;
        tx.commit()?;
        Ok(())
    }

    /// 升级前备份：`VACUUM INTO` 生成完整的、可直接打开的 SQLite 副本
    ///（等价于 SQLite 在线备份 API），落在历史库同目录。
    ///
    /// 已存在同名备份时不覆盖（升级重试不产生多份），失败即中止升级——
    /// 宁可这次不升级，也不在没有可恢复副本的情况下改结构。
    ///
    /// 2026-11-05：已存在的同名文件**必须校验为可用的同版本副本**才跳过；
    /// 并发打开时另一路可能刚好写完备份，`VACUUM INTO` 会报"目标已存在"，
    /// 此时校验通过就沿用它（不再让整个查询失败）。
    fn backup_before_upgrade(&self, from_version: i64) -> Result<()> {
        let target = self
            .path
            .with_extension(format!("db.backup-v{from_version}"));
        if target.exists() {
            if Self::backup_usable(&target, from_version) {
                log::info!("升级前备份已存在，跳过：{}", target.display());
                return Ok(());
            }
            bail!(
                "升级前备份目标已存在但不是可用的 v{from_version} 副本：{}；\
                 请移走该文件后重试（不覆盖、也不在没有备份的情况下改结构）",
                target.display()
            );
        }
        // VACUUM INTO 的路径参数不能用占位符，需内联；单引号按 SQL 规则转义。
        let escaped = target.display().to_string().replace('\'', "''");
        match self.conn.execute_batch(&format!("VACUUM INTO '{escaped}'")) {
            Ok(()) => {
                log::info!(
                    "历史库升级前备份完成：v{from_version} → {}",
                    target.display()
                );
                Ok(())
            }
            Err(e) => {
                // 并发窗口：另一路在本连接检查之后创建了备份。校验通过就沿用。
                if Self::backup_usable(&target, from_version) {
                    log::warn!(
                        "升级前备份由并发打开完成，沿用现有副本：{}（{e}）",
                        target.display()
                    );
                    return Ok(());
                }
                Err(e).with_context(|| format!("升级前备份失败（目标 {}）", target.display()))
            }
        }
    }

    /// 目标文件是否已是**可用的**同版本备份（只读打开 + 能读 schema）。
    fn backup_usable(target: &Path, from_version: i64) -> bool {
        let Ok(conn) = Connection::open_with_flags(
            target,
            rusqlite::OpenFlags::SQLITE_OPEN_READ_ONLY | rusqlite::OpenFlags::SQLITE_OPEN_NO_MUTEX,
        ) else {
            return false;
        };
        let Ok(version) = conn.pragma_query_value(None, "user_version", |r| r.get::<_, i64>(0))
        else {
            return false;
        };
        version == from_version
            && conn
                .query_row("SELECT COUNT(*) FROM sqlite_master", [], |r| {
                    r.get::<_, i64>(0)
                })
                .is_ok()
    }

    /// 读取元信息值。
    pub fn meta(&self, key: &str) -> Result<Option<String>> {
        Ok(self
            .conn
            .query_row(
                "SELECT value FROM history_meta WHERE key = ?1",
                params![key],
                |r| r.get::<_, String>(0),
            )
            .optional()?)
    }

    /// 写入（或覆盖）元信息值。
    pub fn set_meta(&self, key: &str, value: &str) -> Result<()> {
        self.conn.execute(
            "INSERT INTO history_meta(key, value) VALUES(?1, ?2)
             ON CONFLICT(key) DO UPDATE SET value = excluded.value",
            params![key, value],
        )?;
        Ok(())
    }

    /// 用量/身份 generation：只有用量与影响查询的身份数据变化才递增。
    pub fn generation(&self) -> Result<u64> {
        match self.meta(META_GENERATION)? {
            Some(v) => parse_u64_text(&v, META_GENERATION),
            None => Ok(0),
        }
    }

    /// H03：遗留缓存迁移标记是否已完成。
    pub fn legacy_cache_migrated(&self) -> Result<bool> {
        Ok(self.meta(META_LEGACY_MIGRATION)?.as_deref() == Some("done"))
    }

    /// H03：标记遗留缓存迁移完成（一次性，由调用方在整批提交后写入）。
    pub fn mark_legacy_cache_migrated(&self) -> Result<()> {
        self.set_meta(META_LEGACY_MIGRATION, "done")
    }

    /// 批次写入（可带一次性标记，**同一事务**提交）。
    ///
    /// 遗留缓存迁移用：全部事件与「已迁移」标记必须原子——中途失败时库内保持
    /// 事务前状态，不留半迁移；标记与数据同时可见，也不会出现"标记已写但数据
    /// 没落库"。
    pub fn write_batch_with_marker(
        &self,
        batch: &[EventWrite],
        marker_key: Option<&str>,
    ) -> Result<WriteSummary> {
        let tx = Transaction::new_unchecked(&self.conn, TransactionBehavior::Immediate)?;
        let generation = self.generation_in_tx(&tx)?;
        let (summary, changed) = write_events_in_tx(&tx, batch, generation, false)?;
        if let Some(key) = marker_key {
            set_meta_in_tx(&tx, key, "done")?;
        }
        if changed {
            bump_generation(&tx)?;
        }
        tx.commit()?;
        Ok(summary)
    }

    /// 事务内 generation 读取（写事务内校验用：防止"预览后、提交前"的窗口）。
    fn generation_in_tx(&self, tx: &Transaction<'_>) -> Result<u64> {
        let value: Option<String> = tx
            .query_row(
                "SELECT value FROM history_meta WHERE key = ?1",
                params![META_GENERATION],
                |r| r.get(0),
            )
            .optional()?;
        match value {
            Some(v) => parse_u64_text(&v, META_GENERATION),
            None => Ok(0),
        }
    }

    /// 单条写入是否合法（采集侧预检用）：不合法的事件应跳过并计诊断，
    /// **不能**让整批写入因一条坏记录失败（否则一条坏行会让全部采集不回账）。
    pub fn can_write(&self, w: &EventWrite) -> Result<bool> {
        match validate_write(w) {
            Ok(()) => Ok(true),
            Err(e) => {
                log::debug!("写入预检拒绝：{e}");
                Ok(false)
            }
        }
    }

    /// 批次写入：在**一个写事务**内按已存在的来源键/原生身份别名合并事件。
    ///
    /// 顺序无关性：同一请求的原生值与 CCS 值无论谁先写，最终都保留原生终值
    ///（优先级比较，不做逐桶相加、不做逐桶取最大值拼新请求）。完全相同的
    /// 重复写入不改变任何行，也不递增 generation。
    pub fn write_batch(&self, batch: &[EventWrite]) -> Result<WriteSummary> {
        if batch.is_empty() {
            return Ok(WriteSummary::default());
        }
        let tx = Transaction::new_unchecked(&self.conn, TransactionBehavior::Immediate)?;
        let generation = self.generation()?;
        let (summary, changed) = write_events_in_tx(&tx, batch, generation, false)?;
        if changed {
            bump_generation(&tx)?;
        }
        tx.commit()?;
        Ok(summary)
    }

    /// 采集专用的升级例外：仅纠正唯一旧原生 Codex 事实的模型归属。
    /// CCS 预演/导入仍调用原写入内核，不进入这条候选匹配路径。
    ///
    /// 2026-11-07：跨会话复制证据可能把库内**已有的**多条重复事实连成一组。
    /// 合并会改变历史事实，因此本入口在开启事务前先判定本轮是否需要纠错，
    /// 需要时先生成一份可恢复备份（`VACUUM INTO`），再在同一事务内合并；
    /// 没有备份就不合并（事务内明确报错、整批回滚）。
    pub fn write_collected_batch(&self, batch: &[EventWrite]) -> Result<CollectedWriteSummary> {
        self.write_collected_batch_with_retractions(batch, &[], &[])
    }

    /// 采集成功文件的事实、显式退选与指纹是一个不可分割的提交。
    pub fn write_collected_batch_with_retractions(
        &self,
        batch: &[EventWrite],
        retractions: &[EventRetraction],
        registrations: &[SourceFileRecord],
    ) -> Result<CollectedWriteSummary> {
        let mut result = CollectedWriteSummary::default();
        if batch.is_empty() && retractions.is_empty() && registrations.is_empty() {
            return Ok(result);
        }
        let antigravity = pending_antigravity_changes(batch, retractions)?;
        let corrections = self.pending_corrections(batch)?;
        let correction_backup = if corrections.groups() > 0 {
            let backup = self.backup_before_correction()?;
            log::info!(
                "计划纠错：本轮将改写 {} 组旧事实；纠错前备份：{}",
                corrections.groups(),
                backup.display()
            );
            Some(backup)
        } else {
            None
        };
        let tx = Transaction::new_unchecked(&self.conn, TransactionBehavior::Immediate)?;
        let generation = self.generation_in_tx(&tx)?;
        let mut changed = false;
        for (index, write) in batch.iter().enumerate() {
            if write.app == AgentKind::AntigravityCli {
                continue;
            }
            let allow_correction = corrections.allows(index);
            validate_write(write)?;
            let mut protected_replay = None;
            let native_codex =
                write.app == AgentKind::Codex && write.precedence == WritePrecedence::NativeLog;
            // Codex 强响应升级（携带镜像来源键）：绕过模型纠正候选路径——
            // 旧事实由镜像键精确命中后走 merge_event 原行升级。
            if native_codex && write.record_id.is_some() {
                let (summary, wrote) = write_events_in_tx(
                    &tx,
                    std::slice::from_ref(write),
                    generation,
                    allow_correction,
                )?;
                result
                    .events
                    .inserted_tokens
                    .add_big(&summary.inserted_tokens);
                result.events.inserted += summary.inserted;
                result.events.updated += summary.updated;
                result.events.unchanged += summary.unchanged;
                result.events.conflicts += summary.conflicts;
                result.events.stale += summary.stale;
                result.events.overlap_candidates += summary.overlap_candidates;
                result.events.merged += summary.merged;
                result.events.aliases_added += summary.aliases_added;
                result.events.origins_added += summary.origins_added;
                changed |= wrote;
                continue;
            }
            if native_codex {
                let existing = lookup_event(&tx, write)?;
                match existing.as_ref() {
                    Some(existing)
                        if existing.precedence == WritePrecedence::NativeLog
                            && existing.parser_revision == PARSER_REVISION
                            && existing.model_raw != write.model_raw
                            && same_fact_except_model(existing, write) =>
                    {
                        // 旧别名仍指向纠正后的事实；模型单项重播不得撤销升级纠正。
                        let mut replay = write.clone();
                        replay.model_raw = existing.model_raw.clone();
                        replay.model_identity = existing.model_identity.clone();
                        protected_replay = Some(replay);
                    }
                    _ if write.session_id.as_deref().is_some_and(|id| !id.is_empty()) => {
                        let candidates = old_codex_model_candidates(&tx, write)?;
                        if candidates.len() > 1 {
                            result.ambiguous_models += 1;
                            continue;
                        }
                        if let Some(id) = candidates.first() {
                            if existing.as_ref().is_some_and(|event| event.id != *id) {
                                // 同一行可已持有双别名；只有另一行占用身份才是冲突。
                                bail!("身份冲突：Codex 新模型身份与旧模型候选分别指向不同事实");
                            }
                            // lookup 可先命中主键；纠正不登记新证据，但不能吞掉来源冲突。
                            for origin in &write.origins {
                                if origin.origin_key.is_empty() {
                                    bail!("来源记录键不得为空（{}）", origin.origin_kind);
                                }
                                let owner: Option<i64> = tx
                                    .query_row(
                                        "SELECT event_id FROM event_origins
                                         WHERE origin_kind=?1 AND origin_key=?2",
                                        params![origin.origin_kind, origin.origin_key],
                                        |row| row.get(0),
                                    )
                                    .optional()?;
                                if owner.is_some_and(|owner| owner != *id) {
                                    bail!("来源记录冲突：Codex 模型纠正的来源已指向另一事实");
                                }
                            }
                            tx.execute(
                                "UPDATE usage_events SET model_raw=?2, model_identity=?3,
                                    parser_revision=?4 WHERE id=?1",
                                params![id, write.model_raw, write.model_identity, PARSER_REVISION],
                            )?;
                            // 原行和原证据保持；只追加新模型别名，旧别名不删除。
                            for alias in &write.aliases {
                                if alias.scheme.is_empty() || alias.value.is_empty() {
                                    bail!("别名不得为空（scheme/value）");
                                }
                                let added = tx.execute(
                                    "INSERT INTO event_aliases(event_id, app, identity_scheme,
                                         identity_value, created_generation) VALUES(?1,?2,?3,?4,?5)
                                     ON CONFLICT(app, identity_scheme, identity_value) DO NOTHING",
                                    params![
                                        id,
                                        alias.app.as_str(),
                                        alias.scheme,
                                        alias.value,
                                        generation as i64
                                    ],
                                )?;
                                let owner: i64 = tx.query_row(
                                    "SELECT event_id FROM event_aliases WHERE app=?1
                                         AND identity_scheme=?2 AND identity_value=?3",
                                    params![alias.app.as_str(), alias.scheme, alias.value],
                                    |row| row.get(0),
                                )?;
                                if owner != *id {
                                    bail!("模型纠正别名已绑定其他事件，不能改绑");
                                }
                                result.events.aliases_added += added as u64;
                            }
                            result.models_corrected += 1;
                            result.events.updated += 1;
                            changed = true;
                            continue;
                        }
                    }
                    _ => {}
                }
            }
            let write = protected_replay.as_ref().unwrap_or(write);
            let (summary, wrote) = write_events_in_tx(
                &tx,
                std::slice::from_ref(write),
                generation,
                allow_correction,
            )?;
            // 分项复用原内核，批次累计采用任意精度 BigTokenCounts，永不溢出。
            result
                .events
                .inserted_tokens
                .add_big(&summary.inserted_tokens);
            result.events.inserted += summary.inserted;
            result.events.updated += summary.updated;
            result.events.unchanged += summary.unchanged;
            result.events.conflicts += summary.conflicts;
            result.events.stale += summary.stale;
            result.events.overlap_candidates += summary.overlap_candidates;
            result.events.merged += summary.merged;
            result.events.aliases_added += summary.aliases_added;
            result.events.origins_added += summary.origins_added;
            changed |= wrote;
        }
        changed |= apply_antigravity_changes(&tx, antigravity, generation, &mut result.events)?;
        if changed {
            bump_generation(&tx)?;
        }
        Self::touch_collected_files_in_tx(&tx, registrations)?;
        tx.commit()?;
        if let Some(backup) = correction_backup {
            log::info!(
                "已完成纠错：本轮改写 {} 组旧事实；纠错前备份：{}",
                corrections.groups(),
                backup.display()
            );
        }
        Ok(result)
    }

    /// 本轮采集是否包含真实纠错意图，以及每一条写入是否获准走纠错通道。
    ///
    /// 判定与事务内使用同一组事实：普通强身份重放（同一 `record_id` 的已有
    /// 强事实）不算纠错；只有旧表示升级、多事实合并、镜像/别名/来源转移才
    /// 需要纠错前备份。`writes` 为按索引获准的写入子集——一条写入需要备份
    /// 不会顺带放开同批其它写入的纠错通道。
    fn pending_corrections(&self, batch: &[EventWrite]) -> Result<CorrectionPlan> {
        let mut plan = CorrectionPlan::default();
        let hits: Vec<LookupHits> = batch
            .iter()
            .map(|write| {
                if write.app == AgentKind::AntigravityCli {
                    Ok(LookupHits::default())
                } else {
                    lookup_hits(&self.conn, write)
                }
            })
            .collect::<Result<_>>()?;
        // 批内依赖：前面的强响应升级会把弱行改成强事实，后面的弱 count-only
        // 即使预扫时仍看见弱归属，事务内也会遇到"已升级"的所有者。先收集本批
        // 会被升级的既有行，弱写入据此保守地要求纠错通道。
        let mut upgraded_rows: std::collections::HashSet<i64> = std::collections::HashSet::new();
        for (write, hits) in batch.iter().zip(&hits) {
            if write.app != AgentKind::Codex || write.record_id.is_none() {
                continue;
            }
            for id in &hits.ids {
                let record: Option<String> = self
                    .conn
                    .query_row(
                        "SELECT record_id FROM usage_events WHERE id = ?1",
                        params![id],
                        |row| row.get(0),
                    )
                    .optional()?
                    .flatten();
                if record.as_deref() != write.record_id.as_deref() {
                    upgraded_rows.insert(*id);
                }
            }
        }
        for (index, (write, hits)) in batch.iter().zip(&hits).enumerate() {
            if copy_alias_value(write).is_some() && hits.ids.len() > 1 {
                plan.mark(index, hits.ids.iter().copied());
                continue;
            }
            if write.app != AgentKind::Codex {
                continue;
            }
            if write.record_id.is_some() {
                // 强响应命中已有行：只有同 record_id 的强事实是普通重放。
                // 弱行（旧解析表示）或另一个强响应的行都意味着升级/转移。
                let mut affected = Vec::new();
                for id in &hits.ids {
                    let record: Option<String> = self
                        .conn
                        .query_row(
                            "SELECT record_id FROM usage_events WHERE id = ?1",
                            params![id],
                            |row| row.get(0),
                        )
                        .optional()?
                        .flatten();
                    if record.as_deref() != write.record_id.as_deref() {
                        affected.push(*id);
                    }
                }
                if !affected.is_empty() {
                    plan.mark(index, affected);
                }
            } else {
                // 弱 count-only：来源/弱别名仍指向已升级的强事实时，本次写入
                // 会把证据转移到新的独立弱事实——真实纠错，必须先备份。
                let mut affected = Vec::new();
                for origin in &write.origins {
                    if let Some(id) = origin_owner(&self.conn, origin)?
                        && (upgraded_rows.contains(&id)
                            || !identity_hit_allowed(&self.conn, true, id)?)
                    {
                        affected.push(id);
                    }
                }
                for alias in &write.aliases {
                    if let Some(id) = alias_owner(&self.conn, alias)?
                        && (upgraded_rows.contains(&id)
                            || !identity_hit_allowed(&self.conn, true, id)?)
                    {
                        affected.push(id);
                    }
                }
                if !affected.is_empty() {
                    plan.mark(index, affected);
                }
            }
        }
        Ok(plan)
    }

    /// 事实纠错前的可恢复备份（`VACUUM INTO` 独立文件）。
    ///
    /// 与升级备份分开命名：升级备份是"改结构前"的快照，不能冒充"改事实前"
    /// 的快照。每次实际发生纠错各生成一份，文件名带 UTC 时间戳；不覆盖既有
    /// 文件，也不建立自动清理机制（与升级备份同一取舍）。
    fn backup_before_correction(&self) -> Result<PathBuf> {
        let stamp = Timestamp::now().strftime("%Y%m%dT%H%M%SZ").to_string();
        for attempt in 0..100u32 {
            let suffix = if attempt == 0 {
                String::new()
            } else {
                format!("-{attempt}")
            };
            let target = self
                .path
                .with_extension(format!("db.correction-backup-{stamp}{suffix}"));
            if target.exists() {
                continue;
            }
            let escaped = target.display().to_string().replace('\'', "''");
            self.conn
                .execute_batch(&format!("VACUUM INTO '{escaped}'"))
                .with_context(|| {
                    format!("跨会话去重纠错前备份失败（目标 {}）", target.display())
                })?;
            return Ok(target);
        }
        bail!("跨会话去重纠错前备份失败：同秒内备份文件名已用尽")
    }

    /// 单条写入在库内的处置分类（**预览与提交共用同一判定**，因此预览数字
    /// 与提交结果不会分叉）。只读，不改变库内容。
    pub fn classify_write(&self, w: &EventWrite) -> Result<WriteClass> {
        validate_write(w)?;
        match lookup_event(&self.conn, w)? {
            None => match self.overlap_candidate(w)? {
                // 无身份但有重叠候选：不宣称"就是同一次请求"，按未解决呈现。
                Some(_) if w.aliases.is_empty() => Ok(WriteClass::OverlapCandidate),
                _ => Ok(WriteClass::Insert),
            },
            Some(existing) => Ok(classify_against(&existing, w)),
        }
    }

    /// **批感知**分类（预览用）：按提交顺序逐条判定，判定与提交路径
    /// （[`write_events_in_tx`]）完全同构——
    ///
    /// - 同一事实只有**一份**模拟终值：身份（来源键 / 来源记录 / 别名）只
    ///   映射到事实 ID，经任一身份命中的都是同一份状态；Update 统一前进，
    ///   Unchanged / Conflict / Stale 保持（R01：早期实现按身份各存副本，
    ///   同一事实经不同身份看新旧不一致，预览与提交分叉）；
    /// - **所有**处置类别都登记本条携带的来源记录与别名（提交路径对每一
    ///   类都补记；R01 反例 3：Unchanged 行的新别名必须让后续只携带该别名
    ///   的写入命中同一事实，而不是误报新增）；事件键只在 Insert 时登记
    ///   （行的 event_key 列仅插入时写入，替代键不持久化）；
    /// - 别名在批内或库内已绑定**其他事实**时按提交同口径整批失败；
    /// - `OverlapCandidate` 不记账（是否按新增导入由用户决定）。
    pub fn classify_batch(&self, writes: &[EventWrite]) -> Result<Vec<WriteClass>> {
        let mut sim = BatchSim::new();
        let mut out = Vec::with_capacity(writes.len());
        for w in writes {
            validate_write(w)?;
            let found = sim.resolve(&self.conn, w)?;
            let (class, fact) = match found {
                None => match self.overlap_candidate(w)? {
                    Some(_) if w.aliases.is_empty() => (WriteClass::OverlapCandidate, None),
                    _ => (WriteClass::Insert, None),
                },
                Some(fid) => (classify_against(sim.state(fid), w), Some(fid)),
            };
            match class {
                WriteClass::OverlapCandidate => {}
                WriteClass::Insert => {
                    let fid = sim.insert_fact(w);
                    sim.register(&self.conn, w, fid, true)?;
                }
                _ => {
                    let fid = fact.expect("命中事实必须已登记");
                    if class == WriteClass::Update {
                        sim.apply_update(fid, w);
                    }
                    // 非 Insert 类别不持久化本条的事件键（行列只在插入时写入，
                    // 替代键不得凭空成为后续写入的命中身份——R01 反例 2）。
                    sim.register(&self.conn, w, fid, false)?;
                }
            }
            out.push(class);
        }
        Ok(out)
    }

    /// 重叠候选检测（只读）：库内是否存在同应用、同模型等价身份、四桶相同、
    /// 时间接近的既有请求。仅用于把"身份不足 + 存在重叠"的来源记录标为未解决。
    ///
    /// 时间窗按秒比较（CCS 只到秒，且导入与原生采集的时间戳可能相差数秒到
    /// 数分钟）；窗口内命中即视为候选，不做合并。
    pub fn overlap_candidate(&self, w: &EventWrite) -> Result<Option<StoredEvent>> {
        match lookup_overlap_candidate(&self.conn, w)? {
            Some(id) => load_event(&self.conn, id),
            None => Ok(None),
        }
    }

    /// 日汇总快照在库内的处置分类（只读）。
    ///
    /// 身份 = CCS 完整主键（**不含** `source_tz`——那是导入时记录的统计时区
    /// 假设，不是数据身份；否则同一 CCS 库改选时区再次导入会把同一份汇总
    /// 变成两条、重复累计）。内容比较同样不含时区：仅时区不同 = 同一份
    /// 用量快照，按未变化计（提交时仅修订时区元数据）。
    pub fn classify_rollup(&self, r: &DailyRollupWrite) -> Result<RollupClass> {
        Ok(match lookup_rollup_snapshot(&self.conn, r)? {
            None => RollupClass::New,
            Some(existing) => {
                let marker = existing.legacy_cost_marker(&self.conn, r)?;
                if existing.same_usage(r)
                    && existing.compare_cost(r, marker.as_ref()) != RollupCostMatch::Different
                {
                    RollupClass::Unchanged
                } else {
                    RollupClass::Conflicting
                }
            }
        })
    }

    /// 导入批次的净新增用量（读审计行；提交时按**本批插入**的事件写入，支持任意精度）。
    pub fn import_run_net_tokens(&self, run_id: i64) -> Result<BigTokenCounts> {
        let (i, o, cw, cr): (String, String, String, String) = self.conn.query_row(
            "SELECT net_input_tokens, net_output_tokens, net_cache_write_tokens,
                    net_cache_read_tokens FROM import_runs WHERE id = ?1",
            params![run_id],
            |r| Ok((r.get(0)?, r.get(1)?, r.get(2)?, r.get(3)?)),
        )?;
        Ok(BigTokenCounts {
            input: parse_big_text(&i, "net_input_tokens")?,
            output: parse_big_text(&o, "net_output_tokens")?,
            cache_write: parse_big_text(&cw, "net_cache_write_tokens")?,
            cache_read: parse_big_text(&cr, "net_cache_read_tokens")?,
            cache_write_5m: BigUint::ZERO,
            cache_write_1h: BigUint::ZERO,
            cache_write_split_known: false,
        })
    }

    /// H05：CCS 导入的一个批次——事件、日汇总快照与导入审计**在同一事务**内
    /// 提交（计划 §5.1：批次与数据同事务，崩溃或失败整体回滚）。
    ///
    /// `expected_generation` 在**事务内**校验（不是提交前）：预览之后、提交
    /// 之前发生的任何采集/导入都会让 generation 变化，此时整批拒绝并要求
    /// 重新预览——避免拿过期预览去插入重复请求（计划不变量 12）。
    pub fn apply_import_batch(
        &self,
        writes: &[EventWrite],
        rollups: &[DailyRollupWrite],
        policy: RollupConflictPolicy,
        run: &ImportRunRecord,
        expected_generation: Option<u64>,
    ) -> Result<ImportOutcome> {
        let tx = Transaction::new_unchecked(&self.conn, TransactionBehavior::Immediate)?;
        let generation = self.generation_in_tx(&tx)?;
        if let Some(expected) = expected_generation
            && expected != generation
        {
            bail!(
                "历史库在本次预览之后发生了变化（generation {expected} → {generation}），\
                 请重新预览后再提交"
            );
        }
        // 先落批次行拿到 id：来源证据要记录"这批用量来自哪次导入"。
        let run_id = insert_import_run(&tx, run)?;
        let mut writes = writes.to_vec();
        for w in &mut writes {
            for o in &mut w.origins {
                if o.import_run_id.is_none() {
                    o.import_run_id = Some(run_id);
                }
            }
        }
        let (write_summary, events_changed) = write_events_in_tx(&tx, &writes, generation, false)?;
        let (rollup_summary, rollups_changed) = write_rollups_in_tx(&tx, rollups, policy, run_id)?;
        let changed = events_changed || rollups_changed;
        // 净新增 = **本批插入**事件的四桶之和（只补来源证据的记录不计）。
        // 完全相同的重复导入：不新增用量、不重复来源、不递增 generation，
        // 但审计批次照常登记（计划 §3：可以记录审计结果）。
        finish_import_run(
            &tx,
            run_id,
            &write_summary.inserted_tokens,
            &write_summary,
            &rollup_summary,
        )?;
        if changed {
            bump_generation(&tx)?;
        }
        tx.commit()?;
        Ok(ImportOutcome {
            run_id,
            events: write_summary,
            rollups: rollup_summary,
        })
    }

    /// 事件总数。
    pub fn event_count(&self) -> Result<u64> {
        self.count("usage_events")
    }

    /// 某个应用的事件数（来源统计用；计数查询，不物化事件）。
    pub fn event_count_of(&self, app: AgentKind) -> Result<u64> {
        let n: i64 = self.conn.query_row(
            "SELECT COUNT(*) FROM usage_events WHERE app = ?1",
            params![app.as_str()],
            |r| r.get(0),
        )?;
        Ok(n.max(0) as u64)
    }

    /// 别名行数。
    pub fn alias_count(&self) -> Result<u64> {
        self.count("event_aliases")
    }

    /// 来源证据行数。
    pub fn origin_count(&self) -> Result<u64> {
        self.count("event_origins")
    }

    /// 来源文件登记数。
    pub fn source_file_count(&self) -> Result<u64> {
        self.count("source_files")
    }

    /// 日汇总快照行数（诊断与测试）。
    pub fn rollup_count(&self) -> Result<u64> {
        self.count("ccs_daily_usage")
    }

    /// 日汇总快照的请求数合计（诊断与冲突核对）。
    pub fn rollup_request_count(&self) -> Result<u64> {
        let n: i64 = self.conn.query_row(
            "SELECT COALESCE(SUM(request_count), 0) FROM ccs_daily_usage",
            [],
            |r| r.get(0),
        )?;
        Ok(n.max(0) as u64)
    }

    /// H06：读取日汇总快照（`None` = 全部应用）。
    ///
    /// 返回的是**已去重的来源快照**：CCS 已清理的请求明细在 TokenScope 仍可查，
    /// 而日汇总只提供总量；查询侧据此在 `(日, 应用, 等价模型, 来源时区)` 桶上
    /// 做三向来源选择（见 `report::select_rollup_contributions` 与 §5.1）。
    pub fn daily_rollups(&self, app: Option<AgentKind>) -> Result<Vec<StoredRollup>> {
        let mut stmt = self.conn.prepare(
            "SELECT c.logical_source, c.day, c.source_tz, c.app, c.provider_id, c.model,
                    c.request_model, c.pricing_model, c.request_count, c.input_tokens,
                    c.output_tokens, c.cache_write_tokens, c.cache_read_tokens,
                    c.input_semantics, c.source_cost_usd,
                    COALESCE(NULLIF(ir.started_utc, ''), ir.committed_utc), ir.import_revision
             FROM ccs_daily_usage c
             LEFT JOIN import_runs ir ON ir.id = c.import_run_id
             WHERE (?1 IS NULL OR c.app = ?1) AND c.app = 'claude-code'
             ORDER BY c.day, c.app, c.model, c.provider_id",
        )?;
        let rows = stmt.query_map(params![app.map(|a| a.as_str())], row_to_stored_rollup)?;
        let mut out = Vec::new();
        for r in rows {
            out.push(r?);
        }
        Ok(out)
    }

    fn count(&self, table: &str) -> Result<u64> {
        let n: i64 = self
            .conn
            .query_row(&format!("SELECT COUNT(*) FROM {table}"), [], |r| r.get(0))?;
        Ok(n.max(0) as u64)
    }

    /// 全部事件（按 `(ts_seconds, ts_nanos, id)` 稳定排序）。
    pub fn stored_events(&self) -> Result<Vec<StoredEvent>> {
        self.stored_events_filtered(None)
    }

    /// H04：按应用读取事件（`None` = 全部应用）——采集提交后回填查询输入。
    ///
    /// 返回的是**库内全部事实**，与"本轮哪些文件被重新解析"无关：来源文件
    /// 已删除、来源已停用、指纹被重置都不会让已保存的用量消失（计划不变量 3）。
    pub fn stored_events_filtered(&self, app: Option<AgentKind>) -> Result<Vec<StoredEvent>> {
        let mut stmt = self.conn.prepare(
            "SELECT id, event_key, app, ts_seconds, ts_nanos, model_raw, model_identity,
                    identity_revision, session_id, record_id, project_key,
                    session_initial_cwd, event_cwd, input_tokens, output_tokens,
                    cache_write_tokens, cache_read_tokens, origin_rank, observed_at_seconds,
                    observed_at_nanos, parser_revision, cache_write_5m, cache_write_1h
             FROM usage_events
             WHERE (?1 IS NULL OR app = ?1)
             ORDER BY ts_seconds, ts_nanos, id",
        )?;
        let rows = stmt.query_map(params![app.map(|a| a.as_str())], row_to_stored_event)?;
        let mut out = Vec::new();
        for r in rows {
            out.push(r?);
        }
        Ok(out)
    }

    /// H04：重扫日志——重置采集指纹（下次采集按新文件重新解析），
    /// **不**清 `usage_events`／`event_aliases`／`event_origins`／`ccs_daily_usage`
    /// （历史删除不是缓存操作）。返回清掉的来源登记行数。
    pub fn reset_fingerprints(&self) -> Result<u64> {
        let n = self.conn.execute("DELETE FROM source_files", [])?;
        Ok(n as u64)
    }

    /// 四桶合计：**流式读取 + Rust 任意精度累加**（不把全表拉进内存，也不让
    /// SQLite 隐式转 REAL）；单条事件受 `u64` 约束，聚合累计永不溢出。
    pub fn totals(&self) -> Result<BigTokenCounts> {
        self.totals_filtered(None)
    }

    /// 按应用过滤的四桶合计（`None` = 全部应用）。
    pub fn totals_filtered(&self, app: Option<AgentKind>) -> Result<BigTokenCounts> {
        let sql = "SELECT input_tokens, output_tokens, cache_write_tokens, cache_read_tokens
                   FROM usage_events WHERE (?1 IS NULL OR app = ?1)";
        let mut stmt = self.conn.prepare(sql)?;
        let rows = stmt.query_map(params![app.map(|a| a.as_str())], |r| {
            Ok((
                r.get::<_, String>(0)?,
                r.get::<_, String>(1)?,
                r.get::<_, String>(2)?,
                r.get::<_, String>(3)?,
            ))
        })?;
        let mut acc = BigTokenCounts::default();
        for row in rows {
            let (i, o, cw, cr) = row?;
            let counts = TokenCounts {
                input: parse_u64_text(&i, "input_tokens")?,
                output: parse_u64_text(&o, "output_tokens")?,
                cache_write: parse_u64_text(&cw, "cache_write_tokens")?,
                cache_read: parse_u64_text(&cr, "cache_read_tokens")?,
                cache_write_5m: 0,
                cache_write_1h: 0,
                cache_write_split_known: false,
            };
            acc.add_counts(&counts);
        }
        Ok(acc)
    }

    /// 登记来源文件指纹（幂等；重新出现时把状态改回 present）。
    pub fn touch_source_file(&self, rec: &SourceFileRecord) -> Result<()> {
        Self::touch_source_file_on(&self.conn, rec)
    }

    fn touch_source_file_in_tx(tx: &Transaction<'_>, rec: &SourceFileRecord) -> Result<()> {
        Self::touch_source_file_on(tx, rec)
    }

    fn touch_collected_files_in_tx(
        tx: &Transaction<'_>,
        registrations: &[SourceFileRecord],
    ) -> Result<()> {
        let app = AgentKind::AntigravityCli;
        let mut roots: BTreeSet<String> = registrations
            .iter()
            .filter(|rec| rec.key.app == app)
            .map(|rec| rec.key.root.clone())
            .collect();
        if !roots.is_empty() {
            // 缓存仍按根保存解析上下文，但观察按物理文件保存。根候选只读一次，
            // 后续按 (app, root, path) 主键定位，避免每份转写扫描整张登记表。
            let mut stmt = tx.prepare("SELECT DISTINCT root FROM source_files WHERE app = ?1")?;
            for root in stmt.query_map([app.as_str()], |row| row.get::<_, String>(0))? {
                roots.insert(root?);
            }
        }
        let mut invalidate = if roots.len() > 1 {
            Some(tx.prepare_cached(
                "UPDATE source_files SET fingerprint = ''
                 WHERE app = ?1 AND root = ?2 AND path = ?3 AND fingerprint <> ''
                   AND (fingerprint <> ?4 OR context_revision <> ?5)",
            )?)
        } else {
            None
        };
        for rec in registrations {
            Self::touch_source_file_in_tx(tx, rec)?;
            if rec.key.app == app
                && let Some(stmt) = invalidate.as_mut()
            {
                // 当前稳定观察（包括全零退选）取代同文件先前观察。其他根仅在
                // 字节指纹和冻结上下文均一致时仍能命中；不删除路径登记或历史。
                for root in roots.iter().filter(|root| **root != rec.key.root) {
                    stmt.execute(params![
                        app.as_str(),
                        root,
                        rec.key.path,
                        rec.fingerprint,
                        rec.context_revision,
                    ])?;
                }
            }
        }
        Ok(())
    }

    fn touch_source_file_on(conn: &Connection, rec: &SourceFileRecord) -> Result<()> {
        let now = Timestamp::now().to_string();
        conn.execute(
            "INSERT INTO source_files(app, root, path, fingerprint, size_bytes, mtime_ms,
                                      context_revision, state, last_seen_utc, last_success_utc,
                                      observations, lines_seen, bad_lines, skipped_sidechain,
                                      skipped_synthetic, skipped_zero_usage, skipped_no_model,
                                      ignored_token_usage_record, parsed_events)
             VALUES(?1, ?2, ?3, ?4, ?5, ?6, ?7, 'present', ?8, ?9, 1, ?10, ?11, ?12, ?13, ?14,
                    ?15, ?16, ?17)
             ON CONFLICT(app, root, path) DO UPDATE SET
                fingerprint = excluded.fingerprint,
                size_bytes = excluded.size_bytes,
                mtime_ms = excluded.mtime_ms,
                context_revision = excluded.context_revision,
                state = 'present',
                last_seen_utc = excluded.last_seen_utc,
                last_success_utc = COALESCE(excluded.last_success_utc, source_files.last_success_utc),
                observations = source_files.observations + 1,
                lines_seen = excluded.lines_seen,
                bad_lines = excluded.bad_lines,
                skipped_sidechain = excluded.skipped_sidechain,
                skipped_synthetic = excluded.skipped_synthetic,
                skipped_zero_usage = excluded.skipped_zero_usage,
                skipped_no_model = excluded.skipped_no_model,
                ignored_token_usage_record = excluded.ignored_token_usage_record,
                parsed_events = excluded.parsed_events",
            params![
                rec.key.app.as_str(),
                rec.key.root,
                rec.key.path,
                rec.fingerprint,
                rec.size_bytes as i64,
                rec.mtime_ms,
                rec.context_revision,
                now,
                rec.last_success_utc,
                rec.stats.lines_seen as i64,
                rec.stats.bad_lines as i64,
                rec.stats.skipped_sidechain as i64,
                rec.stats.skipped_synthetic as i64,
                rec.stats.skipped_zero_usage as i64,
                rec.stats.skipped_no_model as i64,
                rec.stats.ignored_token_usage_record as i64,
                rec.stats.events as i64,
            ],
        )?;
        Ok(())
    }

    /// 标记来源文件缺失：**只更新状态**，已保存用量不受影响（计划不变量 3）。
    pub fn mark_sources_missing(&self, keys: &[SourceFileKey]) -> Result<u64> {
        let now = Timestamp::now().to_string();
        let mut n = 0u64;
        for key in keys {
            n += self.conn.execute(
                "UPDATE source_files SET state = 'missing', last_seen_utc = ?4
                 WHERE app = ?1 AND root = ?2 AND path = ?3",
                params![key.app.as_str(), key.root, key.path, now],
            )? as u64;
        }
        Ok(n)
    }

    /// 登记为"采集失败/不可读"（保留原指纹，便于下轮重试）。
    pub fn mark_source_unreadable(&self, key: &SourceFileKey, diagnostic: &str) -> Result<bool> {
        let n = self.conn.execute(
            "UPDATE source_files SET state = 'unreadable', diagnostic = ?4
             WHERE app = ?1 AND root = ?2 AND path = ?3",
            params![key.app.as_str(), key.root, key.path, diagnostic],
        )?;
        Ok(n > 0)
    }

    /// 来源文件登记列表（按应用与路径排序）。
    pub fn source_files(&self) -> Result<Vec<StoredSourceFile>> {
        let mut stmt = self.conn.prepare(
            "SELECT app, root, path, fingerprint, size_bytes, mtime_ms, context_revision,
                    state, last_seen_utc, last_success_utc, observations, lines_seen,
                    bad_lines, skipped_sidechain, skipped_synthetic, skipped_zero_usage,
                    skipped_no_model, ignored_token_usage_record, parsed_events
             FROM source_files ORDER BY app, root, path",
        )?;
        let rows = stmt.query_map([], |r| {
            let raw_app: String = r.get(0)?;
            let app = parse_agent(&raw_app).map_err(|e| conversion_error(0, e))?;
            Ok(StoredSourceFile {
                key: SourceFileKey {
                    app,
                    root: r.get(1)?,
                    path: r.get(2)?,
                },
                fingerprint: r.get(3)?,
                size_bytes: r.get::<_, i64>(4)?.max(0) as u64,
                mtime_ms: r.get(5)?,
                context_revision: r.get(6)?,
                state: r.get(7)?,
                last_seen_utc: r.get(8)?,
                last_success_utc: r.get(9)?,
                observations: r.get::<_, i64>(10)?.max(0) as u64,
                stats: crate::source::CollectStats {
                    lines_seen: r.get::<_, i64>(11)?.max(0) as u64,
                    bad_lines: r.get::<_, i64>(12)?.max(0) as u64,
                    skipped_sidechain: r.get::<_, i64>(13)?.max(0) as u64,
                    skipped_synthetic: r.get::<_, i64>(14)?.max(0) as u64,
                    skipped_zero_usage: r.get::<_, i64>(15)?.max(0) as u64,
                    skipped_no_model: r.get::<_, i64>(16)?.max(0) as u64,
                    ignored_token_usage_record: r.get::<_, i64>(17)?.max(0) as u64,
                    events: r.get::<_, i64>(18)?.max(0) as u64,
                    ..crate::source::CollectStats::default()
                },
            })
        })?;
        let mut out = Vec::new();
        for r in rows {
            out.push(r?);
        }
        Ok(out)
    }

    /// 库内表名（诊断与迁移验证用）。
    #[doc(hidden)]
    pub fn table_names(&self) -> Result<Vec<String>> {
        let mut stmt = self
            .conn
            .prepare("SELECT name FROM sqlite_master WHERE type = 'table' ORDER BY name")?;
        let rows = stmt.query_map([], |r| r.get::<_, String>(0))?;
        let mut out = Vec::new();
        for r in rows {
            out.push(r?);
        }
        Ok(out)
    }
}

/// H03：遗留缓存迁移结果（一次性）。
#[derive(Debug, Default, Clone, Copy, PartialEq, Eq, Serialize)]
pub struct LegacyMigrationReport {
    /// 读到的旧缓存文件数。
    pub files: u64,
    /// 读到的旧缓存事件行数。
    pub events_seen: u64,
    pub inserted: u64,
    pub updated: u64,
    pub unchanged: u64,
    pub conflicts: u64,
    pub stale: u64,
    /// 字段不合法（时间戳不可解析、token 越界等）而**未**迁入的行数。
    pub rejected: u64,
}

/// H03：把遗留 `cache.db` 里已缓存的原生用量一次性迁入历史库。
///
/// 顺序要求（计划 §6）：必须在**任何** `Cache::open` 的版本重建/purge 之前
/// 执行——本函数只以只读方式读取旧库，不打开、不重建、不清理它。
///
/// - 逐条只迁**合法**字段：时间戳不可解析、token 越界或桶组合不可表示的行
///   计 `rejected` 跳过，一条坏行不得毁掉整批迁移；
/// - 事件身份 = 旧缓存行位置（`(app, path, 行序)`），原生身份（Claude 的
///   `(session_id, message.id)`）另作别名登记：重扫同一文件时命中同一事件，
///   不产生重复用量；
/// - 迁移**不读源日志**：源文件已被清理时旧缓存里的用量照样保留；
/// - **整批原子**：全部写入与一次性标记在**同一个写事务**里提交——中途失败
///   （例如第 501 条写入报错）时库内保持事务前状态，绝不留下"前 500 条已提交"
///   的半迁移；失败不写标记，可用同一份旧库原样重试。
pub fn migrate_legacy_cache(
    history: &HistoryDb,
    legacy_cache: &Path,
) -> Result<Option<LegacyMigrationReport>> {
    if history.legacy_cache_migrated()? {
        return Ok(None);
    }
    if !legacy_cache.exists() {
        // 没有旧缓存可迁：直接标记完成，避免每次启动都尝试打开。
        history.mark_legacy_cache_migrated()?;
        return Ok(Some(LegacyMigrationReport::default()));
    }
    let files = crate::cache::read_legacy_cache(legacy_cache)?;
    let mut report = LegacyMigrationReport {
        files: files.len() as u64,
        ..Default::default()
    };
    let mut batch: Vec<EventWrite> = Vec::new();
    for file in &files {
        // N03：读取阶段拒绝的负数字段行计入诊断（负值不伪装成合法零值）。
        report.rejected += file.rejected;
        for (idx, ev) in file.events.iter().enumerate() {
            report.events_seen += 1;
            match legacy_event_write(file, idx, ev) {
                Ok(w) => batch.push(w),
                Err(e) => {
                    report.rejected += 1;
                    log::debug!("遗留缓存迁移跳过一条事件（{} / {}）：{e}", file.path, idx);
                }
            }
        }
    }
    // 整批一个事务 + 标记同事务提交：失败整体回滚（计划 §6 的事务前状态）。
    let summary = history.write_batch_with_marker(&batch, Some(META_LEGACY_MIGRATION))?;
    report.inserted = summary.inserted;
    report.updated = summary.updated;
    report.unchanged = summary.unchanged;
    report.conflicts = summary.conflicts;
    report.stale = summary.stale;
    log::info!(
        "遗留缓存迁移完成：文件 {}，事件行 {}，新增 {}，更新 {}，已存在 {}，冲突 {}，拒绝 {}",
        report.files,
        report.events_seen,
        report.inserted,
        report.updated,
        report.unchanged,
        report.conflicts,
        report.rejected
    );
    Ok(Some(report))
}

/// 单条遗留缓存事件的迁移形态（字段不合法即拒绝该条，不猜测）。
fn legacy_event_write(
    file: &crate::cache::LegacyCacheFile,
    idx: usize,
    ev: &crate::cache::LegacyEvent,
) -> Result<EventWrite> {
    let ts: Timestamp = ev
        .ts
        .parse()
        .map_err(|e| anyhow!("时间戳不可解析（{:?}）: {e}", ev.ts))?;
    if ev.model.trim().is_empty() {
        bail!("模型名为空");
    }
    let tokens = TokenCounts {
        input: ev.input,
        output: ev.output,
        cache_write: ev.cache_write,
        cache_read: ev.cache_read,
        // 缓存 v12 起携带分项；旧缓存（或旧行）没有 → 分项未知。
        cache_write_5m: ev.cache_write_5m,
        cache_write_1h: ev.cache_write_1h,
        cache_write_split_known: ev.cache_write_split_known,
    };
    let total = tokens
        .input
        .checked_add(tokens.output)
        .and_then(|v| v.checked_add(tokens.cache_write))
        .and_then(|v| v.checked_add(tokens.cache_read))
        .ok_or_else(|| anyhow!("四桶合计超出可表示范围"))?;
    let _ = total;
    // 桶值已在读取期受检为非负（N03）：四桶合计通过即蕴含 prompt 基数
    //（非缓存输入 + 缓存写 + 缓存读）不溢出，无需重复校验。
    // 旧缓存里的行序（v11+）优先；更早版本没有该列，用行位置兜底。
    let position = if ev.line > 0 { ev.line } else { idx as u64 };
    // 身份别名：迁移过来的行必须能与"迁移后重扫"命中同一事件，否则同一请求
    // 会被计两次（Claude 用可证实身份，Codex 用与全局去重一致的保守重播身份）。
    let identity_event = crate::model::UsageEvent {
        ts,
        agent: file.app,
        model: ev.model.clone(),
        session_id: ev.session_id.clone(),
        project: ev.project.clone(),
        session_initial_cwd: ev.session_initial_cwd.clone(),
        event_cwd: ev.event_cwd.clone(),
        record_id: ev.record_id.clone(),
        claude_copy: None,
        codex_legacy_origin: None,
        codex_response: None,
        line: 0,
        source_path: String::new(),
        input_tokens: ev.input,
        output_tokens: ev.output,
        cache_write_tokens: ev.cache_write,
        cache_read_tokens: ev.cache_read,
        cache_write_5m: 0,
        cache_write_1h: 0,
        cache_write_split_known: false,
    };
    let mut aliases = Vec::new();
    if let Some((scheme, value)) = identity_event.same_source_identity() {
        aliases.push(EventAlias {
            app: file.app,
            scheme: scheme.to_string(),
            value,
        });
    }
    Ok(EventWrite {
        event_key: format!(
            "legacy-cache|{}|{}|{position}",
            file.app.as_str(),
            file.path
        ),
        app: file.app,
        ts,
        model_raw: ev.model.clone(),
        model_identity: crate::model_identity::ModelIdentity::parse(&ev.model).identity_key(),
        session_id: non_empty(&ev.session_id),
        record_id: non_empty(&ev.record_id),
        project_key: non_empty(&ev.project),
        session_initial_cwd: ev.session_initial_cwd.clone(),
        event_cwd: ev.event_cwd.clone(),
        tokens,
        // 旧缓存保存的是已经解析过的原生用量，优先级与原生日志一致；
        // 观察时间取事件时间，重扫得到同一终值时按内容相等跳过。
        precedence: WritePrecedence::NativeLog,
        observed_at: ts,
        aliases,
        origins: vec![EventOrigin {
            origin_kind: ORIGIN_KIND_LEGACY_CACHE.to_string(),
            origin_key: format!(
                "legacy-cache|{}|{}|{position}",
                file.app.as_str(),
                file.path
            ),
            app: file.app,
            import_run_id: None,
            // 旧缓存的解析版本未知（可能早于版本号机制），记 0 = 遗留。
            parser_revision: 0,
            source_model_raw: None,
            pricing_model: None,
            source_cost_usd: None,
            ts_precision_seconds: false,
        }],
    })
}

fn non_empty(s: &str) -> Option<String> {
    if s.is_empty() {
        None
    } else {
        Some(s.to_string())
    }
}

/// 批次写入的**事务内**内核：写入事件、别名与来源证据，并回填统计。
/// 返回 `(统计, 是否改变了任何行)`；是否递增 generation 与提交由调用方决定。
///
/// `allow_correction`：本次事务是否已具备"纠错前可恢复备份"。跨会话复制证据
/// 连接多条历史重复事实时要在同一事务内合并；没有备份就不合并（明确报错、
/// 整批回滚），绝不静默改事实。
fn write_events_in_tx(
    tx: &Transaction<'_>,
    batch: &[EventWrite],
    generation: u64,
    allow_correction: bool,
) -> Result<(WriteSummary, bool)> {
    let mut summary = WriteSummary::default();
    let mut changed = false;
    for write in batch {
        validate_write(write)?;
        let hits = lookup_hits(tx, write)?;
        let event_id = if hits.ids.is_empty() {
            // 身份不足（无别名）且库内有重叠候选时记录审计计数：调用方
            // 可能在用户确认后按"新增"导入，这条计数让结果可核查。
            if write.aliases.is_empty() && lookup_overlap_candidate(tx, write)?.is_some() {
                summary.overlap_candidates += 1;
            }
            let id = insert_event(tx, write)?;
            summary.inserted += 1;
            summary.inserted_tokens.add_counts(&write.tokens);
            changed = true;
            id
        } else if hits.ids.len() == 1 {
            let existing = load_event(tx, hits.ids[0])?
                .ok_or_else(|| anyhow!("事件 {} 在命中后消失", hits.ids[0]))?;
            if hits.by_copy_alias && same_usage_content(&existing, write) {
                // 跨会话副本：证据已证明是同一原始观察，终值逐字段相等。
                // 只补来源与别名，**不改代表**（会话/项目保持既有事实）。
                summary.unchanged += 1;
                existing.id
            } else if write_has_codex_legacy_origin(write)
                && existing.app == AgentKind::Codex
                && existing.record_id.is_some()
                && existing.record_id.as_deref() != write.record_id.as_deref()
            {
                // 复审修复（2026-11-09）：镜像键命中的行已被升级为**另一个**
                // 强响应——旧行上与镜像键相等的来源属于本响应（旧解析器在
                // 各自 count 行记账，弱合并把来源聚到同一行），把该来源转移
                // 到本响应的新事实；旧行保持已升级表示。同一响应的升级重放
                // （record_id 相同）不走本分支，仍按既有 classify 幂等收敛。
                if !allow_correction {
                    bail!(
                        "身份冲突：Codex 镜像键命中已升级为其他响应的事件 {}，\
                         未开启纠错通道",
                        existing.id
                    );
                }
                let event_id = insert_event(tx, write)?;
                summary.inserted += 1;
                summary.inserted_tokens.add_counts(&write.tokens);
                changed = true;
                let mirror =
                    codex_mirror_origin(write).ok_or_else(|| anyhow!("升级映射缺少镜像来源键"))?;
                tx.execute(
                    "UPDATE event_origins SET event_id = ?1
                     WHERE origin_kind = ?2 AND origin_key = ?3 AND event_id = ?4",
                    params![event_id, mirror.origin_kind, mirror.origin_key, existing.id],
                )?;
                event_id
            } else {
                merge_event(tx, existing, write, &mut summary, &mut changed)?
            }
        } else if write_has_codex_legacy_origin(write) {
            // Codex 强响应 + 镜像键多命中：镜像键命中旧弱事实行、新键/别名
            // 命中已升级行（或旧行）——同一响应的升级重放，把全部命中收敛到
            // 确定性代表（与跨会话纠错同一套固定规则），绝不多计。
            //
            // 复审修复（2026-11-09）：已升级为**其他响应**的行不并入合并组
            // （它的 token 是别的请求的事实，合并即漏计）——它只让渡镜像
            // 来源（该来源属于本响应：旧解析器在本响应的 count 行记账）。
            if !allow_correction {
                bail!(
                    "身份冲突：Codex 强响应镜像键命中多条事实 {:?}，未开启纠错通道",
                    hits.ids
                );
            }
            let mirror =
                codex_mirror_origin(write).ok_or_else(|| anyhow!("升级映射缺少镜像来源键"))?;
            let mut group = Vec::new();
            let mut foreign = Vec::new();
            for id in &hits.ids {
                let ev = load_event(tx, *id)?.ok_or_else(|| anyhow!("事件 {id} 在命中后消失"))?;
                if ev.app != AgentKind::Codex {
                    bail!("身份冲突：Codex 升级映射指向了其他应用的事件 {id}");
                }
                if ev.record_id.is_some() && ev.record_id.as_deref() != write.record_id.as_deref() {
                    foreign.push(ev.id);
                } else {
                    group.push(ev);
                }
            }
            let event_id = if group.is_empty() {
                // 命中全是异响应行：本响应在此前从未入账，插入新事实。
                let id = insert_event(tx, write)?;
                summary.inserted += 1;
                summary.inserted_tokens.add_counts(&write.tokens);
                changed = true;
                id
            } else {
                let keeper = correction_keeper(&group);
                let keeper_id = group[keeper].id;
                let losers: Vec<i64> = group
                    .iter()
                    .filter(|e| e.id != keeper_id)
                    .map(|e| e.id)
                    .collect();
                merge_facts_in_tx(tx, keeper_id, &losers)?;
                summary.merged += losers.len() as u64;
                changed = true;
                let keeper_event = load_event(tx, keeper_id)?
                    .ok_or_else(|| anyhow!("代表事实 {keeper_id} 在合并后消失"))?;
                merge_event(tx, keeper_event, write, &mut summary, &mut changed)?
            };
            // 镜像来源归属本响应：从异响应行转移到本事件。
            for fid in &foreign {
                tx.execute(
                    "UPDATE event_origins SET event_id = ?1
                     WHERE origin_kind = ?2 AND origin_key = ?3 AND event_id = ?4",
                    params![event_id, mirror.origin_kind, mirror.origin_key, fid],
                )?;
            }
            event_id
        } else {
            // 多命中：同一请求的身份分别落在多条事实行上。只有携带跨会话
            // 复制证据才允许在同一事务内合并；其余情形维持既有的"不猜即拒绝"。
            if !allow_correction || copy_alias_value(write).is_none() {
                bail!(
                    "身份冲突：同一请求的多个身份分别指向事件 {:?}，无法在不猜测的前提下合并",
                    hits.ids
                );
            }
            let mut stored = Vec::with_capacity(hits.ids.len());
            for id in &hits.ids {
                let ev = load_event(tx, *id)?.ok_or_else(|| anyhow!("事件 {id} 在命中后消失"))?;
                if ev.app != write.app {
                    bail!("身份冲突：跨会话复制证据指向了其他应用的事件 {id}，拒绝合并");
                }
                stored.push(ev);
            }
            let keeper = correction_keeper(&stored);
            let keeper_id = stored[keeper].id;
            let losers: Vec<i64> = stored
                .iter()
                .filter(|e| e.id != keeper_id)
                .map(|e| e.id)
                .collect();
            merge_facts_in_tx(tx, keeper_id, &losers)?;
            summary.merged += losers.len() as u64;
            changed = true;
            let keeper_event = load_event(tx, keeper_id)?
                .ok_or_else(|| anyhow!("代表事实 {keeper_id} 在合并后消失"))?;
            merge_event(tx, keeper_event, write, &mut summary, &mut changed)?
        };
        for alias in &write.aliases {
            if alias.scheme.is_empty() || alias.value.is_empty() {
                bail!(
                    "别名不得为空（scheme/value）: {} / {}",
                    alias.scheme,
                    alias.value
                );
            }
            let current: Option<i64> = tx
                .query_row(
                    "SELECT event_id FROM event_aliases
                     WHERE app = ?1 AND identity_scheme = ?2 AND identity_value = ?3",
                    params![alias.app.as_str(), alias.scheme, alias.value],
                    |r| r.get(0),
                )
                .optional()?;
            match current {
                Some(id) if id == event_id => {}
                Some(id) => {
                    if write.app == AgentKind::Codex && write.record_id.is_none() {
                        // 旧事实升级后留下的弱别名代表旧合并表示的定位证据；
                        // 当前位置的当前弱事实接管它，否则独立 count-only
                        // 会被旧别名吸回已升级行（2026-11-09 修复）。
                        if !allow_correction {
                            bail!(
                                "别名冲突：{} / {} / {} 已绑定已升级事件 {id}，\
                                 未开启纠错通道",
                                alias.app.as_str(),
                                alias.scheme,
                                alias.value
                            );
                        }
                        if !identity_hit_allowed(tx, true, id)? {
                            tx.execute(
                                "UPDATE event_aliases SET event_id = ?1
                                 WHERE app = ?2 AND identity_scheme = ?3
                                   AND identity_value = ?4 AND event_id = ?5",
                                params![
                                    event_id,
                                    alias.app.as_str(),
                                    alias.scheme,
                                    alias.value,
                                    id
                                ],
                            )?;
                            summary.aliases_added += 1;
                            changed = true;
                        } else {
                            bail!(
                                "别名冲突：{} / {} / {} 已绑定事件 {id}，不能改绑事件 {event_id}",
                                alias.app.as_str(),
                                alias.scheme,
                                alias.value
                            );
                        }
                    } else {
                        bail!(
                            "别名冲突：{} / {} / {} 已绑定事件 {id}，不能改绑事件 {event_id}",
                            alias.app.as_str(),
                            alias.scheme,
                            alias.value
                        );
                    }
                }
                None => {
                    tx.execute(
                        "INSERT INTO event_aliases(event_id, app, identity_scheme,
                                                   identity_value, created_generation)
                         VALUES(?1, ?2, ?3, ?4, ?5)",
                        params![
                            event_id,
                            alias.app.as_str(),
                            alias.scheme,
                            alias.value,
                            generation as i64
                        ],
                    )?;
                    summary.aliases_added += 1;
                    changed = true;
                }
            }
        }
        // 镜像来源键只作首次升级的定位证据：旧事实自身的来源行已经存在，
        // 新写入不再重复登记；否则当前解析在该行产出的独立弱事实会被
        // 镜像来源占位挡住（2026-11-09 修复）。
        let mirror_origin = codex_mirror_origin(write);
        for origin in &write.origins {
            if origin.origin_key.is_empty() {
                bail!("来源记录键不得为空（{}）", origin.origin_kind);
            }
            if write.record_id.is_some()
                && mirror_origin.is_some_and(|m| {
                    m.origin_kind == origin.origin_kind && m.origin_key == origin.origin_key
                })
            {
                continue;
            }
            let current: Option<i64> = tx
                .query_row(
                    "SELECT event_id FROM event_origins
                     WHERE origin_kind = ?1 AND origin_key = ?2",
                    params![origin.origin_kind, origin.origin_key],
                    |r| r.get(0),
                )
                .optional()?;
            match current {
                Some(id) if id == event_id => {}
                Some(id) => {
                    if write.app == AgentKind::Codex && write.record_id.is_none() {
                        // 当前位置已成为一条独立弱事实：把旧事实升级后残留的
                        // 来源证据转给它（旧事实的强身份不受影响）。该位置
                        // 的当前解析表示确实是本事实，不是凭数值猜合并。
                        if !allow_correction {
                            bail!(
                                "来源记录冲突：{} / {} 已指向已升级事件 {id}，\
                                 未开启纠错通道",
                                origin.origin_kind,
                                origin.origin_key
                            );
                        }
                        if !identity_hit_allowed(tx, true, id)? {
                            tx.execute(
                                "UPDATE event_origins SET event_id = ?1
                                 WHERE origin_kind = ?2 AND origin_key = ?3
                                   AND event_id = ?4",
                                params![event_id, origin.origin_kind, origin.origin_key, id],
                            )?;
                            summary.origins_added += 1;
                            changed = true;
                        } else {
                            bail!(
                                "来源记录冲突：{} / {} 已指向事件 {id}，不能改指事件 {event_id}",
                                origin.origin_kind,
                                origin.origin_key
                            );
                        }
                    } else {
                        bail!(
                            "来源记录冲突：{} / {} 已指向事件 {id}，不能改指事件 {event_id}",
                            origin.origin_kind,
                            origin.origin_key
                        );
                    }
                }
                None => {
                    tx.execute(
                        "INSERT INTO event_origins(event_id, origin_kind, origin_key, app,
                            import_run_id, parser_revision, source_model_raw, pricing_model,
                            source_cost_usd, ts_precision_seconds)
                         VALUES(?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8, ?9, ?10)",
                        params![
                            event_id,
                            origin.origin_kind,
                            origin.origin_key,
                            origin.app.as_str(),
                            origin.import_run_id,
                            origin.parser_revision,
                            origin.source_model_raw,
                            origin.pricing_model,
                            origin.source_cost_usd.as_ref().map(ToString::to_string),
                            if origin.ts_precision_seconds { 1 } else { 0 },
                        ],
                    )?;
                    summary.origins_added += 1;
                    changed = true;
                }
            }
        }
    }
    Ok((summary, changed))
}

/// 重叠候选查询（`&Connection` 版本：写事务内外共用同一判定）。
fn lookup_overlap_candidate(conn: &Connection, w: &EventWrite) -> Result<Option<i64>> {
    const WINDOW_SECONDS: i64 = 600;
    Ok(conn
        .query_row(
            "SELECT id FROM usage_events
             WHERE app = ?1 AND model_identity = ?2
               AND input_tokens = ?3 AND output_tokens = ?4
               AND cache_write_tokens = ?5 AND cache_read_tokens = ?6
               AND ts_seconds BETWEEN ?7 AND ?8
             ORDER BY ABS(ts_seconds - ?9), id
             LIMIT 1",
            params![
                w.app.as_str(),
                w.model_identity,
                w.tokens.input.to_string(),
                w.tokens.output.to_string(),
                w.tokens.cache_write.to_string(),
                w.tokens.cache_read.to_string(),
                w.ts.as_second() - WINDOW_SECONDS,
                w.ts.as_second() + WINDOW_SECONDS,
                w.ts.as_second(),
            ],
            |r| r.get::<_, i64>(0),
        )
        .optional()?)
}

/// 库内处置判定（纯函数，预览与写入共用）。
///
/// 优先级**先于**新旧比较：原生日志比 CCS 导入更可信，同一条请求的原生记录
/// 无论事件时间是否早于已存 CCS 值都胜出（计划 §5.3：原生记录按原生终值
/// 规则选取，与导入顺序无关）；观察时间只在**同优先级**内区分。
///
/// 同优先级内的收敛规则与全局去重（`dedupe.rs`）一致，**与到达顺序无关**
///（审阅 #14/#15）：
/// - Claude / WorkBuddy（强身份）：更晚事件时间胜出（流式终值）；**相同
///   时间**的不同内容候选取确定性代表——四桶总量更大者，总量并列取事件键
///   更大者（原生键 = `native|app|路径|行序|指纹`，与去重层的
///   `(source_path, line, 指纹)` 字典序同构）；
/// - Codex（保守重播族）：**更早事件时间**胜出——同族（同 session/模型/
///   四桶）的后到重播副本不得把已保存事件的完成时刻推后；相同时间取事件键
///   更大者。
///
/// 两条规则都只依赖候选自身的稳定属性，重复采集、重启与全量/增量采集
/// 收敛到同一事实；旧语义（同刻后到者覆盖）在增量采集下会随到达顺序翻转。
fn classify_against(existing: &StoredEvent, w: &EventWrite) -> WriteClass {
    if content_equal(existing, w) {
        if w.precedence > existing.precedence {
            // P2-2：内容等值但更高优先级来源（原生日志）确认了同一事实——
            // 仅升级 origin_rank（值不变）。否则先 CCS 后原生的确认停留在
            // 低优先级，后续同请求的 CCS 变化会被静默覆盖而非按冲突保留
            //（merge_event 的 Update 以等值内容重写同一行，幂等且只推进
            // rank；BatchSim.apply_update 同步推进模拟状态）。
            WriteClass::Update
        } else {
            WriteClass::Unchanged
        }
    } else if w.precedence > existing.precedence {
        WriteClass::Update
    } else if existing.precedence > w.precedence {
        WriteClass::Conflict
    } else {
        // 2026-11-09 复审修正：带镜像来源键的强响应写入命中未升级的旧行
        //（record_id 为空）时**升级必须完成**——包括同刻（compaction 分支
        // 旧行与新事件同为 record 行时刻；若落入同刻键比较，字典序的随机
        // 胜负会随机丢弃升级，漏计或双计均有可能）。例外优先于同刻代表与
        // 重播时序两条通用规则。
        let codex_upgrade_forced = write_has_codex_legacy_origin(w)
            && (existing.record_id.is_none() || existing.record_id.as_deref() == Some(""))
            && existing.app == AgentKind::Codex;
        match w.ts.cmp(&existing.ts) {
            std::cmp::Ordering::Equal => {
                // 同刻：确定性代表胜出（总量大者优先，并列取事件键更大者）。
                if codex_upgrade_forced || same_instant_challenger_wins(existing, w) {
                    WriteClass::Update
                } else {
                    WriteClass::Stale
                }
            }
            // Codex 重播族：更早事件时间胜出；强身份（Claude/WB）：更晚胜出。
            // 2026-11-08 例外：镜像键命中的旧行就是这条响应在旧解析器下的
            // 记账行，升级必须完成，不受"更早胜出"的重播规则约束；时间差
            //（record 与 count 的 1–3ms）由映射本身消解，不比较先后。
            order if codex_upgrade_forced => {
                let _ = order;
                WriteClass::Update
            }
            order if (order == std::cmp::Ordering::Less) == (w.app == AgentKind::Codex) => {
                WriteClass::Update
            }
            _ => WriteClass::Stale,
        }
    }
}

/// 写入是否携带 Codex 旧事实升级映射（镜像来源键）。
fn write_has_codex_legacy_origin(w: &EventWrite) -> bool {
    w.app == AgentKind::Codex && w.record_id.is_some() && w.origins.len() > 1
}

/// 升级映射的镜像来源键：origins 里除本响应解析位置（event_key）以外的
/// native_file 来源。旧解析器在本响应的配对 count 行（或 compaction 的
/// record 行）记账，该键与旧事实的来源键逐字节相等。
///
/// 2026-11-09 起它只作**首次升级的定位证据**：本响应已有强身份时不再用
/// 它命中（同位置的当前弱事实可能已接手该来源行），插入时也不重复登记；
/// 参见 [`lookup_hits`] 与 [`write_events_in_tx`]。
fn codex_mirror_origin(w: &EventWrite) -> Option<&EventOrigin> {
    if w.app != AgentKind::Codex {
        return None;
    }
    w.origins
        .iter()
        .find(|o| o.origin_kind == ORIGIN_KIND_NATIVE_FILE && o.origin_key != w.event_key)
}

/// 同刻候选的胜负（内容已确认不同）：四桶总量更大者胜；总量并列时——
/// 事件键相同 = **同一来源记录**在变化后的解析上下文（如换根重归属）下的
/// 重新观察，挑战者胜出（键相同则行为恒定，幂等）；键不同取键更大者
///（键是来源记录的稳定身份，比较结果与到达顺序无关）。
fn same_instant_challenger_wins(existing: &StoredEvent, w: &EventWrite) -> bool {
    let (w_total, e_total) = (w.tokens.total_u128(), existing.tokens.total_u128());
    if w_total != e_total {
        return w_total > e_total;
    }
    if w.event_key == existing.event_key {
        return true;
    }
    w.event_key > existing.event_key
}

/// 库内同键日汇总快照的读取形态（含来源时区，供元数据修订）。
///
/// 只有已知的旧导入语义才可以核对浮点舍入，精度确认不改原有批次与覆盖边界。
struct RollupSnapshotRow {
    id: i64,
    request_count: i64,
    tokens: [String; 4],
    cost: Option<String>,
    source_tz: String,
    revision: i64,
    import_run_id: Option<i64>,
    import_revision: Option<i64>,
}

const ROLLUP_SNAPSHOT_LOOKUP: &str = "SELECT c.id, c.request_count, c.input_tokens,
    c.output_tokens, c.cache_write_tokens, c.cache_read_tokens, c.source_cost_usd,
    c.source_tz, c.revision, i.id, i.import_revision
    FROM ccs_daily_usage c LEFT JOIN import_runs i ON i.id = c.import_run_id
    WHERE c.logical_source = ?1 AND c.day = ?2 AND c.app = ?3
      AND c.provider_id = ?4 AND c.model = ?5 AND c.request_model = ?6 AND c.pricing_model = ?7";

fn lookup_rollup_snapshot(
    conn: &Connection,
    r: &DailyRollupWrite,
) -> rusqlite::Result<Option<RollupSnapshotRow>> {
    conn.prepare_cached(ROLLUP_SNAPSHOT_LOOKUP)?
        .query_row(
            params![
                r.logical_source,
                r.day,
                r.app.as_str(),
                r.provider_id,
                r.model,
                r.request_model,
                r.pricing_model,
            ],
            |row| {
                Ok(RollupSnapshotRow {
                    id: row.get(0)?,
                    request_count: row.get(1)?,
                    tokens: [row.get(2)?, row.get(3)?, row.get(4)?, row.get(5)?],
                    cost: row.get(6)?,
                    source_tz: row.get(7)?,
                    revision: row.get(8)?,
                    import_run_id: row.get(9)?,
                    import_revision: row.get(10)?,
                })
            },
        )
        .optional()
}

#[derive(PartialEq, Eq)]
enum RollupCostMatch {
    Same,
    RestoreLegacyPrecision,
    Different,
}

/// 不增加历史库结构。标记由原快照的行、批次、逻辑键和修订共同限定，
/// SQLite 复用数字主键也不会把精度确认移给无关快照。
struct LegacyRollupCostMarker {
    key: String,
    scope: String,
    confirmed: bool,
}

impl RollupSnapshotRow {
    fn same_usage(&self, r: &DailyRollupWrite) -> bool {
        self.request_count == r.request_count as i64
            && self.tokens[0] == r.tokens.input.to_string()
            && self.tokens[1] == r.tokens.output.to_string()
            && self.tokens[2] == r.tokens.cache_write.to_string()
            && self.tokens[3] == r.tokens.cache_read.to_string()
    }

    fn legacy_cost_marker(
        &self,
        conn: &Connection,
        r: &DailyRollupWrite,
    ) -> rusqlite::Result<Option<LegacyRollupCostMarker>> {
        let (Some(run_id), Some(revision)) = (self.import_run_id, self.import_revision) else {
            return Ok(None);
        };
        if !(1..crate::import::ccs::IMPORT_RUN_REVISION_DECIMAL_COST).contains(&revision) {
            return Ok(None);
        }
        let key = format!("ccs_rollup_cost_exact:{}:{run_id}", self.id);
        let scope = serde_json::json!([
            r.logical_source,
            r.day,
            r.app.as_str(),
            r.provider_id,
            r.model,
            r.request_model,
            r.pricing_model,
            self.revision
        ])
        .to_string();
        let confirmed = conn
            .prepare_cached("SELECT value = ?2 FROM history_meta WHERE key = ?1")?
            .query_row(params![key, scope], |row| row.get::<_, bool>(0))
            .optional()?
            .unwrap_or(false);
        Ok(Some(LegacyRollupCostMarker {
            key,
            scope,
            confirmed,
        }))
    }

    fn compare_cost(
        &self,
        incoming: &DailyRollupWrite,
        marker: Option<&LegacyRollupCostMarker>,
    ) -> RollupCostMatch {
        match (self.cost.as_deref(), incoming.source_cost_usd.as_ref()) {
            (None, None) => RollupCostMatch::Same,
            (Some(raw), Some(amount)) => {
                if Decimal::parse_stored(raw.trim()).as_ref() == Ok(amount) {
                    RollupCostMatch::Same
                } else if marker.is_some_and(|entry| !entry.confirmed)
                    && amount.to_legacy_f64_string().as_deref() == Some(raw)
                {
                    RollupCostMatch::RestoreLegacyPrecision
                } else {
                    RollupCostMatch::Different
                }
            }
            _ => RollupCostMatch::Different,
        }
    }
}

/// 日汇总快照写入：同键内容相同 → 跳过（仅来源时区假设不同时修订该元数据，
/// 或还原旧批次浮点舍入前的来源金额；仍计未变化，批次归属一律不动）；内容
/// 不同 → 按策略保留或替换（替换时同一事务内重绑到本次批次；来源无可验证
/// 修订时默认保留已存值并计冲突）。同键身份 = CCS 完整主键，**不含** `source_tz`。
fn write_rollups_in_tx(
    tx: &Transaction<'_>,
    rollups: &[DailyRollupWrite],
    policy: RollupConflictPolicy,
    run_id: i64,
) -> Result<(RollupSummary, bool)> {
    let mut summary = RollupSummary::default();
    let mut changed = false;
    for r in rollups {
        if r.request_count == 0 && r.tokens.is_zero() {
            // 空快照没有统计意义，不写入（避免用 0 覆盖已有历史）。
            continue;
        }
        match lookup_rollup_snapshot(tx, r)? {
            None => {
                tx.execute(
                    "INSERT INTO ccs_daily_usage(logical_source, day, source_tz, app, provider_id,
                        model, request_model, pricing_model, request_count, input_tokens,
                        output_tokens, cache_write_tokens, cache_read_tokens, input_semantics,
                        source_cost_usd, import_run_id, revision)
                     VALUES(?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8, ?9, ?10, ?11, ?12, ?13, ?14, ?15,
                            ?16, ?17)",
                    params![
                        r.logical_source,
                        r.day,
                        r.source_tz,
                        r.app.as_str(),
                        r.provider_id,
                        r.model,
                        r.request_model,
                        r.pricing_model,
                        r.request_count as i64,
                        r.tokens.input.to_string(),
                        r.tokens.output.to_string(),
                        r.tokens.cache_write.to_string(),
                        r.tokens.cache_read.to_string(),
                        r.input_semantics,
                        r.source_cost_usd.as_ref().map(ToString::to_string),
                        run_id,
                        r.revision,
                    ],
                )?;
                summary.inserted += 1;
                changed = true;
            }
            Some(existing) => {
                let id = existing.id;
                let marker = existing.legacy_cost_marker(tx, r)?;
                let cost_match = existing.compare_cost(r, marker.as_ref());
                if existing.same_usage(r) && cost_match != RollupCostMatch::Different {
                    if cost_match == RollupCostMatch::RestoreLegacyPrecision {
                        tx.execute(
                            "UPDATE ccs_daily_usage SET source_cost_usd = ?2, source_tz = ?3 WHERE id = ?1",
                            params![id, r.source_cost_usd.as_ref().map(ToString::to_string), r.source_tz],
                        )?;
                        changed = true;
                    } else if existing.source_tz != r.source_tz {
                        // 同一份快照、来源时区假设变了：修订元数据（查询侧的
                        // 日时区不匹配提示据此更准），用量与请求数不动。
                        tx.execute(
                            "UPDATE ccs_daily_usage SET source_tz = ?2 WHERE id = ?1",
                            params![id, r.source_tz],
                        )?;
                        changed = true;
                    }
                    if let Some(entry) = marker.filter(|entry| !entry.confirmed)
                        && r.source_cost_usd.is_some()
                    {
                        // 等值的精确重读同样确认一次；之后金额低位改变也是冲突。
                        // 此处推进 generation 使采用旧判定的在途预览必须重建。
                        set_meta_in_tx(tx, &entry.key, &entry.scope)?;
                        changed = true;
                    }
                    // 2026-11-07：内容未变时**不**补写 `import_run_id`，即使该行
                    // 还没有批次关联（v1 迁移或早期导入遗留）。重读同一数值只
                    // 证明"此刻来源仍写着这个数"，不证明这份快照在本次读取时
                    // 建立——旧覆盖边界仍无法确认，绑定只会把它当成新版可信边界
                    // （边界随之后移，两次导入之间到达的原生请求被静默吞掉，
                    // 不确定性的披露同时消失）。内容真的变了才会走下面的重绑。
                    summary.unchanged += 1;
                } else if r.revision > 0 || policy == RollupConflictPolicy::TakeSource {
                    if let Some(entry) = marker {
                        tx.execute("DELETE FROM history_meta WHERE key = ?1", [entry.key])?;
                    }
                    // 2026-11-05（第四轮）：内容被替换 = 本批次读到的是**新快照**，
                    // 必须在同一事务里把该行重新绑定到本次批次——否则它仍指向第一次
                    // 导入的时刻，覆盖边界停留在旧快照，已含于新汇总的请求会被再算
                    // 一次（实测 1,200 的汇总 + 200 明细 = 1,400）。内容未变的分支
                    // 不这么做：那时边界必须保持旧时刻，才不会吞掉批次之间新增的请求。
                    tx.execute(
                        "UPDATE ccs_daily_usage SET request_count = ?2, input_tokens = ?3,
                            output_tokens = ?4, cache_write_tokens = ?5, cache_read_tokens = ?6,
                            input_semantics = ?7, source_cost_usd = ?8, revision = ?9,
                            source_tz = ?10, import_run_id = ?11
                         WHERE id = ?1",
                        params![
                            id,
                            r.request_count as i64,
                            r.tokens.input.to_string(),
                            r.tokens.output.to_string(),
                            r.tokens.cache_write.to_string(),
                            r.tokens.cache_read.to_string(),
                            r.input_semantics,
                            r.source_cost_usd.as_ref().map(ToString::to_string),
                            r.revision,
                            r.source_tz,
                            run_id,
                        ],
                    )?;
                    summary.replaced += 1;
                    changed = true;
                } else {
                    // 来源缺少可验证修订：不静默覆盖较新值，计入冲突由预览呈现。
                    summary.conflicted += 1;
                }
            }
        }
    }
    Ok((summary, changed))
}

fn insert_import_run(tx: &Transaction<'_>, run: &ImportRunRecord) -> Result<i64> {
    tx.execute(
        "INSERT INTO import_runs(logical_source, source_path, source_schema, started_utc,
            committed_utc, status, detail, import_revision)
         VALUES(?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8)",
        params![
            run.logical_source,
            run.source_path,
            run.source_schema,
            run.started_utc,
            Timestamp::now().to_string(),
            run.status,
            run.detail,
            run.import_revision,
        ],
    )?;
    Ok(tx.last_insert_rowid())
}

fn finish_import_run(
    tx: &Transaction<'_>,
    run_id: i64,
    net_new: &BigTokenCounts,
    write_summary: &WriteSummary,
    rollup_summary: &RollupSummary,
) -> Result<()> {
    tx.execute(
        "UPDATE import_runs SET requests_inserted = ?2, requests_updated = ?3,
            requests_unchanged = ?4, requests_conflicted = ?5, requests_stale = ?6,
            rollups_snapshotted = ?7, rollups_conflicted = ?8,
            net_input_tokens = ?9, net_output_tokens = ?10,
            net_cache_write_tokens = ?11, net_cache_read_tokens = ?12
         WHERE id = ?1",
        params![
            run_id,
            write_summary.inserted as i64,
            write_summary.updated as i64,
            write_summary.unchanged as i64,
            write_summary.conflicts as i64,
            write_summary.stale as i64,
            (rollup_summary.inserted + rollup_summary.replaced) as i64,
            rollup_summary.conflicted as i64,
            net_new.input.to_string(),
            net_new.output.to_string(),
            net_new.cache_write.to_string(),
            net_new.cache_read.to_string(),
        ],
    )?;
    Ok(())
}

/// 事务内写入元信息（一次性标记等）。
fn set_meta_in_tx(tx: &Transaction<'_>, key: &str, value: &str) -> Result<()> {
    tx.execute(
        "INSERT INTO history_meta(key, value) VALUES(?1, ?2)
         ON CONFLICT(key) DO UPDATE SET value = excluded.value",
        params![key, value],
    )?;
    Ok(())
}

/// 校验单条写入（在事务开始后、写任何行之前逐条执行；失败整批回滚）。
fn validate_write(w: &EventWrite) -> Result<()> {
    if w.event_key.is_empty() {
        bail!("事件来源键不得为空");
    }
    if w.model_raw.trim().is_empty() {
        bail!("事件模型名不得为空（来源键 {}）", w.event_key);
    }
    if w.model_identity.is_empty() {
        bail!("事件模型身份键不得为空（来源键 {}）", w.event_key);
    }
    if !w.model_identity.is_ascii() {
        // 允许非 ASCII 等价键（中文模型名），仅拒绝空白键。
        if w.model_identity.trim().is_empty() {
            bail!("事件模型身份键不得为空白（来源键 {}）", w.event_key);
        }
    }
    let total = w
        .tokens
        .input
        .checked_add(w.tokens.output)
        .and_then(|v| v.checked_add(w.tokens.cache_write))
        .and_then(|v| v.checked_add(w.tokens.cache_read));
    if total.is_none() {
        bail!("事件四桶合计超出可表示范围（来源键 {}）", w.event_key);
    }
    if !(0..=999_999_999).contains(&w.ts.subsec_nanosecond()) {
        bail!("事件时间戳纳秒越界（来源键 {}）", w.event_key);
    }
    // N18：分项一致性（validate_split_invariants 的单事件形态，覆盖
    // classify/apply/legacy 迁移等全部写入内核调用方）。
    if w.tokens.cache_write_split_known {
        let split = w
            .tokens
            .cache_write_5m
            .checked_add(w.tokens.cache_write_1h)
            .ok_or_else(|| anyhow!("事件 {} 缓存写分项之和超出可表示范围", w.event_key))?;
        if split != w.tokens.cache_write {
            bail!(
                "事件 {} 缓存写分项之和（{}+{}）与写总量 {} 不一致，拒绝写入",
                w.event_key,
                w.tokens.cache_write_5m,
                w.tokens.cache_write_1h,
                w.tokens.cache_write
            );
        }
    } else if w.tokens.cache_write_5m != 0 || w.tokens.cache_write_1h != 0 {
        bail!("事件 {} 声明分项未知却携带分项数值，拒绝写入", w.event_key);
    }
    Ok(())
}

/// 一次写入在库内的全部命中（多命中 = 库内已有重复事实，是否合并由证据决定）。
#[derive(Debug, Default)]
struct LookupHits {
    /// 命中的事实 ID（去重，保持发现顺序：来源键 → 来源记录 → 别名）。
    ids: Vec<i64>,
    /// 命中包含该写入自己的位置（来源键或来源记录证据）。
    by_position: bool,
    /// 命中包含跨会话复制证据（`claude-copy` 别名）。
    by_copy_alias: bool,
}

/// 按来源键 → 来源记录证据 → 原生身份别名三级查找已存在事件。
fn lookup_event(conn: &Connection, w: &EventWrite) -> Result<Option<StoredEvent>> {
    let hits = lookup_hits(conn, w)?;
    match hits.ids.len() {
        0 => Ok(None),
        1 => load_event(conn, hits.ids[0]),
        // 同一请求的多个身份各自绑定了不同事件：这是"库内已有重复事件"，
        // 合并策略需按来源优先级决策（计划 §5.3 的冲突处理），此处不猜测，
        // 明确拒绝整批，交由调用方呈现为未解决冲突。
        _ => bail!(
            "身份冲突：同一请求的多个身份分别指向事件 {:?}，无法在不猜测的前提下合并",
            hits.ids
        ),
    }
}

/// 来源记录当前归属的事件 ID。
fn origin_owner(conn: &Connection, origin: &EventOrigin) -> Result<Option<i64>> {
    Ok(conn
        .query_row(
            "SELECT event_id FROM event_origins WHERE origin_kind = ?1 AND origin_key = ?2",
            params![origin.origin_kind, origin.origin_key],
            |row| row.get(0),
        )
        .optional()?)
}

/// 身份别名当前归属的事件 ID。
fn alias_owner(conn: &Connection, alias: &EventAlias) -> Result<Option<i64>> {
    Ok(conn
        .query_row(
            "SELECT event_id FROM event_aliases
              WHERE app = ?1 AND identity_scheme = ?2 AND identity_value = ?3",
            params![alias.app.as_str(), alias.scheme, alias.value],
            |row| row.get(0),
        )
        .optional()?)
}

fn lookup_hits(conn: &Connection, w: &EventWrite) -> Result<LookupHits> {
    let mut hits = LookupHits::default();
    let mut push = |id: i64| {
        if !hits.ids.contains(&id) {
            hits.ids.push(id);
        }
    };
    // Codex 弱写（count-only）与强响应是两个身份空间：弱事件不携带响应
    // 标识，它的来源位置/弱别名可能与旧事实升级后留下的镜像证据重合，
    // 但那不证明两者是同一次调用（2026-11-09 修复：新 turn 边界后的
    // 同用量 count-only 曾被已升级行经镜像来源键吸收）。弱写只允许命中
    // 弱事实；强事件只由强身份/镜像升级路径命中。
    let weak_codex = w.app == AgentKind::Codex && w.record_id.is_none();
    // 镜像来源键只用于**首次升级**尚未有强表示的旧事实；本响应在库内
    // 已有强身份（来源键/别名命中）时，镜像位置已属于当前弱事实或不再
    // 需要升级，不能再次把它当作本响应的身份。
    let mirror = codex_mirror_origin(w);
    let mut has_own_hit = false;
    let by_key: Option<i64> = conn
        .query_row(
            "SELECT id FROM usage_events WHERE event_key = ?1",
            params![w.event_key],
            |r| r.get::<_, i64>(0),
        )
        .optional()?;
    if let Some(id) = by_key
        && identity_hit_allowed(conn, weak_codex, id)?
    {
        push(id);
        hits.by_position = true;
        has_own_hit = true;
    }
    for origin in &w.origins {
        if mirror.is_some_and(|m| {
            m.origin_kind == origin.origin_kind && m.origin_key == origin.origin_key
        }) {
            continue;
        }
        let hit: Option<i64> = conn
            .query_row(
                "SELECT event_id FROM event_origins WHERE origin_kind = ?1 AND origin_key = ?2",
                params![origin.origin_kind, origin.origin_key],
                |r| r.get(0),
            )
            .optional()?;
        if let Some(id) = hit
            && identity_hit_allowed(conn, weak_codex, id)?
        {
            push(id);
            hits.by_position = true;
            has_own_hit = true;
        }
    }
    for alias in &w.aliases {
        let hit: Option<i64> = conn
            .query_row(
                "SELECT event_id FROM event_aliases
                  WHERE app = ?1 AND identity_scheme = ?2 AND identity_value = ?3",
                params![alias.app.as_str(), alias.scheme, alias.value],
                |r| r.get(0),
            )
            .optional()?;
        if let Some(id) = hit
            && identity_hit_allowed(conn, weak_codex, id)?
        {
            push(id);
            has_own_hit = true;
            if alias.scheme == ALIAS_CLAUDE_COPY {
                hits.by_copy_alias = true;
            }
        }
    }
    if !has_own_hit && let Some(mirror) = mirror {
        let hit: Option<i64> = conn
            .query_row(
                "SELECT event_id FROM event_origins WHERE origin_kind = ?1 AND origin_key = ?2",
                params![mirror.origin_kind, mirror.origin_key],
                |r| r.get(0),
            )
            .optional()?;
        if let Some(id) = hit
            && identity_hit_allowed(conn, weak_codex, id)?
        {
            push(id);
            hits.by_position = true;
        }
    }
    Ok(hits)
}

/// 弱 Codex 写不得命中强事实：来源位置/弱别名重合只说明旧解析表示，
/// 不构成请求同一性（强/弱两个键空间）。
fn identity_hit_allowed(conn: &Connection, weak_codex: bool, id: i64) -> Result<bool> {
    if !weak_codex {
        return Ok(true);
    }
    let row: Option<(String, Option<String>)> = conn
        .query_row(
            "SELECT app, record_id FROM usage_events WHERE id = ?1",
            params![id],
            |r| Ok((r.get(0)?, r.get(1)?)),
        )
        .optional()?;
    Ok(!matches!(
        row,
        Some((app, Some(record_id)))
            if app == AgentKind::Codex.as_str() && !record_id.is_empty()
    ))
}

fn same_fact_except_model(existing: &StoredEvent, write: &EventWrite) -> bool {
    existing.app == write.app
        && existing.ts == write.ts
        && existing.session_id == write.session_id
        && existing.record_id == write.record_id
        && existing.project_key == write.project_key
        && existing.session_initial_cwd == write.session_initial_cwd
        && existing.event_cwd == write.event_cwd
        && existing.tokens == write.tokens
}

/// 精确时间索引限定候选，再检查四桶与其余事实字段；路径/行号不参与。
/// 至多取两个即可区分全库唯一与歧义，不用模糊重叠窗口或猜测首条。
///
/// N18：只有 **v1（parser_revision < 2）** 的行是"线程设置模型未归属"的
/// 旧缺陷产物。v2 起模型归属已经正确（CP04），v2/v3 记录即使同会话、
/// 同时间、同四桶但模型不同，也代表**另一个合法请求**——不得按旧记录
/// 纠正去改写模型。判断依据是事件行版本（`usage_events.parser_revision`），
/// 不是 `EventOrigin.parser_revision`（后者是来源证据元数据）。
/// 2026-11-08：强响应写入（带 response_id）不走本候选路径——它们的旧事实
/// 升级由镜像来源键精确驱动（`lookup_event` 命中后走 `merge_event`），
/// 不能按"同刻同桶"再开第二条改写通道。
fn old_codex_model_candidates(conn: &Connection, write: &EventWrite) -> Result<Vec<i64>> {
    const CORRECTABLE_MAX_REVISION: i64 = 2;
    if write.record_id.is_some() {
        return Ok(Vec::new());
    }
    let mut statement = conn.prepare(
        "SELECT id FROM usage_events WHERE app='codex' AND origin_rank=?1
             AND parser_revision<?2 AND session_id=?3 AND ts_seconds=?4 AND ts_nanos=?5
             AND model_raw<>?6 AND input_tokens=?7 AND output_tokens=?8
             AND cache_write_tokens=?9 AND cache_read_tokens=?10
             AND record_id IS ?11 AND project_key IS ?12
             AND session_initial_cwd IS ?13 AND event_cwd IS ?14 LIMIT 2",
    )?;
    let rows = statement.query_map(
        params![
            WritePrecedence::NativeLog.rank(),
            CORRECTABLE_MAX_REVISION,
            write.session_id,
            write.ts.as_second(),
            write.ts.subsec_nanosecond() as i64,
            write.model_raw,
            write.tokens.input.to_string(),
            write.tokens.output.to_string(),
            write.tokens.cache_write.to_string(),
            write.tokens.cache_read.to_string(),
            write.record_id,
            write.project_key,
            write.session_initial_cwd,
            write.event_cwd
        ],
        |row| row.get(0),
    )?;
    Ok(rows.collect::<rusqlite::Result<Vec<_>>>()?)
}

/// 批内模拟状态（[`HistoryDb::classify_batch`] 用）：身份 → 事实 → 统一终值。
struct BatchSim {
    /// 身份键（`k|来源键`、`o|来源记录键`、`a|app|scheme|value`）→ 事实 ID。
    claims: std::collections::HashMap<String, i64>,
    /// 库内事件 ID → 事实 ID（同一库内事件在批内只对应一个事实）。
    resolved: std::collections::HashMap<i64, i64>,
    /// 事实 ID（负数，与库内正数主键不重叠）→ 统一模拟终值。
    facts: std::collections::HashMap<i64, StoredEvent>,
    next_fact: i64,
}

fn alias_claim_key(a: &EventAlias) -> String {
    format!("a|{}|{}|{}", a.app.as_str(), a.scheme, a.value)
}

/// 来源记录的批内身份键：**完整二元组** `(origin_kind, origin_key)`——与
/// schema 的 UNIQUE 约束和真实 lookup/提交同域（T01：仅用 key 会让不同
/// 种类的同值键被当成同一身份）。
fn origin_claim_key(o: &EventOrigin) -> String {
    format!("o|{}|{}", o.origin_kind, o.origin_key)
}

/// 写入的模拟行形态（`id` = 事实 ID；`event_key` 在 Insert 时取写入键）。
fn sim_event(w: &EventWrite, fid: i64) -> StoredEvent {
    StoredEvent {
        id: fid,
        event_key: w.event_key.clone(),
        app: w.app,
        ts: w.ts,
        model_raw: w.model_raw.clone(),
        model_identity: w.model_identity.clone(),
        identity_revision: IDENTITY_REVISION,
        session_id: w.session_id.clone(),
        record_id: w.record_id.clone(),
        project_key: w.project_key.clone(),
        session_initial_cwd: w.session_initial_cwd.clone(),
        event_cwd: w.event_cwd.clone(),
        tokens: w.tokens,
        precedence: w.precedence,
        observed_at: w.observed_at,
        parser_revision: w.parser_revision(),
    }
}

impl BatchSim {
    fn new() -> Self {
        Self {
            claims: std::collections::HashMap::new(),
            resolved: std::collections::HashMap::new(),
            facts: std::collections::HashMap::new(),
            next_fact: -1,
        }
    }

    fn state(&self, fid: i64) -> &StoredEvent {
        self.facts
            .get(&fid)
            .expect("事实必须已登记（resolve/insert 之后）")
    }

    /// 库内事件 → 事实（首次遇到时载入为该事实的初始终值）。
    fn fact_of(&mut self, conn: &Connection, event_id: i64) -> Result<i64> {
        if let Some(f) = self.resolved.get(&event_id) {
            return Ok(*f);
        }
        let ev = load_event(conn, event_id)?.ok_or_else(|| anyhow!("事件 {event_id} 不存在"))?;
        let fid = self.next_fact;
        self.next_fact -= 1;
        self.resolved.insert(event_id, fid);
        self.facts.insert(fid, ev);
        Ok(fid)
    }

    /// 解析本条写入命中的事实：与 [`lookup_event`] 的三级顺序与冲突语义
    /// 一致（来源键 → 来源记录 → 别名；本批声明优先于库内行，按事实归一）。
    ///
    /// Codex 强/弱分离与镜像升级条件同 [`lookup_hits`]：弱写不命中强事实；
    /// 镜像来源只在本响应尚无强身份时用于首次升级。预览不得把这些边界
    /// 判成与提交不同的结果。
    fn resolve(&mut self, conn: &Connection, w: &EventWrite) -> Result<Option<i64>> {
        let weak_codex = w.app == AgentKind::Codex && w.record_id.is_none();
        let mirror = codex_mirror_origin(w);
        // 1) 来源键。
        if let Some(f) = self.claims.get(&format!("k|{}", w.event_key))
            && self.identity_hit_allowed(*f, weak_codex)
        {
            return Ok(Some(*f));
        }
        let by_key: Option<i64> = conn
            .query_row(
                "SELECT id FROM usage_events WHERE event_key = ?1",
                params![w.event_key],
                |r| r.get(0),
            )
            .optional()?;
        if let Some(id) = by_key {
            let f = self.fact_of(conn, id)?;
            // 模拟状态可能已把弱事实升级并改到当前记录行键；旧键不再属于它。
            if self.state(f).event_key == w.event_key && self.identity_hit_allowed(f, weak_codex) {
                return Ok(Some(f));
            }
        }
        // 2) 来源记录证据（镜像键留到确认本响应尚无强身份后再查）。
        for origin in &w.origins {
            if mirror.is_some_and(|m| {
                m.origin_kind == origin.origin_kind && m.origin_key == origin.origin_key
            }) {
                continue;
            }
            let okey = origin_claim_key(origin);
            if let Some(f) = self.claims.get(&okey) {
                if self.identity_hit_allowed(*f, weak_codex) {
                    return Ok(Some(*f));
                }
                continue;
            }
            let hit: Option<i64> = conn
                .query_row(
                    "SELECT event_id FROM event_origins WHERE origin_kind = ?1 AND origin_key = ?2",
                    params![origin.origin_kind, origin.origin_key],
                    |r| r.get(0),
                )
                .optional()?;
            if let Some(id) = hit {
                let f = self.fact_of(conn, id)?;
                if self.identity_hit_allowed(f, weak_codex) {
                    return Ok(Some(f));
                }
            }
        }
        // 3) 身份别名：可多命中，按事实去重；指向多个事实 → 与提交同口径冲突。
        let mut hits: Vec<i64> = Vec::new();
        for alias in &w.aliases {
            let key = alias_claim_key(alias);
            if let Some(f) = self.claims.get(&key) {
                if self.identity_hit_allowed(*f, weak_codex) && !hits.contains(f) {
                    hits.push(*f);
                }
                continue;
            }
            let hit: Option<i64> = conn
                .query_row(
                    "SELECT event_id FROM event_aliases
                     WHERE app = ?1 AND identity_scheme = ?2 AND identity_value = ?3",
                    params![alias.app.as_str(), alias.scheme, alias.value],
                    |r| r.get(0),
                )
                .optional()?;
            if let Some(id) = hit {
                let f = self.fact_of(conn, id)?;
                if self.identity_hit_allowed(f, weak_codex) && !hits.contains(&f) {
                    hits.push(f);
                }
            }
        }
        match hits.len() {
            0 => {}
            1 => return Ok(Some(hits[0])),
            _ => bail!("身份冲突：同一请求的多个别名分别指向不同事实，无法在不猜测的前提下合并"),
        }
        // 4) 镜像来源：仅作首次升级定位（尚无强身份命中时）。
        if let Some(mirror) = mirror {
            let okey = origin_claim_key(mirror);
            if let Some(f) = self.claims.get(&okey)
                && self.identity_hit_allowed(*f, weak_codex)
            {
                return Ok(Some(*f));
            }
            let hit: Option<i64> = conn
                .query_row(
                    "SELECT event_id FROM event_origins WHERE origin_kind = ?1 AND origin_key = ?2",
                    params![mirror.origin_kind, mirror.origin_key],
                    |r| r.get(0),
                )
                .optional()?;
            if let Some(id) = hit {
                let f = self.fact_of(conn, id)?;
                if self.identity_hit_allowed(f, weak_codex) {
                    return Ok(Some(f));
                }
            }
        }
        Ok(None)
    }

    /// 弱 Codex 写只命中弱事实（强/弱两个键空间）。
    fn identity_hit_allowed(&self, fid: i64, weak_codex: bool) -> bool {
        if !weak_codex {
            return true;
        }
        let f = self.state(fid);
        !(f.app == AgentKind::Codex && f.record_id.as_deref().is_some_and(|id| !id.is_empty()))
    }

    /// 新建事实（Insert）：模拟行 = 本条写入内容。
    fn insert_fact(&mut self, w: &EventWrite) -> i64 {
        let fid = self.next_fact;
        self.next_fact -= 1;
        self.facts.insert(fid, sim_event(w, fid));
        fid
    }

    /// Update：统一终值前进为本次写入。事件键保持事实原值——提交路径的
    /// UPDATE 不改 event_key；唯一例外是弱 Codex 事实升级为强响应：提交
    /// 会把行键改为当前记录行（旧键让位给同位置的独立弱事实），模拟状态
    /// 必须同步，否则同一批内后续弱写入的预览会与提交分叉（2026-11-09）。
    fn apply_update(&mut self, fid: i64, w: &EventWrite) {
        let Some(old) = self.facts.get(&fid) else {
            return;
        };
        let old_key = old.event_key.clone();
        let rekey = old.app == AgentKind::Codex
            && w.app == AgentKind::Codex
            && old.record_id.is_none()
            && w.record_id.is_some()
            && old_key != w.event_key;
        let new_key = if rekey {
            w.event_key.clone()
        } else {
            old_key.clone()
        };
        if let Some(f) = self.facts.get_mut(&fid) {
            *f = sim_event(w, fid);
            f.event_key = new_key.clone();
        }
        if rekey {
            self.claims.remove(&format!("k|{old_key}"));
            self.claims.insert(format!("k|{new_key}"), fid);
        }
    }

    /// 证据登记：与 [`write_events_in_tx`] 同口径——
    ///
    /// - **所有**处置类别都登记本条携带的来源记录与别名（提交对每一类都
    ///   补记）；别名/来源记录已绑定**其他事实**时按提交同口径报错（提交
    ///   会整批失败，预览不得假装可行——R01 反例 1：来源记录缺冲突校验）；
    /// - 事件键**只在 Insert 时**登记（行的 event_key 列仅插入时写入；
    ///   Unchanged/Update/Conflict/Stale 不持久化本条的替代键——R01 反例 2：
    ///   凭空登记会让后续同键写入错误命中旧事实）。弱 Codex 事实升级为强
    ///   响应时提交会改行键，此时由 [`Self::apply_update`] 同步登记新键；
    /// - 镜像来源键只用于定位旧事实，不重复登记（同提交路径，2026-11-09）。
    fn register(
        &mut self,
        conn: &Connection,
        w: &EventWrite,
        fid: i64,
        persist_key: bool,
    ) -> Result<()> {
        if persist_key {
            self.claims.insert(format!("k|{}", w.event_key), fid);
        }
        let mirror = codex_mirror_origin(w);
        for o in &w.origins {
            if w.record_id.is_some()
                && mirror
                    .is_some_and(|m| m.origin_kind == o.origin_kind && m.origin_key == o.origin_key)
            {
                continue;
            }
            let okey = origin_claim_key(o);
            if let Some(other) = self.claims.get(&okey).copied() {
                if other != fid {
                    if self.legacy_evidence_can_move(w, other) {
                        self.claims.insert(okey, fid);
                        continue;
                    }
                    bail!("来源记录冲突：{okey} 已绑定其他事实，提交将整批失败");
                }
                continue;
            }
            let bound: Option<i64> = conn
                .query_row(
                    "SELECT event_id FROM event_origins WHERE origin_kind = ?1 AND origin_key = ?2",
                    params![o.origin_kind, o.origin_key],
                    |r| r.get(0),
                )
                .optional()?;
            match bound {
                Some(id) => {
                    let other = self.fact_of(conn, id)?;
                    if other != fid {
                        if self.legacy_evidence_can_move(w, other) {
                            self.claims.insert(okey, fid);
                        } else {
                            bail!("来源记录冲突：{okey} 已绑定其他事实，提交将整批失败");
                        }
                    }
                    // 已绑定同一事实：与提交路径的 no-op 一致。
                }
                None => {
                    self.claims.insert(okey, fid);
                }
            }
        }
        for a in &w.aliases {
            let key = alias_claim_key(a);
            if let Some(other) = self.claims.get(&key).copied() {
                if other != fid {
                    if self.legacy_evidence_can_move(w, other) {
                        self.claims.insert(key, fid);
                        continue;
                    }
                    bail!("别名冲突：{key} 已绑定其他事实，提交将整批失败");
                }
                continue;
            }
            let bound: Option<i64> = conn
                .query_row(
                    "SELECT event_id FROM event_aliases
                     WHERE app = ?1 AND identity_scheme = ?2 AND identity_value = ?3",
                    params![a.app.as_str(), a.scheme, a.value],
                    |r| r.get(0),
                )
                .optional()?;
            match bound {
                Some(id) => {
                    let other = self.fact_of(conn, id)?;
                    if other != fid {
                        if self.legacy_evidence_can_move(w, other) {
                            self.claims.insert(key, fid);
                        } else {
                            bail!("别名冲突：{key} 已绑定其他事实，提交将整批失败");
                        }
                    }
                    // 已绑定同一事实：与提交路径的 no-op 一致。
                }
                None => {
                    self.claims.insert(key, fid);
                }
            }
        }
        Ok(())
    }

    /// 旧事实升级后残留的来源/弱别名可由当前位置的独立弱事实接手
    /// （与提交路径同口径；只对弱 Codex 写、其他事实已为强 Codex 时成立）。
    fn legacy_evidence_can_move(&self, w: &EventWrite, other_fid: i64) -> bool {
        w.app == AgentKind::Codex
            && w.record_id.is_none()
            && self.facts.get(&other_fid).is_some_and(|f| {
                f.app == AgentKind::Codex && f.record_id.as_deref().is_some_and(|id| !id.is_empty())
            })
    }
}

fn load_event(conn: &Connection, id: i64) -> Result<Option<StoredEvent>> {
    Ok(conn
        .query_row(
            "SELECT id, event_key, app, ts_seconds, ts_nanos, model_raw, model_identity,
                    identity_revision, session_id, record_id, project_key,
                    session_initial_cwd, event_cwd, input_tokens, output_tokens,
                    cache_write_tokens, cache_read_tokens, origin_rank, observed_at_seconds,
                    observed_at_nanos, parser_revision, cache_write_5m, cache_write_1h
             FROM usage_events WHERE id = ?1",
            params![id],
            row_to_stored_event,
        )
        .optional()?)
}

/// 日汇总行映射（快照与管理读接口共用）：列序与
/// [`ReadSnapshot::rollups`] 的 SELECT 一一对应——前 15 列为 CCS 快照字段，
/// 第 16 列为导入批次时刻（`LEFT JOIN import_runs`，可空）。
fn row_to_stored_rollup(r: &rusqlite::Row<'_>) -> rusqlite::Result<StoredRollup> {
    let raw_app: String = r.get(3)?;
    let app = parse_agent(&raw_app).map_err(|e| conversion_error(3, e))?;
    Ok(StoredRollup {
        logical_source: r.get(0)?,
        day: r.get(1)?,
        source_tz: r.get(2)?,
        app,
        provider_id: r.get(4)?,
        model: r.get(5)?,
        request_model: r.get(6)?,
        pricing_model: r.get(7)?,
        request_count: r.get::<_, i64>(8)?.max(0) as u64,
        tokens: TokenCounts {
            input: u64_from_row(r, 9)?,
            output: u64_from_row(r, 10)?,
            cache_write: u64_from_row(r, 11)?,
            cache_read: u64_from_row(r, 12)?,
            // CCS 日汇总没有 5m/1h 分项：按分项未知处理。
            cache_write_5m: 0,
            cache_write_1h: 0,
            cache_write_split_known: false,
        },
        input_semantics: r.get(13)?,
        source_cost_usd: r
            .get::<_, Option<String>>(14)?
            .and_then(|s| Decimal::parse_stored(s.trim()).ok()),
        // 2026-11-05（第四轮）：批次修订 >= 2 才代表"快照建立时刻"语义。
        boundary_known: r
            .get::<_, Option<i64>>(16)?
            .is_some_and(|rev| rev >= crate::import::ccs::IMPORT_RUN_REVISION_SNAPSHOT_BOUNDARY),
        // 解析失败按"无导入时刻"处理：不据此推断覆盖关系（保守）。
        import_at: r
            .get::<_, Option<String>>(15)?
            .and_then(|s| s.trim().parse::<jiff::Timestamp>().ok()),
    })
}

fn row_to_summary_event(r: &rusqlite::Row<'_>) -> rusqlite::Result<SummaryEvent> {
    let raw_app: String = r.get(1)?;
    let app = parse_agent(&raw_app).map_err(|e| conversion_error(1, e))?;
    Ok(SummaryEvent {
        id: r.get(0)?,
        app,
        ts: timestamp_from_parts(r.get(2)?, r.get(3)?),
        model_raw: r.get(4)?,
        model_identity: r.get(5)?,
        project_key: r.get(6)?,
        tokens: token_counts_from_row(r, 7, 8, 9, 10, 11, 12)?,
    })
}

/// 四桶 + N18 缓存写分档的统一读取：两列都非 NULL 才是可信分档（写入端
/// 保证两键齐且和等于总量）；缺任一列 = 分项未知。
fn token_counts_from_row(
    r: &rusqlite::Row<'_>,
    input_idx: usize,
    output_idx: usize,
    cache_write_idx: usize,
    cache_read_idx: usize,
    five_min_idx: usize,
    one_hour_idx: usize,
) -> rusqlite::Result<TokenCounts> {
    let (five_min, one_hour) = (
        r.get::<_, Option<String>>(five_min_idx)?,
        r.get::<_, Option<String>>(one_hour_idx)?,
    );
    let cache_write = u64_from_row(r, cache_write_idx)?;
    let split = match (five_min, one_hour) {
        (Some(f), Some(o)) => {
            let f = parse_u64_text(&f, "cache_write_5m")
                .map_err(|e| conversion_error(five_min_idx, e))?;
            let o = parse_u64_text(&o, "cache_write_1h")
                .map_err(|e| conversion_error(one_hour_idx, e))?;
            if f.checked_add(o) == Some(cache_write) {
                (f, o, true)
            } else {
                (0, 0, false)
            }
        }
        _ => (0, 0, false),
    };
    Ok(TokenCounts {
        input: u64_from_row(r, input_idx)?,
        output: u64_from_row(r, output_idx)?,
        cache_write,
        cache_read: u64_from_row(r, cache_read_idx)?,
        cache_write_5m: split.0,
        cache_write_1h: split.1,
        cache_write_split_known: split.2,
    })
}

fn row_to_stored_event(r: &rusqlite::Row<'_>) -> rusqlite::Result<StoredEvent> {
    let raw_app: String = r.get(2)?;
    let app = parse_agent(&raw_app).map_err(|e| conversion_error(2, e))?;
    Ok(StoredEvent {
        id: r.get(0)?,
        event_key: r.get(1)?,
        app,
        ts: timestamp_from_parts(r.get(3)?, r.get(4)?),
        model_raw: r.get(5)?,
        model_identity: r.get(6)?,
        identity_revision: r.get(7)?,
        session_id: r.get(8)?,
        record_id: r.get(9)?,
        project_key: r.get(10)?,
        session_initial_cwd: r.get(11)?,
        event_cwd: r.get(12)?,
        tokens: {
            let (five_min, one_hour) = (
                r.get::<_, Option<String>>(21)?,
                r.get::<_, Option<String>>(22)?,
            );
            // v5：两列都非 NULL 才是可信分档（写入端保证两键齐且和等于
            // 总量）；缺任一列 = 分项未知。防御性归一：和 ≠ 总量按未知。
            // 注意「可信」只由列存在性决定——cache_write=0 且列为 NULL 的
            // 行同样是未知分档，不得因 0+0==0 被误判为可信零分档（否则
            // 与写入端「未知」的 TokenCounts 不等，重导入会被误判更新）。
            let split = match (five_min, one_hour) {
                (Some(f), Some(o)) => {
                    let f = parse_u64_text(&f, "cache_write_5m")
                        .map_err(|e| conversion_error(21, e))?;
                    let o = parse_u64_text(&o, "cache_write_1h")
                        .map_err(|e| conversion_error(22, e))?;
                    let cw = u64_from_row(r, 15)?;
                    if f.checked_add(o) == Some(cw) {
                        (f, o, true)
                    } else {
                        (0, 0, false)
                    }
                }
                _ => (0, 0, false),
            };
            TokenCounts {
                input: u64_from_row(r, 13)?,
                output: u64_from_row(r, 14)?,
                cache_write: u64_from_row(r, 15)?,
                cache_read: u64_from_row(r, 16)?,
                cache_write_5m: split.0,
                cache_write_1h: split.1,
                cache_write_split_known: split.2,
            }
        },
        precedence: WritePrecedence::from_rank(r.get(17)?),
        observed_at: timestamp_from_parts(r.get(18)?, r.get(19)?),
        parser_revision: r.get(20)?,
    })
}

/// token 列读取：TEXT → u64，非法值明确报错（不钳 0、不静默吞掉）。
fn u64_from_row(r: &rusqlite::Row<'_>, index: usize) -> rusqlite::Result<u64> {
    let raw: String = r.get(index)?;
    parse_u64_text(&raw, "token 计数").map_err(|e| conversion_error(index, e))
}

/// 列值转换失败：把诊断文本原样带出（不丢"这一行坏在哪"的信息）。
fn conversion_error(index: usize, e: anyhow::Error) -> rusqlite::Error {
    rusqlite::Error::FromSqlConversionFailure(
        index,
        rusqlite::types::Type::Text,
        Box::new(std::io::Error::new(
            std::io::ErrorKind::InvalidData,
            e.to_string(),
        )),
    )
}

fn timestamp_from_parts(seconds: i64, nanos: i64) -> Timestamp {
    let n = nanos.clamp(0, 999_999_999) as i32;
    Timestamp::new(seconds, n).unwrap_or(Timestamp::UNIX_EPOCH)
}

fn parse_u64_text(raw: &str, what: &str) -> Result<u64> {
    let trimmed = raw.trim();
    if trimmed.is_empty() || trimmed.starts_with('-') || trimmed.starts_with('+') {
        bail!("{what} 非法（期望十进制无符号整数，得到 {raw:?}）");
    }
    trimmed
        .parse::<u64>()
        .map_err(|e| anyhow!("{what} 非法（{raw:?}: {e}）"))
}

fn parse_big_text(raw: &str, what: &str) -> Result<BigUint> {
    let trimmed = raw.trim();
    if trimmed.is_empty() || trimmed.starts_with('-') || trimmed.starts_with('+') {
        bail!("{what} 非法（期望十进制无符号整数，得到 {raw:?}）");
    }
    trimmed
        .parse::<BigUint>()
        .map_err(|e| anyhow!("{what} 非法（{raw:?}: {e}）"))
}

fn parse_agent(raw: &str) -> Result<AgentKind> {
    AgentKind::parse(raw).map_err(|e| anyhow!("{e}"))
}

/// 写入携带的跨会话复制身份值（别名方案见 [`ALIAS_CLAUDE_COPY`]）。
fn copy_alias_value(w: &EventWrite) -> Option<&str> {
    w.aliases
        .iter()
        .find(|a| a.scheme == ALIAS_CLAUDE_COPY)
        .map(|a| a.value.as_str())
}

/// 统计内容是否逐字段相同（**不含**会话/项目身份与观察元数据）。
/// 跨会话副本的终值必须完全一致才允许"只补证据、不改代表"。
fn same_usage_content(existing: &StoredEvent, w: &EventWrite) -> bool {
    existing.app == w.app
        && existing.ts == w.ts
        && existing.model_raw == w.model_raw
        && existing.tokens == w.tokens
}

/// 合并组的确定性代表（与文件发现顺序、写入顺序无关）：
/// 1. 来源优先级高者（原生 > CCS）；
/// 2. 事件时间更晚者（Claude 强身份的终值规则）；
/// 3. 四桶总量更大者；
/// 4. 会话 ID 字典序更小者（空会话排最后）——**固定展示代表**，不推断父会话；
/// 5. 事件键、主键更小者（最后的稳定次序）。
fn correction_keeper(events: &[StoredEvent]) -> usize {
    events
        .iter()
        .enumerate()
        .min_by(|(_, a), (_, b)| keeper_order(a, b))
        .map(|(i, _)| i)
        .expect("合并组至少一条事实")
}

fn keeper_order(a: &StoredEvent, b: &StoredEvent) -> std::cmp::Ordering {
    b.precedence
        .cmp(&a.precedence)
        .then_with(|| b.ts.cmp(&a.ts))
        .then_with(|| b.tokens.total_u128().cmp(&a.tokens.total_u128()))
        .then_with(|| session_sort_key(a).cmp(&session_sort_key(b)))
        .then_with(|| a.event_key.cmp(&b.event_key))
        .then_with(|| a.id.cmp(&b.id))
}

#[derive(Default)]
struct AntigravityChanges<'a> {
    writes: BTreeMap<&'a str, &'a EventWrite>,
    retractions: BTreeSet<&'a str>,
}

/// 原生来源键在 report.rs 统一构造；从末尾剥掉行序和摘要，不把来源键当请求身份。
fn antigravity_source_file(key: &str) -> Result<&str> {
    let mut fields = key
        .strip_prefix("native|antigravity-cli|")
        .ok_or_else(|| anyhow!("Antigravity CLI 观察缺少原生来源键"))?
        .rsplitn(3, '|');
    let digest = fields.next().unwrap_or_default();
    let line = fields.next().unwrap_or_default();
    if digest.len() != 16
        || !digest.bytes().all(|c| c.is_ascii_hexdigit())
        || line.parse::<usize>().is_err()
    {
        bail!("Antigravity CLI 观察的来源行序或摘要无效");
    }
    fields
        .next()
        .filter(|value| !value.is_empty())
        .ok_or_else(|| anyhow!("Antigravity CLI 观察缺少规范化来源文件"))
}

fn pending_antigravity_changes<'a>(
    writes: &'a [EventWrite],
    retractions: &'a [EventRetraction],
) -> Result<BTreeMap<&'a str, AntigravityChanges<'a>>> {
    let mut changes = BTreeMap::<_, AntigravityChanges<'a>>::new();
    for w in writes.iter().filter(|w| w.app == AgentKind::AntigravityCli) {
        validate_write(w)?;
        let session = w
            .session_id
            .as_deref()
            .filter(|s| !s.is_empty())
            .ok_or_else(|| anyhow!("Antigravity CLI 观察缺少会话"))?;
        let step = w.record_id.as_deref().unwrap_or_default();
        if w.precedence != WritePrecedence::NativeLog
            || step.parse::<u64>().is_err()
            || w.tokens.total_u128() == 0
        {
            bail!("Antigravity CLI 观察必须是带合法步骤的非零原生日志");
        }
        let [alias] = w.aliases.as_slice() else {
            bail!("Antigravity CLI 观察必须且只可携带一个强身份");
        };
        if alias.app != w.app
            || alias.scheme != ALIAS_ANTIGRAVITY_STEP
            || alias.value != format!("{session}|{step}")
        {
            bail!("Antigravity CLI 观察的强身份与步骤不一致");
        }
        let file = antigravity_source_file(&w.event_key)?;
        let pending = changes.entry(alias.value.as_str()).or_default();
        if let Some(previous) = pending.writes.insert(file, w)
            && previous != w
        {
            bail!("Antigravity CLI 观察同一文件含互相冲突的步骤终值");
        }
    }
    for row in retractions {
        if row.source_file.is_empty()
            || !row
                .strong_id
                .rsplit_once('|')
                .is_some_and(|(session, step)| !session.is_empty() && step.parse::<u64>().is_ok())
        {
            bail!("Antigravity CLI 退选缺少合法的强身份或来源文件");
        }
        let pending = changes.entry(row.strong_id.as_str()).or_default();
        if pending.writes.contains_key(row.source_file.as_str()) {
            bail!("Antigravity CLI 同一文件的步骤不能同时写入与退选");
        }
        pending.retractions.insert(row.source_file.as_str());
    }
    Ok(changes)
}

#[derive(Debug)]
struct AntigravityFileObservation {
    event_key: String,
    ts: Timestamp,
    model_raw: String,
    model_identity: String,
    project_key: Option<String>,
    session_initial_cwd: Option<String>,
    event_cwd: Option<String>,
    tokens: TokenCounts,
    parser_revision: i64,
}

fn antigravity_observation_order(
    a: (Timestamp, TokenCounts, &str),
    b: (Timestamp, TokenCounts, &str),
) -> std::cmp::Ordering {
    a.0.cmp(&b.0)
        .then_with(|| a.1.total_u128().cmp(&b.1.total_u128()))
        .then_with(|| a.2.cmp(b.2))
}

impl AntigravityFileObservation {
    fn rank(&self) -> (Timestamp, TokenCounts, &str) {
        (self.ts, self.tokens, &self.event_key)
    }
}

fn antigravity_confirmed_model(raw: &str, identity: &str) -> bool {
    !identity.trim().is_empty() && matches!(classify_model(raw), Some(ModelEvidence::Concrete(_)))
}

fn upsert_antigravity_observation(
    tx: &Transaction<'_>,
    id: i64,
    file: &str,
    w: &EventWrite,
) -> Result<()> {
    let split = split_params(w.tokens);
    // 缺少本轮证据不撤销同文件上次确认的模型，但旧版误收的模式、角色和
    // 无效 ID 不是证据。只在缺少当前具体值时查找该文件以前的配对值。
    let previous;
    let (model_raw, model_identity) =
        if antigravity_confirmed_model(&w.model_raw, &w.model_identity) {
            (w.model_raw.as_str(), w.model_identity.as_str())
        } else {
            previous = tx
                .prepare_cached(
                    "SELECT model_raw, model_identity FROM event_file_observations
                 WHERE event_id=?1 AND source_file=?2",
                )?
                .query_row(params![id, file], |row| {
                    Ok((row.get::<_, String>(0)?, row.get::<_, String>(1)?))
                })
                .optional()?;
            previous
                .as_ref()
                .filter(|(raw, identity)| antigravity_confirmed_model(raw, identity))
                .map_or((UNKNOWN_MODEL, UNKNOWN_MODEL), |(raw, identity)| {
                    (raw.as_str(), identity.as_str())
                })
        };
    tx.execute(
        "INSERT INTO event_file_observations(
             event_id, app, source_file, event_key, ts_seconds, ts_nanos, model_raw, model_identity,
             project_key, session_initial_cwd, event_cwd, input_tokens, output_tokens,
             cache_write_tokens, cache_read_tokens, cache_write_5m, cache_write_1h, parser_revision)
         VALUES (?1,?2,?3,?4,?5,?6,?7,?8,?9,?10,?11,?12,?13,?14,?15,?16,?17,?18)
         ON CONFLICT(event_id, source_file) DO UPDATE SET
             event_key=excluded.event_key, ts_seconds=excluded.ts_seconds, ts_nanos=excluded.ts_nanos,
             model_raw=excluded.model_raw, model_identity=excluded.model_identity,
             project_key=excluded.project_key, session_initial_cwd=excluded.session_initial_cwd,
             event_cwd=excluded.event_cwd, input_tokens=excluded.input_tokens,
             output_tokens=excluded.output_tokens, cache_write_tokens=excluded.cache_write_tokens,
             cache_read_tokens=excluded.cache_read_tokens, cache_write_5m=excluded.cache_write_5m,
             cache_write_1h=excluded.cache_write_1h, parser_revision=excluded.parser_revision",
        params![
            id, w.app.as_str(), file, w.event_key, w.ts.as_second(),
            i64::from(w.ts.subsec_nanosecond()), model_raw, model_identity, w.project_key,
            w.session_initial_cwd, w.event_cwd, w.tokens.input.to_string(),
            w.tokens.output.to_string(), w.tokens.cache_write.to_string(),
            w.tokens.cache_read.to_string(), split.0, split.1, w.parser_revision(),
        ],
    )?;
    Ok(())
}

fn load_antigravity_observations(
    tx: &Transaction<'_>,
    id: i64,
) -> Result<Vec<AntigravityFileObservation>> {
    let mut stmt = tx.prepare_cached(
        "SELECT event_key, ts_seconds, ts_nanos, model_raw, model_identity, project_key,
                session_initial_cwd, event_cwd, input_tokens, output_tokens,
                cache_write_tokens, cache_read_tokens, cache_write_5m, cache_write_1h,
                parser_revision
         FROM event_file_observations WHERE event_id=?1 AND app=?2",
    )?;
    let rows = stmt.query_map(params![id, AgentKind::AntigravityCli.as_str()], |r| {
        Ok(AntigravityFileObservation {
            event_key: r.get(0)?,
            ts: timestamp_from_parts(r.get(1)?, r.get(2)?),
            model_raw: r.get(3)?,
            model_identity: r.get(4)?,
            project_key: r.get(5)?,
            session_initial_cwd: r.get(6)?,
            event_cwd: r.get(7)?,
            tokens: token_counts_from_row(r, 8, 9, 10, 11, 12, 13)?,
            parser_revision: r.get(14)?,
        })
    })?;
    Ok(rows.collect::<rusqlite::Result<_>>()?)
}

fn apply_antigravity_changes(
    tx: &Transaction<'_>,
    changes: BTreeMap<&str, AntigravityChanges<'_>>,
    generation: u64,
    summary: &mut WriteSummary,
) -> Result<bool> {
    let app = AgentKind::AntigravityCli;
    let mut changed = false;
    for (strong_id, changes) in changes {
        let alias = EventAlias {
            app,
            scheme: ALIAS_ANTIGRAVITY_STEP.into(),
            value: strong_id.into(),
        };
        let seed = changes.writes.values().copied().max_by(|a, b| {
            antigravity_observation_order(
                (a.ts, a.tokens, &a.event_key),
                (b.ts, b.tokens, &b.event_key),
            )
        });
        let (id, inserted) = if let Some(id) = alias_owner(tx, &alias)? {
            (id, false)
        } else if let Some(seed) = seed {
            let id = insert_event(tx, seed)?;
            tx.execute(
                "INSERT INTO event_aliases(event_id,app,identity_scheme,identity_value,created_generation)
                 VALUES(?1,?2,?3,?4,?5)",
                params![id, app.as_str(), alias.scheme, strong_id, generation as i64],
            )?;
            summary.aliases_added += 1;
            (id, true)
        } else {
            // 当前库没有这个强身份，重复退选是空操作。
            continue;
        };
        let existing = load_event(tx, id)?
            .filter(|e| e.app == app)
            .ok_or_else(|| anyhow!("Antigravity CLI 强身份没有对应应用的历史事实"))?;
        for (file, write) in &changes.writes {
            upsert_antigravity_observation(tx, id, file, write)?;
            for origin in &write.origins {
                if origin.origin_kind != ORIGIN_KIND_NATIVE_FILE
                    || origin.app != app
                    || origin.origin_key != write.event_key
                {
                    bail!("Antigravity CLI 来源证据不属于该次观察");
                }
                match origin_owner(tx, origin)? {
                    Some(owner) if owner != id => bail!("Antigravity CLI 来源证据指向另一历史事实"),
                    Some(_) => {}
                    None => {
                        summary.origins_added += tx.execute(
                            "INSERT INTO event_origins(event_id,origin_kind,origin_key,app,parser_revision)
                             VALUES(?1,?2,?3,?4,?5)",
                            params![id, origin.origin_kind, origin.origin_key, app.as_str(),
                                    origin.parser_revision],
                        )? as u64;
                    }
                }
            }
        }
        let mut retracted = 0;
        for file in &changes.retractions {
            retracted += tx.execute(
                "DELETE FROM event_file_observations WHERE event_id=?1 AND source_file=?2 AND app=?3",
                params![id, file, app.as_str()],
            )?;
        }
        if retracted == 0 && seed.is_none() {
            continue;
        }
        let observations = load_antigravity_observations(tx, id)?;
        let winner = observations
            .iter()
            .max_by(|a, b| antigravity_observation_order(a.rank(), b.rank()));
        let Some(winner) = winner else {
            preserve_event_id_high_water(tx)?;
            tx.execute("DELETE FROM event_aliases WHERE event_id=?1", [id])?;
            tx.execute("DELETE FROM event_origins WHERE event_id=?1", [id])?;
            tx.execute("DELETE FROM usage_events WHERE id=?1", [id])?;
            summary.deleted += 1;
            changed = true;
            continue;
        };
        let known_project = if winner.project_key.is_some() {
            Some(winner)
        } else {
            observations
                .iter()
                .filter(|o| o.project_key.is_some())
                .max_by(|a, b| antigravity_observation_order(a.rank(), b.rank()))
        };
        let (project_key, session_initial_cwd, event_cwd) = if let Some(project) = known_project {
            (
                &project.project_key,
                &project.session_initial_cwd,
                &project.event_cwd,
            )
        } else {
            (
                &existing.project_key,
                &existing.session_initial_cwd,
                &existing.event_cwd,
            )
        };
        // 用量与来源始终按原始转写定代表。模型只在同一强身份内独立取证，
        // 不用较弱副本的四桶或来源覆盖代表，也不把事实层回退值写回观察。
        let known_model = if antigravity_confirmed_model(&winner.model_raw, &winner.model_identity)
        {
            Some(winner)
        } else {
            observations
                .iter()
                .filter(|o| antigravity_confirmed_model(&o.model_raw, &o.model_identity))
                .max_by(|a, b| antigravity_observation_order(a.rank(), b.rank()))
        };
        let (model_raw, model_identity) = if let Some(model) = known_model {
            (model.model_raw.as_str(), model.model_identity.as_str())
        } else if antigravity_confirmed_model(&existing.model_raw, &existing.model_identity) {
            (
                existing.model_raw.as_str(),
                existing.model_identity.as_str(),
            )
        } else {
            (UNKNOWN_MODEL, UNKNOWN_MODEL)
        };
        let materialized = EventWrite {
            event_key: winner.event_key.clone(),
            app,
            ts: winner.ts,
            model_raw: model_raw.to_owned(),
            model_identity: model_identity.to_owned(),
            session_id: existing.session_id.clone(),
            record_id: existing.record_id.clone(),
            project_key: project_key.clone(),
            session_initial_cwd: session_initial_cwd.clone(),
            event_cwd: event_cwd.clone(),
            tokens: winner.tokens,
            precedence: WritePrecedence::NativeLog,
            observed_at: winner.ts,
            aliases: Vec::new(),
            origins: Vec::new(),
        };
        let materialized_changed = existing.event_key != materialized.event_key
            || existing.parser_revision != winner.parser_revision
            || !content_equal(&existing, &materialized);
        if materialized_changed {
            if existing.event_key != materialized.event_key {
                tx.execute(
                    "UPDATE usage_events SET event_key=?1 WHERE id=?2",
                    params![materialized.event_key, id],
                )?;
            }
            update_event_contents(tx, id, &materialized, winner.parser_revision)?;
        }
        if inserted {
            summary.inserted += 1;
            summary.inserted_tokens.add_counts(&materialized.tokens);
        } else if materialized_changed {
            summary.updated += 1;
        } else if seed.is_some() {
            summary.unchanged += 1;
        }
        changed |= inserted || materialized_changed;
    }
    Ok(changed)
}

/// 会话排序键：非空会话按字典序，空会话排最后。
fn session_sort_key(e: &StoredEvent) -> (&str, u8) {
    match e.session_id.as_deref() {
        Some(s) if !s.is_empty() => (s, 0),
        _ => ("", 1),
    }
}

/// 把重复事实并入代表：先迁移**全部**别名与来源证据，再删除重复行。
///
/// 迁移顺序是关键——旧会话消息别名、CCS 请求别名以及 native/legacy/CCS
/// 三类来源关联都必须先指到代表，否则后续采集或重导会再次创建重复。
/// 单条事实的 token 值不做任何相加/取最大值：合并的是"同一请求的多条记录"，
/// 不是把两次用量拼成一次。
fn merge_facts_in_tx(tx: &Transaction<'_>, keeper: i64, losers: &[i64]) -> Result<()> {
    if !losers.is_empty() {
        preserve_event_id_high_water(tx)?;
    }
    for loser in losers {
        if *loser == keeper {
            continue;
        }
        tx.execute(
            "UPDATE event_aliases SET event_id = ?1 WHERE event_id = ?2",
            params![keeper, loser],
        )?;
        tx.execute(
            "UPDATE event_origins SET event_id = ?1 WHERE event_id = ?2",
            params![keeper, loser],
        )?;
        let removed = tx.execute("DELETE FROM usage_events WHERE id = ?1", params![loser])?;
        if removed != 1 {
            bail!("合并重复事实失败：事件 {loser} 不存在或已被删除");
        }
    }
    Ok(())
}

/// 合并判定：内容完全相同 → 跳过；低优先级不覆盖高优先级；更旧的观察不覆盖
/// 较新的终值；其余按本次观察更新该事件。判定与
/// [`HistoryDb::classify_write`] 共用同一纯函数，预览数字因此与提交结果一致。
fn merge_event(
    tx: &Transaction<'_>,
    existing: StoredEvent,
    w: &EventWrite,
    summary: &mut WriteSummary,
    changed: &mut bool,
) -> Result<i64> {
    match classify_against(&existing, w) {
        WriteClass::Unchanged => {
            summary.unchanged += 1;
            return Ok(existing.id);
        }
        WriteClass::Conflict => {
            summary.conflicts += 1;
            log::debug!(
                "历史库冲突：来源 {} 与已存更高优先级终值冲突，保留已存值",
                w.event_key
            );
            return Ok(existing.id);
        }
        WriteClass::Stale => {
            summary.stale += 1;
            log::debug!(
                "历史库陈旧写入：{} 的观察时间早于已存终值，保留较新值",
                w.event_key
            );
            return Ok(existing.id);
        }
        WriteClass::Insert | WriteClass::Update | WriteClass::OverlapCandidate => {}
    }
    // 弱事实升级为强响应时，行的来源键改为当前解析表示（record 行）；
    // 旧出数行位置仍由原 `event_origins` 保留，供该位置的当前弱事实
    // （如新 turn 后的独立 count-only）接手。事件键只在插入时写入的
    // 通用规则对这条升级例外不适用：不腾出旧键，同位置的独立弱事实会
    // 因 UNIQUE 冲突无法入账。
    if existing.app == AgentKind::Codex
        && w.app == AgentKind::Codex
        && existing.record_id.is_none()
        && w.record_id.is_some()
        && existing.event_key != w.event_key
    {
        tx.execute(
            "UPDATE usage_events SET event_key = ?1 WHERE id = ?2",
            params![w.event_key, existing.id],
        )?;
    }
    update_event_contents(tx, existing.id, w, w.parser_revision())?;
    summary.updated += 1;
    *changed = true;
    Ok(existing.id)
}

fn update_event_contents(
    tx: &Transaction<'_>,
    event_id: i64,
    w: &EventWrite,
    parser_revision: i64,
) -> Result<()> {
    let split = split_params(w.tokens);
    tx.execute(
        "UPDATE usage_events SET
            app = ?2, ts_seconds = ?3, ts_nanos = ?4, model_raw = ?5, model_identity = ?6,
            identity_revision = ?7, session_id = ?8, record_id = ?9, project_key = ?10,
            session_initial_cwd = ?11, event_cwd = ?12, input_tokens = ?13, output_tokens = ?14,
            cache_write_tokens = ?15, cache_read_tokens = ?16, origin_rank = ?17,
            observed_at_utc = ?18, observed_at_seconds = ?19, observed_at_nanos = ?20,
            parser_revision = ?21, cache_write_5m = ?22, cache_write_1h = ?23
         WHERE id = ?1",
        params![
            event_id,
            w.app.as_str(),
            w.ts.as_second(),
            w.ts.subsec_nanosecond() as i64,
            w.model_raw,
            w.model_identity,
            IDENTITY_REVISION,
            w.session_id,
            w.record_id,
            w.project_key,
            w.session_initial_cwd,
            w.event_cwd,
            w.tokens.input.to_string(),
            w.tokens.output.to_string(),
            w.tokens.cache_write.to_string(),
            w.tokens.cache_read.to_string(),
            w.precedence.rank(),
            w.observed_at.to_string(),
            w.observed_at.as_second(),
            w.observed_at.subsec_nanosecond() as i64,
            parser_revision,
            split.0,
            split.1,
        ],
    )?;
    Ok(())
}

/// 影响统计与展示的字段是否完全相同（`observed_at` 是元数据，不参与）。
fn content_equal(existing: &StoredEvent, w: &EventWrite) -> bool {
    existing.app == w.app
        && existing.ts == w.ts
        && existing.model_raw == w.model_raw
        && existing.model_identity == w.model_identity
        && existing.session_id == w.session_id
        && existing.record_id == w.record_id
        && existing.project_key == w.project_key
        && existing.session_initial_cwd == w.session_initial_cwd
        && existing.event_cwd == w.event_cwd
        && existing.tokens == w.tokens
}

/// 行键用于跨刷新定位：最大 ID 被删除后也不能签发给另一条请求。
fn event_id_high_water(tx: &Transaction<'_>) -> Result<(i64, Option<i64>)> {
    let (current, meta): (i64, Option<String>) = tx.query_row(
        "SELECT COALESCE((SELECT MAX(id) FROM usage_events), 0),
                (SELECT value FROM history_meta WHERE key = ?1)",
        [META_MAX_EVENT_ID],
        |row| Ok((row.get(0)?, row.get(1)?)),
    )?;
    let meta = meta
        .map(|raw| raw.parse::<i64>().context("历史库事件 ID 高水位无效"))
        .transpose()?;
    if meta.is_some_and(|value| value < 0) {
        bail!("历史库事件 ID 高水位不能为负数");
    }
    Ok((current.max(meta.unwrap_or(0)), meta))
}

fn preserve_event_id_high_water(tx: &Transaction<'_>) -> Result<()> {
    let (high_water, meta) = event_id_high_water(tx)?;
    if meta != Some(high_water) {
        set_meta_in_tx(tx, META_MAX_EVENT_ID, &high_water.to_string())?;
    }
    Ok(())
}

fn insert_event(tx: &Transaction<'_>, w: &EventWrite) -> Result<i64> {
    let id = event_id_high_water(tx)?
        .0
        .checked_add(1)
        .ok_or_else(|| anyhow!("历史库事件 ID 已耗尽"))?;
    tx.execute(
        "INSERT INTO usage_events(event_key, app, ts_seconds, ts_nanos, model_raw,
            model_identity, identity_revision, session_id, record_id, project_key,
            session_initial_cwd, event_cwd, input_tokens, output_tokens, cache_write_tokens,
            cache_read_tokens, origin_rank, observed_at_utc, observed_at_seconds,
             observed_at_nanos, parser_revision, cache_write_5m, cache_write_1h, id)
         VALUES(?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8, ?9, ?10, ?11, ?12, ?13, ?14, ?15, ?16,
                 ?17, ?18, ?19, ?20, ?21, ?22, ?23, ?24)",
        params![
            w.event_key,
            w.app.as_str(),
            w.ts.as_second(),
            w.ts.subsec_nanosecond() as i64,
            w.model_raw,
            w.model_identity,
            IDENTITY_REVISION,
            w.session_id,
            w.record_id,
            w.project_key,
            w.session_initial_cwd,
            w.event_cwd,
            w.tokens.input.to_string(),
            w.tokens.output.to_string(),
            w.tokens.cache_write.to_string(),
            w.tokens.cache_read.to_string(),
            w.precedence.rank(),
            w.observed_at.to_string(),
            w.observed_at.as_second(),
            w.observed_at.subsec_nanosecond() as i64,
            w.parser_revision(),
            split_params(w.tokens).0,
            split_params(w.tokens).1,
            id,
        ],
    )?;
    set_meta_in_tx(tx, META_MAX_EVENT_ID, &id.to_string())?;
    Ok(id)
}

impl EventWrite {
    /// 事件解析版本：恒为 [`PARSER_REVISION`]（`EventWrite` 没有可覆盖的
    /// `parser_revision` 字段——持久化列由适配器在构造时决定）。
    fn parser_revision(&self) -> i64 {
        PARSER_REVISION
    }
}

/// N18：分档列写入值——可信分档写两个十进制文本，未知分档写 NULL
///（None）。绝不把「未知」伪装成 0。
fn split_params(tokens: crate::model::TokenCounts) -> (Option<String>, Option<String>) {
    if tokens.cache_write_split_known {
        (
            Some(tokens.cache_write_5m.to_string()),
            Some(tokens.cache_write_1h.to_string()),
        )
    } else {
        (None, None)
    }
}

fn bump_generation(tx: &Transaction<'_>) -> Result<()> {
    let current: Option<String> = tx
        .query_row(
            "SELECT value FROM history_meta WHERE key = ?1",
            params![META_GENERATION],
            |r| r.get(0),
        )
        .optional()?;
    let next = match current {
        Some(v) => parse_u64_text(&v, META_GENERATION)?
            .checked_add(1)
            .ok_or_else(|| anyhow!("历史库 generation 溢出（超出 u64 可表示范围）"))?,
        None => 1,
    };
    tx.execute(
        "INSERT INTO history_meta(key, value) VALUES(?1, ?2)
         ON CONFLICT(key) DO UPDATE SET value = excluded.value",
        params![META_GENERATION, next.to_string()],
    )?;
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    fn collected_model_write(key: &str, model: &str) -> EventWrite {
        EventWrite {
            event_key: key.into(),
            app: AgentKind::Codex,
            ts: "2026-10-22T08:00:00.123456789Z".parse().unwrap(),
            model_raw: model.into(),
            model_identity: crate::model_identity::ModelIdentity::parse(model).identity_key(),
            session_id: Some("synthetic-collection-model".into()),
            record_id: None,
            project_key: None,
            session_initial_cwd: None,
            event_cwd: None,
            tokens: TokenCounts {
                input: 80,
                output: 10,
                cache_write: 0,
                cache_read: 20,
                cache_write_5m: 0,
                cache_write_1h: 0,
                cache_write_split_known: false,
            },
            precedence: WritePrecedence::NativeLog,
            observed_at: "2026-10-22T08:00:00.123456789Z".parse().unwrap(),
            aliases: vec![EventAlias {
                app: AgentKind::Codex,
                scheme: "codex-usage".into(),
                value: format!("synthetic-collection-model|{model}|80|10|0|20"),
            }],
            origins: vec![EventOrigin {
                origin_kind: ORIGIN_KIND_NATIVE_FILE.into(),
                origin_key: key.into(),
                app: AgentKind::Codex,
                import_run_id: None,
                parser_revision: 1,
                source_model_raw: None,
                pricing_model: None,
                source_cost_usd: None,
                ts_precision_seconds: false,
            }],
        }
    }

    #[test]
    fn protected_model_replay_still_rejects_identity_conflicts_and_rolls_back_batch() {
        for conflict_is_alias in [true, false] {
            let db = HistoryDb::open(Path::new(":memory:")).unwrap();
            let old = collected_model_write("old", "model-a");
            let unrelated = collected_model_write("other", "model-c");
            db.write_batch(&[old.clone(), unrelated.clone()]).unwrap();
            db.conn
                .execute(
                    "UPDATE usage_events SET parser_revision=1 WHERE event_key='old'",
                    [],
                )
                .unwrap();
            let correction = db
                .write_collected_batch(&[collected_model_write("new", "model-b")])
                .unwrap();
            assert_eq!(correction.models_corrected, 1);
            let before = db.stored_events().unwrap();
            let generation = db.generation().unwrap();
            let mut replay = old;
            if conflict_is_alias {
                replay.aliases.push(unrelated.aliases[0].clone());
            } else {
                replay.origins.push(unrelated.origins[0].clone());
            }
            let inserted = collected_model_write("insert-before-conflict", "model-d");
            let result = db.write_collected_batch(&[inserted, replay]);
            assert!(result.is_err(), "保护旧模型回放仍必须校验身份冲突");
            assert_eq!(db.stored_events().unwrap(), before);
            assert_eq!(db.generation().unwrap(), generation);
        }
    }

    #[test]
    fn model_correction_rejects_conflicting_origin_and_rolls_back_prior_writes() {
        let db = HistoryDb::open(Path::new(":memory:")).unwrap();
        let old = collected_model_write("old", "model-a");
        let unrelated = collected_model_write("other", "model-c");
        db.write_batch(&[old, unrelated.clone()]).unwrap();
        db.conn
            .execute(
                "UPDATE usage_events SET parser_revision=1 WHERE event_key='old'",
                [],
            )
            .unwrap();
        let before = db.stored_events().unwrap();
        let generation = db.generation().unwrap();
        let mut correction = collected_model_write("old", "model-b");
        correction.origins.push(unrelated.origins[0].clone());
        let mut inserted = collected_model_write("insert-before-conflict", "model-d");
        inserted.ts = "2026-10-22T08:00:01.123456789Z".parse().unwrap();
        inserted.observed_at = inserted.ts;
        let result = db.write_collected_batch(&[inserted, correction]);
        assert!(result.is_err(), "模型纠正不能绕过已绑定另一事实的来源冲突");
        assert_eq!(db.stored_events().unwrap(), before);
        assert_eq!(db.generation().unwrap(), generation);
        let aliases: i64 = db
            .conn
            .query_row("SELECT COUNT(*) FROM event_aliases", [], |r| r.get(0))
            .unwrap();
        assert_eq!(aliases, 2, "不得残留纠正或前条插入的别名");
    }

    #[test]
    fn token_text_parsing_rejects_bad_values() {
        assert_eq!(parse_u64_text("0", "t").unwrap(), 0);
        assert_eq!(
            parse_u64_text("18446744073709551615", "t").unwrap(),
            u64::MAX
        );
        for bad in ["", " ", "-1", "+1", "1.0", "1e3", "abc", "18,446"] {
            assert!(parse_u64_text(bad, "t").is_err(), "{bad:?} 必须被拒绝");
        }
    }

    #[test]
    fn timestamp_parts_roundtrip() {
        let t: Timestamp = "2026-07-17T08:00:00.123456789Z".parse().unwrap();
        let rebuilt = timestamp_from_parts(t.as_second(), t.subsec_nanosecond() as i64);
        assert_eq!(rebuilt, t);
    }

    #[test]
    fn precedence_rank_roundtrip() {
        for p in [WritePrecedence::CcsImport, WritePrecedence::NativeLog] {
            assert_eq!(WritePrecedence::from_rank(p.rank()), p);
        }
        assert_eq!(WritePrecedence::from_rank(7), WritePrecedence::NativeLog);
    }

    /// 迁移失败的包装必须同时满足两个约束：单层 Display 带出原因（不被
    /// 位置说明压成无信息量的话），source 链保留类型化错误（打开层重试按
    /// 类型判定瞬态错误）。
    #[test]
    fn migrate_failure_keeps_reason_in_display_and_type_in_source() {
        let typed = anyhow::Error::new(rusqlite::Error::SqliteFailure(
            rusqlite::ffi::Error {
                code: rusqlite::ErrorCode::ReadOnly,
                extended_code: 8,
            },
            Some("attempt to write a readonly database".into()),
        ));
        let wrapped = anyhow::Error::new(MigrateFailure {
            detail: format!("{:#}（历史库文件保留在 X，可重试；不执行删表重建）", typed),
            source: typed,
        });
        let text = wrapped.to_string();
        assert!(
            text.contains("attempt to write a readonly database"),
            "Display 必须带出原因：{text}"
        );
        assert!(
            text.contains("历史库文件保留在 X"),
            "Display 必须带出保留位置：{text}"
        );
        assert!(
            crate::retry::is_concurrent_init_transient(&wrapped),
            "source 链必须保留类型化错误，供打开层按类型重试"
        );
    }

    /// 旧库确实需要迁移：持锁失败保留类型，等待按固定 5 秒而非重试余量。
    /// 上界允许备份和迁移两个等待阶段及调度容差，不声称 I/O 有硬超时。
    #[test]
    fn migration_lock_wait_uses_resident_timeout() {
        let dir = std::env::temp_dir().join(format!(
            "tokenscope-lockwait-{}-{}",
            std::process::id(),
            std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .map(|d| d.as_nanos())
                .unwrap_or(0)
        ));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        let path = dir.join("history.db");
        seed_v3_history(&path);
        let holder = Connection::open(&path).unwrap();
        // 持有写锁：另一个 open 的 WAL 切换与迁移等待都会受阻。
        holder.execute_batch("BEGIN IMMEDIATE").unwrap();
        let started = std::time::Instant::now();
        let err = HistoryDb::open(&path).unwrap_err();
        let elapsed = started.elapsed();
        holder.execute_batch("ROLLBACK").unwrap();
        // ROLLBACK 只释放事务锁，连接仍持有文件句柄：先关闭连接再删，
        // 否则 Windows 上删除失败（计划 TL03：先释放本用例自己的资源）。
        drop(holder);
        // 收尾必须核实：删除失败（如连接仍持有文件句柄）要让本用例红，
        // 不能用忽略错误把「测试通过但目录残留」掩盖掉（计划 TL03）。
        let cleanup = std::fs::remove_dir_all(&dir);
        assert!(
            cleanup.is_ok(),
            "夹具清理失败 {}: {cleanup:?}",
            dir.display()
        );
        assert!(!dir.exists(), "夹具目录仍存在: {}", dir.display());

        assert!(
            crate::retry::is_concurrent_init_transient(&err),
            "持锁失败必须是类型化的瞬态错误：{err:#}"
        );
        let budget = std::time::Duration::from_millis(5000);
        assert!(
            elapsed >= budget.saturating_sub(std::time::Duration::from_millis(500)),
            "锁等待应接近预算（允许调度容差）：{elapsed:?}"
        );
        assert!(
            elapsed <= budget * 2 + std::time::Duration::from_secs(2),
            "锁等待不得远超预算（OS I/O 之外的有界等待）：{elapsed:?}"
        );
    }

    /// 并发首次初始化：两个连接同时对**新建**库执行 open（WAL 切换 + 迁移）。
    /// 修复前实测（2026-10-19 探针，30 轮）：11 轮有一方在 8-ddl（9 次）或
    /// 3-wal（2 次）阶段报 SQLITE_READONLY（extended=8）；预建库后并发打开、
    /// 保持连接存活的并发打开、串行打开三组对照均 30/30 通过。回归保持原
    /// 并发强度（两线程同时初始化），不得用重试或串行化掩盖。
    #[test]
    fn concurrent_first_initialization_both_succeed() {
        for round in 0..50 {
            let dir = std::env::temp_dir().join(format!(
                "tokenscope-first-init-{}-{round}",
                std::process::id()
            ));
            let _ = std::fs::remove_dir_all(&dir);
            std::fs::create_dir_all(&dir).unwrap();
            let path = dir.join("history.db");
            let barrier = std::sync::Arc::new(std::sync::Barrier::new(2));
            let handles: Vec<_> = (0..2)
                .map(|_| {
                    let p = path.clone();
                    let b = barrier.clone();
                    std::thread::spawn(move || {
                        b.wait();
                        HistoryDb::open(&p)
                    })
                })
                .collect();
            for h in handles {
                match h.join().unwrap() {
                    Ok(_db) => {}
                    Err(e) => panic!("第 {round} 轮并发首次初始化必须双方成功：{e:#}"),
                }
            }
            let _ = std::fs::remove_dir_all(&dir);
        }
    }

    /// 每次 `now()` 推进固定步长的假时钟：生产代码在预算检查点读时钟，
    /// 因此可模拟「两个检查点之间发生了真实 I/O（升级前备份）消耗」，
    /// 让测试覆盖 `open → open_once → migrate` 的**生产接线**。
    struct StepClock {
        now: std::cell::Cell<std::time::Instant>,
        step: std::time::Duration,
    }

    impl crate::retry::Clock for StepClock {
        fn now(&self) -> std::time::Instant {
            let t = self.now.get();
            self.now.set(t + self.step);
            t
        }

        fn sleep(&self, d: std::time::Duration) {
            self.now.set(self.now.get() + d);
        }
    }

    /// 构造真实 v3 库（完整 v1–v3 结构）：升级到 v4 会先做备份并建立迁移
    /// 事务，覆盖 migrate 的备份与事务路径。
    fn seed_v3_history(path: &Path) {
        let conn = Connection::open(path).unwrap();
        conn.pragma_update(None, "journal_mode", "WAL").unwrap();
        for (version, sql) in MIGRATIONS {
            if *version <= 3 {
                conn.execute_batch(sql).unwrap();
            }
        }
        conn.pragma_update(None, "user_version", 3).unwrap();
    }

    #[test]
    fn antigravity_v5_upgrade_keeps_facts_and_backs_up_once() {
        let dir = unique_temp_dir("agy-v5");
        let path = dir.join("history.db");
        {
            let mut conn = Connection::open(&path).unwrap();
            conn.pragma_update(None, "journal_mode", "WAL").unwrap();
            let tx = conn.transaction().unwrap();
            for (version, sql) in MIGRATIONS.iter().filter(|(version, _)| *version <= 5) {
                if *version == 5 {
                    migrate_v5_columns(&tx).unwrap();
                } else {
                    tx.execute_batch(sql).unwrap();
                }
            }
            tx.execute_batch(
                "INSERT INTO usage_events(id, event_key, app, ts_seconds, ts_nanos,
                      model_raw, model_identity, identity_revision, session_id, record_id,
                      project_key, session_initial_cwd, event_cwd,
                      input_tokens, output_tokens, cache_write_tokens, cache_read_tokens,
                      origin_rank, observed_at_utc, observed_at_seconds, observed_at_nanos,
                      parser_revision, cache_write_5m, cache_write_1h)
                 VALUES(42, 'native-fixture', 'claude-code', 1760000000, 0, 'synthetic', 'synthetic',
                        1, 'session', 'request', '/project', '/project', '/project/sub',
                        '80', '3', '9', '2', 1, '2025-10-09T08:53:20Z', 1760000000, 0,
                        3, '4', '5');
                 INSERT INTO event_aliases(event_id, app, identity_scheme, identity_value)
                 VALUES(42, 'claude-code', 'claude-message', 'session|request');
                 INSERT INTO event_origins(event_id, origin_kind, origin_key, app, parser_revision)
                 VALUES(42, 'native_file', 'native-fixture', 'claude-code', 3);
                 INSERT INTO history_meta(key, value) VALUES('generation', '11');
                 PRAGMA user_version = 5;",
            )
            .unwrap();
            tx.commit().unwrap();
        }

        let check_facts = |db: &HistoryDb| {
            assert_eq!(db.schema_version().unwrap(), 6);
            assert_eq!(db.generation().unwrap(), 11);
            assert_eq!(db.meta("max_event_id").unwrap().as_deref(), Some("42"));
            let events = db.stored_events().unwrap();
            assert_eq!(events.len(), 1);
            assert_eq!(events[0].id, 42);
            assert_eq!(events[0].tokens.input, 80);
            assert_eq!(events[0].tokens.cache_write_5m, 4);
            assert_eq!(events[0].tokens.cache_write_1h, 5);
            for (table, column, value) in [
                ("event_aliases", "identity_value", "session|request"),
                ("event_origins", "origin_key", "native-fixture"),
            ] {
                let count: i64 = db
                    .conn
                    .query_row(
                        &format!("SELECT COUNT(*) FROM {table} WHERE event_id=42 AND {column}=?1"),
                        [value],
                        |row| row.get(0),
                    )
                    .unwrap();
                assert_eq!(count, 1);
            }
            let observations: i64 = db
                .conn
                .query_row("SELECT COUNT(*) FROM event_file_observations", [], |row| {
                    row.get(0)
                })
                .unwrap();
            assert_eq!(observations, 0);
        };
        check_facts(&HistoryDb::open(&path).unwrap());
        let backup = path.with_extension("db.backup-v5");
        let before = std::fs::read(&backup).unwrap();
        let pre_upgrade =
            Connection::open_with_flags(&backup, rusqlite::OpenFlags::SQLITE_OPEN_READ_ONLY)
                .unwrap();
        let version: i64 = pre_upgrade
            .pragma_query_value(None, "user_version", |row| row.get(0))
            .unwrap();
        assert_eq!(version, 5);
        drop(pre_upgrade);
        check_facts(&HistoryDb::open(&path).unwrap());
        assert_eq!(std::fs::read(backup).unwrap(), before);
        assert_eq!(
            std::fs::read_dir(dir)
                .unwrap()
                .filter_map(|entry| entry.ok())
                .filter(|entry| {
                    entry
                        .file_name()
                        .to_string_lossy()
                        .starts_with("history.db.backup-")
                })
                .count(),
            1
        );
    }

    fn antigravity_write(file: &str, step: u64, input: u64, project: Option<&str>) -> EventWrite {
        let key = format!("native|antigravity-cli|{file}|{step}|{input:016x}");
        let mut event = collected_model_write(&key, "synthetic");
        event.app = AgentKind::parse("antigravity-cli").unwrap();
        event.session_id = Some("synthetic-conversation".into());
        event.record_id = Some(step.to_string());
        event.tokens = TokenCounts {
            input,
            ..Default::default()
        };
        event.project_key = project.map(str::to_owned);
        event.session_initial_cwd = project.map(|path| format!("{path}/initial"));
        event.event_cwd = project.map(|path| format!("{path}/event"));
        event.origins[0].app = event.app;
        event.aliases = vec![EventAlias {
            app: event.app,
            scheme: "antigravity-cli-step".into(),
            value: format!("synthetic-conversation|{step}"),
        }];
        event
    }

    #[test]
    fn antigravity_per_file_corrections_recompute_current_winner_and_project() {
        let db = HistoryDb::open(Path::new(":memory:")).unwrap();
        let p = "C:/synthetic-p/brain/conversation/transcript.jsonl";
        let q = "C:/synthetic-q/brain/conversation/transcript.jsonl";
        for (writes, input, project) in [
            (vec![antigravity_write(p, 1, 100, None)], 100, None),
            (
                vec![antigravity_write(q, 1, 70, Some("/A"))],
                100,
                Some("/A"),
            ),
            (vec![antigravity_write(p, 1, 80, None)], 80, Some("/A")),
            (
                vec![antigravity_write(q, 1, 70, Some("/B"))],
                80,
                Some("/B"),
            ),
            (vec![antigravity_write(p, 1, 60, None)], 70, Some("/B")),
            (vec![antigravity_write(q, 1, 50, None)], 60, Some("/B")),
        ] {
            db.write_collected_batch(&writes).unwrap();
            let events = db.stored_events().unwrap();
            assert_eq!(events.len(), 1);
            assert_eq!(events[0].id, 1);
            assert_eq!(events[0].tokens.input, input);
            assert_eq!(events[0].project_key.as_deref(), project);
            assert_eq!(
                events[0].session_initial_cwd,
                project.map(|v| format!("{v}/initial"))
            );
            assert_eq!(events[0].event_cwd, project.map(|v| format!("{v}/event")));
        }
    }

    fn antigravity_registration(path: &str, fingerprint: &str) -> SourceFileRecord {
        SourceFileRecord {
            key: SourceFileKey {
                app: AgentKind::parse("antigravity-cli").unwrap(),
                root: "C:/synthetic".into(),
                path: path.into(),
            },
            fingerprint: fingerprint.into(),
            size_bytes: 80,
            mtime_ms: 100,
            context_revision: "context".into(),
            last_success_utc: None,
            stats: Default::default(),
        }
    }

    fn nm04_write(file: &str, input: u64, model: &str) -> EventWrite {
        let mut event = antigravity_write(file, 5, input, Some("/synthetic-project"));
        event.model_raw = model.into();
        event.model_identity = crate::model_identity::ModelIdentity::parse(model).identity_key();
        event.tokens.output = 9;
        event.tokens.cache_write = 21;
        event.tokens.cache_read = 13;
        event
    }

    #[test]
    fn nm04_model_selection_is_independent_from_four_bucket_and_identity_winner() {
        let db = HistoryDb::open(Path::new(":memory:")).unwrap();
        let p = "C:/synthetic-p/brain/transcript.jsonl";
        let q = "C:/synthetic-q/brain/transcript.jsonl";
        let r = "C:/synthetic-r/brain/transcript.jsonl";
        let p_unknown = nm04_write(p, 80, "unknown");
        let p_known = nm04_write(p, 80, "provider/Model-X");
        let q_known = nm04_write(q, 70, "provider/Model-Y");
        let r_known = nm04_write(r, 65, "provider/Model-Loser");
        db.write_collected_batch(&[p_unknown.clone(), q_known.clone(), r_known])
            .unwrap();
        let original = db.stored_events().unwrap().pop().unwrap();
        assert_eq!(original.model_raw, q_known.model_raw);
        assert_eq!(original.model_identity, q_known.model_identity);
        assert_eq!(original.tokens, p_unknown.tokens);
        assert_eq!(original.event_key, p_unknown.event_key);
        let old_gen = db.generation().unwrap();

        let report = db
            .write_collected_batch(std::slice::from_ref(&p_known))
            .unwrap();
        assert_eq!(report.events.updated, 1);
        assert_eq!(report.events.aliases_added, 0);
        assert_eq!(report.events.origins_added, 0);
        assert_eq!(db.generation().unwrap(), old_gen + 1);
        let confirmed = db.stored_events().unwrap().pop().unwrap();
        assert_eq!(
            confirmed,
            StoredEvent {
                model_raw: p_known.model_raw.clone(),
                model_identity: p_known.model_identity.clone(),
                ..original
            }
        );
        assert_eq!(db.count("event_aliases").unwrap(), 1);
        assert_eq!(db.count("event_origins").unwrap(), 3);

        // Explicitly retract the winner. Token selection and model selection
        // independently move to the surviving confirmed observations.
        db.write_collected_batch_with_retractions(
            &[],
            &[EventRetraction {
                strong_id: "synthetic-conversation|5".into(),
                source_file: p.into(),
            }],
            &[],
        )
        .unwrap();
        let survivor = db.stored_events().unwrap().pop().unwrap();
        assert_eq!(survivor.id, confirmed.id);
        assert_eq!(survivor.event_key, q_known.event_key);
        assert_eq!(survivor.tokens, q_known.tokens);
        assert_eq!(survivor.model_raw, q_known.model_raw);
        assert_eq!(survivor.model_identity, q_known.model_identity);
    }

    #[test]
    fn nm04_retains_per_file_confirmation_and_rolls_back_new_evidence_and_roots() {
        let dir = unique_temp_dir("agy-native-model-fault");
        let path = dir.join("history.db");
        let p = "C:/synthetic/p.jsonl";
        let q = "C:/synthetic-other/q.jsonl";
        let p_known = nm04_write(p, 80, "provider/Model-X");
        let p_correction = nm04_write(p, 80, "provider/Model-Z");
        let p_unknown = nm04_write(p, 80, "UnKnOwN");
        let q_known = nm04_write(q, 70, "provider/Model-Y");
        let mut previous = antigravity_registration(p, "same-transcript");
        previous.context_revision = "native-confirmed".into();
        let old_gen;
        let confirmed;
        let mut unavailable = previous.clone();
        unavailable.key.root = "C:/synthetic/alternate-root".into();
        unavailable.context_revision = "native-unavailable".into();
        let mut corrected = unavailable.clone();
        corrected.context_revision = "native-corrected".into();
        {
            let db = HistoryDb::open(&path).unwrap();
            db.write_collected_batch_with_retractions(
                &[p_known.clone(), q_known],
                &[],
                std::slice::from_ref(&previous),
            )
            .unwrap();
            old_gen = db.generation().unwrap();
            confirmed = db.stored_events().unwrap().pop().unwrap();
            assert_eq!(confirmed.model_raw, p_known.model_raw);

            let report = db
                .write_collected_batch_with_retractions(
                    std::slice::from_ref(&p_unknown),
                    &[],
                    std::slice::from_ref(&unavailable),
                )
                .unwrap();
            assert_eq!(report.events.changed_events(), 0);
            assert_eq!(db.generation().unwrap(), old_gen);
            assert_eq!(
                db.stored_events().unwrap().as_slice(),
                std::slice::from_ref(&confirmed)
            );
            let model_pair: (String, String) = db.conn.query_row(
                "SELECT model_raw,model_identity FROM event_file_observations WHERE event_id=?1 AND source_file=?2",
                params![confirmed.id, p],
                |row| Ok((row.get(0)?, row.get(1)?)),
            ).unwrap();
            assert_eq!(
                model_pair,
                (p_known.model_raw.clone(), p_known.model_identity.clone())
            );
            let files = db.source_files().unwrap();
            assert_eq!(files.len(), 2);
            assert!(
                files
                    .iter()
                    .any(|f| f.key == previous.key && f.fingerprint.is_empty())
            );
            assert!(files.iter().any(|f| f.key == unavailable.key
                && f.context_revision == unavailable.context_revision
                && f.fingerprint == unavailable.fingerprint));
            db.conn
                .execute_batch(
                    "CREATE TRIGGER reject_fixture_native_model BEFORE UPDATE ON source_files
                   WHEN NEW.context_revision = 'native-corrected'
                   BEGIN SELECT RAISE(ABORT, 'fixture native model fault'); END;",
                )
                .unwrap();
            let failure = db.write_collected_batch_with_retractions(
                std::slice::from_ref(&p_correction),
                &[],
                std::slice::from_ref(&corrected),
            );
            assert!(
                failure
                    .unwrap_err()
                    .to_string()
                    .contains("fixture native model fault")
            );
        }
        let db = HistoryDb::open(&path).unwrap();
        assert_eq!(db.generation().unwrap(), old_gen);
        assert_eq!(
            db.stored_events().unwrap().as_slice(),
            std::slice::from_ref(&confirmed)
        );
        let model_pair: (String, String) = db.conn.query_row(
            "SELECT model_raw,model_identity FROM event_file_observations WHERE event_id=?1 AND source_file=?2",
            params![confirmed.id, p],
            |row| Ok((row.get(0)?, row.get(1)?)),
        ).unwrap();
        assert_eq!(model_pair, (p_known.model_raw, p_known.model_identity));
        assert!(db.source_files().unwrap().iter().any(
            |f| f.key == unavailable.key && f.context_revision == unavailable.context_revision
        ));
        db.conn
            .execute_batch("DROP TRIGGER reject_fixture_native_model")
            .unwrap();
        let correction = || {
            db.write_collected_batch_with_retractions(
                std::slice::from_ref(&p_correction),
                &[],
                std::slice::from_ref(&corrected),
            )
            .unwrap()
        };
        let report = correction();
        assert_eq!(report.events.updated, 1);
        assert_eq!(report.events.aliases_added, 0);
        assert_eq!(report.events.origins_added, 0);
        assert_eq!(db.generation().unwrap(), old_gen + 1);
        let newest = db.stored_events().unwrap().pop().unwrap();
        assert_eq!(
            newest,
            StoredEvent {
                model_raw: p_correction.model_raw.clone(),
                model_identity: p_correction.model_identity.clone(),
                ..confirmed
            }
        );
        assert_eq!(correction().events.changed_events(), 0);
        assert_eq!(db.generation().unwrap(), old_gen + 1);
    }

    #[test]
    fn nm04_moved_winner_without_evidence_keeps_historic_pair_until_new_confirmation() {
        let db = HistoryDb::open(Path::new(":memory:")).unwrap();
        let prior = "C:/synthetic-before/transcript.jsonl";
        let moved = "C:/synthetic-after/transcript.jsonl";
        let old_write = nm04_write(prior, 80, "provider/Model-X");
        let new_write = nm04_write(moved, 80, "unknown");
        db.write_collected_batch(std::slice::from_ref(&old_write))
            .unwrap();
        let original = db.stored_events().unwrap().pop().unwrap();
        db.write_collected_batch_with_retractions(
            std::slice::from_ref(&new_write),
            &[EventRetraction {
                strong_id: "synthetic-conversation|5".into(),
                source_file: prior.into(),
            }],
            &[],
        )
        .unwrap();
        let restored = db.stored_events().unwrap().pop().unwrap();
        assert_eq!(restored.id, original.id);
        assert_eq!(restored.event_key, new_write.event_key);
        assert_eq!(restored.tokens, original.tokens);
        assert_eq!(restored.model_raw, original.model_raw);
        assert_eq!(restored.model_identity, original.model_identity);
        let unknown_observation: String = db.conn.query_row(
            "SELECT model_raw FROM event_file_observations WHERE event_id=?1 AND source_file=?2",
            params![restored.id, moved],
            |row| row.get(0),
        ).unwrap();
        assert_eq!(
            unknown_observation, "unknown",
            "history must not turn another file's old model into current evidence"
        );
        let new_proof = nm04_write(moved, 80, "provider/Model-Z");
        db.write_collected_batch(std::slice::from_ref(&new_proof))
            .unwrap();
        let corrected = db.stored_events().unwrap().pop().unwrap();
        assert_eq!(corrected.id, original.id);
        assert_eq!(corrected.event_key, new_write.event_key);
        assert_eq!(corrected.tokens, original.tokens);
        assert_eq!(corrected.model_raw, new_proof.model_raw);
        assert_eq!(corrected.model_identity, new_proof.model_identity);
    }

    #[test]
    fn nm05_hot_replay_does_not_keep_unconfirmed_historical_models() {
        let p = "C:/synthetic/main/brain/transcript.jsonl";
        let q = "C:/synthetic/replica/brain/transcript.jsonl";
        for (legacy_raw, legacy_identity, replica_raw, expected) in [
            ("", "", "provider/---", "unknown"),
            (
                "ORCHESTRATOR-CARBON",
                "orchestratorcarbon",
                "gemini-flash-worker-agy",
                "unknown",
            ),
            (
                "Gemini Pro Orchestrator Argon",
                "geminiproorchestratorargon",
                "provider/Real-Model",
                "provider/Real-Model",
            ),
            ("None", "none", "unknown", "unknown"),
            ("provider/model", "", "orchestrator-neon", "unknown"),
        ] {
            let db = HistoryDb::open(Path::new(":memory:")).unwrap();
            let p_before = nm04_write(p, 80, "provider/old-model");
            let q_before = nm04_write(q, 70, replica_raw);
            db.write_collected_batch(&[p_before.clone(), nm04_write(q, 70, "provider/seed")])
                .unwrap();
            let before = db.stored_events().unwrap().pop().unwrap();
            // Emulate v6 rows from the old parser, then reparse only P under
            // the repaired context. Q may still have a current legacy observation.
            db.conn
                .execute(
                    "UPDATE usage_events SET model_raw=?1, model_identity=?2 WHERE id=?3",
                    params![legacy_raw, legacy_identity, before.id],
                )
                .unwrap();
            for (file, raw, identity) in [
                (p, legacy_raw, legacy_identity),
                (q, replica_raw, q_before.model_identity.as_str()),
            ] {
                db.conn.execute(
                    "UPDATE event_file_observations SET model_raw=?1, model_identity=?2 WHERE event_id=?3 AND source_file=?4",
                    params![raw, identity, before.id, file],
                ).unwrap();
            }
            let old_gen = db.generation().unwrap();
            let write = nm04_write(p, 80, "UnKnOwN");
            let mut registration = antigravity_registration(p, "same-transcript");
            registration.context_revision = "nm-corrected".into();
            let collect = || {
                db.write_collected_batch_with_retractions(
                    std::slice::from_ref(&write),
                    &[],
                    std::slice::from_ref(&registration),
                )
                .unwrap()
            };
            let change = collect();
            assert_eq!(change.events.updated, 1, "legacy model: {legacy_raw:?}");
            assert_eq!(change.events.aliases_added, 0);
            assert_eq!(change.events.origins_added, 0);
            assert_eq!(db.generation().unwrap(), old_gen + 1);
            let current = db.stored_events().unwrap().pop().unwrap();
            let expected_identity =
                crate::model_identity::ModelIdentity::parse(expected).identity_key();
            assert_eq!(
                current,
                StoredEvent {
                    model_raw: expected.into(),
                    model_identity: expected_identity,
                    ..before.clone()
                },
                "legacy model: {legacy_raw:?}"
            );
            let reloaded: (String, String) = db.conn.query_row(
                "SELECT model_raw,model_identity FROM event_file_observations WHERE event_id=?1 AND source_file=?2",
                params![before.id, p],
                |r| Ok((r.get(0)?, r.get(1)?)),
            ).unwrap();
            assert_eq!(reloaded, ("unknown".into(), "unknown".into()));
            assert_eq!(collect().events.changed_events(), 0);
            assert_eq!(db.generation().unwrap(), old_gen + 1);
        }
    }

    #[test]
    fn fingerprint_only_batch_registers_without_advancing_generation() {
        let db = HistoryDb::open(Path::new(":memory:")).unwrap();
        let record = SourceFileRecord {
            key: SourceFileKey {
                app: AgentKind::ClaudeCode,
                root: "C:/synthetic".into(),
                path: "C:/synthetic/p.jsonl".into(),
            },
            fingerprint: "fixture".into(),
            size_bytes: 80,
            mtime_ms: 100,
            context_revision: "context".into(),
            last_success_utc: None,
            stats: Default::default(),
        };
        let baseline = db.generation().unwrap();
        let report = db
            .write_collected_batch_with_retractions(&[], &[], std::slice::from_ref(&record))
            .unwrap();
        assert_eq!(report.events.changed_events(), 0);
        assert_eq!(db.generation().unwrap(), baseline);
        let files = db.source_files().unwrap();
        assert_eq!(files.len(), 1);
        assert_eq!(files[0].fingerprint, record.fingerprint);
    }

    #[test]
    fn antigravity_retraction_recomputes_or_deletes_once_and_never_reuses_id() {
        let db = HistoryDb::open(Path::new(":memory:")).unwrap();
        let p = "C:/synthetic/p.jsonl";
        let q = "C:/synthetic/q.jsonl";
        let write = |file, step, value| antigravity_write(file, step, value, None);
        db.write_collected_batch(&[write(p, 1, 9), write(p, 2, 80), write(q, 2, 70)])
            .unwrap();
        assert_eq!(
            db.stored_events()
                .unwrap()
                .iter()
                .map(|e| e.id)
                .collect::<Vec<_>>(),
            [1, 2]
        );
        let old_gen = db.generation().unwrap();
        let retract = |file: &str| EventRetraction {
            strong_id: "synthetic-conversation|2".into(),
            source_file: file.into(),
        };
        let report = db
            .write_collected_batch_with_retractions(
                &[],
                &[retract(p)],
                &[antigravity_registration(p, "P=0")],
            )
            .unwrap();
        assert_eq!(report.events.updated, 1);
        assert_eq!(report.events.deleted, 0);
        assert_eq!(report.events.changed_events(), 1);
        assert_eq!(db.generation().unwrap(), old_gen + 1);
        assert_eq!(db.stored_events().unwrap()[1].tokens.input, 70);
        let report = db
            .write_collected_batch_with_retractions(
                &[],
                &[retract(q)],
                &[antigravity_registration(q, "Q=0")],
            )
            .unwrap();
        assert_eq!(report.events.deleted, 1);
        assert_eq!(report.events.changed_events(), 1);
        assert_eq!(db.generation().unwrap(), old_gen + 2);
        assert_eq!(db.count("usage_events").unwrap(), 1);
        for table in ["event_aliases", "event_origins", "event_file_observations"] {
            let count: i64 = db
                .conn
                .query_row(
                    &format!("SELECT COUNT(*) FROM {table} WHERE event_id=2"),
                    [],
                    |row| row.get(0),
                )
                .unwrap();
            assert_eq!(count, 0);
        }
        let report = db
            .write_collected_batch_with_retractions(
                &[],
                &[retract(q)],
                &[antigravity_registration(q, "Q revised")],
            )
            .unwrap();
        assert_eq!(report.events.changed_events(), 0);
        assert_eq!(db.generation().unwrap(), old_gen + 2);
        assert_eq!(
            db.source_files()
                .unwrap()
                .into_iter()
                .find(|f| f.key.path == q)
                .unwrap()
                .fingerprint,
            "Q revised"
        );
        db.write_collected_batch(&[collected_model_write("unrelated", "another-model")])
            .unwrap();
        db.write_collected_batch(&[write(p, 3, 99)]).unwrap();
        let mut ids = db
            .stored_events()
            .unwrap()
            .iter()
            .map(|e| e.id)
            .collect::<Vec<_>>();
        ids.sort_unstable();
        assert_eq!(ids, [1, 3, 4]);
    }

    #[test]
    fn antigravity_fingerprint_write_fault_rolls_back_retraction_and_generation() {
        let dir = unique_temp_dir("agy-fingerprint-fault");
        let path = dir.join("history.db");
        let file = "C:/synthetic/p.jsonl";
        let previous = antigravity_registration(file, "P=80");
        let baseline;
        {
            let db = HistoryDb::open(&path).unwrap();
            db.write_collected_batch_with_retractions(
                &[antigravity_write(file, 1, 80, None)],
                &[],
                std::slice::from_ref(&previous),
            )
            .unwrap();
            baseline = db.generation().unwrap();
            db.conn
                .execute_batch(
                    "CREATE TRIGGER reject_fixture_fingerprint BEFORE UPDATE ON source_files
                   WHEN NEW.fingerprint = 'P=0'
                   BEGIN SELECT RAISE(ABORT, 'fixture fingerprint fault'); END;",
                )
                .unwrap();
            let failure = db
                .write_collected_batch_with_retractions(
                    &[],
                    &[EventRetraction {
                        strong_id: "synthetic-conversation|1".into(),
                        source_file: file.into(),
                    }],
                    &[antigravity_registration(file, "P=0")],
                )
                .unwrap_err();
            assert!(format!("{failure:#}").contains("fixture fingerprint fault"));
        }
        let reopened = HistoryDb::open(&path).unwrap();
        assert_eq!(reopened.stored_events().unwrap()[0].tokens.input, 80);
        assert_eq!(reopened.generation().unwrap(), baseline);
        assert_eq!(
            reopened.source_files().unwrap()[0].fingerprint,
            previous.fingerprint
        );
        assert_eq!(reopened.meta("max_event_id").unwrap().as_deref(), Some("1"));
    }

    fn unique_temp_dir(tag: &str) -> PathBuf {
        let dir = std::env::temp_dir().join(format!(
            "tokenscope-{tag}-{}-{}",
            std::process::id(),
            std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .map(|d| d.as_nanos())
                .unwrap_or(0)
        ));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        dir
    }

    #[test]
    fn opened_history_keeps_resident_timeout() {
        let dir = unique_temp_dir("resident-timeout");
        let db = HistoryDb::open(&dir.join("history.db")).unwrap();
        let timeout: i64 = db
            .conn
            .pragma_query_value(None, "busy_timeout", |r| r.get(0))
            .unwrap();
        assert_eq!(timeout, 5000);
        drop(db);
        std::fs::remove_dir_all(dir).unwrap();
    }

    #[test]
    fn slow_successful_history_open_outlives_retry_deadline() {
        let dir = unique_temp_dir("slow-open");
        let clock = StepClock {
            now: std::cell::Cell::new(std::time::Instant::now()),
            step: std::time::Duration::from_secs(3),
        };
        let db = HistoryDb::open_with_clock(&dir.join("history.db"), &clock).unwrap();
        let timeout: i64 = db
            .conn
            .pragma_query_value(None, "busy_timeout", |r| r.get(0))
            .unwrap();
        assert_eq!(timeout, 5000);
        drop(db);
        std::fs::remove_dir_all(dir).unwrap();
    }

    #[test]
    fn latest_history_opens_without_writer_lock() {
        let dir = unique_temp_dir("latest-no-write");
        let path = dir.join("history.db");
        let holder = HistoryDb::open(&path).unwrap();
        holder.set_meta(META_GENERATION, "42").unwrap();
        holder.conn.execute_batch("BEGIN IMMEDIATE").unwrap();
        let start = std::time::Instant::now();
        let opened = HistoryDb::open(&path).and_then(|db| {
            let generation = db.read_snapshot()?.generation()?;
            Ok((db, generation))
        });
        let elapsed = start.elapsed();
        // 先解除锁，再断言，失败也不遗留持锁连接。
        holder.conn.execute_batch("ROLLBACK").unwrap();
        let (db, generation) = opened.unwrap();
        assert!(elapsed < std::time::Duration::from_secs(1), "{elapsed:?}");
        assert_eq!(generation, 42);
        drop(db);
        drop(holder);
        std::fs::remove_dir_all(dir).unwrap();
    }

    #[test]
    fn latest_history_repairs_each_missing_meta_without_overwrite() {
        for missing in [
            META_GENERATION,
            META_PARSER_REVISION,
            META_IDENTITY_REVISION,
            META_CREATED_UTC,
        ] {
            let dir = unique_temp_dir("missing-meta");
            let path = dir.join("history.db");
            let db = HistoryDb::open(&path).unwrap();
            for key in [
                META_GENERATION,
                META_PARSER_REVISION,
                META_IDENTITY_REVISION,
                META_CREATED_UTC,
            ] {
                db.set_meta(key, "42").unwrap();
            }
            db.conn
                .execute("DELETE FROM history_meta WHERE key = ?1", [missing])
                .unwrap();
            drop(db);
            let db = HistoryDb::open(&path).unwrap();
            for key in [
                META_GENERATION,
                META_PARSER_REVISION,
                META_IDENTITY_REVISION,
                META_CREATED_UTC,
            ] {
                let value = db.meta(key).unwrap().expect("缺失键必须补齐");
                if key != missing {
                    assert_eq!(value, "42", "不得覆盖既有键 {key}");
                }
            }
            drop(db);
            std::fs::remove_dir_all(dir).unwrap();
        }
    }

    /// 备份即使超过重试截止时间，成功路径仍应完成迁移。
    #[test]
    fn backup_outliving_retry_deadline_still_migrates() {
        let _ = take_trace();
        let dir = unique_temp_dir("backup-budget");
        let path = dir.join("history.db");
        seed_v3_history(&path);
        // 仅在真实备份文件生成后跨过截止时间，避免在 WAL 阶段就提前失败。
        struct BackupClock {
            start: std::time::Instant,
            backup: PathBuf,
        }
        impl crate::retry::Clock for BackupClock {
            fn now(&self) -> std::time::Instant {
                if self.backup.exists() {
                    self.start + std::time::Duration::from_secs(3)
                } else {
                    self.start
                }
            }
            fn sleep(&self, _: std::time::Duration) {
                panic!("无竞争的成功备份路径不得重试");
            }
        }
        let clock = BackupClock {
            start: std::time::Instant::now(),
            backup: path.with_extension("db.backup-v3"),
        };
        let db = HistoryDb::open_with_clock(&path, &clock).unwrap();
        let trace = take_trace();
        assert!(trace.iter().any(|t| t == "backup_done"), "{trace:?}");
        assert!(
            crate::retry::Clock::now(&clock)
                >= clock.start + crate::retry::CONCURRENT_INIT_RETRY_BUDGET,
            "备份完成后时钟必须已越过重试截止时间"
        );
        assert!(trace.iter().any(|t| t == "tx_busy_ms=5000"), "{trace:?}");
        assert!(path.with_extension("db.backup-v3").exists());
        let conn = Connection::open(&path).unwrap();
        assert_eq!(
            conn.pragma_query_value(None, "user_version", |r| r.get::<_, i64>(0))
                .unwrap(),
            HISTORY_SCHEMA_VERSION,
            "成功备份后应完成升级"
        );
        drop(conn);
        drop(db);
        let _ = std::fs::remove_dir_all(&dir);
    }

    /// 打开流程推进时钟（步进假时钟）时，迁移事务仍使用固定 5000ms 锁等待值。
    #[test]
    fn migration_transaction_keeps_resident_timeout_after_backup() {
        let _ = take_trace();
        let dir = unique_temp_dir("backup-partial-budget");
        let path = dir.join("history.db");
        seed_v3_history(&path);
        let clock = StepClock {
            now: std::cell::Cell::new(std::time::Instant::now()),
            step: std::time::Duration::from_millis(100),
        };
        let db = HistoryDb::open_with_clock(&path, &clock).expect("部分消耗预算内应完成升级");
        let trace = take_trace();
        let value = |prefix: &str| -> Option<u128> {
            trace
                .iter()
                .find_map(|t| t.strip_prefix(prefix)?.trim().parse().ok())
        };
        assert!(
            trace.iter().any(|t| t == "backup_done"),
            "必须经过备份：{trace:?}"
        );
        let tx_busy = value("tx_busy_ms=").expect("必须建立迁移事务");
        assert_eq!(tx_busy, 5000, "事务使用固定常驻等待值");
        assert_eq!(
            db.schema_version().unwrap(),
            HISTORY_SCHEMA_VERSION,
            "升级应完成"
        );
        drop(db);
        let _ = std::fs::remove_dir_all(&dir);
    }
}
