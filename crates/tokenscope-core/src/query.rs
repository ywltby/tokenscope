//! SF04：短生命周期不可变查询快照。
//!
//! 一次 `begin_query` 冻结：单飞采集的事件集（Arc 共享，零复制）、价格表
//! 与修订号、SF05 解析一次的 as_of/时区/范围、主查询指纹。`query_summary`
//! / `query_events` 显式携带 query_id 从同一快照读取——翻页不重新采集、
//! 不重新排序、不重新编号、不换价格；排序与组内 seq 在快照建立时只算一次
//!（快照行只存事件索引，不复制事件本体）。
//!
//! 游标 v2 绑定 query_id、主查询指纹、下钻过滤指纹与快照内唯一行位置；
//! 版本/归属/位置不匹配一律结构化拒绝（`query_expired` / 游标非法），
//! 允许刷新重建，绝不静默换第一页或新采集结果（docs/stats-semantics.md §3.5）。
//!
//! 会话限制（具名常量，选值依据）：
//! - [`MAX_ACTIVE_QUERIES`] = 8：一次刷新批次一个会话，8 个远超单窗口
//!   交互需要；淘汰后旧游标显式过期，重建即可恢复。
//! - [`MAX_RETAINED_QUERY_BYTES`] = 256 MiB：查询子系统**保留数据**的
//!   字节预算。记账对象是每个会话完整可达的保留对象图（事件 Vec 与其
//!   四个 String、逐源统计、诊断字符串、价格表的候选/嵌套规则/索引、
//!   快照行索引与身份/时区元数据），**不由筛选命中行数代替**——2026-10-08
//!   复核 RC05 已复现：零命中行的查询仍保留整份采集事件，而旧实现按
//!   `rows.len()` 记账，等于不计。
//! - [`QUERY_IDLE_TTL`] = 10 分钟：一次分页浏览极少超过 10 分钟无读取；
//!   闲置会话优先淘汰，活跃会话（持续翻页）不被回收。
//!
//! 预算边界（不夸大）：本预算只约束**查询子系统的保留数据**，**不宣称**
//! 整个进程 RSS、分配器缓存、或采集/建表期间的临时峰值被同一数值限制
//!（见 docs/stats-semantics.md §3.5 与 tests/query_memory_budget.rs）。
//!
//! 查询身份（RC01）：`query_id` = 每次进程启动从系统随机源取的 128 位
//! 命名空间 + 进程内单调计数 + 采集 generation。**跨启动唯一性只由随机
//! 命名空间保证**——时间戳/PID/纯计数（单独或简单拼接）在重启后都会
//! 重新产生同一身份，使旧游标被新进程错误接受（2026-10-08 复核已复现
//! `q0-g0` 重放）。随机源失败或计数溢出一律返回明确错误，绝不回退。

use std::collections::HashMap;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::{Arc, Mutex, OnceLock};
use std::time::{Duration, Instant};

use anyhow::{Result, anyhow};
use jiff::tz::TimeZone;
use serde::{Deserialize, Serialize};

use crate::aggregate::resolve_tz;
use crate::model::UsageEvent;
use crate::report::{self, EventFilter, SourceReport, SummaryOptions, path_info};

pub const MAX_ACTIVE_QUERIES: usize = 8;
/// RC05：查询子系统保留数据的字节预算（见模块文档的边界说明）。
pub const MAX_RETAINED_QUERY_BYTES: usize = 256 * 1024 * 1024;
pub const QUERY_IDLE_TTL: Duration = Duration::from_secs(600);

/// 字节 → MiB（错误信息与诊断用）。
const MIB: usize = 1024 * 1024;

/// 预算错误里的字节写法：小预算（测试注入）也要给出**可读且不为 0** 的量，
/// 不能出现"约 0 MiB"这种看不出实际大小的提示。
fn display_bytes(n: usize) -> String {
    if n >= MIB {
        format!("{:.2} MiB（{} 字节）", n as f64 / MIB as f64, n)
    } else if n >= 1024 {
        format!("{:.1} KiB（{} 字节）", n as f64 / 1024.0, n)
    } else {
        format!("{n} 字节")
    }
}

/// 游标格式版本：v2 = 绑定 query_id / 主查询指纹 / 下钻指纹（SF04）。
/// v1（ts|rid|seq）游标缺字段且无法验证归属，解析时直接拒绝。
pub const CURSOR_VERSION: u8 = 2;

