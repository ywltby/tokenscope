//! One transcript can be reached from its source root or directly from brain/.

use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicU64, Ordering};

use tokenscope::history::HistoryDb;
use tokenscope::model::AgentKind;
use tokenscope::report::{SourcePlan, SummaryOptions, collect_only, history_file_path};

fn isolated(tag: &str) -> PathBuf {
    static SEQ: AtomicU64 = AtomicU64::new(0);
    let dir = std::env::temp_dir().join(format!(
        "agy-root-fp-{tag}-{}-{}",
        std::process::id(),
        SEQ.fetch_add(1, Ordering::Relaxed)
    ));
    std::fs::create_dir(&dir).unwrap();
    dir
}

fn options(dir: &Path, root: &Path) -> SummaryOptions {
    std::fs::create_dir_all(dir).unwrap();
    SummaryOptions {
        agent: Some(AgentKind::AntigravityCli),
        source_plans: Some(vec![SourcePlan {
            agent: AgentKind::AntigravityCli,
            root: root.to_path_buf(),
            claude_mapping: None,
        }]),
        claude_enabled: Some(false),
        codex_enabled: Some(false),
        workbuddy_enabled: Some(false),
        workbuddy_ai_enabled: Some(false),
        antigravity_cli_enabled: Some(true),
        cache_dir: Some(dir.join("cache")),
        history_path: Some(dir.join("history.db")),
        pricing_path: Some(dir.join("no-pricing.toml")),
        openrouter_path: Some(dir.join("no-openrouter.json")),
        modelsdev_path: Some(dir.join("no-modelsdev.json")),
        pricing_index: Some(dir.join("pricing-index.json")),
        refresh: false,
        ..Default::default()
    }
}

fn transcript(root: &Path) -> PathBuf {
    root.join("brain/synthetic/.system_generated/logs/transcript.jsonl")
}

fn write(path: &Path, input: u64) {
    let row = serde_json::json!({
        "step_index": 1,
        "type": "PLANNER_RESPONSE",
        "source": "MODEL",
        "status": "DONE",
        "created_at": "2026-11-28T12:00:00Z",
        "input_tokens": input,
        "model": "fixture",
    });
    std::fs::create_dir_all(path.parent().unwrap()).unwrap();
    std::fs::write(path, format!("{row}\n")).unwrap();
}

fn state(opts: &SummaryOptions, input: u64) {
    let history = HistoryDb::open(&history_file_path(opts).unwrap()).unwrap();
    assert_eq!(history.totals().unwrap().input, input);
    assert_eq!(
        history.stored_events().unwrap().len(),
        usize::from(input > 0)
    );
}

fn switching_roots_and_restoring_input(tag: &str, original: u64, replacement: u64) {
    let dir = isolated(tag);
    let root = dir.join("source");
    let path = transcript(&root);
    let warm = dir.join("warm");
    let parent = options(&warm, &root);
    let child = options(&warm, &root.join("brain"));
    write(&path, original);
    let original_bytes = std::fs::read(&path).unwrap();
    let original_mtime = path.metadata().unwrap().modified().unwrap();
    let initial = collect_only(&parent).unwrap();
    state(&parent, original);

    write(&path, replacement);
    let revised = collect_only(&child).unwrap();
    assert!(revised.changed);
    assert_eq!(revised.generation, initial.generation + 1);
    state(&parent, replacement);

    // All three old parent-root fingerprint components are again identical.
    std::fs::write(&path, &original_bytes).unwrap();
    std::fs::File::options()
        .write(true)
        .open(&path)
        .unwrap()
        .set_times(std::fs::FileTimes::new().set_modified(original_mtime))
        .unwrap();
    assert_eq!(path.metadata().unwrap().modified().unwrap(), original_mtime);
    assert_eq!(std::fs::read(&path).unwrap(), original_bytes);
    let cold = options(&dir.join("cold"), &root);
    collect_only(&cold).unwrap();
    state(&cold, original);

    let restored = collect_only(&parent).unwrap();
    state(&parent, original);
    assert!(
        restored.changed,
        "the old parent fingerprint must not skip restoration"
    );
    assert_eq!(restored.generation, revised.generation + 1);
    assert!(!collect_only(&parent).unwrap().changed);
}

#[test]
fn parent_watermark_cannot_hide_a_restored_step_retracted_via_brain_root() {
    switching_roots_and_restoring_input("retract", 80, 0);
}

#[test]
fn parent_watermark_cannot_hide_restored_zero_after_brain_root_reintroduces_step() {
    switching_roots_and_restoring_input("reinstate", 0, 80);
}

