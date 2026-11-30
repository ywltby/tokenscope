use super::super::sqlite_snapshot::{before_next_sharing_probe, replay_wal};
use super::*;
use rusqlite::config::DbConfig;
use rusqlite::{Connection, MAIN_DB, params};
use std::collections::BTreeMap;
use std::fs::{self, FileTimes};
use std::os::windows::fs::OpenOptionsExt;
use std::path::{Path, PathBuf};
use std::sync::Arc;
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::mpsc;
use std::time::{Duration, SystemTime};

const DB: &str = "conversation_summaries.db";
const WAL: &str = "conversation_summaries.db-wal";
const SHM: &str = "conversation_summaries.db-shm";
const JOURNAL: &str = "conversation_summaries.db-journal";
const PAGE: usize = 512;
const LIMIT: usize = 64 * 1024 * 1024;

fn case(name: &str) -> PathBuf {
    static NEXT: AtomicUsize = AtomicUsize::new(0);
    let path = std::env::temp_dir().join(format!(
        "agy-ws-{}-{}-{name}",
        std::process::id(),
        NEXT.fetch_add(1, Ordering::Relaxed)
    ));
    fs::create_dir_all(&path).unwrap();
    path
}

fn db_at(root: &Path, uri: &str) -> Connection {
    fs::create_dir_all(root).unwrap();
    let conn = Connection::open(root.join(DB)).unwrap();
    conn.execute_batch(
        "PRAGMA page_size=512; CREATE TABLE conversation_summaries(
            conversation_id TEXT PRIMARY KEY,
            workspace_uris TEXT,
            title TEXT,
            last_modified_time INTEGER
        );",
    )
    .unwrap();
    conn.execute(
        "INSERT INTO conversation_summaries VALUES ('session', ?1, 'label A', 1)",
        [serde_json::json!([uri]).to_string()],
    )
    .unwrap();
    conn
}

fn set_project(conn: &Connection, uri: &str) {
    conn.execute(
        "UPDATE conversation_summaries SET workspace_uris=?1 WHERE conversation_id='session'",
        [serde_json::json!([uri]).to_string()],
    )
    .unwrap();
}

fn source_state(root: &Path) -> BTreeMap<String, (u64, SystemTime, Vec<u8>)> {
    fs::read_dir(root)
        .unwrap()
        .map(|f| {
            let f = f.unwrap();
            let name = f.file_name().into_string().unwrap();
            let metadata = f.metadata().unwrap();
            // An active SQLite connection owns a range lock inside -shm on Windows.
            // The loader doesn't open -shm; compare its presence, size and mtime.
            let bytes = if name == SHM {
                Vec::new()
            } else {
                fs::read(f.path()).unwrap()
            };
            (name, (metadata.len(), metadata.modified().unwrap(), bytes))
        })
        .collect()
}

fn measured_load(
    mut attempt: impl FnMut() -> Result<Arc<WorkspaceMapping>, SnapshotError>,
) -> (Arc<WorkspaceMapping>, usize, Vec<Duration>) {
    let mut attempts = 0;
    let mut delays = Vec::new();
    let result = load_mapping_with(
        || {
            attempts += 1;
            attempt()
        },
        |delay| delays.push(delay),
    );
    (result, attempts, delays)
}

fn no_retry(
    attempt: impl FnMut() -> Result<Arc<WorkspaceMapping>, SnapshotError>,
) -> Arc<WorkspaceMapping> {
    let (mapping, attempts, delays) = measured_load(attempt);
    assert_eq!(attempts, 1);
    assert!(delays.is_empty());
    mapping
}

