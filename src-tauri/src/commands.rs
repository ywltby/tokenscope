//! Tauri commands：参数校验 + 调用 report 管线，零业务逻辑。

use anyhow::Context;
use serde::Serialize;
use tauri::Manager;
#[cfg(not(feature = "acceptance"))]
use tauri_plugin_autostart::ManagerExt as AutostartManagerExt;
use tauri_plugin_opener::OpenerExt;
use tokenscope::aggregate::GroupBy;
use tokenscope::model::AgentKind;
use tokenscope::modelsdev;
use tokenscope::openrouter;
use tokenscope::pricing::Pricing;
use tokenscope::report::{
    CacheInfo, EventFilter, EventList, SourceStatus, SummaryOptions, SummaryReport,
    cache_stats as cache_stats_impl, modelsdev_file_path, openrouter_file_path, pricing_file_path,
    rebuild_cache as rebuild_cache_impl, source_status_with, summary, view_cache_path,
};
use tokenscope::settings::{CloseAction, Settings};

use crate::privacy;

pub fn parse_by(by: &str) -> Result<GroupBy, String> {
    match by {
        "day" => Ok(GroupBy::Day),
        "model" => Ok(GroupBy::Model),
        "project" => Ok(GroupBy::Project),
        "agent" => Ok(GroupBy::Agent),
        other => Err(format!("未知聚合维度: {other}")),
    }
}

pub fn parse_agent(agent: Option<&str>) -> Result<Option<AgentKind>, String> {
    match agent {
        None | Some("all") => Ok(None),
        Some("claude") => Ok(Some(AgentKind::ClaudeCode)),
        Some("codex") => Ok(Some(AgentKind::Codex)),
        Some("workbuddy") => Ok(Some(AgentKind::WorkBuddy)),
        Some("workbuddy-ai") => Ok(Some(AgentKind::WorkBuddyAi)),
        Some("antigravity-cli") => Ok(Some(AgentKind::AntigravityCli)),
        Some(other) => Err(format!("未知 agent: {other}")),
    }
}

/// 来源管理接口的 agent 字符串解析（必填形态）；WB01 起集中在一处，
/// 应用列表扩展时只改这里与 `parse_agent`。
pub(crate) fn parse_agent_str(agent: &str) -> anyhow::Result<AgentKind> {
    match agent {
        "claude" => Ok(AgentKind::ClaudeCode),
        "codex" => Ok(AgentKind::Codex),
        "workbuddy" => Ok(AgentKind::WorkBuddy),
        "workbuddy-ai" => Ok(AgentKind::WorkBuddyAi),
        "antigravity-cli" => Ok(AgentKind::AntigravityCli),
        other => Err(anyhow::anyhow!("未知 agent: {other}")),
    }
}

/// 按应用写回来源配置（槽位未配置时新建 Some）。
pub(crate) fn set_source_config(
    s: &mut tokenscope::settings::Settings,
    kind: AgentKind,
    cfg: tokenscope::settings::SourceConfig,
) -> anyhow::Result<()> {
    match kind {
        AgentKind::ClaudeCode => s.sources.claude = Some(cfg),
        AgentKind::Codex => s.sources.codex = Some(cfg),
        AgentKind::WorkBuddy => s.sources.workbuddy = Some(cfg),
        AgentKind::WorkBuddyAi => s.sources.workbuddy_ai = Some(cfg),
        AgentKind::AntigravityCli => s.sources.antigravity_cli = Some(cfg),
    }
    Ok(())
}

/// **主线程纪律（用户反馈启动卡顿的根因）**：Tauri v2 的同步 command 在
/// 主线程执行，扫描/解析/缓存/网络等重活一律 `async` + `spawn_blocking`
/// 丢到后台线程池，GUI 主线程零阻塞。
// 参数面由 IPC 契约决定（每个筛选项一个 invoke 参数），非设计膨胀。
#[allow(clippy::too_many_arguments)]
#[tauri::command]
pub async fn summarize(
    app: tauri::AppHandle,
    by: String,
    days: Option<u32>,
    agent: Option<String>,
    tz: Option<String>,
    from: Option<String>,
    to: Option<String>,
    rollups: Option<String>,
) -> Result<SummaryReport, String> {
    // P02：业务闸门——未同意（非 Ready）时不进入采集/解析/缓存/网络。
    privacy::require_ready(&privacy::state_of(&app))?;
    // 旧入口不带 U01 的时间预设参数（界面用 query_begin）；四组时间参数
    // 仍由 days/from/to 三个既有参数表达。
    let opts = query_opts(
        &by, agent, days, tz, from, to, rollups, None, None, None, None,
    )?;
    run_blocking("summarize", move || summary(&opts)).await
}

/// 逐请求明细（M7）：与 summary 共用采集与去重路径。
// 参数面由 IPC 契约决定（每个筛选项一个 invoke 参数），非设计膨胀。
#[allow(clippy::too_many_arguments)]
#[tauri::command]
pub async fn list_events(
    app: tauri::AppHandle,
    agent: Option<String>,
    days: Option<u32>,
    model: Option<String>,
    project: Option<String>,
    day: Option<String>,
    limit: Option<usize>,
    before: Option<String>,
    tz: Option<String>,
    from: Option<String>,
    to: Option<String>,
) -> Result<EventList, String> {
    privacy::require_ready(&privacy::state_of(&app))?;
    let set = resolve_source_set()?;
    let opts = SummaryOptions {
        by: GroupBy::Day,
        agent: parse_agent(agent.as_deref())?,
        days,
        source_plans: Some(set.plans),
        claude_enabled: Some(set.claude_enabled),
        codex_enabled: Some(set.codex_enabled),
        workbuddy_enabled: Some(set.workbuddy_enabled),
        workbuddy_ai_enabled: Some(set.workbuddy_ai_enabled),
        antigravity_cli_enabled: Some(set.antigravity_cli_enabled),
        tz,
        from,
        to,
        ..Default::default()
    };
    let filter = EventFilter {
        model,
        project,
        day,
        limit,
        before,
    };
    run_blocking("list_events", move || {
        let snap = tokenscope::query::begin_query(&opts)?;
        tokenscope::query::query_events(&snap.query_id, &filter)
    })
    .await
}

// ── SF04：查询快照命令（query_begin → query_summary/query_events）──

/// 主筛选参数 → SummaryOptions（query_begin 与旧 summarize/list_events 共用）。
// 参数面由 IPC 契约决定（每个筛选项一个 invoke 参数），非设计膨胀。
#[allow(clippy::too_many_arguments)]
fn query_opts(
    by: &str,
    agent: Option<String>,
    days: Option<u32>,
    tz: Option<String>,
    from: Option<String>,
    to: Option<String>,
    rollups: Option<String>,
    rolling_hours: Option<u32>,
    start_at: Option<String>,
    end_at: Option<String>,
    until_now: Option<bool>,
) -> Result<SummaryOptions, String> {
    let set = resolve_source_set()?;
    Ok(SummaryOptions {
        by: parse_by(by)?,
        agent: parse_agent(agent.as_deref())?,
        // H08：日粒度历史的参与方式——`detail_only` = 只用请求明细
        //（来源时区与展示时区不一致时用户可选的恢复路径之一）。
        rollups: parse_rollups_mode(rollups.as_deref())?,
        days,
        source_plans: Some(set.plans),
        claude_enabled: Some(set.claude_enabled),
        codex_enabled: Some(set.codex_enabled),
        workbuddy_enabled: Some(set.workbuddy_enabled),
        workbuddy_ai_enabled: Some(set.workbuddy_ai_enabled),
        antigravity_cli_enabled: Some(set.antigravity_cli_enabled),
        tz,
        from,
        to,
        // U01：四组时间参数原样传给内核（分组互斥、取值校验与边界换算全在
        // report 层，命令层零业务逻辑）。
        rolling_hours,
        start_at,
        end_at,
        until_now: until_now.unwrap_or(false),
        ..Default::default()
    })
}

/// H08：查询参数里的日粒度历史模式（缺省 = 自动参与）。
fn parse_rollups_mode(value: Option<&str>) -> Result<tokenscope::report::RollupsMode, String> {
    match value.map(str::trim) {
        None | Some("") | Some("auto") => Ok(tokenscope::report::RollupsMode::Auto),
        Some("detail_only") => Ok(tokenscope::report::RollupsMode::DetailOnly),
        Some(other) => Err(format!("未知的日粒度历史模式：{other}")),
    }
}

/// U06：查询触发来源（IPC 取值 `manual` / `startup` / `auto`，缺省 = 手动）。
///
/// 只影响采集与查询路径的日志分级（`auto` 降为 debug），不改变数字口径；
/// 非法值显式报错，不静默降级成某一个来源。
fn parse_trigger(value: Option<&str>) -> Result<tokenscope::report::Trigger, String> {
    match value.map(str::trim) {
        None | Some("") | Some("manual") => Ok(tokenscope::report::Trigger::Manual),
        // 筛选变化不是自动后台读取：按用户操作分级，但不触发采集。
        Some("filter") => Ok(tokenscope::report::Trigger::Manual),
        Some("startup") => Ok(tokenscope::report::Trigger::Startup),
        Some("auto") => Ok(tokenscope::report::Trigger::Auto),
        Some(other) => Err(format!("未知的查询触发来源：{other}")),
    }
}

/// SF04：创建查询会话——冻结一次采集的事件、价格修订、时间基准与来源
/// 身份，返回 query_id 供汇总/明细（含分页）显式绑定。
///
/// U06：`collect = false`（自动刷新）不重复采集，直接复用后台定时线程
/// “最近一次采集结果”并读**已提交**的历史；缓存缺失时自动退回采集。
/// `trigger` 只决定日志分级（`auto` = 后台自动读取）。
// 参数面由 IPC 契约决定（每个筛选项一个 invoke 参数），非设计膨胀。
#[allow(clippy::too_many_arguments)]
#[tauri::command]
pub async fn query_begin(
    app: tauri::AppHandle,
    by: String,
    days: Option<u32>,
    agent: Option<String>,
    tz: Option<String>,
    from: Option<String>,
    to: Option<String>,
    rollups: Option<String>,
    rolling_hours: Option<u32>,
    start_at: Option<String>,
    end_at: Option<String>,
    until_now: Option<bool>,
    collect: Option<bool>,
    trigger: Option<String>,
) -> Result<tokenscope::query::QueryHandle, String> {
    privacy::require_ready(&privacy::state_of(&app))?;
    let mut opts = query_opts(
        &by,
        agent,
        days,
        tz,
        from,
        to,
        rollups,
        rolling_hours,
        start_at,
        end_at,
        until_now,
    )?;
    opts.trigger = parse_trigger(trigger.as_deref())?;
    // 缺省 = 采集（启动、手动刷新、筛选变化的既有行为）。
    let collect = collect.unwrap_or(true);
    run_blocking("query_begin", move || {
        tokenscope::query::begin_query_handle_with(&opts, collect)
    })
    .await
}

/// SF04：从会话快照聚合汇总（不重新采集；generated_at = 冻结 as_of）。
#[tauri::command]
pub async fn query_summary(
    app: tauri::AppHandle,
    query_id: String,
) -> Result<SummaryReport, String> {
    privacy::require_ready(&privacy::state_of(&app))?;
    run_blocking("query_summary", move || {
        tokenscope::query::query_summary(&query_id)
    })
    .await
}

/// SF04：从会话快照分页读取明细；游标校验 query_id/指纹/行位置归属。
#[allow(clippy::too_many_arguments)]
#[tauri::command]
pub async fn query_events(
    app: tauri::AppHandle,
    query_id: String,
    model: Option<String>,
    project: Option<String>,
    day: Option<String>,
    limit: Option<usize>,
    before: Option<String>,
    migrate_legacy_model: Option<bool>,
) -> Result<EventList, String> {
    privacy::require_ready(&privacy::state_of(&app))?;
    let filter = EventFilter {
        model,
        project,
        day,
        limit,
        before,
    };
    run_blocking("query_events", move || {
        if migrate_legacy_model == Some(true) {
            tokenscope::query::query_events_with_legacy_model(&query_id, &filter)
        } else {
            tokenscope::query::query_events(&query_id, &filter)
        }
    })
    .await
}

/// SF06：启动诊断（只读）——App 挂载后取一次日志初始化状态，展示
/// 非阻断通知；不触发任何重活。
///
/// P02/P03：日志在同意后才初始化，因此本命令同样受闸门保护（未 Ready
/// 时诊断状态为 `pending`，没有业务含义）。
#[tauri::command]
pub fn startup_diagnostics(
    app: tauri::AppHandle,
) -> Result<tokenscope::logging::LogInitStatus, String> {
    privacy::require_ready(&privacy::state_of(&app))?;
    Ok(app.state::<crate::LogState>().status())
}

#[tauri::command]
pub async fn source_status(app: tauri::AppHandle) -> Result<Vec<SourceStatus>, String> {
    privacy::require_ready(&privacy::state_of(&app))?;
    run_blocking("source_status", move || {
        // AP02：严格读取——配置存在但坏掉时**拒绝**，绝不用默认来源顶替
        //（那会把用户停用的来源重新拉回统计，并谎报数据范围）。
        let s = load_settings_strict()?;
        let ctx = tokenscope::source::discovery::DiscoveryContext::production(startup_env())?;
        source_status_with(&s, &ctx)
    })
    .await
}

/// AP02：读设置的**严格**入口。文件缺失 = 产品默认值（首次启动的正常
/// 路径）；文件存在但读取/解析失败 = Err（含路径与原因）。所有决定
/// 「采集哪些来源」的入口（查询、状态、重建）都用它。
pub(crate) fn load_settings_strict() -> anyhow::Result<tokenscope::settings::Settings> {
    let path = tokenscope::settings::settings_path()?;
    tokenscope::settings::load(&path)
}

/// PR3 §9.5 第 1 条：共用的来源**集合**解析结果——整轮计划 + 应用总开关。
#[derive(Debug)]
pub(crate) struct ResolvedSourceSet {
    /// 有效启用的根实例（每根一个；发现层已合并同根 origin）。
    pub plans: Vec<tokenscope::report::SourcePlan>,
    /// 应用总开关（source_status 与 rollup 路径的兼容面）。
    pub claude_enabled: bool,
    pub codex_enabled: bool,
    /// WB04：两个 WorkBuddy 应用的总开关。
    pub workbuddy_enabled: bool,
    pub workbuddy_ai_enabled: bool,
    pub antigravity_cli_enabled: bool,
}

/// PR3：由设置解析整轮来源计划（注入形态，测试用隔离上下文）。
pub(crate) fn source_plans_from_with(
    s: &tokenscope::settings::Settings,
    ctx: &tokenscope::source::discovery::DiscoveryContext,
) -> Vec<tokenscope::report::SourcePlan> {
    let resolved = tokenscope::source::discovery::resolve_source_settings(ctx, s);
    resolved
        .roots
        .iter()
        .filter(|row| row.selected_for_collection())
        .map(|row| tokenscope::report::SourcePlan {
            agent: row.agent,
            root: std::path::PathBuf::from(&row.display_path),
            claude_mapping: row.mapping_path.clone(),
        })
        .collect()
}

/// AP02：采集/查询/状态入口的统一来源解析内核（可注入读取结果以便测试）。
/// 读取失败 → 明确错误；**不**回退默认来源（损坏设置绝不悄悄扩大或改变
/// 采集范围）。
pub(crate) fn resolve_source_set_in(
    loaded: anyhow::Result<tokenscope::settings::Settings>,
    ctx: &tokenscope::source::discovery::DiscoveryContext,
) -> Result<ResolvedSourceSet, String> {
    let s = match loaded {
        Ok(s) => s,
        Err(e) => {
            log::warn!("设置读取失败，拒绝按默认来源采集: {e:#}");
            return Err(format!("{e:#}"));
        }
    };
    let plans = source_plans_from_with(&s, ctx);
    Ok(ResolvedSourceSet {
        plans,
        claude_enabled: s.source_config(AgentKind::ClaudeCode).enabled,
        codex_enabled: s.source_config(AgentKind::Codex).enabled,
        workbuddy_enabled: s.source_config(AgentKind::WorkBuddy).enabled,
        workbuddy_ai_enabled: s.source_config(AgentKind::WorkBuddyAi).enabled,
        antigravity_cli_enabled: s.source_config(AgentKind::AntigravityCli).enabled,
    })
}

pub(crate) fn resolve_source_set_impl(
    loaded: anyhow::Result<tokenscope::settings::Settings>,
) -> Result<ResolvedSourceSet, String> {
    let ctx = tokenscope::source::discovery::DiscoveryContext::production(startup_env())
        .map_err(|e| format!("{e:#}"))?;
    resolve_source_set_in(loaded, &ctx)
}

/// PR3：读设置并解析整轮来源计划。
pub(crate) fn resolve_source_set() -> Result<ResolvedSourceSet, String> {
    resolve_source_set_impl(load_settings_strict())
}

// ── PR3 §9.3 第 2 条：启动环境快照（生产 setup 捕获一次；采集轮次不重读）──

static STARTUP_ENV: std::sync::RwLock<Option<tokenscope::source::discovery::StartupEnv>> =
    std::sync::RwLock::new(None);

