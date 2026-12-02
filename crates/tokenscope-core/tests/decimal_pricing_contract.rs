//! 原始价格文本和规范金额（不依赖网络或用户价格文件）。

use serde_json::json;
use std::path::PathBuf;
use tokenscope::pricing::{INDEX_VERSION, clear_price_cache_for_tests, load_index};
use tokenscope::{
    aggregate::{GroupBy, RollupContribution, aggregate_with_rollups},
    decimal::Decimal,
    model::{AgentKind, TokenCounts},
};
use tokenscope::{modelsdev, openrouter, pricing::Pricing};

fn temp_dir(tag: &str) -> PathBuf {
    let dir = std::env::temp_dir().join(format!(
        "tokenscope-exact-pricing-{}-{tag}",
        std::process::id()
    ));
    std::fs::create_dir(&dir).unwrap();
    dir
}

#[test]
fn synced_prices_keep_distinct_19_digit_literals_and_accept_strings() {
    let temp = temp_dir("sources");
    let path = temp.join("router.json");
    let response = r#"{"data":[
      {"id":"a/low","pricing":{"prompt":0.1234567890123456789}},
      {"id":"a/equal","pricing":{"prompt":"0.1234567890123456789"}},
      {"id":"a/high","pricing":{"prompt":0.1234567890123456790}},
      {"id":"a/scale","pricing":{"prompt":"0.00000014"}}
    ]}"#;
    assert_eq!(
        openrouter::sync_with_body_for_tests(&path, response)
            .unwrap()
            .count,
        4
    );
    let saved: serde_json::Value = serde_json::from_slice(&std::fs::read(&path).unwrap()).unwrap();
    assert_eq!(
        saved["entries"][0]["prompt"],
        json!("0.1234567890123456789")
    );
    assert_eq!(saved["entries"][1]["prompt"], json!("0.123456789012345679"));
    assert_eq!(saved["entries"][2]["prompt"], saved["entries"][0]["prompt"]);
    let (prices, _) = Pricing::load(None, None, Some(&path));
    assert_eq!(
        serde_json::to_value(prices.lookup("scale").unwrap().plan.base.input).unwrap(),
        "0.14"
    );

    let path = temp.join("models.json");
    let response = r#"{"a":{"models":{
      "low":{"cost":{"input":0.1234567890123456789}},
      "equal":{"cost":{"input":"0.1234567890123456789"}},
      "high":{"cost":{"input":0.1234567890123456790}}
    }}}"#;
    assert_eq!(
        modelsdev::sync_with_body_for_tests(&path, response)
            .unwrap()
            .count,
        3
    );
    let saved: serde_json::Value = serde_json::from_slice(&std::fs::read(&path).unwrap()).unwrap();
    assert_eq!(saved["entries"][0]["input"], json!("0.1234567890123456789"));
    assert_eq!(saved["entries"][1]["input"], json!("0.123456789012345679"));
    assert_eq!(saved["entries"][2]["input"], saved["entries"][0]["input"]);
}

#[test]
fn legacy_numeric_snapshot_prices_keep_subnormal_rates() {
    let temp = temp_dir("legacy-numeric-snapshots");
    let router = temp.join("router.json");
    let dev = temp.join("models.json");
    std::fs::write(
        &router,
        r#"{"v":2,"synced_at":"t","entries":[{"id":"a/router-tiny","prompt":1e-309}]}"#,
    )
    .unwrap();
    std::fs::write(
        &dev,
        r#"{"v":4,"synced_at":"t","entries":[{"id":"b/dev-tiny","input":1e-309}]}"#,
    )
    .unwrap();
    let (pricing, warnings) = Pricing::load(None, Some(&dev), Some(&router));
    assert!(warnings.is_empty(), "{warnings:?}");
    let rate = |id| serde_json::to_value(pricing.lookup(id).unwrap().plan.base.input).unwrap();
    assert_eq!(rate("router-tiny"), "1e-303");
    assert_eq!(rate("dev-tiny"), "1e-309");
}

#[test]
fn legacy_bare_numeric_cache_plan_keeps_subnormal_rate() {
    let temp = temp_dir("legacy-numeric-index");
    let path = temp.join("pricing-index.json");
    std::fs::write(
        &path,
        r#"{"v":11,"sig":"synthetic","synced_at":"t","entries":[{
            "prefix":"tiny","display":"a/tiny","tier":2,"plan":{"base":{"input":1e-309}}
        }]}"#,
    )
    .unwrap();
    let index = load_index(&path).unwrap().unwrap();
    assert_eq!(index.v, 11, "保留旧索引的解析能力，不绕过生产版本门禁");
    let base = &index.entries[0].plan.as_ref().unwrap().base;
    assert_eq!(serde_json::to_value(&base.input).unwrap(), "1e-309");
}

