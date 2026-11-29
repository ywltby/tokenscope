use super::*;
use rusqlite::{Connection, params};
use std::sync::atomic::{AtomicUsize, Ordering};

fn case(tag: &str) -> PathBuf {
    static NEXT: AtomicUsize = AtomicUsize::new(0);
    let root = std::env::temp_dir().join(format!(
        "agy-nm02-{}-{}-{tag}",
        std::process::id(),
        NEXT.fetch_add(1, Ordering::Relaxed)
    ));
    fs::create_dir(&root).unwrap();
    root
}

fn row(step: u64, model: Option<&str>, tokens: u64) -> Value {
    serde_json::json!({
        "type": "PLANNER_RESPONSE", "source": "MODEL", "status": "DONE",
        "step_index": step, "created_at": "2026-11-28T00:00:00Z",
        "model": model, "input_tokens": tokens,
    })
}

fn transcript(profile: &Path, session: &str, rows: &[Value]) -> PathBuf {
    let path = profile
        .join("brain")
        .join(session)
        .join(".system_generated/logs/transcript.jsonl");
    fs::create_dir_all(path.parent().unwrap()).unwrap();
    let body = rows
        .iter()
        .map(Value::to_string)
        .collect::<Vec<_>>()
        .join("\n");
    fs::write(&path, body).unwrap();
    path
}

fn varint(mut value: u64) -> Vec<u8> {
    let mut out = Vec::new();
    while value >= 128 {
        out.push(value as u8 | 128);
        value >>= 7;
    }
    out.push(value as u8);
    out
}

fn wire_msg(field: u64, value: &[u8]) -> Vec<u8> {
    let mut result = varint((field << 3) | 2);
    result.extend(varint(value.len() as u64));
    result.extend(value);
    result
}

fn generation_ref(index: u64) -> Vec<u8> {
    if index == 0 {
        wire_msg(20, &[])
    } else {
        let mut content = vec![0x18];
        content.extend(varint(index));
        wire_msg(20, &content)
    }
}

fn model_blob(base: &str, tiered: &[u8]) -> Vec<u8> {
    let mut response = wire_msg(19, base.as_bytes());
    response.extend_from_slice(tiered);
    wire_msg(1, &response)
}

fn db(profile: &Path, session: &str) -> (PathBuf, Connection) {
    let path = profile.join("conversations").join(format!("{session}.db"));
    fs::create_dir_all(path.parent().unwrap()).unwrap();
    let c = Connection::open(&path).unwrap();
    c.execute_batch(
        "CREATE TABLE steps(idx INTEGER, step_type INTEGER, metadata BLOB);
         CREATE TABLE gen_metadata(idx INTEGER, data BLOB);",
    )
    .unwrap();
    (path, c)
}

fn put_step(c: &Connection, step: i64, generation: u64) {
    c.execute(
        "INSERT INTO steps VALUES(?1,15,?2)",
        params![step, generation_ref(generation)],
    )
    .unwrap();
}

fn put_generation(c: &Connection, generation: i64, blob: &[u8]) {
    c.execute(
        "INSERT INTO gen_metadata VALUES(?1,?2)",
        params![generation, blob],
    )
    .unwrap();
}

#[test]
fn candidates_match_finalized_unknown_nonzero_planner_transcript_sha() {
    let root = case("planner");
    let mut checkpoint = row(3, None, 6);
    checkpoint["type"] = "CHECKPOINT".into();
    checkpoint["source"] = "SYSTEM".into();
    let mut pending = row(4, None, 8);
    pending["status"] = "RUNNING".into();
    let path = transcript(
        &root,
        "conv",
        &[
            row(9, Some(" UNKNOWN "), 10),
            row(1, None, 1),
            row(2, None, 2),
            row(2, Some("unknown"), 0),
            checkpoint,
            pending,
            row(8, Some("specific-high"), 17),
            row(10, None, 10),
        ],
    );
    let s = AntigravityCliSource::for_discovery(root);
    let candidates = s.scan_native_candidates(&path).unwrap();
    assert_eq!(candidates.steps, [1]);
    let parsed = s.parse_file(&path);
    assert_eq!(
        parsed.content_sha256.as_ref(),
        Some(&candidates.transcript_sha256)
    );
    assert_eq!(parsed.retractions, ["conv|2"]);
    assert_eq!(
        parsed
            .events
            .iter()
            .map(|r| r.model.as_str())
            .collect::<Vec<_>>(),
        [
            "unknown",
            "unknown",
            "specific-high",
            "specific-high",
            "specific-high"
        ]
    );
}

