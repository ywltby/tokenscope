//! RC10：原生验收隔离入口的密闭性验证（只在 `--features acceptance` 下有意义）。
//!
//! 与 RC01 同一手法：**子进程**验证。验收根是进程级冻结状态（`OnceLock`），
//! 在同一进程里来回设置会污染其它测试，也不符合"启动最早阶段解析一次"的真实
//! 形态，因此每个场景都跑一个独立子进程（`current_exe()`），环境只传测试阶段
//! 与临时根目录。
//!
//! 三个具名验证（计划 RC10 第 5 项）：
//! - `native_acceptance_paths_are_hermetic`：所有读写目标都落在隔离根内，
//!   且真实 `~/.tokenscope` 一个字节都没变；
//! - `acceptance_mode_never_falls_back_to_real_sources`：来源目录未显式指定时
//!   用隔离根下的路径，**绝不**读真实 `~/.claude`、`~/.codex`；
//! - `acceptance_without_root_fails_before_collection`：缺失/非法验收根时在
//!   采集之前失败，并带上可指导下一步的错误信息。
//!
//! 全部使用合成日志与临时目录，不触碰真实 agent 日志。

use std::path::{Path, PathBuf};
use std::process::{Command, Stdio};
use std::sync::atomic::{AtomicU32, Ordering};

static SEQ: AtomicU32 = AtomicU32::new(0);

/// 子进程退出码约定（父进程按码判定，不看措辞）。
const CODE_OK: i32 = 0;
const CODE_NOT_ACCEPTANCE: i32 = 2;
const CODE_NO_ROOT: i32 = 3;
const CODE_ASSERTION: i32 = 4;

fn temp_root(tag: &str) -> PathBuf {
    let n = SEQ.fetch_add(1, Ordering::Relaxed);
    let d = std::env::temp_dir().join(format!(
        "tokenscope-acceptance-{tag}-{}-{n}-{}",
        std::process::id(),
        std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .unwrap()
            .as_nanos()
    ));
    let _ = std::fs::remove_dir_all(&d);
    std::fs::create_dir_all(&d).unwrap();
    d
}

/// 只有 acceptance 构建才执行这些验证；普通构建里隔离根通道整体不存在，
/// 子进程会立刻以 CODE_NOT_ACCEPTANCE 退出，父进程据此跳过（不误报通过）。
fn acceptance_supported() -> bool {
    cfg!(feature = "acceptance")
}

fn run_child(phase: &str, root: Option<&Path>) -> std::process::Output {
    let exe = std::env::current_exe().unwrap();
    let mut cmd = Command::new(exe);
    cmd.args(["--exact", phase, "--ignored", "--nocapture"]);
    // 环境：只传阶段与临时根；剥掉宿主里可能存在的验收根/真实性能开关，
    // 否则子进程会继承到不受控的路径开关。
    envs_of_interest(&mut cmd);
    match root {
        Some(r) => {
            cmd.env(tokenscope::acceptance::ENV_ROOT, r);
        }
        None => {
            cmd.env_remove(tokenscope::acceptance::ENV_ROOT);
        }
    }
    cmd.stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .output()
        .expect("启动验收子进程失败")
}

fn envs_of_interest(cmd: &mut Command) {
    for key in [
        tokenscope::acceptance::ENV_ROOT,
        "TOKENSCOPE_REAL_PERF",
        "RUST_LOG",
    ] {
        cmd.env_remove(key);
    }
}

fn real_data_dir() -> Option<PathBuf> {
    dirs::home_dir().map(|h| h.join(".tokenscope"))
}

/// 目录树的 (相对路径, 大小, mtime 纳秒) 指纹——用于证明真实数据目录未被触碰。
fn tree_fingerprint(root: &Path) -> Vec<(String, u64, i128)> {
    let mut out = Vec::new();
    let mut stack = vec![root.to_path_buf()];
    while let Some(dir) = stack.pop() {
        let Ok(entries) = std::fs::read_dir(&dir) else {
            continue;
        };
        for e in entries.flatten() {
            let p = e.path();
            let meta = match std::fs::symlink_metadata(&p) {
                Ok(m) => m,
                Err(_) => continue,
            };
            if p.is_dir() {
                stack.push(p.clone());
            }
            let rel = p
                .strip_prefix(root)
                .unwrap_or(&p)
                .to_string_lossy()
                .replace('\\', "/");
            out.push((
                rel,
                meta.len(),
                meta.modified()
                    .ok()
                    .and_then(|t| t.duration_since(std::time::UNIX_EPOCH).ok())
                    .map(|d| d.as_nanos() as i128)
                    .unwrap_or(-1),
            ));
        }
    }
    out.sort();
    out
}

