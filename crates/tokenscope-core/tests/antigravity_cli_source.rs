//! Antigravity CLI 来源契约。所有记录为手工合成，测试根由包装器隔离。

use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicU64, Ordering};
use tokenscope::model::{AgentKind, UNKNOWN_MODEL, UNKNOWN_PROJECT};
use tokenscope::source::{Source, antigravity_cli::AntigravityCliSource};

fn temp_root() -> PathBuf {
    static NEXT: AtomicU64 = AtomicU64::new(0);
    let root = std::env::temp_dir().join(format!(
        "antigravity-source-{}-{}",
        std::process::id(),
        NEXT.fetch_add(1, Ordering::Relaxed)
    ));
    std::fs::create_dir(&root).unwrap();
    root
}

fn file(root: &Path, conv: &str, leaf: &str) -> PathBuf {
    root.join("brain")
        .join(conv)
        .join(".system_generated/logs")
        .join(leaf)
}

fn write(path: &Path, contents: &str) {
    std::fs::create_dir_all(path.parent().unwrap()).unwrap();
    std::fs::write(path, contents).unwrap();
}

fn records(path: &Path, rows: &[serde_json::Value]) {
    let lines = rows.iter().map(|v| v.to_string()).collect::<Vec<_>>();
    write(path, &(lines.join("\n") + "\n"));
}

fn usage(step: u64, input: u64) -> serde_json::Value {
    serde_json::json!({
        "step_index": step, "type": "PLANNER_RESPONSE", "source": "MODEL",
        "status": "DONE", "created_at": "2026-11-28T18:59:59Z", "input_tokens": input,
    })
}

#[test]
fn finds_the_exact_transcript_and_accepts_a_direct_brain_root() {
    let root = temp_root();
    assert!(
        AntigravityCliSource::new(root.join("absent"))
            .discover()
            .is_empty()
    );
    std::fs::create_dir_all(root.join("brain/empty")).unwrap();
    let target = file(&root, "conv-1", "transcript.jsonl");
    write(&target, "");
    for ignored in [
        file(&root, "conv-1", "transcript_full.jsonl"),
        file(&root, "conv-1", "chunks/transcript/1.jsonl"),
        root.join("conversations/1.db"),
        root.join("history.jsonl"),
        root.join("brain/conv-1/scratch/sample.jsonl"),
        root.join("brain/unrelated/transcript.jsonl"),
    ] {
        write(&ignored, "not read");
    }
    assert_eq!(
        AntigravityCliSource::new(root.clone())
            .discover()
            .as_slice(),
        std::slice::from_ref(&target)
    );
    assert_eq!(
        AntigravityCliSource::new(root.join("brain")).discover(),
        [target]
    );
}

#[test]
fn parser_accepts_only_complete_model_steps_and_never_copies_content() {
    let root = temp_root();
    let path = file(&root, "conv-1", "transcript.jsonl");
    let input = |step, content: &str| {
        serde_json::json!({
            "step_index": step, "type": "USER_INPUT", "source": "USER_EXPLICIT", "status": "DONE",
            "content": content,
        })
    };
    let mut waiting = usage(4, 999);
    waiting["status"] = "RUNNING".into();
    let mut exact = usage(5, 7);
    exact["model"] = "Publisher/custom-Exact:v2".into();
    exact["output_tokens"] = 12.into();
    exact["cache_read_tokens"] = 17.into();
    exact["cache_write_tokens"] = 2.into();
    exact["thinking_tokens"] = 6.into();
    let mut checkpoint = usage(6, 3);
    checkpoint["type"] = "CHECKPOINT".into();
    checkpoint["source"] = "SYSTEM".into();
    let mut old_checkpoint = checkpoint.clone();
    old_checkpoint["step_index"] = 7.into();
    old_checkpoint
        .as_object_mut()
        .unwrap()
        .remove("input_tokens");
    let mut mismatch = usage(8, 9);
    mismatch["source"] = "SYSTEM".into();
    records(
        &path,
        &[
            input(
                0,
                "<USER_REQUEST>secret-marker <USER_SETTINGS_CHANGE>The user changed setting `Model Selection` from None to Fake (High).</USER_SETTINGS_CHANGE></USER_REQUEST>",
            ),
            usage(1, 1),
            input(
                2,
                "<USER_REQUEST>other private-marker</USER_REQUEST>\n<USER_SETTINGS_CHANGE>\nThe user changed setting `Model Selection` from None to Gemini 3.8 Flash (High). Other text.\n</USER_SETTINGS_CHANGE>",
            ),
            usage(3, 2),
            waiting,
            exact,
            checkpoint,
            old_checkpoint,
            mismatch,
        ],
    );
    let source = AntigravityCliSource::new(root);
    let p = source.parse_file(&path);
    assert_eq!(source.agent(), AgentKind::AntigravityCli);
    assert_eq!(p.stats.bad_lines, 0);
    assert_eq!(p.stats.skipped_no_model, 0);
    assert_eq!(
        p.events
            .iter()
            .map(|e| e.model.as_str())
            .collect::<Vec<_>>(),
        [
            UNKNOWN_MODEL,
            "gemini-3.8-flash-high",
            "Publisher/custom-Exact:v2",
            "Publisher/custom-Exact:v2"
        ]
    );
    assert_eq!(p.events[2].input_tokens, 7);
    assert_eq!(p.events[2].output_tokens, 12);
    assert_eq!(p.events[2].cache_read_tokens, 17);
    assert_eq!(p.events[2].cache_write_tokens, 2);
    assert_eq!(
        p.events[3].native_identity(),
        Some(("antigravity-cli-step", "conv-1|6".into()))
    );
    assert_eq!(p.events[3].project, UNKNOWN_PROJECT);
    assert!(p.events[3].event_cwd.is_none());
    assert!(p.events[3].session_initial_cwd.is_none());
    assert_eq!(p.events[0].ts.to_string(), "2026-11-28T18:59:59Z");
    for forbidden in ["secret-marker", "private-marker", "Fake (High)"] {
        assert!(!format!("{p:?}").contains(forbidden));
    }
}

