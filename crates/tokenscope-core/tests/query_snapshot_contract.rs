//! SF04（安全与数据一致性审查 Task 4）：查询快照分页契约。
//!
//! 不变量（docs/stats-semantics.md §3.5/§3.6）：
//! 1. 同一 query 会话内，total/排序/游标/价格修订/费用恒定——日志追加、
//!    删除、价格文件变化都只影响**新** query，旧 query 完整遍历不重不漏；
//! 2. 游标 v2 绑定 query_id/主指纹/下钻指纹/行位置：过期、外会话、旧
//!    磁盘视图（v1 游标）一律结构化拒绝（query_expired / 游标非法），
//!    绝不静默换第一页或新采集结果；
//! 3. summary 与 events 共享同一会话上下文（同 query_id、同价格修订、
//!    数字同源）；
//! 4. 会话注册表按空闲 TTL/容量淘汰，淘汰后旧游标显式过期（可注入时钟
//!    驱动，不用 sleep 猜时序）。
//!
//! 全部使用合成日志与临时目录（cache_dir/pricing_index 显式注入），
//! 不触碰真实 ~/.tokenscope 与 agent 日志。

use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicU32, Ordering};

use tokenscope::aggregate::GroupBy;
use tokenscope::decimal::Decimal;
use tokenscope::query;
use tokenscope::report::{EventFilter, SummaryOptions};

static SEQ: AtomicU32 = AtomicU32::new(0);

/// 本文件全部测试共享进程级会话注册表（clear/backdate 是全局操作）：
/// 串行执行，避免并行测试互相清掉对方的活跃会话。
static SERIAL: std::sync::Mutex<()> = std::sync::Mutex::new(());

fn serial() -> std::sync::MutexGuard<'static, ()> {
    SERIAL.lock().unwrap_or_else(|e| e.into_inner())
}