/// 查询快照：冻结的主过滤行序 + 采集/价格上下文 + 只读事务快照。
pub struct QuerySnapshot {
    pub query_id: String,
    pub generation: u64,
    /// 价格签名（SF03 内容摘要签名）：分页会话内冻结，价格同步不影响旧分页。
    pub pricing_revision: String,
    /// 主查询指纹（采集参数 + 时间范围 + 时区）。
    pub main_fingerprint: String,
    /// U06：建立本快照的触发来源（从 `SummaryOptions` 复制）——供汇总与明细
    /// 的日志分级（`Trigger::Auto` 降为 debug）。
    pub trigger: report::Trigger,
    pub tz: TimeZone,
    pub tz_label: String,
    /// 冻结的查询时间基准（SF05：一次查询只解析一次 today）。
    pub as_of: jiff::Zoned,
    pub by: crate::aggregate::GroupBy,
    /// 主过滤后的固定行序（ts/rid 降序 + 组内 seq），只存**行索引**。
    pub rows: Vec<SnapshotRow>,
    /// H07：冻结的时间边界（days/from/to 在建立快照时解析一次并固定）。
    time_bounds: report::TimeBounds,
    /// H06：本次查询固定的日汇总桶选择——只有日粒度的外部历史按桶决定统计
    /// 来源（明细覆盖 / 汇总口径），在建快照时**算一次**后冻结。
    rollup_selection: report::RollupSelection,
    /// v0.9.4 补修三：下钻日行的分组/顺序/游标定位索引——建快照时算一次
    /// （不含计价），分页共享；每行费用按需填充并在会话内复用。
    rollup_drill: report::RollupDrillIndex,
    collection: Arc<report::CollectionSnapshot>,
    /// H07：只读事务快照——汇总与分页都从它读取，采集/导入提交后旧查询不变。
    read: Arc<crate::history::ReadSnapshot>,
    /// 旧偏好迁移使用同一事务、同一来源范围的模型关系，不以当前日期命中数猜键。
    agent: Option<crate::model::AgentKind>,
    /// RC05：保留字节额度凭证——随本快照的**最后一个 Arc** 释放。
    /// 会话被淘汰但仍有读取者持有时继续占账
    ///（`evicted_but_borrowed_snapshot_stays_charged`）。
    _reservation: QuotaReservation,
}

#[derive(Debug, Clone)]
pub struct SnapshotRow {
    /// 库内事件主键（H07：快照不再持有事件本体）。
    pub event_id: i64,
    /// 排序后的行序位置（会话内绝对位置，游标按它跳页）。
    pub index: usize,
    /// 相同 (ts, record_id) 组内的序号（0..n）——游标第三分量。
    pub seq: u64,
    /// 事件时间戳与记录标识：游标定位与日筛选只需行元数据，
    /// 不必为定位而读取事件本体。
    pub ts: jiff::Timestamp,
    pub record_id: String,
}

impl QuerySnapshot {
    // H08 修订：不再提供"整份懒物化"的事件视图——分页与下钻一律走
    // `for_each_row_event` / `event_by_row`（按批读取，内存与批大小成正比），
    // 否则明细分页会绕过会话预算。

    /// 汇总热路径：直接遍历库内事件的窄投影，避免逐条构造 `UsageEvent` 或
    /// 读取会话/cwd 等宽字段。聚合只借用字段，口径与明细路径相同。
    pub(crate) fn for_each_stored_event(
        &self,
        f: &mut dyn FnMut(&crate::history::SummaryEvent) -> Result<()>,
    ) -> Result<()> {
        let ids: Vec<i64> = self.rows.iter().map(|r| r.event_id).collect();
        let mut by_id: std::collections::HashMap<i64, crate::history::SummaryEvent> =
            std::collections::HashMap::with_capacity(ids.len().min(4096));
        for chunk in ids.chunks(4096) {
            by_id.clear();
            for stored in self.read.fetch_summary_events(chunk)? {
                by_id.insert(stored.id, stored);
            }
            for id in chunk {
                let e = by_id
                    .get(id)
                    .ok_or_else(|| anyhow::anyhow!("查询快照行 {id} 在库中不存在"))?;
                f(e)?;
            }
        }
        Ok(())
    }

    /// H07/H08：**分批**按行序读取事件（每批至多 `batch` 条），回调拿到
    /// `(行, 事件)`。分批而不是整份物化：明细分页因此不会绕过会话预算
    ///（早期实现一次物化全部事件，64 KiB 预算下实际保留可达数 MB）。
    pub(crate) fn for_each_row_event(
        &self,
        batch: usize,
        f: &mut dyn FnMut(&SnapshotRow, &UsageEvent) -> Result<()>,
    ) -> Result<()> {
        self.for_each_row_event_range(0, self.rows.len(), batch, f)
    }

    /// 固定行区间 `[start, end)` 的分批读取：无下钻的第一页只取实际返回的
    /// 行，total 直接取快照行数，不再为计数读取全部事件本体。
    pub(crate) fn for_each_row_event_range(
        &self,
        start: usize,
        end: usize,
        batch: usize,
        f: &mut dyn FnMut(&SnapshotRow, &UsageEvent) -> Result<()>,
    ) -> Result<()> {
        let batch = batch.max(1);
        let end = end.min(self.rows.len());
        if start >= end {
            return Ok(());
        }
        for chunk in self.rows[start..end].chunks(batch) {
            let ids: Vec<i64> = chunk.iter().map(|r| r.event_id).collect();
            let mut by_id: std::collections::HashMap<i64, UsageEvent> =
                std::collections::HashMap::with_capacity(ids.len());
            for stored in self.read.fetch_events(&ids)? {
                by_id.insert(stored.id, report::usage_event_of(&stored));
            }
            for row in chunk {
                let e = by_id
                    .get(&row.event_id)
                    .ok_or_else(|| anyhow::anyhow!("查询快照行 {} 在库中不存在", row.event_id))?;
                f(row, e)?;
            }
        }
        Ok(())
    }

    /// 快照行数（明细 total 的冻结规模）。
    pub(crate) fn row_count(&self) -> usize {
        self.rows.len()
    }

    /// 冻结的时间边界（`days`/`from`/`to`/`rolling_hours`/自定义时刻在建快照
    /// 时解析一次）——以 `(from, to)` 自然日文本返回，供界面显示与测试断言；
    /// `None` 表示该侧不限。U01：**时刻模式返回该区间按查询时区覆盖的自然日
    /// 两端**（不是时刻本身），是展示用近似，过滤一律走冻结的 `matches`。
    pub fn time_bounds(&self) -> (Option<String>, Option<String>) {
        let (from, to) = self.time_bounds.parts();
        (from.map(|d| d.to_string()), to.map(|d| d.to_string()))
    }