/// 启动最早阶段调用一次（lib setup）；此后采集轮次一律使用快照。
pub fn capture_startup_environment() {
    let env = tokenscope::source::discovery::capture_startup_env();
    *STARTUP_ENV.write().unwrap_or_else(|e| e.into_inner()) = Some(env.clone());
    log::info!(
        "启动环境捕获：CODEX_HOME={:?} CLAUDE_CONFIG_DIR={:?}",
        env.codex_home,
        env.claude_config_dir
    );
}

fn startup_env() -> tokenscope::source::discovery::StartupEnv {
    STARTUP_ENV
        .read()
        .unwrap_or_else(|e| e.into_inner())
        .clone()
        .unwrap_or_else(tokenscope::source::discovery::capture_startup_env)
}

/// H04：由**已成功读取**的设置构造采集选项（定时采集与查询同源）。
///
/// 读取失败一律返回 Err——定时采集不按默认来源兜底，也不读取 CCS 库
///（计划不变量 11）。来源目录、启停、数据目录全部与普通查询同一份解析
/// 内核，因此"定时采集"与"用户手动查询"的采集范围不可能分叉。
pub(crate) fn collection_opts_from(
    loaded: anyhow::Result<tokenscope::settings::Settings>,
) -> Result<SummaryOptions, String> {
    let ctx = tokenscope::source::discovery::DiscoveryContext::production(startup_env())
        .map_err(|e| format!("{e:#}"))?;
    collection_opts_from_in(loaded, &ctx)
}

pub(crate) fn collection_opts_from_in(
    loaded: anyhow::Result<tokenscope::settings::Settings>,
    ctx: &tokenscope::source::discovery::DiscoveryContext,
) -> Result<SummaryOptions, String> {
    let set = resolve_source_set_in(loaded, ctx)?;
    Ok(SummaryOptions {
        by: tokenscope::aggregate::GroupBy::Day,
        source_plans: Some(set.plans),
        claude_enabled: Some(set.claude_enabled),
        codex_enabled: Some(set.codex_enabled),
        workbuddy_enabled: Some(set.workbuddy_enabled),
        workbuddy_ai_enabled: Some(set.workbuddy_ai_enabled),
        antigravity_cli_enabled: Some(set.antigravity_cli_enabled),
        ..Default::default()
    })
}

// ── 关闭行为三态（关闭确认与配置文件计划）──────────────────

/// 窗口关闭请求的处置。
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum CloseDecision {
    /// 按设置最小化到托盘（隐藏窗口，进程驻留）。
    Minimize,
    /// 按设置直接退出进程。
    Quit,
    /// 未配置默认动作 → 通知前端弹窗询问。
    Ask,
}

/// 纯函数：由设置解析关闭决策（lib.rs 的 CloseRequested 处理器消费）。
pub fn close_decision_from(s: &Settings) -> CloseDecision {
    match s.close_action {
        Some(CloseAction::Minimize) => CloseDecision::Minimize,
        Some(CloseAction::Quit) => CloseDecision::Quit,
        None => CloseDecision::Ask,
    }
}

/// AP02：关闭决策的读取入口——设置不可读时**退回「每次询问」**（安全默认：
/// 不隐藏窗口、不退出进程，由用户当场决定），并记录原因。
///
/// 该退路**只**服务关闭行为：它绝不出现在采集/状态/重建路径上——那里配置
/// 读不出来就是错误，否则坏配置会被悄悄当成"用户重新启用了默认来源"。
pub fn close_decision_now() -> CloseDecision {
    close_decision_impl(load_settings_strict())
}

/// AP02：关闭决策内核（可注入读取结果以便测试）。
pub(crate) fn close_decision_impl(loaded: anyhow::Result<Settings>) -> CloseDecision {
    match loaded {
        Ok(s) => close_decision_from(&s),
        Err(e) => {
            log::warn!("关闭行为：设置读取失败，退回「每次询问」: {e:#}");
            CloseDecision::Ask
        }
    }
}

/// 设置页「关闭窗口时」：每次询问（None）/ 最小化到托盘 / 直接退出。
#[tauri::command]
pub async fn settings_set_close_action(
    app: tauri::AppHandle,
    action: Option<String>,
) -> Result<Option<String>, String> {
    privacy::require_ready(&privacy::state_of(&app))?;
    run_blocking("settings_set_close_action", move || {
        let path = tokenscope::settings::settings_path()?;
        settings_set_close_action_impl(&path, action)
    })
    .await
}

/// 损坏设置直接报错——绝不覆盖用户文件（沿用 Task 7.1 不变量）。
/// SF02：经 settings::update 事务写盘，锁内基于最新文件只改 close_action。
pub(crate) fn settings_set_close_action_impl(
    path: &std::path::Path,
    action: Option<String>,
) -> anyhow::Result<Option<String>> {
    let parsed = match action.as_deref() {
        None => None,
        Some("minimize") => Some(CloseAction::Minimize),
        Some("quit") => Some(CloseAction::Quit),
        Some(other) => return Err(anyhow::anyhow!("未知关闭动作: {other}")),
    };
    tokenscope::settings::update(path, |s| {
        s.close_action = parsed;
        Ok(action.clone())
    })?;
    log::info!("关闭窗口默认动作已设置: {:?}", parsed);
    Ok(action)
}

/// U03：统计时区（`local` 或 IANA 名）。`None` = 清除该字段（回到缺省
/// Asia/Shanghai）；非法值**拒绝保存**（校验先于事务，原文件字节不动）。
#[tauri::command]
pub async fn settings_set_timezone(
    app: tauri::AppHandle,
    timezone: Option<String>,
) -> Result<Option<String>, String> {
    privacy::require_ready(&privacy::state_of(&app))?;
    run_blocking("settings_set_timezone", move || {
        let path = tokenscope::settings::settings_path()?;
        settings_set_timezone_impl(&path, timezone)
    })
    .await
}

/// U03：时区写入内核（可注入路径以便单测）。返回归一化后的落盘值
/// （`None` = 已清除该字段）。校验失败直接返回错误，不进入 settings::update，
/// 因此不会写盘、也不会碰其它字段。
pub(crate) fn settings_set_timezone_impl(
    path: &std::path::Path,
    timezone: Option<String>,
) -> anyhow::Result<Option<String>> {
    let normalized = match timezone {
        None => None,
        Some(v) => Some(tokenscope::settings::validate_timezone(&v).map_err(anyhow::Error::msg)?),
    };
    // SF02：事务内基于最新文件只改 timezone 字段。
    let committed = tokenscope::settings::update(path, |s| {
        s.timezone = normalized.clone();
        Ok(normalized.clone())
    })?;
    match committed.as_deref() {
        Some(v) => log::info!("统计时区已设置为 {v}"),
        None => log::info!(
            "统计时区已恢复缺省（{}）",
            tokenscope::settings::default_timezone()
        ),
    }
    Ok(committed)
}

/// U06：JSONL 自动读取间隔（秒）。只接受 5 / 10 / 30 / 60 / 300 / 600；
/// 非法值**拒绝保存**（校验先于事务，原文件字节不动）。保存成功后唤醒
/// 定时采集线程，按新间隔重新计时（不必等完旧周期）。
#[tauri::command]
pub async fn settings_set_collect_interval(
    app: tauri::AppHandle,
    secs: u32,
) -> Result<u32, String> {
    privacy::require_ready(&privacy::state_of(&app))?;
    let committed = run_blocking("settings_set_collect_interval", move || {
        let path = tokenscope::settings::settings_path()?;
        settings_set_collect_interval_impl(&path, secs)
    })
    .await?;
    crate::wake_collection_scheduler();
    Ok(committed)
}

/// U06：间隔写入内核（可注入路径以便单测）。校验失败在进入 `settings::update`
/// 之前返回错误，因此不会写盘、也不会碰其它字段；事务内只改这一个字段。
pub(crate) fn settings_set_collect_interval_impl(
    path: &std::path::Path,
    secs: u32,
) -> anyhow::Result<u32> {
    let validated =
        tokenscope::settings::validate_collect_interval_secs(secs).map_err(anyhow::Error::msg)?;
    let committed = tokenscope::settings::update(path, |s| {
        s.collect_interval_secs = Some(validated);
        Ok(validated)
    })?;
    log::info!("自动读取间隔已设置为 {committed} 秒");
    Ok(committed)
}

/// i18n：界面语言（`zh-CN` / `en-US`）。同样受隐私闸门保护——语言偏好属于
/// 用户设置，只在业务解锁（同意成立）后写入；非法值拒绝保存。
#[tauri::command]
pub async fn settings_set_language(
    app: tauri::AppHandle,
    language: String,
) -> Result<String, String> {
    privacy::require_ready(&privacy::state_of(&app))?;
    let committed = run_blocking("settings_set_language", move || {
        let path = tokenscope::settings::settings_path()?;
        settings_set_language_impl(&path, language)
    })
    .await?;
    // 托盘菜单是唯一由后端渲染的界面文案：语言保存成功后立即重建。
    crate::refresh_tray_labels(&app);
    Ok(committed)
}

/// i18n：语言写入内核（可注入路径以便单测）。校验失败在进入 `settings::update`
/// 之前返回错误，因此不会写盘、也不会碰其它字段；事务内只改这一个字段。
pub(crate) fn settings_set_language_impl(
    path: &std::path::Path,
    language: String,
) -> anyhow::Result<String> {
    let validated =
        tokenscope::settings::validate_language(&language).map_err(anyhow::Error::msg)?;
    tokenscope::settings::update(path, |s| {
        s.language = Some(validated.clone());
        Ok(validated.clone())
    })?;
    log::info!("界面语言已设置为 {validated}");
    Ok(validated)
}

/// F08：隐藏主窗口——窗口缺失或 hide 失败都返回可操作错误（前端沿
/// 既有 await/catch 路径展示并允许重试），不再静默吞掉。
fn hide_main_window(app: &tauri::AppHandle) -> Result<(), String> {
    let w = app
        .get_webview_window("main")
        .ok_or_else(|| "主窗口不存在，无法最小化；可改用「直接退出」".to_string())?;
    w.hide().map_err(|e| format!("隐藏窗口失败: {e}"))?;
    // 与已记忆的关窗动作保持一致：WebView 不保证在托盘隐藏时发 DOM 事件。
    crate::emit_window_visibility(&w);
    Ok(())
}

/// F08：最小化动作的统一处理——成功才记成功日志；失败透传为可重试
/// 错误。窗口动作可注入（测试验证错误传播，不构造真实 AppHandle）。
fn close_minimize_with(hide: impl FnOnce() -> Result<(), String>) -> Result<(), String> {
    match hide() {
        Ok(()) => {
            log::info!("窗口关闭：最小化到托盘");
            Ok(())
        }
        Err(e) => Err(format!("{e}（可重试）")),
    }
}

/// 关闭确认弹窗的用户决定：remember=true 先持久化默认动作（写盘前重读
/// 最新设置，只改 close_action 一个字段），再隐藏窗口或退出。
#[tauri::command]
pub async fn close_resolve(
    app: tauri::AppHandle,
    minimize: bool,
    remember: bool,
) -> Result<(), String> {
    privacy::require_ready(&privacy::state_of(&app))?;
    if remember {
        run_blocking("close_resolve", move || {
            let path = tokenscope::settings::settings_path()?;
            persist_close_action(&path, minimize)
        })
        .await?;
    }
    if minimize {
        close_minimize_with(|| hide_main_window(&app))?;
    } else {
        log::info!("窗口关闭：用户选择直接退出");
        run_blocking("close_quit", move || {
            crate::quit_with_final_save(&app);
            Ok(())
        })
        .await?;
    }
    Ok(())
}

fn persist_close_action(path: &std::path::Path, minimize: bool) -> anyhow::Result<()> {
    // SF02：事务内只改 close_action，其他字段基于最新文件保留。
    tokenscope::settings::update(path, |s| {
        s.close_action = Some(if minimize {
            CloseAction::Minimize
        } else {
            CloseAction::Quit
        });
        Ok(())
    })
}

/// 打开（必要时先创建）设置配置文件；返回实际路径。
/// 首建经 ensure_toml：无遗留 → 全字段注释模板；有遗留 json → 先迁移，
/// 避免"打开空模板后旧设置被遮蔽"。
#[tauri::command]
pub async fn open_settings_file(app: tauri::AppHandle) -> Result<String, String> {
    privacy::require_ready(&privacy::state_of(&app))?;
    let path = tokenscope::settings::settings_path().map_err(|e| e.to_string())?;
    let path = run_blocking("open_settings_file", move || {
        tokenscope::settings::ensure_toml(&path)?;
        Ok(path)
    })
    .await?;
    #[cfg(feature = "acceptance")]
    if tokenscope::acceptance::record_opener(&path).map_err(|error| format!("{error:#}"))? {
        return Ok(path.display().to_string());
    }
    app.opener()
        .open_path(path.display().to_string(), None::<&str>)
        .map_err(|e| e.to_string())?;
    log::info!("已打开设置配置文件: {}", path.display());
    Ok(path.display().to_string())
}

/// PR3 §9.5 第 2 条：来源总开关的兼容入口——**只**允许应用总开关这一明确
/// 操作；旧 `dir` 参数不再具有写入语义（v1 dir 已迁移为追加项并开启自动
/// 发现，旧 dir 写入绝不能覆盖整份新列表）。追加目录的增删走
/// `source_path_add` / `source_path_remove`。
#[tauri::command]
pub async fn source_config_set(
    app: tauri::AppHandle,
    agent: String,
    enabled: bool,
    dir: Option<String>,
) -> Result<tokenscope::settings::SourceConfig, String> {
    privacy::require_ready(&privacy::state_of(&app))?;
    let committed = run_blocking("source_config_set", move || {
        let path = tokenscope::settings::settings_path()?;
        source_config_set_impl(&path, &agent, enabled, dir)
    })
    .await?;
    crate::wake_collection_scheduler();
    Ok(committed)
}

/// Task 7.1：损坏设置直接报错——绝不 unwrap_or_default 后覆盖用户文件。
/// PR3：事务内只改 enabled 一个字段，其余（auto_discover/excluded/追加项）
/// 逐字段保留；跨应用冲突在 `source_path_add` 校验，总开关停用是解除冲突
/// 的合法操作，不在采集前反向拦截。
pub(crate) fn source_config_set_impl(
    path: &std::path::Path,
    agent: &str,
    enabled: bool,
    dir: Option<String>,
) -> anyhow::Result<tokenscope::settings::SourceConfig> {
    let kind = parse_agent_str(agent)?;
    if dir.is_some() {
        // 旧 UI 的目录写入语义已废弃（PR3 §9.5 第 2 条）：忽略并告警，
        // 不静默把旧语义的"目录覆盖"重新写回配置。
        log::warn!("source_config_set 的 dir 参数已废弃（PR3 追加目录管理取代）；本次调用忽略 dir");
    }
    tokenscope::settings::update(path, move |s| {
        let cfg = s.source_config(kind);
        let mut next = cfg;
        next.enabled = enabled;
        if let Some(slot) = s.sources.config_mut(kind) {
            *slot = next.clone();
        } else {
            set_source_config(s, kind, next.clone())?;
        }
        Ok(())
    })?;
    log::info!("来源总开关已保存：{agent} enabled={enabled}");
    let committed = tokenscope::settings::load(path)?.source_config(kind);
    Ok(committed)
}

/// 重置一个应用的历史自定义来源。保留事务内读取的最新总开关，
/// 不修改其他应用配置，也不触碰已保存的历史用量。
#[tauri::command]
pub async fn source_paths_reset_default(
    app: tauri::AppHandle,
    agent: String,
) -> Result<(), String> {
    privacy::require_ready(&privacy::state_of(&app))?;
    run_blocking("source_paths_reset_default", move || {
        let path = tokenscope::settings::settings_path()?;
        source_paths_reset_default_impl(&path, &agent)
    })
    .await?;
    crate::wake_collection_scheduler();
    Ok(())
}

pub(crate) fn source_paths_reset_default_impl(
    path: &std::path::Path,
    agent: &str,
) -> anyhow::Result<()> {
    let kind = parse_agent_str(agent)?;
    tokenscope::settings::update(path, move |settings| {
        let enabled = settings.source_config(kind).enabled;
        set_source_config(
            settings,
            kind,
            tokenscope::settings::SourceConfig {
                enabled,
                ..Default::default()
            },
        )
    })
}

/// PR3 §5/§9.5 第 3 条：auto_discover 开关（设置单项事务；追加目录管理
/// 取代目录覆盖后，自动开关与总开关同级的两个明确操作之一）。
#[tauri::command]
pub async fn source_auto_set(
    app: tauri::AppHandle,
    agent: String,
    enabled: bool,
) -> Result<bool, String> {
    privacy::require_ready(&privacy::state_of(&app))?;
    let committed = run_blocking("source_auto_set", move || {
        let path = tokenscope::settings::settings_path()?;
        source_auto_set_impl(&path, &agent, enabled)
    })
    .await
    .map_err(|e| format!("{e:#}"))?;
    crate::wake_collection_scheduler();
    Ok(committed)
}

pub(crate) fn source_auto_set_impl(
    path: &std::path::Path,
    agent: &str,
    enabled: bool,
) -> anyhow::Result<bool> {
    let kind = parse_agent_str(agent)?;
    tokenscope::settings::update(path, move |s| {
        let cfg = s.source_config(kind);
        let mut next = cfg;
        next.auto_discover = enabled;
        if let Some(slot) = s.sources.config_mut(kind) {
            *slot = next.clone();
        } else {
            set_source_config(s, kind, next.clone())?;
        }
        Ok(())
    })?;
    log::info!("来源自动发现已保存：{agent} enabled={enabled}");
    let committed = tokenscope::settings::load(path)?
        .source_config(kind)
        .auto_discover;
    Ok(committed)
}