fn hermetic(tag: &str) -> PathBuf {
    let n = SEQ.fetch_add(1, Ordering::Relaxed);
    let d = std::env::temp_dir().join(format!(
        "tokenscope-query-snap-{tag}-{}-{n}-{}",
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

/// 合成 codex 日志目录：可变 fixture（测试中途修改触发"日志变化"）。
fn write_codex_log(root: &Path, body: &str) -> PathBuf {
    let day = root.join("2026").join("07").join("17");
    std::fs::create_dir_all(&day).unwrap();
    let f = day.join("rollout-snap.jsonl");
    std::fs::write(&f, body).unwrap();
    f
}

fn opts(dir: &Path, codex_root: &Path) -> SummaryOptions {
    SummaryOptions {
        workbuddy_enabled: Some(false),
        workbuddy_ai_enabled: Some(false),
        antigravity_cli_dir: Some(dir.join("cache").join("no-antigravity-cli")),
        antigravity_cli_enabled: Some(false),

        by: GroupBy::Day,
        claude_dir: Some(dir.join("no-claude")),
        codex_dir: Some(codex_root.to_path_buf()),
        cache_dir: Some(dir.join("cache")),
        pricing_index: Some(dir.join("pricing-index.json")),
        pricing_path: Some(dir.join("pricing.toml")),
        openrouter_path: Some(dir.join("cache").join("pricing-openrouter.json")),
        modelsdev_path: Some(dir.join("cache").join("pricing-modelsdev.json")),
        tz: Some("Asia/Shanghai".to_string()),
        ..Default::default()
    }
}

/// 同一秒三条同键（ts+rid 相同）事件的 fixture——组内 seq 决序。
const SAME_TS_BODY: &str = "\
{\"timestamp\":\"2026-07-17T16:00:00.000Z\",\"type\":\"session_meta\",\"payload\":{\"id\":\"s1\",\"session_id\":\"s1\",\"cwd\":\"C:\\\\w\\\\a\"}}
{\"timestamp\":\"2026-07-17T16:00:00.000Z\",\"type\":\"turn_context\",\"payload\":{\"turn_id\":\"t1\",\"model\":\"gpt-5.6-sol\",\"cwd\":\"C:\\\\w\\\\a\"}}
{\"timestamp\":\"2026-07-17T16:00:00.000Z\",\"type\":\"event_msg\",\"payload\":{\"type\":\"token_count\",\"info\":{\"last_token_usage\":{\"input_tokens\":10,\"output_tokens\":0,\"cached_input_tokens\":0,\"cache_write_input_tokens\":0,\"reasoning_output_tokens\":0,\"total_tokens\":10}}}}
{\"timestamp\":\"2026-07-17T16:00:00.000Z\",\"type\":\"event_msg\",\"payload\":{\"type\":\"token_count\",\"info\":{\"last_token_usage\":{\"input_tokens\":20,\"output_tokens\":0,\"cached_input_tokens\":0,\"cache_write_input_tokens\":0,\"reasoning_output_tokens\":0,\"total_tokens\":20}}}}
{\"timestamp\":\"2026-07-17T16:00:00.000Z\",\"type\":\"event_msg\",\"payload\":{\"type\":\"token_count\",\"info\":{\"last_token_usage\":{\"input_tokens\":30,\"output_tokens\":0,\"cached_input_tokens\":0,\"cache_write_input_tokens\":0,\"reasoning_output_tokens\":0,\"total_tokens\":30}}}}
";

/// 快照建立后修改日志（同时间戳插删）：旧 query 完整遍历不重不漏、
/// 内容不变；新 query 才反映变化。
#[test]
fn paging_same_timestamp_insert_delete_keeps_snapshot_rows() {
    let _g = serial();
    let dir = hermetic("insert-delete");
    let root = dir.join("codex");
    let log = write_codex_log(&root, SAME_TS_BODY);
    let o = opts(&dir, &root);

    let snap = query::begin_query(&o).unwrap();
    // 全量遍历（limit=1 逐页）——同时间戳三行全部出现、顺序稳定。
    let mut seen: Vec<u64> = Vec::new();
    let mut cursor: Option<String> = None;
    loop {
        let page = query::query_events(
            &snap.query_id,
            &EventFilter {
                limit: Some(1),
                before: cursor.clone(),
                ..Default::default()
            },
        )
        .unwrap();
        if page.rows.is_empty() {
            break;
        }
        assert_eq!(page.total, 3, "同一快照内 total 恒定");
        seen.push(page.rows[0].input.to_u64().unwrap());
        cursor = Some(page.rows[0].cursor.clone());
    }
    assert_eq!(
        seen,
        [10, 20, 30],
        "同 ts+rid 行保持原序（组内 seq 升序）: {seen:?}"
    );

    // 快照建立后修改日志：同时间戳的一行 token 数被改写（插入/删除等价）。
    // input 与 total 同步改写，保持事件自身守恒（不被解析层守恒校验跳过）。
    std::fs::write(
        &log,
        SAME_TS_BODY
            .replace("input_tokens\":20,", "input_tokens\":200001,")
            .replace("total_tokens\":20}}}", "total_tokens\":200001}}}"),
    )
    .unwrap();

    // 旧 query 再次完整遍历：内容与 total 不变（不重新采集）。
    let mut seen2: Vec<u64> = Vec::new();
    let mut cursor: Option<String> = None;
    loop {
        let page = query::query_events(
            &snap.query_id,
            &EventFilter {
                limit: Some(1),
                before: cursor.clone(),
                ..Default::default()
            },
        )
        .unwrap();
        if page.rows.is_empty() {
            break;
        }
        assert_eq!(page.total, 3, "旧快照不随日志变化重算");
        seen2.push(page.rows[0].input.to_u64().unwrap());
        cursor = Some(page.rows[0].cursor.clone());
    }
    assert_eq!(seen2, seen, "旧 query 完整遍历与首次一致（不重不漏）");

    // 新 query 才反映变化：H04 起历史库保留已保存的用量——Codex 的
    // `token_count` 不带请求身份（不猜测身份），被改写的那一行是**新**用量
    // 事实而不是对旧事实的覆盖，因此 total 变为 4，旧值仍在（不丢历史）。
    let snap2 = query::begin_query(&o).unwrap();
    let fresh = query::query_events(&snap2.query_id, &EventFilter::default()).unwrap();
    assert_eq!(fresh.total, 4);
    assert!(
        fresh.rows.iter().any(|r| r.input == 200001),
        "新 query 反映日志修改"
    );
    assert!(
        fresh.rows.iter().any(|r| r.input == 20),
        "已保存的旧用量不被覆盖（来源文件被改写不等于删除历史）"
    );
    // 新会话的 query_id 必然不同。
    assert_ne!(snap.query_id, snap2.query_id);
    let _ = std::fs::remove_dir_all(&dir);
}

/// 价格文件在快照建立后变化：旧 query 的费用与价格修订冻结不变，
/// 新 query 使用新修订（估算算法本身不变）。
#[test]
fn paging_keeps_price_revision_until_refresh() {
    let _g = serial();
    let dir = hermetic("price-rev");
    let root = dir.join("codex");
    write_codex_log(&root, SAME_TS_BODY);
    // 外置价：gpt-5.6-sol input=2/M → 请求费用 = (input+output)*2/1e6。
    let pricing = dir.join("pricing.toml");
    std::fs::write(
        &pricing,
        "[[model]]\nprefix = \"gpt-5.6-sol\"\ninput = 2.0\noutput = 2.0\n",
    )
    .unwrap();
    let o = opts(&dir, &root);

    let snap = query::begin_query(&o).unwrap();
    let page1 = query::query_events(&snap.query_id, &EventFilter::default()).unwrap();
    assert!(
        page1.rows[0].cost_usd.as_ref().unwrap() > &Decimal::ZERO,
        "外置价应计费"
    );
    let cost1 = page1.rows.iter().fold(Decimal::ZERO, |total, row| {
        total.checked_add(row.cost_usd.as_ref().unwrap()).unwrap()
    });
    let rev1 = page1.pricing_revision.clone();

    // 价格翻倍：旧 query 不变，新 query 费用翻倍。
    std::fs::write(
        &pricing,
        "[[model]]\nprefix = \"gpt-5.6-sol\"\ninput = 4.0\noutput = 4.0\n",
    )
    .unwrap();

    let page1_again = query::query_events(&snap.query_id, &EventFilter::default()).unwrap();
    let cost1_again = page1_again.rows.iter().fold(Decimal::ZERO, |total, row| {
        total.checked_add(row.cost_usd.as_ref().unwrap()).unwrap()
    });
    assert_eq!(cost1_again, cost1, "旧会话分页不偷偷重算价格");
    assert_eq!(page1_again.pricing_revision, rev1, "价格修订冻结");

    let snap2 = query::begin_query(&o).unwrap();
    assert_ne!(snap2.pricing_revision, rev1, "新会话必须使用新价格修订");
    let page2 = query::query_events(&snap2.query_id, &EventFilter::default()).unwrap();
    let cost2 = page2.rows.iter().fold(Decimal::ZERO, |total, row| {
        total.checked_add(row.cost_usd.as_ref().unwrap()).unwrap()
    });
    assert_eq!(
        cost2,
        cost1.checked_mul(&Decimal::from(2)).unwrap(),
        "价格翻倍 → 费用翻倍"
    );
    let _ = std::fs::remove_dir_all(&dir);
}

/// summary 与 events 显式共享同一会话上下文：同 query_id、同价格修订、
/// 汇总请求数 == 明细 total（无下钻）。
#[test]
fn summary_and_events_share_query_context() {
    let _g = serial();
    let dir = hermetic("share");
    let root = dir.join("codex");
    write_codex_log(&root, SAME_TS_BODY);
    let o = opts(&dir, &root);

    let handle = query::begin_query_handle(&o).unwrap();
    let s = query::query_summary(&handle.query_id).unwrap();
    let l = query::query_events(&handle.query_id, &EventFilter::default()).unwrap();
    assert_eq!(s.query_id, handle.query_id);
    assert_eq!(l.query_id, handle.query_id);
    assert_eq!(s.pricing_revision, handle.pricing_revision);
    assert_eq!(l.pricing_revision, handle.pricing_revision);
    assert_eq!(
        l.total as u64, s.totals.requests,
        "同会话明细 total 与汇总请求数同源"
    );
    let _ = std::fs::remove_dir_all(&dir);
}

/// 过期/外会话/筛选不匹配的游标一律结构化拒绝，允许刷新重建。
#[test]
fn expired_or_foreign_cursor_requires_refresh() {
    let _g = serial();
    let dir = hermetic("expired");
    let root = dir.join("codex");
    write_codex_log(&root, SAME_TS_BODY);
    let o = opts(&dir, &root);

    let snap1 = query::begin_query(&o).unwrap();
    let page1 = query::query_events(&snap1.query_id, &EventFilter::default()).unwrap();
    let cursor = page1.rows[0].cursor.clone();

    // (a) 外会话游标：另一个会话拿到自己的游标，互相不可用。
    let snap2 = query::begin_query(&o).unwrap();
    assert_ne!(snap1.query_id, snap2.query_id);
    let err = query::query_events(
        &snap2.query_id,
        &EventFilter {
            before: Some(cursor.clone()),
            ..Default::default()
        },
    )
    .unwrap_err();
    assert!(
        err.to_string().contains("query_expired"),
        "外会话游标必须结构化拒绝: {err}"
    );

    // (b) 下钻筛选变化后旧游标拒绝。
    let err = query::query_events(
        &snap1.query_id,
        &EventFilter {
            model: Some("gpt-5.6-sol".to_string()),
            before: Some(cursor.clone()),
            ..Default::default()
        },
    )
    .unwrap_err();
    assert!(
        err.to_string().contains("query_expired"),
        "下钻指纹不匹配必须拒绝: {err}"
    );

    // (c) 进程重启（注册表清空）→ 会话失效。
    query::clear_query_registry_for_tests();
    let err = query::query_events(
        &snap1.query_id,
        &EventFilter {
            before: Some(cursor),
            ..Default::default()
        },
    )
    .unwrap_err();
    assert!(err.to_string().contains("query_expired"), "{err}");
    let _ = std::fs::remove_dir_all(&dir);
}

/// 旧磁盘视图的 v1 游标（无 v/qid/指纹字段）不得续用于活跃游标翻页。
#[test]
fn old_disk_view_cannot_resume_live_cursor() {
    let _g = serial();
    let dir = hermetic("old-disk");
    let root = dir.join("codex");
    write_codex_log(&root, SAME_TS_BODY);
    let o = opts(&dir, &root);

    let handle = query::begin_query_handle(&o).unwrap();
    // 旧格式游标：v1 = {"ts":..,"rid":..,"seq":..}（无 v/qid/mfp/dfp）。
    let v1 = r#"{"ts":"2026-07-17T16:00:00Z","rid":"","seq":0}"#;
    let err = query::query_events(
        &handle.query_id,
        &EventFilter {
            before: Some(v1.to_string()),
            ..Default::default()
        },
    )
    .unwrap_err();
    let msg = err.to_string();
    assert!(
        msg.contains("query_expired") || msg.contains("游标格式非法"),
        "v1 游标必须显式拒绝: {msg}"
    );
    // 无游标读取仍正常（旧视图数据可展示，翻页需刷新重建会话）。
    let fresh = query::query_events(&handle.query_id, &EventFilter::default()).unwrap();
    assert_eq!(fresh.total, 3);
    let _ = std::fs::remove_dir_all(&dir);
}

/// 注册表按 TTL/容量淘汰：回拨 last_used（注入时钟）后新会话建立时
/// 旧会话被回收，其游标显式过期；容量上限同样触发 LRU 淘汰。
#[test]
fn query_registry_evicts_with_explicit_expiry() {
    let _g = serial();
    let dir = hermetic("evict");
    let root = dir.join("codex");
    write_codex_log(&root, SAME_TS_BODY);
    let o = opts(&dir, &root);

    // (a) TTL：回拨超过 QUERY_IDLE_TTL → 下一次 begin 回收 → 游标过期。
    let old = query::begin_query_handle(&o).unwrap();
    let page = query::query_events(&old.query_id, &EventFilter::default()).unwrap();
    let cur = page.rows[0].cursor.clone();
    query::backdate_query_for_tests(&old.query_id, query::QUERY_IDLE_TTL);
    let _fresh = query::begin_query_handle(&o).unwrap(); // 触发 gc
    let err = query::query_events(
        &old.query_id,
        &EventFilter {
            before: Some(cur),
            ..Default::default()
        },
    )
    .unwrap_err();
    assert!(err.to_string().contains("query_expired"), "{err}");

    // (b) 容量：占满 MAX_ACTIVE_QUERIES 后再建一个 → 最旧被淘汰。
    query::clear_query_registry_for_tests();
    let first = query::begin_query_handle(&o).unwrap();
    let page = query::query_events(&first.query_id, &EventFilter::default()).unwrap();
    assert_eq!(page.total, 3, "淘汰前会话可用");
    let _ = page;
    let mut last = first.query_id.clone();
    for _ in 0..query::MAX_ACTIVE_QUERIES {
        last = query::begin_query_handle(&o).unwrap().query_id;
    }
    assert_ne!(last, first.query_id, "容量淘汰后新会话照常建立");
    let err = query::query_events(&first.query_id, &EventFilter::default()).unwrap_err();
    assert!(err.to_string().contains("query_expired"), "{err}");
    // 最新会话仍可用。
    let ok = query::query_events(&last, &EventFilter::default()).unwrap();
    assert_eq!(ok.total, 3);
    let _ = std::fs::remove_dir_all(&dir);
}

/// RC05：同参会话共享同一 `Arc<CollectionSnapshot>`（单飞不深拷贝），但
/// **每个会话各自完整计账**——不得因为底层是 Arc 共享就漏账，也不得为了
/// 省账把两份保留合并成一笔。同时验证两个会话的游标各自独立可用。
#[test]
fn shared_collection_snapshots_charge_every_session() {
    let _g = serial();
    let dir = hermetic("shared-arc-charge");
    let root = dir.join("codex");
    write_codex_log(&root, SAME_TS_BODY);
    let o = opts(&dir, &root);

    query::clear_query_registry_for_tests();
    // 起点额度：本文件其他测试留下的会话此时都应已释放（用 delta 计账）。
    let base = query::query_retained_bytes_for_tests();
    query::set_query_budget_for_tests(usize::MAX);

    let a = query::begin_query(&o).unwrap();
    let after_a = query::query_retained_bytes_for_tests();
    let charge_a = after_a - base;
    assert!(charge_a > 0, "首个会话必须计账");

    let b = query::begin_query(&o).unwrap();
    let after_b = query::query_retained_bytes_for_tests();
    let charge_b = after_b - after_a;
    assert_ne!(a.query_id, b.query_id);
    assert!(
        charge_b >= charge_a * 9 / 10,
        "共享 Arc 的第二个会话仍须按完整保留图计账：a={charge_a} b={charge_b}"
    );

    // 两个会话各自分页可用，游标不跨会话（错会话明确拒绝）。
    let pa = query::query_events(&a.query_id, &EventFilter::default()).unwrap();
    let pb = query::query_events(&b.query_id, &EventFilter::default()).unwrap();
    assert_eq!(pa.total, pb.total);
    let cursor_a = pa.rows[0].cursor.clone();
    let err = query::query_events(
        &b.query_id,
        &EventFilter {
            before: Some(cursor_a),
            ..Default::default()
        },
    )
    .unwrap_err()
    .to_string();
    assert!(
        err.contains("query_expired"),
        "A 的游标用于 B 必须结构化拒绝：{err}"
    );

    drop(a);
    drop(b);
    // 注册表还各持有一份 Arc——清空注册表才是"最后一个 Arc 释放"。
    query::clear_query_registry_for_tests();
    assert_eq!(
        query::query_retained_bytes_for_tests(),
        base,
        "两个会话的最后一个 Arc 都释放后额度全部归还"
    );
    query::reset_query_budget_for_tests();
    let _ = std::fs::remove_dir_all(&dir);
}