#[test]
fn nonconcrete_roles_do_not_take_or_replace_trusted_transcript_context() {
    let root = case("role-context");
    let selected = |step, model| {
        serde_json::json!({
            "type":"USER_INPUT", "source":"USER_EXPLICIT", "step_index":step,
            "content":format!(
                "<USER_REQUEST>synthetic</USER_REQUEST><USER_SETTINGS_CHANGE>\
                 The user changed setting \x60Model Selection\x60 from Existing to {model}.\
                 </USER_SETTINGS_CHANGE>"
            ),
        })
    };
    let mut checkpoint = row(7, Some("gemini-flash-worker-agy"), 9);
    checkpoint["type"] = "CHECKPOINT".into();
    checkpoint["source"] = "SYSTEM".into();
    let path = transcript(
        &root,
        "role-context",
        &[
            row(0, Some("---"), 1),
            selected(1, "Known Concrete (High)"),
            row(2, Some("GeMiNi-FlAsH-WoRkEr-AgY"), 2),
            row(3, None, 3),
            selected(4, "Orchestrator (Neon)"),
            row(5, None, 5),
            row(6, Some("Orchestrator (Argon)"), 6),
            checkpoint,
            row(8, Some("Vendor/Future-Worker.Model:v1"), 8),
            row(9, None, 9),
        ],
    );
    let source = AntigravityCliSource::for_discovery(root);
    let candidates = source.scan_native_candidates(&path).unwrap();
    assert_eq!(candidates.steps, [0, 2, 5, 6]);
    let parsed = source.parse_file(&path);
    assert_eq!(parsed.stats.bad_lines, 0);
    assert_eq!(
        parsed
            .events
            .iter()
            .map(|e| (e.record_id.as_str(), e.model.as_str(), e.input_tokens))
            .collect::<Vec<_>>(),
        [
            ("0", "unknown", 1),
            ("2", "unknown", 2),
            ("3", "known-concrete-high", 3),
            ("5", "unknown", 5),
            ("6", "unknown", 6),
            ("7", "unknown", 9),
            ("8", "Vendor/Future-Worker.Model:v1", 8),
            ("9", "Vendor/Future-Worker.Model:v1", 9),
        ]
    );
}

#[test]
fn invalid_model_identity_in_native_field_21_falls_back_without_losing_usage() {
    let root = case("invalid-native-identity");
    let mut a = row(1, None, 80);
    a["output_tokens"] = 3.into();
    let mut b = row(2, None, 20);
    b["output_tokens"] = 4.into();
    let path = transcript(&root, "session", &[a, b]);
    let (_, conn) = db(&root, "session");
    put_step(&conn, 1, 0);
    put_step(&conn, 2, 1);
    put_generation(
        &conn,
        0,
        &model_blob("Provider/Concrete:v1", &wire_msg(21, b"---")),
    );
    put_generation(&conn, 1, &model_blob("provider/_._", &wire_msg(21, b"---")));
    drop(conn);
    let source = AntigravityCliSource::for_discovery(root.clone());
    let candidates = source.scan_native_candidates(&path).unwrap();
    assert_eq!(candidates.steps, [1, 2]);
    let native = source.native_projection(&path, &[root], &candidates);
    assert_eq!(
        native.models,
        BTreeMap::from([(1, "Provider/Concrete:v1".to_owned())])
    );
    let parsed = source.parse_file(&path);
    assert_eq!(
        parsed
            .events
            .iter()
            .map(|r| (r.model.as_str(), r.input_tokens, r.output_tokens))
            .collect::<Vec<_>>(),
        [("unknown", 80, 3), ("unknown", 20, 4)]
    );
}

