//! Narrow model projection from one authorized Antigravity conversation.
//! The conversation bytes never go to disk, diagnostics or the result.

use std::collections::BTreeMap;
use std::path::{Path, PathBuf};
use std::sync::{LazyLock, Mutex};

use rusqlite::{Connection, PrepFlags, Statement};
use sha2::{Digest, Sha256};

use super::selection_slug;
use super::sqlite_snapshot::{SnapshotError, SnapshotStats, capture, hash_bytes};

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub(crate) enum NativeState {
    NoCandidates,
    NoAuthorizedRoot,
    Missing,
    Unusable,
    Loaded,
}

impl NativeState {
    fn tag(self) -> &'static str {
        match self {
            Self::NoCandidates => "no-candidates",
            Self::NoAuthorizedRoot => "no-authorized-root",
            Self::Missing => "missing",
            Self::Unusable => "unusable",
            Self::Loaded => "loaded",
        }
    }
}

pub(crate) struct NativeProjection {
    pub(crate) state: NativeState,
    pub(crate) authorized_root: Option<PathBuf>,
    pub(crate) revision: String,
    pub(crate) models: BTreeMap<u64, String>,
    pub(crate) stats: SnapshotStats,
}

impl NativeProjection {
    pub(super) fn empty(state: NativeState) -> Self {
        Self::new(state, None, BTreeMap::new(), SnapshotStats::default())
    }

    fn new(
        state: NativeState,
        authorized_root: Option<PathBuf>,
        models: BTreeMap<u64, String>,
        stats: SnapshotStats,
    ) -> Self {
        let mut revision = Sha256::new();
        hash_bytes(&mut revision, state.tag().as_bytes());
        for (&step, model) in &models {
            revision.update(step.to_be_bytes());
            hash_bytes(&mut revision, model.as_bytes());
        }
        Self {
            state,
            authorized_root,
            revision: format!("{:x}", revision.finalize()),
            models,
            stats,
        }
    }
}

struct CacheEntry {
    digest: [u8; 32],
    steps: Vec<u64>,
    models: BTreeMap<u64, String>,
}

static CACHE: LazyLock<Mutex<BTreeMap<PathBuf, CacheEntry>>> =
    LazyLock::new(|| Mutex::new(BTreeMap::new()));

pub(super) fn load(root: &Path, session: &str, steps: &[u64]) -> NativeProjection {
    if steps.is_empty() {
        return NativeProjection::empty(NativeState::NoCandidates);
    }
    // The caller supplies a normalized authorized root; refuse a root whose
    // link or location changed before opening any conversation member.
    if root
        .canonicalize()
        .ok()
        .map(crate::report::strip_verbatim)
        .as_deref()
        != Some(root)
    {
        return NativeProjection::empty(NativeState::NoAuthorizedRoot);
    }
    let mut stats = SnapshotStats::default();
    let result = read(root, session, steps, &mut stats);
    let authorized = Some(root.to_path_buf());
    match result {
        Ok(models) => NativeProjection::new(NativeState::Loaded, authorized, models, stats),
        Err(SnapshotError::Missing) => {
            NativeProjection::new(NativeState::Missing, authorized, BTreeMap::new(), stats)
        }
        Err(SnapshotError::Unusable(_)) => {
            NativeProjection::new(NativeState::Unusable, authorized, BTreeMap::new(), stats)
        }
    }
}

fn read(
    root: &Path,
    session: &str,
    steps: &[u64],
    stats: &mut SnapshotStats,
) -> Result<BTreeMap<u64, String>, SnapshotError> {
    const MAX_CACHE: usize = 128;
    const MAX_CACHE_STEPS: usize = 512;
    let dir = root.join("conversations");
    let snapshot = capture(&dir, &format!("{session}.db"), Some(root), stats)?;
    let digest = snapshot.digest();
    let key = snapshot.key.clone();
    if let Ok(cache) = CACHE.lock()
        && let Some(entry) = cache
            .get(&key)
            .filter(|e| e.digest == digest && e.steps == steps)
    {
        return Ok(entry.models.clone());
    }
    let conn = snapshot.readonly_sql(stats)?;
    let models = project(&conn, steps)
        .map_err(|_| SnapshotError::Unusable("Antigravity CLI native model tables are unusable"))?;
    if steps.len() <= MAX_CACHE_STEPS
        && let Ok(mut cache) = CACHE.lock()
    {
        if cache.len() >= MAX_CACHE {
            cache.clear();
        }
        cache.insert(
            key,
            CacheEntry {
                digest,
                steps: steps.to_vec(),
                models: models.clone(),
            },
        );
    }
    Ok(models)
}

fn project(conn: &Connection, steps: &[u64]) -> rusqlite::Result<BTreeMap<u64, String>> {
    let mut step = conn.prepare_with_flags(
        "SELECT metadata FROM steps WHERE idx=?1 AND step_type=15",
        PrepFlags::SQLITE_PREPARE_NO_VTAB,
    )?;
    let mut generation = conn.prepare_with_flags(
        "SELECT data FROM gen_metadata WHERE idx=?1",
        PrepFlags::SQLITE_PREPARE_NO_VTAB,
    )?;
    let mut models = BTreeMap::new();
    for &wanted in steps {
        let Ok(index) = i64::try_from(wanted) else {
            continue;
        };
        let Some(id) = one_blob(&mut step, index, generation_index)? else {
            continue;
        };
        if let Some(model) = one_blob(&mut generation, id, model_from_generation)? {
            models.insert(wanted, model);
        }
    }
    Ok(models)
}