#[test]
#[ignore]
/// 子进程阶段：验收根下的全部读写目标必须密闭在根内。
fn acceptance_child_hermetic_paths() {
    let Some(root) = enter_acceptance() else {
        std::process::exit(CODE_NO_ROOT);
    };
    // 安全闸：没进验收模式就绝不允许跑后面的写入（否则会污染真实缓存）。
    assert_eq!(
        tokenscope::acceptance::root().as_deref(),
        Some(root.as_path())
    );

    let mut failures: Vec<String> = Vec::new();
    let mut checked: Vec<String> = Vec::new();

    // 1) 解析层：每个默认路径派生函数都必须在根内。
    let data = tokenscope::report::data_dir().unwrap();
    let paths: Vec<(&str, PathBuf)> = vec![
        ("data_dir", data.clone()),
        (
            "history.db",
            tokenscope::report::history_file_path(&Default::default()).unwrap(),
        ),
        (
            "pricing-index",
            tokenscope::report::pricing_index_path(None),
        ),
        ("pricing.toml", tokenscope::report::pricing_file_path(None)),
        (
            "pricing-modelsdev.json",
            tokenscope::report::modelsdev_file_path(None),
        ),
        (
            "pricing-openrouter.json",
            tokenscope::report::openrouter_file_path(None),
        ),
        (
            "view-cache.json",
            tokenscope::report::view_cache_path().unwrap(),
        ),
        (
            "settings.toml",
            tokenscope::settings::settings_path().unwrap(),
        ),
        (
            "sources/claude",
            tokenscope::source::claude::ClaudeSource::default_root().unwrap(),
        ),
        (
            "sources/codex",
            tokenscope::source::codex::CodexSource::default_root().unwrap(),
        ),
        (
            "sources/workbuddy",
            tokenscope::source::workbuddy::WorkBuddySource::default_root(
                tokenscope::model::AgentKind::WorkBuddy,
            )
            .unwrap(),
        ),
        (
            "sources/workbuddy-ai",
            tokenscope::source::workbuddy::WorkBuddySource::default_root(
                tokenscope::model::AgentKind::WorkBuddyAi,
            )
            .unwrap(),
        ),
        (
            "sources/antigravity-cli",
            tokenscope::source::antigravity_cli::AntigravityCliSource::default_root().unwrap(),
        ),
    ];
    for (label, p) in &paths {
        checked.push(format!("{label}={}", p.display()));
        if !p.starts_with(&root) {
            failures.push(format!("{label} 落在隔离根外：{}", p.display()));
        }
    }

    // 2) 真实数据目录指纹：写入前后必须完全一致。
    let real = real_data_dir();
    let before: Vec<(String, u64, i128)> = real
        .as_ref()
        .map(|d| tree_fingerprint(d))
        .unwrap_or_default();

    // 3) 实际写入：设置模板 + 采集（缓存/索引/视图）+ 日志。
    std::fs::create_dir_all(&data).unwrap();
    tokenscope::settings::ensure_toml(&tokenscope::settings::settings_path().unwrap())
        .expect("写设置模板");
    let logs = tokenscope::logging::try_init("acceptance-child");
    if logs.status.state != "ok" {
        failures.push(format!(
            "验收根内日志初始化失败：state={} 原因={:?}",
            logs.status.state, logs.status.message
        ));
    }
    let opts = isolated_summary_opts(&root, &data);
    // 默认路径派生已单独核对，真正运行管线前显式注入经核对的隔离位置。
    let report = tokenscope::report::summary(&opts).expect("验收根内采集应成功");
    checked.push(format!("summary groups={}", report.groups.len()));

    // 4) 落盘产物必须出现在根内，真实目录不得出现任何新文件。
    if !tokenscope::settings::settings_path().unwrap().exists() {
        failures.push("settings.toml 未写进隔离根".to_string());
    }
    let log_dir = data.join("logs");
    if !log_dir.exists() {
        failures.push(format!("日志目录不在隔离根内：{}", log_dir.display()));
    }
    let after: Vec<(String, u64, i128)> = real
        .as_ref()
        .map(|d| tree_fingerprint(d))
        .unwrap_or_default();
    if before != after {
        let diff_a: Vec<_> = after.iter().filter(|x| !before.contains(x)).collect();
        let diff_b: Vec<_> = before.iter().filter(|x| !after.contains(x)).collect();
        failures.push(format!(
            "真实 {} 被改动（新增 {diff_a:?} 移除 {diff_b:?}）",
            real.unwrap().display()
        ));
    }

    for c in &checked {
        println!("CHECK {c}");
    }
    if failures.is_empty() {
        println!("ACCEPTANCE_HERMETIC_OK");
        std::process::exit(CODE_OK);
    }
    for f in &failures {
        println!("ACCEPTANCE_HERMETIC_FAIL {f}");
    }
    std::process::exit(CODE_ASSERTION);
}

