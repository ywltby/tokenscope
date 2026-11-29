//! Claude Code 适配器：扫描 `~/.claude/projects/<项目slug>/*.jsonl`。
//!
//! 口径（依据本机实测，见 docs/plans/archive 的 M1 计划与 M4 重构）：
//! - 只取 `type == "assistant"` 行的 `message.usage`，产出**未去重**事件
//!   （`record_id` = message.id，跨文件去重由全局 dedupe 步骤执行）；
//! - H02：`isSidechain` **不再**是用量排除条件——子代理请求同样是真实用量，
//!   一并纳入（计划 §2 不变量 1）；仅 `<synthetic>` 与畸形行跳过并计数；
//! - 身份隔离仍然保留：sidechain 行的 cwd 属另一执行上下文，不参与本会话
//!   项目根的推进（否则一条子代理记录会把主链的归属推到别的目录）；
//! - 项目身份：按会话维护**项目根**（阶段 B / B01 定稿规则）——进入当前根的
//!   子目录仍归该根，越出当前根即视为新项目（`ProjectRootTracker`）；
//!   会话完全无可信 cwd 时回落文件身份（A03：唯一正向映射解析出的真实路径 >
//!   相对根的父目录路径，即真实布局下的 slug；根下散放记 "(根目录)"）。

use std::collections::HashMap;
use std::path::{Path, PathBuf};
use std::sync::Arc;

use anyhow::Result;
use jiff::Timestamp;
use serde::Deserialize;

use super::claude_projects::ProjectMapping;
use super::project_path::{self, ProjectRootTracker};
use super::{CollectStats, FileParse, Source, read_text};
use crate::model::{AgentKind, ClaudeCopyEvidence, UsageEvent};

pub const SYNTHETIC_MODEL: &str = "<synthetic>";

/// 顶层标识读取（2026-11-07）：只接受非空字符串；缺失、空白、数字/对象等
/// 类型异常都按"没有证据"处理，不产生坏行——旧日志照常入账。
fn text_id(value: Option<&serde_json::Value>) -> Option<String> {
    value
        .and_then(serde_json::Value::as_str)
        .filter(|s| !s.trim().is_empty())
        .map(str::to_string)
}

#[derive(Default, Deserialize)]
struct ClaudeLine {
    #[serde(rename = "type", default)]
    kind: String,
    #[serde(rename = "isSidechain", default)]
    is_sidechain: bool,
    #[serde(default)]
    timestamp: Option<String>,
    #[serde(rename = "sessionId", default)]
    session_id: String,
    /// 2026-11-07：跨会话复制证据的原始请求标识。缺失、空值、类型异常一律
    /// 视为"没有证据"——不阻断本行解析，也不参与任何猜测合并。
    #[serde(rename = "requestId", default)]
    request_id: Option<serde_json::Value>,
    /// 2026-11-07：本行消息 UUID（同一条消息的多条流式观察各自不同）。
    #[serde(default)]
    uuid: Option<serde_json::Value>,
    /// A02：会话上下文里的 cwd（顶层字段）。缺失、空值、类型异常一律只是
    /// 「没有可信身份」——路径提取容错与 usage 校验分开，不产生坏行。
    #[serde(default)]
    cwd: Option<serde_json::Value>,
    #[serde(default)]
    message: Option<ClaudeMessage>,
}

#[derive(Default, Deserialize)]
struct ClaudeMessage {
    #[serde(default)]
    id: String,
    #[serde(default)]
    model: String,
    #[serde(default)]
    usage: Option<ClaudeUsage>,
}

#[derive(Default, Deserialize)]
struct ClaudeUsage {
    #[serde(default)]
    input_tokens: u64,
    #[serde(default)]
    output_tokens: u64,
    #[serde(default)]
    cache_creation_input_tokens: u64,
    #[serde(default)]
    cache_read_input_tokens: u64,
    /// N18：缓存写分项（Anthropic `cache_creation` 对象）。宽容读取为
    /// `serde_json::Value` 后手工取两键——缺键 = 未知（不得当 0），
    /// 类型异常（字符串/浮点/负数）同样只是分项未知，**不得连累事件
    /// 本体**（usage 四桶照常解析，事件不按坏行跳过）。
    #[serde(default)]
    cache_creation: Option<serde_json::Value>,
}

