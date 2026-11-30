//! Antigravity CLI 从指定转写解析用量，仅为缺模型的步骤读取授权根的会话索引。
//! 转写与数据库都只读，原始正文和原始页不会进入事件或诊断。

use std::collections::BTreeMap;
use std::fs;
use std::io::{self, Read};
use std::path::{Component, Path, PathBuf};
use std::sync::Arc;

use jiff::Timestamp;
use serde::{Deserialize, Deserializer};
use serde_json::Value;
use sha2::{Digest, Sha256};

use super::{DirEnter, DirVisitLedger, FileParse, Source};
use crate::model::{AgentKind, UNKNOWN_MODEL, UNKNOWN_PROJECT, UsageEvent};

#[path = "antigravity_cli/workspace.rs"]
mod workspace;
pub(crate) use workspace::WorkspaceMapping;

#[path = "antigravity_cli/sqlite_snapshot.rs"]
mod sqlite_snapshot;

#[path = "antigravity_cli/native_models.rs"]
mod native_models;
pub(crate) use native_models::{NativeProjection, NativeState};

pub(crate) struct NativeCandidates {
    pub(crate) transcript_sha256: String,
    pub(crate) steps: Vec<u64>,
}

static NATIVE_CANDIDATES: std::sync::LazyLock<std::sync::Mutex<BTreeMap<String, Vec<u64>>>> =
    std::sync::LazyLock::new(|| std::sync::Mutex::new(BTreeMap::new()));

#[cfg(all(test, windows))]
#[path = "antigravity_cli/native_models_tests.rs"]
mod native_models_tests;

pub(crate) fn load_workspace(root: &Path) -> Arc<WorkspaceMapping> {
    // This is also the query's standalone freeze entry point. Guard here,
    // rather than relying on discovery that runs after the DB/WAL capture.
    #[cfg(feature = "acceptance")]
    if !trace_source_root_read(root) {
        return workspace::blocked_by_acceptance();
    }
    workspace::load(root)
}

#[cfg(feature = "acceptance")]
fn trace_source_root_read(root: &Path) -> bool {
    crate::acceptance::record_path(
        "source_root_read",
        root,
        serde_json::json!({ "agent": AGENT.as_str() }),
    )
    .is_ok()
}

pub(crate) fn content_sha256(bytes: &[u8]) -> String {
    format!("{:x}", Sha256::digest(bytes))
}

const AGENT: AgentKind = AgentKind::AntigravityCli;
const GENERATED: &str = ".system_generated";
const LOGS: &str = "logs";
const TRANSCRIPT: &str = "transcript.jsonl";

#[derive(Debug)]
pub struct AntigravityCliSource {
    root: PathBuf,
    brain: PathBuf,
    mapping: Arc<WorkspaceMapping>,
}

impl AntigravityCliSource {
    pub fn default_root() -> anyhow::Result<PathBuf> {
        if let Some(dir) = crate::acceptance::source_dir_override(AGENT) {
            return Ok(dir);
        }
        Ok(dirs::home_dir()
            .ok_or_else(|| anyhow::anyhow!("无法定位用户主目录"))?
            .join(".gemini")
            .join("antigravity-cli"))
    }

    pub fn new(root: PathBuf) -> Self {
        let mapping = load_workspace(&root);
        Self::with_mapping(root, mapping)
    }

    /// 状态列表只发现符合布局的文件，不读取摘要库或转写正文。
    pub(crate) fn for_discovery(root: PathBuf) -> Self {
        Self::with_mapping(root, workspace::missing())
    }

    pub(crate) fn with_mapping(root: PathBuf, mapping: Arc<WorkspaceMapping>) -> Self {
        let brain = if root
            .file_name()
            .is_some_and(|name| name.eq_ignore_ascii_case("brain"))
        {
            root.clone()
        } else {
            root.join("brain")
        };
        Self {
            root,
            brain,
            mapping,
        }
    }