#[test]
#[ignore]
/// 子进程阶段：来源根未显式指定时也必须指向隔离根（哪怕目录不存在）。
fn acceptance_child_never_falls_back_to_real_sources() {
    let Some(root) = enter_acceptance() else {
        std::process::exit(CODE_NO_ROOT);
    };
    assert_eq!(
        tokenscope::acceptance::root().as_deref(),
        Some(root.as_path())
    );
    let mut failures: Vec<String> = Vec::new();

    // 默认根：必须是隔离根下路径，且该路径此刻**不存在**（准备脚本可预建）。
    use tokenscope::model::AgentKind;
    use tokenscope::report::{self, SummaryOptions};
    use tokenscope::source::claude::ClaudeSource;
    use tokenscope::source::codex::CodexSource;

    let defaults = SummaryOptions::default();
    assert!(
        defaults.source_plans.is_none()
            && [
                &defaults.claude_dir,
                &defaults.codex_dir,
                &defaults.workbuddy_dir,
                &defaults.workbuddy_ai_dir,
                &defaults.antigravity_cli_dir,
                &defaults.claude_projects_path,
            ]
            .into_iter()
            .all(Option::is_none),
        "默认采集不得带入根或映射路径覆盖值"
    );
    let claude = ClaudeSource::default_root().unwrap();
    let codex = CodexSource::default_root().unwrap();
    let workbuddy = tokenscope::source::workbuddy::WorkBuddySource::default_root(
        tokenscope::model::AgentKind::WorkBuddy,
    )
    .unwrap();
    let workbuddy_ai = tokenscope::source::workbuddy::WorkBuddySource::default_root(
        tokenscope::model::AgentKind::WorkBuddyAi,
    )
    .unwrap();
    let antigravity_cli =
        tokenscope::source::antigravity_cli::AntigravityCliSource::default_root().unwrap();
    for (label, p, relative) in [
        ("claude", &claude, "sources/claude/projects"),
        ("codex", &codex, "sources/codex/sessions"),
        ("workbuddy", &workbuddy, "sources/workbuddy/projects"),
        (
            "workbuddy-ai",
            &workbuddy_ai,
            "sources/workbuddy-ai/projects",
        ),
        (
            "antigravity-cli",
            &antigravity_cli,
            "sources/antigravity-cli",
        ),
    ] {
        if p != &root.join(relative) {
            failures.push(format!("{label} 默认根未指向隔离夹具的预定目录"));
        }
    }
    let home = dirs::home_dir().unwrap();
    if claude.starts_with(home.join(".claude")) || codex.starts_with(home.join(".codex")) {
        failures.push("来源默认根仍指向真实 ~/.claude 或 ~/.codex".to_string());
    }
    if workbuddy.starts_with(home.join(".workbuddy"))
        || workbuddy_ai.starts_with(home.join(".workbuddy-ai"))
    {
        failures.push("来源默认根仍指向真实 ~/.workbuddy 或 ~/.workbuddy-ai".to_string());
    }
    if antigravity_cli.starts_with(home.join(".gemini/antigravity-cli")) {
        failures.push("来源默认根仍指向真实 Antigravity CLI 目录".to_string());
    }
    let sessions = root.join("sources/codex/sessions");
    let archived = root.join("sources/codex/archived_sessions");
    assert_eq!(
        report::effective_source_roots(AgentKind::Codex, true, defaults.codex_dir.as_deref())
            .unwrap(),
        [sessions.clone(), archived.clone()],
        "Codex 默认采集必须同时指向隔离根内的当前和归档目录"
    );
    assert_eq!(
        CodexSource::default_roots().unwrap(),
        [sessions.clone(), archived.clone()]
    );
    // 先验证默认管线的读写路径，断言失败就退出，绝不靠采集结果倒查越界。
    let data = root.join("tokenscope");
    for (actual, relative) in [
        (report::data_dir().unwrap(), "tokenscope"),
        (
            report::history_file_path(&defaults).unwrap(),
            "tokenscope/history.db",
        ),
        (
            report::legacy_cache_file_path(&defaults),
            "tokenscope/cache.db",
        ),
        (
            report::pricing_file_path(defaults.pricing_path.as_ref()),
            "tokenscope/pricing.toml",
        ),
        (
            report::pricing_index_path(defaults.pricing_index.as_ref()),
            "tokenscope/pricing-index.json",
        ),
        (
            report::modelsdev_file_path(defaults.modelsdev_path.as_ref()),
            "tokenscope/pricing-modelsdev.json",
        ),
        (
            report::openrouter_file_path(defaults.openrouter_path.as_ref()),
            "tokenscope/pricing-openrouter.json",
        ),
        (
            ClaudeSource::default_mapping_path().unwrap(),
            "sources/claude/claude.json",
        ),
    ] {
        assert!(actual == root.join(relative), "{relative} 未重定向到隔离根");
    }
    stop_on_no_fallback_failures(&failures);

    // source_status：设置里未指定目录时，上报的生效目录也只能在隔离根内。
    let statuses = tokenscope::report::source_status(&tokenscope::settings::Settings::default())
        .expect("source_status 可读");
    if statuses.len() != tokenscope::model::AgentKind::ALL.len()
        || !statuses
            .iter()
            .any(|row| row.agent == tokenscope::model::AgentKind::AntigravityCli)
    {
        failures.push(format!(
            "source_status 应覆盖五个来源（含 Antigravity CLI），实际 {}",
            statuses.len()
        ));
    }
    for st in &statuses {
        let p = PathBuf::from(&st.dir);
        if !p.starts_with(&root) {
            failures.push(format!("source_status 上报真实来源目录：{}", st.dir));
        }
        println!(
            "CHECK source {:?} dir={} state={}",
            st.agent, st.dir, st.state
        );
    }
    stop_on_no_fallback_failures(&failures);
    // 空隔离根下采集必须读到 0 次请求（读到任何数据都说明偷看了真实来源）。
    let opts = isolated_summary_opts(&root, &data);
    let report = tokenscope::report::summary(&opts).expect("空隔离根采集应成功");
    if report.totals.requests != 0 {
        failures.push(format!(
            "空隔离根下仍读到 {} 次请求，说明读到了真实来源",
            report.totals.requests
        ));
    }
    stop_on_no_fallback_failures(&failures);

    write_codex_fixture(&sessions, "active", "2026-08-01", 17);
    write_codex_fixture(&archived, "archived", "2026-08-02", 43);
    let report = report::summary(&defaults).expect("验收根内默认 Codex 采集应成功");
    for (day, input) in [("2026-08-01", 17_u64), ("2026-08-02", 43)] {
        let group = report
            .groups
            .iter()
            .find(|g| g.key == day)
            .unwrap_or_else(|| panic!("默认 Codex 采集漏读隔离用例 {day}"));
        assert_eq!(group.requests, 1);
        assert_eq!(group.tokens.input, input);
        assert_eq!(group.tokens.output, 10_u64);
    }
    assert_eq!(report.totals.requests, 2);
    assert_eq!(report.totals.tokens.input, 60_u64);

    println!("ACCEPTANCE_NO_FALLBACK_OK");
    std::process::exit(CODE_OK);
}

