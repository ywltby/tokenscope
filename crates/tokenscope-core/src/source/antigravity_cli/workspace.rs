//! Read-only Antigravity CLI workspace index. The source database is never
//! opened with SQLite: protected Windows handles capture the DB and WAL first,
//! then SQLite queries only the two required columns from the in-memory image.

use std::collections::{BTreeMap, HashMap};
use std::fmt;
use std::path::{Path, PathBuf};
use std::sync::{Arc, LazyLock, Mutex};

use rusqlite::config::DbConfig;
use rusqlite::{Connection, MAIN_DB, PrepFlags};
use sha2::{Digest, Sha256};

use crate::source::project_path::normalize_project_path;

const DB_NAME: &str = "conversation_summaries.db";
const MAX_BYTES: usize = 64 * 1024 * 1024;
const WAL_HEADER: usize = 32;
const FRAME_HEADER: usize = 24;
const SQLITE_FORMAT: &[u8; 16] = b"SQLite format 3\0";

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

fn hash_bytes(hash: &mut Sha256, bytes: &[u8]) {
    hash.update((bytes.len() as u64).to_be_bytes());
    hash.update(bytes);
}

struct Captured {
    key: PathBuf,
    db: Vec<u8>,
    wal: Vec<u8>,
}

#[derive(Debug)]
enum SnapshotError {
    Missing,
    Unusable(&'static str),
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

pub(super) fn load(root: &Path) -> Arc<WorkspaceMapping> {
    match load_mapping(root) {
        Ok(mapping) => mapping,
        Err(SnapshotError::Missing) => missing(),
        Err(SnapshotError::Unusable(reason)) => Arc::new(WorkspaceMapping::new(
            MappingState::Unusable,
            BTreeMap::new(),
            Some(reason),
        )),
    }
}

fn load_mapping(root: &Path) -> Result<Arc<WorkspaceMapping>, SnapshotError> {
    let Captured { key, db, wal } = platform::capture(root)?;
    let mut hash = Sha256::new();
    hash_bytes(&mut hash, &db);
    hash_bytes(&mut hash, &wal);
    let digest: [u8; 32] = hash.finalize().into();
    if let Ok(cache) = CACHE.lock()
        && let Some(cached) = cache.get(&key).filter(|entry| entry.digest == digest)
    {
        return Ok(Arc::clone(&cached.mapping));
    }

    let mut image = replay_wal(db, &wal)?;
    // Rollback format in the copy prevents SQLite from opening a WAL sidecar.
    image[18..20].copy_from_slice(&[1, 1]);
    let by_session = read_workspace_columns(&image)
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

#[cfg(windows)]
mod platform {
    use super::{Captured, DB_NAME, MAX_BYTES, SnapshotError};
    use std::fs::{File, OpenOptions};
    use std::io::{self, Read};
    use std::os::windows::fs::{MetadataExt, OpenOptionsExt};
    use std::path::{Path, PathBuf};

    const FILE_SHARE_READ: u32 = 1;
    const FILE_ATTRIBUTE_REPARSE_POINT: u32 = 0x400;
    const FILE_FLAG_OPEN_REPARSE_POINT: u32 = 0x0020_0000;
    const OPEN_ERROR: SnapshotError =
        SnapshotError::Unusable("Antigravity CLI 工作区索引被占用或无法取得只读保护");
    const READ_ERROR: SnapshotError = SnapshotError::Unusable("Antigravity CLI 工作区索引读取失败");
    const LIMIT_ERROR: SnapshotError =
        SnapshotError::Unusable("Antigravity CLI 工作区索引与 WAL 超过 64 MiB 读取上限");

    fn protected_file(path: &Path) -> io::Result<File> {
        let file = OpenOptions::new()
            .read(true)
            .share_mode(FILE_SHARE_READ)
            .custom_flags(FILE_FLAG_OPEN_REPARSE_POINT)
            .open(path)?;
        let metadata = file.metadata()?;
        if !metadata.is_file() || metadata.file_attributes() & FILE_ATTRIBUTE_REPARSE_POINT != 0 {
            return Err(io::Error::new(
                io::ErrorKind::InvalidData,
                "workspace snapshot member is not a regular file",
            ));
        }
        Ok(file)
    }

    fn optional_file(path: &Path) -> Result<Option<File>, SnapshotError> {
        match protected_file(path) {
            Ok(file) => Ok(Some(file)),
            Err(err) if err.kind() == io::ErrorKind::NotFound => Ok(None),
            Err(_) => Err(OPEN_ERROR),
        }
    }

    fn empty_journal(path: &Path) -> Result<Option<File>, SnapshotError> {
        let journal = optional_file(path)?;
        if let Some(file) = &journal
            && file.metadata().map_err(|_| READ_ERROR)?.len() != 0
        {
            return Err(SnapshotError::Unusable(
                "Antigravity CLI 工作区索引存在未清理的回滚日志",
            ));
        }
        Ok(journal)
    }

    fn missing_or_unusable(err: io::Error) -> SnapshotError {
        if err.kind() == io::ErrorKind::NotFound {
            SnapshotError::Missing
        } else {
            OPEN_ERROR
        }
    }

    fn file_len(file: &File) -> Result<usize, SnapshotError> {
        usize::try_from(file.metadata().map_err(|_| READ_ERROR)?.len()).map_err(|_| LIMIT_ERROR)
    }

    fn read_exact_image(file: &File, expected: usize) -> Result<Vec<u8>, SnapshotError> {
        let mut data = Vec::with_capacity(expected);
        file.take(expected as u64)
            .read_to_end(&mut data)
            .map_err(|_| READ_ERROR)?;
        if data.len() != expected {
            return Err(READ_ERROR);
        }
        Ok(data)
    }

    pub(super) fn capture(root: &Path) -> Result<Captured, SnapshotError> {
        let dir = root.canonicalize().map_err(missing_or_unusable)?;
        let db_path = dir.join(DB_NAME);
        let journal_path = dir.join("conversation_summaries.db-journal");
        let wal_path = dir.join("conversation_summaries.db-wal");

        let db_file = protected_file(&db_path).map_err(missing_or_unusable)?;
        let journal = empty_journal(&journal_path)?;
        let wal_file = optional_file(&wal_path)?;
        let journal = if wal_file.is_none() && journal.is_none() {
            empty_journal(&journal_path)?
        } else {
            journal
        };

        let db_len = file_len(&db_file)?;
        let wal_len = wal_file.as_ref().map(file_len).transpose()?.unwrap_or(0);
        if db_len.checked_add(wal_len).is_none_or(|n| n > MAX_BYTES) {
            return Err(LIMIT_ERROR);
        }
        let db = read_exact_image(&db_file, db_len)?;
        let wal = wal_file
            .as_ref()
            .map(|file| read_exact_image(file, wal_len))
            .transpose()?
            .unwrap_or_default();

        // Release all sharing guards before hashing, replay or opening SQLite.
        drop((wal_file, journal, db_file));
        let key = if let Some(s) = db_path.to_str() {
            PathBuf::from(s.to_lowercase())
        } else {
            let mut path = db_path.into_os_string();
            path.make_ascii_lowercase();
            PathBuf::from(path)
        };
        Ok(Captured { key, db, wal })
    }
}

#[cfg(not(windows))]
mod platform {
    use super::{Captured, DB_NAME, SnapshotError};
    use std::io::ErrorKind;
    use std::path::Path;

    pub(super) fn capture(root: &Path) -> Result<Captured, SnapshotError> {
        // Metadata can distinguish absence, but no bytes may be read here:
        // there is no equivalent mandatory write/delete exclusion.
        if let Err(err) = root.join(DB_NAME).symlink_metadata()
            && err.kind() == ErrorKind::NotFound
        {
            return Err(SnapshotError::Missing);
        }
        Err(SnapshotError::Unusable(
            "当前平台无法取得 Antigravity CLI 工作区索引的只读保护",
        ))
    }
}

fn db_page_size(bytes: &[u8]) -> Option<usize> {
    if bytes.len() < 100 || !bytes.starts_with(SQLITE_FORMAT) {
        return None;
    }
    let raw = u16::from_be_bytes([bytes[16], bytes[17]]);
    let size = if raw == 1 { 65536 } else { usize::from(raw) };
    (size >= 512
        && size.is_power_of_two()
        && bytes.len().is_multiple_of(size)
        && matches!(bytes[18], 1 | 2)
        && matches!(bytes[19], 1 | 2))
    .then_some(size)
}

fn be_u32(bytes: &[u8], offset: usize) -> u32 {
    u32::from_be_bytes(bytes[offset..offset + 4].try_into().expect("fixed field"))
}

/// SQLite file format §4.1–4.5: checksum words are endian-selected by magic,
/// but their serialized values and page-number/commit fields are always BE.
/// https://www.sqlite.org/fileformat2.html
fn checksum(data: &[u8], [mut a, mut b]: [u32; 2], big_endian: bool) -> [u32; 2] {
    let word: fn([u8; 4]) -> u32 = if big_endian {
        u32::from_be_bytes
    } else {
        u32::from_le_bytes
    };
    debug_assert!(data.len().is_multiple_of(8));
    for chunk in data.as_chunks::<8>().0 {
        a = a
            .wrapping_add(word(chunk[..4].try_into().expect("fixed word")))
            .wrapping_add(b);
        b = b
            .wrapping_add(word(chunk[4..].try_into().expect("fixed word")))
            .wrapping_add(a);
    }
    [a, b]
}

fn replay_wal(mut db: Vec<u8>, wal: &[u8]) -> Result<Vec<u8>, SnapshotError> {
    const BAD_DB: SnapshotError =
        SnapshotError::Unusable("Antigravity CLI 工作区索引主库页格式无效");
    const BAD_WAL: SnapshotError =
        SnapshotError::Unusable("Antigravity CLI 工作区索引 WAL 格式或校验和无效");
    const OVER_LIMIT: SnapshotError =
        SnapshotError::Unusable("Antigravity CLI 工作区索引回放后的映像超过 64 MiB");

    let page_size = db_page_size(&db).ok_or(BAD_DB)?;
    // An interrupted header cannot contain any committed frame. A complete
    // header must still be checked even when the WAL has no frames.
    if wal.len() < WAL_HEADER {
        return Ok(db);
    }
    let big_endian = match be_u32(wal, 0) {
        0x377f_0682 => false,
        0x377f_0683 => true,
        _ => return Err(BAD_WAL),
    };
    if be_u32(wal, 4) != 3_007_000 || be_u32(wal, 8) as usize != page_size {
        return Err(BAD_WAL);
    }
    let mut sum = checksum(&wal[..24], [0, 0], big_endian);
    if sum != [be_u32(wal, 24), be_u32(wal, 28)] {
        return Err(BAD_WAL);
    }
    let salt = &wal[16..24];
    let frames = wal[WAL_HEADER..].chunks_exact(FRAME_HEADER + page_size);
    let mut latest_commit = None;
    for (index, frame) in frames.clone().enumerate() {
        if &frame[8..16] != salt {
            // A WAL reset can leave a previous generation at the end.
            break;
        }
        if be_u32(frame, 0) == 0 {
            return Err(BAD_WAL);
        }
        sum = checksum(&frame[..8], sum, big_endian);
        sum = checksum(&frame[FRAME_HEADER..], sum, big_endian);
        if sum != [be_u32(frame, 16), be_u32(frame, 20)] {
            // A complete but corrupt current-generation frame is not a
            // legitimate uncommitted suffix. Never return stale main pages.
            return Err(BAD_WAL);
        }
        let pages = be_u32(frame, 4) as usize;
        if pages != 0 {
            let len = pages
                .checked_mul(page_size)
                .filter(|&n| n <= MAX_BYTES)
                .ok_or(OVER_LIMIT)?;
            latest_commit = Some((index + 1, len));
        }
    }

    // Only replay frames leading to a complete commit. Ignore both valid
    // uncommitted frames after it and a short final frame.
    if let Some((count, len)) = latest_commit {
        db.resize(len, 0);
        for frame in frames.take(count) {
            let page = be_u32(frame, 0) as usize;
            if page <= len / page_size {
                let offset = (page - 1) * page_size;
                db[offset..offset + page_size].copy_from_slice(&frame[FRAME_HEADER..]);
            }
        }
        if db_page_size(&db) != Some(page_size) {
            return Err(BAD_DB);
        }
    }
    Ok(db)
}

fn read_workspace_columns(image: &[u8]) -> rusqlite::Result<BTreeMap<String, String>> {
    let mut conn = Connection::open_in_memory()?;
    conn.set_db_config(DbConfig::SQLITE_DBCONFIG_TRUSTED_SCHEMA, false)?;
    conn.set_db_config(DbConfig::SQLITE_DBCONFIG_ENABLE_VIEW, false)?;
    conn.pragma_update(None, "temp_store", "MEMORY")?;
    conn.deserialize_read_exact(MAIN_DB, image, image.len(), true)?;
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