#[test]
fn parent_watermark_cannot_hide_restoration_after_nonzero_correction_via_brain_root() {
    switching_roots_and_restoring_input("correct", 80, 60);
}

#[test]
fn identical_bytes_and_mapping_through_two_roots_leave_both_fingerprints_valid() {
    let dir = isolated("same");
    let root = dir.join("source");
    let warm = dir.join("warm");
    write(&transcript(&root), 80);
    let parent = options(&warm, &root);
    let child = options(&warm, &root.join("brain"));
    let initial = collect_only(&parent).unwrap();
    let same = collect_only(&child).unwrap();
    assert!(!same.changed);
    assert_eq!(same.generation, initial.generation);

    let history = HistoryDb::open(&history_file_path(&parent).unwrap()).unwrap();
    let registered = history.source_files().unwrap();
    assert_eq!(registered.len(), 2);
    assert_eq!(registered[0].fingerprint, registered[1].fingerprint);
    assert!(!registered[0].fingerprint.is_empty());
    assert_eq!(
        registered[0].context_revision,
        registered[1].context_revision
    );
    assert!(!collect_only(&parent).unwrap().changed);
    assert_eq!(
        history.source_files().unwrap(),
        registered,
        "parent scan should hit the cache"
    );
}

#[cfg(windows)]
#[test]
fn equal_bytes_with_distinct_mapping_contexts_restore_each_roots_project() {
    let dir = isolated("mapping");
    let root = dir.join("source");
    let brain = root.join("brain");
    let warm = dir.join("warm");
    write(&transcript(&root), 80);
    for (selected, suffix) in [(&root, "parent"), (&brain, "brain")] {
        let db = rusqlite::Connection::open(selected.join("conversation_summaries.db")).unwrap();
        db.execute_batch(
            "CREATE TABLE conversation_summaries (conversation_id TEXT, workspace_uris TEXT);",
        )
        .unwrap();
        db.execute(
            "INSERT INTO conversation_summaries VALUES ('synthetic', ?1)",
            [serde_json::json!([format!("file:///C:/synthetic-workspace/{suffix}")]).to_string()],
        )
        .unwrap();
    }
    for (selected, suffix) in [(&root, "parent"), (&brain, "brain"), (&root, "parent")] {
        let active = options(&warm, selected);
        assert!(collect_only(&active).unwrap().changed);
        let history = HistoryDb::open(&history_file_path(&active).unwrap()).unwrap();
        let events = history.stored_events().unwrap();
        assert_eq!(
            events[0].project_key.as_deref(),
            Some(format!("C:/synthetic-workspace/{suffix}").as_str())
        );
    }
}

#[test]
fn failing_obsolete_fingerprint_invalidation_rolls_back_retraction_and_registration() {
    let dir = isolated("rollback");
    let root = dir.join("source");
    let warm = dir.join("warm");
    let path = transcript(&root);
    let parent = options(&warm, &root);
    let child = options(&warm, &root.join("brain"));
    write(&path, 80);
    let initial = collect_only(&parent).unwrap();
    let history_path = history_file_path(&parent).unwrap();
    let registered = HistoryDb::open(&history_path)
        .unwrap()
        .source_files()
        .unwrap();
    {
        let conn = rusqlite::Connection::open(&history_path).unwrap();
        conn.execute_batch(
            "CREATE TRIGGER deny_obsolete_fingerprint_invalidation BEFORE UPDATE OF fingerprint ON source_files
             WHEN OLD.fingerprint <> '' AND NEW.fingerprint = ''
             BEGIN SELECT RAISE(ABORT, 'obsolete-fingerprint-invalidation-denied'); END;",
        )
        .unwrap();
    }
    write(&path, 0);
    let err = collect_only(&child).unwrap_err();
    assert!(format!("{err:#}").contains("obsolete-fingerprint-invalidation-denied"));
    state(&parent, 80);
    let reopened = HistoryDb::open(&history_path).unwrap();
    assert_eq!(reopened.generation().unwrap(), initial.generation);
    assert_eq!(reopened.source_files().unwrap(), registered);
    drop(reopened);
    {
        let conn = rusqlite::Connection::open(&history_path).unwrap();
        conn.execute_batch("DROP TRIGGER deny_obsolete_fingerprint_invalidation;")
            .unwrap();
    }
    assert!(collect_only(&child).unwrap().changed);
    state(&parent, 0);
}

#[cfg(windows)]
fn planner(step: u8, model: Option<&str>, input: u64) -> serde_json::Value {
    serde_json::json!({
        "step_index": step,
        "type": "PLANNER_RESPONSE",
        "source": "MODEL",
        "status": "DONE",
        "created_at": "2026-11-28T12:00:00Z",
        "input_tokens": input,
        "output_tokens": 3,
        "model": model,
    })
}

