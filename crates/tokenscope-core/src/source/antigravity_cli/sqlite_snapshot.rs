//! Protected capture for fixed Antigravity SQLite projections. The source
//! files are only opened with read-only OS handles; SQLite never sees paths.

use std::path::{Path, PathBuf};

use rusqlite::{Connection, MAIN_DB, config::DbConfig};
use sha2::{Digest, Sha256};

const MAX_BYTES: usize = 64 * 1024 * 1024;
const WAL_HEADER: usize = 32;
const FRAME_HEADER: usize = 24;
const SQLITE_FORMAT: &[u8; 16] = b"SQLite format 3\0";

#[cfg(all(test, windows))]
pub(super) use platform::before_next_sharing_probe;

#[derive(Clone, Copy, Debug)]
pub(super) enum SnapshotError {
    Missing,
    #[cfg(windows)]
    SharingViolation,
    Unusable(&'static str),
}

/// Metrics for one capture. The peak covers the explicitly owned raw/image
/// buffers and the deserialize copy, not SQLite engine/cache allocations.
#[derive(Clone, Copy, Debug, Default)]
pub(crate) struct SnapshotStats {
    pub(crate) attempted: usize,
    pub(crate) opened: usize,
    pub(crate) bytes_read: usize,
    pub(crate) peak_bytes: usize,
}

pub(super) struct Captured {
    pub(super) key: PathBuf,
    db: Vec<u8>,
    wal: Vec<u8>,
}

pub(super) fn capture(
    dir: &Path,
    filename: &str,
    profile: Option<&Path>,
    stats: &mut SnapshotStats,
) -> Result<Captured, SnapshotError> {
    platform::capture(dir, filename, profile, stats)
}

pub(super) fn hash_bytes(hash: &mut Sha256, bytes: &[u8]) {
    hash.update((bytes.len() as u64).to_be_bytes());
    hash.update(bytes);
}

impl Captured {
    pub(super) fn digest(&self) -> [u8; 32] {
        let mut hash = Sha256::new();
        hash_bytes(&mut hash, &self.db);
        hash_bytes(&mut hash, &self.wal);
        hash.finalize().into()
    }

    pub(super) fn readonly_sql(
        self,
        stats: &mut SnapshotStats,
    ) -> Result<Connection, SnapshotError> {
        let old_capacity = self.db.capacity();
        let image = replay_wal(self.db, &self.wal)?;
        let grown = if image.capacity() > old_capacity {
            old_capacity
        } else {
            0
        };
        stats.peak_bytes = stats
            .peak_bytes
            .max(self.wal.capacity() + image.capacity() + grown);
        drop(self.wal);
        let mut image = image;
        // Rollback format in the temporary copy prevents opening a WAL sidecar.
        image[18..20].copy_from_slice(&[1, 1]);
        stats.peak_bytes = stats.peak_bytes.max(image.capacity() + image.len());
        readonly_connection(&image)
            .map_err(|_| SnapshotError::Unusable("Antigravity CLI SQLite snapshot is unusable"))
    }
}

fn readonly_connection(image: &[u8]) -> rusqlite::Result<Connection> {
    let mut conn = Connection::open_in_memory()?;
    conn.set_db_config(DbConfig::SQLITE_DBCONFIG_TRUSTED_SCHEMA, false)?;
    conn.set_db_config(DbConfig::SQLITE_DBCONFIG_ENABLE_VIEW, false)?;
    conn.pragma_update(None, "temp_store", "MEMORY")?;
    conn.deserialize_read_exact(MAIN_DB, image, image.len(), true)?;
    Ok(conn)
}

#[cfg(windows)]
mod platform {
    use super::{Captured, MAX_BYTES, SnapshotError, SnapshotStats};
    use std::fs::{File, OpenOptions};
    use std::io::{self, Read};
    use std::os::windows::fs::{MetadataExt, OpenOptionsExt};
    use std::path::{Path, PathBuf};