#[test]
fn v12_index_reloads_a_per_million_rate_larger_than_raw_input_bound() {
    let temp = temp_dir("derived-index");
    let router = temp.join("router.json");
    let index = temp.join("pricing-index.json");
    openrouter::sync_with_body_for_tests(
        &router,
        r#"{"data":[{"id":"a/large","pricing":{"prompt":1e305}}]}"#,
    )
    .unwrap();
    let (fresh, warnings, hit) = Pricing::load_cached(None, None, Some(&router), &index);
    assert!(warnings.is_empty(), "{warnings:?}");
    assert!(!hit);
    let rate = |pricing: &Pricing| {
        serde_json::to_value(pricing.lookup("large").unwrap().plan.base.input).unwrap()
    };
    assert_eq!(rate(&fresh), "1e311");
    assert_eq!(load_index(&index).unwrap().unwrap().v, INDEX_VERSION);

    clear_price_cache_for_tests();
    let (restored, warnings, hit) = Pricing::load_cached(None, None, Some(&router), &index);
    assert!(warnings.is_empty(), "{warnings:?}");
    assert!(hit, "必须从磁盘 v12 索引恢复，而不是重新派生");
    assert_eq!(rate(&restored), rate(&fresh));
}

#[test]
fn legacy_external_subnormal_price_keeps_the_entire_model() {
    let temp = temp_dir("external-subnormal");
    let path = temp.join("pricing.toml");
    std::fs::write(
        &path,
        "[[model]]\nprefix = \"legacy\"\ninput = 1e-309\noutput = 2\n",
    )
    .unwrap();
    let (pricing, warnings) = Pricing::load(Some(&path), None, None);
    let rates = serde_json::to_value(
        pricing
            .lookup("legacy")
            .expect("旧配置整条报价应保留")
            .plan
            .base,
    )
    .unwrap();
    assert!(warnings.is_empty(), "{warnings:?}");
    assert_eq!(rates["input"], "1e-309");
    assert_eq!(rates["output"], "2");
    let quote = pricing
        .estimate(
            "legacy",
            &TokenCounts {
                output: 1_000_000,
                ..Default::default()
            },
            "2026-10-01T00:00:00Z".parse().unwrap(),
        )
        .unwrap();
    assert_eq!(quote.cost.to_string(), "2");
}

#[test]
fn toml_rates_use_raw_spans_without_losing_the_rest_of_the_file() {
    let temp = temp_dir("external");
    let path = temp.join("pricing.toml");
    std::fs::write(
        &path,
        r#"
[[model]]
prefix = "a/low"
input = 0.1234567890123456789
[[model]]
prefix = "a/high"
input = 0.1234567890123456790
[[model]]
prefix = "a/equal"
input = "0.1234567890123456789"
[[model]]
prefix = "a/bad"
input = nan
[[model]]
prefix = "a/grouped"
input = 1_000.5
[[model]]
prefix = "a/radix"
input = 0xAB_CD
output = 0o20
cache_read = 0b10000
"#,
    )
    .unwrap();
    let (pricing, _) = Pricing::load(Some(&path), None, None);
    let input = |id| serde_json::to_value(pricing.lookup(id).unwrap().plan.base.input).unwrap();
    assert_eq!(input("low"), "0.1234567890123456789");
    assert_eq!(input("high"), "0.123456789012345679");
    assert_eq!(input("low"), input("equal"));
    assert_eq!(input("grouped"), "1000.5");
    let legacy = serde_json::to_value(pricing.lookup("radix").unwrap().plan.base).unwrap();
    assert_eq!(legacy["input"], "43981");
    assert_eq!(legacy["output"], "16");
    assert_eq!(legacy["cache_read"], "16");
    assert!(pricing.lookup("bad").is_none());
}

#[test]
fn candidate_selection_distinguishes_amounts_beyond_binary_float_precision() {
    let temp = temp_dir("rank");
    let path = temp.join("pricing.toml");
    std::fs::write(
        &path,
        r#"
[[model]]
prefix = "a/exact-rank"
input = 0.1234567890123456789
[[model]]
prefix = "z/exact-rank"
input = 0.1234567890123456790
"#,
    )
    .unwrap();
    let (pricing, _) = Pricing::load(Some(&path), None, None);
    let priced = pricing
        .estimate(
            "exact-rank",
            &TokenCounts {
                input: 1_000_000,
                ..TokenCounts::default()
            },
            "2026-08-03T00:00:00Z".parse().unwrap(),
        )
        .unwrap();
    assert_eq!(priced.cost.to_string(), "0.123456789012345679");
    assert_eq!(priced.matched.unwrap().raw_key, "z/exact-rank");
}

#[test]
fn final_money_bounds_do_not_depend_on_rollup_order_or_grouping() {
    let tz = jiff::tz::TimeZone::UTC;
    let pricing = Pricing::empty();
    for (letter, expected) in [(999, Some("1.1e1000")), (1000, None)] {
        let values = [5, 5, 1].map(|x| Decimal::parse_stored(&format!("{x}e{letter}")).unwrap());
        for order in [[0, 1, 2], [1, 2, 0], [2, 0, 1]] {
            let rollups = order.map(|i| RollupContribution {
                day: "2026-08-03".into(),
                source_tz: "UTC".into(),
                app: AgentKind::ClaudeCode,
                model: format!("model-{i}"),
                tokens: TokenCounts::default(),
                requests: 1,
                source_cost_usd: Some(values[i].clone()),
                source: "synthetic".into(),
            });
            for by in [GroupBy::Day, GroupBy::Model] {
                let totals = aggregate_with_rollups(&[], &rollups, by, &tz, &pricing);
                match expected {
                    Some(text) => assert_eq!(
                        totals.unwrap().totals.total_cost_usd,
                        Some(Decimal::parse_stored(text).unwrap()),
                    ),
                    None => assert!(totals.is_err(), "{order:?} {by:?}"),
                }
            }
        }
    }
}