    /// U01：本次查询冻结的时间范围（全部时间 = `None`）。界面的范围显示必须
    /// 取自这里（与汇总/明细同一份冻结结果），不自行计算边界。由冻结的
    /// `TimeBounds` **派生**（不另存副本），因此与过滤判定不可能分叉。
    pub fn range(&self) -> Option<report::RangeView> {
        self.time_bounds.range_view()
    }

    pub fn pricing(&self) -> &Arc<crate::pricing::Pricing> {
        &self.collection.pricing
    }

    pub fn sources(&self) -> &[SourceReport] {
        &self.collection.sources
    }

    pub fn warnings(&self) -> Vec<String> {
        self.collection
            .warnings
            .iter()
            .map(|warning| warning.message.clone())
            .collect()
    }

    /// H06：本次查询固定的日汇总桶选择（建快照时**只算一次**——汇总、明细与
    /// 下钻读同一份结果，不因筛选条件改变统计优先级）。
    pub fn rollup_selection(&self) -> &report::RollupSelection {
        &self.rollup_selection
    }

    /// v0.9.4 补修三：冻结的下钻日行索引（分组与顺序只算一次，分页共享）。
    pub(crate) fn rollup_drill(&self) -> &report::RollupDrillIndex {
        &self.rollup_drill
    }
}

/// 下钻过滤指纹（模型/项目/日——明细侧子查询身份；游标/limit 不参与）。
/// 模型分量直接用筛选时的统计分组键，别名可续用游标，未确认的模型仍不同。
pub(crate) fn drill_fingerprint(filter: &EventFilter, model_key: Option<&str>) -> String {
    format!(
        "model={model_key:?}|project={:?}|day={:?}",
        filter.project, filter.day
    )
}

fn main_fingerprint(opts: &SummaryOptions, tz_label: &str, collection_key: &str) -> String {
    // U01：四组时间参数全部参与主指纹——否则不同预设（如 7d 与 24h）会共用
    // 同一指纹，旧游标就能在另一个时间范围上被错误接受。
    //
    // U06：`collect` **不参与**主指纹。指纹表达的是"查的是哪个行集"（来源配置
    // + 时间范围 + 时区），不是"数据有多新"：自动刷新（`collect = false`）与
    // 手动刷新（`collect = true`）在同一筛选条件下的行集语义完全相同，数据
    // 新鲜度由句柄的 `generation` 表达。把 `collect` 混进指纹会把"数据新鲜度"
    // 误判成"筛选已变化"，让同一筛选条件的游标在自动刷新后被无谓拒绝。
    format!(
        "{}|days={:?}|from={:?}|to={:?}|rolling_hours={:?}|start_at={:?}|end_at={:?}|until_now={}|tz={tz_label}",
        collection_key,
        opts.days,
        opts.from,
        opts.to,
        opts.rolling_hours,
        opts.start_at,
        opts.end_at,
        opts.until_now
    )
}

struct Session {
    snapshot: Arc<QuerySnapshot>,
    last_used: Instant,
}

static QUERY_COUNTER: AtomicU64 = AtomicU64::new(0);

/// 跨启动唯一的进程命名空间（RC01）：每次进程启动从系统随机源取 128 位，
/// 渲染为 32 位十六进制。惰性初始化一次，结果（含失败）缓存整个进程。
///
/// 为什么不回退：时间戳/PID/纯计数在重启后都可能重现同一取值，正是
/// `q0-g0` 重放的根因；宁可让 `begin_query` 明确失败，也不产生会被
/// 误认的"合法"身份。
static QUERY_NAMESPACE: OnceLock<Result<String, String>> = OnceLock::new();

fn query_namespace() -> Result<&'static str> {
    QUERY_NAMESPACE
        .get_or_init(|| {
            let mut bytes = [0u8; 16]; // 128 位
            getrandom::getrandom(&mut bytes)
                .map_err(|e| format!("查询身份随机源不可用，无法建立唯一查询会话: {e}"))?;
            let mut hex = String::with_capacity(32);
            for b in bytes {
                use std::fmt::Write as _;
                let _ = write!(hex, "{b:02x}");
            }
            Ok(hex)
        })
        .as_deref()
        .map_err(|e| anyhow!("{e}"))
}

/// 进程内单调计数（命名空间内的序号）：溢出即显式拒绝，不复用旧身份。
fn next_query_seq() -> Result<u64> {
    QUERY_COUNTER
        .try_update(Ordering::Relaxed, Ordering::Relaxed, |v| v.checked_add(1))
        .map_err(|_| anyhow!("查询序号已耗尽（进程内计数溢出），请重启应用"))
}

fn registry() -> &'static Mutex<HashMap<String, Session>> {
    static REGISTRY: OnceLock<Mutex<HashMap<String, Session>>> = OnceLock::new();
    REGISTRY.get_or_init(|| Mutex::new(HashMap::new()))
}

fn gc_expired(reg: &mut HashMap<String, Session>, now: Instant) {
    let before = reg.len();
    reg.retain(|_, s| now.duration_since(s.last_used) < QUERY_IDLE_TTL);
    if reg.len() != before {
        log::debug!("查询会话回收：{} 个空闲超 TTL", before - reg.len());
    }
}

/// RC05：保留字节额度（进程级）。`limit` 可在测试中注入更小值。
struct Quota {
    used: usize,
    limit: usize,
}

