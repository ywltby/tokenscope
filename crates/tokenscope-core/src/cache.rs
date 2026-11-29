//! 缓存层（M4）：`~/.tokenscope/cache.db` 按文件指纹缓存解析产物。
//!
//! **缓存是纯优化，不是事实源**：任何故障（打不开/损坏/被锁）都向上返回
//! `Err`，由 report 管线降级为全量内存扫描并告警，数字不受影响。
//! 失效粒度 = 文件级：`(size, mtime_ms)` 变化即整文件重解析。

use std::path::Path;

use anyhow::{Context, Result};
use rusqlite::{Connection, OptionalExtension};

use crate::model::AgentKind;
use crate::retry::CACHE_BUSY_TIMEOUT;
use crate::source::FileParse;

/// 缓存文件身份（R05 + A03）：agent + 规范化根目录 + 规范化文件路径 +
/// 解析上下文修订。四者共同决定"这份解析产物对谁可见"。
pub struct FileKey<'a> {
    pub path: &'a str,
    pub agent: AgentKind,
    pub root: &'a str,
    /// 影响解析结果的**外部配置**修订（如 Claude 项目映射）；无此依赖传空串。
    pub context_rev: &'a str,
}

pub struct Cache {
    conn: Connection,
}

/// 与文件指纹对应的缓存命中产物。
pub struct CachedFile {
    pub parse: FileParse,
}

pub struct CacheStats {
    pub files: u64,
    pub events: u64,
}

/// 解析语义版本（B5 前置/B1 依赖）：版本不符的缓存必须整体失效——否则
/// 解析规则升级后旧缓存继续供数（R04）。递增记录：v2 = Codex cache_write
/// 语义修复（input = raw − cached − cache_write）；v3 = Codex 项目身份改
/// 完整 cwd（C2/R03）+ Claude 项目相对路径；
/// v4 = 缓存身份纳入来源上下文（R05）：文件键 = agent + 规范化根目录 +
/// 规范化文件路径——旧 v3 行无 root 维度，整体失效重建。
/// SF08：恢复路径新增桶边界校验——旧版本缓存可能存有越界事件，
/// 递增版本整体清空重建（源日志不删）。
/// v6 = Codex 仅额度通知不再计坏行，重解析以清除旧 bad_lines 误报。
/// v7 = 项目映射修订纳入缓存身份（A03）：Claude 的 slug 身份会按账户配置
///（`~/.claude.json` 的 projects）解析为真实路径，外部配置变化不改变日志
/// 指纹——必须按映射修订区分命中，否则旧归属会一直被复用。
/// v8 = 项目身份口径统一（A06）：Claude 改为会话初始 cwd、Codex 改为归一化
/// cwd、两者与映射解析出的真实路径共用同一 key——旧行里的项目身份是另一种
/// 口径，必须整体失效重解析（否则升级后仍按旧 slug 分组）。
/// v9 = 项目根归并（B02/B03）：`project` 改为"当前项目根"（子目录归并、越界
/// 成新项目），并新增 `session_initial_cwd` / `event_cwd` 两个目录上下文字段——
/// 旧行的 `project` 是按会话首值/轮次精确取值，与归并语义不同，必须重解析。
/// v10 = 上下文解析修复（第三轮审查）：Codex 上下文字段类型异常不再阻断会话
/// 边界（旧结果里新会话的事件被算到旧会话/旧项目）、file URI 点段与 NUL 拒绝、
/// UNC 与 URI 主机大小写统一、POSIX 尾空格不再被 trim——这些修复改变了事件
/// 内容（session_id / project），旧缓存必须整体失效重解析。
/// v11 = H02 纳入全部用量：Claude 子代理（`isSidechain`）用量不再排除、事件
/// 携带源文件内 0-based 行序（历史库来源定位用）——旧行的"子代理被跳过"是
/// 另一种口径，必须整体失效重解析（旧缓存里的 sidechain 用量无从恢复，
/// 由源日志重解析补上）。
///
/// `pub`：供 [`crate::persistent_format`] 汇总持久格式指纹（UP03）；字符串值
/// 与写入缓存的字节完全一致，可见性变化不影响缓存内容或失效语义。
pub const SCHEMA_VERSION: &str = "12";

fn fingerprint(size: u64, mtime_ms: i64) -> (i64, i64) {
    // u64 → i64 存库；实际文件大小远小于 i64 上限。
    (size as i64, mtime_ms)
}

pub fn mtime_ms(path: &Path) -> Result<i64> {
    let meta =
        std::fs::metadata(path).with_context(|| format!("读取元数据失败: {}", path.display()))?;
    let t = meta
        .modified()
        .with_context(|| format!("读取修改时间失败: {}", path.display()))?;
    Ok(t.duration_since(std::time::UNIX_EPOCH)
        .map(|d| d.as_millis() as i64)
        .unwrap_or(0))
}

/// 仅测试用：迁移事务中途注入失败以验证原子回滚（不增加生产配置）。
/// 按库路径作用域——并行测试里其他测试的 Cache::open 不受影响。
#[cfg(test)]
static TEST_MIGRATION_FAIL_PATH: std::sync::Mutex<Option<std::path::PathBuf>> =
    std::sync::Mutex::new(None);

/// 测试注入：仅对指定库文件的迁移在提交前失败。
#[cfg(test)]
fn test_inject_migration_fail(path: &Path) -> Result<()> {
    if let Some(p) = TEST_MIGRATION_FAIL_PATH
        .lock()
        .unwrap_or_else(|e| e.into_inner())
        .as_ref()
        && p.as_path() == path
    {
        anyhow::bail!("注入的迁移失败（仅测试）");
    }
    Ok(())
}

impl Cache {
    pub fn open(path: &Path) -> Result<Self> {
        Self::open_with_busy_timeout(path, crate::retry::CONCURRENT_INIT_RETRY_BUDGET)
    }

    fn open_with_busy_timeout(path: &Path, budget: std::time::Duration) -> Result<Self> {
        // 并发首次初始化：另一连接可能正在同一库上做 WAL 切换/迁移，本连接
        // 会在「开始缓存初始化事务」处拿到 SQLITE_READONLY（2026-10-19：
        // v3 库并发打开 100 次 2 次失败，extended=8，立即返回）。与历史库
        // 同一取舍：重试整个打开序列（每次新建连接重置连接状态）；绝对
        // deadline 只在本层创建一次，仅约束失败后的下一次重试。
        let clock = crate::retry::RealClock;
        let deadline = crate::retry::Deadline::new(&clock, budget);
        crate::retry::retry_until(
            &deadline,
            &clock,
            crate::retry::CONCURRENT_INIT_RETRY_BACKOFF,
            || Self::open_once(path, &deadline, &clock),
        )
    }