/// N18：从 `cache_creation` 取 5 分钟 / 1 小时缓存写分项并做可信校验。
/// 二者都是 `cache_creation_input_tokens`（写总量）的内部构成，
/// 5m+1h 必须等于总量才算可信分档；否则（缺一键、类型异常、与总量
/// 不一致）返回 None = 分项未知——宁缺毋假，不猜造另一档，也不把
/// 已知部分单独当全貌。解析层只读取，不二次计入任何总量。
fn claude_cache_write_split(value: Option<&serde_json::Value>, total: u64) -> Option<(u64, u64)> {
    let value = value?;
    // as_u64：仅接受非负整数——字符串、浮点、布尔一律 None（未知）。
    let five_min = value
        .get("ephemeral_5m_input_tokens")
        .and_then(|v| v.as_u64())?;
    let one_hour = value
        .get("ephemeral_1h_input_tokens")
        .and_then(|v| v.as_u64())?;
    if five_min.checked_add(one_hour)? == total {
        Some((five_min, one_hour))
    } else {
        None
    }
}

pub struct ClaudeSource {
    root: PathBuf,
    /// A03：项目映射（slug → 真实路径身份）。默认禁用——只有采集层明确
    /// 注入（默认账户配置或显式配置路径）才启用，自定义来源不读本机映射。
    mapping: Arc<ProjectMapping>,
}

impl ClaudeSource {
    pub fn new(root: impl Into<PathBuf>) -> Self {
        Self {
            root: root.into(),
            mapping: Arc::new(ProjectMapping::disabled()),
        }
    }

    /// A03：带项目映射的构造器（采集层注入；测试同样显式注入）。
    pub fn with_mapping(root: impl Into<PathBuf>, mapping: Arc<ProjectMapping>) -> Self {
        Self {
            root: root.into(),
            mapping,
        }
    }

    pub fn mapping(&self) -> &ProjectMapping {
        &self.mapping
    }

    pub fn default_root() -> Result<PathBuf> {
        // RC10：验收模式一律用隔离根下的来源目录，**绝不**回退真实
        // ~/.claude/projects（哪怕该目录不存在也只报"目录不存在"）。
        if let Some(dir) =
            crate::acceptance::source_dir_override(crate::model::AgentKind::ClaudeCode)
        {
            return Ok(dir.join("projects"));
        }
        let home = dirs::home_dir().ok_or_else(|| anyhow::anyhow!("无法定位用户主目录"))?;
        Ok(home.join(".claude").join("projects"))
    }

    /// A03：默认账户的 Claude 配置路径（`~/.claude.json`）。验收模式走隔离根
    /// 下的 `sources/claude/claude.json`，**绝不**读取真实账户配置。
    pub fn default_mapping_path() -> Result<PathBuf> {
        if let Some(dir) =
            crate::acceptance::source_dir_override(crate::model::AgentKind::ClaudeCode)
        {
            return Ok(dir.join("claude.json"));
        }
        let home = dirs::home_dir().ok_or_else(|| anyhow::anyhow!("无法定位用户主目录"))?;
        Ok(home.join(".claude.json"))
    }

    /// 文件身份 = 会话 cwd 不可用时的兜底：相对根的父目录路径（C2/R03，
    /// 真实布局 `projects/<slug>/` 下即 slug 本身）；A03 起，该 slug 若能在
    /// 注入的映射里唯一正向命中，则改用归一化真实路径作为身份。
    fn project_of(&self, path: &Path) -> String {
        let legacy = self.slug_of(path);
        if legacy == "(根目录)" {
            return legacy;
        }
        match self.mapping.resolve(&legacy) {
            Some(identity) => identity.to_string(),
            // 未命中 / 冲突 slug / 映射禁用：保持独立 slug 身份，不做前缀猜测。
            None => legacy,
        }
    }

    /// 相对采集根的父目录路径（真实布局下 = 项目 slug）。
    fn slug_of(&self, path: &Path) -> String {
        let parent = match path.parent() {
            Some(p) if p == self.root => return "(根目录)".to_string(),
            Some(p) => p,
            None => return "(根目录)".to_string(),
        };
        let rel = parent
            .strip_prefix(&self.root)
            .map(|p| p.to_string_lossy().into_owned())
            .unwrap_or_else(|_| parent.display().to_string());
        if rel.is_empty() {
            "(根目录)".to_string()
        } else {
            rel
        }
    }
}

impl Source for ClaudeSource {
    fn agent(&self) -> AgentKind {
        AgentKind::ClaudeCode
    }

    fn root(&self) -> &Path {
        &self.root
    }

    /// A03：映射状态与内容摘要——变化即让文件缓存与查询复用键失效。
    fn context_revision(&self) -> &str {
        self.mapping.revision()
    }

    fn discover_with_errors(&self) -> (Vec<PathBuf>, Vec<String>) {
        // 独立调用（单测/状态）：自带台账，同样防环
        let mut ledger = super::DirVisitLedger::default();
        self.discover_with_ledger(&mut ledger)
    }

