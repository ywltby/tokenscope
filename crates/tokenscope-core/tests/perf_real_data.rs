//! 真实数据性能验收（默认 `#[ignore]`，不进常规套件与提交钩子）。
//!
//! 冷/热两轮全管线计时（阶段耗时由 collect_all 的 INFO 日志输出）。真实
//! 来源只读，历史库、价格与缓存路径均指向测试包装器创建的临时根。
//!
//! 显式运行（在本机有真实日志时）：
//!
//! ```text
//! TOKENSCOPE_REAL_PERF=1 python -B scripts/run_rust_tests.py -- cargo test --release --test perf_real_data -- --ignored --nocapture
//! ```

use std::time::{Instant, SystemTime, UNIX_EPOCH};

use tokenscope::aggregate::GroupBy;
use tokenscope::report::{SummaryOptions, summary};

#[test]
#[ignore = "真实数据性能验收：需显式设置 TOKENSCOPE_REAL_PERF=1"]
fn real_data_cold_warm_timing() {
    if std::env::var("TOKENSCOPE_REAL_PERF").ok().as_deref() != Some("1") {
        eprintln!("跳过：未设置 TOKENSCOPE_REAL_PERF=1");
        return;
    }
    // 阶段日志打到 stdout（--nocapture 可见）；不装文件 appender，避免与 GUI 日志混写。
    let _ = tracing_subscriber::fmt()
        .with_env_filter("info")
        .with_ansi(false)
        .with_target(true)
        .try_init();

    let dir = std::env::temp_dir().join(format!(
        "tokenscope-real-perf-{}-{}",
        std::process::id(),
        SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .unwrap()
            .as_nanos()
    ));
    std::fs::create_dir(&dir).unwrap();
    let opts = || SummaryOptions {
        workbuddy_enabled: Some(false),
        workbuddy_ai_enabled: Some(false),
        antigravity_cli_dir: Some(dir.join("no-antigravity-cli")),
        antigravity_cli_enabled: Some(false),
        cache_dir: Some(dir.clone()),
        pricing_index: Some(dir.join("pricing-index.json")),
        pricing_path: Some(dir.join("pricing.toml")),
        openrouter_path: Some(dir.join("pricing-openrouter.json")),
        modelsdev_path: Some(dir.join("pricing-modelsdev.json")),

        by: GroupBy::Day,
        ..Default::default()
    };

    let t = Instant::now();
    let cold = summary(&opts()).expect("冷轮汇总失败");
    let cold_ms = t.elapsed().as_millis();

    let t = Instant::now();
    let warm = summary(&opts()).expect("热轮汇总失败");
    let warm_ms = t.elapsed().as_millis();

    // 冷/热数字必须一致（缓存纯优化不变量，在真实数据上钉住；
    // 仅当两轮之间有活跃会话追加日志时才可能不等）。
    assert_eq!(
        cold.totals.requests, warm.totals.requests,
        "冷/热请求总数不一致（缓存命中路径数字必须与全量一致）"
    );
    assert!((cold.totals.cost_usd - warm.totals.cost_usd).abs() < 1e-9);
    assert!(cold.totals.requests > 0, "本机应有真实用量数据");

    println!(
        "冷轮（全量解析入库）: {cold_ms} ms / 热轮（缓存命中）: {warm_ms} ms / 请求 {} / 费用 ${:.4}",
        warm.totals.requests, warm.totals.cost_usd
    );
}