    fn open_once(
        path: &Path,
        deadline: &crate::retry::Deadline,
        clock: &dyn crate::retry::Clock,
    ) -> Result<Self> {
        if let Some(dir) = path.parent() {
            std::fs::create_dir_all(dir)
                .with_context(|| format!("创建缓存目录失败: {}", dir.display()))?;
        }
        let mut conn =
            Connection::open(path).with_context(|| format!("打开缓存失败: {}", path.display()))?;
        // WAL 切换需要短暂独占，且 SQLite 不为该切换调用 busy handler——
        // 并发打开时对方连接可能正持锁/切换；**每次尝试内部**都恢复固定
        // busy_timeout，再在同一绝对 deadline 内小步重试（内层不
        // 重算）。并发首次初始化时同样会拿到 SQLITE_READONLY，与
        // DatabaseBusy 同一判定。
        crate::retry::retry_until(
            deadline,
            clock,
            crate::retry::CONCURRENT_INIT_RETRY_BACKOFF,
            || {
                crate::retry::apply_busy_timeout(&conn, CACHE_BUSY_TIMEOUT)?;
                Ok(conn.pragma_update(None, "journal_mode", "WAL")?)
            },
        )
        .context("设置 WAL 日志模式失败")?;
        conn.pragma_update(None, "foreign_keys", "ON")
            .context("启用外键约束失败")?;
        // 初始化事务（BEGIN IMMEDIATE 等写锁）前恢复固定 busy_timeout。
        crate::retry::apply_busy_timeout(&conn, CACHE_BUSY_TIMEOUT)?;
        // F01：结构迁移收敛为单一写事务。真实 v3 库的 files 没有 root 列，
        // 必须先在事务内读取版本、把旧派生表整体 drop 后再建当前结构——
        // 任一步失败整体回滚，绝不出现"新索引 + 旧表"的半迁移状态
        //（修复前先建含 root 的索引，旧库连续报 no such column: root）。
        // IMMEDIATE 写事务：并发打开在事务内重新判断版本，串行完成迁移。
        let tx = conn
            .transaction_with_behavior(rusqlite::TransactionBehavior::Immediate)
            .context("开始缓存初始化事务失败")?;
        tx.execute_batch(
            "CREATE TABLE IF NOT EXISTS meta (
                key TEXT PRIMARY KEY,
                value TEXT NOT NULL
            );",
        )?;
        // 损坏 meta 的读取异常保持诊断可见，不再吞成"首次启动"。
        let stored: Option<String> = tx
            .query_row(
                "SELECT value FROM meta WHERE key = 'schema_version'",
                [],
                |r| r.get(0),
            )
            .optional()
            .context("读取缓存 schema 版本失败")?;
        if stored.as_deref() != Some(SCHEMA_VERSION) {
            if stored.is_some() {
                log::warn!(
                    "缓存解析版本变化（{:?} → {SCHEMA_VERSION}），清空重建",
                    stored
                );
            }
            // 只重建 TokenScope 自有派生表：先 events（引用 files），再 files
            //（索引随表删除）；不删除数据库文件/WAL/原始日志。健康当前版
            // 库不走此分支，不重复清空。
            tx.execute("DROP TABLE IF EXISTS events", [])?;
            tx.execute("DROP TABLE IF EXISTS files", [])?;
        }
        tx.execute_batch(
            "CREATE TABLE IF NOT EXISTS files (
                id INTEGER PRIMARY KEY,
                path TEXT NOT NULL,
                root TEXT NOT NULL DEFAULT '',
                agent TEXT NOT NULL,
                size INTEGER NOT NULL,
                mtime_ms INTEGER NOT NULL,
                context_rev TEXT NOT NULL DEFAULT '',
                lines_seen INTEGER NOT NULL DEFAULT 0,
                bad_lines INTEGER NOT NULL DEFAULT 0,
                skipped_sidechain INTEGER NOT NULL DEFAULT 0,
                skipped_synthetic INTEGER NOT NULL DEFAULT 0,
                skipped_zero_usage INTEGER NOT NULL DEFAULT 0,
                skipped_no_model INTEGER NOT NULL DEFAULT 0,
                ignored_token_usage_record INTEGER NOT NULL DEFAULT 0
            );
            CREATE TABLE IF NOT EXISTS events (
                file_id INTEGER NOT NULL REFERENCES files(id) ON DELETE CASCADE,
                ts TEXT NOT NULL,
                record_id TEXT NOT NULL DEFAULT '',
                model TEXT NOT NULL,
                session_id TEXT NOT NULL,
                project TEXT NOT NULL,
                session_initial_cwd TEXT,
                event_cwd TEXT,
                line INTEGER NOT NULL DEFAULT 0,
                input INTEGER NOT NULL,
                output INTEGER NOT NULL,
                cache_write INTEGER NOT NULL,
                cache_read INTEGER NOT NULL,
                cache_write_5m INTEGER,
                cache_write_1h INTEGER
            );
            CREATE INDEX IF NOT EXISTS idx_events_file ON events(file_id);
            CREATE UNIQUE INDEX IF NOT EXISTS idx_files_identity
                ON files(agent, root, path);",
        )?;
        // 提交前的测试注入点：版本与表结构一起回滚。
        #[cfg(test)]
        test_inject_migration_fail(path)?;
        tx.execute(
            "INSERT INTO meta(key, value) VALUES('schema_version', ?1)
             ON CONFLICT(key) DO UPDATE SET value = excluded.value",
            [SCHEMA_VERSION],
        )?;
        tx.commit()?;
        crate::retry::apply_busy_timeout(&conn, CACHE_BUSY_TIMEOUT)?;
        Ok(Self { conn })
    }

    /// 命中：指纹一致**且来源上下文（agent + 根目录 + 解析上下文修订）一致**
    /// 才返回缓存产物。R05：SQL 真正过滤 agent/root——不同来源类型或根目录的
    /// 解析产物互不可见，杜绝"旧事件改标 agent"与"换根沿用旧项目名"。
    /// A03：`context_rev` 承载可变外部配置（Claude 项目映射）的修订——配置一变
    /// 就未命中并重新解析，日志指纹不必变化。
    /// 文件行与事件行包在同一个读事务里（R04）：并发清理/写入时读到的是
    /// 单一快照，不会出现"有文件行无事件行"的半截命中。
    pub fn lookup_file(
        &self,
        key: &FileKey<'_>,
        size: u64,
        mtime_ms: i64,
    ) -> Result<Option<CachedFile>> {
        let (size, mtime_ms) = fingerprint(size, mtime_ms);
        let size_s = size.to_string();
        let mtime_s = mtime_ms.to_string();
        let tx = self.conn.unchecked_transaction()?;
        let row = {
            let mut stmt = tx.prepare(
                "SELECT id, lines_seen, bad_lines, skipped_sidechain, skipped_synthetic,
                        skipped_zero_usage, skipped_no_model, ignored_token_usage_record
                 FROM files
                 WHERE path = ?1 AND agent = ?2 AND root = ?3 AND size = ?4 AND mtime_ms = ?5
                       AND context_rev = ?6",
            )?;
            stmt.query_row(
                rusqlite::params![
                    key.path,
                    key.agent.as_str(),
                    key.root,
                    size_s,
                    mtime_s,
                    key.context_rev
                ],
                |r| {
                    Ok((
                        r.get::<_, i64>(0)?,
                        r.get::<_, i64>(1)?,
                        r.get::<_, i64>(2)?,
                        r.get::<_, i64>(3)?,
                        r.get::<_, i64>(4)?,
                        r.get::<_, i64>(5)?,
                        r.get::<_, i64>(6)?,
                        r.get::<_, i64>(7)?,
                    ))
                },
            )
            .optional()?
        };
        let Some((id, lines_seen, bad_lines, sidechain, synthetic, zero, no_model, tur)) = row
        else {
            return Ok(None);
        };
        let mut events = Vec::new();
        let restored_bad_lines;
        {
            let mut stmt = tx.prepare(
                "SELECT ts, record_id, model, session_id, project, session_initial_cwd, event_cwd,
                        line, input, output, cache_write, cache_read,
                        cache_write_5m, cache_write_1h
                 FROM events WHERE file_id = ?1 ORDER BY rowid",
            )?;
            let rows = stmt.query_map([id], |r| {
                Ok((
                    r.get::<_, String>(0)?,
                    r.get::<_, String>(1)?,
                    r.get::<_, String>(2)?,
                    r.get::<_, String>(3)?,
                    r.get::<_, String>(4)?,
                    r.get::<_, Option<String>>(5)?,
                    r.get::<_, Option<String>>(6)?,
                    r.get::<_, i64>(7)?,
                    r.get::<_, i64>(8)?,
                    r.get::<_, i64>(9)?,
                    r.get::<_, i64>(10)?,
                    r.get::<_, i64>(11)?,
                    r.get::<_, Option<i64>>(12)?,
                    r.get::<_, Option<i64>>(13)?,
                ))
            })?;
            let mut stats_bad = 0u64;
            for row in rows {
                let (
                    ts,
                    record_id,
                    model,
                    session_id,
                    project,
                    session_initial_cwd,
                    event_cwd,
                    line,
                    input,
                    output,
                    cw,
                    cr,
                    w5,
                    w1,
                ) = row?;
                // N03：负数是坏数据而不是合法零值——受检拒绝该行（计
                // bad_lines），不用 `.max(0)` 把坏值伪装成 0 混进用量。
                if line < 0
                    || input < 0
                    || output < 0
                    || cw < 0
                    || cr < 0
                    || w5.map(|v| v < 0).unwrap_or(false)
                    || w1.map(|v| v < 0).unwrap_or(false)
                {
                    stats_bad += 1;
                    continue;
                }
                let event = crate::model::UsageEvent {
                    ts: ts
                        .parse()
                        .map_err(|e| anyhow::anyhow!("缓存时间戳解析失败: {e}"))?,
                    agent: key.agent,
                    model,
                    session_id,
                    project,
                    session_initial_cwd,
                    event_cwd,
                    record_id,
                    claude_copy: None,
                    codex_response: None,
                    codex_legacy_origin: None,
                    source_path: key.path.to_string(),
                    line: line as u64,
                    input_tokens: input as u64,
                    output_tokens: output as u64,
                    cache_write_tokens: cw as u64,
                    cache_read_tokens: cr as u64,
                    // N18：两列都非 NULL 才是可信分档；和 != 总量的旧行按
                    // 未知处理（防御，validate_buckets 也会拦）。
                    cache_write_5m: match (w5, w1) {
                        (Some(a), Some(b)) if (a + b) as u64 == cw as u64 => a as u64,
                        _ => 0,
                    },
                    cache_write_1h: match (w5, w1) {
                        (Some(a), Some(b)) if (a + b) as u64 == cw as u64 => b as u64,
                        _ => 0,
                    },
                    cache_write_split_known: matches!((w5, w1),
                        (Some(a), Some(b)) if (a + b) as u64 == cw as u64),
                };
                // SF08：缓存恢复与适配器解析经过同一桶校验边界——旧缓存中
                // 不合法事件不得绕过新检查（拒绝并计 bad_lines，不回绕）。
                if event.validate_buckets().is_err() {
                    stats_bad += 1;
                    continue;
                }
                events.push(event);
            }
            restored_bad_lines = stats_bad;
        }
        drop(tx);
        let mut stats = crate::source::CollectStats {
            lines_seen: lines_seen.max(0) as u64,
            bad_lines: bad_lines.max(0) as u64 + restored_bad_lines,
            skipped_sidechain: sidechain.max(0) as u64,
            skipped_synthetic: synthetic.max(0) as u64,
            skipped_zero_usage: zero.max(0) as u64,
            skipped_no_model: no_model.max(0) as u64,
            ignored_token_usage_record: tur.max(0) as u64,
            ..crate::source::CollectStats::default()
        };
        stats.events = events.len() as u64;
        Ok(Some(CachedFile {
            parse: FileParse {
                stats,
                events,
                ..FileParse::default()
            },
        }))
    }

    /// 测试专用（#[doc(hidden)]）：执行原生 SQL——集成测试模拟"旧版本
    /// 缓存中的越界数据"用（新 store 路径会拒绝该组合）。
    #[doc(hidden)]
    pub fn execute_raw_for_tests(&self, sql: &str, params: &[i64]) -> Result<usize> {
        let n = self
            .conn
            .execute(sql, rusqlite::params_from_iter(params.iter()))?;
        Ok(n)
    }

    pub fn store_file(
        &self,
        key: &FileKey<'_>,
        size: u64,
        mtime_ms: i64,
        parse: &FileParse,
    ) -> Result<()> {
        let (size, mtime_ms) = fingerprint(size, mtime_ms);
        let tx = self.conn.unchecked_transaction()?;
        // R05：身份键 = (agent, root, path)。删除旧行也按完整身份——
        // 不同上下文的同路径行互不覆盖。A03：解析上下文修订不是身份维度，
        // 而是命中条件——同一文件的解析产物只保留最新修订一份（否则旧修订的
        // 行会永久堆积且永不再命中）。
        tx.execute(
            "DELETE FROM files WHERE path = ?1 AND agent = ?2 AND root = ?3",
            rusqlite::params![key.path, key.agent.as_str(), key.root],
        )?;
        tx.execute(
            "INSERT INTO files(path, agent, root, context_rev, size, mtime_ms, lines_seen,
                               bad_lines, skipped_sidechain, skipped_synthetic,
                               skipped_zero_usage, skipped_no_model, ignored_token_usage_record)
             VALUES(?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8, ?9, ?10, ?11, ?12, ?13)",
            rusqlite::params![
                key.path,
                key.agent.as_str(),
                key.root,
                key.context_rev,
                size,
                mtime_ms,
                parse.stats.lines_seen as i64,
                parse.stats.bad_lines as i64,
                parse.stats.skipped_sidechain as i64,
                parse.stats.skipped_synthetic as i64,
                parse.stats.skipped_zero_usage as i64,
                parse.stats.skipped_no_model as i64,
                parse.stats.ignored_token_usage_record as i64,
            ],
        )?;
        let file_id: i64 = tx.query_row(
            "SELECT id FROM files WHERE path = ?1 AND agent = ?2 AND root = ?3",
            rusqlite::params![key.path, key.agent.as_str(), key.root],
            |r| r.get(0),
        )?;
        let mut stmt = tx.prepare(
            "INSERT INTO events(file_id, ts, record_id, model, session_id, project,
                                session_initial_cwd, event_cwd, line, input, output,
                                cache_write, cache_read, cache_write_5m, cache_write_1h)
             VALUES(?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8, ?9, ?10, ?11, ?12, ?13, ?14, ?15)",
        )?;
        for e in &parse.events {
            // SF08：入库前受检转换——超出 i64 的 token 值不得经缓存往返
            // 回绕"洗白"（store 失败 = 该文件不缓存，下次重新解析）。
            let conv = |v: u64| -> anyhow::Result<i64> {
                i64::try_from(v).map_err(|_| {
                    anyhow::anyhow!("token 计数超出缓存可表示范围（ refusing 回绕存储）")
                })
            };
            let input = conv(e.input_tokens)?;
            let output = conv(e.output_tokens)?;
            let cw = conv(e.cache_write_tokens)?;
            let cr = conv(e.cache_read_tokens)?;
            // N18：可信分档才落列（两键齐且和 == 总量由解析层保证）；
            // 未知分档写 NULL，绝不把「未知」伪装成 0。
            let (w5, w1) = if e.cache_write_split_known {
                (Some(conv(e.cache_write_5m)?), Some(conv(e.cache_write_1h)?))
            } else {
                (None, None)
            };
            if e.validate_buckets().is_err() {
                anyhow::bail!("事件桶组合不可表示，拒绝写入缓存");
            }
            stmt.execute(rusqlite::params![
                file_id,
                e.ts.to_string(),
                e.record_id,
                e.model,
                e.session_id,
                e.project,
                e.session_initial_cwd,
                e.event_cwd,
                e.line as i64,
                input,
                output,
                cw,
                cr,
                w5,
                w1,
            ])?;
        }
        drop(stmt);
        tx.commit()?;
        Ok(())
    }

    /// 清除**指定 agent** 范围内不再存在的文件缓存行，返回清除数（B5/F06）。
    /// 此前全局 purge：查看单 agent 时 keep_paths 只含该来源，其余来源的
    /// 缓存被整体清除再重建（全部→Claude→全部 会反复重解析 Codex）。
    /// 调用方约定：发现失败（errors 非空或根目录缺失）的来源不调用——
    /// 无法区分"已删除"与"暂时读不到"，绝不因发现失败清缓存。
    pub fn purge_agent(&self, agent: AgentKind, root: &str, keep: &[String]) -> Result<usize> {
        // R05：清理只作用于 (agent, root) 上下文——换根后旧上下文的行由
        // keep 缺失自然清出，但绝不波及其他 agent/上下文。
        let mut stmt = self
            .conn
            .prepare("SELECT id, path FROM files WHERE agent = ?1 AND root = ?2")?;
        let rows = stmt.query_map(rusqlite::params![agent.as_str(), root], |r| {
            Ok((r.get::<_, i64>(0)?, r.get::<_, String>(1)?))
        })?;
        let mut stale = Vec::new();
        for r in rows {
            let (id, path) = r?;
            if !keep.contains(&path) {
                stale.push(id);
            }
        }
        drop(stmt);
        let mut deleted = 0;
        for id in stale {
            // events 由 ON DELETE CASCADE 级联清除。
            self.conn.execute("DELETE FROM files WHERE id = ?1", [id])?;
            deleted += 1;
        }
        Ok(deleted)
    }

    pub fn stats(&self) -> Result<CacheStats> {
        let files: i64 = self
            .conn
            .query_row("SELECT COUNT(*) FROM files", [], |r| r.get(0))?;
        let events: i64 = self
            .conn
            .query_row("SELECT COUNT(*) FROM events", [], |r| r.get(0))?;
        Ok(CacheStats {
            files: files.max(0) as u64,
            events: events.max(0) as u64,
        })
    }

    pub fn clear(&self) -> Result<()> {
        // 事务化（R04）：两表清空要么全部生效要么全部不生效。
        let tx = self.conn.unchecked_transaction()?;
        tx.execute("DELETE FROM events", [])?;
        tx.execute("DELETE FROM files", [])?;
        tx.commit()?;
        Ok(())
    }
}