    pub(crate) fn workspace_diagnostic(&self) -> Option<&'static str> {
        self.mapping.diagnostic()
    }

    /// Reads the exact transcript once and keeps only its digest and finalized
    /// nonzero planner indices with no trustworthy transcript model.
    pub(crate) fn scan_native_candidates(&self, path: &Path) -> Option<NativeCandidates> {
        const MAX_CACHED_TRANSCRIPTS: usize = 256;
        const MAX_CACHED_STEPS_PER_TRANSCRIPT: usize = 4096;
        if !self.source_reads_allowed() || !self.current_root_is_selected_identity() {
            return None;
        }
        let (session, bytes) = self.read_authorized_transcript(path)?;
        let transcript_sha256 = content_sha256(&bytes);
        if let Ok(cache) = NATIVE_CANDIDATES.lock()
            && let Some(steps) = cache.get(&transcript_sha256)
        {
            return Some(NativeCandidates {
                transcript_sha256,
                steps: steps.clone(),
            });
        }
        let mut steps = Vec::new();
        parse_steps(
            &bytes,
            session,
            None,
            "",
            &mut FileParse::default(),
            Some(&mut steps),
        );
        if steps.len() <= MAX_CACHED_STEPS_PER_TRANSCRIPT
            && let Ok(mut cache) = NATIVE_CANDIDATES.lock()
        {
            if cache.len() >= MAX_CACHED_TRANSCRIPTS {
                cache.clear();
            }
            cache.insert(transcript_sha256.clone(), steps.clone());
        }
        Some(NativeCandidates {
            transcript_sha256,
            steps,
        })
    }

    /// Receives the exact, normalized, enabled roots that survived conflicts
    /// in discovery. A brain-only selection cannot reach its sibling DBs.
    pub(crate) fn native_projection(
        &self,
        path: &Path,
        authorized_roots: &[PathBuf],
        candidates: &NativeCandidates,
    ) -> NativeProjection {
        if candidates.steps.is_empty() {
            return NativeProjection::empty(NativeState::NoCandidates);
        }
        let denied = || NativeProjection::empty(NativeState::NoAuthorizedRoot);
        if !authorized_roots.contains(&self.root)
            || !self.source_reads_allowed()
            || !self.current_root_is_selected_identity()
        {
            return denied();
        }
        let Some((session, profile)) = self.session_id(path).zip(self.brain.parent()) else {
            return denied();
        };
        if !authorized_roots.iter().any(|root| root == profile)
            || session.contains([':', '/', '\\'])
            || !self.checked_transcript(path).is_ok_and(|safe| safe)
        {
            return denied();
        }
        #[cfg(feature = "acceptance")]
        if crate::acceptance::record_path(
            "source_root_read",
            profile,
            serde_json::json!({"agent": AGENT.as_str(), "projection": "native-step-model"}),
        )
        .is_err()
        {
            return denied();
        }
        native_models::load(profile, session, &candidates.steps)
    }

    fn current_root_is_selected_identity(&self) -> bool {
        self.root
            .canonicalize()
            .ok()
            .map(crate::report::strip_verbatim)
            .as_deref()
            == Some(&self.root)
    }

    fn session_id<'p>(&self, path: &'p Path) -> Option<&'p str> {
        let mut parts = path.strip_prefix(&self.brain).ok()?.components();
        let Some(Component::Normal(session)) = parts.next() else {
            return None;
        };
        if parts.next() == Some(Component::Normal(GENERATED.as_ref()))
            && parts.next() == Some(Component::Normal(LOGS.as_ref()))
            && parts.next() == Some(Component::Normal(TRANSCRIPT.as_ref()))
            && parts.next().is_none()
        {
            return session.to_str().filter(|id| !id.is_empty());
        }
        None
    }

    fn checked_transcript(&self, path: &Path) -> io::Result<bool> {
        let Some(logs_dir) = path.parent() else {
            return Ok(false);
        };
        let Some(generated) = logs_dir.parent() else {
            return Ok(false);
        };
        let Some(conversation) = generated.parent() else {
            return Ok(false);
        };
        if self.brain != self.root && !regular(&self.brain, true)? {
            return Ok(false);
        }
        for dir in [conversation, generated, logs_dir] {
            if !regular(dir, true)? {
                return Ok(false);
            }
        }
        regular(path, false)
    }

    fn source_reads_allowed(&self) -> bool {
        #[cfg(feature = "acceptance")]
        {
            if self.mapping.source_reads_blocked() {
                return false;
            }
            if let Some(sandbox) = crate::acceptance::root() {
                let Ok(canonical) = self.root.canonicalize() else {
                    return false;
                };
                if !crate::report::strip_verbatim(canonical).starts_with(sandbox) {
                    // Record a new violation if the root has since moved or
                    // become a junction, not a duplicate successful read.
                    let _ = trace_source_root_read(&self.root);
                    return false;
                }
            }
        }
        true
    }

    fn read_authorized_transcript<'p>(&self, path: &'p Path) -> Option<(&'p str, Vec<u8>)> {
        if !self.source_reads_allowed() {
            return None;
        }
        let session = self.session_id(path)?;
        self.checked_transcript(path).ok().filter(|&safe| safe)?;
        Some((session, read_transcript(path).ok()?))
    }
}

