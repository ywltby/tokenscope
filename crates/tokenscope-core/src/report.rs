//! CLI / GUI 共用的汇总管线：组装源 → 按文件缓存增量采集 → 全局去重 → 过滤 → 聚合。
//! 两端只做参数转换与渲染，数字永远同源。
//!
//! M4 缓存原则：**缓存是纯优化，不是事实源**——任何缓存故障都降级为全量内存
//! 扫描并告警，数字必须与无缓存一致。

use std::collections::BTreeMap;
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::{Arc, Condvar, Mutex};

use anyhow::{Result, anyhow};
use jiff::tz::TimeZone;
use serde::Serialize;
use sha2::{Digest, Sha256};

use crate::aggregate::{GroupBy, preset_days_range};
use crate::bigint::BigUint;
use crate::cache::{Cache, mtime_ms};
use crate::collection_status::CollectionStatusTracker;
use crate::decimal::Decimal;
use crate::dedupe::dedupe_events;
use crate::model::{AgentKind, BigTokenCounts, TokenCounts, UsageEvent};
use crate::pricing::Pricing;
use crate::source::antigravity_cli::{NativeProjection, NativeState, WorkspaceMapping};
use crate::source::claude::ClaudeSource;
use crate::source::claude_projects::ProjectMapping;
use crate::source::codex::CodexSource;
use crate::source::{CollectStats, Source};

/// U06：采集与查询路径上的进度日志——`Trigger::Auto`（后台定时自动读取）
/// 触发时降为 `debug`：默认 5 秒一轮的自动读取会把 info 刷屏，排障时真正
/// 需要的"哪一轮有写入"由唯一例外保留（见 [`collect_all_with_sources`] 的
/// 历史库写入摘要）。手动/启动触发保持 `info`。
macro_rules! path_info {
    ($auto:expr, $($arg:tt)+) => {
        if $auto {
            log::debug!($($arg)+);
        } else {
            log::info!($($arg)+);
        }
    };
}
pub(crate) use path_info;

/// U06：采集与查询的触发来源——决定采集/查询路径上的日志级别。
///
/// `Default` 是 [`Trigger::Manual`]：绝大多数既有调用点是用户或程序触发的
/// 普通查询，默认必须是"非自动"，否则这些路径的 info 会被误降级。
#[derive(Debug, Clone, Copy, PartialEq, Eq, Default)]
pub enum Trigger {
    /// 应用启动时的首次采集/查询。
    Startup,
    /// 用户或程序触发的普通查询（默认）。
    #[default]
    Manual,
    /// 后台定时自动读取（降级日志、发出变化通知）。
    Auto,
}

impl Trigger {
    /// 是否为后台自动触发（进度日志因此降为 debug）。
    pub fn is_auto(self) -> bool {
        self == Trigger::Auto
    }
}

impl From<Trigger> for crate::collection_status::CollectionTrigger {
    fn from(value: Trigger) -> Self {
        match value {
            Trigger::Startup => crate::collection_status::CollectionTrigger::Startup,
            Trigger::Manual => crate::collection_status::CollectionTrigger::Manual,
            Trigger::Auto => crate::collection_status::CollectionTrigger::Auto,
        }
    }
}

#[derive(Debug, Default, Clone)]
pub struct SummaryOptions {
    pub by: GroupBy,
    pub agent: Option<AgentKind>,
    /// H08：日粒度历史的参与方式（默认自动；`DetailOnly` = 只用请求明细）。
    /// 由壳侧命令按查询参数映射（不参与 serde，避免给 `GroupBy` 强加序列化）。
    pub rollups: RollupsMode,
    pub days: Option<u32>,
    pub claude_dir: Option<PathBuf>,
    pub codex_dir: Option<PathBuf>,
    /// WB04：两个 WorkBuddy 应用的显式根（None = 默认根 `~/.workbuddy{,-ai}/projects`）。
    pub workbuddy_dir: Option<PathBuf>,
    pub workbuddy_ai_dir: Option<PathBuf>,
    /// 缓存目录（None = `~/.tokenscope`；测试注入用）。
    pub cache_dir: Option<PathBuf>,
    /// 外置价格文件路径（None = `~/.tokenscope/pricing.toml`；测试注入用）。
    pub pricing_path: Option<PathBuf>,
    /// OpenRouter 快照文件路径（None = `~/.tokenscope/pricing-openrouter.json`；测试注入用）。
    pub openrouter_path: Option<PathBuf>,
    /// models.dev 快照文件路径（None = `~/.tokenscope/pricing-modelsdev.json`；测试注入用）。
    pub modelsdev_path: Option<PathBuf>,
    /// 价格索引快照路径（None = `~/.tokenscope/pricing-index.json`；测试注入用）。
    /// 密闭性修复（2026-10-05）：此前索引路径恒指真实数据目录，测试会把
    /// 测试签名的索引写进用户目录，导致 GUI 每次启动都重建索引。
    pub pricing_index: Option<PathBuf>,
    /// 聚合与展示时区：None = 默认 Asia/Shanghai；"local" = 本机；其余按 IANA 名。
    pub tz: Option<String>,
    /// 自然日区间下界（YYYY-MM-DD，解析时区，闭区间；与 days 互斥）。
    pub from: Option<String>,
    /// 自然日区间上界（YYYY-MM-DD，解析时区，闭区间；与 days 互斥）。
    pub to: Option<String>,
    /// U01：滚动窗口（小时）——**只接受 24**（真正的"过去 24 小时"），
    /// 时刻模式 `[as_of - 24h, as_of]`；与其它时间参数互斥。
    pub rolling_hours: Option<u32>,
    /// U01：自定义时刻区间起点——统计时区本地时刻 `YYYY-MM-DDTHH:MM`（含该
    /// 分钟）；与其它时间参数互斥，且必须与 `end_at` 或 `until_now` 配对。
    pub start_at: Option<String>,
    /// U01：自定义时刻区间终点——统计时区本地时刻，表示用户选中的**最后一
    /// 分钟（含）**；与 `until_now` 二选一。
    pub end_at: Option<String>,
    /// U01：区间终点为"现在"（与 `end_at` 二选一）。`Default` = 未使用，
    /// 触发条件是"给了 `start_at` 且显式要求至今"，不是布尔反转语义。
    pub until_now: bool,
    /// 强制全量重解析并重建缓存。
    pub refresh: bool,
    /// C1：来源启停（GUI 从设置注入；None = 启用）。停用的来源完全不采集，
    /// 也不出现在来源统计里。
    pub claude_enabled: Option<bool>,
    pub codex_enabled: Option<bool>,
    /// WB04：两个 WorkBuddy 应用的总开关（None = 启用）。
    pub workbuddy_enabled: Option<bool>,
    pub workbuddy_ai_enabled: Option<bool>,
    /// Antigravity CLI 固定候选根之外的显式单根（旧选项入口）。
    pub antigravity_cli_dir: Option<PathBuf>,
    /// 缺省启用。测试必须注入明确来源计划、目录，或停用该来源。
    pub antigravity_cli_enabled: Option<bool>,
    /// A03：Claude 项目映射配置文件（`~/.claude.json` 形态，含 `projects`）。
    /// `None` = 默认来源才使用对应账户的默认配置；显式给出时按该路径读取
    ///（测试注入）。自定义来源 + `None` = 不读取任何本机映射。
    pub claude_projects_path: Option<PathBuf>,
    /// H04：统一用量历史库路径（`None` = `cache_dir/history.db`，再退
    /// `~/.tokenscope/history.db`）。测试沿用既有 `cache_dir` 隔离根，
    /// 新增的历史路径绝不落回真实数据目录（计划不变量 10）。
    pub history_path: Option<PathBuf>,
    /// U06：本轮采集/查询的触发来源（默认 [`Trigger::Manual`]）。`Auto`
    /// 时采集与查询路径上的进度日志降级为 `debug`（唯一例外：本轮历史库
    /// 确有写入时保留一条 info 摘要）。
    pub trigger: Trigger,
    /// PR3 §9.4：**整轮来源计划**（每根一个条目；由壳层用 discovery 解析
    /// 结果构造，测试直接注入）。`None` = 旧单根模型（按
    /// `claude_dir`/`codex_dir` 解释——测试兼容入口只读注入根，不偷偷追加
    /// 默认根）；`Some` 时完全取代 dir 字段的语义。
    pub source_plans: Option<Vec<SourcePlan>>,
}

/// PR3 §9.4：一个启用根实例。文件身份（canonicalize）在整轮发现时另行解析；
/// `root` 保留配置路径供相对路径提取（与访问路径成对，联接别名下也能
/// 正确 strip_prefix）。
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SourcePlan {
    pub agent: AgentKind,
    /// 访问根（配置路径）。
    pub root: PathBuf,
    /// Claude 项目映射绑定（None = 禁用映射，A03；测试注入）。
    pub claude_mapping: Option<PathBuf>,
}

impl SummaryOptions {
    fn enabled(&self, kind: AgentKind) -> bool {
        match kind {
            AgentKind::ClaudeCode => self.claude_enabled != Some(false),
            AgentKind::Codex => self.codex_enabled != Some(false),
            AgentKind::WorkBuddy => self.workbuddy_enabled != Some(false),
            AgentKind::WorkBuddyAi => self.workbuddy_ai_enabled != Some(false),
            AgentKind::AntigravityCli => self.antigravity_cli_enabled != Some(false),
        }
    }
}

/// 单个来源的采集统计（GUI 表格脚注与 JSON 共用）。
#[derive(Debug, Clone, Serialize)]
pub struct SourceReport {
    pub agent: AgentKind,
    pub stats: CollectStats,
}

#[derive(Debug, Clone, Serialize)]
pub struct SummaryReport {
    /// SF04：所属查询会话 ID（同批次的明细分页必须携带同一 query_id）。
    pub query_id: String,
    /// SF04：冻结的价格修订号。
    pub pricing_revision: String,
    /// 解析后的时区标识（M6）。
    pub timezone: String,
    pub by: &'static str,
    pub groups: Vec<crate::aggregate::Group>,
    pub totals: crate::aggregate::Group,
    pub sources: Vec<SourceReport>,
    pub warnings: Vec<String>,
    /// H06：日汇总桶覆盖诊断（明细覆盖 / 汇总口径 / 未解决覆盖 / 时区提示）。
    pub rollup_coverage: crate::aggregate::RollupCoverage,
    pub generated_at: String,
    /// U01：本次查询冻结的时间范围（与数字同源；全部时间 = `None`，
    /// 序列化为 `null`——不产生空对象）。
    pub range: Option<RangeView>,
}

/// TokenScope 自有数据目录（M4）：`~/.tokenscope`。
///
/// RC10：以 `--features acceptance` 构建且启动时给了合法
/// `TOKENSCOPE_ACCEPTANCE_ROOT` 时，返回隔离根下的数据目录——cache.db、
/// settings.toml 与迁移备份、双源价格快照、pricing-index、view-cache、日志
/// 全部随之落进隔离根（都经本函数派生）。普通构建恒为 `None`，行为不变。
pub fn data_dir() -> Result<PathBuf> {
    if let Some(dir) = crate::acceptance::data_dir_override() {
        return Ok(dir);
    }
    let home = dirs::home_dir().ok_or_else(|| anyhow::anyhow!("无法定位用户主目录"))?;
    Ok(home.join(".tokenscope"))
}

pub fn cache_file_path(cache_dir: Option<&PathBuf>) -> PathBuf {
    cache_dir
        .cloned()
        .or_else(|| data_dir().ok())
        .unwrap_or_else(|| PathBuf::from("."))
        .join("cache.db")
}

/// H04：历史库路径——显式注入 > `cache_dir` 隔离根 > 默认数据目录。
///
/// 测试一律经 `cache_dir` 注入临时根（计划不变量 10），因此新增的历史路径
/// 天然落在隔离目录里，不会触碰用户真实 `~/.tokenscope`。
pub fn history_file_path(opts: &SummaryOptions) -> Result<PathBuf> {
    if let Some(p) = opts.history_path.as_ref() {
        return Ok(p.clone());
    }
    if let Some(dir) = opts.cache_dir.as_ref() {
        return Ok(dir.join("history.db"));
    }
    crate::history::history_file_path()
}

/// H03：遗留 `cache.db` 路径（迁移的只读来源，永不写入）。
pub fn legacy_cache_file_path(opts: &SummaryOptions) -> PathBuf {
    cache_file_path(opts.cache_dir.as_ref())
}

/// H04：打开历史库。失败即明确报错——历史库是事实源，不是可丢弃缓存，
/// 不得静默用"现存日志的临时扫描"代替完整历史（计划不变量 7）。
fn open_history(opts: &SummaryOptions) -> Result<crate::history::HistoryDb> {
    let path = history_file_path(opts)?;
    crate::history::HistoryDb::open(&path).map_err(|e| anyhow::anyhow!("打开用量历史库失败：{e:#}"))
}

/// 外置价格**文件**路径：传入即用；None = `~/.tokenscope/pricing.toml`。
pub fn openrouter_file_path(snapshot_file: Option<&PathBuf>) -> PathBuf {
    snapshot_file
        .cloned()
        .or_else(|| data_dir().ok().map(|d| d.join("pricing-openrouter.json")))
        .unwrap_or_else(|| PathBuf::from("pricing-openrouter.json"))
}

pub fn view_cache_path() -> Result<PathBuf> {
    Ok(data_dir()?.join("view-cache.json"))
}

pub fn pricing_index_path(index_file: Option<&PathBuf>) -> PathBuf {
    index_file
        .cloned()
        .or_else(|| data_dir().ok().map(|d| d.join("pricing-index.json")))
        .unwrap_or_else(|| PathBuf::from("pricing-index.json"))
}

pub fn modelsdev_file_path(snapshot_file: Option<&PathBuf>) -> PathBuf {
    snapshot_file
        .cloned()
        .or_else(|| data_dir().ok().map(|d| d.join("pricing-modelsdev.json")))
        .unwrap_or_else(|| PathBuf::from("pricing-modelsdev.json"))
}

pub fn pricing_file_path(pricing_file: Option<&PathBuf>) -> PathBuf {
    pricing_file
        .cloned()
        .or_else(|| data_dir().ok().map(|d| d.join("pricing.toml")))
        .unwrap_or_else(|| PathBuf::from("pricing.toml"))
}

/// PR3 §9.4：按整轮来源计划构造来源——**每根一个实例**（Claude 每根独立
/// `with_mapping`，Codex 每根独立单根实例），让文件认领、上下文修订与
/// `source_files` 的根键都以根为粒度。`source_plans = None` 时保持旧单根
/// 模型（测试兼容入口只读注入根）。
fn dir_of(opts: &SummaryOptions, kind: AgentKind) -> Option<PathBuf> {
    match kind {
        AgentKind::ClaudeCode => opts.claude_dir.clone(),
        AgentKind::Codex => opts.codex_dir.clone(),
        AgentKind::WorkBuddy => opts.workbuddy_dir.clone(),
        AgentKind::WorkBuddyAi => opts.workbuddy_ai_dir.clone(),
        AgentKind::AntigravityCli => opts.antigravity_cli_dir.clone(),
    }
}

type AntigravitySource = crate::source::antigravity_cli::AntigravityCliSource;

struct FrozenNativeFile {
    owner_root: String,
    transcript_sha256: String,
    projection: NativeProjection,
}

#[derive(Default)]
pub(crate) struct FrozenAntigravity {
    workspaces: BTreeMap<PathBuf, Arc<WorkspaceMapping>>,
    discovered: Option<DedupedSources>,
    native_files: BTreeMap<String, FrozenNativeFile>,
    native_revision: String,
}

fn native_file_key(path: &Path) -> String {
    normalize_path(path).to_string_lossy().to_lowercase()
}

fn hash_part(digest: &mut Sha256, part: &str) {
    digest.update((part.len() as u64).to_le_bytes());
    digest.update(part.as_bytes());
}

fn antigravity_configured(opts: &SummaryOptions) -> bool {
    claim_enabled(opts, AgentKind::AntigravityCli)
        && match &opts.source_plans {
            Some(plans) => plans
                .iter()
                .any(|plan| plan.agent == AgentKind::AntigravityCli),
            None => true,
        }
}

fn antigravity_in_scope(opts: &SummaryOptions) -> bool {
    antigravity_configured(opts)
        && opts
            .agent
            .is_none_or(|agent| agent == AgentKind::AntigravityCli)
}

static ANTIGRAVITY_ROUND: Mutex<()> = Mutex::new(());

/// Serialize the AG projection-to-commit interval. A querying caller extends
/// this guard through the read transaction's first SELECT, so no other AG
/// round can publish a different model into that query's pinned generation.
pub(crate) fn lock_antigravity_round(
    opts: &SummaryOptions,
) -> Option<std::sync::MutexGuard<'static, ()>> {
    antigravity_configured(opts)
        .then(|| ANTIGRAVITY_ROUND.lock().unwrap_or_else(|e| e.into_inner()))
}

pub(crate) fn freeze_antigravity(opts: &SummaryOptions) -> Result<FrozenAntigravity> {
    let mut ag = freeze_antigravity_workspaces(opts)?;
    discover_and_project_antigravity(opts, &mut ag)?;
    Ok(ag)
}

fn freeze_antigravity_workspaces(opts: &SummaryOptions) -> Result<FrozenAntigravity> {
    let mut ag = FrozenAntigravity::default();
    if !antigravity_in_scope(opts) {
        return Ok(ag);
    }
    let roots = match &opts.source_plans {
        Some(plans) => plans
            .iter()
            .filter(|plan| plan.agent == AgentKind::AntigravityCli)
            .map(|plan| plan.root.clone())
            .collect(),
        None => effective_source_roots(
            AgentKind::AntigravityCli,
            true,
            opts.antigravity_cli_dir.as_deref(),
        )?,
    };
    for root in roots.into_iter().map(|path| normalize_path(&path)) {
        ag.workspaces
            .entry(root.clone())
            .or_insert_with(|| crate::source::antigravity_cli::load_workspace(&root));
    }
    Ok(ag)
}

fn discover_and_project_antigravity(
    opts: &SummaryOptions,
    ag: &mut FrozenAntigravity,
) -> Result<()> {
    if antigravity_configured(opts) {
        // A collection miss or a forced collection always revalidates
        // the whole claim universe before it can publish scoped writes.
        let discovery = discover_round(
            make_sources(opts, &claim_agents(opts), ag)?,
            opts.source_plans.is_some(),
        )?;
        if antigravity_in_scope(opts) {
            project_antigravity(ag, &discovery.0, None);
        }
        ag.discovered = Some(discovery);
    }
    Ok(())
}

fn project_antigravity(
    ag: &mut FrozenAntigravity,
    sources: &[Box<dyn Source>],
    prior_owners: Option<&std::collections::BTreeSet<AgClaim>>,
) {
    let started = std::time::Instant::now();
    let mut prior_projection = std::mem::take(&mut ag.native_files);
    let roots: Vec<_> = ag.workspaces.keys().cloned().collect();
    let mut opened = 0usize;
    let mut bytes_read = 0usize;
    let mut peak_bytes = 0usize;
    let mut attempted = 0usize;
    let mut unreadable = 0usize;
    let mut missing = 0usize;
    let mut unusable = 0usize;
    let mut root_keys = BTreeMap::new();
    for source in sources {
        let Some(adapter) = source.antigravity_cli() else {
            continue;
        };
        let owner_root = native_file_key(source.root());
        for path in source.discover() {
            let key = native_file_key(&path);
            if prior_owners
                .is_some_and(|owners| !owners.contains(&(owner_root.clone(), key.clone())))
            {
                continue;
            }
            root_keys.insert(key.clone(), owner_root.clone());
            if let Some(previous) = prior_projection.remove(&key)
                && previous.owner_root == owner_root
            {
                // A recent miss already froze this same approved transcript.
                // Keep that input; the three-SHA gate still covers any change.
                ag.native_files.insert(key, previous);
                continue;
            }
            if let Some(candidates) = adapter.scan_native_candidates(&path) {
                let projection = adapter.native_projection(&path, &roots, &candidates);
                #[cfg(test)]
                AG_DB_ATTEMPTS.with(|count| count.set(count.get() + projection.stats.attempted));
                debug_assert!(
                    projection
                        .authorized_root
                        .as_ref()
                        .is_none_or(|root| roots.contains(root))
                );
                missing += usize::from(projection.state == NativeState::Missing);
                unusable += usize::from(projection.state == NativeState::Unusable);
                opened += projection.stats.opened;
                attempted += projection.stats.attempted;
                bytes_read += projection.stats.bytes_read;
                peak_bytes = peak_bytes.max(projection.stats.peak_bytes);
                ag.native_files.insert(
                    key,
                    FrozenNativeFile {
                        owner_root: owner_root.clone(),
                        transcript_sha256: candidates.transcript_sha256,
                        projection,
                    },
                );
            } else {
                unreadable += 1;
            }
        }
    }
    let mut digest = Sha256::new();
    for (path, root) in root_keys {
        hash_part(&mut digest, &path);
        hash_part(&mut digest, &root);
        if let Some(file) = ag.native_files.get(&path) {
            hash_part(&mut digest, &file.transcript_sha256);
            hash_part(&mut digest, &file.projection.revision);
        } else {
            hash_part(&mut digest, "");
            hash_part(&mut digest, "");
        }
    }
    ag.native_revision = format!("{:x}", digest.finalize());
    log::debug!(
        "Antigravity CLI native projection: {} transcripts, {unreadable} unreadable, {opened}/{attempted} databases opened ({missing} missing, {unusable} unusable), {bytes_read} bytes read, peak {peak_bytes} bytes, {} ms",
        ag.native_files.len(),
        started.elapsed().as_millis()
    );
}

fn prepare_antigravity_collection(
    opts: &SummaryOptions,
    collect: bool,
    common: &CollectionKey,
) -> Result<(CollectionKey, Arc<CollectionSnapshot>)> {
    let mut ag = freeze_antigravity_workspaces(opts)?;
    let prior_claims = (!collect)
        .then(|| {
            let slot = RECENT_COLLECTION.lock().unwrap_or_else(|e| e.into_inner());
            slot.as_ref()
                .filter(|(key, _)| key.claim_inputs == common.claim_inputs)
                .and_then(|(key, _)| key.ag_claims.clone())
        })
        .flatten();

    if let Some(claims) = prior_claims {
        let ag_only = discover_round(
            make_sources(opts, &[AgentKind::AntigravityCli], &ag)?,
            opts.source_plans.is_some(),
        )?;
        if ag_only.2.provisional == claims.provisional && claims.peer_topology.unchanged() {
            // A view-only reuse observes only AG. It trusts the previous
            // committed ownership, not new or previously quarantined claims.
            if antigravity_in_scope(opts) {
                project_antigravity(&mut ag, &ag_only.0, Some(&claims.retained));
            }
            let key = collection_key_with(opts, &ag);
            if let Some(recent) = recent_collection(&key) {
                let current = ag_only
                    .0
                    .iter()
                    .filter_map(|source| source.antigravity_cli()?.workspace_diagnostic());
                return Ok((key, recent.with_workspace_diagnostics(current)));
            }
        }
    }

    discover_and_project_antigravity(opts, &mut ag)?;
    let key = collection_key_with(opts, &ag);
    // Full discovery may have found a new conflict that leaves no retained
    // projection at all. Publish its diagnostics and ownership even if the
    // final projection digest still equals the old one.
    let collection = collect_flighted_frozen(opts, &ag, &key)?;
    Ok((key, collection))
}

fn claim_agents(opts: &SummaryOptions) -> Vec<AgentKind> {
    AgentKind::ALL
        .into_iter()
        .filter(|&agent| claim_enabled(opts, agent))
        .collect()
}

fn claim_enabled(opts: &SummaryOptions, kind: AgentKind) -> bool {
    opts.enabled(kind)
        && opts.agent.is_none_or(|agent| opts.enabled(agent))
        // The desktop always passes the globally resolved plans. Legacy callers
        // without plans can also supply explicit peer roots, but a single-app
        // legacy call must not silently start reading unrelated default roots.
        && (opts.source_plans.is_some()
            || opts.agent.is_none_or(|agent| agent == kind)
            || dir_of(opts, kind).is_some())
}

fn collects_agent(opts: &SummaryOptions, kind: AgentKind) -> bool {
    opts.enabled(kind) && opts.agent.is_none_or(|agent| agent == kind)
}

fn make_antigravity_source(
    opts: &SummaryOptions,
    root: PathBuf,
    ag: &FrozenAntigravity,
) -> Result<AntigravitySource> {
    if !collects_agent(opts, AgentKind::AntigravityCli) {
        return Ok(AntigravitySource::for_discovery(root));
    }
    let mapping = ag
        .workspaces
        .get(&root)
        .ok_or_else(|| anyhow::anyhow!("Antigravity CLI 来源计划与冻结映射不一致"))?;
    Ok(AntigravitySource::with_mapping(root, mapping.clone()))
}

fn make_sources(
    opts: &SummaryOptions,
    kinds: &[AgentKind],
    ag: &FrozenAntigravity,
) -> Result<Vec<Box<dyn Source>>> {
    let mut out: Vec<Box<dyn Source>> = Vec::new();
    if let Some(plans) = &opts.source_plans {
        for plan in plans {
            if !kinds.contains(&plan.agent) {
                continue;
            }
            // 根规范化（canonical 优先）：访问路径与台账键一致，联接/别名下
            // slug 提取仍能正确 strip_prefix。
            let root = normalize_path(&plan.root);
            match plan.agent {
                AgentKind::ClaudeCode => {
                    let mapping = match &plan.claude_mapping {
                        Some(p) if collects_agent(opts, plan.agent) => {
                            ProjectMapping::load_cached(p)
                        }
                        _ => Arc::new(ProjectMapping::disabled()),
                    };
                    out.push(Box::new(ClaudeSource::with_mapping(root, mapping)));
                }
                AgentKind::Codex => out.push(Box::new(CodexSource::new(root))),
                AgentKind::WorkBuddy | AgentKind::WorkBuddyAi => {
                    out.push(Box::new(crate::source::workbuddy::WorkBuddySource::new(
                        root, plan.agent,
                    )));
                }
                AgentKind::AntigravityCli => {
                    out.push(Box::new(make_antigravity_source(opts, root, ag)?));
                }
            }
        }
        return Ok(out);
    }
    for &kind in kinds {
        match kind {
            AgentKind::ClaudeCode => {
                let root = match opts.claude_dir.as_ref() {
                    Some(p) => p.clone(),
                    None => ClaudeSource::default_root()?,
                };
                out.push(Box::new(if collects_agent(opts, kind) {
                    ClaudeSource::with_mapping(root, claude_project_mapping(opts))
                } else {
                    ClaudeSource::new(root)
                }));
            }
            AgentKind::Codex => {
                out.push(Box::new(match opts.codex_dir.as_ref() {
                    // 显式自定义根：只在选定目录内递归（单根）。
                    Some(p) => CodexSource::new(p.clone()),
                    // 默认来源：sessions + archived_sessions 两个根（H02）。
                    None => CodexSource::with_roots(CodexSource::default_roots()?),
                }));
            }
            AgentKind::WorkBuddy | AgentKind::WorkBuddyAi => {
                // WB04：默认根 `~/.workbuddy{,-ai}/projects`；显式根单根递归。
                let root = match dir_of(opts, kind) {
                    Some(p) => p,
                    None => crate::source::workbuddy::WorkBuddySource::default_root(kind)?,
                };
                out.push(Box::new(crate::source::workbuddy::WorkBuddySource::new(
                    root, kind,
                )));
            }
            AgentKind::AntigravityCli => {
                for root in effective_source_roots(kind, true, opts.antigravity_cli_dir.as_deref())?
                {
                    out.push(Box::new(make_antigravity_source(
                        opts,
                        normalize_path(&root),
                        ag,
                    )?));
                }
            }
        }
    }
    Ok(out)
}

/// A03：Claude 项目映射的加载策略——显式配置路径 > 默认来源的账户配置；
/// 自定义来源没有明确的配置关联时一律禁用（**不**读取本机 `~/.claude.json`）。
/// 走进程内指纹缓存：同一采集批次的键计算与解析共用一次加载结果。
fn claude_project_mapping(opts: &SummaryOptions) -> Arc<ProjectMapping> {
    if let Some(path) = opts.claude_projects_path.as_ref() {
        return ProjectMapping::load_cached(path);
    }
    if opts.claude_dir.is_some() {
        return Arc::new(ProjectMapping::disabled());
    }
    match ClaudeSource::default_mapping_path() {
        Ok(p) => ProjectMapping::load_cached(&p),
        Err(_) => Arc::new(ProjectMapping::disabled()),
    }
}

/// 缓存开关解析（历史遗留）：H04 起解析缓存不再是事实源，本函数仅保留给
/// 尚未切换的调用点；生产采集路径一律走历史库。
#[allow(dead_code)]
fn open_cache(opts: &SummaryOptions) -> (Option<Cache>, Vec<String>) {
    let mut warnings = Vec::new();
    if opts.cache_dir.is_none() && data_dir().is_err() {
        let msg = "无法定位数据目录，已退回全量扫描（不使用缓存）";
        log::warn!("缓存降级: {msg}");
        warnings.push(msg.to_string());
        return (None, warnings);
    }
    let path = cache_file_path(opts.cache_dir.as_ref());
    match Cache::open(&path) {
        Ok(c) => {
            if opts.refresh
                && let Err(e) = c.clear()
            {
                let msg = format!("缓存重置失败，已退回全量扫描: {e}");
                log::warn!("缓存降级: {msg}");
                warnings.push(msg);
                return (None, warnings);
            }
            (Some(c), warnings)
        }
        Err(e) => {
            let msg = format!("缓存打开失败，已退回全量扫描: {e:#}");
            log::warn!("缓存降级: {msg}");
            warnings.push(msg);
            (None, warnings)
        }
    }
}

/// H04：数据存储状态（GUI 设置页）——读的是统一历史库，不再是解析缓存。
#[derive(Debug, Clone, Serialize)]
pub struct CacheInfo {
    pub path: String,
    pub files: u64,
    pub events: u64,
}

pub fn cache_stats(cache_dir: Option<PathBuf>) -> Result<CacheInfo> {
    let opts = SummaryOptions {
        cache_dir,
        ..Default::default()
    };
    let path = history_file_path(&opts)?;
    if !path.exists() {
        return Ok(CacheInfo {
            path: path.display().to_string(),
            files: 0,
            events: 0,
        });
    }
    let history = crate::history::HistoryDb::open(&path)
        .map_err(|e| anyhow::anyhow!("打开用量历史库失败：{e:#}"))?;
    Ok(CacheInfo {
        path: path.display().to_string(),
        files: history.source_file_count()?,
        events: history.event_count()?,
    })
}

/// AP03/H04：重扫日志——重置采集指纹并重新解析当前文件；**不**清
/// `usage_events`／`ccs_daily_usage`（历史删除不是缓存操作，计划 §4）。
///
/// 本函数**不**隐式读用户设置：来源目录、启停、数据目录、价格路径全部由
/// 调用方注入，GUI 用与普通查询同一份已成功读取的配置构造选项，因此
/// 重扫与查询的采集范围必然一致（修复前重建写死 `SummaryOptions::default()`，
/// 停用的来源会被重新采集、自定义目录被忽略）。
///
/// 顺序：重置指纹在前（重叠来源按 §8.2 隔离语义处理，不再整体失败）。
pub fn rebuild_cache(opts: &SummaryOptions) -> Result<CacheInfo> {
    let cache_dir = opts.cache_dir.clone();
    let history = open_history(opts)?;
    let reset = history.reset_fingerprints()?;
    log::info!("重扫日志：重置 {reset} 条采集指纹（已保存的用量不受影响）");
    summary(&SummaryOptions {
        refresh: true,
        ..opts.clone()
    })?;
    cache_stats(cache_dir)
}

/// 采集产物：去重后事件 + 逐源统计 + 价格表 + 警告。summary / list_events 共用。
struct Collected {
    generation: u64,
    retry_required: bool,
    /// U06：本轮历史库是否确有新增或更新（`inserted + updated > 0`）——
    /// 决定定时线程是否向前端发变化通知，以及保留哪一条 info 摘要。
    changed: bool,
    sources: Vec<SourceReport>,
    pricing: std::sync::Arc<crate::pricing::Pricing>,
    warnings: Vec<CollectionWarning>,
    /// SF04：价格签名（内容摘要）——进入查询快照作为价格修订号。
    pricing_revision: String,
}

/// 采集期即确定作用域；不通过文案/路径猜测来源，None 表示价格、迁移等全局信息。
#[derive(Debug, Clone)]
pub(crate) struct CollectionWarning {
    pub(crate) agent: Option<AgentKind>,
    pub(crate) message: String,
    is_workspace_diagnostic: bool,
}

impl CollectionWarning {
    fn global(message: String) -> Self {
        Self {
            agent: None,
            message,
            is_workspace_diagnostic: false,
        }
    }

    fn source(agent: AgentKind, message: String) -> Self {
        Self {
            agent: Some(agent),
            message,
            is_workspace_diagnostic: false,
        }
    }

    fn workspace(message: &'static str) -> Self {
        Self {
            agent: Some(AgentKind::AntigravityCli),
            message: message.to_owned(),
            is_workspace_diagnostic: true,
        }
    }
}

/// D1：采集快照（不可变共享）——并发同参查询复用同一次采集，
/// 事件/来源/警告/价格表一份冻结，各查询自行做时间与行级过滤。
/// SF04：查询快照直接持有本结构的 Arc（字段对 crate 内 query 模块开放）。
/// RC05：**不再实现 `Clone`**——单飞跟随者曾对整份快照做深拷贝
///（`Arc::new(s.clone())`），既重复占用事件内存又让保留记账失真；
/// 现在领队与跟随者共享同一 `Arc`。
#[derive(Debug)]
pub(crate) struct CollectionSnapshot {
    pub(crate) generation: u64,
    retry_required: bool,
    /// U06：本轮历史库是否确有新增或更新（数值/布尔字段，无堆分配，
    /// 因此不进入 [`collection_retained_bytes`] 的字节记账）。
    pub(crate) changed: bool,
    pub(crate) sources: Vec<SourceReport>,
    pub(crate) warnings: Vec<CollectionWarning>,
    pub(crate) pricing: std::sync::Arc<crate::pricing::Pricing>,
    pub(crate) pricing_revision: String,
}

impl CollectionSnapshot {
    fn with_workspace_diagnostics(
        self: &Arc<Self>,
        current: impl Iterator<Item = &'static str> + Clone,
    ) -> Arc<Self> {
        // Failed projections all have the same mapping revision. Refresh only
        // their diagnostics, without republishing the committed collection or
        // changing query identity, frozen prices, or the retained usage.
        let previous = self
            .warnings
            .iter()
            .filter(|warning| warning.is_workspace_diagnostic)
            .map(|warning| warning.message.as_str());
        if previous.eq(current.clone()) {
            return self.clone();
        }
        let warnings = self
            .warnings
            .iter()
            .filter(|warning| !warning.is_workspace_diagnostic)
            .cloned()
            .chain(current.map(CollectionWarning::workspace))
            .collect();
        Arc::new(Self {
            warnings,
            generation: self.generation,
            retry_required: self.retry_required,
            changed: self.changed,
            sources: self.sources.clone(),
            pricing: self.pricing.clone(),
            pricing_revision: self.pricing_revision.clone(),
        })
    }
}

/// RC05：保留字节记账——保守估算查询快照被保留时的堆占用。
///
/// 设计取舍：只做**上界**估算（宁可高估），覆盖 `Vec`/`String` 的堆分配、
/// `HashMap` 桶与分配器元数据；共享对象（采集快照、价格表）在不同会话中
/// 允许**重复记账**，换取简单且保守的上限。**不覆盖**进程级开销（栈、
/// 分配器缓存、采集/建表期间的临时峰值），因此不宣称整个进程 RSS 的上界
///（见 `docs/stats-semantics.md` §3.5）。
pub(crate) mod retained {
    use std::mem::size_of;

    /// 每次堆分配除数据外的固定开销（分配器元数据 + 对齐填充）。
    pub(crate) const ALLOC_OVERHEAD: usize = 16;
    /// `HashMap` 每桶的额外开销（控制字节 + 对齐）。
    pub(crate) const MAP_BUCKET_OVERHEAD: usize = 8;
    /// 记账溢出的统一诊断（受检算术失败时返回，绝不回绕或夹取）。
    const OVERFLOW: &str = "保留字节记账溢出（超出 usize 可表示范围）";

    /// 带受检加法的字节累加器：溢出**显式报错**，绝不回绕成小值。
    #[derive(Debug, Default, Clone, Copy)]
    pub(crate) struct ByteCount(usize);

    impl ByteCount {
        pub(crate) fn add(&mut self, n: usize) -> Result<(), String> {
            self.0 = self
                .0
                .checked_add(n)
                .ok_or_else(|| "保留字节记账溢出（超出 usize 可表示范围）".to_string())?;
            Ok(())
        }
        pub(crate) fn get(self) -> usize {
            self.0
        }
    }

    /// `capacity × elem_size + 分配固定开销`——**全部受检**：溢出显式报错，
    /// 绝不 saturating 夹取成"看起来更小的保留量"（夹取会让预算准入放行
    /// 一个实际更大的快照）。
    pub(crate) fn capacity_bytes(cap: usize, elem_size: usize) -> Result<usize, String> {
        let data = cap
            .checked_mul(elem_size)
            .ok_or_else(|| OVERFLOW.to_string())?;
        data.checked_add(ALLOC_OVERHEAD)
            .ok_or_else(|| OVERFLOW.to_string())
    }

    /// `String` 的堆占用：按**容量**计（分配即占用，长字符串按实际分配算），
    /// 加固定开销。
    pub(crate) fn string_bytes(s: &String) -> Result<usize, String> {
        capacity_bytes(s.capacity(), 1)
    }

    pub(crate) fn opt_string_bytes(s: &Option<String>) -> Result<usize, String> {
        match s {
            Some(v) => string_bytes(v),
            None => Ok(0),
        }
    }

    /// `Vec` 的堆占用：容量 × 元素大小 + 固定开销。
    pub(crate) fn vec_bytes<T>(v: &Vec<T>) -> Result<usize, String> {
        capacity_bytes(v.capacity(), size_of::<T>())
    }

    /// 字符串 `Vec` 的堆占用：元素缓冲 + 每个字符串本体。
    pub(crate) fn strings_bytes(v: &Vec<String>) -> Result<usize, String> {
        let mut n = ByteCount::default();
        n.add(vec_bytes(v)?)?;
        for s in v {
            n.add(string_bytes(s)?)?;
        }
        Ok(n.get())
    }
}

/// RC05：采集快照被一个查询会话保留时的保守堆占用（字节）。
///
/// 覆盖：事件 `Vec` 分配 + 每个事件的四个 `String`（model/session_id/
/// project/record_id）、逐源统计（`CollectStats` 全为数值）、采集诊断
/// 字符串、价格修订号、价格表（候选、嵌套分段/峰谷规则与索引）。
///
/// 不含快照行索引与查询身份——那部分由 `query::snapshot_retained_bytes`
/// 一起计入。
pub(crate) fn collection_retained_bytes(c: &CollectionSnapshot) -> Result<usize, String> {
    use retained::{ByteCount, string_bytes, vec_bytes};
    let mut n = ByteCount::default();
    // H07：事件本体不再随采集快照常驻（查询流式读取），因此只计采集元数据：
    // 逐源统计、诊断字符串与价格表（含候选与嵌套规则）。
    n.add(vec_bytes(&c.sources)?)?;
    n.add(vec_bytes(&c.warnings)?)?;
    for warning in &c.warnings {
        n.add(string_bytes(&warning.message)?)?;
    }
    n.add(string_bytes(&c.pricing_revision)?)?;
    n.add(c.pricing.retained_bytes()?)?;
    Ok(n.get())
}

/// 单飞槽：互斥结果 + 条件变量 + 该航班的等待者计数。None = 空闲。
/// RC05：结果持有 `Arc<CollectionSnapshot>`——领队与所有跟随者共享同一份
/// 快照，不再各自深拷贝事件（此前 `Arc::new(s.clone())`）。
struct FlightCellInner<T> {
    slot: Mutex<Option<Result<Arc<T>, String>>>,
    cv: Condvar,
    wants_read: std::sync::atomic::AtomicBool,
    /// 当前阻塞在本航班等待里的跟随者数（测试握手确认"已进入等待"）。
    waiters: AtomicU64,
}
impl<T> Default for FlightCellInner<T> {
    fn default() -> Self {
        Self {
            slot: Mutex::new(None),
            cv: Condvar::new(),
            wants_read: std::sync::atomic::AtomicBool::new(false),
            waiters: AtomicU64::new(0),
        }
    }
}
type FlightCell<T> = Arc<FlightCellInner<T>>;
type Flights<T> = Mutex<std::collections::HashMap<String, FlightCell<T>>>;

/// 占用中的航班表（Task 1）：key → cell。按 key 管理——不同参数的采集
/// 可并发进行，同参跟随者共享同一航班；清理时以 cell 指针身份核对。
static INFLIGHT: std::sync::LazyLock<Flights<CollectionSnapshot>> =
    std::sync::LazyLock::new(|| Mutex::new(std::collections::HashMap::new()));
static COLLECT_GENERATION: AtomicU64 = AtomicU64::new(0);

/// 采集的**统一串行闸门**（H04/H07 修订）：启动采集、手动刷新、重扫与定时
/// 采集都要经过这里。
///
/// 同参调用仍然单飞（跟随者等待同一航班，零重复解析）；**不同参数**的调用
/// 排队而不是并行——早期实现只按参数分键，换一个参数（仅改 agent 筛选或
/// refresh）就会同时跑起第二条管线，与"同一个后台单飞协调器"的要求不符，
/// 也会让同一批源文件被两轮解析各自入库。
static COLLECT_SERIAL: Mutex<()> = Mutex::new(());
/// 解析/身份规则修订（N01）：进入每个文件的缓存命中键。递增让已登记指纹的
/// 源文件在下一轮采集**重解析一次**——v2：写入身份升级为"来源键 + 持久身份
/// 别名"且观察时间改用事件时间，旧实现登记的指纹不再代表当前解析结果；
/// 重解析让别名补进库内、被旧实现回退的终值按"事件时间更晚者胜出"恢复。
/// v3：补回 Codex 的压缩请求，并应用线程设置模型；文件未变也须重新解析。
/// v4（N18）：解析 Claude `cache_creation` 的 5 分钟 / 1 小时写入分项——
/// v3 及更早登记的指纹（`3|…`）代表"未读取分项"的旧解析结果，必须失配
/// 重解析一次才能给同一事件补齐分档（源日志未变也不得跳过）。
/// v5（2026-11-05）：同刻候选收敛与重播时间不后移——旧库把"同刻后到者/
/// 更晚重播者"保存为终值，来源仍在的文件重解析后按新判定幂等收敛到
/// 确定性代表（Claude 强身份）或最早完成时刻（Codex 重播族）；来源已
/// 删除的事实保留原值（不猜造）。
/// v6（2026-11-07）：Claude 跨会话复制证据——重解析读取顶层 `requestId` 与
/// 消息 `uuid`，给**未变化的**文件补齐复制证据；这是旧库重复事实能在正常
/// 采集里合并的前提（升常量但不重解析，证据永远补不上）。
/// v7（2026-11-08）：Codex 强响应身份——`token_usage_record` 携带
/// `(thread_id, response_id)` 时立即产出带命名空间响应身份的事件，配对
/// `token_count` 不再二次出数；同时按旧解析器行为重建镜像来源键，旧库中
/// 被弱指纹误合并的事实升级为对应响应（K04）。未变化的文件重解析一次。
pub const PARSE_RULES_REVISION: u32 = 7;
/// 观测：当前正在跑的采集管线数与历史峰值（测试断言"不同参数不并行"）。
static COLLECT_IN_FLIGHT: AtomicU64 = AtomicU64::new(0);
static COLLECT_MAX_IN_FLIGHT: AtomicU64 = AtomicU64::new(0);
/// N06：正在进行的采集提交数（**共享边界**观察）。手动刷新、定时采集、启动
/// 采集与重扫的领队工作（含历史库写入提交）全部经 [`collect_flighted_with`]
/// 登记——壳侧退出路径据此等待"已开始的提交"完成，不再只覆盖定时入口。
static COLLECT_SUBMISSIONS_ACTIVE: AtomicU64 = AtomicU64::new(0);

/// 当前正在进行的采集提交数（壳侧退出等待用；0 = 无）。
#[doc(hidden)]
pub fn active_collection_submissions() -> u64 {
    COLLECT_SUBMISSIONS_ACTIVE.load(Ordering::SeqCst)
}

/// RAII：进入时 +1、离开（含 panic）时 -1——提交观察计数必须精确配平，
/// 否则退出等待要么错过进行中的提交、要么白白等满超时。
struct SubmissionGuard;
impl SubmissionGuard {
    fn enter() -> Self {
        COLLECT_SUBMISSIONS_ACTIVE.fetch_add(1, Ordering::SeqCst);
        Self
    }
}
impl Drop for SubmissionGuard {
    fn drop(&mut self) {
        COLLECT_SUBMISSIONS_ACTIVE.fetch_sub(1, Ordering::SeqCst);
    }
}

/// 取走并清零"同时进行的采集管线数"峰值（诊断与测试）。
#[doc(hidden)]
pub fn take_max_concurrent_collections_for_tests() -> u64 {
    COLLECT_MAX_IN_FLIGHT.swap(0, Ordering::SeqCst)
}

/// 价格输入文件的轻量指纹（长度 + 修改时间）。价格同步/用户改文件后
/// `recent_collection` 必须失效，不能拿旧价格快照服务筛选查询。
fn pricing_file_stamp(path: &std::path::Path) -> String {
    match std::fs::metadata(path) {
        Ok(metadata) => {
            let modified = metadata
                .modified()
                .ok()
                .and_then(|time| time.duration_since(std::time::UNIX_EPOCH).ok())
                .map(|duration| duration.as_nanos())
                .unwrap_or(0);
            format!("{}:{modified}", metadata.len())
        }
        Err(_) => "absent".to_string(),
    }
}

fn pricing_input_stamps(opts: &SummaryOptions) -> [String; 3] {
    [
        pricing_file_stamp(&pricing_file_path(opts.pricing_path.as_ref())),
        pricing_file_stamp(&openrouter_file_path(opts.openrouter_path.as_ref())),
        pricing_file_stamp(&modelsdev_file_path(opts.modelsdev_path.as_ref())),
    ]
}

/// 采集键：只含影响**采集**的参数（by/tz/from/to/days 是采集后的过滤，
/// 不参与——汇总与明细同参并发时必须合并为一次采集）。A03：Claude 项目映射
/// 修订属于采集输入——配置变化后必须走新采集，不能复用旧航班结果。
#[cfg(test)]
fn collection_key(opts: &SummaryOptions) -> String {
    collection_key_with(opts, &freeze_antigravity(opts).unwrap()).full
}

#[derive(Clone)]
pub(crate) struct CollectionKey {
    pub(crate) full: String,
    claim_inputs: String,
    agent: Option<AgentKind>,
    claude_revision: String,
    antigravity_revision: String,
    ag_claims: Option<Arc<AgClaims>>,
}

// Normalize even when the state directory has not yet been created. The
// first write must not change the identity used to join the ongoing flight.
fn history_key(opts: &SummaryOptions) -> Option<String> {
    let path = history_file_path(opts).ok()?;
    let path = if path.is_absolute() {
        path
    } else {
        std::env::current_dir().ok()?.join(path)
    };
    let mut ancestor = path.as_path();
    let mut suffix = Vec::new();
    let key = loop {
        if let Ok(mut existing) = ancestor.canonicalize() {
            existing.extend(suffix.into_iter().rev());
            break strip_verbatim(existing);
        }
        let Some((leaf, parent)) = ancestor.file_name().zip(ancestor.parent()) else {
            break path;
        };
        suffix.push(leaf);
        ancestor = parent;
    };
    let text = key.to_string_lossy();
    #[cfg(windows)]
    let text = text.to_lowercase();
    #[cfg(not(windows))]
    let text = text.into_owned();
    Some(text)
}

pub(crate) fn collection_key_with(opts: &SummaryOptions, ag: &FrozenAntigravity) -> CollectionKey {
    // PR3：计划模式（§9.4）——复用键包含**实际根集合、每根映射与启用**；
    // 旧单根模型保持原字段。映射修订属采集输入：配置变化后必须走新采集，
    // 不能复用旧航班结果（§9.4 第 6 条：不用随机值/时间，映射修订来自文件内容）。
    let (plans_key, claude_revision) = match &opts.source_plans {
        Some(plans) => {
            let mut mapping_revs: Vec<String> = Vec::new();
            let mut plan_parts: Vec<String> = Vec::new();
            for p in plans {
                let root = normalize_path(&p.root).to_string_lossy().to_lowercase();
                let mapping = p.claude_mapping.as_deref();
                if p.agent == AgentKind::ClaudeCode && collects_agent(opts, p.agent) {
                    mapping_revs.push(mapping.map_or_else(
                        || "disabled".to_string(),
                        |m| ProjectMapping::load_cached(m).revision().to_string(),
                    ));
                }
                let mapping_path =
                    mapping.map(|m| normalize_path(m).to_string_lossy().to_lowercase());
                plan_parts.push(format!("{}|{}|{:?}", p.agent.as_str(), root, mapping_path));
            }
            if mapping_revs.is_empty() {
                mapping_revs.push("none".to_string());
            }
            (
                format!("plans={}", plan_parts.join(";")),
                mapping_revs.join(","),
            )
        }
        None => (
            format!(
                "cd={:?}|xd={:?}|wd={:?}|wid={:?}|agd={:?}|cpm={:?}",
                opts.claude_dir,
                opts.codex_dir,
                opts.workbuddy_dir,
                opts.workbuddy_ai_dir,
                opts.antigravity_cli_dir,
                opts.claude_projects_path
            ),
            // 只做归属判定的来源不读取项目映射。
            if collects_agent(opts, AgentKind::ClaudeCode) {
                claude_project_mapping(opts).revision().to_string()
            } else {
                "disabled".to_string()
            },
        ),
    };
    let antigravity_revision = if opts.enabled(AgentKind::AntigravityCli) {
        format!(
            "{:?}|native={}",
            ag.workspaces
                .iter()
                .map(|(root, mapping)| (root, mapping.revision()))
                .collect::<Vec<_>>(),
            ag.native_revision
        )
    } else {
        "disabled".to_string()
    };
    let [pricing_stamp, openrouter_stamp, modelsdev_stamp] = pricing_input_stamps(opts);
    let claim_inputs = format!(
        "{}|enabled={:?}|claims={:?}|refresh={}|cache={:?}|history={:?}|pp={:?}|or={:?}|md={:?}|idx={:?}|\
         ps={pricing_stamp}|os={openrouter_stamp}|ms={modelsdev_stamp}",
        plans_key,
        AgentKind::ALL.map(|kind| opts.enabled(kind)),
        AgentKind::ALL.map(|kind| claim_enabled(opts, kind)),
        opts.refresh,
        opts.cache_dir,
        history_key(opts),
        opts.pricing_path,
        opts.openrouter_path,
        opts.modelsdev_path,
        opts.pricing_index,
    );
    CollectionKey {
        full: format!(
            "agent={:?}|{claim_inputs}|map={claude_revision}|ag={antigravity_revision}",
            opts.agent
        ),
        claim_inputs,
        agent: opts.agent,
        claude_revision,
        antigravity_revision,
        ag_claims: ag.discovered.as_ref().map(|discovery| discovery.2.clone()),
    }
}

/// 测试握手（#[doc(hidden)]）：指定航班当前**已阻塞在 wait_flight 里**的
/// 跟随者数——按航班计数，不受并行测试里其它航班影响。
#[doc(hidden)]
pub fn flight_waiters_for_tests(key: &str) -> u64 {
    INFLIGHT
        .lock()
        .unwrap_or_else(|e| e.into_inner())
        .get(key)
        .map(|c| c.waiters.load(Ordering::SeqCst))
        .unwrap_or(0)
}

fn wait_flight<T>(cell: &FlightCell<T>) -> Result<Arc<T>> {
    struct WaiterGuard<T>(FlightCell<T>);
    impl<T> Drop for WaiterGuard<T> {
        fn drop(&mut self) {
            self.0.waiters.fetch_sub(1, Ordering::SeqCst);
        }
    }
    cell.waiters.fetch_add(1, Ordering::SeqCst);
    let _waiter = WaiterGuard(cell.clone());
    let mut r = cell.slot.lock().unwrap_or_else(|e| e.into_inner());
    loop {
        if let Some(res) = r.as_ref() {
            return match res {
                // RC05：共享同一 Arc（零拷贝）——跟随者不再复制整份事件集。
                Ok(s) => Ok(s.clone()),
                Err(e) => Err(anyhow::anyhow!(e.clone())),
            };
        }
        r = cell.cv.wait(r).unwrap_or_else(|e| e.into_inner());
    }
}

struct FlightLeader<'a, T> {
    flights: &'a Flights<T>,
    key: &'a str,
    cell: FlightCell<T>,
    result: Option<Result<Arc<T>, String>>,
}

impl<T> FlightLeader<'_, T> {
    /// Freeze enrollment under the same lock used by joiners, and report
    /// whether any admitted caller requires a pinned read transaction.
    fn seal(&self) -> bool {
        let mut active = self.flights.lock().unwrap_or_else(|e| e.into_inner());
        if active
            .get(self.key)
            .is_some_and(|c| Arc::ptr_eq(c, &self.cell))
        {
            active.remove(self.key);
        }
        self.cell.wants_read.load(Ordering::Relaxed)
    }
}

impl<T> Drop for FlightLeader<'_, T> {
    fn drop(&mut self) {
        let mut slot = self.cell.slot.lock().unwrap_or_else(|e| e.into_inner());
        self.seal();
        *slot = Some(
            self.result
                .take()
                .unwrap_or_else(|| Err("采集线程异常退出".into())),
        );
        self.cell.cv.notify_all();
    }
}

fn run_flight<T>(
    flights: &Flights<T>,
    key: &str,
    wants_read: bool,
    leader: impl FnOnce(&FlightLeader<'_, T>) -> Result<Arc<T>>,
) -> Result<Arc<T>> {
    let cell = {
        use std::collections::hash_map::Entry;
        let mut active = flights.lock().unwrap_or_else(|e| e.into_inner());
        match active.entry(key.to_owned()) {
            Entry::Occupied(entry) => {
                let cell = entry.get().clone();
                if wants_read {
                    cell.wants_read.store(true, Ordering::Relaxed);
                }
                drop(active);
                return wait_flight(&cell);
            }
            Entry::Vacant(entry) => {
                let cell = entry.insert(Arc::default()).clone();
                cell.wants_read.store(wants_read, Ordering::Relaxed);
                cell
            }
        }
    };
    let mut guard = FlightLeader {
        flights,
        key,
        cell,
        result: None,
    };
    let result = leader(&guard);
    guard.result = Some(match &result {
        Ok(value) => Ok(value.clone()),
        Err(error) => Err(error.to_string()),
    });
    drop(guard);
    result
}

/// 单飞入口：领队采集并发布快照；同参跟随者等待复用。
/// Task 1（RAII）：成功、错误、panic 三条路径都发布结果并释放槽位——
/// 失败必须可重试，等待者必须拿到真实错误而非悬挂。
pub(crate) fn collect_flighted(opts: &SummaryOptions) -> Result<Arc<CollectionSnapshot>> {
    if antigravity_configured(opts) {
        return Ok(antigravity_flight(opts, true, false)?.collection.clone());
    }
    let ag = freeze_antigravity(opts)?;
    let key = collection_key_with(opts, &ag);
    collect_flighted_frozen(opts, &ag, &key)
}

pub(crate) struct QueryCollection {
    pub(crate) key: String,
    pub(crate) collection: Arc<CollectionSnapshot>,
    pub(crate) read: Arc<crate::history::ReadSnapshot>,
    pub(crate) generation: u64,
}

struct AntigravityFlightResult {
    collection: Arc<CollectionSnapshot>,
    query: Option<Result<Arc<QueryCollection>, String>>,
}

static ANTIGRAVITY_FLIGHTS: std::sync::LazyLock<Flights<AntigravityFlightResult>> =
    std::sync::LazyLock::new(|| Mutex::new(std::collections::HashMap::new()));

fn antigravity_request_key(opts: &SummaryOptions, collect: bool) -> String {
    format!(
        "{:?}",
        (
            opts.agent,
            AgentKind::ALL.map(|kind| opts.enabled(kind)),
            &opts.source_plans,
            [
                &opts.claude_dir,
                &opts.codex_dir,
                &opts.workbuddy_dir,
                &opts.workbuddy_ai_dir,
                &opts.antigravity_cli_dir,
                &opts.claude_projects_path,
            ],
            history_key(opts),
            [
                &opts.cache_dir,
                &opts.pricing_path,
                &opts.modelsdev_path,
                &opts.openrouter_path,
                &opts.pricing_index,
            ],
            // A request that observes changed inputs cannot inherit an
            // in-flight collection's already-loaded pricing snapshot.
            pricing_input_stamps(opts),
            opts.refresh,
            collect,
        ),
    )
}

fn antigravity_flight(
    opts: &SummaryOptions,
    collect: bool,
    wants_read: bool,
) -> Result<Arc<AntigravityFlightResult>> {
    // Register before taking the projection-to-read guard. Do not let a
    // forced collector join a flight that may only reuse recent history.
    let request = antigravity_request_key(opts, collect);
    run_flight(&ANTIGRAVITY_FLIGHTS, &request, wants_read, |flight| {
        let _round = lock_antigravity_round(opts);
        let common = collection_key_with(opts, &FrozenAntigravity::default());
        let collected = prepare_antigravity_collection(opts, collect, &common);
        // Close to new followers while holding the AG guard, not after it.
        // The cohort either has a query waiter now or will never need a read.
        let pin = flight.seal();
        let (key, collection) = collected?;
        let query = pin.then(|| {
            pin_query_collection(opts, key, collection.clone()).map_err(|error| error.to_string())
        });
        Ok(Arc::new(AntigravityFlightResult { collection, query }))
    })
}

fn pin_query_collection(
    opts: &SummaryOptions,
    key: CollectionKey,
    collection: Arc<CollectionSnapshot>,
) -> Result<Arc<QueryCollection>> {
    #[cfg(test)]
    if FAIL_QUERY_PIN.with(|fail| fail.replace(false)) {
        anyhow::bail!("synthetic read pin failure");
    }
    let read = open_read_snapshot(opts)?;
    // BEGIN is deferred: the first SELECT pins the WAL generation before
    // another Antigravity configuration can publish different models.
    let generation = read.generation()?;
    Ok(Arc::new(QueryCollection {
        key: key.full,
        collection,
        read,
        generation,
    }))
}

pub(crate) fn prepare_query_collection(
    opts: &SummaryOptions,
    collect: bool,
) -> Result<Arc<QueryCollection>> {
    if antigravity_configured(opts) {
        return antigravity_flight(opts, collect, true)?
            .query
            .as_ref()
            .expect("query registered for a pinned read")
            .clone()
            .map_err(anyhow::Error::msg);
    }
    let ag = FrozenAntigravity::default();
    let key = collection_key_with(opts, &ag);
    let collection = if !collect && let Some(recent) = recent_collection(&key) {
        recent
    } else {
        collect_flighted_frozen(opts, &ag, &key)?
    };
    pin_query_collection(opts, key, collection)
}

pub(crate) fn collect_flighted_frozen(
    opts: &SummaryOptions,
    ag: &FrozenAntigravity,
    key: &CollectionKey,
) -> Result<Arc<CollectionSnapshot>> {
    collect_flighted_with_key(
        crate::collection_status::global_tracker(),
        opts,
        key.clone(),
        &|generation| collect_inner(opts, generation, ag),
    )
}

/// U06：一次"只采集"的结果。
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct CollectOutcome {
    /// 本轮采集后历史库的 generation（有写入时已递增）。
    pub generation: u64,
    /// 本轮历史库是否确有新增或更新（`false` = 没有新数据，界面无需刷新）。
    pub changed: bool,
}

/// U06：**只做采集与历史库写入**——经与查询同一个 [`collect_flighted`]
/// 单飞协调器（不另起管线、不重复解析），不建查询快照、不聚合。
///
/// 同时把该轮采集结果登记为"最近一次采集结果"（[`recent_collection`]），
/// 供 `collect = false` 的自动刷新复用：自动刷新只基于**已提交**的历史建
/// 查询，不重复采集。
pub fn collect_only(opts: &SummaryOptions) -> Result<CollectOutcome> {
    let snapshot = collect_flighted(opts)?;
    let outcome = CollectOutcome {
        generation: snapshot.generation,
        changed: snapshot.changed,
    };
    Ok(outcome)
}

/// U06："最近一次采集结果"槽位：采集键 + 该轮采集快照（进程级单份）。
///
/// 持锁只做快照读取/投影/赋值，不在持锁期间调用采集；发布发生在采集串行锁
/// 内，读取不反向获取该锁。`collection_key` 在槽位锁外求值（可能读项目映射）。
/// U06："最近一次采集结果"槽位的类型：采集键 + 该轮采集快照。
type RecentCollection = Option<(CollectionKey, Arc<CollectionSnapshot>)>;

static RECENT_COLLECTION: std::sync::LazyLock<Mutex<RecentCollection>> =
    std::sync::LazyLock::new(|| Mutex::new(None));

fn remember_collection(key: CollectionKey, snapshot: Arc<CollectionSnapshot>) {
    let mut slot = RECENT_COLLECTION.lock().unwrap_or_else(|e| e.into_inner());
    *slot = Some((key, snapshot));
}

/// U06：最近一次采集结果——同键或仅应用范围为其子集时返回；来源配置、目录、
/// 价格路径或刷新标记不同都不复用。未命中返回 `None`，调用方退回采集。
pub(crate) fn recent_collection(key: &CollectionKey) -> Option<Arc<CollectionSnapshot>> {
    let slot = RECENT_COLLECTION.lock().unwrap_or_else(|e| e.into_inner());
    recent_matching(&slot, key)
}

fn recent_matching(
    slot: &RecentCollection,
    key: &CollectionKey,
) -> Option<Arc<CollectionSnapshot>> {
    let agent = key.agent;
    match slot.as_ref() {
        Some((stored, snapshot)) if stored.full == key.full => Some(snapshot.clone()),
        // 采集范围只能从全部投影到单应用。只比对所选来源的映射修订，
        // 此处绝不重读未选应用的数据以构造另一个键。
        Some((stored, snapshot))
            if stored.agent.is_none()
                && agent.is_some()
                && stored.claim_inputs == key.claim_inputs
                && match agent {
                    Some(AgentKind::ClaudeCode) => stored.claude_revision == key.claude_revision,
                    Some(AgentKind::AntigravityCli) => {
                        stored.antigravity_revision == key.antigravity_revision
                    }
                    _ => true,
                } =>
        {
            Some(Arc::new(CollectionSnapshot {
                generation: snapshot.generation,
                retry_required: snapshot.retry_required,
                changed: snapshot.changed,
                sources: snapshot
                    .sources
                    .iter()
                    .filter(|source| Some(source.agent) == agent)
                    .cloned()
                    .collect(),
                warnings: snapshot
                    .warnings
                    .iter()
                    .filter(|warning| warning.agent.is_none() || warning.agent == agent)
                    .cloned()
                    .collect(),
                pricing: snapshot.pricing.clone(),
                pricing_revision: snapshot.pricing_revision.clone(),
            }))
        }
        _ => None,
    }
}

/// 测试专用（#[doc(hidden)]）：本进程内该采集键已经跑过的采集轮数。
///
/// 按**采集键**计数而不是全局峰值：并行测试各自使用独立临时来源目录，
/// 只观察自己的键，不受其它用例干扰。用于证明 `collect = false` 不触发
/// 采集、缓存缺失时必须退回采集。
#[doc(hidden)]
#[cfg(test)]
pub fn collect_rounds_for_tests(opts: &SummaryOptions) -> u64 {
    let key = collection_key(opts);
    COLLECT_ROUNDS
        .lock()
        .unwrap_or_else(|e| e.into_inner())
        .get(&key)
        .copied()
        .unwrap_or(0)
}

#[cfg(test)]
static COLLECT_ROUNDS: std::sync::LazyLock<Mutex<std::collections::HashMap<String, u64>>> =
    std::sync::LazyLock::new(|| Mutex::new(std::collections::HashMap::new()));

/// 登记一轮采集（领队工作开始时）。只在测试观察口径上使用，生产不做判定。
#[cfg(test)]
fn note_collect_round(key: &str) {
    let mut map = COLLECT_ROUNDS.lock().unwrap_or_else(|e| e.into_inner());
    *map.entry(key.to_string()).or_insert(0) += 1;
}

/// Task 2：来源包装器——discover 结果已被防御性去重（固定文件清单）。
struct DedupSource {
    inner: Box<dyn Source>,
    keep: Vec<PathBuf>,
    errors: Vec<String>,
    /// 本轮发现全集（含被隔离/被更大根认领的文件），诊断取证用。
    _discovered: Vec<PathBuf>,
}

impl Source for DedupSource {
    fn agent(&self) -> AgentKind {
        self.inner.agent()
    }

    fn root(&self) -> &std::path::Path {
        self.inner.root()
    }

    fn antigravity_cli(&self) -> Option<&AntigravitySource> {
        self.inner.antigravity_cli()
    }

    /// H02：多根语义必须转发——包装层丢掉归档根会让清理与告警只看第一个根。
    fn roots(&self) -> Vec<PathBuf> {
        self.inner.roots()
    }

    fn discover_with_errors(&self) -> (Vec<PathBuf>, Vec<String>) {
        (self.keep.clone(), self.errors.clone())
    }

    /// A03：解析上下文修订必须转发——否则包装层会悄悄丢掉"外部配置参与
    /// 缓存命中"这条语义（映射变化后磁盘缓存仍会命中旧归属）。
    fn context_revision(&self) -> &str {
        self.inner.context_revision()
    }

    fn parse_file(&self, path: &std::path::Path) -> crate::source::FileParse {
        self.inner.parse_file(path)
    }

    fn content_fingerprint(&self, path: &std::path::Path) -> Option<String> {
        self.inner.content_fingerprint(path)
    }
}

/// 可注入 leader 工作的单飞实现（测试注入失败/panic 闭包）。
///
/// PR2：真实采集生命周期经进程级状态单例登记；状态机测试用
/// [`collect_flighted_with_on`] 注入隔离实例，不污染全局状态。
#[cfg(test)]
fn collect_flighted_with(
    opts: &SummaryOptions,
    leader: &dyn Fn(u64) -> Result<CollectionSnapshot>,
) -> Result<Arc<CollectionSnapshot>> {
    collect_flighted_with_on(crate::collection_status::global_tracker(), opts, leader)
}

/// 状态可注入的单飞实现：只有真正执行的领队经 `tracker` 产生 start/end，
/// 跟随者与排队者不产生任何状态转换。生产路径传
/// [`crate::collection_status::global_tracker`]。
#[cfg(test)]
pub(crate) fn collect_flighted_with_on(
    tracker: &CollectionStatusTracker,
    opts: &SummaryOptions,
    leader: &dyn Fn(u64) -> Result<CollectionSnapshot>,
) -> Result<Arc<CollectionSnapshot>> {
    let key = collection_key_with(opts, &freeze_antigravity(opts)?);
    collect_flighted_with_key(tracker, opts, key, leader)
}

fn collect_flighted_with_key(
    tracker: &CollectionStatusTracker,
    opts: &SummaryOptions,
    key: CollectionKey,
    leader: &dyn Fn(u64) -> Result<CollectionSnapshot>,
) -> Result<Arc<CollectionSnapshot>> {
    let probe_key = key.full.clone();
    run_flight(&INFLIGHT, &probe_key, false, |_| {
        let generation = COLLECT_GENERATION.fetch_add(1, Ordering::Relaxed);
        // 串行闸门：不同参数的采集排队执行（同参跟随者不经过这里，仍在航班上等待）。
        {
            let _serial = COLLECT_SERIAL.lock().unwrap_or_else(|e| e.into_inner());
            // U06 测试观察：领队工作开始计一轮（跟随者不计——它们没有真的采集）。
            #[cfg(test)]
            note_collect_round(&probe_key);
            let in_flight = COLLECT_IN_FLIGHT.fetch_add(1, Ordering::SeqCst) + 1;
            COLLECT_MAX_IN_FLIGHT.fetch_max(in_flight, Ordering::SeqCst);
            // N06：领队工作（采集 + 历史库写入提交）登记为"进行中的提交"——
            // 手动与定时入口同样被覆盖，退出路径的等待因此完整。
            let _submission = SubmissionGuard::enter();
            // PR2 F01：取得串行锁后才进入 running——排队等待不算正在读取；
            // 终态在采集闭包与历史提交结果确定后、释放串行锁前完成内存转换，
            // 下一领队的 start 不可能被上一领队的 end 覆盖。观察者通知在状态锁
            // 外（tracker 内部保证）；观察者不得同步重入采集（会与本锁互等）。
            let mut status = tracker.begin_run(opts.trigger.into());
            // F04：受控延迟/一次性失败注入只存在于验收构建；生产构建没有这条
            // 环境变量通道，恒为 Ok(())。
            let injected = crate::acceptance::before_leader_work();
            let r = match injected {
                Ok(()) => leader(generation).map(|snapshot| {
                    let snapshot = Arc::new(snapshot);
                    // 所有入口共用；在串行锁内发布，旧航班的迟到跟随者不再覆盖新价格。
                    if snapshot.retry_required {
                        // Previously good history remains queryable, but an unstable
                        // transcript must not turn this projection into a recent hit.
                        let mut slot = RECENT_COLLECTION.lock().unwrap_or_else(|e| e.into_inner());
                        *slot = None;
                    } else {
                        remember_collection(key, snapshot.clone());
                    }
                    snapshot
                }),
                Err(msg) => Err(anyhow::anyhow!(msg)),
            };
            COLLECT_IN_FLIGHT.fetch_sub(1, Ordering::SeqCst);
            match &r {
                Ok(snap) => {
                    status.finish_success(snap.generation, snap.changed, !snap.warnings.is_empty())
                }
                Err(e) => status.finish_error(e.to_string()),
            }
            r
        }
    })
}

/// Task 2：路径规范化——canonicalize 优先；不存在时用绝对路径 +
/// 组件清理（剥离 `.` 与空组件）作为稳定 fallback（大小写保留，
/// Windows 大小写不敏感重叠由后扫描方的精确键比对兜底）。
///
/// H06 修复：Windows 的 `canonicalize` 会加上 `\\?\`（UNC 为 `\\?\UNC\`）
/// 前缀，而后备路径没有——同一位置因此出现两种写法，导致"存在的目录"与其
/// "尚不存在的子目录"被判成互不嵌套（来源冲突漏检），缓存键也会随目录存在
/// 与否分裂。统一剥离该前缀，保证同一位置永远得到同一字符串。
pub(crate) fn normalize_path(p: &std::path::Path) -> PathBuf {
    match p.canonicalize() {
        Ok(c) => strip_verbatim(c),
        // Task 2（审阅）：fallback 折叠 `.`、`..` 与空组件——`a\..\shared`
        // 与 `a\shared` 规范化到同一路径（目录不存在时 canonicalize 失败）。
        Err(_) => {
            let abs = if p.is_absolute() {
                p.to_path_buf()
            } else {
                std::env::current_dir().unwrap_or_default().join(p)
            };
            let mut stack: Vec<std::ffi::OsString> = Vec::new();
            for comp in abs.components() {
                match comp {
                    std::path::Component::CurDir => {}
                    std::path::Component::ParentDir => {
                        stack.pop();
                    }
                    other => stack.push(other.as_os_str().to_os_string()),
                }
            }
            let mut out = PathBuf::new();
            for s in stack {
                out.push(s);
            }
            strip_verbatim(out)
        }
    }
}

/// 剥离 Windows 的 `\\?\`（UNC 为 `\\?\UNC\`）逐字前缀——让
/// `canonicalize` 结果与后备路径同构（见 [`normalize_path`]）。其他平台无此
/// 前缀，函数等同恒等变换。
pub(crate) fn strip_verbatim(path: PathBuf) -> PathBuf {
    let s = path.to_string_lossy();
    if let Some(rest) = s.strip_prefix(r"\\?\UNC\") {
        return PathBuf::from(format!(r"\\{rest}"));
    }
    if let Some(rest) = s.strip_prefix(r"\\?\") {
        return PathBuf::from(rest);
    }
    path
}

fn collect_inner(
    opts: &SummaryOptions,
    generation: u64,
    ag: &FrozenAntigravity,
) -> Result<CollectionSnapshot> {
    let collected = match &ag.discovered {
        Some((sources, diagnostics, _)) => {
            collect_discovered_with_sources(sources, &diagnostics.warnings, opts, Some(ag))?
        }
        None => {
            let sources = make_sources(opts, &claim_agents(opts), ag)?;
            collect_all_with_sources(sources, opts, generation)?
        }
    };
    Ok(CollectionSnapshot {
        generation: collected.generation,
        retry_required: collected.retry_required,
        changed: collected.changed,
        sources: collected.sources,
        warnings: collected.warnings,
        pricing: collected.pricing,
        pricing_revision: collected.pricing_revision,
    })
}

/// 可注入来源的采集实现（测试用 MockSource 走同一管线）。
#[cfg(test)]
static TEST_COLLECT_DELAY_MS: AtomicU64 = AtomicU64::new(0);

/// PR3 §8.2：整轮来源发现——排序后的来源共享目录台账遍历，文件按规范化
/// 身份认领（最小规范化根优先，结果不随输入顺序改变）；跨应用同一文件被
/// 两个 adapter 认领 → **隔离**该文件并在两侧诊断（不再整体报错，其余来源
/// 继续）；同应用重复（别名/嵌套根）只认领一次。返回包装后的来源
/// （discover 固定为认领清单）与全局诊断。
type AgClaim = (String, String);

#[derive(Default)]
struct AgClaims {
    provisional: std::collections::BTreeSet<AgClaim>,
    retained: std::collections::BTreeSet<AgClaim>,
    peer_topology: crate::source::PeerTopology,
}

#[derive(Default)]
struct DiscoveryDiagnostics {
    warnings: Vec<String>,
    // Indices into the original source list, preserved in the wrapped result.
    file_conflict_sources: std::collections::BTreeSet<usize>,
}

type DedupedSources = (Vec<Box<dyn Source>>, DiscoveryDiagnostics, Arc<AgClaims>);

#[cfg(test)]
thread_local! {
    static DISCOVERY_COUNTS: std::cell::Cell<Option<[usize; 5]>> = const { std::cell::Cell::new(None) };
    static FAIL_QUERY_PIN: std::cell::Cell<bool> = const { std::cell::Cell::new(false) };
    static AG_DB_ATTEMPTS: std::cell::Cell<usize> = const { std::cell::Cell::new(0) };
}

fn discover_round(sources: Vec<Box<dyn Source>>, resolved_roots: bool) -> Result<DedupedSources> {
    // 1) 排序：(agent, 最小规范化根键, 原顺序) —— 稳定认领者（§9.4 第 3 条）
    let root_keys: Vec<String> = sources
        .iter()
        .map(|s| {
            s.roots()
                .iter()
                .map(|r| normalize_path(r).to_string_lossy().to_lowercase())
                .min()
                .unwrap_or_default()
        })
        .collect();
    let mut order: Vec<usize> = (0..sources.len()).collect();
    order.sort_by(|&a, &b| {
        sources[a]
            .agent()
            .as_str()
            .cmp(sources[b].agent().as_str())
            .then_with(|| root_keys[a].cmp(&root_keys[b]))
            .then_with(|| a.cmp(&b))
    });
    // 2) 同应用目录只进一次；保留跨应用子目录认领，由文件身份统一仲裁。
    let mut ledger = crate::source::DirVisitLedger::for_round(resolved_roots);
    if sources
        .iter()
        .any(|source| source.agent() == AgentKind::AntigravityCli)
    {
        ledger.track_peer_topology();
    }
    let mut discovered: Vec<(Vec<PathBuf>, Vec<String>)> =
        vec![(Vec::new(), Vec::new()); sources.len()];
    for &i in &order {
        let agent = sources[i].agent();
        for root in sources[i].roots() {
            ledger.observe_peer_path(&root, agent);
        }
        #[cfg(test)]
        DISCOVERY_COUNTS.with(|probe| {
            if let Some(mut counts) = probe.get() {
                counts[AgentKind::ALL.iter().position(|&a| a == agent).unwrap()] += 1;
                probe.set(Some(counts));
            }
        });
        let (mut files, errors) = sources[i].discover_with_ledger(&mut ledger);
        if !errors.is_empty() {
            ledger.peer_discovery_incomplete(agent);
        }
        files.sort();
        discovered[i] = (files, errors);
    }
    // 3) 文件身份认领：同 agent 首个（根键最小）认领；跨应用冲突整组隔离
    struct Claim {
        src: usize,
        agent: AgentKind,
        file: PathBuf,
    }
    let mut claims: std::collections::HashMap<String, Vec<Claim>> =
        std::collections::HashMap::new();
    let mut antigravity_claims = AgClaims {
        peer_topology: ledger.take_peer_topology(),
        ..AgClaims::default()
    };
    for (idx, (files, _)) in discovered.iter().enumerate() {
        let agent = sources[idx].agent();
        for f in files {
            let key = normalize_path(f).to_string_lossy().to_lowercase();
            if agent == AgentKind::AntigravityCli {
                antigravity_claims
                    .provisional
                    .insert((root_keys[idx].clone(), key.clone()));
            }
            claims.entry(key).or_default().push(Claim {
                src: idx,
                agent,
                file: f.clone(),
            });
        }
    }
    let mut keep: Vec<Vec<PathBuf>> = vec![Vec::new(); sources.len()];
    let mut diagnostics = DiscoveryDiagnostics::default();
    for (identity, group) in claims {
        let agents: std::collections::HashSet<AgentKind> = group.iter().map(|c| c.agent).collect();
        if agents.len() > 1 {
            // 跨应用同文件：整组隔离 + 双侧诊断（不按扫描顺序选择）
            diagnostics
                .file_conflict_sources
                .extend(group.iter().map(|claim| claim.src));
            let mut names: Vec<&str> = agents.iter().map(|a| a.as_str()).collect();
            names.sort_unstable();
            let msg = format!(
                "文件归属冲突：{} 同时被 {} 认领；本轮隔离该文件（其余来源照常读取）",
                group[0].file.display(),
                names.join(" 与 ")
            );
            diagnostics.warnings.push(msg);
            continue;
        }
        // 同 agent：发现顺序已按根键排序 → 首个认领者即最小规范化根
        let winner = group
            .iter()
            .min_by_key(|c| (root_keys[c.src].clone(), c.src))
            .expect("分组非空");
        if winner.agent == AgentKind::AntigravityCli {
            antigravity_claims
                .retained
                .insert((root_keys[winner.src].clone(), identity));
        }
        keep[winner.src].push(winner.file.clone());
    }
    for k in &mut keep {
        k.sort();
    }
    let mut wrapped: Vec<Box<dyn Source>> = Vec::new();
    for (idx, src) in sources.into_iter().enumerate() {
        let (files, errors) = std::mem::take(&mut discovered[idx]);
        wrapped.push(Box::new(DedupSource {
            inner: src,
            keep: std::mem::take(&mut keep[idx]),
            errors,
            _discovered: files,
        }));
    }
    Ok((wrapped, diagnostics, Arc::new(antigravity_claims)))
}

/// 供集成测试注入 mock source（Task 2）。
#[doc(hidden)]
#[derive(Debug)]
pub struct CollectedView {
    pub events: Vec<UsageEvent>,
    pub warnings: Vec<String>,
}

/// 供集成测试注入 mock source（Task 2）——走与生产完全相同的重叠去重。
/// H07：生产采集不再回读事件（改由查询层流式读取），测试入口仍回读一份，
/// 便于断言"这一轮到底写进了什么"。
#[doc(hidden)]
pub fn collect_all_with_sources_for_test(
    sources: Vec<Box<dyn Source>>,
    opts: &SummaryOptions,
) -> Result<CollectedView> {
    let c = collect_all_with_sources(sources, opts, 0)?;
    let history = open_history(opts)?;
    let events: Vec<UsageEvent> = history
        .stored_events_filtered(opts.agent)?
        .iter()
        .map(usage_event_of)
        .collect();
    Ok(CollectedView {
        events,
        warnings: c.warnings.into_iter().map(|w| w.message).collect(),
    })
}

/// SF09/AP01：**唯一**的有效来源目录解析——「启用 + 显式目录或工具默认根」。
///
/// 保存校验（壳内的 `source_config_set`）与采集校验都经本函数，因此
/// 「配置字段缺失 = 默认启用 + 默认根」这条语义在两处不会分叉：早期实现里
/// 保存校验把 `None` 当成"不参与校验"，于是用户能保存一份采集层必然拒绝的
/// 配置。未启用 → 空集合（用户可借停用恢复冲突）。
/// H02：返回**全部**根——Codex 默认来源含 `sessions/` 与 `archived_sessions/`，
/// 两者都必须参与冲突校验，不能只看第一个。
pub fn effective_source_roots(
    kind: AgentKind,
    enabled: bool,
    dir: Option<&std::path::Path>,
) -> Result<Vec<std::path::PathBuf>> {
    if !enabled {
        return Ok(Vec::new());
    }
    Ok(match (dir, kind) {
        (Some(d), _) => vec![d.to_path_buf()],
        (None, AgentKind::ClaudeCode) => vec![ClaudeSource::default_root()?],
        (None, AgentKind::Codex) => CodexSource::default_roots()?,
        // WB04：两个 WorkBuddy 的默认根（固定候选集）
        (None, AgentKind::WorkBuddy | AgentKind::WorkBuddyAi) => {
            vec![crate::source::workbuddy::WorkBuddySource::default_root(
                kind,
            )?]
        }
        (None, AgentKind::AntigravityCli) => vec![AntigravitySource::default_root()?],
    })
}

/// 兼容入口：首个有效根（单根来源）。多根来源请用
/// [`effective_source_roots`]——只看第一个根会漏掉归档目录。
pub fn effective_source_dir(
    kind: AgentKind,
    enabled: bool,
    dir: Option<&std::path::Path>,
) -> Result<Option<std::path::PathBuf>> {
    Ok(effective_source_roots(kind, enabled, dir)?
        .into_iter()
        .next())
}

/// AP01：由设置解析**全部启用来源的全部根**（保存校验与采集入口同源）。
pub fn effective_source_dirs_from_settings(
    settings: &crate::settings::Settings,
) -> Result<Vec<(AgentKind, std::path::PathBuf)>> {
    let mut out = Vec::new();
    for kind in AgentKind::ALL {
        let cfg = settings.source_config(kind);
        let dir = cfg.dir.as_deref().map(std::path::Path::new);
        for root in effective_source_roots(kind, cfg.enabled, dir)? {
            out.push((kind, root));
        }
    }
    Ok(out)
}

fn collect_all_with_sources(
    sources: Vec<Box<dyn Source>>,
    opts: &SummaryOptions,
    _generation: u64,
) -> Result<Collected> {
    let (sources, diagnostics, _) = discover_round(sources, opts.source_plans.is_some())?;
    collect_discovered_with_sources(&sources, &diagnostics.warnings, opts, None)
}

fn collect_discovered_with_sources(
    sources: &[Box<dyn Source>],
    overlap_warnings: &[String],
    opts: &SummaryOptions,
    ag: Option<&FrozenAntigravity>,
) -> Result<Collected> {
    // U06：自动读取的进度日志降级（见 `path_info!`）；唯一例外是"本轮确有
    // 历史库写入"的那条摘要。
    let auto = opts.trigger.is_auto();
    let t_total = std::time::Instant::now();
    let pricing_path = pricing_file_path(opts.pricing_path.as_ref());
    let openrouter_path = openrouter_file_path(opts.openrouter_path.as_ref());
    let modelsdev_path = modelsdev_file_path(opts.modelsdev_path.as_ref());
    let index_path = pricing_index_path(opts.pricing_index.as_ref());
    // M11：签名一致时复用进程内缓存/索引文件，仅签名变化才重解析双快照。
    // SF04：签名同时作为价格修订号进入采集快照/查询会话。
    let t_pricing = std::time::Instant::now();
    let (pricing, pricing_revision, pricing_warnings, cache_hit) = Pricing::load_cached_revision(
        Some(&pricing_path),
        Some(&modelsdev_path),
        Some(&openrouter_path),
        &index_path,
    );
    let mut warnings: Vec<CollectionWarning> = pricing_warnings
        .into_iter()
        .map(CollectionWarning::global)
        .collect();
    path_info!(
        auto,
        "价格加载：{}，{:.0} ms",
        if cache_hit {
            "进程内缓存命中"
        } else {
            "重建（快照/索引）"
        },
        t_pricing.elapsed().as_millis()
    );
    // H04：打开历史库并完成一次性遗留迁移。历史库是事实源——打不开就
    // 明确报错，不静默回退到"只扫现存日志"（计划不变量 7）。
    let history = open_history(opts)?;
    // H03：迁移必须先于任何旧版本缓存的版本重建/purge 执行。
    if let Some(rep) =
        crate::history::migrate_legacy_cache(&history, &legacy_cache_file_path(opts))?
    {
        path_info!(
            auto,
            "遗留缓存迁移：文件 {}，事件行 {}，新增 {}，更新 {}，已存在 {}，冲突 {}，拒绝 {}",
            rep.files,
            rep.events_seen,
            rep.inserted,
            rep.updated,
            rep.unchanged,
            rep.conflicts,
            rep.rejected
        );
        if rep.rejected > 0 {
            warnings.push(CollectionWarning::global(format!(
                "遗留缓存有 {} 条记录字段不合法，未迁入（其余已迁移）",
                rep.rejected
            )));
        }
    }
    warnings.extend(
        overlap_warnings
            .iter()
            .cloned()
            .map(CollectionWarning::global),
    );
    #[cfg(test)]
    {
        let d = TEST_COLLECT_DELAY_MS.load(Ordering::Relaxed);
        if d > 0 {
            std::thread::sleep(std::time::Duration::from_millis(d));
        }
    }

    // PR3：来源按根实例采集；报告按 agent 聚合（GUI 契约：每应用一行）。
    let mut reports_by_agent: Vec<(AgentKind, CollectStats)> = Vec::new();
    let mut reports: Vec<SourceReport> = Vec::new();
    let mut all_events: Vec<UsageEvent> = Vec::new();
    let mut registrations: Vec<crate::history::SourceFileRecord> = Vec::new();
    let mut retractions: Vec<crate::history::EventRetraction> = Vec::new();
    let mut retry_required = false;
    // H04：来源登记（指纹）按 (app, 来源上下文, 规范化路径) 索引——指纹一致
    // 且**根集合未变**的来源文件本轮不重解析，其事件已在库中。换根后同一
    // 文件必须重新解析（子目录日志的项目归属随根变化），不得沿用旧归属。
    let known: std::collections::HashMap<
        (AgentKind, String, String),
        crate::history::StoredSourceFile,
    > = history
        .source_files()?
        .into_iter()
        .map(|f| ((f.key.app, f.key.root.clone(), f.key.path.clone()), f))
        .collect();

    for src in sources
        .iter()
        .filter(|src| collects_agent(opts, src.agent()))
    {
        let kind = src.agent();
        let t_agent = std::time::Instant::now();
        let mut stats = CollectStats::default();
        let (files, discovery_errors) = src.discover_with_errors();
        let workspace_diagnostic = src
            .antigravity_cli()
            .and_then(AntigravitySource::workspace_diagnostic);
        if let Some(warning) = workspace_diagnostic {
            warnings.push(CollectionWarning::workspace(warning));
        }
        // B4：发现期异常必须可见；发现失败的来源不参与缓存清理。
        for e in &discovery_errors {
            warnings.push(CollectionWarning::source(kind, e.clone()));
        }
        if files.is_empty() && !src.roots().iter().any(|r| r.is_dir()) {
            for root in src.roots() {
                warnings.push(CollectionWarning::source(
                    kind,
                    format!(
                        "{} 目录不存在：{}",
                        match kind {
                            AgentKind::ClaudeCode => "Claude",
                            AgentKind::Codex => "Codex",
                            AgentKind::WorkBuddy => "WorkBuddy",
                            AgentKind::WorkBuddyAi => "WorkBuddy AI",
                            AgentKind::AntigravityCli => "Antigravity CLI",
                        },
                        root.display()
                    ),
                ));
            }
        }
        let mut agent_seen: std::collections::HashSet<String> = std::collections::HashSet::new();
        let mut cached_hits = 0u32;
        let mut reparsed = 0u32;
        let mut parsed_events_total = 0u64;
        let mut parse_ms_total = 0u128;
        let mut unstable = 0u32;
        let mut io_failed = 0u32;
        // R05/A03/H02：来源上下文 = agent + 规范化根集合 + 解析上下文修订。
        // 换根、换 agent、外部配置（如 Claude 项目映射）变化都会让指纹命中
        // 失效并重新解析，不会继续把旧归属供数。
        let root_ctx = src
            .roots()
            .iter()
            .map(|r| normalize_path(r).to_string_lossy().to_lowercase())
            .collect::<Vec<_>>()
            .join(";");
        // N01：解析规则修订进入缓存命中键——规则变化让已登记指纹的文件
        // 重解析一次（存储值无该前缀 → 首轮必然失配 → 重解析并重新登记）。
        let source_context_rev = format!("{}|{}", PARSE_RULES_REVISION, src.context_revision());
        let antigravity = kind == AgentKind::AntigravityCli;
        let native = ag.filter(|_| antigravity);
        for file in &files {
            let path_str = file.display().to_string();
            let path_key = normalize_path(file).to_string_lossy().to_lowercase();
            agent_seen.insert(path_key.clone());
            let frozen = native.and_then(|ag| ag.native_files.get(&path_key));
            let context_rev = match native {
                Some(_) => format!(
                    "{source_context_rev}|nm3:{}",
                    frozen.map_or("unavailable", |file| file.projection.revision.as_str())
                ),
                None => source_context_rev.clone(),
            };
            let size = file_size(file);
            let mt = mtime_ms(file).ok();
            let fingerprint = size.zip(mt).and_then(|(s, m)| {
                if antigravity {
                    if opts.refresh {
                        return None;
                    }
                    let sha = src.content_fingerprint(file)?;
                    if native.is_some() && frozen.is_none_or(|file| file.transcript_sha256 != sha) {
                        return None;
                    }
                    Some(format!("{s}:{m}:{sha}"))
                } else {
                    Some(format!("{s}:{m}"))
                }
            });
            // H04：指纹一致且来源上下文未变 → 本轮不重解析——该文件的事件
            // 已经在历史库里，统计沿用上次解析结果。
            if !opts.refresh
                && let Some(prev) = known.get(&(kind, root_ctx.clone(), path_key.clone()))
                && let Some(fp) = fingerprint.as_deref()
                && prev.state == "present"
                && prev.fingerprint == fp
                && prev.context_revision == context_rev
            {
                stats.add_file(&crate::source::FileParse {
                    stats: prev.stats.clone(),
                    events: Vec::new(),
                    ..crate::source::FileParse::default()
                });
                cached_hits += 1;
                continue;
            }
            // B4：解析前取指纹、解析后复核——追加中的文件不登记成功指纹
            //（否则旧内容配上新指纹，此后永远命中陈旧结果）。
            let fp_before = (size, mt);
            let t = std::time::Instant::now();
            let parsed = src.parse_file(file);
            parse_ms_total += t.elapsed().as_millis();
            reparsed += 1;
            let fp_after = (file_size(file), mtime_ms(file).ok());
            let stable_metadata =
                fp_before == fp_after && fp_after.0.is_some() && fp_after.1.is_some();
            let verified_hash = if antigravity && stable_metadata && parsed.stats.io_errors == 0 {
                src.content_fingerprint(file)
            } else {
                None
            };
            let stable = stable_metadata
                && (!antigravity
                    || verified_hash.is_some()
                        && verified_hash.as_deref() == parsed.content_sha256.as_deref()
                        && (native.is_none()
                            || frozen.is_some_and(|file| {
                                verified_hash.as_deref() == Some(file.transcript_sha256.as_str())
                            })));
            retry_required |= native.is_some() && (!stable || parsed.stats.io_errors != 0);
            if antigravity && parsed.stats.io_errors > 0 {
                io_failed += 1;
                warnings.push(CollectionWarning::source(
                    kind,
                    "Antigravity CLI 转写读取失败，本轮不采入该文件".to_string(),
                ));
            } else if !stable {
                unstable += 1;
                warnings.push(CollectionWarning::source(
                    kind,
                    format!("采集期间文件变化，本轮不登记指纹: {}", path_str),
                ));
            } else if parsed.stats.io_errors > 0 {
                io_failed += 1;
                warnings.push(CollectionWarning::source(
                    kind,
                    format!(
                        "文件读取失败，本轮不登记指纹（已解析部分不影响统计）: {}",
                        path_str
                    ),
                ));
            } else {
                registrations.push(crate::history::SourceFileRecord {
                    key: crate::history::SourceFileKey {
                        app: kind,
                        root: root_ctx.clone(),
                        path: path_key.clone(),
                    },
                    fingerprint: match verified_hash {
                        Some(sha) => format!(
                            "{}:{}:{sha}",
                            fp_after.0.expect("稳定文件有大小"),
                            fp_after.1.expect("稳定文件有修改时间"),
                        ),
                        None => fingerprint.unwrap_or_default(),
                    },
                    size_bytes: fp_after.0.unwrap_or(0),
                    mtime_ms: fp_after.1.unwrap_or(0),
                    context_revision: context_rev.clone(),
                    last_success_utc: Some(jiff::Timestamp::now().to_string()),
                    stats: parsed.stats.clone(),
                });
            }
            stats.add_file(&parsed);
            if !antigravity || (stable && parsed.stats.io_errors == 0) {
                if antigravity {
                    retractions.extend(parsed.retractions.into_iter().map(|strong_id| {
                        crate::history::EventRetraction {
                            strong_id,
                            source_file: path_key.clone(),
                        }
                    }));
                }
                parsed_events_total += parsed.events.len() as u64;
                all_events.extend(parsed.events);
            }
        }
        stats.files_scanned = files.len() as u64;
        path_info!(
            auto,
            "采集 {}: 文件 {}（指纹命中 {} / 重解析 {}），解析 {} ms，解析层事件 {}，累计 {} ms",
            kind.as_str(),
            files.len(),
            cached_hits,
            reparsed,
            parse_ms_total,
            parsed_events_total,
            t_agent.elapsed().as_millis()
        );
        if unstable > 0 {
            log::warn!(
                "采集 {}: {unstable} 个文件采集期间持续变化，本轮未登记指纹",
                kind.as_str()
            );
        }
        if io_failed > 0 {
            log::warn!(
                "采集 {}: {io_failed} 个文件读取失败，本轮未登记指纹（下轮重试）",
                kind.as_str()
            );
        }
        // B5/F06 + H04：已消失的来源文件只标记状态，**绝不**删除已保存的
        // 用量（不变量 3）；发现失败时不做任何标记（无法区分"已删除"与
        // "暂时读不到"）。
        if workspace_diagnostic.is_none()
            && discovery_errors.is_empty()
            && src.roots().iter().any(|r| r.is_dir())
        {
            let stale: Vec<crate::history::SourceFileKey> = known
                .values()
                .filter(|f| {
                    f.key.app == kind && f.key.root == root_ctx && !agent_seen.contains(&f.key.path)
                })
                .map(|f| f.key.clone())
                .collect();
            if !stale.is_empty() {
                let n = history.mark_sources_missing(&stale)?;
                path_info!(
                    auto,
                    "来源缺失（{}）：{} 个文件标记为 missing（已保存用量保留）",
                    kind.as_str(),
                    n
                );
            }
        }
        match reports_by_agent.iter_mut().find(|(k, _)| *k == kind) {
            Some((_, existing)) => existing.merge_from(&stats),
            None => reports_by_agent.push((kind, stats)),
        }
    }
    for (kind, stats) in reports_by_agent {
        reports.push(SourceReport { agent: kind, stats });
    }

    // 全局去重（跨文件、按 agent 规则；Claude 额外合并跨会话复制副本）。
    // 去重结果既用于统计，也用于写库：同一请求的流式重发在内存里就按终值
    // 收敛，库内不需要再处理这种重复；副本的会话身份与来源位置随保留事件
    // 一起写入，保证后续单文件增量重扫仍命中同一事实。
    let t_dedupe = std::time::Instant::now();
    let before = all_events.len();
    let dedupe = dedupe_events(all_events);
    let dropped = dedupe.dropped;
    let copy_count = dedupe.copies.len();
    // 副本证据先按下标挂到保留事件上（此时仍是去重输出的原顺序）。
    let mut events: Vec<(UsageEvent, Vec<UsageEvent>)> =
        dedupe.events.into_iter().map(|e| (e, Vec::new())).collect();
    for (kept, copy) in dedupe.copies {
        events[kept].1.push(copy);
    }
    path_info!(
        auto,
        "去重：{} → {}（丢弃 {}，跨会话副本 {}），{} ms",
        before,
        events.len(),
        dropped.iter().map(|(_, n)| n).sum::<u64>(),
        copy_count,
        t_dedupe.elapsed().as_millis()
    );
    events.extend(
        dedupe
            .antigravity_observations
            .into_iter()
            .map(|e| (e, Vec::new())),
    );

    // H04：按事件时间升序写入历史库——同一请求的多份来源记录在同一批内
    // 按"后写者胜出"合并，与全局去重"取时间戳最晚"的口径一致；写入按来源
    // 键 + 内容指纹去重；旧 Codex 唯一候选的模型纠正由采集写入入口单独处理。
    // 同一时刻按 `(session_id, source_path, line)` 排序：跨会话副本的库内
    // 代表与内存去重共用同一固定规则，不随文件发现顺序漂移。
    events.sort_by(|(a, _), (b, _)| {
        a.ts.cmp(&b.ts)
            .then_with(|| a.session_id.cmp(&b.session_id))
            .then_with(|| a.source_path.cmp(&b.source_path))
            .then_with(|| a.line.cmp(&b.line))
    });
    // 逐条预检 + 跳过不可写入的事件：单条坏记录（如模型名为空的遗留行）不得
    // 让整批回滚——否则一条坏事件会让**全部采集失败**，连已有历史都无法展示。
    // 跳过的条数进诊断，与适配器层的 bad_lines 口径一致（不静默吞掉）。
    let mut writes: Vec<crate::history::EventWrite> = Vec::with_capacity(events.len());
    let mut skipped_unwritable: Vec<(AgentKind, u64)> = Vec::new();
    for (ev, copies) in &events {
        let mut write = event_write_of(ev);
        // The original transcript decides the strong identity, origin, content
        // fingerprint and dedupe winner. Native evidence changes only this pair.
        if ev.agent.is_unknown_model(&ev.model)
            && let Some(file) = ag.and_then(|ag| ag.native_files.get(ev.source_path.as_str()))
            && let Ok(step) = ev.record_id.parse::<u64>()
            && let Some(model) = file.projection.models.get(&step)
        {
            write.model_raw.clone_from(model);
            write.model_identity =
                crate::model_identity::ModelIdentity::parse(model).identity_key();
        }
        for copy in copies {
            append_copy_evidence(&mut write, copy);
        }
        match history.can_write(&write) {
            Ok(true) => writes.push(write),
            Ok(false) => {
                if let Some((_, count)) = skipped_unwritable
                    .iter_mut()
                    .find(|(agent, _)| *agent == ev.agent)
                {
                    *count += 1;
                } else {
                    skipped_unwritable.push((ev.agent, 1));
                }
                log::warn!(
                    "跳过不可入库的事件（{} / {} / {:?}）：字段不合法",
                    ev.agent.as_str(),
                    ev.model,
                    ev.ts
                );
            }
            Err(e) => return Err(e),
        }
    }
    for (agent, count) in skipped_unwritable {
        warnings.push(CollectionWarning::source(
            agent,
            format!("{count} 条事件字段不合法，未写入历史库（其余照常入账）"),
        ));
    }
    let collected_write =
        history.write_collected_batch_with_retractions(&writes, &retractions, &registrations)?;
    let write_summary = collected_write.events;
    if collected_write.ambiguous_models > 0 {
        warnings.push(CollectionWarning::source(
            AgentKind::Codex,
            format!(
                "Codex 模型归属纠正候选不唯一：跳过 {} 条",
                collected_write.ambiguous_models
            ),
        ));
    }
    // U06：`changed` = 本轮确有新增或更新——决定定时线程是否发变化通知，
    // 也是自动触发下**唯一**保留 info 的依据（没有新数据就没有排障价值）。
    let changed = write_summary.changed_events() > 0;
    path_info!(
        auto && !changed && collected_write.ambiguous_models == 0,
        "历史库写入：新增 {}，更新 {}，删除 {}，已存在 {}，冲突 {}，陈旧 {}；合并旧重复 {}；别名 +{}，来源 +{}；Codex 模型纠正 {}，歧义跳过 {}",
        write_summary.inserted,
        write_summary.updated,
        write_summary.deleted,
        write_summary.unchanged,
        write_summary.conflicts,
        write_summary.stale,
        write_summary.merged,
        write_summary.aliases_added,
        write_summary.origins_added,
        collected_write.models_corrected,
        collected_write.ambiguous_models
    );
    // H07：采集只负责把**本轮解析出的**事件写入历史库并维护来源指纹；
    // 查询输入不再在这里回读（那会把整份历史物化进内存）。事件由查询层从
    // 只读快照流式读取，因此来源文件被删除、来源被停用、指纹被重置都不会让
    // 已保存的用量消失（不变量 3）。
    let history_generation = history.generation()?;
    for s in &mut reports {
        s.stats.duplicates_dropped = dropped
            .iter()
            .find(|(a, _)| *a == s.agent)
            .map(|(_, n)| *n)
            .unwrap_or(0);
        // 来源统计的“事件数”= 该应用在库中的事实数（含历史累积），用计数查询
        // 取得，避免为统计再物化一次事件集。
        s.stats.events = history.event_count_of(s.agent)?;
    }
    path_info!(
        auto,
        "采集完成：本轮解析 {} 项，警告 {}，总计 {} ms",
        registrations.len(),
        warnings.len(),
        t_total.elapsed().as_millis()
    );
    Ok(Collected {
        generation: history_generation,
        retry_required,
        changed,
        sources: reports,
        pricing,
        warnings,
        pricing_revision,
    })
}

/// H07：为查询建立一个只读快照（独立连接 + 显式读事务）。
///
/// 快照在 WAL 下提供一致读取视图：采集/导入提交之后，**旧查询看到的仍是事务
/// 开始时的数据**；快照随查询会话存活，被淘汰或超时时释放（`Drop` 兜底），
/// 不会长期占住读事务。
pub(crate) fn open_read_snapshot(
    opts: &SummaryOptions,
) -> Result<std::sync::Arc<crate::history::ReadSnapshot>> {
    let path = history_file_path(opts)?;
    let history = crate::history::HistoryDb::open(&path)
        .map_err(|e| anyhow::anyhow!("打开用量历史库失败：{e:#}"))?;
    Ok(std::sync::Arc::new(history.read_snapshot()?))
}

/// 本次查询冻结的时间范围（U01，回传给界面显示，与汇总数字同源）。
///
/// 字段保持**蛇形**命名：与 `SummaryReport`/`EventRow` 等既有 IPC 载荷一致；
/// 外层结构（`QueryHandle`）的 `camelCase` 改名不波及枚举内部字段。
#[derive(Debug, Clone, serde::Serialize)]
#[serde(tag = "granularity", rename_all = "snake_case")]
pub enum RangeView {
    /// 自然日模式：冻结的自然日闭区间（`None` = 该侧不限）。
    Day {
        from: Option<String>,
        to: Option<String>,
    },
    /// 时刻模式：`start_local`/`end_local` 是统计时区的本地时刻（精确到分钟，
    /// `end_local` 为用户选中的最后一分钟或 `as_of` 所在分钟），
    /// `start`/`end` 是 UTC 时刻（RFC3339，诊断用）。
    Instant {
        start_local: String,
        end_local: String,
        start: String,
        end: String,
    },
}

/// U01：四组时间参数（自然日预设 / 自然日区间 / 滚动窗口 / 自定义时刻）的
/// 分组标签——组间互斥，冲突时报出是哪几组。
const TIME_GROUP_DAYS_PRESET: &str = "自然日预设（days）";
const TIME_GROUP_DAYS_RANGE: &str = "自然日区间（from/to）";
const TIME_GROUP_ROLLING: &str = "滚动窗口（rolling_hours）";
const TIME_GROUP_CUSTOM: &str = "自定义时刻（start_at + end_at/until_now）";

/// H07/U01：冻结的时间边界——四组时间参数在建立快照时解析**一次**，汇总与
/// 分页共用同一份判定（不重复解析"今天"，也不因跨日界漂移）。
///
/// 两种边界模式（外加"全部时间"）：
/// - **自然日模式**：事件在统计时区的日期属于 `[from, to]` **且** `ts ≤ as_of`；
///   包含今天时同样包含今天已有的日汇总（既有语义，不当作时刻范围处理）。
/// - **时刻模式**：`start ≤ ts < end_exclusive`（`end_exclusive` 为 `None` 时以
///   `ts ≤ as_of` 截止，即 24h 与"至今"），且日汇总一律不参与。
/// - **全部时间**（无任何时间参数）：不设范围，也不按 `as_of` 截断——没有范围
///   不等于"以现在为上界的范围"。
#[derive(Debug, Clone, PartialEq, Eq)]
pub(crate) enum TimeBounds {
    /// 全部时间：无任何时间参数。
    Unbounded,
    /// 自然日模式（`days` 预设、`from`/`to` 区间、整日对齐的自定义区间）。
    Days {
        from: Option<jiff::civil::Date>,
        to: Option<jiff::civil::Date>,
        as_of: jiff::Timestamp,
    },
    /// 时刻模式（滚动 24h、非整日的自定义区间）。
    Instant {
        start: jiff::Timestamp,
        /// `None` = 以 `ts ≤ as_of` 截止（24h 与"至今"）。
        end_exclusive: Option<jiff::Timestamp>,
        as_of: jiff::Timestamp,
        /// 区间按查询时区覆盖的自然日两端（诊断与排除提示用；**不**用于过滤）。
        covers_from: jiff::civil::Date,
        covers_to: jiff::civil::Date,
        /// 展示用本地时刻（`YYYY-MM-DDTHH:MM`）。
        start_local: String,
        end_local: String,
        /// 展示用区间上界时刻：`end_exclusive - 1 分钟`（24h / 至今时 = `as_of`），
        /// 满足 `end + 1 分钟 == end_exclusive`。
        end: jiff::Timestamp,
    },
}

/// U01：本地时刻（分钟）→ 时刻，统一用 jiff 的 `compatible` 规则：
/// 夏令时**不存在的时刻往后取**（间隙后），**重复的时刻取较早的那个**（折叠前）。
fn local_minute_to_instant(
    dt: jiff::civil::DateTime,
    tz: &TimeZone,
    label: &str,
) -> Result<jiff::Timestamp> {
    tz.to_ambiguous_timestamp(dt)
        .compatible()
        .map_err(|e| anyhow::anyhow!("本地时刻 {label} 换算为时刻失败（{dt}）：{e}"))
}

/// U01：解析统计时区本地时刻参数（`YYYY-MM-DDTHH:MM`），截断到分钟
/// （用户只发分钟值；多余精度按分钟归一，不报错也不做加减）。
fn parse_local_minute(value: &str, label: &str) -> Result<jiff::civil::DateTime> {
    let dt: jiff::civil::DateTime = value.trim().parse().map_err(|e| {
        anyhow::anyhow!("{label} 应为统计时区本地时刻 YYYY-MM-DDTHH:MM：{value:?}（{e}）")
    })?;
    Ok(dt.date().at(dt.hour(), dt.minute(), 0, 0))
}

fn format_local_minute(dt: jiff::civil::DateTime) -> String {
    dt.strftime("%Y-%m-%dT%H:%M").to_string()
}

impl TimeBounds {
    pub(crate) fn resolve(opts: &SummaryOptions, as_of: &jiff::Zoned) -> Result<Self> {
        use jiff::civil::Date;
        let as_of_ts = as_of.timestamp();
        let tz = as_of.time_zone();

        // ── 四组参数互斥：先判组冲突，再判组内的值 ──
        let wants_custom = opts.start_at.is_some() || opts.end_at.is_some() || opts.until_now;
        let mut active: Vec<&str> = Vec::new();
        if opts.days.is_some() {
            active.push(TIME_GROUP_DAYS_PRESET);
        }
        if opts.from.is_some() || opts.to.is_some() {
            active.push(TIME_GROUP_DAYS_RANGE);
        }
        if opts.rolling_hours.is_some() {
            active.push(TIME_GROUP_ROLLING);
        }
        if wants_custom {
            active.push(TIME_GROUP_CUSTOM);
        }
        if active.len() > 1 {
            anyhow::bail!(
                "时间参数只能选一组（互斥）：{}。四组分别为 {TIME_GROUP_DAYS_PRESET}、\
                 {TIME_GROUP_DAYS_RANGE}、{TIME_GROUP_ROLLING}、{TIME_GROUP_CUSTOM}",
                active.join("、")
            );
        }
        if active.is_empty() {
            return Ok(Self::Unbounded);
        }

        // ── 组 1：自然日预设 days ──
        if let Some(n) = opts.days {
            let range = preset_days_range(as_of, n)?;
            return Ok(Self::Days {
                from: Some(range.from),
                to: Some(range.to),
                as_of: as_of_ts,
            });
        }

        // ── 组 2：自然日区间 from/to（保持原有解析与校验）──
        if opts.from.is_some() || opts.to.is_some() {
            let parse = |s: &str| -> Result<Date> {
                s.parse::<Date>().map_err(|e| {
                    // jiff 的 civil::Date 同时接受基本格式（YYYYMMDD，无连字符），
                    // 文案如实声明（J-P3-3），不假装只认扩展格式。
                    anyhow::anyhow!("日期格式应为 YYYY-MM-DD（YYYYMMDD 也可）: {s:?}（{e}）")
                })
            };
            let from = opts.from.as_deref().map(parse).transpose()?;
            let to = opts.to.as_deref().map(parse).transpose()?;
            if let (Some(f), Some(t)) = (from, to)
                && f > t
            {
                anyhow::bail!("起始日期晚于结束日期: {f} > {t}");
            }
            return Ok(Self::Days {
                from,
                to,
                as_of: as_of_ts,
            });
        }

        // ── 组 3：滚动窗口（只接受 24）──
        if let Some(hours) = opts.rolling_hours {
            if hours != 24 {
                anyhow::bail!(
                    "滚动窗口只支持 24 小时（rolling_hours = {hours}）：\
                     界面只提供「过去 24 小时」，其它窗口请用自定义时刻区间"
                );
            }
            let start = as_of_ts
                .checked_sub(jiff::Span::new().hours(24))
                .map_err(|e| anyhow::anyhow!("过去 24 小时的起点超出可表示范围：{e}"))?;
            let start_zoned = start.to_zoned(tz.clone());
            return Ok(Self::Instant {
                start,
                end_exclusive: None,
                as_of: as_of_ts,
                covers_from: start_zoned.date(),
                covers_to: as_of.date(),
                start_local: start_zoned.strftime("%Y-%m-%dT%H:%M").to_string(),
                end_local: as_of.strftime("%Y-%m-%dT%H:%M").to_string(),
                end: as_of_ts,
            });
        }

        // ── 组 4：自定义时刻区间 ──
        let Some(start_raw) = opts.start_at.as_deref() else {
            anyhow::bail!(
                "自定义时刻区间需要起点：{TIME_GROUP_CUSTOM} 允许的参数是 \
                 start_at +（end_at 或 until_now=true），当前缺少 start_at"
            );
        };
        let start_at = parse_local_minute(start_raw, "start_at")?;
        if opts.end_at.is_some() && opts.until_now {
            anyhow::bail!("自定义时刻区间的 end_at 与 until_now=true 互斥，二选一");
        }
        let end_at = opts
            .end_at
            .as_deref()
            .map(|s| parse_local_minute(s, "end_at"))
            .transpose()?;
        if end_at.is_none() && !opts.until_now {
            anyhow::bail!(
                "自定义时刻区间需要终点：给出 end_at（用户选中的最后一分钟，含）\
                 或 until_now=true"
            );
        }

        // 整日对齐检测（本地时刻上判断）：00:00 起、23:59 止或至今 → 自然日模式。
        let start_is_midnight = start_at.hour() == 0 && start_at.minute() == 0;
        let end_is_last_minute = end_at.is_some_and(|e| e.hour() == 23 && e.minute() == 59);
        if start_is_midnight && (end_is_last_minute || opts.until_now) {
            let from = start_at.date();
            let to = end_at.map(|e| e.date()).unwrap_or_else(|| as_of.date());
            if from > to {
                anyhow::bail!("自定义区间的起始日期晚于结束日期: {from} > {to}");
            }
            return Ok(Self::Days {
                from: Some(from),
                to: Some(to),
                as_of: as_of_ts,
            });
        }

        // 时刻模式换算：起点 = 本地(start_at)；终点 = 本地(end_at) + 1 分钟。
        let start = local_minute_to_instant(start_at, tz, "start_at")?;
        if start > as_of_ts {
            anyhow::bail!(
                "自定义时刻区间的起点晚于本次查询的时间基准（{start_raw} > {as_of}）：\
                 起点不能在未来"
            );
        }
        let (end_exclusive, end, end_local, covers_to) = match end_at {
            Some(e) => {
                let next_local = e
                    .checked_add(jiff::Span::new().minutes(1))
                    .map_err(|err| anyhow::anyhow!("结束时刻加 1 分钟超出可表示范围：{err}"))?;
                let end_exclusive = local_minute_to_instant(next_local, tz, "end_at + 1 分钟")?;
                if start >= end_exclusive {
                    anyhow::bail!(
                        "自定义时刻区间的起点必须早于终点（含最后一分钟）：{}（结束于 {}）",
                        format_local_minute(start_at),
                        format_local_minute(e)
                    );
                }
                let end = end_exclusive
                    .checked_sub(jiff::Span::new().minutes(1))
                    .map_err(|err| anyhow::anyhow!("结束时刻换算超出可表示范围：{err}"))?;
                (Some(end_exclusive), end, format_local_minute(e), e.date())
            }
            None => (
                // 至今：以 `ts ≤ as_of` 截止，展示值就是冻结基准本身。
                None,
                as_of_ts,
                as_of.strftime("%Y-%m-%dT%H:%M").to_string(),
                as_of.date(),
            ),
        };
        Ok(Self::Instant {
            start,
            end_exclusive,
            as_of: as_of_ts,
            covers_from: start_at.date(),
            covers_to,
            start_local: format_local_minute(start_at),
            end_local,
            end,
        })
    }

    /// 事件是否落在冻结区间内。**两种模式都先排除晚于 `as_of` 的记录**——
    /// 采集/解析可能带来未来时间戳（时钟偏移、伪造行），范围查询不得把
    /// "还没发生"的用量算进来（U01）。全部时间不设范围。
    /// SQLite 行读取的秒级粗窗口：自然日取本地午夜边界，时刻模式取精确端点。
    /// 只用于让 SQL 跳过明显范围外的行；调用方仍用 [`Self::matches`] 复核。
    pub(crate) fn row_window(&self, tz: &TimeZone) -> Result<crate::history::RowWindow> {
        use crate::history::RowWindow;
        match self {
            Self::Unbounded => Ok(RowWindow::default()),
            Self::Days { from, to, as_of } => {
                let start_secs = from
                    .map(|d| d.to_zoned(tz.clone()).map(|z| z.timestamp().as_second()))
                    .transpose()
                    .map_err(|e| anyhow::anyhow!("自然日窗口起点换算失败：{e}"))?;
                let end_secs = match to {
                    Some(d) => Some(
                        d.tomorrow()
                            .map_err(|e| anyhow::anyhow!("自然日窗口终点换算失败：{e}"))?
                            .to_zoned(tz.clone())
                            .map_err(|e| anyhow::anyhow!("自然日窗口终点换算失败：{e}"))?
                            .timestamp()
                            .as_second()
                            - 1,
                    ),
                    None => Some(as_of.as_second()),
                };
                Ok(RowWindow {
                    start_secs,
                    end_secs: end_secs.map(|end| end.min(as_of.as_second())),
                })
            }
            Self::Instant {
                start,
                end_exclusive,
                as_of,
                ..
            } => Ok(RowWindow {
                start_secs: Some(start.as_second()),
                end_secs: Some(
                    end_exclusive
                        .map_or(as_of.as_second(), |end| end.as_second())
                        .min(as_of.as_second()),
                ),
            }),
        }
    }

    pub(crate) fn matches(&self, ts: jiff::Timestamp, tz: &TimeZone) -> bool {
        match self {
            Self::Unbounded => true,
            Self::Days { from, to, as_of } => {
                if ts > *as_of {
                    return false;
                }
                if from.is_none() && to.is_none() {
                    return true;
                }
                let d = ts.to_zoned(tz.clone()).date();
                from.is_none_or(|f| d >= f) && to.is_none_or(|t| d <= t)
            }
            Self::Instant {
                start,
                end_exclusive,
                as_of,
                ..
            } => {
                if ts > *as_of {
                    return false;
                }
                ts >= *start && end_exclusive.is_none_or(|e| ts < e)
            }
        }
    }

    /// 是否限定了时间范围（用于判断"按日视图"是否受日汇总时区影响）。
    pub(crate) fn is_unbounded(&self) -> bool {
        match self {
            Self::Unbounded => true,
            Self::Days { from, to, .. } => from.is_none() && to.is_none(),
            Self::Instant { .. } => false,
        }
    }

    /// 与 `QuerySnapshot::time_bounds()` 共用的自然日两端：
    /// 自然日模式 = 冻结的 `[from, to]`；时刻模式 = 区间按查询时区**覆盖**的
    /// `[起始日, 结束日]`（是近似展示，过滤一律走 [`Self::matches`]，不从自然日
    /// 反推时刻）；全部时间 = `(None, None)`。
    pub(crate) fn parts(&self) -> (Option<jiff::civil::Date>, Option<jiff::civil::Date>) {
        match self {
            Self::Unbounded => (None, None),
            Self::Days { from, to, .. } => (*from, *to),
            Self::Instant {
                covers_from,
                covers_to,
                ..
            } => (Some(*covers_from), Some(*covers_to)),
        }
    }

    /// U01：回传给界面的冻结范围（全部时间 = `None`，序列化为 `null`）。
    pub(crate) fn range_view(&self) -> Option<RangeView> {
        match self {
            Self::Unbounded => None,
            Self::Days { from, to, .. } => Some(RangeView::Day {
                from: from.map(|d| d.to_string()),
                to: to.map(|d| d.to_string()),
            }),
            Self::Instant {
                start_local,
                end_local,
                start,
                end,
                ..
            } => Some(RangeView::Instant {
                start_local: start_local.clone(),
                end_local: end_local.clone(),
                start: start.to_string(),
                end: end.to_string(),
            }),
        }
    }
}

/// H06/H07：明细桶集合（来源时区下的日期 + 应用 + 等价模型）。
///
/// 流式构建：内存只随**不同桶数**增长（而不是事件数），因此判定"某个日汇总桶
/// 是否已被明细覆盖"不需要把历史读进内存。
///
/// 2026-11-05：每个桶保留**请求数与四桶合计**——只判断"是否存在明细"无法
/// 区分"明细完整"与"明细只有一部分"，覆盖判定需要请求数这个可核对的证据。
pub(crate) type DetailBuckets = std::collections::HashMap<
    String,
    std::collections::HashMap<(String, String, String), DetailBucketStat>,
>;

/// Acceptance：覆盖桶扫描实际看到的事件数（证明只为有日汇总的应用/桶扫描）。
#[cfg(feature = "acceptance")]
static DETAIL_BUCKET_EVENTS_SCANNED: std::sync::atomic::AtomicU64 =
    std::sync::atomic::AtomicU64::new(0);

/// Acceptance：取走并清零覆盖桶扫描事件数。
#[cfg(feature = "acceptance")]
#[doc(hidden)]
pub fn take_detail_bucket_scan_count_for_tests() -> u64 {
    DETAIL_BUCKET_EVENTS_SCANNED.swap(0, std::sync::atomic::Ordering::SeqCst)
}

#[cfg(feature = "acceptance")]
fn note_detail_bucket_event_scanned() {
    DETAIL_BUCKET_EVENTS_SCANNED.fetch_add(1, std::sync::atomic::Ordering::SeqCst);
}

/// 单个明细桶的可核对统计（只累加，不回读事件；采用任意精度 BigTokenCounts，永不溢出 u64）。
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub(crate) struct DetailBucketStat {
    pub requests: u64,
    pub tokens: BigTokenCounts,
    /// **快照范围内**的明细：事件时间不晚于该桶覆盖起点（来源快照建立时刻）
    /// 的请求数与四桶合计。起点缺失时整桶明细都算快照内（信任 CCS 汇总口径，
    /// 见 §5.1）——这类明细视为可能已包含在日汇总中。
    pub snapshot_requests: u64,
    pub snapshot_tokens: BigTokenCounts,
}

/// 每桶覆盖起点的累积。
#[derive(Debug, Clone, Copy, Default)]
struct BucketStart {
    /// 该桶**可确认**的来源快照建立时刻中最早的一个。
    since: Option<jiff::Timestamp>,
    /// 该桶存在无法确认边界的汇总行（v0.7.0 旧语义批次、缺批次关联或时刻）。
    /// 一旦为真，整桶边界不可确认：不拿旧时间做判定（不猜造历史）。
    unknown: bool,
}

/// 每桶覆盖起点：`来源时区 → {(日, 应用, 等价模型) → 起点累积}`。
type RollupStarts = std::collections::HashMap<
    String,
    std::collections::HashMap<(String, String, String), BucketStart>,
>;

pub(crate) fn collect_detail_buckets(
    read: &crate::history::ReadSnapshot,
    app: Option<AgentKind>,
    rollups: &[crate::history::StoredRollup],
    pricing: &crate::pricing::Pricing,
) -> Result<DetailBuckets> {
    // 每桶的覆盖起点 = 该桶全部汇总行中**最早**的来源快照建立时刻：单行时就是
    // 该行自己的快照时刻；多行（不同批次）时只有"早于最早快照"的明细可以确定
    // 已被所有行看到。取最晚会把落在两批快照之间的请求整桶吞掉——它们不在
    // 先建立的那份快照里，因此必须按明细计入（可能与较晚批次重复，另行披露）。
    // 同桶多行都取不到时刻（旧库迁移遗留）→ 起点缺失，整桶明细都算快照内。
    let mut starts: RollupStarts = std::collections::HashMap::new();
    let mut apps_for_tz: std::collections::HashMap<String, std::collections::HashSet<AgentKind>> =
        std::collections::HashMap::new();
    let mut day_app_for_tz: std::collections::HashMap<
        String,
        std::collections::HashSet<(String, AgentKind)>,
    > = std::collections::HashMap::new();
    for r in rollups {
        // v0.9.4：桶键用规范身份——渠道别名（裸名 vs 渠道前缀）必须落同一桶，
        // 否则汇总桶被误判「无明细」而整桶采用，原生明细又照常计入 → 双计。
        let identity = pricing.canonical_identity_key(&r.model);
        apps_for_tz
            .entry(r.source_tz.clone())
            .or_default()
            .insert(r.app);
        day_app_for_tz
            .entry(r.source_tz.clone())
            .or_default()
            .insert((r.day.clone(), r.app));
        let entry = starts
            .entry(r.source_tz.clone())
            .or_default()
            .entry((r.day.clone(), r.app.as_str().to_string(), identity))
            .or_default();
        match (r.boundary_known, r.import_at) {
            (true, Some(at)) => entry.since = Some(entry.since.map_or(at, |cur| cur.min(at))),
            // 旧版批次（读取完成后才写 started_utc）或缺时刻：边界不可确认。
            _ => entry.unknown = true,
        }
    }
    let mut out: DetailBuckets = std::collections::HashMap::new();
    for (tz_name, starts_for_tz) in starts {
        let Ok(source_tz) = jiff::tz::TimeZone::get(&tz_name) else {
            continue;
        };
        let apps = apps_for_tz.remove(&tz_name).unwrap_or_default();
        let day_app = day_app_for_tz.remove(&tz_name).unwrap_or_default();
        let models: std::collections::HashSet<String> = starts_for_tz
            .keys()
            .map(|(_, _, model)| model.clone())
            .collect();
        let entry = out.entry(tz_name.clone()).or_default();
        // 只为已有日汇总涉及的应用/等价模型读取事件；单一应用时在 SQL 层
        // 收窄，多应用时在回调内跳过，避免为无关应用做日期/模型归一化。
        let scan_app = if apps.len() == 1 {
            apps.iter().next().copied()
        } else {
            app
        };
        // v0.9.4：SQL 收窄集合按**存储键**扩展——库内明细可能以别名写法存储
        //（结构键 ≠ 汇总规范键），逐一经同一归一规则映射后保留命中汇总桶者。
        // 不同写法的事件因此都能被读到并归入同一桶。
        let mut scan_models = models.clone();
        for stored in read.distinct_model_identities(scan_app)? {
            if models.contains(&pricing.canonical_identity_key(&stored)) {
                scan_models.insert(stored);
            }
        }
        read.for_each_summary_chunk_for_models(scan_app, &scan_models, 4096, &mut |events| {
            for e in events {
                #[cfg(feature = "acceptance")]
                note_detail_bucket_event_scanned();
                if !apps.contains(&e.app) {
                    continue;
                }
                let day = e.ts.to_zoned(source_tz.clone()).date().to_string();
                if !day_app.contains(&(day.clone(), e.app)) {
                    continue;
                }
                let key = (
                    day,
                    e.app.as_str().to_string(),
                    pricing.canonical_identity_key(&e.model_raw),
                );
                let Some(start) = starts_for_tz.get(&key) else {
                    continue;
                };
                let stat = entry.entry(key.clone()).or_default();
                // SF08：请求数受检，token 桶累计走任意精度 BigTokenCounts，永不溢出。
                stat.requests = stat
                    .requests
                    .checked_add(1)
                    .ok_or_else(|| anyhow::anyhow!("明细桶请求数累计超出可表示范围"))?;
                stat.tokens.add_counts(&e.tokens);
                // 快照内 = 事件时间不晚于覆盖起点；边界不可确认时整桶按快照内
                // 处理（信任汇总、不重复计入，并另行披露可能的少算）。
                let in_snapshot = match start.unknown {
                    true => true,
                    false => start.since.is_none_or(|at| e.ts <= at),
                };
                if in_snapshot {
                    stat.snapshot_requests = stat
                        .snapshot_requests
                        .checked_add(1)
                        .ok_or_else(|| anyhow::anyhow!("明细桶快照内请求数累计超出可表示范围"))?;
                    stat.snapshot_tokens.add_counts(&e.tokens);
                }
            }
            Ok(())
        })?;
    }
    Ok(out)
}

/// H06：日汇总桶的统计来源策略。
///
/// 桶级三向选择（2026-11-07）与这两个取值无关——"整桶替换为汇总"会丢掉
/// 不在 CCS 汇总里的纯原生请求；枚举只保留给既有调用方与前端参数映射。
#[derive(Debug, Clone, Copy, PartialEq, Eq, Default)]
pub enum RollupBucketPolicy {
    /// 默认（当前唯一行为）：按桶在请求明细与日汇总之间做三向选择。
    #[default]
    PreferDetail,
    /// 保留取值以兼容旧参数；判定与 [`Self::PreferDetail`] 相同。
    PreferRollup,
}

/// H06：桶选择结果——实际参与的汇总贡献 + 覆盖诊断。
///
/// 统计来源冲突一律走 [`crate::aggregate::RollupCoverage`] 的结构化字段，
/// **不**写进 `SummaryReport.warnings`：后者由前端计入"采集警告"数，把
/// 统计口径冲突说成采集失败是误报。
#[derive(Debug)]
pub struct RollupSelection {
    pub(crate) contributions: Vec<crate::aggregate::RollupContribution>,
    pub(crate) coverage: crate::aggregate::RollupCoverage,
    /// B 类：日汇总补足了快照内明细的历史，这些桶内**不晚于覆盖起点**的
    /// 明细已计入汇总，聚合时跳过以避免重复；起点之后的请求与明细视图
    /// 都不受影响。跳过按来源快照时间边界，不看 `ccs_request` 来源标记。
    pub(crate) covered_detail: Vec<CoveredBucket>,
}

impl RollupSelection {
    pub(crate) fn retained_bytes(&self) -> Result<usize, String> {
        use retained::{ByteCount, opt_string_bytes, string_bytes, strings_bytes, vec_bytes};
        let mut n = ByteCount::default();
        n.add(vec_bytes(&self.contributions)?)?;
        for item in &self.contributions {
            for value in [&item.day, &item.source_tz, &item.model, &item.source] {
                n.add(string_bytes(value)?)?;
            }
            if let Some(cost) = &item.source_cost_usd {
                n.add(cost.heap_bytes())?;
            }
        }
        n.add(vec_bytes(&self.covered_detail)?)?;
        for item in &self.covered_detail {
            for value in [&item.day, &item.source_tz, &item.model_identity] {
                n.add(string_bytes(value)?)?;
            }
        }
        n.add(self.coverage.covered_detail_tokens.heap_bytes())?;
        n.add(self.coverage.unresolved_covered_tokens.heap_bytes())?;
        n.add(strings_bytes(&self.coverage.conflict_kinds)?)?;
        for value in [
            &self.coverage.timezone_mismatch,
            &self.coverage.multi_batch_boundary,
            &self.coverage.legacy_boundary,
        ] {
            n.add(opt_string_bytes(value)?)?;
        }
        Ok(n.get())
    }
}

#[cfg(test)]
#[test]
fn rollup_selection_and_drill_index_charge_source_cost_coefficients() {
    let mut selection = RollupSelection {
        contributions: vec![crate::aggregate::RollupContribution {
            day: "2026-08-02".into(),
            source_tz: "UTC".into(),
            app: AgentKind::ClaudeCode,
            model: "synthetic".into(),
            tokens: TokenCounts::default(),
            requests: 1,
            source_cost_usd: Some(Decimal::from(1u64)),
            source: "ccs".into(),
        }],
        coverage: Default::default(),
        covered_detail: Vec::new(),
    };
    let pricing = crate::pricing::Pricing::empty();
    let selection_before = selection.retained_bytes().unwrap();
    let drill_before = build_rollup_drill_index(&selection, &pricing).unwrap();
    let fee: Decimal = "123456789.123456789123456789123456789".parse().unwrap();
    let fee_bytes = fee.heap_bytes();
    assert!(fee_bytes > 0);
    selection.contributions[0].source_cost_usd = Some(fee);
    assert_eq!(
        selection.retained_bytes().unwrap() - selection_before,
        fee_bytes,
    );
    let drill_after = build_rollup_drill_index(&selection, &pricing).unwrap();
    let retained_coefficient = drill_after
        .row(0)
        .source_cost_usd
        .as_ref()
        .unwrap()
        .heap_bytes();
    assert!(retained_coefficient > 0);
    assert_eq!(
        drill_after.retained_bytes().unwrap() - drill_before.retained_bytes().unwrap(),
        retained_coefficient,
    );
}

#[cfg(test)]
#[test]
fn rollup_selection_charges_every_covered_bucket_and_coverage_allocation() {
    use retained::ALLOC_OVERHEAD;
    use std::mem::size_of;

    let mut selection = RollupSelection {
        contributions: Vec::new(),
        coverage: Default::default(),
        covered_detail: Vec::with_capacity(5),
    };
    // 贡献、覆盖明细与冲突类型三个缓冲各保守计入固定开销。
    let base = 3 * ALLOC_OVERHEAD + 5 * size_of::<CoveredBucket>();
    assert_eq!(selection.retained_bytes().unwrap(), base);
    for (i, model_len) in [1_000, 2_000, 3_000].into_iter().enumerate() {
        selection.covered_detail.push(CoveredBucket {
            source_tz: ["UTC", "Asia/Shanghai", "Europe/Berlin"][i].to_owned(),
            day: format!("2026-08-0{}", i + 1),
            app: AgentKind::ClaudeCode,
            model_identity: "m".repeat(model_len),
            since: None,
        });
    }
    let bucket_bytes = base
        + selection
            .covered_detail
            .iter()
            .map(|bucket| {
                3 * ALLOC_OVERHEAD
                    + bucket.source_tz.capacity()
                    + bucket.day.capacity()
                    + bucket.model_identity.capacity()
            })
            .sum::<usize>();
    assert_eq!(selection.retained_bytes().unwrap(), bucket_bytes);

    let coverage = &mut selection.coverage;
    coverage.covered_detail_tokens.input = "18446744073709551616".parse().unwrap();
    coverage.unresolved_covered_tokens.output = "18446744073709551617".parse().unwrap();
    coverage.conflict_kinds = Vec::with_capacity(4);
    coverage.conflict_kinds.extend([
        "crossed_token_buckets".into(),
        "opposed_requests_tokens".into(),
    ]);
    coverage.timezone_mismatch = Some("a".repeat(150));
    coverage.multi_batch_boundary = Some("b".repeat(250));
    coverage.legacy_boundary = Some("c".repeat(350));
    let coverage_bytes = coverage.covered_detail_tokens.input.heap_bytes()
        + coverage.unresolved_covered_tokens.output.heap_bytes()
        + coverage.conflict_kinds.capacity() * size_of::<String>()
        + (coverage.conflict_kinds.len() + 3) * ALLOC_OVERHEAD
        + coverage
            .conflict_kinds
            .iter()
            .map(String::capacity)
            .sum::<usize>()
        + [
            &coverage.timezone_mismatch,
            &coverage.multi_batch_boundary,
            &coverage.legacy_boundary,
        ]
        .iter()
        .filter_map(|value| value.as_ref())
        .map(String::capacity)
        .sum::<usize>();
    assert_eq!(
        selection.retained_bytes().unwrap(),
        bucket_bytes + coverage_bytes
    );
}

/// 一个被日汇总替代的明细桶（来源时区下的 `(日, 应用, 等价模型)`）。
///
/// 覆盖按"信任 CCS 日汇总"的口径执行：`since`（来源快照建立时刻）之前的
/// 明细视为可能已含于汇总、不重复计入；之后的请求照常计入。`since = None`
/// 表示该桶没有任何带批次时刻的汇总行（旧库迁移遗留），整桶明细按快照内处理。
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct CoveredBucket {
    pub source_tz: String,
    pub day: String,
    pub app: AgentKind,
    pub model_identity: String,
    pub since: Option<jiff::Timestamp>,
}

/// H06/H08：日粒度历史的参与方式。
///
/// - `Auto`：按桶选择规则参与（明细优先；时区不匹配时拒绝重切日期）；
/// - `DetailOnly`：**只用请求明细**——计划 §5.2 给恢复路径之一（来源时区与
///   展示时区不一致时，用户可切回来源时区，或只看请求明细）。
#[derive(Debug, Clone, Copy, PartialEq, Eq, Default, serde::Serialize, serde::Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum RollupsMode {
    #[default]
    Auto,
    DetailOnly,
}

/// 日汇总是否落在查询的时间范围内。
///
/// 未限定范围 → 全部参与；设了自然日范围：能解析日期就按日期比较，**解析不出
/// 日期时排除**（宁可少算声明范围外的历史，也不把范围外的用量混进来）。
/// 时刻范围在选桶入口处已整体早返回（日汇总一律不参与），这里只是兜底。
fn rollup_in_bounds(r: &crate::history::StoredRollup, bounds: &TimeBounds) -> bool {
    match bounds {
        TimeBounds::Unbounded => true,
        TimeBounds::Days { from, to, .. } => {
            let Ok(day) = r.day.parse::<jiff::civil::Date>() else {
                return false;
            };
            if from.is_some_and(|f| day < f) {
                return false;
            }
            if to.is_some_and(|t| day > t) {
                return false;
            }
            true
        }
        TimeBounds::Instant { .. } => false,
    }
}

/// H06：按 `(CCS 原始统计日, 来源时区, 应用, 等价模型)` 桶决定统计来源。
///
/// 规则（2026-11-07 三向选择，见 `docs/stats-semantics.md` §5.1）：
/// - 桶内**没有**请求明细 → 使用已去重的日汇总（计入统计，费用未知）；
/// - 有明细时，比较**快照范围内明细**（`snapshot_requests` / 四桶）与整桶
///   汇总（请求数 / 四桶），逐项比较而非只看 token 总和：
///   - **A 明细逐项覆盖汇总**：请求数 ≥ 汇总且四桶每项 ≥ 汇总（含完全相等）
///     → 按请求明细统计，汇总不叠加；完全相等也优先明细，保留项目、时间、
///     分档与请求级计价。这是统计来源选择规则，**不**声称仅凭计数与总量就
///     证明两侧是同一批请求。这类桶不计 `unresolved_buckets`、不产生
///     `covered_detail`，也不产生只因未使用汇总而出现的
///     `legacy_boundary` / `multi_batch_boundary` 提示。
///   - **B 汇总补足明细**：请求数 ≤ 汇总且四桶每项 ≤ 汇总（但不完全相等）
///     → 保留"信任 CCS 日汇总"规则，汇总补足被清理会话的历史；快照之后
///     新增的请求按独立新增照常计入（1000 / 100 → 1000，再 +200 → 1200）。
///   - **C 交叉冲突**：请求数与四桶方向交叉（如明细 input 更大、output 更小，
///     或请求数更多而用量更少）→ 不用总 token 猜测、不逐字段取最大、不捏造
///     差额请求；按请求明细回退，汇总不叠加，并给出**明确冲突类型**的独立
///     统计诊断（`conflict_kinds`），不计入采集警告。
/// - 判定只用**快照范围内**明细：快照之后新增的请求不用于证明旧汇总已被
///   覆盖（它们本就不在那份汇总里）。来源标记（`ccs_request`）不参与判定——
///   CCS 从文件取得用量，与是否承担路由无关。
/// - 按日筛选/分组而查询时区 ≠ 来源日时区时，日汇总**不参与**（返回可恢复
///   提示：切回来源时区或只看请求明细），绝不把来源日期当作午夜事件重切；
/// - U01：时刻范围（滚动 24h / 自定义到分钟）**一律不选取**日汇总桶（日粒度
///   无法与分钟区间对齐，也不按比例估算），只在覆盖到的自然日确有日汇总时
///   置 `rollups_excluded_for_instant_range`。
///
/// 桶选择在建快照时固定一次，因此不同视图（汇总/明细/下钻）不会因筛选条件
/// 改变统计优先级。
#[allow(clippy::too_many_arguments)] // 桶选择需同时携带时间上下文与冻结价格表（规范桶键）
pub(crate) fn select_rollup_contributions(
    detail_buckets: &DetailBuckets,
    rollups: &[crate::history::StoredRollup],
    day_sensitive: bool,
    tz_label: &str,
    policy: RollupBucketPolicy,
    bounds: &TimeBounds,
    mode: RollupsMode,
    pricing: &crate::pricing::Pricing,
) -> Result<RollupSelection> {
    // 策略枚举保留给调用方；桶级三向选择与取值无关（"整桶替换为汇总"会
    // 丢掉不在 CCS 汇总里的纯原生请求，不再提供）。
    let _ = policy;
    let mut selection = RollupSelection {
        contributions: Vec::new(),
        coverage: crate::aggregate::RollupCoverage::default(),
        covered_detail: Vec::new(),
    };
    if rollups.is_empty() || mode == RollupsMode::DetailOnly {
        // 仅明细模式：用户显式要求不看日粒度历史（不报"缺失"，这是他的选择）。
        return Ok(selection);
    }
    // U01：时刻范围（滚动 24h / 自定义到分钟）不选取任何日汇总桶——区间语义
    // 精确到分钟，日粒度历史无法对齐，也**不按比例估算**。只有粒度的历史
    // 若确实覆盖到本区间所在自然日，如实提示（界面文案由前端写）。
    if let TimeBounds::Instant {
        covers_from,
        covers_to,
        ..
    } = bounds
    {
        selection.coverage.rollups_excluded_for_instant_range = rollups.iter().any(|r| {
            r.day
                .parse::<jiff::civil::Date>()
                .is_ok_and(|day| day >= *covers_from && day <= *covers_to)
        });
        return Ok(selection);
    }
    let mut mismatched: Vec<String> = Vec::new();
    // 2026-11-05：先按 `(日, 应用, 等价模型)` 归拢日汇总行。同一桶可能有多条
    // （provider / request_model / pricing_model 不同），它们共同构成该桶的
    // 汇总总量——覆盖判定必须用**整桶**请求数，逐行比较会把"明细只覆盖一个
    // 分片"误判成"明细不完整"。
    struct Bucket<'a> {
        rows: Vec<&'a crate::history::StoredRollup>,
        requests: u64,
        tokens: BigTokenCounts,
        /// 覆盖起点 = 该桶全部汇总行中**最早**的来源快照建立时刻（`None` = 无
        /// 任何行带批次时刻，无法划分快照内外 → 整桶明细都算快照内）。
        since: Option<jiff::Timestamp>,
        /// 该桶最晚的来源快照建立时刻：与 `since` 不同表示多批次边界，需披露。
        since_latest: Option<jiff::Timestamp>,
        /// 该桶存在边界不可确认的汇总行（旧版批次 / 缺时刻）→ 整桶边界置空。
        boundary_unknown: bool,
        source_tz: String,
        day: String,
        app: AgentKind,
        model_identity: String,
    }
    let mut buckets: std::collections::BTreeMap<(String, String, String), Bucket<'_>> =
        std::collections::BTreeMap::new();
    for r in rollups {
        // H08：主时间范围同样作用于日汇总——只按日粒度保存的历史也必须遵守
        // 用户选择的日期区间（早期实现让"只看 10 月 9 日"仍带出 6 月 1 日）。
        if !rollup_in_bounds(r, bounds) {
            continue;
        }
        if jiff::tz::TimeZone::get(&r.source_tz).is_err() {
            // 认不出来源时区时不可重切日期：日汇总不参与任何按日解释。
            if !mismatched.contains(&r.source_tz) {
                mismatched.push(r.source_tz.clone());
            }
            continue;
        }
        if day_sensitive && r.source_tz != tz_label {
            if !mismatched.contains(&r.source_tz) {
                mismatched.push(r.source_tz.clone());
            }
            continue;
        }
        let model_identity = pricing.canonical_identity_key(&r.model);
        let key = (
            r.day.clone(),
            r.app.as_str().to_string(),
            model_identity.clone(),
        );
        let bucket = buckets.entry(key).or_insert_with(|| Bucket {
            rows: Vec::new(),
            requests: 0,
            tokens: BigTokenCounts::default(),
            since: None,
            since_latest: None,
            boundary_unknown: false,
            source_tz: r.source_tz.clone(),
            day: r.day.clone(),
            app: r.app,
            model_identity,
        });
        bucket.rows.push(r);
        bucket.requests = bucket
            .requests
            .checked_add(r.request_count)
            .ok_or_else(|| anyhow::anyhow!("日汇总请求数累计超出可表示范围"))?;
        bucket.tokens.add_counts(&r.tokens);
        // 同桶多行（不同 provider / 不同批次）：覆盖起点取**最早**的来源快照
        // 建立时刻——晚于它的明细可能不在先建立的快照里，按明细计入（不吞）；
        // 同时记录最晚时刻，用于披露"批次之间可能与较晚汇总重复"。
        match (r.boundary_known, r.import_at) {
            (true, Some(at)) => {
                bucket.since = Some(bucket.since.map_or(at, |cur| cur.min(at)));
                bucket.since_latest = bucket
                    .since_latest
                    .map_or(Some(at), |cur| Some(cur.max(at)));
            }
            // v0.7.0 旧语义批次（或缺失时刻）：边界不可确认，整桶不做时间判定。
            _ => bucket.boundary_unknown = true,
        }
    }
    // 同桶多批次（最早/最晚快照时刻不同）的桶数：边界只能取最早时刻，落在
    // 批次之间的明细已按明细计入，可能与较晚批次重复——只在**采用汇总**的
    // 桶上披露（A/C 类没有使用汇总，不会因未使用汇总而产生这类提示）。
    let mut multi_batch_buckets: u64 = 0;
    // 没有可核对快照时刻的桶（旧语义批次 / 缺批次关联）无法确认边界：同上。
    let mut legacy_boundary_buckets: u64 = 0;
    // C 类交叉冲突的明确类型（稳定键、去重排序，供界面独立显示）。
    let mut conflict_kinds: std::collections::BTreeSet<&'static str> =
        std::collections::BTreeSet::new();
    for bucket in buckets.into_values() {
        let empty: std::collections::HashMap<(String, String, String), DetailBucketStat> =
            std::collections::HashMap::new();
        let detail_map = detail_buckets.get(&bucket.source_tz).unwrap_or(&empty);
        let detail = detail_map
            .get(&(
                bucket.day.clone(),
                bucket.app.as_str().to_string(),
                bucket.model_identity.clone(),
            ))
            .cloned()
            .unwrap_or_default();
        if detail.requests == 0 {
            // 桶内没有请求明细：直接用汇总（H06 既有行为）。
            selection.coverage.rollup_buckets += 1;
            push_rollup_rows(&mut selection, &bucket.rows);
            continue;
        }
        // 三向选择：只比较**快照范围内**明细（`snapshot_*`）与整桶汇总。
        // 快照之后新增的请求不参与证明旧汇总已被覆盖——它们本就不在那份
        // 汇总里，按独立新增照常计入（B 类由 `covered_detail` 的时间边界
        // 保证）。逐项比较请求数与四桶，绝不用总 token 大小猜测。
        let d = &detail.snapshot_tokens;
        let r = &bucket.tokens;
        let any_token_gt = d.input > r.input
            || d.output > r.output
            || d.cache_write > r.cache_write
            || d.cache_read > r.cache_read;
        let any_token_lt = d.input < r.input
            || d.output < r.output
            || d.cache_write < r.cache_write
            || d.cache_read < r.cache_read;
        let requests_ge = detail.snapshot_requests >= bucket.requests;
        let requests_le = detail.snapshot_requests <= bucket.requests;
        // A：请求数 ≥ 汇总且四桶逐项 ≥ 汇总（含完全相等）。
        let detail_covers = requests_ge && !any_token_lt;
        // B：请求数 ≤ 汇总且四桶逐项 ≤ 汇总，但**不是**完全相等（完全相等
        // 归 A，优先保留请求明细及其项目/分档/请求级计价信息）。
        let exactly_equal = requests_ge && requests_le && !any_token_gt && !any_token_lt;
        let rollup_supplements = requests_le && !any_token_gt && !exactly_equal;
        if detail_covers {
            // A：按请求明细统计，汇总不叠加。不产生 covered_detail（聚合不会
            // 跳过任何明细），不计 unresolved，也不产生只因未使用汇总而
            // 出现的 legacy_boundary / multi_batch_boundary 提示。
            // 这是来源选择规则，不声称已证明两侧请求集合完全相同。
            selection.coverage.detail_buckets += 1;
            selection.coverage.detail_selected_buckets += 1;
            continue;
        }
        if rollup_supplements {
            // B：保留"信任 CCS 日汇总"规则——汇总补足已被清理会话的历史。
            // `covered_detail` 只跳过快照内（不晚于覆盖起点）的明细，快照
            // 之后新增的请求照常计入（1000 / 100 → 1000，再 +200 → 1200）。
            let effective_since = if bucket.boundary_unknown {
                None
            } else {
                bucket.since
            };
            selection.coverage.covered_buckets += 1;
            if bucket.boundary_unknown {
                legacy_boundary_buckets += 1;
            }
            selection
                .coverage
                .covered_detail_tokens
                .add_big(&detail.snapshot_tokens);
            if !bucket.boundary_unknown
                && let (Some(first), Some(latest)) = (bucket.since, bucket.since_latest)
                && latest > first
            {
                multi_batch_buckets += 1;
            }
            push_rollup_rows(&mut selection, &bucket.rows);
            selection.covered_detail.push(CoveredBucket {
                source_tz: bucket.source_tz,
                day: bucket.day,
                app: bucket.app,
                model_identity: bucket.model_identity,
                since: effective_since,
            });
            continue;
        }
        // C：请求数与四桶方向交叉，汇总与明细都不是对方的超集。按请求明细
        // 回退（不逐字段取最大、不捏造差额请求、不把两者相加），并给出明确
        // 冲突类型的独立统计诊断；不写进采集警告。
        selection.coverage.detail_buckets += 1;
        selection.coverage.unresolved_buckets += 1;
        selection
            .coverage
            .unresolved_covered_tokens
            .add_big(&bucket.tokens);
        let kind = if any_token_gt && any_token_lt {
            // 四桶方向交叉：例如明细 input 更大、output 更小。
            "crossed_token_buckets"
        } else {
            // 请求数与用量呈相反关系：例如请求数更多而用量更少。
            "opposed_requests_tokens"
        };
        conflict_kinds.insert(kind);
    }
    selection.coverage.conflict_kinds = conflict_kinds.into_iter().map(|k| k.to_string()).collect();
    if !mismatched.is_empty() {
        let list = mismatched.join("、");
        selection.coverage.timezone_mismatch = Some(format!(
            "日汇总按来源统计时区（{list}）生成，与当前展示时区（{tz_label}）不同；\
             按日筛选或分组时不重切日期，这部分历史只在「不限日期」的总量视图计入。\
             可切换展示时区到来源时区，或只看请求明细。"
        ));
    }
    if legacy_boundary_buckets > 0 {
        selection.coverage.legacy_boundary = Some(format!(
            "有 {legacy_boundary_buckets} 个日期/模型桶的日汇总没有可核对的来源快照时刻\
             （旧版导入的批次时间在读取结束后才生成，或该行没有导入批次关联）：这些桶按\
             整桶信任口径统计，快照之后到达的请求可能被少算。来源汇总内容更新后重新导入\
             会写入可核对的快照时刻；也可以对照请求明细核对这段区间。"
        ));
    }
    if multi_batch_buckets > 0 {
        // 多批次边界只能取最早快照时刻：落在批次之间的明细按明细计入了，可能
        // 与较晚批次的汇总重复。这是数据上无法区分的固有歧义，必须如实披露。
        selection.coverage.multi_batch_boundary = Some(format!(
            "有 {multi_batch_buckets} 个日期/模型桶的日汇总来自不同时刻导入的批次：\
             覆盖边界只能取最早的来源快照时刻，落在批次之间的明细已按明细计入，\
             可能与较晚批次的汇总重复；这些桶请对照请求明细核对。"
        ));
    }
    // 交叉冲突的结构化诊断由 `RollupCoverage` 的 `unresolved_buckets` /
    // `conflict_kinds` 承载，界面独立显示；**不**写进 `SummaryReport.warnings`
    // （那会被计入"本轮采集存在部分问题 / N 条采集警告"，是误报）。
    Ok(selection)
}

/// 把一组日汇总行按原顺序转成聚合贡献。
fn push_rollup_rows(selection: &mut RollupSelection, rows: &[&crate::history::StoredRollup]) {
    for r in rows {
        selection
            .contributions
            .push(crate::aggregate::RollupContribution {
                day: r.day.clone(),
                source_tz: r.source_tz.clone(),
                app: r.app,
                model: r.model.clone(),
                tokens: r.tokens,
                requests: r.request_count,
                source_cost_usd: r.source_cost_usd.clone(),
                source: r.logical_source.clone(),
            });
    }
}

/// H04：归一化事件 → 历史库写入形态。
///
/// 来源键 = `native|{app}|{规范化路径}|{行序}|{内容指纹}`：
/// - 内容不变 → 同一来源键 → 重复采集幂等跳过；
/// - 同一行内容变化（文件被替换、新请求占用同一行）→ 新来源键 → 新事件，
///   旧事实保留，绝不用新值覆盖已保存的旧请求；
/// - 流式终值更新由原生身份别名命中同一事件后按终值规则完成。
///
/// Codex 强响应事件（2026-11-08）：额外登记**弱镜像别名**——本文件里与该
/// 响应四桶相同的弱指纹（`codex-usage`）。用途：旧库中被弱指纹误合并的
/// 事实经由该别名找到升级入口；它由"同一文件、同一解析轮"的强观察背书，
/// 不是凭数值猜身份。不同强响应**不共享**镜像别名（各自文件各自的行），
/// 且镜像别名与强别名同时登记——升级后旧弱重扫仍命中同一事实。
fn event_write_of(ev: &UsageEvent) -> crate::history::EventWrite {
    use crate::history::{EventWrite, WritePrecedence};
    let key = event_key_of(ev);
    // 身份别名：
    // - 可证实的跨来源身份（Claude 的 `(session, message.id)`）；
    // - Codex 强响应：`codex-response`（`(thread, response_id)` 命名空间）；
    // - 保守重播身份（Codex 弱记录的 `(session, 原始模型, 四桶)`）——**同源**
    //   去重，使文件归档移动、复制副本与遗留缓存迁移后的重扫都命中同一
    //   事件，不会因为路径变化而重复累计；强响应事件的该别名是**弱镜像**
    //   （仅同文件强观察背书），供旧事实升级映射；
    // - 跨会话复制证据（Claude 的 `message.id + requestId + uuid + 内容摘要`）
    //   ——同一次调用被复制到别的会话时只贡献一次（2026-11-07）。
    let mut aliases = Vec::new();
    for identity in [
        ev.native_identity(),
        ev.same_source_identity(),
        ev.copy_identity(),
    ] {
        push_alias(&mut aliases, ev.agent, identity);
    }
    // 来源记录：本响应的解析位置 + 旧解析器镜像位置（K04 升级映射）。
    // 镜像键与旧事实的来源键逐字节相等时，写入经由它命中旧行并原行升级；
    // 它只作**首次升级的定位证据**，命中已升级行/已有强身份时不再参与
    // 身份判定，也不在插入时重复登记（2026-11-09：新 turn 边界后的独立
    // 同用量 count-only 曾因镜像键与自身来源键重合被并入强响应）。
    let mut origins = vec![native_origin(ev, key.clone())];
    if let Some(mirror) = &ev.codex_legacy_origin {
        origins.push(native_origin(ev, mirror.clone()));
    }
    EventWrite {
        event_key: key.clone(),
        app: ev.agent,
        ts: ev.ts,
        model_raw: ev.model.clone(),
        model_identity: crate::model_identity::ModelIdentity::parse(&ev.model).identity_key(),
        session_id: non_empty(&ev.session_id),
        record_id: non_empty(&ev.record_id),
        project_key: if ev.agent == AgentKind::AntigravityCli
            && ev.project == crate::model::UNKNOWN_PROJECT
        {
            None
        } else {
            non_empty(&ev.project)
        },
        session_initial_cwd: ev.session_initial_cwd.clone(),
        event_cwd: ev.event_cwd.clone(),
        tokens: TokenCounts::from_event(ev),
        precedence: WritePrecedence::NativeLog,
        // 观察时间取**事件时间**而不是采集时刻：重新解析一份较旧的副本
        //（归档文件、旧备份）不得把已保存的较新终值回退——终值更新因此
        // 仍按"更晚的事件时间胜出"，且与导入侧口径一致。
        observed_at: ev.ts,
        aliases,
        origins,
    }
}

/// 来源键（H04）：`native|app|规范化路径|行序|内容指纹`。内容不变 → 同一
/// 来源键 → 重复采集幂等；同行内容变化 → 新来源键 → 新事实，旧值保留。
pub(crate) fn event_key_of(ev: &UsageEvent) -> String {
    let position = format!("{}|{}|{}", ev.agent.as_str(), ev.source_path, ev.line);
    format!("native|{position}|{}", ev.content_fingerprint())
}

fn native_origin(ev: &UsageEvent, key: String) -> crate::history::EventOrigin {
    crate::history::EventOrigin {
        origin_kind: crate::history::ORIGIN_KIND_NATIVE_FILE.to_string(),
        origin_key: key,
        app: ev.agent,
        import_run_id: None,
        parser_revision: crate::history::PARSER_REVISION,
        source_model_raw: None,
        pricing_model: None,
        source_cost_usd: None,
        ts_precision_seconds: false,
    }
}

/// 身份别名去重规则：同一 scheme 只登记一次（不同 scheme 各自保留）。
fn push_alias(
    aliases: &mut Vec<crate::history::EventAlias>,
    app: AgentKind,
    identity: Option<(&'static str, String)>,
) {
    if let Some((scheme, value)) = identity
        && !aliases
            .iter()
            .any(|a: &crate::history::EventAlias| a.scheme == scheme)
    {
        aliases.push(crate::history::EventAlias {
            app,
            scheme: scheme.to_string(),
            value,
        });
    }
}

/// 把跨会话副本的会话内身份与来源位置补进保留事件的写入形态。
///
/// 内存去重丢弃副本展示项时，**不能**连它的会话别名和来源证据一起丢：否则
/// 后续只重扫副本文件时找不到旧事实，重复会复活（计划 §2.8）。
fn append_copy_evidence(w: &mut crate::history::EventWrite, copy: &UsageEvent) {
    push_alias(&mut w.aliases, copy.agent, copy.native_identity());
    push_alias(&mut w.aliases, copy.agent, copy.copy_identity());
    let key = event_key_of(copy);
    if !w.origins.iter().any(|o| o.origin_key == key) {
        w.origins.push(native_origin(copy, key));
    }
}

/// H04：库内事件 → 归一化事件（查询输入形态）。
pub(crate) fn usage_event_of(s: &crate::history::StoredEvent) -> UsageEvent {
    UsageEvent {
        ts: s.ts,
        agent: s.app,
        model: s.model_raw.clone(),
        session_id: s.session_id.clone().unwrap_or_default(),
        // 无项目归属（如只有日粒度的外部汇总）保持"未知"，不伪造项目。
        project: s
            .project_key
            .clone()
            .unwrap_or_else(|| crate::model::UNKNOWN_PROJECT.to_string()),
        session_initial_cwd: s.session_initial_cwd.clone(),
        event_cwd: s.event_cwd.clone(),
        record_id: s.record_id.clone().unwrap_or_default(),
        claude_copy: None,
        codex_response: None,
        codex_legacy_origin: None,
        line: 0,
        source_path: String::new(),
        input_tokens: s.tokens.input,
        output_tokens: s.tokens.output,
        cache_write_tokens: s.tokens.cache_write,
        cache_read_tokens: s.tokens.cache_read,
        // N18：库内分项随事件透传（查询与费用明细的同一事实源）。
        cache_write_5m: s.tokens.cache_write_5m,
        cache_write_1h: s.tokens.cache_write_1h,
        cache_write_split_known: s.tokens.cache_write_split_known,
    }
}

fn non_empty(s: &str) -> Option<String> {
    if s.is_empty() {
        None
    } else {
        Some(s.to_string())
    }
}

pub fn summary(opts: &SummaryOptions) -> Result<SummaryReport> {
    // SF04：汇总 = 建立查询快照 + 从快照聚合；同会话的明细分页与汇总
    // 共享同一冻结事件集/价格/时间基准。
    let snapshot = crate::query::begin_query(opts)?;
    query_summary_from(&snapshot)
}

/// SF04：从查询快照聚合汇总（不重新采集；generated_at = 冻结的 as_of）。
///
/// H07：**流式**汇总——事件从只读事务快照分批读取，聚合状态只随分组数增长，
/// 因此整份历史（百万级事件）也不需要先物化进内存。
pub(crate) fn query_summary_from(snapshot: &crate::query::QuerySnapshot) -> Result<SummaryReport> {
    let t = std::time::Instant::now();
    // H06：桶选择在快照建立时已固定（这里只是读取同一份输入），因此汇总、
    // 明细与下钻不会因筛选条件改变统计优先级。
    let selection = snapshot.rollup_selection();
    let t_agg = std::time::Instant::now();
    let mut state = crate::aggregate::AggregateState::new(snapshot.by, snapshot.tz.clone());
    // 2026-11-05（第二轮）：被日汇总替代的明细桶——只有**快照范围内**
    // （不晚于来源快照建立时刻）的明细被跳过；起点之后的请求照常计入。
    state.set_covered_detail(&selection.covered_detail);
    let pricing = snapshot.pricing().clone();
    snapshot.for_each_stored_event(&mut |e| state.push_stored_event(e, &pricing))?;
    for r in &selection.contributions {
        state.push_rollup(r, &pricing)?;
    }
    let agg = state.finish(&pricing)?;
    // U06：自动刷新（`Trigger::Auto`）的查询路径日志降级为 debug。
    let auto = snapshot.trigger.is_auto();
    path_info!(
        auto,
        "聚合（{}）：{} 组 / {} 请求（日汇总桶 {}，未解决覆盖 {}），{} ms",
        agg.by,
        agg.groups.len(),
        agg.totals.requests,
        selection.coverage.rollup_buckets,
        selection.coverage.unresolved_buckets,
        t_agg.elapsed().as_millis()
    );
    path_info!(
        auto,
        "汇总完成（会话 {}）：by={} 组={} 请求={}，{} ms",
        snapshot.query_id,
        agg.by,
        agg.groups.len(),
        agg.totals.requests,
        t.elapsed().as_millis()
    );
    // 统计来源冲突不并入采集警告：后者由前端计入"采集警告数"，交叉冲突
    // 是统计口径诊断，独立走 `rollup_coverage` 的结构化字段。
    let warnings = snapshot.warnings();
    Ok(SummaryReport {
        query_id: snapshot.query_id.clone(),
        pricing_revision: snapshot.pricing_revision.clone(),
        timezone: snapshot.tz_label.clone(),
        by: agg.by,
        groups: agg.groups,
        totals: agg.totals,
        sources: snapshot.sources().to_vec(),
        warnings,
        rollup_coverage: selection.coverage.clone(),
        generated_at: snapshot.as_of.to_string(),
        range: snapshot.range(),
    })
}

/// 明细过滤条件（M7）：在 SummaryOptions 的 agent/days/tz 之上叠加行级过滤。
#[derive(Debug, Default, Clone)]
pub struct EventFilter {
    pub model: Option<String>,
    pub project: Option<String>,
    /// 自然日（解析时区的 YYYY-MM-DD）。
    pub day: Option<String>,
    /// 返回条数上限：None = 200，最大 1000。
    pub limit: Option<usize>,
    /// D1 稳定游标：`"ts|record_id"`（上一页最后一行），取严格小于该
    /// (ts, record_id) 元组的行——同时间戳靠 record_id 决序，翻页不重不漏。
    pub before: Option<String>,
}

/// 请求级费用计算明细（Task 6）：复用 pricing 层结构（候选元数据、
/// 计价依据、分项明细），供前端悬浮提示展示"算的是谁、怎么算的"；
/// 前端不重算金额。未收录模型无 breakdown（cost_usd = None）。
#[derive(Debug, Clone, Serialize)]
pub struct EventCostBreakdown {
    /// 最终命中候选：原始模型键、渠道、来源、匹配方式与时间档。
    pub matched: crate::pricing::MatchedCandidate,
    /// 计价依据与依据值（prompt_tokens = input + cache_write + cache_read）。
    pub basis: Option<crate::pricing::PricingBasis>,
    #[serde(serialize_with = "crate::bigint::serialize_u64_safe")]
    pub basis_value: u64,
    /// 命中分段的标签（None = 基础价档）。
    pub segment_label: Option<String>,
    /// 四类分项明细（token / 单价 / 小计 / 是否计价）。
    pub lines: Vec<crate::pricing::CostLine>,
    /// 已计价小计（= 行级 cost_usd）。
    pub cost_usd: Decimal,
    /// 未计价分项的 token（缺价 ≠ 0）。
    pub unknown: TokenCounts,
    /// false = 部分计价（存在非零 token 的缺价分项）。
    pub complete: bool,
    /// 完整候选胜出但有不完整候选被排除时的提示（非本公式 unknown，
    /// 而是"其他候选缺价、未参与主估算"的不确定性披露）。
    pub excluded_candidate_warning: Option<String>,
    /// N18：事件可信分档缺失而候选声明了分档价——写费按总量单价估算，
    /// 不得显示为完整精确费用（与 complete=false 同真）。
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    pub cache_write_split_estimated: bool,
    /// T3（2026-11-13）：线上来源未提供缓存分项单价，已按 0 估算——
    /// 费用明细展示估算依据（与来源显式 0 区分）。
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    pub cache_price_zero_estimated: bool,
}

/// 一条去重后的用量明细（展示行）。
#[derive(Debug, Clone, Serialize)]
pub struct EventRow {
    /// 解析时区下的 "YYYY-MM-DD HH:MM:SS"（存储仍 UTC，见 cache.rs）。
    pub ts: String,
    /// D1：游标第二分量（Claude = message.id；Codex 为空，靠 ts 唯一）。
    pub record_id: String,
    /// Task 2：会话内不透明分页游标（绑定 query_id 与筛选指纹），翻页原样回传；
    /// 每次刷新新建会话时会变化，仅用于会话内分页，不得用作跨刷新行锚点。
    pub cursor: String,
    /// 跨查询刷新稳定的行身份标识：
    /// - 原生请求：`event:<history_event_id>`（库内主键，独立于 query_id 与页内位置）；
    /// - CCS 日汇总：`rollup:[day,model_key,source_tz,app]`（与日汇总分组键一一对应，
    ///   独立于 query_id 与 ridx）。
    pub row_id: String,
    pub agent: &'static str,
    pub model: String,
    pub session_id: String,
    pub project: String,
    /// B02：会话初始工作目录（归一化）；None = 该会话没有可信 cwd
    ///（身份由文件身份或 `(未知)` 兜底）。
    pub session_initial_cwd: Option<String>,
    /// B02：该请求作用域内最近观察到的结构化工作目录（保留子目录细节；
    /// 与 `project` 的区别是后者已按项目根归并）。
    pub event_cwd: Option<String>,
    pub input: BigUint,
    pub output: BigUint,
    pub cache_write: BigUint,
    pub cache_read: BigUint,
    /// N18：5 分钟缓存写分项（分项未知时为 None，不得当 0）。
    #[serde(skip_serializing_if = "Option::is_none")]
    pub cache_write_5m: Option<BigUint>,
    /// N18：1 小时缓存写分项（同上）。
    #[serde(skip_serializing_if = "Option::is_none")]
    pub cache_write_1h: Option<BigUint>,
    /// None = 模型无价格（unknown），不按 0。
    pub cost_usd: Option<Decimal>,
    /// Task 6：请求级费用计算明细（与 cost_usd 同一次 estimate 产出）；
    /// None = 未收录模型。
    pub cost_breakdown: Option<EventCostBreakdown>,
    /// v0.9.4：Some = 本行是 CCS 日汇总行（日粒度，非逐请求事件）——
    /// 携带与聚合同源的请求数/费用构成；None = 普通请求明细（JSON 不变）。
    #[serde(skip_serializing_if = "Option::is_none")]
    pub rollup: Option<RollupRowMeta>,
    /// v0.9.4：Some(来源统计日) = 该请求的用量已计入当日汇总（聚合不重复
    /// 计入，明细仍可查看）；None = 独立计入。仅请求明细行可能携带。
    #[serde(skip_serializing_if = "Option::is_none")]
    pub covered_by_rollup: Option<String>,
}

/// v0.9.4：下钻日汇总行的元数据——与聚合分组同一冻结快照、同一费用函数
/// （[`crate::aggregate::rollup_cost_parts`]）产出，两个视图金额逐项一致。
/// 展示停留在日粒度：不补造时分秒、请求 ID 或项目归属。
#[derive(Debug, Clone, Serialize)]
pub struct RollupRowMeta {
    /// CCS 统计日（来源时区自然日，"YYYY-MM-DD"）。
    pub day: String,
    pub source_tz: String,
    /// 逻辑来源标识（如 "ccs"）——应用列展示为来源名而非逐请求应用。
    pub source: String,
    pub requests: u64,
    /// 可信模型展示名（与聚合行同一规则）；缺失时确定性原始 ID。
    pub label: String,
    /// 合并的原始渠道模型 ID（去重排序）——浮层披露「算的是谁」。
    pub models: Vec<String>,
    /// 估算部分金额（来源费用已提供时为 0）。
    pub cost_usd: Decimal,
    /// 单一显示金额（与 Group.total_cost_usd 同规则）；None = 无费用依据。
    pub total_cost_usd: Option<Decimal>,
    pub source_cost_usd: Option<Decimal>,
    pub source_cost_state: Option<&'static str>,
    /// 恒为 "rollup_only"：本行全部用量来自采用的日汇总。
    pub cost_detail: &'static str,
    pub unknown_pricing: bool,
    pub unknown_reason: Option<&'static str>,
    pub unknown_tokens: BigTokenCounts,
    pub cost_partially_unknown: bool,
    pub has_estimated_cost: bool,
    pub cache_write_split_estimated: bool,
    pub cache_price_zero_estimated: bool,
}

/// 合并后的一条下钻日汇总行（内部形态）：按 `(统计日, 来源时区, 应用,
/// 模型统计分组键)` 归并同日多渠道贡献，排序 = 日降序 → 分组键升序。
///
/// v0.9.4 补修三：分组、顺序与游标定位在建快照时算一次并冻结（**不含计价**）；
/// 估算费用放在按需填充的单元里，只有真正落到当前页的行才计价，同一快照内
/// 已算结果直接复用。来源费用来自贡献数据本身（不计价），随分组一起冻结。
#[derive(Debug)]
pub(crate) struct DrillRollupRow {
    day: String,
    source_tz: String,
    app: AgentKind,
    model_key: String,
    source: String,
    requests: u64,
    tokens: BigTokenCounts,
    models: Vec<String>,
    representative: String,
    source_cost_usd: Option<Decimal>,
    source_cost_state: Option<&'static str>,
    /// 本行合并的贡献在 `RollupSelection.contributions` 里的下标——选择结果
    /// 随快照冻结，下标在会话内恒定。
    contributions: Vec<usize>,
    /// 按需计价单元：`Err` 保存受检累加失败的诊断（与旧实现同样显式报错）。
    cost: std::sync::Mutex<Option<Result<DrillRollupCost, String>>>,
}

/// 日行的估算费用构成：逐条走 [`crate::aggregate::rollup_cost_parts`] 后按任意精度
/// 累加未知 token，与聚合 `push_rollup_into`/`finish` 同口径（不另写一套计价）。
#[derive(Debug, Clone, Default)]
pub(crate) struct DrillRollupCost {
    cost_usd: Decimal,
    unknown_tokens: BigTokenCounts,
    has_estimated_cost: bool,
    cache_write_split_estimated: bool,
    cache_price_zero_estimated: bool,
}

impl DrillRollupRow {
    /// 取本行估算费用：首次访问才计价，之后复用同一快照内的结果。
    fn cost(&self, snapshot: &crate::query::QuerySnapshot) -> Result<DrillRollupCost> {
        let mut cell = self.cost.lock().unwrap_or_else(|e| e.into_inner());
        if let Some(cached) = cell.as_ref() {
            return cached.clone().map_err(|e| anyhow!("{e}"));
        }
        let compute = || -> Result<DrillRollupCost, String> {
            let mut acc = DrillRollupCost::default();
            for &i in &self.contributions {
                let parts = crate::aggregate::rollup_cost_parts(
                    &snapshot.rollup_selection().contributions[i],
                    snapshot.pricing(),
                );
                acc.cost_usd = acc
                    .cost_usd
                    .checked_add(&parts.cost_usd)
                    .ok_or_else(|| "日汇总行费用累计超出十进制算术范围".to_string())?;
                acc.unknown_tokens.add_counts(&parts.unknown_tokens);
                acc.has_estimated_cost |= parts.has_estimated_cost;
                acc.cache_write_split_estimated |= parts.cache_write_split_estimated;
                acc.cache_price_zero_estimated |= parts.cache_price_zero_estimated;
            }
            acc.cost_usd
                .validate_output_bounds()
                .map_err(|e| e.to_string())?;
            Ok(acc)
        };
        let result = compute();
        let delta = match &result {
            Ok(value) => value
                .cost_usd
                .heap_bytes()
                .checked_add(value.unknown_tokens.heap_bytes()),
            Err(error) => Some(error.capacity()),
        }
        .ok_or_else(|| anyhow!("日汇总费用保留字节记账溢出"))?;
        if delta > 0 {
            snapshot
                .try_charge_retained_bytes(delta)
                .map_err(|e| anyhow!(e))?;
        }
        cell.insert(result).clone().map_err(|e| anyhow!(e))
    }
}

/// v0.9.4 补修三：下钻日行的冻结索引——分组与顺序只算一次，分页共享。
#[derive(Debug, Default)]
pub(crate) struct RollupDrillIndex {
    rows: Vec<DrillRollupRow>,
}

impl RollupDrillIndex {
    pub(crate) fn len(&self) -> usize {
        self.rows.len()
    }

    pub(crate) fn row(&self, ridx: usize) -> &DrillRollupRow {
        &self.rows[ridx]
    }

    /// RC05：索引堆占用（行缓冲含内联费用单元 + 各行字符串/下标缓冲）。
    /// 费用单元容量随行一次性分配，按需填充不产生未记账的懒增长。
    pub(crate) fn retained_bytes(&self) -> Result<usize, String> {
        use retained::{ByteCount, string_bytes, strings_bytes, vec_bytes};
        let mut n = ByteCount::default();
        n.add(vec_bytes(&self.rows)?)?;
        for r in &self.rows {
            n.add(string_bytes(&r.day)?)?;
            n.add(string_bytes(&r.source_tz)?)?;
            n.add(string_bytes(&r.model_key)?)?;
            n.add(string_bytes(&r.source)?)?;
            n.add(string_bytes(&r.representative)?)?;
            n.add(strings_bytes(&r.models)?)?;
            n.add(vec_bytes(&r.contributions)?)?;
            n.add(r.tokens.heap_bytes())?;
            if let Some(cost) = &r.source_cost_usd {
                n.add(cost.heap_bytes())?;
            }
        }
        Ok(n.get())
    }
}

/// v0.9.4：从冻结快照的**最终采用**贡献构建下钻日行索引（只分组，不计价）。
///
/// 只取 `rollup_selection.contributions`（三向选择后的采用集）——A/C 类
/// 排除的汇总不出现，与聚合计入完全同源；同日、同应用及时区按模型统计
/// 分组键合并一行。请求数/四桶/来源费用受检累加；估算费用留到行真正落到
/// 当前页时再算（[`DrillRollupRow::cost`]）。
pub(crate) fn build_rollup_drill_index(
    selection: &RollupSelection,
    pricing: &crate::pricing::Pricing,
) -> Result<RollupDrillIndex> {
    let mut map: std::collections::BTreeMap<
        (std::cmp::Reverse<String>, String, String, &'static str),
        DrillRollupRow,
    > = std::collections::BTreeMap::new();
    for (i, r) in selection.contributions.iter().enumerate() {
        let model_key = pricing.model_stats_key(&r.model);
        let key = (
            std::cmp::Reverse(r.day.clone()),
            model_key.clone(),
            r.source_tz.clone(),
            r.app.as_str(),
        );
        let row = map.entry(key).or_insert_with(|| DrillRollupRow {
            day: r.day.clone(),
            source_tz: r.source_tz.clone(),
            app: r.app,
            model_key,
            source: r.source.clone(),
            requests: 0,
            tokens: BigTokenCounts::default(),
            models: Vec::new(),
            representative: r.model.clone(),
            source_cost_usd: None,
            source_cost_state: None,
            contributions: Vec::new(),
            cost: std::sync::Mutex::new(None),
        });
        row.contributions.push(i);
        row.requests = row
            .requests
            .checked_add(r.requests)
            .ok_or_else(|| anyhow!("日汇总行请求数累计超出可表示范围"))?;
        row.tokens.add_counts(&r.tokens);
        if !row.models.contains(&r.model) {
            row.models.push(r.model.clone());
        }
        if r.model < row.representative {
            row.representative = r.model.clone();
        }
        let provided = r.source_cost_usd.is_some();
        row.source_cost_state = Some(match (row.source_cost_state, provided) {
            (Some("partial"), _) => "partial",
            (Some("full"), true) => "full",
            (Some("full"), false) | (Some("absent"), true) => "partial",
            (Some("absent"), false) => "absent",
            (None, true) => "full",
            (None, false) => "absent",
            (Some(_), _) => "partial",
        });
        if let Some(cost) = &r.source_cost_usd {
            row.source_cost_usd = Some(
                row.source_cost_usd
                    .as_ref()
                    .unwrap_or(&Decimal::ZERO)
                    .checked_add(cost)
                    .ok_or_else(|| anyhow!("日汇总行来源费用累计超出十进制算术范围"))?,
            );
        }
    }
    let mut rows: Vec<DrillRollupRow> = map.into_values().collect();
    for row in &mut rows {
        if let Some(cost) = &row.source_cost_usd {
            cost.validate_output_bounds()?;
        }
        row.models.sort();
    }
    Ok(RollupDrillIndex { rows })
}

/// 日汇总行 → 展示行：ts 停留在统计日（不补造时分秒），请求 ID/会话/项目
/// 留空（不补造归属），费用列 = 显示金额（与聚合行同值）。
fn build_rollup_event_row(
    snapshot: &crate::query::QuerySnapshot,
    ridx: usize,
    drill_fp: &str,
) -> Result<EventRow> {
    let pricing = snapshot.pricing();
    let r = snapshot.rollup_drill().row(ridx);
    let cost = r.cost(snapshot)?;
    let has_unknown = !cost.unknown_tokens.is_zero();
    let total_cost_usd = match (cost.has_estimated_cost, &r.source_cost_usd) {
        (_, Some(src)) => {
            let combined = cost
                .cost_usd
                .checked_add(src)
                .ok_or_else(|| anyhow!("日汇总行合并费用超出十进制算术范围"))?;
            combined.validate_output_bounds()?;
            Some(combined)
        }
        (true, None) => Some(cost.cost_usd.clone()),
        (false, None) => None,
    };
    let meta = RollupRowMeta {
        day: r.day.clone(),
        source_tz: r.source_tz.clone(),
        source: r.source.clone(),
        requests: r.requests,
        label: crate::aggregate::model_label(&r.model_key, Some(&r.representative), pricing),
        models: r.models.clone(),
        cost_usd: cost.cost_usd,
        total_cost_usd: total_cost_usd.clone(),
        source_cost_usd: r.source_cost_usd.clone(),
        source_cost_state: r.source_cost_state,
        cost_detail: "rollup_only",
        unknown_pricing: has_unknown,
        unknown_reason: has_unknown.then_some("rollup_only"),
        unknown_tokens: cost.unknown_tokens.clone(),
        cost_partially_unknown: has_unknown,
        has_estimated_cost: cost.has_estimated_cost,
        cache_write_split_estimated: cost.cache_write_split_estimated,
        cache_price_zero_estimated: cost.cache_price_zero_estimated,
    };
    let cursor = serde_json::to_string(&crate::query::PageCursor {
        v: crate::query::CURSOR_VERSION,
        qid: snapshot.query_id.clone(),
        mfp: snapshot.main_fingerprint.clone(),
        dfp: drill_fp.to_string(),
        ts: r.day.clone(),
        rid: String::new(),
        seq: 0,
        kind: crate::query::CursorKind::Rollup,
        ridx: Some(ridx),
    })
    .unwrap_or_default();
    let row_id = format!(
        "rollup:{}",
        serde_json::to_string(&(&r.day, &r.model_key, &r.source_tz, r.app.as_str()))
            .unwrap_or_default()
    );
    Ok(EventRow {
        ts: r.day.clone(),
        record_id: String::new(),
        cursor,
        row_id,
        agent: r.app.as_str(),
        model: r.model_key.clone(),
        session_id: String::new(),
        project: String::new(),
        session_initial_cwd: None,
        event_cwd: None,
        input: r.tokens.input.clone(),
        output: r.tokens.output.clone(),
        cache_write: r.tokens.cache_write.clone(),
        cache_read: r.tokens.cache_read.clone(),
        cache_write_5m: r
            .tokens
            .cache_write_split_known
            .then(|| r.tokens.cache_write_5m.clone()),
        cache_write_1h: r
            .tokens
            .cache_write_split_known
            .then(|| r.tokens.cache_write_1h.clone()),
        cost_usd: total_cost_usd,
        cost_breakdown: None,
        rollup: Some(meta),
        covered_by_rollup: None,
    })
}

#[derive(Debug, Clone, Serialize)]
pub struct ModelFilterMigration {
    pub from: String,
    /// None = 无法唯一确认旧键，仅移除模型下钻，不改主筛选。
    pub to: Option<String>,
}

#[derive(Debug, Clone, Serialize)]
pub struct EventList {
    /// SF04：所属查询会话（分页必须携带同一 query_id）。
    pub query_id: String,
    /// SF04：冻结的价格修订号（同会话内恒定）。
    pub pricing_revision: String,
    pub rows: Vec<EventRow>,
    /// 过滤后、截断前的总条数（同一快照内恒定）。
    pub total: u64,
    pub warnings: Vec<String>,
    /// 只在显式请求旧偏好迁移的首页出现；普通筛选及分页不执行兼容匹配。
    #[serde(skip_serializing_if = "Option::is_none")]
    pub model_filter_migration: Option<ModelFilterMigration>,
}

/// SF04：从查询快照分页读取明细——下钻在固定行序上应用，游标 v2 校验
/// 归属（query_id/主指纹/下钻指纹/行位置），不重新采集/排序/编号。
///
/// H08 修订：**分批读取**（每批至多 [`PAGE_SCAN_BATCH`] 条事件）——一次遍历
/// 同时算出 `total` 与当前页，内存占用与批大小成正比，不再整份物化事件
///（早期实现会让 `limit=1` 的请求也占住全部历史，绕过会话预算）。
pub(crate) fn query_events_from(
    snapshot: &crate::query::QuerySnapshot,
    filter: &EventFilter,
) -> Result<EventList> {
    const PAGE_SCAN_BATCH: usize = 256;
    let t = std::time::Instant::now();
    let pricing = snapshot.pricing().clone();
    // 下钻过滤：在固定行序上筛匹配行（绝对位置），total 在同一快照内恒定。
    // 模型筛选与游标共用同一统计键；前端传 Group.key 或确认的原始 ID 均命中。
    let model_key: Option<String> = filter.model.as_deref().map(|m| pricing.model_stats_key(m));
    let drill_fp = crate::query::drill_fingerprint(filter, model_key.as_deref());
    // 游标定位：返回严格位于游标行之后的匹配行（排序位次语义不变）。
    let after = match &filter.before {
        Some(cur) => crate::query::locate_cursor(snapshot, cur, &drill_fp)? + 1,
        None => 0,
    };
    let limit = filter.limit.unwrap_or(200).min(1000);
    // v0.9.4：日汇总行来自同一冻结快照的采用贡献（与聚合同源），合并后
    // 按日降序 → 身份升序排在事件段之后；两段拼接分页，游标携带段别。
    // 补修三：分组/顺序取建快照时冻结的索引，费用只为落到本页的行按需计算。
    let rollups = snapshot.rollup_drill();
    let event_count = snapshot.row_count();
    let mut total: u64 = 0;
    let mut rows: Vec<EventRow> = Vec::new();
    if filter.model.is_none() && filter.project.is_none() && filter.day.is_none() {
        // 无下钻：total = 快照事件数 + 汇总行数，只读取当前页本体。
        total = (event_count + rollups.len()) as u64;
        if after < event_count && limit > 0 {
            let end = (after + limit).min(event_count);
            snapshot.for_each_row_event_range(after, end, PAGE_SCAN_BATCH, &mut |row, e| {
                rows.push(build_event_row(snapshot, row, e, &drill_fp, &pricing)?);
                Ok(())
            })?;
        }
        let rstart = after.saturating_sub(event_count);
        for i in rstart..rollups.len() {
            if rows.len() >= limit {
                break;
            }
            rows.push(build_rollup_event_row(snapshot, i, &drill_fp)?);
        }
    } else {
        snapshot.for_each_row_event(PAGE_SCAN_BATCH, &mut |row, e| {
            let day_ok = filter
                .day
                .as_ref()
                .is_none_or(|d| e.ts.to_zoned(snapshot.tz.clone()).date().to_string() == *d);
            let model_ok = model_key
                .as_ref()
                .is_none_or(|k| pricing.model_stats_key(&e.model) == *k);
            let project_ok = filter.project.as_ref().is_none_or(|p| e.project == *p);
            if !(day_ok && model_ok && project_ok) {
                return Ok(());
            }
            let position = row.index;
            total += 1;
            if position < after || rows.len() >= limit {
                return Ok(());
            }
            rows.push(build_event_row(snapshot, row, e, &drill_fp, &pricing)?);
            Ok(())
        })?;
        // 汇总段：模型/日筛选与聚合同规则；日汇总没有项目归属，按项目聚合
        // 时归入「未知」组，因此这里用**同一判定**：无项目筛选或筛选值就是
        // UNKNOWN_PROJECT 才返回日行；具体项目仍只匹配有该项目归属的请求。
        // ridx 用合并序绝对下标（游标跨页稳定）。
        for i in 0..rollups.len() {
            let r = rollups.row(i);
            let matched = model_key.as_ref().is_none_or(|k| r.model_key == *k)
                && filter.day.as_ref().is_none_or(|d| r.day == *d)
                && filter
                    .project
                    .as_deref()
                    .is_none_or(|p| p == crate::model::UNKNOWN_PROJECT);
            if !matched {
                continue;
            }
            total += 1;
            let position = event_count + i;
            if position < after || rows.len() >= limit {
                continue;
            }
            rows.push(build_rollup_event_row(snapshot, i, &drill_fp)?);
        }
    }
    path_info!(
        snapshot.trigger.is_auto(),
        "明细完成（会话 {}）：筛选 模型={:?} 项目={:?} 日={:?}，返回 {} 行 / 共 {} 条，{} ms",
        snapshot.query_id,
        filter.model,
        filter.project,
        filter.day,
        rows.len(),
        total,
        t.elapsed().as_millis()
    );
    Ok(EventList {
        query_id: snapshot.query_id.clone(),
        pricing_revision: snapshot.pricing_revision.clone(),
        rows,
        total,
        warnings: snapshot.warnings(),
        model_filter_migration: None,
    })
}

fn build_event_row(
    snapshot: &crate::query::QuerySnapshot,
    row: &crate::query::SnapshotRow,
    e: &UsageEvent,
    drill_fp: &str,
    pricing: &crate::pricing::Pricing,
) -> Result<EventRow> {
    // B3：部分计价模型的明细行展示已计价小计（unknown 分项随总计披露）。
    // Task 6：同一次 estimate 同时产出 cost_usd 与 breakdown，前端不重算。
    let estimate = pricing.estimate_for_agent(e.agent, &e.model, &TokenCounts::from_event(e), e.ts);
    let cost_usd = estimate.as_ref().map(|est| est.cost.clone());
    let cost_breakdown = estimate.map(|est| EventCostBreakdown {
        matched: est.matched.expect("estimate 命中必有候选元数据"),
        basis: est.basis,
        basis_value: est.basis_value,
        segment_label: est.segment_label,
        lines: est.lines,
        cost_usd: est.cost,
        unknown: est.unknown,
        complete: est.complete,
        excluded_candidate_warning: est.excluded_candidate_warning,
        cache_write_split_estimated: est.cache_write_split_estimated,
        cache_price_zero_estimated: est.cache_price_zero_estimated,
    });
    let cursor = serde_json::to_string(&crate::query::PageCursor {
        v: crate::query::CURSOR_VERSION,
        qid: snapshot.query_id.clone(),
        mfp: snapshot.main_fingerprint.clone(),
        dfp: drill_fp.to_string(),
        ts: e.ts.to_string(),
        rid: e.record_id.clone(),
        seq: row.seq,
        kind: crate::query::CursorKind::Event,
        ridx: None,
    })
    .unwrap_or_default();
    // v0.9.4：标记已计入日汇总的请求——与聚合跳过同一规则（同桶且不晚于
    // 覆盖起点），让明细视图能解释「为什么总量大于未覆盖明细之和」。
    let covered_by_rollup = snapshot
        .rollup_selection()
        .covered_detail
        .iter()
        .find_map(|b| {
            if b.app != e.agent || pricing.canonical_identity_key(&e.model) != b.model_identity {
                return None;
            }
            let tz = jiff::tz::TimeZone::get(&b.source_tz).ok()?;
            if e.ts.to_zoned(tz).date().to_string() != b.day {
                return None;
            }
            b.since.is_none_or(|at| e.ts <= at).then(|| b.day.clone())
        });
    let row_id = format!("event:{}", row.event_id);
    Ok(EventRow {
        ts: e
            .ts
            .to_zoned(snapshot.tz.clone())
            .strftime("%F %T")
            .to_string(),
        record_id: e.record_id.clone(),
        cursor,
        row_id,
        agent: e.agent.as_str(),
        model: e.model.clone(),
        session_id: e.session_id.clone(),
        project: e.project.clone(),
        session_initial_cwd: e.session_initial_cwd.clone(),
        event_cwd: e.event_cwd.clone(),
        input: BigUint::from(e.input_tokens),
        output: BigUint::from(e.output_tokens),
        cache_write: BigUint::from(e.cache_write_tokens),
        cache_read: BigUint::from(e.cache_read_tokens),
        cache_write_5m: e
            .cache_write_split_known
            .then(|| BigUint::from(e.cache_write_5m)),
        cache_write_1h: e
            .cache_write_split_known
            .then(|| BigUint::from(e.cache_write_1h)),
        cost_usd,
        cost_breakdown,
        rollup: None,
        covered_by_rollup,
    })
}

/// 统一时间过滤（M10，测试入口）：days（预设近 N 天）与 from/to（闭区间
/// 自然日）二选一，日期按解析时区解释。SF05：days 分支由调用方注入**本次
/// 查询冻结的 as_of**，区间 = `[起始自然日, as_of 今天]` 闭区间、不含未来
/// 日期（docs/stats-semantics.md §3.6）；显式 from/to 不被截断到今天。
/// 生产路径走 `query::begin_query` 的冻结时间边界（H07 起不再物化事件）。
///
/// U01 说明：本入口**只按自然日过滤**，不跟随生产路径新增的 `ts ≤ as_of`
/// 排除——它服务的是既有断言 `test_apply_time_filter_range`（显式 from/to
/// 的日期语义），收紧会改写该断言；生产语义一律以 `TimeBounds::matches` 为准。
#[cfg(test)]
pub(crate) fn time_filter_indices(
    events: &[UsageEvent],
    opts: &SummaryOptions,
    tz: &TimeZone,
    as_of: &jiff::Zoned,
) -> Result<Vec<usize>> {
    use jiff::civil::Date;
    if opts.days.is_some() && (opts.from.is_some() || opts.to.is_some()) {
        anyhow::bail!("--days 与 --from/--to 互斥，二选一");
    }
    let date_of = |e: &UsageEvent| e.ts.to_zoned(tz.clone()).date();
    if let Some(n) = opts.days {
        let range = preset_days_range(as_of, n)?;
        return Ok(events
            .iter()
            .enumerate()
            .filter(|(_, e)| {
                let d = date_of(e);
                d >= range.from && d <= range.to
            })
            .map(|(i, _)| i)
            .collect());
    }
    if opts.from.is_none() && opts.to.is_none() {
        return Ok((0..events.len()).collect());
    }
    let parse = |s: &str| -> Result<Date> {
        s.parse::<Date>()
            .map_err(|e| anyhow::anyhow!("日期格式应为 YYYY-MM-DD: {s:?}（{e}）"))
    };
    let from = opts.from.as_deref().map(parse).transpose()?;
    let to = opts.to.as_deref().map(parse).transpose()?;
    if let (Some(f), Some(t)) = (from, to)
        && f > t
    {
        anyhow::bail!("起始日期晚于结束日期: {f} > {t}");
    }
    Ok(events
        .iter()
        .enumerate()
        .filter(|(_, e)| {
            let d = date_of(e);
            from.is_none_or(|f| d >= f) && to.is_none_or(|t| d <= t)
        })
        .map(|(i, _)| i)
        .collect())
}

/// 统一时间过滤（M10，测试入口）：days（预设近 N 天）与 from/to（闭区间
/// 自然日）二选一，日期按解析时区解释。SF05：days 分支由调用方注入**本次
/// 查询冻结的 as_of**，区间 = `[起始自然日, as_of 今天]` 闭区间、不含未来
/// 日期（docs/stats-semantics.md §3.6）；显式 from/to 不被截断到今天。
/// 生产路径走 [`time_filter_indices`]（查询快照建立时调用）。
#[cfg(test)]
fn apply_time_filter(
    events: Vec<UsageEvent>,
    opts: &SummaryOptions,
    tz: &TimeZone,
    as_of: &jiff::Zoned,
) -> Result<Vec<UsageEvent>> {
    let keep: std::collections::HashSet<usize> = time_filter_indices(&events, opts, tz, as_of)?
        .into_iter()
        .collect();
    Ok(events
        .into_iter()
        .enumerate()
        .filter(|(i, _)| keep.contains(i))
        .map(|(_, e)| e)
        .collect())
}

fn file_size(path: &std::path::Path) -> Option<u64> {
    std::fs::metadata(path).map(|m| m.len()).ok()
}

/// 各 agent 来源状态（仪表盘；只读统计可采集的日志文件）。
/// state（C1）：disabled=已停用；not_installed=默认自动根均缺失；
/// missing=显式配置的根缺失；inaccessible=根不可访问或不是目录；empty=无日志；
/// ready=存在可采集日志；conflict=无可采集日志且存在根冲突或文件认领冲突。
/// diagnostics 保留所有故障根的明细，即使其他根仍有日志。
#[derive(Debug, Serialize)]
pub struct SourceStatus {
    pub agent: AgentKind,
    pub dir: String,
    pub enabled: bool,
    pub exists: bool,
    pub files: u64,
    pub state: &'static str,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub diagnostics: Vec<SourceFault>,
}

/// 来源故障的界面参数。由前端按当前语言翻译，不把 OS 文案当作界面正文。
#[derive(Debug, Serialize)]
#[serde(tag = "kind", rename_all = "snake_case")]
pub enum SourceFault {
    Missing { path: String },
    Unreadable { path: String },
    NotDirectory { path: String },
    RootConflict { path: String, peer: String },
    FileConflict { path: String },
}

pub fn source_status(settings: &crate::settings::Settings) -> Result<Vec<SourceStatus>> {
    use crate::source::discovery::{DiscoveryContext, capture_startup_env};

    let ctx = DiscoveryContext::production(capture_startup_env())?;
    source_status_with(settings, &ctx)
}

pub fn source_status_with(
    settings: &crate::settings::Settings,
    ctx: &crate::source::discovery::DiscoveryContext,
) -> Result<Vec<SourceStatus>> {
    use crate::source::discovery::{OriginKind, ProbeState, resolve_source_settings};

    let resolved = resolve_source_settings(ctx, settings);
    let selected: Vec<_> = resolved
        .roots
        .iter()
        .filter(|row| row.selected_for_collection())
        .collect();
    // 与采集同样的发现与归属规则，但状态查询不需要加载项目映射、
    // 摘要库，也不读转写内容。
    let sources: Vec<Box<dyn Source>> = selected
        .iter()
        .map(|row| -> Box<dyn Source> {
            let root = normalize_path(std::path::Path::new(&row.display_path));
            match row.agent {
                AgentKind::ClaudeCode => Box::new(ClaudeSource::with_mapping(
                    root,
                    Arc::new(ProjectMapping::disabled()),
                )),
                AgentKind::Codex => Box::new(CodexSource::new(root)),
                AgentKind::WorkBuddy | AgentKind::WorkBuddyAi => Box::new(
                    crate::source::workbuddy::WorkBuddySource::new(root, row.agent),
                ),
                AgentKind::AntigravityCli => Box::new(AntigravitySource::for_discovery(root)),
            }
        })
        .collect();
    let (sources, diagnostics, _) = discover_round(sources, true)?;
    let counts: Vec<_> = selected
        .iter()
        .copied()
        .zip(sources.iter().map(|source| source.discover().len() as u64))
        .collect();
    let mut out = Vec::new();
    for kind in AgentKind::ALL {
        let roots = || resolved.roots.iter().filter(|row| row.agent == kind);
        let active = || roots().filter(|row| row.effective_enabled);
        let config = settings.source_config(kind);
        let enabled = config.enabled;
        // 旧格式只有 Claude/Codex 使用显式 dir 取代默认根；解析后的 origin
        // 标记为 Default，不能单凭它判断这条缺失路径是否由用户配置。
        let legacy_explicit = matches!(kind, AgentKind::ClaudeCode | AgentKind::Codex)
            && config.legacy_format
            && config
                .dir
                .as_deref()
                .is_some_and(|dir| !dir.trim().is_empty());
        let files = counts
            .iter()
            .filter(|(row, _)| row.agent == kind)
            .map(|(_, count)| count)
            .sum();
        let ready =
            active().find(|row| row.conflict_with.is_none() && row.state == ProbeState::Ready);
        let file_conflicts = || {
            diagnostics
                .file_conflict_sources
                .iter()
                .map(|&index| selected[index])
                .filter(|row| row.agent == kind)
        };
        let file_conflict = file_conflicts().next();
        let root_conflict = active()
            .filter(|row| row.conflict_with.is_some())
            .min_by_key(|row| row.state != ProbeState::Ready);
        let inaccessible = active().find(|row| {
            matches!(
                &row.state,
                ProbeState::NoPermission(_) | ProbeState::NotADirectory(_)
            )
        });
        // CODEX_HOME 的 sessions/archived_sessions 是一组；有一个可用，
        // 就不因另一个缺失告警。默认根或其他手动根不替该组证明可用。
        let codex_env = OriginKind::Env("CODEX_HOME");
        let codex_env_ready = kind == AgentKind::Codex
            && active().any(|row| {
                row.state == ProbeState::Ready
                    && row.conflict_with.is_none()
                    && row.origins.iter().any(|o| o.enabled && o.kind == codex_env)
            });
        let explicit_missing_roots = || {
            active().filter(|row| {
                row.state == ProbeState::Missing
                    && (legacy_explicit
                        || row.origins.iter().any(|o| {
                            o.enabled
                                && o.kind != OriginKind::Default
                                && !(codex_env_ready && o.kind == codex_env)
                        }))
            })
        };
        let explicit_missing = explicit_missing_roots().next();
        let exists = files > 0
            || file_conflict.is_some()
            || ready.is_some()
            || root_conflict.is_some_and(|row| row.state == ProbeState::Ready);
        let with_files = counts
            .iter()
            .find(|(row, count)| row.agent == kind && *count > 0)
            .map(|(row, _)| *row);
        // 状态和目录一起选择，空根不能遮住实际出故障的目录。
        let (state, representative) = if !enabled || active().next().is_none() {
            ("disabled", None)
        } else if let Some(row) = with_files {
            ("ready", Some(row))
        } else if let Some(row) = file_conflict.or(root_conflict) {
            ("conflict", Some(row))
        } else if let Some(row) = inaccessible {
            ("inaccessible", Some(row))
        } else if let Some(row) = explicit_missing {
            ("missing", Some(row))
        } else if let Some(row) = ready {
            ("empty", Some(row))
        } else {
            ("not_installed", None)
        };
        let dir = representative
            .or_else(|| active().next())
            .or_else(|| roots().next())
            .map(|row| row.display_path.clone())
            .unwrap_or_default();
        // 不把目录别名、映射提示或纯默认缺失当成故障。这里的多条明细与
        // 状态来自同一轮根解析和文件仲裁，两个页面无需分别推断。
        let mut source_diagnostics: Vec<_> = file_conflicts()
            .map(|row| SourceFault::FileConflict {
                path: row.display_path.clone(),
            })
            .collect();
        for row in active() {
            let path = &row.display_path;
            if let Some(peer) = &row.conflict_with {
                source_diagnostics.push(SourceFault::RootConflict {
                    path: path.clone(),
                    peer: peer.clone(),
                });
            }
            match &row.state {
                ProbeState::NoPermission(_) => {
                    source_diagnostics.push(SourceFault::Unreadable { path: path.clone() });
                }
                ProbeState::NotADirectory(_) => {
                    source_diagnostics.push(SourceFault::NotDirectory { path: path.clone() });
                }
                ProbeState::Missing | ProbeState::Ready => {}
            }
        }
        source_diagnostics.extend(explicit_missing_roots().map(|row| SourceFault::Missing {
            path: row.display_path.clone(),
        }));
        out.push(SourceStatus {
            agent: kind,
            dir,
            enabled,
            exists,
            files,
            state,
            diagnostics: source_diagnostics,
        });
    }
    Ok(out)
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::path::Path;

    /// 测试 shim：一次性明细读取（SF04 起等价于"建会话 + 读一次"）。
    /// 带游标翻页的用例必须自行 begin_query 后在同一会话内翻页——
    /// 每次调用都是新会话，跨调用游标会被显式拒绝。
    fn list_events(opts: &SummaryOptions, filter: &EventFilter) -> Result<EventList> {
        let snap = crate::query::begin_query(opts)?;
        query_events_from(&snap, filter)
    }

    fn fixture(agent: &str, p: &str) -> PathBuf {
        Path::new(env!("CARGO_MANIFEST_DIR"))
            .join("tests/fixtures")
            .join(agent)
            .join(p)
    }

    fn opts(cache: Option<PathBuf>, pricing: Option<PathBuf>, refresh: bool) -> SummaryOptions {
        // 密闭性（2026-10-05 修复）：cache=None 也绝不落回真实 ~/.tokenscope——
        // 此前默认路径会把 fixture 写进用户 cache.db 并 purge 掉全部真实行，
        // 导致 GUI 每次启动都全量冷扫描（1.2 GB 日志，分钟级加载）。
        let cache_dir =
            Some(cache.unwrap_or_else(|| {
                tmp_dir(&format!("hermetic-{:?}", std::thread::current().id()))
            }));
        let pricing_index = cache_dir.as_ref().map(|d| d.join("pricing-index.json"));
        // N09/R04：pricing=None 时必须显式指向临时不存在的价格文件——
        // `pricing_file_path(None)` 会解析默认 `~/.tokenscope/pricing.toml`，
        // 用户外置价格因此改变这些测试的费用/警告/来源状态。
        let pricing_path = Some(pricing.unwrap_or_else(|| {
            cache_dir
                .as_ref()
                .expect("cache_dir 已兜底")
                .join("no-pricing.toml")
        }));
        SummaryOptions {
            workbuddy_enabled: Some(false),
            workbuddy_ai_enabled: Some(false),
            antigravity_cli_enabled: Some(false),
            by: GroupBy::Day,
            claude_dir: Some(fixture("claude", "basic")),
            codex_dir: Some(fixture("codex", "basic")),
            cache_dir,
            pricing_index,
            pricing_path,
            // 固定指向不存在的快照，测试不依赖真实 ~/.tokenscope 状态
            openrouter_path: Some(PathBuf::from("Z:/no-such/openrouter-snapshot.json")),
            modelsdev_path: Some(PathBuf::from("Z:/no-such/modelsdev-snapshot.json")),
            tz: Some("Asia/Shanghai".to_string()),
            refresh,
            ..Default::default()
        }
    }

    fn tmp_dir(tag: &str) -> PathBuf {
        let d = std::env::temp_dir().join(format!("tokenscope-m4-{}-{}", tag, std::process::id()));
        let _ = std::fs::remove_dir_all(&d);
        std::fs::create_dir_all(&d).unwrap();
        d
    }

    #[test]
    fn ag01_unknown_model_cannot_be_priced_in_summary_or_details() {
        for (i, prefix) in ["unknown", "provider/unknown"].into_iter().enumerate() {
            let dir = tmp_dir(&format!("ag01-unknown-{i}"));
            let pricing_path = dir.join("pricing.toml");
            std::fs::write(
                &pricing_path,
                format!(
                    r#"
[[model]]
prefix = "{prefix}"
input = 1.0
output = 2.0
cache_write = 3.0
cache_read = 4.0

[[model]]
prefix = "known-ag01"
input = 1.0
output = 2.0
cache_write = 3.0
cache_read = 4.0
"#
                ),
            )
            .unwrap();
            let ts: jiff::Timestamp = "2026-11-28T02:00:00Z".parse().unwrap();
            let (pricing, warnings) =
                crate::pricing::Pricing::load(Some(&pricing_path), None, None);
            assert!(warnings.is_empty(), "{warnings:?}");
            let agent = AgentKind::parse("antigravity-cli").expect("独立应用应可解析");
            let mk = |model: &str, record: &str, line: u64| UsageEvent {
                ts,
                agent,
                model: model.to_string(),
                session_id: "synthetic".into(),
                project: crate::model::UNKNOWN_PROJECT.into(),
                session_initial_cwd: None,
                event_cwd: None,
                record_id: record.into(),
                claude_copy: None,
                codex_response: None,
                codex_legacy_origin: None,
                line,
                source_path: dir.join("synthetic.jsonl").to_string_lossy().into_owned(),
                input_tokens: 11,
                output_tokens: 3,
                cache_write_tokens: 2,
                cache_read_tokens: 5,
                cache_write_5m: 0,
                cache_write_1h: 0,
                cache_write_split_known: false,
            };
            let unknown = mk("unknown", "1", 1);
            let tokens = TokenCounts::from_event(&unknown);
            assert!(pricing.estimate("unknown", &tokens, ts).unwrap().cost > Decimal::ZERO);
            assert!(pricing.display_name_for_agent(agent, "unknown").is_none());
            assert!(
                pricing
                    .estimate_for_agent(agent, " UnKnOwN ", &tokens, ts)
                    .is_none()
            );
            let opts = SummaryOptions {
                by: GroupBy::Model,
                agent: Some(agent),
                source_plans: Some(Vec::new()),
                ..opts(Some(dir.join("cache")), Some(pricing_path), false)
            };
            let cache = opts.cache_dir.as_ref().unwrap();
            std::fs::create_dir_all(cache).unwrap();
            let history =
                crate::history::HistoryDb::open(&history_file_path(&opts).unwrap()).unwrap();
            history
                .write_collected_batch(&[
                    event_write_of(&unknown),
                    event_write_of(&mk("known-ag01", "2", 2)),
                ])
                .unwrap();
            drop(history);

            let aggregated = summary(&opts).unwrap();
            let group = aggregated
                .groups
                .iter()
                .find(|g| g.key == "unknown")
                .unwrap();
            assert_eq!(group.label.as_deref(), Some("unknown"));
            assert_eq!(group.total_cost_usd, None);
            assert!(group.unknown_pricing);
            assert_eq!(group.unknown_tokens, tokens);
            assert!(aggregated.groups.iter().any(|g| {
                g.total_cost_usd
                    .as_ref()
                    .is_some_and(|c| c > &Decimal::ZERO)
            }));
            let detail = list_events(&opts, &EventFilter::default()).unwrap();
            let row = detail.rows.iter().find(|r| r.model == "unknown").unwrap();
            assert_eq!(row.cost_usd, None);
            assert!(row.cost_breakdown.is_none());
            assert!(
                detail
                    .rows
                    .iter()
                    .any(|r| r.model == "known-ag01" && r.cost_usd.is_some())
            );
        }
    }

    fn ag02_transcript(root: &Path, input: u64) -> PathBuf {
        let path = root.join("brain/synthetic/.system_generated/logs/transcript.jsonl");
        std::fs::create_dir_all(path.parent().unwrap()).unwrap();
        let step = serde_json::json!({
            "step_index": 1, "type": "PLANNER_RESPONSE", "source": "MODEL", "status": "DONE",
            "created_at": "2026-11-28T12:00:00Z", "input_tokens": input, "model": "test-ag02",
        });
        std::fs::write(&path, format!("{step}\n")).unwrap();
        path
    }

    fn nm_transcript(root: &Path, input: u64, model: Option<&str>) -> PathBuf {
        let path = root.join("brain/synthetic/.system_generated/logs/transcript.jsonl");
        std::fs::create_dir_all(path.parent().unwrap()).unwrap();
        let step = serde_json::json!({
            "step_index": 1, "type": "PLANNER_RESPONSE", "source": "MODEL", "status": "DONE",
            "created_at": "2026-11-28T12:00:00Z", "input_tokens": input,
            "output_tokens": if input == 0 { 0 } else { 3 },
            "model": model,
        });
        std::fs::write(&path, format!("{step}\n")).unwrap();
        path
    }

    fn nm_db(root: &Path, model: &str) -> (PathBuf, rusqlite::Connection) {
        let path = root.join("conversations/synthetic.db");
        std::fs::create_dir_all(path.parent().unwrap()).unwrap();
        let db = rusqlite::Connection::open(&path).unwrap();
        db.execute_batch(
            "CREATE TABLE steps (idx INTEGER, step_type INTEGER, metadata BLOB);
             CREATE TABLE gen_metadata (idx INTEGER, data BLOB);
             CREATE TABLE unrelated (value TEXT);
             INSERT INTO steps VALUES(1, 15, X'A20100');",
        )
        .unwrap();
        db.execute(
            "INSERT INTO gen_metadata VALUES(0, ?1)",
            [nm_model_blob(model)],
        )
        .unwrap();
        (path, db)
    }

    fn nm_model_blob(model: &str) -> Vec<u8> {
        assert!(model.len() < 124);
        let mut data = vec![0x0a, (model.len() + 3) as u8, 0xaa, 1, model.len() as u8];
        data.extend_from_slice(model.as_bytes());
        data
    }

    fn nm_query(opts: &SummaryOptions) -> (String, EventRow) {
        let snapshot = crate::query::begin_query_with(opts, false).unwrap();
        let mut events = query_events_from(&snapshot, &EventFilter::default()).unwrap();
        assert_eq!(events.total, 1);
        let old = query_summary_from(&snapshot).unwrap();
        assert_eq!(old.totals.requests, 1);
        (
            snapshot.main_fingerprint.clone(),
            events.rows.pop().unwrap(),
        )
    }

    fn run_p2_test_in_child(name: &str) -> bool {
        const CHILD: &str = "TOKENSCOPE_AG_P2_REGRESSION_CHILD";
        if std::env::var_os(CHILD).is_some_and(|key| key == name) {
            return false;
        }
        let output = std::process::Command::new(std::env::current_exe().unwrap())
            .args(["--exact", &format!("report::tests::{name}"), "--nocapture"])
            .env(CHILD, name)
            .output()
            .unwrap();
        assert!(
            output.status.success(),
            "{}\n{}",
            String::from_utf8_lossy(&output.stdout),
            String::from_utf8_lossy(&output.stderr)
        );
        assert!(String::from_utf8_lossy(&output.stdout).contains("1 passed"));
        true
    }

    #[test]
    fn p2_antigravity_collect_only_followers_share_the_changed_result() {
        if run_p2_test_in_child("p2_antigravity_collect_only_followers_share_the_changed_result") {
            return;
        }
        let dir = tmp_dir("p2-ag-flight");
        let root = dir.join("source");
        nm_transcript(&root, 80, None);
        drop(nm_db(&root, "gemini-shared-flight"));
        let opts = ag02_opts(&dir, &[&root], false);
        TEST_COLLECT_DELAY_MS.store(300, Ordering::Relaxed);
        let barrier = Arc::new(std::sync::Barrier::new(4));
        let threads: Vec<_> = (0..4)
            .map(|_| {
                let barrier = barrier.clone();
                let opts = opts.clone();
                std::thread::spawn(move || {
                    barrier.wait();
                    collect_only(&opts).unwrap()
                })
            })
            .collect();
        let results: Vec<_> = threads
            .into_iter()
            .map(|thread| thread.join().unwrap())
            .collect();
        TEST_COLLECT_DELAY_MS.store(0, Ordering::Relaxed);
        assert!(
            results
                .iter()
                .all(|outcome| outcome.changed && *outcome == results[0]),
            "{results:?}"
        );
        assert_eq!(nm_query(&opts).1.model, "gemini-shared-flight");
    }

    #[test]
    fn p2_queries_share_a_pinned_read_even_when_grouping_differs() {
        if run_p2_test_in_child("p2_queries_share_a_pinned_read_even_when_grouping_differs") {
            return;
        }
        let dir = tmp_dir("p2-ag-shared-read");
        let root = dir.join("ag");
        nm_transcript(&root, 80, None);
        let (path, writer) = nm_db(&root, "gemini-flight-old");
        drop(writer);
        let opts = ag02_opts(&dir, &[&root], false);
        let guard = lock_antigravity_round(&opts).unwrap();
        let key = antigravity_request_key(&opts, true);
        let callers: Vec<_> = [GroupBy::Model, GroupBy::Project, GroupBy::Day]
            .into_iter()
            .map(|by| {
                let opts = SummaryOptions { by, ..opts.clone() };
                std::thread::spawn(move || prepare_query_collection(&opts, true).unwrap())
            })
            .collect();
        let deadline = std::time::Instant::now() + std::time::Duration::from_secs(5);
        loop {
            let waiting = ANTIGRAVITY_FLIGHTS
                .lock()
                .unwrap()
                .get(&key)
                .map_or(0, |cell| cell.waiters.load(Ordering::SeqCst));
            if waiting == 2 {
                break;
            }
            assert!(
                std::time::Instant::now() < deadline,
                "two followers must join before freezing"
            );
            std::thread::yield_now();
        }
        drop(guard);
        let results: Vec<_> = callers
            .into_iter()
            .map(|task| task.join().unwrap())
            .collect();
        assert!(
            results
                .iter()
                .all(|result| Arc::ptr_eq(result, &results[0]))
        );
        let first = &results[0];
        assert_eq!(first.generation, first.collection.generation);
        let id = open_history(&opts)
            .unwrap()
            .stored_events_filtered(opts.agent)
            .unwrap()[0]
            .id;

        let writer = rusqlite::Connection::open(path).unwrap();
        writer
            .execute(
                "UPDATE gen_metadata SET data=?1",
                [nm_model_blob("gemini-flight-new")],
            )
            .unwrap();
        drop(writer);
        let (_, new) = nm_query(&opts);
        assert_eq!(new.model, "gemini-flight-new");
        assert_eq!(first.read.generation().unwrap(), first.generation);
        assert_eq!(
            first.read.fetch_events(&[id]).unwrap()[0].model_raw,
            "gemini-flight-old"
        );
    }

    #[test]
    fn p2_committed_collection_survives_a_query_pin_failure() {
        if run_p2_test_in_child("p2_committed_collection_survives_a_query_pin_failure") {
            return;
        }
        let dir = tmp_dir("p2-ag-read-failure");
        let root = dir.join("ag");
        nm_transcript(&root, 80, None);
        let opts = ag02_opts(&dir, &[&root], false);
        let guard = lock_antigravity_round(&opts).unwrap();
        let key = antigravity_request_key(&opts, true);
        let state = || {
            ANTIGRAVITY_FLIGHTS
                .lock()
                .unwrap()
                .get(&key)
                .map(|cell| cell.waiters.load(Ordering::SeqCst))
        };
        let wait = |followers| {
            let deadline = std::time::Instant::now() + std::time::Duration::from_secs(5);
            while state() != Some(followers) {
                assert!(
                    std::time::Instant::now() < deadline,
                    "flight waiters {followers}"
                );
                std::thread::yield_now();
            }
        };
        let collector_opts = opts.clone();
        let collector = std::thread::spawn(move || {
            FAIL_QUERY_PIN.with(|fail| fail.set(true));
            collect_only(&collector_opts)
        });
        wait(0);
        let query_opts = opts.clone();
        let query = std::thread::spawn(move || {
            crate::query::begin_query_with(&query_opts, true)
                .err()
                .map(|error| error.to_string())
        });
        wait(1);
        drop(guard);
        let committed = collector.join().unwrap().unwrap();
        assert!(committed.changed);
        assert!(
            query
                .join()
                .unwrap()
                .unwrap()
                .contains("synthetic read pin failure")
        );
        let (_, row) = nm_query(&opts);
        assert_eq!(row.input, 80u64);
    }

    #[test]
    fn p3_price_change_does_not_join_an_older_antigravity_flight() {
        if run_p2_test_in_child("p3_price_change_does_not_join_an_older_antigravity_flight") {
            return;
        }

        use crate::collection_status::{CollectionObserver, CollectionStatus, global_tracker};
        use std::sync::atomic::AtomicBool;
        use std::sync::mpsc;
        use std::time::{Duration, Instant};

        struct HoldFirstSuccess {
            armed: AtomicBool,
            published: mpsc::Sender<()>,
            resume: Mutex<mpsc::Receiver<()>>,
        }

        impl CollectionObserver for HoldFirstSuccess {
            fn on_collection_status(&self, status: &CollectionStatus) {
                if status.phase == "succeeded" && self.armed.swap(false, Ordering::Relaxed) {
                    // The price table is already in this collection; the
                    // enclosing AG flight can still admit new callers.
                    self.published.send(()).unwrap();
                    self.resume
                        .lock()
                        .unwrap()
                        .recv_timeout(Duration::from_secs(15))
                        .unwrap();
                }
            }
        }

        let dir = tmp_dir("p3-ag-price-flight");
        let root = dir.join("source");
        let path = dir.join("pricing.toml");
        let model = "p3-price-flight-fixture";
        let mut opts = ag02_opts(&dir, &[&root], false);
        opts.pricing_path = Some(path.clone());
        opts.openrouter_path = Some(dir.join("no-openrouter.json"));
        opts.modelsdev_path = Some(dir.join("no-modelsdev.json"));
        nm_transcript(&root, 1_000_000, Some(model));
        let price = |rate: u32| {
            std::fs::write(
                &path,
                format!("[[model]]\nprefix = {model:?}\ninput = {rate}.0\noutput = 0.0\n"),
            )
            .unwrap();
        };
        price(1);

        let (published, first_ready) = mpsc::channel();
        let (resume, release) = mpsc::channel();
        let _observer = global_tracker().register_observer(Arc::new(HoldFirstSuccess {
            armed: AtomicBool::new(true),
            published,
            resume: Mutex::new(release),
        }));
        let start = |opts: &SummaryOptions| {
            let opts = opts.clone();
            std::thread::spawn(move || crate::query::begin_query_with(&opts, true).unwrap())
        };
        let old_key = antigravity_request_key(&opts, true);
        let old = start(&opts);
        first_ready.recv_timeout(Duration::from_secs(10)).unwrap();

        price(20); // Different length even if the filesystem rounds mtime.
        let new_key = antigravity_request_key(&opts, true);
        let new = start(&opts);
        let deadline = Instant::now() + Duration::from_secs(5);
        let registered = loop {
            {
                let active = ANTIGRAVITY_FLIGHTS.lock().unwrap();
                let joined_old = active
                    .get(&old_key)
                    .is_some_and(|cell| cell.waiters.load(Ordering::SeqCst) != 0);
                let registered_new = new_key != old_key && active.contains_key(&new_key);
                if joined_old || registered_new {
                    break true;
                }
            }
            if Instant::now() >= deadline {
                break false;
            }
            std::thread::yield_now();
        };
        resume.send(()).unwrap();
        let old = old.join().unwrap();
        let new = new.join().unwrap();
        assert!(
            registered,
            "the newer request must arrive while the older flight is open"
        );
        let cost = |snapshot| query_summary_from(snapshot).unwrap().totals.cost_usd;
        assert_eq!(cost(&old), Decimal::from(1u64));
        assert_eq!(
            cost(&new),
            Decimal::from(20u64),
            "new prices must not join the old flight"
        );
        assert_ne!(new.pricing_revision, old.pricing_revision);
        assert_eq!(
            new.generation, old.generation,
            "pricing does not rewrite history"
        );
    }

    fn p2_global_opts(dir: &Path, root: &Path) -> SummaryOptions {
        let mut opts = ag02_opts(dir, &[root], false);
        opts.agent = None;
        opts.workbuddy_enabled = Some(true);
        opts.workbuddy_ai_enabled = Some(true);
        for agent in AgentKind::ALL
            .into_iter()
            .filter(|&a| a != AgentKind::AntigravityCli)
        {
            let peer = dir.join(agent.as_str());
            std::fs::create_dir(&peer).unwrap();
            opts.source_plans.as_mut().unwrap().push(SourcePlan {
                agent,
                root: peer,
                claude_mapping: None,
            });
        }
        opts
    }

    #[test]
    fn p2_recent_global_view_skips_all_four_other_discoveries() {
        if run_p2_test_in_child("p2_recent_global_view_skips_all_four_other_discoveries") {
            return;
        }
        let dir = tmp_dir("p2-ag-hot-view");
        let root = dir.join("ag");
        nm_transcript(&root, 80, None);
        let (db, writer) = nm_db(&root, "gemini-recent-flight");
        drop(writer);
        let mut opts = p2_global_opts(&dir, &root);
        let count = || DISCOVERY_COUNTS.with(|probe| probe.replace(Some([0; 5])).unwrap());
        DISCOVERY_COUNTS.with(|probe| probe.set(Some([0; 5])));
        let (key, first) = nm_query(&opts);
        assert_eq!(count(), [1; 5]);
        assert_eq!(first.model, "gemini-recent-flight");

        opts.by = GroupBy::Model;
        let (same_key, second) = nm_query(&opts);
        let hot = count();
        assert_eq!(same_key, key, "group by is not a collection input");
        assert_eq!(second.row_id, first.row_id);
        opts.from = Some("2026-11-28".into());
        let (_, date_changed) = nm_query(&opts);
        assert_eq!(date_changed.row_id, first.row_id);
        assert_eq!(count(), hot, "date filters must use the same recent path");

        let writer = rusqlite::Connection::open(db).unwrap();
        writer
            .execute(
                "UPDATE gen_metadata SET data=?1",
                [nm_model_blob("gemini-recent-new")],
            )
            .unwrap();
        drop(writer);
        let (_, corrected) = nm_query(&opts);
        assert_eq!(corrected.model, "gemini-recent-new");
        assert_eq!(corrected.row_id, first.row_id);
        let miss = count();
        for (index, agent) in AgentKind::ALL.into_iter().enumerate() {
            if agent == AgentKind::AntigravityCli {
                assert_eq!(hot[index], 1, "{hot:?}");
            } else {
                assert_eq!(hot[index], 0, "{agent:?} walked on a recent hit: {hot:?}");
                assert_eq!(
                    miss[index], 1,
                    "{agent:?} must revalidate on miss: {miss:?}"
                );
            }
        }
    }

    #[cfg(windows)]
    #[test]
    fn p2_app_filter_never_unquarantines_a_shared_file() {
        if run_p2_test_in_child("p2_app_filter_never_unquarantines_a_shared_file") {
            return;
        }
        let dir = tmp_dir("p2-ag-peer-filter");
        let root = dir.join("ag");
        let transcript = nm_transcript(&root, 80, None);
        drop(nm_db(&root, "gemini-quarantined"));
        let mut opts = p2_global_opts(&dir, &root);
        let link = p2_link_claude_peer(&dir, transcript.parent().unwrap());

        let all = p2_conflict_query(&opts, false);
        opts.agent = Some(AgentKind::AntigravityCli);
        DISCOVERY_COUNTS.with(|probe| probe.set(Some([0; 5])));
        let ag_only = p2_conflict_query(&opts, false);
        let rediscovered = DISCOVERY_COUNTS.with(|probe| probe.replace(None).unwrap());
        opts.cache_dir = Some(dir.join("other-history"));
        let cold_ag = p2_conflict_query(&opts, true);
        opts.agent = Some(AgentKind::ClaudeCode);
        opts.cache_dir = Some(dir.join("claude-only-history"));
        let cold_claude = p2_conflict_query(&opts, false);
        opts.agent = Some(AgentKind::AntigravityCli);
        opts.claude_enabled = Some(false);
        let peer_disabled = p2_conflict_query(&opts, false);
        std::fs::remove_dir(link).unwrap();

        assert_eq!(all, (0, true, 0, 0), "all applications");
        assert_eq!(ag_only, all, "filtered recent lookup");
        for (i, agent) in AgentKind::ALL.into_iter().enumerate() {
            assert_eq!(
                rediscovered[i],
                usize::from(agent == AgentKind::AntigravityCli)
            );
        }
        assert_eq!(cold_ag, all, "cold filtered forced query");
        assert_eq!(cold_claude, all, "cold peer query");
        assert_eq!(
            peer_disabled,
            (1, false, 1, 1),
            "an excluded peer cannot claim"
        );
    }

    #[cfg(windows)]
    #[test]
    fn p2_nested_junction_does_not_hide_a_peer_configured_root() {
        if run_p2_test_in_child("p2_nested_junction_does_not_hide_a_peer_configured_root") {
            return;
        }
        let dir = tmp_dir("p2-peer-root");
        let root = dir.join("ag");
        std::fs::create_dir(&root).unwrap();
        let opts = p2_global_opts(&dir, &root);
        let peer = dir.join(AgentKind::WorkBuddy.as_str());
        std::fs::write(peer.join("synthetic.jsonl"), b"{}\n").unwrap();
        let link = p2_link_claude_peer(&dir, &peer);

        let view = crate::query::begin_query_with(&opts, false).unwrap();
        let has_conflict = query_summary_from(&view).unwrap().warnings.iter().any(|w| {
            w.contains("文件归属冲突") && w.contains("claude-code") && w.contains("workbuddy")
        });
        let registered = open_history(&opts).unwrap().source_files().unwrap().len();
        std::fs::remove_dir(link).unwrap();
        assert_eq!((has_conflict, registered), (true, 0));
    }

    #[cfg(windows)]
    #[test]
    fn p2_conversation_junction_preserves_cross_app_claims() {
        if run_p2_test_in_child("p2_conversation_junction_preserves_cross_app_claims") {
            return;
        }
        let dir = tmp_dir("p2-ag-conversation-junction");
        let root = dir.join("ag");
        let transcript = nm_transcript(&root, 80, None);
        drop(nm_db(&root, "gemini-quarantined"));
        let opts = p2_global_opts(&dir, &root);
        let conversation = transcript.ancestors().nth(3).unwrap();
        let link = p2_link_claude_peer(&dir, conversation);
        let result = p2_conflict_query(&opts, false);
        std::fs::remove_dir(link).unwrap();
        assert_eq!(result, (0, true, 0, 0), "conversation-directory junction");
    }

    #[cfg(windows)]
    fn p2_link_claude_peer(dir: &Path, target: &Path) -> PathBuf {
        let link = dir.join(AgentKind::ClaudeCode.as_str()).join("alias");
        let out = std::process::Command::new("cmd")
            .args(["/C", "mklink", "/J"])
            .arg(&link)
            .arg(strip_verbatim(target.canonicalize().unwrap()))
            .output()
            .unwrap();
        assert!(out.status.success(), "{:?}", out.stderr);
        link
    }

    #[cfg(windows)]
    fn p2_conflict_query(opts: &SummaryOptions, collect: bool) -> (u64, bool, usize, usize) {
        AG_DB_ATTEMPTS.with(|count| count.set(0));
        let snapshot = crate::query::begin_query_with(opts, collect).unwrap();
        let rows = query_events_from(&snapshot, &EventFilter::default()).unwrap();
        let summary = query_summary_from(&snapshot).unwrap();
        let conflict = summary.warnings.iter().any(|warning| {
            warning.contains("文件归属冲突")
                && warning.contains("claude-code")
                && warning.contains("antigravity-cli")
        });
        (
            rows.total,
            conflict,
            AG_DB_ATTEMPTS.with(|count| count.get()),
            open_history(opts).unwrap().source_files().unwrap().len(),
        )
    }

    #[cfg(windows)]
    #[test]
    fn p2_recent_reuse_never_promotes_a_quarantined_peer_alias() {
        if run_p2_test_in_child("p2_recent_reuse_never_promotes_a_quarantined_peer_alias") {
            return;
        }
        let dir = tmp_dir("p2-ag-peer-alias");
        let root = dir.join("ag");
        std::fs::create_dir(&root).unwrap();
        let opts = p2_global_opts(&dir, &root);
        let check = |conflict| {
            let snapshot = crate::query::begin_query_with(&opts, false).unwrap();
            let events = query_events_from(&snapshot, &EventFilter::default()).unwrap();
            assert_eq!(events.total, 0);
            let summary = query_summary_from(&snapshot).unwrap();
            assert_eq!(
                summary
                    .warnings
                    .iter()
                    .any(|warning| warning.contains("文件归属冲突")),
                conflict,
                "{:?}",
                summary.warnings
            );
            snapshot.main_fingerprint.clone()
        };
        check(false);
        let transcript = nm_transcript(&root, 80, None);
        let (db, writer) = nm_db(&root, "gemini-quarantined");
        drop(writer);
        let link = dir.join(AgentKind::ClaudeCode.as_str()).join("alias");
        let out = std::process::Command::new("cmd")
            .args(["/C", "mklink", "/J"])
            .arg(&link)
            .arg(strip_verbatim(
                transcript.parent().unwrap().canonicalize().unwrap(),
            ))
            .output()
            .unwrap();
        assert!(out.status.success(), "{:?}", out.stderr);
        let initial = check(true);
        let cold = freeze_antigravity(&opts).unwrap();
        assert!(
            cold.native_files.is_empty(),
            "a conflicted transcript cannot open its native DB"
        );
        assert_eq!(cold.discovered.as_ref().unwrap().2.provisional.len(), 1);
        assert!(cold.discovered.as_ref().unwrap().2.retained.is_empty());
        let writer = rusqlite::Connection::open(db).unwrap();
        writer
            .execute(
                "UPDATE gen_metadata SET data=?1",
                [nm_model_blob("gemini-no-longer-quarantined")],
            )
            .unwrap();
        drop(writer);
        DISCOVERY_COUNTS.with(|probe| probe.set(Some([0; 5])));
        assert_eq!(check(true), initial);
        assert_eq!(
            DISCOVERY_COUNTS
                .with(|probe| probe.get())
                .unwrap()
                .iter()
                .sum::<usize>(),
            1
        );
        // Remove the synthetic link itself; the real fixture stays unchanged.
        std::fs::remove_dir(&link).unwrap();
        assert!(collect_only(&opts).unwrap().changed);
        assert_eq!(nm_query(&opts).1.model, "gemini-no-longer-quarantined");
    }

    #[cfg(windows)]
    #[test]
    fn p2_new_nested_peer_alias_invalidates_warm_ownership_before_native_open() {
        if run_p2_test_in_child(
            "p2_new_nested_peer_alias_invalidates_warm_ownership_before_native_open",
        ) {
            return;
        }
        let dir = tmp_dir("p2-new-peer-alias");
        let root = dir.join("ag");
        let transcript = nm_transcript(&root, 80, None);
        drop(nm_db(&root, "gemini-already-collected"));
        let opts = p2_global_opts(&dir, &root);
        let peer = dir.join(AgentKind::ClaudeCode.as_str());
        let peer_nested = peer.join("first").join("second");
        std::fs::create_dir_all(&peer_nested).unwrap();
        let (_, prior) = nm_query(&opts);
        let peer_root_time = peer.metadata().unwrap().modified().unwrap();
        let target = strip_verbatim(transcript.parent().unwrap().canonicalize().unwrap());
        let link = peer_nested.join("new-alias");
        let junction = std::process::Command::new("cmd")
            .args(["/C", "mklink", "/J"])
            .arg(&link)
            .arg(target)
            .output()
            .unwrap();
        assert!(junction.status.success(), "{:?}", junction.stderr);
        assert_eq!(peer.metadata().unwrap().modified().unwrap(), peer_root_time);
        AG_DB_ATTEMPTS.with(|count| count.set(0));
        let snapshot = crate::query::begin_query_with(&opts, false).unwrap();
        let summary = query_summary_from(&snapshot).unwrap();
        let rows = query_events_from(&snapshot, &EventFilter::default()).unwrap();
        let opened = AG_DB_ATTEMPTS.with(|count| count.get());
        std::fs::remove_dir(&link).unwrap();
        assert_eq!(
            opened, 0,
            "newly conflicted transcript must not open its native DB"
        );
        assert!(
            summary
                .warnings
                .iter()
                .any(|warning| warning.contains("文件归属冲突"))
        );
        assert_eq!(rows.total, 1, "confirmed historical usage is retained");
        assert_eq!(rows.rows[0].row_id, prior.row_id);
    }

    #[test]
    fn nm03_query_without_refresh_discovers_late_native_model() {
        let dir = tmp_dir("nm03-late-native-model");
        let root = dir.join("source");
        let transcript = nm_transcript(&root, 80, None);
        let ts = transcript.metadata().unwrap().modified().unwrap();
        let bytes = std::fs::read(&transcript).unwrap();
        let opts = ag02_opts(&dir, &[&root], false);
        let (before_fp, before) = nm_query(&opts);
        assert_eq!(before.model, crate::model::UNKNOWN_MODEL);
        assert_eq!(before.cost_usd, None);
        let history = open_history(&opts).unwrap();
        let generation = history.generation().unwrap();

        drop(nm_db(&root, "gemini-nm03-high"));
        let (after_fp, after) = nm_query(&opts);
        assert_eq!(after.model, "gemini-nm03-high");
        assert_eq!(after.row_id, before.row_id);
        assert_eq!(after.input, 80u64);
        assert_eq!(after.output, 3u64);
        assert_ne!(after_fp, before_fp);
        assert_eq!(history.generation().unwrap(), generation + 1);
        let (repeat_fp, repeat) = nm_query(&opts);
        assert_eq!(repeat_fp, after_fp);
        assert_eq!(repeat.model, after.model);
        assert_eq!(history.generation().unwrap(), generation + 1);
        assert_eq!(std::fs::read(&transcript).unwrap(), bytes);
        assert_eq!(transcript.metadata().unwrap().modified().unwrap(), ts);
    }

    fn nm_restore_mtime(path: &Path, time: std::time::SystemTime) {
        std::fs::File::options()
            .write(true)
            .open(path)
            .unwrap()
            .set_times(std::fs::FileTimes::new().set_modified(time))
            .unwrap();
    }

    #[test]
    fn nm03_frozen_model_and_same_size_mtime_db_correction() {
        let dir = tmp_dir("nm03-frozen-model");
        let root = dir.join("source");
        let transcript = nm_transcript(&root, 80, None);
        let (path, db) = nm_db(&root, "gemini-model-a");
        drop(db);
        let opts = ag02_opts(&dir, &[&root], false);
        let frozen = freeze_antigravity(&opts).unwrap();
        let key = collection_key_with(&opts, &frozen);
        let source = &frozen.native_files[&native_file_key(&transcript)];
        assert_eq!(source.projection.models[&1], "gemini-model-a");

        let initial = path.metadata().unwrap();
        let db = rusqlite::Connection::open(&path).unwrap();
        db.execute(
            "UPDATE gen_metadata SET data=?1",
            [nm_model_blob("gemini-model-b")],
        )
        .unwrap();
        drop(db);
        nm_restore_mtime(&path, initial.modified().unwrap());
        let edited = path.metadata().unwrap();
        assert_eq!(edited.len(), initial.len());
        assert_eq!(edited.modified().unwrap(), initial.modified().unwrap());

        let written = collect_flighted_frozen(&opts, &frozen, &key).unwrap();
        assert!(written.changed);
        let history = open_history(&opts).unwrap();
        assert_eq!(
            history.stored_events_filtered(opts.agent).unwrap()[0].model_raw,
            "gemini-model-a",
        );
        assert!(
            history.source_files().unwrap()[0]
                .context_revision
                .ends_with(&source.projection.revision)
        );
        let (corrected_fp, corrected) = nm_query(&opts);
        assert_eq!(corrected.model, "gemini-model-b");
        assert!(!corrected_fp.contains(&frozen.native_revision));
        assert_eq!(history.generation().unwrap(), written.generation + 1);
        let stamp = history.source_files().unwrap()[0].last_success_utc.clone();

        // Same model projection even if other data on the SQLite image changes.
        let db = rusqlite::Connection::open(&path).unwrap();
        db.execute("INSERT INTO unrelated VALUES('irrelevant')", [])
            .unwrap();
        drop(db);
        let (same_fp, same) = nm_query(&opts);
        assert_eq!(same_fp, corrected_fp);
        assert_eq!(same.row_id, corrected.row_id);
        assert_eq!(history.generation().unwrap(), written.generation + 1);
        assert_eq!(history.source_files().unwrap()[0].last_success_utc, stamp);
    }

    #[test]
    fn nm03_candidate_sha_mismatch_rejects_even_a_stable_replacement() {
        let dir = tmp_dir("nm03-three-sha");
        let root = dir.join("source");
        let transcript = nm_transcript(&root, 80, None);
        let (path, db) = nm_db(&root, "gemini-candidate-a");
        drop(db);
        let opts = ag02_opts(&dir, &[&root], false);
        let frozen = freeze_antigravity(&opts).unwrap();
        let key = collection_key_with(&opts, &frozen);
        let time = transcript.metadata().unwrap().modified().unwrap();
        let size = transcript.metadata().unwrap().len();
        nm_transcript(&root, 70, None);
        nm_restore_mtime(&transcript, time);
        assert_eq!(transcript.metadata().unwrap().len(), size);
        assert_eq!(transcript.metadata().unwrap().modified().unwrap(), time);
        let db = rusqlite::Connection::open(path).unwrap();
        db.execute(
            "UPDATE gen_metadata SET data=?1",
            [nm_model_blob("gemini-candidate-b")],
        )
        .unwrap();
        drop(db);

        let old = collect_flighted_frozen(&opts, &frozen, &key).unwrap();
        assert!(!old.changed && old.retry_required);
        assert!(recent_collection(&key).is_none());
        let history = open_history(&opts).unwrap();
        assert!(history.source_files().unwrap().is_empty());
        assert_eq!(
            history.event_count_of(AgentKind::AntigravityCli).unwrap(),
            0
        );
        assert_eq!(history.generation().unwrap(), old.generation);

        let (_, new) = nm_query(&opts);
        assert_eq!(new.input, 70u64);
        assert_eq!(new.model, "gemini-candidate-b");
        assert_eq!(history.generation().unwrap(), old.generation + 1);
    }

    #[test]
    fn nm03_busy_to_wal_visible_without_refresh_or_shm_write() {
        use rusqlite::config::DbConfig;
        let dir = tmp_dir("nm03-busy-wal");
        let root = dir.join("source");
        nm_transcript(&root, 80, None);
        let (path, db) = nm_db(&root, "gemini-before-wal");
        db.pragma_update(None, "journal_mode", "WAL").unwrap();
        db.pragma_update(None, "wal_autocheckpoint", 0).unwrap();
        db.set_db_config(DbConfig::SQLITE_DBCONFIG_NO_CKPT_ON_CLOSE, true)
            .unwrap();
        let initial_main = std::fs::read(&path).unwrap();
        db.execute(
            "UPDATE gen_metadata SET data=?1",
            [nm_model_blob("gemini-from-wal")],
        )
        .unwrap();
        let opts = ag02_opts(&dir, &[&root], false);
        let (_, before) = nm_query(&opts);
        assert_eq!(before.model, crate::model::UNKNOWN_MODEL);
        drop(db);
        let shm = path.with_extension("db-shm");
        if shm.exists() {
            std::fs::remove_file(&shm).unwrap();
        }
        let wal = path.with_extension("db-wal");
        let before_wal = std::fs::read(&wal).unwrap();
        assert!(before_wal.len() > 32);
        assert_eq!(std::fs::read(&path).unwrap(), initial_main);

        let (_, after) = nm_query(&opts);
        assert_eq!(after.model, "gemini-from-wal");
        assert_eq!(after.row_id, before.row_id);
        assert!(!shm.exists());
        assert_eq!(std::fs::read(&path).unwrap(), initial_main);
        assert_eq!(std::fs::read(&wal).unwrap(), before_wal);
    }

    #[test]
    fn nm03_projections_are_owned_per_root_and_skip_resolved_transcripts() {
        let dir = tmp_dir("nm03-owned-projection");
        let roots: Vec<_> = ["root-a", "root-b", "known"]
            .map(|name| dir.join(name))
            .into();
        let a = nm_transcript(&roots[0], 80, None);
        let b = nm_transcript(&roots[1], 70, None);
        let known = nm_transcript(&roots[2], 60, Some("gemini-transcript-model"));
        for (root, model) in roots
            .iter()
            .zip(["gemini-model-a", "gemini-model-b", "decoy"])
        {
            drop(nm_db(root, model));
        }
        let opts = ag02_opts(&dir, &[&roots[2], &roots[0], &roots[1]], false);
        let cold = std::time::Instant::now();
        let first = freeze_antigravity(&opts).unwrap();
        let cold_time = cold.elapsed();
        let warm = std::time::Instant::now();
        let again = freeze_antigravity(&opts).unwrap();
        let warm_time = warm.elapsed();
        assert_eq!(first.native_revision, again.native_revision);
        assert_eq!(
            first.native_files[&native_file_key(&a)].projection.models[&1],
            "gemini-model-a"
        );
        assert_eq!(
            first.native_files[&native_file_key(&b)].projection.models[&1],
            "gemini-model-b"
        );
        let skipped = &first.native_files[&native_file_key(&known)].projection;
        assert!(skipped.models.is_empty());
        assert_eq!(skipped.stats.attempted, 0);
        assert_eq!(skipped.stats.opened, 0);
        assert_eq!(skipped.stats.bytes_read, 0);
        for (label, measured, elapsed) in [("cold", first, cold_time), ("warm", again, warm_time)] {
            let stats = measured
                .native_files
                .values()
                .map(|file| &file.projection.stats);
            assert_eq!(stats.clone().map(|s| s.opened).sum::<usize>(), 2);
            let bytes: usize = stats.clone().map(|s| s.bytes_read).sum();
            let peak = stats.map(|s| s.peak_bytes).max().unwrap();
            assert!(bytes > 0 && peak > 0);
            eprintln!(
                "NM03 {label}: two protected opens, {bytes} bytes, {peak} peak bytes, {} us",
                elapsed.as_micros()
            );
        }
    }

    #[test]
    fn nm03_global_collection_can_cover_a_non_antigravity_query_without_reading_its_db() {
        let dir = tmp_dir("nm03-reuse-non-antigravity");
        let root = dir.join("source");
        nm_transcript(&root, 80, None);
        drop(nm_db(&root, "gemini-native-high"));
        let mut all = ag02_opts(&dir, &[&root], false);
        all.agent = None;
        let global = freeze_antigravity(&all).unwrap();
        assert!(!global.native_files.is_empty());
        let global_key = collection_key_with(&all, &global);
        let expected = collect_flighted_frozen(&all, &global, &global_key).unwrap();

        let mut claude = all.clone();
        claude.agent = Some(AgentKind::ClaudeCode);
        let mut cold_claude = claude.clone();
        cold_claude.cache_dir = Some(dir.join("claude-history"));
        AG_DB_ATTEMPTS.with(|count| count.set(0));
        let scoped = crate::query::begin_query_with(&cold_claude, true).unwrap();
        assert_eq!(query_summary_from(&scoped).unwrap().totals.requests, 0);
        assert_eq!(AG_DB_ATTEMPTS.with(|count| count.get()), 0);
        assert!(
            open_history(&cold_claude)
                .unwrap()
                .source_files()
                .unwrap()
                .is_empty()
        );
        let subset = freeze_antigravity(&claude).unwrap();
        assert!(subset.native_files.is_empty());
        assert!(subset.workspaces.is_empty());
        let subset_key = collection_key_with(&claude, &subset);
        let slot = Some((global_key, expected.clone()));
        let reused = recent_matching(&slot, &subset_key).expect(
            "the frozen Antigravity projection does not affect another application's scope",
        );
        assert_eq!(reused.generation, expected.generation);
        assert!(
            reused
                .sources
                .iter()
                .all(|source| source.agent == AgentKind::ClaudeCode)
        );
    }

    #[test]
    fn nm03_round_pins_history_before_a_queued_projection_can_publish() {
        let dir = tmp_dir("nm03-pin-read");
        let root = dir.join("source");
        nm_transcript(&root, 80, None);
        let (path, db) = nm_db(&root, "gemini-model-a");
        drop(db);
        let opts = ag02_opts(&dir, &[&root], false);
        let round = lock_antigravity_round(&opts).unwrap();
        let first = freeze_antigravity(&opts).unwrap();
        let key = collection_key_with(&opts, &first);
        let written = collect_flighted_frozen(&opts, &first, &key).unwrap();
        let id = open_history(&opts)
            .unwrap()
            .stored_events_filtered(opts.agent)
            .unwrap()[0]
            .id;

        let db = rusqlite::Connection::open(path).unwrap();
        db.execute(
            "UPDATE gen_metadata SET data=?1",
            [nm_model_blob("gemini-model-b")],
        )
        .unwrap();
        drop(db);
        let (started, wait_started) = std::sync::mpsc::channel();
        let queued = {
            let opts = opts.clone();
            std::thread::spawn(move || {
                started.send(()).unwrap();
                nm_query(&opts)
            })
        };
        wait_started.recv().unwrap();
        let read = open_read_snapshot(&opts).unwrap();
        assert_eq!(read.generation().unwrap(), written.generation);
        drop(round);

        let (second, row) = queued.join().unwrap();
        assert_eq!(row.model, "gemini-model-b");
        assert!(!second.contains(&first.native_revision));
        assert_eq!(
            read.fetch_events(&[id]).unwrap()[0].model_raw,
            "gemini-model-a"
        );
        assert_eq!(read.generation().unwrap(), written.generation);
    }

    #[test]
    fn nm04_cross_root_backfill_cost_stability_and_atomic_correction() {
        let dir = tmp_dir("nm04-native-model-history");
        let p = dir.join("p");
        let q = dir.join("q");
        nm_transcript(&p, 80, None);
        nm_transcript(&q, 70, None);
        let (path_p, db_p) = nm_db(&p, "gemini-model-x");
        drop(db_p);
        let (_, db_q) = nm_db(&q, "gemini-model-y");
        drop(db_q);
        let price = dir.join("known.toml");
        std::fs::write(
            &price,
            r#"
[[model]]
prefix = "gemini-model"
input = 1.0
output = 2.0
cache_write = 3.0
cache_read = 4.0
"#,
        )
        .unwrap();
        let opts = SummaryOptions {
            pricing_path: Some(price.clone()),
            ..ag02_opts(&dir, &[&p, &q], false)
        };
        let (_, original) = nm_query(&opts);
        assert_eq!(original.model, "gemini-model-x");
        assert_eq!(original.input, 80u64);
        assert!(
            original
                .cost_usd
                .as_ref()
                .is_some_and(|usd| usd > &Decimal::ZERO)
        );
        let history = open_history(&opts).unwrap();
        let generation = history.generation().unwrap();
        let event = || {
            history
                .stored_events_filtered(opts.agent)
                .unwrap()
                .pop()
                .unwrap()
        };
        let event_key = event().event_key;
        let busy = rusqlite::Connection::open(&path_p).unwrap();
        busy.execute_batch("BEGIN IMMEDIATE").unwrap();
        let (_, during) = nm_query(&opts);
        assert_eq!(during.model, original.model);
        assert_eq!(during.row_id, original.row_id);
        assert_eq!(history.generation().unwrap(), generation);
        drop(busy);

        let held_back = path_p.with_extension("saved");
        std::fs::rename(&path_p, &held_back).unwrap();
        let (_, absent) = nm_query(&opts);
        assert_eq!(absent.model, original.model);
        assert_eq!(history.generation().unwrap(), generation);
        std::fs::rename(held_back, &path_p).unwrap();
        let db = rusqlite::Connection::open(&path_p).unwrap();
        db.execute(
            "UPDATE gen_metadata SET data=?1",
            [nm_model_blob("gemini-model-z")],
        )
        .unwrap();
        drop(db);

        let db_path = history_file_path(&opts).unwrap();
        let source_context_before: Vec<_> = history
            .source_files()
            .unwrap()
            .into_iter()
            .map(|file| file.context_revision)
            .collect();
        let raw = rusqlite::Connection::open(&db_path).unwrap();
        raw.execute_batch(
            "CREATE TRIGGER nm04_no_context BEFORE UPDATE OF context_revision ON source_files
             BEGIN SELECT RAISE(ABORT, 'nm04 context update blocked'); END;",
        )
        .unwrap();
        let err = crate::query::begin_query_with(&opts, false).err().unwrap();
        assert!(format!("{err:#}").contains("nm04 context update blocked"));
        let reopened = crate::history::HistoryDb::open(&db_path).unwrap();
        assert_eq!(reopened.generation().unwrap(), generation);
        assert_eq!(event().model_raw, original.model);
        assert_eq!(event().event_key, event_key);
        assert_eq!(
            reopened
                .source_files()
                .unwrap()
                .into_iter()
                .map(|file| file.context_revision)
                .collect::<Vec<_>>(),
            source_context_before
        );
        raw.execute_batch("DROP TRIGGER nm04_no_context").unwrap();
        drop(raw);

        let (_, corrected) = nm_query(&opts);
        assert_eq!(corrected.model, "gemini-model-z");
        assert_eq!(corrected.row_id, original.row_id);
        assert_eq!(corrected.cost_usd, original.cost_usd);
        assert_eq!(event().event_key, event_key);
        assert_eq!(history.generation().unwrap(), generation + 1);
        assert_eq!(nm_query(&opts).1.model, corrected.model);
        assert_eq!(history.generation().unwrap(), generation + 1);

        let cold = SummaryOptions {
            pricing_path: Some(price),
            ..ag02_opts(&dir.join("cold"), &[&q, &p], false)
        };
        let (_, rebuilt) = nm_query(&cold);
        assert_eq!(
            (
                rebuilt.model,
                rebuilt.input,
                rebuilt.output,
                rebuilt.cost_usd
            ),
            (
                corrected.model,
                corrected.input,
                corrected.output,
                corrected.cost_usd
            )
        );

        nm_transcript(&p, 0, None);
        let (_, retracted) = nm_query(&opts);
        assert_eq!(retracted.row_id, original.row_id);
        assert_eq!(retracted.input, 70u64);
        assert_eq!(retracted.model, "gemini-model-y");
        assert_eq!(history.generation().unwrap(), generation + 2);
    }

    fn ag02_replace_preserving_mtime(root: &Path, input: u64) {
        let path = root.join("brain/synthetic/.system_generated/logs/transcript.jsonl");
        let time = path.metadata().unwrap().modified().unwrap();
        ag02_transcript(root, input);
        std::fs::File::options()
            .write(true)
            .open(path)
            .unwrap()
            .set_times(std::fs::FileTimes::new().set_modified(time))
            .unwrap();
    }

    fn ag02_opts(dir: &Path, roots: &[&Path], refresh: bool) -> SummaryOptions {
        SummaryOptions {
            agent: Some(AgentKind::AntigravityCli),
            antigravity_cli_enabled: Some(true),
            source_plans: Some(
                roots
                    .iter()
                    .map(|root| SourcePlan {
                        agent: AgentKind::AntigravityCli,
                        root: root.to_path_buf(),
                        claude_mapping: None,
                    })
                    .collect(),
            ),
            ..opts(Some(dir.join("cache")), None, refresh)
        }
    }

    fn ag02_history_input(opts: &SummaryOptions) -> crate::bigint::BigUint {
        crate::history::HistoryDb::open(&history_file_path(opts).unwrap())
            .unwrap()
            .totals()
            .unwrap()
            .input
    }

    #[test]
    fn ag02_incremental_corrections_and_zero_retractions_keep_collection_coherent() {
        let dir = tmp_dir("ag02-rounds");
        let p = dir.join("p");
        let q = dir.join("q");
        let o = ag02_opts(&dir, &[&p, &q], false);
        ag02_transcript(&p, 100);
        assert!(collect_only(&o).unwrap().changed);
        assert_eq!(ag02_history_input(&o), 100u64);
        ag02_transcript(&q, 70);
        assert!(!collect_only(&o).unwrap().changed);
        assert_eq!(ag02_history_input(&o), 100u64);
        let pp = ag02_transcript(&p, 80);
        assert!(collect_only(&o).unwrap().changed);
        assert_eq!(ag02_history_input(&o), 80u64);
        let size = pp.metadata().unwrap().len();
        let mtime = pp.metadata().unwrap().modified().unwrap();
        ag02_replace_preserving_mtime(&p, 60);
        assert_eq!(pp.metadata().unwrap().len(), size);
        assert_eq!(pp.metadata().unwrap().modified().unwrap(), mtime);
        assert!(collect_only(&o).unwrap().changed);
        assert_eq!(ag02_history_input(&o), 70u64);
        ag02_transcript(&p, 0);
        assert!(!collect_only(&o).unwrap().changed);
        assert_eq!(ag02_history_input(&o), 70u64);

        ag02_transcript(&p, 80);
        assert!(collect_only(&o).unwrap().changed);
        ag02_transcript(&p, 0);
        assert!(
            collect_only(&o).unwrap().changed,
            "胜出观察退选后应重选代表"
        );
        assert_eq!(ag02_history_input(&o), 70u64);
        let cold = ag02_opts(&dir.join("cold"), &[&p, &q], false);
        collect_only(&cold).unwrap();
        assert_eq!(ag02_history_input(&cold), ag02_history_input(&o));

        let previous_generation = collect_only(&o).unwrap().generation;
        ag02_transcript(&q, 0);
        let empty = collect_only(&o).unwrap();
        assert!(empty.changed);
        assert!(empty.generation > previous_generation);
        assert_eq!(ag02_history_input(&o), 0u64);
        for refresh in [false, true] {
            let again = collect_only(&SummaryOptions {
                refresh,
                ..o.clone()
            })
            .unwrap();
            assert!(!again.changed);
            assert_eq!(again.generation, empty.generation);
        }
    }

    #[test]
    fn ag02_aba_content_recheck_does_not_publish_transient_positive_observations() {
        use crate::source::antigravity_cli::AntigravityCliSource;
        struct Transient {
            actual: AntigravityCliSource,
            bad_value: u64,
        }
        impl Source for Transient {
            fn agent(&self) -> AgentKind {
                self.actual.agent()
            }
            fn root(&self) -> &Path {
                self.actual.root()
            }
            fn discover_with_errors(&self) -> (Vec<PathBuf>, Vec<String>) {
                self.actual.discover_with_errors()
            }
            fn context_revision(&self) -> &str {
                self.actual.context_revision()
            }
            fn content_fingerprint(&self, path: &Path) -> Option<String> {
                self.actual.content_fingerprint(path)
            }
            fn parse_file(&self, path: &Path) -> crate::source::FileParse {
                ag02_replace_preserving_mtime(self.root(), self.bad_value);
                let parsed = self.actual.parse_file(path);
                ag02_replace_preserving_mtime(self.root(), 80);
                parsed
            }
        }
        let dir = tmp_dir("ag02-aba");
        let root = dir.join("p");
        ag02_transcript(&root, 80);
        let options = ag02_opts(&dir, &[&root], false);
        let before = collect_only(&options).unwrap();
        assert_eq!(ag02_history_input(&options), 80u64);
        for bad_value in [60, 0] {
            let outcome = collect_all_with_sources(
                vec![Box::new(Transient {
                    actual: AntigravityCliSource::new(root.clone()),
                    bad_value,
                })],
                &SummaryOptions {
                    refresh: true,
                    ..options.clone()
                },
                0,
            )
            .unwrap();
            assert!(!outcome.changed);
            assert_eq!(outcome.generation, before.generation);
            assert_eq!(ag02_history_input(&options), 80u64);
            assert!(!collect_only(&options).unwrap().changed);
        }
    }

    #[test]
    fn ag02_failed_zero_commit_leaves_the_previous_fingerprint_and_fact() {
        let dir = tmp_dir("ag02-atomic-zero");
        let root = dir.join("p");
        let path = ag02_transcript(&root, 80);
        let mut o = ag02_opts(&dir, &[&root], false);
        let before = collect_only(&o).unwrap();
        let db_path = history_file_path(&o).unwrap();
        let saved_fp = crate::history::HistoryDb::open(&db_path)
            .unwrap()
            .source_files()
            .unwrap()
            .pop()
            .unwrap()
            .fingerprint;
        {
            let raw = rusqlite::Connection::open(&db_path).unwrap();
            raw.execute_batch(
                "CREATE TRIGGER fail_stamp BEFORE UPDATE OF fingerprint ON source_files
                 WHEN OLD.fingerprint <> NEW.fingerprint BEGIN SELECT RAISE(ABORT, 'stamp blocked'); END;",
            ).unwrap();
        }
        let original = std::fs::read(&path).unwrap();
        let modified = path.metadata().unwrap().modified().unwrap();
        ag02_transcript(&root, 0);
        let error = collect_only(&o).unwrap_err();
        assert!(format!("{error:#}").contains("stamp blocked"));
        let reloaded = crate::history::HistoryDb::open(&db_path).unwrap();
        assert_eq!(reloaded.generation().unwrap(), before.generation);
        assert_eq!(reloaded.source_files().unwrap()[0].fingerprint, saved_fp);
        assert_eq!(reloaded.totals().unwrap().input, 80u64);
        drop(reloaded);
        {
            let raw = rusqlite::Connection::open(&db_path).unwrap();
            raw.execute_batch("DROP TRIGGER fail_stamp;").unwrap();
        }
        std::fs::write(&path, original).unwrap();
        std::fs::File::options()
            .write(true)
            .open(&path)
            .unwrap()
            .set_times(std::fs::FileTimes::new().set_modified(modified))
            .unwrap();
        assert!(!collect_only(&o).unwrap().changed);
        assert_eq!(ag02_history_input(&o), 80u64);

        std::fs::rename(&path, path.with_extension("saved")).unwrap();
        assert!(!collect_only(&o).unwrap().changed);
        assert_eq!(ag02_history_input(&o), 80u64);
        o.source_plans = Some(Vec::new());
        assert!(!collect_only(&o).unwrap().changed);
        assert_eq!(ag02_history_input(&o), 80u64);
    }

    #[cfg(windows)]
    #[test]
    fn ag03_workspace_revision_invalidates_recent_collection_and_freezes_the_query_key() {
        let dir = tmp_dir("ag03-mapping-refresh");
        let root = dir.join("source");
        ag02_transcript(&root, 80);
        let db = root.join("conversation_summaries.db");
        {
            let c = rusqlite::Connection::open(&db).unwrap();
            c.execute_batch(
                "CREATE TABLE conversation_summaries (
                    conversation_id TEXT PRIMARY KEY, workspace_uris TEXT, title TEXT
                );",
            )
            .unwrap();
        }
        let options = SummaryOptions {
            by: GroupBy::Project,
            ..ag02_opts(&dir, &[&root], false)
        };
        let before = crate::query::begin_query_with(&options, false).unwrap();
        let old = query_summary_from(&before).unwrap();
        assert_eq!(old.groups[0].key, crate::model::UNKNOWN_PROJECT);
        let change_mapping = |workspace: &str, title: &str| {
            let c = rusqlite::Connection::open(&db).unwrap();
            c.execute(
                "INSERT INTO conversation_summaries VALUES('synthetic',?1,?2)
                 ON CONFLICT(conversation_id) DO UPDATE SET workspace_uris=?1,title=?2",
                rusqlite::params![serde_json::json!([workspace]).to_string(), title],
            )
            .unwrap();
        };
        change_mapping("file:///C:/fixture/alpha", "one");
        let updated = crate::query::begin_query_with(&options, false).unwrap();
        let new = query_summary_from(&updated).unwrap();
        assert_eq!(new.groups[0].key, "C:/fixture/alpha");
        assert_ne!(updated.main_fingerprint, before.main_fingerprint);
        let history =
            crate::history::HistoryDb::open(&history_file_path(&options).unwrap()).unwrap();
        let files = history.source_files().unwrap();
        assert_eq!(files.len(), 1);
        let revision = files[0].context_revision.split('|').nth(1).unwrap();
        assert!(updated.main_fingerprint.contains(revision));

        // 无关摘要字段变化不应触发全根转写重解析。
        change_mapping("file:///C:/fixture/alpha", "two");
        let unchanged = crate::query::begin_query_with(&options, false).unwrap();
        assert_eq!(unchanged.main_fingerprint, updated.main_fingerprint);
        let still = history.source_files().unwrap();
        assert_eq!(still[0].last_success_utc, files[0].last_success_utc);
    }

    #[cfg(windows)]
    #[test]
    fn busy_workspace_index_keeps_usage_and_previously_confirmed_project() {
        let dir = tmp_dir("ag-workspace-sharing");
        let root = dir.join("source");
        let transcript = ag02_transcript(&root, 80);
        let db = root.join("conversation_summaries.db");
        {
            let c = rusqlite::Connection::open(&db).unwrap();
            c.execute_batch(
                "CREATE TABLE conversation_summaries (
                    conversation_id TEXT PRIMARY KEY, workspace_uris TEXT
                );
                INSERT INTO conversation_summaries VALUES
                    ('synthetic', '[\"file:///C:/fixture/known\"]');",
            )
            .unwrap();
        }
        let options = SummaryOptions {
            by: GroupBy::Project,
            ..ag02_opts(&dir, &[&root], false)
        };
        let before = summary(&options).unwrap();
        assert_eq!(before.totals.requests, 1);
        assert_eq!(before.groups[0].key, "C:/fixture/known");

        let new_step = serde_json::json!({
            "step_index": 2, "type": "PLANNER_RESPONSE", "source": "MODEL", "status": "DONE",
            "created_at": "2026-11-28T12:00:01Z", "model": "test-ag02",
            "input_tokens": 34, "output_tokens": 7,
        });
        let old_transcript = std::fs::read_to_string(&transcript).unwrap();
        std::fs::write(&transcript, format!("{old_transcript}{new_step}\n")).unwrap();

        let db_bytes = std::fs::read(&db).unwrap();
        let writer = std::fs::OpenOptions::new().write(true).open(&db).unwrap();
        let busy = summary(&options).unwrap();
        assert!(busy.warnings.iter().any(|warning| {
            warning.contains("本次未能更新项目归属，用量已统计")
        }));
        assert_eq!(busy.totals.requests, 2);
        assert_eq!(busy.totals.tokens.input, 114u64);
        assert_eq!(busy.totals.tokens.output, 7u64);
        let known = busy
            .groups
            .iter()
            .find(|g| g.key == "C:/fixture/known")
            .unwrap();
        assert_eq!(known.requests, 1);
        assert_eq!(known.tokens.input, 80u64);
        let unknown = busy
            .groups
            .iter()
            .find(|g| g.key == crate::model::UNKNOWN_PROJECT)
            .unwrap();
        assert_eq!(unknown.requests, 1);
        assert_eq!(unknown.tokens.input, 34u64);
        assert_eq!(unknown.tokens.output, 7u64);

        drop(writer);
        assert_eq!(std::fs::read(&db).unwrap(), db_bytes);
        assert!(!root.join("conversation_summaries.db-shm").exists());
        let recovered = summary(&options).unwrap();
        assert_eq!(recovered.totals.requests, 2);
        assert_eq!(recovered.totals.tokens, busy.totals.tokens);
        assert_eq!(recovered.groups[0].key, "C:/fixture/known");
        assert_eq!(recovered.groups[0].requests, 2);
        assert!(!recovered.warnings.iter().any(|warning| {
            warning.contains("本次未能更新项目归属，用量已统计")
        }));
    }

    #[cfg(windows)]
    #[test]
    fn recent_antigravity_query_uses_current_workspace_diagnostic_without_collecting() {
        if run_p2_test_in_child(
            "recent_antigravity_query_uses_current_workspace_diagnostic_without_collecting",
        ) {
            return;
        }
        let dir = tmp_dir("ag-recent-workspace-warning");
        let root = dir.join("source");
        ag02_transcript(&root, 80);
        let db = root.join("conversation_summaries.db");
        // An invalid image with a live writer must first report sharing, then
        // the bad format upon release, even though both mappings are unusable.
        std::fs::write(&db, b"not a SQLite workspace").unwrap();
        let open_writer = || std::fs::OpenOptions::new().write(true).open(&db).unwrap();
        let opts = ag02_opts(&dir, &[&root], false);
        let busy_reason = "本次未能更新项目归属，用量已统计";
        let format_reason = "工作区索引主库页格式无效";
        let check = |warning: &str, excluded: &str, collect: bool| {
            let view = crate::query::begin_query_with(&opts, collect).unwrap();
            let report = query_summary_from(&view).unwrap();
            assert_eq!(report.totals.requests, 1);
            assert_eq!(report.totals.tokens.input, 80u64);
            assert_eq!(
                report
                    .warnings
                    .iter()
                    .filter(|text| text.contains(warning))
                    .count(),
                1,
                "{:?}",
                report.warnings
            );
            assert!(
                !report.warnings.iter().any(|text| text.contains(excluded)),
                "{:?}",
                report.warnings
            );
            (view.main_fingerprint.clone(), view.generation)
        };
        let writer = open_writer();
        let prior = check(busy_reason, format_reason, true);
        let round = collect_rounds_for_tests(&opts);
        drop(writer);
        assert_eq!(check(format_reason, busy_reason, false), prior);
        assert_eq!(collect_rounds_for_tests(&opts), round);

        // Refresh the committed cache with the inverse starting reason.
        assert_eq!(check(format_reason, busy_reason, true), prior);
        let round = collect_rounds_for_tests(&opts);
        let writer = open_writer();
        assert_eq!(check(busy_reason, format_reason, false), prior);
        assert_eq!(collect_rounds_for_tests(&opts), round);
        drop(writer);
        assert!(!root.join("conversation_summaries.db-shm").exists());
    }

    /// 剥离时间戳与会话身份后序列化，用于三路径一致性比较。
    ///
    /// H04：`duplicates_dropped` 是**本轮解析**的产物（指纹命中时本轮没有
    /// 解析、自然没有可丢弃的重复行），不属于"查询数字"，比较前归零；
    /// 请求数 / 四桶 / 费用 / 分组 / 警告全部参与比较。
    fn normalize(r: &SummaryReport) -> String {
        let mut r = r.clone();
        r.generated_at = String::new();
        // SF04：query_id 是会话身份（每次查询必然不同），不参与数字一致性。
        r.query_id = String::new();
        for s in &mut r.sources {
            s.stats.duplicates_dropped = 0;
        }
        serde_json::to_string(&r).unwrap()
    }

    #[test]
    fn test_report_pipeline_both_agents() {
        let r = summary(&opts(None, None, false)).unwrap();
        assert_eq!(r.by, "day");
        assert_eq!(r.sources.len(), 2);
        // claude 4（含子代理）+ codex 5（v7：resp-1 强记录按 thread 独立入账）
        assert_eq!(r.totals.requests, 9);
        assert_eq!(r.groups.len(), 3); // 07-17、07-18、合计
        assert_eq!(r.groups[0].agents, ["claude-code", "codex"]);
        assert!(r.generated_at.contains('+'), "generated_at 带时区偏移");
        let v: serde_json::Value =
            serde_json::from_str(&serde_json::to_string(&r).unwrap()).unwrap();
        assert_eq!(v["sources"].as_array().unwrap().len(), 2);
    }

    #[test]
    fn test_report_pipeline_agent_filter() {
        let opts = SummaryOptions {
            workbuddy_enabled: Some(false),
            workbuddy_ai_enabled: Some(false),
            antigravity_cli_enabled: Some(false),
            agent: Some(AgentKind::ClaudeCode),
            claude_dir: Some(fixture("claude", "basic")),
            ..opts(None, None, false)
        };
        let r = summary(&opts).unwrap();
        assert_eq!(r.sources.len(), 1);
        assert_eq!(r.sources[0].agent, AgentKind::ClaudeCode);
        assert_eq!(r.totals.requests, 4, "H02：子代理用量并入，不再排除");
    }

    #[test]
    fn test_report_pipeline_missing_dir_warns() {
        let opts = SummaryOptions {
            workbuddy_enabled: Some(false),
            workbuddy_ai_enabled: Some(false),
            antigravity_cli_enabled: Some(false),
            agent: Some(AgentKind::Codex),
            codex_dir: Some(fixture("codex", "no-such-dir")),
            ..opts(None, None, false)
        };
        let r = summary(&opts).unwrap();
        assert_eq!(r.totals.requests, 0);
        assert_eq!(r.warnings.len(), 1);
        assert!(r.warnings[0].contains("不存在"));
    }

    #[test]
    fn test_report_cache_consistency() {
        // M4 核心验收：无缓存 / 缓存命中 / --refresh 三路径数字逐字段一致。
        let dir = tmp_dir("consistency");
        let cache_dir = Some(dir.clone());
        let cold = normalize(&summary(&opts(cache_dir.clone(), None, false)).unwrap());
        let warm = normalize(&summary(&opts(cache_dir.clone(), None, false)).unwrap());
        let refresh = normalize(&summary(&opts(cache_dir.clone(), None, true)).unwrap());
        assert_eq!(cold, warm, "缓存命中必须与首次全量一致");
        assert_eq!(cold, refresh, "--refresh 重建后必须一致");
        // 历史库确实有数据：来源登记 4 个文件（claude 2 + codex 2），
        // 用量事实为去重后的 9 条请求（v7：resp-1 强记录独立入账）。
        let info = cache_stats(Some(dir.clone())).unwrap();
        assert_eq!(info.files, 4); // claude 2 + codex 2
        assert_eq!(info.events, 9);
        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn test_report_cache_invalidation_on_change() {
        // 修改文件后（指纹变化）缓存必须失效重解析。
        let dir = tmp_dir("invalidate");
        let src_dir = dir.join("claude").join("proj-x");
        std::fs::create_dir_all(&src_dir).unwrap();
        let file = src_dir.join("s.jsonl");
        std::fs::write(
            &file,
            format!(
                "{}\n",
                r#"{"type":"assistant","timestamp":"2026-07-17T08:00:00.000Z","sessionId":"s1","message":{"id":"m1","model":"m","usage":{"input_tokens":1,"output_tokens":1,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}}}"#
            ),
        )
        .unwrap();
        let mk_opts = || SummaryOptions {
            workbuddy_enabled: Some(false),
            workbuddy_ai_enabled: Some(false),
            antigravity_cli_enabled: Some(false),
            agent: Some(AgentKind::ClaudeCode),
            claude_dir: Some(src_dir.clone()),
            cache_dir: Some(dir.join("cache")),
            pricing_index: Some(dir.join("pricing-index.json")),
            pricing_path: Some(dir.join("no-pricing.toml")),
            openrouter_path: Some(dir.join("no-snapshot.json")),
            modelsdev_path: Some(dir.join("no-modelsdev.json")),
            tz: Some("Asia/Shanghai".to_string()),
            ..Default::default()
        };
        let first = summary(&mk_opts()).unwrap();
        assert_eq!(first.totals.requests, 1);
        let second = summary(&mk_opts()).unwrap();
        assert_eq!(second.totals.requests, 1, "缓存命中路径数字不变");
        // 追加一行 → mtime 变化 → 失效重解析
        std::thread::sleep(std::time::Duration::from_millis(50));
        use std::io::Write as _;
        let mut f = std::fs::OpenOptions::new()
            .append(true)
            .open(&file)
            .unwrap();
        writeln!(
            f,
            r#"{{"type":"assistant","timestamp":"2026-07-17T09:00:00.000Z","sessionId":"s1","message":{{"id":"m2","model":"m","usage":{{"input_tokens":5,"output_tokens":5,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}}}}}}"#
        )
        .unwrap();
        drop(f);
        let third = summary(&mk_opts()).unwrap();
        assert_eq!(third.totals.requests, 2, "指纹变化后必须重解析");
        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn test_corrupt_history_db_is_reported_not_silently_replaced() {
        // H04/不变量 7：历史库是事实源——损坏时**明确报错**，不得静默改用
        // "现存日志的临时扫描"代替完整历史（旧实现把坏缓存降级为全量扫描，
        // 那对缓存成立，对持久事实不成立）。
        let dir = tmp_dir("corrupt-history");
        std::fs::write(dir.join("history.db"), b"this is not a sqlite database").unwrap();
        let err = summary(&opts(Some(dir.clone()), None, false))
            .unwrap_err()
            .to_string();
        assert!(err.contains("历史库") || err.contains("迁移"), "{err}");
        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn test_report_pricing_external_override() {
        // 外置价格覆盖内置：sonnet-4-5 内置 3/15/3.75/0.3，外置改 99/99/0/0。
        let dir = tmp_dir("pricing");
        let pricing = dir.join("pricing.toml");
        std::fs::write(
            &pricing,
            r#"
[[model]]
prefix = "claude-sonnet-4-5"
input = 99.0
output = 99.0
cache_write = 0.0
cache_read = 0.0

[[model]]
prefix = "gpt-5.6"
input = 4.0
output = 20.0
cache_write = 5.0
cache_read = 0.4
"#,
        )
        .unwrap();
        let o = opts(Some(dir.join("cache")), Some(pricing), false);
        let r = summary(&o).unwrap();
        // 07-17 组：sonnet-4-5 input 1000 / output 200 / cw 5000 / cr 10000，
        // 外置价后费用 = (1000*99 + 200*99) / 1M；另有 codex gpt-5.6-sol 5330/1M
        //（B1 桶语义 + 外置 gpt-5.6 价：750*4 + 100*20 + 50*5.0 + 200*0.4）。
        let expected: Decimal = "0.12413".parse().unwrap();
        assert!(r.groups[0].cost_usd == expected);
        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn test_apply_time_filter_range() {
        let tz = jiff::tz::TimeZone::get("Asia/Shanghai").unwrap();
        // SF05：as_of 由调用方冻结注入；取测试固定时刻（上海 2026-08-02 正午）。
        let as_of = jiff::Zoned::now().with_time_zone(tz.clone());
        let as_of = as_of
            .with()
            .date("2026-08-02".parse().unwrap())
            .time("12:00:00".parse().unwrap())
            .build()
            .unwrap();
        let mk = |ts: &str| UsageEvent {
            ts: ts.parse().unwrap(),
            agent: AgentKind::ClaudeCode,
            model: "m".into(),
            session_id: "s".into(),
            project: "p".into(),
            session_initial_cwd: None,
            event_cwd: None,
            record_id: String::new(),
            claude_copy: None,
            codex_response: None,
            codex_legacy_origin: None,
            line: 0,
            source_path: String::new(),
            input_tokens: 1,
            output_tokens: 1,
            cache_write_tokens: 0,
            cache_read_tokens: 0,
            cache_write_5m: 0,
            cache_write_1h: 0,
            cache_write_split_known: false,
        };
        let events = vec![
            mk("2026-08-01T10:00:00Z"),
            mk("2026-08-02T12:00:00Z"),
            mk("2026-08-13T23:00:00Z"),
        ];
        let hermetic = opts(Some(tmp_dir("range-filter")), None, false);
        let opts = |from: Option<String>, to: Option<String>| SummaryOptions {
            from,
            to,
            tz: Some("Asia/Shanghai".to_string()),
            ..hermetic.clone()
        };
        // 闭区间含端点（上海时区：08-01T10:00Z = 当日 18:00）
        let r = apply_time_filter(
            events.clone(),
            &opts(Some("2026-08-01".into()), Some("2026-08-01".into())),
            &tz,
            &as_of,
        )
        .unwrap();
        assert_eq!(r.len(), 1);
        // 只给 from / 只给 to
        assert_eq!(
            apply_time_filter(
                events.clone(),
                &opts(Some("2026-08-02".into()), None),
                &tz,
                &as_of
            )
            .unwrap()
            .len(),
            2
        );
        assert_eq!(
            apply_time_filter(
                events.clone(),
                &opts(None, Some("2026-08-01".into())),
                &tz,
                &as_of
            )
            .unwrap()
            .len(),
            1
        );
        // from > to 报错；days 互斥报错；非法日期报错
        assert!(
            apply_time_filter(
                events.clone(),
                &opts(Some("2026-08-13".into()), Some("2026-08-01".into())),
                &tz,
                &as_of
            )
            .is_err()
        );
        let both = SummaryOptions {
            workbuddy_enabled: Some(false),
            workbuddy_ai_enabled: Some(false),
            antigravity_cli_enabled: Some(false),
            days: Some(7),
            from: Some("2026-08-01".into()),
            ..opts(None, None)
        };
        assert!(apply_time_filter(events.clone(), &both, &tz, &as_of).is_err());
        let bad = opts(Some("2026/08/01".into()), None);
        assert!(apply_time_filter(events.clone(), &bad, &tz, &as_of).is_err());
    }

    #[test]
    fn test_report_tz_resolution() {
        // 缺省 = Asia/Shanghai；显式 UTC 改变解析标识；非法名 = 参数错误。
        let hermetic = tmp_dir("tz");
        let base = SummaryOptions {
            workbuddy_enabled: Some(false),
            workbuddy_ai_enabled: Some(false),
            antigravity_cli_enabled: Some(false),
            by: GroupBy::Day,
            claude_dir: Some(fixture("claude", "basic")),
            codex_dir: Some(fixture("codex", "basic")),
            cache_dir: Some(hermetic.join("cache")),
            pricing_index: Some(hermetic.join("pricing-index.json")),
            pricing_path: Some(hermetic.join("no-pricing.toml")),
            openrouter_path: Some(PathBuf::from("Z:/no-such/openrouter-snapshot.json")),
            modelsdev_path: Some(PathBuf::from("Z:/no-such/modelsdev-snapshot.json")),
            tz: Some("Asia/Shanghai".to_string()),
            ..Default::default()
        };
        let sh = summary(&SummaryOptions {
            workbuddy_enabled: Some(false),
            workbuddy_ai_enabled: Some(false),
            antigravity_cli_enabled: Some(false),
            tz: Some("Asia/Shanghai".into()),
            ..base.clone()
        })
        .unwrap();
        assert_eq!(sh.timezone, "Asia/Shanghai");
        assert_eq!(sh.groups[0].key, "2026-07-17");

        let utc = summary(&SummaryOptions {
            workbuddy_enabled: Some(false),
            workbuddy_ai_enabled: Some(false),
            antigravity_cli_enabled: Some(false),
            tz: Some("UTC".into()),
            ..base.clone()
        })
        .unwrap();
        assert_eq!(utc.timezone, "UTC");

        let local = summary(&SummaryOptions {
            workbuddy_enabled: Some(false),
            workbuddy_ai_enabled: Some(false),
            antigravity_cli_enabled: Some(false),
            tz: Some("local".into()),
            ..base.clone()
        })
        .unwrap();
        assert!(!local.timezone.is_empty());

        let bad = summary(&SummaryOptions {
            workbuddy_enabled: Some(false),
            workbuddy_ai_enabled: Some(false),
            antigravity_cli_enabled: Some(false),
            tz: Some("Mars/Olympus".into()),
            ..base
        });
        assert!(bad.is_err(), "非法时区应为参数错误");
    }

    #[test]
    fn test_list_events_filters() {
        let hermetic = tmp_dir("list-events");
        let base = SummaryOptions {
            workbuddy_enabled: Some(false),
            workbuddy_ai_enabled: Some(false),
            antigravity_cli_enabled: Some(false),
            claude_dir: Some(fixture("claude", "basic")),
            codex_dir: Some(fixture("codex", "basic")),
            cache_dir: Some(hermetic.join("cache")),
            pricing_index: Some(hermetic.join("pricing-index.json")),
            pricing_path: Some(hermetic.join("no-pricing.toml")),
            openrouter_path: Some(PathBuf::from("Z:/no-such/openrouter-snapshot.json")),
            // 钉住不存在的 models.dev 快照，测试不依赖真实 ~/.tokenscope 状态
            modelsdev_path: Some(PathBuf::from("Z:/no-such/modelsdev-snapshot.json")),
            tz: Some("Asia/Shanghai".to_string()),
            ..Default::default()
        };
        // 全量：去重后 9 行（与汇总 requests 一致；v7 起旧 fixture 的
        // resp-1 强记录按 thread_id 独立入账，不再与 count 合并），按时间倒序
        let (all_ok, list) = {
            let l = list_events(&base, &EventFilter::default()).unwrap();
            (l.total == 9, l)
        };
        assert!(all_ok, "total={}", list.total);
        assert_eq!(list.rows.len(), 9);
        assert_eq!(list.warnings.len(), 0);
        let tss: Vec<&str> = list.rows.iter().map(|r| r.ts.as_str()).collect();
        let mut sorted = tss.clone();
        sorted.sort();
        sorted.reverse();
        assert_eq!(tss, sorted, "必须按时间倒序");

        // 模型过滤：gpt-5.6-sol 2 行 + resp-1（thread 继承 fixture 会话模型）
        // = 3 行
        let l = list_events(
            &base,
            &EventFilter {
                model: Some("gpt-5.6-sol".into()),
                ..Default::default()
            },
        )
        .unwrap();
        assert_eq!(l.total, 3);
        assert!(l.rows.iter().all(|r| r.model == "gpt-5.6-sol"));

        // 项目过滤（A04：项目身份 = 归一化 cwd）：codex e3 所在 beta 项目 1 行
        let l = list_events(
            &base,
            &EventFilter {
                project: Some("C:/work/beta".into()),
                ..Default::default()
            },
        )
        .unwrap();
        assert_eq!(l.total, 1);

        // 日过滤：2026-07-17（本地日）= claude msg-1 + codex e1 = 2 行
        let l = list_events(
            &base,
            &EventFilter {
                day: Some("2026-07-17".into()),
                ..Default::default()
            },
        )
        .unwrap();
        assert_eq!(l.total, 2);

        // limit 截断与 total 语义
        let l = list_events(
            &base,
            &EventFilter {
                limit: Some(3),
                ..Default::default()
            },
        )
        .unwrap();
        assert_eq!(l.rows.len(), 3);
        assert_eq!(l.total, 9);

        // Task 1：该测试无任何定价来源 → 全部行 cost=None（unknown 语义）。
        let unknown: Vec<&EventRow> = list.rows.iter().filter(|r| r.cost_usd.is_none()).collect();
        assert_eq!(unknown.len(), list.rows.len(), "无来源时全部未知");
    }

    #[test]
    fn test_list_events_dedupe_consistent_with_summary() {
        // 明细与汇总同源：total（过滤后）== 汇总同过滤的 requests。
        let hermetic = tmp_dir("dedupe-consistent");
        let base = SummaryOptions {
            workbuddy_enabled: Some(false),
            workbuddy_ai_enabled: Some(false),
            antigravity_cli_enabled: Some(false),
            claude_dir: Some(fixture("claude", "basic")),
            codex_dir: Some(fixture("codex", "basic")),
            cache_dir: Some(hermetic.join("cache")),
            pricing_index: Some(hermetic.join("pricing-index.json")),
            pricing_path: Some(hermetic.join("no-pricing.toml")),
            openrouter_path: Some(PathBuf::from("Z:/no-such/openrouter-snapshot.json")),
            modelsdev_path: Some(PathBuf::from("Z:/no-such/modelsdev-snapshot.json")),
            tz: Some("Asia/Shanghai".to_string()),
            ..Default::default()
        };
        let l = list_events(&base, &EventFilter::default()).unwrap();
        let s = summary(&base).unwrap();
        assert_eq!(l.total as u64, s.totals.requests);
    }

    #[test]
    fn test_report_modelsdev_layer() {
        // models.dev 层兜住 openrouter 缺的 doubao；快照缺失时回内置/unknown。
        let dir = tmp_dir("modelsdev");
        let snapshot = dir.join("pricing-modelsdev.json");
        std::fs::write(
            &snapshot,
            r#"{"v":2,"synced_at":"t","entries":[
                {"id":"volcengine/doubao-seed-2-0-pro-260215","name":"Doubao Pro",
                 "input":0.47,"output":2.37,"cache_read":0.09,"cache_write":0.0},
                {"id":"tencent/hy3:free","name":"HY3 free",
                 "input":0,"output":0,"cache_read":0,"cache_write":0},
                {"id":"anthropic/claude-sonnet-4-5","name":"Sonnet",
                 "input":3.0,"output":15.0,"cache_read":0.3,"cache_write":3.75},
                {"id":"openai/gpt-5.6","name":"GPT-5.6",
                 "input":4.0,"output":20.0,"cache_read":0.4,"cache_write":5.0},
                {"id":"openai/gpt-5.5","name":"GPT-5.5",
                 "input":5.0,"output":30.0,"cache_read":0.5,"cache_write":0.0},
                {"id":"openai/gpt-5.4","name":"GPT-5.4",
                 "input":2.5,"output":15.0,"cache_read":0.25,"cache_write":0.0}
            ]}"#,
        )
        .unwrap();
        let base = SummaryOptions {
            workbuddy_enabled: Some(false),
            workbuddy_ai_enabled: Some(false),
            antigravity_cli_enabled: Some(false),
            claude_dir: Some(fixture("claude", "basic")),
            codex_dir: Some(fixture("codex", "basic")),
            cache_dir: Some(dir.join("cache")),
            pricing_index: Some(dir.join("pricing-index.json")),
            pricing_path: Some(dir.join("no-pricing.toml")),
            openrouter_path: Some(PathBuf::from("Z:/no-such/openrouter-snapshot.json")),
            modelsdev_path: Some(snapshot),
            tz: Some("Asia/Shanghai".to_string()),
            ..Default::default()
        };
        let r = summary(&base).unwrap();
        assert!(
            r.totals.unknown_tokens.total() == 0,
            "doubao 经 models.dev 层入价: {r:?}"
        );
        std::fs::remove_dir_all(&dir).ok();
    }

    /// H07：保留字节记账必须覆盖**会话实际保留的数据**——采集元数据（逐源统计、
    /// 诊断字符串、价格表）与查询侧的行索引；事件本体不再随会话常驻（汇总走
    /// 流式读取，只有明细分页才懒物化），因此这里按这两部分断言。
    #[test]
    fn retained_bytes_cover_session_metadata_and_row_index() {
        let meta_only = |warnings: Vec<String>| CollectionSnapshot {
            generation: 0,
            retry_required: false,
            changed: false,
            sources: Vec::new(),
            warnings: warnings
                .into_iter()
                .map(CollectionWarning::global)
                .collect(),
            pricing: Arc::new(Pricing::default()),
            pricing_revision: String::new(),
        };
        let base = collection_retained_bytes(&meta_only(Vec::new())).unwrap();
        let with_warning =
            collection_retained_bytes(&meta_only(vec!["诊断字符串".repeat(200)])).unwrap();
        assert!(
            with_warning > base,
            "采集诊断必须计入保留字节：{with_warning} vs {base}"
        );

        // 行索引（事件主键 + 时间戳 + 记录标识 + seq）单独计入：
        // 会话保留的行索引越多，记账越大——预算因此仍能约束分页会话。
        let rows: Vec<crate::query::SnapshotRow> = (0..1000)
            .map(|i| crate::query::SnapshotRow {
                event_id: i,
                index: i as usize,
                seq: 0,
                ts: "2026-09-15T08:00:00Z".parse().unwrap(),
                record_id: format!("r{i}"),
            })
            .collect();
        let row_bytes = retained::vec_bytes(&rows).unwrap();
        assert!(
            row_bytes >= 1000 * std::mem::size_of::<crate::query::SnapshotRow>(),
            "行索引必须计入保留字节：{row_bytes}"
        );
    }

    #[test]
    fn test_parallel_queries_single_collection() {
        // D1：同参并发查询合并为一次采集（generation 相同 = 同一份快照）。
        let dir = tmp_dir("single-flight");
        let opts = opts(Some(dir.join("cache")), None, false);
        TEST_COLLECT_DELAY_MS.store(300, Ordering::Relaxed);
        let barrier = std::sync::Arc::new(std::sync::Barrier::new(2));
        let handles: Vec<_> = (0..2)
            .map(|_| {
                let b = barrier.clone();
                let o = opts.clone();
                std::thread::spawn(move || {
                    b.wait();
                    crate::query::begin_query(&o).unwrap()
                })
            })
            .collect();
        let results: Vec<_> = handles.into_iter().map(|h| h.join().unwrap()).collect();
        TEST_COLLECT_DELAY_MS.store(0, Ordering::Relaxed);
        assert_eq!(
            results[0].generation, results[1].generation,
            "并发同参必须复用同一采集快照"
        );
        assert_eq!(results[0].rows.len(), results[1].rows.len());
        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn test_events_pagination_parity() {
        // D1：稳定游标翻页不重不漏，且 total 恒为过滤后全量。
        let hermetic = tmp_dir("pagination");
        let base = SummaryOptions {
            workbuddy_enabled: Some(false),
            workbuddy_ai_enabled: Some(false),
            antigravity_cli_enabled: Some(false),
            claude_dir: Some(fixture("claude", "basic")),
            codex_dir: Some(fixture("codex", "basic")),
            cache_dir: Some(hermetic.join("cache")),
            pricing_index: Some(hermetic.join("idx.json")),
            pricing_path: Some(hermetic.join("no-pricing.toml")),
            openrouter_path: Some(PathBuf::from("Z:/no-such/openrouter-snapshot.json")),
            modelsdev_path: Some(PathBuf::from("Z:/no-such/modelsdev-snapshot.json")),
            tz: Some("Asia/Shanghai".to_string()),
            ..Default::default()
        };
        // SF04：全量与分页取自同一查询会话（游标携带该会话 query_id）。
        let snap = crate::query::begin_query(&base).unwrap();
        let full = query_events_from(&snap, &EventFilter::default()).unwrap();
        assert_eq!(full.rows.len(), 9);
        let mut pages: Vec<Vec<String>> = Vec::new();
        let mut seen = 0usize;
        let mut cursor: Option<String> = None;
        loop {
            let f = EventFilter {
                limit: Some(3),
                before: cursor.clone(),
                ..Default::default()
            };
            let page = query_events_from(&snap, &f).unwrap();
            assert_eq!(page.total, 9, "total 恒为过滤后全量");
            if page.rows.is_empty() {
                break;
            }
            assert!(page.rows.len() <= 3);
            pages.push(page.rows.iter().map(|r| r.cursor.clone()).collect());
            seen += page.rows.len();
            let last = page.rows.last().unwrap();
            cursor = Some(last.cursor.clone());
        }
        assert_eq!(seen, 9, "翻页覆盖全量");
        let flat: Vec<String> = pages.into_iter().flatten().collect();
        let expect: Vec<String> = full.rows.iter().map(|r| r.cursor.clone()).collect();
        assert_eq!(flat, expect);
        std::fs::remove_dir_all(&hermetic).ok();
    }

    #[test]
    fn test_event_gpt54_complete_candidate_wins() {
        // 计划 Task 6 Step 1（gpt-5.4 类真实场景）：三个同末段渠道候选——
        // zenmux 贵但缺 cache_read、cortecs 完整、openai 完整且缓存读免费。
        // 带 cache_read token 的请求必须选中完整候选中最高者（cortecs? 由
        // 请求条件决定），被排除的不完整候选随 breakdown 披露。
        let dir = tmp_dir("event-gpt54");
        let proj = dir.join("proj-g54");
        std::fs::create_dir_all(&proj).unwrap();
        std::fs::write(
            proj.join("sess-g54.jsonl"),
            concat!(
                r#"{"type":"assistant","timestamp":"2026-01-05T15:00:00.000Z","sessionId":"s-g54","isSidechain":false,"message":{"id":"msg-1","model":"gpt-5.4","usage":{"input_tokens":100000,"output_tokens":50000,"cache_creation_input_tokens":0,"cache_read_input_tokens":300000}}}"#,
                "
",
            ),
        )
        .unwrap();
        let md = dir.join("pricing-modelsdev.json");
        std::fs::write(
            &md,
            r#"{"v":3,"synced_at":"2026-01-05T00:00:00Z","entries":[
                {"id":"zenmux/gpt-5.4","name":null,"input":4.0,"output":20.0},
                {"id":"cortecs/gpt-5.4","name":null,"input":3.0,"output":18.0,"cache_read":0.3},
                {"id":"openai/gpt-5.4","name":null,"input":2.5,"output":15.0,"cache_read":0.25}
            ]}"#,
        )
        .unwrap();
        let cache = dir.join("cache");
        let opts = SummaryOptions {
            workbuddy_enabled: Some(false),
            workbuddy_ai_enabled: Some(false),
            antigravity_cli_enabled: Some(false),
            by: GroupBy::Day,
            claude_dir: Some(dir.clone()),
            codex_dir: Some(PathBuf::from("Z:/no-such-codex")),
            cache_dir: Some(cache.clone()),
            pricing_index: Some(cache.join("pricing-index.json")),
            pricing_path: Some(dir.join("no-pricing.toml")),
            openrouter_path: Some(PathBuf::from("Z:/no-such/or.json")),
            modelsdev_path: Some(md),
            tz: Some("UTC".to_string()),
            refresh: true,
            ..Default::default()
        };
        let list = list_events(&opts, &EventFilter::default()).unwrap();
        assert_eq!(list.rows.len(), 1);
        let row = &list.rows[0];
        let bd = row.cost_breakdown.as_ref().expect("gpt-5.4 必须有明细");
        // 完整候选：cortecs (0.3+0.9+0.09 = 1.29) 与 openai (0.25+0.75+0.075
        // = 1.075) → cortecs 最高；zenmux（缺 cache_read，partial 1.4）被排除。
        assert_eq!(bd.matched.channel.as_deref(), Some("cortecs"));
        assert_eq!(bd.matched.reason, "highest_complete_cost");
        assert!(bd.complete, "完整候选胜出 → 无 unknown");
        assert_eq!(bd.unknown.cache_read, 0);
        assert!(bd.cost_usd == "1.29".parse::<Decimal>().unwrap());
        assert!(row.cost_usd.clone().unwrap() == bd.cost_usd);
        assert_eq!(bd.matched.incomplete_candidates_excluded, 1);
        let warn = bd
            .excluded_candidate_warning
            .as_deref()
            .expect("排除的不完整候选必须披露");
        assert!(warn.contains("zenmux/gpt-5.4"), "{warn}");
        // 明细行：cache_read 单价来自 cortecs 0.3。
        let cr = bd
            .lines
            .iter()
            .find(|l| l.kind == crate::pricing::CostLineKind::CacheRead)
            .unwrap();
        assert_eq!(
            (cr.tokens, cr.unit_price.clone()),
            (300_000, Some("0.3".parse::<Decimal>().unwrap()))
        );
        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn test_event_cost_breakdown() {
        // Task 6：请求级费用明细——低档/高档各一条，breakdown 与 cost_usd
        // 同源；部分缺价以未计价行呈现，不被当 0。
        let dir = tmp_dir("event-breakdown");
        let proj = dir.join("proj-bd");
        std::fs::create_dir_all(&proj).unwrap();
        std::fs::write(
            proj.join("sess-bd.jsonl"),
            concat!(
                // 高档：prompt = 272001 + 0 + 5000 = 277001 ≥ 272001；
                // 高档段缺 cache_read 价 → cr=5000 未计价。
                r#"{"type":"assistant","timestamp":"2026-01-05T15:00:00.000Z","sessionId":"s-bd","isSidechain":false,"message":{"id":"msg-hi","model":"bd-model","usage":{"input_tokens":272001,"output_tokens":1000,"cache_creation_input_tokens":0,"cache_read_input_tokens":5000}}}"#,
                "\n",
                // 低档：prompt = 130000 → 基础价，四项俱全。
                r#"{"type":"assistant","timestamp":"2026-01-05T13:00:00.000Z","sessionId":"s-bd","isSidechain":false,"message":{"id":"msg-lo","model":"bd-model","usage":{"input_tokens":100000,"output_tokens":50000,"cache_creation_input_tokens":10000,"cache_read_input_tokens":20000}}}"#,
                "\n",
            ),
        )
        .unwrap();
        let toml = dir.join("pricing.toml");
        std::fs::write(
            &toml,
            r#"[[model]]
prefix = "bd-model"
input = 4.0
output = 20.0
cache_write = 5.0
# cache_read 故意缺省：基础与高档的缓存读都未计价（未知 ≠ 0）

[[model.segment]]
label = ">272K"
min_tokens = 272001
input = 8.0
output = 30.0
cache_write = 10.0
"#,
        )
        .unwrap();
        let cache = dir.join("cache");
        let opts = SummaryOptions {
            workbuddy_enabled: Some(false),
            workbuddy_ai_enabled: Some(false),
            antigravity_cli_enabled: Some(false),
            by: GroupBy::Day,
            claude_dir: Some(dir.clone()),
            codex_dir: Some(PathBuf::from("Z:/no-such-codex")),
            cache_dir: Some(cache.clone()),
            pricing_index: Some(cache.join("pricing-index.json")),
            pricing_path: Some(toml),
            openrouter_path: Some(PathBuf::from("Z:/no-such/or.json")),
            modelsdev_path: Some(PathBuf::from("Z:/no-such/md.json")),
            tz: Some("UTC".to_string()),
            refresh: true,
            ..Default::default()
        };
        let filter = EventFilter::default();
        let list = list_events(&opts, &filter).unwrap();
        assert_eq!(list.rows.len(), 2);
        // ts 降序：高档（15:00）在前，低档（13:00）在后。
        let hi = &list.rows[0];
        let lo = &list.rows[1];
        let bd = hi.cost_breakdown.as_ref().expect("高档请求必须有明细");
        assert_eq!(hi.model, "bd-model");
        assert_eq!(bd.matched.raw_key, "bd-model");
        assert_eq!(bd.matched.source, "external");
        assert_eq!(bd.matched.match_mode, crate::pricing::MatchMode::Full);
        assert_eq!(bd.basis, Some(crate::pricing::PricingBasis::PromptTokens));
        assert_eq!(
            bd.basis_value, 277_001,
            "basis = input + cache_write + cache_read"
        );
        assert_eq!(bd.segment_label.as_deref(), Some(">272K"));
        assert_eq!(bd.lines.len(), 4);
        let line = |k| bd.lines.iter().find(|l| l.kind == k).unwrap();
        use crate::pricing::CostLineKind;
        let li = line(CostLineKind::Input);
        assert_eq!(
            (li.tokens, li.unit_price.clone(), li.priced),
            (272_001, Some("8.0".parse::<Decimal>().unwrap()), true)
        );
        assert!(li.subtotal == "2.176008".parse::<Decimal>().unwrap());
        let lo_line = line(CostLineKind::Output);
        assert_eq!(
            (lo_line.tokens, lo_line.unit_price.clone()),
            (1_000, Some("30.0".parse::<Decimal>().unwrap()))
        );
        let lcr = line(CostLineKind::CacheRead);
        assert_eq!(
            (lcr.tokens, lcr.unit_price.clone(), lcr.priced),
            (5_000, None, false),
            "高档缺缓存读价 → 未计价行"
        );
        assert!(!bd.complete);
        assert_eq!(bd.unknown.cache_read, 5_000);
        // breakdown 总价 == 行 cost_usd（同一次估算，不重算）。
        assert!(bd.cost_usd == hi.cost_usd.clone().unwrap());
        // 低档：无分段命中 → 基础价；缓存读缺价 → 部分计价（unknown 可解释）。
        let bdl = lo.cost_breakdown.as_ref().expect("低档请求必须有明细");
        assert_eq!(bdl.segment_label, None);
        assert_eq!(bdl.basis_value, 130_000);
        assert!(!bdl.complete);
        assert_eq!(bdl.unknown.cache_read, 20_000);
        let lil = bdl
            .lines
            .iter()
            .find(|l| l.kind == CostLineKind::Input)
            .unwrap();
        assert_eq!(
            (lil.tokens, lil.unit_price.clone()),
            (100_000, Some("4.0".parse::<Decimal>().unwrap()))
        );
        let lcl = bdl
            .lines
            .iter()
            .find(|l| l.kind == CostLineKind::CacheRead)
            .unwrap();
        assert_eq!(
            (lcl.tokens, lcl.unit_price.clone(), lcl.priced),
            (20_000, None, false)
        );
        assert!(bdl.cost_usd == lo.cost_usd.clone().unwrap());
        // breakdown 可序列化（tooltip 载体）且不泄露内部结构。
        let json = serde_json::to_string(&hi).unwrap();
        assert!(json.contains("\"cost_breakdown\""));
        assert!(json.contains("\"match_mode\":\"full\""));
        assert!(json.contains("\"schedule_label\":null"));
        assert!(!json.contains("Entry"), "不得泄露 Rust 内部类型");
        // 不变量 7：聚合总价 == 逐请求明细求和（同一 estimate 的两种视图）。
        let report = summary(&opts).unwrap();
        let row_sum = list
            .rows
            .iter()
            .filter_map(|r| r.cost_usd.as_ref())
            .fold(Decimal::ZERO, |sum, cost| sum.checked_add(cost).unwrap());
        assert!(
            report.totals.cost_usd == row_sum,
            "聚合 {} != 明细求和 {}",
            report.totals.cost_usd,
            row_sum
        );
        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn n18_event_rows_carry_split_and_summary_matches_per_request() {
        // N18：真实 JSONL 的 5m/1h 分项贯通到明细行与逐请求费用；
        // 汇总总价 == 逐请求求和，总量口径不变（分项不重复计入）。
        let dir = tmp_dir("n18-event-split");
        let proj = dir.join("proj-n18");
        std::fs::create_dir_all(&proj).unwrap();
        std::fs::write(
            proj.join("sess-n18.jsonl"),
            concat!(
                // 5m 1M + 1h 1M：两档合计 $9.75（$3.75 + $6.0）。
                r#"{"type":"assistant","timestamp":"2026-01-05T15:00:00.000Z","sessionId":"s-n18","isSidechain":false,"message":{"id":"msg-both","model":"n18-model","usage":{"input_tokens":0,"output_tokens":0,"cache_creation_input_tokens":2000000,"cache_read_input_tokens":0,"cache_creation":{"ephemeral_5m_input_tokens":1000000,"ephemeral_1h_input_tokens":1000000}}}}"#,
                "
",
                // 旧日志形态：只有写总量、无分项 → 估算（complete=false）。
                r#"{"type":"assistant","timestamp":"2026-01-05T13:00:00.000Z","sessionId":"s-n18","isSidechain":false,"message":{"id":"msg-old","model":"n18-model","usage":{"input_tokens":0,"output_tokens":0,"cache_creation_input_tokens":1000000,"cache_read_input_tokens":0}}}"#,
                "
",
            ),
        )
        .unwrap();
        let toml = dir.join("pricing.toml");
        std::fs::write(
            &toml,
            r#"[[model]]
prefix = "n18-model"
input = 3.0
output = 15.0
cache_write = 3.75
cache_write_5m = 3.75
cache_write_1h = 6.0
"#,
        )
        .unwrap();
        let cache = dir.join("cache");
        let opts = SummaryOptions {
            workbuddy_enabled: Some(false),
            workbuddy_ai_enabled: Some(false),
            antigravity_cli_enabled: Some(false),
            by: GroupBy::Day,
            claude_dir: Some(dir.clone()),
            codex_dir: Some(PathBuf::from("Z:/no-such-codex")),
            cache_dir: Some(cache.clone()),
            pricing_index: Some(cache.join("pricing-index.json")),
            pricing_path: Some(toml),
            openrouter_path: Some(PathBuf::from("Z:/no-such/or.json")),
            modelsdev_path: Some(PathBuf::from("Z:/no-such/md.json")),
            tz: Some("UTC".to_string()),
            refresh: true,
            ..Default::default()
        };
        let filter = EventFilter::default();
        let list = list_events(&opts, &filter).unwrap();
        assert_eq!(list.rows.len(), 2);
        let both = &list.rows[0];
        let old = &list.rows[1];
        // 分项行：两档明细行替换合并行；行级分项字段随可信分档给出。
        assert_eq!(both.cache_write, 2_000_000);
        assert_eq!(both.cache_write_5m, Some(BigUint::from(1_000_000u64)));
        assert_eq!(both.cache_write_1h, Some(BigUint::from(1_000_000u64)));
        let bd = both.cost_breakdown.as_ref().unwrap();
        use crate::pricing::CostLineKind;
        let w5 = bd
            .lines
            .iter()
            .find(|l| l.kind == CostLineKind::CacheWrite5m)
            .unwrap();
        let w1 = bd
            .lines
            .iter()
            .find(|l| l.kind == CostLineKind::CacheWrite1h)
            .unwrap();
        assert!(w5.subtotal == "3.75".parse::<Decimal>().unwrap());
        assert!(w1.subtotal == "6.0".parse::<Decimal>().unwrap());
        assert!(bd.cost_usd == "9.75".parse::<Decimal>().unwrap());
        assert!(bd.complete);
        assert!(!bd.cache_write_split_estimated);
        // 旧日志行：分项未知 → 估算标示，行级分项字段缺省。
        assert_eq!(old.cache_write, 1_000_000);
        assert_eq!(old.cache_write_5m, None);
        assert_eq!(old.cache_write_1h, None);
        let bdo = old.cost_breakdown.as_ref().unwrap();
        assert!(!bdo.complete, "估算不得显示为完整精确费用");
        assert!(bdo.cache_write_split_estimated);
        assert!(bdo.cost_usd == "3.75".parse::<Decimal>().unwrap());
        // 不变量 7：聚合总价 == 逐请求求和（9.75 + 3.75）。
        let report = summary(&opts).unwrap();
        let row_sum = list
            .rows
            .iter()
            .filter_map(|r| r.cost_usd.as_ref())
            .fold(Decimal::ZERO, |sum, cost| sum.checked_add(cost).unwrap());
        assert!(
            report.totals.cost_usd == row_sum,
            "聚合 {} != 明细求和 {}",
            report.totals.cost_usd,
            row_sum
        );
        // 汇总总量：两事件写总量 3M（分项不重复计入）。
        assert_eq!(report.totals.tokens.cache_write, 3_000_000);
        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn test_event_pricing_uses_event_timestamp() {
        // Task 4A：费用估算使用历史事件时间与规则时区——同一模型两个事件
        // 落在不同峰谷档时明细费用必须不同；若读当前墙上时钟则两者恒同价。
        let dir = tmp_dir("event-pricing-ts");
        let proj = dir.join("proj-t");
        std::fs::create_dir_all(&proj).unwrap();
        std::fs::write(
            proj.join("sess-t.jsonl"),
            concat!(
                r#"{"type":"assistant","timestamp":"2026-01-05T13:00:00.000Z","sessionId":"s-t","isSidechain":false,"message":{"id":"msg-2","model":"timed-model","usage":{"input_tokens":1000000,"output_tokens":0,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}}}"#,
                "\n",
                r#"{"type":"assistant","timestamp":"2026-01-05T11:00:00.000Z","sessionId":"s-t","isSidechain":false,"message":{"id":"msg-1","model":"timed-model","usage":{"input_tokens":1000000,"output_tokens":0,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}}}"#,
                "\n",
            ),
        )
        .unwrap();
        let toml = dir.join("pricing.toml");
        std::fs::write(
            &toml,
            r#"[[model]]
prefix = "timed-model"
input = 2.0
output = 0.0
cache_write = 0.0
cache_read = 0.0

[[model.schedule]]
label = "peak"
timezone = "UTC"

[[model.schedule.period]]
start_time = "10:00"
end_time = "12:00"
input = 10.0
output = 0.0
cache_write = 0.0
cache_read = 0.0
"#,
        )
        .unwrap();
        let cache = dir.join("cache");
        let opts = SummaryOptions {
            workbuddy_enabled: Some(false),
            workbuddy_ai_enabled: Some(false),
            antigravity_cli_enabled: Some(false),
            by: GroupBy::Day,
            claude_dir: Some(dir.clone()),
            codex_dir: Some(PathBuf::from("Z:/no-such-codex")),
            cache_dir: Some(cache.clone()),
            pricing_index: Some(cache.join("pricing-index.json")),
            pricing_path: Some(toml),
            openrouter_path: Some(PathBuf::from("Z:/no-such/or.json")),
            modelsdev_path: Some(PathBuf::from("Z:/no-such/md.json")),
            tz: Some("UTC".to_string()),
            refresh: true,
            ..Default::default()
        };
        let filter = EventFilter::default();
        let list = list_events(&opts, &filter).unwrap();
        assert_eq!(list.rows.len(), 2);
        // ts 降序：13:00 UTC（窗外 → 基础 2.0）在前；11:00 UTC（峰时 → 10.0）在后。
        assert!(
            list.rows[0].cost_usd.clone().unwrap() == "2.0".parse::<Decimal>().unwrap(),
            "rows: {:?}",
            list.rows
        );
        assert!(
            list.rows[1].cost_usd.clone().unwrap() == "10.0".parse::<Decimal>().unwrap(),
            "rows: {:?}",
            list.rows
        );
        std::fs::remove_dir_all(&dir).ok();
    }

    /// Task 1 红测试：失败航班必须可重试、唤醒全部等待者、panic 清槽。
    /// leader 工作经闭包注入（生产路径传真实 collect_inner）。
    #[test]
    fn test_failed_flight_is_retryable() {
        let dir = tmp_dir("flight-retry");
        let opts = opts(Some(dir.join("cache")), None, false);
        let calls = std::sync::Arc::new(AtomicU64::new(0));
        let calls2 = calls.clone();
        let leader = move |_gen: u64| -> Result<CollectionSnapshot> {
            calls2.fetch_add(1, Ordering::Relaxed);
            Err(anyhow::anyhow!("boom"))
        };
        let r1 = collect_flighted_with(&opts, &leader);
        assert!(r1.is_err());
        assert!(
            r1.unwrap_err().to_string().contains("boom"),
            "真实错误必须透传"
        );
        let r2 = collect_flighted_with(&opts, &leader);
        assert!(r2.is_err(), "失败后同参请求必须重新执行而非复用失败结果");
        assert!(r2.unwrap_err().to_string().contains("boom"));
        assert_eq!(
            calls.load(Ordering::Relaxed),
            2,
            "失败航班必须可重试（leader 跑两次）"
        );
        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn test_failed_flight_wakes_all_waiters() {
        let dir = tmp_dir("flight-wake");
        let opts = opts(Some(dir.join("cache")), None, false);
        let key = collection_key(&opts);
        let calls = std::sync::Arc::new(AtomicU64::new(0));
        let (registered_tx, registered_rx) = std::sync::mpsc::channel::<()>();
        let (ready_tx, ready_rx) = std::sync::mpsc::channel::<()>();
        let (go_tx, go_rx) = std::sync::mpsc::channel::<()>();
        // 领队：注册航班后等待两个跟随者**确认已进入等待**（真实握手），
        // 再返回错误——跟随者不可能因调度延迟变成新领队。
        let o_l = opts.clone();
        let c_l = calls.clone();
        let leader = std::thread::spawn(move || {
            let leader_fn = move |_gen: u64| -> Result<CollectionSnapshot> {
                c_l.fetch_add(1, Ordering::Relaxed);
                registered_tx.send(()).unwrap();
                go_rx.recv().unwrap();
                Err(anyhow::anyhow!("boom"))
            };
            collect_flighted_with(&o_l, &leader_fn)
        });
        registered_rx
            .recv_timeout(std::time::Duration::from_secs(30))
            .expect("领队必须先注册航班");
        let mut followers = Vec::new();
        for _ in 0..2 {
            let o = opts.clone();
            let key = key.clone();
            let rt = ready_tx.clone();
            followers.push(std::thread::spawn(move || {
                let deadline = std::time::Instant::now() + std::time::Duration::from_secs(30);
                while !INFLIGHT.lock().unwrap().contains_key(&key) {
                    assert!(std::time::Instant::now() < deadline, "等待航班注册超时");
                    std::thread::sleep(std::time::Duration::from_millis(1));
                }
                rt.send(()).unwrap();
                let f = move |_gen: u64| -> Result<CollectionSnapshot> {
                    panic!("跟随者闭包不应被调用");
                };
                collect_flighted_with(&o, &f)
            }));
        }
        drop(ready_tx);
        for _ in 0..2 {
            ready_rx
                .recv_timeout(std::time::Duration::from_secs(30))
                .expect("跟随者必须确认已进入等待");
        }
        // N09：真实握手第二段——**本航班**等待者计数确认跟随者已经阻塞
        // 在 wait_flight 里（"即将进入"在重载下可能迟到，迟到者会因槽位
        // 已清而变成新领队；并行套件里其它航班的等待者不计入本航班）。
        // 此后放行领队，槽位清空必然只唤醒已入队者。
        {
            let deadline = std::time::Instant::now() + std::time::Duration::from_secs(30);
            while flight_waiters_for_tests(&key) < 2 {
                assert!(
                    std::time::Instant::now() < deadline,
                    "等待跟随者进入航班超时"
                );
                std::thread::sleep(std::time::Duration::from_millis(1));
            }
        }
        go_tx.send(()).unwrap();
        let errs = vec![
            leader
                .join()
                .unwrap()
                .expect_err("领队应返回错误而非悬挂")
                .to_string(),
        ];
        let mut errs = errs;
        for h in followers {
            errs.push(h.join().unwrap().expect_err("等待者应被唤醒").to_string());
        }
        assert!(
            errs.iter().all(|e| e.contains("boom")),
            "全部等待者都应被唤醒并拿到真实错误: {errs:?}"
        );
        let n = calls.load(Ordering::Relaxed);
        assert!(n == 1, "重叠窗口内 leader 只跑一次: {n}");
        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn test_panicked_flight_wakes_waiter_and_clears_slot() {
        // N09：真实握手替代时窗——跟随者先**确认航班已在注册表中**再进入
        // 等待（此时领队阻塞在 go 上，不可能清槽），调度暂停不再能把跟随者
        // 变成新领队。目标用例循环 100 次钉住该边界。
        for _ in 0..100 {
            let dir = tmp_dir("flight-panic");
            let opts = opts(Some(dir.join("cache")), None, false);
            let key = collection_key(&opts);
            let (registered_tx, registered_rx) = std::sync::mpsc::channel::<()>();
            let (go_tx, go_rx) = std::sync::mpsc::channel::<()>();
            let (ready_tx, ready_rx) = std::sync::mpsc::channel::<()>();
            let o1 = opts.clone();
            let leader = std::thread::spawn(move || {
                let leader_fn = move |_gen: u64| -> Result<CollectionSnapshot> {
                    registered_tx.send(()).unwrap();
                    go_rx.recv().unwrap();
                    panic!("采集炸了");
                };
                let _ = collect_flighted_with(&o1, &leader_fn);
            });
            registered_rx
                .recv_timeout(std::time::Duration::from_secs(30))
                .expect("领队必须先注册航班");
            let o2 = opts.clone();
            let follower_key = key.clone();
            let follower = std::thread::spawn(move || {
                // 真实握手：航班已在注册表中 = 本线程随后必然以跟随者身份
                // 进入 wait_flight（领队阻塞在 go 上，槽位不可能先消失）。
                // 超时只防真死锁；重载调度下靠放宽时限吸收（不是时窗竞态）。
                let deadline = std::time::Instant::now() + std::time::Duration::from_secs(30);
                while !INFLIGHT
                    .lock()
                    .unwrap_or_else(|e| e.into_inner())
                    .contains_key(&follower_key)
                {
                    assert!(
                        std::time::Instant::now() < deadline,
                        "跟随者等待航班注册超时"
                    );
                    std::thread::sleep(std::time::Duration::from_millis(1));
                }
                ready_tx.send(()).unwrap();
                let ok_fn = move |_gen: u64| -> Result<CollectionSnapshot> {
                    panic!("跟随者闭包不应被调用");
                };
                collect_flighted_with(&o2, &ok_fn)
            });
            ready_rx
                .recv_timeout(std::time::Duration::from_secs(30))
                .expect("跟随者必须确认已进入等待");
            // N09：等跟随者**已阻塞在本航班**的 wait_flight（按 key 计数）
            // 再放行领队；并行套件里其它航班的等待者不计数。
            {
                let deadline = std::time::Instant::now() + std::time::Duration::from_secs(30);
                while flight_waiters_for_tests(&key) < 1 {
                    assert!(
                        std::time::Instant::now() < deadline,
                        "等待跟随者进入航班超时"
                    );
                    std::thread::sleep(std::time::Duration::from_millis(1));
                }
            }
            go_tx.send(()).unwrap();
            let follower = follower.join().unwrap();
            assert!(
                follower.is_err() && follower.unwrap_err().to_string().contains("异常退出"),
                "panic 必须唤醒等待者"
            );
            leader.join().unwrap_err();
            // 槽位已清空：后续同参请求可重新执行（成功闭包这次成为领队）。
            let ok2 = |_gen: u64| -> Result<CollectionSnapshot> {
                Ok(CollectionSnapshot {
                    generation: 9,
                    retry_required: false,
                    changed: false,
                    sources: Vec::new(),
                    warnings: Vec::new(),
                    pricing: std::sync::Arc::new(crate::pricing::Pricing::default()),
                    pricing_revision: "test".to_string(),
                })
            };
            let r = collect_flighted_with(&opts, &ok2);
            assert!(r.is_ok(), "panic 清槽后必须可重试: {r:?}");
            assert_eq!(r.unwrap().generation, 9);
            std::fs::remove_dir_all(&dir).ok();
        }
    }

    /// N06：提交观察在**共享采集边界**——领队工作（含历史库写入提交）期间
    /// `active_collection_submissions()` 必须可见，结束后归零。手动刷新、
    /// 重扫与定时采集都经过这里，壳侧退出等待因此覆盖全部入口。
    /// 领队用通道握手（不用时窗），调度暂停不会让断言失效。
    #[test]
    fn submission_counter_covers_leader_work() {
        let dir = tmp_dir("submission-counter");
        let opts = opts(Some(dir.join("cache")), None, false);
        let (start_tx, start_rx) = std::sync::mpsc::channel::<()>();
        let (go_tx, go_rx) = std::sync::mpsc::channel::<()>();
        let o = opts.clone();
        let h = std::thread::spawn(move || {
            let leader = move |_gen: u64| -> Result<CollectionSnapshot> {
                start_tx.send(()).unwrap();
                go_rx.recv().unwrap();
                Ok(CollectionSnapshot {
                    generation: 1,
                    retry_required: false,
                    changed: false,
                    sources: Vec::new(),
                    warnings: Vec::new(),
                    pricing: std::sync::Arc::new(crate::pricing::Pricing::default()),
                    pricing_revision: "test".to_string(),
                })
            };
            collect_flighted_with(&o, &leader).unwrap();
        });
        // 2026-11-05：握手超时从 5s 放宽到 30s——钩子/CI 在内存紧张的机器上
        // 并行编译+测试时，领队线程可能几秒才拿到 CPU；真实死锁仍会超时。
        start_rx
            .recv_timeout(std::time::Duration::from_secs(30))
            .expect("领队必须先开始提交");
        assert_eq!(
            active_collection_submissions(),
            1,
            "提交观察必须在共享边界上（手动/定时入口同样被覆盖）"
        );
        go_tx.send(()).unwrap();
        h.join().unwrap();
        // 全局计数也覆盖其它并行测试；本航班完成后它们可能立即进入采集。
        // 在同一个串行闸门内断言归零，既排除其它正在工作的领队，也能检出
        // 本航班泄漏的计数，不靠全局计数恰好为零的调度时窗。
        let _serial = COLLECT_SERIAL.lock().unwrap_or_else(|e| e.into_inner());
        assert_eq!(active_collection_submissions(), 0, "提交完成后归零");
        std::fs::remove_dir_all(&dir).ok();
    }

    /// Task 2 fixture：同秒亚秒 + 空 record_id 的 codex 事件（去重前 3 条）。
    fn subsecond_fixture(dir: &std::path::Path) -> SummaryOptions {
        let codex_dir = dir.join("codex");
        let day = codex_dir.join("2026").join("07").join("17");
        std::fs::create_dir_all(&day).unwrap();
        let mut lines = String::from(concat!(
            r#"{"timestamp":"2026-07-17T14:59:00.000Z","type":"session_meta","payload":{"id":"sp","session_id":"sp","cwd":"C:/w/p"}}"#,
            "\n",
            r#"{"timestamp":"2026-07-17T14:59:10.000Z","type":"turn_context","payload":{"model":"m","cwd":"C:/w/p"}}"#,
            "\n",
        ));
        // 同一秒内两条（.500 与 .200，排序键仅亚秒不同）+ 更早一条；record_id 全空。
        for (i, ts) in [
            "2026-07-17T15:00:00.500Z",
            "2026-07-17T15:00:00.200Z",
            "2026-07-17T14:59:59.900Z",
        ]
        .iter()
        .enumerate()
        {
            let input = 10 - i as u64;
            lines.push_str(
                format!(
                    r#"{{"timestamp":"{ts}","type":"event_msg","payload":{{"type":"token_count","info":{{"last_token_usage":{{"input_tokens":{input},"output_tokens":1,"cached_input_tokens":0,"cache_write_input_tokens":0,"reasoning_output_tokens":0,"total_tokens":{}}}}}}}}}"#,
                    input + 1
                )
                .as_str(),
            );
            lines.push('\n');
        }
        std::fs::write(day.join("rollout-p.jsonl"), lines).unwrap();
        SummaryOptions {
            workbuddy_enabled: Some(false),
            workbuddy_ai_enabled: Some(false),
            antigravity_cli_enabled: Some(false),
            agent: Some(AgentKind::Codex),
            claude_dir: Some(dir.join("no-claude")),
            codex_dir: Some(codex_dir),
            cache_dir: Some(dir.join("cache")),
            pricing_index: Some(dir.join("idx.json")),
            pricing_path: Some(dir.join("no-pricing.toml")),
            openrouter_path: Some(PathBuf::from("Z:/no-such/openrouter-snapshot.json")),
            modelsdev_path: Some(PathBuf::from("Z:/no-such/modelsdev-snapshot.json")),
            tz: Some("Asia/Shanghai".to_string()),
            ..Default::default()
        }
    }

    #[test]
    fn test_events_pagination_same_second_subsecond() {
        // Task 2（P1）：页边界落在同一秒内时，展示秒级游标会丢掉同秒内
        // 更晚（排序更靠后）的事件——游标必须携带完整精度 UTC 时间戳。
        let dir = tmp_dir("subsecond");
        let opts = subsecond_fixture(&dir);
        let snap = crate::query::begin_query(&opts).unwrap();
        let mut seen: Vec<(String, u64)> = Vec::new();
        let mut cursor: Option<String> = None;
        loop {
            let page = query_events_from(
                &snap,
                &EventFilter {
                    limit: Some(1),
                    before: cursor.clone(),
                    ..Default::default()
                },
            )
            .unwrap();
            if page.rows.is_empty() {
                break;
            }
            let r = &page.rows[0];
            seen.push((r.cursor.clone(), r.input.to_u64().unwrap()));
            cursor = Some(r.cursor.clone());
        }
        assert_eq!(seen.len(), 3, "翻页必须覆盖全量且不丢同秒事件: {seen:?}");
        assert_eq!(seen[0].1, 10, "亚秒 .500 先于 .200（时间倒序）");
        assert_eq!(seen[1].1, 9, "同秒 .200 不得被秒级游标丢弃");
        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn test_events_pagination_empty_record_id_tie_break() {
        // Task 2：空 record_id（Codex 全部如此）在同秒内靠完整精度 ts 决序。
        let dir = tmp_dir("empty-rid");
        let opts = subsecond_fixture(&dir);
        // SF04：同一查询会话内翻页（游标绑定 query_id）。
        let snap = crate::query::begin_query(&opts).unwrap();
        let page1 = query_events_from(
            &snap,
            &EventFilter {
                limit: Some(2),
                ..Default::default()
            },
        )
        .unwrap();
        assert_eq!(page1.rows.len(), 2);
        // 两行 record_id 均为空，但 cursor 必须可区分（完整精度 ts）。
        assert_ne!(page1.rows[0].cursor, page1.rows[1].cursor);
        let cursor = &page1.rows[1].cursor;
        let page2 = query_events_from(
            &snap,
            &EventFilter {
                limit: Some(2),
                before: Some(cursor.clone()),
                ..Default::default()
            },
        )
        .unwrap();
        assert_eq!(page2.rows.len(), 1, "空 record_id 事件不得因游标歧义丢失");
        std::fs::remove_dir_all(&dir).ok();
    }

    /// Task 1 fixture：两条事件 UTC timestamp 逐字相同、record_id 均为空、
    /// token 数不同——游标必须靠稳定 tie-breaker 区分。
    fn identical_ts_fixture(dir: &std::path::Path) -> SummaryOptions {
        let codex_dir = dir.join("codex");
        let day = codex_dir.join("2026").join("07").join("17");
        std::fs::create_dir_all(&day).unwrap();
        let mut lines = String::from(concat!(
            r#"{"timestamp":"2026-07-17T14:59:00.000Z","type":"session_meta","payload":{"id":"se","session_id":"se","cwd":"C:/w/e"}}"#,
            "
",
            r#"{"timestamp":"2026-07-17T14:59:10.000Z","type":"turn_context","payload":{"model":"m","cwd":"C:/w/e"}}"#,
            "
",
            r#"{"timestamp":"2026-07-17T15:00:00.000Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":10,"output_tokens":1,"cached_input_tokens":0,"cache_write_input_tokens":0,"reasoning_output_tokens":0,"total_tokens":11}}}}"#,
            "
",
            r#"{"timestamp":"2026-07-17T15:00:00.000Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":20,"output_tokens":2,"cached_input_tokens":0,"cache_write_input_tokens":0,"reasoning_output_tokens":0,"total_tokens":22}}}}"#,
            "
",
            r#"{"timestamp":"2026-07-17T15:00:01.000Z","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":30,"output_tokens":3,"cached_input_tokens":0,"cache_write_input_tokens":0,"reasoning_output_tokens":0,"total_tokens":33}}}}"#,
            "
",
        ));
        let _ = &mut lines;
        std::fs::write(day.join("rollout-e.jsonl"), lines).unwrap();
        SummaryOptions {
            workbuddy_enabled: Some(false),
            workbuddy_ai_enabled: Some(false),
            antigravity_cli_enabled: Some(false),
            agent: Some(AgentKind::Codex),
            claude_dir: Some(dir.join("no-claude")),
            codex_dir: Some(codex_dir),
            cache_dir: Some(dir.join("cache")),
            pricing_index: Some(dir.join("idx.json")),
            pricing_path: Some(dir.join("no-pricing.toml")),
            openrouter_path: Some(PathBuf::from("Z:/no-such/openrouter-snapshot.json")),
            modelsdev_path: Some(PathBuf::from("Z:/no-such/modelsdev-snapshot.json")),
            tz: Some("Asia/Shanghai".to_string()),
            ..Default::default()
        }
    }

    #[test]
    fn test_events_pagination_exact_timestamp_empty_record_id() {
        // Task 1（P1）：完全相同 timestamp + 空 record_id → 旧游标两行同键，
        // 页边界第二行丢失或游标重复。修复后两条都出现且 cursor 不同，
        // 重复读取 cursor 顺序稳定。
        let dir = tmp_dir("identical-ts");
        let opts = identical_ts_fixture(&dir);
        let snap = crate::query::begin_query(&opts).unwrap();
        let mut seen: Vec<u64> = Vec::new();
        let mut cursors: Vec<String> = Vec::new();
        let mut cursor: Option<String> = None;
        loop {
            let page = query_events_from(
                &snap,
                &EventFilter {
                    limit: Some(1),
                    before: cursor.clone(),
                    ..Default::default()
                },
            )
            .unwrap();
            if page.rows.is_empty() {
                break;
            }
            let r = &page.rows[0];
            seen.push(r.input.to_u64().unwrap());
            cursors.push(r.cursor.clone());
            cursor = Some(r.cursor.clone());
        }
        // 时间倒序：input 30 先出；同键两行按稳定排序保留原始顺序（10、20），
        // 两行都必须出现且不丢行。
        assert_eq!(seen, [30, 10, 20], "同 timestamp 两行都必须出现: {seen:?}");
        assert!(
            cursors[1] != cursors[2],
            "同键两行的 cursor 必须不同: {cursors:?}"
        );
        // 稳定性：同一会话内重复无游标读取得到的 cursor 序列一致
        //（cursor 含 query_id，跨会话比较需在会话内进行）。
        let again = query_events_from(&snap, &EventFilter::default()).unwrap();
        let again_cursors: Vec<String> = again.rows.iter().map(|r| r.cursor.clone()).collect();
        let first_pass: Vec<String> =
            vec![cursors[0].clone(), cursors[1].clone(), cursors[2].clone()];
        assert_eq!(again_cursors, first_pass, "cursor 顺序必须稳定");
        std::fs::remove_dir_all(&dir).ok();
    }

    /// 配置多个显式根，不依赖宿主的默认来源或环境变量。
    fn source_status_management_manual_config(paths: &[&Path]) -> crate::settings::SourceConfig {
        use crate::settings::{AdditionalSourcePath, SourceConfig};
        SourceConfig {
            auto_discover: false,
            additional_paths: paths
                .iter()
                .map(|path| AdditionalSourcePath {
                    path: path.display().to_string(),
                    enabled: true,
                })
                .collect(),
            ..Default::default()
        }
    }

    #[test]
    fn source_status_management_all_default_roots_missing_are_not_installed() {
        use crate::settings::Settings;
        use crate::source::discovery::{DiscoveryContext, StartupEnv, filesystem_probe};

        let sandbox = tmp_dir("source-management-default-missing");
        let ctx = DiscoveryContext::for_test(
            sandbox.join("isolated-home"),
            StartupEnv::default(),
            filesystem_probe(),
        );
        let rows = source_status_with(&Settings::default(), &ctx).unwrap();
        assert_eq!(rows.len(), AgentKind::ALL.len());
        for agent in AgentKind::ALL {
            let matches: Vec<_> = rows.iter().filter(|row| row.agent == agent).collect();
            assert_eq!(matches.len(), 1, "每个来源必须保留一行: {agent:?}");
            let row = matches[0];
            assert_eq!(row.state, "not_installed", "默认根缺失: {agent:?}");
            assert!(row.enabled);
            assert!(!row.exists);
            assert_eq!(row.files, 0);
            assert!(Path::new(&row.dir).starts_with(&sandbox));
            assert!(
                serde_json::to_value(row)
                    .unwrap()
                    .get("diagnostics")
                    .is_none()
            );
        }
    }

    #[test]
    fn source_status_management_explicit_missing_roots_are_missing_and_shown() {
        use crate::settings::{AdditionalSourcePath, Settings, SourceConfig};
        use crate::source::discovery::{DiscoveryContext, StartupEnv, filesystem_probe};

        let sandbox = tmp_dir("source-management-explicit-missing");
        let legacy = sandbox.join("legacy-claude-missing");
        let codex_home = sandbox.join("environment-codex-missing");
        let manual = sandbox.join("manual-workbuddy-missing");
        let ctx = DiscoveryContext::for_test(
            sandbox.join("isolated-home"),
            StartupEnv {
                codex_home: Some(codex_home.display().to_string()),
                ..Default::default()
            },
            filesystem_probe(),
        );
        let mut settings = Settings::default();
        settings.sources.claude = Some(SourceConfig {
            dir: Some(legacy.display().to_string()),
            legacy_format: true,
            ..Default::default()
        });
        settings.sources.workbuddy = Some(SourceConfig {
            additional_paths: vec![AdditionalSourcePath {
                path: manual.display().to_string(),
                enabled: true,
            }],
            ..Default::default()
        });
        let rows = source_status_with(&settings, &ctx).unwrap();
        assert_eq!(rows.len(), AgentKind::ALL.len());
        let row = |agent| rows.iter().find(|row| row.agent == agent).unwrap();
        assert_eq!(row(AgentKind::ClaudeCode).state, "missing");
        assert_eq!(row(AgentKind::ClaudeCode).dir, legacy.display().to_string());
        assert_eq!(
            serde_json::to_value(&row(AgentKind::ClaudeCode).diagnostics[0]).unwrap(),
            serde_json::json!({"kind":"missing", "path":legacy.to_string_lossy()})
        );
        assert_eq!(row(AgentKind::WorkBuddy).state, "missing");
        assert_eq!(row(AgentKind::WorkBuddy).dir, manual.display().to_string());
        assert_eq!(
            serde_json::to_value(&row(AgentKind::WorkBuddy).diagnostics[0]).unwrap(),
            serde_json::json!({"kind":"missing", "path":manual.to_string_lossy()})
        );
        let codex = row(AgentKind::Codex);
        assert_eq!(codex.state, "missing");
        assert_eq!(codex.diagnostics.len(), 2);
        assert!(
            [
                codex_home.join("sessions"),
                codex_home.join("archived_sessions")
            ]
            .iter()
            .any(|path| path.as_path() == Path::new(&codex.dir)),
            "应显示显式环境根而不是缺失的默认根: {}",
            codex.dir
        );
        for agent in [AgentKind::WorkBuddyAi, AgentKind::AntigravityCli] {
            assert_eq!(row(agent).state, "not_installed");
        }

        // 停用的手动条目不进入 active 集，不能让缺失的默认根变成 missing。
        settings
            .sources
            .workbuddy
            .as_mut()
            .unwrap()
            .additional_paths[0]
            .enabled = false;
        let rows = source_status_with(&settings, &ctx).unwrap();
        assert_eq!(
            rows.iter()
                .find(|row| row.agent == AgentKind::WorkBuddy)
                .unwrap()
                .state,
            "not_installed"
        );
    }

    #[test]
    fn source_status_management_inaccessible_wins_over_missing() {
        use crate::settings::Settings;
        use crate::source::discovery::{
            DiscoveryContext, ProbeState, RootProbe, StartupEnv, filesystem_probe,
        };

        let sandbox = tmp_dir("source-management-inaccessible");
        let denied = sandbox.join("z-synthetic-denied");
        let missing = sandbox.join("a-explicit-missing");
        let file = sandbox.join("not-a-directory");
        std::fs::write(&file, b"not a directory").unwrap();
        // 注入确定性的权限失败，不更改系统 ACL，也不访问真实用户来源。
        let filesystem = filesystem_probe();
        let denied_path = denied.clone();
        let probe = Arc::new(move |path: &Path| {
            if path == denied_path.as_path() {
                RootProbe {
                    state: ProbeState::NoPermission("synthetic permission denied".to_string()),
                    canonical: None,
                }
            } else {
                filesystem(path)
            }
        });
        let ctx =
            DiscoveryContext::for_test(sandbox.join("isolated-home"), StartupEnv::default(), probe);
        let mut settings = Settings::default();
        settings.sources.claude =
            Some(source_status_management_manual_config(&[&missing, &denied]));
        settings.sources.codex = Some(source_status_management_manual_config(&[&file]));
        let rows = source_status_with(&settings, &ctx).unwrap();
        assert_eq!(rows.len(), AgentKind::ALL.len());
        let row = |agent| rows.iter().find(|row| row.agent == agent).unwrap();
        let no_permission = row(AgentKind::ClaudeCode);
        assert_eq!(no_permission.state, "inaccessible");
        assert_eq!(no_permission.dir, denied.display().to_string());
        assert_eq!(no_permission.files, 0);
        let not_directory = row(AgentKind::Codex);
        assert_eq!(not_directory.state, "inaccessible");
        assert_eq!(not_directory.dir, file.display().to_string());
        assert_eq!(not_directory.files, 0);
        let diagnostics =
            |status: &SourceStatus| serde_json::to_value(status).unwrap()["diagnostics"].clone();
        let inaccessible = diagnostics(no_permission);
        let messages = inaccessible.as_array().expect("诊断须随状态一同序列化");
        assert!(messages.contains(&serde_json::json!({
            "kind": "unreadable", "path": denied.to_string_lossy(),
        })));
        assert!(messages.contains(&serde_json::json!({
            "kind": "missing", "path": missing.to_string_lossy(),
        })));
        assert_eq!(
            diagnostics(not_directory)[0],
            serde_json::json!({"kind":"not_directory", "path":file.to_string_lossy()})
        );
    }

    #[test]
    fn source_status_management_empty_default_does_not_hide_missing_claude_environment() {
        use crate::settings::Settings;
        use crate::source::discovery::{DiscoveryContext, StartupEnv, filesystem_probe};

        let sandbox = tmp_dir("source-management-claude-env");
        let env_dir = sandbox.join("missing-claude-config");
        let ctx = DiscoveryContext::for_test(
            sandbox.join("home"),
            StartupEnv {
                claude_config_dir: Some(env_dir.display().to_string()),
                ..Default::default()
            },
            filesystem_probe(),
        );
        std::fs::create_dir_all(&ctx.claude_default_root).unwrap();
        let status = || {
            source_status_with(&Settings::default(), &ctx)
                .unwrap()
                .into_iter()
                .find(|row| row.agent == AgentKind::ClaudeCode)
                .unwrap()
        };
        let row = status();
        assert_eq!(
            (row.state, Path::new(&row.dir), row.files),
            ("missing", env_dir.join("projects").as_path(), 0)
        );

        std::fs::write(ctx.claude_default_root.join("event.jsonl"), b"{}\n").unwrap();
        let row = status();
        assert_eq!(
            (row.state, Path::new(&row.dir), row.files),
            ("ready", ctx.claude_default_root.as_path(), 1)
        );
    }

    #[test]
    fn source_status_management_codex_environment_treats_both_roots_as_one_pair() {
        use crate::settings::{Settings, SourceConfig};
        use crate::source::discovery::{DiscoveryContext, StartupEnv, filesystem_probe};

        for (present_name, missing_name) in [
            ("sessions", "archived_sessions"),
            ("archived_sessions", "sessions"),
        ] {
            let sandbox = tmp_dir(present_name);
            let env_dir = sandbox.join("custom-codex-home");
            let present = env_dir.join(present_name);
            let missing = env_dir.join(missing_name);
            let ctx = DiscoveryContext::for_test(
                sandbox.join("home"),
                StartupEnv {
                    codex_home: Some(env_dir.display().to_string()),
                    ..Default::default()
                },
                filesystem_probe(),
            );
            std::fs::create_dir_all(&ctx.codex_default_roots[0]).unwrap();
            let status = |settings: &Settings| {
                source_status_with(settings, &ctx)
                    .unwrap()
                    .into_iter()
                    .find(|row| row.agent == AgentKind::Codex)
                    .unwrap()
            };
            let mut settings = Settings::default();
            let row = status(&settings);
            assert_eq!((row.state, row.files), ("missing", 0));
            assert!(Path::new(&row.dir).parent() == Some(env_dir.as_path()));

            std::fs::create_dir_all(&present).unwrap();
            let row = status(&settings);
            assert_eq!((row.state, row.files), ("empty", 0));
            assert!(
                serde_json::to_value(&row)
                    .unwrap()
                    .get("diagnostics")
                    .is_none()
            );

            // 同一缺失子目录若另外被手动启用，仍是显式配置故障。
            settings.sources.codex = Some(SourceConfig {
                auto_discover: true,
                ..source_status_management_manual_config(&[&missing])
            });
            let row = status(&settings);
            assert_eq!(
                (row.state, Path::new(&row.dir), row.files),
                ("missing", missing.as_path(), 0)
            );
            assert_eq!(
                serde_json::to_value(&row).unwrap()["diagnostics"][0],
                serde_json::json!({"kind":"missing", "path":missing.to_string_lossy()})
            );
        }
    }

    #[test]
    fn source_status_management_existing_states_keep_their_priority() {
        use crate::settings::Settings;
        use crate::source::discovery::{DiscoveryContext, StartupEnv, filesystem_probe};

        let sandbox = tmp_dir("source-management-priority");
        let shared = sandbox.join("shared-conflict");
        let empty = sandbox.join("empty");
        let healthy = sandbox.join("healthy");
        let file = sandbox.join("not-a-directory");
        for root in [&shared, &empty, &healthy] {
            std::fs::create_dir_all(root).unwrap();
        }
        std::fs::write(healthy.join("event.jsonl"), b"{}\n").unwrap();
        std::fs::write(&file, b"not a directory").unwrap();
        let ctx = DiscoveryContext::for_test(
            sandbox.join("isolated-home"),
            StartupEnv::default(),
            filesystem_probe(),
        );
        let mut settings = Settings::default();
        settings.sources.claude = Some(source_status_management_manual_config(&[&shared, &file]));
        settings.sources.codex = Some(source_status_management_manual_config(&[&shared]));
        let lookup = |settings: &Settings, agent| {
            let rows = source_status_with(settings, &ctx).unwrap();
            assert_eq!(rows.len(), AgentKind::ALL.len());
            let row = rows.into_iter().find(|row| row.agent == agent).unwrap();
            (row.state, row.dir, row.enabled, row.exists, row.files)
        };
        assert_eq!(
            lookup(&settings, AgentKind::ClaudeCode).0,
            "conflict",
            "根冲突先于不可访问"
        );
        let status = source_status_with(&settings, &ctx)
            .unwrap()
            .into_iter()
            .find(|row| row.agent == AgentKind::ClaudeCode)
            .unwrap();
        assert_eq!(
            serde_json::to_value(&status.diagnostics[0]).unwrap(),
            serde_json::json!({"kind":"root_conflict", "path":shared.to_string_lossy(), "peer":shared.to_string_lossy()})
        );
        settings.sources.claude = Some(source_status_management_manual_config(&[
            &shared, &file, &empty,
        ]));
        assert_eq!(
            lookup(&settings, AgentKind::ClaudeCode),
            ("conflict", shared.display().to_string(), true, true, 0),
            "空根不能掩盖根冲突"
        );
        settings.sources.claude = Some(source_status_management_manual_config(&[&file, &empty]));
        assert_eq!(
            lookup(&settings, AgentKind::ClaudeCode),
            ("inaccessible", file.display().to_string(), true, true, 0),
            "空根不能掩盖不可访问"
        );
        settings.sources.claude = Some(source_status_management_manual_config(&[&empty]));
        assert_eq!(
            lookup(&settings, AgentKind::ClaudeCode),
            ("empty", empty.display().to_string(), true, true, 0),
        );
        settings.sources.claude = Some(source_status_management_manual_config(&[
            &shared, &file, &empty, &healthy,
        ]));
        assert_eq!(
            lookup(&settings, AgentKind::ClaudeCode),
            ("ready", healthy.display().to_string(), true, true, 1),
            "有文件先于空根、冲突和不可访问"
        );
        settings.sources.claude.as_mut().unwrap().enabled = false;
        let (state, _, enabled, exists, files) = lookup(&settings, AgentKind::ClaudeCode);
        assert_eq!(
            (state, enabled, exists, files),
            ("disabled", false, false, 0)
        );
    }

    #[test]
    fn source_status_only_counts_roots_selected_for_collection() {
        use crate::settings::{AdditionalSourcePath, Settings, SourceConfig};
        use crate::source::discovery::{DiscoveryContext, StartupEnv, filesystem_probe};

        let sandbox = tmp_dir("source-status-manual");
        let ctx = DiscoveryContext::for_test(
            sandbox.join("home"),
            StartupEnv::default(),
            filesystem_probe(),
        );
        let default_root = &ctx.antigravity_cli_default_root;
        let manual = sandbox.join("manual-antigravity");
        let write_transcript = |root: &Path, session: &str| {
            let logs = root
                .join("brain")
                .join(session)
                .join(".system_generated/logs");
            std::fs::create_dir_all(&logs).unwrap();
            std::fs::write(logs.join("transcript.jsonl"), "{}").unwrap();
            std::fs::write(logs.join("transcript_full.jsonl"), "{}").unwrap();
        };
        write_transcript(&manual, "selected");
        assert!(!default_root.exists());
        let disabled = |dir: &Path| {
            Some(SourceConfig {
                enabled: false,
                dir: Some(dir.display().to_string()),
                ..Default::default()
            })
        };
        let mut settings = Settings::default();
        settings.sources.claude = disabled(&ctx.claude_default_root);
        settings.sources.codex = disabled(&ctx.codex_default_roots[0]);
        settings.sources.workbuddy = disabled(&ctx.workbuddy_default_root);
        settings.sources.workbuddy_ai = disabled(&ctx.workbuddy_ai_default_root);
        settings.sources.antigravity_cli = Some(SourceConfig {
            dir: Some(default_root.display().to_string()),
            auto_discover: false,
            additional_paths: vec![AdditionalSourcePath {
                path: manual.display().to_string(),
                enabled: true,
            }],
            ..Default::default()
        });
        let lookup = |s: &Settings| {
            source_status_with(s, &ctx)
                .unwrap()
                .into_iter()
                .find(|row| row.agent == AgentKind::AntigravityCli)
                .unwrap()
        };
        let status = lookup(&settings);
        assert_eq!(
            (status.state, status.exists, status.files),
            ("ready", true, 1)
        );
        assert_eq!(status.dir, manual.display().to_string());

        write_transcript(default_root, "ignored-first");
        write_transcript(default_root, "ignored-second");
        let status = lookup(&settings);
        assert_eq!(
            (status.state, status.exists, status.files),
            ("ready", true, 1)
        );
        assert_eq!(status.dir, manual.display().to_string());

        // 手动追加父根及 brain 子根时，同一转写仍只计一次。
        settings
            .sources
            .antigravity_cli
            .as_mut()
            .unwrap()
            .additional_paths
            .push(AdditionalSourcePath {
                path: manual.join("brain").display().to_string(),
                enabled: true,
            });
        assert_eq!(lookup(&settings).files, 1);

        // 打开自动发现但排除默认根，或停用所有手动根，都不得回扫默认根。
        let config = settings.sources.antigravity_cli.as_mut().unwrap();
        config.auto_discover = true;
        config
            .excluded_auto_paths
            .push(default_root.display().to_string());
        assert_eq!(lookup(&settings).files, 1);
        let config = settings.sources.antigravity_cli.as_mut().unwrap();
        for entry in &mut config.additional_paths {
            entry.enabled = false;
        }
        let status = lookup(&settings);
        assert_eq!((status.state, status.files), ("disabled", 0));

        let missing = sandbox.join("missing-manual");
        settings
            .sources
            .antigravity_cli
            .as_mut()
            .unwrap()
            .additional_paths
            .push(AdditionalSourcePath {
                path: missing.display().to_string(),
                enabled: true,
            });
        let status = lookup(&settings);
        assert_eq!(
            (status.state, status.exists, status.files),
            ("missing", false, 0)
        );
        assert_eq!(status.dir, missing.display().to_string());
    }

    #[cfg(windows)]
    #[test]
    fn source_status_reports_file_conflict_instead_of_empty() {
        use crate::settings::{AdditionalSourcePath, Settings, SourceConfig};
        use crate::source::discovery::{DiscoveryContext, StartupEnv, filesystem_probe};

        let dir = tmp_dir("p3-file-conflict");
        let ctx =
            DiscoveryContext::for_test(dir.join("home"), StartupEnv::default(), filesystem_probe());
        let empty_root = dir.join("0-empty");
        let ag_root = dir.join("ag");
        let claude_root = dir.join(AgentKind::ClaudeCode.as_str());
        std::fs::create_dir_all(&empty_root).unwrap();
        std::fs::create_dir_all(&claude_root).unwrap();
        let transcript = nm_transcript(&ag_root, 80, None);
        let manual_roots = |roots: &[&Path]| SourceConfig {
            auto_discover: false,
            additional_paths: roots
                .iter()
                .map(|root| AdditionalSourcePath {
                    path: root.display().to_string(),
                    enabled: true,
                })
                .collect(),
            ..Default::default()
        };
        let mut settings = Settings::default();
        settings.sources.antigravity_cli = Some(manual_roots(&[&empty_root, &ag_root]));
        settings.sources.claude = Some(manual_roots(&[&claude_root]));
        let statuses = || source_status_with(&settings, &ctx).unwrap();
        let by_agent = |rows: Vec<SourceStatus>, agent| {
            let row = rows.into_iter().find(|row| row.agent == agent).unwrap();
            let value = serde_json::to_value(&row).unwrap();
            (
                row.state,
                row.files,
                row.exists,
                row.dir,
                value["diagnostics"].clone(),
            )
        };
        let ag = |rows| by_agent(rows, AgentKind::AntigravityCli);
        let claude = |rows| by_agent(rows, AgentKind::ClaudeCode);

        let before = ag(statuses());
        let clean = claude(statuses());
        let link = p2_link_claude_peer(&dir, transcript.ancestors().nth(3).unwrap());
        let isolated_ag = ag(statuses());
        let isolated_claude = claude(statuses());
        let healthy = dir.join("healthy");
        nm_transcript(&healthy, 40, None);
        settings.sources.antigravity_cli = Some(manual_roots(&[&empty_root, &ag_root, &healthy]));
        let mixed = ag(source_status_with(&settings, &ctx).unwrap());
        std::fs::remove_dir(link).unwrap();

        let ag_path = ag_root.display().to_string();
        let claude_path = claude_root.display().to_string();
        assert_eq!(
            before,
            ("ready", 1, true, ag_path.clone(), serde_json::Value::Null)
        );
        assert_eq!(
            clean,
            (
                "empty",
                0,
                true,
                claude_path.clone(),
                serde_json::Value::Null
            )
        );
        for (row, path) in [(isolated_ag, &ag_path), (isolated_claude, &claude_path)] {
            assert_eq!((row.0, row.1, row.2, &row.3), ("conflict", 0, true, path));
            assert_eq!(
                row.4[0],
                serde_json::json!({"kind":"file_conflict", "path":path})
            );
        }
        assert_eq!(
            (mixed.0, mixed.1, mixed.2, mixed.3),
            ("ready", 1, true, healthy.display().to_string())
        );
        assert_eq!(
            mixed.4[0],
            serde_json::json!({"kind":"file_conflict", "path":ag_path}),
            "正常根不得遮蔽其他根的隔离记录"
        );
    }

    #[test]
    fn test_source_status() {
        // C1：四态可区分（ready/missing/disabled）+ 目录配置生效。
        use crate::source::discovery::{DiscoveryContext, StartupEnv, filesystem_probe};
        let mut s = crate::settings::Settings::default();
        let roots = tmp_dir("source-status-roots");
        let ctx = DiscoveryContext::for_test(
            roots.join("home"),
            StartupEnv::default(),
            filesystem_probe(),
        );
        s.sources.claude = Some(crate::settings::SourceConfig {
            enabled: true,
            dir: Some(fixture("claude", "basic").display().to_string()),
            legacy_format: true,
            ..Default::default()
        });
        s.sources.codex = Some(crate::settings::SourceConfig {
            enabled: false,
            dir: Some(fixture("codex", "no-such-dir").display().to_string()),
            legacy_format: true,
            ..Default::default()
        });
        let isolated = |name: &str| crate::settings::SourceConfig {
            dir: Some(roots.join(name).display().to_string()),
            legacy_format: true,
            ..Default::default()
        };
        s.sources.workbuddy = Some(isolated(".workbuddy"));
        s.sources.workbuddy_ai = Some(isolated(".workbuddy-ai"));
        s.sources.antigravity_cli = Some(isolated("antigravity-cli"));
        let st = source_status_with(&s, &ctx).unwrap();
        assert_eq!(st.len(), 5);
        let by_agent = |a: AgentKind| st.iter().find(|x| x.agent == a).unwrap();
        assert_eq!(by_agent(AgentKind::ClaudeCode).state, "ready");
        assert_eq!(by_agent(AgentKind::ClaudeCode).files, 2);
        assert_eq!(
            by_agent(AgentKind::Codex).state,
            "disabled",
            "停用优先于目录状态"
        );
        // 两个 WorkBuddy 用隔离根，行和状态字段保持独立。
        assert!(by_agent(AgentKind::WorkBuddy).dir.contains(".workbuddy"));
        assert!(!by_agent(AgentKind::WorkBuddy).state.is_empty());
        assert!(
            by_agent(AgentKind::WorkBuddyAi)
                .dir
                .contains(".workbuddy-ai")
        );
        assert!(!by_agent(AgentKind::WorkBuddyAi).state.is_empty());
        assert_eq!(
            by_agent(AgentKind::AntigravityCli).state,
            "not_installed",
            "该来源不使用旧版 dir，缺失的自动根显示未安装"
        );
        // Task 8（source_empty_error_ready_states）：存在但无日志 → empty。
        let empty_dir = tmp_dir("empty-src");
        std::fs::create_dir_all(&empty_dir).unwrap();
        let mut s2 = s.clone();
        s2.sources.claude = Some(crate::settings::SourceConfig {
            enabled: true,
            dir: Some(empty_dir.display().to_string()),
            legacy_format: true,
            ..Default::default()
        });
        let st2 = source_status_with(&s2, &ctx).unwrap();
        assert_eq!(
            st2.iter()
                .find(|x| x.agent == AgentKind::ClaudeCode)
                .unwrap()
                .state,
            "empty",
            "目录存在但无 jsonl → empty"
        );
        std::fs::remove_dir_all(&empty_dir).ok();
        // 默认开关取自配置，不在测试中递归读取真实来源目录。
        let defaults = crate::settings::Settings::default();
        assert!(
            AgentKind::ALL
                .iter()
                .all(|kind| defaults.source_config(*kind).enabled)
        );
    }

    #[test]
    fn test_disabled_source_skipped() {
        // C1：停用来源零采集——events、来源统计、缓存清理都不触达。
        let dir = tmp_dir("disabled");
        let mut s = crate::settings::Settings::default();
        let opts = SummaryOptions {
            workbuddy_enabled: Some(false),
            workbuddy_ai_enabled: Some(false),
            antigravity_cli_enabled: Some(false),
            agent: None,
            claude_dir: Some(fixture("claude", "basic")),
            codex_dir: Some(fixture("codex", "basic")),
            cache_dir: Some(dir.join("cache")),
            pricing_index: Some(dir.join("idx.json")),
            pricing_path: Some(dir.join("no-pricing.toml")),
            openrouter_path: Some(PathBuf::from("Z:/no-such/openrouter-snapshot.json")),
            modelsdev_path: Some(PathBuf::from("Z:/no-such/modelsdev-snapshot.json")),
            tz: Some("Asia/Shanghai".to_string()),
            claude_enabled: Some(true),
            codex_enabled: Some(false),
            ..Default::default()
        };
        let _ = &mut s;
        let r = summary(&opts).unwrap();
        assert_eq!(r.totals.requests, 4, "只剩 claude 的 4 条（含子代理）");
        assert_eq!(r.sources.len(), 1);
        assert_eq!(r.sources[0].agent, AgentKind::ClaudeCode);
        std::fs::remove_dir_all(&dir).ok();
    }

    // ── U06：collect_only 与"最近一次采集结果" ────────────────

    // 最近采集槽位为进程级单份。命中/失效与连续发布的公共 API 契约放在
    // tests/ui_adjustment_collect.rs 的互斥域中，避免与本模块并行采集互相驱逐。

    /// U06：同参并发 `collect_only` 由单飞协调器合并为**一轮**采集
    ///（跟随者复用同一航班结果）；缓存写入在锁内只做赋值、不调用采集。
    #[test]
    fn concurrent_collect_only_runs_single_round() {
        let cache = tmp_dir("u06-singleflight");
        let o = opts(Some(cache.clone()), None, false);
        // 让领队工作足够长：四个线程必然重叠在同一次航班上。
        TEST_COLLECT_DELAY_MS.store(300, Ordering::Relaxed);
        let before = collect_rounds_for_tests(&o);
        let barrier = Arc::new(std::sync::Barrier::new(4));
        let handles: Vec<_> = (0..4)
            .map(|_| {
                let o = o.clone();
                let barrier = barrier.clone();
                std::thread::spawn(move || {
                    barrier.wait();
                    collect_only(&o).unwrap()
                })
            })
            .collect();
        let outcomes: Vec<CollectOutcome> =
            handles.into_iter().map(|h| h.join().unwrap()).collect();
        TEST_COLLECT_DELAY_MS.store(0, Ordering::Relaxed);

        assert_eq!(
            collect_rounds_for_tests(&o),
            before + 1,
            "同参并发必须只跑一轮采集"
        );
        assert!(
            outcomes
                .iter()
                .all(|r| r.generation == outcomes[0].generation),
            "跟随者必须拿到同一轮结果"
        );
        assert!(outcomes[0].changed, "首次采集 fixture 必然有写入");
        std::fs::remove_dir_all(&cache).ok();
    }

    // ── PR2 F01：真实采集生命周期（隔离状态实例）────────────────
    // 状态只由真实领队推进：排队不提前 start、跟随者零转换、失败/unwind
    // 收尾。全部经 collect_flighted_with_on 注入隔离实例，不污染全局状态。

    struct StatusRecorder {
        tx: std::sync::mpsc::Sender<crate::collection_status::CollectionStatus>,
    }
    impl crate::collection_status::CollectionObserver for StatusRecorder {
        fn on_collection_status(&self, status: &crate::collection_status::CollectionStatus) {
            let _ = self.tx.send(status.clone());
        }
    }

    fn drain_status(
        rx: &std::sync::mpsc::Receiver<crate::collection_status::CollectionStatus>,
    ) -> Vec<crate::collection_status::CollectionStatus> {
        let mut out = Vec::new();
        while let Ok(s) = rx.try_recv() {
            out.push(s);
        }
        out
    }

    fn ok_snapshot(generation: u64) -> CollectionSnapshot {
        CollectionSnapshot {
            generation,
            retry_required: false,
            changed: false,
            sources: Vec::new(),
            warnings: Vec::new(),
            pricing: std::sync::Arc::new(crate::pricing::Pricing::default()),
            pricing_revision: "test".to_string(),
        }
    }

    /// unwind 路径：panic 的领队必须把状态收尾为 failed（不伪报成功），
    /// 且下一轮成功后恢复 succeeded 并清除错误。
    #[test]
    fn status_unwind_marks_failed_then_success_recovers() {
        let tracker = std::sync::Arc::new(CollectionStatusTracker::new());
        let (tx, rx) = std::sync::mpsc::channel();
        let _handle = tracker.register_observer(std::sync::Arc::new(StatusRecorder { tx }));
        let dir = tmp_dir("status-unwind");
        let opts = opts(Some(dir.join("cache")), None, false);

        let o = opts.clone();
        let tracker_for_panic = tracker.clone();
        let panicker = std::thread::spawn(move || {
            let leader = move |_gen: u64| -> Result<CollectionSnapshot> {
                panic!("采集炸了");
            };
            let _ = collect_flighted_with_on(&tracker_for_panic, &o, &leader);
        });
        assert!(panicker.join().is_err(), "panic 必须传播（既有语义）");
        let failed = tracker.snapshot();
        assert_eq!(failed.phase, "failed", "unwind 必须按失败收尾");
        assert_eq!(
            failed.error.as_deref(),
            Some("采集线程异常退出"),
            "Drop 收尾不能吞掉异常退出"
        );
        assert_eq!(failed.latest_generation, None);

        let ok_fn = move |_gen: u64| -> Result<CollectionSnapshot> { Ok(ok_snapshot(9)) };
        let r = collect_flighted_with_on(&tracker, &opts, &ok_fn).unwrap();
        assert_eq!(r.generation, 9);
        let recovered = tracker.snapshot();
        assert_eq!(recovered.phase, "succeeded", "下一轮成功必须恢复");
        assert_eq!(recovered.error, None);
        assert_eq!(recovered.latest_generation, Some(9));

        let events = drain_status(&rx);
        let phases: Vec<&str> = events.iter().map(|s| s.phase).collect();
        assert_eq!(phases, vec!["running", "failed", "running", "succeeded"]);
        let run_ids: Vec<u64> = events.iter().map(|s| s.run_id).collect();
        assert_eq!(run_ids, vec![1, 1, 2, 2], "终态保留本轮 run_id");
        let revisions: Vec<u64> = events.iter().map(|s| s.revision).collect();
        assert!(
            revisions.windows(2).all(|w| w[0] < w[1]),
            "revision 必须单调递增: {revisions:?}"
        );
        std::fs::remove_dir_all(&dir).ok();
    }

    /// 排队不提前 start：不同参数的两个领队都在闭包内**有限**睡眠（不依赖
    /// 主线程握手，避免与并行测试在串行锁上互相饿死）。事件顺序本身就是
    /// 断言：后到者必须在前一轮完整结束（end 之后）才产生自己的 start。
    #[test]
    fn status_queued_key_does_not_start_before_serial_lock() {
        let tracker = std::sync::Arc::new(CollectionStatusTracker::new());
        let (tx, rx) = std::sync::mpsc::channel();
        let _handle = tracker.register_observer(std::sync::Arc::new(StatusRecorder { tx }));
        let dir = tmp_dir("status-queued");
        let opts_a = opts(Some(dir.join("cache-a")), None, false);
        let mut opts_b = opts(Some(dir.join("cache-b")), None, false);
        opts_b.claude_dir = Some(fixture("codex", "basic"));
        assert_ne!(collection_key(&opts_a), collection_key(&opts_b));

        let run = |opts: SummaryOptions| {
            let tracker = tracker.clone();
            std::thread::spawn(move || {
                let leader = move |_gen: u64| -> Result<CollectionSnapshot> {
                    std::thread::sleep(std::time::Duration::from_millis(400));
                    Ok(ok_snapshot(1))
                };
                collect_flighted_with_on(&tracker, &opts, &leader).unwrap();
            })
        };
        let t1 = run(opts_a);
        let t2 = run(opts_b);
        t1.join().unwrap();
        t2.join().unwrap();

        let events = drain_status(&rx);
        let phases: Vec<&str> = events.iter().map(|s| s.phase).collect();
        assert_eq!(
            phases,
            vec!["running", "succeeded", "running", "succeeded"],
            "排队者的 start 必须在前一轮终态之后: {events:?}"
        );
        let run_ids: Vec<u64> = events.iter().map(|s| s.run_id).collect();
        assert_eq!(
            run_ids,
            vec![1, 1, 2, 2],
            "两个领队各自一轮，排队不提前 start"
        );
        assert_eq!(events[0].revision + 1, events[1].revision);
        assert_eq!(events[1].revision + 1, events[2].revision);
        std::fs::remove_dir_all(&dir).ok();
    }

    /// 跟随者零转换：**双向握手**——领队注册航班后在闭包内阻塞等待放行；
    /// 主线程先确认航班已注册（跟随者因此必然以跟随者身份进入，不会先到
    /// 而自成领队），生成跟随者后再确认其已阻塞在**同一航班**的 wait_flight
    /// （按本 key 计数的等待者 ≥1——此时领队未放行，航班不可能先于跟随者
    /// 加入而结束），最后才放行领队。等待都有 30 秒超时；主线程失败退出时
    /// 发送端随之关闭、领队的等待立即解除并按错误收尾——任何一步失败都不
    /// 把测试挂在串行锁上。全程只有一对 start/end，共享同一结果。
    #[test]
    fn status_follower_creates_no_extra_transition() {
        let tracker = std::sync::Arc::new(CollectionStatusTracker::new());
        let (tx, rx) = std::sync::mpsc::channel();
        let _handle = tracker.register_observer(std::sync::Arc::new(StatusRecorder { tx }));
        let dir = tmp_dir("status-follower");
        let opts = opts(Some(dir.join("cache")), None, false);
        let key = collection_key(&opts);

        let (go_tx, go_rx) = std::sync::mpsc::channel::<()>();
        let t1 = {
            let tracker = tracker.clone();
            let o = opts.clone();
            std::thread::spawn(move || {
                let leader = move |_gen: u64| -> Result<CollectionSnapshot> {
                    match go_rx.recv_timeout(std::time::Duration::from_secs(30)) {
                        Ok(()) => Ok(ok_snapshot(5)),
                        Err(_) => Err(anyhow::anyhow!("握手未完成（测试保护）")),
                    }
                };
                collect_flighted_with_on(&tracker, &o, &leader).unwrap()
            })
        };
        // 握手第一段：领队已注册航班——此后同参调用必然以跟随者身份进入
        // wait_flight（注册者才可能是领队），不依赖线程调度顺序。
        {
            let deadline = std::time::Instant::now() + std::time::Duration::from_secs(30);
            while !INFLIGHT.lock().unwrap().contains_key(&key) {
                assert!(std::time::Instant::now() < deadline, "等待领队注册航班超时");
                std::thread::sleep(std::time::Duration::from_millis(1));
            }
        }
        let t2 = {
            let tracker = tracker.clone();
            let o = opts.clone();
            std::thread::spawn(move || {
                let leader = move |_gen: u64| -> Result<CollectionSnapshot> {
                    panic!("跟随者闭包不应被调用");
                };
                collect_flighted_with_on(&tracker, &o, &leader).unwrap()
            })
        };
        // 握手第二段：跟随者已阻塞在本航班的 wait_flight——这是"航班不会
        // 在跟随者加入前结束"的直接证据（领队此刻仍阻塞在放行等待上）。
        // 按本 key 计数，并行用例的等待者不计数。
        {
            let deadline = std::time::Instant::now() + std::time::Duration::from_secs(30);
            while flight_waiters_for_tests(&key) < 1 {
                assert!(
                    std::time::Instant::now() < deadline,
                    "等待跟随者进入航班超时"
                );
                std::thread::sleep(std::time::Duration::from_millis(1));
            }
        }
        go_tx.send(()).unwrap();
        let r1 = t1.join().unwrap();
        let r2 = t2.join().unwrap();
        assert_eq!(r1.generation, r2.generation, "跟随者复用同一航班结果");
        // 跟随者复用已发布结果，不产生新状态转换：只有领队的一对事件。
        let events = drain_status(&rx);
        let phases: Vec<&str> = events.iter().map(|s| s.phase).collect();
        assert_eq!(phases, vec!["running", "succeeded"]);
        assert_eq!(tracker.snapshot().run_id, 1, "跟随者不得推进 run_id");
        std::fs::remove_dir_all(&dir).ok();
    }
    #[test]
    fn n18_estimate_only_reports_no_unknown_tokens_and_mixed_separates_them() {
        // 复核项 6：真实计价结果贯穿汇总与明细 DTO。
        // (a) 纯估算（事件缺分档、候选有分档）：unknown token = 0，
        //     汇总不得声称「含未计价 token」。
        // (b) 真缺价（事件有分档、候选无分档）：unknown = 写总量。
        // (c) 两者混合：金额与 unknown 各自正确。
        let dir = tmp_dir("n18-est-unknown");
        let proj = dir.join("proj-n18u");
        std::fs::create_dir_all(&proj).unwrap();
        std::fs::write(
            proj.join("sess-n18u.jsonl"),
            concat!(
                // 估算：无 cache_creation 分项。
                r#"{"type":"assistant","timestamp":"2026-01-05T15:00:00.000Z","sessionId":"s-u","isSidechain":false,"message":{"id":"msg-est","model":"tiered","usage":{"input_tokens":0,"output_tokens":0,"cache_creation_input_tokens":2000000,"cache_read_input_tokens":0}}}"#,
                "\n",
                // 真缺价：分档齐全但模型无分档价。
                r#"{"type":"assistant","timestamp":"2026-01-05T13:00:00.000Z","sessionId":"s-u","isSidechain":false,"message":{"id":"msg-unp","model":"no-tier","usage":{"input_tokens":0,"output_tokens":0,"cache_creation_input_tokens":2000000,"cache_read_input_tokens":0,"cache_creation":{"ephemeral_5m_input_tokens":1000000,"ephemeral_1h_input_tokens":1000000}}}}"#,
                "\n",
            ),
        )
        .unwrap();
        let toml = dir.join("pricing.toml");
        std::fs::write(
            &toml,
            r#"[[model]]
prefix = "tiered"
input = 3.0
output = 15.0
cache_write = 3.75
cache_write_5m = 3.75
cache_write_1h = 6.0

[[model]]
prefix = "no-tier"
input = 3.0
output = 15.0
cache_write = 3.75
"#,
        )
        .unwrap();
        let cache = dir.join("cache");
        let opts = SummaryOptions {
            workbuddy_enabled: Some(false),
            workbuddy_ai_enabled: Some(false),
            antigravity_cli_enabled: Some(false),
            by: GroupBy::Day,
            claude_dir: Some(dir.clone()),
            codex_dir: Some(PathBuf::from("Z:/no-such-codex")),
            cache_dir: Some(cache.clone()),
            pricing_index: Some(cache.join("pricing-index.json")),
            pricing_path: Some(toml),
            openrouter_path: Some(PathBuf::from("Z:/no-such/or.json")),
            modelsdev_path: Some(PathBuf::from("Z:/no-such/md.json")),
            tz: Some("UTC".to_string()),
            refresh: true,
            ..Default::default()
        };
        let filter = EventFilter::default();
        let list = list_events(&opts, &filter).unwrap();
        assert_eq!(list.rows.len(), 2);
        let est = list.rows.iter().find(|r| r.model == "tiered").unwrap();
        let unp = list.rows.iter().find(|r| r.model == "no-tier").unwrap();
        let bde = est.cost_breakdown.as_ref().unwrap();
        assert!(bde.cache_write_split_estimated, "估算必须标示");
        assert!(!bde.complete, "估算不是完整精确费用");
        assert_eq!(bde.unknown.total(), 0, "估算不产生未计价 token");
        assert!(bde.cost_usd == "7.5".parse::<Decimal>().unwrap());
        let bdu = unp.cost_breakdown.as_ref().unwrap();
        assert!(!bdu.cache_write_split_estimated, "真缺价不是估算");
        assert_eq!(bdu.unknown.cache_write, 2_000_000);
        assert_eq!(bdu.cost_usd, Decimal::ZERO);
        let report = summary(&opts).unwrap();
        assert!(report.totals.cost_usd == "7.5".parse::<Decimal>().unwrap());
        assert_eq!(
            report.totals.unknown_tokens.cache_write, 2_000_000,
            "汇总 unknown 只含真缺价的写 token"
        );
        assert!(report.totals.unknown_pricing, "混合场景必须提示未计价");
        std::fs::remove_dir_all(&dir).ok();

        // 纯估算单独汇总：unknown = 0 且不得置位 unknown_pricing。
        let dir2 = tmp_dir("n18-est-only");
        let proj2 = dir2.join("proj-n18e");
        std::fs::create_dir_all(&proj2).unwrap();
        std::fs::write(
            proj2.join("sess.jsonl"),
            concat!(
                r#"{"type":"assistant","timestamp":"2026-01-05T15:00:00.000Z","sessionId":"s-e","isSidechain":false,"message":{"id":"msg-est2","model":"tiered","usage":{"input_tokens":0,"output_tokens":0,"cache_creation_input_tokens":2000000,"cache_read_input_tokens":0}}}"#,
                "\n",
            ),
        )
        .unwrap();
        let toml2 = dir2.join("pricing.toml");
        std::fs::write(
            &toml2,
            r#"[[model]]
prefix = "tiered"
input = 3.0
output = 15.0
cache_write = 3.75
cache_write_5m = 3.75
cache_write_1h = 6.0
"#,
        )
        .unwrap();
        let cache2 = dir2.join("cache");
        let opts2 = SummaryOptions {
            workbuddy_enabled: Some(false),
            workbuddy_ai_enabled: Some(false),
            antigravity_cli_enabled: Some(false),
            by: GroupBy::Day,
            claude_dir: Some(dir2.clone()),
            codex_dir: Some(PathBuf::from("Z:/no-such-codex")),
            cache_dir: Some(cache2.clone()),
            pricing_index: Some(cache2.join("pricing-index.json")),
            pricing_path: Some(toml2),
            openrouter_path: Some(PathBuf::from("Z:/no-such/or.json")),
            modelsdev_path: Some(PathBuf::from("Z:/no-such/md.json")),
            tz: Some("UTC".to_string()),
            refresh: true,
            ..Default::default()
        };
        let report2 = summary(&opts2).unwrap();
        assert!(report2.totals.cost_usd == "7.5".parse::<Decimal>().unwrap());
        assert_eq!(report2.totals.unknown_tokens.total(), 0);
        assert!(
            !report2.totals.unknown_pricing,
            "纯估算不得显示「含未计价 token」"
        );
        std::fs::remove_dir_all(&dir2).ok();
    }

    /// N18 复核项 5：用真实 report 入口跑一个隔离场景，返回目录与汇总/明细。
    fn n18_report_case(
        tag: &str,
        pricing: &str,
        usage_lines: &str,
    ) -> (PathBuf, SummaryReport, EventList) {
        let dir = tmp_dir(tag);
        let proj = dir.join("proj");
        std::fs::create_dir_all(&proj).unwrap();
        std::fs::write(proj.join("sess.jsonl"), usage_lines).unwrap();
        let toml = dir.join("pricing.toml");
        std::fs::write(&toml, pricing).unwrap();
        let cache = dir.join("cache");
        let opts = SummaryOptions {
            workbuddy_enabled: Some(false),
            workbuddy_ai_enabled: Some(false),
            antigravity_cli_enabled: Some(false),
            by: GroupBy::Day,
            claude_dir: Some(dir.clone()),
            codex_dir: Some(PathBuf::from("Z:/no-such-codex")),
            cache_dir: Some(cache.clone()),
            pricing_index: Some(cache.join("pricing-index.json")),
            pricing_path: Some(toml),
            openrouter_path: Some(PathBuf::from("Z:/no-such/or.json")),
            modelsdev_path: Some(PathBuf::from("Z:/no-such/md.json")),
            tz: Some("UTC".to_string()),
            refresh: true,
            ..Default::default()
        };
        let report = summary(&opts).unwrap();
        let list = list_events(&opts, &EventFilter::default()).unwrap();
        (dir, report, list)
    }

    #[test]
    fn n18_summary_discloses_split_estimated_independently_of_unpriced() {
        let estimate_line = r#"{"type":"assistant","timestamp":"2026-01-05T15:00:00.000Z","sessionId":"s","isSidechain":false,"message":{"id":"e","model":"tiered","usage":{"input_tokens":0,"output_tokens":0,"cache_creation_input_tokens":2000000,"cache_read_input_tokens":0}}}"#;
        let unpriced_line = r#"{"type":"assistant","timestamp":"2026-01-05T13:00:00.000Z","sessionId":"s","isSidechain":false,"message":{"id":"u","model":"no-tier","usage":{"input_tokens":0,"output_tokens":0,"cache_creation_input_tokens":2000000,"cache_read_input_tokens":0,"cache_creation":{"ephemeral_5m_input_tokens":1000000,"ephemeral_1h_input_tokens":1000000}}}}"#;
        let zero_line = r#"{"type":"assistant","timestamp":"2026-01-05T11:00:00.000Z","sessionId":"s","isSidechain":false,"message":{"id":"z","model":"zero","usage":{"input_tokens":0,"output_tokens":0,"cache_creation_input_tokens":2000000,"cache_read_input_tokens":0}}}"#;
        let tiered_pricing = r#"[[model]]
prefix = "tiered"
input = 3.0
output = 15.0
cache_write = 3.75
cache_write_5m = 3.75
cache_write_1h = 6.0
"#;
        let plain_pricing = r#"[[model]]
prefix = "no-tier"
input = 3.0
output = 15.0
cache_write = 3.75
"#;
        let zero_pricing = r#"[[model]]
prefix = "zero"
input = 3.0
output = 15.0
cache_write = 0.0
cache_write_5m = 0.0
cache_write_1h = 6.0
"#;

        // (a) 纯估算：estimated=true、unknown_pricing=false、unknown=0；
        // reason 可能是 highest_partial_cost，但事件写 token 已计价。
        let (d, report, list) =
            n18_report_case("n18-sum-est", tiered_pricing, &format!("{estimate_line}\n"));
        assert!(report.totals.cache_write_split_estimated);
        assert!(!report.totals.unknown_pricing);
        assert_eq!(report.totals.unknown_tokens.total(), 0);
        assert!(report.totals.cost_usd == "7.5".parse::<Decimal>().unwrap());
        assert_eq!(report.totals.tokens.cache_write, 2_000_000);
        let bd = list.rows[0].cost_breakdown.as_ref().unwrap();
        assert_eq!(bd.matched.reason, "highest_partial_cost");
        assert!(bd.cache_write_split_estimated && !bd.complete);
        assert_eq!(bd.unknown.total(), 0);
        let row_sum = list
            .rows
            .iter()
            .filter_map(|r| r.cost_usd.as_ref())
            .fold(Decimal::ZERO, |sum, cost| sum.checked_add(cost).unwrap());
        assert!(report.totals.cost_usd == row_sum);
        std::fs::remove_dir_all(&d).ok();

        // (b) 纯缺价：estimated=false、unknown_pricing=true。
        let (d, report, _) = n18_report_case(
            "n18-sum-unpriced",
            plain_pricing,
            &format!("{unpriced_line}\n"),
        );
        assert!(!report.totals.cache_write_split_estimated);
        assert!(report.totals.unknown_pricing);
        assert_eq!(report.totals.unknown_tokens.cache_write, 2_000_000);
        assert_eq!(report.totals.tokens.cache_write, 2_000_000);
        std::fs::remove_dir_all(&d).ok();

        // (c) 混合：两个状态同时为真，金额只含估算请求。
        let mixed_pricing = format!("{tiered_pricing}\n{plain_pricing}");
        let (d, report, list) = n18_report_case(
            "n18-sum-mixed",
            &mixed_pricing,
            &format!("{estimate_line}\n{unpriced_line}\n"),
        );
        assert!(report.totals.cache_write_split_estimated);
        assert!(report.totals.unknown_pricing);
        assert!(report.totals.cost_usd == "7.5".parse::<Decimal>().unwrap());
        assert_eq!(report.totals.unknown_tokens.cache_write, 2_000_000);
        assert_eq!(report.totals.tokens.cache_write, 4_000_000);
        let row_sum = list
            .rows
            .iter()
            .filter_map(|r| r.cost_usd.as_ref())
            .fold(Decimal::ZERO, |sum, cost| sum.checked_add(cost).unwrap());
        assert!(report.totals.cost_usd == row_sum);
        std::fs::remove_dir_all(&d).ok();

        // (d) 合并价显式 0、1h 有价：estimated=true 但金额 0、无未计价。
        let (d, report, _) =
            n18_report_case("n18-sum-zero", zero_pricing, &format!("{zero_line}\n"));
        assert!(report.totals.cache_write_split_estimated);
        assert!(!report.totals.unknown_pricing);
        assert_eq!(report.totals.unknown_tokens.total(), 0);
        assert_eq!(report.totals.cost_usd, Decimal::ZERO);
        assert_eq!(report.totals.tokens.cache_write, 2_000_000);
        std::fs::remove_dir_all(&d).ok();
    }
}

/// B4 测试：解析期间文件被追加 → 指纹复核失败 → 不写成功缓存。
/// （独立测试模块，避免与上方 tests 的助手命名冲突。）
#[cfg(test)]
mod collect_stability_tests {
    use super::*;
    use std::path::Path;

    fn tmp_dir(tag: &str) -> PathBuf {
        let d = std::env::temp_dir().join(format!("tokenscope-b4-{tag}-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&d);
        std::fs::create_dir_all(&d).unwrap();
        d
    }

    struct AppendMock {
        root: PathBuf,
        file: PathBuf,
    }

    impl Source for AppendMock {
        fn agent(&self) -> AgentKind {
            AgentKind::Codex
        }

        fn root(&self) -> &Path {
            &self.root
        }

        fn discover_with_errors(&self) -> (Vec<PathBuf>, Vec<String>) {
            (vec![self.file.clone()], Vec::new())
        }

        fn parse_file(&self, path: &Path) -> crate::source::FileParse {
            // 模拟"解析期间日志被源工具追加"：解析中追加一行，返回的是
            // 追加前内容的解析结果。
            use std::io::Write as _;
            let mut f = std::fs::OpenOptions::new().append(true).open(path).unwrap();
            writeln!(f, r#"{{"appended":true}}"#).unwrap();
            let stats = CollectStats {
                lines_seen: 1,
                events: 1,
                ..CollectStats::default()
            };
            crate::source::FileParse {
                stats,
                events: vec![UsageEvent {
                    ts: "2026-07-17T15:00:00Z".parse().unwrap(),
                    agent: AgentKind::Codex,
                    model: "m".into(),
                    session_id: "s".into(),
                    project: "p".into(),
                    session_initial_cwd: None,
                    event_cwd: None,
                    record_id: String::new(),
                    claude_copy: None,
                    codex_response: None,
                    codex_legacy_origin: None,
                    line: 0,
                    source_path: String::new(),
                    input_tokens: 1,
                    output_tokens: 1,
                    cache_write_tokens: 0,
                    cache_read_tokens: 0,
                    cache_write_5m: 0,
                    cache_write_1h: 0,
                    cache_write_split_known: false,
                }],
                ..crate::source::FileParse::default()
            }
        }
    }

    #[test]
    fn test_append_during_parse_not_cached_as_complete() {
        let dir = tmp_dir("append-stability");
        let root = dir.join("codex");
        std::fs::create_dir_all(&root).unwrap();
        let file = root.join("rollout-x.jsonl");
        std::fs::write(&file, "{}\n").unwrap();
        let opts = SummaryOptions {
            workbuddy_enabled: Some(false),
            workbuddy_ai_enabled: Some(false),
            antigravity_cli_enabled: Some(false),
            agent: Some(AgentKind::Codex),
            cache_dir: Some(dir.join("cache")),
            pricing_index: Some(dir.join("idx.json")),
            pricing_path: Some(dir.join("no-pricing.toml")),
            openrouter_path: Some(PathBuf::from("Z:/no-such/openrouter-snapshot.json")),
            modelsdev_path: Some(PathBuf::from("Z:/no-such/modelsdev-snapshot.json")),
            tz: Some("Asia/Shanghai".to_string()),
            ..Default::default()
        };
        let sources: Vec<Box<dyn Source>> = vec![Box::new(AppendMock {
            root: root.clone(),
            file: file.clone(),
        })];
        let c = collect_all_with_sources_for_test(sources, &opts).unwrap();
        assert_eq!(c.events.len(), 1, "解析结果正常入账");
        assert!(
            c.warnings.iter().any(|w| w.contains("本轮不登记指纹")),
            "应有文件变化警告: {:?}",
            c.warnings
        );
        // 关键断言：不稳定文件绝不能配上"追加后"的指纹写成成功登记——
        // 否则此后永远命中这份缺尾数据。
        let info = cache_stats(opts.cache_dir.clone()).unwrap();
        assert_eq!(info.files, 0, "采集期间变化的文件不得登记指纹");
        std::fs::remove_dir_all(&dir).ok();
    }

    /// 计数 Mock：统计 parse_file 调用次数（no_reparse 验证）。
    struct CountingMock {
        root: PathBuf,
        file: PathBuf,
        parses: std::sync::Arc<std::sync::atomic::AtomicUsize>,
    }

    impl Source for CountingMock {
        fn agent(&self) -> AgentKind {
            AgentKind::Codex
        }

        fn root(&self) -> &Path {
            &self.root
        }

        fn discover_with_errors(&self) -> (Vec<PathBuf>, Vec<String>) {
            (vec![self.file.clone()], Vec::new())
        }

        fn parse_file(&self, _path: &Path) -> crate::source::FileParse {
            self.parses
                .fetch_add(1, std::sync::atomic::Ordering::Relaxed);
            let stats = CollectStats {
                lines_seen: 1,
                events: 1,
                ..CollectStats::default()
            };
            crate::source::FileParse {
                stats,
                events: vec![UsageEvent {
                    ts: "2026-07-17T15:00:00Z".parse().unwrap(),
                    agent: AgentKind::Codex,
                    model: "m".into(),
                    session_id: "s".into(),
                    project: "p".into(),
                    session_initial_cwd: None,
                    event_cwd: None,
                    record_id: String::new(),
                    claude_copy: None,
                    codex_response: None,
                    codex_legacy_origin: None,
                    line: 0,
                    source_path: String::new(),
                    input_tokens: 1,
                    output_tokens: 1,
                    cache_write_tokens: 0,
                    cache_read_tokens: 0,
                    cache_write_5m: 0,
                    cache_write_1h: 0,
                    cache_write_split_known: false,
                }],
                ..crate::source::FileParse::default()
            }
        }
    }

    #[test]
    fn test_filter_switch_no_reparse() {
        // D4：筛选切换后同参采集走缓存命中，不重复解析（缓存纯优化）。
        let dir = tmp_dir("no-reparse");
        let root = dir.join("codex");
        std::fs::create_dir_all(&root).unwrap();
        let file = root.join("rollout-x.jsonl");
        std::fs::write(&file, "{ }").unwrap();
        let parses = std::sync::Arc::new(std::sync::atomic::AtomicUsize::new(0));
        let opts = SummaryOptions {
            workbuddy_enabled: Some(false),
            workbuddy_ai_enabled: Some(false),
            antigravity_cli_enabled: Some(false),
            agent: Some(AgentKind::Codex),
            cache_dir: Some(dir.join("cache")),
            pricing_index: Some(dir.join("idx.json")),
            pricing_path: Some(dir.join("no-pricing.toml")),
            openrouter_path: Some(PathBuf::from("Z:/no-such/openrouter-snapshot.json")),
            modelsdev_path: Some(PathBuf::from("Z:/no-such/modelsdev-snapshot.json")),
            tz: Some("Asia/Shanghai".to_string()),
            ..Default::default()
        };
        let mk_sources = || {
            vec![Box::new(CountingMock {
                root: root.clone(),
                file: file.clone(),
                parses: parses.clone(),
            }) as Box<dyn Source>]
        };
        collect_all_with_sources(mk_sources(), &opts, 0).unwrap();
        let after_first = parses.load(std::sync::atomic::Ordering::Relaxed);
        assert_eq!(after_first, 1);
        collect_all_with_sources(mk_sources(), &opts, 1).unwrap();
        assert_eq!(
            parses.load(std::sync::atomic::Ordering::Relaxed),
            after_first,
            "第二次采集必须缓存命中，不得重复解析"
        );
        std::fs::remove_dir_all(&dir).ok();
    }

    // ── U01：四组时间参数与两种边界模式 ───────────────────────────────

    /// 时间参数测试用的隔离选项：只解析冻结边界、不采集；`cache_dir` /
    /// `pricing_index` 仍注入临时根（密闭性约定：测试绝不落回真实数据目录）。
    fn time_opts(tag: &str) -> SummaryOptions {
        let dir = tmp_dir(tag);
        SummaryOptions {
            workbuddy_enabled: Some(false),
            workbuddy_ai_enabled: Some(false),
            antigravity_cli_enabled: Some(false),
            cache_dir: Some(dir.clone()),
            pricing_index: Some(dir.join("pricing-index.json")),
            pricing_path: Some(dir.join("no-pricing.toml")),
            openrouter_path: Some(dir.join("no-openrouter.json")),
            modelsdev_path: Some(dir.join("no-modelsdev.json")),
            antigravity_cli_dir: Some(dir.join("no-antigravity")),
            tz: Some("Asia/Shanghai".to_string()),
            ..Default::default()
        }
    }

    fn zoned(s: &str) -> jiff::Zoned {
        s.parse().unwrap()
    }

    fn date(s: &str) -> jiff::civil::Date {
        s.parse().unwrap()
    }

    /// U01：四组时间参数两两互斥——冲突必须报错，并指明是哪两组。
    #[test]
    fn time_bounds_rejects_conflicting_time_groups() {
        let as_of = zoned("2026-08-02T12:00:00+08:00[Asia/Shanghai]");

        let mut days_and_range = time_opts("tb-conflict-1");
        days_and_range.days = Some(7);
        days_and_range.from = Some("2026-08-01".to_string());

        let mut days_and_rolling = time_opts("tb-conflict-2");
        days_and_rolling.days = Some(7);
        days_and_rolling.rolling_hours = Some(24);

        let mut days_and_custom = time_opts("tb-conflict-3");
        days_and_custom.days = Some(7);
        days_and_custom.start_at = Some("2026-08-01T09:00".to_string());
        days_and_custom.until_now = true;

        let mut range_and_rolling = time_opts("tb-conflict-4");
        range_and_rolling.to = Some("2026-08-01".to_string());
        range_and_rolling.rolling_hours = Some(24);

        let mut range_and_custom = time_opts("tb-conflict-5");
        range_and_custom.from = Some("2026-08-01".to_string());
        range_and_custom.start_at = Some("2026-08-01T09:00".to_string());
        range_and_custom.end_at = Some("2026-08-01T18:00".to_string());

        let mut rolling_and_custom = time_opts("tb-conflict-6");
        rolling_and_custom.rolling_hours = Some(24);
        rolling_and_custom.start_at = Some("2026-08-01T09:00".to_string());
        rolling_and_custom.end_at = Some("2026-08-01T18:00".to_string());

        for (a, b, o) in [
            ("days", "from/to", days_and_range),
            ("days", "rolling_hours", days_and_rolling),
            ("days", "until_now", days_and_custom),
            ("from/to", "rolling_hours", range_and_rolling),
            ("from/to", "start_at", range_and_custom),
            ("rolling_hours", "end_at", rolling_and_custom),
        ] {
            let err = TimeBounds::resolve(&o, &as_of).unwrap_err().to_string();
            assert!(
                err.contains(a) && err.contains(b),
                "冲突 {a} × {b} 的错误必须指明两组：{err}"
            );
        }
    }

    /// U01：滚动窗口只支持 24 小时；自定义区间必须给出起点与终点。
    #[test]
    fn time_bounds_rejects_unsupported_rolling_and_incomplete_custom_ranges() {
        let as_of = zoned("2026-08-02T12:00:00+08:00[Asia/Shanghai]");

        for hours in [1u32, 12, 25, 48] {
            let mut o = time_opts("tb-rolling");
            o.rolling_hours = Some(hours);
            let err = TimeBounds::resolve(&o, &as_of).unwrap_err().to_string();
            assert!(err.contains("24"), "滚动窗口只支持 24 小时：{err}");
        }

        // start_at 有、end_at 缺、until_now=false：终点不明。
        let mut missing_end = time_opts("tb-custom-1");
        missing_end.start_at = Some("2026-08-01T09:00".to_string());
        assert!(TimeBounds::resolve(&missing_end, &as_of).is_err());

        // 只给 end_at：起点不明。
        let mut missing_start = time_opts("tb-custom-2");
        missing_start.end_at = Some("2026-08-01T18:00".to_string());
        assert!(TimeBounds::resolve(&missing_start, &as_of).is_err());

        // 只给 until_now：起点不明。
        let mut only_until = time_opts("tb-custom-3");
        only_until.until_now = true;
        assert!(TimeBounds::resolve(&only_until, &as_of).is_err());

        // end_at 与 until_now 同时给出：终点二义。
        let mut two_ends = time_opts("tb-custom-4");
        two_ends.start_at = Some("2026-08-01T09:00".to_string());
        two_ends.end_at = Some("2026-08-01T18:00".to_string());
        two_ends.until_now = true;
        assert!(TimeBounds::resolve(&two_ends, &as_of).is_err());
    }

    /// U01：`start >= end_exclusive` 与"起点在未来"必须报错；非法格式报错。
    #[test]
    fn time_bounds_rejects_reversed_or_future_instant_ranges() {
        let as_of = zoned("2026-08-02T12:00:00+08:00[Asia/Shanghai]");
        let mk = |start: &str, end: &str| {
            let mut o = time_opts("tb-instant-bad");
            o.start_at = Some(start.to_string());
            o.end_at = Some(end.to_string());
            o
        };

        // 起点晚于终点：本地 11:00 > 本地(10:30) + 1 分钟。
        let err = TimeBounds::resolve(&mk("2026-08-02T11:00", "2026-08-02T10:30"), &as_of)
            .unwrap_err()
            .to_string();
        assert!(err.contains("起点"), "起点晚于终点的错误要说清：{err}");
        // 起点恰落在 end_exclusive 上（10:59 + 1 分钟 = 11:00）同样拒绝。
        assert!(TimeBounds::resolve(&mk("2026-08-02T11:00", "2026-08-02T10:59"), &as_of).is_err());
        // 起点晚于本次查询冻结的时间基准。
        let err = TimeBounds::resolve(&mk("2026-08-02T12:30", "2026-08-02T13:00"), &as_of)
            .unwrap_err()
            .to_string();
        assert!(
            err.contains("起点") && err.contains("2026-08-02T12:00"),
            "起点在未来的错误必须给出基准：{err}"
        );
        // 起点格式非法。
        assert!(TimeBounds::resolve(&mk("2026/08/02 09:00", "2026-08-02T18:00"), &as_of).is_err());
    }

    /// U01：整日对齐检测（本地时刻上判断）——00:00–23:59 / 00:00 至今转自然日模式。
    #[test]
    fn time_bounds_detects_whole_day_alignment() {
        let as_of = zoned("2026-08-02T12:00:00+08:00[Asia/Shanghai]");
        let mk = |start: &str, end: Option<&str>, until_now: bool| {
            let mut o = time_opts("tb-align");
            o.start_at = Some(start.to_string());
            o.end_at = end.map(str::to_string);
            o.until_now = until_now;
            o
        };

        let b = TimeBounds::resolve(
            &mk("2026-08-01T00:00", Some("2026-08-01T23:59"), false),
            &as_of,
        )
        .unwrap();
        assert!(
            matches!(b, TimeBounds::Days { .. }),
            "00:00–23:59 应为自然日模式"
        );
        assert_eq!(
            b.parts(),
            (Some(date("2026-08-01")), Some(date("2026-08-01")))
        );

        let b = TimeBounds::resolve(&mk("2026-08-01T00:00", None, true), &as_of).unwrap();
        assert!(
            matches!(b, TimeBounds::Days { .. }),
            "00:00 至今应为自然日模式"
        );
        assert_eq!(
            b.parts(),
            (Some(date("2026-08-01")), Some(date("2026-08-02")))
        );

        for (start, end, until) in [
            ("2026-08-01T00:01", Some("2026-08-01T23:59"), false),
            ("2026-08-01T00:00", Some("2026-08-01T23:58"), false),
            ("2026-08-01T00:00", Some("2026-08-02T00:00"), false),
            ("2026-08-01T09:00", None, true),
        ] {
            let b = TimeBounds::resolve(&mk(start, end, until), &as_of).unwrap();
            assert!(
                matches!(b, TimeBounds::Instant { .. }),
                "{start}–{end:?}（until_now={until}）应为时刻模式"
            );
        }

        // 起点晚于今天：整日检测不能绕过"起点在未来"的校验。
        assert!(TimeBounds::resolve(&mk("2026-08-03T00:00", None, true), &as_of).is_err());
    }

    /// U01：本地时刻 → 时刻一律用 `compatible`（间隙往后取、折叠取较早）。
    #[test]
    fn time_bounds_uses_compatible_disambiguation_for_local_minutes() {
        let as_of = zoned("2026-11-01T23:00:00-05:00[America/New_York]");
        let mk = |start: &str, end: &str| {
            let mut o = time_opts("tb-dst");
            o.tz = Some("America/New_York".to_string());
            o.start_at = Some(start.to_string());
            o.end_at = Some(end.to_string());
            o
        };

        // 春季前跳：本地 02:30 不存在 → 取跳变之后（03:30 EDT, UTC-4）= 07:30Z。
        match TimeBounds::resolve(&mk("2026-03-08T02:30", "2026-03-08T04:00"), &as_of).unwrap() {
            TimeBounds::Instant {
                start,
                end_exclusive,
                ..
            } => {
                assert_eq!(start.to_string(), "2026-03-08T07:30:00Z");
                assert_eq!(
                    end_exclusive.unwrap().to_string(),
                    "2026-03-08T08:01:00Z",
                    "end_exclusive = 本地 04:01 换算（EDT）"
                );
            }
            other => panic!("必须是时刻模式：{other:?}"),
        }
        // 间隙里被"往后取"的起点会晚于同段内的终点 → 区间为空，必须报错
        // （换算不做特殊补偿，宁可拒绝也不悄悄算出一个倒置区间）。
        assert!(
            TimeBounds::resolve(&mk("2026-03-08T02:30", "2026-03-08T03:00"), &as_of).is_err(),
            "起点按 compatible 取到 03:30，晚于 03:00 的终点，应报错"
        );

        // 秋季折叠：本地 01:30 出现两次 → 取较早（EDT, UTC-4）= 05:30Z；
        // 结束于 01:59 → 先在本地加 1 分钟得 02:00（EST, UTC-5）= 07:00Z。
        match TimeBounds::resolve(&mk("2026-11-01T01:30", "2026-11-01T01:59"), &as_of).unwrap() {
            TimeBounds::Instant {
                start,
                end_exclusive,
                end_local,
                ..
            } => {
                assert_eq!(start.to_string(), "2026-11-01T05:30:00Z");
                assert_eq!(
                    end_exclusive.unwrap().to_string(),
                    "2026-11-01T07:00:00Z",
                    "结束于 01:59 时 end_exclusive = 本地 02:00 换算"
                );
                assert_eq!(end_local, "2026-11-01T01:59");
            }
            other => panic!("必须是时刻模式：{other:?}"),
        }
    }

    /// U01：两种模式都排除晚于 `as_of` 的记录；全部时间不设范围。
    #[test]
    fn time_bounds_matches_excludes_records_after_as_of_in_both_modes() {
        let tz = jiff::tz::TimeZone::get("Asia/Shanghai").unwrap();
        let as_of = zoned("2026-08-02T12:00:00+08:00[Asia/Shanghai]");
        let at = |s: &str| -> jiff::Timestamp { s.parse().unwrap() };

        // 自然日模式：同一天内、晚于 as_of 的记录同样被排除。
        let days = SummaryOptions {
            workbuddy_enabled: Some(false),
            workbuddy_ai_enabled: Some(false),
            antigravity_cli_enabled: Some(false),
            days: Some(1),
            ..time_opts("tb-match-days")
        };
        let b = TimeBounds::resolve(&days, &as_of).unwrap();
        assert!(
            b.matches(at("2026-08-02T10:00:00+08:00"), &tz),
            "当天且早于 as_of"
        );
        assert!(
            b.matches(at("2026-08-02T12:00:00+08:00"), &tz),
            "等于 as_of 仍纳入"
        );
        assert!(
            !b.matches(at("2026-08-02T12:00:01+08:00"), &tz),
            "自然日模式必须排除晚于 as_of 的记录"
        );
        assert!(
            !b.matches(at("2026-08-01T20:00:00+08:00"), &tz),
            "昨天不在近 1 天内"
        );

        // 时刻模式：区间内但晚于 as_of 的记录同样被排除。
        let inst = SummaryOptions {
            workbuddy_enabled: Some(false),
            workbuddy_ai_enabled: Some(false),
            antigravity_cli_enabled: Some(false),
            start_at: Some("2026-08-02T09:00".to_string()),
            end_at: Some("2026-08-02T23:59".to_string()),
            ..time_opts("tb-match-inst")
        };
        let b = TimeBounds::resolve(&inst, &as_of).unwrap();
        assert!(b.matches(at("2026-08-02T11:59:00+08:00"), &tz));
        assert!(
            !b.matches(at("2026-08-02T12:30:00+08:00"), &tz),
            "晚于 as_of"
        );
        assert!(!b.matches(at("2026-08-02T08:00:00+08:00"), &tz), "早于起点");

        // 24h 窗口是闭区间：起点与 as_of 都在内。
        let rolling = SummaryOptions {
            workbuddy_enabled: Some(false),
            workbuddy_ai_enabled: Some(false),
            antigravity_cli_enabled: Some(false),
            rolling_hours: Some(24),
            ..time_opts("tb-match-rolling")
        };
        let b = TimeBounds::resolve(&rolling, &as_of).unwrap();
        assert!(
            b.matches(at("2026-08-01T12:00:00+08:00"), &tz),
            "窗口起点闭区间"
        );
        assert!(
            b.matches(at("2026-08-02T12:00:00+08:00"), &tz),
            "窗口终点闭区间"
        );
        assert!(!b.matches(at("2026-08-01T11:59:00+08:00"), &tz));
        assert!(!b.matches(at("2026-08-02T12:00:01+08:00"), &tz));

        // 全部时间：无范围，也不做 as_of 截断。
        let unbounded = TimeBounds::resolve(&time_opts("tb-match-all"), &as_of).unwrap();
        assert!(unbounded.is_unbounded());
        assert_eq!(unbounded.parts(), (None, None));
        assert!(
            unbounded.matches(at("2026-08-02T20:00:00+08:00"), &tz),
            "全部时间不排除任何已保存记录"
        );
    }
}

/// RC05：保留字节记账的单元契约（受检加法、按容量计）。
/// 运行：`cargo test --offline collect --lib`（`retained_bytes` 名称含 collect 前缀的用例）。
#[cfg(test)]
mod retained_bytes {
    use super::retained::*;

    #[test]
    fn collect_retained_byte_count_rejects_overflow() {
        let mut n = ByteCount::default();
        n.add(usize::MAX).unwrap();
        assert!(
            n.add(1).is_err(),
            "受检加法溢出必须显式报错，绝不回绕成小值"
        );
        assert_eq!(n.get(), usize::MAX, "失败不改变已累计值");
    }

    #[test]
    fn collect_retained_string_bytes_are_capacity_based() {
        // 长字符串按**容量**计（分配即占用）：3 字节内容 + 4 KiB 容量。
        let mut s = String::with_capacity(4096);
        s.push_str("abc");
        let charged = string_bytes(&s).unwrap();
        assert!(charged >= 4096, "按容量计而非 len：{charged}");
        assert_eq!(opt_string_bytes(&None).unwrap(), 0);
        assert!(opt_string_bytes(&Some(s)).unwrap() >= 4096);
    }

    #[test]
    fn collect_retained_vec_bytes_scale_with_capacity() {
        let v: Vec<u64> = Vec::with_capacity(100);
        let charged = vec_bytes(&v).unwrap();
        assert!(charged >= 800, "容量 × 元素大小：{charged}");
        let s: Vec<String> = Vec::with_capacity(2);
        assert!(strings_bytes(&s).unwrap() >= 2 * std::mem::size_of::<String>());
    }

    /// B02：新增的目录上下文字段必须计入保留字节——只改模型漏改记账会让
    /// 预算低估，正是 RC05 禁止的情况。断言在顶层 tests 模块（那里可见
    /// `CollectionSnapshot` 与 `collection_retained_bytes`）：
    /// `new_cwd_fields_are_in_memory_budget`。

    #[test]
    fn collect_retained_leaf_helpers_reject_overflow_not_saturate() {
        // RC05：叶子助手也必须**受检**——夹取（saturating）会把一次超大保留
        // 量报成"等于 usize::MAX 以内的小值"，让预算准入放行更大的快照。
        assert!(
            capacity_bytes(usize::MAX, 2).is_err(),
            "容量×元素溢出必须显式报错"
        );
        assert!(capacity_bytes(usize::MAX, 1).is_err(), "加分配开销同样受检");
        // 正常值仍给出精确结果
        assert_eq!(capacity_bytes(3, 4).unwrap(), 3 * 4 + ALLOC_OVERHEAD);
    }
}
