//! Read-only Antigravity CLI workspace index. The source database is never
//! opened with SQLite: protected Windows handles capture the DB and WAL first,
//! then SQLite queries only the two required columns from the in-memory image.

use std::collections::{BTreeMap, HashMap};
use std::fmt;
use std::path::{Path, PathBuf};
use std::sync::{Arc, LazyLock, Mutex};
#[cfg(windows)]
use std::time::Duration;

use rusqlite::{Connection, PrepFlags};
use sha2::{Digest, Sha256};

use crate::source::project_path::normalize_project_path;

use super::sqlite_snapshot::{SnapshotError, SnapshotStats, capture, hash_bytes};

const DB_NAME: &str = "conversation_summaries.db";
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
enum MappingState {
    Missing,
    Loaded,
    Unusable,
    #[cfg(feature = "acceptance")]
    BlockedByAcceptance,
}

impl MappingState {
    fn tag(self) -> &'static str {
        match self {
            Self::Missing => "missing",
            Self::Loaded => "loaded",
            Self::Unusable => "unusable",
            #[cfg(feature = "acceptance")]
            Self::BlockedByAcceptance => "unusable",
        }
    }
}

/// Immutable result shared by all consumers of one collection/query.
pub(crate) struct WorkspaceMapping {
    state: MappingState,
    by_session: BTreeMap<String, String>,
    revision: String,
    reason: Option<&'static str>,
}

impl fmt::Debug for WorkspaceMapping {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        // Don't log session IDs, file names, content or workspace paths.
        f.debug_struct("WorkspaceMapping")
            .field("state", &self.state)
            .field("project_count", &self.by_session.len())
            .finish_non_exhaustive()
    }
}

impl WorkspaceMapping {
    fn new(
        state: MappingState,
        by_session: BTreeMap<String, String>,
        reason: Option<&'static str>,
    ) -> Self {
        let mut revision = Sha256::new();
        hash_bytes(&mut revision, state.tag().as_bytes());
        for (session, project) in &by_session {
            hash_bytes(&mut revision, session.as_bytes());
            hash_bytes(&mut revision, project.as_bytes());
        }
        Self {
            state,
            by_session,
            revision: format!("{:x}", revision.finalize()),
            reason,
        }
    }

    pub(crate) fn project(&self, session_id: &str) -> Option<&str> {
        self.by_session.get(session_id).map(String::as_str)
    }

    pub(crate) fn revision(&self) -> &str {
        &self.revision
    }

    /// A static, operator-readable reason, with no source path or SQL payload.
    pub(crate) fn diagnostic(&self) -> Option<&'static str> {
        self.reason
    }

    #[cfg(feature = "acceptance")]
    pub(super) fn source_reads_blocked(&self) -> bool {
        self.state == MappingState::BlockedByAcceptance
    }
}

struct CacheEntry {
    digest: [u8; 32],
    mapping: Arc<WorkspaceMapping>,
}

static CACHE: LazyLock<Mutex<HashMap<PathBuf, CacheEntry>>> =
    LazyLock::new(|| Mutex::new(HashMap::new()));

#[cfg(feature = "acceptance")]
pub(super) fn blocked_by_acceptance() -> Arc<WorkspaceMapping> {
    Arc::new(WorkspaceMapping::new(
        MappingState::BlockedByAcceptance,
        BTreeMap::new(),
        Some("Antigravity CLI 验收来源未通过隔离检查，已跳过读取"),
    ))
}

pub(super) fn missing() -> Arc<WorkspaceMapping> {
    Arc::new(WorkspaceMapping::new(
        MappingState::Missing,
        BTreeMap::new(),
        None,
    ))
}

#[cfg(windows)]
pub(super) fn load(root: &Path) -> Arc<WorkspaceMapping> {
    load_mapping_with(|| load_mapping_once(root), std::thread::sleep)
}

#[cfg(not(windows))]
pub(super) fn load(root: &Path) -> Arc<WorkspaceMapping> {
    finish_load(load_mapping_once(root))
}