#[test]
fn final_zero_is_a_retraction_but_bad_and_incomplete_rows_are_not() {
    let root = temp_root();
    let path = file(&root, "conv", "transcript.jsonl");
    let mut running = usage(3, 0);
    running["status"] = "RUNNING".into();
    let mut bad = usage(3, 0);
    bad["input_tokens"] = (-1).into();
    let mut saturated = usage(4, u64::MAX);
    saturated["cache_read_tokens"] = 1.into();
    let mut fractional = usage(7, 1);
    fractional["output_tokens"] = 0.5.into();
    let mut bool_token = usage(8, 1);
    bool_token["cache_read_tokens"] = true.into();
    let mut str_token = usage(9, 1);
    str_token["cache_write_tokens"] = "12".into();
    let mut wrong_time = usage(10, 1);
    wrong_time["created_at"] = "nonsense".into();
    records(
        &path,
        &[
            usage(1, 80),
            usage(1, 0),
            usage(2, 0),
            usage(2, 3),
            usage(3, 5),
            running,
            bad,
            saturated,
            fractional,
            bool_token,
            str_token,
            wrong_time,
        ],
    );
    let source = AntigravityCliSource::new(root);
    let p = source.parse_file(&path);
    assert_eq!(
        p.events.iter().map(|e| e.input_tokens).collect::<Vec<_>>(),
        [3, 5]
    );
    assert_eq!(p.stats.bad_lines, 6);
    assert_eq!(p.stats.skipped_zero_usage, 1);
    assert_eq!(p.retractions, ["conv|1"]);
    let bytes = std::fs::read(&path).unwrap();
    let hash = format!("{:x}", <sha2::Sha256 as sha2::Digest>::digest(&bytes));
    assert_eq!(p.content_sha256.as_deref(), Some(hash.as_str()));
    assert_eq!(
        source
            .parse_file(&path.with_extension("missing"))
            .stats
            .io_errors,
        1
    );
}

#[cfg(any(windows, unix))]
#[test]
fn linked_conversations_never_widen_the_transcript_read_boundary() {
    let tree = temp_root();
    let root = tree.join("selected");
    let good = file(&root, "inside", "transcript.jsonl");
    let outside = file(&tree, "outside", "transcript.jsonl");
    records(&good, &[usage(1, 1)]);
    records(&outside, &[usage(1, 99)]);

    #[cfg(windows)]
    fn link(target: &Path, alias: &Path) {
        let result = std::process::Command::new("pwsh")
            .args([
                "-NoProfile",
                "-Command",
                "New-Item -ItemType Junction -Path $env:TS_AGY_ALIAS -Target $env:TS_AGY_TARGET | Out-Null",
            ])
            .env("TS_AGY_ALIAS", alias)
            .env("TS_AGY_TARGET", target)
            .output()
            .unwrap();
        assert!(result.status.success(), "{:?}", result.stderr);
    }
    #[cfg(unix)]
    fn link(target: &Path, alias: &Path) {
        std::os::unix::fs::symlink(target, alias).unwrap();
    }
    let outside_conv = outside.ancestors().nth(3).unwrap();
    let external = root.join("brain/escaped");
    let cycle = root.join("brain/cycle");
    let missing = root.join("brain/broken");
    let deleted = tree.join("will-be-removed");
    std::fs::create_dir(&deleted).unwrap();
    link(outside_conv, &external);
    link(&root.join("brain"), &cycle);
    link(&deleted, &missing);
    std::fs::rename(&deleted, tree.join("retained-target")).unwrap();
    let source = AntigravityCliSource::new(root);
    let (paths, warnings) = source.discover_with_errors();
    assert_eq!(paths, [good]);
    assert!(warnings.len() >= 3, "{warnings:?}");
    assert_eq!(
        source
            .parse_file(&external.join(".system_generated/logs/transcript.jsonl"))
            .stats
            .io_errors,
        1
    );
    assert_eq!(source.parse_file(&outside).stats.io_errors, 1);
    for alias in [external, cycle, missing] {
        #[cfg(windows)]
        std::fs::remove_dir(alias).unwrap();
        #[cfg(unix)]
        std::fs::remove_file(alias).unwrap();
    }
}