#[cfg(windows)]
fn fixture_with_native_models(
    root: &Path,
    rows: &[serde_json::Value],
    models: &[(u8, &str, &str)],
) {
    let path = transcript(root);
    std::fs::create_dir_all(path.parent().unwrap()).unwrap();
    let lines: String = rows.iter().map(|row| format!("{row}\n")).collect();
    std::fs::write(&path, lines).unwrap();

    let conversations = root.join("conversations");
    std::fs::create_dir(&conversations).unwrap();
    let db = rusqlite::Connection::open(conversations.join("synthetic.db")).unwrap();
    db.execute_batch(
        "CREATE TABLE steps(idx INTEGER PRIMARY KEY, step_type INTEGER, metadata BLOB);
         CREATE TABLE gen_metadata(idx INTEGER PRIMARY KEY, data BLOB);",
    )
    .unwrap();
    for &(step, base, display) in models {
        assert!(step < 128 && base.len() + display.len() + 6 < 128);
        let metadata = [0xa2, 0x01, 2, 0x18, step]; // message 20, varint 3
        let mut response = vec![0x9a, 0x01, base.len() as u8]; // string 19
        response.extend_from_slice(base.as_bytes());
        response.extend_from_slice(&[0xaa, 0x01, display.len() as u8]); // string 21
        response.extend_from_slice(display.as_bytes());
        let mut data = vec![0x0a, response.len() as u8]; // message 1
        data.append(&mut response);
        db.execute(
            "INSERT INTO steps VALUES (?1,15,?2)",
            rusqlite::params![step, &metadata[..]],
        )
        .unwrap();
        db.execute(
            "INSERT INTO gen_metadata VALUES (?1,?2)",
            rusqlite::params![step, data],
        )
        .unwrap();
    }
}

#[cfg(windows)]
#[test]
fn query_keeps_usage_when_native_fields_have_invalid_model_identities() {
    use tokenscope::query::{begin_query_with, query_events, query_summary};

    for (tag, base, expected) in [
        (
            "invalid-tier",
            "Provider/Concrete:v1",
            "Provider/Concrete:v1",
        ),
        ("invalid-both", "provider/-._", "unknown"),
    ] {
        let dir = isolated(tag);
        let root = dir.join("source");
        fixture_with_native_models(&root, &[planner(1, None, 80)], &[(1, base, "---")]);
        let opts = options(&dir.join("state"), &root);
        assert!(!opts.refresh);
        let history_path = history_file_path(&opts).unwrap();
        let run = || {
            let snapshot = begin_query_with(&opts, true).unwrap();
            let summary = query_summary(&snapshot.query_id).unwrap();
            assert_eq!(summary.totals.requests, 1);
            assert_eq!(summary.totals.tokens.input, 80_u64);
            assert_eq!(summary.totals.tokens.output, 3_u64);
            let page = query_events(&snapshot.query_id, &Default::default()).unwrap();
            assert_eq!(page.rows.len(), 1);
            let row = &page.rows[0];
            assert_eq!(row.model, expected);
            assert_eq!(row.input, 80_u64);
            assert_eq!(row.output, 3_u64);
            (snapshot.generation, row.row_id.clone())
        };
        let first = run();
        let history = HistoryDb::open(&history_path).unwrap();
        let fingerprint = history.source_files().unwrap();
        assert_eq!(fingerprint.len(), 1);
        assert!(!fingerprint[0].fingerprint.is_empty());

        assert_eq!(
            run(),
            first,
            "unchanged input must retain its published row"
        );
        assert_eq!(
            history.source_files().unwrap(),
            fingerprint,
            "repeat must hit the fingerprint"
        );
    }
}