    const FILE_SHARE_READ: u32 = 1;
    const FILE_SHARE_WRITE: u32 = 2;
    const FILE_SHARE_DELETE: u32 = 4;
    const FILE_ATTRIBUTE_REPARSE_POINT: u32 = 0x400;
    const FILE_FLAG_OPEN_REPARSE_POINT: u32 = 0x0020_0000;
    const FILE_FLAG_BACKUP_SEMANTICS: u32 = 0x0200_0000;
    const ERROR_SHARING_VIOLATION: i32 = 32;
    const OPEN_ERROR: SnapshotError =
        SnapshotError::Unusable("Antigravity CLI 工作区索引无法取得只读保护");
    const NOT_INDEPENDENT: SnapshotError = SnapshotError::Unusable(
        "Antigravity CLI 工作区索引或边车不是独立常规文件，已跳过项目归属更新",
    );
    const READ_ERROR: SnapshotError = SnapshotError::Unusable("Antigravity CLI 工作区索引读取失败");
    const LIMIT_ERROR: SnapshotError =
        SnapshotError::Unusable("Antigravity CLI 工作区索引与 WAL 超过 64 MiB 读取上限");

    #[cfg(test)]
    type SharingProbeHook = Box<dyn FnOnce(&Path)>;

    #[cfg(test)]
    thread_local! {
        static BEFORE_SHARING_PROBE: std::cell::RefCell<Option<SharingProbeHook>> =
            const { std::cell::RefCell::new(None) };
    }

    #[cfg(test)]
    pub(in crate::source::antigravity_cli) fn before_next_sharing_probe(
        hook: impl FnOnce(&Path) + 'static,
    ) {
        assert!(BEFORE_SHARING_PROBE.with(|slot| slot.replace(Some(Box::new(hook))).is_none()));
    }

    fn open_readonly(path: &Path, retry_sharing: bool) -> Result<File, SnapshotError> {
        let result = OpenOptions::new()
            .read(true)
            .share_mode(FILE_SHARE_READ)
            .custom_flags(FILE_FLAG_OPEN_REPARSE_POINT)
            .open(path)
            .map_err(file_open_error);
        match result {
            Err(SnapshotError::SharingViolation) if retry_sharing => {
                #[cfg(test)]
                if let Some(hook) = BEFORE_SHARING_PROBE.with(|slot| slot.take()) {
                    hook(path);
                }
                // Access mode 0 allows querying attributes even with a live
                // writer. This handle never reads bytes and does not follow
                // reparses. The next protected open revalidates its own file.
                let attributes = OpenOptions::new()
                    .access_mode(0)
                    .share_mode(FILE_SHARE_READ | FILE_SHARE_WRITE | FILE_SHARE_DELETE)
                    .custom_flags(FILE_FLAG_OPEN_REPARSE_POINT | FILE_FLAG_BACKUP_SEMANTICS)
                    .open(path)
                    .and_then(|file| regular_member_links(&file));
                Err(sharing_probe_result(attributes))
            }
            other => other,
        }
    }

    fn file_open_error(err: io::Error) -> SnapshotError {
        if err.raw_os_error() == Some(ERROR_SHARING_VIOLATION) {
            SnapshotError::SharingViolation
        } else {
            missing_or_unusable(err)
        }
    }

    #[test]
    fn only_win32_sharing_violation_is_a_retryable_open_error() {
        assert!(matches!(
            file_open_error(io::Error::from_raw_os_error(32)),
            SnapshotError::SharingViolation
        ));
        for code in [5, 33] {
            assert!(matches!(
                file_open_error(io::Error::from_raw_os_error(code)),
                SnapshotError::Unusable(_)
            ));
        }
        assert!(matches!(
            file_open_error(io::ErrorKind::PermissionDenied.into()),
            SnapshotError::Unusable(_)
        ));
        assert!(matches!(
            file_open_error(io::Error::from_raw_os_error(2)),
            SnapshotError::Missing
        ));
    }