impl Source for AntigravityCliSource {
    fn agent(&self) -> AgentKind {
        AGENT
    }

    fn antigravity_cli(&self) -> Option<&Self> {
        Some(self)
    }

    fn root(&self) -> &Path {
        &self.root
    }

    fn context_revision(&self) -> &str {
        self.mapping.revision()
    }

    fn discover_with_errors(&self) -> (Vec<PathBuf>, Vec<String>) {
        let (paths, mut errors) = self.discover_with_ledger(&mut DirVisitLedger::default());
        if let Some(warning) = self.workspace_diagnostic() {
            errors.insert(0, warning.to_owned());
        }
        (paths, errors)
    }

    fn discover_with_ledger(&self, ledger: &mut DirVisitLedger) -> (Vec<PathBuf>, Vec<String>) {
        let mut paths = Vec::new();
        let mut warnings = Vec::new();
        if !self.source_reads_allowed() || !self.root.is_dir() {
            return (paths, warnings);
        }
        if !enter(ledger, &self.root, &mut warnings) {
            return (paths, warnings);
        }
        if self.brain != self.root {
            match regular(&self.brain, true) {
                Ok(true) => {
                    if !enter(ledger, &self.brain, &mut warnings) {
                        return (paths, warnings);
                    }
                }
                Ok(false) => return (paths, warnings),
                Err(error) => {
                    warnings.push(format!("Antigravity CLI brain 目录不可用：{error}"));
                    return (paths, warnings);
                }
            }
        }
        let entries = match fs::read_dir(&self.brain) {
            Ok(entries) => entries,
            Err(error) => {
                warnings.push(format!("Antigravity CLI brain 目录不可读：{error}"));
                return (paths, warnings);
            }
        };
        for entry in entries {
            let entry = match entry {
                Ok(entry) => entry,
                Err(error) => {
                    warnings.push(format!("Antigravity CLI 会话目录读取失败：{error}"));
                    continue;
                }
            };
            let conversation = entry.path();
            let transcript = conversation.join(GENERATED).join(LOGS).join(TRANSCRIPT);
            if self.session_id(&transcript).is_none() {
                warnings.push("Antigravity CLI 会话目录名不是有效 UTF-8，已跳过".to_owned());
                continue;
            }
            match self.checked_transcript(&transcript) {
                Ok(true) if enter(ledger, &conversation, &mut warnings) => paths.push(transcript),
                Ok(_) => {}
                Err(error) => warnings.push(format!("Antigravity CLI 会话路径已跳过：{error}")),
            }
        }
        paths.sort();
        (paths, warnings)
    }

    fn parse_file(&self, path: &Path) -> FileParse {
        let mut out = FileParse::default();
        let Some((session_id, bytes)) = self.read_authorized_transcript(path) else {
            out.stats.io_errors = 1;
            return out;
        };
        out.content_sha256 = Some(content_sha256(&bytes));
        let source_path = crate::report::normalize_path(path)
            .to_string_lossy()
            .to_lowercase();
        parse_steps(
            &bytes,
            session_id,
            self.mapping.project(session_id),
            &source_path,
            &mut out,
            None,
        );
        out.stats.events = out.events.len() as u64;
        out
    }

    fn content_fingerprint(&self, path: &Path) -> Option<String> {
        // Cache-hit and post-parse verification both open the transcript.
        self.read_authorized_transcript(path)
            .map(|(_, bytes)| content_sha256(&bytes))
    }
}