fn stop_on_no_fallback_failures(failures: &[String]) {
    if failures.is_empty() {
        return;
    }
    for f in failures {
        println!("ACCEPTANCE_NO_FALLBACK_FAIL {f}");
    }
    std::process::exit(CODE_ASSERTION);
}

fn write_codex_fixture(dir: &Path, session: &str, day: &str, input: u64) {
    use serde_json::json;

    let ts = format!("{day}T10:00:00Z");
    let rows = [
        json!({
            "timestamp": ts, "type": "session_meta",
            "payload": {"id": session, "session_id": session}
        }),
        json!({
            "timestamp": ts, "type": "turn_context",
            "payload": {"turn_id": session, "model": "gpt-5.6-sol"}
        }),
        json!({
            "timestamp": ts, "type": "event_msg",
            "payload": {"type": "token_count", "info": {"last_token_usage": {
                "input_tokens": input, "output_tokens": 10, "cached_input_tokens": 0,
                "total_tokens": input + 10
            }}}
        }),
    ];
    let body: String = rows.into_iter().map(|row| format!("{row}\n")).collect();
    std::fs::create_dir_all(dir).unwrap();
    std::fs::write(dir.join(format!("rollout-{session}.jsonl")), body).unwrap();
}

fn isolated_summary_opts(root: &Path, data: &Path) -> tokenscope::report::SummaryOptions {
    assert_eq!(tokenscope::acceptance::root().as_deref(), Some(root));
    assert!(data.starts_with(root));
    tokenscope::report::SummaryOptions {
        by: tokenscope::aggregate::GroupBy::Day,
        claude_dir: Some(root.join("sources/claude/projects")),
        claude_projects_path: Some(root.join("sources/claude/claude.json")),
        codex_dir: Some(root.join("sources/codex/sessions")),
        workbuddy_dir: Some(root.join("sources/workbuddy/projects")),
        workbuddy_ai_dir: Some(root.join("sources/workbuddy-ai/projects")),
        antigravity_cli_dir: Some(root.join("sources/antigravity-cli")),
        antigravity_cli_enabled: Some(true),
        cache_dir: Some(data.to_path_buf()),
        pricing_index: Some(data.join("pricing-index.json")),
        pricing_path: Some(data.join("pricing.toml")),
        openrouter_path: Some(data.join("pricing-openrouter.json")),
        modelsdev_path: Some(data.join("pricing-modelsdev.json")),
        ..Default::default()
    }
}