    fn discover_with_ledger(
        &self,
        ledger: &mut super::DirVisitLedger,
    ) -> (Vec<PathBuf>, Vec<String>) {
        // 根目录缺失由调用方统一告警（"目录不存在"），不在此重复记异常。
        if !self.root.is_dir() {
            return (Vec::new(), Vec::new());
        }
        let mut out = Vec::new();
        let mut errors = Vec::new();
        super::walk_jsonl_guarded(&self.root, self.agent(), ledger, &mut out, &mut errors);
        out.sort();
        (out, errors)
    }

    fn parse_file(&self, path: &Path) -> FileParse {
        let mut stats = CollectStats::default();
        let mut events = Vec::new();
        let project = self.project_of(path);
        let source_path = path.display().to_string();
        match read_text(path) {
            Ok(text) => ingest_text(&text, &source_path, &project, &mut stats, &mut events),
            // 读取失败（B4）：计 io_errors、返回空产物——报告层据此跳过
            // 成功缓存并告警，不与"坏行"（内容问题）混计。
            Err(_) => stats.io_errors += 1,
        }
        stats.events = events.len() as u64;
        FileParse {
            stats,
            events,
            ..FileParse::default()
        }
    }
}

/// N18：集成测试入口（解析 → 事件 → 计价的端到端验证用）。
#[doc(hidden)]
pub fn claude_ingest_for_test(
    text: &str,
    source_path: &str,
    file_project: &str,
    stats: &mut CollectStats,
    events: &mut Vec<UsageEvent>,
) {
    ingest_text(text, source_path, file_project, stats, events)
}

fn ingest_text(
    text: &str,
    source_path: &str,
    file_project: &str,
    stats: &mut CollectStats,
    events: &mut Vec<UsageEvent>,
) {
    // 阶段 B：一次读取、按行序推进每个 session 的项目根状态机（子目录归并、
    // 越出当前根即新项目），事件直接带归宿；不得为每个事件重读文件。
    // 完全无可信 cwd 的会话回落文件身份（唯一映射 > slug，见 project_of）。
    let mut scan = ClaudeScan::default();
    for (line_no, line) in text.lines().enumerate() {
        if line.trim().is_empty() {
            continue;
        }
        stats.lines_seen += 1;
        ingest_line(
            line,
            line_no as u64,
            source_path,
            file_project,
            stats,
            events,
            &mut scan,
        );
    }
}

/// 单文件扫描状态（阶段 B）：按 sessionId 维护项目根状态机与会话初始目录；
/// sidechain（子代理）上下文**单独**维护一份，互不影响。
#[derive(Default)]
struct ClaudeScan {
    /// sessionId → 项目根（无 sessionId 的记录共用空串分组，仅限本文件）。
    trackers: HashMap<String, ProjectRootTracker>,
    /// sessionId → 会话首个有效 cwd（B02 的 `session_initial_cwd`）。
    initials: HashMap<String, String>,
    /// H02 修订：sidechain 行自己的上下文——子代理可能是**独立的一整份日志**
    ///（全是 `isSidechain: true`），它的可信 cwd 只能进这里，既不推进主链
    /// 项目根，也不会让自己退化成"用目录名当项目"。
    sidechain_trackers: HashMap<String, ProjectRootTracker>,
    sidechain_initials: HashMap<String, String>,
}