/// H03：遗留缓存的一条事件（旧版本 `events` 行的直接形态；`line` 仅 v11+
/// 缓存存在，更早版本无从得知，记 0）。
#[derive(Debug, Clone)]
pub struct LegacyEvent {
    pub ts: String,
    pub record_id: String,
    pub model: String,
    pub session_id: String,
    pub project: String,
    pub session_initial_cwd: Option<String>,
    pub event_cwd: Option<String>,
    pub line: u64,
    pub input: u64,
    pub output: u64,
    pub cache_write: u64,
    pub cache_read: u64,
    /// N18：5m/1h 缓存写分项；`cache_write_split_known == false` 时恒 0
    /// （旧缓存行没有分项列 → 未知）。
    pub cache_write_5m: u64,
    pub cache_write_1h: u64,
    pub cache_write_split_known: bool,
}

/// H03：遗留缓存的一个文件及其事件（旧版本 `files` 行 + 其 `events` 行）。
#[derive(Debug, Clone)]
pub struct LegacyCacheFile {
    pub app: AgentKind,
    pub root: String,
    pub path: String,
    pub context_revision: String,
    pub size: u64,
    pub mtime_ms: i64,
    pub events: Vec<LegacyEvent>,
    /// N03：读取阶段因负数字段被拒绝的行数（诊断进迁移报告，不静默丢弃）。
    pub rejected: u64,
}

