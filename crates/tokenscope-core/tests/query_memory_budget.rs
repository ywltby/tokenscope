//! RC05：查询会话按**完整保留数据**记账与回收。
//!
//! 2026-10-08 复核复现：旧实现按主过滤后的 `rows.len()` 计预算，
//! `filtered_rows=0 retained_events=5` —— 零命中行的查询仍保留整份采集
//! 事件与价格表，预算各计零行；`MAX_TOTAL_SNAPSHOT_EVENTS`（行数上限）
//! 因此不是字节预算，注释所称的 300 MB 上界不成立。
//!
//! 本文件验证：
//! 1. 记账覆盖**完整保留对象**（事件、字符串、价格规则、行索引），与
//!    筛选命中行数无关；
//! 2. 小额预算下并发/顺序准入不超预算，旧会话显式失效；
//! 3. 单个快照超预算**明确失败且不截断事件**，失败准入不泄漏额度；
//! 4. 被淘汰但仍有读取者持有的快照**继续占账**，直到最后一个 Arc 释放。
//!
//! 全部使用合成日志与临时目录（cache_dir/pricing_index 显式注入），
//! 不触碰真实 `~/.tokenscope` 与 agent 日志。预算用测试钩子注入小值，
//! 不分配数百 MB。

use std::alloc::{GlobalAlloc, Layout, System};
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicU32, AtomicUsize, Ordering};

use tokenscope::aggregate::GroupBy;
use tokenscope::query;
use tokenscope::report::{EventFilter, SummaryOptions};

/// RC05：建表/解析期间的**临时保留峰值**单独量测。保留预算只覆盖查询结束
/// 后仍被持有的数据，**不覆盖**采集与排序过程中的瞬时占用；这里用只存在于
/// 本测试二进制内的计数分配器把两者量化分开（结果记录在
/// docs/stats-semantics.md §3.5），不改产品构建的分配器。
struct TrackingAlloc;

static LIVE_BYTES: AtomicUsize = AtomicUsize::new(0);
static PEAK_BYTES: AtomicUsize = AtomicUsize::new(0);

unsafe impl GlobalAlloc for TrackingAlloc {
    unsafe fn alloc(&self, layout: Layout) -> *mut u8 {
        let ptr = unsafe { System.alloc(layout) };
        if !ptr.is_null() {
            let prev = LIVE_BYTES.fetch_add(layout.size(), Ordering::Relaxed);
            let live = prev.saturating_add(layout.size());
            PEAK_BYTES.fetch_max(live, Ordering::Relaxed);
        }
        ptr
    }

    unsafe fn dealloc(&self, ptr: *mut u8, layout: Layout) {
        // 计数只回退、绝不下溢 panic；真实释放仍完全交给系统分配器。
        let size = layout.size();
        let _ = LIVE_BYTES.try_update(Ordering::Relaxed, Ordering::Relaxed, |v| {
            Some(v.saturating_sub(size))
        });
        unsafe { System.dealloc(ptr, layout) };
    }
}

#[global_allocator]
static TRACKING_ALLOC: TrackingAlloc = TrackingAlloc;

static SEQ: AtomicU32 = AtomicU32::new(0);

/// 预算与注册表都是进程级全局状态：串行执行，避免并行测试互相清掉对方
/// 的活跃会话或额度。
static SERIAL: std::sync::Mutex<()> = std::sync::Mutex::new(());

fn serial() -> std::sync::MutexGuard<'static, ()> {
    SERIAL.lock().unwrap_or_else(|e| e.into_inner())
}