fn quota() -> &'static Mutex<Quota> {
    static QUOTA: OnceLock<Mutex<Quota>> = OnceLock::new();
    QUOTA.get_or_init(|| {
        Mutex::new(Quota {
            used: 0,
            limit: MAX_RETAINED_QUERY_BYTES,
        })
    })
}

fn quota_limit() -> usize {
    quota().lock().unwrap_or_else(|e| e.into_inner()).limit
}

/// RC05：保留字节额度凭证。
///
/// 额度**随快照的最后一个 Arc 释放**——被淘汰但仍有读取者持有的快照继续
/// 占账，直到读取结束；这样"淘汰即可腾额度"的假设不会被误用为超预算准入。
struct QuotaReservation {
    bytes: usize,
    released: bool,
}

impl QuotaReservation {
    /// 原子占额度：`used + bytes` 必须可表示且不超上限，否则**明确失败**
    ///（绝不超预算接受，也不截断事件集来凑数）。
    fn acquire(bytes: usize) -> Result<Self, String> {
        let mut q = quota().lock().unwrap_or_else(|e| e.into_inner());
        let need = q
            .used
            .checked_add(bytes)
            .ok_or_else(|| "查询保留字节记账溢出（超出 usize 可表示范围）".to_string())?;
        if need > q.limit {
            // RC05 / N05：建议必须与"什么才会减少保留量"一致——H07 起事件
            // 本体留在 SQLite，会话保留 = 固定元数据（价格/来源诊断）+ **按
            // 时间边界过滤后的行索引**：缩小时间范围会减少行索引与记录标识
            // 的保留量（固定部分不变）；减少并发会话、等待 TTL 回收、停用
            // 暂不采集的来源目录同样有效。
            return Err(format!(
                "查询保留数据 {need}（本次 {bytes}，已保留 {used}，预算 {limit}，约合 {need_mib} MiB）：\
                 可减少同时进行的查询会话数，或稍后重试（闲置会话超过 {ttl} 秒自动回收）；\
                 缩小时间范围或在设置中停用暂不采集的来源目录也能降低保留量",
                need = display_bytes(need),
                bytes = display_bytes(bytes),
                used = display_bytes(q.used),
                limit = display_bytes(q.limit),
                need_mib = need as f64 / MIB as f64,
                ttl = QUERY_IDLE_TTL.as_secs()
            ));
        }
        q.used = need;
        Ok(Self {
            bytes,
            released: false,
        })
    }

    fn release(&mut self) {
        if self.released {
            return;
        }
        self.released = true;
        let mut q = quota().lock().unwrap_or_else(|e| e.into_inner());
        q.used = q.used.saturating_sub(self.bytes);
    }
}

impl Drop for QuotaReservation {
    fn drop(&mut self) {
        self.release();
    }
}

fn oldest_key(reg: &HashMap<String, Session>) -> Option<String> {
    reg.iter()
        .min_by_key(|(_, s)| s.last_used)
        .map(|(k, _)| k.clone())
}

/// RC05：可回收额度的会话——**仅注册表持有**（`Arc::strong_count == 1`）
/// 的会话被淘汰时才真正释放额度；被读取者持有的会话淘汰了也不腾额度。
/// 因此额度不足时优先回收这一类；一个都没有就不要再牺牲活跃会话。
fn reclaimable_key(reg: &HashMap<String, Session>) -> Option<String> {
    reg.iter()
        .filter(|(_, s)| Arc::strong_count(&s.snapshot) == 1)
        .min_by_key(|(_, s)| s.last_used)
        .map(|(k, _)| k.clone())
}

/// RC05：额度准入——先原子尝试；不足则淘汰一个**仅注册表持有**的会话
///（淘汰即释放额度）后重试，直到腾出或没有可回收的会话。全部失败时返回
/// 可读错误，不超预算接受，也不会为一次注定失败的准入牺牲活跃会话。
fn acquire_with_eviction(bytes: usize, auto: bool) -> Result<QuotaReservation, String> {
    let mut last = String::new();
    for _ in 0..=MAX_ACTIVE_QUERIES {
        match QuotaReservation::acquire(bytes) {
            Ok(r) => return Ok(r),
            Err(e) => {
                last = e;
                let removed = {
                    let mut reg = registry().lock().unwrap_or_else(|e| e.into_inner());
                    reclaimable_key(&reg).and_then(|k| reg.remove(&k))
                };
                match removed {
                    Some(s) => {
                        path_info!(
                            auto,
                            "查询会话 {} 被淘汰（保留字节预算），其游标将显式过期",
                            s.snapshot.query_id
                        );
                        // 锁外丢弃：Drop 会取额度锁，避免与注册表锁形成反序。
                        drop(s);
                    }
                    None => break,
                }
            }
        }
    }
    Err(last)
}

/// RC05：注册会话。容量（会话数）淘汰在注册表锁内完成，被淘汰项在**锁外**
/// 丢弃——Drop 会触发额度释放，若在持锁时丢弃会与额度锁形成反序。
fn register(snapshot: Arc<QuerySnapshot>) {
    let now = Instant::now();
    let mut evicted: Vec<Session> = Vec::new();
    {
        let mut reg = registry().lock().unwrap_or_else(|e| e.into_inner());
        gc_expired(&mut reg, now);
        while reg.len() >= MAX_ACTIVE_QUERIES {
            let Some(oldest) = oldest_key(&reg) else {
                break;
            };
            path_info!(
                snapshot.trigger.is_auto(),
                "查询会话 {oldest} 被淘汰（容量策略），其游标将显式过期"
            );
            if let Some(s) = reg.remove(&oldest) {
                evicted.push(s);
            }
        }
        reg.insert(
            snapshot.query_id.clone(),
            Session {
                snapshot,
                last_used: now,
            },
        );
    }
    drop(evicted);
}