fn enter(ledger: &mut DirVisitLedger, path: &Path, warnings: &mut Vec<String>) -> bool {
    match ledger.enter(path, AGENT) {
        DirEnter::Fresh => true,
        DirEnter::Already(other) => {
            if other != AGENT {
                warnings.push(format!(
                    "Antigravity CLI 来源与 {} 重叠，本轮跳过该根",
                    other.as_str()
                ));
            }
            false
        }
    }
}

fn is_link(metadata: &fs::Metadata) -> bool {
    #[cfg(windows)]
    {
        use std::os::windows::fs::MetadataExt;
        metadata.file_attributes() & 0x0400 != 0
    }
    #[cfg(not(windows))]
    metadata.file_type().is_symlink()
}

fn regular(path: &Path, dir: bool) -> io::Result<bool> {
    let m = match fs::symlink_metadata(path) {
        Ok(m) => m,
        Err(error) if error.kind() == io::ErrorKind::NotFound => return Ok(false),
        Err(error) => return Err(error),
    };
    if is_link(&m) {
        // 保留严格的布局，不让别名把外部路径或同一文件的第二个名字算作会话。
        return Err(io::Error::new(
            io::ErrorKind::InvalidData,
            "转写目录内的链接、联接或重解析点不参与采集",
        ));
    }
    Ok(if dir { m.is_dir() } else { m.is_file() })
}

fn read_transcript(path: &Path) -> io::Result<Vec<u8>> {
    let mut options = fs::OpenOptions::new();
    options.read(true);
    #[cfg(windows)]
    {
        use std::os::windows::fs::OpenOptionsExt;
        options.custom_flags(0x0020_0000); // FILE_FLAG_OPEN_REPARSE_POINT
    }
    let mut file = options.open(path)?;
    let metadata = file.metadata()?;
    if !metadata.is_file() || is_link(&metadata) {
        return Err(io::Error::new(
            io::ErrorKind::InvalidData,
            "不是普通转写文件",
        ));
    }
    let mut bytes = Vec::new();
    file.read_to_end(&mut bytes)?;
    Ok(bytes)
}

#[derive(Clone, Copy, Default)]
enum Count {
    #[default]
    Missing,
    Valid(u64),
    Invalid,
}

fn read_count<'de, D: Deserializer<'de>>(d: D) -> Result<Count, D::Error> {
    // Option<u64> 会把显式 null 当成缺失，进而可能误作全零退选。
    Ok(Value::deserialize(d)?
        .as_u64()
        .map_or(Count::Invalid, Count::Valid))
}

#[derive(Deserialize)]
struct StepHeader {
    #[serde(rename = "type", default)]
    kind: Value,
    #[serde(default)]
    source: Value,
    #[serde(default)]
    status: Value,
    #[serde(default)]
    step_index: Value,
    #[serde(default)]
    created_at: Value,
    #[serde(default)]
    model: Value,
    #[serde(default, deserialize_with = "read_count")]
    input_tokens: Count,
    #[serde(default, deserialize_with = "read_count")]
    output_tokens: Count,
    #[serde(default, deserialize_with = "read_count")]
    cache_write_tokens: Count,
    #[serde(default, deserialize_with = "read_count")]
    cache_read_tokens: Count,
}

#[derive(Deserialize)]
struct UserInput {
    #[serde(default)]
    content: Value,
}

#[derive(Default)]
struct Step {
    setting: Option<ModelEvidence>,
    usage: Option<StepUsage>,
}

struct StepUsage {
    event: UsageEvent,
    planner: bool,
    explicit_nonconcrete_model: bool,
}

pub(crate) enum ModelEvidence {
    Concrete(String),
    ModeOrRole,
}