#[test]
#[cfg(windows)]
fn native_uses_exact_step_rows_and_field_evidence_without_cross_step_inheritance() {
    let root = case("wire");
    let mut power_rows = (1..=16).map(|step| row(step, None, 1)).collect::<Vec<_>>();
    power_rows.push(row(17, Some("direct-high"), 1));
    let path = transcript(&root, "id.with.dot", &power_rows);
    let (_, c) = db(&root, "id.with.dot");
    for (step, generation) in [
        (1, 7),
        (2, 0),
        (3, 3),
        (4, 4),
        (5, 5),
        (7, 7),
        (7, 5),         // ambiguous step
        (8, 8),         // ambiguous generation
        (9, 99),        // orphan
        (10, u64::MAX), // SQLite signed index overflow
        (11, 11),
        (12, 12),
        (13, 13),
        (14, 14),
        (15, 15),
        (17, 17),
    ] {
        put_step(&c, step, generation);
    }
    c.execute("INSERT INTO steps VALUES(6,16,?1)", [generation_ref(5)])
        .unwrap();
    c.execute("INSERT INTO steps VALUES(16,15,?1)", [vec![0x80_u8; 12]])
        .unwrap();
    for (generation, base, tiered) in [
        (0, "base-zero", Vec::new()),
        (7, "base-seven", wire_msg(21, b"Gemini 3.8 Flash (High)")),
        (3, "base-three", vec![0xa8, 0x01, 0x07]), // valid varint, wrong type
        (4, "base-four", wire_msg(21, &[0xff])),   // invalid UTF-8
        (5, "base-five", wire_msg(21, b"Orchestrator (Neon)")),
        (8, "dupe-a", Vec::new()),
        (8, "dupe-b", Vec::new()),
        (11, "gemini-flash-worker-agy", wire_msg(21, b"Gemini Flash")),
        (
            12,
            "base-twelve",
            wire_msg(21, b"project-worker-experimental"),
        ),
        (13, " UNKNOWN ", wire_msg(21, b" ")),
        (14, "Arbitrary.Model:v1", Vec::new()),
        (17, "never-wins", wire_msg(21, b"not-direct-high")),
    ] {
        put_generation(&c, generation, &model_blob(base, &tiered));
    }
    put_generation(&c, 15, &[0x0a, 0x09, 0x80]); // invalid length
    drop(c);
    let source = AntigravityCliSource::for_discovery(root.clone());
    let candidates = source.scan_native_candidates(&path).unwrap();
    let native = source.native_projection(&path, &[root], &candidates);
    let models: Vec<_> = native
        .models
        .iter()
        .map(|(k, v)| (*k, v.as_str()))
        .collect();
    assert_eq!(native.state, NativeState::Loaded);
    assert_eq!(
        models,
        [
            (1, "gemini-3.8-flash-high"),
            (2, "base-zero"),
            (3, "base-three"),
            (4, "base-four"),
            (5, "base-five"),
            (12, "project-worker-experimental"),
            (14, "Arbitrary.Model:v1"),
        ]
    );
    assert_eq!(
        source.parse_file(&path).events.last().unwrap().model,
        "direct-high"
    );
}

#[test]
#[cfg(windows)]
fn native_projection_requires_correct_authorized_profile_and_skips_known_files() {
    let a = case("same-id-a");
    let b = case("same-id-b");
    let known = transcript(&a, "known", &[row(1, Some("known-high"), 1)]);
    let one = transcript(&a, "same", &[row(1, None, 1), row(2, None, 1)]);
    let two = transcript(&b, "same", &[row(1, None, 1)]);
    for (root, name) in [(&a, "model-a"), (&b, "model-b")] {
        let (_, c) = db(root, "same");
        put_step(&c, 1, 0);
        put_generation(&c, 0, &model_blob(name, &[]));
    }
    let brain = a.join("brain");
    let s = AntigravityCliSource::for_discovery(brain.clone());
    let c = s.scan_native_candidates(&one).unwrap();
    let denied = s.native_projection(&one, &[brain.clone(), b.clone()], &c);
    assert_eq!(denied.state, NativeState::NoAuthorizedRoot);
    assert_eq!(denied.stats.opened, 0);
    let left = s.native_projection(&one, &[a.clone(), b.clone(), brain.clone()], &c);
    let reordered = s.native_projection(&one, &[brain, b.clone(), a.clone()], &c);
    assert_eq!(left.authorized_root.as_ref(), Some(&a));
    assert_eq!(left.revision, reordered.revision);
    assert_eq!(left.models.len(), 1);
    assert_eq!(left.models[&1], "model-a");
    let s = AntigravityCliSource::for_discovery(b.clone());
    let c = s.scan_native_candidates(&two).unwrap();
    assert_eq!(
        s.native_projection(&two, &[a.clone(), b], &c).models[&1],
        "model-b"
    );
    let s = AntigravityCliSource::for_discovery(a.clone());
    let c = s.scan_native_candidates(&known).unwrap();
    let native = s.native_projection(&known, &[a], &c);
    assert_eq!(native.state, NativeState::NoCandidates);
    assert_eq!(native.stats.opened, 0);
    assert_eq!(native.stats.bytes_read, 0);
}