/// RC05：一个会话保留的字节 = 采集快照（事件/字符串/价格/诊断）+ 快照行
/// 索引 + 下钻日行索引（含按需费用单元）+ 查询身份/价格修订/时区/主指纹
/// 元数据 + 快照结构自身。计算全程受检，溢出显式报错。
///
/// 采集快照与价格表按 Arc **共享**，但这里仍逐会话完整计账（保守、简单，
/// 宁可重复计账也不漏账）；快照自身持有的 `pricing_revision` 是采集修订号
/// 的一份**克隆**，同样单独计入。
fn snapshot_retained_bytes(
    collection: &report::CollectionSnapshot,
    rows: &[SnapshotRow],
    rollup_drill: &report::RollupDrillIndex,
    query_id: &str,
    tz_label: &str,
    main_fingerprint: &str,
) -> Result<usize, String> {
    use report::retained::{ByteCount, string_bytes};
    let mut n = ByteCount::default();
    n.add(report::collection_retained_bytes(collection)?)?;
    n.add(rows_retained_bytes(rows)?)?;
    n.add(rollup_drill.retained_bytes()?)?;
    n.add(string_bytes(&query_id.to_string())?)?;
    n.add(string_bytes(&tz_label.to_string())?)?;
    n.add(string_bytes(&main_fingerprint.to_string())?)?;
    // 本会话自身持有的价格修订克隆 + 时区对象（其内部名称/规则串由
    // TimeZone 自身结构保守按 size_of 计入，标签串已在 tz_label 计过）。
    n.add(string_bytes(&collection.pricing_revision)?)?;
    n.add(std::mem::size_of::<TimeZone>())?;
    n.add(std::mem::size_of::<QuerySnapshot>())?;
    Ok(n.get())
}

/// 行索引的堆占用：`Vec` 元素缓冲 + 每行 `record_id` 的**字符串本体**。
/// `vec_bytes` 只算元素定长部分——`record_id` 是堆 `String`，漏计会让长
/// 记录标识（如 Claude 的 `session|message.id`）成批绕过会话内存预算。
fn rows_retained_bytes(rows: &[SnapshotRow]) -> Result<usize, String> {
    use report::retained::{ByteCount, capacity_bytes, string_bytes};
    let mut n = ByteCount::default();
    n.add(capacity_bytes(
        rows.len(),
        std::mem::size_of::<SnapshotRow>(),
    )?)?;
    for row in rows {
        n.add(string_bytes(&row.record_id)?)?;
    }
    Ok(n.get())
}

/// 创建查询会话：单飞采集（复用现有缓存/单飞管线）→ 主过滤一次 →
/// 排序与 seq 只算一次 → 注册。返回的 Arc 快照供汇总/分页共享。
///
/// 等价于 `begin_query_with(opts, true)`——既有调用点（命令层、汇总入口、
/// 测试）语义不变：查询总是先采集。
pub fn begin_query(opts: &SummaryOptions) -> Result<Arc<QuerySnapshot>> {
    begin_query_with(opts, true)
}