fn ingest_line(
    line: &str,
    line_no: u64,
    source_path: &str,
    file_project: &str,
    stats: &mut CollectStats,
    events: &mut Vec<UsageEvent>,
    scan: &mut ClaudeScan,
) {
    let rec: ClaudeLine = match serde_json::from_str(line) {
        Ok(r) => r,
        Err(_) => {
            stats.bad_lines += 1;
            return;
        }
    };
    // 身份上下文采集——非 assistant 行（user/system/attachment 等）同样提供；
    // sidechain 记录进**自己的**上下文（不参与主会话身份，反之亦然）。
    // 归一化失败（相对路径、类型异常、空值）不写入、不影响后续行，也不计坏行。
    if let Some(key) = rec
        .cwd
        .as_ref()
        .and_then(serde_json::Value::as_str)
        .and_then(project_path::normalize_project_path)
    {
        if rec.is_sidechain {
            scan.sidechain_initials
                .entry(rec.session_id.clone())
                .or_insert_with(|| key.clone());
            scan.sidechain_trackers
                .entry(rec.session_id.clone())
                .or_default()
                .observe(&key);
        } else {
            scan.initials
                .entry(rec.session_id.clone())
                .or_insert_with(|| key.clone());
            scan.trackers
                .entry(rec.session_id.clone())
                .or_default()
                .observe(&key);
        }
    }
    if rec.kind != "assistant" {
        return;
    }
    let Some(msg) = rec.message.as_ref() else {
        stats.bad_lines += 1;
        return;
    };
    // trim 后比较（H-P3-2）：真实 Claude Code 恒写精确 "<synthetic>"，
    // 但带空白的变体同样是合成行——按字面比较会让它以 0 token 计入请求。
    if msg.model.trim() == SYNTHETIC_MODEL {
        stats.skipped_synthetic += 1;
        return;
    }
    if msg.model.trim().is_empty() {
        // 模型名为空的用量行无法归属模型，也无法入库：计坏行跳过，
        // 不让一条坏记录把整份日志（乃至整批采集）拖垮。
        stats.bad_lines += 1;
        return;
    }
    let Some(usage) = msg.usage.as_ref() else {
        stats.bad_lines += 1;
        return;
    };
    let Some(ts_str) = rec.timestamp.as_deref() else {
        stats.bad_lines += 1;
        return;
    };
    let ts: Timestamp = match ts_str.parse() {
        Ok(t) => t,
        Err(_) => {
            stats.bad_lines += 1;
            return;
        }
    };
    if msg.id.is_empty() {
        // 无 id 无法参与全局去重，计入坏行避免重复计费风险。
        stats.bad_lines += 1;
        return;
    }

    // 阶段 B：归属 = **该行所属上下文**的项目根（主链与子代理各自维护，
    // 子代理的 cwd 不推进主链根，主链 cwd 也不冒充子代理的归属）；
    // 两个上下文都没有可信 cwd 时才回落文件身份。
    let (tracker, initials) = if rec.is_sidechain {
        (
            scan.sidechain_trackers.get(&rec.session_id),
            scan.sidechain_initials.get(&rec.session_id),
        )
    } else {
        (
            scan.trackers.get(&rec.session_id),
            scan.initials.get(&rec.session_id),
        )
    };
    // 子代理上下文没有可信 cwd 时退回主链根（同一会话内的相对位置），
    // 仍没有才用文件身份。
    let (tracker, initials) = match (tracker, rec.is_sidechain) {
        (Some(t), _) => (Some(t), initials),
        (None, true) => (
            scan.trackers.get(&rec.session_id),
            scan.initials.get(&rec.session_id),
        ),
        (None, false) => (None, initials),
    };
    let project = tracker
        .and_then(ProjectRootTracker::root)
        .map_or_else(|| file_project.to_string(), str::to_string);
    let event_cwd = tracker
        .and_then(ProjectRootTracker::cwd)
        .map(str::to_string);
    let session_initial_cwd = initials.cloned();

    // N18：可信分档判定（两键齐且 5m+1h == 写总量）；不可信一律未知，
    // 分项字段保持 0——写总量本身不受影响，也不会被分项重复计入。
    let split = claude_cache_write_split(
        usage.cache_creation.as_ref(),
        usage.cache_creation_input_tokens,
    )
    .unwrap_or((0, 0));
    let split_known = claude_cache_write_split(
        usage.cache_creation.as_ref(),
        usage.cache_creation_input_tokens,
    )
    .is_some();

    let event = UsageEvent {
        ts,
        agent: AgentKind::ClaudeCode,
        model: msg.model.clone(),
        session_id: rec.session_id.clone(),
        project,
        session_initial_cwd,
        event_cwd,
        record_id: msg.id.clone(),
        // 复制证据：三元组缺一不可（message.id 在上面已校验非空），否则
        // 只保留会话内身份，跨会话合并完全不发生。
        claude_copy: match (text_id(rec.request_id.as_ref()), text_id(rec.uuid.as_ref())) {
            (Some(request_id), Some(uuid)) => Some(ClaudeCopyEvidence { request_id, uuid }),
            _ => None,
        },
        codex_response: None,
        codex_legacy_origin: None,
        line: line_no,
        source_path: source_path.to_string(),
        input_tokens: usage.input_tokens,
        output_tokens: usage.output_tokens,
        cache_write_tokens: usage.cache_creation_input_tokens,
        cache_read_tokens: usage.cache_read_input_tokens,
        cache_write_5m: split.0,
        cache_write_1h: split.1,
        cache_write_split_known: split_known,
    };
    // SF08：source→model 公共桶边界——四字段独立来源同样校验可表示性
    //（异常组合计 bad_lines 跳过，不回绕）。
    if event.validate_buckets().is_err() {
        stats.bad_lines += 1;
        return;
    }
    events.push(event);
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::source::Collection;

    fn collect_text(text: &str) -> Collection {
        let mut stats = CollectStats::default();
        let mut events = Vec::new();
        ingest_text(text, "test.jsonl", "proj-t", &mut stats, &mut events);
        stats.events = events.len() as u64;
        Collection {
            agent: AgentKind::ClaudeCode,
            events,
            stats,
            warnings: Vec::new(),
        }
    }

    fn assistant(id: &str, ts: &str, usage: &str) -> String {
        format!(
            r#"{{"type":"assistant","timestamp":"{ts}","sessionId":"s1","message":{{"id":"{id}","model":"claude-sonnet-4-5","usage":{usage}}}}}"#
        )
    }

    #[test]
    fn test_parse_typical() {
        let col = collect_text(
            &[
                r#"{"type":"user","timestamp":"2026-07-17T08:00:00.000Z","sessionId":"s1","message":{"role":"user"}}"#.to_string(),
                assistant(
                    "m1",
                    "2026-07-17T08:00:01.000Z",
                    r#"{"input_tokens":10,"output_tokens":2,"cache_creation_input_tokens":3,"cache_read_input_tokens":4}"#,
                ),
                r#"{"type":"system","timestamp":"2026-07-17T08:00:02.000Z","content":"x"}"#.to_string(),
            ]
            .join("\n"),
        );
        assert_eq!(col.events.len(), 1);
        let e = &col.events[0];
        assert_eq!(e.model, "claude-sonnet-4-5");
        assert_eq!(e.project, "proj-t");
        assert_eq!(e.record_id, "m1");
        assert_eq!(e.input_tokens, 10);
        assert_eq!(e.output_tokens, 2);
        assert_eq!(e.cache_write_tokens, 3);
        assert_eq!(e.cache_read_tokens, 4);
        assert_eq!(col.stats.lines_seen, 3);
        assert_eq!(col.stats.bad_lines, 0);
    }

    #[test]
    fn test_parse_badline() {
        let col = collect_text(&[
            "not json at all".to_string(),
            assistant(
                "m1",
                "2026-07-17T08:00:01.000Z",
                r#"{"input_tokens":1,"output_tokens":1,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}"#,
            ),
            // 缺 usage
            r#"{"type":"assistant","timestamp":"2026-07-17T08:00:02.000Z","sessionId":"s1","message":{"id":"m2","model":"m"}}"#.to_string(),
            // 缺时间戳
            r#"{"type":"assistant","sessionId":"s1","message":{"id":"m3","model":"m","usage":{"input_tokens":1,"output_tokens":1}}}"#.to_string(),
            // 时间戳格式非法
            r#"{"type":"assistant","timestamp":"yesterday","sessionId":"s1","message":{"id":"m4","model":"m","usage":{"input_tokens":1,"output_tokens":1}}}"#.to_string(),
            // 缺 message.id
            r#"{"type":"assistant","timestamp":"2026-07-17T08:00:03.000Z","sessionId":"s1","message":{"model":"m","usage":{"input_tokens":1,"output_tokens":1}}}"#.to_string(),
        ].join("\n"));
        assert_eq!(col.events.len(), 1);
        assert_eq!(col.stats.bad_lines, 5);
        assert_eq!(col.stats.lines_seen, 6);
    }

    #[test]
    fn test_parse_no_dedupe_here() {
        // M4 起重复行由全局 dedupe 处理，source 层原样产出。
        let col = collect_text(&[
            assistant(
                "m1",
                "2026-07-17T08:00:00.000Z",
                r#"{"input_tokens":10,"output_tokens":10,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}"#,
            ),
            assistant(
                "m1",
                "2026-07-17T08:00:01.000Z",
                r#"{"input_tokens":30,"output_tokens":30,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}"#,
            ),
        ].join("\n"));
        assert_eq!(col.events.len(), 2);
        assert_eq!(col.stats.duplicates_dropped, 0);
    }

    #[test]
    fn test_sidechain_usage_included_without_advancing_project_root() {
        // H02：子代理请求同样是真实用量，不再被排除（计划 §2 不变量 1）；
        // 但 sidechain 的 cwd 属另一执行上下文——不得推进本会话项目根。
        let lines = [
            r#"{"type":"user","timestamp":"2026-07-17T08:00:00.000Z","sessionId":"s1","cwd":"/work/main"}"#.to_string(),
            assistant(
                "m1",
                "2026-07-17T08:00:01.000Z",
                r#"{"input_tokens":1,"output_tokens":1,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}"#,
            ),
            r#"{"type":"assistant","isSidechain":true,"timestamp":"2026-07-17T08:00:02.000Z","sessionId":"s1","cwd":"/other/place","message":{"id":"m2","model":"m","usage":{"input_tokens":9,"output_tokens":9}}}"#
                .to_string(),
            assistant(
                "m3",
                "2026-07-17T08:00:03.000Z",
                r#"{"input_tokens":2,"output_tokens":2,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}"#,
            ),
        ]
        .join("\n");
        let col = collect_text(&lines);
        assert_eq!(col.events.len(), 3, "子代理用量并入，独立请求相加");
        assert_eq!(col.stats.skipped_sidechain, 0);
        // H02 + 审阅 #12：sidechain 有自己的执行上下文——它的可信 cwd 用于
        // **自己**的事件归属（独立子代理日志不会退化成"用目录名当项目"），
        // 但绝不能推进主链项目根。
        let by_line = |line: u64| -> &str {
            col.events
                .iter()
                .find(|e| e.line == line)
                .map(|e| e.project.as_str())
                .expect("行序存在")
        };
        assert_eq!(by_line(1), "/work/main", "主链事件归属主链根");
        assert_eq!(by_line(2), "/other/place", "子代理事件归属它自己的上下文");
        assert_eq!(by_line(3), "/work/main", "子代理的 cwd 不推进主链项目根");
        assert_eq!(
            col.events
                .iter()
                .find(|e| e.line == 2)
                .and_then(|e| e.event_cwd.clone()),
            Some("/other/place".to_string()),
            "子代理的可信 cwd 必须保留（不再被丢弃）"
        );
        assert_eq!(
            col.events.iter().map(|e| e.line).collect::<Vec<_>>(),
            vec![1u64, 2, 3],
            "事件带 0-based 行序（origin key 定位用）"
        );
    }

    #[test]
    fn test_claude_nested_project_identity() {
        // Task 8（R03/C2）：嵌套目录的项目身份 = 相对根路径——"a/sub" 与
        // "sub" 可区分，同名父目录不再误合并；真实平铺 slug 布局行为不变。
        let dir = std::env::temp_dir().join(format!("tokenscope-t8-nest-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        let nested = dir.join("a").join("sub");
        let flat = dir.join("sub2");
        std::fs::create_dir_all(&nested).unwrap();
        std::fs::create_dir_all(&flat).unwrap();
        let line = r#"{"type":"assistant","timestamp":"2026-07-17T08:00:00.000Z","sessionId":"s","message":{"id":"m","model":"m","usage":{"input_tokens":1,"output_tokens":1}}}"#;
        std::fs::write(nested.join("n.jsonl"), line).unwrap();
        std::fs::write(flat.join("f.jsonl"), line).unwrap();
        let col = ClaudeSource::new(&dir).collect().unwrap();
        let mut projects: Vec<&str> = col.events.iter().map(|e| e.project.as_str()).collect();
        projects.sort();
        assert_eq!(
            projects,
            ["a\\sub", "sub2"],
            "嵌套与平铺身份可区分（Windows 路径分隔符）"
        );
        std::fs::remove_dir_all(&dir).ok();
    }

    #[test]
    fn test_synthetic_skipped() {
        let line = r#"{"type":"assistant","timestamp":"2026-07-17T08:00:00.000Z","sessionId":"s1","message":{"id":"m1","model":"<synthetic>","usage":{"input_tokens":0,"output_tokens":0}}}"#;
        let col = collect_text(line);
        assert!(col.events.is_empty());
        assert_eq!(col.stats.skipped_synthetic, 1);
    }

    #[test]
    fn test_synthetic_with_padding_still_skipped() {
        // H-P3-2 防御深度：带空白的 "<synthetic>" 变体不得以 0 token 计请求。
        let line = r#"{"type":"assistant","timestamp":"2026-07-17T08:00:00.000Z","sessionId":"s1","message":{"id":"m1","model":" <synthetic> ","usage":{"input_tokens":0,"output_tokens":0}}}"#;
        let col = collect_text(line);
        assert!(col.events.is_empty());
        assert_eq!(col.stats.skipped_synthetic, 1);
        assert_eq!(col.stats.bad_lines, 0);
    }

    fn fixture(p: &str) -> PathBuf {
        Path::new(env!("CARGO_MANIFEST_DIR"))
            .join("tests/fixtures/claude")
            .join(p)
    }

    #[test]
    fn test_discovery_finds_project_files() {
        let src = ClaudeSource::new(fixture("basic"));
        let files = src.discover();
        assert_eq!(files.len(), 2);
        let projects: std::collections::BTreeSet<String> =
            files.iter().map(|p| src.project_of(p)).collect();
        let expected: std::collections::BTreeSet<String> = ["proj-alpha", "proj-beta"]
            .into_iter()
            .map(String::from)
            .collect();
        assert_eq!(projects, expected);
        let col = src.collect().unwrap();
        assert!(col.warnings.is_empty());
    }

    #[test]
    fn test_discovery_missing_dir_warns() {
        let col = ClaudeSource::new(fixture("no-such-dir")).collect().unwrap();
        assert!(col.events.is_empty());
        assert_eq!(col.warnings.len(), 1);
        assert_eq!(col.stats.files_scanned, 0);
    }

    // ── N18：cache_creation 5 分钟 / 1 小时分项 ─────────────────────
    // 分项是**缓存写总量内部**的构成：两键齐且 5m+1h == 总量才算可信分档；
    // 只有一键、缺分项、类型异常和不一致都不得猜测（宁缺毋假），总量原样
    // 保留且永不因分项重复计入。测试 JSON 保持单行：解析器按行读取。

    #[test]
    fn n18_split_known_when_both_keys_match_total() {
        let col = collect_text(&[assistant(
            "m1",
            "2026-07-17T08:00:01.000Z",
            r#"{"input_tokens":1,"output_tokens":2,"cache_creation_input_tokens":9,"cache_read_input_tokens":0,"cache_creation":{"ephemeral_5m_input_tokens":4,"ephemeral_1h_input_tokens":5}}"#,
        )]
        .join("\n"));
        let e = &col.events[0];
        assert_eq!(e.cache_write_tokens, 9, "总量不变");
        assert!(e.cache_write_split_known, "两键齐且和等于总量 → 可信分档");
        assert_eq!(e.cache_write_5m, 4);
        assert_eq!(e.cache_write_1h, 5);
        assert_eq!(col.stats.bad_lines, 0);
    }

    #[test]
    fn n18_split_unknown_when_only_one_key_present() {
        for (usage, tag) in [
            (
                r#"{"input_tokens":1,"output_tokens":1,"cache_creation_input_tokens":7,"cache_read_input_tokens":0,"cache_creation":{"ephemeral_5m_input_tokens":7}}"#,
                "仅 5 分钟",
            ),
            (
                r#"{"input_tokens":1,"output_tokens":1,"cache_creation_input_tokens":7,"cache_read_input_tokens":0,"cache_creation":{"ephemeral_1h_input_tokens":7}}"#,
                "仅 1 小时",
            ),
        ] {
            let col = collect_text(&assistant("m1", "2026-07-17T08:00:01.000Z", usage));
            let e = &col.events[0];
            assert_eq!(e.cache_write_tokens, 7, "{tag}: 总量保留");
            assert!(!e.cache_write_split_known, "{tag}: 缺一键不得猜测另一档");
            assert_eq!(e.cache_write_5m, 0, "{tag}");
            assert_eq!(e.cache_write_1h, 0, "{tag}");
        }
    }

    #[test]
    fn n18_split_unknown_when_inconsistent_with_total() {
        // 5m+1h ≠ 总量：来源数据自相矛盾，宁可信总量，分项整体作废。
        let col = collect_text(&[assistant(
            "m1",
            "2026-07-17T08:00:01.000Z",
            r#"{"input_tokens":1,"output_tokens":1,"cache_creation_input_tokens":10,"cache_read_input_tokens":0,"cache_creation":{"ephemeral_5m_input_tokens":4,"ephemeral_1h_input_tokens":4}}"#,
        )]
        .join("\n"));
        let e = &col.events[0];
        assert_eq!(e.cache_write_tokens, 10);
        assert!(!e.cache_write_split_known);
        assert_eq!(e.cache_write_5m, 0);
        assert_eq!(e.cache_write_1h, 0);
        assert_eq!(col.stats.bad_lines, 0, "不一致是数据形态，不是坏行");
    }

    #[test]
    fn n18_split_unknown_when_no_breakdown_or_partial_types() {
        // 无分项对象（旧日志形态）。
        let old = collect_text(&[assistant(
            "m1",
            "2026-07-17T08:00:01.000Z",
            r#"{"input_tokens":1,"output_tokens":1,"cache_creation_input_tokens":6,"cache_read_input_tokens":0}"#,
        )]
        .join("\n"));
        assert_eq!(old.events[0].cache_write_tokens, 6);
        assert!(!old.events[0].cache_write_split_known);
        // 分项对象存在但两键都缺（空对象）与类型异常（字符串）：整体未知，
        // 事件保留（不是坏行），不得把字符串强解析成数字。
        let empty = collect_text(&[assistant(
            "m2",
            "2026-07-17T08:00:01.000Z",
            r#"{"input_tokens":1,"output_tokens":1,"cache_creation_input_tokens":6,"cache_read_input_tokens":0,"cache_creation":{}}"#,
        )]
        .join("\n"));
        assert_eq!(empty.events.len(), 1);
        assert!(!empty.events[0].cache_write_split_known);
        let bogus = collect_text(&[assistant(
            "m3",
            "2026-07-17T08:00:01.000Z",
            r#"{"input_tokens":1,"output_tokens":1,"cache_creation_input_tokens":6,"cache_read_input_tokens":0,"cache_creation":{"ephemeral_5m_input_tokens":"4","ephemeral_1h_input_tokens":2}}"#,
        )]
        .join("\n"));
        assert_eq!(bogus.events.len(), 1);
        assert!(!bogus.events[0].cache_write_split_known);
        assert_eq!(bogus.events[0].cache_write_tokens, 6);
    }

    #[test]
    fn n18_zero_total_with_zero_breakdown_is_known_zero() {
        // 无写入 + 两键显式 0：可信的「没有分档」形态（不是未知）。
        let col = collect_text(&[assistant(
            "m1",
            "2026-07-17T08:00:01.000Z",
            r#"{"input_tokens":1,"output_tokens":1,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":0}}"#,
        )]
        .join("\n"));
        let e = &col.events[0];
        assert!(e.cache_write_split_known);
        assert_eq!(e.cache_write_5m, 0);
        assert_eq!(e.cache_write_1h, 0);
    }

    // ── 跨会话复制证据（2026-11-07） ────────────────────────────────
    // 顶层 requestId + uuid 只有两者都可用时才成为证据；缺失、空白、类型
    // 异常一律退回会话内身份（不阻断本行、不猜造合并）。

    fn line_with_ids(request: &str, uuid: &str) -> String {
        format!(
            r#"{{"type":"assistant","timestamp":"2026-07-17T08:00:01.000Z","sessionId":"s1",{request}{uuid}"message":{{"id":"m1","model":"m","usage":{{"input_tokens":10,"output_tokens":2,"cache_creation_input_tokens":3,"cache_read_input_tokens":4}}}}}}"#
        )
    }

    #[test]
    fn copy_evidence_kept_when_request_and_uuid_present() {
        let col = collect_text(&line_with_ids(
            r#""requestId":"req_1","#,
            r#""uuid":"u-1","#,
        ));
        assert_eq!(col.events.len(), 1);
        assert_eq!(
            col.events[0].claude_copy,
            Some(ClaudeCopyEvidence {
                request_id: "req_1".to_string(),
                uuid: "u-1".to_string(),
            })
        );
        let (scheme, value) = col.events[0].copy_identity().expect("证据齐备即有复制身份");
        assert_eq!(scheme, "claude-copy");
        assert!(value.starts_with("m1|req_1|u-1|"), "{value}");
        assert_eq!(col.stats.bad_lines, 0);
    }

    #[test]
    fn copy_evidence_absent_when_ids_missing_blank_or_mistyped() {
        for (request, uuid, tag) in [
            ("", r#""uuid":"u-1","#, "缺 requestId"),
            (r#""requestId":"req_1","#, "", "缺 uuid"),
            (r#""requestId":"  ","#, r#""uuid":"u-1","#, "空白 requestId"),
            (r#""requestId":"req_1","#, r#""uuid":null,"#, "uuid 为 null"),
            (
                r#""requestId":42,"#,
                r#""uuid":"u-1","#,
                "requestId 非字符串",
            ),
            (
                r#""requestId":"req_1","#,
                r#""uuid":{"v":"u-1"},"#,
                "uuid 为对象",
            ),
        ] {
            let col = collect_text(&line_with_ids(request, uuid));
            assert_eq!(col.events.len(), 1, "{tag}: 事件照常解析");
            assert_eq!(col.events[0].claude_copy, None, "{tag}: 无证据");
            assert_eq!(col.events[0].copy_identity(), None, "{tag}");
            assert_eq!(col.stats.bad_lines, 0, "{tag}: 不是坏行");
        }
    }

    #[test]
    fn copy_identity_digest_separates_different_observations() {
        // 同一三元组但四桶不同 → 观察摘要不同 → 不是同一次观察的证据。
        let a = collect_text(&line_with_ids(
            r#""requestId":"req_1","#,
            r#""uuid":"u-1","#,
        ));
        let b = collect_text(
            r#"{"type":"assistant","timestamp":"2026-07-17T08:00:01.000Z","sessionId":"s2","requestId":"req_1","uuid":"u-1","message":{"id":"m1","model":"m","usage":{"input_tokens":99,"output_tokens":2,"cache_creation_input_tokens":3,"cache_read_input_tokens":4}}}"#,
        );
        let (_, va) = a.events[0].copy_identity().unwrap();
        let (_, vb) = b.events[0].copy_identity().unwrap();
        assert_ne!(va, vb, "标识相同但内容不同 → 不同观察身份");
    }
}