fn db_state(path: &Path) -> Vec<Option<(Vec<u8>, std::time::SystemTime)>> {
    ["db", "db-wal", "db-shm", "db-journal"]
        .into_iter()
        .map(|extension| {
            let path = path.with_extension(extension);
            match fs::metadata(&path) {
                Ok(metadata) => Some((fs::read(path).unwrap(), metadata.modified().unwrap())),
                Err(error) if error.kind() == io::ErrorKind::NotFound => None,
                Err(error) => panic!("synthetic snapshot state unavailable: {error}"),
            }
        })
        .collect()
}

#[test]
fn native_wal_projection_does_not_create_or_modify_shm_and_refuses_live_writer() {
    use rusqlite::config::DbConfig;

    let root = case("native-wal");
    let path = transcript(&root, "session", &[row(1, None, 5)]);
    let (db_path, writer) = db(&root, "session");
    put_step(&writer, 1, 0);
    put_generation(&writer, 0, &model_blob("old-model", &[]));
    writer.pragma_update(None, "journal_mode", "WAL").unwrap();
    writer.pragma_update(None, "wal_autocheckpoint", 0).unwrap();
    writer
        .set_db_config(DbConfig::SQLITE_DBCONFIG_NO_CKPT_ON_CLOSE, true)
        .unwrap();
    let old_main = fs::read(&db_path).unwrap();
    writer
        .execute(
            "UPDATE gen_metadata SET data=?1 WHERE idx=0",
            [model_blob("committed-wal-model", &[])],
        )
        .unwrap();
    let s = AntigravityCliSource::for_discovery(root.clone());
    let candidates = s.scan_native_candidates(&path).unwrap();
    let pick = || s.native_projection(&path, std::slice::from_ref(&root), &candidates);
    let busy = pick();
    assert_eq!(busy.state, NativeState::Unusable);
    assert_eq!(
        (
            busy.stats.attempted,
            busy.stats.opened,
            busy.stats.bytes_read
        ),
        (1, 0, 0)
    );
    assert!(busy.models.is_empty());
    drop(writer);
    assert_eq!(fs::read(&db_path).unwrap(), old_main);
    let wal = db_path.with_extension("db-wal");
    assert!(wal.metadata().unwrap().len() > 32);
    let shm = db_path.with_extension("db-shm");
    if !shm.exists() {
        // SQLite is never given a path and must not decode/touch this sidecar.
        fs::write(&shm, b"synthetic-ignored-existing-shm").unwrap();
    }
    let before = db_state(&db_path);
    let loaded = pick();
    assert_eq!(loaded.models[&1], "committed-wal-model");
    assert_eq!((loaded.stats.attempted, loaded.stats.opened), (1, 1));
    assert_eq!(
        loaded.stats.bytes_read,
        old_main.len() + fs::read(&wal).unwrap().len()
    );
    assert!(loaded.stats.peak_bytes >= loaded.stats.bytes_read);
    assert_eq!(db_state(&db_path), before);
    fs::remove_file(&shm).unwrap();
    let before = db_state(&db_path);
    let loaded_again = pick();
    assert_eq!(loaded_again.revision, loaded.revision);
    assert!(!shm.exists());
    assert_eq!(db_state(&db_path), before);
}

#[test]
fn native_missing_and_oversize_members_make_no_payload_reads() {
    let root = case("native-limit");
    let path = transcript(&root, "session", &[row(1, None, 5)]);
    let s = AntigravityCliSource::for_discovery(root.clone());
    let candidates = s.scan_native_candidates(&path).unwrap();
    let pick = || s.native_projection(&path, std::slice::from_ref(&root), &candidates);
    let dir = root.join("conversations");
    fs::create_dir(&dir).unwrap();
    let missing = pick();
    assert_eq!(missing.state, NativeState::Missing);
    assert_eq!(
        (
            missing.stats.attempted,
            missing.stats.opened,
            missing.stats.bytes_read
        ),
        (1, 0, 0)
    );
    let db_path = dir.join("session.db");
    fs::File::create(&db_path)
        .unwrap()
        .set_len(64 * 1024 * 1024 + 1)
        .unwrap();
    let before = fs::metadata(&db_path).unwrap();
    let oversized = pick();
    assert_eq!(oversized.state, NativeState::Unusable);
    assert_eq!(
        (
            oversized.stats.attempted,
            oversized.stats.opened,
            oversized.stats.bytes_read
        ),
        (1, 1, 0)
    );
    assert_eq!(
        fs::metadata(&db_path).unwrap().modified().unwrap(),
        before.modified().unwrap()
    );
    assert_eq!(fs::read_dir(dir).unwrap().count(), 1);
}

