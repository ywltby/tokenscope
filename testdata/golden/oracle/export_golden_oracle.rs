//! Execute only from the disposable 566b266 worktree with the golden-clock feature.
//! This example never updates the release baseline or opens configured user directories.
use std::collections::{BTreeMap, BTreeSet, HashSet};
use std::fs::{self, File, Metadata, OpenOptions};
use std::io::{self, Write};
use std::path::{Component, Path, PathBuf};

use anyhow::{Context, Result, anyhow, bail, ensure};
use rusqlite::{Connection, OpenFlags, types::ValueRef};
use serde::Deserialize;
use serde_json::{Map, Value, json};

use tokenscope::aggregate::GroupBy;
use tokenscope::history::{HistoryDb, ORIGIN_KIND_NATIVE_FILE, RollupConflictPolicy};
use tokenscope::import::ccs::{self, CcsSource};
use tokenscope::model::{AgentKind, UsageEvent};
use tokenscope::pricing::Pricing;
use tokenscope::query;
use tokenscope::report::{EventFilter, EventList, RollupsMode, SourcePlan, SummaryOptions};
use tokenscope::settings::{AdditionalSourcePath, AgentSources, Settings, SourceConfig};
use tokenscope::source::{
    Source,
    antigravity_cli::AntigravityCliSource,
    claude::ClaudeSource,
    claude_projects::ProjectMapping,
    codex::CodexSource,
    discovery::{DiscoveryContext, StartupEnv, filesystem_probe},
    workbuddy::WorkBuddySource,
};