// ── PR3 §5/§9.5 第 3 条：来源目录管理 IPC ─────────────────────────
//
// list 只探测少量根（不遍历日志、不触发查询、不写历史）；写接口对最新
// settings 单项修改（事务锁内），成功后唤醒既有串行采集调度器；新增与
// 启用时后端重新校验，不信任前端传入的 canonical_identity/mapping_path。

/// 设置页来源行（id = 规范化身份键，跨轮稳定，不用数组下标）。
#[derive(Debug, Clone, serde::Serialize)]
pub struct SourcePathRow {
    pub id: String,
    /// 设置页应用标识，与来源写接口的 `parse_agent_str` 一致。
    pub agent: String,
    /// 显示路径（origin 稳定序里第一个的配置路径；完整可复制）。
    pub path: String,
    pub canonical_identity: String,
    pub identity_confirmed: bool,
    /// 多标签（默认自动 / 环境 CODEX_HOME / 手动 …）。
    pub origins: Vec<String>,
    pub mapping_path: Option<String>,
    /// 行自身启用（至少一个 origin 启用；不含应用总开关）。
    pub row_enabled: bool,
    /// 有效启停 = 应用总开关且行启用。
    pub enabled: bool,
    /// ready | missing | no_permission | not_directory | conflicted。
    pub state: String,
    pub diagnostics: Vec<String>,
}

fn agent_name(kind: AgentKind) -> &'static str {
    match kind {
        AgentKind::ClaudeCode => "claude",
        AgentKind::Codex => "codex",
        AgentKind::WorkBuddy => "workbuddy",
        AgentKind::WorkBuddyAi => "workbuddy-ai",
        AgentKind::AntigravityCli => "antigravity-cli",
    }
}

fn probe_state_name(state: &tokenscope::source::discovery::ProbeState) -> &'static str {
    use tokenscope::source::discovery::ProbeState;
    match state {
        ProbeState::Ready => "ready",
        ProbeState::Missing => "missing",
        ProbeState::NoPermission(_) => "no_permission",
        ProbeState::NotADirectory(_) => "not_directory",
    }
}

/// 列表内核（注入形态）：严格读设置 + 发现解析；默认缺失行隐藏（仍参与
/// 手动新增校验），其余行保留（环境/手动缺失根显示缺失，权限失败显示
/// 无权限——不伪报缺失）。
pub(crate) fn source_paths_list_impl(
    settings_path: &std::path::Path,
    ctx: &tokenscope::source::discovery::DiscoveryContext,
) -> Result<Vec<SourcePathRow>, String> {
    let s = tokenscope::settings::load(settings_path).map_err(|e| format!("{e:#}"))?;
    let resolved = tokenscope::source::discovery::resolve_sources(
        ctx,
        &s.source_config(AgentKind::ClaudeCode),
        &s.source_config(AgentKind::Codex),
        &s.source_config(AgentKind::WorkBuddy),
        &s.source_config(AgentKind::WorkBuddyAi),
        &s.source_config(AgentKind::AntigravityCli),
    );
    Ok(resolved
        .roots
        .iter()
        .filter(|row| !row.hidden_by_default_missing())
        .map(|row| SourcePathRow {
            id: row.id().to_string(),
            agent: agent_name(row.agent).to_string(),
            path: row.display_path.clone(),
            canonical_identity: row.identity_key.clone(),
            identity_confirmed: row.identity_confirmed,
            origins: row
                .origins
                .iter()
                .map(|o| o.kind.label().to_string())
                .collect(),
            mapping_path: row.mapping_path.as_ref().map(|p| p.display().to_string()),
            row_enabled: row.origins.iter().any(|o| o.enabled),
            enabled: row.effective_enabled,
            // 跨应用冲突行显示"冲突"（诊断里写明对方路径），其余按探测状态。
            state: if row.conflict_with.is_some() {
                "conflicted"
            } else {
                probe_state_name(&row.state)
            }
            .to_string(),
            diagnostics: row.diagnostics.clone(),
        })
        .collect())
}

#[tauri::command]
pub async fn source_paths_list(app: tauri::AppHandle) -> Result<Vec<SourcePathRow>, String> {
    privacy::require_ready(&privacy::state_of(&app))?;
    run_blocking("source_paths_list", move || {
        let settings_path = tokenscope::settings::settings_path()?;
        let ctx = tokenscope::source::discovery::DiscoveryContext::production(startup_env())?;
        source_paths_list_impl(&settings_path, &ctx).map_err(anyhow::Error::msg)
    })
    .await
}

/// add 的结果：新增（含行 id）或已存在（提示"目录已在列表中"，不新增）。
#[derive(Debug, Clone, PartialEq, Eq)]
pub(crate) enum SourcePathAddOutcome {
    Added { id: String },
    AlreadyExists { id: String },
}

/// add 内核（注入形态）：形态校验 → 同应用全部行（默认/环境/手动/停用/
/// 缺失均包含）相同或父子拒绝 → 跨应用相同/嵌套拒绝 → 事务内追加。
/// 后端重新计算身份，不信任前端传入值。
pub(crate) fn source_path_add_impl(
    settings_path: &std::path::Path,
    ctx: &tokenscope::source::discovery::DiscoveryContext,
    home: &std::path::Path,
    agent: &str,
    raw: &str,
) -> anyhow::Result<SourcePathAddOutcome> {
    let kind = parse_agent_str(agent)?;
    let trimmed = tokenscope::settings::validate_additional_path_shape(raw, home)
        .map_err(anyhow::Error::msg)?;
    let s = tokenscope::settings::load(settings_path).map_err(anyhow::Error::msg)?;
    let resolved = tokenscope::source::discovery::resolve_sources(
        ctx,
        &s.source_config(tokenscope::model::AgentKind::ClaudeCode),
        &s.source_config(tokenscope::model::AgentKind::Codex),
        &s.source_config(tokenscope::model::AgentKind::WorkBuddy),
        &s.source_config(tokenscope::model::AgentKind::WorkBuddyAi),
        &s.source_config(tokenscope::model::AgentKind::AntigravityCli),
    );
    // 同应用：全部已有行（含停用与缺失）参与相同/父子比较
    let mut same_app: Vec<std::path::PathBuf> = Vec::new();
    let mut existing_id = None;
    for row in resolved.roots.iter().filter(|r| r.agent == kind) {
        same_app.push(std::path::PathBuf::from(&row.display_path));
        for o in &row.origins {
            same_app.push(std::path::PathBuf::from(&o.config_path));
        }
        let new_key = tokenscope::settings::normalized_key(&trimmed);
        if row.identity_key == new_key {
            existing_id = Some(row.id().to_string());
        }
    }
    match tokenscope::settings::check_additional_path(&same_app, &trimmed) {
        Err(tokenscope::settings::AdditionalPathReject::AlreadyExists { .. }) => {
            let id = existing_id.unwrap_or_else(|| tokenscope::settings::normalized_key(&trimmed));
            return Ok(SourcePathAddOutcome::AlreadyExists { id });
        }
        Err(tokenscope::settings::AdditionalPathReject::Nested { existing }) => {
            return Err(anyhow::anyhow!(
                "目录与已有来源存在嵌套关系（{existing}），会导致文件归属歧义或重复统计；请改用互不嵌套的目录，或停用/移除已有行"
            ));
        }
        Ok(()) => {}
    }
    // 跨应用：相同/嵌套继续拒绝手动事务（§4.1）
    for row in resolved.roots.iter().filter(|r| r.agent != kind) {
        let other = std::path::PathBuf::from(&row.display_path);
        if let Err(msg) = tokenscope::settings::validate_dir_conflict(&trimmed, &other) {
            return Err(anyhow::anyhow!(
                "{msg}（与 {} 来源的 {} 冲突）",
                agent_name(row.agent),
                row.display_path
            ));
        }
    }
    // 事务内追加；行 id 按探测身份（可访问 canonical，否则逻辑键）——与
    // 列表解析一致，前端不得自行计算
    let probe = (ctx.probe)(&trimmed);
    let id = probe
        .canonical
        .as_ref()
        .map(|c| c.display().to_string())
        .unwrap_or_else(|| tokenscope::settings::normalized_key(&trimmed));
    let entry_path = trimmed.display().to_string();
    tokenscope::settings::update(settings_path, move |s| {
        let cfg = s.source_config(kind);
        let mut next = cfg;
        next.additional_paths
            .push(tokenscope::settings::AdditionalSourcePath {
                path: entry_path,
                enabled: true,
            });
        set_source_config(s, kind, next)
    })?;
    log::info!("来源追加目录已保存：{agent} {}", trimmed.display());
    Ok(SourcePathAddOutcome::Added { id })
}

#[tauri::command]
pub async fn source_path_add(
    app: tauri::AppHandle,
    agent: String,
    path: String,
) -> Result<String, String> {
    privacy::require_ready(&privacy::state_of(&app))?;
    let outcome = run_blocking("source_path_add", move || {
        let settings_path = tokenscope::settings::settings_path()?;
        let ctx = tokenscope::source::discovery::DiscoveryContext::production(startup_env())?;
        let home = dirs::home_dir().ok_or_else(|| anyhow::anyhow!("无法定位用户主目录"))?;
        source_path_add_impl(&settings_path, &ctx, &home, &agent, &path)
    })
    .await
    .map_err(|e| format!("{e:#}"))?;
    crate::wake_collection_scheduler();
    match outcome {
        SourcePathAddOutcome::Added { id } => Ok(format!("added:{id}")),
        SourcePathAddOutcome::AlreadyExists { id } => Ok(format!("already_exists:{id}")),
    }
}

/// remove 内核：只移除手动项；自动标签保持原启停（§9.3 第 4 条）。
pub(crate) fn source_path_remove_impl(
    settings_path: &std::path::Path,
    ctx: &tokenscope::source::discovery::DiscoveryContext,
    agent: &str,
    id: &str,
) -> anyhow::Result<()> {
    let kind = parse_agent_str(agent)?;
    let s = tokenscope::settings::load(settings_path).map_err(anyhow::Error::msg)?;
    let resolved = tokenscope::source::discovery::resolve_sources(
        ctx,
        &s.source_config(tokenscope::model::AgentKind::ClaudeCode),
        &s.source_config(tokenscope::model::AgentKind::Codex),
        &s.source_config(tokenscope::model::AgentKind::WorkBuddy),
        &s.source_config(tokenscope::model::AgentKind::WorkBuddyAi),
        &s.source_config(tokenscope::model::AgentKind::AntigravityCli),
    );
    if !tokenscope::source::discovery::row_exists(&resolved.roots, kind, id) {
        return Err(anyhow::anyhow!("来源已变化，请重试"));
    }
    let row = resolved
        .roots
        .iter()
        .find(|r| r.agent == kind && r.id() == id)
        .ok_or_else(|| anyhow::anyhow!("来源已变化，请重试"))?;
    let row_paths = tokenscope::source::discovery::RowConfigPaths {
        auto: Vec::new(),
        manual: row
            .origins
            .iter()
            .filter(|o| matches!(o.kind, tokenscope::source::discovery::OriginKind::Manual))
            .map(|o| o.config_path.clone())
            .collect(),
    };
    tokenscope::settings::update(settings_path, move |s| {
        let cfg = s.source_config(kind);
        let mut next = cfg;
        tokenscope::source::discovery::remove_manual_from_row(&mut next, &row_paths)
            .map_err(anyhow::Error::msg)?;
        set_source_config(s, kind, next)?;
        Ok(())
    })?;
    log::info!("来源手动目录已移除：{agent} {id}");
    Ok(())
}

#[tauri::command]
pub async fn source_path_remove(
    app: tauri::AppHandle,
    agent: String,
    id: String,
) -> Result<(), String> {
    privacy::require_ready(&privacy::state_of(&app))?;
    run_blocking("source_path_remove", move || {
        let settings_path = tokenscope::settings::settings_path()?;
        let ctx = tokenscope::source::discovery::DiscoveryContext::production(startup_env())?;
        source_path_remove_impl(&settings_path, &ctx, &agent, &id)
    })
    .await
    .map_err(|e| format!("{e:#}"))?;
    crate::wake_collection_scheduler();
    Ok(())
}

/// set_enabled 内核：作用于该行全部 origin（§9.3 第 4 条）——禁用把自动
/// origin 的配置路径写入排除项并停用手动项，开启做逆操作；应用总开关
/// 不在此改写。
pub(crate) fn source_path_set_enabled_impl(
    settings_path: &std::path::Path,
    ctx: &tokenscope::source::discovery::DiscoveryContext,
    agent: &str,
    id: &str,
    enabled: bool,
) -> anyhow::Result<()> {
    let kind = parse_agent_str(agent)?;
    let s = tokenscope::settings::load(settings_path).map_err(anyhow::Error::msg)?;
    let resolved = tokenscope::source::discovery::resolve_sources(
        ctx,
        &s.source_config(tokenscope::model::AgentKind::ClaudeCode),
        &s.source_config(tokenscope::model::AgentKind::Codex),
        &s.source_config(tokenscope::model::AgentKind::WorkBuddy),
        &s.source_config(tokenscope::model::AgentKind::WorkBuddyAi),
        &s.source_config(tokenscope::model::AgentKind::AntigravityCli),
    );
    let row = resolved
        .roots
        .iter()
        .find(|r| r.agent == kind && r.id() == id)
        .ok_or_else(|| anyhow::anyhow!("来源已变化，请重试"))?;
    let row_paths = tokenscope::source::discovery::RowConfigPaths {
        auto: row
            .origins
            .iter()
            .filter(|o| !matches!(o.kind, tokenscope::source::discovery::OriginKind::Manual))
            .map(|o| o.config_path.clone())
            .collect(),
        manual: row
            .origins
            .iter()
            .filter(|o| matches!(o.kind, tokenscope::source::discovery::OriginKind::Manual))
            .map(|o| o.config_path.clone())
            .collect(),
    };
    tokenscope::settings::update(settings_path, move |s| {
        let cfg = s.source_config(kind);
        let mut next = cfg;
        tokenscope::source::discovery::set_row_enabled(&mut next, &row_paths, enabled)
            .map_err(anyhow::Error::msg)?;
        set_source_config(s, kind, next)?;
        Ok(())
    })?;
    log::info!("来源行启停已保存：{agent} {id} enabled={enabled}");
    Ok(())
}

#[tauri::command]
pub async fn source_path_set_enabled(
    app: tauri::AppHandle,
    agent: String,
    id: String,
    enabled: bool,
) -> Result<(), String> {
    privacy::require_ready(&privacy::state_of(&app))?;
    run_blocking("source_path_set_enabled", move || {
        let settings_path = tokenscope::settings::settings_path()?;
        let ctx = tokenscope::source::discovery::DiscoveryContext::production(startup_env())?;
        source_path_set_enabled_impl(&settings_path, &ctx, &agent, &id, enabled)
    })
    .await
    .map_err(|e| format!("{e:#}"))?;
    crate::wake_collection_scheduler();
    Ok(())
}

#[tauri::command]
pub async fn cache_stats(app: tauri::AppHandle) -> Result<CacheInfo, String> {
    privacy::require_ready(&privacy::state_of(&app))?;
    run_blocking("cache_stats", move || cache_stats_impl(None)).await
}

/// H05：CCS 导入预览——**只在用户点击时**执行；进入设置页、显示默认路径或恢复
/// 上次选择都不会打开来源库（计划不变量 11）。预览不写入任何用量。
#[tauri::command]
pub async fn ccs_import_preview(
    app: tauri::AppHandle,
    source_path: Option<String>,
    source_day_timezone: Option<String>,
) -> Result<tokenscope::import::ccs::ImportPreview, String> {
    privacy::require_ready(&privacy::state_of(&app))?;
    let path = resolve_ccs_path(source_path)?;
    let tz = resolve_source_day_tz(source_day_timezone)?;
    run_blocking("ccs_import_preview", move || {
        let history = open_history_for_import()?;
        let source = tokenscope::import::ccs::CcsSource::open(&path)?;
        tokenscope::import::ccs::preview(&source, &history, &tz)
    })
    .await
}

/// H05：提交本次导入（**只执行一个批次**；计划一次性消费，重复提交明确失败）。
///
/// `allow_overlap` 是用户对"重叠候选"的显式决定：默认（false）拒绝提交含重叠
/// 候选的计划，避免把"同时间同用量但身份不足"的来源记录当成新请求重复计费。
#[tauri::command]
pub async fn ccs_import_commit(
    app: tauri::AppHandle,
    plan_id: String,
    take_source_rollups: Option<bool>,
    allow_overlap: Option<bool>,
) -> Result<tokenscope::import::ccs::ImportReport, String> {
    privacy::require_ready(&privacy::state_of(&app))?;
    let policy = if take_source_rollups.unwrap_or(false) {
        tokenscope::history::RollupConflictPolicy::TakeSource
    } else {
        tokenscope::history::RollupConflictPolicy::KeepExisting
    };
    let allow = allow_overlap.unwrap_or(false);
    run_blocking("ccs_import_commit", move || {
        let history = open_history_for_import()?;
        tokenscope::import::ccs::commit(&plan_id, &history, policy, allow)
    })
    .await
}

