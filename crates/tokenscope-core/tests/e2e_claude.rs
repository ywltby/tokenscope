//! 端到端：合成 fixture 目录 → report 管线 → 结构断言（CLI 渲染层已随 CLI 移除）。
//! 数字期望全部为手算固定值，与 M1 plan 不变量一一对应。

use std::path::PathBuf;

use tokenscope::aggregate::GroupBy;
use tokenscope::decimal::Decimal;
use tokenscope::model::AgentKind;
use tokenscope::report::{SummaryOptions, SummaryReport, summary};
use tokenscope::source::claude::ClaudeSource;
use tokenscope::source::{Collection, Source};

fn fixture(agent: &str, p: &str) -> PathBuf {
    std::path::Path::new(env!("CARGO_MANIFEST_DIR"))
        .join("tests/fixtures")
        .join(agent)
        .join(p)
}

fn basic() -> Collection {
    ClaudeSource::new(fixture("claude", "basic"))
        .collect()
        .unwrap()
}

/// 密闭性（2026-10-05 修复）：缓存/索引一律进临时目录。此前默认落真实
/// `~/.tokenscope/cache.db`，测试套件每跑一遍就把用户缓存 purge 成 fixture，
/// GUI 每次启动都全量冷扫描（分钟级加载）。
///
/// 2026-10-07 修复：同一进程内多个测试并行调用本函数，仅用 pid 命名会让
/// 它们共享同一目录，一个线程 `summary()` 打开 `pricing.toml` 时另一线程
/// `fs::write` 同一路径 → Windows 共享冲突（PermissionDenied）。加进程内
/// 单调计数器保证每次调用得到独立目录。
fn hermetic_dir() -> PathBuf {
    use std::sync::atomic::{AtomicUsize, Ordering};
    static SEQ: AtomicUsize = AtomicUsize::new(0);
    let n = SEQ.fetch_add(1, Ordering::Relaxed);
    std::env::temp_dir().join(format!(
        "tokenscope-e2e-claude-{}-{}-{}",
        std::process::id(),
        n,
        std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .unwrap()
            .as_nanos()
    ))
}

/// 只走 Claude 源的 report 管线（agent 过滤，codex 目录不会触达）。
fn claude_report(by: GroupBy) -> SummaryReport {
    let dir = hermetic_dir();
    // Task 1：内置表已删除——外置 TOML 提供与旧内置同值的 sonnet 价。
    let pricing = dir.join("pricing.toml");
    std::fs::create_dir_all(&dir).unwrap();
    std::fs::write(
        &pricing,
        r#"
[[model]]
prefix = "claude-sonnet-4-5"
input = 3.0
output = 15.0
cache_write = 3.75
cache_read = 0.3
"#,
    )
    .unwrap();
    summary(&SummaryOptions {
        workbuddy_enabled: Some(false),
        workbuddy_ai_enabled: Some(false),
        antigravity_cli_dir: Some(dir.join("cache").join("no-antigravity-cli")),
        antigravity_cli_enabled: Some(false),

        by,
        agent: Some(AgentKind::ClaudeCode),
        claude_dir: Some(fixture("claude", "basic")),
        cache_dir: Some(dir.join("cache")),
        pricing_index: Some(dir.join("pricing-index.json")),
        pricing_path: Some(pricing),
        // 固定指向不存在的快照，测试不依赖真实 ~/.tokenscope 状态
        openrouter_path: Some(dir.join("cache").join("pricing-openrouter.json")),
        modelsdev_path: Some(dir.join("cache").join("pricing-modelsdev.json")),
        ..Default::default()
    })
    .unwrap()
}

#[test]
fn test_e2e_summary_collection() {
    let col = basic();
    // 采集口径：2 个 jsonl、11 行、6 个未去重事件（M4 起去重上移到 report 层；
    // H02 起子代理用量不再排除）。
    assert_eq!(col.stats.files_scanned, 2);
    assert_eq!(col.stats.lines_seen, 11);
    assert_eq!(col.stats.events, 6);
    assert_eq!(col.stats.duplicates_dropped, 0);
    assert_eq!(col.stats.bad_lines, 3);
    assert_eq!(col.stats.skipped_sidechain, 0, "H02：子代理用量并入");
    assert_eq!(col.stats.skipped_synthetic, 1);
    assert!(col.warnings.is_empty());
}