const ROOT_LABEL: &str = "<WORKSPACE_ROOT>";
const PAGE_SIZE: usize = 2;
const FNV_PRIME: u64 = 0x0000_0100_0000_01b3;
const FNV_INVERSE: u64 = 0xce96_5057_aff6_957b;

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Manifest {
    sources: Vec<InputSource>,
    #[serde(default)]
    ccs_imports: Vec<InputImport>,
    queries: Vec<InputQuery>,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct InputSource {
    agent: String,
    path: String,
    claude_mapping: Option<String>,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct InputImport {
    path: String,
    timezone: String,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct InputQuery {
    name: String,
    by: String,
    agent: Option<String>,
    timezone: Option<String>,
    days: Option<u32>,
    from: Option<String>,
    to: Option<String>,
    rolling_hours: Option<u32>,
    start_at: Option<String>,
    end_at: Option<String>,
    #[serde(default)]
    until_now: bool,
    #[serde(default)]
    rollups: RollupsMode,
    #[serde(default)]
    drills: Vec<InputDrill>,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct InputDrill {
    name: String,
    model: Option<String>,
    project: Option<String>,
    day: Option<String>,
}

struct Cli {
    root: PathBuf,
    now: jiff::Timestamp,
    tz: String,
    out: PathBuf,
}

impl Cli {
    fn parse() -> Result<Self> {
        let mut args = std::env::args().skip(1);
        let mut opt = BTreeMap::new();
        while let Some(flag) = args.next() {
            ensure!(
                matches!(flag.as_str(), "--workspace" | "--now" | "--tz" | "--out"),
                "unknown argument {flag:?}"
            );
            let value = args
                .next()
                .with_context(|| format!("missing {flag} value"))?;
            ensure!(
                !value.is_empty() && !value.starts_with("--"),
                "invalid {flag} value"
            );
            ensure!(
                opt.insert(flag.clone(), value).is_none(),
                "duplicate {flag}"
            );
        }
        let mut take = |name| opt.remove(name).with_context(|| format!("missing {name}"));
        let root = PathBuf::from(take("--workspace")?);
        let stamp = take("--now")?;
        ensure!(stamp.contains('T'), "--now requires an RFC3339 timestamp");
        let now = stamp
            .parse()
            .context("--now requires an RFC3339 timestamp")?;
        let tz = take("--tz")?;
        let out = PathBuf::from(take("--out")?);
        Ok(Self { root, now, tz, out })
    }
}

fn strip_verbatim(path: PathBuf) -> PathBuf {
    #[cfg(windows)]
    {
        if let Some(s) = path.to_str() {
            if let Some(unc) = s.strip_prefix(r"\\?\UNC\") {
                return PathBuf::from(format!(r"\\{unc}"));
            }
            if let Some(drive) = s.strip_prefix(r"\\?\") {
                return PathBuf::from(drive);
            }
        }
    }
    path
}

fn fold_path(s: &str) -> String {
    if cfg!(windows) {
        s.replace('/', "\\").to_lowercase()
    } else {
        s.to_owned()
    }
}

fn same_or_below(root: &Path, child: &Path) -> bool {
    let root = fold_path(&root.to_string_lossy());
    let child = fold_path(&child.to_string_lossy());
    child == root
        || child.strip_prefix(&root).is_some_and(|suffix| {
            root.ends_with(std::path::MAIN_SEPARATOR)
                || suffix.starts_with(std::path::MAIN_SEPARATOR)
        })
}

fn protected_root(path: &Path) -> Result<()> {
    let home = dirs::home_dir().context("cannot identify the user's protected home paths")?;
    ensure!(
        !same_or_below(path, &home),
        "workspace would include the user home"
    );
    for protected in [
        ".tokenscope",
        ".claude",
        ".codex",
        ".cc-switch",
        ".workbuddy",
        ".workbuddy-ai",
        ".gemini/antigravity-cli",
    ] {
        let candidate = home.join(protected);
        ensure!(
            !same_or_below(path, &candidate) && !same_or_below(&candidate, path),
            "workspace overlaps an actual user directory"
        );
    }
    Ok(())
}

fn strict_absolute(path: &Path) -> bool {
    path.is_absolute() && !path.components().any(|c| matches!(c, Component::ParentDir))
}

fn is_reparse(meta: &Metadata) -> bool {
    #[cfg(windows)]
    {
        use std::os::windows::fs::MetadataExt;
        meta.file_attributes() & 0x400 != 0
    }
    #[cfg(not(windows))]
    {
        meta.file_type().is_symlink()
    }
}

#[cfg(windows)]
fn single_link(path: &Path, _metadata: &Metadata) -> Result<()> {
    use std::os::windows::{fs::OpenOptionsExt, io::AsRawHandle};
    // BY_HANDLE_FILE_INFORMATION from fileapi.h. A metadata-only handle does
    // not read the file's content, and OPEN_REPARSE_POINT never follows it.
    #[repr(C)]
    struct Info {
        attributes: u32,
        creation_time: [u32; 2],
        access_time: [u32; 2],
        write_time: [u32; 2],
        volume: u32,
        size_high: u32,
        size_low: u32,
        links: u32,
        index_high: u32,
        index_low: u32,
    }
    #[link(name = "kernel32")]
    unsafe extern "system" {
        fn GetFileInformationByHandle(handle: *mut std::ffi::c_void, info: *mut Info) -> i32;
    }
    let handle = OpenOptions::new()
        .access_mode(0)
        .custom_flags(0x0020_0000)
        .open(path)?;
    let mut info = std::mem::MaybeUninit::uninit();
    // SAFETY: handle remains owned during the call and success initializes Info.
    if unsafe { GetFileInformationByHandle(handle.as_raw_handle(), info.as_mut_ptr()) } == 0 {
        return Err(io::Error::last_os_error().into());
    }
    let info = unsafe { info.assume_init() };
    ensure!(
        info.links == 1 && info.attributes & 0x400 == 0,
        "linked or reparsed fixture file: {}",
        path.display()
    );
    Ok(())
}

#[cfg(unix)]
fn single_link(path: &Path, metadata: &Metadata) -> Result<()> {
    use std::os::unix::fs::MetadataExt;
    ensure!(
        metadata.nlink() == 1,
        "hardlinked fixture file: {}",
        path.display()
    );
    Ok(())
}

fn checked_workspace(path: &Path, out: &Path) -> Result<PathBuf> {
    ensure!(
        strict_absolute(path),
        "workspace must be an absolute path without .."
    );
    protected_root(path)?;
    ensure!(
        strict_absolute(out) && out.parent() == Some(path),
        "--out must be a direct file under --workspace"
    );
    for ancestor in path.ancestors().collect::<Vec<_>>().into_iter().rev() {
        let md = fs::symlink_metadata(ancestor)?;
        ensure!(
            md.is_dir() && !is_reparse(&md),
            "unsafe fixture path: {}",
            ancestor.display()
        );
    }
    let root = strip_verbatim(path.canonicalize()?);
    protected_root(&root)?;

    let manifest_path = root.join("oracle-input.json");
    let manifest_meta =
        fs::symlink_metadata(&manifest_path).context("fixture manifest is missing")?;
    ensure!(
        manifest_meta.is_file() && !is_reparse(&manifest_meta),
        "fixture manifest is not a plain file"
    );
    single_link(&manifest_path, &manifest_meta)?;

    // Inspect the owned fixture tree without following any links. Only
    // source-tree directory junctions to plain directories under this same
    // physical root are allowed. Check each lexical target component first.
    let mut stack = vec![root.clone()];
    while let Some(dir) = stack.pop() {
        for entry in fs::read_dir(&dir)? {
            let child = entry?.path();
            let md = fs::symlink_metadata(&child)?;
            if is_reparse(&md) {
                let relative = child.strip_prefix(&root)?;
                let head = relative.components().next().and_then(|x| match x {
                    Component::Normal(s) => s.to_str(),
                    _ => None,
                });
                ensure!(
                    !matches!(head, None | Some("data" | "oracle-input.json" | "home"))
                        && relative.components().count() > 1
                        && child.file_name() != out.file_name(),
                    "reparse point not allowed at {}",
                    child.display()
                );
                let target = strip_verbatim(fs::read_link(&child)?);
                let target = if target.is_absolute() {
                    target
                } else {
                    dir.join(target)
                };
                ensure!(
                    strict_absolute(&target) && same_or_below(&root, &target),
                    "junction escapes fixture: {}",
                    child.display()
                );
                for part in target.ancestors().take_while(|p| *p != root) {
                    let meta = fs::symlink_metadata(part)?;
                    ensure!(
                        meta.is_dir() && !is_reparse(&meta),
                        "junction target is not a plain fixture directory: {}",
                        part.display()
                    );
                }
            } else if md.is_dir() {
                stack.push(child);
            } else if md.is_file() {
                single_link(&child, &md)?;
            } else {
                bail!("not a file or directory: {}", child.display());
            }
        }
    }
    Ok(root)
}

fn relative(root: &Path, name: &str) -> Result<PathBuf> {
    ensure!(
        !name.is_empty()
            && !name.contains(['\\', ':', '|', '\0'])
            && name.split('/').all(|s| !matches!(s, "" | "." | "..")),
        "not a canonical fixture-relative path: {name:?}"
    );
    Ok(root.join(name))
}

fn agent(name: &str) -> Result<AgentKind> {
    AgentKind::parse(name).map_err(|e| anyhow!(e))
}

fn group_by(name: &str) -> Result<GroupBy> {
    Ok(match name {
        "day" => GroupBy::Day,
        "model" => GroupBy::Model,
        "project" => GroupBy::Project,
        "agent" => GroupBy::Agent,
        _ => bail!("unknown grouping {name:?}"),
    })
}

fn source_plans(root: &Path, manifest: &Manifest) -> Result<Vec<SourcePlan>> {
    manifest
        .sources
        .iter()
        .map(|src| {
            let agent = agent(&src.agent)?;
            ensure!(
                src.claude_mapping.is_none() || agent == AgentKind::ClaudeCode,
                "a non-Claude source has claude_mapping"
            );
            Ok(SourcePlan {
                agent,
                root: relative(root, &src.path)?,
                claude_mapping: src
                    .claude_mapping
                    .as_deref()
                    .map(|p| relative(root, p))
                    .transpose()?,
            })
        })
        .collect()
}

fn source_status(root: &Path, plans: &[SourcePlan]) -> Result<Value> {
    let config = |kind| {
        Some(SourceConfig {
            enabled: true,
            auto_discover: false,
            additional_paths: plans
                .iter()
                .filter(|plan| plan.agent == kind)
                .map(|plan| AdditionalSourcePath {
                    path: plan.root.display().to_string(),
                    enabled: true,
                })
                .collect(),
            ..Default::default()
        })
    };
    let settings = Settings {
        sources: AgentSources {
            claude: config(AgentKind::ClaudeCode),
            codex: config(AgentKind::Codex),
            workbuddy: config(AgentKind::WorkBuddy),
            workbuddy_ai: config(AgentKind::WorkBuddyAi),
            antigravity_cli: config(AgentKind::AntigravityCli),
        },
        ..Default::default()
    };
    let mut ctx = DiscoveryContext::for_test(
        root.join("fixture-home"),
        StartupEnv {
            acceptance_isolated: true,
            ..Default::default()
        },
        filesystem_probe(),
    );
    ctx.acceptance_root = Some(root.to_path_buf());
    Ok(serde_json::to_value(
        tokenscope::report::source_status_with(&settings, &ctx)?,
    )?)
}

fn query_options(
    data: &Path,
    case: &InputQuery,
    tz: &str,
    plans: &[SourcePlan],
) -> Result<SummaryOptions> {
    Ok(SummaryOptions {
        by: group_by(&case.by)?,
        agent: case.agent.as_deref().map(agent).transpose()?,
        rollups: case.rollups,
        days: case.days,
        cache_dir: Some(data.to_path_buf()),
        pricing_path: Some(data.join("pricing.toml")),
        modelsdev_path: Some(data.join("pricing-modelsdev.json")),
        openrouter_path: Some(data.join("pricing-openrouter.json")),
        pricing_index: Some(data.join("pricing-index.json")),
        tz: Some(case.timezone.as_deref().unwrap_or(tz).into()),
        from: case.from.clone(),
        to: case.to.clone(),
        rolling_hours: case.rolling_hours,
        start_at: case.start_at.clone(),
        end_at: case.end_at.clone(),
        until_now: case.until_now,
        history_path: Some(data.join("history.db")),
        source_plans: Some(plans.to_vec()),
        ..SummaryOptions::default()
    })
}

fn expand_events(id: &str, mut filter: EventFilter) -> Result<EventList> {
    filter.limit = Some(PAGE_SIZE);
    let mut all = query::query_events(id, &filter)?;
    let mut seen = BTreeSet::new();
    for row in &all.rows {
        ensure!(
            seen.insert(row.cursor.clone()),
            "repeated cursor in first page"
        );
    }
    while all.rows.len() < usize::try_from(all.total)? {
        filter.before = Some(
            all.rows
                .last()
                .context("first page missing despite nonzero total")?
                .cursor
                .clone(),
        );
        let next = query::query_events(id, &filter)?;
        ensure!(
            next.query_id == all.query_id
                && next.pricing_revision == all.pricing_revision
                && next.total == all.total
                && next.warnings == all.warnings
                && next.model_filter_migration.is_none()
                && !next.rows.is_empty(),
            "cursor pagination metadata changed or ended before total"
        );
        for row in next.rows {
            ensure!(
                seen.insert(row.cursor.clone()),
                "cursor pagination repeated a row"
            );
            all.rows.push(row);
        }
    }
    ensure!(
        all.rows.len() == usize::try_from(all.total)?,
        "cursor pagination exceeded total"
    );
    Ok(all)
}

fn export_queries(
    data: &Path,
    manifest: &Manifest,
    tz: &str,
    plans: &[SourcePlan],
) -> Result<Value> {
    let mut queries = Map::new();
    ensure!(!manifest.queries.is_empty(), "empty set of oracle queries");
    for case in &manifest.queries {
        ensure!(
            !case.name.is_empty() && !queries.contains_key(&case.name),
            "empty or duplicated query name {:?}",
            case.name
        );
        let opts = query_options(data, case, tz, plans)?;
        let snapshot =
            query::begin_query(&opts).with_context(|| format!("begin query {}", case.name))?;
        let summary = query::query_summary(&snapshot.query_id)?;
        let events = expand_events(&snapshot.query_id, EventFilter::default())?;
        let mut drills = Map::new();
        for drill in &case.drills {
            ensure!(
                !drill.name.is_empty() && !drills.contains_key(&drill.name),
                "empty or duplicated drill name {:?}",
                drill.name
            );
            let page = expand_events(
                &snapshot.query_id,
                EventFilter {
                    model: drill.model.clone(),
                    project: drill.project.clone(),
                    day: drill.day.clone(),
                    ..EventFilter::default()
                },
            )?;
            drills.insert(drill.name.clone(), serde_json::to_value(page)?);
        }
        queries.insert(
            case.name.clone(),
            json!({"summary": summary, "events": events, "drills": drills}),
        );
        drop(snapshot);
        query::clear_query_registry_for_tests();
    }
    Ok(Value::Object(queries))
}

fn pricing(data: &Path) -> Result<Value> {
    let path = data.join("pricing.toml");
    let modelsdev = data.join("pricing-modelsdev.json");
    let snapshot = data.join("pricing-openrouter.json");
    let (pricing, warnings) = Pricing::load(Some(&path), Some(&modelsdev), Some(&snapshot));
    let mut entries = pricing
        .entries()
        .into_iter()
        .map(|entry| {
            let v = serde_json::to_value(entry)?;
            let key = serde_json::to_vec(&v)?;
            Ok((key, v))
        })
        .collect::<Result<Vec<_>>>()?;
    // The product's table order is intentionally unchanged. Stable comparison
    // is an export-only rule over full, canonical serialized entries.
    entries.sort_by(|a, b| a.0.cmp(&b.0));
    Ok(json!({
        "path": path.display().to_string(),
        "modelsdev_path": modelsdev.display().to_string(),
        "modelsdev_synced_at": tokenscope::modelsdev::load_snapshot(&modelsdev).ok().flatten().map(|s| s.synced_at),
        "modelsdev_count": pricing.modelsdev_count(),
        "openrouter_path": snapshot.display().to_string(),
        "openrouter_synced_at": tokenscope::openrouter::load_snapshot(&snapshot).ok().flatten().map(|s| s.synced_at),
        "openrouter_count": pricing.openrouter_count(),
        "external_count": pricing.external_count(),
        "entries": entries.into_iter().map(|(_, v)| v).collect::<Vec<_>>(),
        "warnings": warnings,
    }))
}

fn import_fixture(root: &Path, data: &Path, manifest: &Manifest) -> Result<()> {
    if manifest.ccs_imports.is_empty() {
        return Ok(());
    }
    let history = HistoryDb::open(&data.join("history.db"))?;
    for item in &manifest.ccs_imports {
        let source = CcsSource::open(&relative(root, &item.path)?)?;
        let preview = ccs::preview(&source, &history, &item.timezone)?;
        ccs::commit(
            &preview.plan_id,
            &history,
            RollupConflictPolicy::TakeSource,
            true,
        )?;
    }
    Ok(())
}

fn native_key(event: &UsageEvent) -> String {
    format!(
        "native|{}|{}|{}|{}",
        event.agent.as_str(),
        event.source_path,
        event.line,
        event.content_fingerprint()
    )
}

fn canonical_path(root: &str, path: &str) -> Option<String> {
    let size = root.len();
    if !path.is_char_boundary(size) || fold_path(&path[..size]) != fold_path(root) {
        return None;
    }
    let suffix = &path[size..];
    if !suffix.starts_with(['\\', '/']) {
        return None;
    }
    Some(format!("{ROOT_LABEL}{}", suffix.replace('\\', "/")))
}

#[derive(Default)]
struct Witnesses(BTreeMap<String, String>);

impl Witnesses {
    fn insert(&mut self, raw: String, canonical: String) -> Result<()> {
        if let Some(existing) = self.0.get(&raw) {
            ensure!(
                existing == &canonical,
                "conflicting adapter witnesses for native key {raw}"
            );
        } else {
            self.0.insert(raw, canonical);
        }
        Ok(())
    }

    fn observe(&mut self, root: &str, event: &UsageEvent) -> Result<()> {
        let path = canonical_path(root, &event.source_path).with_context(|| {
            format!(
                "adapter emitted a fixture observation outside its root: {}",
                event.source_path
            )
        })?;
        let mut normalized = event.clone();
        normalized.source_path.clone_from(&path);
        self.insert(native_key(event), native_key(&normalized))?;
        if let Some(legacy) = &event.codex_legacy_origin {
            ensure!(
                event.agent == AgentKind::Codex,
                "legacy Codex key from non-Codex adapter"
            );
            self.insert(legacy.clone(), normalize_mirror(event, legacy, &path)?)?;
        }
        Ok(())
    }

    fn checked_key(&self, app: &str, raw: &str) -> Result<String> {
        let (key_app, _, _, _) = native_parts(raw)?;
        ensure!(
            key_app == app,
            "native key app {key_app} differs from row app {app}: {raw}"
        );
        self.0
            .get(raw)
            .cloned()
            .with_context(|| format!("native history key lacks exact adapter witness: {raw}"))
    }
}

fn native_parts(key: &str) -> Result<(&str, &str, &str, &str)> {
    let (app, rest) = key
        .strip_prefix("native|")
        .and_then(|s| s.split_once('|'))
        .with_context(|| format!("invalid native history key: {key}"))?;
    let (prefix, digest) = rest
        .rsplit_once('|')
        .with_context(|| format!("native key without hash: {key}"))?;
    let (path, line) = prefix
        .rsplit_once('|')
        .with_context(|| format!("native key without line: {key}"))?;
    ensure!(
        !app.is_empty()
            && !path.is_empty()
            && line.parse::<u64>().is_ok()
            && digest.len() == 16
            && digest
                .bytes()
                .all(|b| b.is_ascii_digit() || (b'a'..=b'f').contains(&b)),
        "invalid source position or digest in native key {key}"
    );
    Ok((app, path, line, digest))
}

fn normalize_mirror(event: &UsageEvent, mirror: &str, canonical_path: &str) -> Result<String> {
    let (app, path, old_line, digest) = native_parts(mirror)?;
    ensure!(
        app == "codex" && path == event.source_path,
        "legacy mirror does not match adapter path"
    );
    let mut h = u64::from_str_radix(digest, 16)?;
    // Codex's pinned parser constructs the old observation for the mirror
    // before emitting it (codex.rs, event_from_counts). The old ts/session/record
    // differ, but the four token buckets and path are exactly the same. FNV-1a
    // is invertible over this known suffix, keeping the old prefix intact.
    let tokens: Vec<u8> = [
        event.input_tokens,
        event.output_tokens,
        event.cache_write_tokens,
        event.cache_read_tokens,
    ]
    .into_iter()
    .flat_map(u64::to_le_bytes)
    .collect();
    for byte in path.bytes().chain(tokens.iter().copied()).rev() {
        h = h.wrapping_mul(FNV_INVERSE) ^ u64::from(byte);
    }
    for byte in canonical_path.bytes().chain(tokens) {
        h = (h ^ u64::from(byte)).wrapping_mul(FNV_PRIME);
    }
    Ok(format!("native|codex|{canonical_path}|{old_line}|{h:016x}"))
}

fn build_witnesses(root: &Path, plans: &[SourcePlan]) -> Result<Witnesses> {
    let root_label = root.to_str().context("fixture root is not UTF-8")?;
    let mut witnesses = Witnesses::default();
    let mut seen = HashSet::new();
    for plan in plans {
        let source_root = match plan.root.canonicalize() {
            Ok(p) => strip_verbatim(p),
            Err(e) if e.kind() == io::ErrorKind::NotFound => continue,
            Err(e) => return Err(e.into()),
        };
        ensure!(
            same_or_below(root, &source_root),
            "source root lies outside fixture"
        );
        let adapter: Box<dyn Source> = match plan.agent {
            AgentKind::ClaudeCode => match &plan.claude_mapping {
                Some(p) => Box::new(ClaudeSource::with_mapping(
                    source_root,
                    ProjectMapping::load_cached(p),
                )),
                None => Box::new(ClaudeSource::new(source_root)),
            },
            AgentKind::Codex => Box::new(CodexSource::new(source_root)),
            AgentKind::WorkBuddy | AgentKind::WorkBuddyAi => {
                Box::new(WorkBuddySource::new(source_root, plan.agent))
            }
            AgentKind::AntigravityCli => Box::new(AntigravityCliSource::new(source_root)),
        };
        for file in adapter.discover() {
            ensure!(
                same_or_below(root, &file),
                "adapter discovery escaped fixture"
            );
            if seen.insert((plan.agent, file.clone(), plan.claude_mapping.clone())) {
                for event in &adapter.parse_file(&file).events {
                    witnesses.observe(root_label, event)?;
                }
            }
        }
    }
    Ok(witnesses)
}

type LegacyKeys = HashSet<(i64, String, String)>;

fn read_legacy_keys(conn: &Connection, sql: &str, keys: &mut LegacyKeys) -> Result<()> {
    let mut stmt = conn.prepare(sql)?;
    let mut rows = stmt.query([])?;
    while let Some(row) = rows.next()? {
        keys.insert((row.get(0)?, row.get(1)?, row.get(2)?));
    }
    Ok(())
}

fn history_legacy_keys(root: &Path, conn: &Connection) -> Result<LegacyKeys> {
    let mut keys = LegacyKeys::new();
    read_legacy_keys(
        conn,
        "SELECT event_id, app, origin_key FROM event_origins
         WHERE origin_kind IN ('ccs_request', 'legacy_cache')",
        &mut keys,
    )?;
    let seed = root.join("seed").join("history.db");
    let meta = match fs::symlink_metadata(&seed) {
        Ok(meta) => meta,
        Err(e) if e.kind() == io::ErrorKind::NotFound => return Ok(keys),
        Err(e) => return Err(e.into()),
    };
    ensure!(
        meta.is_file() && !is_reparse(&meta),
        "fixture seed history is not an ordinary file"
    );
    single_link(&seed, &meta)?;
    // The seed is original fixture input, never the migrated working DB.
    // Immutable read-only mode cannot create SQLite journal sidecars.
    let mut uri =
        url::Url::from_file_path(&seed).map_err(|()| anyhow!("invalid fixture seed URI"))?;
    uri.set_query(Some("mode=ro&immutable=1"));
    let read = Connection::open_with_flags(
        uri.as_str(),
        OpenFlags::SQLITE_OPEN_READ_ONLY | OpenFlags::SQLITE_OPEN_URI,
    )?;
    read_legacy_keys(
        &read,
        "SELECT id, app, event_key FROM usage_events",
        &mut keys,
    )?;
    Ok(keys)
}

fn attest_history_key(
    table: &str,
    record: &mut Map<String, Value>,
    witnesses: &Witnesses,
    legacy: &LegacyKeys,
) -> Result<()> {
    let key = match table {
        "usage_events" | "event_file_observations" => "event_key",
        "event_origins" => "origin_key",
        _ => return Ok(()),
    };
    let raw = record[key]
        .as_str()
        .with_context(|| format!("malformed {table}.{key}"))?;
    let app = record["app"]
        .as_str()
        .with_context(|| format!("malformed {table}.app"))?;
    let origin_native =
        table == "event_origins" && record["origin_kind"].as_str() == Some(ORIGIN_KIND_NATIVE_FILE);
    if table == "event_file_observations" || origin_native || raw.starts_with("native|") {
        let checked = witnesses
            .checked_key(app, raw)
            .with_context(|| format!("{table}.{key}"))?;
        record.insert(key.into(), checked.into());
    } else if table == "usage_events" {
        let id = record["id"].as_i64().context("malformed usage_events.id")?;
        ensure!(
            legacy.contains(&(id, app.to_owned(), raw.to_owned())),
            "usage_events.event_key lacks an exact original seed or non-native origin witness: event {id} {app} {raw}"
        );
    }
    Ok(())
}

fn history(root: &Path, data: &Path, plans: &[SourcePlan]) -> Result<Value> {
    let witnesses = build_witnesses(root, plans)?;
    let file = data.join("history.db");
    let conn = Connection::open_with_flags(&file, OpenFlags::SQLITE_OPEN_READ_ONLY)?;
    let legacy = history_legacy_keys(root, &conn)?;
    let version: i64 = conn.pragma_query_value(None, "user_version", |r| r.get(0))?;
    let mut out = Map::new();
    out.insert("user_version".into(), version.into());
    for (table, order) in [
        ("history_meta", "key"),
        ("source_files", "id"),
        ("usage_events", "id"),
        ("event_aliases", "id"),
        ("event_origins", "id"),
        ("import_runs", "id"),
        ("ccs_daily_usage", "id"),
        ("event_file_observations", "event_id, source_file"),
    ] {
        let mut statement = conn.prepare(&format!("SELECT * FROM {table} ORDER BY {order}"))?;
        let names: Vec<String> = statement
            .column_names()
            .iter()
            .map(|s| s.to_string())
            .collect();
        let mut rows = statement.query([])?;
        let mut table_rows = Vec::new();
        while let Some(row) = rows.next()? {
            let mut record = Map::new();
            for (i, name) in names.iter().enumerate() {
                let value = match row.get_ref(i)? {
                    ValueRef::Null => Value::Null,
                    ValueRef::Integer(n) => n.into(),
                    ValueRef::Real(n) => serde_json::Number::from_f64(n)
                        .context("non-finite SQLite REAL")?
                        .into(),
                    ValueRef::Text(bytes) => std::str::from_utf8(bytes)?.into(),
                    ValueRef::Blob(_) => bail!("unexpected BLOB: {table}.{name}"),
                };
                record.insert(name.clone(), value);
            }
            attest_history_key(table, &mut record, &witnesses, &legacy)?;
            table_rows.push(Value::Object(record));
        }
        out.insert(table.into(), Value::Array(table_rows));
    }
    Ok(Value::Object(out))
}

fn main() -> Result<()> {
    let cli = Cli::parse()?;
    let root = checked_workspace(&cli.root, &cli.out)?;
    let out = root.join(cli.out.file_name().context("missing output filename")?);
    ensure!(
        fs::symlink_metadata(&out).is_err_and(|e| e.kind() == io::ErrorKind::NotFound),
        "output file already exists or cannot be checked"
    );
    let manifest: Manifest = serde_json::from_reader(File::open(root.join("oracle-input.json"))?)
        .context("invalid oracle-input.json")?;
    tokenscope::golden_clock::install(cli.now).map_err(|_| anyhow!("golden clock already set"))?;
    let data = root.join("data");
    fs::create_dir_all(&data)?;
    let plans = source_plans(&root, &manifest)?;

    import_fixture(&root, &data, &manifest)?;
    let queries = export_queries(&data, &manifest, &cli.tz, &plans)?;
    let export = json!({
        "queries": queries,
        "source_status": source_status(&root, &plans)?,
        "pricing": pricing(&data)?,
        "history": history(&root, &data, &plans)?,
    });
    let mut file = OpenOptions::new().write(true).create_new(true).open(&out)?;
    serde_json::to_writer_pretty(&mut file, &export)?;
    file.write_all(b"\n")?;
    file.sync_all()?;
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    fn history_fixture(label: &str) -> (PathBuf, PathBuf, Connection) {
        let temp = std::env::temp_dir();
        assert!(temp.is_absolute());
        assert!(
            temp.file_name()
                .unwrap()
                .to_string_lossy()
                .starts_with("tokenscope-test-"),
            "run only with scripts/run_rust_tests.py"
        );
        let root = temp.join(label);
        let data = root.join("data");
        fs::create_dir_all(&data).unwrap();
        let path = data.join("history.db");
        drop(HistoryDb::open(&path).unwrap());
        (root, data, Connection::open(&path).unwrap())
    }

    fn put_event(conn: &Connection, app: &str, key: &str) {
        conn.execute(
            "INSERT INTO usage_events(id,app,event_key,ts_seconds,ts_nanos,
                model_raw,model_identity,identity_revision,input_tokens,output_tokens,
                cache_write_tokens,cache_read_tokens,observed_at_utc,observed_at_seconds,
                observed_at_nanos,parser_revision)
             VALUES (1,?1,?2,0,0,'fixture','fixture',1,'1','0','0','0',
                '1970-01-01T00:00:00Z',0,0,3)",
            [app, key],
        )
        .unwrap();
    }

    fn put_v1_seed(root: &Path, app: &str, key: &str) -> PathBuf {
        let seed_dir = root.join("seed");
        fs::create_dir(&seed_dir).unwrap();
        let seed = seed_dir.join("history.db");
        let db = Connection::open(&seed).unwrap();
        db.execute_batch(
            "PRAGMA user_version = 1;
             CREATE TABLE usage_events(id INTEGER PRIMARY KEY, app TEXT NOT NULL, event_key TEXT NOT NULL);",
        )
        .unwrap();
        db.execute("INSERT INTO usage_events VALUES (1,?1,?2)", [app, key])
            .unwrap();
        seed
    }

    #[test]
    fn attest_history_rejects_damaged_prefix_and_wrong_app_with_real_adapter_witness() {
        let (root, data, conn) = history_fixture("damaged-usage");
        let source = root.join("agents").join("claude");
        fs::create_dir_all(&source).unwrap();
        let input = source.join("events.jsonl");
        fs::write(
            &input,
            serde_json::to_vec(&json!({
                "type":"assistant","timestamp":"2026-11-01T08:00:00Z","sessionId":"fixture",
                "message":{"id":"request","model":"fixture-model","usage":{"input_tokens":1}}
            }))
            .unwrap(),
        )
        .unwrap();
        let plan = SourcePlan {
            agent: AgentKind::ClaudeCode,
            root: source.clone(),
            claude_mapping: None,
        };
        let parsed = ClaudeSource::new(source).parse_file(&input);
        assert_eq!(parsed.events.len(), 1);
        let raw = native_key(&parsed.events[0]);
        put_event(&conn, "claude-code", &raw);
        assert!(history(&root, &data, std::slice::from_ref(&plan)).unwrap()["usage_events"][0]
            ["event_key"]
            .as_str()
            .unwrap()
            .contains("<WORKSPACE_ROOT>"));
        conn.execute("UPDATE usage_events SET app='codex'", [])
            .unwrap();
        assert!(
            history(&root, &data, std::slice::from_ref(&plan)).is_err(),
            "a genuinely witnessed native key must not attest the wrong application"
        );
        conn.execute(
            "UPDATE usage_events SET app='claude-code',event_key=?1",
            [&raw.replacen("native|", "damaged|", 1)],
        )
        .unwrap();
        assert!(
            history(&root, &data, &[plan]).is_err(),
            "a damaged prefix must not turn a native usage row into an unproven legacy fact"
        );
    }

    #[test]
    fn attest_history_requires_native_origins_and_observations_to_keep_the_prefix() {
        let (root, data, conn) = history_fixture("damaged-native-kind");
        put_v1_seed(&root, "claude-code", "legacy-opaque-key");
        put_event(&conn, "claude-code", "legacy-opaque-key");
        conn.execute_batch(
            "INSERT INTO event_origins(event_id,origin_kind,origin_key,app,parser_revision)
             VALUES (1,'native_file','damaged|claude-code|fixture-path|0|aaaaaaaaaaaaaaaa','claude-code',3);",
        )
        .unwrap();
        assert!(
            history(&root, &data, &[]).is_err(),
            "declared native origin bypassed attestation"
        );
        conn.execute_batch(
            "DELETE FROM event_origins;
             INSERT INTO event_file_observations(event_id,app,source_file,event_key,ts_seconds,
                 ts_nanos,model_raw,model_identity,input_tokens,output_tokens,cache_write_tokens,
                 cache_read_tokens,parser_revision)
             VALUES (1,'claude-code','fixture-path','legacy-opaque-key',0,0,'m','m','1','0','0','0',3);",
        )
        .unwrap();
        assert!(
            history(&root, &data, &[]).is_err(),
            "an observation is never a legacy usage key"
        );
    }

    #[test]
    fn attest_history_checks_legacy_usage_against_immutable_seed_or_same_event_origin() {
        let (root, data, conn) = history_fixture("legacy-tuple");
        let seed = put_v1_seed(&root, "claude-code", "legacy-opaque-key");
        let original = fs::read(&seed).unwrap();
        put_event(&conn, "claude-code", "legacy-opaque-key");
        let exported = history(&root, &data, &[]).unwrap();
        assert_eq!(
            exported["usage_events"][0]["event_key"],
            "legacy-opaque-key"
        );
        assert_eq!(fs::read(&seed).unwrap(), original);
        assert_eq!(fs::read_dir(seed.parent().unwrap()).unwrap().count(), 1);
        conn.execute("UPDATE usage_events SET id=2", []).unwrap();
        assert!(
            history(&root, &data, &[]).is_err(),
            "same-key seed at wrong historical id"
        );
        conn.execute("UPDATE usage_events SET id=1, app='codex'", [])
            .unwrap();
        assert!(
            history(&root, &data, &[]).is_err(),
            "same-key seed at wrong application"
        );
        conn.execute_batch(
            "UPDATE usage_events SET app='claude-code',event_key='ccs|synthetic';
             INSERT INTO event_origins(event_id,origin_kind,origin_key,app,parser_revision)
             VALUES (1,'ccs_request','ccs|synthetic','codex',3);",
        )
        .unwrap();
        assert!(
            history(&root, &data, &[]).is_err(),
            "origin from wrong application"
        );
        conn.execute("UPDATE event_origins SET app='claude-code'", [])
            .unwrap();
        assert_eq!(
            history(&root, &data, &[]).unwrap()["usage_events"][0]["event_key"],
            "ccs|synthetic"
        );
    }

    #[test]
    fn native_key_requires_the_exact_adapter_witness() {
        let root = r"C:\probe-a";
        let path = r"C:\probe-a\claude\fixture.jsonl";
        let event = synthetic_event(path);
        let raw = native_key(&event);
        let mut index = Witnesses::default();
        index.observe(root, &event).unwrap();
        let expected = "native|claude-code|<WORKSPACE_ROOT>/claude/fixture.jsonl|9|";
        let got = index.checked_key("claude-code", &raw).unwrap();
        let mut canonical = event.clone();
        canonical.source_path = "<WORKSPACE_ROOT>/claude/fixture.jsonl".into();
        assert!(got.starts_with(expected));
        assert_eq!(got, native_key(&canonical));
        let broken = format!(
            "{}{}",
            &raw[..raw.len() - 1],
            if raw.ends_with('0') { '1' } else { '0' }
        );
        assert!(index.checked_key("claude-code", &broken).is_err());
        assert!(
            Witnesses::default()
                .checked_key("claude-code", &raw)
                .is_err()
        );

        let second_root = r"D:\probe-b";
        let mut other = event;
        other.source_path = r"D:\probe-b\claude\fixture.jsonl".into();
        let other_key = native_key(&other);
        assert_ne!(raw, other_key);
        let mut second_index = Witnesses::default();
        second_index.observe(second_root, &other).unwrap();
        assert_eq!(
            got,
            second_index.checked_key("claude-code", &other_key).unwrap()
        );
    }

    #[test]
    fn old_codex_mirror_uses_old_timestamp_session_line_and_exact_tokens() {
        let root = r"C:\probe-a";
        let path = r"C:\probe-a\codex\fixture.jsonl";
        let mut old = synthetic_event(path);
        old.agent = AgentKind::Codex;
        old.ts = "2024-11-03T06:30:00.003Z".parse().unwrap();
        old.session_id = "old-session".into();
        old.record_id.clear();
        old.line = 73;
        let old_key = native_key(&old);
        let mut current = synthetic_event(path);
        current.agent = AgentKind::Codex;
        current.codex_legacy_origin = Some(old_key.clone());
        let mut index = Witnesses::default();
        index.observe(root, &current).unwrap();
        old.source_path = "<WORKSPACE_ROOT>/codex/fixture.jsonl".into();
        assert_eq!(
            index.checked_key("codex", &old_key).unwrap(),
            native_key(&old)
        );
    }

    fn synthetic_event(source_path: &str) -> UsageEvent {
        UsageEvent {
            ts: "2024-11-03T06:30:00Z".parse().unwrap(),
            agent: AgentKind::ClaudeCode,
            model: "test-model".into(),
            project: String::new(),
            session_id: "synthetic".into(),
            session_initial_cwd: None,
            event_cwd: None,
            record_id: "rec".into(),
            claude_copy: None,
            codex_response: None,
            codex_legacy_origin: None,
            source_path: source_path.into(),
            line: 9,
            input_tokens: 41,
            output_tokens: 4,
            cache_write_tokens: 2,
            cache_read_tokens: 3,
            cache_write_5m: 0,
            cache_write_1h: 0,
            cache_write_split_known: false,
        }
    }
}