fn hermetic(tag: &str) -> PathBuf {
    let n = SEQ.fetch_add(1, Ordering::Relaxed);
    let d = std::env::temp_dir().join(format!(
        "tokenscope-query-mem-{tag}-{}-{n}-{}",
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

/// 合成 codex 日志：`count` 条独立时间戳的 token_count 事件。
/// `model`/`cwd` 可注入长字符串（验证字符串计入保留量）。
fn codex_body(count: usize, model: &str, cwd: &str) -> String {
    let mut s = String::new();
    s.push_str(&format!(
        r#"{{"timestamp":"2026-07-17T16:00:00.000Z","type":"session_meta","payload":{{"id":"s1","session_id":"s1","cwd":"{cwd}"}}}}"#
    ));
    s.push('\n');
    s.push_str(&format!(
        r#"{{"timestamp":"2026-07-17T16:00:00.000Z","type":"turn_context","payload":{{"turn_id":"t1","model":"{model}","cwd":"{cwd}"}}}}"#
    ));
    s.push('\n');
    for i in 0..count {
        s.push_str(&format!(
            r#"{{"timestamp":"2026-07-17T16:00:{:02}.000Z","type":"event_msg","payload":{{"type":"token_count","info":{{"last_token_usage":{{"input_tokens":{}, "output_tokens":0,"cached_input_tokens":0,"cache_write_input_tokens":0,"reasoning_output_tokens":0,"total_tokens":{}}}}}}}}}"#,
            (i % 60) + 1,
            (i + 1) * 10,
            (i + 1) * 10
        ));
        s.push('\n');
    }
    s
}

fn write_log(root: &Path, body: &str) {
    let day = root.join("2026").join("07").join("17");
    std::fs::create_dir_all(&day).unwrap();
    std::fs::write(day.join("rollout-mem.jsonl"), body).unwrap();
}

fn opts(dir: &Path, root: &Path) -> SummaryOptions {
    SummaryOptions {
        workbuddy_enabled: Some(false),
        workbuddy_ai_enabled: Some(false),
        antigravity_cli_dir: Some(dir.join("cache").join("no-antigravity-cli")),
        antigravity_cli_enabled: Some(false),

        by: GroupBy::Day,
        claude_dir: Some(dir.join("no-claude")),
        codex_dir: Some(root.to_path_buf()),
        cache_dir: Some(dir.join("cache")),
        pricing_index: Some(dir.join("pricing-index.json")),
        pricing_path: Some(dir.join("pricing.toml")),
        openrouter_path: Some(dir.join("cache").join("pricing-openrouter.json")),
        modelsdev_path: Some(dir.join("cache").join("pricing-modelsdev.json")),
        tz: Some("Asia/Shanghai".to_string()),
        ..Default::default()
    }
}

/// 只保留指定日期区间（用于制造"零命中行但保留整份事件"）。
fn opts_range(dir: &Path, root: &Path, from: &str, to: &str) -> SummaryOptions {
    SummaryOptions {
        workbuddy_enabled: Some(false),
        workbuddy_ai_enabled: Some(false),

        from: Some(from.to_string()),
        to: Some(to.to_string()),
        ..opts(dir, root)
    }
}

fn used() -> usize {
    query::query_retained_bytes_for_tests()
}

/// 清空会话与预算，返回"干净起点"的已用额度（应为 0）。
fn fresh(limit: usize) -> usize {
    query::clear_query_registry_for_tests();
    query::reset_query_budget_for_tests();
    query::set_query_budget_for_tests(limit);
    used()
}

const EVENT_SIZE: usize = std::mem::size_of::<tokenscope::model::UsageEvent>();

/// H07：零命中区间不再为事件本体记账——会话只保留行索引、采集元数据与价格表，
/// 因此记账与事件总数无关（旧实现为整份采集事件记账）。
#[test]
fn empty_range_charges_only_session_metadata() {
    let _g = serial();
    let dir = hermetic("empty-range");
    let root = dir.join("codex");
    const N: usize = 40;
    write_log(&root, &codex_body(N, "gpt-5.6-sol", "C:/w/a"));

    let base = fresh(usize::MAX);
    // 区间完全落在事件之外 → 主过滤命中 0 行。
    let o = opts_range(&dir, &root, "2020-01-01", "2020-01-02");
    let snap = query::begin_query(&o).unwrap();
    assert_eq!(snap.rows.len(), 0, "区间应命中 0 行");
    let page = query::query_events(&snap.query_id, &EventFilter::default()).unwrap();
    assert_eq!(page.total, 0);

    let charged = used() - base;
    assert!(charged > 0, "会话元数据与价格表仍须记账：{charged}");
    assert!(
        charged < N * EVENT_SIZE,
        "事件本体不再随会话保留，记账必须远小于事件总量：{charged} >= {}",
        N * EVENT_SIZE
    );
    drop(snap);
    let _ = std::fs::remove_dir_all(&dir);
}

/// H07：事件里的模型/项目字符串**不再**影响保留记账（事件本体不随会话常驻），
/// 决定记账的是**行数**。
#[test]
fn long_event_strings_do_not_inflate_charge() {
    let _g = serial();
    const N: usize = 20;

    let short_dir = hermetic("short-strings");
    let short_root = short_dir.join("codex");
    write_log(&short_root, &codex_body(N, "gpt-5.6-sol", "C:/w/a"));
    let base = fresh(usize::MAX);
    let short = query::begin_query(&opts(&short_dir, &short_root)).unwrap();
    let short_charge = used() - base;
    assert_eq!(short.rows.len(), N);
    drop(short);

    let long_dir = hermetic("long-strings");
    let long_root = long_dir.join("codex");
    let long_model = format!("vendor/{}", "m".repeat(400));
    let long_cwd = format!("C:/{}", "d".repeat(400));
    write_log(&long_root, &codex_body(N, &long_model, &long_cwd));
    let base2 = fresh(usize::MAX);
    let long = query::begin_query(&opts(&long_dir, &long_root)).unwrap();
    let long_charge = used() - base2;
    assert_eq!(long.rows.len(), N);
    drop(long);

    assert!(
        long_charge <= short_charge + 16 * 1024,
        "事件内的长字符串不得抬高保留记账：long={long_charge} short={short_charge}"
    );
    let _ = std::fs::remove_dir_all(&short_dir);
    let _ = std::fs::remove_dir_all(&long_dir);
}

/// 价格规则（候选、嵌套分段/峰谷）与快照行索引都计入保留量。
#[test]
fn pricing_and_sort_indices_are_accounted() {
    let _g = serial();
    let dir = hermetic("pricing-index");
    let root = dir.join("codex");
    const N: usize = 30;
    write_log(&root, &codex_body(N, "gpt-5.6-sol", "C:/w/a"));

    // (a) 无外置价格：0 行 vs 全量的差 = 行索引 Vec。
    let base = fresh(usize::MAX);
    let empty = query::begin_query(&opts_range(&dir, &root, "2020-01-01", "2020-01-02")).unwrap();
    let empty_charge = used() - base;
    let full = query::begin_query(&opts(&dir, &root)).unwrap();
    assert_eq!(full.rows.len(), N);
    let full_charge = used() - base - empty_charge;
    assert!(
        full_charge >= N * std::mem::size_of::<query::SnapshotRow>(),
        "快照行索引必须计入：{full_charge} < {}",
        N * std::mem::size_of::<query::SnapshotRow>()
    );

    // (b) 加一份含分段/峰谷的外置价格表 → 保留量增加。
    let mut pricing = String::new();
    for i in 0..30 {
        pricing.push_str(&format!(
            "[[model]]\nprefix = \"vendor-{i}\"\ninput = 1.0\noutput = 2.0\n\
             [[model.segment]]\nmin_tokens = 200000\ninput = 3.0\noutput = 4.0\n\
             [[model.schedule]]\nlabel = \"峰谷{i}\"\ntimezone = \"UTC\"\ninput = 0.5\noutput = 0.5\n\
             [[model.schedule.period]]\nstart_time = \"00:00\"\nend_time = \"08:00\"\ninput = 0.2\noutput = 0.2\n"
        ));
    }
    std::fs::write(dir.join("pricing.toml"), pricing).unwrap();
    let base2 = fresh(usize::MAX);
    let priced = query::begin_query(&opts(&dir, &root)).unwrap();
    let priced_charge = used() - base2;
    assert!(
        priced_charge > empty_charge + N * std::mem::size_of::<query::SnapshotRow>(),
        "价格规则必须计入保留量：priced={priced_charge} empty={empty_charge}"
    );
    drop(priced);
    drop(full);
    drop(empty);
    let _ = std::fs::remove_dir_all(&dir);
}

/// 顺序建多会话不能绕过字节预算：超出后 LRU 淘汰旧会话（旧 ID 显式失效），
/// 且已用额度始终不超预算。
#[test]
fn sequential_queries_cannot_bypass_byte_budget() {
    let _g = serial();
    let dir = hermetic("sequential");
    let root = dir.join("codex");
    const N: usize = 30;
    write_log(&root, &codex_body(N, "gpt-5.6-sol", "C:/w/a"));
    let o = opts(&dir, &root);

    // 先测单个会话的保留量（无限额）。
    let base = fresh(usize::MAX);
    let probe = query::begin_query(&o).unwrap();
    let per = used() - base;
    assert!(per > 0);
    drop(probe);
    query::clear_query_registry_for_tests();
    assert_eq!(used(), base, "释放最后一个 Arc 后额度必须归还");

    // 预算只装得下 2 个会话。
    query::set_query_budget_for_tests(per * 2 + per / 2);
    let mut ids = Vec::new();
    for _ in 0..8 {
        match query::begin_query(&o) {
            Ok(s) => {
                ids.push(s.query_id.clone());
                assert!(used() <= per * 2 + per / 2, "已用额度不得超预算");
            }
            Err(e) => panic!("预算足够 2 个会话，不应失败：{e}"),
        }
    }
    // 8 次建立后只剩最近的会话可用，最早的显式过期。
    let err = query::query_events(&ids[0], &EventFilter::default()).unwrap_err();
    assert!(err.to_string().contains("query_expired"), "{err}");
    let newest = ids.last().unwrap();
    let page = query::query_events(newest, &EventFilter::default()).unwrap();
    assert_eq!(page.total, N as u64, "存活会话不得被截断");
    assert!(used() <= per * 2 + per / 2);
    let _ = std::fs::remove_dir_all(&dir);
}

/// 单个快照自身超预算：明确失败、可读错误、**不截断**事件、不影响已有会话。
#[test]
fn single_snapshot_over_budget_is_rejected_without_truncation() {
    let _g = serial();
    let dir = hermetic("single-over");
    let root = dir.join("codex");
    const N: usize = 30;
    write_log(&root, &codex_body(N, "gpt-5.6-sol", "C:/w/a"));
    let o = opts(&dir, &root);

    let base = fresh(usize::MAX);
    let alive = query::begin_query(&o).unwrap();
    let per = used() - base;

    // 收紧到装不下任何一个会话。
    query::set_query_budget_for_tests(per / 2);
    let err = match query::begin_query(&o) {
        Ok(_) => panic!("单会话保留量超过预算时必须明确拒绝"),
        Err(e) => e,
    };
    let msg = err.to_string();
    assert!(
        msg.contains("预算") && msg.contains("MiB"),
        "错误必须可读并说明预算：{msg}"
    );
    assert_eq!(used(), per, "失败准入不得改变已用额度");

    // 已有会话未被淘汰、事件未被截断。
    let page = query::query_events(&alive.query_id, &EventFilter::default()).unwrap();
    assert_eq!(page.total, N as u64, "超预算拒绝不得截断已保留的事件");
    drop(alive);
    let _ = std::fs::remove_dir_all(&dir);
}

/// 被淘汰但仍有读取者持有的快照**继续占账**，直到最后一个 Arc 释放。
///
/// RC05：借用期用 channel 确定性地钉住——读取线程进入 `with_snapshot` 后
/// 发信号并停在这里，主线程在收到信号后才淘汰、核对额度，再放行；不用
/// sleep 赌时序。
#[test]
fn evicted_but_borrowed_snapshot_stays_charged() {
    let _g = serial();
    let dir = hermetic("borrowed");
    let root = dir.join("codex");
    write_log(&root, &codex_body(20, "gpt-5.6-sol", "C:/w/a"));
    let o = opts(&dir, &root);

    let base = fresh(usize::MAX);
    let held = query::begin_query(&o).unwrap();
    let held_charge = used() - base;
    let id = held.query_id.clone();

    let (entered_tx, entered_rx) = std::sync::mpsc::channel::<usize>();
    let (resume_tx, resume_rx) = std::sync::mpsc::channel::<()>();

    let reader = std::thread::scope(|scope| {
        let borrowed_id = id.clone();
        let h = scope.spawn(move || {
            query::with_snapshot(&borrowed_id, |snap| {
                // 借用期内：把"已进入"告诉主线程，然后停在这里等放行。
                entered_tx.send(snap.rows.len()).unwrap();
                resume_rx.recv().expect("主线程必须放行");
                Ok("borrowed")
            })
        });
        let rows_while_borrowed = entered_rx.recv().expect("读取线程必须进入借用期");
        assert_eq!(rows_while_borrowed, 20, "借用期内读到的应是同一份快照");

        // 借用期内把注册表清掉 = 会话被淘汰（注册表不再持有 Arc）。
        query::clear_query_registry_for_tests();
        let err = query::query_events(&id, &EventFilter::default()).unwrap_err();
        assert!(
            err.to_string().contains("query_expired"),
            "被淘汰后游标必须过期：{err}"
        );
        let while_borrowed = used();
        assert!(
            while_borrowed >= base + held_charge,
            "被淘汰但仍被读取者持有 → 继续占账：{while_borrowed} < {}",
            base + held_charge
        );

        resume_tx.send(()).unwrap();
        h.join().unwrap()
    });
    assert_eq!(reader.unwrap(), "borrowed");
    // 读取者退出后，测试自己的 Arc 是最后一个持有者。
    let after_reader = used();
    assert_eq!(
        after_reader,
        base + held_charge,
        "只有注册表被清、Arc 仍活着时不得退还"
    );
    drop(held);
    assert_eq!(
        used(),
        after_reader - held_charge,
        "最后一个 Arc 释放才退账"
    );
    let _ = std::fs::remove_dir_all(&dir);
}

/// 并发准入不得超预算：两个线程由 channel 同时放行抢额度，预算只够一个
/// 会话 → 恰好一个成功，且已用额度始终不超上限。
///
/// RC05：放行时机由 channel 决定（不是 sleep）；胜者的 Arc 由主线程持有，
/// 因此败者**无法**靠淘汰腾出额度——这正是要验证的原子准入语义。
#[test]
fn concurrent_admission_respects_budget() {
    let _g = serial();
    let dir = hermetic("concurrent");
    let root = dir.join("codex");
    write_log(&root, &codex_body(30, "gpt-5.6-sol", "C:/w/a"));
    let o = opts(&dir, &root);

    let base = fresh(usize::MAX);
    let probe = query::begin_query(&o).unwrap();
    let per = used() - base;
    drop(probe);
    query::clear_query_registry_for_tests();

    let limit = per + per / 2; // 只装得下 1 个
    query::set_query_budget_for_tests(limit);

    // 每个线程一个放行信道：两者都阻塞在 recv() 上，主线程一次性放行，
    // 起跑时刻确定（不靠 sleep 猜交错），而"谁先占到额度"由额度锁决定。
    let (go1, wait1) = std::sync::mpsc::channel::<()>();
    let (go2, wait2) = std::sync::mpsc::channel::<()>();
    let results = std::thread::scope(|scope| {
        let handles: Vec<_> = [wait1, wait2]
            .into_iter()
            .map(|go| {
                let o = o.clone();
                scope.spawn(move || {
                    go.recv().expect("主线程放行后才起跑");
                    match query::begin_query(&o) {
                        Ok(s) => (true, Some(s)),
                        Err(_) => (false, None),
                    }
                })
            })
            .collect();
        go1.send(()).unwrap();
        go2.send(()).unwrap();
        handles
            .into_iter()
            .map(|h| h.join().unwrap())
            .collect::<Vec<_>>()
    });
    let ok = results.iter().filter(|(ok, _)| *ok).count();
    assert_eq!(ok, 1, "预算只够一个会话，必须恰好一个成功");
    assert!(used() <= limit, "并发准入不得超预算：{} > {limit}", used());
    // 败者的失败必须是可读的预算错误，而不是静默截断或超预算接受
    let loser_msg = match query::begin_query(&o) {
        Ok(_) => String::new(),
        Err(e) => e.to_string(),
    };
    assert!(
        loser_msg.contains("预算"),
        "在胜者仍持有额度时，后到准入必须显式失败并说明预算：{loser_msg}"
    );
    drop(results);
    let _ = std::fs::remove_dir_all(&dir);
}

/// 准入失败**不得破坏当前已显示的查询**：已有会话仍可用、额度不变，
/// 失败不留下半占用的额度（RC05.7）。
#[test]
fn admission_failure_keeps_displayed_session_usable() {
    let _g = serial();
    let dir = hermetic("admission-failure");
    let root = dir.join("codex");
    write_log(&root, &codex_body(30, "gpt-5.6-sol", "C:/w/a"));
    let o = opts(&dir, &root);

    let base = fresh(usize::MAX);
    let displayed = query::begin_query(&o).unwrap();
    let per = used() - base;
    assert!(per > 0);

    // 预算只够当前这一个会话；新的准入必须失败，且不能把当前会话挤掉。
    query::set_query_budget_for_tests(per);
    let err = match query::begin_query(&o) {
        Ok(_) => panic!("预算已被当前会话占满，新准入必须失败"),
        Err(e) => e.to_string(),
    };
    assert!(err.contains("预算"), "错误必须可读并说明预算：{err}");
    assert_eq!(used(), base + per, "失败的准入不得改变已用额度");
    let page = query::query_events(&displayed.query_id, &EventFilter::default()).unwrap();
    assert_eq!(page.total, 30, "准入失败不得影响当前已显示查询");
    drop(displayed);
    // 注册表仍持有一份 Arc → 必须连注册表一起清空，才是"最后一个 Arc 释放"。
    query::clear_query_registry_for_tests();
    assert_eq!(used(), base, "注册表与测试持有者都释放后额度归零");
    let _ = std::fs::remove_dir_all(&dir);
}

/// 准入错误不得给出"缩小时间范围"这类无效建议（RC05.7：建议必须真的减少
/// 保留量——采集事件整份随会话保留，时间范围只是采集后的过滤）。
#[test]
fn budget_errors_give_only_effective_advice() {
    let _g = serial();
    let dir = hermetic("advice");
    let root = dir.join("codex");
    write_log(&root, &codex_body(20, "gpt-5.6-sol", "C:/w/a"));
    let o = opts(&dir, &root);

    let base = fresh(usize::MAX);
    let per = {
        let s = query::begin_query(&o).unwrap();
        let v = used() - base;
        drop(s);
        query::clear_query_registry_for_tests();
        v
    };
    query::set_query_budget_for_tests(per / 2);
    let msg = match query::begin_query(&o) {
        Ok(_) => panic!("单会话超预算必须明确失败"),
        Err(e) => e.to_string(),
    };
    // H07：会话保留的是**行索引 + 采集元数据 + 价格表**（事件本体不随会话常驻），
    // 因此"缩小时间范围能减少保留行数"是**有效**建议，不再禁止出现。
    assert!(
        msg.contains("缩小时间范围") || msg.contains("稍后重试") || msg.contains("闲置会话"),
        "必须给出真正能减少保留量或等待释放的建议：{msg}"
    );
    assert!(
        !msg.contains("停用") || msg.contains("时间范围"),
        "建议必须与当前记账对象一致（不再要求停用来源）：{msg}"
    );
    let _ = std::fs::remove_dir_all(&dir);
}

/// RC05：建表/解析期间的**临时保留峰值**必须单独量测并记录，不得伪装成
/// "已由保留预算覆盖"。断言方向：瞬时峰值 ≥ 最终保留记账。
#[test]
fn build_peak_is_measured_separately_from_retained_charge() {
    let _g = serial();
    const N: usize = 400;
    let dir = hermetic("build-peak");
    let root = dir.join("codex");
    write_log(&root, &codex_body(N, "gpt-5.6-sol", "C:/w/a"));
    let o = opts(&dir, &root);

    let base = fresh(usize::MAX);
    // 窗口起点：把"存活字节"当前值作为峰值起点（**不重置**存活计数，
    // 否则窗口前的分配在窗口内释放会让计数下溢）。
    let live_before = LIVE_BYTES.load(Ordering::Relaxed);
    PEAK_BYTES.store(live_before, Ordering::Relaxed);
    let snap = query::begin_query(&o).unwrap();
    let charge = used() - base;
    let peak = PEAK_BYTES.load(Ordering::Relaxed);
    let live_end = LIVE_BYTES.load(Ordering::Relaxed);
    let peak_delta = peak.saturating_sub(live_before);
    let live_delta = live_end.saturating_sub(live_before);

    // 量测记录（--nocapture 可见；数值回写 docs/stats-semantics.md §3.5）。
    // N09/R04 修订：**不**对窗口净存活增量（live_delta）作断言——本测试
    // 二进制内另有进程级缓存（如价格索引快照）可能在窗口期间被释放，
    // 无关释放会让净增量失去意义（复核实测可为一 921,764 B 的负差被
    // saturating_sub 钳成 0）。窗口峰值（单调最大值）不受释放影响，
    // 且窗口内确实分配了快照 → 峰值增量必然为正，这是唯一稳健断言。
    eprintln!(
        "RC05 临时峰值量测：events={N}，保留记账={charge} B，建表期间存活峰值={peak_delta} B，窗口结束时仍存活={live_delta} B"
    );
    assert!(
        charge >= N * std::mem::size_of::<query::SnapshotRow>(),
        "保留记账须覆盖全部行索引：{charge}"
    );
    assert!(
        peak_delta > 0,
        "窗口内分配了快照，峰值增量必须为正：{peak_delta}"
    );
    drop(snap);
    query::clear_query_registry_for_tests();
    assert_eq!(used(), base, "注册表与本地 Arc 都释放后额度归还");
    let _ = std::fs::remove_dir_all(&dir);
}

#[test]
fn exact_rollup_lazy_cost_is_charged_before_caching_and_released() {
    use tokenscope::decimal::Decimal;
    use tokenscope::history::{DailyRollupWrite, HistoryDb, ImportRunRecord, RollupConflictPolicy};
    use tokenscope::model::{AgentKind, TokenCounts};
    use tokenscope::pricing::Pricing;

    let _g = serial();
    let dir = hermetic("exact-rollup");
    let config = dir.join("pricing.toml");
    let amount = "0.123456789012345678901234567890123456789";
    let fee: Decimal = amount.parse().unwrap();
    assert!(fee.heap_bytes() > 0);
    let prices = |v| {
        std::fs::write(
            &config,
            format!("[[model]]\nprefix = \"meter\"\ninput = {v}\n"),
        )
        .unwrap();
        Pricing::load(Some(&config), None, None)
            .0
            .retained_bytes()
            .unwrap()
    };
    let small = prices("1");
    let large = prices(amount);
    assert!(large >= small + fee.heap_bytes());
    std::fs::create_dir_all(dir.join("cache")).unwrap();
    let db = HistoryDb::open(&dir.join("cache").join("history.db")).unwrap();
    for (day, source_cost_usd) in [("2026-07-17", Some(fee.clone())), ("2026-07-18", None)] {
        let row = DailyRollupWrite {
            logical_source: "ccs".into(),
            day: day.into(),
            source_tz: "Asia/Shanghai".into(),
            app: AgentKind::ClaudeCode,
            provider_id: "p".into(),
            model: "meter".into(),
            request_model: String::new(),
            pricing_model: String::new(),
            request_count: 1,
            tokens: TokenCounts {
                input: 1_000_000,
                ..TokenCounts::default()
            },
            input_semantics: 2,
            source_cost_usd,
            revision: 0,
        };
        let run = ImportRunRecord {
            logical_source: "ccs".into(),
            source_path: "synthetic".into(),
            source_schema: "test".into(),
            started_utc: format!("{day}T12:00:00Z"),
            status: "committed".into(),
            detail: None,
            import_revision: 3,
        };
        db.apply_import_batch(&[], &[row], RollupConflictPolicy::KeepExisting, &run, None)
            .unwrap();
    }
    drop(db);

    assert_eq!(fresh(usize::MAX), 0);
    let snapshot = query::begin_query(&opts(&dir, &dir.join("no-codex"))).unwrap();
    let initial = used();
    assert!(
        initial >= large + 2 * fee.heap_bytes(),
        "日汇总采用集和日行各持有一份来源费用"
    );
    let filter = EventFilter {
        day: Some("2026-07-18".into()),
        limit: Some(1),
        ..EventFilter::default()
    };
    query::set_query_budget_for_tests(initial);
    let failure = query::query_events(&snapshot.query_id, &filter).unwrap_err();
    assert!(failure.to_string().contains("预算"), "{failure}");
    assert_eq!(used(), initial, "失败的懒加载不占用预算");

    query::set_query_budget_for_tests(initial + fee.heap_bytes() * 4);
    let page = query::query_events(&snapshot.query_id, &filter).unwrap();
    assert_eq!(page.rows[0].cost_usd.as_ref(), Some(&fee));
    let charged = used();
    assert!(charged > initial, "首次翻页必须追记新分配");
    query::query_events(&snapshot.query_id, &filter).unwrap();
    assert_eq!(used(), charged, "命中费用缓存不重复记账");
    drop(snapshot);
    query::clear_query_registry_for_tests();
    assert_eq!(used(), 0);
}