/// U06：创建查询会话，可选择**不采集**（自动刷新路径）。
///
/// - `collect = true`：与既有行为一致，先经单飞协调器采集（启动、手动刷新、
///   筛选变化）。
/// - `collect = false`：不跑采集管线，直接复用 [`report::recent_collection`]
///   的"最近一次采集结果"（来源统计与价格表都取那一份）；`open_read_snapshot`
///   照常新建——读的是**已提交**的历史，因此自动刷新不会重复解析日志。
///   缓存缺失或采集键不一致（来源配置/目录/价格路径/刷新标记已变）时退回
///   `collect = true` 的行为，并记一条 debug 说明原因，绝不返回空快照。
///   返回的句柄仍带 `generation`（取自所用采集结果），前端据此判断数据覆盖。
pub fn begin_query_with(opts: &SummaryOptions, collect: bool) -> Result<Arc<QuerySnapshot>> {
    // RC01：先解析进程命名空间与序号——随机源不可用/计数耗尽时在采集前
    // 就明确失败，不做任何昂贵工作，也不产生可能被误认的身份。
    let namespace = query_namespace()?;
    let qseq = next_query_seq()?;

    let (tz, tz_label) = resolve_tz(opts.tz.as_deref())?;
    let as_of = jiff::Zoned::now().with_time_zone(tz.clone());
    let ag_round = report::lock_antigravity_round(opts);
    // Reuse, collection and the main fingerprint must agree on the same
    // authorized workspace and detailed-model projections.
    let ag = report::freeze_antigravity(opts)?;
    let collection_key = report::collection_key_with(opts, &ag);
    let collection = if collect {
        report::collect_flighted_frozen(opts, &ag, &collection_key)?
    } else {
        match report::recent_collection(opts, &ag, &collection_key) {
            Some(snapshot) => snapshot,
            None => {
                log::debug!(
                    "自动刷新要求复用最近一次采集结果，但采集键未命中（尚未采集或来源配置已变）：退回采集"
                );
                report::collect_flighted_frozen(opts, &ag, &collection_key)?
            }
        }
    };
    let main_fingerprint = main_fingerprint(opts, &tz_label, &collection_key.full);

    // H07：采集提交之后建立只读事务快照——本次查询看到的就是这一刻的库内容，
    // 之后的采集/导入提交不会改变它（不静默换页、不混入新数据）。
    let read = report::open_read_snapshot(opts)?;
    let history_generation = read.generation()?;
    drop(ag_round);

    // 冻结的时间边界：days/from/to 只解析一次（SF05），汇总与分页共用。
    let time_bounds = report::TimeBounds::resolve(opts, &as_of)?;
    let row_window = time_bounds.row_window(&tz)?;

    // 主过滤（时间范围）在**流式读取**时应用：SQL 先按秒级窗口跳过范围外
    // 的行，再把命中行建成轻量索引（事件主键 + 时间戳 + 记录标识），不把
    // 事件本体读进内存；精确边界仍在下面复核。
    let mut keyed: Vec<(i64, jiff::Timestamp, String)> = Vec::new();
    read.stream_rows_window(opts.agent, row_window, &mut |row| {
        if time_bounds.matches(row.ts, &tz) {
            keyed.push((row.id, row.ts, row.record_id));
        }
        Ok(())
    })?;

    // 排序（ts/rid 降序）+ 组内 seq：同一快照只计算一次。
    keyed.sort_by(|a, b| b.1.cmp(&a.1).then_with(|| b.2.cmp(&a.2)));
    let mut rows: Vec<SnapshotRow> = Vec::with_capacity(keyed.len());
    let mut prev: Option<(jiff::Timestamp, String)> = None;
    let mut seq: u64 = 0;
    for (position, (event_id, ts, rid)) in keyed.into_iter().enumerate() {
        let same = prev
            .as_ref()
            .is_some_and(|(pts, prid)| *pts == ts && *prid == rid);
        seq = if same { seq + 1 } else { 0 };
        rows.push(SnapshotRow {
            event_id,
            index: position,
            seq,
            ts,
            record_id: rid.clone(),
        });
        prev = Some((ts, rid));
    }

    let query_id = format!("q{namespace}-{qseq}-g{history_generation}");

    // H06：日汇总桶选择在这里固定一次——按日筛选/分组且时区与来源时区不同时，
    // 日汇总不参与（返回可恢复提示），绝不把来源日期当午夜事件重切。
    // H07：明细桶集合由只读快照**流式**构建（内存随不同桶数增长，不随事件数）。
    // 2026-11-05（第二轮）：桶统计需要日汇总的覆盖起点（来源快照建立时刻），
    // 因此直接传入 rollups——起点来自同一份快照，不会与判定用的时间分叉。
    let day_sensitive = opts.by == crate::aggregate::GroupBy::Day || !time_bounds.is_unbounded();
    let rollups = read.rollups(opts.agent)?;
    // 无汇总、仅明细模式或时刻范围都不需要覆盖桶统计：省掉对全部事件的
    // 日期/模型归一化扫描；原有范围与时区诊断仍由 select 读取 rollups 给出。
    let needs_detail_buckets = !rollups.is_empty()
        && opts.rollups != report::RollupsMode::DetailOnly
        && !matches!(time_bounds, report::TimeBounds::Instant { .. });
    let buckets = if needs_detail_buckets {
        report::collect_detail_buckets(&read, opts.agent, &rollups, &collection.pricing)?
    } else {
        report::DetailBuckets::new()
    };
    let rollup_selection = report::select_rollup_contributions(
        &buckets,
        &rollups,
        day_sensitive,
        &tz_label,
        report::RollupBucketPolicy::default(),
        &time_bounds,
        opts.rollups,
        &collection.pricing,
    )?;
    // 补修三：日行分组/顺序/游标定位在这里算一次并冻结（不计价）——分页
    // 不再每页重建，费用只对真正落到当前页的行按需计算。
    let rollup_drill = report::build_rollup_drill_index(&rollup_selection, &collection.pricing)?;

    // RC05：按**会话实际保留的数据**记账——H07 起事件本体不再随会话常驻
    // （汇总与明细分页都按批流式读取），因此这里计的是行索引、日行索引、
    // 元数据与价格表。日行索引的费用单元随行一次性分配，无未记账的懒增长。
    let charge = snapshot_retained_bytes(
        &collection,
        &rows,
        &rollup_drill,
        &query_id,
        &tz_label,
        &main_fingerprint,
    )
    .map_err(|e| anyhow!(e))?;
    let limit = quota_limit();
    if charge > limit {
        // RC05：单会话超预算——明确失败、不截断数据；建议必须真实有效。
        anyhow::bail!(
            "查询保留数据 {}（约合 {:.2} MiB）超出单会话预算 {}：可缩小时间范围后重试，\
             或稍后重试等待闲置会话回收（不按要求截断数据）",
            display_bytes(charge),
            charge as f64 / MIB as f64,
            display_bytes(limit)
        );
    }
    // 准入：额度原子占用（失败会按 LRU 淘汰后重试）；失败时 reservation
    // 未建立、快照未注册，额度不泄漏。
    let reservation =
        acquire_with_eviction(charge, opts.trigger.is_auto()).map_err(|e| anyhow!(e))?;

    let snapshot = Arc::new(QuerySnapshot {
        // RC01：命名空间 + 序号 + generation。跨启动唯一性来自命名空间，
        // generation 仅用于诊断（同参并发采集合并时相同）。
        query_id,
        generation: history_generation,
        pricing_revision: collection.pricing_revision.clone(),
        main_fingerprint,
        trigger: opts.trigger,
        tz,
        tz_label,
        as_of,
        by: opts.by,
        rows,
        time_bounds,
        rollup_selection,
        rollup_drill,
        collection,
        read,
        agent: opts.agent,
        _reservation: reservation,
    });

    log::debug!(
        "查询会话 {} 建立：{} 行，价格修订 {}，保留约 {} MiB",
        snapshot.query_id,
        snapshot.rows.len(),
        snapshot.pricing_revision,
        charge / MIB
    );
    register(snapshot.clone());
    Ok(snapshot)
}