/// 子进程公共入口：验收构建下按环境变量 bootstrap；返回 None = 没有合法根。
fn enter_acceptance() -> Option<PathBuf> {
    if !acceptance_supported_in_child() {
        println!("ACCEPTANCE_NOT_BUILT");
        std::process::exit(CODE_NOT_ACCEPTANCE);
    }
    match tokenscope::acceptance::bootstrap() {
        Ok(()) => tokenscope::acceptance::root(),
        Err(e) => {
            println!("BOOTSTRAP_ERROR {e}");
            None
        }
    }
}

fn acceptance_supported_in_child() -> bool {
    cfg!(feature = "acceptance")
}

// ── 父进程断言 ────────────────────────────────────────────────────

#[test]
fn native_acceptance_paths_are_hermetic() {
    if !acceptance_supported() {
        eprintln!("跳过：未启用 acceptance feature（cargo test --features acceptance 才执行）");
        return;
    }
    let root = temp_root("hermetic");
    let out = run_child("acceptance_child_hermetic_paths", Some(&root));
    let stdout = String::from_utf8_lossy(&out.stdout).to_string();
    let stderr = String::from_utf8_lossy(&out.stderr).to_string();
    assert!(
        out.status.code() == Some(CODE_OK),
        "子进程失败：code={:?}\nstdout={stdout}\nstderr={stderr}",
        out.status.code()
    );
    assert!(stdout.contains("ACCEPTANCE_HERMETIC_OK"), "{stdout}");
    // 逐项覆盖：数据目录派生的 6 个文件 + 设置 + 日志 + 两个来源根。
    for label in [
        "data_dir=",
        "history.db=",
        "pricing-index=",
        "pricing.toml=",
        "pricing-modelsdev.json=",
        "pricing-openrouter.json=",
        "view-cache.json=",
        "settings.toml=",
        "sources/claude=",
        "sources/codex=",
    ] {
        assert!(
            stdout
                .lines()
                .any(|l| l.starts_with("CHECK ") && l.contains(label)),
            "缺少 {label} 的量测记录：\n{stdout}"
        );
    }
    // 真实文件确实写在根内。
    assert!(root.join("tokenscope/settings.toml").exists());
    assert!(root.join("tokenscope/logs").exists());
    assert!(
        root.join("tokenscope/history.db").exists(),
        "用量历史库必须落在隔离根内"
    );
    // 历史库必须是有效 SQLite 且含 H01 的全部事实表（当前运行时不再
    // 生成旧 cache.db——它只是可选的只读迁移来源，全新隔离根不会创建）。
    let history = rusqlite::Connection::open_with_flags(
        root.join("tokenscope/history.db"),
        rusqlite::OpenFlags::SQLITE_OPEN_READ_ONLY,
    )
    .expect("验收根内的 history.db 必须可只读打开");
    for table in [
        "usage_events",
        "event_aliases",
        "event_origins",
        "source_files",
        "ccs_daily_usage",
        "import_runs",
        "history_meta",
    ] {
        history
            .query_row(&format!("SELECT COUNT(*) FROM {table}"), [], |r| {
                r.get::<_, i64>(0)
            })
            .unwrap_or_else(|e| panic!("历史库缺少表 {table}: {e}"));
    }
    let _ = std::fs::remove_dir_all(&root);
}

