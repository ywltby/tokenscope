//! F07（修复后复核 Task 1）：价格索引冷启动回归必须在**独立子进程**中
//! 经过真实磁盘链路。
//!
//! 背景：`load_cached` 有进程内缓存 PRICE_CACHE——同进程单测第一次调用
//! 后内存已持有结果，篡改磁盘索引再调 `load_cached` 只会命中内存，
//! "必须失效重建"的断言单独运行必失败；此前整套测试通过依赖其他并行
//! 测试碰巧替换全局缓存。本文件用集成测试可执行文件的隔离子进程模式：
//! 父进程编排阶段并经 serde 篡改磁盘索引，子进程运行真实加载链并断言；
//! 每个子进程退出码必须为 0，失败不得当通过。

use std::path::PathBuf;
use std::process::Command;

use tokenscope::decimal::Decimal;
use tokenscope::pricing::{
    INDEX_VERSION, IndexEntry, PricePlan, PriceRates, Pricing, PricingIndex, RateSpec, load_index,
    save_index,
};

const STAGE_ENV: &str = "TOKENSCOPE_IDX_RESTART_STAGE";
const DIR_ENV: &str = "TOKENSCOPE_IDX_RESTART_DIR";

/// OpenRouter 快照：prompt 2e-6、completion 3e-6、cache_read 5e-7、
/// cache_write 0（USD/token → USD/M：读 0.5、写 0）。
const OR_SNAPSHOT: &str = r#"{"v":2,"synced_at":"t","entries":[
    {"id":"or/model","name":null,
     "prompt":0.000002,"completion":0.000003,
     "cache_read":0.0000005,"cache_write":0}
]}"#;

const EXTERNAL_TOML: &str = "[[model]]\nprefix = \"m\"\ninput = 2.0\noutput = 1.0\n";

fn dec(value: &str) -> Decimal {
    Decimal::parse_input(value).unwrap()
}