/// 按会话读取：存在则续期并执行；不存在/已淘汰/进程重启 → 结构化过期错误。
pub fn with_snapshot<T>(query_id: &str, f: impl FnOnce(&QuerySnapshot) -> Result<T>) -> Result<T> {
    let snapshot = {
        let mut reg = registry().lock().unwrap();
        let now = Instant::now();
        gc_expired(&mut reg, now);
        match reg.get_mut(query_id) {
            Some(s) => {
                s.last_used = now;
                s.snapshot.clone()
            }
            None => {
                return Err(anyhow!("query_expired: 查询会话不存在或已失效，请刷新重试"));
            }
        }
    };
    f(&snapshot)
}

/// begin_query 的句柄形态：返回给前端的会话元数据（不含事件数据）。
#[derive(Debug, Clone, serde::Serialize)]
#[serde(rename_all = "camelCase")]
pub struct QueryHandle {
    pub query_id: String,
    pub generation: u64,
    pub pricing_revision: String,
    pub timezone: String,
    /// 冻结的时间基准（与 SF05 语义一致，供诊断）。
    pub as_of: String,
    /// U01：冻结的时间范围（全部时间 = `None`，序列化为 `null`）。
    pub range: Option<report::RangeView>,
}

/// 创建查询会话并返回句柄（GUI 命令入口：一次批次调用一次）。
///
/// 等价于 `begin_query_handle_with(opts, true)`（既有调用点零改动）。
pub fn begin_query_handle(opts: &SummaryOptions) -> Result<QueryHandle> {
    begin_query_handle_with(opts, true)
}

/// U06：命令入口的句柄形态——`collect = false` 供自动刷新复用**已提交**的
/// 历史（不重复采集）；缓存缺失时退回采集（见 [`begin_query_with`]）。
pub fn begin_query_handle_with(opts: &SummaryOptions, collect: bool) -> Result<QueryHandle> {
    let s = begin_query_with(opts, collect)?;
    Ok(QueryHandle {
        query_id: s.query_id.clone(),
        generation: s.generation,
        pricing_revision: s.pricing_revision.clone(),
        timezone: s.tz_label.clone(),
        as_of: s.as_of.to_string(),
        range: s.range(),
    })
}

/// 按会话聚合汇总（GUI 命令入口）。
pub fn query_summary(query_id: &str) -> Result<report::SummaryReport> {
    with_snapshot(query_id, report::query_summary_from)
}

/// 按会话分页读取明细（GUI 命令入口；游标必须属于同一会话）。
pub fn query_events(query_id: &str, filter: &EventFilter) -> Result<report::EventList> {
    with_snapshot(query_id, |snap| report::query_events_from(snap, filter))
}

/// 仅供旧版已保存模型偏好的首次首页使用。正常下钻/分页仍走严格的 query_events；
/// 旧键兼容关系绝不进入模型分组、计价或 CCS 覆盖规则。
pub fn query_events_with_legacy_model(
    query_id: &str,
    filter: &EventFilter,
) -> Result<report::EventList> {
    let old = filter
        .model
        .as_deref()
        .ok_or_else(|| anyhow!("旧模型下钻迁移缺少模型键"))?;
    if filter.before.is_some() {
        anyhow::bail!("旧模型下钻只允许在首页迁移，不能复用旧游标");
    }
    with_snapshot(query_id, |snap| {
        let old_key = crate::model_identity::ModelIdentity::parse(old).identity_key();
        let pricing = snap.pricing();
        let mut target: Option<String> = None;
        let mut ambiguous = false;
        let mut visit = |model: &str| {
            let key = pricing.model_stats_key(model);
            if key == old_key
                || pricing.canonical_identity_key(model) == old_key
                || crate::model_identity::ModelIdentity::parse(model).identity_key() == old_key
            {
                if target.as_ref().is_some_and(|previous| *previous != key) {
                    ambiguous = true;
                } else {
                    target = Some(key);
                }
            }
        };
        // 只读冻结事务中所有可见历史模型（不是当前日期下的行），否则空日期
        // 会被误判成失效。按应用的可见性过滤与普通查询保持一致。
        for model in snap.read.distinct_model_identities(snap.agent)? {
            visit(&model);
        }
        for rollup in snap.read.rollups(snap.agent)? {
            visit(&rollup.model);
        }
        let to = if ambiguous { None } else { target };
        let migrated = EventFilter {
            model: to.clone(),
            ..filter.clone()
        };
        let mut list = report::query_events_from(snap, &migrated)?;
        list.model_filter_migration = Some(report::ModelFilterMigration {
            from: old.to_owned(),
            to,
        });
        Ok(list)
    })
}