#[test]
fn native_rejects_raw_db_and_sidecar_links_to_another_profile() {
    let root = case("native-links");
    let outside = case("native-outside");
    let path = transcript(&root, "session", &[row(1, None, 5)]);
    let (other, writer) = db(&outside, "session");
    put_step(&writer, 1, 0);
    put_generation(&writer, 0, &model_blob("must-not-cross-root", &[]));
    drop(writer);
    let s = AntigravityCliSource::for_discovery(root.clone());
    let candidates = s.scan_native_candidates(&path).unwrap();
    let pick = || s.native_projection(&path, std::slice::from_ref(&root), &candidates);
    let conversations = root.join("conversations");
    fs::create_dir(&conversations).unwrap();
    let db_path = conversations.join("session.db");
    fs::hard_link(&other, &db_path).unwrap();
    let other_before = db_state(&other);
    let blocked = pick();
    assert_eq!(blocked.state, NativeState::Unusable);
    assert_eq!(blocked.stats.bytes_read, 0);
    assert_eq!(db_state(&other), other_before);
    fs::remove_file(&db_path).unwrap();
    let (_, conn) = db(&root, "session");
    put_step(&conn, 1, 0);
    put_generation(&conn, 0, &model_blob("right-model", &[]));
    drop(conn);
    let other_wal = other.with_extension("db-wal");
    fs::write(&other_wal, b"").unwrap();
    fs::hard_link(&other_wal, db_path.with_extension("db-wal")).unwrap();
    assert_eq!(pick().state, NativeState::Unusable);

    let profile = case("native-junction");
    let path = transcript(&profile, "session", &[row(1, None, 5)]);
    let output = std::process::Command::new("cmd.exe")
        .args(["/D", "/C", "mklink", "/J"])
        .arg(profile.join("conversations"))
        .arg(other.parent().unwrap())
        .output()
        .unwrap();
    assert!(
        output.status.success(),
        "cannot create synthetic test junction"
    );
    let s = AntigravityCliSource::for_discovery(profile.clone());
    let candidates = s.scan_native_candidates(&path).unwrap();
    let blocked = s.native_projection(&path, &[profile], &candidates);
    assert_eq!(blocked.state, NativeState::Unusable);
    assert_eq!(blocked.stats.attempted, 0);
}

#[test]
fn native_revision_only_tracks_effective_step_models_and_refuses_views() {
    let root = case("native-revision");
    let path = transcript(&root, "session", &[row(1, None, 1)]);
    let (db_path, writer) = db(&root, "session");
    put_step(&writer, 1, 0);
    put_generation(&writer, 0, &model_blob("current-model", &[]));
    drop(writer);
    let s = AntigravityCliSource::for_discovery(root.clone());
    let candidates = s.scan_native_candidates(&path).unwrap();
    let pick = || s.native_projection(&path, std::slice::from_ref(&root), &candidates);
    let before = pick();
    assert_eq!(before.state, NativeState::Loaded);
    let writer = Connection::open(&db_path).unwrap();
    put_step(&writer, 999, 42);
    put_generation(&writer, 42, &model_blob("irrelevant-alternate-model", &[]));
    drop(writer);
    assert_eq!(before.revision, pick().revision);

    let writer = Connection::open(&db_path).unwrap();
    writer
        .execute_batch(
            "ALTER TABLE gen_metadata RENAME TO backing;
         CREATE VIEW gen_metadata AS SELECT idx,data FROM backing;",
        )
        .unwrap();
    drop(writer);
    let blocked = pick();
    assert_eq!(blocked.state, NativeState::Unusable);
    assert!(blocked.models.is_empty());
    assert_ne!(before.revision, blocked.revision);
}