/// 旧缓存的 agent 写法兼容：v3 时代存的是 `claude`（不是 `claude-code`），
/// 其余按现行解析（未知值仍明确报错，不猜）。
fn parse_legacy_agent(raw: &str) -> Result<AgentKind> {
    match raw {
        "claude" => Ok(AgentKind::ClaudeCode),
        other => AgentKind::parse(other).map_err(|e| anyhow::anyhow!("{e}")),
    }
}

/// H03：以**只读**方式读取遗留缓存的可迁内容——绝不触发 `Cache::open` 的
/// 版本重建或清空（迁移必须发生在任何旧版本重建/purge 之前，见计划 §6）。
///
/// 缺表（全新/空文件）返回空集合；库不可读或结构不完整返回明确错误，
/// 由调用方决定是否放弃迁移（放弃只影响"补齐旧数据"，不影响新采集）。
pub fn read_legacy_cache(path: &Path) -> Result<Vec<LegacyCacheFile>> {
    let conn = Connection::open_with_flags(
        path,
        rusqlite::OpenFlags::SQLITE_OPEN_READ_ONLY | rusqlite::OpenFlags::SQLITE_OPEN_NO_MUTEX,
    )
    .with_context(|| format!("只读打开遗留缓存失败: {}", path.display()))?;
    let mut tables = Vec::new();
    {
        let mut stmt = conn.prepare("SELECT name FROM sqlite_master WHERE type = 'table'")?;
        let rows = stmt.query_map([], |r| r.get::<_, String>(0))?;
        for r in rows {
            tables.push(r?);
        }
    }
    if !tables.iter().any(|t| t == "files") || !tables.iter().any(|t| t == "events") {
        log::debug!("遗留缓存无 files/events 表，视为无可迁内容");
        return Ok(Vec::new());
    }
    let has_line = {
        let mut stmt = conn.prepare("PRAGMA table_info(events)")?;
        let rows = stmt.query_map([], |r| r.get::<_, String>(1))?;
        let mut names = Vec::new();
        for r in rows {
            names.push(r?);
        }
        names.iter().any(|n| n == "line")
    };
    // H03/N03：v3 时代的旧缓存缺 root / context_rev / session_initial_cwd /
    // event_cwd / line 等后增列——按列探测兜底空值，"仅迁合法字段"，缺列不
    // 阻止整库迁移（此前对缺列旧结构直接报错，违背可重试迁移的语义）。
    let files_cols: std::collections::HashSet<String> = {
        let mut stmt = conn.prepare("PRAGMA table_info(files)")?;
        let rows = stmt.query_map([], |r| r.get::<_, String>(1))?;
        let mut names = std::collections::HashSet::new();
        for r in rows {
            names.insert(r?);
        }
        names
    };
    let events_cols: std::collections::HashSet<String> = {
        let mut stmt = conn.prepare("PRAGMA table_info(events)")?;
        let rows = stmt.query_map([], |r| r.get::<_, String>(1))?;
        let mut names = std::collections::HashSet::new();
        for r in rows {
            names.insert(r?);
        }
        names
    };
    let file_root_expr = if files_cols.contains("root") {
        "root"
    } else {
        "''"
    };
    let file_crev_expr = if files_cols.contains("context_rev") {
        "context_rev"
    } else {
        "''"
    };
    let line_expr = if has_line { "line" } else { "0" };
    let sic_expr = if events_cols.contains("session_initial_cwd") {
        "session_initial_cwd"
    } else {
        "NULL"
    };
    let ecwd_expr = if events_cols.contains("event_cwd") {
        "event_cwd"
    } else {
        "NULL"
    };
    // N18：v12 起缓存带分项列；旧缓存缺列 = 分项未知。
    let w5_expr = if events_cols.contains("cache_write_5m") {
        "cache_write_5m"
    } else {
        "NULL"
    };
    let w1_expr = if events_cols.contains("cache_write_1h") {
        "cache_write_1h"
    } else {
        "NULL"
    };
    let mut out = Vec::new();
    let mut files_stmt = conn.prepare(&format!(
        "SELECT id, agent, {file_root_expr}, path, {file_crev_expr}, size, mtime_ms
         FROM files ORDER BY id"
    ))?;
    let files: Vec<(i64, String, String, String, String, i64, i64)> = files_stmt
        .query_map([], |r| {
            Ok((
                r.get(0)?,
                r.get(1)?,
                r.get(2)?,
                r.get(3)?,
                r.get(4)?,
                r.get(5)?,
                r.get(6)?,
            ))
        })?
        .collect::<rusqlite::Result<_>>()?;
    drop(files_stmt);
    for (file_id, agent, root, file_path, context_rev, size, mtime) in files {
        let agent = parse_legacy_agent(&agent)?;
        let sql = format!(
            "SELECT ts, record_id, model, session_id, project, {sic_expr}, {ecwd_expr},
                    {line_expr}, input, output, cache_write, cache_read,
                    {w5_expr}, {w1_expr}
             FROM events WHERE file_id = ?1 ORDER BY rowid"
        );
        let mut stmt = conn.prepare(&sql)?;
        let rows = stmt.query_map([file_id], |r| {
            Ok((
                r.get::<_, String>(0)?,
                r.get::<_, String>(1)?,
                r.get::<_, String>(2)?,
                r.get::<_, String>(3)?,
                r.get::<_, String>(4)?,
                r.get::<_, Option<String>>(5)?,
                r.get::<_, Option<String>>(6)?,
                r.get::<_, i64>(7)?,
                r.get::<_, i64>(8)?,
                r.get::<_, i64>(9)?,
                r.get::<_, i64>(10)?,
                r.get::<_, i64>(11)?,
                r.get::<_, Option<i64>>(12)?,
                r.get::<_, Option<i64>>(13)?,
            ))
        })?;
        let mut events = Vec::new();
        let mut rejected = 0u64;
        for r in rows {
            let (
                ts,
                record_id,
                model,
                session_id,
                project,
                session_initial_cwd,
                event_cwd,
                line,
                input,
                output,
                cw,
                cr,
                w5,
                w1,
            ) = r?;
            // N03：负数是坏数据而不是合法零值——受检拒绝该行并计诊断，
            // 不用 `.max(0)` 把坏值伪装成 0 混进用量。
            if line < 0 || input < 0 || output < 0 || cw < 0 || cr < 0 {
                rejected += 1;
                log::debug!(
                    "遗留缓存拒绝负数字段行（{}）：line={line} input={input} output={output} cw={cw} cr={cr}",
                    file_path
                );
                continue;
            }
            events.push(LegacyEvent {
                ts,
                record_id,
                model,
                session_id,
                project,
                session_initial_cwd,
                event_cwd,
                line: line as u64,
                input: input as u64,
                output: output as u64,
                cache_write: cw as u64,
                cache_read: cr as u64,
                cache_write_5m: match (w5, w1) {
                    (Some(a), Some(b)) if (a + b) as u64 == cw as u64 => a as u64,
                    _ => 0,
                },
                cache_write_1h: match (w5, w1) {
                    (Some(a), Some(b)) if (a + b) as u64 == cw as u64 => b as u64,
                    _ => 0,
                },
                cache_write_split_known: matches!((w5, w1),
                    (Some(a), Some(b)) if (a + b) as u64 == cw as u64),
            });
        }
        out.push(LegacyCacheFile {
            app: agent,
            root,
            path: file_path,
            context_revision: context_rev,
            size: size.max(0) as u64,
            mtime_ms: mtime,
            events,
            rejected,
        });
    }
    Ok(out)
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::model::{AgentKind, UsageEvent};
    use std::path::PathBuf;
    use std::sync::atomic::{AtomicBool, Ordering};

    fn tmp_dir(tag: &str) -> PathBuf {
        let d = std::env::temp_dir().join(format!("tokenscope-cache-{tag}-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&d);
        std::fs::create_dir_all(&d).unwrap();
        d
    }

    /// 用真实 v3 DDL fixture（3109678 版）合成旧结构库：files 无 root 列、
    /// path 独占唯一、meta 版本 = 3、含一条合成事件。
    fn seed_v3(path: &Path) {
        let sql = include_str!("../tests/fixtures/cache/schema-v3.sql");
        let conn = rusqlite::Connection::open(path).unwrap();
        conn.execute_batch(sql).unwrap();
    }

    /// files 表当前列名（结构断言用）。
    fn files_columns(path: &Path) -> Vec<String> {
        let raw = rusqlite::Connection::open(path).unwrap();
        let mut stmt = raw.prepare("PRAGMA table_info(files)").unwrap();
        let cols = stmt
            .query_map([], |r| r.get::<_, String>(1))
            .unwrap()
            .map(|x| x.unwrap())
            .collect();
        drop(stmt);
        cols
    }

    /// A03：测试默认的解析上下文修订（多数用例不区分映射修订）。
    const CTX: &str = "test-ctx";

    /// 便利包装：固定上下文修订的写入（`.unwrap()` 语义与原调用一致）。
    fn store(
        c: &Cache,
        path: &str,
        agent: AgentKind,
        root: &str,
        size: u64,
        mtime: i64,
        parse: &FileParse,
    ) -> Result<()> {
        c.store_file(&file_key(path, agent, root), size, mtime, parse)
    }

    /// 便利包装：固定上下文修订的命中查询。
    fn lookup(
        c: &Cache,
        path: &str,
        agent: AgentKind,
        root: &str,
        size: u64,
        mtime: i64,
    ) -> Result<Option<CachedFile>> {
        c.lookup_file(&file_key(path, agent, root), size, mtime)
    }

    fn file_key<'a>(path: &'a str, agent: AgentKind, root: &'a str) -> FileKey<'a> {
        FileKey {
            path,
            agent,
            root,
            context_rev: CTX,
        }
    }

    fn parse_with(n: usize) -> FileParse {
        let events = (0..n)
            .map(|i| UsageEvent {
                ts: format!("2026-07-17T15:{:02}:00Z", i).parse().unwrap(),
                agent: AgentKind::Codex,
                model: "m".into(),
                session_id: "s".into(),
                project: "p".into(),
                session_initial_cwd: Some("C:/p".into()),
                event_cwd: Some("C:/p/sub".into()),
                record_id: String::new(),
                claude_copy: None,
                codex_response: None,
                codex_legacy_origin: None,
                line: 0,
                source_path: String::new(),
                input_tokens: i as u64 + 1,
                output_tokens: 1,
                cache_write_tokens: 0,
                cache_read_tokens: 0,
                cache_write_5m: 0,
                cache_write_1h: 0,
                cache_write_split_known: false,
            })
            .collect();
        let stats = crate::source::CollectStats {
            lines_seen: n as u64,
            events: n as u64,
            ..crate::source::CollectStats::default()
        };
        FileParse {
            stats,
            events,
            ..FileParse::default()
        }
    }

    #[test]
    fn repaired_semantics_require_cache_migration() {
        // 第三轮审查：上下文解析修复（Codex 会话边界、file URI 点段/NUL、
        // UNC 与 URI 主机大小写、POSIX 尾空格）改变了事件内容——v9 缓存里的
        // session_id / project 是修复前的产物，必须整体失效重解析。
        let dir = tmp_dir("semantics-v10");
        let path = dir.join("cache.db");
        let c = Cache::open(&path).unwrap();
        store(
            &c,
            "a.jsonl",
            AgentKind::Codex,
            "root",
            10,
            100,
            &parse_with(2),
        )
        .unwrap();
        assert_eq!(c.stats().unwrap().events, 2);
        drop(c);
        let raw = rusqlite::Connection::open(&path).unwrap();
        raw.execute("UPDATE meta SET value='9' WHERE key='schema_version'", [])
            .unwrap();
        drop(raw);
        let c = Cache::open(&path).unwrap();
        assert_eq!(c.stats().unwrap().files, 0, "v9 缓存必须整体失效");
        assert_eq!(c.stats().unwrap().events, 0);
        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn project_identity_version_reparses_legacy_rows() {
        // A06：项目身份口径统一（Claude 会话初始 cwd / 映射解析、Codex 归一化
        // cwd）改变了解析产物——旧版本缓存必须整体失效重解析；升级后首次
        // 重解析的结果必须能被第二次打开热命中（迁移不是"每次重建"）。
        let dir = tmp_dir("identity-v8");
        let path = dir.join("cache.db");
        let c = Cache::open(&path).unwrap();
        store(
            &c,
            "a.jsonl",
            AgentKind::ClaudeCode,
            "root",
            10,
            100,
            &parse_with(2),
        )
        .unwrap();
        assert_eq!(c.stats().unwrap().events, 2);
        drop(c);
        // 模拟升级前的 v7 缓存（项目身份尚未统一）。
        let raw = rusqlite::Connection::open(&path).unwrap();
        raw.execute("UPDATE meta SET value='7' WHERE key='schema_version'", [])
            .unwrap();
        drop(raw);
        let c = Cache::open(&path).unwrap();
        assert_eq!(c.stats().unwrap().files, 0, "旧身份口径行必须整体失效");
        assert_eq!(c.stats().unwrap().events, 0);
        // 首次升级重解析后写入：第二次打开热命中且结果一致。
        store(
            &c,
            "a.jsonl",
            AgentKind::ClaudeCode,
            "root",
            10,
            100,
            &parse_with(2),
        )
        .unwrap();
        drop(c);
        let c = Cache::open(&path).unwrap();
        let hit = lookup(&c, "a.jsonl", AgentKind::ClaudeCode, "root", 10, 100)
            .unwrap()
            .expect("升级后的第二次打开必须热命中");
        assert_eq!(hit.parse.events.len(), 2);
        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn test_parser_version_invalidates_cache() {
        // B5（R04）：解析版本不符必须整体失效——修复前版本号只写不查，
        // 解析规则升级后旧缓存继续供数。
        let dir = tmp_dir("version");
        let path = dir.join("cache.db");
        let c = Cache::open(&path).unwrap();
        store(
            &c,
            "a.jsonl",
            AgentKind::Codex,
            "root",
            10,
            100,
            &parse_with(2),
        )
        .unwrap();
        assert_eq!(c.stats().unwrap().events, 2);
        drop(c);
        // 模拟 v5 缓存：仅额度通知的误报也必须随版本升级清除。
        let raw = rusqlite::Connection::open(&path).unwrap();
        raw.execute("UPDATE meta SET value='5' WHERE key='schema_version'", [])
            .unwrap();
        drop(raw);
        let c = Cache::open(&path).unwrap();
        assert_eq!(c.stats().unwrap().events, 0, "版本不符必须清空重建");
        assert_eq!(c.stats().unwrap().files, 0);
        // 失效后可正常重新入库。
        store(
            &c,
            "a.jsonl",
            AgentKind::Codex,
            "root",
            10,
            100,
            &parse_with(2),
        )
        .unwrap();
        assert_eq!(c.stats().unwrap().events, 2);
        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn test_purge_agent_scoped() {
        // B5（F06）：清理只作用于指定 agent——查看单 agent 不再清空其他来源。
        let dir = tmp_dir("purge");
        let c = Cache::open(&dir.join("cache.db")).unwrap();
        store(
            &c,
            "codex-a.jsonl",
            AgentKind::Codex,
            "root",
            1,
            1,
            &parse_with(1),
        )
        .unwrap();
        store(
            &c,
            "claude-a.jsonl",
            AgentKind::ClaudeCode,
            "root",
            2,
            2,
            &parse_with(3),
        )
        .unwrap();
        // 只清理 codex 的过期行：claude 行必须原样保留。
        let n = c
            .purge_agent(AgentKind::Codex, "root", &["kept.jsonl".to_string()])
            .unwrap();
        assert_eq!(n, 1);
        let st = c.stats().unwrap();
        assert_eq!(st.files, 1, "另一来源的缓存行不得被清理");
        assert_eq!(st.events, 3);
        // claude 自身范围：keep 中的行不清。
        let n = c
            .purge_agent(
                AgentKind::ClaudeCode,
                "root",
                &["claude-a.jsonl".to_string()],
            )
            .unwrap();
        assert_eq!(n, 0);
        assert_eq!(c.stats().unwrap().files, 1);
        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn test_cache_schema_invalidates_contextless_rows() {
        // R05：v3 旧行没有 root 维度 → schema v4 打开即整体失效。
        let dir = tmp_dir("schema-v4");
        let path = dir.join("cache.db");
        let c = Cache::open(&path).unwrap();
        store(
            &c,
            "a.jsonl",
            AgentKind::Codex,
            "root",
            1,
            1,
            &parse_with(2),
        )
        .unwrap();
        drop(c);
        // 模拟 v3：版本号改回 "3"。
        let raw = rusqlite::Connection::open(&path).unwrap();
        raw.execute("UPDATE meta SET value='3' WHERE key='schema_version'", [])
            .unwrap();
        drop(raw);
        let c = Cache::open(&path).unwrap();
        assert_eq!(c.stats().unwrap().files, 0, "v3 上下文缺失行必须清空");
        assert_eq!(c.stats().unwrap().events, 0);
        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn test_lookup_scoped_by_agent_and_root() {
        // R05：同路径不同 agent / 不同 root 的缓存行互不可见、互不覆盖。
        let dir = tmp_dir("identity");
        let c = Cache::open(&dir.join("cache.db")).unwrap();
        store(
            &c,
            "s.jsonl",
            AgentKind::ClaudeCode,
            "root-a",
            1,
            1,
            &parse_with(2),
        )
        .unwrap();
        // 同路径同 root 换 agent：未命中（不返回改标旧事件）
        assert!(
            lookup(&c, "s.jsonl", AgentKind::Codex, "root-a", 1, 1)
                .unwrap()
                .is_none()
        );
        // 同 agent 同路径换 root：未命中（不返回旧项目名解析）
        assert!(
            lookup(&c, "s.jsonl", AgentKind::ClaudeCode, "root-b", 1, 1)
                .unwrap()
                .is_none()
        );
        // 完整身份一致：命中
        assert!(
            lookup(&c, "s.jsonl", AgentKind::ClaudeCode, "root-a", 1, 1)
                .unwrap()
                .is_some()
        );
        // 换 agent 后写入不覆盖 claude 行（身份隔离共存）
        store(
            &c,
            "s.jsonl",
            AgentKind::Codex,
            "root-a",
            1,
            1,
            &parse_with(1),
        )
        .unwrap();
        assert_eq!(c.stats().unwrap().files, 2, "不同 agent 的同路径行共存");
        assert!(
            lookup(&c, "s.jsonl", AgentKind::ClaudeCode, "root-a", 1, 1)
                .unwrap()
                .is_some(),
            "原上下文行未被覆盖"
        );
        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn test_lookup_snapshot_all_or_nothing() {
        // B5（R04）：文件行与事件行同一读事务（WAL 快照）——并发 clear 期间
        // 每次命中要么完整要么不命中，绝不出现"有文件行无事件行"的半截命中。
        let dir = tmp_dir("snapshot");
        let path = dir.join("cache.db");
        let c = Cache::open(&path).unwrap();
        store(
            &c,
            "a.jsonl",
            AgentKind::Codex,
            "root",
            1,
            1,
            &parse_with(5),
        )
        .unwrap();
        let stop = std::sync::Arc::new(AtomicBool::new(false));
        let stop2 = stop.clone();
        let path2 = path.clone();
        let clearer = std::thread::spawn(move || {
            let c2 = Cache::open(&path2).unwrap();
            while !stop2.load(Ordering::Relaxed) {
                let _ = c2.clear();
            }
        });
        for _ in 0..200 {
            if let Some(hit) = lookup(&c, "a.jsonl", AgentKind::Codex, "root", 1, 1).unwrap() {
                assert_eq!(
                    hit.parse.events.len(),
                    5,
                    "命中必须完整（不得出现半截快照）"
                );
            }
        }
        stop.store(true, Ordering::Relaxed);
        clearer.join().unwrap();
        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn test_cache_migrates_real_v3_schema() {
        // F01：真实 v3 的 files 没有 root 列、path 独占唯一。打开必须先把
        // 旧结构整体迁移成当前结构，而不是先建含 root 的索引（修复前连续
        // 报 no such column: root，每次退回全量扫描）。
        let dir = tmp_dir("migrate-v3");
        let path = dir.join("cache.db");
        seed_v3(&path);

        let c = Cache::open(&path).unwrap();
        // v3 行无 root 维度：迁移即整体失效重建
        assert_eq!(c.stats().unwrap().files, 0, "v3 旧行必须整体失效");
        assert_eq!(c.stats().unwrap().events, 0);
        // 新结构确有 root 列
        let cols = files_columns(&path);
        assert!(
            cols.iter().any(|x| x == "root"),
            "迁移后 files 必须有 root 列: {cols:?}"
        );
        // 复合唯一键生效：同 path 不同 root/agent 可共存
        store(
            &c,
            "s.jsonl",
            AgentKind::ClaudeCode,
            "root-a",
            1,
            1,
            &parse_with(2),
        )
        .unwrap();
        store(
            &c,
            "s.jsonl",
            AgentKind::Codex,
            "root-a",
            1,
            1,
            &parse_with(1),
        )
        .unwrap();
        store(
            &c,
            "s.jsonl",
            AgentKind::ClaudeCode,
            "root-b",
            1,
            1,
            &parse_with(3),
        )
        .unwrap();
        assert_eq!(c.stats().unwrap().files, 3, "复合身份键必须允许上下文共存");
        drop(c);
        // 写入后重新打开能命中
        let c2 = Cache::open(&path).unwrap();
        assert!(
            lookup(&c2, "s.jsonl", AgentKind::ClaudeCode, "root-a", 1, 1)
                .unwrap()
                .is_some()
        );
        assert_eq!(c2.stats().unwrap().events, 6);
        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn test_cache_migration_is_atomic() {
        // 迁移中途失败 → 版本与表结构一起回滚：旧 v3 结构与数据原样保留，
        // 下一次打开（无注入）再完成迁移。失败注入仅测试提供。
        let dir = tmp_dir("migrate-atomic");
        let path = dir.join("cache.db");
        seed_v3(&path);

        TEST_MIGRATION_FAIL_PATH
            .lock()
            .unwrap_or_else(|e| e.into_inner())
            .replace(path.clone());
        let r = Cache::open(&path);
        TEST_MIGRATION_FAIL_PATH
            .lock()
            .unwrap_or_else(|e| e.into_inner())
            .take();
        assert!(r.is_err(), "注入失败必须使 open 返回可见降级错误");

        // 回滚后：旧结构（无 root）、版本仍 3、旧事件仍在
        let cols = files_columns(&path);
        assert!(
            !cols.iter().any(|x| x == "root"),
            "迁移失败必须整体回滚，不得留下半迁移结构: {cols:?}"
        );
        let raw = rusqlite::Connection::open(&path).unwrap();
        let v: String = raw
            .query_row(
                "SELECT value FROM meta WHERE key='schema_version'",
                [],
                |r| r.get(0),
            )
            .unwrap();
        assert_eq!(v, "3", "版本必须随迁移失败一起回滚");
        let n: i64 = raw
            .query_row("SELECT COUNT(*) FROM events", [], |r| r.get(0))
            .unwrap();
        assert_eq!(n, 1, "旧事件必须随回滚恢复");
        drop(raw);

        // 无注入的后续打开完成迁移
        let c = Cache::open(&path).unwrap();
        assert_eq!(c.stats().unwrap().files, 0);
        let cols = files_columns(&path);
        assert!(cols.iter().any(|x| x == "root"));
        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn test_cache_open_waits_for_slow_writer_with_test_budget() {
        let dir = tmp_dir("slow-writer");
        let path = dir.join("cache.db");
        let cache = Cache::open(&path).unwrap();
        drop(cache);
        let writer = Connection::open(&path).unwrap();
        writer.execute_batch("BEGIN IMMEDIATE").unwrap();
        let production_error = Cache::open(&path).err().expect("生产等待仍须有界失败");
        assert!(production_error.chain().any(|cause| matches!(
            cause.downcast_ref::<rusqlite::Error>(),
            Some(rusqlite::Error::SqliteFailure(f, _))
                if f.code == rusqlite::ErrorCode::DatabaseBusy
        )));
        let opener = std::thread::spawn(move || {
            Cache::open_with_busy_timeout(&path, std::time::Duration::from_secs(30))
        });
        // 明确超过生产的 2 秒等待上限，复现繁忙 Runner 上的慢持锁者。
        std::thread::sleep(std::time::Duration::from_millis(2200));
        writer.execute_batch("COMMIT").unwrap();
        opener.join().unwrap().expect("测试预算内释放锁后必须成功");
        drop(writer);
        std::fs::remove_dir_all(dir).ok();
    }

    /// 缓存初始化仍需要写锁：固定 2000ms 等待后返回类型化瞬态错误。
    /// 上界容许有限等待阶段及调度耗时，不把重试 deadline 当作 I/O 超时。
    #[test]
    fn open_lock_wait_uses_resident_timeout() {
        let dir = tmp_dir("lockwait");
        let path = dir.join("cache.db");
        let holder = Cache::open(&path).unwrap();
        let timeout: i64 = holder
            .conn
            .pragma_query_value(None, "busy_timeout", |r| r.get(0))
            .unwrap();
        assert_eq!(timeout, 2000, "常驻锁等待不得继承打开时的剩余预算");
        // 持有写锁：另一个 open 的 WAL 切换与初始化事务等待都会受阻。
        holder.conn.execute_batch("BEGIN IMMEDIATE").unwrap();
        let started = std::time::Instant::now();
        // Cache 未实现 Debug（不影响 unwrap_err）：用 match 取错误。
        let err = match Cache::open(&path) {
            Ok(_) => panic!("持锁期间 Cache::open 必须失败"),
            Err(e) => e,
        };
        let elapsed = started.elapsed();
        holder.conn.execute_batch("ROLLBACK").unwrap();
        std::fs::remove_dir_all(&dir).ok();

        assert!(
            crate::retry::is_concurrent_init_transient(&err),
            "持锁失败必须是类型化的瞬态错误：{err:#}"
        );
        let budget = std::time::Duration::from_millis(2000);
        assert!(
            elapsed >= budget.saturating_sub(std::time::Duration::from_millis(500)),
            "锁等待应接近预算（允许调度容差）：{elapsed:?}"
        );
        assert!(
            elapsed <= budget * 2 + std::time::Duration::from_secs(2),
            "锁等待不得远超预算（OS I/O 之外的有界等待）：{elapsed:?}"
        );
    }

    #[test]
    fn opened_cache_keeps_resident_timeout() {
        let dir = tmp_dir("resident-timeout");
        let db = Cache::open(&dir.join("cache.db")).unwrap();
        let timeout: i64 = db
            .conn
            .pragma_query_value(None, "busy_timeout", |r| r.get(0))
            .unwrap();
        assert_eq!(timeout, 2000);
        drop(db);
        std::fs::remove_dir_all(dir).unwrap();
    }

    #[test]
    fn slow_successful_cache_open_outlives_retry_deadline() {
        struct StepClock(std::cell::Cell<std::time::Instant>);
        impl crate::retry::Clock for StepClock {
            fn now(&self) -> std::time::Instant {
                let now = self.0.get();
                self.0.set(now + std::time::Duration::from_secs(3));
                now
            }
            fn sleep(&self, duration: std::time::Duration) {
                self.0.set(self.0.get() + duration);
            }
        }
        let dir = tmp_dir("slow-open");
        let clock = StepClock(std::cell::Cell::new(std::time::Instant::now()));
        let deadline =
            crate::retry::Deadline::new(&clock, crate::retry::CONCURRENT_INIT_RETRY_BUDGET);
        let db = Cache::open_once(&dir.join("cache.db"), &deadline, &clock).unwrap();
        let timeout: i64 = db
            .conn
            .pragma_query_value(None, "busy_timeout", |r| r.get(0))
            .unwrap();
        assert_eq!(timeout, 2000);
        drop(db);
        std::fs::remove_dir_all(dir).unwrap();
    }

    #[test]
    fn test_cache_concurrent_v3_open() {
        // 两个连接并发打开 v3 库：写事务内重判版本 + 串行迁移，不得交错出
        // 半迁移结构；两个打开都必须成功，结果为健康可用的当前版结构。
        let dir = tmp_dir("migrate-conc");
        let path = dir.join("cache.db");
        seed_v3(&path);

        let path2 = path.clone();
        // 本测试验证并发迁移的结构正确性，不要求共享 Runner 在 2 秒内调度完毕。
        // 只给测试连接更长的重试截止时间；每阶段锁等待仍固定 2000ms，
        // 生产打开仍使用 2 秒重试预算。
        let h1 = std::thread::spawn(move || {
            Cache::open_with_busy_timeout(&path, std::time::Duration::from_secs(30))
        });
        let h2 = std::thread::spawn(move || {
            Cache::open_with_busy_timeout(&path2, std::time::Duration::from_secs(30))
        });
        let c1 = h1.join().unwrap().expect("并发打开 1 必须成功");
        let c2 = h2.join().unwrap().expect("并发打开 2 必须成功");

        assert_eq!(c1.stats().unwrap().files, 0, "v3 旧行整体失效一次");
        store(
            &c1,
            "a.jsonl",
            AgentKind::Codex,
            "root",
            1,
            1,
            &parse_with(2),
        )
        .unwrap();
        assert!(
            lookup(&c2, "a.jsonl", AgentKind::Codex, "root", 1, 1)
                .unwrap()
                .is_some(),
            "另一连接必须看到已迁移的健康结构"
        );
        std::fs::remove_dir_all(&dir).ok();
    }
}