#[test]
fn acceptance_mode_never_falls_back_to_real_sources() {
    if !acceptance_supported() {
        eprintln!("跳过：未启用 acceptance feature");
        return;
    }
    let root = temp_root("no-fallback");
    let out = run_child(
        "acceptance_child_never_falls_back_to_real_sources",
        Some(&root),
    );
    let stdout = String::from_utf8_lossy(&out.stdout).to_string();
    let stderr = String::from_utf8_lossy(&out.stderr).to_string();
    assert!(
        out.status.code() == Some(CODE_OK),
        "子进程失败：code={:?}\nstdout={stdout}\nstderr={stderr}",
        out.status.code()
    );
    assert!(stdout.contains("ACCEPTANCE_NO_FALLBACK_OK"), "{stdout}");
    let _ = std::fs::remove_dir_all(&root);
}

#[test]
fn acceptance_without_root_fails_before_collection() {
    if !acceptance_supported() {
        eprintln!("跳过：未启用 acceptance feature");
        return;
    }
    // (a) 完全没有环境变量：子进程拿不到根，任何采集都不发生。
    let out = run_child("acceptance_child_never_falls_back_to_real_sources", None);
    let stdout = String::from_utf8_lossy(&out.stdout).to_string();
    assert_eq!(
        out.status.code(),
        Some(CODE_NO_ROOT),
        "缺失验收根必须在采集前就退出：\n{stdout}"
    );

    // (b) 非法值：相对路径 / 不存在的目录 / 指向真实数据目录，都要在解析阶段失败。
    let home = dirs::home_dir().unwrap();
    let bad_cases: Vec<(String, PathBuf)> = vec![
        (
            "relative".to_string(),
            PathBuf::from("relative-is-not-absolute"),
        ),
        (
            "missing".to_string(),
            std::env::temp_dir().join(format!(
                "tokenscope-no-such-{}-{}",
                std::process::id(),
                std::time::SystemTime::now()
                    .duration_since(std::time::UNIX_EPOCH)
                    .unwrap()
                    .as_nanos()
            )),
        ),
        ("real-data".to_string(), home.join(".tokenscope")),
        ("home".to_string(), home.clone()),
        // WB04：两个 WorkBuddy 真实目录（含大小写规范化别名——Windows 上
        // canonicalize 会解析真实大小写，别名必须与受保护路径判等）。
        ("real-workbuddy".to_string(), home.join(".workbuddy")),
        ("real-workbuddy-ai".to_string(), home.join(".workbuddy-ai")),
        (
            "real-workbuddy-case-alias".to_string(),
            home.join(".WORKBUDDY"),
        ),
        (
            "real-workbuddy-ai-case-alias".to_string(),
            home.join(".WORKBUDDY-AI"),
        ),
    ];
    for (label, value) in bad_cases {
        let out = run_child_with_env(&value);
        let stdout = String::from_utf8_lossy(&out.stdout).to_string();
        assert_eq!(
            out.status.code(),
            Some(CODE_NO_ROOT),
            "{label}：非法验收根必须拒绝启动\n{stdout}"
        );
        assert!(
            stdout.contains("BOOTSTRAP_ERROR"),
            "{label}：必须给出拒绝原因\n{stdout}"
        );
    }
}

/// 用任意（可能非法）验收根值跑一次子进程。
fn run_child_with_env(root: &Path) -> std::process::Output {
    let exe = std::env::current_exe().unwrap();
    let mut cmd = Command::new(exe);
    cmd.args([
        "--exact",
        "acceptance_child_never_falls_back_to_real_sources",
        "--ignored",
        "--nocapture",
    ]);
    envs_of_interest(&mut cmd);
    cmd.env(tokenscope::acceptance::ENV_ROOT, root);
    cmd.stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .output()
        .expect("启动子进程失败")
}