#[cfg(windows)]
fn load_mapping_with(
    mut attempt: impl FnMut() -> Result<Arc<WorkspaceMapping>, SnapshotError>,
    mut sleep: impl FnMut(Duration),
) -> Arc<WorkspaceMapping> {
    for delay_ms in [50, 150] {
        match attempt() {
            // capture has returned and dropped its OS handles before sleep.
            Err(SnapshotError::SharingViolation) => sleep(Duration::from_millis(delay_ms)),
            result => return finish_load(result),
        }
    }
    finish_load(attempt())
}

fn finish_load(result: Result<Arc<WorkspaceMapping>, SnapshotError>) -> Arc<WorkspaceMapping> {
    let reason = match result {
        Ok(mapping) => return mapping,
        Err(SnapshotError::Missing) => return missing(),
        #[cfg(windows)]
        Err(SnapshotError::SharingViolation) => {
            "Antigravity CLI 工作区索引正被写入占用，本次未能更新项目归属，用量已统计"
        }
        Err(SnapshotError::Unusable(reason)) => reason,
    };
    Arc::new(WorkspaceMapping::new(
        MappingState::Unusable,
        BTreeMap::new(),
        Some(reason),
    ))
}

fn load_mapping_once(root: &Path) -> Result<Arc<WorkspaceMapping>, SnapshotError> {
    let mut stats = SnapshotStats::default();
    let snapshot = capture(root, DB_NAME, None, &mut stats)?;
    let key = snapshot.key.clone();
    let digest = snapshot.digest();
    if let Ok(cache) = CACHE.lock()
        && let Some(cached) = cache.get(&key).filter(|entry| entry.digest == digest)
    {
        return Ok(Arc::clone(&cached.mapping));
    }

    let conn = snapshot.readonly_sql(&mut stats)?;
    let by_session = read_workspace_columns(&conn)
        .map_err(|_| SnapshotError::Unusable("Antigravity CLI 工作区索引的 SQLite 内容不可用"))?;
    let mapping = Arc::new(WorkspaceMapping::new(
        MappingState::Loaded,
        by_session,
        None,
    ));
    if let Ok(mut cache) = CACHE.lock() {
        cache.insert(
            key,
            CacheEntry {
                digest,
                mapping: Arc::clone(&mapping),
            },
        );
    }
    Ok(mapping)
}

fn read_workspace_columns(conn: &Connection) -> rusqlite::Result<BTreeMap<String, String>> {
    let mut stmt = conn.prepare_with_flags(
        "SELECT conversation_id, workspace_uris FROM conversation_summaries",
        PrepFlags::SQLITE_PREPARE_NO_VTAB,
    )?;
    let mut rows = stmt.query([])?;
    let mut candidates = BTreeMap::new();
    while let Some(row) = rows.next()? {
        let (Ok(session), Ok(workspace)) = (row.get_ref(0)?.as_str(), row.get_ref(1)?.as_str())
        else {
            continue;
        };
        if session.is_empty() {
            continue;
        }
        let Ok(uris) = serde_json::from_str::<Vec<serde_json::Value>>(workspace) else {
            continue;
        };
        let Some(project) = uris
            .iter()
            .filter_map(serde_json::Value::as_str)
            .find_map(|uri| {
                // workspace_uris is a list of file URIs, not a list of raw paths.
                if !uri
                    .get(..5)
                    .is_some_and(|scheme| scheme.eq_ignore_ascii_case("file:"))
                {
                    return None;
                }
                normalize_project_path(uri)
            })
        else {
            continue;
        };
        // The real table has unique IDs. If a malformed index has competing
        // paths for one ID, keep that session unknown independent of row order.
        candidates
            .entry(session.to_owned())
            .and_modify(|old: &mut Option<String>| {
                if old.as_deref() != Some(project.as_str()) {
                    *old = None;
                }
            })
            .or_insert(Some(project));
    }
    Ok(candidates
        .into_iter()
        .filter_map(|(k, v)| v.map(|v| (k, v)))
        .collect())
}

#[cfg(all(test, windows))]
#[path = "workspace_tests.rs"]
mod tests;