fn parse_steps(
    bytes: &[u8],
    session: &str,
    project: Option<&str>,
    source_path: &str,
    out: &mut FileParse,
    mut native_candidates: Option<&mut Vec<u64>>,
) {
    let mut steps: BTreeMap<u64, Step> = BTreeMap::new();
    let bytes = bytes.strip_prefix(b"\xef\xbb\xbf").unwrap_or(bytes);
    for (line_number, line) in bytes.split_inclusive(|b| *b == b'\n').enumerate() {
        out.stats.lines_seen += 1;
        if line.iter().all(u8::is_ascii_whitespace) {
            continue;
        }
        let Ok(row) = serde_json::from_slice::<StepHeader>(line) else {
            out.stats.bad_lines += 1;
            continue;
        };
        let kind = row.kind.as_str();
        let source = row.source.as_str();
        if (kind, source) == (Some("USER_INPUT"), Some("USER_EXPLICIT")) {
            if let Some(index) = row.step_index.as_u64() {
                // 只在这类记录上反序列化 content，且正文不随 Step 保存。
                let selected = serde_json::from_slice::<UserInput>(line)
                    .ok()
                    .and_then(|input| input.content.as_str().and_then(model_selection));
                steps.entry(index).or_default().setting = selected;
            }
            continue;
        }
        if row.status.as_str() != Some("DONE")
            || !matches!(
                (kind, source),
                (Some("PLANNER_RESPONSE"), Some("MODEL")) | (Some("CHECKPOINT"), Some("SYSTEM"))
            )
        {
            continue;
        }
        let counts = [
            row.input_tokens,
            row.output_tokens,
            row.cache_write_tokens,
            row.cache_read_tokens,
        ];
        if counts.iter().all(|v| matches!(v, Count::Missing)) {
            // 没有任何 token 字段不等于发布了全零更正。
            continue;
        }
        let Some(index) = row.step_index.as_u64() else {
            out.stats.bad_lines += 1;
            continue;
        };
        let Some(ts) = row.created_at.as_str().and_then(timestamp_utc) else {
            out.stats.bad_lines += 1;
            continue;
        };
        let mut tokens = [0; 4];
        if counts.iter().any(|v| matches!(v, Count::Invalid)) {
            out.stats.bad_lines += 1;
            continue;
        }
        for (value, destination) in counts.into_iter().zip(&mut tokens) {
            if let Count::Valid(n) = value {
                *destination = n;
            }
        }
        let raw_model = row.model.as_str().unwrap_or_default().trim();
        let (model, explicit_nonconcrete_model) = match classify_model(raw_model) {
            // Per-row models preserve their original spelling. Only models
            // from display-name settings or the native DB need slug output.
            Some(ModelEvidence::Concrete(_)) => (raw_model, false),
            Some(ModelEvidence::ModeOrRole) => ("", true),
            None => ("", false),
        };
        let usage = UsageEvent {
            ts,
            agent: AGENT,
            model: model.to_owned(),
            session_id: session.to_owned(),
            project: project.unwrap_or(UNKNOWN_PROJECT).to_owned(),
            session_initial_cwd: project.map(str::to_owned),
            event_cwd: project.map(str::to_owned),
            record_id: index.to_string(),
            claude_copy: None,
            codex_response: None,
            codex_legacy_origin: None,
            line: line_number as u64,
            source_path: source_path.to_owned(),
            input_tokens: tokens[0],
            output_tokens: tokens[1],
            cache_write_tokens: tokens[2],
            cache_read_tokens: tokens[3],
            cache_write_5m: 0,
            cache_write_1h: 0,
            cache_write_split_known: false,
        };
        if usage.validate_buckets().is_err() {
            out.stats.bad_lines += 1;
            continue;
        }
        // 后来的坏行或未完成行不能替换此前有效观察。
        steps.entry(index).or_default().usage = Some(StepUsage {
            event: usage,
            planner: kind == Some("PLANNER_RESPONSE"),
            explicit_nonconcrete_model,
        });
    }

    let mut model = None;
    for (index, step) in steps {
        if let Some(settings) = step.setting {
            model = match settings {
                ModelEvidence::Concrete(model) => Some(model),
                // Selecting a mode is a context change, not a concrete
                // model selection that can backfill subsequent steps.
                ModelEvidence::ModeOrRole => None,
            };
        }
        if let Some(StepUsage {
            mut event,
            planner,
            explicit_nonconcrete_model,
        }) = step.usage
        {
            if explicit_nonconcrete_model {
                // A role names this dispatch, so it must resolve its own
                // model instead of borrowing (or replacing) the selection.
                event.model = UNKNOWN_MODEL.to_owned();
            } else if event.model.is_empty() {
                event.model = model.as_deref().unwrap_or(UNKNOWN_MODEL).to_owned();
            } else {
                model = Some(event.model.clone());
            }
            if let Some(candidates) = native_candidates.as_deref_mut() {
                if planner && event.model == UNKNOWN_MODEL && event.total_tokens_u128() != 0 {
                    candidates.push(index);
                }
            } else if event.total_tokens_u128() == 0 {
                out.stats.skipped_zero_usage += 1;
                out.retractions.push(format!("{session}|{index}"));
            } else {
                out.events.push(event);
            }
        }
    }
}