#[cfg(windows)]
#[test]
fn query_backfills_worker_and_orchestrator_steps_without_inheriting_native_models() {
    use tokenscope::query::{begin_query_with, query_events, query_summary};

    let dir = isolated("worker-and-mode");
    let root = dir.join("source");
    let selection = |step, model| {
        serde_json::json!({
            "step_index": step,
            "type": "USER_INPUT",
            "source": "USER_EXPLICIT",
            "content": format!(
                "<USER_REQUEST>synthetic</USER_REQUEST><USER_SETTINGS_CHANGE>\
                 The user changed setting \x60Model Selection\x60 from Existing to {model}.\
                 </USER_SETTINGS_CHANGE>"
            ),
        })
    };
    let mut checkpoint = planner(7, Some("gemini-flash-worker-agy"), 70);
    checkpoint["type"] = "CHECKPOINT".into();
    checkpoint["source"] = "SYSTEM".into();
    fixture_with_native_models(
        &root,
        &[
            selection(1, "Trusted Concrete (High)"),
            planner(2, Some("gemini-flash-worker-agy"), 20),
            planner(3, None, 30),
            selection(4, "Orchestrator (Neon)"),
            planner(5, None, 50),
            planner(6, None, 60),
            checkpoint,
        ],
        &[
            (2, "worker-base", "Worker Concrete (High)"),
            (5, "planner-base", "Planner Concrete (High)"),
            (7, "checkpoint-base", "Must Not Backfill"),
        ],
    );
    let opts = options(&dir.join("state"), &root);
    let snapshot = begin_query_with(&opts, true).unwrap();
    let summary = query_summary(&snapshot.query_id).unwrap();
    assert_eq!(summary.totals.requests, 5);
    assert_eq!(summary.totals.tokens.input, 230_u64);
    assert_eq!(summary.totals.tokens.output, 15_u64);
    let page = query_events(&snapshot.query_id, &Default::default()).unwrap();
    assert_eq!(page.rows.len(), 5);
    for (step, expected, input) in [
        ("2", "worker-concrete-high", 20_u64),
        ("3", "trusted-concrete-high", 30),
        ("5", "planner-concrete-high", 50),
        ("6", "unknown", 60),
        ("7", "unknown", 70),
    ] {
        let row = page.rows.iter().find(|row| row.record_id == step).unwrap();
        assert_eq!(row.model, expected, "step {step}");
        assert_eq!(row.input, input);
        assert_eq!(row.output, 3_u64);
    }
}

#[cfg(windows)]
#[test]
fn query_rejects_parenthesized_native_placeholders_after_normalization() {
    use tokenscope::query::{begin_query_with, query_events};

    let dir = isolated("native-parenthesized-placeholders");
    let root = dir.join("source");
    fixture_with_native_models(
        &root,
        &[
            planner(1, None, 80),
            planner(2, None, 81),
            planner(3, None, 82),
            planner(4, None, 83),
        ],
        &[
            (1, "Model/Base:v1", " (UnKnOwN) "),
            (2, "Model/Base:v2", "(NoNe)"),
            (3, "Model/Base:v3", "Model/None-XL:v2"),
            (4, "(Unknown)", "(NONE)"),
        ],
    );
    let opts = options(&dir.join("state"), &root);
    let snapshot = begin_query_with(&opts, true).unwrap();
    let page = query_events(&snapshot.query_id, &Default::default()).unwrap();
    let mut facts: Vec<_> = page
        .rows
        .iter()
        .map(|row| (row.record_id.as_str(), row.model.as_str()))
        .collect();
    facts.sort_unstable();
    assert_eq!(
        facts,
        [
            ("1", "Model/Base:v1"),
            ("2", "Model/Base:v2"),
            ("3", "Model/None-XL:v2"),
            ("4", "unknown"),
        ]
    );
}

#[cfg(windows)]
#[test]
fn query_uses_native_models_for_parenthesized_transcript_placeholders() {
    use tokenscope::query::{begin_query_with, query_events, query_summary};

    let dir = isolated("transcript-parenthesized-placeholders");
    let root = dir.join("source");
    fixture_with_native_models(
        &root,
        &[
            planner(1, Some(" (uNKNOWN) "), 40),
            planner(2, Some("(NoNe)"), 41),
            planner(3, None, 42),
            planner(4, Some("Provider/Unknown-XL:v1"), 43),
        ],
        &[
            (1, "base-visible", "Certain Native (High)"),
            (2, "base-visible", "Certain Native (Low)"),
            (4, "base-visible", "Must Not Override"),
        ],
    );
    let opts = options(&dir.join("state"), &root);
    let snapshot = begin_query_with(&opts, true).unwrap();
    let summary = query_summary(&snapshot.query_id).unwrap();
    assert_eq!(summary.totals.requests, 4);
    assert_eq!(summary.totals.tokens.input, 166_u64);
    assert_eq!(summary.totals.tokens.output, 12_u64);
    let page = query_events(&snapshot.query_id, &Default::default()).unwrap();
    let mut facts: Vec<_> = page
        .rows
        .iter()
        .map(|row| (row.record_id.as_str(), row.model.as_str()))
        .collect();
    facts.sort_unstable();
    assert_eq!(
        facts,
        [
            ("1", "certain-native-high"),
            ("2", "certain-native-low"),
            ("3", "unknown"),
            ("4", "Provider/Unknown-XL:v1"),
        ]
    );
}