/// H05：取消预览（丢弃计划，不写任何用量）。
#[tauri::command]
pub async fn ccs_import_discard(app: tauri::AppHandle, plan_id: String) -> Result<bool, String> {
    privacy::require_ready(&privacy::state_of(&app))?;
    run_blocking("ccs_import_discard", move || {
        Ok(tokenscope::import::ccs::discard(&plan_id))
    })
    .await
}

/// H05：来源库默认路径与存在性（只读路径解析，**不打开**库）。
///
/// 仍走统一隐私闸门：未解锁业务时不返回任何路径信息，也不接触来源库。
#[tauri::command]
pub fn ccs_import_defaults(app: tauri::AppHandle) -> Result<CcsImportDefaults, String> {
    privacy::require_ready(&privacy::state_of(&app))?;
    let path = tokenscope::import::ccs::default_source_path().map_err(|e| format!("{e:#}"))?;
    Ok(CcsImportDefaults {
        path: path.display().to_string(),
        exists: tokenscope::import::ccs::source_exists(&path),
        timezone: default_source_tz(),
    })
}

#[derive(Debug, Clone, serde::Serialize, serde::Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct CcsImportDefaults {
    pub path: String,
    pub exists: bool,
    /// 日汇总的来源统计时区假设（CCS 用本机日生成日键）。
    pub timezone: String,
}

/// H05：解析来源库路径（空/缺省 → 默认路径）。
fn resolve_ccs_path(source_path: Option<String>) -> Result<std::path::PathBuf, String> {
    match source_path.map(|p| p.trim().to_string()) {
        Some(p) if !p.is_empty() => Ok(std::path::PathBuf::from(p)),
        _ => tokenscope::import::ccs::default_source_path().map_err(|e| format!("{e:#}")),
    }
}

/// H05：导入写入的目标库（TokenScope 自己的历史库）。
fn open_history_for_import() -> anyhow::Result<tokenscope::history::HistoryDb> {
    let path = tokenscope::history::history_file_path()?;
    tokenscope::history::HistoryDb::open(&path)
}

/// H05：日汇总的来源统计时区假设——CCS 用 `localtime` 生成日键，默认记录导入
/// 时的本机时区名；用户在预览面板里改选来源时区时按用户选择记录（不宣称它是
/// UTC，也不静默替换成展示时区）。
fn resolve_source_day_tz(chosen: Option<String>) -> Result<String, String> {
    match chosen.map(|s| s.trim().to_string()) {
        Some(s) if !s.is_empty() && s != "local" => jiff::tz::TimeZone::get(&s)
            .map(|_| s.clone())
            .map_err(|_| format!("无法识别的来源时区：{s}")),
        _ => Ok(default_source_tz()),
    }
}

/// H05：日汇总的来源统计时区假设——CCS 用 `localtime` 生成日键，默认记录导入
/// 时的本机时区名（无法解析时退回 `local`，绝不宣称它是 UTC）。
fn default_source_tz() -> String {
    jiff::tz::TimeZone::system()
        .iana_name()
        .map(str::to_string)
        .unwrap_or_else(|| "local".to_string())
}

/// PR2：只读采集状态快照——仅返回内核内存状态，不扫描目录、不打开历史库、
/// 不导入 CCS、不触发任何采集。
#[tauri::command]
pub async fn collection_status(
    app: tauri::AppHandle,
) -> Result<tokenscope::collection_status::CollectionStatus, String> {
    privacy::require_ready(&privacy::state_of(&app))?;
    Ok(tokenscope::collection_status::global_tracker().snapshot())
}

/// AP03：重建缓存——采集范围与普通查询**同一份**已成功读取的配置。
///
/// 修复前此处走 `rebuild_cache(None)` → `SummaryOptions::default()`，既跳过
/// 用户停用的来源（把停用来源重新采一遍），也忽略自定义目录。现在：
/// 1. 先严格读设置（失败即报错，先于任何清理/扫描——坏配置不得清空缓存）；
/// 2. 用与查询相同的来源解析内核构造采集选项；
/// 3. 由库侧按这些选项清库重建（库不隐式读用户设置）。
#[tauri::command]
pub async fn refresh_cache(app: tauri::AppHandle) -> Result<CacheInfo, String> {
    privacy::require_ready(&privacy::state_of(&app))?;
    run_blocking("refresh_cache", move || {
        let t = std::time::Instant::now();
        let opts = rebuild_opts(load_settings_strict()).map_err(anyhow::Error::msg)?;
        let info = rebuild_cache_impl(&opts)?;
        log::info!(
            "缓存重建完成（按生效来源配置）：{} 文件 / {} 事件，{} ms",
            info.files,
            info.events,
            t.elapsed().as_millis()
        );
        Ok(info)
    })
    .await
}

/// AP03：重建用的采集选项内核（可注入读取结果以便测试）。设置读取失败
/// → Err，绝不退化成默认来源；来源与查询共用同一解析。
pub(crate) fn rebuild_opts(
    loaded: anyhow::Result<tokenscope::settings::Settings>,
) -> Result<SummaryOptions, String> {
    let ctx = tokenscope::source::discovery::DiscoveryContext::production(startup_env())
        .map_err(|e| format!("{e:#}"))?;
    rebuild_opts_in(loaded, &ctx)
}

pub(crate) fn rebuild_opts_in(
    loaded: anyhow::Result<tokenscope::settings::Settings>,
    ctx: &tokenscope::source::discovery::DiscoveryContext,
) -> Result<SummaryOptions, String> {
    let set = resolve_source_set_in(loaded, ctx)?;
    Ok(SummaryOptions {
        by: GroupBy::Day,
        source_plans: Some(set.plans),
        claude_enabled: Some(set.claude_enabled),
        codex_enabled: Some(set.codex_enabled),
        workbuddy_enabled: Some(set.workbuddy_enabled),
        workbuddy_ai_enabled: Some(set.workbuddy_ai_enabled),
        antigravity_cli_enabled: Some(set.antigravity_cli_enabled),
        refresh: true,
        ..Default::default()
    })
}

/// 应用设置（M11）。
#[tauri::command]
pub async fn settings_get(app: tauri::AppHandle) -> Result<Settings, String> {
    privacy::require_ready(&privacy::state_of(&app))?;
    run_blocking("settings_get", move || {
        let path = tokenscope::settings::settings_path()?;
        tokenscope::settings::load(&path)
    })
    .await
}

#[tauri::command]
pub async fn settings_set_price_auto_sync(
    app: tauri::AppHandle,
    enabled: bool,
) -> Result<bool, String> {
    privacy::require_ready(&privacy::state_of(&app))?;
    run_blocking("settings_set_price_auto_sync", move || {
        let path = tokenscope::settings::settings_path()?;
        // SF02：事务内基于最新文件只改 auto_sync 字段；用户关闭自动同步的
        // 值不得被另一字段的旧副本复原（含并发关闭动作/来源保存）。
        let committed = tokenscope::settings::update(&path, |s| {
            s.price_auto_sync = enabled;
            Ok(enabled)
        })?;
        if enabled {
            log::info!("价格自动同步已开启");
        } else {
            log::info!("价格自动同步已关闭");
        }
        let _ = app;
        Ok(committed)
    })
    .await
}

/// 上次视图快照（M10 后启动提速）：原样存取前端渲染结果，零类型耦合。
/// 坏文件 → None 静默忽略。
#[tauri::command]
pub async fn view_cache_load(app: tauri::AppHandle) -> Result<Option<serde_json::Value>, String> {
    privacy::require_ready(&privacy::state_of(&app))?;
    run_blocking("view_cache_load", move || {
        let path = view_cache_path()?;
        // R04：读写共用 impl（round-trip 同源）。
        view_cache_load_impl(&path)
    })
    .await
}

#[tauri::command]
pub async fn view_cache_save(
    app: tauri::AppHandle,
    value: serde_json::Value,
) -> Result<(), String> {
    privacy::require_ready(&privacy::state_of(&app))?;
    run_blocking("view_cache_save", move || {
        let t = std::time::Instant::now();
        let path = view_cache_path()?;
        view_cache_save_impl(&path, &value)?;
        log::debug!("视图快照保存：{} ms", t.elapsed().as_millis());
        Ok(())
    })
    .await
}

/// R04：视图快照原子写（宁旧勿坏）——直接覆盖写在崩溃/断电时会留下
/// 半截文件。路径可注入以便测试注入失败场景。
pub(crate) fn view_cache_save_impl(
    path: &std::path::Path,
    value: &serde_json::Value,
) -> anyhow::Result<()> {
    let json = serde_json::to_string_pretty(value)?;
    tokenscope::fsutil::atomic_write(path, json.as_bytes())
        .with_context(|| format!("写视图缓存失败: {}", path.display()))?;
    Ok(())
}

/// 读回视图快照（round-trip 测试用）。
pub(crate) fn view_cache_load_impl(
    path: &std::path::Path,
) -> anyhow::Result<Option<serde_json::Value>> {
    if !path.exists() {
        return Ok(None);
    }
    let text = std::fs::read_to_string(path)
        .with_context(|| format!("读视图缓存失败: {}", path.display()))?;
    serde_json::from_str(&text)
        .map(Some)
        .with_context(|| format!("视图快照解析失败: {}", path.display()))
}

/// 开机自启状态（M8；写系统自启动项属用户显式操作，默认关闭）。
#[tauri::command]
pub async fn autostart_status(app: tauri::AppHandle) -> Result<bool, String> {
    privacy::require_ready(&privacy::state_of(&app))?;
    run_blocking("autostart_status", move || {
        let _ = &app;
        #[cfg(feature = "acceptance")]
        {
            // AC06：acceptance 构建一律走替身（含缺根报错），绝不进真实插件
            let root = autostart_shim::valid_root(tokenscope::acceptance::root())?;
            autostart_shim::status(&root)
        }
        #[cfg(not(feature = "acceptance"))]
        {
            app.autolaunch()
                .is_enabled()
                .map_err(|e| anyhow::anyhow!("读取自启状态失败: {e}"))
        }
    })
    .await
}

#[tauri::command]
pub async fn autostart_set(app: tauri::AppHandle, enabled: bool) -> Result<bool, String> {
    privacy::require_ready(&privacy::state_of(&app))?;
    run_blocking("autostart_set", move || {
        let _ = &app;
        #[cfg(feature = "acceptance")]
        {
            // AC06：acceptance 构建一律走替身（含缺根报错），绝不进真实插件
            let root = autostart_shim::valid_root(tokenscope::acceptance::root())?;
            let committed = autostart_shim::set(&root, enabled)?;
            log::info!(
                "开机自启已{}（acceptance 替身）",
                if enabled { "开启" } else { "关闭" }
            );
            Ok(committed)
        }
        #[cfg(not(feature = "acceptance"))]
        {
            let launch = app.autolaunch();
            if enabled {
                launch
                    .enable()
                    .map_err(|e| anyhow::anyhow!("开启自启失败: {e}"))?;
            } else {
                launch
                    .disable()
                    .map_err(|e| anyhow::anyhow!("关闭自启失败: {e}"))?;
            }
            log::info!("开机自启已{}", if enabled { "开启" } else { "关闭" });
            launch
                .is_enabled()
                .map_err(|e| anyhow::anyhow!("读取自启状态失败: {e}"))
        }
    })
    .await
}