fn fresh_dir(tag: &str) -> PathBuf {
    let d = std::env::temp_dir().join(format!(
        "tokenscope-idx-restart-{tag}-{}-{}",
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

fn write(dir: &std::path::Path, name: &str, body: &str) -> std::path::PathBuf {
    let p = dir.join(name);
    std::fs::write(&p, body).unwrap();
    p
}

/// 子进程取父进程传入的 fixture 目录；缺失即 panic——禁止回落默认数据目录。
fn child_dir() -> PathBuf {
    std::env::var_os(DIR_ENV)
        .map(PathBuf::from)
        .unwrap_or_else(|| panic!("子进程必须由父进程通过 {DIR_ENV} 传入隔离目录"))
}

/// 以隔离子进程运行阶段：同一测试可执行文件、`--exact` 只选本测试、
/// 环境只传阶段名与 fixture 目录。退出码非 0 即父进程断言失败。
fn run_stage(self_test: &str, stage: &str, dir: &std::path::Path) {
    let exe = std::env::current_exe().unwrap();
    let out = Command::new(&exe)
        .args(["--exact", self_test, "--nocapture"])
        .env(STAGE_ENV, stage)
        .env(DIR_ENV, dir)
        .output()
        .expect("启动索引回归子进程失败");
    assert!(
        out.status.success(),
        "子进程阶段 {stage} 退出码 {:?}——失败不得继续当通过\n--- stdout ---\n{}\n--- stderr ---\n{}",
        out.status.code(),
        String::from_utf8_lossy(&out.stdout),
        String::from_utf8_lossy(&out.stderr),
    );
}

/// R01 冷启动回归：旧语义索引（有效签名、缓存价被错误置 Unknown）必须
/// 被拒绝并按来源重建；重建出的当前版索引在另一个新进程中可命中且价格
/// 一致。全程三个独立子进程 + 父进程 serde 篡改，磁盘链路真实经过。
/// F04 Task 4 起索引 v7 仅接受当前版本：旧 v6（含 v4/v5）一律拒绝——
/// fixture 篡改版本 = 6 覆盖"拒绝旧 v6 派生错误"。
#[test]
fn test_pricing_index_rebuilds_stale_cache_rates() {
    match std::env::var(STAGE_ENV).ok().as_deref() {
        None => {
            let dir = fresh_dir("r01");
            write(&dir, "pricing-openrouter.json", OR_SNAPSHOT);
            let index = dir.join("pricing-index.json");
            let name = "test_pricing_index_rebuilds_stale_cache_rates";
            // 阶段 1：seed 子进程从合法来源生成有效签名索引
            run_stage(name, "seed", &dir);
            assert!(index.exists(), "seed 子进程必须写出索引文件");
            // 阶段 2：父进程经 serde 把索引篡改为旧 v6 语义（同 sig）
            let mut stale: PricingIndex = load_index(&index).unwrap().unwrap();
            stale.v = 6;
            for e in &mut stale.entries {
                e.plan = Some(PricePlan {
                    base: PriceRates {
                        input: RateSpec::Fixed(dec("2.0")),
                        output: RateSpec::Fixed(dec("3.0")),
                        cache_write: RateSpec::Unknown,
                        cache_read: RateSpec::Unknown,
                        cache_write_tiers: None,
                    },
                    ..Default::default()
                });
                e.input = Some(dec("2.0"));
                e.output = Some(dec("3.0"));
                e.cache_write = None;
                e.cache_read = None;
            }
            save_index(&index, &stale).unwrap();
            // 阶段 3：新进程冷加载——必须失效重建出正确缓存价
            run_stage(name, "cold_rebuild", &dir);
            // 阶段 4：再一个新进程——干净 v6 索引可命中且价格一致
            run_stage(name, "readable", &dir);
            let _ = std::fs::remove_dir_all(&dir);
        }
        Some("seed") => {
            let dir = child_dir();
            let snap = dir.join("pricing-openrouter.json");
            let index = dir.join("pricing-index.json");
            let (p, warnings, hit) = Pricing::load_cached(None, None, Some(&snap), &index);
            assert!(warnings.is_empty(), "{warnings:?}");
            assert!(!hit, "首次加载必须从来源重建");
            assert_eq!(
                p.lookup("model").unwrap().plan.base.cache_read,
                RateSpec::Fixed(dec("0.5")),
                "OR 数值缓存价必须保留（0.0000005 USD/token → 0.5 USD/M）"
            );
            assert!(index.exists(), "load_cached 必须写出索引文件");
        }
        Some("cold_rebuild") => {
            let dir = child_dir();
            let snap = dir.join("pricing-openrouter.json");
            let index = dir.join("pricing-index.json");
            let (p, _, hit) = Pricing::load_cached(None, None, Some(&snap), &index);
            assert!(!hit, "旧 v6 语义索引必须失效重建（真实磁盘读取路径）");
            assert_eq!(
                p.lookup("model").unwrap().plan.base.cache_read,
                RateSpec::Fixed(dec("0.5")),
                "重建后必须从快照恢复数值缓存价"
            );
        }
        Some("readable") => {
            let dir = child_dir();
            let snap = dir.join("pricing-openrouter.json");
            let index = dir.join("pricing-index.json");
            let (p, _, hit) = Pricing::load_cached(None, None, Some(&snap), &index);
            assert!(hit, "重建出的当前版索引在新进程中应命中");
            assert_eq!(
                p.lookup("model").unwrap().plan.base.cache_read,
                RateSpec::Fixed(dec("0.5"))
            );
        }
        other => panic!("未知阶段 {other:?}"),
    }
}

/// R06 冷启动回归：有效签名的**当前版本**索引携带非法数值（-5）不得被
/// 静默接受——新进程必须按来源重建并恢复合法价；重建后的干净索引可命中。
#[test]
fn test_invalid_price_cannot_survive_index_load() {
    match std::env::var(STAGE_ENV).ok().as_deref() {
        None => {
            let dir = fresh_dir("r06");
            write(&dir, "pricing.toml", EXTERNAL_TOML);
            let index = dir.join("pricing-index.json");
            let name = "test_invalid_price_cannot_survive_index_load";
            run_stage(name, "seed", &dir);
            assert!(index.exists(), "seed 子进程必须写出索引文件");
            // 父进程篡改：当前版本索引 plan 内 input=-5（有效签名）
            let mut bad: PricingIndex = load_index(&index).unwrap().unwrap();
            assert_eq!(
                bad.v, INDEX_VERSION,
                "fixture 依赖当前索引版本，版本变更时需同步更新本测试"
            );
            for e in &mut bad.entries {
                e.plan.as_mut().unwrap().base.input = RateSpec::Fixed(dec("-5.0"));
            }
            save_index(&index, &bad).unwrap();
            run_stage(name, "cold_rebuild", &dir);
            run_stage(name, "readable", &dir);
            let _ = std::fs::remove_dir_all(&dir);
        }
        Some("seed") => {
            let dir = child_dir();
            let toml = dir.join("pricing.toml");
            let index = dir.join("pricing-index.json");
            let (p, warnings, hit) = Pricing::load_cached(Some(&toml), None, None, &index);
            assert!(warnings.is_empty(), "{warnings:?}");
            assert!(!hit, "首次加载必须从来源重建");
            assert_eq!(
                p.lookup("m").unwrap().plan.base.input,
                RateSpec::Fixed(dec("2.0"))
            );
        }
        Some("cold_rebuild") => {
            let dir = child_dir();
            let toml = dir.join("pricing.toml");
            let index = dir.join("pricing-index.json");
            let (p, _, hit) = Pricing::load_cached(Some(&toml), None, None, &index);
            assert!(!hit, "含非法数值的当前版索引必须触发重建（真实磁盘路径）");
            assert_eq!(
                p.lookup("m").unwrap().plan.base.input,
                RateSpec::Fixed(dec("2.0")),
                "重建后从来源恢复合法价"
            );
        }
        Some("readable") => {
            let dir = child_dir();
            let toml = dir.join("pricing.toml");
            let index = dir.join("pricing-index.json");
            let (p, _, hit) = Pricing::load_cached(Some(&toml), None, None, &index);
            assert!(hit, "重建出的干净索引在新进程中应命中");
            assert_eq!(
                p.lookup("m").unwrap().plan.base.input,
                RateSpec::Fixed(dec("2.0"))
            );
        }
        other => panic!("未知阶段 {other:?}"),
    }
}

/// SF03 冷启动回归：旧版本（v7）索引可能永久记住"无告警的读取失败产物"
/// （旧签名仅 mtime/size）。新进程必须拒绝旧版索引、按来源重建并写出
/// 当前版索引——用户不改文件长度/时间戳也能恢复。
#[test]
fn restart_rejects_legacy_degraded_index() {
    match std::env::var(STAGE_ENV).ok().as_deref() {
        None => {
            let dir = fresh_dir("sf03-legacy");
            write(&dir, "pricing.toml", EXTERNAL_TOML);
            let index = dir.join("pricing-index.json");
            // 父进程伪造 v7 旧索引：签名任意（旧格式），条目价格故意错误。
            let legacy = PricingIndex {
                v: 7,
                sig: "legacy-mtime-size-sig".to_string(),
                synced_at: "t".to_string(),
                warnings: Vec::new(),
                entries: vec![IndexEntry {
                    prefix: "m".to_string(),
                    display: "m".to_string(),
                    name: None,
                    tier: 0,
                    plan: Some(PricePlan {
                        base: PriceRates {
                            input: RateSpec::Fixed(dec("99.0")),
                            output: RateSpec::Fixed(dec("99.0")),
                            ..Default::default()
                        },
                        ..Default::default()
                    }),
                    input: Some(dec("99.0")),
                    output: Some(dec("99.0")),
                    cache_write: None,
                    cache_read: None,
                }],
            };
            save_index(&index, &legacy).unwrap();
            let name = "restart_rejects_legacy_degraded_index";
            run_stage(name, "legacy_rejected", &dir);
            // 重建后写出的当前版索引在新进程可命中。
            run_stage(name, "current_hit", &dir);
            let _ = std::fs::remove_dir_all(&dir);
        }
        Some("legacy_rejected") => {
            let dir = child_dir();
            let toml = dir.join("pricing.toml");
            let index = dir.join("pricing-index.json");
            let (p, warnings, hit) = Pricing::load_cached(Some(&toml), None, None, &index);
            assert!(!hit, "旧 v7 索引必须拒绝（版本失效重建）");
            assert!(
                warnings.is_empty(),
                "按来源重建后不得残留降级告警: {warnings:?}"
            );
            assert_eq!(
                p.lookup("m").unwrap().plan.base.input,
                RateSpec::Fixed(dec("2.0")),
                "内容必须来自来源而非旧索引的错误条目"
            );
            let reloaded = load_index(&index).unwrap().unwrap();
            assert_eq!(reloaded.v, INDEX_VERSION, "重建必须写出当前版索引");
        }
        Some("current_hit") => {
            let dir = child_dir();
            let toml = dir.join("pricing.toml");
            let index = dir.join("pricing-index.json");
            let (p, _, hit) = Pricing::load_cached(Some(&toml), None, None, &index);
            assert!(hit, "重建出的当前版索引在新进程中应命中");
            assert_eq!(
                p.lookup("m").unwrap().plan.base.input,
                RateSpec::Fixed(dec("2.0"))
            );
        }
        other => panic!("未知阶段 {other:?}"),
    }
}

/// 同进程正常重复加载仍命中内存——生产缓存策略不变、不为测试修改。
/// 两次调用在同一测试函数内连续执行，不存在被其他测试插入清缓存的窗口。
#[test]
fn test_same_process_repeated_load_hits_memory() {
    let dir = fresh_dir("mem");
    let snap = write(&dir, "pricing-openrouter.json", OR_SNAPSHOT);
    let index = dir.join("pricing-index.json");
    let (_p1, _, hit1) = Pricing::load_cached(None, None, Some(&snap), &index);
    assert!(!hit1, "同进程首次加载应从来源重建");
    let (p2, _, hit2) = Pricing::load_cached(None, None, Some(&snap), &index);
    assert!(hit2, "同进程同签名重复加载必须命中进程内缓存");
    assert_eq!(
        p2.lookup("model").unwrap().plan.base.cache_read,
        RateSpec::Fixed(dec("0.5"))
    );
    let _ = std::fs::remove_dir_all(&dir);
}

/// 2026-11-14（升级起点分组方案 A 的配套证明）：v0.9.0 用户升级到当前版
/// 后，磁盘上遗留的 **v10** 价格索引（pricing_index 10→11 的真实升级路径）
/// 必须被拒绝读取、按来源离线重建为当前版索引，且重建价格与重启后价格
/// 一致——用户不需要清库、重扫或手改价格文件。全程三个独立子进程走真实
/// 磁盘链路；不改历史事实（索引文件是派生缓存，非历史库）。
#[test]
fn restart_rejects_v10_index_and_rebuilds_consistent_prices() {
    match std::env::var(STAGE_ENV).ok().as_deref() {
        None => {
            let dir = fresh_dir("v10-upgrade");
            write(&dir, "pricing-openrouter.json", OR_SNAPSHOT);
            let index = dir.join("pricing-index.json");
            // 父进程伪造 v10 索引（0.9.0 版本格式）：v=10、条目为 v10 时代
            // 的合法语义（数值价齐全），签名按旧规则写（内容无关紧要——
            // 版本不符即拒读）。缓存写分档在 v10 索引里已存在（N18 v10 起
            // 进入 PricePlan），这里给 None 的扁平字段即可。
            let v10 = PricingIndex {
                v: 10,
                sig: "v10-signature-from-previous-version".to_string(),
                synced_at: "t".to_string(),
                warnings: Vec::new(),
                entries: vec![IndexEntry {
                    prefix: "model".to_string(),
                    display: "model".to_string(),
                    name: None,
                    tier: 0,
                    plan: Some(PricePlan {
                        base: PriceRates {
                            input: RateSpec::Fixed(dec("2.0")),
                            output: RateSpec::Fixed(dec("3.0")),
                            cache_write: RateSpec::Fixed(dec("0.0")),
                            cache_read: RateSpec::Fixed(dec("0.5")),
                            cache_write_tiers: None,
                        },
                        ..Default::default()
                    }),
                    input: Some(dec("2.0")),
                    output: Some(dec("3.0")),
                    cache_write: Some(dec("0.0")),
                    cache_read: Some(dec("0.5")),
                }],
            };
            save_index(&index, &v10).unwrap();
            let name = "restart_rejects_v10_index_and_rebuilds_consistent_prices";
            // 阶段 1：升级后的首个新进程——拒读 v10、按来源重建 v11。
            run_stage(name, "v10_rejected", &dir);
            // 阶段 2：再一个新进程——v11 索引命中且价格与阶段 1 一致。
            run_stage(name, "rebuild_hit", &dir);
            let _ = std::fs::remove_dir_all(&dir);
        }
        Some("v10_rejected") => {
            let dir = child_dir();
            let snap = dir.join("pricing-openrouter.json");
            let index = dir.join("pricing-index.json");
            let (p, warnings, hit) = Pricing::load_cached(None, None, Some(&snap), &index);
            assert!(!hit, "v10 索引必须拒绝读取（版本失效重建）");
            assert!(
                warnings.is_empty(),
                "按来源重建后不得残留降级告警: {warnings:?}"
            );
            // 价格来自来源快照（OR_SNAPSHOT），不是 v10 索引里的旧条目。
            assert_eq!(
                p.lookup("model").unwrap().plan.base.cache_read,
                RateSpec::Fixed(dec("0.5")),
                "重建后缓存读必须与来源一致（0.5 USD/M）"
            );
            assert_eq!(
                p.lookup("model").unwrap().plan.base.cache_write,
                RateSpec::Fixed(dec("0.0")),
                "重建后缓存写必须与来源一致（显式 0）"
            );
            let reloaded = load_index(&index).unwrap().unwrap();
            assert_eq!(reloaded.v, INDEX_VERSION, "重建必须写出当前版索引（v11）");
        }
        Some("rebuild_hit") => {
            let dir = child_dir();
            let snap = dir.join("pricing-openrouter.json");
            let index = dir.join("pricing-index.json");
            let (p, _, hit) = Pricing::load_cached(None, None, Some(&snap), &index);
            assert!(hit, "重建出的 v11 索引在新进程中应命中");
            // 重启后价格与重建时一致——升级路径不改变价格读数。
            assert_eq!(
                p.lookup("model").unwrap().plan.base.cache_read,
                RateSpec::Fixed(dec("0.5"))
            );
            assert_eq!(
                p.lookup("model").unwrap().plan.base.cache_write,
                RateSpec::Fixed(dec("0.0"))
            );
        }
        other => panic!("未知阶段 {other:?}"),
    }
}

/// F05 冷启动回归：plan=null、**扁平字段**携带非法数值（input=-5）的当前
/// 版索引不得被静默接受——恢复入口必须先把扁平字段归一成完整计划再校验，
/// 任一条目非法 → 整份索引按来源重建；显式 0 的合法扁平条目不受影响。
#[test]
fn test_invalid_flat_rate_in_current_index_forces_rebuild() {
    /// 外置来源：m 正常；m0 带**显式 0**（cache_write 免费，合法）。
    const TWO_MODEL_TOML: &str = "[[model]]\nprefix = \"m\"\ninput = 2.0\noutput = 1.0\n\n\
[[model]]\nprefix = \"m0\"\ninput = 2.0\noutput = 1.0\ncache_write = 0.0\n";

    match std::env::var(STAGE_ENV).ok().as_deref() {
        None => {
            let dir = fresh_dir("f05");
            write(&dir, "pricing.toml", TWO_MODEL_TOML);
            let index = dir.join("pricing-index.json");
            let name = "test_invalid_flat_rate_in_current_index_forces_rebuild";
            // 阶段 1：seed 生成有效签名的当前版索引
            run_stage(name, "seed", &dir);
            // 阶段 2：父进程把 m 的条目改成 plan=null + 扁平 input=-5
            let mut bad: PricingIndex = load_index(&index).unwrap().unwrap();
            let e = bad
                .entries
                .iter_mut()
                .find(|e| e.prefix == "m")
                .expect("seed 索引必含 m 条目");
            e.plan = None;
            e.input = Some(dec("-5.0"));
            e.output = Some(dec("1.0"));
            e.cache_write = None;
            e.cache_read = None;
            save_index(&index, &bad).unwrap();
            // 阶段 3：新进程冷加载——扁平非法必须触发整份重建
            run_stage(name, "cold_rebuild", &dir);
            // 阶段 4：重建后的干净索引上，把 m0 改成扁平显式 0（合法）
            // → 新进程必须照常命中且保留 Fixed(0)，不得误判非法。
            let mut zero: PricingIndex = load_index(&index).unwrap().unwrap();
            let e = zero
                .entries
                .iter_mut()
                .find(|e| e.prefix == "m0")
                .expect("seed 索引必含 m0 条目");
            e.plan = None;
            e.input = Some(dec("2.0"));
            e.output = Some(dec("1.0"));
            e.cache_write = Some(dec("0.0"));
            e.cache_read = None;
            save_index(&index, &zero).unwrap();
            run_stage(name, "flat_zero_ok", &dir);
            let _ = std::fs::remove_dir_all(&dir);
        }
        Some("seed") => {
            let dir = child_dir();
            let toml = dir.join("pricing.toml");
            let index = dir.join("pricing-index.json");
            let (p, warnings, hit) = Pricing::load_cached(Some(&toml), None, None, &index);
            assert!(warnings.is_empty(), "{warnings:?}");
            assert!(!hit);
            assert_eq!(
                p.lookup("m").unwrap().plan.base.input,
                RateSpec::Fixed(dec("2.0"))
            );
            assert_eq!(
                p.lookup("m0").unwrap().plan.base.cache_write,
                RateSpec::Fixed(dec("0.0"))
            );
        }
        Some("cold_rebuild") => {
            let dir = child_dir();
            let toml = dir.join("pricing.toml");
            let index = dir.join("pricing-index.json");
            let (p, _, hit) = Pricing::load_cached(Some(&toml), None, None, &index);
            assert!(!hit, "扁平字段非法的当前版索引必须触发整份重建");
            assert_eq!(
                p.lookup("m").unwrap().plan.base.input,
                RateSpec::Fixed(dec("2.0")),
                "重建后从来源恢复合法价"
            );
            assert_eq!(
                p.lookup("m0").unwrap().plan.base.cache_write,
                RateSpec::Fixed(dec("0.0"))
            );
        }
        Some("flat_zero_ok") => {
            let dir = child_dir();
            let toml = dir.join("pricing.toml");
            let index = dir.join("pricing-index.json");
            let (p, _, hit) = Pricing::load_cached(Some(&toml), None, None, &index);
            assert!(hit, "扁平显式 0 是合法条目，不得触发重建");
            assert_eq!(
                p.lookup("m0").unwrap().plan.base.cache_write,
                RateSpec::Fixed(dec("0.0")),
                "显式 0（免费）经扁平恢复后仍须保留"
            );
        }
        other => panic!("未知阶段 {other:?}"),
    }
}