    fn sharing_probe_result(probe: io::Result<Option<u32>>) -> SnapshotError {
        match probe {
            // An unlinked member or disappeared path can follow a real
            // sharing violation. Only retry the protected open, never read
            // bytes from this probe or proceed with a partial snapshot.
            Ok(Some(0 | 1)) => SnapshotError::SharingViolation,
            Err(err) if err.kind() == io::ErrorKind::NotFound => SnapshotError::SharingViolation,
            Ok(_) => NOT_INDEPENDENT,
            Err(_) => OPEN_ERROR,
        }
    }

    fn regular_member_links(file: &File) -> io::Result<Option<u32>> {
        let metadata = file.metadata()?;
        if !metadata.is_file() || metadata.file_attributes() & FILE_ATTRIBUTE_REPARSE_POINT != 0 {
            return Ok(None);
        }
        link_count(file).map(Some)
    }

    fn require_regular(file: &File) -> Result<(), SnapshotError> {
        match regular_member_links(file).map_err(|_| OPEN_ERROR)? {
            Some(1) => Ok(()),
            _ => Err(NOT_INDEPENDENT),
        }
    }

    #[test]
    fn sharing_probe_distinguishes_unlinked_members_from_hard_links_and_other_errors() {
        for probe in [
            Ok(Some(0)),
            Ok(Some(1)),
            Err(io::ErrorKind::NotFound.into()),
        ] {
            assert!(matches!(
                sharing_probe_result(probe),
                SnapshotError::SharingViolation
            ));
        }
        for probe in [Ok(Some(2)), Ok(None)] {
            assert!(matches!(
                sharing_probe_result(probe),
                SnapshotError::Unusable(reason) if reason.contains("不是独立常规文件")
            ));
        }
        for code in [5, 32, 33] {
            assert!(matches!(
                sharing_probe_result(Err(io::Error::from_raw_os_error(code))),
                SnapshotError::Unusable("Antigravity CLI 工作区索引无法取得只读保护")
            ));
        }
    }

    fn link_count(file: &File) -> io::Result<u32> {
        use std::os::windows::io::AsRawHandle;

        #[repr(C)]
        struct FileInformation {
            attributes: u32,
            creation: [u32; 2],
            access: [u32; 2],
            write: [u32; 2],
            volume_serial: u32,
            size_high: u32,
            size_low: u32,
            links: u32,
            index_high: u32,
            index_low: u32,
        }
        #[link(name = "kernel32")]
        unsafe extern "system" {
            fn GetFileInformationByHandle(
                file: *mut std::ffi::c_void,
                information: *mut FileInformation,
            ) -> i32;
        }
        let mut info = std::mem::MaybeUninit::uninit();
        // Win32 initializes BY_HANDLE_FILE_INFORMATION on success. The
        // borrowed File keeps its handle live until the call returns.
        if unsafe { GetFileInformationByHandle(file.as_raw_handle(), info.as_mut_ptr()) } == 0 {
            return Err(io::Error::last_os_error());
        }
        Ok(unsafe { info.assume_init() }.links)
    }

    fn optional_file(path: &Path, retry_sharing: bool) -> Result<Option<File>, SnapshotError> {
        match open_readonly(path, retry_sharing) {
            Ok(file) => {
                require_regular(&file)?;
                Ok(Some(file))
            }
            Err(SnapshotError::Missing) => Ok(None),
            Err(err) => Err(err),
        }
    }