/// 后台线程池执行阻塞任务并统一错误映射与日志：
/// 失败必落日志（错误链 + 堆栈，排障不依赖前端弹窗）；成功计 debug 耗时。
async fn run_blocking<T, F>(name: &'static str, f: F) -> Result<T, String>
where
    T: Send + 'static,
    F: FnOnce() -> anyhow::Result<T> + Send + 'static,
{
    let t = std::time::Instant::now();
    let joined = tauri::async_runtime::spawn_blocking(f).await;
    let outcome = match joined {
        Ok(r) => r,
        Err(e) => {
            log::error!(
                "命令 {name} 后台任务崩溃（{} ms）: {e}",
                t.elapsed().as_millis()
            );
            return Err(format!("后台任务失败: {e}"));
        }
    };
    match outcome {
        Ok(v) => {
            log::debug!("命令 {name} 完成，{} ms", t.elapsed().as_millis());
            Ok(v)
        }
        Err(e) => {
            tokenscope::logging::log_error(
                &format!("命令 {name} 失败（{} ms）", t.elapsed().as_millis()),
                &e,
            );
            Err(e.to_string())
        }
    }
}

/// 设置页价格表视图：完整条目 + 各源路径与同步状态 + 解析警告。
#[derive(Serialize)]
pub struct PricingView {
    pub path: String,
    pub modelsdev_path: String,
    pub modelsdev_synced_at: Option<String>,
    pub modelsdev_count: usize,
    pub openrouter_path: String,
    pub openrouter_synced_at: Option<String>,
    pub openrouter_count: usize,
    pub external_count: usize,
    pub entries: Vec<tokenscope::pricing::PricingEntry>,
    pub warnings: Vec<String>,
}

/// Task 2：定价可用性状态（全局横幅数据源；与 pricing_entries 同路径解析）。
#[tauri::command]
pub async fn pricing_status(
    app: tauri::AppHandle,
) -> Result<tokenscope::pricing::PricingStatus, String> {
    privacy::require_ready(&privacy::state_of(&app))?;
    run_blocking("pricing_status", move || {
        Ok(tokenscope::pricing::pricing_status(
            Some(&pricing_file_path(None)),
            Some(&modelsdev_file_path(None)),
            Some(&openrouter_file_path(None)),
        ))
    })
    .await
}

#[tauri::command]
pub async fn pricing_entries(app: tauri::AppHandle) -> Result<PricingView, String> {
    privacy::require_ready(&privacy::state_of(&app))?;
    run_blocking("pricing_entries", move || {
        let t = std::time::Instant::now();
        let path = pricing_file_path(None);
        let snapshot = openrouter_file_path(None);
        let modelsdev = modelsdev_file_path(None);
        let (pricing, warnings) = Pricing::load(Some(&path), Some(&modelsdev), Some(&snapshot));
        let openrouter_synced_at = tokenscope::openrouter::load_snapshot(&snapshot)
            .ok()
            .flatten()
            .map(|s| s.synced_at);
        let modelsdev_synced_at = tokenscope::modelsdev::load_snapshot(&modelsdev)
            .ok()
            .flatten()
            .map(|s| s.synced_at);
        let view = PricingView {
            path: path.display().to_string(),
            modelsdev_path: modelsdev.display().to_string(),
            modelsdev_synced_at,
            modelsdev_count: pricing.modelsdev_count(),
            openrouter_path: snapshot.display().to_string(),
            openrouter_synced_at,
            openrouter_count: pricing.openrouter_count(),
            external_count: pricing.external_count(),
            entries: pricing.entries(),
            warnings,
        };
        log::info!(
            "价格表加载：models.dev {} / OpenRouter {} / 外置 {}，共 {} 条，{} ms（设置页）",
            view.modelsdev_count,
            view.openrouter_count,
            view.external_count,
            view.entries.len(),
            t.elapsed().as_millis()
        );
        Ok(view)
    })
    .await
}

/// 双源同步结果（统一形态，前端不区分具体源类型）。
#[derive(Serialize)]
pub struct SyncOutcome {
    pub source: &'static str,
    pub count: u64,
    pub path: String,
    pub synced_at: String,
}

/// 同步双在线源（models.dev 主源 + OpenRouter 备份）；单源失败不影响另一源。
#[tauri::command]
pub async fn sync_pricing_openrouter(app: tauri::AppHandle) -> Result<Vec<SyncOutcome>, String> {
    privacy::require_ready(&privacy::state_of(&app))?;
    tauri::async_runtime::spawn_blocking(|| {
        let t = std::time::Instant::now();
        log::info!("手动同步价格双源开始");
        let mut reports = Vec::new();
        let mut failures = Vec::new();
        match modelsdev::sync(&modelsdev_file_path(None)) {
            Ok(r) => {
                log::info!("models.dev 同步成功: {} 条", r.count);
                tokenscope::sync_diag::log_sync_warnings("models.dev", &r.warnings);
                reports.push(SyncOutcome {
                    source: "models.dev",
                    count: r.count,
                    path: r.path,
                    synced_at: r.synced_at,
                });
            }
            Err(e) => {
                tokenscope::logging::log_error("models.dev 同步失败", &e);
                failures.push(format!("models.dev: {e:#}"));
            }
        }
        match openrouter::sync(&openrouter_file_path(None)) {
            Ok(r) => {
                log::info!("OpenRouter 同步成功: {} 条", r.count);
                // F04：同步丢弃诊断沿统一记录函数输出——默认级别每类一条
                // WARN 汇总，逐条明细降为 debug（同一告警不再写两遍）。
                tokenscope::sync_diag::log_sync_warnings("OpenRouter", &r.diagnostics);
                reports.push(SyncOutcome {
                    source: "OpenRouter",
                    count: r.count,
                    path: r.path,
                    synced_at: r.synced_at,
                });
            }
            Err(e) => {
                tokenscope::logging::log_error("OpenRouter 同步失败", &e);
                failures.push(format!("OpenRouter: {e:#}"));
            }
        }
        if failures.is_empty() {
            log::info!("手动同步价格双源完成，{} ms", t.elapsed().as_millis());
            Ok(reports)
        } else {
            log::warn!(
                "手动同步价格双源部分失败，{} ms: {}",
                t.elapsed().as_millis(),
                failures.join("；")
            );
            Err(failures.join("；"))
        }
    })
    .await
    .map_err(|e| e.to_string())?
}

/// 打开（必要时先创建模板）外置价格文件；返回实际路径。
/// D4：建模板涉及磁盘 IO，一律后台执行（主线程纪律）。
#[tauri::command]
pub async fn open_pricing_file(app: tauri::AppHandle) -> Result<String, String> {
    privacy::require_ready(&privacy::state_of(&app))?;
    let path = pricing_file_path(None);
    let path = run_blocking("open_pricing_file", move || {
        if !path.exists() {
            if let Some(parent) = path.parent() {
                std::fs::create_dir_all(parent)?;
            }
            std::fs::write(&path, tokenscope::pricing::PRICING_TEMPLATE)?;
        }
        Ok(path)
    })
    .await?;
    #[cfg(feature = "acceptance")]
    if tokenscope::acceptance::record_opener(&path).map_err(|error| format!("{error:#}"))? {
        return Ok(path.display().to_string());
    }
    app.opener()
        .open_path(path.display().to_string(), None::<&str>)
        .map_err(|e| e.to_string())?;
    Ok(path.display().to_string())
}

/// AC06：acceptance 构建的自启隔离替身——只读写隔离根内的
/// `autostart-state.json`，真实注册表不可达；隔离根缺失/无效或状态
/// 文件读写失败一律报错，**绝不回退真实插件**。普通构建不编译本模块，
/// `autostart_status`/`autostart_set` 保持真实插件行为。
#[cfg(feature = "acceptance")]
mod autostart_shim {
    use anyhow::{Context, anyhow};
    use serde_json::json;

    /// 校验并返回替身可用的隔离根。`root()` 为 `None`（未初始化或
    /// `bootstrap_with(None)`）与根不存在/不是目录都报错——
    /// `bootstrapped()` 不能替代 `root()` 校验。
    pub fn valid_root(root: Option<std::path::PathBuf>) -> anyhow::Result<std::path::PathBuf> {
        let root =
            root.ok_or_else(|| anyhow!("验收自启替身缺少有效隔离根；拒绝使用真实自启插件"))?;
        anyhow::ensure!(
            root.is_dir(),
            "验收自启替身隔离根不存在或不是目录：{}",
            root.display()
        );
        Ok(root)
    }

    fn state_path(root: &std::path::Path) -> std::path::PathBuf {
        root.join("autostart-state.json")
    }

    /// 读替身状态；状态文件不存在 = 未开启。追踪事件带状态文件绝对路径。
    /// 根缺失/不是目录直接报错（替身自足校验，不依赖调用方先做 valid_root）。
    pub fn status(root: &std::path::Path) -> anyhow::Result<bool> {
        anyhow::ensure!(
            root.is_dir(),
            "验收自启替身隔离根不存在或不是目录：{}",
            root.display()
        );
        let path = state_path(root);
        let enabled = match std::fs::read_to_string(&path) {
            Ok(text) => {
                let value: serde_json::Value = serde_json::from_str(&text)
                    .with_context(|| format!("自启替身状态文件损坏: {}", path.display()))?;
                value
                    .get("enabled")
                    .and_then(serde_json::Value::as_bool)
                    .ok_or_else(|| {
                        anyhow!("自启替身状态文件缺少 enabled 布尔: {}", path.display())
                    })?
            }
            Err(error) if error.kind() == std::io::ErrorKind::NotFound => false,
            Err(error) => {
                return Err(anyhow!("读自启替身状态失败: {}（{error}）", path.display()));
            }
        };
        tokenscope::acceptance::record_path(
            "autostart_read",
            &path,
            json!({ "enabled": enabled }),
        )?;
        Ok(enabled)
    }

    /// 原子写替身状态并记录追踪事件；成功返回 enabled。
    /// 根缺失/不是目录直接报错（替身自足校验，不依赖调用方先做 valid_root）。
    pub fn set(root: &std::path::Path, enabled: bool) -> anyhow::Result<bool> {
        anyhow::ensure!(
            root.is_dir(),
            "验收自启替身隔离根不存在或不是目录：{}",
            root.display()
        );
        let path = state_path(root);
        let body = json!({ "enabled": enabled }).to_string();
        tokenscope::fsutil::atomic_write(&path, body.as_bytes())
            .with_context(|| format!("写自启替身状态失败: {}", path.display()))?;
        tokenscope::acceptance::record_path(
            "autostart_write",
            &path,
            json!({ "enabled": enabled }),
        )?;
        Ok(enabled)
    }
}

// AC06：自启替身契约——只读写隔离状态文件；缺根/坏文件报错，绝不触真实注册表。
// 红灯：本测试引用的 autostart_shim 模块尚未实现（编译失败即新能力缺失的因果红）。
#[cfg(all(test, feature = "acceptance"))]
mod autostart_shim_tests {
    use super::autostart_shim;

    fn temp_root(tag: &str) -> std::path::PathBuf {
        let dir = std::env::temp_dir().join(format!(
            "tokenscope-ac06-shim-{tag}-{}-{}",
            std::process::id(),
            std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .unwrap()
                .as_nanos()
        ));
        std::fs::create_dir_all(&dir).unwrap();
        dir
    }

    #[test]
    fn missing_state_file_reads_as_disabled() {
        let root = temp_root("missing");
        let enabled = autostart_shim::status(&root).unwrap();
        assert!(!enabled, "状态文件不存在 = 未开启");
        std::fs::remove_dir_all(&root).ok();
    }

    #[test]
    fn set_then_status_roundtrip() {
        let root = temp_root("roundtrip");
        let enabled = autostart_shim::set(&root, true).unwrap();
        assert!(enabled);
        assert!(autostart_shim::status(&root).unwrap());
        let enabled = autostart_shim::set(&root, false).unwrap();
        assert!(!enabled);
        assert!(!autostart_shim::status(&root).unwrap());
        std::fs::remove_dir_all(&root).ok();
    }

    #[test]
    fn corrupt_state_file_is_an_error_not_a_fallback() {
        let root = temp_root("corrupt");
        std::fs::write(root.join("autostart-state.json"), "not json {").unwrap();
        let error = autostart_shim::status(&root).unwrap_err();
        assert!(error.to_string().contains("损坏"), "{error}");
        std::fs::remove_dir_all(&root).ok();
    }

    #[test]
    fn valid_root_is_required() {
        assert!(
            autostart_shim::valid_root(None)
                .unwrap_err()
                .to_string()
                .contains("缺少有效隔离根"),
            "root() 为 None 必须报错"
        );
        let missing = temp_root("ghost");
        let missing = missing.join("no-such-dir");
        assert!(
            autostart_shim::valid_root(Some(missing)).is_err(),
            "根不存在必须报错"
        );
        let root = temp_root("ok");
        autostart_shim::valid_root(Some(root.clone())).unwrap();
        std::fs::remove_dir_all(&root).ok();
    }

    #[test]
    fn state_file_write_failures_are_errors() {
        // 根指向一个文件：状态目录不可写，读写都必须报错而不是回退
        let root = temp_root("notdir");
        let file_root = root.join("as-file");
        std::fs::write(&file_root, "x").unwrap();
        assert!(
            autostart_shim::set(&file_root, true).is_err(),
            "写失败必须报错"
        );
        assert!(
            autostart_shim::status(&file_root).is_err(),
            "读失败必须报错"
        );
        std::fs::remove_dir_all(&root).ok();
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use tokenscope::source::discovery::ProbeState;

    #[test]
    fn test_pricing_status_missing_modelsdev_snapshot() {
        // Task 2：无 models.dev 快照 → needs_sync=true（首次启动横幅依据）。
        let dir = std::env::temp_dir().join(format!("tokenscope-ps-miss-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        let st = tokenscope::pricing::pricing_status(
            None,
            Some(&dir.join("no-md.json")),
            Some(&dir.join("no-or.json")),
        );
        assert!(!st.modelsdev_available);
        assert!(st.needs_sync);
        assert!(!st.has_any_pricing);
        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn test_pricing_status_uses_cached_modelsdev_snapshot() {
        // Task 2：本地快照在位 → 离线可用，横幅不出现。
        let dir = std::env::temp_dir().join(format!("tokenscope-ps-cache-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        let md = dir.join("pricing-modelsdev.json");
        std::fs::write(
            &md,
            r#"{"v":2,"synced_at":"2026-10-05T00:00:00Z","entries":[
                {"id":"prov/x","name":null,"input":1.0,"output":2.0}
            ]}"#,
        )
        .unwrap();
        let st = tokenscope::pricing::pricing_status(None, Some(&md), None);
        assert!(st.modelsdev_available);
        assert_eq!(st.modelsdev_count, 1);
        assert_eq!(
            st.modelsdev_synced_at.as_deref(),
            Some("2026-10-05T00:00:00Z")
        );
        assert!(!st.needs_sync, "离线快照可用时不提示同步");
        assert!(st.has_any_pricing);
        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn test_pricing_status_invalid_snapshot_is_degraded() {
        // Task 2：快照损坏 → 主源降级 + 警告，needs_sync=true。
        let dir = std::env::temp_dir().join(format!("tokenscope-ps-bad-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        let md = dir.join("pricing-modelsdev.json");
        std::fs::write(&md, "not json").unwrap();
        let st = tokenscope::pricing::pricing_status(None, Some(&md), None);
        assert!(!st.modelsdev_available);
        assert!(st.needs_sync);
        assert!(
            st.warnings.iter().any(|w| w.contains("解析失败")),
            "损坏快照必须有诊断: {:?}",
            st.warnings
        );
        std::fs::remove_dir_all(&dir).ok();
    }

    /// 隔离临时目录（设置文件测试共用）。
    /// 测试用发现上下文：home 注入临时目录、空启动环境、可访问目录按
    /// canonical 身份（不触真实主目录与环境变量）。
    fn test_discovery_ctx(
        dir: &std::path::Path,
    ) -> tokenscope::source::discovery::DiscoveryContext {
        use tokenscope::source::discovery::{RootProbe, StartupEnv};
        let home = dir.join("home");
        std::fs::create_dir_all(&home).unwrap();
        let probe = |path: &std::path::Path| RootProbe {
            state: tokenscope::source::discovery::ProbeState::Ready,
            canonical: path.canonicalize().ok(),
        };
        tokenscope::source::discovery::DiscoveryContext::for_test(
            home,
            StartupEnv::default(),
            std::sync::Arc::new(probe),
        )
    }

    fn tmp_dir(tag: &str) -> std::path::PathBuf {
        let d = std::env::temp_dir().join(format!("tokenscope-{tag}-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&d);
        std::fs::create_dir_all(&d).unwrap();
        d
    }

    /// AP02：坏配置必须拒绝查询与来源状态，绝不用默认来源顶替用户配置。
    #[test]
    fn corrupt_settings_rejects_query_and_source_status() {
        let dir = tmp_dir("ap02-corrupt");
        let path = dir.join("settings.toml");
        std::fs::write(&path, "price_auto_sync = true\n[sources.claude\n").unwrap();
        // 采集探针：若入口放行（旧行为 = 回退默认来源），才会走到采集一步。
        let mut collected = 0u32;
        match resolve_source_set_impl(tokenscope::settings::load(&path)) {
            Ok(_) => collected += 1,
            Err(e) => assert!(
                e.contains("设置解析失败") || e.contains("读设置失败"),
                "错误必须携带原因: {e}"
            ),
        }
        assert_eq!(collected, 0, "配置损坏时不得回退默认来源继续采集");
        // 状态入口共用同一内核（同一错误形态）。
        let err = resolve_source_set_impl(tokenscope::settings::load(&path)).unwrap_err();
        assert!(err.contains("设置解析失败"), "{err}");
        std::fs::remove_dir_all(&dir).ok();
    }

    /// AP02：配置**在位但读不出来**（路径被目录占用）同样拒绝，不回退默认。
    #[test]
    fn unreadable_settings_does_not_enable_default_sources() {
        let dir = tmp_dir("ap02-unreadable");
        let path = dir.join("settings.toml");
        // exists() = true，read_to_string 必失败——「在位但读不出来」。
        std::fs::create_dir_all(&path).unwrap();
        let err = resolve_source_set_impl(tokenscope::settings::load(&path)).unwrap_err();
        assert!(err.contains("读设置失败"), "必须报告读取失败: {err}");
        std::fs::remove_dir_all(&dir).ok();
    }

    /// AP02：用户显式停用/自定义根在位时，配置损坏不得把它们还原成默认。
    #[test]
    fn corrupt_settings_does_not_restore_disabled_sources() {
        let dir = tmp_dir("ap02-disabled");
        let path = dir.join("settings.toml");
        std::fs::write(
            &path,
            "[sources.claude]\nenabled = false\ndir = \"D:/logs/claude\"\n[sources.codex]\nenabled = false\n[sources.workbuddy]\nenabled = false\n[sources.workbuddy_ai]\nenabled = false\n[sources.antigravity_cli]\nenabled = false\n",
        )
        .unwrap();
        let ctx = test_discovery_ctx(&dir);
        let set = resolve_source_set_in(tokenscope::settings::load(&path), &ctx).unwrap();
        assert!(
            !set.claude_enabled
                && !set.codex_enabled
                && !set.workbuddy_enabled
                && !set.workbuddy_ai_enabled
                && !set.antigravity_cli_enabled,
            "基线：五来源显式停用"
        );
        // 停用来源不产生采集计划（历史保留是查询层的事）。
        assert!(set.plans.is_empty(), "停用来源零计划: {:?}", set.plans);
        // 同一路径被破坏后：拒绝，而不是恢复默认启用和默认根。
        std::fs::write(&path, "not [valid toml").unwrap();
        assert!(resolve_source_set_in(tokenscope::settings::load(&path), &ctx).is_err());
        std::fs::remove_dir_all(&dir).ok();
    }

    /// AP02：文件缺失 = 首次启动 → 产品默认值（默认启用 + 默认根）仍成立。
    /// PR3：默认根以**注入主目录**解析（不触真实主目录），计划逐根展开。
    #[test]
    fn missing_settings_keeps_documented_defaults() {
        let dir = tmp_dir("ap02-missing");
        let path = dir.join("nested").join("settings.toml");
        let ctx = test_discovery_ctx(&dir);
        let set = resolve_source_set_in(tokenscope::settings::load(&path), &ctx).unwrap();
        assert!(
            set.claude_enabled && set.codex_enabled,
            "首次启动：两个来源默认启用"
        );
        assert_eq!(
            set.plans.len(),
            6,
            "Claude 1 根 + Codex 2 根 + WorkBuddy 2 根 + Antigravity CLI 1 根: {:?}",
            set.plans
        );
        assert!(
            set.workbuddy_enabled && set.workbuddy_ai_enabled,
            "两个 WorkBuddy 默认启用"
        );
        let claude_default = dir.join("home").join(".claude").join("projects");
        assert!(set.antigravity_cli_enabled);
        let ag_default = dir.join("home").join(".gemini").join("antigravity-cli");
        assert!(
            set.plans
                .iter()
                .any(|plan| plan.agent == AgentKind::AntigravityCli
                    && tokenscope::settings::normalized_key(&plan.root)
                        == tokenscope::settings::normalized_key(&ag_default))
        );
        assert!(
            set.plans
                .iter()
                .any(|p| p.agent == tokenscope::model::AgentKind::ClaudeCode
                    && tokenscope::settings::normalized_key(&p.root)
                        == tokenscope::settings::normalized_key(&claude_default)),
            "默认根随注入主目录: {:?}",
            set.plans
        );
        std::fs::remove_dir_all(&dir).ok();
    }

    /// AP02：关闭决策的读取失败退路**只**退回「每次询问」，不改变用户
    /// 明确表达的退出/最小化意图。
    #[test]
    fn close_decision_reading_failure_falls_back_to_ask() {
        assert_eq!(
            close_decision_impl(Err(anyhow::anyhow!("设置解析失败: settings.toml"))),
            CloseDecision::Ask
        );
        for (action, expected) in [
            (Some(CloseAction::Quit), CloseDecision::Quit),
            (Some(CloseAction::Minimize), CloseDecision::Minimize),
            (None, CloseDecision::Ask),
        ] {
            let s = Settings {
                close_action: action,
                ..Default::default()
            };
            assert_eq!(
                close_decision_impl(Ok(s)),
                expected,
                "close_action={action:?}"
            );
        }
    }

    /// AP03：重建选项由生效配置构造——与查询同一解析；配置读取失败时
    /// 重建入口先拒绝（先于清库/扫描），不退化成默认来源。
    #[test]
    fn rebuild_opts_uses_effective_sources_and_rejects_bad_settings() {
        let dir = tmp_dir("ap03-rebuild-opts");
        let path = dir.join("settings.toml");
        std::fs::write(
            &path,
            "[sources.claude]\nenabled = false\ndir = \"D:/logs/claude\"\n[sources.codex]\nenabled = true\ndir = \"D:/logs/codex\"\n",
        )
        .unwrap();
        let ctx = test_discovery_ctx(&dir);
        let o = rebuild_opts_in(tokenscope::settings::load(&path), &ctx).unwrap();
        let set = resolve_source_set_in(tokenscope::settings::load(&path), &ctx).unwrap();
        assert_eq!(
            o.source_plans.as_ref().unwrap(),
            &set.plans,
            "重建与查询必须使用同一份来源解析"
        );
        assert_eq!(
            (o.claude_enabled, o.codex_enabled),
            (Some(set.claude_enabled), Some(set.codex_enabled)),
            "停用状态必须传给重建"
        );
        assert_eq!(o.claude_enabled, Some(false));
        assert!(o.refresh, "重建必须强制全量重解析");

        // 坏配置：重建入口拒绝，绝不退化成默认来源。
        std::fs::write(&path, "not [valid toml").unwrap();
        assert!(rebuild_opts_in(tokenscope::settings::load(&path), &ctx).is_err());
        std::fs::remove_dir_all(&dir).ok();
    }

    /// AP03：设置损坏时重建必须**在读取阶段**失败——已有缓存保留，
    /// 不能留下一个被清空、又没有新数据的缓存。
    #[test]
    fn invalid_settings_does_not_clear_cache_on_rebuild() {
        let dir = tmp_dir("ap03-invalid-keeps-cache");
        let cache_dir = dir.join("cache");
        // 先用有效来源建一次真实缓存（隔离目录 + 注入价格路径与快照）。
        let claude = dir.join("claude");
        std::fs::create_dir_all(&claude).unwrap();
        std::fs::write(
            claude.join("s.jsonl"),
            r#"{"type":"assistant","timestamp":"2026-08-01T10:00:00.000Z","sessionId":"c1","message":{"id":"m1","model":"claude-sonnet-4-5","usage":{"input_tokens":100,"output_tokens":10}}}"#,
        )
        .unwrap();
        let opts = tokenscope::report::SummaryOptions {
            workbuddy_enabled: Some(false),
            workbuddy_ai_enabled: Some(false),
            antigravity_cli_enabled: Some(false),
            antigravity_cli_dir: Some(dir.join("no-antigravity")),
            pricing_path: Some(dir.join("no-pricing.toml")),
            by: GroupBy::Day,
            claude_dir: Some(claude),
            codex_enabled: Some(false),
            cache_dir: Some(cache_dir.clone()),
            pricing_index: Some(dir.join("idx.json")),
            openrouter_path: Some(dir.join("or.json")),
            modelsdev_path: Some(dir.join("md.json")),
            tz: Some("Asia/Shanghai".to_string()),
            refresh: true,
            ..Default::default()
        };
        let before = rebuild_cache_impl(&opts).unwrap();
        assert_eq!(before.events, 1, "基线：缓存里已有 1 条事件");

        // 配置损坏：重建入口在读取阶段拒绝（先于任何清理/扫描）
        let path = dir.join("settings.toml");
        std::fs::write(&path, "not [valid toml").unwrap();
        assert!(rebuild_opts(tokenscope::settings::load(&path)).is_err());

        let after = cache_stats_impl(Some(cache_dir)).unwrap();
        assert_eq!(after.files, before.files, "重建失败不得清空已有缓存");
        assert_eq!(after.events, before.events);
        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn test_parse_by_valid() {
        assert!(matches!(parse_by("day"), Ok(GroupBy::Day)));
        assert!(matches!(parse_by("model"), Ok(GroupBy::Model)));
        assert!(matches!(parse_by("project"), Ok(GroupBy::Project)));
        assert!(matches!(parse_by("agent"), Ok(GroupBy::Agent)));
        assert!(parse_by("week").is_err());
    }

    /// PR3 §9.5 第 2 条：source_config_set 只允许总开关——旧 dir 参数不再有
    /// 写入语义，且**绝不能覆盖整份新列表**（追加项/排除项逐字段保留）。
    #[test]
    fn test_source_config_set_sets_only_app_switch() {
        let dir = std::env::temp_dir().join(format!("tokenscope-t2-ovl-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        let path = dir.join("settings.toml");
        std::fs::write(&path, "price_auto_sync = true\n").unwrap();
        // 造一份新格式配置（手动追加项 + 排除项）
        tokenscope::settings::update(&path, |s| {
            s.sources.claude = Some(tokenscope::settings::SourceConfig {
                enabled: true,
                auto_discover: true,
                excluded_auto_paths: vec!["C:/excluded".into()],
                additional_paths: vec![tokenscope::settings::AdditionalSourcePath {
                    path: "C:/manual/logs".into(),
                    enabled: true,
                }],
                ..Default::default()
            });
            Ok(())
        })
        .unwrap();
        // 旧式 dir 写入被忽略：不落盘 dir，也不清掉追加项/排除项
        let committed =
            source_config_set_impl(&path, "claude", false, Some("C:/shared/logs".into())).unwrap();
        assert!(!committed.enabled);
        assert!(committed.dir.is_none(), "dir 参数不再写入");
        let s = tokenscope::settings::load(&path).unwrap();
        let cfg = s.sources.claude.as_ref().unwrap();
        assert!(!cfg.enabled);
        assert_eq!(cfg.additional_paths.len(), 1, "追加项必须保留");
        assert_eq!(cfg.excluded_auto_paths, vec!["C:/excluded".to_string()]);
        assert!(cfg.auto_discover, "自动发现开关保留");
        std::fs::remove_dir_all(&dir).ok();
    }

    /// PR3 §4.1/§9.5 第 3 条：跨应用冲突拒绝移到 `source_path_add`——
    /// 缺省（默认启用 + 默认根）的**另一应用**同样参与校验（注入主目录，
    /// 不触真实主目录与环境变量）；同应用已存在行提示不新增。
    #[test]
    fn source_path_add_rejects_cross_app_and_nested_conflicts() {
        let dir =
            std::env::temp_dir().join(format!("tokenscope-ap01-overlap-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        let path = dir.join("settings.toml");
        std::fs::write(&path, "price_auto_sync = true\n").unwrap();
        let before = std::fs::read_to_string(&path).unwrap();
        let read = || std::fs::read_to_string(&path).unwrap();
        let ctx = test_discovery_ctx(&dir);
        let home = dir.join("home");
        let codex_default = home.join(".codex").join("sessions");

        // Claude 追加目录 = Codex 默认根（Codex 缺省启用）→ 跨应用拒绝。
        let r = source_path_add_impl(
            &path,
            &ctx,
            &home,
            "claude",
            &codex_default.display().to_string(),
        );
        let err = r.expect_err("撞缺省 Codex 默认根必须拒绝");
        assert!(err.to_string().contains("与 codex 来源"), "{err}");
        assert_eq!(read(), before, "被拒绝的配置不得落盘");

        for (agent, root) in [
            ("workbuddy", &ctx.workbuddy_default_root),
            ("workbuddy-ai", &ctx.workbuddy_ai_default_root),
            ("antigravity-cli", &ctx.antigravity_cli_default_root),
        ] {
            let err =
                source_path_add_impl(&path, &ctx, &home, "claude", &root.display().to_string())
                    .expect_err("其他已启用来源的默认根不能追加");
            assert!(
                err.to_string().contains(&format!("与 {agent} 来源")),
                "{err}"
            );
            assert_eq!(read(), before, "被拒绝的配置不得落盘");
        }

        // 嵌套：Codex 默认根的父目录同样拒绝。
        let parent = codex_default.parent().unwrap().display().to_string();
        assert!(
            source_path_add_impl(&path, &ctx, &home, "claude", &parent).is_err(),
            "与默认根嵌套的目录必须拒绝"
        );
        assert_eq!(read(), before);

        // 同应用：与已存在的行相同 → already_exists（不重复新增）。
        let claude_default = home.join(".claude").join("projects");
        std::fs::create_dir_all(&claude_default).unwrap();
        let r = source_path_add_impl(
            &path,
            &ctx,
            &home,
            "claude",
            &claude_default.display().to_string(),
        )
        .unwrap();
        assert!(
            matches!(r, SourcePathAddOutcome::AlreadyExists { .. }),
            "与默认根相同 → 提示已存在: {r:?}"
        );
        assert_eq!(read(), before, "已存在不得新增");

        // 形态校验：相对路径拒绝；整个用户主目录拒绝。
        assert!(
            source_path_add_impl(&path, &ctx, &home, "claude", "relative/logs").is_err(),
            "相对路径必须拒绝"
        );
        assert!(
            source_path_add_impl(&path, &ctx, &home, "claude", &home.display().to_string())
                .is_err(),
            "整个用户主目录必须拒绝"
        );

        // 合法追加：独立目录 → 写入事务，enabled=true。
        let manual = dir.join("manual-claude");
        std::fs::create_dir_all(&manual).unwrap();
        let r = source_path_add_impl(&path, &ctx, &home, "claude", &manual.display().to_string())
            .unwrap();
        let SourcePathAddOutcome::Added { id } = r else {
            panic!("合法追加必须 Added: {r:?}");
        };
        assert!(!id.is_empty());
        let s = tokenscope::settings::load(&path).unwrap();
        let cfg = s.sources.claude.as_ref().unwrap();
        assert_eq!(cfg.additional_paths.len(), 1);
        assert_eq!(cfg.additional_paths[0].path, manual.display().to_string());
        assert!(cfg.additional_paths[0].enabled);
        std::fs::remove_dir_all(&dir).ok();
    }

    /// PR3 §9.5 第 3 条：remove 只删手动项；set_enabled 作用于该行全部
    /// origin（禁用 → 排除项 + 手动 false；开启 → 逆操作）。
    #[test]
    fn source_path_remove_and_set_enabled_follow_row_semantics() {
        let dir = std::env::temp_dir().join(format!("tokenscope-sp-row-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        let path = dir.join("settings.toml");
        std::fs::write(&path, "price_auto_sync = true\n").unwrap();
        let ctx = test_discovery_ctx(&dir);
        let home = dir.join("home");
        let claude_default = home.join(".claude").join("projects");
        std::fs::create_dir_all(&claude_default).unwrap();
        let manual = dir.join("manual");
        std::fs::create_dir_all(&manual).unwrap();

        // 追加一个与默认根不同的手动目录
        source_path_add_impl(&path, &ctx, &home, "claude", &manual.display().to_string()).unwrap();
        let s = tokenscope::settings::load(&path).unwrap();
        let manual_path = s.source_config(AgentKind::ClaudeCode).additional_paths[0]
            .path
            .clone();

        // 行 id：默认根与手动根各成一行（不同身份）
        let resolved = tokenscope::source::discovery::resolve_sources(
            &ctx,
            &s.source_config(AgentKind::ClaudeCode),
            &s.source_config(AgentKind::Codex),
            &s.source_config(AgentKind::WorkBuddy),
            &s.source_config(AgentKind::WorkBuddyAi),
            &s.source_config(AgentKind::AntigravityCli),
        );
        let manual_row = resolved
            .roots
            .iter()
            .find(|r| {
                r.agent == tokenscope::model::AgentKind::ClaudeCode
                    && r.origins.iter().any(|o| o.config_path == manual_path)
            })
            .unwrap()
            .id()
            .to_string();
        let default_row = resolved
            .roots
            .iter()
            .find(|r| {
                r.agent == tokenscope::model::AgentKind::ClaudeCode
                    && r.origins.iter().all(|o| o.config_path != manual_path)
            })
            .unwrap()
            .id()
            .to_string();

        // 禁用默认根行：排除项写入，手动项不受影响
        source_path_set_enabled_impl(&path, &ctx, "claude", &default_row, false).unwrap();
        let s = tokenscope::settings::load(&path).unwrap();
        let cfg = s.source_config(AgentKind::ClaudeCode);
        assert_eq!(cfg.excluded_auto_paths.len(), 1, "排除项写入");
        assert!(cfg.additional_paths[0].enabled, "手动项不受影响");

        // 禁用手动行：手动项 enabled=false
        source_path_set_enabled_impl(&path, &ctx, "claude", &manual_row, false).unwrap();
        let s = tokenscope::settings::load(&path).unwrap();
        assert!(!s.source_config(AgentKind::ClaudeCode).additional_paths[0].enabled);

        // 移除手动项：additional 清空，排除项保留（默认根保持停用）
        source_path_remove_impl(&path, &ctx, "claude", &manual_row).unwrap();
        let s = tokenscope::settings::load(&path).unwrap();
        assert!(
            s.source_config(AgentKind::ClaudeCode)
                .additional_paths
                .is_empty()
        );
        assert_eq!(
            s.source_config(AgentKind::ClaudeCode)
                .excluded_auto_paths
                .len(),
            1
        );

        // 纯自动行不可移除；未知 id → 来源已变化；开启 → 排除项清空
        assert!(source_path_remove_impl(&path, &ctx, "claude", &default_row).is_err());
        source_path_set_enabled_impl(&path, &ctx, "claude", &default_row, true).unwrap();
        let s = tokenscope::settings::load(&path).unwrap();
        assert!(
            s.source_config(AgentKind::ClaudeCode)
                .excluded_auto_paths
                .is_empty()
        );
        assert!(source_path_set_enabled_impl(&path, &ctx, "claude", "z:/gone", true).is_err());
        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn source_path_list_rows_route_toggles_to_each_agent() {
        use tokenscope::source::discovery::{DiscoveryContext, StartupEnv, filesystem_probe};

        let dir = tmp_dir("sp-five-list-toggle");
        let path = dir.join("settings.toml");
        let ctx =
            DiscoveryContext::for_test(dir.join("home"), StartupEnv::default(), filesystem_probe());
        let cases = [
            (AgentKind::ClaudeCode, "claude", &ctx.claude_default_root),
            (AgentKind::Codex, "codex", &ctx.codex_default_roots[0]),
            (
                AgentKind::WorkBuddy,
                "workbuddy",
                &ctx.workbuddy_default_root,
            ),
            (
                AgentKind::WorkBuddyAi,
                "workbuddy-ai",
                &ctx.workbuddy_ai_default_root,
            ),
            (
                AgentKind::AntigravityCli,
                "antigravity-cli",
                &ctx.antigravity_cli_default_root,
            ),
        ];
        for (_, _, root) in cases {
            std::fs::create_dir_all(root).unwrap();
        }
        let rows = source_paths_list_impl(&path, &ctx).unwrap();
        assert_eq!(rows.len(), cases.len(), "每个实际默认根显示一行: {rows:?}");
        for (kind, expected_agent, root) in cases {
            let row = rows
                .iter()
                .find(|row| row.path == root.to_string_lossy())
                .unwrap_or_else(|| panic!("缺少 {expected_agent} 的来源行: {rows:?}"));
            assert!(row.row_enabled && row.enabled && row.identity_confirmed);
            let before = tokenscope::settings::load(&path).unwrap();

            // 模拟设置页：直接回传列表给出的 agent 和 id，不在测试中重算行标识。
            source_path_set_enabled_impl(&path, &ctx, &row.agent, &row.id, false).unwrap_or_else(
                |err| panic!("{expected_agent} 行返回的 {} 无法停用: {err:#}", row.agent),
            );
            assert_eq!(row.agent, expected_agent);
            let after = tokenscope::settings::load(&path).unwrap();
            for other in AgentKind::ALL {
                let mut expected = before.source_config(other);
                if other == kind {
                    expected
                        .excluded_auto_paths
                        .push(root.display().to_string());
                }
                assert_eq!(
                    after.source_config(other),
                    expected,
                    "{other:?} 的配置不应误改"
                );
            }
            let current = source_paths_list_impl(&path, &ctx).unwrap();
            assert!(current.iter().any(|item| item.id == row.id
                && item.agent == row.agent
                && !item.row_enabled
                && !item.enabled));

            source_path_set_enabled_impl(&path, &ctx, &row.agent, &row.id, true).unwrap();
            let restored = tokenscope::settings::load(&path).unwrap();
            for other in AgentKind::ALL {
                assert_eq!(restored.source_config(other), before.source_config(other));
            }
            let current = source_paths_list_impl(&path, &ctx).unwrap();
            assert!(current.iter().any(|item| item.id == row.id
                && item.agent == row.agent
                && item.row_enabled
                && item.enabled));
        }
    }

    #[test]
    fn source_paths_reset_default_keeps_switch_other_sources_and_history() {
        use tokenscope::history::{EventWrite, HistoryDb, WritePrecedence};
        use tokenscope::model::TokenCounts;
        use tokenscope::settings::{AdditionalSourcePath, SourceConfig};

        let dir = tmp_dir("sp-reset-default");
        let path = dir.join("settings.toml");
        let db = HistoryDb::open(&dir.join("history.db")).unwrap();
        let ts = "2026-12-01T12:00:00Z".parse().unwrap();
        db.write_batch(&[EventWrite {
            event_key: "synthetic-reset-usage".into(),
            app: AgentKind::ClaudeCode,
            ts,
            model_raw: "synthetic".into(),
            model_identity: "synthetic".into(),
            session_id: None,
            record_id: None,
            project_key: None,
            session_initial_cwd: None,
            event_cwd: None,
            tokens: TokenCounts {
                input: 10,
                ..Default::default()
            },
            precedence: WritePrecedence::NativeLog,
            observed_at: ts,
            aliases: Vec::new(),
            origins: Vec::new(),
        }])
        .unwrap();
        assert_eq!(db.event_count().unwrap(), 1);
        for target in AgentKind::ALL {
            tokenscope::settings::update(&path, |s| {
                for (index, kind) in AgentKind::ALL.into_iter().enumerate() {
                    set_source_config(
                        s,
                        kind,
                        SourceConfig {
                            enabled: index % 2 == 0,
                            auto_discover: false,
                            excluded_auto_paths: vec![
                                dir.join(format!("excluded-{index}")).display().to_string(),
                            ],
                            additional_paths: vec![AdditionalSourcePath {
                                path: dir.join(format!("manual-{index}")).display().to_string(),
                                enabled: index % 2 != 0,
                            }],
                            ..Default::default()
                        },
                    )?;
                }
                Ok(())
            })
            .unwrap();
            let before = tokenscope::settings::load(&path).unwrap();
            source_paths_reset_default_impl(&path, agent_name(target)).unwrap();
            let after = tokenscope::settings::load(&path).unwrap();
            for kind in AgentKind::ALL {
                let old = before.source_config(kind);
                let expected = if kind == target {
                    SourceConfig {
                        enabled: old.enabled,
                        ..Default::default()
                    }
                } else {
                    old
                };
                assert_eq!(after.source_config(kind), expected, "slot {kind:?}");
            }
            assert_eq!(db.event_count().unwrap(), 1);
        }
    }

    #[test]
    fn source_paths_reset_default_clears_only_the_target_legacy_directory() {
        use tokenscope::settings::SourceConfig;
        let dir = tmp_dir("sp-reset-legacy");
        let path = dir.join("settings.toml");
        std::fs::write(&path, "[sources.claude]\nenabled = false\ndir = \"old-claude\"\n\n[sources.codex]\ndir = \"old-codex\"\n").unwrap();
        let before = tokenscope::settings::load(&path).unwrap();
        assert!(before.source_config(AgentKind::ClaudeCode).legacy_format);
        assert!(before.source_config(AgentKind::Codex).legacy_format);
        source_paths_reset_default_impl(&path, "claude").unwrap();
        let after = tokenscope::settings::load(&path).unwrap();
        assert_eq!(
            after.source_config(AgentKind::ClaudeCode),
            SourceConfig {
                enabled: false,
                ..Default::default()
            },
        );
        assert_eq!(
            after.source_config(AgentKind::Codex),
            before.source_config(AgentKind::Codex)
        );
    }

    #[test]
    fn source_path_add_and_remove_preserve_other_agent_configs() {
        use tokenscope::settings::{AdditionalSourcePath, SourceConfig};
        use tokenscope::source::discovery::{DiscoveryContext, StartupEnv, filesystem_probe};

        let dir = tmp_dir("sp-agent-add-remove");
        let home = dir.join("home");
        let path = dir.join("settings.toml");
        let ctx = DiscoveryContext::for_test(&home, StartupEnv::default(), filesystem_probe());
        tokenscope::settings::update(&path, |s| {
            for kind in AgentKind::ALL {
                let existing = dir.join("existing").join(kind.as_str());
                std::fs::create_dir_all(&existing)?;
                set_source_config(
                    s,
                    kind,
                    SourceConfig {
                        enabled: kind != AgentKind::Codex,
                        auto_discover: false,
                        excluded_auto_paths: vec![home.join(kind.as_str()).display().to_string()],
                        additional_paths: vec![AdditionalSourcePath {
                            path: existing.display().to_string(),
                            enabled: kind != AgentKind::Codex,
                        }],
                        ..Default::default()
                    },
                )?;
            }
            Ok(())
        })
        .unwrap();
        let before = tokenscope::settings::load(&path).unwrap();

        for (kind, agent) in [
            (AgentKind::WorkBuddy, "workbuddy"),
            (AgentKind::WorkBuddyAi, "workbuddy-ai"),
            (AgentKind::AntigravityCli, "antigravity-cli"),
        ] {
            let manual = dir.join("new").join(agent);
            std::fs::create_dir_all(&manual).unwrap();
            let new_path = manual.display().to_string();
            let r = source_path_add_impl(&path, &ctx, &home, agent, &new_path).unwrap();
            let SourcePathAddOutcome::Added { id } = r else {
                panic!("{agent} 独立新目录必须 Added: {r:?}");
            };
            let after = tokenscope::settings::load(&path).unwrap();
            let mut expected = before.clone();
            expected
                .sources
                .config_mut(kind)
                .unwrap()
                .additional_paths
                .push(AdditionalSourcePath {
                    path: new_path.clone(),
                    enabled: true,
                });
            assert_eq!(
                after.sources.codex, before.sources.codex,
                "新增 {agent} 不得改写 Codex 的总开关、自动发现、排除项或手动项"
            );
            assert_eq!(after, expected, "仅 {agent} 的新手动项应被写入");

            let rows = source_paths_list_impl(&path, &ctx).unwrap();
            let row = rows.iter().find(|row| row.path == new_path).unwrap();
            assert_eq!((row.agent.as_str(), row.id.as_str()), (agent, id.as_str()));
            source_path_remove_impl(&path, &ctx, &row.agent, &row.id).unwrap();
            assert_eq!(tokenscope::settings::load(&path).unwrap(), before);
            assert!(manual.is_dir(), "移除设置不得删除来源目录");
        }
    }

    /// PR3 §9.0 第 3/5 条 + §9.5 第 4 条：每轮采集以**本轮解析的计划**为准
    /// （冻结语义），配置变化影响下一轮；损坏设置拒绝且不扩范围。
    #[test]
    fn collection_opts_follow_current_settings_per_round() {
        let dir = std::env::temp_dir().join(format!("tokenscope-sp-freeze-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        let path = dir.join("settings.toml");
        std::fs::write(&path, "price_auto_sync = true\n").unwrap();
        let ctx = test_discovery_ctx(&dir);
        let home = dir.join("home");
        let claude_default = home.join(".claude").join("projects");
        std::fs::create_dir_all(&claude_default).unwrap();
        let manual = dir.join("manual");
        std::fs::create_dir_all(&manual).unwrap();

        // 第一轮：只有默认根
        let o1 = collection_opts_from_in(tokenscope::settings::load(&path), &ctx).unwrap();
        let plans1 = o1.source_plans.clone().unwrap();
        assert_eq!(
            plans1.len(),
            6,
            "默认 Claude 1 + Codex 2 + WorkBuddy 2 + Antigravity CLI 1"
        );

        // 追加手动目录 → 下一轮计划并入（本轮已冻结的由运行时持有）
        source_path_add_impl(&path, &ctx, &home, "claude", &manual.display().to_string()).unwrap();
        let o2 = collection_opts_from_in(tokenscope::settings::load(&path), &ctx).unwrap();
        let plans2 = o2.source_plans.clone().unwrap();
        assert_eq!(plans2.len(), 7, "新目录下一轮出现");
        assert!(
            plans2
                .iter()
                .any(|p| tokenscope::settings::normalized_key(&p.root)
                    == tokenscope::settings::normalized_key(&manual))
        );

        // 停用 Claude → 下一轮不含该应用，其他来源仍参与。
        source_config_set_impl(&path, "claude", false, None).unwrap();
        let o3 = collection_opts_from_in(tokenscope::settings::load(&path), &ctx).unwrap();
        assert!(
            o3.source_plans
                .as_ref()
                .unwrap()
                .iter()
                .all(|p| p.agent != tokenscope::model::AgentKind::ClaudeCode)
        );
        source_config_set_impl(&path, "antigravity-cli", false, None).unwrap();
        let o4 = collection_opts_from_in(tokenscope::settings::load(&path), &ctx).unwrap();
        assert_eq!(o4.antigravity_cli_enabled, Some(false));
        assert!(
            o4.source_plans
                .as_ref()
                .unwrap()
                .iter()
                .all(|p| p.agent != AgentKind::AntigravityCli)
        );
        assert!(plans1.iter().any(|p| p.agent == AgentKind::AntigravityCli));

        // 损坏设置：拒绝且不扩范围（Err，非默认来源）
        std::fs::write(&path, "not [valid toml").unwrap();
        assert!(collection_opts_from_in(tokenscope::settings::load(&path), &ctx).is_err());
        std::fs::remove_dir_all(&dir).ok();
    }

    /// 回归（PR #14 CI 实测）：缺失/非目录的纯自动根不得进采集计划——每根
    /// 一实例下它们只会每轮产生"目录不存在"警告，把常态缺失（多数机器没有
    /// `archived_sessions`）变成常驻"部分异常"胶囊（计划 §2：缺失"不每轮报
    /// 错"）。列表行不受影响；手动配置的缺失根仍进计划。
    #[test]
    fn missing_auto_roots_excluded_from_plans_manual_missing_stays() {
        let dir = tmp_dir("sp-missing-auto");
        let path = dir.join("settings.toml");
        std::fs::write(&path, "price_auto_sync = true\n").unwrap();
        let home = dir.join("home");
        std::fs::create_dir_all(&home).unwrap();
        // 探测器如实反映存在性（与生产 filesystem_probe 同分类）
        use tokenscope::source::discovery::{DiscoveryContext, RootProbe, StartupEnv};
        let probe = |p: &std::path::Path| RootProbe {
            state: if p.exists() {
                ProbeState::Ready
            } else {
                ProbeState::Missing
            },
            canonical: p.canonicalize().ok(),
        };
        let ctx = DiscoveryContext::for_test(
            home.clone(),
            StartupEnv::default(),
            std::sync::Arc::new(probe),
        );
        // 只创建 codex sessions；claude 默认根与 codex archived_sessions 保持缺失
        std::fs::create_dir_all(home.join(".codex").join("sessions")).unwrap();
        let o = collection_opts_from_in(tokenscope::settings::load(&path), &ctx).unwrap();
        let plans = o.source_plans.clone().unwrap();
        assert_eq!(
            plans.len(),
            1,
            "缺失自动根不进计划，只保留真实存在的 codex sessions: {plans:?}"
        );
        assert_eq!(plans[0].agent, tokenscope::model::AgentKind::Codex);

        // 手动缺失根（合法保存）仍进计划——用户显式配置，采集层保留提示
        let manual = dir.join("manual-not-created");
        source_path_add_impl(&path, &ctx, &home, "claude", &manual.display().to_string()).unwrap();
        let o2 = collection_opts_from_in(tokenscope::settings::load(&path), &ctx).unwrap();
        let plans2 = o2.source_plans.clone().unwrap();
        assert!(
            plans2
                .iter()
                .any(|p| tokenscope::settings::normalized_key(&p.root)
                    == tokenscope::settings::normalized_key(&manual)),
            "手动缺失根保留在计划中: {plans2:?}"
        );
        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn disabled_manual_origin_at_missing_default_does_not_change_status_or_plan() {
        use tokenscope::settings::{AdditionalSourcePath, Settings, SourceConfig};
        use tokenscope::source::discovery::{DiscoveryContext, StartupEnv, filesystem_probe};

        let dir = tmp_dir("sp-disabled-duplicate");
        let config_path = dir.join("settings.toml");
        let ctx =
            DiscoveryContext::for_test(dir.join("home"), StartupEnv::default(), filesystem_probe());
        let path = ctx.workbuddy_default_root.display().to_string();
        let mut observed = Vec::new();
        for manual in [None, Some(false), Some(true)] {
            tokenscope::settings::update(&config_path, |settings| {
                settings.sources.workbuddy = manual.map(|enabled| SourceConfig {
                    additional_paths: vec![AdditionalSourcePath {
                        path: path.clone(),
                        enabled,
                    }],
                    ..Default::default()
                });
                Ok(())
            })
            .unwrap();
            let settings: Settings = tokenscope::settings::load(&config_path).unwrap();
            let resolved = tokenscope::source::discovery::resolve_source_settings(&ctx, &settings);
            let mut roots = resolved
                .roots
                .iter()
                .filter(|row| row.agent == AgentKind::WorkBuddy);
            assert_eq!(
                roots.next().unwrap().origins.len(),
                if manual.is_some() { 2 } else { 1 }
            );
            assert!(roots.next().is_none(), "同路径候选只合并成一行");

            let rows = source_paths_list_impl(&config_path, &ctx).unwrap();
            let row = rows
                .iter()
                .find(|row| row.agent == "workbuddy" && row.path == path);
            match manual {
                None => assert!(row.is_none()),
                Some(_) => assert!(row.unwrap().origins.iter().any(|origin| origin == "手动")),
            }
            let status = source_status_with(&settings, &ctx)
                .unwrap()
                .into_iter()
                .find(|row| row.agent == AgentKind::WorkBuddy)
                .unwrap();
            assert_eq!((status.dir.as_str(), status.files), (path.as_str(), 0));
            let opts = collection_opts_from_in(Ok(settings), &ctx).unwrap();
            let plans = opts.source_plans.as_ref().unwrap();
            assert!(plans.iter().all(|plan| plan.agent == AgentKind::WorkBuddy
                && plan.root == ctx.workbuddy_default_root));
            let plan_count = plans.len();
            let report = tokenscope::report::summary(&SummaryOptions {
                agent: Some(AgentKind::WorkBuddy),
                cache_dir: Some(dir.join("cache")),
                history_path: Some(dir.join("history.db")),
                pricing_path: Some(dir.join("no-pricing.toml")),
                openrouter_path: Some(dir.join("no-openrouter.json")),
                modelsdev_path: Some(dir.join("no-modelsdev.json")),
                pricing_index: Some(dir.join("pricing-index.json")),
                ..opts
            })
            .unwrap();
            let warning = report.warnings.iter().any(|warning| {
                warning.starts_with("WorkBuddy 目录不存在") && warning.contains(&path)
            });
            observed.push((status.state, plan_count, warning));
        }
        assert_eq!(
            observed,
            [
                ("not_installed", 0, false),
                ("not_installed", 0, false),
                ("missing", 1, true),
            ]
        );
    }

    /// 审阅 §23.2 补修：跨应用根冲突在发现层标记后，双方行都不进本轮采集
    /// 计划（手改设置才能构造——设置页 add 已拒绝跨应用冲突）。
    #[test]
    fn cross_app_conflicted_roots_excluded_from_plans() {
        use tokenscope::source::discovery::{DiscoveryContext, RootProbe, StartupEnv};
        let dir = tmp_dir("sp-cross-app-conflict");
        let path = dir.join("settings.toml");
        let shared = dir.join("shared");
        std::fs::create_dir_all(&shared).unwrap();
        let codex_own = dir.join("codex-own");
        std::fs::create_dir_all(&codex_own).unwrap();
        let shared_fwd = shared.display().to_string().replace('\\', "/");
        let own_fwd = codex_own.display().to_string().replace('\\', "/");
        // 手写 TOML：claude 与 codex 各含 shared 追加项，codex 另含独立根
        std::fs::write(
            &path,
            format!(
                "[sources.claude]\nenabled = true\nauto_discover = false\n[[sources.claude.additional_paths]]\npath = \"{shared_fwd}\"\nenabled = true\n\n[sources.codex]\nenabled = true\nauto_discover = false\n[[sources.codex.additional_paths]]\npath = \"{shared_fwd}\"\nenabled = true\n[[sources.codex.additional_paths]]\npath = \"{own_fwd}\"\nenabled = true\n"
            ),
        )
        .unwrap();
        let home = dir.join("home");
        std::fs::create_dir_all(&home).unwrap();
        let probe = |p: &std::path::Path| RootProbe {
            state: if p.exists() {
                ProbeState::Ready
            } else {
                ProbeState::Missing
            },
            canonical: p.canonicalize().ok(),
        };
        let ctx =
            DiscoveryContext::for_test(home, StartupEnv::default(), std::sync::Arc::new(probe));
        let o = collection_opts_from_in(tokenscope::settings::load(&path), &ctx).unwrap();
        let plans = o.source_plans.clone().unwrap();
        assert_eq!(
            plans.len(),
            1,
            "只有 Codex 独立根进计划，冲突双方都排除: {plans:?}"
        );
        assert_eq!(plans[0].agent, tokenscope::model::AgentKind::Codex);
        assert_eq!(
            tokenscope::settings::normalized_key(&plans[0].root),
            tokenscope::settings::normalized_key(&codex_own)
        );
        // 列表行仍显示冲突双方（state=conflicted + 对方路径诊断）
        let rows = source_paths_list_impl(&path, &ctx).unwrap();
        let conflicted: Vec<_> = rows.iter().filter(|r| r.state == "conflicted").collect();
        assert_eq!(conflicted.len(), 2, "冲突双方行都显示: {rows:?}");
        for r in &conflicted {
            assert!(
                r.diagnostics.iter().any(|d| d.contains("冲突")),
                "行诊断写明冲突: {:?}",
                r.diagnostics
            );
        }
        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn dashboard_source_status_distinguishes_conflict_from_empty() {
        use tokenscope::settings::AdditionalSourcePath;
        use tokenscope::source::discovery::{DiscoveryContext, StartupEnv, filesystem_probe};

        let dir = tmp_dir("dashboard-source-conflict");
        let path = dir.join("settings.toml");
        let shared = dir.join("shared");
        let own = dir.join("antigravity-own");
        let ctx =
            DiscoveryContext::for_test(dir.join("home"), StartupEnv::default(), filesystem_probe());
        let write_transcript = |root: &std::path::Path, input: u64| {
            let logs = root.join("brain/synthetic/.system_generated/logs");
            std::fs::create_dir_all(&logs).unwrap();
            let line = serde_json::json!({
                "step_index": 1,
                "type": "PLANNER_RESPONSE",
                "source": "MODEL",
                "status": "DONE",
                "created_at": "2026-11-28T12:00:00Z",
                "input_tokens": input,
                "model": "fixture"
            });
            std::fs::write(logs.join("transcript.jsonl"), format!("{line}\n")).unwrap();
        };
        write_transcript(&shared, 80);
        let manual = |root: &std::path::Path| AdditionalSourcePath {
            path: root.display().to_string(),
            enabled: true,
        };
        tokenscope::settings::update(&path, |settings| {
            for agent in AgentKind::ALL {
                let enabled = matches!(agent, AgentKind::Codex | AgentKind::AntigravityCli);
                set_source_config(
                    settings,
                    agent,
                    tokenscope::settings::SourceConfig {
                        enabled,
                        auto_discover: false,
                        additional_paths: if enabled {
                            vec![manual(&shared)]
                        } else {
                            vec![]
                        },
                        ..Default::default()
                    },
                )?;
            }
            Ok(())
        })
        .unwrap();

        let statuses =
            || source_status_with(&tokenscope::settings::load(&path).unwrap(), &ctx).unwrap();
        let collection_options = || {
            let opts = collection_opts_from_in(tokenscope::settings::load(&path), &ctx).unwrap();
            SummaryOptions {
                cache_dir: Some(dir.join("cache")),
                history_path: Some(dir.join("history.db")),
                pricing_path: Some(dir.join("no-pricing.toml")),
                openrouter_path: Some(dir.join("no-openrouter.json")),
                modelsdev_path: Some(dir.join("no-modelsdev.json")),
                pricing_index: Some(dir.join("pricing-index.json")),
                ..opts
            }
        };
        let assert_settings_conflict = || {
            let rows = source_paths_list_impl(&path, &ctx).unwrap();
            let conflicted: Vec<_> = rows
                .iter()
                .filter(|row| row.state == "conflicted" && row.path == shared.to_string_lossy())
                .collect();
            assert_eq!(conflicted.len(), 2);
            for (agent, peer) in [("codex", "antigravity-cli"), ("antigravity-cli", "codex")] {
                let row = conflicted
                    .iter()
                    .find(|row| row.agent == agent)
                    .unwrap_or_else(|| panic!("缺少 {agent} 冲突行: {conflicted:?}"));
                assert!(row.diagnostics.iter().any(|message| {
                    message.contains(&format!("与 {peer} 的 {} 冲突", shared.display()))
                }));
            }
        };
        assert_settings_conflict();
        let none = collection_options();
        assert!(none.source_plans.as_ref().unwrap().is_empty());
        assert!(!tokenscope::report::collect_only(&none).unwrap().changed);
        for row in statuses()
            .into_iter()
            .filter(|row| matches!(row.agent, AgentKind::Codex | AgentKind::AntigravityCli))
        {
            assert_eq!((row.state, row.exists, row.files), ("conflict", true, 0));
            assert_eq!(row.dir, shared.display().to_string());
        }

        std::fs::create_dir_all(&own).unwrap();
        tokenscope::settings::update(&path, |settings| {
            settings
                .sources
                .antigravity_cli
                .as_mut()
                .unwrap()
                .additional_paths
                .push(manual(&own));
            Ok(())
        })
        .unwrap();
        let ag_status = || {
            statuses()
                .into_iter()
                .find(|row| row.agent == AgentKind::AntigravityCli)
                .unwrap()
        };
        let still_conflicted = ag_status();
        assert_eq!(
            (
                still_conflicted.state,
                still_conflicted.exists,
                still_conflicted.files
            ),
            ("conflict", true, 0)
        );
        assert_eq!(still_conflicted.dir, shared.display().to_string());

        write_transcript(&own, 9);
        tokenscope::settings::update(&path, |settings| {
            settings
                .sources
                .antigravity_cli
                .as_mut()
                .unwrap()
                .additional_paths
                .push(manual(&own.join("brain")));
            Ok(())
        })
        .unwrap();
        let ready = ag_status();
        assert_eq!((ready.state, ready.exists, ready.files), ("ready", true, 1));
        assert_settings_conflict();
        let selected = collection_options();
        assert_eq!(selected.source_plans.as_ref().unwrap().len(), 2);
        assert!(tokenscope::report::collect_only(&selected).unwrap().changed);
        let history = tokenscope::history::HistoryDb::open(&dir.join("history.db")).unwrap();
        assert_eq!(history.totals().unwrap().input, 9);
    }

    #[test]
    fn test_source_config_set_invalid_settings_keeps_file() {
        // Task 7.1：损坏设置直接报错，绝不 unwrap_or_default 后覆盖用户文件。
        let dir = std::env::temp_dir().join(format!("tokenscope-t71-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        let path = dir.join("settings.toml");
        let corrupt = r#"{"price_auto_sync": true, "broken""#;
        std::fs::write(&path, corrupt).unwrap();
        let r = source_config_set_impl(&path, "claude", false, None);
        assert!(r.is_err(), "损坏设置必须报错");
        assert_eq!(
            std::fs::read_to_string(&path).unwrap(),
            corrupt,
            "用户文件必须原样保留"
        );
        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn test_view_cache_round_trip() {
        let dir = std::env::temp_dir().join(format!("tokenscope-vc-rt-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        let path = dir.join("view-cache.json");
        assert!(
            view_cache_load_impl(&path).unwrap().is_none(),
            "缺文件 = None"
        );
        let payload = serde_json::json!({
            "v": 4,
            "saved_at": "2026-10-07T00:00:00Z",
            "filters": {"by": "model", "agent": "all", "range": null, "drill": null, "tz": "UTC"},
            "report": {"groups": [], "totals": {}},
            "events": {"rows": [], "total": 0, "warnings": []}
        });
        view_cache_save_impl(&path, &payload).unwrap();
        let back = view_cache_load_impl(&path).unwrap().unwrap();
        assert_eq!(back, payload, "完整 payload 原样往返");
        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn test_view_cache_atomic_failure_keeps_previous() {
        // 目标路径被目录占用 → rename 失败 → 旧文件原样保留（宁旧勿坏）。
        let dir = std::env::temp_dir().join(format!("tokenscope-vc-fail-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        let path = dir.join("view-cache.json");
        let good = serde_json::json!({"v": 4, "saved_at": "first"});
        view_cache_save_impl(&path, &good).unwrap();
        // 把目标路径变成目录：rename 必定失败
        std::fs::remove_file(&path).unwrap();
        std::fs::create_dir_all(&path).unwrap();
        let r = view_cache_save_impl(&path, &serde_json::json!({"v": 4, "saved_at": "second"}));
        assert!(r.is_err(), "目标为目录必须失败");
        // 临时文件已清理
        let leftovers: Vec<_> = std::fs::read_dir(&dir)
            .unwrap()
            .filter_map(|e| e.ok())
            .filter(|e| e.file_name().to_string_lossy().contains(".tmp-"))
            .collect();
        assert!(
            leftovers.is_empty(),
            "失败的临时文件必须清理: {leftovers:?}"
        );
        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn test_parse_agent_valid() {
        assert_eq!(parse_agent(None).unwrap(), None);
        assert_eq!(parse_agent(Some("all")).unwrap(), None);
        assert_eq!(
            parse_agent(Some("claude")).unwrap(),
            Some(AgentKind::ClaudeCode)
        );
        assert_eq!(parse_agent(Some("codex")).unwrap(), Some(AgentKind::Codex));
        assert!(parse_agent(Some("gemini")).is_err());
    }

    #[test]
    fn test_parse_rollups_mode() {
        use tokenscope::report::RollupsMode;
        // L-P3-3：H08 新增参数的解析契约——缺省/空白 = 自动参与，
        // detail_only 独立成档，未知值显式报错。
        assert_eq!(parse_rollups_mode(None).unwrap(), RollupsMode::Auto);
        assert_eq!(parse_rollups_mode(Some("")).unwrap(), RollupsMode::Auto);
        assert_eq!(parse_rollups_mode(Some("auto")).unwrap(), RollupsMode::Auto);
        assert_eq!(
            parse_rollups_mode(Some(" detail_only ")).unwrap(),
            RollupsMode::DetailOnly
        );
        assert_eq!(
            parse_rollups_mode(Some("detail-only")).unwrap_err(),
            "未知的日粒度历史模式：detail-only"
        );
    }

    #[test]
    fn test_close_decision_from_settings() {
        // 关闭三态：未配置 = 询问；配置了默认动作 = 直接执行。
        assert!(matches!(
            close_decision_from(&Settings::default()),
            CloseDecision::Ask
        ));
        let s = Settings {
            close_action: Some(CloseAction::Minimize),
            ..Default::default()
        };
        assert!(matches!(close_decision_from(&s), CloseDecision::Minimize));
        let s = Settings {
            close_action: Some(CloseAction::Quit),
            ..Default::default()
        };
        assert!(matches!(close_decision_from(&s), CloseDecision::Quit));
    }

    #[test]
    fn test_settings_set_close_action_impl() {
        let dir = std::env::temp_dir().join(format!("tokenscope-close-set-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        let path = dir.join("settings.toml");
        // minimize → 落盘
        let out = settings_set_close_action_impl(&path, Some("minimize".into())).unwrap();
        assert_eq!(out.as_deref(), Some("minimize"));
        assert_eq!(
            tokenscope::settings::load(&path).unwrap().close_action,
            Some(CloseAction::Minimize)
        );
        // quit → 落盘
        settings_set_close_action_impl(&path, Some("quit".into())).unwrap();
        assert_eq!(
            tokenscope::settings::load(&path).unwrap().close_action,
            Some(CloseAction::Quit)
        );
        // None = 恢复每次询问
        settings_set_close_action_impl(&path, None).unwrap();
        assert_eq!(
            tokenscope::settings::load(&path).unwrap().close_action,
            None
        );
        // 非法值：报错且文件原样保留
        let before = std::fs::read_to_string(&path).unwrap();
        assert!(settings_set_close_action_impl(&path, Some("tray".into())).is_err());
        assert_eq!(std::fs::read_to_string(&path).unwrap(), before);
        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn test_persist_close_action_merges_without_touching_other_fields() {
        // 记忆勾选：只写 close_action，其他字段（price_auto_sync/sources）保留；
        // minimize=true → Minimize，false → Quit。
        let dir =
            std::env::temp_dir().join(format!("tokenscope-close-persist-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        let path = dir.join("settings.toml");
        std::fs::write(&path, "price_auto_sync = false\n").unwrap();
        persist_close_action(&path, true).unwrap();
        let s = tokenscope::settings::load(&path).unwrap();
        assert_eq!(s.close_action, Some(CloseAction::Minimize));
        assert!(!s.price_auto_sync, "已有字段必须保留");
        persist_close_action(&path, false).unwrap();
        assert_eq!(
            tokenscope::settings::load(&path).unwrap().close_action,
            Some(CloseAction::Quit)
        );
        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn test_close_hide_error_is_propagated() {
        // F08：hide 失败必须透传为可重试错误（含原始原因），不得吞掉；
        // 成功路径返回 Ok 且不产生错误信息。
        let err = close_minimize_with(|| Err("webview busy".to_string()))
            .expect_err("hide 失败必须返回 Err");
        assert!(
            err.contains("webview busy") && err.contains("可重试"),
            "错误须携带原因并标注可重试: {err}"
        );
        assert!(close_minimize_with(|| Ok(())).is_ok());
    }

    #[test]
    fn test_ensure_toml_migrates_legacy_or_writes_template() {
        // open_settings_file 首建语义：
        // a) 无遗留 → 写全字段注释模板（解析即默认值）；
        // b) 有遗留 json → load+save 迁移（值保留、json 改名 .bak）；
        // c) toml 已在位 → 原样不动。
        let dir =
            std::env::temp_dir().join(format!("tokenscope-ensure-toml-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        let path = dir.join("settings.toml");
        // c) 已存在：不改内容
        std::fs::write(&path, "price_auto_sync = false\n").unwrap();
        tokenscope::settings::ensure_toml(&path).unwrap();
        assert_eq!(
            std::fs::read_to_string(&path).unwrap(),
            "price_auto_sync = false\n"
        );
        // a) 空目录 → 模板
        std::fs::remove_file(&path).unwrap();
        tokenscope::settings::ensure_toml(&path).unwrap();
        assert_eq!(
            std::fs::read_to_string(&path).unwrap(),
            tokenscope::settings::SETTINGS_TEMPLATE
        );
        // b) 遗留 json → 迁移
        std::fs::remove_file(&path).unwrap();
        std::fs::write(dir.join("settings.json"), r#"{"price_auto_sync": false}"#).unwrap();
        tokenscope::settings::ensure_toml(&path).unwrap();
        assert!(!tokenscope::settings::load(&path).unwrap().price_auto_sync);
        assert!(dir.join("settings.json.bak").exists());
        std::fs::remove_dir_all(&dir).ok();
    }

    /// U03：时区命令内核——写入归一化值、清除回缺省、非法值拒绝且不落盘。
    #[test]
    fn test_settings_set_timezone_impl() {
        let dir = tmp_dir("u03-timezone");
        let path = dir.join("settings.toml");
        // 写入：trim 归一化后落盘，返回值即落盘值
        let out = settings_set_timezone_impl(&path, Some("  UTC ".into())).unwrap();
        assert_eq!(out.as_deref(), Some("UTC"));
        assert_eq!(
            tokenscope::settings::load(&path)
                .unwrap()
                .timezone
                .as_deref(),
            Some("UTC")
        );
        // 事务内只改 timezone：相邻字段（关闭动作）保留
        settings_set_close_action_impl(&path, Some("quit".into())).unwrap();
        settings_set_timezone_impl(&path, Some("America/New_York".into())).unwrap();
        let s = tokenscope::settings::load(&path).unwrap();
        assert_eq!(s.timezone.as_deref(), Some("America/New_York"));
        assert_eq!(s.close_action, Some(CloseAction::Quit), "相邻字段必须保留");
        // None = 清除该字段（回到缺省 Asia/Shanghai 语义）
        assert!(settings_set_timezone_impl(&path, None).unwrap().is_none());
        assert!(
            tokenscope::settings::load(&path)
                .unwrap()
                .timezone
                .is_none()
        );
        // 非法值：报错、文件字节不动、已有值保持
        settings_set_timezone_impl(&path, Some("UTC".into())).unwrap();
        let before = std::fs::read_to_string(&path).unwrap();
        for bad in ["Not/AZone", "", "  "] {
            let err = settings_set_timezone_impl(&path, Some(bad.into())).unwrap_err();
            assert!(err.to_string().contains("时区"), "错误必须可读: {err}");
        }
        assert_eq!(
            std::fs::read_to_string(&path).unwrap(),
            before,
            "非法值不得落盘"
        );
        assert_eq!(
            tokenscope::settings::load(&path)
                .unwrap()
                .timezone
                .as_deref(),
            Some("UTC")
        );
        std::fs::remove_dir_all(&dir).ok();
    }

    /// U06：自动读取间隔——非法值拒绝保存（文件字节不动），合法值落盘可读回；
    /// 连续保存后读到的等于最后一次。
    #[test]
    fn settings_set_collect_interval_validates_and_commits() {
        let dir = tmp_dir("u06-interval");
        let path = dir.join("settings.toml");
        // 事务内只改间隔：相邻字段（时区）保留。
        settings_set_timezone_impl(&path, Some("UTC".into())).unwrap();
        assert_eq!(settings_set_collect_interval_impl(&path, 30).unwrap(), 30);
        let s = tokenscope::settings::load(&path).unwrap();
        assert_eq!(s.collect_interval_secs, Some(30));
        assert_eq!(s.timezone.as_deref(), Some("UTC"), "相邻字段必须保留");

        let before = std::fs::read_to_string(&path).unwrap();
        for bad in [0u32, 7, 45, 601] {
            let err = settings_set_collect_interval_impl(&path, bad).unwrap_err();
            assert!(
                err.to_string().contains("自动读取间隔"),
                "错误必须中文可读: {err}"
            );
        }
        assert_eq!(
            std::fs::read_to_string(&path).unwrap(),
            before,
            "非法值不得落盘（文件字节不动）"
        );

        assert_eq!(settings_set_collect_interval_impl(&path, 600).unwrap(), 600);
        assert_eq!(
            tokenscope::settings::load(&path)
                .unwrap()
                .collect_interval_secs,
            Some(600),
            "连续保存后读到的必须等于最后一次选择"
        );
        std::fs::remove_dir_all(&dir).ok();
    }

    /// i18n：界面语言——非法值拒绝保存（文件字节不动），合法值落盘可读回；
    /// 事务内只改 language：相邻字段（时区）保留。
    #[test]
    fn settings_set_language_validates_and_commits() {
        let dir = tmp_dir("i18n-language");
        let path = dir.join("settings.toml");
        settings_set_timezone_impl(&path, Some("UTC".into())).unwrap();
        assert_eq!(
            settings_set_language_impl(&path, "en-US".into()).unwrap(),
            "en-US"
        );
        let s = tokenscope::settings::load(&path).unwrap();
        assert_eq!(s.language.as_deref(), Some("en-US"));
        assert_eq!(s.timezone.as_deref(), Some("UTC"), "相邻字段必须保留");

        let before = std::fs::read_to_string(&path).unwrap();
        for bad in ["fr-FR", "", "  ", "ZH_cn"] {
            let err = settings_set_language_impl(&path, bad.into()).unwrap_err();
            assert!(
                err.to_string().contains("界面语言"),
                "错误必须中文可读: {err}"
            );
        }
        assert_eq!(
            std::fs::read_to_string(&path).unwrap(),
            before,
            "非法值不得落盘（文件字节不动）"
        );

        assert_eq!(
            settings_set_language_impl(&path, "  zh-CN ".into()).unwrap(),
            "zh-CN",
            "trim 后命中合法值"
        );
        std::fs::remove_dir_all(&dir).ok();
    }
}