#[cfg(feature = "acceptance")]
#[test]
fn source_path_guard_blocks_snapshot_discovery_and_direct_parse() {
    let base = case("acceptance-source-read-guard");
    let inside = base.join("isolated");
    let outside = base.join("outside");
    for (root, uri) in [
        (&inside, "file:///C:/synthetic-allowed"),
        (&outside, "file:///C:/synthetic-must-not-be-read"),
    ] {
        let transcript = acceptance_test_transcript(root);
        fs::create_dir_all(transcript.parent().unwrap()).unwrap();
        fs::write(
            transcript,
            br#"{"type":"PLANNER_RESPONSE","source":"MODEL","status":"DONE","step_index":1,"created_at":"2026-11-28T00:00:00Z","model":"synthetic","input_tokens":10}
"#,
        )
        .unwrap();
        drop(db_at(root, uri));
    }
    let outside_evidence = || {
        let members = [outside.join(DB), acceptance_test_transcript(&outside)];
        let facts = members.map(|path| {
            (
                fs::read(&path).unwrap(),
                path.metadata().unwrap().modified().unwrap(),
            )
        });
        assert!(!outside.join(SHM).exists());
        assert!(!outside.join(WAL).exists());
        assert!(!outside.join(JOURNAL).exists());
        facts
    };
    let before = outside_evidence();
    let output = std::process::Command::new(std::env::current_exe().unwrap())
        .args(["--exact", "--ignored", "--nocapture"])
        .arg(
            concat!(
                module_path!(),
                "::child_source_path_guard_blocks_snapshot_discovery_and_direct_parse"
            )
            .split_once("::")
            .unwrap()
            .1,
        )
        .env("TOKENSCOPE_TEST_AGY_READ_GUARD_BASE", &base)
        .env_remove("TOKENSCOPE_ACCEPTANCE_PRICING_BASE")
        .env_remove("TOKENSCOPE_ACCEPTANCE_OPENER")
        .output()
        .unwrap();
    assert!(
        output.status.success(),
        "{}\n{}",
        String::from_utf8_lossy(&output.stdout),
        String::from_utf8_lossy(&output.stderr)
    );
    assert!(String::from_utf8_lossy(&output.stdout).contains("1 passed"));
    assert_eq!(before, outside_evidence());
    let trace = fs::read_to_string(inside.join("acceptance-trace.jsonl")).unwrap();
    let reads: Vec<_> = trace
        .lines()
        .map(|line| serde_json::from_str::<serde_json::Value>(line).unwrap())
        .filter(|record| record["event"] == "source_root_read")
        .collect();
    // Once for each initial source request, not again for discovery/parse/hash when
    // the root has not changed or was already rejected.
    assert_eq!(reads.len(), 2);
    assert!(
        reads
            .iter()
            .all(|record| record["agent"] == "antigravity-cli")
    );
}

#[cfg(feature = "acceptance")]
fn acceptance_test_transcript(root: &Path) -> PathBuf {
    root.join("brain/session/.system_generated/logs/transcript.jsonl")
}

#[cfg(feature = "acceptance")]
#[test]
#[ignore = "spawned by the parent test in its own acceptance runtime"]
fn child_source_path_guard_blocks_snapshot_discovery_and_direct_parse() {
    use super::super::{AntigravityCliSource, load_workspace};
    use crate::source::Source;

    let base = PathBuf::from(std::env::var_os("TOKENSCOPE_TEST_AGY_READ_GUARD_BASE").unwrap());
    let inside = base.join("isolated");
    let outside = base.join("outside");
    crate::acceptance::bootstrap_with(Some(inside.to_str().unwrap().to_owned())).unwrap();
    let blocked = load_workspace(&outside);
    assert!(
        blocked.project("session").is_none(),
        "a denied source must not expose a project from its workspace DB"
    );
    let source = AntigravityCliSource::with_mapping(outside.clone(), blocked);
    let (paths, warnings) = source.discover_with_errors();
    assert!(paths.is_empty());
    assert_eq!(warnings.len(), 1);
    assert!(!warnings[0].contains("synthetic-must-not-be-read"));
    assert!(!warnings[0].contains(&*outside.to_string_lossy()));
    let outside_transcript = acceptance_test_transcript(&outside);
    assert_eq!(
        source.content_fingerprint(&outside_transcript),
        None,
        "a denied source must not read transcript bytes to compute a fingerprint"
    );
    let parsed = source.parse_file(&outside_transcript);
    assert_eq!(parsed.stats.io_errors, 1);
    assert!(parsed.events.is_empty());
    assert!(parsed.content_sha256.is_none());

    let source = AntigravityCliSource::new(inside.clone());
    let transcript = acceptance_test_transcript(&inside);
    assert_eq!(
        source.discover().as_slice(),
        std::slice::from_ref(&transcript)
    );
    let parsed = source.parse_file(&transcript);
    assert_eq!(parsed.events.len(), 1);
    assert_ne!(parsed.events[0].project, crate::model::UNKNOWN_PROJECT);
    assert_eq!(parsed.stats.io_errors, 0);
    let hash = source.content_fingerprint(&transcript).unwrap();
    assert_eq!(parsed.content_sha256.as_deref(), Some(hash.as_str()));
}