fn timestamp_utc(raw: &str) -> Option<Timestamp> {
    if !raw.ends_with('Z') && !raw.ends_with("+00:00") {
        return None;
    }
    raw.parse().ok()
}

fn model_selection(content: &str) -> Option<ModelEvidence> {
    const OPEN: &str = "<USER_SETTINGS_CHANGE>";
    const CLOSE: &str = "</USER_SETTINGS_CHANGE>";
    const PREFIX: &str = "The user changed setting `Model Selection` from ";
    let (_, mut tail) = content.rsplit_once("</USER_REQUEST>")?;
    let mut chosen = None;
    while let Some((_, after_open)) = tail.split_once(OPEN) {
        let Some((block, remaining)) = after_open.split_once(CLOSE) else {
            break;
        };
        tail = remaining;
        if block.contains(OPEN) {
            continue;
        }
        for line in block.lines() {
            let Some(rest) = line.trim_start().strip_prefix(PREFIX) else {
                continue;
            };
            let Some((old, new)) = rest.split_once(" to ") else {
                continue;
            };
            if old.trim().is_empty() {
                continue;
            }
            let raw = new.as_bytes();
            let Some(period) = raw.iter().enumerate().find_map(|(i, &byte)| {
                (byte == b'.'
                    && raw.get(i + 1).is_none_or(|&next| {
                        next.is_ascii_whitespace() || matches!(next, b'<' | b'`')
                    }))
                .then_some(i)
            }) else {
                continue;
            };
            let name = new[..period].trim().trim_matches('`');
            if let Some(evidence) = classify_model(name) {
                chosen = Some(evidence);
            }
        }
    }
    chosen
}

/// Distinguish absent/invalid values, explicit modes and concrete models the
/// same way for transcript rows, settings notifications and native metadata.
pub(crate) fn classify_model(name: &str) -> Option<ModelEvidence> {
    let missing = |value: &str| {
        value.is_empty()
            || value.eq_ignore_ascii_case("None")
            || value.eq_ignore_ascii_case(UNKNOWN_MODEL)
    };
    let name = name.trim();
    if missing(name) || name.contains(['<', '>']) || name.chars().any(char::is_control) {
        return None;
    }
    let separator = |c: char| c.is_whitespace() || matches!(c, '(' | ')');
    let id = if name.contains(separator) {
        name.split(separator)
            .filter(|s| !s.is_empty())
            .map(str::to_ascii_lowercase)
            .collect::<Vec<_>>()
            .join("-")
    } else {
        name.to_owned()
    };
    // Removing parentheses may expose a placeholder such as "(Unknown)".
    // Separators such as "---" may also leave an empty base.
    if missing(&id) || crate::model_identity::ModelIdentity::parse(&id).is_empty_key() {
        return None;
    }
    // Compare only these exact normalized aliases, without borrowing the
    // upstream role-to-model inference. See CC Switch, lines 124–154:
    // https://github.com/farion1231/cc-switch/blob/cc325d987d598ff9ac16faf44e859ded4083c952/src-tauri/src/services/session_usage_agy.rs#L124-L154
    match id.to_ascii_lowercase().as_str() {
        "orchestrator-carbon"
        | "orchestrator-argon"
        | "orchestrator-neon"
        | "gemini-pro-orchestrator"
        | "gemini-pro-orchestrator-argon"
        | "gemini-pro-orchestrator-g1-pro"
        | "gemini-pro-orchestrator-neon"
        | "gemini-flash-worker-agy"
        | "gemini-flash" => Some(ModelEvidence::ModeOrRole),
        _ => Some(ModelEvidence::Concrete(id)),
    }
}