    fn empty_journal(path: &Path, retry_sharing: bool) -> Result<Option<File>, SnapshotError> {
        let journal = optional_file(path, retry_sharing)?;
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

    fn read_exact_image(
        file: &File,
        expected: usize,
        stats: &mut SnapshotStats,
        retained: usize,
    ) -> Result<Vec<u8>, SnapshotError> {
        let mut data = Vec::with_capacity(expected);
        let result = file.take(expected as u64).read_to_end(&mut data);
        stats.bytes_read += data.len();
        stats.peak_bytes = stats.peak_bytes.max(retained + data.capacity());
        result.map_err(|_| READ_ERROR)?;
        if data.len() != expected {
            return Err(READ_ERROR);
        }
        Ok(data)
    }

    pub(super) fn capture(
        root: &Path,
        filename: &str,
        parent: Option<&Path>,
        stats: &mut SnapshotStats,
    ) -> Result<Captured, SnapshotError> {
        // Native databases have a separately authorized, normalized profile
        // parent. Keep the non-reparse conversations directory open without
        // delete sharing while verifying its identity and copying its files.
        let dir_guard = if parent.is_some() {
            let handle = OpenOptions::new()
                .read(true)
                .share_mode(FILE_SHARE_READ)
                .custom_flags(FILE_FLAG_OPEN_REPARSE_POINT | FILE_FLAG_BACKUP_SEMANTICS)
                .open(root)
                .map_err(missing_or_unusable)?;
            let m = handle.metadata().map_err(|_| OPEN_ERROR)?;
            if !m.is_dir() || m.file_attributes() & FILE_ATTRIBUTE_REPARSE_POINT != 0 {
                return Err(OPEN_ERROR);
            }
            Some(handle)
        } else {
            None
        };
        let dir = root.canonicalize().map_err(missing_or_unusable)?;
        if let Some(parent) = parent
            && (crate::report::strip_verbatim(dir.clone()).parent() != Some(parent)
                || !dir
                    .file_name()
                    .is_some_and(|name| name.eq_ignore_ascii_case("conversations")))
        {
            return Err(OPEN_ERROR);
        }
        let db_path = dir.join(filename);
        let journal_path = dir.join(format!("{filename}-journal"));
        let wal_path = dir.join(format!("{filename}-wal"));

        stats.attempted += 1;
        // Early errors drop every guard already opened, including the main
        // file when a sidecar is busy. Callers only back off after we return.
        let retry_sharing = parent.is_none();
        let db_file = open_readonly(&db_path, retry_sharing)?;
        stats.opened += 1;
        require_regular(&db_file)?;
        let journal = empty_journal(&journal_path, retry_sharing)?;
        let wal_file = optional_file(&wal_path, retry_sharing)?;
        let journal = if wal_file.is_none() && journal.is_none() {
            empty_journal(&journal_path, retry_sharing)?
        } else {
            journal
        };

        let db_len = file_len(&db_file)?;
        let wal_len = wal_file.as_ref().map(file_len).transpose()?.unwrap_or(0);
        if db_len.checked_add(wal_len).is_none_or(|n| n > MAX_BYTES) {
            return Err(LIMIT_ERROR);
        }
        let db = read_exact_image(&db_file, db_len, stats, 0)?;
        let wal = wal_file
            .as_ref()
            .map(|file| read_exact_image(file, wal_len, stats, db.capacity()))
            .transpose()?
            .unwrap_or_default();

        // Release all sharing guards before hashing, replay or opening SQLite.
        drop((wal_file, journal, db_file, dir_guard));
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
    use super::{Captured, SnapshotError, SnapshotStats};
    use std::io::ErrorKind;
    use std::path::Path;

    pub(super) fn capture(
        root: &Path,
        filename: &str,
        _parent: Option<&Path>,
        _stats: &mut SnapshotStats,
    ) -> Result<Captured, SnapshotError> {
        // Metadata can distinguish absence, but no bytes may be read here:
        // there is no equivalent mandatory write/delete exclusion.
        if let Err(err) = root.join(filename).symlink_metadata()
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

pub(super) fn replay_wal(mut db: Vec<u8>, wal: &[u8]) -> Result<Vec<u8>, SnapshotError> {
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