fn main_only_project(root: &Path) -> String {
    let mut main = fs::read(root.join(DB)).unwrap();
    assert_eq!(
        &main[18..20],
        &[2, 2],
        "fixture main header must be in WAL mode"
    );
    main[18..20].copy_from_slice(&[1, 1]);
    let mut conn = Connection::open_in_memory().unwrap();
    conn.deserialize_read_exact(MAIN_DB, main.as_slice(), main.len(), true)
        .unwrap();
    conn.query_row(
        "SELECT workspace_uris FROM conversation_summaries WHERE conversation_id='session'",
        [],
        |r| r.get(0),
    )
    .unwrap()
}

#[test]
fn replays_committed_wal_after_writer_exits_without_recreating_shm() {
    let case = case("committed");
    let root = case.join("source");
    drop(db_at(&root, "file:///C:/test/old"));
    let writer = Connection::open(root.join(DB)).unwrap();
    writer.pragma_update(None, "journal_mode", "WAL").unwrap();
    writer.pragma_update(None, "wal_autocheckpoint", 0).unwrap();
    writer
        .set_db_config(DbConfig::SQLITE_DBCONFIG_NO_CKPT_ON_CLOSE, true)
        .unwrap();
    set_project(&writer, "file:///C:/test/new");
    drop(writer);
    // Remove the synthetic fixture's shm from the source tree, keeping it under the
    // wrapper's temporary root to be recycled with the rest of the fixture.
    fs::rename(root.join(SHM), case.join("retired-shm")).unwrap();
    assert!(!root.join(SHM).exists());
    assert_eq!(main_only_project(&root), r#"["file:///C:/test/old"]"#);
    assert!(
        fs::read(root.join(WAL))
            .unwrap()
            .windows(b"file:///C:/test/new".len())
            .any(|w| { w == b"file:///C:/test/new" })
    );
    let before = source_state(&root);
    let mapping = load(&root);
    assert_eq!(mapping.state, MappingState::Loaded);
    assert_eq!(mapping.project("session"), Some("C:/test/new"));
    assert!(!root.join(SHM).exists());
    assert_eq!(source_state(&root), before);
}

#[test]
fn rollback_writer_with_uncommitted_pages_in_main_is_unusable() {
    let root = case("rollback-writer");
    drop(db_at(&root, "file:///C:/test/old"));
    let cached = load(&root);

    let before_write = fs::metadata(root.join(DB)).unwrap().len();
    let mut writer = Connection::open(root.join(DB)).unwrap();
    writer
        .execute_batch("PRAGMA cache_size=4; PRAGMA cache_spill=ON;")
        .unwrap();
    let txn = writer.transaction().unwrap();
    set_project(&txn, "file:///C:/test/uncommitted");
    {
        let mut ins = txn
            .prepare("INSERT INTO conversation_summaries VALUES (?1, '[]', ?2, 0)")
            .unwrap();
        let body = "x".repeat(512);
        for i in 0..1200 {
            ins.execute(params![format!("dirty-{i}"), body]).unwrap();
        }
    }
    assert!(
        fs::metadata(root.join(DB)).unwrap().len() > before_write,
        "fixture must force uncommitted dirty pages into the main file"
    );
    assert!(fs::metadata(root.join(JOURNAL)).unwrap().len() > 0);
    let before_read = source_state(&root);
    let unavailable = load(&root);
    assert_eq!(unavailable.state, MappingState::Unusable);
    assert_eq!(unavailable.project("session"), None);
    assert!(unavailable.diagnostic().is_some());
    assert_eq!(source_state(&root), before_read);
    assert_eq!(cached.project("session"), Some("C:/test/old"));
    txn.rollback().unwrap();
    drop(writer);
    assert_eq!(load(&root).project("session"), Some("C:/test/old"));
}

#[test]
fn live_wal_writer_is_unusable_and_not_cached_as_an_empty_mapping() {
    let root = case("wal-writer");
    drop(db_at(&root, "file:///C:/test/old"));
    let mut writer = Connection::open(root.join(DB)).unwrap();
    writer.pragma_update(None, "journal_mode", "WAL").unwrap();
    let txn = writer.transaction().unwrap();
    set_project(&txn, "file:///C:/test/still-uncommitted");
    assert!(root.join(WAL).exists());
    let before = source_state(&root);
    let unavailable = load(&root);
    assert_eq!(unavailable.state, MappingState::Unusable);
    assert_eq!(unavailable.project("session"), None);
    assert!(
        unavailable
            .diagnostic()
            .is_some_and(|reason| reason.contains("本次未能更新项目归属，用量已统计"))
    );
    assert_eq!(source_state(&root), before);
    txn.commit().unwrap();
    drop(writer);
    let recovered = load(&root);
    assert_eq!(recovered.state, MappingState::Loaded);
    assert_eq!(
        recovered.project("session"),
        Some("C:/test/still-uncommitted")
    );
    assert_ne!(unavailable.revision(), recovered.revision());
}

#[test]
fn workspace_load_recovers_after_a_short_main_file_sharing_conflict() {
    let root = case("short-sharing-conflict");
    drop(db_at(&root, "file:///C:/test/latest"));
    let before = source_state(&root);
    let writer = fs::OpenOptions::new()
        .write(true)
        .open(root.join(DB))
        .unwrap();
    assert_eq!(
        fs::OpenOptions::new()
            .read(true)
            .share_mode(1)
            .open(root.join(DB))
            .unwrap_err()
            .raw_os_error(),
        Some(32)
    );
    let release = std::thread::spawn(move || {
        std::thread::sleep(Duration::from_millis(30));
        drop(writer);
    });
    let recovered = load(&root);
    release.join().unwrap();
    assert_eq!(recovered.state, MappingState::Loaded);
    assert_eq!(recovered.project("session"), Some("C:/test/latest"));
    assert_eq!(recovered.diagnostic(), None);
    assert!(!root.join(SHM).exists());
    assert_eq!(source_state(&root), before);
}

#[test]
fn workspace_retries_only_twice_and_stops_as_soon_as_capture_succeeds() {
    let root = case("retry-schedule");
    drop(db_at(&root, "file:///C:/test/latest"));
    for (failures, expected_ms) in [(0, vec![]), (1, vec![50]), (2, vec![50, 150])] {
        let mut remaining = failures;
        let (mapping, attempts, delays) = measured_load(|| {
            if remaining == 0 {
                load_mapping_once(&root)
            } else {
                remaining -= 1;
                Err(SnapshotError::SharingViolation)
            }
        });
        assert_eq!(attempts, failures + 1);
        assert_eq!(
            delays,
            expected_ms
                .into_iter()
                .map(Duration::from_millis)
                .collect::<Vec<_>>()
        );
        assert_eq!(mapping.state, MappingState::Loaded);
        assert_eq!(mapping.diagnostic(), None);
    }
    let mut attempts = 0;
    let (mapping, count, delays) = measured_load(|| {
        attempts += 1;
        if attempts == 1 {
            Err(SnapshotError::SharingViolation)
        } else {
            Err(SnapshotError::Missing)
        }
    });
    assert_eq!(mapping.state, MappingState::Missing);
    assert_eq!(count, 2);
    assert_eq!(delays, [Duration::from_millis(50)]);
}

#[test]
fn persistent_sharing_violation_uses_all_attempts_without_caching_failure() {
    let root = case("persistent-conflict");
    drop(db_at(&root, "file:///C:/test/latest"));
    let before = source_state(&root);
    let writer = fs::OpenOptions::new()
        .write(true)
        .open(root.join(DB))
        .unwrap();
    let (mapping, attempts, delays) = measured_load(|| load_mapping_once(&root));
    assert_eq!(attempts, 3);
    assert_eq!(
        delays,
        [Duration::from_millis(50), Duration::from_millis(150)]
    );
    assert_eq!(mapping.state, MappingState::Unusable);
    assert_eq!(mapping.project("session"), None);
    assert_eq!(
        mapping.diagnostic(),
        Some("Antigravity CLI 工作区索引正被写入占用，本次未能更新项目归属，用量已统计")
    );
    drop(writer);
    let recovered = no_retry(|| load_mapping_once(&root));
    assert_eq!(recovered.state, MappingState::Loaded);
    assert_eq!(recovered.project("session"), Some("C:/test/latest"));
    assert_eq!(recovered.diagnostic(), None);
    assert_eq!(source_state(&root), before);
}

#[test]
fn sidecar_sharing_retry_releases_main_handle_before_waiting() {
    for sidecar in [WAL, JOURNAL] {
        let root = case("sidecar-retry");
        drop(db_at(&root, "file:///C:/test/latest"));
        fs::write(root.join(sidecar), []).unwrap();
        let before = source_state(&root);
        let busy_sidecar = fs::OpenOptions::new()
            .write(true)
            .open(root.join(sidecar))
            .unwrap();
        let main = root.join(DB);
        let (waiting, retry_started) = mpsc::channel();
        let (released, retry_ready) = mpsc::channel();
        let writer = std::thread::spawn(move || {
            retry_started.recv_timeout(Duration::from_secs(5)).unwrap();
            // This open returns Win32 32 if the failed capture kept its main
            // FILE_SHARE_READ guard while sleeping. Don't release the sidecar
            // until we've tried reopening the main file for writing.
            let main_writer = fs::OpenOptions::new().write(true).open(main);
            drop(busy_sidecar);
            released.send(main_writer.map(drop)).unwrap();
        });
        let mut attempts = 0;
        let mut delays = Vec::new();
        let mapping = load_mapping_with(
            || {
                attempts += 1;
                load_mapping_once(&root)
            },
            |delay| {
                delays.push(delay);
                waiting.send(()).unwrap();
                retry_ready
                    .recv_timeout(Duration::from_secs(5))
                    .unwrap()
                    .expect("main file must be writable during backoff");
            },
        );
        writer.join().unwrap();
        assert_eq!(attempts, 2);
        assert_eq!(delays, [Duration::from_millis(50)]);
        assert_eq!(mapping.state, MappingState::Loaded);
        assert_eq!(mapping.project("session"), Some("C:/test/latest"));
        assert_eq!(mapping.diagnostic(), None);
        assert!(!root.join(SHM).exists());
        assert_eq!(source_state(&root), before);
    }
}

#[test]
fn workspace_retries_when_member_disappears_after_sharing_violation() {
    for member in [JOURNAL, WAL, DB] {
        let root = case("sharing-then-missing");
        drop(db_at(&root, "file:///C:/test/latest"));
        let before = source_state(&root);
        let path = root.join(member);
        if member != DB {
            fs::write(&path, b"").unwrap();
        }
        let writer = fs::OpenOptions::new().write(true).open(&path).unwrap();
        let retired = case("retired-sqlite-member").join(member);
        before_next_sharing_probe(move |probe_path| {
            assert_eq!(probe_path.file_name().unwrap(), member);
            drop(writer);
            // Simulate SQLite removing the name between the two opens.
            fs::rename(probe_path, retired).unwrap();
        });
        let (mapping, attempts, delays) = measured_load(|| load_mapping_once(&root));
        assert_eq!(attempts, 2, "{member}");
        assert_eq!(delays, [Duration::from_millis(50)], "{member}");
        assert_eq!(mapping.diagnostic(), None, "{member}");
        if member == DB {
            assert_eq!(mapping.state, MappingState::Missing);
            assert_eq!(mapping.project("session"), None);
            assert!(source_state(&root).is_empty());
        } else {
            assert_eq!(mapping.state, MappingState::Loaded);
            assert_eq!(mapping.project("session"), Some("C:/test/latest"));
            assert_eq!(source_state(&root), before);
        }
    }
}

#[test]
fn workspace_rejects_hard_linked_members_without_waiting_even_when_busy() {
    for member in [DB, JOURNAL, WAL] {
        let root = case("hard-linked-workspace");
        let external = case("hard-link-target").join(member);
        drop(db_at(&root, "file:///C:/test/latest"));
        if member == DB {
            fs::rename(root.join(DB), &external).unwrap();
        } else {
            fs::write(&external, []).unwrap();
        }
        fs::hard_link(&external, root.join(member)).unwrap();
        let before = source_state(&root);
        let writer = fs::OpenOptions::new().write(true).open(&external).unwrap();
        let busy = measured_load(|| load_mapping_once(&root));
        drop(writer);
        let idle = measured_load(|| load_mapping_once(&root));
        for (mapping, attempts, delays) in [busy, idle] {
            assert_eq!(attempts, 1, "{member}");
            assert!(delays.is_empty(), "{member}: {delays:?}");
            assert_eq!(mapping.state, MappingState::Unusable, "{member}");
            assert_eq!(mapping.project("session"), None, "{member}");
            assert!(
                !mapping.diagnostic().unwrap().contains("正被写入占用"),
                "{member}"
            );
        }
        assert!(!root.join(SHM).exists());
        assert_eq!(source_state(&root), before);
    }
}

#[test]
fn workspace_does_not_retry_missing_or_invalid_snapshots() {
    let root = case("no-retry");
    let missing = no_retry(|| load_mapping_once(&root));
    assert_eq!(missing.state, MappingState::Missing);
    assert_eq!(missing.diagnostic(), None);

    let denied = no_retry(|| Err(SnapshotError::Unusable("permission denied")));
    assert_eq!(denied.state, MappingState::Unusable);

    fs::write(root.join(DB), b"invalid SQLite main file").unwrap();
    let invalid = no_retry(|| load_mapping_once(&root));
    assert_eq!(invalid.state, MappingState::Unusable);

    let root = case("bad-wal-no-retry");
    drop(db_at(&root, "file:///C:/test/old"));
    fs::write(root.join(WAL), [0; 32]).unwrap();
    let invalid_wal = no_retry(|| load_mapping_once(&root));
    assert_eq!(invalid_wal.state, MappingState::Unusable);
    assert!(!root.join(SHM).exists());

    let root = case("reparse-no-retry");
    let target = case("reparse-target");
    let junction = std::process::Command::new("cmd")
        .args(["/C", "mklink", "/J"])
        .arg(root.join(DB))
        .arg(&target)
        .output()
        .unwrap();
    assert!(junction.status.success(), "{:?}", junction.stderr);
    let rejected = no_retry(|| load_mapping_once(&root));
    assert_eq!(rejected.state, MappingState::Unusable);
    assert!(fs::read_dir(target).unwrap().next().is_none());
}

#[test]
fn nonempty_leftover_rollback_journal_is_not_recovered_or_read_through() {
    let root = case("leftover-journal");
    drop(db_at(&root, "file:///C:/test/old"));
    fs::write(root.join(JOURNAL), b"synthetic dirty journal").unwrap();
    let before = source_state(&root);
    let unavailable = no_retry(|| load_mapping_once(&root));
    assert_eq!(unavailable.state, MappingState::Unusable);
    assert_eq!(unavailable.project("session"), None);
    assert_eq!(source_state(&root), before);
    assert!(!root.join(SHM).exists());

    fs::write(root.join(JOURNAL), []).unwrap();
    let before = source_state(&root);
    assert_eq!(load(&root).project("session"), Some("C:/test/old"));
    assert_eq!(source_state(&root), before);
}

#[test]
fn byte_budget_includes_main_and_wal_together() {
    let root = case("budget");
    drop(db_at(&root, "file:///C:/test/old"));
    let main_len = fs::metadata(root.join(DB)).unwrap().len();
    let wal = fs::File::create(root.join(WAL)).unwrap();
    wal.set_len(LIMIT as u64 - main_len + 1).unwrap();
    drop(wal);
    let before = fs::metadata(root.join(WAL)).unwrap();
    let unavailable = no_retry(|| load_mapping_once(&root));
    assert_eq!(unavailable.state, MappingState::Unusable);
    assert_eq!(unavailable.project("session"), None);
    assert!(!root.join(SHM).exists());
    let after = fs::metadata(root.join(WAL)).unwrap();
    assert_eq!(before.len(), after.len());
    assert_eq!(before.modified().unwrap(), after.modified().unwrap());
}

#[test]
fn workspace_mapping_uses_first_normalizable_file_uri_and_only_two_columns() {
    let root = case("uri");
    let conn = db_at(&root, "file:///C:/test/ignored");
    conn.execute(
        "UPDATE conversation_summaries SET workspace_uris=?1",
        [r#"[null,"https://invalid.invalid/path","file:///C:/bad/../path","file:///c:/test/%E5%B7%A5%E4%BD%9C","file:///C:/later"]"#],
    ).unwrap();
    conn.execute_batch(
        "ALTER TABLE conversation_summaries DROP COLUMN title;
         ALTER TABLE conversation_summaries DROP COLUMN last_modified_time;
         INSERT INTO conversation_summaries VALUES ('bad-json', '{');
         INSERT INTO conversation_summaries VALUES ('bad-uri', '[\"relative\"]');
         INSERT INTO conversation_summaries VALUES ('empty', '[]');
         INSERT INTO conversation_summaries VALUES ('empty-sql', NULL);",
    )
    .unwrap();
    drop(conn);
    let mapping = load(&root);
    assert_eq!(mapping.state, MappingState::Loaded);
    assert_eq!(mapping.project("session"), Some("C:/test/工作"));
    for id in ["bad-json", "bad-uri", "empty", "empty-sql", "not-in-db"] {
        assert_eq!(mapping.project(id), None);
    }
}

#[test]
fn workspace_name_cannot_redirect_the_two_column_query_through_a_view() {
    let root = case("view");
    let conn = db_at(&root, "file:///C:/test/real");
    conn.execute_batch(
        "ALTER TABLE conversation_summaries RENAME TO original;
         CREATE VIEW conversation_summaries AS
         SELECT conversation_id, workspace_uris FROM original;",
    )
    .unwrap();
    drop(conn);
    let mapping = load(&root);
    assert_eq!(mapping.state, MappingState::Unusable);
    assert_eq!(mapping.project("session"), None);
}

fn reset_mtime(root: &Path, time: SystemTime) {
    let file = fs::OpenOptions::new()
        .write(true)
        .open(root.join(DB))
        .unwrap();
    file.set_times(FileTimes::new().set_modified(time)).unwrap();
}

#[test]
fn snapshot_cache_is_root_and_content_isolated_but_revision_tracks_projections() {
    let case = case("cache");
    let p = case.join("p");
    let q = case.join("q");
    let fresh = case.join("fresh");
    fs::create_dir(&fresh).unwrap();
    let missing = load(&fresh);
    assert_eq!(missing.state, MappingState::Missing);
    assert_eq!(missing.project("session"), None);

    let mtime = SystemTime::UNIX_EPOCH + Duration::from_secs(1_690_000_000);
    drop(db_at(&p, "file:///C:/test/P1"));
    drop(db_at(&q, "file:///C:/test/Q1"));
    reset_mtime(&p, mtime);
    reset_mtime(&q, mtime);
    let pm = fs::metadata(p.join(DB)).unwrap();
    let qm = fs::metadata(q.join(DB)).unwrap();
    assert_eq!(pm.len(), qm.len());
    assert_eq!(pm.modified().unwrap(), qm.modified().unwrap());

    let v1 = load(&p);
    let other = load(&q);
    assert_eq!(v1.project("session"), Some("C:/test/P1"));
    assert_eq!(other.project("session"), Some("C:/test/Q1"));
    assert!(!Arc::ptr_eq(&v1, &other));
    assert!(Arc::ptr_eq(&v1, &load(&p)));
    assert_ne!(v1.revision(), missing.revision());

    let conn = Connection::open(p.join(DB)).unwrap();
    conn.execute_batch("UPDATE conversation_summaries SET title='label B', last_modified_time=2;")
        .unwrap();
    drop(conn);
    reset_mtime(&p, mtime);
    let no_project_change = load(&p);
    assert!(!Arc::ptr_eq(&v1, &no_project_change));
    assert_eq!(v1.revision(), no_project_change.revision());
    assert_eq!(no_project_change.project("session"), Some("C:/test/P1"));

    let conn = Connection::open(p.join(DB)).unwrap();
    set_project(&conn, "file:///C:/test/P2");
    drop(conn);
    reset_mtime(&p, mtime);
    let pm2 = fs::metadata(p.join(DB)).unwrap();
    assert_eq!(pm.len(), pm2.len());
    assert_eq!(pm.modified().unwrap(), pm2.modified().unwrap());
    let v2 = load(&p);
    assert_ne!(v1.revision(), v2.revision());
    assert_eq!(v2.project("session"), Some("C:/test/P2"));
    assert_eq!(
        v1.project("session"),
        Some("C:/test/P1"),
        "old frozen mapping changed"
    );
    assert!(Arc::ptr_eq(&other, &load(&q)));
}

fn main_image() -> Vec<u8> {
    let mut db = vec![0; 2 * PAGE];
    db[..16].copy_from_slice(b"SQLite format 3\0");
    db[16..18].copy_from_slice(&(PAGE as u16).to_be_bytes());
    db[18..20].copy_from_slice(&[2, 2]);
    db[PAGE..2 * PAGE].fill(0x11);
    db
}

// Independent fixture checksum. Feed the reference sequence of all covered words
// to one fold, independently of the production streaming decoder.
fn fixture_sum(bytes: &[u8], big_endian: bool) -> [u8; 8] {
    let mut words = bytes.as_chunks::<4>().0.iter().map(|&w| {
        if big_endian {
            u32::from_be_bytes(w)
        } else {
            u32::from_le_bytes(w)
        }
    });
    assert_eq!(words.len() % 2, 0);
    let (mut a, mut b) = (0u32, 0u32);
    while let Some(x) = words.next() {
        a = a.wrapping_add(x).wrapping_add(b);
        b = b.wrapping_add(words.next().unwrap()).wrapping_add(a);
    }
    let mut out = [0; 8];
    out[..4].copy_from_slice(&a.to_be_bytes());
    out[4..].copy_from_slice(&b.to_be_bytes());
    out
}

struct FixtureWal {
    bytes: Vec<u8>,
    covered: Vec<u8>,
    big_endian: bool,
}

impl FixtureWal {
    fn new(big_endian: bool) -> Self {
        let mut bytes = Vec::new();
        for value in [
            if big_endian {
                0x377f0683u32
            } else {
                0x377f0682u32
            },
            3_007_000,
            PAGE as u32,
            0,
            0x1011_1213,
            0x2021_2223,
        ] {
            bytes.extend(value.to_be_bytes());
        }
        let covered = bytes.clone();
        bytes.extend(fixture_sum(&covered, big_endian));
        Self {
            bytes,
            covered,
            big_endian,
        }
    }

    fn frame(&mut self, page: u32, commit_pages: u32, fill: u8) {
        let mut header = Vec::new();
        header.extend(page.to_be_bytes());
        header.extend(commit_pages.to_be_bytes());
        self.covered.extend(&header);
        let body = vec![fill; PAGE];
        self.covered.extend(&body);
        header.extend_from_slice(&self.bytes[16..24]);
        header.extend(fixture_sum(&self.covered, self.big_endian));
        self.bytes.extend(header);
        self.bytes.extend(body);
    }
}

#[test]
fn wal_valid_checksums_support_both_byte_orders_and_keep_last_committed_page() {
    for endian in [true, false] {
        let mut wal = FixtureWal::new(endian);
        wal.frame(2, 2, 0x22);
        wal.frame(2, 0, 0x33);
        // A short frame is uncommitted, as is the preceding full db-size-zero frame.
        wal.bytes.extend_from_slice(&[1, 2, 3]);
        let replayed = replay_wal(main_image(), &wal.bytes).unwrap();
        assert!(replayed[PAGE..2 * PAGE].iter().all(|&byte| byte == 0x22));
    }
}

#[test]
fn wal_old_generation_is_not_replayed_and_its_checksum_is_not_current_evidence() {
    let mut wal = FixtureWal::new(false);
    wal.frame(2, 2, 0x44);
    let old_frame = wal.bytes.len();
    wal.frame(2, 2, 0x55);
    wal.bytes[old_frame + 8] ^= 1;
    wal.bytes[old_frame + 16] ^= 1;
    let replayed = replay_wal(main_image(), &wal.bytes).unwrap();
    assert!(replayed[PAGE..2 * PAGE].iter().all(|&byte| byte == 0x44));
}

#[test]
fn wal_full_header_without_frames_is_validated() {
    let expected = main_image();
    let mut header = FixtureWal::new(false).bytes;
    assert_eq!(header.len(), 32);
    assert_eq!(replay_wal(main_image(), &[]).unwrap(), expected);
    assert_eq!(replay_wal(main_image(), &header[..31]).unwrap(), expected);
    assert_eq!(replay_wal(main_image(), &header).unwrap(), expected);

    header[24] ^= 1;
    assert!(replay_wal(main_image(), &header).is_err());
}

#[test]
fn wal_invalid_header_or_same_generation_bad_checksum_fails_closed() {
    let mut wal = FixtureWal::new(false);
    wal.frame(2, 2, 0x44);
    wal.frame(2, 0, 0x55);
    let mut bad_header = wal.bytes.clone();
    bad_header[24] ^= 1;
    assert!(replay_wal(main_image(), &bad_header).is_err());
    let mut bad_page_size = wal.bytes.clone();
    bad_page_size[8..12].copy_from_slice(&1024u32.to_be_bytes());
    let header_sum = fixture_sum(&bad_page_size[..24], false);
    bad_page_size[24..32].copy_from_slice(&header_sum);
    assert!(replay_wal(main_image(), &bad_page_size).is_err());
    *wal.bytes.last_mut().unwrap() ^= 1;
    assert!(
        replay_wal(main_image(), &wal.bytes).is_err(),
        "a bad complete frame of the current generation must not return an earlier commit"
    );
    let mut zero_page = FixtureWal::new(false);
    zero_page.frame(0, 2, 0x66);
    assert!(replay_wal(main_image(), &zero_page.bytes).is_err());
}

#[test]
fn wal_expanded_image_has_independent_byte_budget() {
    let mut wal = FixtureWal::new(false);
    wal.frame(2, (LIMIT / PAGE + 1) as u32, 0x66);
    assert!(replay_wal(main_image(), &wal.bytes).is_err());
}

#[test]
fn wal_last_commit_can_grow_or_shrink_the_main_image() {
    let mut wal = FixtureWal::new(false);
    wal.frame(3, 3, 0x33);
    let expanded = replay_wal(main_image(), &wal.bytes).unwrap();
    assert_eq!(expanded.len(), 3 * PAGE);
    assert_eq!(&expanded[2 * PAGE..], &[0x33; PAGE]);
    wal.frame(2, 2, 0x22);
    let shrunk = replay_wal(main_image(), &wal.bytes).unwrap();
    assert_eq!(shrunk.len(), 2 * PAGE);
    assert_eq!(&shrunk[PAGE..], &[0x22; PAGE]);
}