/// 游标 v2：绑定 query_id、主查询指纹、下钻过滤指纹与快照内行位置。
/// v0.9.4：行集分两段——事件段 `[0, E)` + 日汇总段 `[E, E+R)`。`kind`/`ridx`
/// 带 serde 默认值：旧格式游标（无这两字段）仍按事件行定位，逐字节兼容。
#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct PageCursor {
    pub v: u8,
    pub qid: String,
    pub mfp: String,
    pub dfp: String,
    pub ts: String,
    pub rid: String,
    pub seq: u64,
    #[serde(default, skip_serializing_if = "CursorKind::is_event")]
    pub kind: CursorKind,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub ridx: Option<usize>,
}

/// 游标行段：事件行（默认，兼容旧游标）或日汇总行（v0.9.4）。
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum CursorKind {
    #[default]
    Event,
    Rollup,
}

impl CursorKind {
    fn is_event(&self) -> bool {
        matches!(self, Self::Event)
    }
}

/// 校验游标归属（版本/query_id/主指纹/下钻指纹）并返回其行在快照固定
/// 行序中的绝对位置。任何不匹配都是显式错误——绝不静默换第一页。
/// v0.9.4：日汇总游标按合并后汇总行序定位（`ridx` = 段内绝对下标），
/// 事件游标规则不变。
pub fn locate_cursor(snapshot: &QuerySnapshot, cursor_str: &str, drill_fp: &str) -> Result<usize> {
    let c: PageCursor =
        serde_json::from_str(cursor_str).map_err(|e| anyhow!("游标格式非法: {e}"))?;
    if c.v != CURSOR_VERSION {
        return Err(anyhow!("query_expired: 游标版本已更新，请刷新重试"));
    }
    if c.qid != snapshot.query_id {
        return Err(anyhow!("query_expired: 游标属于其他查询会话，请刷新重试"));
    }
    if c.mfp != snapshot.main_fingerprint {
        return Err(anyhow!("query_expired: 主筛选已变化，请刷新重试"));
    }
    if c.dfp != drill_fp {
        return Err(anyhow!("query_expired: 明细筛选已变化，请刷新重试"));
    }
    if c.kind == CursorKind::Rollup {
        let ridx = c
            .ridx
            .ok_or_else(|| anyhow!("游标缺少日汇总行位置，请刷新重试"))?;
        // 补修三：行数取冻结索引——定位游标不重建日行、也不触发计价。
        let count = snapshot.rollup_drill().len();
        if ridx >= count {
            return Err(anyhow!("游标位置在当前查询中不存在，请刷新重试"));
        }
        return Ok(snapshot.row_count() + ridx);
    }
    let ts: jiff::Timestamp = c.ts.parse().map_err(|_| anyhow!("游标时间戳非法"))?;
    snapshot
        .rows
        .iter()
        .position(|r| r.ts == ts && r.record_id == c.rid && r.seq == c.seq)
        .ok_or_else(|| anyhow!("游标位置在当前查询中不存在，请刷新重试"))
}

/// 测试专用（#[doc(hidden)]）：清空查询会话注册表（模拟进程重启）。
#[doc(hidden)]
pub fn clear_query_registry_for_tests() {
    registry().lock().unwrap().clear();
}

/// 测试专用（#[doc(hidden)]）：把指定会话的最近使用时间回拨——注入时钟
/// 驱动 TTL 回收，不用 sleep 猜时序。
#[doc(hidden)]
pub fn backdate_query_for_tests(query_id: &str, by: Duration) {
    let mut reg = registry().lock().unwrap();
    if let Some(s) = reg.get_mut(query_id) {
        s.last_used = s.last_used.checked_sub(by).unwrap_or_else(Instant::now);
    }
}

/// 测试专用（#[doc(hidden)]）：注入更小的保留字节预算——用小额预算触发
/// 淘汰/拒绝路径，不必真的分配数百 MB。产品默认值不受影响。
#[doc(hidden)]
pub fn set_query_budget_for_tests(limit: usize) {
    let mut q = quota().lock().unwrap_or_else(|e| e.into_inner());
    q.limit = limit;
}

/// 测试专用（#[doc(hidden)]）：当前已占用的保留字节（会话淘汰/借用后仍
/// 计数，直到最后一个 Arc 释放）。
#[doc(hidden)]
pub fn query_retained_bytes_for_tests() -> usize {
    quota().lock().unwrap_or_else(|e| e.into_inner()).used
}

/// 测试专用（#[doc(hidden)]）：把预算恢复为产品默认值。
#[doc(hidden)]
pub fn reset_query_budget_for_tests() {
    let mut q = quota().lock().unwrap_or_else(|e| e.into_inner());
    q.limit = MAX_RETAINED_QUERY_BYTES;
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::report::retained::capacity_bytes;

    /// 复审 #6：行索引的内存计账必须包含 `record_id` 的堆字符串——
    /// `vec_bytes` 只算元素定长部分，漏计会让长记录标识成批绕过会话预算。
    #[test]
    fn row_budget_counts_record_id_heap() {
        let long_id = "x".repeat(4096);
        let rows = vec![
            SnapshotRow {
                event_id: 1,
                index: 0,
                seq: 0,
                ts: jiff::Timestamp::UNIX_EPOCH,
                record_id: long_id.clone(),
            },
            SnapshotRow {
                event_id: 2,
                index: 1,
                seq: 0,
                ts: jiff::Timestamp::UNIX_EPOCH,
                record_id: long_id,
            },
        ];
        let counted = rows_retained_bytes(&rows).unwrap();
        let bare = capacity_bytes(rows.len(), std::mem::size_of::<SnapshotRow>()).unwrap();
        assert!(
            counted >= bare + 2 * 4096,
            "record_id 堆内存必须计入预算（counted={counted}, bare={bare}）"
        );
    }
}