fn one_blob<T>(
    stmt: &mut Statement<'_>,
    index: i64,
    decode: impl FnOnce(&[u8]) -> Option<T>,
) -> rusqlite::Result<Option<T>> {
    let mut rows = stmt.query([index])?;
    let value = match rows.next()? {
        Some(row) => row.get_ref(0)?.as_blob().ok().and_then(decode),
        None => return Ok(None),
    };
    // Duplicate rows are ambiguous even when the first blob looked usable.
    Ok(if rows.next()?.is_none() { value } else { None })
}

#[derive(Clone, Copy)]
enum Value<'a> {
    Integer(u64),
    Bytes(&'a [u8]),
    Skipped,
}

fn varint(input: &mut &[u8]) -> Option<u64> {
    let mut n = 0;
    for offset in 0..10 {
        let (byte, rest) = input.split_first()?;
        *input = rest;
        if offset == 9 && *byte > 1 {
            return None;
        }
        n |= u64::from(byte & 0x7f) << (offset * 7);
        if *byte < 0x80 {
            return Some(n);
        }
    }
    None
}

fn key(input: &mut &[u8]) -> Option<(u32, u8)> {
    let raw = u32::try_from(varint(input)?).ok()?;
    let tag = raw >> 3;
    (tag != 0).then_some((tag, (raw & 7) as u8))
}

fn take<'a>(input: &mut &'a [u8], length: usize) -> Option<&'a [u8]> {
    let (part, rest) = input.split_at_checked(length)?;
    *input = rest;
    Some(part)
}

fn value<'a>(input: &mut &'a [u8], tag: u32, wire: u8, depth: u8) -> Option<Value<'a>> {
    match wire {
        0 => Some(Value::Integer(varint(input)?)),
        1 => take(input, 8).map(|_| Value::Skipped),
        2 => {
            let length = usize::try_from(varint(input)?).ok()?;
            take(input, length).map(Value::Bytes)
        }
        3 if depth < 16 => loop {
            let (child, next_wire) = key(input)?;
            if next_wire == 4 {
                return (child == tag).then_some(Value::Skipped);
            }
            value(input, child, next_wire, depth + 1)?;
        },
        5 => take(input, 4).map(|_| Value::Skipped),
        _ => None,
    }
}

fn field<'a>(input: &mut &'a [u8]) -> Option<(u32, Value<'a>)> {
    let (tag, wire) = key(input)?;
    Some((tag, value(input, tag, wire, 0)?))
}

fn generation_index(mut step: &[u8]) -> Option<i64> {
    let mut reference = None;
    while !step.is_empty() {
        let (tag, content) = field(&mut step)?;
        if tag != 20 {
            continue;
        }
        let Value::Bytes(mut submessage) = content else {
            return None;
        };
        let mut index = None;
        while !submessage.is_empty() {
            let (field_tag, field_value) = field(&mut submessage)?;
            if field_tag != 3 {
                continue;
            }
            let Value::Integer(n) = field_value else {
                return None;
            };
            if index.replace(n).is_some_and(|prev| prev != n) {
                return None;
            }
        }
        let n = i64::try_from(index.unwrap_or(0)).ok()?;
        if reference.replace(n).is_some_and(|prev| prev != n) {
            return None;
        }
    }
    reference
}

fn model_from_generation(mut generation: &[u8]) -> Option<String> {
    let mut choices = [None::<String>, None::<String>];
    let mut conflicting = [false; 2];
    while !generation.is_empty() {
        let (tag, content) = field(&mut generation)?;
        if tag != 1 {
            continue;
        }
        let Value::Bytes(mut response) = content else {
            continue;
        };
        while !response.is_empty() {
            let (tag, content) = field(&mut response)?;
            let column = match tag {
                21 => 0,
                19 => 1,
                _ => continue,
            };
            let Value::Bytes(raw) = content else {
                continue;
            };
            if let Some(name) = concrete_model(raw)
                && choices[column]
                    .replace(name.clone())
                    .is_some_and(|previous| previous != name)
            {
                conflicting[column] = true;
            }
        }
    }
    choices
        .into_iter()
        .zip(conflicting)
        .find_map(|(name, conflict)| if conflict { None } else { name })
}

fn concrete_model(raw: &[u8]) -> Option<String> {
    let name = std::str::from_utf8(raw).ok()?.trim();
    if name.len() > 512 || name.chars().any(char::is_control) {
        return None;
    }
    let id = selection_slug(name)?;
    // Full normalized mode/role names from CC Switch, not guesses by substring
    // or the upstream role-to-model inference. IDs not on this list may price
    // through the normal catalog. See session_usage_agy.rs lines 124-154:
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
        | "gemini-flash" => None,
        _ => Some(id),
    }
}