#[test]
fn test_e2e_summary_struct() {
    let r = claude_report(GroupBy::Day);
    assert_eq!(r.timezone, "Asia/Shanghai");
    let groups = &r.groups;
    // groups 含末尾合计行（渲染层之前由 CLI 剥离，现在由消费方处理）
    assert_eq!(groups.len(), 3);

    let d1 = &groups[0];
    assert_eq!(d1.key, "2026-07-17");
    assert_eq!(d1.requests, 1);
    assert_eq!(d1.tokens.input, 1000);
    assert_eq!(d1.tokens.output, 200);
    assert_eq!(d1.tokens.cache_write, 5000);
    assert_eq!(d1.tokens.cache_read, 10000);
    assert_eq!(d1.cost_usd, Decimal::parse_input("0.02775").unwrap());
    assert!(!d1.unknown_pricing);

    let d2 = &groups[1];
    assert_eq!(d2.key, "2026-07-18", "UTC 16:01 应落本地次日");
    assert_eq!(d2.requests, 3, "H02：子代理请求一并计入");
    assert_eq!(d2.tokens.input, 1199);
    assert_eq!(d2.tokens.output, 1149);
    assert!(d2.unknown_pricing);
    assert_eq!(d2.unknown_tokens.input, 100);
    assert_eq!(d2.unknown_tokens.output, 50);
    // 0.0018（免费模型 0 + sonnet 去重后 100/100）+ 子代理 999/999 @ 3/15
    assert_eq!(d2.cost_usd, Decimal::parse_input("0.019782").unwrap());

    let t = &r.totals;
    assert_eq!(t.requests, 4);
    assert_eq!(t.tokens.input, 2199);
    assert_eq!(t.tokens.output, 1349);
    assert_eq!(t.tokens.cache_write, 5000);
    assert_eq!(t.tokens.cache_read, 10000);
    assert_eq!(t.unknown_tokens.input, 100);
    assert_eq!(t.cost_usd, Decimal::parse_input("0.047532").unwrap());

    assert_eq!(r.sources[0].stats.duplicates_dropped, 2);
    assert_eq!(r.sources[0].stats.bad_lines, 3);
    assert_eq!(r.sources[0].stats.skipped_sidechain, 0);
    assert_eq!(r.sources[0].stats.skipped_synthetic, 1);
}

#[test]
fn test_e2e_summary_dimensions() {
    // 模型维度（末行为合计）：MP04 起 key 是等价身份键、label 是展示名。
    let rm = claude_report(GroupBy::Model);
    let keys: Vec<&str> = rm.groups.iter().map(|g| g.key.as_str()).collect();
    assert_eq!(keys, ["claudesonnet4520250929", "tencent/hy3", "合计"]);
    let labels: Vec<&str> = rm
        .groups
        .iter()
        .map(|g| g.label.as_deref().unwrap_or(""))
        .collect();
    assert_eq!(
        labels,
        ["Claude Sonnet 4.5", "Hy3", ""],
        "公开规范目录给出该日期模型的发布方名称；合计无 label"
    );
    assert_eq!(rm.groups[0].requests, 3, "同模型组含子代理请求");
    assert_eq!(rm.groups[0].tokens.input, 2099);
    assert!(rm.groups[1].unknown_pricing);

    // 项目维度
    let rp = claude_report(GroupBy::Project);
    let keys: Vec<&str> = rp.groups.iter().map(|g| g.key.as_str()).collect();
    assert_eq!(keys, ["proj-alpha", "proj-beta", "合计"]);
    assert_eq!(rp.groups[0].requests, 2);
    assert_eq!(rp.groups[1].requests, 2, "子代理请求计入所属项目");
}

#[test]
fn test_e2e_summary_json_roundtrip() {
    // GUI invoke 走 serde 序列化（与 CLI 渲染无关）
    let r = claude_report(GroupBy::Day);
    let v: serde_json::Value = serde_json::from_str(&serde_json::to_string(&r).unwrap()).unwrap();
    assert_eq!(v["timezone"], "Asia/Shanghai");
    assert_eq!(v["sources"][0]["agent"], "claude-code");
    assert_eq!(v["groups"].as_array().unwrap().len(), 3);
    assert_eq!(v["groups"][0]["key"], "2026-07-17");
    assert_eq!(v["groups"][0]["tokens"]["input"], 1000);
    assert_eq!(v["totals"]["requests"], 4);
    // 末行为合计行（结构体序列化含它；GUI 渲染层自行跳过）
    assert_eq!(v["groups"][2]["key"], "合计");
    assert_eq!(v["sources"][0]["stats"]["duplicates_dropped"], 2);
    assert_eq!(v["sources"][0]["stats"]["bad_lines"], 3);
    assert_eq!(v["sources"][0]["stats"]["skipped_sidechain"], 0);
    assert_eq!(v["sources"][0]["stats"]["skipped_synthetic"], 1);
}