#[test]
fn prior_steps_set_model_context_but_unrecognized_or_invalid_lines_do_not() {
    let root = temp_root();
    let path = file(&root, "ConV", "transcript.jsonl");
    let input = |step, content: &str| {
        serde_json::json!({
            "step_index": step, "type": "USER_INPUT", "source": "USER_EXPLICIT",
            "content": content,
        })
    };
    let mut foreign_time = usage(7, 77);
    foreign_time["created_at"] = "2026-11-28T19:59:59+01:00".into();
    let mut absent = usage(9, 1);
    absent.as_object_mut().unwrap().remove("input_tokens");
    let mut null = usage(8, 1);
    null["output_tokens"] = serde_json::Value::Null;
    records(
        &path,
        &[
            usage(6, 6),
            input(
                4,
                "<USER_REQUEST>private</USER_REQUEST><USER_SETTINGS_CHANGE>\nThe user changed setting `Model Selection` from None to Claude Opus 4.6 (Thinking). Continue.\n</USER_SETTINGS_CHANGE>",
            ),
            input(
                1,
                "<USER_REQUEST>body</USER_REQUEST><USER_SETTINGS_CHANGE>The user changed setting `Model Selection` from None to Fake Model (High).</USER_SETTINGS_CHANGE></USER_REQUEST>",
            ),
            usage(2, 2),
            input(
                5,
                "<USER_REQUEST>private</USER_REQUEST><USER_SETTINGS_CHANGE>The user changed setting `Model Selection` from Claude Opus 4.6 (Thinking) to None.</USER_SETTINGS_CHANGE>",
            ),
            foreign_time,
            null,
            usage(9, 19),
            absent,
        ],
    );
    let source = AntigravityCliSource::new(root);
    let p = source.parse_file(&path);
    assert_eq!(p.stats.bad_lines, 2);
    assert!(p.retractions.is_empty());
    assert_eq!(
        p.events
            .iter()
            .map(|e| (e.model.as_str(), e.input_tokens, e.line))
            .collect::<Vec<_>>(),
        [
            (UNKNOWN_MODEL, 2, 3),
            ("claude-opus-4.6-thinking", 6, 0),
            ("claude-opus-4.6-thinking", 19, 7)
        ]
    );
    let normalized = path.canonicalize().unwrap();
    let text = normalized.to_string_lossy();
    let expected = text.strip_prefix(r"\\?\").unwrap_or(&text).to_lowercase();
    assert_eq!(p.events[0].source_path, expected);
}

#[cfg(windows)]
#[test]
fn workspace_uri_uses_same_identity_as_structured_cwd_and_never_infers_unknown_project() {
    let root = temp_root();
    let db = rusqlite::Connection::open(root.join("conversation_summaries.db")).unwrap();
    db.execute_batch(
        "CREATE TABLE conversation_summaries(conversation_id TEXT, workspace_uris TEXT);",
    )
    .unwrap();
    db.execute(
        "INSERT INTO conversation_summaries VALUES ('mapped', ?1)",
        [r#"["file:///c:/test/%E5%B7%A5%E4%BD%9C"]"#],
    )
    .unwrap();
    drop(db);
    let mapped = file(&root, "mapped", "transcript.jsonl");
    let missing = file(&root, "lost", "transcript.jsonl");
    records(&mapped, &[usage(1, 2)]);
    records(&missing, &[usage(1, 3)]);
    let source = AntigravityCliSource::new(root);
    let known = source.parse_file(&mapped);
    assert_eq!(known.events.len(), 1);
    let expected =
        tokenscope::source::project_path::normalize_project_path("C:\\test\\工作").unwrap();
    assert_eq!(known.events[0].project, expected);
    assert_eq!(known.events[0].event_cwd.as_ref(), Some(&expected));
    assert_eq!(
        known.events[0].session_initial_cwd.as_ref(),
        Some(&expected)
    );
    let unknown = source.parse_file(&missing);
    assert_eq!(unknown.events.len(), 1);
    assert_eq!(unknown.events[0].project, UNKNOWN_PROJECT);
    assert_eq!(unknown.events[0].event_cwd, None);
    assert_eq!(unknown.events[0].session_initial_cwd, None);
}
